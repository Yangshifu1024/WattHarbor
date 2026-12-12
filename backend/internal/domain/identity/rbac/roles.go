// Package rbac 定义 WattHarbor 后台基于 shipfastlabs/grant 的静态权限枚举与内置角色映射。
// 角色与全部现役权限码以本包 Go 静态枚举为唯一真相源。
package rbac

import (
	grant "github.com/shipfastlabs/grant/src/go"
)

// Permission 表示受控后台接口与业务用例检查的细粒度权限码。
type Permission string

const (
	// PermDeviceOperate 允许编辑设备档案及启停运营状态，不停止已有订单。
	PermDeviceOperate Permission = "device.operate"
	// PermDeviceRead 允许查看设备列表与详情。
	PermDeviceRead Permission = "device.read"
	// PermDeviceImport 允许批量导入设备。
	PermDeviceImport Permission = "device.import"

	// PermStationRead 允许查看充电站点。
	PermStationRead Permission = "station.read"
	// PermStationCreate 允许新增充电站点。
	PermStationCreate Permission = "station.create"
	// PermStationUpdate 允许编辑充电站点。
	PermStationUpdate Permission = "station.update"

	// PermFinanceRefundRead 允许查看退款记录。
	PermFinanceRefundRead Permission = "finance.refund.read"
	// PermFinanceRefundRetry 允许重试异常退款任务。
	PermFinanceRefundRetry Permission = "finance.refund.retry"
	// PermOrderRefundReview 允许审核其他管理员提交的人工退款。
	PermOrderRefundReview Permission = "order.refund.review"
	// PermOrderRefundCreate 允许发起人工退款申请。
	PermOrderRefundCreate Permission = "order.refund.create"
	// PermFinanceWalletRiskReview 允许钱包退款风控审核。
	PermFinanceWalletRiskReview Permission = "finance.wallet_risk.review"
	// PermFinanceWalletRiskRelease 允许解除钱包退款风控冻结。
	PermFinanceWalletRiskRelease Permission = "finance.wallet_risk.release"
	// PermInvoiceReview 允许审核发票申请。
	PermInvoiceReview Permission = "invoice.review"
	// PermFinanceRead 允许查看财务记录。
	PermFinanceRead Permission = "finance.read"
	// PermBillingMeterReview 允许实际计量双人核实。
	PermBillingMeterReview Permission = "billing.meter.review"

	// PermFeedbackRead 允许查看用户评价与投诉。
	PermFeedbackRead Permission = "feedback.read"
	// PermFeedbackReply 允许回复与关闭用户反馈。
	PermFeedbackReply Permission = "feedback.reply"

	// PermFaultRead 允许查看设备报修。
	PermFaultRead Permission = "fault.read"
	// PermFaultDispatch 允许派单与处理设备报修。
	PermFaultDispatch Permission = "fault.dispatch"
	// PermFaultResolve 允许标记设备故障已处理。
	PermFaultResolve Permission = "fault.resolve"

	// PermDashboardRead 允许查看运营仪表盘。
	PermDashboardRead Permission = "dashboard.read"
	// PermOrderRead 允许查看充电订单。
	PermOrderRead Permission = "order.read"
	// PermExportCreate 允许创建数据导出任务。
	PermExportCreate Permission = "export.create"
	// PermAuditRead 允许查看操作审计日志与快照。
	PermAuditRead Permission = "audit.read"

	// PermCouponRead 允许查看优惠券模板与发放统计。
	PermCouponRead Permission = "coupon.read"
	// PermCouponCreate 允许创建优惠券模板。
	PermCouponCreate Permission = "coupon.create"
	// PermCouponUpdate 允许编辑优惠券模板。
	PermCouponUpdate Permission = "coupon.update"
	// PermCouponGrant 允许向指定用户发放优惠券。
	PermCouponGrant Permission = "coupon.grant"
	// PermCouponActivityRead 允许查看优惠券活动规则。
	PermCouponActivityRead Permission = "coupon.activity.read"
	// PermCouponActivityManage 允许管理优惠券活动规则。
	PermCouponActivityManage Permission = "coupon.activity.manage"

	// PermAdminUserRead 允许查看管理员与角色权限字典。
	PermAdminUserRead Permission = "admin_user.read"
	// PermAdminUserCreate 允许创建后台账号。
	PermAdminUserCreate Permission = "admin_user.create"
	// PermAdminUserUpdate 允许编辑后台账号。
	PermAdminUserUpdate Permission = "admin_user.update"
	// PermAdminUserDelete 允许软删除后台账号。
	PermAdminUserDelete Permission = "admin_user.delete"
	// PermAdminUserResetPassword 允许重置后台账号密码。
	PermAdminUserResetPassword Permission = "admin_user.reset_password"

	// PermPricingRead 允许查看计费规则与模板。
	PermPricingRead Permission = "pricing.read"
	// PermPricingRuleCreate 允许创建或发布计费规则。
	PermPricingRuleCreate Permission = "pricing.rule.create"
	// PermPricingRuleUpdate 允许停用计费规则。
	PermPricingRuleUpdate Permission = "pricing.rule.update"

	// PermAlertRead 允许查看设备告警。
	PermAlertRead Permission = "alert.read"
	// PermAlertAck 允许确认或忽略告警事件。
	PermAlertAck Permission = "alert.ack"

	// PermAnnouncementRead 允许查看公告。
	PermAnnouncementRead Permission = "announcement.read"
	// PermAnnouncementCreate 允许创建公告。
	PermAnnouncementCreate Permission = "announcement.create"

	// PermUserRead 允许查看充电用户档案（含完整手机号）。
	PermUserRead Permission = "user.read"
	// PermOnlineCardManage 允许管理在线卡绑定与状态。
	PermOnlineCardManage Permission = "online_card.manage"

	// PermVendorRead 允许查看设备厂商。
	PermVendorRead Permission = "vendor.read"
	// PermVendorCreate 允许新建设备厂商。
	PermVendorCreate Permission = "vendor.create"
	// PermVendorUpdate 允许编辑及启停设备厂商。
	PermVendorUpdate Permission = "vendor.update"

	// PermInsuranceConfigRead 允许查看全局充电保险配置。
	PermInsuranceConfigRead Permission = "insurance.config.read"
	// PermInsuranceConfigManage 允许修改全局充电保险配置。
	PermInsuranceConfigManage Permission = "insurance.config.manage"
	// PermInsurancePremiumRefund 允许发起订单充电保险独立退保。
	PermInsurancePremiumRefund Permission = "insurance.premium.refund"
)

