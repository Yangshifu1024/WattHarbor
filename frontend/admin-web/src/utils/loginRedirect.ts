type LocationLike = {
  pathname?: unknown;
  search?: unknown;
  hash?: unknown;
};

/**
 * resolveLoginRedirect 校验并还原登录前来源路径。
 * 仅接受以单个 `/` 开头的站内相对路径且排除 `/login` 本身，防止开放重定向或死循环回跳。
 */
export function resolveLoginRedirect(from: unknown, fallback = '/'): string {
  const safeFallback = typeof fallback === 'string' && fallback.startsWith('/') && !fallback.startsWith('//')
    ? fallback
    : '/';

  let candidate = '';
  if (typeof from === 'string') {
    candidate = from.trim();
  } else if (from && typeof from === 'object') {
    const loc = from as LocationLike;
    if (typeof loc.pathname === 'string') {
      const search = typeof loc.search === 'string' ? loc.search : '';
      const hash = typeof loc.hash === 'string' ? loc.hash : '';
      candidate = `${loc.pathname}${search}${hash}`.trim();
    }
  }

  if (!candidate || !candidate.startsWith('/') || candidate.startsWith('//') || candidate.startsWith('/\\')) {
    return safeFallback;
  }
  const pathOnly = candidate.split(/[?#]/, 1)[0];
  if (pathOnly === '/login' || pathOnly.startsWith('/login/')) {
    return safeFallback;
  }
  return candidate;
}
