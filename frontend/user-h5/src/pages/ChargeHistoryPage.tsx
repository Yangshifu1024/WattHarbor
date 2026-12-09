import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { Segments } from '../components/Segments';
import { formatOrder } from '../utils/order';

const statusNames = ['全部', '充电中', '已完成', '启动失败', '已取消', '待启动'];
const statusValues = ['', 'charging', 'completed', 'failed', 'cancelled', 'pending_start'];

export function ChargeHistoryPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);
  const [statusIndex, setStatusIndex] = useState(0);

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
    async (reset: boolean, nextStatusIdx = statusIndex, currentPage = page) => {
      if (!session.token) {
        setNeedsLogin(true);
        setLoading(false);
        setItems([]);
        setTotal(0);
        return;
      }
      const generation = ++generationRef.current;
      const targetPage = reset ? 1 : currentPage + 1;
      setLoading(true);
      setError('');
      setNeedsLogin(false);
      if (reset) {
        setItems([]);
        setPage(0);
        setTotal(0);
      }
      try {
        const business_status = statusValues[nextStatusIdx];
        const result = await session.request('GET', '/user/charge/history', {
          page: targetPage,
          page_size: 20,
          ...(business_status ? { business_status } : {}),
        });
        if (!mountedRef.current || generation !== generationRef.current) return;
        const rows = (result.items || []).map(formatOrder);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setTotal(result.total);
        setPage(targetPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '订单加载失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
        }
      }
    },
    [page, statusIndex],
  );

  useEffect(() => {
    load(true, statusIndex, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      await load(true, statusIndex, 0);
    } catch (e) {
      setError((e as Error).message || '登录失败，请重试');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的订单" />
      {needsLogin && (
        <LoginGate desc="登录后查看全部历史充电订单与结算明细" actionLabel="登录查看订单" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <Segments
          labels={statusNames}
          selected={statusIndex}
          onSelect={(index) => {
            setStatusIndex(index);
            load(true, index, 0);
          }}
        />
      )}
      {items.map((item, index) => (
        <div
          className="card order-entry"
          key={String(item?.order_no ?? index)}
          role="button"
          tabIndex={0}
          onClick={() => navigate(`/charge/detail?order_id=${encodeURIComponent(item.order_no)}`)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') navigate(`/charge/detail?order_id=${encodeURIComponent(item.order_no)}`);
          }}
        >
          <div className="order-card-head">
            <span className="order-no">{item?.order_no}</span>
            <div className="order-tags">
              <span
                className={`tag ${
                  item?.business_status === 'failed'
                    ? 'tag-red'
                    : item?.business_status === 'charging' || item?.business_status === 'completed'
                      ? 'tag-green'
                      : 'tag-grey'
                }`}
              >
                {item?.statusLabel}
              </span>
              {item?.paymentLabel && <span className="tag tag-grey">{item?.paymentLabel}</span>}
            </div>
          </div>
          <div className="order-card-body">
            <div>
              <div className="order-station">
                {item?.station_name || item?.device_id} · {item?.port_no} 号端口
              </div>
              <div className="text-secondary" style={{ marginTop: 2 }}>{item?.startedText}</div>
            </div>
            <div className="order-amount">
              <div>{item?.totalText}</div>
              <div className="order-detail-link">详情 ›</div>
            </div>
          </div>
        </div>
      ))}
      {error && (
        <div className="card">
          <span>{error}</span>
          <button
            type="button"
            className="account-action"
            onClick={() => load(page === 0, statusIndex, page)}
            disabled={loading}
          >
            重试
          </button>
        </div>
      )}
      {!error && !loading && !needsLogin && !items.length && <div className="card">暂无符合条件的订单</div>}
      {loading && <div className="card">正在加载…</div>}
      {!loading && items.length < total && (
        <button type="button" className="account-action" onClick={() => load(false, statusIndex, page)}>
          加载更多
        </button>
      )}
      {!loading && items.length >= total && items.length > 0 && (
        <div className="text-secondary">共 {total} 笔，已全部加载</div>
      )}
    </div>
  );
}
