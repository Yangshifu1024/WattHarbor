import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';
import { PageHeader } from '../components/Header';

const PAGE_SIZE = 20;

function formatAnnouncement(item: any) {
  return {
    ...item,
    timeText: item?.start_at ? new Date(item.start_at).toLocaleString() : '',
  };
}

export function AnnouncementListPage() {
  const [items, setItems] = useState<any[]>([]);
  const [page, setPage] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState('');
  const [loadMoreError, setLoadMoreError] = useState('');

  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(
    async (reset = true, currentPage = page) => {
      if (!reset && (loading || loadingMore || !hasMore)) return;
      const generation = reset ? ++generationRef.current : generationRef.current;
      const nextPage = reset ? 1 : currentPage + 1;
      if (reset) {
        setLoading(true);
        setLoadingMore(false);
        setError('');
        setLoadMoreError('');
        setHasMore(false);
      } else {
        setLoadingMore(true);
        setLoadMoreError('');
      }
      try {
        const result = await session.request(
          'GET',
          '/user/announcement/list',
          { page: nextPage, page_size: PAGE_SIZE },
          false,
        );
        if (!mountedRef.current || generation !== generationRef.current) return;
        if (!result || !Array.isArray(result.items)) throw new Error('公告列表响应异常');
        const incoming = result.items.map(formatAnnouncement);
        setItems((prev) => {
          const existing = reset ? [] : prev;
          const seen = new Set(existing.map((item) => String(item.id)));
          const appended = incoming.filter((item: any) => {
            const key = String(item.id);
            if (seen.has(key)) return false;
            seen.add(key);
            return true;
          });
          const nextItems = existing.concat(appended);
          const total = Number.isInteger(result.total) && result.total >= 0 ? result.total : null;
          setHasMore(
            total !== null ? nextItems.length < total && incoming.length > 0 : incoming.length >= PAGE_SIZE,
          );
          return nextItems;
        });
        setPage(nextPage);
      } catch (e) {
        if (!mountedRef.current || generation !== generationRef.current) return;
        const message = (e as Error).message || '公告读取失败';
        if (reset) setError(message);
        else setLoadMoreError(message);
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          if (reset) setLoading(false);
          else setLoadingMore(false);
        }
      }
    },
    [hasMore, loading, loadingMore, page],
  );

  useEffect(() => {
    load(true, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return (
    <div className="container account-page">
      <PageHeader title="公告" />
      {items.map((item, index) => (
        <div className="card" key={String(item?.id ?? index)}>
          <div className="row" style={{ marginBottom: 4 }}>
            <div className="title" style={{ marginBottom: 0 }}>{item?.title}</div>
            {index === 0 && <span className="tag tag-green" style={{ marginRight: 0 }}>最新</span>}
          </div>
          <div className="text-secondary">{item?.timeText}</div>
          <div className="announcement-content">{item?.content}</div>
        </div>
      ))}
      {loading && <div className="card">正在读取公告…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(true, 0)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {loadingMore && <div className="card">正在加载更多公告…</div>}
      {loadMoreError && (
        <div className="card error">
          <div>{loadMoreError}</div>
          <button
            type="button"
            className="account-action"
            onClick={() => load(false, page)}
            disabled={loadingMore}
          >
            重试加载更多
          </button>
        </div>
      )}
      {!loading && !loadingMore && !error && !loadMoreError && hasMore && (
        <button type="button" className="account-action" onClick={() => load(false, page)}>
          加载更多
        </button>
      )}
      {!loading && !loadingMore && !error && !loadMoreError && items.length > 0 && !hasMore && (
        <div className="text-secondary" style={{ textAlign: 'center', padding: '8px 0' }}>
          已显示全部公告
        </div>
      )}
      {!loading && !error && !items.length && <div className="card">暂无生效公告</div>}
    </div>
  );
}
