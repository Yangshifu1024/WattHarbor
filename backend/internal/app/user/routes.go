package user

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpapi"
)

// RegisterRoutes 在公开路由器上注册 C 端用户 API 路由。
// 当 svc 为 nil（仅最小冒烟启动）时，只保留 /ping 探活接口；传入完整 Service 后挂载全量 C 端接口。
func RegisterRoutes(route *routing.Router, svcs ...*Service) {
	u := route.Prefix("/api/v1/user")
	u.Get("/ping", func(r *web.Request) *web.Response {
		return httpapi.WebRespond(httpapi.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "user",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]

	// 用户登录、刷新、注销与档案资料。
	u.Post("/auth/login", svc.handleAuthLogin).Limits(web.Limits{Body: 16 << 10})
	u.Post("/auth/refresh", svc.handleAuthRefresh)
	u.Post("/auth/logout", svc.handleAuthLogout)
	u.Get("/profile", svc.handleProfileGet)
	u.Post("/profile/nickname", svc.handleProfileNickname).Limits(web.Limits{Body: 4 << 10})
	u.Post("/phone/bind", svc.handlePhoneBind).Limits(web.Limits{Body: 16 << 10})
	u.Post("/phone/unbind", svc.handlePhoneUnbind)

	// 公开站点附近查询与详情、充电停机、进行中/历史订单及曲线快照。
	u.Get("/station/nearby", svc.handleStationsNearby)
	u.Get("/station/{id}", svc.handleStationDetail)
	u.Post("/charge/stop", svc.handleChargeStop).Limits(web.Limits{Body: 16 << 10})
	u.Get("/charge/ongoing", svc.handleChargeOngoing)
	u.Get("/charge/ongoing/curve", svc.handleChargeOngoingCurve)
	u.Get("/charge/ongoing/snapshot", svc.handleChargeOngoingSnapshot)
	u.Get("/charge/history", svc.handleChargeHistory)
	u.Get("/charge/{order_no}/curve", svc.handleChargeHistoricalCurve)
	u.Get("/charge/{order_no}", svc.handleChargeDetail)

	// 在线卡与优惠券。
	u.Get("/cards", svc.handleCardsList)
	u.Post("/cards/{card_no}/status", svc.handleCardStatus).Limits(web.Limits{Body: 4 << 10})
	u.Get("/coupons", svc.handleCouponsAvailable)
	u.Get("/coupon/my", svc.handleCouponsOwned)

	// 公告、设备报修与订单评价。
	u.Get("/announcement/list", svc.handleAnnouncementsList)
	u.Post("/device/report-fault", svc.handleFaultReport).Limits(web.Limits{Body: 64 << 10})
	u.Get("/device/fault-reports", svc.handleFaultsList)
	u.Get("/device/fault-reports/{id}/history", svc.handleFaultHistory)
	u.Post("/charge/{order_id}/feedback", svc.handleFeedbackSubmit).Limits(web.Limits{Body: 32 << 10})

	// 匿名扫码与充电方案报价。
	u.Post("/scan/resolve", svc.handleScanResolve).Limits(web.Limits{Body: 8 << 10})
	u.Post("/scan/port", svc.handleScanPort).Limits(web.Limits{Body: 8 << 10})
	u.Post("/scan/offers", svc.handleScanOffers).Limits(web.Limits{Body: 8 << 10})

	// 扫码预支付下单、充值与钱包账单发票。
	u.Post("/wallet/recharge", svc.handleWalletRechargeCreate).Limits(web.Limits{Body: 16 << 10})
	u.Post("/scan/start", svc.handleScanStart).Limits(web.Limits{Body: 16 << 10})
	u.Post("/scan/coupon-quote", svc.handleScanCouponQuote).Limits(web.Limits{Body: 16 << 10})

	if svc.paymentProvider != nil && svc.paymentProvider.IsWechatDirect() {
		route.Post("/api/v1/public/payments/wechat/callback", svc.handleWechatCallback).Limits(web.Limits{Body: 1 << 20})
	} else if svc.paymentProvider != nil && svc.paymentProvider.IsSimulation() {
		u.Post("/development/payments/confirm", svc.handleDevelopmentPaymentConfirm).Limits(web.Limits{Body: 16 << 10})
	}

	u.Get("/wallet/balance", svc.handleWalletBalance)
	u.Get("/wallet/txns", svc.handleWalletTransactions)
	u.Get("/wallet/recharges", svc.handleWalletRecharges)
	u.Get("/wallet/refunds", svc.handleWalletRefunds)
	u.Post("/wallet/refund", svc.handleWalletRefundApply).Limits(web.Limits{Body: 16 << 10})

	u.Get("/bills", svc.handleBillsList)
	u.Get("/bills/{id}", svc.handleBillDetail)
	u.Post("/bills/{id}/read", svc.handleBillMarkRead)

	u.Get("/invoice/my", svc.handleInvoicesList)
	u.Post("/invoice/apply", svc.handleInvoiceApply).Limits(web.Limits{Body: 16 << 10})
}
