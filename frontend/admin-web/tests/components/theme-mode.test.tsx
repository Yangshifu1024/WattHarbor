import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp } from 'antd';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import { ADMIN_THEME_KEY, AdminThemeProvider, DARK_MEDIA_QUERY } from '../../src/context/AdminThemeContext';
import MainLayout from '../../src/layouts/MainLayout';
import LoginPage from '../../src/pages/Login';

type MediaListener = (event: MediaQueryListEvent) => void;

function createMatchMediaController(initialDark: boolean) {
  let darkMatches = initialDark;
  const listeners = new Set<MediaListener>();

  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      get matches() {
        return query === DARK_MEDIA_QUERY ? darkMatches : false;
      },
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn((type: string, cb: MediaListener) => {
        if (type === 'change' && query === DARK_MEDIA_QUERY) listeners.add(cb);
      }),
      removeEventListener: vi.fn((type: string, cb: MediaListener) => {
        if (type === 'change' && query === DARK_MEDIA_QUERY) listeners.delete(cb);
      }),
      dispatchEvent: vi.fn(),
    })),
  });

  return {
    emit(nextDark: boolean) {
      darkMatches = nextDark;
      const event = { matches: nextDark, media: DARK_MEDIA_QUERY } as MediaQueryListEvent;
      for (const listener of [...listeners]) {
        listener(event);
      }
    },
  };
}

function seedSession() {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-theme');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-theme');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({
      admin_user_id: 1,
      username: 'theme_admin',
      display_name: '主题管理员',
      role: 'super_admin',
      role_name: '超级管理员',
      permissions: ['dashboard.read'],
    }),
  );
}

function renderWithTheme(initialPath: string) {
  return render(
    <AdminThemeProvider>
      <AntApp>
        <MemoryRouter initialEntries={[initialPath]}>
          <AdminSessionProvider>
            <Routes>
              <Route path="/login" element={<LoginPage />} />
              <Route path="/" element={<MainLayout />}>
                <Route index element={<div>DASHBOARD</div>} />
              </Route>
            </Routes>
          </AdminSessionProvider>
        </MemoryRouter>
      </AntApp>
    </AdminThemeProvider>,
  );
}

describe('AdminThemeProvider 与主题切换', () => {
  beforeEach(() => {
    window.localStorage.clear();
    document.documentElement.removeAttribute('data-theme');
    document.documentElement.style.colorScheme = '';
    let meta = document.querySelector('meta[name="theme-color"]');
    if (!meta) {
      meta = document.createElement('meta');
      meta.setAttribute('name', 'theme-color');
      document.head.appendChild(meta);
    }
    meta.setAttribute('content', '#1677ff');
    vi.spyOn(clientModule.adminSession, 'syncProfile').mockResolvedValue(false);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('默认跟随系统深浅色并响应系统主题实时变化', () => {
    const media = createMatchMediaController(true);
    seedSession();
    renderWithTheme('/');

    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(document.documentElement.style.colorScheme).toBe('dark');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#141414');

    act(() => {
      media.emit(false);
    });
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(document.documentElement.style.colorScheme).toBe('light');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#1677ff');
  });

  it('顶栏支持手动切换主题、持久化并在重新挂载后保持不被系统变化覆盖', async () => {
    const user = userEvent.setup();
    const media = createMatchMediaController(false);
    seedSession();

    const first = renderWithTheme('/');
    expect(document.documentElement.dataset.theme).toBe('light');

    await user.click(screen.getByRole('button', { name: '切换主题' }));
    await user.click(await screen.findByText('深色主题'));

    expect(window.localStorage.getItem(ADMIN_THEME_KEY)).toBe('dark');
    expect(document.documentElement.dataset.theme).toBe('dark');

    // 手动锁定深色后，系统保持浅色或触发切换仍维持深色
    act(() => {
      media.emit(false);
    });
    expect(document.documentElement.dataset.theme).toBe('dark');

    // 重新挂载应保持本地偏好
    first.unmount();
    renderWithTheme('/');
    expect(document.documentElement.dataset.theme).toBe('dark');

    // 切回跟随系统后响应当前系统主题（浅色）
    await user.click(screen.getByRole('button', { name: '切换主题' }));
    await user.click(await screen.findByText('跟随系统'));
    expect(window.localStorage.getItem(ADMIN_THEME_KEY)).toBe('system');
    expect(document.documentElement.dataset.theme).toBe('light');
  });

  it('登录页右上角支持切换主题且响应跨标签页 storage 同步', async () => {
    const user = userEvent.setup();
    createMatchMediaController(false);
    renderWithTheme('/login');

    await user.click(screen.getByRole('button', { name: '切换主题' }));
    await user.click(await screen.findByText('深色主题'));
    expect(document.documentElement.dataset.theme).toBe('dark');

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: ADMIN_THEME_KEY,
          newValue: 'light',
        }),
      );
    });
    expect(document.documentElement.dataset.theme).toBe('light');
  });
});
