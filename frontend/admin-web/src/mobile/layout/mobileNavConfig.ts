import { NAV_LINKS, resolveDefaultPath } from '../../routes/navConfig';
import { holdsPermission } from '../../utils/adminPermissions';

export interface MobileTabItem {
  key: string;
  label: string;
  badgeKey?: 'alerts' | 'casework' | 'billing';
}

export const MOBILE_RECENT_STORAGE_KEY = 'wh_admin_mobile_recent';

const TAB_LABELS: Record<string, string> = {
  '/': '概览',
  '/orders': '订单',
  '/devices': '设备',
  '/alerts': '告警',
  '/stations': '站点',
  '/casework': '报修反馈',
  '/users': '用户',
  '/billing': '待审核',
  '/exports': '导出',
};

const TAB_BADGES: Record<string, MobileTabItem['badgeKey']> = {
  '/alerts': 'alerts',
  '/casework': 'casework',
  '/billing': 'billing',
};

/** 四类内置角色对应的默认前 4 席底部导航配置（第 5 席固定“全部”）。 */
const ROLE_TAB_PRESETS: Record<string, readonly string[]> = {
  customer_admin: ['/', '/orders', '/devices', '/alerts'],
  customer_ops: ['/', '/devices', '/stations', '/alerts'],
  customer_cs: ['/', '/casework', '/orders', '/users'],
  customer_finance: ['/', '/billing', '/orders', '/exports'],
};

/** 未知角色或自定义权限被裁剪时的全局优先级兜底序列。 */
const FALLBACK_TAB_PRIORITY: readonly string[] = [
  '/',
  '/alerts',
  '/casework',
  '/billing',
  '/orders',
  '/devices',
  '/stations',
  '/users',
  '/exports',
];

const MORE_TAB: MobileTabItem = { key: '/more', label: '全部' };

const linkByKey = new Map(NAV_LINKS.map((link) => [link.key, link]));

function canAccessPath(path: string, permissions: ReadonlySet<string>): boolean {
  const link = linkByKey.get(path);
  if (!link) return false;
  return holdsPermission(permissions, link.permission);
}

function toTabItem(path: string): MobileTabItem {
  const link = linkByKey.get(path);
  return {
    key: path,
    label: TAB_LABELS[path] || link?.label || path,
    badgeKey: TAB_BADGES[path],
  };
}

/**
 * 根据角色编码与实际持有权限解析方案 A 底部 TabBar 列表。
 * 先按角色预设筛选有权限的入口，不足 4 席时按全局兜底优先级补齐，末尾固定「全部（/more）」。
 */
export function resolveMobileTabs(
  role: string | undefined | null,
  permissions: ReadonlySet<string>,
): MobileTabItem[] {
  const preset = (role && ROLE_TAB_PRESETS[role]) || ROLE_TAB_PRESETS.customer_admin;
  const selected: string[] = [];
  const pushIfAllowed = (path: string) => {
    if (selected.length >= 4 || selected.includes(path)) return;
    if (canAccessPath(path, permissions)) {
      selected.push(path);
    }
  };

  for (const path of preset) {
    pushIfAllowed(path);
  }
  for (const path of FALLBACK_TAB_PRIORITY) {
    pushIfAllowed(path);
  }
  for (const link of NAV_LINKS) {
    pushIfAllowed(link.key);
  }

  return [...selected.map(toTabItem), MORE_TAB];
}

/** 判断路径是否属于当前账号的一级底部 Tab 页（命中时显示底栏，否则显示顶部返回栏）。 */
export function isPrimaryMobileRoute(pathname: string, tabs: readonly MobileTabItem[]): boolean {
  if (pathname === '/more') return true;
  return tabs.some((tab) => tab.key === pathname);
}

/** 解析当前角色与权限下的移动端安全默认入口路径。 */
export function resolveMobileDefaultPath(
  role: string | undefined | null,
  permissions: ReadonlySet<string>,
): string {
  const tabs = resolveMobileTabs(role, permissions);
  const firstPrimary = tabs.find((tab) => tab.key !== '/more');
  if (firstPrimary) return firstPrimary.key;
  return resolveDefaultPath(permissions);
}

/** 记录最近访问的非底栏业务模块，供「全部」页顶部快捷访问区域展示。 */
export function recordRecentModule(pathname: string, tabKeys: readonly string[]): void {
  if (typeof window === 'undefined') return;
  if (pathname === '/more' || pathname === '/security') return;
  if (tabKeys.includes(pathname) || !linkByKey.has(pathname)) return;
  try {
    const raw = window.localStorage.getItem(MOBILE_RECENT_STORAGE_KEY);
    const parsed = raw ? (JSON.parse(raw) as unknown) : [];
    const list = Array.isArray(parsed)
      ? parsed.filter((item): item is string => typeof item === 'string' && linkByKey.has(item))
      : [];
    const next = [pathname, ...list.filter((item) => item !== pathname)].slice(0, 4);
    window.localStorage.setItem(MOBILE_RECENT_STORAGE_KEY, JSON.stringify(next));
  } catch {
    // 存储异常时静默忽略。
  }
}

const ROLE_RECOMMENDED_SHORTCUTS: Record<string, readonly string[]> = {
  customer_admin: ['/stations', '/billing', '/casework', '/templates'],
  customer_ops: ['/orders', '/vendors', '/casework', '/templates'],
  customer_cs: ['/payment-orders', '/alerts', '/coupons', '/online-cards'],
  customer_finance: ['/payment-orders', '/users', '/insurance-settings', '/audit-logs'],
};

/** 读取最近访问的非底栏模块；首次无记录时按角色返回有权限的推荐入口。 */
export function readRecentModules(
  role: string | undefined | null,
  permissions: ReadonlySet<string>,
  tabKeys: readonly string[],
): string[] {
  const excluded = new Set([...tabKeys, '/more']);
  let stored: string[] = [];
  if (typeof window !== 'undefined') {
    try {
      const raw = window.localStorage.getItem(MOBILE_RECENT_STORAGE_KEY);
      const parsed = raw ? (JSON.parse(raw) as unknown) : [];
      if (Array.isArray(parsed)) {
        stored = parsed.filter(
          (item): item is string =>
            typeof item === 'string' && !excluded.has(item) && canAccessPath(item, permissions),
        );
      }
    } catch {
      stored = [];
    }
  }
  if (stored.length >= 4) return stored.slice(0, 4);

  const recommended = (role && ROLE_RECOMMENDED_SHORTCUTS[role]) || ROLE_RECOMMENDED_SHORTCUTS.customer_admin;
  const combined = [...stored];
  for (const path of recommended) {
    if (combined.length >= 4) break;
    if (!excluded.has(path) && !combined.includes(path) && canAccessPath(path, permissions)) {
      combined.push(path);
    }
  }
  for (const link of NAV_LINKS) {
    if (combined.length >= 4) break;
    if (!excluded.has(link.key) && !combined.includes(link.key) && canAccessPath(link.key, permissions)) {
      combined.push(link.key);
    }
  }
  return combined.slice(0, 4);
}
