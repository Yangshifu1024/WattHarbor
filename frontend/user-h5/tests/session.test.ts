import { describe, expect, it, vi } from 'vitest';
import { executeH5Payment, SessionStore } from '../src/api/session';

function jsonResponse(status: number, body: unknown) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('SessionStore 会话与并发保护', () => {
  it('GET 请求自动将 query 参数编码到 URL 中', async () => {
    const store = new SessionStore();
    const fetchSpy = vi.fn(async () => jsonResponse(200, { code: 0, data: { items: [] } }));
    vi.stubGlobal('fetch', fetchSpy);

    await store.request('GET', '/user/station/nearby', { page: 2, page_size: 20, empty: undefined }, false);
    const [url, init] = fetchSpy.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/api/v1/user/station/nearby?page=2&page_size=20');
    expect(init.method).toBe('GET');
    expect(init.body).toBeUndefined();
  });

  it('并发 401 请求共享同一次 refresh 并用新访问令牌重试', async () => {
    const store = new SessionStore();
    store.saveSession({ token: 'old-access', refresh_token: 'old-refresh' });

    let refreshes = 0;
    let releaseRefresh!: () => void;
    const refreshGate = new Promise<void>((resolve) => {
      releaseRefresh = resolve;
    });

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith('/user/auth/refresh')) {
          refreshes++;
          await refreshGate;
          return jsonResponse(200, {
            code: 0,
            data: { token: 'new-access', refresh_token: 'new-refresh', user_id: '7', is_new_user: false },
          });
        }
        const auth = (init?.headers as Record<string, string>)?.Authorization;
        if (auth === 'Bearer old-access') {
          return jsonResponse(401, { code: 1001, message: 'expired' });
        }
        return jsonResponse(200, { code: 0, data: { value: 42 } });
      }),
    );

    const p1 = store.request('GET', '/user/a');
    const p2 = store.request('GET', '/user/b');
    await vi.waitFor(() => expect(refreshes).toBe(1));
    releaseRefresh();

    expect(await p1).toEqual({ value: 42 });
    expect(await p2).toEqual({ value: 42 });
    expect(store.token).toBe('new-access');
    expect(store.refreshToken).toBe('new-refresh');
  });

  it('短暂网络失败保留会话，401 刷新失败清除会话', async () => {
    const store = new SessionStore();
    store.saveSession({ token: 'old-access', refresh_token: 'old-refresh' });

    let permanent = false;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.endsWith('/user/auth/refresh')) {
          if (!permanent) throw new Error('offline');
          return jsonResponse(401, { code: 1001, message: 'expired' });
        }
        return jsonResponse(401, { code: 1001, message: 'expired' });
      }),
    );

    await expect(store.request('GET', '/user/a')).rejects.toThrow(/offline/);
    expect(window.localStorage.getItem('wh_user_refresh_token')).toBe('old-refresh');

    permanent = true;
    await expect(store.request('GET', '/user/a')).rejects.toThrow(/expired/);
    expect(store.token).toBe('');
    expect(window.localStorage.getItem('wh_user_refresh_token')).toBeNull();
  });

  it('logout 即使在注销接口失败时也递增代际并清理本地会话', async () => {
    const store = new SessionStore();
    store.saveSession({ token: 'old-access', refresh_token: 'old-refresh' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(401, { code: 1001, message: 'expired' })),
    );
    const prevGen = store.generation;
    await store.logout();
    expect(store.generation).toBe(prevGen + 1);
    expect(store.token).toBe('');
    expect(window.localStorage.getItem('wh_user_token')).toBeNull();
    expect(window.localStorage.getItem('wh_user_refresh_token')).toBeNull();
  });

  it('executeH5Payment 非模拟支付直接拒绝，取消不请求服务端', async () => {
    await expect(executeH5Payment({ package: 'prepay_id=abc' })).rejects.toThrow(/本地模拟支付/);
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);
    await expect(
      executeH5Payment({ provider: 'simulation', merchantOrderNo: 'P10001' }, () => false),
    ).rejects.toThrow(/cancel/);
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('login() 自动拉取 /user/runtime，development 模式允许登录，wechat 模式拒绝登录', async () => {
    const devStore = new SessionStore();
    devStore.developmentLogin = false;
    const devFetch = vi.fn(async (url: string) => {
      if (url.endsWith('/user/runtime')) {
        return jsonResponse(200, { code: 0, data: { login_mode: 'development', payment_mode: 'simulation' } });
      }
      if (url.endsWith('/user/auth/login')) {
        return jsonResponse(200, {
          code: 0,
          data: { token: 'dev-tok', refresh_token: 'dev-ref', user_id: '1001', is_new_user: false },
        });
      }
      return jsonResponse(404, { code: 404, message: 'not found' });
    });
    vi.stubGlobal('fetch', devFetch);

    const logged = await devStore.login();
    expect(logged.user_id).toBe('1001');
    expect(devStore.developmentLogin).toBe(true);
    expect(devStore.paymentMode).toBe('simulation');
    expect(devFetch).toHaveBeenCalledTimes(2);

    const wxStore = new SessionStore();
    wxStore.developmentLogin = true;
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(200, { code: 0, data: { login_mode: 'wechat', payment_mode: 'disabled' } })),
    );
    await expect(wxStore.login()).rejects.toThrow(/未启用开发登录/);
    expect(wxStore.developmentLogin).toBe(false);
  });
});
