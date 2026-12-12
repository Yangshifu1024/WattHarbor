package rbac

import "sort"

// PermissionMeta 描述单条现役权限的字典元数据。
type PermissionMeta struct {
	ID          uint64 `json:"id"`
	Code        string `json:"code"`
	Name        string `json:"name"`
	Module      string `json:"module"`
	Description string `json:"description"`
}

// RoleMeta 描述内置角色的展示元数据（基于 shipfastlabs/grant 静态只读角色枚举字典，角色与权限定义以 Go 代码为唯一真相源）。
type RoleMeta struct {
	Code        Role   `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
	IsBuiltin   bool   `json:"is_builtin"`
}

var permissionCatalog = []PermissionMeta{
	{ID: 1, Code: string(PermDeviceOperate), Name: "编辑资料及启停设备", Module: "device", Description: "编辑设备型号、序列号、保修截止时间和标签，或切换运营状态；不停止已有订单"},
	{ID: 2, Code: string(PermStationRead), Name: "查看站点", Module: "station", Description: ""},
	{ID: 3, Code: string(PermStationCreate), Name: "新增站点", Module: "station", Description: ""},
	{ID: 4, Code: string(PermStationUpdate), Name: "编辑站点", Module: "station", Description: ""},
	{ID: 6, Code: string(PermDeviceRead), Name: "查看设备", Module: "device", Description: ""},
	{ID: 7, Code: string(PermFinanceRefundRead), Name: "查看退款记录", Module: "finance", Description: ""},
	{ID: 8, Code: string(PermFinanceRefundRetry), Name: "重试异常退款任务", Module: "finance", Description: ""},
	{ID: 9, Code: string(PermOrderRefundReview), Name: "审核人工退款", Module: "refund", Description: ""},
	{ID: 10, Code: string(PermOrderRefundCreate), Name: "发起人工退款申请", Module: "refund", Description: ""},
	{ID: 11, Code: string(PermFinanceWalletRiskReview), Name: "钱包退款风控审核", Module: "refund", Description: ""},
	{ID: 12, Code: string(PermFinanceWalletRiskRelease), Name: "解除钱包退款风控冻结", Module: "refund", Description: ""},
	{ID: 13, Code: string(PermInvoiceReview), Name: "审核发票", Module: "finance", Description: ""},
	{ID: 14, Code: string(PermFeedbackRead), Name: "查看用户评价与投诉", Module: "device", Description: "查看用户提交的评价、投诉和建议"},
	{ID: 15, Code: string(PermFeedbackReply), Name: "回复与关闭用户反馈", Module: "device", Description: "回复或关闭用户反馈"},
	{ID: 16, Code: string(PermFaultRead), Name: "查看设备报修", Module: "fault", Description: "查看用户和巡检提交的设备报修"},
	{ID: 17, Code: string(PermFaultDispatch), Name: "派单与处理设备报修", Module: "fault", Description: "指派巡检人员并更新报修处理状态"},
	{ID: 20, Code: string(PermDashboardRead), Name: "查看运营仪表盘", Module: "dashboard", Description: "查看充电订单、结算金额与待处理告警汇总"},
	{ID: 21, Code: string(PermCouponRead), Name: "查看优惠券", Module: "coupon", Description: "查询优惠券模板和发放统计"},
	{ID: 22, Code: string(PermCouponCreate), Name: "创建优惠券", Module: "coupon", Description: "创建优惠券模板"},
	{ID: 23, Code: string(PermCouponUpdate), Name: "编辑优惠券", Module: "coupon", Description: "修改优惠券名称、状态和结束时间"},
	{ID: 25, Code: string(PermCouponGrant), Name: "发放优惠券", Module: "coupon", Description: "向指定用户发放优惠券"},
	{ID: 26, Code: string(PermAdminUserCreate), Name: "创建后台账号", Module: "admin_user", Description: "创建后台管理员账号"},
	{ID: 27, Code: string(PermAdminUserUpdate), Name: "编辑后台账号", Module: "admin_user", Description: "修改账号资料、角色归属与状态"},
	{ID: 28, Code: string(PermAdminUserDelete), Name: "删除后台账号", Module: "admin_user", Description: "软删除后台管理员账号"},
	{ID: 29, Code: string(PermAdminUserResetPassword), Name: "重置后台账号密码", Module: "admin_user", Description: "重置指定后台账号的登录密码"},
	{ID: 33, Code: string(PermPricingRuleCreate), Name: "创建计费规则", Module: "pricing", Description: "创建计费规则(直接改变计费输入)"},
	{ID: 39, Code: string(PermAlertAck), Name: "确认告警", Module: "alert", Description: "确认/忽略告警事件"},
	{ID: 51, Code: string(PermAnnouncementCreate), Name: "创建公告", Module: "announcement", Description: "创建公告"},
	{ID: 57, Code: string(PermFaultResolve), Name: "处理设备故障", Module: "fault", Description: "标记设备故障已处理"},
	{ID: 61, Code: string(PermExportCreate), Name: "创建导出任务", Module: "export", Description: "创建数据导出任务"},
	{ID: 62, Code: string(PermOrderRead), Name: "查看充电订单", Module: "order", Description: ""},
	{ID: 63, Code: string(PermAdminUserRead), Name: "查看管理员", Module: "admin_user", Description: ""},
	{ID: 64, Code: string(PermAlertRead), Name: "查看告警", Module: "alert", Description: ""},
	{ID: 65, Code: string(PermAnnouncementRead), Name: "查看公告", Module: "announcement", Description: ""},
	{ID: 69, Code: string(PermPricingRead), Name: "查看计费规则", Module: "pricing", Description: ""},
	{ID: 70, Code: string(PermFinanceRead), Name: "查看财务记录", Module: "finance", Description: ""},
	{ID: 71, Code: string(PermDeviceImport), Name: "导入设备", Module: "device", Description: ""},
	{ID: 76, Code: string(PermPricingRuleUpdate), Name: "停用计费规则", Module: "pricing", Description: ""},
	{ID: 77, Code: string(PermBillingMeterReview), Name: "实际计量双人核实", Module: "billing", Description: ""},
	{ID: 78, Code: string(PermCouponActivityRead), Name: "查看活动规则", Module: "coupon", Description: "查看优惠券活动规则与发放统计"},
	{ID: 79, Code: string(PermCouponActivityManage), Name: "管理活动规则", Module: "coupon", Description: "创建、调整与停用优惠券活动规则"},
	{ID: 80, Code: string(PermAuditRead), Name: "查看审计日志", Module: "audit", Description: "查看操作审计日志与操作前后快照"},
	{ID: 81, Code: string(PermUserRead), Name: "查看充电用户", Module: "user", Description: "查看充电用户列表与档案,含完整手机号——持有本权限等同于持有全部充电用户手机号,授权需谨慎"},
	{ID: 82, Code: string(PermVendorRead), Name: "查看厂商", Module: "vendor", Description: ""},
	{ID: 83, Code: string(PermVendorCreate), Name: "新建厂商", Module: "vendor", Description: ""},
	{ID: 84, Code: string(PermVendorUpdate), Name: "编辑及启停厂商", Module: "vendor", Description: ""},
	{ID: 85, Code: string(PermOnlineCardManage), Name: "管理在线卡绑定与状态", Module: "user", Description: ""},
	{ID: 86, Code: string(PermInsuranceConfigRead), Name: "查看充电保险配置", Module: "insurance", Description: "查看平台全局充电保险（安心保障）开关与赔付上限"},
	{ID: 87, Code: string(PermInsuranceConfigManage), Name: "修改充电保险配置", Module: "insurance", Description: "开启或关闭平台全局充电保险总开关并配置赔付上限"},
	{ID: 88, Code: string(PermInsurancePremiumRefund), Name: "发起独立退保", Module: "insurance", Description: "在已结算投保订单详情中发起独立退保（仅退回保费，不退电费服务费）"},
}

var roleCatalog = []RoleMeta{
	{Code: CustomerAdmin, Name: "客户管理员", Description: "持有全部后台现役权限，并管理账号与运维配置", IsBuiltin: true},
	{Code: CustomerOps, Name: "运营", Description: "负责站点、设备、厂商、公告、优惠券与告警日常运营", IsBuiltin: true},
	{Code: CustomerCS, Name: "客服", Description: "负责评价反馈、设备报修、订单与用户查询处理", IsBuiltin: true},
	{Code: CustomerFinance, Name: "财务", Description: "负责财务记录、人工退款审核、发票与计量复核", IsBuiltin: true},
}

// ParseRole 将角色编码解析为内置 Role 枚举。
func ParseRole(code string) (Role, bool) {
	switch Role(code) {
	case CustomerAdmin, CustomerOps, CustomerCS, CustomerFinance:
		return Role(code), true
	default:
		return "", false
	}
}

// ParsePermission 将权限编码解析为内置 Permission 枚举。
func ParsePermission(code string) (Permission, bool) {
	for _, p := range AllPermissions() {
		if string(p) == code {
			return p, true
		}
	}
	return "", false
}

// PermissionCatalog 按模块与权限编码排序返回只读权限字典副本。
func PermissionCatalog() []PermissionMeta {
	out := make([]PermissionMeta, len(permissionCatalog))
	copy(out, permissionCatalog)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Module == out[j].Module {
			return out[i].Code < out[j].Code
		}
		return out[i].Module < out[j].Module
	})
	return out
}

// RoleCatalog 返回内置只读角色元数据副本。
func RoleCatalog() []RoleMeta {
	out := make([]RoleMeta, len(roleCatalog))
	copy(out, roleCatalog)
	return out
}

// PermissionCodes 返回指定内置角色持有的已排序权限编码列表。
func PermissionCodes(role Role) []string {
	perms := role.Permissions()
	out := make([]string, 0, len(perms))
	for _, p := range perms {
		if perm, ok := p.(Permission); ok {
			out = append(out, string(perm))
		}
	}
	sort.Strings(out)
	return out
}
