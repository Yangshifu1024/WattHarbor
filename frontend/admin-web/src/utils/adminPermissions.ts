import type { SessionProfile } from '../api/session';

const ADMIN_PROFILE_KEY = 'wh_admin_profile';

/**
 * readAdminPermissions 读取当前浏览器标签页会话里的权限码。
 * 数据来自 localStorage 的 wh_admin_profile.permissions，由登录、刷新令牌和 /me 写入。
 * 解析失败、缺字段，或元素不是非空字符串时忽略该元素。没有可用权限时返回空集合。
 * 空集合表示不得请求需要权限的接口。每次调用都重新读取，避免沿用切号前的权限。
 */
export function readAdminPermissions(): Set<string> {
  try {
    const profile = JSON.parse(localStorage.getItem(ADMIN_PROFILE_KEY) || 'null') as { permissions?: unknown } | null;
    if (!profile || !Array.isArray(profile.permissions)) return new Set();
    return new Set(profile.permissions.filter((code): code is string => typeof code === 'string' && code.length > 0));
  } catch {
    return new Set();
  }
}

/**
 * holdsPermission 判断已授予的权限是否覆盖要求。
 * 入参 granted 为当前账号的权限集合；required 为单个权限码，或任一满足即可的权限码列表。
 * 列表用于同一入口下有多类接口的菜单：持有其中一项即可进入，页面再按单项决定是否请求。
 * 出参为 true 表示可以展示入口或发起对应请求；false 表示不能。
 */
export function holdsPermission(granted: ReadonlySet<string>, required: string | readonly string[]): boolean {
  if (typeof required === 'string') return granted.has(required);
  return required.some((code) => granted.has(code));
}

/** 发票双人审核需同时具备客户财务角色与 invoice.review 权限（对齐后端 billing.go）。 */
export function canReviewInvoice(profile: Pick<SessionProfile, 'role' | 'permissions'> | null | undefined): boolean {
  return profile?.role === 'customer_finance'
    && Array.isArray(profile.permissions)
    && profile.permissions.includes('invoice.review');
}

/** 人工计量复核需同时具备客户财务角色与 billing.meter.review 权限。 */
export function canReviewMeter(profile: Pick<SessionProfile, 'role' | 'permissions'> | null | undefined): boolean {
  return profile?.role === 'customer_finance'
    && Array.isArray(profile.permissions)
    && profile.permissions.includes('billing.meter.review');
}
