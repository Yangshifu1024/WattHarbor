import { Outlet, useNavigate, useLocation } from 'react-router-dom';
import { Layout, Menu, Avatar, Button, Dropdown, Drawer, Typography, type MenuProps } from 'antd';
import {
  DashboardOutlined, AlertOutlined, GiftOutlined, AccountBookOutlined,
  SettingOutlined, UserOutlined, LogoutOutlined, ThunderboltOutlined, SafetyCertificateOutlined,
  ShoppingCartOutlined, PayCircleOutlined, EnvironmentOutlined, ToolOutlined, LayoutOutlined,
  TeamOutlined, CreditCardOutlined, TagOutlined, NotificationOutlined,
  FundOutlined, DownloadOutlined, ShopOutlined, WarningOutlined, CustomerServiceOutlined,
  UserSwitchOutlined, SafetyOutlined, AuditOutlined, MonitorOutlined,
  MenuFoldOutlined, MenuUnfoldOutlined,
} from '@ant-design/icons';
import { useEffect, useState, type ReactNode } from 'react';
import { apiGet, apiPost, adminSession } from '../api/client';
import { type SessionProfile } from '../api/session';
import { useAdminSession } from '../context/AdminSessionContext';
import { DASHBOARD_NAV, NAV_LINKS, NAV_SECTIONS, resolveDefaultPath } from '../routes/navConfig';
import { ErrorBoundary } from '../components/ErrorBoundary';
import { ThemeToggle } from '../components/ThemeToggle';
import { holdsPermission } from '../utils/adminPermissions';

const { Header, Sider, Content } = Layout;
const { Text } = Typography;

const MOBILE_MEDIA_QUERY = '(max-width: 900px)';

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
  '/insurance-settings': <SafetyCertificateOutlined />,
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

