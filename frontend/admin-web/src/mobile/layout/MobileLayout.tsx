import '../styles/mobile.css';
import { ArrowLeftOutlined, ThunderboltOutlined } from '@ant-design/icons';
import { Button } from 'antd';
import { useEffect, useMemo } from 'react';
import { Outlet, useLocation, useNavigate } from 'react-router-dom';
import { adminSession, apiGet } from '../../api/client';
import type { SessionProfile } from '../../api/session';
import { ErrorBoundary } from '../../components/ErrorBoundary';
import { ThemeToggle } from '../../components/ThemeToggle';
import { useAdminSession } from '../../context/AdminSessionContext';
import { NAV_LINKS, resolveDefaultPath } from '../../routes/navConfig';
import { isPrimaryMobileRoute, recordRecentModule, resolveMobileTabs } from './mobileNavConfig';
import { MobileTabBar } from './MobileTabBar';
import { MobileBadgesContext, useMobileBadges } from './useMobileBadges';

/**
 * WattHarbor 管理后台移动端外壳：
 * 一级页面（角色动态底栏入口与“全部”）展示品牌/标题顶栏与底部 TabBar；
 * 二级子页（如低频配置页、账号安全）自动隐藏底栏并切换为顶部返回栏。
 */
export default function MobileLayout() {
  const { token, profile: adminInfo, permissions } = useAdminSession();
  const sessionEpoch = adminSession.epoch();
  const navigate = useNavigate();
  const location = useLocation();
  const { pathname } = location;

  useEffect(() => {
    void adminSession.syncProfile(() => apiGet<SessionProfile>('/api/v1/admin/auth/me')).catch(() => undefined);
  }, [sessionEpoch]);

  useEffect(() => {
    if (!token) navigate('/login', { state: { from: location }, replace: true });
  }, [token, sessionEpoch, navigate, location]);

  const tabs = useMemo(
    () => resolveMobileTabs(adminInfo?.role, permissions),
    [adminInfo?.role, permissions],
  );
  const isPrimary = isPrimaryMobileRoute(pathname, tabs);

  useEffect(() => {
    recordRecentModule(
      pathname,
      tabs.map((item) => item.key),
    );
  }, [pathname, tabs]);

  const badgesValue = useMobileBadges(permissions, Boolean(token));

  const selectedLink = NAV_LINKS.find(
    (link) => pathname === link.key || (link.key !== '/' && pathname.startsWith(`${link.key}/`)),
  );
  const activeTab = tabs.find((tab) => tab.key === pathname);
  const pageTitle =
    pathname === '/more'
      ? '全部功能'
      : pathname === '/security'
        ? '账号安全'
        : activeTab?.label || selectedLink?.label || 'WattHarbor';

  const fromTab = Boolean((location.state as { fromTab?: boolean } | null)?.fromTab);
  const showBackButton = !isPrimary || (pathname !== '/' && pathname !== '/more' && !fromTab);

  const handleBack = () => {
    if (typeof window !== 'undefined' && window.history.length > 1) {
      navigate(-1);
      return;
    }
    navigate(isPrimary ? '/' : '/more', { replace: true });
  };

  return (
    <MobileBadgesContext.Provider value={badgesValue}>
      <div className="wh-mob-shell">
        <header className="wh-mob-header">
          <div className="wh-mob-header-left">
            {showBackButton ? (
              <>
                <Button
                  type="text"
                  className="wh-mob-back-btn"
                  aria-label="返回"
                  icon={<ArrowLeftOutlined />}
                  onClick={handleBack}
                >
                  <span>返回</span>
                </Button>
                <h1 className="wh-mob-header-title">{pageTitle}</h1>
              </>
            ) : (
              <>
                <span className="wh-mob-brand-mark" aria-hidden="true">
                  <ThunderboltOutlined />
                </span>
                <h1 className="wh-mob-header-title">{pageTitle}</h1>
              </>
            )}
          </div>
          <div className="wh-mob-header-actions">
            <ThemeToggle />
          </div>
        </header>

        <main className={`wh-mob-content ${isPrimary ? 'wh-mob-content-with-tabbar' : 'wh-mob-content-no-tabbar'}`}>
          <ErrorBoundary
            resetKey={`${sessionEpoch ?? 'anon'}:${pathname}`}
            onHome={() => navigate(resolveDefaultPath(permissions), { replace: true })}
          >
            <Outlet key={sessionEpoch ?? 'anon'} />
          </ErrorBoundary>
        </main>

        {isPrimary && (
          <MobileTabBar
            tabs={tabs}
            activePath={pathname}
            badges={badgesValue.badges}
            onSelect={(path) => navigate(path, { state: { fromTab: true } })}
          />
        )}
      </div>
    </MobileBadgesContext.Provider>
  );
}
