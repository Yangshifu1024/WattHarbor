// Package internalapi 负责受控内网装配面（/api/v1/internal/*），与 management、user 互不引用。
package internalapi

import (
	"cmp"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"

	"wattharbor/internal/domain/alert"
	"wattharbor/internal/domain/charging"
	"wattharbor/internal/domain/payment"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/scheduler"
	"wattharbor/internal/platform/serviceclient"
)

// Dependencies 描述受控内网装配面所需的运行期依赖。
type Dependencies struct {
	DB              *sql.DB
	Stream          *goredis.Client
	Gateway         *serviceclient.Client
	Scanners        *diagnostics.Scanners
	AutoStop        *charging.AutoStop
	AlertSync       *alert.Sync
	PaymentProvider *paychannel.Provider
	RefundWorker    *refund.Worker
	Scheduler       *scheduler.Scheduler
	AppID           string
}

// Service 封装受控内网处理器的共享依赖。
type Service struct {
	db              *sql.DB
	stream          *goredis.Client
	gateway         *serviceclient.Client
	scanners        *diagnostics.Scanners
	autoStop        *charging.AutoStop
	alertSync       *alert.Sync
	paymentProvider *paychannel.Provider
	refundWorker    *refund.Worker
	scheduler       *scheduler.Scheduler
	appID           string
}

// NewService 初始化受控内网装配面服务实例。
func NewService(deps Dependencies) *Service {
	rw := deps.RefundWorker
	if rw == nil && deps.DB != nil {
		rw = refund.NewWorker(deps.DB, deps.PaymentProvider)
	}
	scanners := deps.Scanners
	if scanners == nil {
		scanners = diagnostics.NewScanners()
	}
	autoStop := deps.AutoStop
	if autoStop == nil && deps.DB != nil {
		autoStop = charging.NewAutoStop(deps.DB, deps.Gateway, nil)
	}
	alertSync := deps.AlertSync
	if alertSync == nil && deps.DB != nil {
		alertSync = alert.New(deps.DB, deps.Gateway)
	}
	sched := deps.Scheduler
	if sched == nil {
		sched = scheduler.New(deps.DB, nil)
	}
	return &Service{
		db:              deps.DB,
		stream:          deps.Stream,
		gateway:         deps.Gateway,
		scanners:        scanners,
		autoStop:        autoStop,
		alertSync:       alertSync,
		paymentProvider: deps.PaymentProvider,
		refundWorker:    rw,
		scheduler:       sched,
		appID:           deps.AppID,
	}
}