/** 读取当前视口是否为窄屏布局；在无 matchMedia 的精简单测沙盒中安全回退为桌面态。 */
function readIsMobileViewport(): boolean {
  if (typeof window === 'undefined') return false;
  if (typeof window.matchMedia === 'function') {
    return window.matchMedia(MOBILE_MEDIA_QUERY).matches;
  }
  return typeof window.innerWidth === 'number' ? window.innerWidth <= 900 : false;
}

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
  const visibleSections = sections
    .map((section) => ({ ...section, children: section.children.filter((link) => allowed(link.permission)) }))
    .filter((section) => section.children.length > 0);
  const selectedLink = links.find((link) => pathname === link.key || (link.key !== '/' && pathname.startsWith(link.key + '/')));
  const pageTitle = pathname === '/security' ? '账号安全' : selectedLink?.label;
  const activeSection = visibleSections.find((section) => section.children.some((link) => link.key === selectedLink?.key));
  const activeSectionKey = activeSection?.key;

  const [isMobile, setIsMobile] = useState(readIsMobileViewport);
  const [collapsed, setCollapsed] = useState(false);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [openKeys, setOpenKeys] = useState<string[]>(() => (activeSectionKey ? [activeSectionKey] : []));
  const [trackedSectionKey, setTrackedSectionKey] = useState(activeSectionKey);

  // 路由切换到新分组时自动展开所属分组，保留用户已手动展开的其他分组，同时允许用户手动收起当前分组。
  if (activeSectionKey !== trackedSectionKey) {
    setTrackedSectionKey(activeSectionKey);
    if (activeSectionKey && !openKeys.includes(activeSectionKey)) {
      setOpenKeys([...openKeys, activeSectionKey]);
    }
  }

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const media = window.matchMedia(MOBILE_MEDIA_QUERY);
    const update = (matches: boolean) => {
      setIsMobile(matches);
      if (!matches) setDrawerOpen(false);
    };
    const onChange = (event: MediaQueryListEvent) => update(event.matches);
    if (typeof media.addEventListener === 'function') {
      media.addEventListener('change', onChange);
      return () => media.removeEventListener('change', onChange);
    }
    return undefined;
  }, []);

  const menuItems: MenuProps['items'] = [
    ...(allowed(dashboard.permission) ? [{ key: dashboard.key, icon: dashboard.icon, label: dashboard.label }] : []),
    ...visibleSections.map((section) => ({
      key: section.key,
      icon: section.icon,
      label: section.label,
      children: section.children.map((link) => ({
        key: link.key,
        icon: link.icon,
        label: link.label,
      })),
    })),
  ];

  const selectedKeys = selectedLink && allowed(selectedLink.permission) ? [selectedLink.key] : [];

  const onMenuClick: MenuProps['onClick'] = ({ key }) => {
    navigate(key);
    if (isMobile) setDrawerOpen(false);
  };

  const onBrandClick = () => {
    navigate(resolveDefaultPath(permissions));
    if (isMobile) setDrawerOpen(false);
  };

  const renderSiderContent = (isCollapsed: boolean) => (
    <>
      <button
        type="button"
        className="layout-sider-brand"
        aria-label="WattHarbor 首页"
        onClick={onBrandClick}
      >
        <span className="layout-brand-mark" aria-hidden="true">
          <ThunderboltOutlined />
        </span>
        {!isCollapsed && <span className="layout-brand-text">WattHarbor</span>}
      </button>
      <div className="layout-sider-menu">
        <Menu
          theme="dark"
          mode="inline"
          className="layout-navigation"
          aria-label="后台导航"
          selectedKeys={selectedKeys}
          // 折叠态不传受控 openKeys，由 Ant Design 以悬浮子菜单处理，避免收起瞬间浮层误弹。
          {...(!isCollapsed ? { openKeys, onOpenChange: setOpenKeys } : {})}
          items={menuItems}
          onClick={onMenuClick}
        />
      </div>
    </>
  );

  return (
    <Layout className="layout-shell" style={{ minHeight: '100vh' }}>
      {!isMobile ? (
        <Sider
          theme="dark"
          width={220}
          collapsedWidth={64}
          collapsed={collapsed}
          trigger={null}
          className="layout-sider"
        >
          {renderSiderContent(collapsed)}
        </Sider>
      ) : (
        <Drawer
          placement="left"
          open={drawerOpen}
          onClose={() => setDrawerOpen(false)}
          width={220}
          closable={false}
          className="layout-sider-drawer"
          styles={{ body: { padding: 0, background: 'var(--admin-sider-bg)' } }}
        >
          <div className="layout-drawer-inner">
            {renderSiderContent(false)}
          </div>
        </Drawer>
      )}
      <Layout className="layout-main">
        <Header className="layout-header">
          <div className="layout-header-left">
            <Button
              type="text"
              className="layout-sider-trigger"
              aria-label={isMobile ? (drawerOpen ? '关闭导航菜单' : '打开导航菜单') : (collapsed ? '展开侧边导航' : '收起侧边导航')}
              icon={(isMobile ? !drawerOpen : collapsed) ? <MenuUnfoldOutlined /> : <MenuFoldOutlined />}
              onClick={() => (isMobile ? setDrawerOpen((prev) => !prev) : setCollapsed((prev) => !prev))}
            />
            {pageTitle && (
              <div className="layout-heading" aria-label="页面位置">
                {activeSection && (
                  <>
                    <Text type="secondary" className="layout-heading-section">{activeSection.label}</Text>
                    <span className="layout-heading-separator" aria-hidden="true">/</span>
                  </>
                )}
                <Typography.Title level={3} className="layout-page-title">{pageTitle}</Typography.Title>
              </div>
            )}
          </div>
          <div className="layout-header-actions">
            <ThemeToggle />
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
        </Header>
        <Content className="layout-content">
          {/* 会话代际变化表示其他标签页已登出或换号，更换 key 卸掉上一账号挂载的页面数据。 */}
          <ErrorBoundary
            resetKey={`${sessionEpoch ?? 'anon'}:${pathname}`}
            onHome={() => navigate(resolveDefaultPath(permissions), { replace: true })}
          >
            <Outlet key={sessionEpoch ?? 'anon'} />
          </ErrorBoundary>
        </Content>
      </Layout>
    </Layout>
  );
}
