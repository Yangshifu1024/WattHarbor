import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { formatBill } from '../utils/bill';

export function BillDetailPage() {
  const navigate = useNavigate();
  const params = useParams<{ id: string }>();
  const [searchParams] = useSearchParams();
  const rawId = params.id || searchParams.get('id') || '';
  const billId = /^[1-9]\d{0,19}$/.test(rawId) ? rawId : '';
  const { token, generation: sessionGen } = useSession();

  const [bill, setBill] = useState<any>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);
  const [readSaving, setReadSaving] = useState(false);
  const [readNotice, setReadNotice] = useState('');
  const [readError, setReadError] = useState('');

  const generationRef = useRef(0);
  const readBillIdRef = useRef('');
  const readPendingRef = useRef<Promise<void> | null>(null);
  const readConfirmedRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const markRead = useCallback(async (id: string) => {
    if (readBillIdRef.current === id && (readPendingRef.current || readConfirmedRef.current)) {
      return readPendingRef.current;
    }
    readBillIdRef.current = id;
    readConfirmedRef.current = false;
    setReadSaving(true);
    setReadError('');
    setReadNotice('');
    const pending = session
      .request('POST', '/user/bills/' + encodeURIComponent(id) + '/read', {})
      .then((result) => {
        if (!result || result.read !== true) throw new Error('已读状态未确认');
      })
      .then(() => {
        readPendingRef.current = null;
        if (readBillIdRef.current !== id || !mountedRef.current) return;
        readConfirmedRef.current = true;
        setReadSaving(false);
        setReadNotice('已标记为已读');
        setBill((prev: any) => (prev ? { ...prev, unread: false } : prev));
      })
      .catch((e) => {
        readPendingRef.current = null;
        if (readBillIdRef.current !== id || !mountedRef.current) return;
        setReadSaving(false);
        setReadError((e as Error).message || '已读状态保存失败，可刷新重试');
      });
    readPendingRef.current = pending;
    return pending;
  }, []);

  const load = useCallback(async () => {
    if (!billId) {
      setError('缺少账单标识');
      setBill(null);
      return;
    }
    if (!session.token) {
      setNeedsLogin(true);
      setBill(null);
      setLoading(false);
      return;
    }
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    setNeedsLogin(false);
    setBill(null);
    try {
      const data = await session.request('GET', '/user/bills/' + encodeURIComponent(billId));
      if (!mountedRef.current || generation !== generationRef.current) return;
      if (!data || !data.id) throw new Error('账单详情响应异常');
      const view = formatBill(data);
      if (readBillIdRef.current === data.id && readConfirmedRef.current) view.unread = false;
      setBill(view);
      if (!data.read_at && data.read !== true) await markRead(billId);
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '账单详情加载失败');
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [billId, markRead]);

  useEffect(() => {
    load();
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败，请重试');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="账单详情" />
      {needsLogin && (
        <LoginGate desc="登录后查看账单电费与服务费明细" actionLabel="微信登录" onLogin={handleLogin} disabled={loading} />
      )}
      {loading && !bill && <div className="card">正在读取账单…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={load} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {bill && (() => {
        const totalCents = Number(bill.total_cents) || 0;
        const elecCents = Number(bill.electric_cents) || 0;
        const insCents = Number(bill.insurance_fee_cents) || 0;
        const elecPct = totalCents > 0 ? Math.max(0, Math.min(100, Math.round((elecCents / totalCents) * 100))) : 50;
        const insPct =
          bill.hasInsurance && totalCents > 0
            ? Math.max(1, Math.min(100 - elecPct, Math.round((insCents / totalCents) * 100)))
            : 0;
        const svcPct = Math.max(0, 100 - elecPct - insPct);
        return (
          <>
            <div className="card">
              <span className="bill-no">账单号 {bill.bill_no}</span>
              <div className="bill-amount">{bill.totalText}</div>
              <div className="fee-split-bar">
                <div className="fee-split-elec" style={{ width: `${elecPct}%` }} />
                <div className="fee-split-svc" style={{ width: `${svcPct}%` }} />
                {insPct > 0 && <div style={{ width: `${insPct}%`, background: '#faad14' }} />}
              </div>
              <div className="fee-legend">
                <span><i className="legend-dot elec" />电费 {bill.electricText}</span>
                <span><i className="legend-dot svc" />服务费 {bill.serviceText}</span>
                {bill.hasInsurance && (
                  <span><i className="legend-dot" style={{ background: '#faad14' }} />充电保费 {bill.insuranceFeeText}</span>
                )}
              </div>
            </div>
            <div className="card">
              <div className="kv-row"><span>来源订单</span><span className="order-no">{bill.order_no || '—'}</span></div>
              {bill.hasInsurance && (
                <div className="kv-row"><span>充电保费</span><span>{bill.insuranceFeeText}</span></div>
              )}
              {bill.hasInsurance && bill.insuranceRefundLabel && (
                <div className="kv-row"><span>保费状态</span><span>{bill.insuranceRefundLabel}</span></div>
              )}
              {(bill.discount_cents > 0 || bill.hasInsurance) && (
                <>
                  {bill.discount_cents > 0 && (
                    <div className="kv-row"><span>优惠券抵扣</span><span>{bill.discountText}</span></div>
                  )}
                  <div className="kv-row"><span>折后应付</span><span>{bill.payableText}</span></div>
                </>
              )}
              <div className="kv-row"><span>设备编号</span><span className="order-no">{bill.device_id || '—'}</span></div>
              <div className="kv-row"><span>出账时间</span><span>{bill.issuedText}</span></div>
              <div className="kv-row"><span>已读状态</span><span className="success">{bill.unread ? '未读' : bill.readText || '已读'}</span></div>
              {readSaving && <div className="text-secondary">正在保存已读状态…</div>}
              {readNotice && <div className="success">{readNotice}</div>}
              {readError && <div className="error">{readError}</div>}
            </div>
            <button
              type="button"
              className="account-action"
              data-variant="primary"
              onClick={() => {
                if (bill.order_no) navigate('/charge/detail?order_id=' + encodeURIComponent(bill.order_no));
              }}
              disabled={!bill.order_no}
            >
              查看来源订单
            </button>
          </>
        );
      })()}
    </div>
  );
}