// RegisterInternalRoutes 在受控内网路由器上注册受服务令牌保护的内部接口。
// 未传入 Service 时仅暴露 /ping 探活骨架；传入完整 Service 后挂载全量内网业务、运维及支付退款调度路由。
func RegisterInternalRoutes(route *routing.Router, expectedToken [32]byte, svcs ...*Service) {
	// 统一为受控内网路由施加服务令牌校验与默认 16 KiB 请求体上限，大载荷接口单独放宽。
	internal := route.Prefix("/api/v1/internal").
		Middleware(httpx.LaravelServiceTokenMiddleware{
			Expected: expectedToken,
		}).
		Limits(web.Limits{Body: 16 << 10})
	internal.Get("/ping", func(r *web.Request) *web.Response {
		return httpx.OK(r, map[string]string{
			"surface": "central-internal",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]

	// 在线刷卡与设备余额检查。
	internal.Get("/cards/balance", svc.handleCardsBalance)
	internal.Post("/cards/swipe", svc.handleCardsSwipe)

	// 充电订单启停授权、回执、计费与自动停机（静态段注册在参数段之前）。
	internal.Get("/charge-orders/paid-starts", svc.handlePaidStarts)
	internal.Post("/charge-orders/auto-stop", svc.handleAutoStopDispatch)
	internal.Get("/charge-orders/{order_no}/start-authorization", svc.handleStartAuthorization)
	internal.Get("/charge-orders/{order_no}/stop-authorization", svc.handleStopAuthorization)
	internal.Post("/charge-orders/{order_no}/start-result", svc.handleStartResult)
	internal.Post("/charge-orders/{order_no}/end-result", svc.handleEndResult).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	internal.Post("/billing/dispatch", svc.handleBillingDispatch)

	// 设备告警同步与内部运维诊断。
	internal.Post("/device-alerts/sync", svc.handleDeviceAlertsSync)
	internal.Get("/diagnostics", svc.handleDiagnostics)
	internal.Get("/worker/ops/streams", svc.handleWorkerStreams)

	if svc.paymentProvider != nil && svc.paymentProvider.IsSimulation() {
		internal.Post("/payments/simulate-success", svc.handleSimulatePaymentSuccess)
	}
	internal.Post("/refunds/dispatch", svc.handleRefundsDispatch)

	// 受控定时任务状态查询与手动触发。
	internal.Get("/scheduled-tasks/{task_code}/last-run", svc.handleScheduledTaskLastRun)
	internal.Post("/scheduled-tasks/{task_code}/trigger", svc.handleScheduledTaskTrigger)
}

// simulatePaymentRequest 描述内网模拟支付到账请求参数。
type simulatePaymentRequest struct {
	MerchantOrderNo string `json:"merchant_order_no"`
}

// Rules 声明模拟支付到账请求的字段校验规则。
func (req *simulatePaymentRequest) Rules() validation.Rules {
	return validation.For(req,
		rule.Field(&req.MerchantOrderNo, rule.Required, rule.Max(64)),
	)
}

func (s *Service) handleSimulatePaymentSuccess(r *web.Request) *web.Response {
	in, err := httpx.ValidateStrict[simulatePaymentRequest](r, 16<<10, false)
	if err != nil {
		return web.Fail(err)
	}
	if s.db == nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "payment intent unavailable"))
	}

	intent, err := payment.FindSimulationIntent(r.Context(), s.db, in.MerchantOrderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(httpx.NewError(http.StatusNotFound, 1004, "payment intent not found"))
	}
	if err != nil {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "payment intent unavailable"))
	}
	if intent.Provider.Valid && intent.Provider.String != "simulation" {
		return web.Fail(httpx.NewError(http.StatusConflict, 3001, "simulation payment conflict"))
	}
	if len(intent.OpenID) == 0 {
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "simulation persistence unavailable"))
	}
	simAppID := cmp.Or(strings.TrimSpace(s.appID), "local-simulation")

	reply, err := payment.ApplyVerifiedPayment(r.Context(), s.db, paychannel.VerifiedPayment{
		Provider:    "simulation",
		Merchant:    "local-simulation",
		App:         simAppID,
		OrderNo:     in.MerchantOrderNo,
		Transaction: "SIMTX" + intent.IntentID,
		OpenID:      string(intent.OpenID),
		Cents:       intent.Cents,
		At:          time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, payment.ErrConflict) {
			return web.Fail(httpx.NewError(http.StatusConflict, 3001, "simulation payment conflict"))
		}
		slog.Warn("模拟支付到账失败", "error", err)
		return web.Fail(httpx.NewError(http.StatusServiceUnavailable, 5001, "simulation persistence unavailable"))
	}
	return httpx.OK(r, reply)
}

func (s *Service) handleRefundsDispatch(r *web.Request) *web.Response {
	if s.refundWorker == nil {
		return httpx.OK(r, map[string]any{
			"processed": 0,
			"enabled":   false,
		})
	}
	processed, err := s.refundWorker.Batch(r.Context())
	if err != nil {
		slog.Warn("退款批次等待重试", "error", err)
		return web.Fail(httpx.NewErrorWithData(http.StatusServiceUnavailable, 5003, "refund dispatch incomplete; retry scheduled", map[string]any{
			"processed": processed,
		}))
	}
	return httpx.OK(r, map[string]any{
		"processed": processed,
		"enabled":   s.refundWorker.Enabled(),
	})
}
