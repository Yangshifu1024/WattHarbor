// Package central 负责受控内网装配面（/api/v1/internal/*），与 management、user 互不引用。
package central

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/core/alerts"
	"wattharbor/internal/core/charging"
	"wattharbor/internal/core/paymentchannel"
	"wattharbor/internal/core/payments"
	"wattharbor/internal/core/refunds"
	"wattharbor/internal/core/schedule"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpapi"
	"wattharbor/internal/platform/serviceclient"
)

// Dependencies 描述受控内网装配面所需的运行期依赖。
type Dependencies struct {
	DB              *sql.DB
	Stream          *goredis.Client
	Gateway         *serviceclient.Client
	Scanners        *diagnostics.Scanners
	AutoStop        *charging.AutoStop
	AlertSync       *alerts.Sync
	PaymentProvider *paymentchannel.Provider
	RefundWorker    *refunds.Worker
	Scheduler       *schedule.Scheduler
	AppID           string
}

// Service 封装受控内网处理器的共享依赖。
type Service struct {
	db              *sql.DB
	stream          *goredis.Client
	gateway         *serviceclient.Client
	scanners        *diagnostics.Scanners
	autoStop        *charging.AutoStop
	alertSync       *alerts.Sync
	paymentProvider *paymentchannel.Provider
	refundWorker    *refunds.Worker
	scheduler       *schedule.Scheduler
	appID           string
}

// NewService 初始化受控内网装配面服务实例。
func NewService(deps Dependencies) *Service {
	rw := deps.RefundWorker
	if rw == nil && deps.DB != nil {
		rw = refunds.NewWorker(deps.DB, deps.PaymentProvider)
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
		alertSync = alerts.New(deps.DB, deps.Gateway)
	}
	scheduler := deps.Scheduler
	if scheduler == nil {
		scheduler = schedule.New(deps.DB, nil)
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
		scheduler:       scheduler,
		appID:           deps.AppID,
	}
}

// RegisterInternalRoutes 在受控内网路由器上注册受服务令牌保护的内部接口。
// 未传入 Service 时仅暴露 /ping 探活骨架；传入完整 Service 后挂载全量内网业务、运维及支付退款调度路由。
func RegisterInternalRoutes(route *routing.Router, expectedToken [32]byte, svcs ...*Service) {
	internal := route.Prefix("/api/v1/internal").Middleware(httpapi.LaravelServiceTokenMiddleware{
		Expected: expectedToken,
	})
	internal.Get("/ping", func(r *web.Request) *web.Response {
		return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "central-internal",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]

	// 在线刷卡与设备余额检查。
	internal.Get("/cards/balance", svc.handleCardsBalance)
	internal.Post("/cards/swipe", svc.handleCardsSwipe).Limits(web.Limits{Body: 16 << 10})

	// 充电订单启停授权、回执、计费与自动停机（静态段注册在参数段之前）。
	internal.Get("/charge-orders/paid-starts", svc.handlePaidStarts)
	internal.Post("/charge-orders/auto-stop", svc.handleAutoStopDispatch)
	internal.Get("/charge-orders/{order_no}/start-authorization", svc.handleStartAuthorization)
	internal.Get("/charge-orders/{order_no}/stop-authorization", svc.handleStopAuthorization)
	internal.Post("/charge-orders/{order_no}/start-result", svc.handleStartResult).Limits(web.Limits{Body: 16 << 10})
	internal.Post("/charge-orders/{order_no}/end-result", svc.handleEndResult)
	internal.Post("/billing/dispatch", svc.handleBillingDispatch)

	// 设备告警同步与内部运维诊断。
	internal.Post("/device-alerts/sync", svc.handleDeviceAlertsSync)
	internal.Get("/diagnostics", svc.handleDiagnostics)
	internal.Get("/worker/ops/streams", svc.handleWorkerStreams)

	if svc.paymentProvider != nil && svc.paymentProvider.IsSimulation() {
		internal.Post("/payments/simulate-success", svc.handleSimulatePaymentSuccess).Limits(web.Limits{Body: 16 << 10})
	}
	internal.Post("/refunds/dispatch", svc.handleRefundsDispatch)

	// 受控定时任务状态查询与手动触发。
	internal.Get("/scheduled-tasks/{task_code}/last-run", svc.handleScheduledTaskLastRun)
	internal.Post("/scheduled-tasks/{task_code}/trigger", svc.handleScheduledTaskTrigger).Limits(web.Limits{Body: 16 << 10})
}

func (s *Service) handleSimulatePaymentSuccess(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "payment intent unavailable", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Request.Body, (16<<10)+1))
	if err != nil || len(raw) > (16<<10) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid simulation request", nil)
	}
	var in struct {
		MerchantOrderNo string `json:"merchant_order_no"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || len(in.MerchantOrderNo) < 1 || len(in.MerchantOrderNo) > 64 {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid simulation request", nil)
	}

	var intentID string
	var openidBytes []byte
	var cents int64
	var providerName sql.NullString
	err = s.db.QueryRowContext(
		r.Context(),
		`SELECT i.intent_id, i.openid, i.total_cents - i.discount_cents,
		 JSON_UNQUOTE(JSON_EXTRACT(p.params_json, '$.provider'))
		 FROM charge_payment_intent i LEFT JOIN charge_prepay p ON p.payment_order_id = i.payment_order_id
		 WHERE i.merchant_order_no = ?`,
		in.MerchantOrderNo,
	).Scan(&intentID, &openidBytes, &cents, &providerName)
	if errors.Is(err, sql.ErrNoRows) {
		return httpapi.WebRespond(reqID, http.StatusNotFound, 1004, "payment intent not found", nil)
	}
	if err != nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "payment intent unavailable", nil)
	}
	if providerName.Valid && providerName.String != "simulation" {
		return httpapi.WebRespond(reqID, http.StatusConflict, 3001, "simulation payment conflict", nil)
	}
	if s.appID == "" || len(openidBytes) == 0 {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable", nil)
	}

	reply, err := payments.ApplyVerifiedPayment(r.Context(), s.db, paymentchannel.VerifiedPayment{
		Provider:    "simulation",
		Merchant:    "local-simulation",
		App:         s.appID,
		OrderNo:     in.MerchantOrderNo,
		Transaction: "SIMTX" + intentID,
		OpenID:      string(openidBytes),
		Cents:       cents,
		At:          time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, payments.ErrConflict) {
			return httpapi.WebRespond(reqID, http.StatusConflict, 3001, "simulation payment conflict", nil)
		}
		slog.Warn("模拟支付到账失败", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "simulation persistence unavailable", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", reply)
}

func (s *Service) handleRefundsDispatch(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.refundWorker == nil {
		return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]any{
			"processed": 0,
			"enabled":   false,
		})
	}
	processed, err := s.refundWorker.Batch(r.Context())
	if err != nil {
		slog.Warn("退款批次等待重试", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "refund dispatch incomplete; retry scheduled", map[string]any{
			"processed": processed,
		})
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]any{
		"processed": processed,
		"enabled":   s.refundWorker.Enabled(),
	})
}
