/**
 * httpStatus 读取失败响应的 HTTP 状态。
 * 入参 cause 为请求拒绝值。没有响应对象或状态不是整数时返回 undefined，表示网络中断、超时或本地失败。
 */
export function httpStatus(cause: unknown): number | undefined {
  if (!cause || typeof cause !== 'object' || !('response' in cause)) return undefined;
  const response = (cause as { response?: unknown }).response;
  if (!response || typeof response !== 'object' || !('status' in response)) return undefined;
  const status = (response as { status?: unknown }).status;
  return typeof status === 'number' && Number.isInteger(status) ? status : undefined;
}

/**
 * isClientError 判断失败是否为服务端已明确拒绝的 HTTP 4xx。
 * 入参 cause 为请求拒绝值。没有 HTTP 状态，或状态不是 4xx 时返回 false。
 * true 表示这次请求未被受理，调用方可以丢弃仅用于重试的幂等键；5xx 和未知失败必须保留该键。
 */
export function isClientError(cause: unknown): boolean {
  const status = httpStatus(cause);
  return status !== undefined && status >= 400 && status < 500;
}

/**
 * isAbortError 判断失败是否因为调用方取消了请求。
 * 入参 cause 为请求拒绝值。Axios 取消码 ERR_CANCELED、CanceledError，以及 AbortError 返回 true。
 * true 表示没有新的业务结果，不能当作加载失败写到页面上。
 */
export function isAbortError(cause: unknown): boolean {
  if (!cause || typeof cause !== 'object') return false;
  if ('__CANCEL__' in cause) return true;
  const record = cause as { code?: unknown; name?: unknown };
  return record.code === 'ERR_CANCELED' || record.name === 'CanceledError' || record.name === 'AbortError';
}

/** 判断是否为 Ant Design 表单校验拒绝对象，避免重复弹出请求错误提示。 */
export function isFormValidationError(cause: unknown): boolean {
  return Boolean(cause && typeof cause === 'object' && 'errorFields' in cause);
}

/** 从未知异常对象中提取安全可读的错误文本。 */
export function errorText(cause: unknown, fallback: string): string {
  if (cause instanceof Error && cause.message) return cause.message;
  if (cause && typeof cause === 'object' && 'message' in cause) {
    const text = (cause as { message?: unknown }).message;
    if (typeof text === 'string' && text.trim()) return text;
  }
  return fallback;
}

export function apiErrorMessage(status: number | undefined, data: unknown, code?: string): string {
  if (!status) return code === 'ECONNABORTED' || code === 'ETIMEDOUT' ? '请求超时，请稍后重试；提交结果请刷新核实' : '无法连接服务，请检查网络后重试';
  if (status === 401) return '登录已失效，请重新登录';
  if (status >= 500) return '服务暂时不可用，请稍后重试';
  if (data && typeof data === 'object' && 'message' in data && typeof data.message === 'string' && data.message.trim()) return data.message;
  if (status === 403) return '没有操作权限，请联系管理员';
  if (status === 404) return '记录不存在或已被删除，请刷新列表';
  if (status === 409) return '记录状态已变化，请刷新后重试';
  if (status === 429) return '操作过于频繁，请稍后重试';
  return '请求未成功，请检查输入后重试';
}
