import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter, Outlet, Route, Routes } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import LoginPage from '../../src/pages/Login';

const ordersRenderSpy = vi.fn();

vi.mock('../../src/layouts/MainLayout', () => ({
  default: function MockLayout() {
    return (
      <div data-testid="main-layout">
        <Outlet />
      </div>
    );
  },
}));

vi.mock('../../src/pages/Dashboard', () => ({
  default: function MockDashboard() {
    return <div>MOCK_DASHBOARD</div>;
  },
}));

vi.mock('../../src/pages/Orders', () => ({
  default: function MockOrders() {
    ordersRenderSpy();
    return <div>MOCK_ORDERS</div>;
  },
}));

import App from '../../src/App';

function renderWithProviders(ui: React.ReactElement) {
  return render(
    <ConfigProvider>
      <AntApp>{ui}</AntApp>
    </ConfigProvider>,
  );
}

describe('LoginPage 与路由权限守卫', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
    ordersRenderSpy.mockClear();
  });

  it('登录支持 MFA 两步验证并在完成后回跳原站内路径', async () => {
    const user = userEvent.setup();
    const apiPostSpy = vi.spyOn(clientModule, 'apiPost').mockImplementation(async (path) => {
      if (path === '/api/v1/admin/auth/login') {
        return { mfa_required: true, mfa_challenge: 'chg-1', admin_user_id: 0, role: '', permissions: [] };
      }
      return {
        token: 'tok-1',
        refresh_token: 'ref-1',
        admin_user_id: 10,
        role: 'customer_ops',
        permissions: ['order.read'],
      };
    });

    renderWithProviders(
      <MemoryRouter initialEntries={[{ pathname: '/login', state: { from: { pathname: '/orders', search: '?page=2' } } }]}>
        <AdminSessionProvider>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orders" element={<div>ORDERS_TARGET</div>} />
            <Route path="*" element={<div>FALLBACK_TARGET</div>} />
          </Routes>
        </AdminSessionProvider>
      </MemoryRouter>,
    );

    await user.type(screen.getByPlaceholderText('用户名'), 'ops');
    await user.type(screen.getByPlaceholderText('密码'), 'secret-pass-123');
    await user.click(screen.getByRole('button', { name: /登\s*录/ }));

    expect(await screen.findByPlaceholderText('6 位动态验证码')).toBeInTheDocument();
    await user.type(screen.getByPlaceholderText('6 位动态验证码'), '123456');
    await user.click(screen.getByRole('button', { name: '验证并登录' }));

    expect(await screen.findByText('ORDERS_TARGET')).toBeInTheDocument();
    expect(apiPostSpy).toHaveBeenCalledTimes(2);
    expect(window.localStorage.getItem(ADMIN_TOKEN_KEY)).toBe('tok-1');
  });

  it('拦截外部或非法回跳路径，已登录直接进入可访问默认页', async () => {
    window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-existing');
    window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-1');
    window.localStorage.setItem(
      ADMIN_PROFILE_KEY,
      JSON.stringify({ admin_user_id: 1, role: 'customer_ops', permissions: ['order.read'] }),
    );

    renderWithProviders(
      <MemoryRouter initialEntries={[{ pathname: '/login', state: { from: 'https://evil.example/steal' } }]}>
        <AdminSessionProvider>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/orders" element={<div>DEFAULT_ORDERS</div>} />
            <Route path="/" element={<div>HOME_ROOT</div>} />
          </Routes>
        </AdminSessionProvider>
      </MemoryRouter>,
    );

    expect(await screen.findByText('DEFAULT_ORDERS')).toBeInTheDocument();
  });

  it('无 dashboard.read 权限访问首页自动跳转到首个有权限菜单', async () => {
    window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-1');
    window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-1');
    window.localStorage.setItem(
      ADMIN_PROFILE_KEY,
      JSON.stringify({ admin_user_id: 2, role: 'customer_ops', permissions: ['order.read'] }),
    );

    renderWithProviders(
      <MemoryRouter initialEntries={['/']}>
        <App />
      </MemoryRouter>,
    );

    await waitFor(() => {
      expect(screen.getByText('MOCK_ORDERS')).toBeInTheDocument();
    });
  });

  it('无对应页面权限直连 URL 时渲染 403 且不挂载业务组件', async () => {
    window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-1');
    window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-1');
    window.localStorage.setItem(
      ADMIN_PROFILE_KEY,
      JSON.stringify({ admin_user_id: 3, role: 'customer_cs', permissions: ['feedback.read'] }),
    );

    renderWithProviders(
      <MemoryRouter initialEntries={['/orders']}>
        <App />
      </MemoryRouter>,
    );

    expect(await screen.findByText('无访问权限')).toBeInTheDocument();
    expect(ordersRenderSpy).not.toHaveBeenCalled();
  });
});
