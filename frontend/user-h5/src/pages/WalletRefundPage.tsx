import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { newRequestId } from '../utils/payment';

const labels: Record<string, string> = {
  rejected: '审核已拒绝',
  pending: '待处理',
  processing: '退款处理中',
  success: '已退款',
  manual_review: '等待人工审核',
  needs_review: '退款异常，待核实',
  failed: '退款异常，待核实',
};

const money = (n: number) => '¥' + (n / 100).toFixed(2);

function cents(value: string): number | null {
  const match = /^(\d{1,7})(?:\.(\d{1,2}))?$/.exec(value.trim());
  if (!match) return null;
  const result = Number(match[1]) * 100 + Number((match[2] || '').padEnd(2, '0'));
  return result > 0 && result <= 100000000 ? result : null;
}

function view(item: any) {
  return {
    ...item,
    amountText: money(item.amount_cents),
    refundedText: money(item.refunded_cents),
    statusText: labels[item.status] || '状态待核实',
    refund_orders: (item.refund_orders || []).map((p: any) => ({
      ...p,
      amountText: money(p.refund_cents),
      statusText: labels[p.status] || '状态待核实',
    })),
  };
}

interface PendingRefund {
  request_id: string;
  amount_cents: number;
  reason: string | null;
}

function readLocalRefund(key: string): PendingRefund | null {
  try {
    const raw = window.localStorage.getItem(key);
    if (!raw) return null;
    const saved = JSON.parse(raw);
    return saved && typeof saved.request_id === 'string' && Number.isSafeInteger(saved.amount_cents)
      ? saved
      : null;
  } catch {
    return null;
  }
}

