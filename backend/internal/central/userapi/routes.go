package userapi

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpx"
)

// RegisterRoutes 在公开路由器上注册 C 端用户 API 路由。
// 当 svc 为 nil（仅最小冒烟启动）时，只保留 /ping 探活接口；传入完整 Service 后挂载全量 C 端接口。
func RegisterRoutes(route *routing.Router, svcs ...*Service) {
	u := route.Prefix("/api/v1/user")
	u.Get("/ping", func(r *web.Request) *web.Response {
		return httpx.WebRespond(httpx.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "user",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]

	// 统一为业务路由设置 16 KiB 默认请求体上限；特殊接口按实际载荷单独覆盖。
	api := u.Limits(web.Limits{Body: 16 << 10})
	// /profile 与 /charge/stop 保留历史英文认证错误提示，其余登录态接口统一使用中文认证提示。
	authEn := api.Middleware(UserAuthMiddleware{Service: svc, EnglishErrors: true})
	auth := api.Middleware(UserAuthMiddleware{Service: svc})

	// 公开认证、运行模式、站点与扫码报价接口（无需登录）。
	api.Get("/runtime", svc.handleRuntimeConfig)
	api.Post("/auth/login", svc.handleAuthLogin)
	api.Post("/auth/refresh", svc.handleAuthRefresh)
	api.Post("/auth/logout", svc.handleAuthLogout)
	api.Get("/station/nearby", svc.handleStationsNearby)
	api.Get("/station/{id}", svc.handleStationDetail)
	api.Get("/announcement/list", svc.handleAnnouncementsList)
	api.Post("/scan/resolve", svc.handleScanResolve).Limits(web.Limits{Body: 8 << 10})
	api.Post("/scan/port", svc.handleScanPort).Limits(web.Limits{Body: 8 << 10})
	api.Post("/scan/offers", svc.handleScanOffers).Limits(web.Limits{Body: 8 << 10})

	// 保留英文认证错误契约的用户档案与停机接口（/charge/stop 先于参数路由注册）。
	authEn.Get("/profile", svc.handleProfileGet)
	authEn.Post("/charge/stop", svc.handleChargeStop)

	// 需登录用户接口（统一挂载 UserAuthMiddleware）。
	auth.Post("/profile/nickname", svc.handleProfileNickname).Limits(web.Limits{Body: 4 << 10})
	auth.Post("/phone/bind", svc.handlePhoneBind)
	auth.Post("/phone/unbind", svc.handlePhoneUnbind)

	// 进行中/历史订单及曲线快照。
	auth.Get("/charge/ongoing", svc.handleChargeOngoing)
	auth.Get("/charge/ongoing/curve", svc.handleChargeOngoingCurve)
	auth.Get("/charge/ongoing/snapshot", svc.handleChargeOngoingSnapshot)
	auth.Get("/charge/history", svc.handleChargeHistory)
	auth.Get("/charge/{order_no}/curve", svc.handleChargeHistoricalCurve)
	auth.Get("/charge/{order_no}", svc.handleChargeDetail)

	// 在线卡与优惠券。
	auth.Get("/cards", svc.handleCardsList)
	auth.Post("/cards/{card_no}/status", svc.handleCardStatus).Limits(web.Limits{Body: 4 << 10})
	auth.Get("/coupons", svc.handleCouponsAvailable)
	auth.Get("/coupon/my", svc.handleCouponsOwned)

	// 设备报修与订单评价。
	auth.Post("/device/report-fault", svc.handleFaultReport).Limits(web.Limits{Body: 64 << 10})
	auth.Get("/device/fault-reports", svc.handleFaultsList)
	auth.Get("/device/fault-reports/{id}/history", svc.handleFaultHistory)
	auth.Get("/feedback", svc.handleFeedbackList)
	auth.Post("/charge/{order_id}/feedback", svc.handleFeedbackSubmit).Limits(web.Limits{Body: 32 << 10})

	// 扫码预支付下单、充值与钱包账单发票。
	auth.Post("/wallet/recharge", svc.handleWalletRechargeCreate)
	auth.Post("/scan/start", svc.handleScanStart)
	auth.Post("/scan/coupon-quote", svc.handleScanCouponQuote)

	if svc.paymentProvider != nil && svc.paymentProvider.IsWechatDirect() {
		// 微信支付回调为外部未鉴权通知，保留独立 1 MiB 请求体上限。
		route.Post("/api/v1/public/payments/wechat/callback", svc.handleWechatCallback).Limits(web.Limits{Body: 1 << 20})
	} else if svc.paymentProvider != nil && svc.paymentProvider.IsSimulation() {
		auth.Post("/development/payments/confirm", svc.handleDevelopmentPaymentConfirm)
	}

	auth.Get("/wallet/balance", svc.handleWalletBalance)
	auth.Get("/wallet/txns", svc.handleWalletTransactions)
	auth.Get("/wallet/recharges", svc.handleWalletRecharges)
	auth.Get("/wallet/refunds", svc.handleWalletRefunds)
	auth.Post("/wallet/refund", svc.handleWalletRefundApply)

	auth.Get("/bills", svc.handleBillsList)
	auth.Get("/bills/{id}", svc.handleBillDetail)
	auth.Post("/bills/{id}/read", svc.handleBillMarkRead)

	auth.Get("/invoice/my", svc.handleInvoicesList)
	auth.Post("/invoice/apply", svc.handleInvoiceApply)
}
