package migrations

import "go.laravel.com/db"

// All 按依赖顺序注册 WattHarbor 单库全部 go.laravel.com/schema 迁移与引导数据。
var All = []db.Migration{
	{Name: "0001_identity_rbac", Run: createIdentityRBACTables},
	{Name: "0002_stations_pricing", Run: createStationsPricingTables},
	{Name: "0003_device_gateway", Run: createDeviceGatewayTables},
	{Name: "0004_charging_core", Run: createChargingCoreTables},
	{Name: "0005_online_cards", Run: createOnlineCardTables},
	{Name: "0006_payments_refunds_invoices", Run: createPaymentRefundInvoiceTables},
	{Name: "0007_wallet_risk", Run: createWalletRiskTables},
	{Name: "0008_coupons_ops", Run: createCouponOpsTables},
	{Name: "0009_fee_outbox_scheduler", Run: createFeeOutboxSchedulerTables},
	{Name: "0010_bootstrap_seeds", Run: seedBootstrapRows},
	{Name: "0011_manual_refund_request_index", Run: indexManualRefundRequests},
	{Name: "0012_invoice_active_application", Run: scopeInvoiceActiveApplication},
	{Name: "0013_alert_recovery_scan", Run: addAlertRecoveryScanIndex},
	{Name: "0014_coupon_grant_user_quota", Run: addCouponGrantUserQuotaIndex},
	{Name: "0015_user_live_phone", Run: scopeUserPhoneUniqueness},
	{Name: "0016_device_live_port", Run: scopeDevicePortUniqueness},
	{Name: "0017_reconcile_charge_bill_refunds", Run: reconcileChargeBillRefunds},
	{Name: "0018_coupon_grant_activity_rule", Run: addCouponGrantActivityRule},
	{Name: "0019_fault_report_port", Run: addFaultReportPort},
	{Name: "0020_admin_data_scope_owner", Run: constrainAdminDataScopeOwner},
	{Name: "0021_wechat_payment_recovery", Run: scheduleWechatPaymentRecovery},
	{Name: "0022_checkout_expiry_index", Run: indexCheckoutExpiry},
	{Name: "0023_charge_insurance", Run: addChargeInsuranceSchema},
	{Name: "0024_device_config", Run: addDeviceConfigSchema},
}
