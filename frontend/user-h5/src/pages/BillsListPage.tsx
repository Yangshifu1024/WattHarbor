import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { formatBill } from '../utils/bill';

export function BillsListPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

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
    async (reset: boolean, currentPage = page) => {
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
        const result = await session.request('GET', '/user/bills', { page: targetPage, page_size: 20 });
        if (!mountedRef.current || generation !== generationRef.current) return;
        if (!result || !Array.isArray(result.items) || !Number.isSafeInteger(result.total)) {
          throw new Error('账单列表响应异常');
        }
        const rows = result.items.map(formatBill);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setTotal(result.total);
        setPage(targetPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '账单加载失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
        }
      }
    },
    [page],
  );

  useEffect(() => {
    load(true, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load(true, 0);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败，请重试');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的账单" />
      {needsLogin && (
        <LoginGate desc="登录后查看充电结算账单明细" actionLabel="微信登录" onLogin={handleLogin} disabled={loading} />
      )}
      {items.map((item, index) => (
        <div
          className={`card bill-card${item?.unread ? ' bill-card-unread' : ''}`}
          key={String(item?.id ?? index)}
          role="button"
          tabIndex={0}
          onClick={() => navigate(`/bills/${encodeURIComponent(String(item.id))}`)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') navigate(`/bills/${encodeURIComponent(String(item.id))}`);
          }}
        >
          <div className="bill-head">
            <span className="bill-no">{item?.bill_no}</span>
            {item?.unread ? <span className="bill-unread-tag">未读</span> : <span className="bill-read-tag">已读</span>}
          </div>
          <div className="bill-body">
            <div className="bill-meta">
              <div className="bill-order-line">
                订单 {item?.order_no}
                {item?.device_id ? ` · ${item.device_id}` : ''}
              </div>
              <div className="bill-time-line">出账 {item?.issuedText}</div>
            </div>
            <div className="bill-amount">{item?.totalText}</div>
          </div>
        </div>
      ))}
      {loading && !items.length && <div className="card">正在读取账单…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(true, 0)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {!loading && !error && !items.length && !needsLogin && <div className="card">暂无结算账单</div>}
      {items.length > 0 && items.length < total && !loading && (
        <button type="button" className="account-action" onClick={() => load(false, page)}>
          加载更多
        </button>
      )}
    </div>
  );
}
