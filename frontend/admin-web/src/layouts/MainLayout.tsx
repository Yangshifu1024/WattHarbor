import { Outlet, useNavigate, useLocation } from 'react-router-dom';
import { Layout, Menu, Avatar, Button, Dropdown, Typography, type MenuProps } from 'antd';
import {
  DashboardOutlined, AlertOutlined, GiftOutlined, AccountBookOutlined,
  SettingOutlined, UserOutlined, LogoutOutlined, ThunderboltOutlined, SafetyCertificateOutlined,
  ShoppingCartOutlined, PayCircleOutlined, EnvironmentOutlined, ToolOutlined, LayoutOutlined,
  TeamOutlined, CreditCardOutlined, TagOutlined, NotificationOutlined,
  FundOutlined, DownloadOutlined, ShopOutlined, WarningOutlined, CustomerServiceOutlined,
  UserSwitchOutlined, SafetyOutlined, AuditOutlined, MonitorOutlined,
} from '@ant-design/icons';
import { useEffect, useLayoutEffect, useRef, type ReactNode } from 'react';
import { apiGet, apiPost, adminSession } from '../api/client';
import { type SessionProfile } from '../api/session';
import { useAdminSession } from '../context/AdminSessionContext';
import { DASHBOARD_NAV, NAV_LINKS, NAV_SECTIONS, resolveDefaultPath } from '../routes/navConfig';
import { ErrorBoundary } from '../components/ErrorBoundary';
import { holdsPermission } from '../utils/adminPermissions';

const { Header, Content } = Layout;
const { Text } = Typography;

type NavLink = { key: string; icon?: ReactNode; label: string; permission: string | readonly string[] };
type NavSection = { key: string; icon: ReactNode; label: string; children: NavLink[] };

const sectionIcons: Record<string, ReactNode> = {
  charge: <ThunderboltOutlined />,
  users: <GiftOutlined />,
  finance: <AccountBookOutlined />,
  'device-ops': <AlertOutlined />,
  system: <SettingOutlined />,
};

const linkIcons: Record<string, ReactNode> = {
  '/': <DashboardOutlined />,
  '/orders': <ShoppingCartOutlined />,
  '/payment-orders': <PayCircleOutlined />,
  '/stations': <EnvironmentOutlined />,
  '/devices': <ToolOutlined />,
  '/templates': <LayoutOutlined />,
  '/users': <TeamOutlined />,
  '/online-cards': <CreditCardOutlined />,
  '/coupons': <TagOutlined />,
  '/announcements': <NotificationOutlined />,
  '/billing': <FundOutlined />,
  '/exports': <DownloadOutlined />,
  '/vendors': <ShopOutlined />,
  '/alerts': <WarningOutlined />,
  '/casework': <CustomerServiceOutlined />,
  '/admin-users': <UserSwitchOutlined />,
  '/roles': <SafetyOutlined />,
  '/audit-logs': <AuditOutlined />,
  '/diagnostics': <MonitorOutlined />,
};

const dashboard: NavLink = { ...DASHBOARD_NAV, icon: linkIcons[DASHBOARD_NAV.key] };
const sections: NavSection[] = NAV_SECTIONS.map((section) => ({
  key: section.key,
  icon: sectionIcons[section.key],
  label: section.label,
  children: section.children.map((link) => ({ ...link, icon: linkIcons[link.key] })),
}));
const links: NavLink[] = NAV_LINKS.map((link) => ({ ...link, icon: linkIcons[link.key] }));

