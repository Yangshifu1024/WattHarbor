import { apiBase, DEFAULT_DEV_ACCOUNT, DEV_ACCOUNT_STORAGE_KEY, developmentLogin } from './config';
import type { UserLogin } from './models';

export class ApiError extends Error {
  status?: number;
  code?: number;
  data?: any;

  constructor(message: string, status?: number, code?: number, data?: any) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.data = data;
  }
}

export type HttpMethod = 'GET' | 'HEAD' | 'POST' | 'PUT' | 'DELETE' | 'PATCH';

const TOKEN_KEY = 'wh_user_token';
const REFRESH_TOKEN_KEY = 'wh_user_refresh_token';
const USER_KEY = 'wh_user_profile';

export interface SessionSnapshot {
  token: string;
  refreshToken: string;
  generation: number;
  developmentAccount: string;
  developmentLogin: boolean;
  paymentMode: string;
}

type SessionListener = (snapshot: SessionSnapshot) => void;

function readStorage(key: string): string {
  try {
    return window.localStorage.getItem(key) || '';
  } catch {
    return '';
  }
}

function writeStorage(key: string, value: string): void {
  try {
    window.localStorage.setItem(key, value);
  } catch {
    // 忽略存储配额或隐私模式异常。
  }
}

function removeStorage(key: string): void {
  try {
    window.localStorage.removeItem(key);
  } catch {
    // 忽略存储异常。
  }
}

function buildRequestUrl(path: string, method: HttpMethod, data?: Record<string, unknown>): string {
  const baseUrl = apiBase + path;
  if ((method === 'GET' || method === 'HEAD') && data && typeof data === 'object') {
    const params = new URLSearchParams();
    for (const [key, value] of Object.entries(data)) {
      if (value !== undefined && value !== null) {
        params.append(key, String(value));
      }
    }
    const qs = params.toString();
    return qs ? `${baseUrl}${baseUrl.includes('?') ? '&' : '?'}${qs}` : baseUrl;
  }
  return baseUrl;
}

export class SessionStore {
  token: string = readStorage(TOKEN_KEY);
  refreshToken: string = readStorage(REFRESH_TOKEN_KEY);
  generation = 0;
  developmentLogin: boolean = developmentLogin;
  paymentMode = '';
  private _runtimeLoaded = false;
  private _runtimePromise: Promise<void> | null = null;
  private _refreshPromise: Promise<void> | null = null;
  private _loggingOut = false;
  private listeners = new Set<SessionListener>();

  hydrate(): void {
    this.token = readStorage(TOKEN_KEY);
    this.refreshToken = readStorage(REFRESH_TOKEN_KEY);
    this.notify();
  }

  async loadRuntimeConfig(): Promise<void> {
    if (this._runtimeLoaded) return;
    if (this._runtimePromise) return this._runtimePromise;
    this._runtimePromise = (async () => {
      try {
        const data = await this.rawRequest<{ login_mode?: string; payment_mode?: string }>('GET', '/user/runtime');
        this.developmentLogin = data?.login_mode === 'development';
        this.paymentMode = typeof data?.payment_mode === 'string' ? data.payment_mode : '';
        this._runtimeLoaded = true;
        this.notify();
      } catch {
        // 运行时配置获取失败时保留构建期默认值，下次登录仍可重试。
      }
    })();
    try {
      await this._runtimePromise;
    } finally {
      this._runtimePromise = null;
    }
  }

  getSnapshot(): SessionSnapshot {
    return {
      token: this.token,
      refreshToken: this.refreshToken,
      generation: this.generation,
      developmentAccount: this.getDevelopmentAccount(),
      developmentLogin: this.developmentLogin,
      paymentMode: this.paymentMode,
    };
  }

  getDevelopmentAccount(): string {
    return readStorage(DEV_ACCOUNT_STORAGE_KEY) || DEFAULT_DEV_ACCOUNT;
  }

  setDevelopmentAccount(account: string): void {
    writeStorage(DEV_ACCOUNT_STORAGE_KEY, account);
    this.notify();
  }

  subscribe(listener: SessionListener): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private notify(): void {
    const snapshot = this.getSnapshot();
    for (const listener of this.listeners) {
      listener(snapshot);
    }
  }

  saveSession(session: { token: string; refresh_token: string }): void {
    this.token = session.token;
    this.refreshToken = session.refresh_token;
    writeStorage(TOKEN_KEY, session.token);
    writeStorage(REFRESH_TOKEN_KEY, session.refresh_token);
    this.notify();
  }

  clearSession(): void {
    this.token = '';
    this.refreshToken = '';
    removeStorage(TOKEN_KEY);
    removeStorage(REFRESH_TOKEN_KEY);
    removeStorage(USER_KEY);
    this.notify();
  }

