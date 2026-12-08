package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	goredis "github.com/redis/go-redis/v9"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/app/central"
	"wattharbor/internal/app/management"
	"wattharbor/internal/app/user"
	"wattharbor/internal/core/alerts"
	"wattharbor/internal/core/cardswipe"
	"wattharbor/internal/core/charging"
	"wattharbor/internal/core/exports"
	"wattharbor/internal/core/identity"
	"wattharbor/internal/core/jwt"
	"wattharbor/internal/core/outbox"
	"wattharbor/internal/core/paymentchannel"
	"wattharbor/internal/core/refunds"
	"wattharbor/internal/core/schedule"
	"wattharbor/internal/core/wechat"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/metrics"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/redis"
	"wattharbor/internal/platform/serviceclient"
	"wattharbor/internal/platform/webstatic"
)

// CentralConfig 描述 Central 服务启动所需的环境变量、密钥与运行模式配置。
type CentralConfig struct {
	// PublicAddr 为公开 HTTP 监听地址（默认 0.0.0.0:8080）。
	PublicAddr string
	// InternalAddr 为受控内网 HTTP 监听地址（默认 127.0.0.1:8081）。
	InternalAddr string
	// DatabaseURL 为 central_db 或生产单库连接串。
	DatabaseURL string
	// WorkerURL 为可选的 worker_db 连接串。
	WorkerURL string
	// MySQLCAPath 为 MySQL CA 证书路径。
	MySQLCAPath string
	// DBMaxOpenConns 为单个数据库连接池最大连接数。
	DBMaxOpenConns int
	// RedisCacheURL 为会话与缓存 Redis 连接串。
	RedisCacheURL string
	// RedisStreamURL 为可选的 Outbox Stream Redis 连接串。
	RedisStreamURL string
	// JWTSecret 为用户与管理员共享的 HS256 签名密钥。
	JWTSecret string
	// ServiceToken 为与 Gateway 约定的内网服务令牌。
	ServiceToken string
	// GatewayRemoteURL 为可选的受控 Gateway 内部 HTTP 地址。
	GatewayRemoteURL string
	// LoginMode 控制用户登录渠道（wechat 或 development）。
	LoginMode string
	// PaymentMode 控制支付渠道模式（disabled、simulation 或 wechat）。
	PaymentMode string
	// WechatAppID 与 WechatSecret 为微信小程序登录凭据。
	WechatAppID  string
	WechatSecret string
	// WechatPayment 为微信直连支付商户配置。
	WechatPayment paymentchannel.WechatConfig
	// ExportDir 为后台异步/同步导出产物根目录，空值回退至系统临时目录。
	ExportDir string
	// WebRoot 为内置前端静态资源目录（包含 admin/ 与 h5/ 子目录）。
	WebRoot string
	// AdminTrustedProxies 为逗号分隔的受可信代理 IP 或 CIDR 列表。
	AdminTrustedProxies string
	// AdminBootstrapUser 与 AdminBootstrapPassword 为空库初始化管理员账号。
	AdminBootstrapUser     string
	AdminBootstrapPassword string
	// AutoStopClock 为可选的自动停机扫描测试时钟；为空时使用 time.Now。
	AutoStopClock func() time.Time
	// Version 为当前二进制版本号，写入指标与日志。
	Version string
}

