import { act, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter, Outlet, Route, Routes, useLocation } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import { AdminViewportProvider, ADMIN_VIEW_MODE_KEY, MOBILE_BREAKPOINT_QUERY } from '../../src/context/AdminViewportContext';
import { useMobileListPagination } from '../../src/hooks/useMobileListPagination';
import MainLayout from '../../src/layouts/MainLayout';
import MobileHub from '../../src/mobile/pages/MobileHub';
import MobileSecurity from '../../src/mobile/pages/MobileSecurity';
import { resolveMobileTabs, isPrimaryMobileRoute } from '../../src/mobile/layout/mobileNavConfig';
import { fetchAuthorizedMobileBadges } from '../../src/mobile/layout/useMobileBadges';
import { MobilePortMatrix } from '../../src/mobile/components/MobilePortMatrix';
import { MobileDateRangeField } from '../../src/mobile/components/MobileDateRangeField';

function mockViewportMedia(isMobile: boolean) {
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: query === MOBILE_BREAKPOINT_QUERY ? isMobile : false,
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
}

function seedRole(role: string, roleName: string, permissions: string[]) {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-mob');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-mob');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({
      admin_user_id: 12,
      username: `user_${role}`,
      display_name: roleName,
      role,
      role_name: roleName,
      permissions,
    }),
  );
}

function PathTracker() {
  const { pathname } = useLocation();
  return <div data-testid="current-path">{pathname}</div>;
}

function renderMobileShell(initialPath: string) {
  return render(
    <ConfigProvider>
      <AdminViewportProvider>
        <AntApp>
          <MemoryRouter initialEntries={[initialPath]}>
            <AdminSessionProvider>
              <Routes>
                <Route path="/login" element={<div>LOGIN_VIEW</div>} />
                <Route path="/" element={<><PathTracker /><MainLayout /></>}>
                  <Route index element={<div>MOB_DASHBOARD</div>} />
                  <Route path="more" element={<MobileHub />} />
                  <Route path="orders" element={<div>MOB_ORDERS</div>} />
                  <Route path="devices" element={<div>MOB_DEVICES</div>} />
                  <Route path="alerts" element={<div>MOB_ALERTS</div>} />
                  <Route path="stations" element={<div>MOB_STATIONS</div>} />
                  <Route path="casework" element={<div>MOB_CASEWORK</div>} />
                  <Route path="users" element={<div>MOB_USERS</div>} />
                  <Route path="billing" element={<div>MOB_BILLING</div>} />
                  <Route path="exports" element={<div>MOB_EXPORTS</div>} />
                  <Route path="vendors" element={<div>MOB_VENDORS</div>} />
                  <Route path="security" element={<MobileSecurity />} />
                </Route>
              </Routes>
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </AdminViewportProvider>
    </ConfigProvider>,
  );
}

