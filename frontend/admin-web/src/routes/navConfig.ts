export type NavLinkConfig = {
  key: string;
  label: string;
  permission: string | readonly string[];
};

export type NavSectionConfig = {
  key: string;
  label: string;
  children: NavLinkConfig[];
};

export const DASHBOARD_NAV: NavLinkConfig = {
  key: '/',
  label: '仪表盘',
  permission: 'dashboard.read',
};

export const NAV_SECTIONS: NavSectionConfig[] = [
  {
    key: 'charge',
    label: '充电运营',
    children: [
      { key: '/orders', label: '充电订单', permission: 'order.read' },
      { key: '/payment-orders', label: '支付订单', permission: 'order.read' },
      { key: '/stations', label: '站点', permission: 'station.read' },
      { key: '/devices', label: '设备', permission: 'device.read' },
      { key: '/device-param-templates', label: '参数模板', permission: 'device.read' },
      { key: '/templates', label: '模板', permission: 'pricing.read' },
      { key: '/insurance-settings', label: '充电保险配置', permission: 'insurance.config.read' },
    ],
  },
  {
    key: 'users',
    label: '用户运营',
    children: [
      { key: '/users', label: '充电用户', permission: 'user.read' },
      { key: '/online-cards', label: '在线卡', permission: 'user.read' },
      // 优惠券与活动规则是两项权限。持有任一项即可进入，页面再按页签请求。
      { key: '/coupons', label: '优惠券', permission: ['coupon.read', 'coupon.activity.read'] },
      { key: '/announcements', label: '公告', permission: 'announcement.read' },
    ],
  },
  {
    key: 'finance',
    label: '财务管理',
    children: [
      // 钱包风控、退款队列和财务只读分属不同权限，入口按并集显示。
      { key: '/billing', label: '财务', permission: ['finance.read', 'finance.wallet_risk.review', 'finance.refund.read'] },
      { key: '/exports', label: '数据导出', permission: ['finance.read', 'export.create'] },
    ],
  },
  {
    key: 'device-ops',
    label: '设备运维',
    children: [
      { key: '/vendors', label: '厂商', permission: 'vendor.read' },
      { key: '/alerts', label: '告警', permission: 'alert.read' },
      { key: '/casework', label: '反馈报修', permission: ['feedback.read', 'fault.read'] },
    ],
  },
  {
    key: 'system',
    label: '系统管理',
    children: [
      { key: '/admin-users', label: '管理员', permission: 'admin_user.read' },
      { key: '/roles', label: '角色权限', permission: 'admin_user.read' },
      { key: '/audit-logs', label: '审计日志', permission: 'audit.read' },
      { key: '/diagnostics', label: '运行诊断', permission: 'audit.read' },
    ],
  },
];

export const NAV_LINKS: NavLinkConfig[] = [
  DASHBOARD_NAV,
  ...NAV_SECTIONS.flatMap((section) => section.children),
];

/**
 * resolveDefaultPath 根据当前权限集合解析默认首页路径。
 * 优先落到仪表盘（需 dashboard.read），否则返回导航中第一个有权限的页面，均无权限时落到账号安全页。
 */
export function resolveDefaultPath(granted: ReadonlySet<string>): string {
  for (const link of NAV_LINKS) {
    const req = link.permission;
    if (typeof req === 'string' ? granted.has(req) : req.some((code) => granted.has(code))) {
      return link.key;
    }
  }
  return '/security';
}

/**
 * findRoutePermission 返回路径对应的权限要求；无需特定权限（如 /security）返回 null。
 */
export function findRoutePermission(pathname: string): string | readonly string[] | null {
  if (pathname === '/security') return null;
  const matched = NAV_LINKS.find(
    (link) => pathname === link.key || (link.key !== '/' && pathname.startsWith(`${link.key}/`)),
  );
  return matched ? matched.permission : null;
}
