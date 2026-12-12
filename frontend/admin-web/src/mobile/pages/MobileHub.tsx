import {
  DesktopOutlined,
  LogoutOutlined,
  MobileOutlined,
  RightOutlined,
  SafetyCertificateOutlined,
  SkinOutlined,
  UserOutlined,
} from '@ant-design/icons';
import { App, Avatar, Button, Segmented, Typography } from 'antd';
import { useMemo, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { adminSession, apiPost } from '../../api/client';
import { useAdminSession } from '../../context/AdminSessionContext';
import { type ThemeMode, useAdminTheme } from '../../context/AdminThemeContext';
import { type ViewMode, useAdminViewport } from '../../context/AdminViewportContext';
import { NAV_LINKS, NAV_SECTIONS } from '../../routes/navConfig';
import { linkIcons, sectionIcons } from '../../routes/navIcons';
import { holdsPermission } from '../../utils/adminPermissions';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { readRecentModules, resolveMobileTabs } from '../layout/mobileNavConfig';
import { useMobileBadgesContext } from '../layout/useMobileBadges';

const linkMap = new Map(NAV_LINKS.map((item) => [item.key, item]));

/**
 * 移动端「全部功能（/more）」应用中心：
 * 包含身份卡片、最近访问（每项带专属图标）、5 分组 3 列宫格（复用 linkIcons 映射，带待办红点）、主题与显示模式切换及退出确认。
 */
export default function MobileHub() {
  const { message } = App.useApp();
  const navigate = useNavigate();
  const { profile, permissions } = useAdminSession();
  const { mode: themeMode, setMode: setThemeMode } = useAdminTheme();
  const { mode: viewMode, setMode: setViewMode } = useAdminViewport();
  const { badges } = useMobileBadgesContext();
  const [logoutOpen, setLogoutOpen] = useState(false);
  const [loggingOut, setLoggingOut] = useState(false);

  const tabs = useMemo(
    () => resolveMobileTabs(profile?.role, permissions),
    [profile?.role, permissions],
  );
  const recentPaths = useMemo(
    () => readRecentModules(profile?.role, permissions, tabs.map((item) => item.key)),
    [profile?.role, permissions, tabs],
  );

  const visibleSections = useMemo(
    () =>
      NAV_SECTIONS.map((section) => ({
        ...section,
        children: section.children.filter((link) => holdsPermission(permissions, link.permission)),
      })).filter((section) => section.children.length > 0),
    [permissions],
  );

  const badgeCountForPath = (path: string): number => {
    if (path === '/alerts') return badges.alerts;
    if (path === '/casework') return badges.casework;
    if (path === '/billing') return badges.billing;
    return 0;
  };

  const handleLogout = async () => {
    if (loggingOut) return;
    setLoggingOut(true);
    try {
      const epoch = adminSession.epoch();
      await apiPost('/api/v1/admin/auth/logout').catch(() => undefined);
      if (await adminSession.clear(epoch)) {
        setLogoutOpen(false);
        navigate('/login', { replace: true });
      }
    } catch {
      message.error('退出登录失败，请重试');
    } finally {
      setLoggingOut(false);
    }
  };

  return (
    <div>
      {/* 1. 管理员身份卡片 */}
      <div
        className="wh-mob-hub-section"
        style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12 }}
      >
        <div style={{ display: 'flex', alignItems: 'center', gap: 10, minWidth: 0 }}>
          <Avatar size={42} icon={<UserOutlined />} style={{ backgroundColor: 'var(--admin-primary)', flexShrink: 0 }} />
          <div style={{ minWidth: 0 }}>
            <div style={{ fontSize: 15, fontWeight: 600, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
              {profile?.display_name?.trim() || profile?.username || 'admin'}
            </div>
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              {profile?.role_name || profile?.role || '后台管理员'}
            </Typography.Text>
          </div>
        </div>
        <Button
          size="small"
          icon={<SafetyCertificateOutlined />}
          onClick={() => navigate('/security')}
        >
          账号安全
        </Button>
      </div>

      {/* 2. 最近访问 / 推荐快捷入口 */}
      {recentPaths.length > 0 && (
        <section className="wh-mob-hub-section" aria-label="最近访问与推荐入口">
          <div className="wh-mob-hub-section-title">
            <span>最近访问与快捷入口</span>
          </div>
          <div className="wh-mob-hub-grid">
            {recentPaths.map((path) => {
              const item = linkMap.get(path);
              if (!item) return null;
              const badge = badgeCountForPath(path);
              return (
                <button
                  key={path}
                  type="button"
                  className="wh-mob-hub-tile"
                  onClick={() => navigate(path)}
                >
                  {badge > 0 && (
                    <span className="wh-mob-hub-tile-badge" aria-label={`待办 ${badge} 项`}>{badge > 99 ? '99+' : badge}</span>
                  )}
                  <span className="wh-mob-hub-tile-icon" aria-hidden="true">{linkIcons[path]}</span>
                  <span className="wh-mob-hub-tile-label">{item.label}</span>
                </button>
              );
            })}
          </div>
        </section>
      )}

      {/* 3. 分组功能宫格（按 navConfig 分组且每项展示专属图标） */}
      {visibleSections.map((section) => (
        <section key={section.key} className="wh-mob-hub-section" aria-label={section.label}>
          <div className="wh-mob-hub-section-title">
            {sectionIcons[section.key]}
            <span>{section.label}</span>
          </div>
          <div className="wh-mob-hub-grid">
            {section.children.map((link) => {
              const badge = badgeCountForPath(link.key);
              return (
                <button
                  key={link.key}
                  type="button"
                  className="wh-mob-hub-tile"
                  onClick={() => navigate(link.key)}
                >
                  {badge > 0 && (
                    <span className="wh-mob-hub-tile-badge" aria-label={`待办 ${badge} 项`}>{badge > 99 ? '99+' : badge}</span>
                  )}
                  <span className="wh-mob-hub-tile-icon" aria-hidden="true">{linkIcons[link.key]}</span>
                  <span className="wh-mob-hub-tile-label">{link.label}</span>
                </button>
              );
            })}
          </div>
        </section>
      ))}

      {/* 4. 显示、主题与会话设置 */}
      <section className="wh-mob-hub-section" aria-label="显示与会话设置">
        <div className="wh-mob-hub-section-title">
          <SkinOutlined />
          <span>显示与会话设置</span>
        </div>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
            <Typography.Text style={{ fontSize: 13 }}>主题外观</Typography.Text>
            <Segmented<ThemeMode>
              size="small"
              value={themeMode}
              onChange={(val) => setThemeMode(val)}
              options={[
                { label: '跟随系统', value: 'system' },
                { label: '浅色', value: 'light' },
                { label: '深色', value: 'dark' },
              ]}
            />
          </div>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
            <Typography.Text style={{ fontSize: 13 }}>
              {viewMode === 'desktop' ? <DesktopOutlined /> : <MobileOutlined />} 显示模式
            </Typography.Text>
            <Segmented<ViewMode>
              size="small"
              value={viewMode}
              onChange={(val) => setViewMode(val)}
              options={[
                { label: '自动', value: 'auto' },
                { label: '移动版', value: 'mobile' },
                { label: '桌面版', value: 'desktop' },
              ]}
            />
          </div>
          <Button
            type="text"
            block
            onClick={() => navigate('/security')}
            style={{
              height: 44,
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              paddingInline: 8,
              borderTop: '1px solid var(--admin-border-subtle)',
            }}
          >
            <span>账号安全（改密 / 双因素认证）</span>
            <RightOutlined style={{ fontSize: 12 }} />
          </Button>
          <Button
            danger
            block
            icon={<LogoutOutlined />}
            style={{ minHeight: 44 }}
            onClick={() => setLogoutOpen(true)}
          >
            退出登录
          </Button>
        </div>
      </section>

      <MobileConfirmSheet
        open={logoutOpen}
        onClose={() => setLogoutOpen(false)}
        onConfirm={() => void handleLogout()}
        title="退出管理后台"
        danger
        loading={loggingOut}
        confirmText="确认退出"
        warning="退出后将清除当前浏览器的管理员登录凭证，需要重新登录。"
      />
    </div>
  );
}