export function WalletRefundPage() {
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [amount, setAmount] = useState('');
  const [reason, setReason] = useState('');
  const [loading, setLoading] = useState(false);
  const [refunding, setRefunding] = useState(false);
  const [pendingRetry, setPendingRetry] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const generationRef = useRef(0);
  const ownerSessionRef = useRef<number | null>(null);
  const storageKeyRef = useRef<string | null>(null);
  const pendingRef = useRef<PendingRefund | null>(null);
  const refundingRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(async (reset = true, currentPage = page) => {
    if (refundingRef.current) return;
    const generation = ++generationRef.current;
    const sess = session.generation;
    if (ownerSessionRef.current !== sess) {
      pendingRef.current = null;
      storageKeyRef.current = null;
      setItems([]);
      setTotal(0);
      setPage(0);
      setPendingRetry(false);
      setAmount('');
      setReason('');
      setNotice('');
      setError('');
    }
    if (!session.token) {
      pendingRef.current = null;
      storageKeyRef.current = null;
      setNeedsLogin(true);
      setItems([]);
      setTotal(0);
      setLoading(false);
      setPendingRetry(false);
      setAmount('');
      setReason('');
      setNotice('');
      setError('');
      return;
    }
    const targetPage = reset ? 1 : currentPage + 1;
    setLoading(true);
    setError('');
    setNeedsLogin(false);
    if (reset) {
      setItems([]);
      setTotal(0);
      setPage(0);
    }
    try {
      const result = await session.request('GET', '/user/wallet/refunds', { page: targetPage, page_size: 20 });
      if (!mountedRef.current || generation !== generationRef.current || sess !== session.generation) return;
      if (
        !result ||
        typeof result.user_id !== 'string' ||
        !/^[1-9]\d{0,19}$/.test(result.user_id) ||
        !Array.isArray(result.items)
      ) {
        throw new Error('退款列表响应异常');
      }
      const key = 'cp_wallet_refund_' + result.user_id;
      storageKeyRef.current = key;
      ownerSessionRef.current = sess;
      const saved = readLocalRefund(key);
      pendingRef.current = saved;
      const rows = result.items.map(view);
      setItems((prev) => (reset ? rows : prev.concat(rows)));
      setTotal(result.total);
      setPage(targetPage);
      setPendingRetry(!!saved);
      if (saved) {
        setAmount((saved.amount_cents / 100).toFixed(2));
        setReason(saved.reason || '');
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current && sess === session.generation) {
        setError((e as Error).message || '退款记录读取失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current && sess === session.generation) {
        setLoading(false);
      }
    }
  }, [page]);

  useEffect(() => {
    load(true, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load(true, 0);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  async function submit() {
    if (refundingRef.current || loading || !storageKeyRef.current) return;
    if (ownerSessionRef.current !== session.generation) {
      setError('登录账号已变化，请刷新页面');
      return;
    }
    const centsValue = pendingRef.current?.amount_cents || cents(amount);
    if (!centsValue) {
      setError('请输入有效退款金额，最多两位小数');
      return;
    }
    refundingRef.current = true;
    setRefunding(true);
    setError('');
    setNotice('');
    const sess = session.generation;
    const key = storageKeyRef.current;
    let accepted = false;
    try {
      const confirmed = window.confirm(
        '确认钱包退款：申请原路退回 ' + money(centsValue) + '，对应余额将预留，到账状态以退款进度为准。',
      );
      if (!confirmed || !mountedRef.current || sess !== session.generation) return;
      if (!pendingRef.current) {
        const pending: PendingRefund = {
          request_id: newRequestId(),
          amount_cents: centsValue,
          reason: reason.trim() || null,
        };
        try {
          window.localStorage.setItem(key, JSON.stringify(pending));
        } catch {
          // 忽略存储异常。
        }
        pendingRef.current = pending;
        setPendingRetry(true);
      }
      const result = await session.request('POST', '/user/wallet/refund', { ...pendingRef.current });
      if (
        !result ||
        result.request_id !== pendingRef.current.request_id ||
        !['accepted', 'manual_review'].includes(result.status)
      ) {
        throw new Error('申请结果暂不确定，请重试核实同一申请');
      }
      try {
        window.localStorage.removeItem(key);
      } catch {
        // 忽略存储异常。
      }
      pendingRef.current = null;
      accepted = true;
      if (mountedRef.current && sess === session.generation) {
        setPendingRetry(false);
        setAmount('');
        setReason('');
        setNotice(
          result.status === 'manual_review'
            ? '申请已进入人工审核，请查看退款进度。'
            : '申请已受理，退款将按原充值支付单处理。',
        );
      }
    } catch (e: any) {
      if (e.status >= 200 && e.status < 500 && ![401, 403].includes(e.status)) {
        try {
          window.localStorage.removeItem(key);
        } catch {
          // 忽略存储异常。
        }
        pendingRef.current = null;
      }
      if (mountedRef.current && sess === session.generation) {
        setPendingRetry(!!pendingRef.current);
        setError(e.message || '结果暂不确定，请重试同一申请');
      }
    } finally {
      refundingRef.current = false;
      if (mountedRef.current) setRefunding(false);
      if (mountedRef.current && sess === session.generation && accepted) await load(true, 0);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="钱包退款" />
      {needsLogin && (
        <LoginGate desc="登录后可申请钱包原路退款并查看进度" actionLabel="登录查看退款" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <div className="card">
          <div className="heading">申请原路退款</div>
          <input
            aria-label="退款金额"
            type="number"
            inputMode="decimal"
            placeholder="金额（元）"
            value={amount}
            onChange={(e) => {
              if (!pendingRetry && !refunding) setAmount(e.target.value);
            }}
            disabled={pendingRetry || refunding}
          />
          <input
            aria-label="退款原因"
            placeholder="退款原因（可选）"
            maxLength={255}
            value={reason}
            onChange={(e) => {
              if (!pendingRetry && !refunding) setReason(e.target.value);
            }}
            disabled={pendingRetry || refunding}
          />
          {pendingRetry && <div>上次申请结果尚未确认，重试将沿用同一申请，不会重复预留余额。</div>}
          <button
            type="button"
            data-variant="primary"
            className="account-action"
            onClick={submit}
            disabled={loading || refunding}
          >
            {refunding ? '提交中…' : pendingRetry ? '重试同一申请' : '申请退款'}
          </button>
        </div>
      )}
      {notice && <div className="card">{notice}</div>}
      {error && (
        <div className="card">
          {error}
          <button type="button" className="account-action" onClick={() => load(true, 0)}>
            刷新记录
          </button>
        </div>
      )}
      {loading && <div>正在读取退款进度…</div>}
      {items.map((item, index) => (
        <div className="card" key={String(item?.request_id ?? index)}>
          <div className="row">
            <span style={{ fontWeight: 800, fontSize: 16 }}>{item?.amountText}</span>
            <span className="tag">{item?.statusText}</span>
          </div>
          <div className="kv-row" style={{ paddingBottom: 0 }}>
            <span>已退款 {item?.refundedText}</span>
            <span className="text-secondary">{item?.created_at}</span>
          </div>
          {item?.review && <div className="rule-tip">审核意见：{item?.review?.comment}</div>}
          {(item?.refund_orders || []).map((part: any, pIdx: number) => (
            <div className="refund-sub-box" key={String(part?.refund_no ?? pIdx)}>
              <div className="row">
                <span style={{ fontWeight: 600 }}>{part?.amountText}</span>
                <span>{part?.statusText}</span>
              </div>
              <div className="text-secondary" style={{ fontSize: 12, marginTop: 2 }}>{part?.refund_no}</div>
              {part?.failure_reason && <div className="error" style={{ marginTop: 4 }}>{part?.failure_reason}</div>}
            </div>
          ))}
        </div>
      ))}
      {!loading && items.length < total && (
        <button type="button" className="account-action" onClick={() => load(false, page)}>
          加载更多
        </button>
      )}
      {!loading && !items.length && !needsLogin && <div className="card">暂无退款申请</div>}
    </div>
  );
}
