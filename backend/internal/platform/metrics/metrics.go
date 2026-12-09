// Package metrics 提供与原 Rust 实现完全同名的 Prometheus HTTP 请求、MySQL 连接池与进程信息指标。
package metrics

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/expfmt"
	"go.laravel.com/web"
)

// ContentType 为 Prometheus 文本采集格式的响应 Content-Type。
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// SchemaPool 将部署拓扑下的固定库名与对应的 *sql.DB 连接池配对。
type SchemaPool struct {
	// Schema 为指标标签中的库名（如 central_db、gateway_db、worker_db 或 wattharbor）。
	Schema string
	// DB 为被观测的数据库连接池；允许为 nil（单测或未装配时跳过连接池采样）。
	DB *sql.DB
}

// Collector 管理单个进程内独立的 Prometheus 注册表与指标采集逻辑。
type Collector struct {
	registry    *prometheus.Registry
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	dbOpen      *prometheus.GaugeVec
	dbInUse     *prometheus.GaugeVec
	dbIdle      *prometheus.GaugeVec
	dbMaxOpen   *prometheus.GaugeVec
	service     string
	version     string
	started     time.Time
	schemaPools []SchemaPool
}

// New 创建带独立注册表的指标收集器，避免测试或同进程多实例之间的全局注册冲突。
// 入参 service 为服务名（central/gateway），version 为构建版本号，pools 为待观测连接池清单。
func New(service, version string, pools []SchemaPool) (*Collector, error) {
	if version == "" {
		version = "0.1.0"
	}
	reg := prometheus.NewRegistry()
	requests := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wattharbor_http_requests_total",
		Help: "Handled HTTP requests.",
	}, []string{"method", "route", "status"})
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "wattharbor_http_request_duration_seconds",
		Help:    "HTTP request latency in seconds.",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0},
	}, []string{"method", "route"})

	newGauge := func(name, help string) *prometheus.GaugeVec {
		return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, []string{"service", "schema"})
	}
	dbOpen := newGauge("wattharbor_db_open_connections", "Number of open SQL connections.")
	dbInUse := newGauge("wattharbor_db_in_use_connections", "Number of SQL connections in use.")
	dbIdle := newGauge("wattharbor_db_idle_connections", "Number of idle SQL connections.")
	dbMaxOpen := newGauge("wattharbor_db_max_open_connections", "Configured SQL connection limit.")

	for _, c := range []prometheus.Collector{requests, duration, dbOpen, dbInUse, dbIdle, dbMaxOpen} {
		if err := reg.Register(c); err != nil {
			return nil, fmt.Errorf("注册 Prometheus 指标失败: %w", err)
		}
	}

	return &Collector{
		registry:    reg,
		requests:    requests,
		duration:    duration,
		dbOpen:      dbOpen,
		dbInUse:     dbInUse,
		dbIdle:      dbIdle,
		dbMaxOpen:   dbMaxOpen,
		service:     service,
		version:     version,
		started:     time.Now(),
		schemaPools: pools,
	}, nil
}

// RouteLabel 将 `{param}` 风格路由参数规整为 `:param`，保持与现有仪表盘及告警规则一致。
func RouteLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	parts := strings.Split(pattern, "/")
	var b strings.Builder
	b.Grow(len(pattern))
	for i, seg := range parts {
		if i > 0 {
			b.WriteByte('/')
		}
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") && len(seg) > 2 {
			param := seg[1 : len(seg)-1]
			if !strings.HasPrefix(param, "*") && !strings.HasSuffix(param, "...") {
				b.WriteByte(':')
			}
			b.WriteString(strings.TrimSuffix(param, "..."))
		} else {
			b.WriteString(seg)
		}
	}
	return b.String()
}

func normalizeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete,
		http.MethodPatch, http.MethodHead, http.MethodOptions:
		return method
	default:
		return "other"
	}
}

// Observe记录单次 HTTP 请求的状态码、方法、规范化路由标签与耗时。
func (c *Collector) Observe(method, routePattern string, status int, elapsed time.Duration) {
	m := normalizeMethod(method)
	route := RouteLabel(routePattern)
	c.requests.WithLabelValues(m, route, strconv.Itoa(status)).Inc()
	c.duration.WithLabelValues(m, route).Observe(elapsed.Seconds())
}

// Middleware 返回标准 net/http 观测中间件，路由模式优先取 Go 1.22+ Request.Pattern。
func (c *Collector) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		c.Observe(r.Method, r.Pattern, rec.status, time.Since(start))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// LaravelMiddleware 返回适配 Laravel Go 全局/路由组中间件栈的指标采集器。
type LaravelMiddleware struct {
	// Collector 为所属应用的指标收集器。
	Collector *Collector
}

// Handle 采集请求耗时、响应状态以及已匹配的路由模板。
func (m LaravelMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	start := time.Now()
	res := next(r)
	status := http.StatusOK
	if res != nil && res.Status != 0 {
		status = res.Status
	}
	pattern := ""
	if route := r.Route(); route.URI != "" {
		pattern = route.URI
	} else if r.Request != nil && r.Pattern != "" {
		pattern = r.Pattern
	}
	m.Collector.Observe(r.Method, pattern, status, time.Since(start))
	return res
}

// Render 采样连接池指标、编码注册表输出并追加服务信息、构建信息与进程运行时间及附加指标文本。
func (c *Collector) Render(extra string) (string, error) {
	for _, entry := range c.schemaPools {
		if entry.DB == nil {
			continue
		}
		stats := entry.DB.Stats()
		c.dbOpen.WithLabelValues(c.service, entry.Schema).Set(float64(stats.OpenConnections))
		c.dbInUse.WithLabelValues(c.service, entry.Schema).Set(float64(stats.InUse))
		c.dbIdle.WithLabelValues(c.service, entry.Schema).Set(float64(stats.Idle))
		c.dbMaxOpen.WithLabelValues(c.service, entry.Schema).Set(float64(stats.MaxOpenConnections))
	}
	families, err := c.registry.Gather()
	if err != nil {
		return "", fmt.Errorf("采集 Prometheus 指标失败: %w", err)
	}
	var buf bytes.Buffer
	enc := expfmt.NewEncoder(&buf, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, mf := range families {
		if err := enc.Encode(mf); err != nil {
			return "", fmt.Errorf("编码 Prometheus 指标失败: %w", err)
		}
	}
	uptime := time.Since(c.started).Seconds()
	fmt.Fprintf(&buf, "# TYPE wattharbor_service_info gauge\nwattharbor_service_info{service=%q} 1\n", c.service)
	fmt.Fprintf(&buf, "# TYPE wattharbor_build_info gauge\nwattharbor_build_info{service=%q,runtime=\"go\",version=%q} 1\n", c.service, c.version)
	fmt.Fprintf(&buf, "# TYPE wattharbor_uptime_seconds counter\nwattharbor_uptime_seconds{service=%q} %.6f\n", c.service, uptime)
	if extra != "" {
		buf.WriteString(extra)
	}
	return buf.String(), nil
}

// Handler 返回标准 net/http 的 /metrics 响应处理器；可传入动态附加指标生成器（如 Gateway TCP 连接指标）。
func (c *Collector) Handler(extraFn func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		extra := ""
		if extraFn != nil {
			extra = extraFn()
		}
		text, err := c.Render(extra)
		if err != nil {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", ContentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(text))
	}
}