// DefaultCentralConfigFromEnv 从当前进程环境变量加载 Central 配置并应用安全默认值。
func DefaultCentralConfigFromEnv(version string) CentralConfig {
	publicAddr := firstNonEmpty(os.Getenv("APP_HTTP_ADDR"), "0.0.0.0:8080")
	internalAddr := firstNonEmpty(os.Getenv("CENTRAL_INTERNAL_ADDR"), "127.0.0.1:8081")
	maxConns := 20
	if raw := os.Getenv("DB_MAX_OPEN_CONNS"); raw != "" {
		var parsed int
		if _, err := fmt.Sscanf(raw, "%d", &parsed); err == nil && parsed > 0 {
			maxConns = parsed
		}
	}
	return CentralConfig{
		PublicAddr:       publicAddr,
		InternalAddr:     internalAddr,
		DatabaseURL:      os.Getenv("DATABASE_URL_CENTRAL"),
		WorkerURL:        os.Getenv("DATABASE_URL_WORKER"),
		MySQLCAPath:      os.Getenv("MYSQL_CA_PATH"),
		DBMaxOpenConns:   maxConns,
		RedisCacheURL:    os.Getenv("REDIS_CACHE_URL"),
		RedisStreamURL:   os.Getenv("REDIS_STREAM_URL"),
		JWTSecret:        os.Getenv("JWT_SECRET"),
		ServiceToken:     os.Getenv("SERVICE_TOKEN"),
		GatewayRemoteURL: os.Getenv("GATEWAY_REMOTE_URL"),
		LoginMode:        firstNonEmpty(os.Getenv("LOGIN_MODE"), "wechat"),
		PaymentMode:      firstNonEmpty(os.Getenv("PAYMENT_MODE"), "disabled"),
		WechatAppID:      os.Getenv("WECHAT_APPID"),
		WechatSecret:     os.Getenv("WECHAT_SECRET"),
		WechatPayment: paymentchannel.WechatConfig{
			MerchantID:     os.Getenv("WECHAT_MCH_ID"),
			CertSerial:     os.Getenv("WECHAT_CERT_SERIAL"),
			APIv3Key:       os.Getenv("WECHAT_APIV3_KEY"),
			PrivateKeyPath: os.Getenv("WECHAT_PRIVATE_KEY_PATH"),
			NotifyURL:      os.Getenv("WECHAT_NOTIFY_URL"),
		},
		ExportDir:              os.Getenv("EXPORT_DIR"),
		WebRoot:                os.Getenv("WEB_ROOT"),
		AdminTrustedProxies:    os.Getenv("ADMIN_TRUSTED_PROXIES"),
		AdminBootstrapUser:     os.Getenv("ADMIN_BOOTSTRAP_USER"),
		AdminBootstrapPassword: os.Getenv("ADMIN_BOOTSTRAP_PASSWORD"),
		Version:                version,
	}
}

// CentralDeps 定义构建 Central 公开与内网两套独立 Laravel Go 应用所需的运行期依赖。
type CentralDeps struct {
	// PublicAddr 与 InternalAddr 用于核对双端口隔离配置不可重合。
	PublicAddr   string
	InternalAddr string
	// ServiceToken 为内部路由 X-Service-Token 明文，构建期会立即转为 SHA-256 摘要。
	ServiceToken string
	// Metrics 为两套路由器共用的 Prometheus 指标收集器。
	Metrics *metrics.Collector
	// Management、User 与 Central 为三套互不引用的装配面服务；为空时仅保留 /ping 骨架。
	Management *management.Service
	User       *user.Service
	Central    *central.Service
	// WebRoot 为可选的静态 SPA 目录（公开端口提供 `/`, `/admin/*`, `/h5/*`）。
	WebRoot string
	// ReadyCheck 为 /health/ready 的实际探测回调；为 nil 时仅检查 Stopping 与 SyncReady 标志。
	ReadyCheck func(ctx context.Context) error
	// SyncReady 在连接 Gateway 时要求首次设备订单同步成功后才放行 /health/ready。
	SyncReady *atomic.Bool
	// Stopping 在收到停机信号后置为 true，使就绪检查立即返回 503。
	Stopping *atomic.Bool
	// Env 为可选配置环境注入（离线测试传入 config.NewEnv，生产留 nil）。
	Env *config.Env
}

// CentralApps 持有分别面向公网与受控内网的两套独立 Laravel Go 应用实例。
type CentralApps struct {
	// Public 为公开端口 HTTP 处理器（不含 /metrics 与 /api/v1/internal/*）。
	Public *laravel.App
	// Internal 为受控内网端口 HTTP 处理器（暴露 /metrics 与服务令牌保护的内部接口）。
	Internal *laravel.App
}

// Close 释放两套 Laravel Go 应用持有的内部资源。
func (a *CentralApps) Close() error {
	var errPub, errInt error
	if a.Public != nil {
		errPub = a.Public.Close()
	}
	if a.Internal != nil {
		errInt = a.Internal.Close()
	}
	return errors.Join(errPub, errInt)
}

