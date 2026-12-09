import { useCallback, useEffect, useRef, useState } from 'react';
import { executeH5Payment, session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { newRequestId, paymentParams } from '../utils/payment';

const labels: Record<string, string> = {
  initiated: '待支付',
  paid: '已到账',
  partial_refunded: '已部分退款',
  partially_refunded: '已部分退款',
  refunded: '已退款',
  closed: '已关闭',
  failed: '支付失败',
};

interface PendingRecharge {
  request_id: string;
  amount_cents: number;
}

function readLocalPending(key: string): PendingRecharge | null {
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

function writeLocalPending(key: string, value: PendingRecharge): void {
  try {
    window.localStorage.setItem(key, JSON.stringify(value));
  } catch {
    // 忽略存储异常。
  }
}

function removeLocalPending(key: string): void {
  try {
    window.localStorage.removeItem(key);
  } catch {
    // 忽略存储异常。
  }
}

export function WalletRechargePage() {
  const { token, generation: sessionGen } = useSession();

  const [amount, setAmount] = useState('');
  const [items, setItems] = useState<any[]>([]);
  const [page, setPage] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [paying, setPaying] = useState(false);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const seqRef = useRef(0);
  const ownerSessionRef = useRef<number | null>(null);
  const storageKeyRef = useRef<string | null>(null);
  const pendingRef = useRef<PendingRecharge | null>(null);
  const busyRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      seqRef.current++;
    };
  }, []);

  const load = useCallback(async (more = false, currentPage = page) => {
    const seq = ++seqRef.current;
    const sess = session.generation;
    if (ownerSessionRef.current !== sess) {
      pendingRef.current = null;
      storageKeyRef.current = null;
      setItems([]);
      setAmount('');
      setPending(false);
      setPaying(false);
      setNotice('');
      setError('');
    }
    setNeedsLogin(!session.token);
    if (!session.token) return;
    const targetPage = more ? currentPage + 1 : 1;
    setLoading(true);
    setError('');
    try {
      const result = await session.request('GET', '/user/wallet/recharges', { page: targetPage });
      if (!mountedRef.current || seq !== seqRef.current || sess !== session.generation) return;
      if (
        !result ||
        typeof result.user_id !== 'string' ||
        !/^[1-9]\d{0,19}$/.test(result.user_id) ||
        !Array.isArray(result.items)
      ) {
        throw new Error('充值记录响应异常');
      }
      const key = 'cp_wallet_recharge_' + result.user_id;
      storageKeyRef.current = key;
      ownerSessionRef.current = sess;
      const pendingSaved = readLocalPending(key);
      pendingRef.current = pendingSaved;
      const confirmed = result.items.find(
        (item: any) =>
          pendingSaved &&
          item.request_id === pendingSaved.request_id &&
          item.amount_cents === pendingSaved.amount_cents &&
          ['paid', 'partial_refunded', 'partially_refunded', 'refunded', 'closed', 'failed'].includes(item.status),
      );
      if (confirmed) {
        removeLocalPending(key);
        pendingRef.current = null;
      }
      const rows = result.items.map((item: any) => ({
        ...item,
        amountText: (item.amount_cents / 100).toFixed(2),
        statusText:
          item.status === 'initiated' && !item.can_pay
            ? '支付窗口已结束，等待核实'
            : labels[item.status] || '状态待核实',
      }));
      setItems((prev) => (more ? prev.concat(rows) : rows));
      setPage(targetPage);
      setHasMore(rows.length === 20);
      setPending(!!pendingRef.current);
      if (pendingRef.current) {
        setAmount((pendingRef.current.amount_cents / 100).toFixed(2));
      } else if (confirmed) {
        setAmount('');
      }
    } catch (e) {
      if (mountedRef.current && seq === seqRef.current && sess === session.generation) {
        setError((e as Error).message || '充值记录读取失败');
      }
    } finally {
      if (mountedRef.current && seq === seqRef.current && sess === session.generation) {
        setLoading(false);
      }
    }
  }, [page]);

  useEffect(() => {
    if (!busyRef.current || ownerSessionRef.current !== sessionGen) {
      load(false, 0);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      await load(false, 0);
    } catch (e) {
      setError((e as Error).message || '登录失败');
    }
  }

  async function submit(existing?: PendingRecharge) {
    if (
      busyRef.current ||
      !storageKeyRef.current ||
      ownerSessionRef.current !== session.generation ||
      !session.token
    ) {
      return;
    }
    let req = pendingRef.current;
    if (!req) {
      const match = /^(\d{1,7})(?:\.(\d{1,2}))?$/.exec(amount.trim());
      const centsValue = match ? Number(match[1]) * 100 + Number((match[2] || '').padEnd(2, '0')) : 0;
      req =
        existing && typeof existing.request_id === 'string'
          ? existing
          : { request_id: newRequestId(), amount_cents: centsValue };
      if (req.amount_cents < 100 || req.amount_cents > 5000000) {
        setError('请输入 1 元至 50000 元的金额，最多两位小数');
        return;
      }
    }
    busyRef.current = true;
    const sess = session.generation;
    const key = storageKeyRef.current;
    const current = () => mountedRef.current && sess === session.generation;
    let latestError = '';
    setPaying(true);
    setError('');
    setNotice('');
    try {
      writeLocalPending(key, req);
      pendingRef.current = req;
      setPending(true);
      setAmount((req.amount_cents / 100).toFixed(2));
      const result = await session.request('POST', '/user/wallet/recharge', { ...req });
      if (!current()) return;
      if (result.request_id !== req.request_id || result.amount_cents !== req.amount_cents) {
        throw new Error('充值响应不一致，请刷新核实');
      }
      if (!result.can_pay) {
        removeLocalPending(key);
        pendingRef.current = null;
        setPending(false);
        setAmount('');
        setNotice(
          ['paid', 'partially_refunded', 'refunded'].includes(result.status)
            ? '充值已到账，最新余额请返回钱包查看'
            : '该支付窗口已结束，请核实充值记录及资金流水',
        );
        return;
      }
      await executeH5Payment(paymentParams(result.payment_params));
      if (current()) setNotice('支付操作已完成，到账以服务端记录为准。请刷新记录核实。');
    } catch (e: any) {
      const rejected = !!(e && [400, 403, 409, 422].includes(e.status));
      if (rejected) {
        removeLocalPending(key);
        if (storageKeyRef.current === key) pendingRef.current = null;
      }
      if (current()) {
        if (rejected && storageKeyRef.current === key) setPending(false);
        latestError = String(e.errMsg || '').includes('cancel')
          ? '已取消支付，可继续原充值单'
          : e.message || e.errMsg || '支付未完成，可重试原充值单';
        setError(latestError);
      }
    } finally {
      busyRef.current = false;
      if (current()) {
        setPaying(false);
        await load(false, 0);
        if (current() && latestError) setError(latestError);
      }
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="钱包充值" />
      {needsLogin && (
        <LoginGate desc="登录后可为钱包账户在线充值" actionLabel="微信登录" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <div className="card">
          <div>钱包充值（元）</div>
          <div className="quick-amounts">
            {['10', '20', '30', '50', '100', '200'].map((value) => (
              <button
                type="button"
                className={'account-action' + (Number(amount) === Number(value) ? ' amount-selected' : '')}
                key={value}
                disabled={pending || paying}
                onClick={() => {
                  if (!pending && !busyRef.current) setAmount(value);
                }}
              >
                {value} 元
              </button>
            ))}
          </div>
          <div className="currency-input-box">
            <span className="currency-prefix">¥</span>
            <input
              type="number"
              inputMode="decimal"
              value={amount}
              disabled={pending || paying}
              onChange={(e) => {
                if (!pending && !busyRef.current) setAmount(e.target.value);
              }}
              placeholder="请输入充值金额"
            />
          </div>
          <button
            type="button"
            className="account-action"
            data-variant="primary"
            onClick={() => submit()}
            disabled={paying || loading}
          >
            <span>{paying ? '处理中…' : pending ? '继续原充值单 / 核实结果' : '支付充值'}</span>
          </button>
          <div>到账以服务端支付结果为准，取消或网络中断后可继续同一笔充值。</div>
        </div>
      )}
      {error && <div className="card">{error}</div>}
      {notice && <div className="card">{notice}</div>}
      <button
        type="button"
        className="account-action"
        onClick={() => {
          if (!busyRef.current || ownerSessionRef.current !== session.generation) load(false, 0);
        }}
        disabled={paying || loading}
      >
        刷新充值记录
      </button>
      {items.map((item, index) => (
        <div className="card" key={String(item?.request_id ?? index)}>
          <div className="row">
            <span className="order-no">{item?.pay_order_no}</span>
            <span className="amount-in">¥{item?.amountText}</span>
          </div>
          <div className="text-secondary" style={{ marginTop: 4 }}>{item?.statusText}</div>
          {item?.can_pay && (
            <button
              type="button"
              className="account-action"
              onClick={() => {
                if (!busyRef.current && !pending) {
                  submit({ request_id: item.request_id, amount_cents: item.amount_cents });
                }
              }}
              disabled={paying || pending}
            >
              继续支付
            </button>
          )}
        </div>
      ))}
      {hasMore && (
        <button
          type="button"
          className="account-action"
          onClick={() => load(true, page)}
          disabled={loading || paying}
        >
          加载更多
        </button>
      )}
    </div>
  );
}
