import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { Segments } from '../components/Segments';
import { formatWalletTxn } from '../utils/wallet-txn';

const statusNames = ['全部', '收入', '支出'];
const statusValues = ['', 'in', 'out'];

export function WalletTxnsPage() {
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
      const generation = ++generationRef.current;
      if (!session.token) {
        setNeedsLogin(true);
        setLoading(false);
        setItems([]);
        setTotal(0);
        return;
      }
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
        const direction = statusValues[nextStatusIdx];
        const result = await session.request('GET', '/user/wallet/txns', {
          page: targetPage,
          page_size: 20,
          ...(direction ? { direction } : {}),
        });
        if (!mountedRef.current || generation !== generationRef.current) return;
        const rows = (result.items || []).map(formatWalletTxn);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setTotal(result.total);
        setPage(targetPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '流水加载失败');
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
      if (mountedRef.current) await load(true, statusIndex, 0);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败，请重试');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="余额流水" />
      {needsLogin && (
        <LoginGate desc="登录后查看钱包收支流水明细" actionLabel="登录查看流水" onLogin={handleLogin} />
      )}
      <Segments
        labels={statusNames}
        selected={statusIndex}
        onSelect={(index) => {
          setStatusIndex(index);
          load(true, index, 0);
        }}
      />
      {items.map((item, index) => (
        <div className="card" key={String(item?.txn_no ?? index)}>
          <div className="row">
            <span style={{ fontWeight: 700 }}>{item?.typeText}</span>
            <span className={item?.amount_cents > 0 ? 'amount-in' : 'amount-out'}>
              {item?.amountText} 元
            </span>
          </div>
          {item?.remark && <div style={{ fontSize: 13, marginTop: 4 }}>{item?.remark}</div>}
          <div className="kv-row" style={{ marginTop: 6, paddingBottom: 0 }}>
            <span>变动后余额 ¥{item?.balanceText}</span>
            <span>{item?.timeText}</span>
          </div>
          <div className="text-secondary" style={{ fontSize: 12, marginTop: 2 }}>流水号 {item?.txn_no}</div>
        </div>
      ))}
      {loading && <div className="card">正在读取流水…</div>}
      {error && (
        <div className="card">
          <span>{error}</span>
          <button
            type="button"
            className="account-action"
            onClick={() => load(page === 0, statusIndex, page)}
          >
            重试
          </button>
        </div>
      )}
      {!loading && !error && !needsLogin && total === 0 && <div className="card">暂无资金流水</div>}
      {items.length < total && !loading && (
        <button type="button" className="account-action" onClick={() => load(false, statusIndex, page)}>
          加载更多
        </button>
      )}
    </div>
  );
}