describe('阶段 1：双形态视口、方案 A 动态底栏、红点权限隔离与基础组件', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
    mockViewportMedia(false);
    vi.spyOn(clientModule.adminSession, 'syncProfile').mockResolvedValue(false);
  });

  afterEach(() => {
    mockViewportMedia(false);
  });

  it('按 4 类内置角色与自定义权限动态装配底栏并补齐兜底入口', () => {
    const opsTabs = resolveMobileTabs(
      'customer_ops',
      new Set(['dashboard.read', 'device.read', 'station.read', 'alert.read']),
    );
    expect(opsTabs.map((t) => t.key)).toEqual(['/', '/devices', '/stations', '/alerts', '/more']);

    const csTabs = resolveMobileTabs(
      'customer_cs',
      new Set(['dashboard.read', 'feedback.read', 'order.read', 'user.read']),
    );
    expect(csTabs.map((t) => t.key)).toEqual(['/', '/casework', '/orders', '/users', '/more']);

    const finTabs = resolveMobileTabs(
      'customer_finance',
      new Set(['dashboard.read', 'finance.refund.read', 'order.read', 'export.create']),
    );
    expect(finTabs.map((t) => t.key)).toEqual(['/', '/billing', '/orders', '/exports', '/more']);

    // 未知角色且仅持有少量权限时按全局兜底顺序装配且末尾固定“全部”
    const trimmedTabs = resolveMobileTabs('custom_limited', new Set(['fault.read', 'vendor.read']));
    expect(trimmedTabs.map((t) => t.key)).toEqual(['/casework', '/vendors', '/more']);
    expect(isPrimaryMobileRoute('/vendors', trimmedTabs)).toBe(true);
    expect(isPrimaryMobileRoute('/security', trimmedTabs)).toBe(false);
  });

  it('useMobileBadges 严格按权限发请求，无权限队列绝不请求且单接口失败静默降级', async () => {
    const calls: string[] = [];
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (path, params) => {
      calls.push(`${path}${params ? '?' + JSON.stringify(params) : ''}`);
      if (path === '/api/v1/admin/feedback') return { total: 4 };
      if (path === '/api/v1/admin/device-fault-reports') throw new Error('network error');
      return { total: 0 };
    });

    const badges = await fetchAuthorizedMobileBadges(
      new Set(['feedback.read', 'fault.read', 'alert.read', 'dashboard.read']),
      new AbortController().signal,
    );

    expect(calls.some((u) => u.includes('/dashboard') || u.includes('/billing/'))).toBe(false);
    expect(calls.some((u) => u.includes('/alerts') && u.includes('"status":"active"'))).toBe(true);
    expect(calls.some((u) => u.includes('/feedback'))).toBe(true);
    expect(calls.some((u) => u.includes('/device-fault-reports'))).toBe(true);
    expect(badges.alerts).toBe(0);
    expect(badges.feedback).toBe(4);
    expect(badges.faults).toBe(0);
    expect(badges.casework).toBe(4);
  });

  it('视口 <=768px 渲染移动端外壳与动态底栏，二级页隐藏底栏，支持切换桌面版并切回', async () => {
    const user = userEvent.setup();
    mockViewportMedia(true);
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (path, params) => {
      if (path === '/api/v1/admin/alerts' && (params as { status?: string } | undefined)?.status === 'active') {
        return { total: 3 };
      }
      return { total: 0 };
    });

    seedRole('customer_ops', '运营人员', [
      'dashboard.read',
      'device.read',
      'station.read',
      'alert.read',
      'vendor.read',
    ]);

    renderMobileShell('/');

    const tabNav = await screen.findByRole('navigation', { name: '移动端主导航' });
    expect(within(tabNav).getByRole('button', { name: '概览' })).toBeInTheDocument();
    expect(within(tabNav).getByRole('button', { name: '设备' })).toBeInTheDocument();
    expect(within(tabNav).getByRole('button', { name: '站点' })).toBeInTheDocument();
    expect(within(tabNav).getByRole('button', { name: '告警' })).toBeInTheDocument();
    expect(within(tabNav).getByRole('button', { name: '全部' })).toBeInTheDocument();
    expect(within(tabNav).getByLabelText('待办 3 项')).toBeInTheDocument();

    // 点击“全部”查看所有功能图标并进入二级子页，确认底栏自动隐藏且顶栏出现返回按钮
    await user.click(within(tabNav).getByRole('button', { name: '全部' }));
    const opsSection = await screen.findByRole('region', { name: '设备运维' });
    const vendorBtn = within(opsSection).getByRole('button', { name: '厂商' });
    expect(vendorBtn).toBeInTheDocument();

    await user.click(vendorBtn);
    expect(await screen.findByText('MOB_VENDORS')).toBeInTheDocument();
    expect(screen.queryByRole('navigation', { name: '移动端主导航' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '返回' })).toBeInTheDocument();

    // 返回上一页后重新通过底栏切回「设备」与「全部」
    await user.click(screen.getByRole('button', { name: '返回' }));
    const navAgain = await screen.findByRole('navigation', { name: '移动端主导航' });
    await user.click(within(navAgain).getByRole('button', { name: '设备' }));
    expect(await screen.findByText('MOB_DEVICES')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '返回' })).not.toBeInTheDocument();

    // 在「全部」页手动切换至桌面版，并可在桌面账号菜单切回移动版
    await user.click(within(navAgain).getByRole('button', { name: '全部' }));
    await user.click(await screen.findByText('桌面版'));
    await waitFor(() => {
      expect(window.localStorage.getItem(ADMIN_VIEW_MODE_KEY)).toBe('desktop');
      expect(screen.getByRole('menu', { name: '后台导航' })).toBeInTheDocument();
    });

    await user.click(screen.getByRole('button', { name: '账号菜单' }));
    await user.click(await screen.findByText('切换至移动版'));
    await waitFor(() => {
      expect(window.localStorage.getItem(ADMIN_VIEW_MODE_KEY)).toBe('mobile');
      expect(screen.getByRole('navigation', { name: '移动端主导航' })).toBeInTheDocument();
    });
  });

  it('useMobileListPagination 在加载更多后执行静默轮询时原地合并而不清空后续页', async () => {
    let batch = 1;
    const { result } = renderHook(() =>
      useMobileListPagination<{ id: number; status: string }>({
        pageSize: 2,
        getKey: (item) => item.id,
        fetchPage: async (page) => {
          if (page === 1) {
            return {
              total: 3,
              items: [
                { id: 1, status: batch === 1 ? 'charging' : 'completed' },
                { id: 2, status: 'completed' },
              ],
            };
          }
          return {
            total: 3,
            items: [{ id: 3, status: 'charging' }],
          };
        },
      }),
    );

    await waitFor(() => expect(result.current.items).toHaveLength(2));
    await act(async () => {
      await result.current.loadMore();
    });
    expect(result.current.items.map((i) => i.id)).toEqual([1, 2, 3]);
    expect(result.current.hasMore).toBe(false);

    batch = 2;
    await act(async () => {
      await result.current.silentRefreshLoaded();
    });

    expect(result.current.items).toEqual([
      { id: 1, status: 'completed' },
      { id: 2, status: 'completed' },
      { id: 3, status: 'charging' },
    ]);
  });

  it('MobilePortMatrix 点击端口格展开当前状态与采样时间，MobileDateRangeField 支持快选胶囊', async () => {
    const user = userEvent.setup();
    const onRangeChange = vi.fn();
    render(
      <ConfigProvider>
        <AntApp>
          <MobilePortMatrix
            ports={[
              { port_no: 1, status_code: 0, status_at: '2026-12-01T08:00:00Z' },
              { port_no: 2, status_code: 1, status_at: '2026-12-01T09:00:00Z' },
            ]}
          />
          <MobileDateRangeField onChange={onRangeChange} />
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(screen.getByRole('button', { name: '端口 2：充电' }));
    expect(screen.getByText(/端口 2：充电/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '近 7 天' }));
    expect(onRangeChange).toHaveBeenCalledTimes(1);
    const [start, end] = onRangeChange.mock.calls[0][0];
    expect(end.diff(start, 'day')).toBe(6);
  });
});