  async login(): Promise<UserLogin> {
    if (!this._runtimeLoaded) {
      await this.loadRuntimeConfig();
    }
    if (!this.developmentLogin) {
      throw new ApiError('当前 H5 环境未启用开发登录；正式微信登录请使用微信小程序。');
    }
    const generation = ++this.generation;
    const account = this.getDevelopmentAccount();
    const session = await this.rawRequest<UserLogin>('POST', '/user/auth/login', { code: `dev:${account}` });
    if (generation !== this.generation || this._loggingOut) {
      await this.rawRequest('POST', '/user/auth/logout', undefined, session.refresh_token).catch(() => {});
      throw new Error('登录已取消');
    }
    if (!session || typeof session.user_id !== 'string' || !/^[1-9]\d{0,19}$/.test(session.user_id)) {
      throw new Error('用户编号响应格式不正确，请重新登录');
    }
    this.saveSession(session);
    return session;
  }

  async refreshSession(): Promise<void> {
    if (this._refreshPromise) return this._refreshPromise;
    if (!this.refreshToken) throw new Error('请重新登录');
    const generation = this.generation;
    this._refreshPromise = (async () => {
      const session = await this.rawRequest<UserLogin>('POST', '/user/auth/refresh', undefined, this.refreshToken);
      if (generation !== this.generation) {
        await this.rawRequest('POST', '/user/auth/logout', undefined, session.refresh_token).catch(() => {});
        throw new Error('登录状态已改变');
      }
      this.saveSession(session);
    })();
    try {
      await this._refreshPromise;
    } catch (error) {
      const status = (error as ApiError)?.status;
      if (generation === this.generation && (status === 401 || status === 403)) {
        this.clearSession();
      }
      throw error;
    } finally {
      this._refreshPromise = null;
    }
  }

  async logout(): Promise<void> {
    this._loggingOut = true;
    try {
      if (this._refreshPromise) await this._refreshPromise.catch(() => {});
      try {
        if (this.refreshToken) {
          await this.rawRequest('POST', '/user/auth/logout', undefined, this.refreshToken).catch(() => {});
        }
      } finally {
        this.generation++;
        this.clearSession();
      }
    } finally {
      this._loggingOut = false;
    }
  }

  async request<T = any>(
    method: HttpMethod,
    path: string,
    data?: Record<string, unknown>,
    auth = true,
  ): Promise<T> {
    if (auth && this._loggingOut) throw new Error('正在退出登录');
    const generation = this.generation;
    const token = auth ? this.token : '';
    try {
      return await this.rawRequest<T>(method, path, data, token);
    } catch (error) {
      const status = (error as ApiError)?.status;
      if (!auth || status !== 401 || generation !== this.generation || this._loggingOut) throw error;
      if (this.token === token) await this.refreshSession();
      if (generation !== this.generation || this._loggingOut) throw new Error('登录状态已改变');
      return this.rawRequest<T>(method, path, data, this.token);
    }
  }

  async rawRequest<T = any>(
    method: HttpMethod,
    path: string,
    data?: Record<string, unknown>,
    token = '',
  ): Promise<T> {
    const url = buildRequestUrl(path, method, data);
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (token) headers.Authorization = `Bearer ${token}`;
    let response: Response;
    try {
      response = await fetch(url, {
        method,
        headers,
        body: method === 'GET' || method === 'HEAD' || data === undefined ? undefined : JSON.stringify(data),
      });
    } catch (error) {
      throw new ApiError((error as Error)?.message || '网络连接失败');
    }
    let body: any = null;
    try {
      body = await response.json();
    } catch {
      body = null;
    }
    if (response.ok && body && body.code === 0) {
      return body.data as T;
    }
    throw new ApiError(body?.message || '请求失败', response.status, body?.code, body?.data);
  }
}

export const session = new SessionStore();

export interface PaymentRequest {
  provider?: string;
  merchantOrderNo?: string;
  timeStamp?: string;
  nonceStr?: string;
  package?: string;
  signType?: string;
  paySign?: string;
}

/** H5 仅支持开发模拟支付，经会话接口确认并支持访问令牌过期后刷新重试。 */
export async function executeH5Payment(
  params: PaymentRequest,
  confirmFn: (message: string) => boolean = (msg) => window.confirm(msg),
): Promise<{ errMsg: string }> {
  if (params.provider !== 'simulation') {
    throw new Error('H5 当前仅支持本地模拟支付；微信支付需在微信端配置商户');
  }
  const accepted = confirmFn('开发模拟支付：确认后由服务端处理真实业务回调，不会扣取真实资金。');
  if (!accepted) {
    const cancelError = new Error('requestPayment:fail cancel') as Error & { errMsg?: string };
    cancelError.errMsg = 'requestPayment:fail cancel';
    throw cancelError;
  }
  await session.request('POST', '/user/development/payments/confirm', {
    merchant_order_no: params.merchantOrderNo,
  });
  return { errMsg: 'requestPayment:ok' };
}
