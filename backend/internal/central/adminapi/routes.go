package adminapi

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/platform/httpx"
)

// RegisterRoutes 在公开路由器上注册管理后台 API 路由。
// 当 svc 为 nil（仅最小冒烟启动）时，保留 /ping 探活与未配置提示；传入完整 Service 后挂载全量后台接口。
func RegisterRoutes(route *routing.Router, svcs ...*Service) {
	admin := route.Prefix("/api/v1/admin")
	admin.Get("/ping", func(r *web.Request) *web.Response {
		return httpx.WebRespond(httpx.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "management",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]

	// 管理员认证与自助安全设置。
	admin.Post("/auth/login", svc.handleLogin).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/auth/mfa", svc.handleVerifyMFA).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/auth/refresh", svc.handleRefresh).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/auth/me", svc.handleMe)
	admin.Post("/auth/logout", svc.handleLogout).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/auth/change-password", svc.handleChangePassword).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/auth/mfa-settings", svc.handleMFASettings).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 管理员账号管理。
	admin.Get("/admin-users", svc.handleAdminUsersList)
	admin.Post("/admin-users", svc.handleAdminUserCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Put("/admin-users/{id}", svc.handleAdminUserUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Delete("/admin-users/{id}", svc.handleAdminUserDelete).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/admin-users/{id}/unlock", svc.handleAdminUserUnlock).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/admin-users/{id}/reset-password", svc.handleAdminUserResetPassword).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/admin-users/{id}/mfa", svc.handleAdminUserMFA).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 角色与权限字典只读接口（基于 shipfastlabs/grant 静态 Go 枚举授权，不注册 POST/PUT/DELETE）。
	admin.Get("/roles", svc.handleRolesList)
	admin.Get("/permissions", svc.handlePermissionsList)

	// 审计日志与运行诊断。
	admin.Get("/audit-logs", svc.handleAuditLogsList)
	admin.Get("/diagnostics", svc.handleDiagnosticsRead)

	// 厂商与站点档案。
	admin.Get("/vendors", svc.handleVendorsList)
	admin.Post("/vendors", svc.handleVendorCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/vendors/{id}", svc.handleVendorDetail)
	admin.Put("/vendors/{id}", svc.handleVendorUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/vendor-options", svc.handleVendorOptionsList)

	admin.Get("/stations", svc.handleStationsList)
	admin.Post("/stations", svc.handleStationCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/stations/{id}", svc.handleStationDetail)
	admin.Put("/stations/{id}", svc.handleStationUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 设备运营与批量导入。
	admin.Get("/devices", svc.handleDevicesList)
	admin.Get("/devices/{id}", svc.handleDeviceDetail)
	admin.Put("/devices/{id}", svc.handleDeviceUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Put("/devices/{id}/status", svc.handleDeviceStatus).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	admin.Get("/device-imports", svc.handleDeviceImportsList)
	admin.Post("/device-imports", svc.handleDeviceImportCreate).Limits(web.Limits{Body: 512 << 10})
	admin.Post("/device-imports/{import_id}/retry", svc.handleDeviceImportRetry)

	// 计费方案模板、试算预览与站点/设备发布。
	admin.Get("/settings/charging-schemes", svc.handlePricingTemplatesList)
	admin.Post("/settings/charging-schemes", svc.handlePricingTemplateCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/settings/charging-schemes/preview", svc.handlePricingPreview).Limits(web.Limits{Body: 256 << 10})
	admin.Post("/settings/charging-schemes/apply", svc.handlePricingApply).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/settings/device-capabilities", svc.handleDeviceCapabilities)
	admin.Put("/settings/charging-schemes/{id}", svc.handlePricingTemplateUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Delete("/settings/charging-schemes/{id}", svc.handlePricingTemplateDelete).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/settings/charging-schemes/{id}/status", svc.handlePricingTemplateStatus).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/stations/{id}/charging-scheme", svc.handleStationPricingGet)
	admin.Post("/stations/{id}/charging-scheme/inherit", svc.handleStationPricingInherit).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 公告、告警、报修、评价、优惠券与在线卡。
	admin.Get("/announcements", svc.handleAnnouncementsList)
	admin.Post("/announcements", svc.handleAnnouncementCreate).Limits(web.Limits{Body: 64 << 10})
	admin.Get("/alerts", svc.handleAlertsList)
	admin.Post("/alerts/{id}/ack", svc.handleAlertAck)

	admin.Get("/device-fault-reports", svc.handleFaultsList)
	admin.Get("/device-fault-reports/{id}/history", svc.handleFaultHistory)
	admin.Post("/device-fault-reports/{id}/dispatch", svc.handleFaultDispatch).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/device-fault-reports/{id}/resolve", svc.handleFaultResolve).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	admin.Get("/feedback", svc.handleFeedbackList)
	admin.Post("/feedback/{id}/reply", svc.handleFeedbackReply).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	admin.Get("/coupons", svc.handleCouponsList)
	admin.Post("/coupons", svc.handleCouponCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Put("/coupons/{id}", svc.handleCouponUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/coupons/{id}/stats", svc.handleCouponStats)
	admin.Post("/coupons/{id}/grants", svc.handleCouponGrant).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	admin.Get("/coupon-activities", svc.handleCouponActivitiesList)
	admin.Post("/coupon-activities", svc.handleCouponActivityCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Put("/coupon-activities/{id}", svc.handleCouponActivityUpdate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	admin.Get("/users", svc.handleEndUsersList)
	admin.Get("/users/{id}", svc.handleEndUserDetail)
	admin.Get("/users/{id}/recharges", svc.handleEndUserRecharges)

	admin.Get("/online-cards", svc.handleOnlineCardsList)
	admin.Post("/online-cards/bind", svc.handleOnlineCardBind).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/online-cards/{id}/status", svc.handleOnlineCardStatus).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 支付订单、人工/渠道退款审核与重试、钱包风控及发票审核。
	admin.Get("/payment-orders", svc.handlePaymentOrdersList)
	admin.Get("/orders/{id}/refunds", svc.handleOrderRefundsList)
	admin.Post("/orders/{id}/refunds", svc.handleOrderRefundCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/billing/refunds", svc.handleBillingRefundsList)
	admin.Post("/billing/refunds/{number}/approve", svc.handleBillingRefundApprove).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/refunds/{number}/reject", svc.handleBillingRefundReject).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/refunds/{number}/retry", svc.handleBillingRefundRetry).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/billing/wallet-risks", svc.handleWalletRiskList)
	admin.Post("/billing/wallet-risks/{request_id}/review", svc.handleWalletRiskReview).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/wallet-risks/{request_id}/release", svc.handleWalletRiskRelease).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/billing/invoices", svc.handleBillingInvoicesList)
	admin.Post("/billing/invoices/{id}/approve", svc.handleBillingInvoiceApprove).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/invoices/{id}/reject", svc.handleBillingInvoiceReject).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})

	// 充电订单、过程时间线、人工计量复核与经营看板。
	admin.Get("/orders", svc.handleOrdersList)
	admin.Get("/orders/{id}", svc.handleOrderDetail)
	admin.Get("/orders/{id}/timeline", svc.handleOrderTimeline)
	admin.Get("/orders/{id}/process", svc.handleOrderProcess)
	admin.Get("/billing/meter-reviews", svc.handleMeterReviewsList)
	admin.Post("/billing/meter-reviews/{id}/propose", svc.handleMeterReviewPropose).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/meter-reviews/{id}/decide", svc.handleMeterReviewDecide).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Post("/billing/meter-reviews/{id}/resolve-amount", svc.handleMeterReviewResolveAmount).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/dashboard", svc.handleDashboardRead)

	// 数据导出任务与受控下载（/exports/resources 静态段须先于参数段注册）。
	admin.Get("/exports", svc.handleExportsList)
	admin.Post("/exports", svc.handleExportsCreate).Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/exports/resources", svc.handleExportsResources)
	admin.Get("/exports/{id}", svc.handleExportsDetail)
	admin.Get("/exports/{id}/download", svc.handleExportsDownload)
}