// BuildCentralApps 使用 Laravel Go 分别构造 Central 的公开与受控内网应用。
// 强制校验 PublicAddr != InternalAddr 与非空 ServiceToken，防止指标或内部接口意外暴露至公开端口。
func BuildCentralApps(deps CentralDeps) (*CentralApps, error) {
	pubAddr, err := NormalizeListenAddr(deps.PublicAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 公开端口配置错误: %w", err)
	}
	intAddr, err := NormalizeListenAddr(deps.InternalAddr)
	if err != nil {
		return nil, fmt.Errorf("Central 内网端口配置错误: %w", err)
	}
	if pubAddr == intAddr {
		return nil, errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if deps.ServiceToken == "" {
		return nil, errors.New("必须提供非空 SERVICE_TOKEN")
	}
	if deps.Metrics == nil {
		return nil, errors.New("Metrics 收集器不能为空")
	}

	tokenDigest := httpapi.TokenDigest(deps.ServiceToken)
	readyCheck := deps.ReadyCheck
	if deps.SyncReady != nil {
		baseCheck := readyCheck
		syncReady := deps.SyncReady
		readyCheck = func(ctx context.Context) error {
			if !syncReady.Load() {
				return errors.New("sync not ready")
			}
			if baseCheck != nil {
				return baseCheck(ctx)
			}
			return nil
		}
	}
	healthCheck := registerHealthRoutes(deps.Stopping, readyCheck)

	var mgmtSvc []*management.Service
	if deps.Management != nil {
		mgmtSvc = []*management.Service{deps.Management}
	}
	var userSvc []*user.Service
	if deps.User != nil {
		userSvc = []*user.Service{deps.User}
	}
	var centralSvc []*central.Service
	if deps.Central != nil {
		centralSvc = []*central.Service{deps.Central}
	}

	publicApp, err := newBareLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		webstatic.RegisterRoutes(route, deps.WebRoot)
		management.RegisterRoutes(route, mgmtSvc...)
		user.RegisterRoutes(route, userSvc...)
	})
	if err != nil {
		return nil, fmt.Errorf("构造 Central 公开应用失败: %w", err)
	}

	internalApp, err := newBareLaravelApp(deps.Env, deps.Metrics, func(route *routing.Router, _ *config.Config) {
		healthCheck(route)
		route.Handle("/metrics", deps.Metrics.Handler(nil))
		central.RegisterInternalRoutes(route, tokenDigest, centralSvc...)
	})
	if err != nil {
		_ = publicApp.Close()
		return nil, fmt.Errorf("构造 Central 内网应用失败: %w", err)
	}

	return &CentralApps{
		Public:   publicApp,
		Internal: internalApp,
	}, nil
}

func newBareLaravelApp(env *config.Env, collector *metrics.Collector, register func(route *routing.Router, cfg *config.Config)) (*laravel.App, error) {
	if env == nil {
		env = config.NewEnv(map[string]string{
			"APP_ENV":     firstNonEmpty(os.Getenv("APP_ENV"), "production"),
			"APP_KEY":     firstNonEmpty(os.Getenv("APP_KEY"), "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
			"LOG_CHANNEL": "stderr",
		})
	}
	return laravel.New(laravel.Options{
		Env: env,
		Routes: laravel.Routes{
			Bare: register,
		},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Append(
				httpapi.LaravelRequestIDMiddleware{},
				httpapi.LaravelMethodNotAllowedMiddleware{},
				metrics.LaravelMiddleware{Collector: collector},
			)
		},
	})
}

