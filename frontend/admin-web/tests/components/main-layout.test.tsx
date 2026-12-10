import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import MainLayout from '../../src/layouts/MainLayout';

function seedSession(permissions: string[]) {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-nav');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-nav');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({
      admin_user_id: 1,
      username: 'ops_admin',
      display_name: '运维主管',
      role: 'customer_ops',
      role_name: '运营人员',
      permissions,
    }),
  );
}

function renderLayout(initialPath: string) {
  return render(
    <ConfigProvider>
      <AntApp>
        <MemoryRouter initialEntries={[initialPath]}>
          <AdminSessionProvider>
            <Routes>
              <Route path="/login" element={<div>LOGIN_PAGE</div>} />
              <Route path="/" element={<MainLayout />}>
                <Route index element={<div>PAGE_DASHBOARD</div>} />
                <Route path="orders" element={<div>PAGE_ORDERS</div>} />
                <Route path="vendors" element={<div>PAGE_VENDORS</div>} />
                <Route path="security" element={<div>PAGE_SECURITY</div>} />
              </Route>
            </Routes>
          </AdminSessionProvider>
        </MemoryRouter>
      </AntApp>
    </ConfigProvider>,
  );
}

function mockMatchMedia(matchesMobile: boolean) {
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: query === '(max-width: 900px)' ? matchesMobile : false,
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

describe('MainLayout 深色侧边导航与层级标题', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
    mockMatchMedia(false);
    vi.spyOn(clientModule.adminSession, 'syncProfile').mockResolvedValue(false);
  });

  afterEach(() => {
    mockMatchMedia(false);
  });

  it('按权限过滤深色侧边菜单，自动展开当前分组并渲染层级页面标题', () => {
    seedSession(['dashboard.read', 'order.read', 'vendor.read']);
    const { container } = renderLayout('/orders');

    const nav = screen.getByRole('menu', { name: '后台导航' });
    expect(nav).toHaveClass('ant-menu-dark');

    // 仅展示有权限的入口，隐藏无权限分组与子项
    expect(within(nav).getByText('仪表盘')).toBeInTheDocument();
    expect(within(nav).getByText('充电运营')).toBeInTheDocument();
    expect(within(nav).getByText('充电订单')).toBeInTheDocument();
    expect(within(nav).getByText('设备运维')).toBeInTheDocument();
    expect(within(nav).queryByText('站点')).not.toBeInTheDocument();
    expect(within(nav).queryByText('用户运营')).not.toBeInTheDocument();
    expect(within(nav).queryByText('财务管理')).not.toBeInTheDocument();
    expect(within(nav).queryByText('系统管理')).not.toBeInTheDocument();

    // 当前路由所属菜单项高亮
    expect(container.querySelector('.ant-menu-item-selected')?.textContent).toContain('充电订单');

    // 顶栏呈现「分组 / 页面名」层级标题
    const heading = screen.getByLabelText('页面位置');
    expect(within(heading).getByText('充电运营')).toBeInTheDocument();
    expect(within(heading).getByText('/')).toBeInTheDocument();
    expect(within(heading).getByRole('heading', { level: 3, name: '充电订单' })).toBeInTheDocument();
  });

  it('点击分组仅展开子菜单不强制跳转，点击子项与一级页正确更新层级与单级标题', async () => {
    const user = userEvent.setup();
    seedSession(['dashboard.read', 'order.read', 'vendor.read']);
    renderLayout('/orders');

    const nav = screen.getByRole('menu', { name: '后台导航' });
    await user.click(within(nav).getByText('设备运维'));
    // 展开其他分组时页面停留在充电订单
    expect(screen.getByText('PAGE_ORDERS')).toBeInTheDocument();

    // 点击子菜单跳转到厂商并更新层级标题
    const vendorItem = await within(nav).findByText('厂商');
    await user.click(vendorItem);
    expect(await screen.findByText('PAGE_VENDORS')).toBeInTheDocument();
    const heading = screen.getByLabelText('页面位置');
    expect(within(heading).getByText('设备运维')).toBeInTheDocument();
    expect(within(heading).getByRole('heading', { level: 3, name: '厂商' })).toBeInTheDocument();

    // 跳转到仪表盘后仅展示单级标题
    await user.click(within(nav).getByText('仪表盘'));
    expect(await screen.findByText('PAGE_DASHBOARD')).toBeInTheDocument();
    expect(within(screen.getByLabelText('页面位置')).queryByText('/')).not.toBeInTheDocument();
    expect(within(screen.getByLabelText('页面位置')).getByRole('heading', { level: 3, name: '仪表盘' })).toBeInTheDocument();
  });

  it('访问账号安全页时仅显示单级标题且不误高亮其他菜单', () => {
    seedSession(['dashboard.read', 'order.read']);
    const { container } = renderLayout('/security');

    expect(screen.getByText('PAGE_SECURITY')).toBeInTheDocument();
    const heading = screen.getByLabelText('页面位置');
    expect(within(heading).queryByText('/')).not.toBeInTheDocument();
    expect(within(heading).getByRole('heading', { level: 3, name: '账号安全' })).toBeInTheDocument();
    expect(container.querySelector('.ant-menu-item-selected')).toBeNull();
  });

  it('桌面端支持折叠/展开侧边栏，窄屏下切换为抽屉导航并在跳转后自动收起', async () => {
    const user = userEvent.setup();
    seedSession(['dashboard.read', 'order.read']);

    const { container, unmount } = renderLayout('/orders');
    const sider = container.querySelector('.layout-sider');
    expect(sider).not.toBeNull();
    expect(sider).not.toHaveClass('ant-layout-sider-collapsed');

    await user.click(screen.getByRole('button', { name: '收起侧边导航' }));
    expect(container.querySelector('.layout-sider')).toHaveClass('ant-layout-sider-collapsed');
    expect(screen.getByRole('button', { name: '展开侧边导航' })).toBeInTheDocument();
    unmount();

    // 切换为窄屏断点验证抽屉模式
    mockMatchMedia(true);
    const mobile = renderLayout('/orders');
    expect(mobile.container.querySelector('.layout-sider')).toBeNull();

    await user.click(screen.getByRole('button', { name: '打开导航菜单' }));
    const drawerNav = await screen.findByRole('menu', { name: '后台导航' });
    await user.click(within(drawerNav).getByText('仪表盘'));
    expect(await screen.findByText('PAGE_DASHBOARD')).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '打开导航菜单' })).toBeInTheDocument();
    });
  });
});