// DeniedMessage 实现 grant.Permission 接口，返回与现有后台契约一致的中文拒权文案。
func (p Permission) DeniedMessage() string {
	return "没有操作权限"
}

// AllPermissions 按模块顺序返回全部现役权限码，用于权限字典展示与完整性检查。
func AllPermissions() []Permission {
	return []Permission{
		PermDeviceOperate,
		PermStationRead,
		PermStationCreate,
		PermStationUpdate,
		PermDeviceRead,
		PermFinanceRefundRead,
		PermFinanceRefundRetry,
		PermOrderRefundReview,
		PermOrderRefundCreate,
		PermFinanceWalletRiskReview,
		PermFinanceWalletRiskRelease,
		PermInvoiceReview,
		PermFeedbackRead,
		PermFeedbackReply,
		PermFaultRead,
		PermFaultDispatch,
		PermDashboardRead,
		PermCouponRead,
		PermCouponCreate,
		PermCouponUpdate,
		PermCouponGrant,
		PermAdminUserCreate,
		PermAdminUserUpdate,
		PermAdminUserDelete,
		PermAdminUserResetPassword,
		PermPricingRuleCreate,
		PermAlertAck,
		PermAnnouncementCreate,
		PermFaultResolve,
		PermExportCreate,
		PermOrderRead,
		PermAdminUserRead,
		PermAlertRead,
		PermAnnouncementRead,
		PermPricingRead,
		PermFinanceRead,
		PermDeviceImport,
		PermPricingRuleUpdate,
		PermBillingMeterReview,
		PermCouponActivityRead,
		PermCouponActivityManage,
		PermAuditRead,
		PermUserRead,
		PermVendorRead,
		PermVendorCreate,
		PermVendorUpdate,
		PermOnlineCardManage,
		PermInsuranceConfigRead,
		PermInsuranceConfigManage,
		PermInsurancePremiumRefund,
	}
}

// Role 表示通过 shipfastlabs/grant 分配给后台管理员的内置角色编码。
type Role string

const (
	// CustomerAdmin 为客户管理员角色，持有全部现役后台权限。
	CustomerAdmin Role = "customer_admin"
	// CustomerOps 为运营角色，负责站点、设备、厂商、营销及告警运维。
	CustomerOps Role = "customer_ops"
	// CustomerCS 为客服角色，负责评价、报修、订单与用户查询。
	CustomerCS Role = "customer_cs"
	// CustomerFinance 为财务角色，负责退款、风控、发票与实际计量复核。
	CustomerFinance Role = "customer_finance"
)

// Permissions 实现 grant.Role 接口，返回该内置角色持有的权限列表（对齐 migrations/0010_bootstrap_seeds.go 种子）。
func (r Role) Permissions() []grant.Permission {
	switch r {
	case CustomerAdmin:
		all := AllPermissions()
		out := make([]grant.Permission, len(all))
		for i, p := range all {
			out[i] = p
		}
		return out
	case CustomerOps:
		return []grant.Permission{
			PermDeviceOperate,
			PermStationRead,
			PermStationCreate,
			PermStationUpdate,
			PermDeviceRead,
			PermFeedbackRead,
			PermFeedbackReply,
			PermDashboardRead,
			PermCouponRead,
			PermCouponCreate,
			PermCouponUpdate,
			PermCouponGrant,
			PermAlertAck,
			PermAnnouncementCreate,
			PermAlertRead,
			PermAnnouncementRead,
			PermDeviceImport,
			PermCouponActivityRead,
			PermAuditRead,
			PermVendorRead,
			PermVendorCreate,
			PermVendorUpdate,
			PermInsuranceConfigRead,
			PermInsuranceConfigManage,
		}
	case CustomerCS:
		return []grant.Permission{
			PermFeedbackRead,
			PermFeedbackReply,
			PermFaultRead,
			PermFaultDispatch,
			PermDashboardRead,
			PermFaultResolve,
			PermOrderRead,
			PermAdminUserRead,
			PermUserRead,
			PermInsurancePremiumRefund,
		}
	case CustomerFinance:
		return []grant.Permission{
			PermFinanceRefundRead,
			PermFinanceRefundRetry,
			PermOrderRefundReview,
			PermOrderRefundCreate,
			PermFinanceWalletRiskReview,
			PermFinanceWalletRiskRelease,
			PermInvoiceReview,
			PermDashboardRead,
			PermOrderRead,
			PermFinanceRead,
			PermBillingMeterReview,
			PermInsuranceConfigRead,
			PermInsurancePremiumRefund,
		}
	default:
		return nil
	}
}

// All 返回向 grant.New 注册的全部内置角色。
// CustomerAdmin 已显式拥有全部现役权限。财务审核入口仍独立核对财务角色与人员分离要求。
func All() []grant.Role {
	return []grant.Role{
		CustomerAdmin,
		CustomerOps,
		CustomerCS,
		CustomerFinance,
	}
}