func registerHealthRoutes(stopping *atomic.Bool, readyCheck func(ctx context.Context) error) func(route *routing.Router) {
	return func(route *routing.Router) {
		route.Get("/health/live", func(_ *web.Request) *web.Response {
			return web.Text("ok").WithStatus(http.StatusOK)
		})
		route.Get("/health/ready", func(r *web.Request) *web.Response {
			if stopping != nil && stopping.Load() {
				return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
			}
			if readyCheck != nil {
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				if err := readyCheck(ctx); err != nil {
					return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
				}
			}
			if stopping != nil && stopping.Load() {
				return web.Text("degraded").WithStatus(http.StatusServiceUnavailable)
			}
			return web.Text("ok").WithStatus(http.StatusOK)
		})
	}
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, entry := range strings.Split(trimmed, ",") {
		item := strings.TrimSpace(entry)
		if item == "" {
			continue
		}
		if p, err := netip.ParsePrefix(item); err == nil {
			out = append(out, p)
			continue
		}
		if addr, err := netip.ParseAddr(item); err == nil {
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		return nil, fmt.Errorf("ADMIN_TRUSTED_PROXIES 中的 IP 或网段无效: %s", item)
	}
	return out, nil
}

// RunCentral 初始化连接池、安全组件、三套业务装配面与后台 Worker，启动公开/内网双 HTTP 服务并有序停机。
func RunCentral(ctx context.Context, cfg CentralConfig) error {
	pubAddr, err := NormalizeListenAddr(cfg.PublicAddr)
	if err != nil {
		return err
	}
	intAddr, err := NormalizeListenAddr(cfg.InternalAddr)
	if err != nil {
		return err
	}
	if pubAddr == intAddr {
		return errors.New("Central 公开和内网 HTTP 需要独立监听地址")
	}
	if cfg.DatabaseURL == "" || cfg.RedisCacheURL == "" || cfg.ServiceToken == "" || cfg.JWTSecret == "" {
		return errors.New("缺少 DATABASE_URL_CENTRAL、REDIS_CACHE_URL、JWT_SECRET 或 SERVICE_TOKEN")
	}
	if err := webstatic.ValidateRoot(cfg.WebRoot); err != nil {
		return err
	}

	trustedNets, err := parseTrustedProxies(cfg.AdminTrustedProxies)
	if err != nil {
		return err
	}
	jwtSvc, err := jwt.New(cfg.JWTSecret)
	if err != nil {
		return err
	}
	loginMode := wechat.LoginMode(strings.ToLower(strings.TrimSpace(firstNonEmpty(cfg.LoginMode, string(wechat.LoginModeWechat)))))
	loginChannel, err := wechat.NewLoginChannel(loginMode, cfg.WechatAppID, cfg.WechatSecret)
	if err != nil {
		return err
	}

	var gatewayClient *serviceclient.Client
	var syncReady *atomic.Bool
	if gwURL := strings.TrimSpace(cfg.GatewayRemoteURL); gwURL != "" {
		gatewayClient, err = serviceclient.New(gwURL, cfg.ServiceToken)
		if err != nil {
			return fmt.Errorf("初始化 Gateway 客户端失败: %w", err)
		}
		syncReady = &atomic.Bool{}
	}

	limits := mysql.DefaultPoolLimits()
	if cfg.DBMaxOpenConns > 0 {
		limits.MaxConnections = cfg.DBMaxOpenConns
	}
	db, err := mysql.Connect(ctx, cfg.DatabaseURL, cfg.MySQLCAPath, limits, mysql.IsolationRepeatableRead)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	unified := cfg.WorkerURL != "" && cfg.WorkerURL == cfg.DatabaseURL
	var dedicatedWorkerDB *sql.DB
	if cfg.WorkerURL != "" && !unified {
		dedicatedWorkerDB, err = mysql.Connect(ctx, cfg.WorkerURL, cfg.MySQLCAPath, limits, mysql.IsolationReadCommitted)
		if err != nil {
			return fmt.Errorf("连接定时任务数据库失败: %w", err)
		}
		defer func() { _ = dedicatedWorkerDB.Close() }()
	}
	schedulerDB := dedicatedWorkerDB
	if schedulerDB == nil && unified {
		schedulerDB = db
	}

	cache, err := redis.Connect(ctx, cfg.RedisCacheURL)
	if err != nil {
		return err
	}
	defer func() { _ = cache.Close() }()

	var stream *goredis.Client
	if cfg.RedisStreamURL != "" {
		stream, err = redis.Connect(ctx, cfg.RedisStreamURL)
		if err != nil {
			return fmt.Errorf("连接业务事件流失败: %w", err)
		}
		defer func() { _ = stream.Close() }()
		if err := outbox.QueueUser.Validate(ctx, db); err != nil {
			return err
		}
		if err := outbox.QueueAdmin.Validate(ctx, db); err != nil {
			return err
		}
	}

	payMode := paymentchannel.Mode(strings.ToLower(strings.TrimSpace(firstNonEmpty(cfg.PaymentMode, string(paymentchannel.ModeDisabled)))))
	paymentProvider, err := paymentchannel.OpenProvider(ctx, payMode, cfg.WechatAppID, cfg.WechatPayment)
	if err != nil {
		return err
	}

	passwords := identity.NewPasswords()
	if err := identity.BootstrapAdmin(ctx, db, passwords, cfg.AdminBootstrapUser, cfg.AdminBootstrapPassword); err != nil {
		return fmt.Errorf("初始化后台账号失败: %w", err)
	}

	schema := "central_db"
	if unified {
		schema = "wattharbor"
	}
	pools := []metrics.SchemaPool{{Schema: schema, DB: db}}
	if dedicatedWorkerDB != nil {
		pools = append(pools, metrics.SchemaPool{Schema: "worker_db", DB: dedicatedWorkerDB})
	}
	collector, err := metrics.New("central", cfg.Version, pools)
	if err != nil {
		return err
	}

	scanners := diagnostics.NewScanners()
	exportDir := exports.NewDirectory(cfg.ExportDir)
	refundWorker := refunds.NewWorker(db, paymentProvider)
	autoStop := charging.NewAutoStop(db, gatewayClient, cfg.AutoStopClock)
	alertSync := alerts.New(db, gatewayClient)
	scheduler := schedule.New(schedulerDB, nil)

	mgmtSvc, err := management.NewService(management.Dependencies{
		DB:           db,
		Cache:        cache,
		JWT:          jwtSvc,
		Passwords:    passwords,
		TrustedNets:  trustedNets,
		Gateway:      gatewayClient,
		Scanners:     scanners,
		ExportDir:    exportDir,
		ServiceToken: cfg.ServiceToken,
	})
	if err != nil {
		return err
	}
	userSvc, err := user.NewService(user.Dependencies{
		DB:              db,
		Cache:           cache,
		JWT:             jwtSvc,
		LoginChannel:    loginChannel,
		Gateway:         gatewayClient,
		PaymentProvider: paymentProvider,
		AppID:           cfg.WechatAppID,
	})
	if err != nil {
		return err
	}
	centralSvc := central.NewService(central.Dependencies{
		DB:              db,
		Stream:          stream,
		Gateway:         gatewayClient,
		Scanners:        scanners,
		AutoStop:        autoStop,
		AlertSync:       alertSync,
		PaymentProvider: paymentProvider,
		RefundWorker:    refundWorker,
		Scheduler:       scheduler,
		AppID:           cfg.WechatAppID,
	})

	var stopping atomic.Bool
	apps, err := BuildCentralApps(CentralDeps{
		PublicAddr:   pubAddr,
		InternalAddr: intAddr,
		ServiceToken: cfg.ServiceToken,
		Metrics:      collector,
		Management:   mgmtSvc,
		User:         userSvc,
		Central:      centralSvc,
		WebRoot:      cfg.WebRoot,
		SyncReady:    syncReady,
		Stopping:     &stopping,
		ReadyCheck: func(checkCtx context.Context) error {
			if err := mysql.Ping(checkCtx, db); err != nil {
				return err
			}
			if dedicatedWorkerDB != nil {
				if err := mysql.Ping(checkCtx, dedicatedWorkerDB); err != nil {
					return err
				}
			}
			if err := redis.Ping(checkCtx, cache); err != nil {
				return err
			}
			if stream != nil {
				if err := redis.Ping(checkCtx, stream); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	defer func() { _ = apps.Close() }()

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	var workerWG sync.WaitGroup
	launchWorker := func(fn func()) {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			fn()
		}()
	}

	if stream != nil {
		launchWorker(func() { outbox.Run(workerCtx, db, outbox.QueueUser, stream, scanners) })
		launchWorker(func() { outbox.Run(workerCtx, db, outbox.QueueAdmin, stream, scanners) })
	}
	if gatewayClient != nil && syncReady != nil {
		launchWorker(func() { alertSync.Run(workerCtx, scanners) })
		launchWorker(func() { autoStop.Run(workerCtx, scanners) })
		launchWorker(func() { cardswipe.RunWorker(workerCtx, db, gatewayClient, scanners) })
		launchWorker(func() { charging.RunSync(workerCtx, db, gatewayClient, syncReady, scanners) })
	}
	launchWorker(func() { charging.RunBilling(workerCtx, db, scanners) })
	launchWorker(func() { exports.RunCleanup(workerCtx, db, exportDir, scanners) })
	if schedulerDB != nil {
		launchWorker(func() { scheduler.Run(workerCtx, scanners) })
	}
	if refundWorker.Enabled() {
		launchWorker(func() { refundWorker.Run(workerCtx, scanners) })
	}

	pubSrv := &http.Server{Addr: pubAddr, Handler: apps.Public, ReadHeaderTimeout: 10 * time.Second}
	intSrv := &http.Server{Addr: intAddr, Handler: apps.Internal, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("Central 开始监听", "http", pubAddr, "internal", intAddr)
	runErr := serveDualHTTP(ctx, &stopping, cancelWorkers, pubSrv, intSrv)
	cancelWorkers()
	workerWG.Wait()
	return runErr
}

func serveDualHTTP(ctx context.Context, stopping *atomic.Bool, onStop func(), servers ...*http.Server) error {
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func(s *http.Server) {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			} else {
				errCh <- nil
			}
		}(srv)
	}

	var runErr error
	select {
	case <-sigCtx.Done():
	case err := <-errCh:
		runErr = err
	}

	stopping.Store(true)
	if onStop != nil {
		onStop()
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			if err := s.Shutdown(shutCtx); err != nil && runErr == nil {
				runErr = err
			}
		}(srv)
	}
	wg.Wait()
	return runErr
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
