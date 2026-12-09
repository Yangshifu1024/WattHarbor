import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { useAsyncOperation } from '../utils/useAsyncOperation';

export function WalletCardsPage() {
  const { token, generation: sessionGen } = useSession();

  const [cards, setCards] = useState<any[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const op = useAsyncOperation(sessionGen);
  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(async () => {
    const generation = ++generationRef.current;
    setCards([]);
    setError('');
    setNeedsLogin(!session.token);
    if (!session.token) return;
    setLoading(true);
    try {
      const d = await session.request('GET', '/user/cards');
      if (mountedRef.current && generation === generationRef.current) {
        setCards(
          (d.items || []).map((c: any) => ({
            ...c,
            label: ({ active: '正常', lost: '挂失', disabled: '禁用' } as Record<string, string>)[c.status] || c.status,
          })),
        );
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    load();
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message);
    }
  }

  async function change(cardNo: string, status: 'lost' | 'unbound') {
    if (op.busy) return;
    const card = cards.find((c) => c.card_no === cardNo);
    if (!card) return;
    const operation = op.begin();
    if (!operation) return;
    setError('');
    try {
      const title = status === 'lost' ? '挂失此卡？' : '解绑此卡？';
      const yes = window.confirm(`${title} 已有订单仍可结束。解绑不转移钱包余额；恢复或绑定请由管理员核验。`);
      if (!yes || !op.isVisible(operation)) return;
      await session.request('POST', '/user/cards/' + encodeURIComponent(card.card_no) + '/status', { status });
      if (op.isVisible(operation)) await load();
    } catch (err) {
      if (op.isVisible(operation)) setError((err as Error).message);
    } finally {
      op.finish(operation);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="在线卡" />
      {needsLogin && (
        <LoginGate desc="登录后管理名下绑定的在线充电卡" actionLabel="登录查看在线卡" onLogin={handleLogin} />
      )}
      <div className="info-banner">
        在线卡共用你的钱包余额。首次刷卡启动，同一卡再次刷卡追加冻结套餐的时长；扣款和退款可在资金流水查看。
      </div>
      {loading && <div>读取中…</div>}
      {error && (
        <div className="card">
          {error}
          <button type="button" className="account-action" onClick={load}>
            重试
          </button>
        </div>
      )}
      {!loading && !needsLogin && !cards.length && (
        <div className="card">尚无绑定卡，请联系管理员核验绑定。</div>
      )}
      {cards.map((item, index) => (
        <div
          className={`card ecard-item${item?.status === 'active' ? '' : ' inactive'}`}
          key={String(item?.id ?? index)}
        >
          <div className="ecard-top">
            <span>电港在线充电卡</span>
            <span className="ecard-status">{item?.label}</span>
          </div>
          <div className="ecard-no">{item?.card_no}</div>
          <div className="ecard-actions">
            {item?.status === 'active' && (
              <button
                type="button"
                className="account-action"
                onClick={() => change(item.card_no, 'lost')}
                disabled={op.busy}
              >
                挂失
              </button>
            )}
            <button
              type="button"
              className="account-action"
              onClick={() => change(item.card_no, 'unbound')}
              disabled={op.busy}
            >
              解绑
            </button>
          </div>
        </div>
      ))}
    </div>
  );
}
