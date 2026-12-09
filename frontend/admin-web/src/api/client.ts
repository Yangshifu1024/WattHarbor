import axios, { type AxiosError, type AxiosInstance } from 'axios';
import { apiErrorMessage } from './errorMessage';
import {
  ADMIN_SESSION_EVENT,
  ADMIN_TOKEN_KEY,
  createSessionManager,
  SessionExpired,
  type SessionTokens,
} from './session';
import type { InternalAxiosRequestConfig } from 'axios';

const BASE = import.meta.env?.VITE_API_BASE || '';

export interface ApiEnvelope<T = unknown> {
  code: number;
  message: string;
  data: T | null;
  request_id: string;
}

export const http: AxiosInstance = axios.create({
  baseURL: BASE,
  timeout: 15_000,
});

let sessionQueue: Promise<unknown> = Promise.resolve();
const sessionLock = async <T,>(action: () => Promise<T>): Promise<T> => {
  if (navigator.locks) return await navigator.locks.request('cp-admin-session', action);
  const next = sessionQueue.then(action, action);
  sessionQueue = next.catch(() => undefined);
  return next;
};
export const adminSession = createSessionManager(localStorage, sessionLock, () => window.dispatchEvent(new Event(ADMIN_SESSION_EVENT)), () => crypto.randomUUID());
type SessionRequest = InternalAxiosRequestConfig & { sessionEpoch?: string | null; sentToken?: string; retried?: boolean };
const createsSession = (url?: string) => url === '/api/v1/admin/auth/login' || url === '/api/v1/admin/auth/mfa';
const isExpiredSession = (error: unknown) => error instanceof SessionExpired || (axios.isAxiosError(error) && error.response?.status === 401);
const requestSessionTokens = async (refresh: string): Promise<SessionTokens> => {
  const response = await axios.post<ApiEnvelope<SessionTokens>>(`${BASE}/api/v1/admin/auth/refresh`, { refresh_token: refresh }, { timeout: 15000 });
  if (!response.data.data || response.data.code !== 0) throw new SessionExpired('登录已过期，请重新登录');
  return response.data.data;
};
const expireSession = async (expected: string | null) => {
  // 清理后由 RequireAuth 经 React Router 跳转 /login，避免整页刷新并保留原访问路径。
  await adminSession.clear(expected);
};

