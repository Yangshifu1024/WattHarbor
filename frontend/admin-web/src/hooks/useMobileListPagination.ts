import { useCallback, useEffect, useRef, useState } from 'react';
import { errorText, isAbortError } from '../api/errorMessage';
import { DEFAULT_PAGE_SIZE } from '../utils/tablePagination';

export interface MobilePageResult<T> {
  items: T[];
  total: number;
}

export interface UseMobileListPaginationOptions<T> {
  fetchPage: (page: number, pageSize: number, signal: AbortSignal) => Promise<MobilePageResult<T>>;
  getKey: (item: T) => string | number;
  pageSize?: number;
  deps?: readonly unknown[];
  enabled?: boolean;
  errorFallback?: string;
}

export interface UseMobileListPaginationResult<T> {
  items: T[];
  total: number;
  page: number;
  hasMore: boolean;
  loading: boolean;
  loadingMore: boolean;
  refreshing: boolean;
  error: string;
  refresh: () => Promise<void>;
  loadMore: () => Promise<void>;
  silentRefreshLoaded: () => Promise<void>;
  updateItem: (key: string | number, updater: (item: T) => T) => void;
  setItemsDirect: (updater: (prev: T[]) => T[]) => void;
}

/** 按唯一键去重合并列表项，保持既有顺序并原地覆盖更新。 */
function mergeUniqueByKey<T>(
  base: readonly T[],
  incoming: readonly T[],
  getKey: (item: T) => string | number,
): T[] {
  const indexByKey = new Map<string | number, number>();
  const result = [...base];
  result.forEach((item, index) => {
    indexByKey.set(getKey(item), index);
  });
  for (const item of incoming) {
    const key = getKey(item);
    const existingIndex = indexByKey.get(key);
    if (existingIndex != null) {
      result[existingIndex] = item;
    } else {
      indexByKey.set(key, result.length);
      result.push(item);
    }
  }
  return result;
}

/**
 * 移动端追加分页与后台静默轮询原地合并 Hook。
 * 筛选条件变化或手动刷新时重置至第 1 页；静默轮询时按行键原地更新已加载范围，不清空后续页与滚动位置。
 */
