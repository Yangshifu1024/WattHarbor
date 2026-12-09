import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { Notice, PageHeader } from '../components/Header';
import { Icon, type IconName } from '../components/Icon';
import { formatWalletTxn } from '../utils/wallet-txn';

const ENTRIES: { title: string; icon: IconName; path: string }[] = [
  { title: '余额流水', icon: 'list', path: '/wallet/txns' },
  { title: '钱包退款', icon: 'reload', path: '/wallet/refund' },
  { title: '在线卡', icon: 'credit-card', path: '/wallet/cards' },
];

export function WalletPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [wallet, setWallet] = useState<any>(null);
  const [txns, setTxns] = useState<any[]>([]);
  const [txnsLoading, setTxnsLoading] = useState(false);
  const [txnsError, setTxnsError] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const generationRef = useRef(0);
  const txnsGenRef = useRef(0);
  const txnsLoadingRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
      txnsGenRef.current++;
    };
  }, []);

  const loadTxns = useCallback(async (hasWallet: boolean, viewGen: number) => {
    if (!mountedRef.current || !session.token || !hasWallet || txnsLoadingRef.current) return;
    const generation = ++txnsGenRef.current;
    const sess = session.generation;
    const current = () =>
      mountedRef.current &&
      generation === txnsGenRef.current &&
      viewGen === generationRef.current &&
      sess === session.generation;
    txnsLoadingRef.current = true;
    setTxnsLoading(true);
    setTxnsError('');
    try {
      const result = await session.request('GET', '/user/wallet/txns', { page: 1, page_size: 3 });
      if (!current()) return;
      if (!Array.isArray(result.items)) throw new Error('资金流水响应异常');
      setTxns(
        result.items.map((item: any) => {
          const row = formatWalletTxn(item);
          return { ...row, amountText: row.amountCurrency };
        }),
      );
    } catch (e) {
      if (current()) setTxnsError((e as Error).message || '流水读取失败');
    } finally {
      txnsLoadingRef.current = false;
      if (current()) setTxnsLoading(false);
    }
  }, []);

  const load = useCallback(async () => {
    const generation = ++generationRef.current;
    txnsGenRef.current++;
    setTxns([]);
    setTxnsLoading(false);
    setTxnsError('');
    setWallet(null);
    setError('');
    setLoading(false);
    setNeedsLogin(!session.token);
    if (!session.token) return;
    setLoading(true);
    try {
      const w = await session.request('GET', '/user/wallet/balance');
      if (!mountedRef.current || generation !== generationRef.current) return;
      setWallet({
        ...w,
        availableText: (w.available_cents / 100).toFixed(2),
        frozenText: (w.frozen_cents / 100).toFixed(2),
      });
      await loadTxns(true, generation);
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '钱包查询失败');
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [loadTxns]);

  useEffect(() => {
    load();
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的钱包" />
      {needsLogin && (
        <div className="card">
          <div>登录后查看钱包</div>
          <button type="button" className="account-action" data-variant="primary" onClick={handleLogin}>
            微信登录
          </button>
        </div>
      )}
      {loading && <Notice>正在读取钱包…</Notice>}
      {error && (
        <Notice tone="error" retry={load}>
          {error}
        </Notice>
      )}
      {wallet && (
        <>
          <div className="card balance-summary">
            <div className="text-secondary">可用余额</div>
            <div className="money-large">¥{wallet.availableText}</div>
            <div className="text-secondary">冻结金额 ¥{wallet.frozenText}</div>
            {wallet.status === 'frozen' && <Notice tone="error">钱包已冻结，请联系客服</Notice>}
            <button
              type="button"
              className="account-action"
              data-variant="primary"
              onClick={() => navigate('/wallet/recharge')}
            >
              充值
            </button>
          </div>
          <div className="card service-grid">
            {ENTRIES.map((item) => (
              <button
                type="button"
                className="service-button"
                key={item.title}
                onClick={() => navigate(item.path)}
              >
                <Icon name={item.icon} size={24} />
                <span>{item.title}</span>
              </button>
            ))}
          </div>
          <div className="section-heading">最近流水</div>
          {txnsLoading && <Notice>正在读取流水…</Notice>}
          {txnsError && (
            <Notice tone="error" retry={() => loadTxns(true, generationRef.current)}>
              {txnsError}
            </Notice>
          )}
          {txns.map((item) => (
            <div className="card" key={item.txn_no}>
              <div className="row">
                <span>{item.typeText}</span>
                <span className={item.amount_cents > 0 ? 'success' : ''}>{item.amountText}</span>
              </div>
              <div className="text-secondary">{item.timeText}</div>
            </div>
          ))}
          {!txnsLoading && !txnsError && !txns.length && <Notice>暂无资金流水</Notice>}
          <div className="page-footnote">充电订单退款请在订单详情查看</div>
        </>
      )}
    </div>
  );
}