http.interceptors.request.use(async (cfg: SessionRequest) => {
  if (cfg.sessionEpoch === undefined) cfg.sessionEpoch = adminSession.epoch();
  if (cfg.sessionEpoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开页面');
  if (!createsSession(cfg.url)) {
    try {
      await adminSession.ensureFresh(cfg.sessionEpoch, requestSessionTokens);
    } catch (error) {
      if (isExpiredSession(error)) await expireSession(cfg.sessionEpoch);
      if (axios.isAxiosError(error)) error.message = apiErrorMessage(error.response?.status, error.response?.data, error.code);
      throw error;
    }
  }
  if (cfg.sessionEpoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开页面');
  const t = localStorage.getItem(ADMIN_TOKEN_KEY);
  if (t) cfg.headers.Authorization = `Bearer ${t}`;
  cfg.sentToken = t || '';
  return cfg;
});

http.interceptors.response.use(
  (resp) => {
    const cfg = resp.config as SessionRequest;
    if (cfg.sessionEpoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开页面');
    // 文件成功体是 Blob，没有业务信封的 code。按 code 判断会把文件当成失败。
    // HTTP 错误仍进入下方错误拦截器，再把 Blob 里的 JSON 文本还原成信封。
    if (cfg.responseType === 'blob' && resp.data instanceof Blob) return resp;
    const env = resp.data as ApiEnvelope;
    if (env && env.code !== 0) {
      const err = new Error(env.message || 'api error') as Error & { code?: number; request_id?: string };
      err.code = env.code;
      err.request_id = env.request_id;
      throw err;
    }
    return resp;
  },
  async (err: AxiosError) => {
    if (!axios.isAxiosError(err)) return Promise.reject(err);
    if (err.response && err.config?.responseType === 'blob' && err.response.data instanceof Blob) {
      err.response.data = await readBlobJson(err.response.data);
    }
    err.message = apiErrorMessage(err.response?.status, err.response?.data, err.code);
    const isLogin = err.config?.url === '/api/v1/admin/auth/login';
    if (isLogin && err.response?.status === 401) err.message = '用户名或密码错误';
    if (isLogin && err.response?.status === 404) err.message = '后台登录接口不可用，请确认后端服务已更新';
    const cfg = err.config as SessionRequest | undefined;
    // 预刷新使用独立 axios；其错误没有业务请求的 epoch，不能再次刷新或清理其他会话。
    if (err.response?.status === 401 && !createsSession(cfg?.url) && cfg?.sessionEpoch !== undefined) {
      if (cfg && !cfg.retried) {
        cfg.retried = true;
        try {
          await adminSession.refresh(cfg.sentToken || '', cfg.sessionEpoch, requestSessionTokens);
          return http.request(cfg);
        } catch (refreshError) {
          if (!isExpiredSession(refreshError)) {
            if (axios.isAxiosError(refreshError)) refreshError.message = apiErrorMessage(refreshError.response?.status, refreshError.response?.data, refreshError.code);
            return Promise.reject(refreshError);
          }
        }
      }
      await expireSession(cfg.sessionEpoch);
    }
    return Promise.reject(err);
  }
);

/** apiGet 读取业务信封中的 data。
 * 入参 path 为站内相对路径；params 为查询参数，可空；signal 用于取消仍在途的请求，可空。
 * 取消后由 Axios 拒绝，调用方需忽略该失败，不能把它写成加载错误。
 */
export async function apiGet<T>(path: string, params?: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
  const r = await http.get<ApiEnvelope<T>>(path, { params, signal });
  return (r.data.data ?? null) as T;
}

export async function apiPost<T>(path: string, body?: unknown): Promise<T> {
  const r = await http.post<ApiEnvelope<T>>(path, body);
  return (r.data.data ?? null) as T;
}

export async function apiPut<T>(path: string, body?: unknown): Promise<T> {
  const r = await http.put<ApiEnvelope<T>>(path, body);
  return (r.data.data ?? null) as T;
}

export async function apiDelete<T>(path: string, body?: unknown): Promise<T> {
  const r = await http.delete<ApiEnvelope<T>>(path, { data: body });
  return (r.data.data ?? null) as T;
}

export interface DownloadBlob {
  /** 文件字节。成功响应不按业务信封解读。 */
  blob: Blob;
  /** Content-Disposition 中以 .csv 或 .xlsx 结尾的文件名。没有合格文件名时为 null。 */
  filename: string | null;
}

/** apiDownloadBlob 通过 http 下载文件，沿用请求拦截器的会话续期和 401 刷新重试。
 * 入参 path 为站内相对路径。
 * 出参 blob 为文件内容；filename 为响应头中的合格文件名，缺失时为 null，由调用方用任务格式补后缀。
 * 非成功状态由错误拦截器拒绝。Blob 错误体会先还原为 JSON，再映射为可读文案。
 */
export async function apiDownloadBlob(path: string): Promise<DownloadBlob> {
  const response = await http.get<Blob>(path, { responseType: 'blob' });
  return {
    blob: response.data,
    filename: filenameFromContentDisposition(headerText(response.headers, 'content-disposition')),
  };
}

/** readBlobJson 把 responseType 为 blob 的错误响应体还原为 JSON。
 * 入参 data 为错误响应的 Blob。空内容或非 JSON 时返回 null，调用方再按 HTTP 状态给出文案。
 */
async function readBlobJson(data: Blob): Promise<unknown> {
  try {
    const text = (await data.text()).trim();
    if (!text) return null;
    return JSON.parse(text) as unknown;
  } catch {
    return null;
  }
}

/** headerText 读取单个响应头。AxiosHeaders 与普通对象均可。缺失或空值返回 undefined。 */
function headerText(headers: unknown, name: string): string | undefined {
  if (!headers || typeof headers !== 'object') return undefined;
  const record = headers as { get?: (headerName: string) => unknown } & Record<string, unknown>;
  const value = typeof record.get === 'function' ? record.get(name) : record[name];
  if (typeof value === 'string' && value.trim()) return value;
  if (Array.isArray(value)) {
    const first = value.find((item) => typeof item === 'string' && item.trim());
    return typeof first === 'string' ? first : undefined;
  }
  return undefined;
}

/** filenameFromContentDisposition 从 Content-Disposition 取出下载文件名。
 * 入参 header 为响应头原文。空值、没有 filename，或文件名不是 csv/xlsx 时返回 null。
 * 优先 filename*，其次带引号或裸 filename；只保留不含路径的文件名。
 */
function filenameFromContentDisposition(header: string | undefined): string | null {
  if (!header) return null;
  const starred = /filename\*\s*=\s*(?:UTF-8''|utf-8'')?([^;]+)/i.exec(header);
  const quoted = /filename\s*=\s*"([^"]*)"/i.exec(header);
  const bare = /filename\s*=\s*([^;]+)/i.exec(header);
  const raw = (starred?.[1] ?? quoted?.[1] ?? bare?.[1])?.trim();
  if (!raw) return null;
  let name = raw;
  if (starred) {
    try {
      name = decodeURIComponent(raw);
    } catch {
      return null;
    }
  }
  const base = name.split(/[/\\]/).pop()?.trim() ?? '';
  if (!/^[A-Za-z0-9][A-Za-z0-9._-]*\.(csv|xlsx)$/i.test(base)) return null;
  return base;
}