export default function MainLayout() {
  const { token, profile: adminInfo, permissions } = useAdminSession();
  const sessionEpoch = adminSession.epoch();
  useEffect(() => {
    // 进入会话时同步身份；登录和续期响应已经包含最新权限，无需按窗口焦点重复查询。
    void adminSession.syncProfile(() => apiGet<SessionProfile>('/api/v1/admin/auth/me')).catch(() => undefined);
  }, [sessionEpoch]);
  const navigate = useNavigate();
  const location = useLocation();
  const { pathname } = location;
  useEffect(() => {
    // 其他标签页或拦截器清掉令牌后，storage/会话事件会更新 token，此处立即离开后台并保留来源路径。
    if (!token) navigate('/login', { state: { from: location }, replace: true });
  }, [token, sessionEpoch, navigate, location]);

  const onLogout = async () => {
    const epoch = adminSession.epoch();
    await apiPost('/api/v1/admin/auth/logout').catch(() => undefined);
    if (await adminSession.clear(epoch)) navigate('/login', { replace: true });
  };
  const allowed = (required: string | readonly string[]) => holdsPermission(permissions, required);
  const visibleSections = sections.map(section => ({ ...section, children: section.children.filter(link => allowed(link.permission)) }))
    .filter(section => section.children.length > 0);
  const selectedLink = links.find(link => pathname === link.key || link.key !== '/' && pathname.startsWith(link.key + '/'));
  const pageTitle = pathname === '/security' ? '账号安全' : selectedLink?.label;
  const activeSection = visibleSections.find(section => section.children.some(link => link.key === selectedLink?.key));
  const primaryItems: MenuProps['items'] = [
    ...(allowed(dashboard.permission) ? [{ key: dashboard.key, icon: dashboard.icon, label: dashboard.label }] : []),
    ...visibleSections.map(section => ({ key: section.key, icon: section.icon, label: section.label })),
  ];
  const primarySelected = activeSection?.key ?? (selectedLink?.key === dashboard.key && allowed(dashboard.permission) ? dashboard.key : '');
  const secondaryItems: MenuProps['items'] = (activeSection?.children ?? []).map(link => ({ key: link.key, icon: link.icon, label: link.label }));

  const openPrimary = (key: string) => {
    if (key === dashboard.key) {
      navigate(dashboard.key);
      return;
    }
    const section = visibleSections.find(item => item.key === key);
    if (!section || section.children.length === 0) return;
    if (section.key === activeSection?.key) return;
    navigate(section.children[0].key);
  };

  const headerRef = useRef<HTMLDivElement>(null);
  const subRef = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const header = headerRef.current;
    const sub = subRef.current;
    if (!header || !sub) return;
    const align = () => {
      const selected = header.querySelector<HTMLElement>('.layout-navigation-primary .ant-menu-item-selected');
      const first = sub.querySelector<HTMLElement>('.ant-menu-item');
      if (!selected || !first) return;
      const pad = Number.parseFloat(sub.style.paddingLeft || '0') || 0;
      const next = Math.max(0, pad + selected.getBoundingClientRect().left - first.getBoundingClientRect().left);
      if (Math.abs(next - pad) > 0.5) sub.style.paddingLeft = `${Math.round(next)}px`;
    };
    align();
    const observer = new ResizeObserver(align);
    observer.observe(header);
    return () => observer.disconnect();
  }, [primarySelected, pathname]);

  return (
    <Layout style={{ minHeight: '100vh' }}>
      <Header className="layout-header" style={{ height: 'auto', lineHeight: 'normal', padding: 0 }}>
        <div className="layout-header-frame" ref={headerRef}>
          <div className="layout-header-top">
            <div className="layout-heading">
              <Text strong className="layout-brand">WattHarbor ·</Text>
              {pageTitle && <Typography.Title level={3} className="layout-page-title">{pageTitle}</Typography.Title>}
            </div>
            <Menu
              mode="horizontal"
              className="layout-navigation layout-navigation-primary"
              aria-label="后台导航"
              selectedKeys={primarySelected ? [primarySelected] : []}
              items={primaryItems}
              onClick={({ key }) => openPrimary(key)}
            />
            <Dropdown
              trigger={['click']}
              menu={{
                items: [
                  { key: 'security', icon: <SafetyCertificateOutlined />, label: '账号安全', onClick: () => navigate('/security') },
                  { key: 'logout', icon: <LogoutOutlined />, label: '退出', onClick: onLogout },
                ],
              }}
            >
              <Button type="text" aria-label="账号菜单" style={{ height: 'auto', display: 'flex', alignItems: 'center', gap: 8, flexShrink: 0 }}>
                <Avatar icon={<UserOutlined />} />
                <span>{adminInfo?.display_name?.trim() || adminInfo?.username || 'admin'}</span>
                <Text type="secondary" style={{ fontSize: 12 }}>{adminInfo?.role_name || adminInfo?.role || ''}</Text>
              </Button>
            </Dropdown>
          </div>
          {secondaryItems.length > 0 && (
            <div className="layout-header-sub" ref={subRef}>
              <Menu
                mode="horizontal"
                disabledOverflow
                className="layout-navigation layout-navigation-secondary"
                aria-label={activeSection ? `${activeSection.label}子菜单` : '子菜单'}
                selectedKeys={selectedLink && allowed(selectedLink.permission) ? [selectedLink.key] : []}
                items={secondaryItems}
                onClick={({ key }) => navigate(key)}
              />
            </div>
          )}
        </div>
      </Header>
      <Content>
        {/* 会话代际变化表示其他标签页已登出或换号，更换 key 卸掉上一账号挂载的页面数据。 */}
        <ErrorBoundary
          resetKey={`${sessionEpoch ?? 'anon'}:${pathname}`}
          onHome={() => navigate(resolveDefaultPath(permissions), { replace: true })}
        >
          <Outlet key={sessionEpoch ?? 'anon'} />
        </ErrorBoundary>
      </Content>
    </Layout>
  );
}
