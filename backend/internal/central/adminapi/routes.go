package adminapi

import (
	"net/http"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/httpx"
)

// RegisterRoutes 在公开路由器上注册管理后台 API 路由。
// 当 svc 为 nil（仅最小冒烟启动）时，保留 /ping 探活与未配置提示；传入完整 Service 后挂载全量后台接口。
func RegisterRoutes(route *routing.Router, svcs ...*Service) {
	admin := route.Prefix("/api/v1/admin").Limits(web.Limits{Body: httpx.DefaultMaxBodyBytes})
	admin.Get("/ping", func(r *web.Request) *web.Response {
		return httpx.WebRespond(httpx.RequestIDFromContext(r.Context()), http.StatusOK, 0, "ok", map[string]string{
			"surface": "management",
		})
	})
	if len(svcs) == 0 || svcs[0] == nil {
		return
	}
	svc := svcs[0]
	perm := func(p rbac.Permission) web.Middleware {
		return RequirePerm{Service: svc, Perm: p}
	}

	// 管理员公开认证入口。
	admin.Post("/auth/login", svc.handleLogin)
	admin.Post("/auth/mfa", svc.handleVerifyMFA)
	admin.Post("/auth/refresh", svc.handleRefresh)

	// 需持有有效管理员会话的受保护路由组。
	authed := admin.Middleware(AdminAuthMiddleware{Service: svc})

	// 管理员自助资料与安全设置。
	authed.Get("/auth/me", svc.handleMe)
	authed.Post("/auth/logout", svc.handleLogout)
	authed.Post("/auth/change-password", svc.handleChangePassword)
	authed.Post("/auth/mfa-settings", svc.handleMFASettings)

	// 管理员账号管理。
	authed.Get("/admin-users", svc.handleAdminUsersList).Middleware(perm(rbac.PermAdminUserRead))
	authed.Post("/admin-users", svc.handleAdminUserCreate).Middleware(perm(rbac.PermAdminUserCreate))
	authed.Put("/admin-users/{id}", svc.handleAdminUserUpdate).Middleware(perm(rbac.PermAdminUserUpdate))
	authed.Delete("/admin-users/{id}", svc.handleAdminUserDelete).Middleware(perm(rbac.PermAdminUserDelete))
	authed.Post("/admin-users/{id}/unlock", svc.handleAdminUserUnlock).Middleware(perm(rbac.PermAdminUserUpdate))
	authed.Post("/admin-users/{id}/reset-password", svc.handleAdminUserResetPassword).Middleware(perm(rbac.PermAdminUserResetPassword))
	authed.Post("/admin-users/{id}/mfa", svc.handleAdminUserMFA).Middleware(perm(rbac.PermAdminUserUpdate))

	// 角色与权限字典只读接口（基于 shipfastlabs/grant 静态 Go 枚举授权，不注册 POST/PUT/DELETE）。
	authed.Middleware(perm(rbac.PermAdminUserRead)).Group(func(r *routing.Router) {
		r.Get("/roles", svc.handleRolesList)
		r.Get("/permissions", svc.handlePermissionsList)
	})

	// 审计日志与运行诊断。
	authed.Middleware(perm(rbac.PermAuditRead)).Group(func(r *routing.Router) {
		r.Get("/audit-logs", svc.handleAuditLogsList)
		r.Get("/diagnostics", svc.handleDiagnosticsRead)
	})

	// 厂商与站点档案。
	authed.Get("/vendors", svc.handleVendorsList).Middleware(perm(rbac.PermVendorRead))
	authed.Post("/vendors", svc.handleVendorCreate).Middleware(perm(rbac.PermVendorCreate))
	authed.Get("/vendors/{id}", svc.handleVendorDetail).Middleware(perm(rbac.PermVendorRead))
	authed.Put("/vendors/{id}", svc.handleVendorUpdate).Middleware(perm(rbac.PermVendorUpdate))
	authed.Get("/vendor-options", svc.handleVendorOptionsList).Middleware(perm(rbac.PermDeviceImport))

	authed.Get("/stations", svc.handleStationsList).Middleware(perm(rbac.PermStationRead))
	authed.Post("/stations", svc.handleStationCreate).Middleware(perm(rbac.PermStationCreate))
	authed.Get("/stations/{id}", svc.handleStationDetail).Middleware(perm(rbac.PermStationRead))
	authed.Put("/stations/{id}", svc.handleStationUpdate).Middleware(perm(rbac.PermStationUpdate))

	// 设备运营、参数设置与批量导入（/devices/batch-config 静态段须先于参数段注册）。
	authed.Get("/devices", svc.handleDevicesList).Middleware(perm(rbac.PermDeviceRead))
	authed.Post("/devices/batch-config", svc.handleDeviceBatchConfig).Middleware(perm(rbac.PermDeviceOperate))
	authed.Get("/devices/{id}", svc.handleDeviceDetail).Middleware(perm(rbac.PermDeviceRead))
	authed.Put("/devices/{id}", svc.handleDeviceUpdate).Middleware(perm(rbac.PermDeviceOperate))
	authed.Put("/devices/{id}/status", svc.handleDeviceStatus).Middleware(perm(rbac.PermDeviceOperate))
	authed.Get("/devices/{id}/config", svc.handleDeviceConfigGet).Middleware(perm(rbac.PermDeviceRead))
	authed.Put("/devices/{id}/config", svc.handleDeviceConfigSave).Middleware(perm(rbac.PermDeviceOperate))
	authed.Post("/devices/{id}/config/read", svc.handleDeviceConfigReadLive).Middleware(perm(rbac.PermDeviceRead))
	authed.Post("/devices/{id}/config/retry", svc.handleDeviceConfigRetry).Middleware(perm(rbac.PermDeviceOperate))
	authed.Post("/devices/{id}/remote-control", svc.handleDeviceRemoteControl).Middleware(perm(rbac.PermDeviceOperate))

	authed.Get("/device-param-templates", svc.handleDeviceParamTemplatesList).Middleware(perm(rbac.PermDeviceRead))
	authed.Post("/device-param-templates", svc.handleDeviceParamTemplateCreate).Middleware(perm(rbac.PermDeviceOperate))
	authed.Get("/device-param-templates/{id}", svc.handleDeviceParamTemplateDetail).Middleware(perm(rbac.PermDeviceRead))
	authed.Put("/device-param-templates/{id}", svc.handleDeviceParamTemplateUpdate).Middleware(perm(rbac.PermDeviceOperate))
	authed.Delete("/device-param-templates/{id}", svc.handleDeviceParamTemplateDelete).Middleware(perm(rbac.PermDeviceOperate))

	authed.Middleware(perm(rbac.PermDeviceImport)).Group(func(r *routing.Router) {
		r.Get("/device-imports", svc.handleDeviceImportsList)
		r.Post("/device-imports", svc.handleDeviceImportCreate).Limits(web.Limits{Body: 512 << 10})
		r.Post("/device-imports/{import_id}/retry", svc.handleDeviceImportRetry)
	})

	// 计费方案模板、试算预览、站点/设备发布及充电保险配置。
	authed.Get("/insurance/settings", svc.handleInsuranceSettingsGet).Middleware(perm(rbac.PermInsuranceConfigRead))
	authed.Put("/insurance/settings", svc.handleInsuranceSettingsUpdate).Middleware(perm(rbac.PermInsuranceConfigManage))
	authed.Get("/settings/charging-schemes", svc.handlePricingTemplatesList).Middleware(perm(rbac.PermPricingRead))
	authed.Post("/settings/charging-schemes", svc.handlePricingTemplateCreate).Middleware(perm(rbac.PermPricingRuleCreate))
	authed.Post("/settings/charging-schemes/preview", svc.handlePricingPreview).
		Middleware(perm(rbac.PermPricingRead)).
		Limits(web.Limits{Body: 256 << 10})
	authed.Post("/settings/charging-schemes/apply", svc.handlePricingApply).Middleware(perm(rbac.PermPricingRuleCreate))
	authed.Get("/settings/device-capabilities", svc.handleDeviceCapabilities).Middleware(perm(rbac.PermPricingRead))
	authed.Put("/settings/charging-schemes/{id}", svc.handlePricingTemplateUpdate).Middleware(perm(rbac.PermPricingRuleUpdate))
	authed.Delete("/settings/charging-schemes/{id}", svc.handlePricingTemplateDelete).Middleware(perm(rbac.PermPricingRuleUpdate))
	authed.Post("/settings/charging-schemes/{id}/status", svc.handlePricingTemplateStatus).Middleware(perm(rbac.PermPricingRuleUpdate))
	authed.Get("/stations/{id}/charging-scheme", svc.handleStationPricingGet).Middleware(perm(rbac.PermPricingRead))
	authed.Post("/stations/{id}/charging-scheme/inherit", svc.handleStationPricingInherit).Middleware(perm(rbac.PermPricingRuleUpdate))

	// 公告、告警、报修、评价、优惠券与在线卡。
	authed.Get("/announcements", svc.handleAnnouncementsList).Middleware(perm(rbac.PermAnnouncementRead))
	authed.Post("/announcements", svc.handleAnnouncementCreate).Middleware(perm(rbac.PermAnnouncementCreate))
	authed.Put("/announcements/{id}", svc.handleAnnouncementUpdate).Middleware(perm(rbac.PermAnnouncementCreate))
	authed.Post("/announcements/{id}/withdraw", svc.handleAnnouncementWithdraw).Middleware(perm(rbac.PermAnnouncementCreate))
	authed.Get("/bills", svc.handleBillsList).Middleware(perm(rbac.PermFinanceRead))
	authed.Get("/alerts", svc.handleAlertsList).Middleware(perm(rbac.PermAlertRead))
	authed.Post("/alerts/{id}/ack", svc.handleAlertAck).Middleware(perm(rbac.PermAlertAck))

	authed.Get("/device-fault-reports", svc.handleFaultsList).Middleware(perm(rbac.PermFaultRead))
	authed.Get("/device-fault-reports/{id}/history", svc.handleFaultHistory).Middleware(perm(rbac.PermFaultRead))
	authed.Get("/device-fault-reports/{id}/assignees", svc.handleFaultAssignees).Middleware(perm(rbac.PermFaultDispatch))
	authed.Post("/device-fault-reports/{id}/dispatch", svc.handleFaultDispatch).Middleware(perm(rbac.PermFaultDispatch))
	authed.Post("/device-fault-reports/{id}/resolve", svc.handleFaultResolve).Middleware(perm(rbac.PermFaultResolve))

	authed.Get("/feedback", svc.handleFeedbackList).Middleware(perm(rbac.PermFeedbackRead))
	authed.Post("/feedback/{id}/reply", svc.handleFeedbackReply).Middleware(perm(rbac.PermFeedbackReply))

	authed.Get("/coupons", svc.handleCouponsList).Middleware(perm(rbac.PermCouponRead))
	authed.Post("/coupons", svc.handleCouponCreate).Middleware(perm(rbac.PermCouponCreate))
	authed.Put("/coupons/{id}", svc.handleCouponUpdate).Middleware(perm(rbac.PermCouponUpdate))
	authed.Get("/coupons/{id}/stats", svc.handleCouponStats).Middleware(perm(rbac.PermCouponRead))
	authed.Post("/coupons/{id}/grants", svc.handleCouponGrant).Middleware(perm(rbac.PermCouponGrant))

	authed.Get("/coupon-activities", svc.handleCouponActivitiesList).Middleware(perm(rbac.PermCouponActivityRead))
	authed.Post("/coupon-activities", svc.handleCouponActivityCreate).Middleware(perm(rbac.PermCouponActivityManage))
	authed.Put("/coupon-activities/{id}", svc.handleCouponActivityUpdate).Middleware(perm(rbac.PermCouponActivityManage))

	authed.Middleware(perm(rbac.PermUserRead)).Group(func(r *routing.Router) {
		r.Get("/users", svc.handleEndUsersList)
		r.Get("/users/{id}", svc.handleEndUserDetail)
		r.Get("/users/{id}/recharges", svc.handleEndUserRecharges)
		r.Get("/online-cards", svc.handleOnlineCardsList)
	})
	authed.Post("/online-cards/bind", svc.handleOnlineCardBind).Middleware(perm(rbac.PermOnlineCardManage))
	authed.Post("/online-cards/{id}/status", svc.handleOnlineCardStatus).Middleware(perm(rbac.PermOnlineCardManage))

	// 支付订单、人工/渠道退款审核与重试、钱包风控及发票审核。
	authed.Get("/payment-orders", svc.handlePaymentOrdersList).Middleware(perm(rbac.PermOrderRead))
	authed.Get("/orders/{id}/refunds", svc.handleOrderRefundsList).Middleware(perm(rbac.PermFinanceRefundRead))
	authed.Post("/orders/{id}/refunds", svc.handleOrderRefundCreate).Middleware(perm(rbac.PermOrderRefundCreate))
	authed.Post("/orders/{id}/insurance-refund", svc.handleOrderInsuranceRefundCreate).Middleware(perm(rbac.PermInsurancePremiumRefund))
	authed.Get("/billing/refunds", svc.handleBillingRefundsList).Middleware(perm(rbac.PermFinanceRefundRead))
	authed.Post("/billing/refunds/{number}/approve", svc.handleBillingRefundApprove).Middleware(perm(rbac.PermOrderRefundReview))
	authed.Post("/billing/refunds/{number}/reject", svc.handleBillingRefundReject).Middleware(perm(rbac.PermOrderRefundReview))
	authed.Post("/billing/refunds/{number}/retry", svc.handleBillingRefundRetry).Middleware(perm(rbac.PermFinanceRefundRetry))
	authed.Get("/billing/wallet-risks", svc.handleWalletRiskList).Middleware(perm(rbac.PermFinanceWalletRiskReview))
	authed.Post("/billing/wallet-risks/{request_id}/review", svc.handleWalletRiskReview).Middleware(perm(rbac.PermFinanceWalletRiskReview))
	authed.Post("/billing/wallet-risks/{request_id}/release", svc.handleWalletRiskRelease).Middleware(perm(rbac.PermFinanceWalletRiskRelease))
	authed.Get("/billing/invoices", svc.handleBillingInvoicesList).Middleware(perm(rbac.PermFinanceRead))
	authed.Post("/billing/invoices/{id}/approve", svc.handleBillingInvoiceApprove).Middleware(perm(rbac.PermInvoiceReview))
	authed.Post("/billing/invoices/{id}/reject", svc.handleBillingInvoiceReject).Middleware(perm(rbac.PermInvoiceReview))

	// 充电订单、过程时间线、人工计量复核与经营看板。
	authed.Middleware(perm(rbac.PermOrderRead)).Group(func(r *routing.Router) {
		r.Get("/orders", svc.handleOrdersList)
		r.Get("/orders/{id}", svc.handleOrderDetail)
		r.Get("/orders/{id}/timeline", svc.handleOrderTimeline)
		r.Get("/orders/{id}/process", svc.handleOrderProcess)
	})
	authed.Get("/billing/meter-reviews", svc.handleMeterReviewsList).Middleware(perm(rbac.PermFinanceRead))
	authed.Middleware(perm(rbac.PermBillingMeterReview)).Group(func(r *routing.Router) {
		r.Post("/billing/meter-reviews/{id}/propose", svc.handleMeterReviewPropose)
		r.Post("/billing/meter-reviews/{id}/decide", svc.handleMeterReviewDecide)
		r.Post("/billing/meter-reviews/{id}/resolve-amount", svc.handleMeterReviewResolveAmount)
	})
	authed.Get("/dashboard", svc.handleDashboardRead).Middleware(perm(rbac.PermDashboardRead))

	// 数据导出任务与受控下载（/exports/resources 静态段须先于参数段注册）。
	authed.Get("/exports", svc.handleExportsList)
	authed.Post("/exports", svc.handleExportsCreate).Middleware(perm(rbac.PermExportCreate))
	authed.Get("/exports/resources", svc.handleExportsResources).Middleware(perm(rbac.PermExportCreate))
	authed.Get("/exports/{id}", svc.handleExportsDetail)
	authed.Get("/exports/{id}/download", svc.handleExportsDownload).Middleware(perm(rbac.PermExportCreate))
}
