import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import type { OrderFeedback } from '../api/models';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { feedbackCategoryLabel, feedbackStatusLabel, formatFeedbackTime } from '../utils/feedback';

const STATUS_TABS: [string, string][] = [
  ['全部', ''],
  ['待处理', 'pending'],
  ['已回复', 'processed'],
  ['已关闭', 'closed'],
];

const PAGE_SIZE = 20;

export function MyFeedbackPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [status, setStatus] = useState('');
  const [items, setItems] = useState<OrderFeedback[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(!session.token);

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
    async (reset: boolean, targetStatus: string, currentPage = 1) => {
      const generation = ++generationRef.current;
      if (!session.token) {
        setItems([]);
        setTotal(0);
        setPage(1);
        setLoading(false);
        setError('');
        setNeedsLogin(true);
        return;
      }
      const nextPage = reset ? 1 : currentPage + 1;
      setNeedsLogin(false);
      setLoading(true);
      setError('');
      if (reset) {
        setItems([]);
        setTotal(0);
      }
      try {
        const query: Record<string, string | number> = { page: nextPage, page_size: PAGE_SIZE };
        if (targetStatus) query.status = targetStatus;
        const result = await session.request<{ items?: OrderFeedback[]; total?: number }>('GET', '/user/feedback', query);
        if (!mountedRef.current || generation !== generationRef.current) return;
        const rows = Array.isArray(result?.items) ? result.items : [];
        const totalCount = Number(result?.total ?? rows.length);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setTotal(Number.isFinite(totalCount) ? totalCount : rows.length);
        setPage(nextPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '反馈列表读取失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
        }
      }
    },
    [],
  );

  useEffect(() => {
    load(true, status, 1);
  }, [load, status, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load(true, status, 1);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的反馈" />
      <div className="filter-tabs" role="tablist" aria-label="反馈状态筛选">
        {STATUS_TABS.map(([label, value]) => (
          <button
            key={label}
            type="button"
            role="tab"
            aria-selected={status === value}
            className={`filter-tab${status === value ? ' current' : ''}`}
            onClick={() => {
              if (status !== value) setStatus(value);
            }}
          >
            {label}
          </button>
        ))}
      </div>
      {needsLogin && (
        <LoginGate desc="登录后查看历史订单评价与官方回复" actionLabel="登录查看反馈" onLogin={handleLogin} />
      )}
      {items.map((item, index) => (
        <div className="card feedback-summary-card" key={String(item?.id ?? index)}>
          <div className="feedback-summary-head">
            <div className="heading">
              {item.rating ? `${item.rating} 星 · ` : ''}
              {feedbackCategoryLabel(item.category)}
            </div>
            <span
              className={`tag ${
                item.status === 'processed' ? 'tag-green' : item.status === 'closed' ? 'tag-grey' : 'tag-orange'
              }`}
            >
              {feedbackStatusLabel(item.status)}
            </span>
          </div>
          <div className="feedback-meta text-secondary">
            {item.order_no ? `订单 ${item.order_no}` : item.device_id ? `设备 ${item.device_id}` : '订单反馈'}
            {item.created_at ? ` · ${formatFeedbackTime(item.created_at)}` : ''}
          </div>
          {item.content && <div className="feedback-user-content">{item.content}</div>}
          <div className="feedback-reply-box">
            {item.reply_content ? (
              <>
                <div className="feedback-reply-head">
                  <span>官方回复</span>
                  {item.replied_at && (
                    <span className="text-secondary">{formatFeedbackTime(item.replied_at)}</span>
                  )}
                </div>
                <div className="feedback-reply-content">{item.reply_content}</div>
              </>
            ) : (
              <div className="text-secondary">
                {item.status === 'closed' ? '该反馈已关闭处理。' : '运营方处理中，回复后会展示在这里。'}
              </div>
            )}
          </div>
          {item.order_no && (
            <button
              type="button"
              className="account-action"
              data-size="mini"
              onClick={() => navigate('/charge/detail?order_id=' + encodeURIComponent(item.order_no!))}
            >
              查看订单详情
            </button>
          )}
        </div>
      ))}
      {loading && <div className="card">正在读取反馈记录…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(true, status, 1)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {!loading && !error && !needsLogin && items.length === 0 && (
        <div className="card">暂无评价或反馈记录</div>
      )}
      {items.length > 0 && items.length < total && !loading && (
        <button type="button" className="account-action" onClick={() => load(false, status, page)}>
          加载更多
        </button>
      )}
    </div>
  );
}