export function useMobileListPagination<T>({
  fetchPage,
  getKey,
  pageSize = DEFAULT_PAGE_SIZE,
  deps = [],
  enabled = true,
  errorFallback = '列表读取失败，请稍后重试',
}: UseMobileListPaginationOptions<T>): UseMobileListPaginationResult<T> {
  const [items, setItems] = useState<T[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [error, setError] = useState('');

  const generationRef = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);
  const itemsRef = useRef<T[]>(items);
  const pageRef = useRef(page);
  const fetchPageRef = useRef(fetchPage);
  const getKeyRef = useRef(getKey);

  useEffect(() => {
    itemsRef.current = items;
    pageRef.current = page;
  }, [items, page]);

  useEffect(() => {
    fetchPageRef.current = fetchPage;
    getKeyRef.current = getKey;
  }, [fetchPage, getKey]);

  const abortActive = useCallback(() => {
    controllerRef.current?.abort();
    controllerRef.current = null;
  }, []);

  const runInitialLoad = useCallback(async (isRefresh = false) => {
    if (!enabled) return;
    abortActive();
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generationRef.current;

    if (isRefresh) {
      setRefreshing(true);
    } else {
      setLoading(true);
      setItems([]);
      setTotal(0);
      setPage(1);
    }
    setError('');

    try {
      const result = await fetchPageRef.current(1, pageSize, controller.signal);
      if (current !== generationRef.current || controller.signal.aborted) return;
      const nextItems = Array.isArray(result?.items) ? result.items : [];
      setItems(nextItems);
      setTotal(Number.isFinite(result?.total) ? result.total : nextItems.length);
      setPage(1);
    } catch (cause: unknown) {
      if (isAbortError(cause) || controller.signal.aborted || current !== generationRef.current) return;
      setError(errorText(cause, errorFallback));
    } finally {
      if (current === generationRef.current && !controller.signal.aborted) {
        setLoading(false);
        setRefreshing(false);
      }
    }
  }, [abortActive, enabled, errorFallback, pageSize]);

  useEffect(() => {
    if (!enabled) {
      abortActive();
      return undefined;
    }
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generationRef.current;

    const execute = async () => {
      setLoading(true);
      setError('');
      setPage(1);
      try {
        const result = await fetchPageRef.current(1, pageSize, controller.signal);
        if (current !== generationRef.current || controller.signal.aborted) return;
        const nextItems = Array.isArray(result?.items) ? result.items : [];
        setItems(nextItems);
        setTotal(Number.isFinite(result?.total) ? result.total : nextItems.length);
        setPage(1);
      } catch (cause: unknown) {
        if (isAbortError(cause) || controller.signal.aborted || current !== generationRef.current) return;
        setItems([]);
        setTotal(0);
        setError(errorText(cause, errorFallback));
      } finally {
        if (current === generationRef.current && !controller.signal.aborted) {
          setLoading(false);
        }
      }
    };

    void execute();
    return () => {
      generationRef.current += 1;
      controller.abort();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [enabled, pageSize, ...deps]);

  const refresh = useCallback(() => runInitialLoad(itemsRef.current.length > 0), [runInitialLoad]);

  const loadMore = useCallback(async () => {
    if (!enabled || loading || loadingMore || refreshing) return;
    if (itemsRef.current.length >= total && pageRef.current >= 1) return;

    const nextPage = pageRef.current + 1;
    const current = generationRef.current;
    const controller = new AbortController();
    controllerRef.current = controller;
    setLoadingMore(true);
    setError('');

    try {
      const result = await fetchPageRef.current(nextPage, pageSize, controller.signal);
      if (current !== generationRef.current || controller.signal.aborted) return;
      const incoming = Array.isArray(result?.items) ? result.items : [];
      setItems((prev) => mergeUniqueByKey(prev, incoming, getKeyRef.current));
      setTotal(Number.isFinite(result?.total) ? result.total : total);
      setPage(nextPage);
    } catch (cause: unknown) {
      if (isAbortError(cause) || controller.signal.aborted || current !== generationRef.current) return;
      setError(errorText(cause, errorFallback));
    } finally {
      if (current === generationRef.current && !controller.signal.aborted) {
        setLoadingMore(false);
      }
    }
  }, [enabled, errorFallback, loading, loadingMore, pageSize, refreshing, total]);

  const silentRefreshLoaded = useCallback(async () => {
    if (!enabled || loading || loadingMore || refreshing) return;
    const loadedCount = itemsRef.current.length;
    if (loadedCount === 0) return;

    const current = generationRef.current;
    const loadedPages = Math.max(1, pageRef.current);
    const controller = new AbortController();
    try {
      // 逐页重拉已加载页并按行键原地合并，避免改变 pageSize 触发后端校验上限或打断翻页状态。
      const responses = await Promise.all(
        Array.from({ length: loadedPages }, (_, index) =>
          fetchPageRef.current(index + 1, pageSize, controller.signal),
        ),
      );
      if (current !== generationRef.current || controller.signal.aborted) return;

      const freshMap = new Map<string | number, T>();
      const firstPageItems: T[] = [];
      let latestTotal = total;

      responses.forEach((res, idx) => {
        if (idx === 0 && Number.isFinite(res?.total)) {
          latestTotal = res.total;
        }
        const pageItems = Array.isArray(res?.items) ? res.items : [];
        pageItems.forEach((item) => {
          freshMap.set(getKeyRef.current(item), item);
          if (idx === 0) firstPageItems.push(item);
        });
      });

      setItems((prev) => {
        const updatedExisting = prev.map((old) => freshMap.get(getKeyRef.current(old)) ?? old);
        // 仅将首屏新出现的记录插回头部，保证新增充电中订单可见而不丢失后续页位置。
        const existingKeys = new Set(updatedExisting.map((item) => getKeyRef.current(item)));
        const prepended = firstPageItems.filter((item) => !existingKeys.has(getKeyRef.current(item)));
        return prepended.length > 0 ? [...prepended, ...updatedExisting] : updatedExisting;
      });
      setTotal(latestTotal);
    } catch {
      // 后台静默轮询失败不覆盖当前已渲染数据也不打断交互。
    }
  }, [enabled, loading, loadingMore, pageSize, refreshing, total]);

  const updateItem = useCallback((key: string | number, updater: (item: T) => T) => {
    setItems((prev) => prev.map((item) => (getKeyRef.current(item) === key ? updater(item) : item)));
  }, []);

  const setItemsDirect = useCallback((updater: (prev: T[]) => T[]) => {
    setItems(updater);
  }, []);

  return {
    items,
    total,
    page,
    hasMore: items.length < total,
    loading,
    loadingMore,
    refreshing,
    error,
    refresh,
    loadMore,
    silentRefreshLoaded,
    updateItem,
    setItemsDirect,
  };
}
