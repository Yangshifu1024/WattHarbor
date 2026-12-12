import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { newRequestId } from '../utils/payment';
import { useAsyncOperation } from '../utils/useAsyncOperation';

const INVOICEABLE_BUSINESS_STATUS = 'completed';
const ORDER_PAGE_SIZE = 20;
const invoiceTypes = ['普通发票', '增值税专用发票'];

function payableCents(order: any): number | null {
  const base = Number(order?.total_cents ?? order?.total_fee_cents);
  if (!Number.isSafeInteger(base) || base < 0) return null;
  const discount = Number.isSafeInteger(order?.discount_cents) && order.discount_cents > 0 ? order.discount_cents : 0;
  const insFee =
    Number.isSafeInteger(order?.insurance_fee_cents) && order.insurance_fee_cents > 0
      ? order.insurance_fee_cents
      : 0;
  const insRefunded = order?.insurance_refund_status === 'refunded';
  const net = Math.max(base - discount, 0) + (insRefunded ? 0 : insFee);
  return net > 0 ? net : null;
}

function invoiceOrder(order: any): boolean {
  return (
    !!order &&
    typeof order.order_no === 'string' &&
    order.order_no.length > 0 &&
    order.business_status === INVOICEABLE_BUSINESS_STATUS &&
    order.payment_status !== 'refunded' &&
    order.insurance_refund_status !== 'processing' &&
    payableCents(order) != null
  );
}

function invoiceUnavailableText(order: any): string {
  return order?.insurance_refund_status === 'processing'
    ? '该订单保费退还处理中，暂不能申请发票'
    : '该订单尚未完成计费、费用为零或已全额退款，暂不能申请发票';
}

function orderAmountText(order: any): string {
  const paid = payableCents(order);
  return paid != null ? (paid / 100).toFixed(2) : '—';
}

function orderLabel(order: any): string {
  return `${order.order_no} · ${order.device_id ?? ''} · ¥${orderAmountText(order)}`;
}

export function InvoiceApplyPage() {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const preferredOrderParam = searchParams.get('order_no') || '';
  const { token, generation: sessionGen } = useSession();

  const [orders, setOrders] = useState<any[]>([]);
  const [orderIndex, setOrderIndex] = useState(-1);
  const [selected, setSelected] = useState<any>(null);
  const [invoiceTypeIndex, setInvoiceTypeIndex] = useState(0);
  const [frozen, setFrozen] = useState(false);
  const [title, setTitle] = useState('');
  const [taxNo, setTaxNo] = useState('');
  const [email, setEmail] = useState('');
  const [loading, setLoading] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [needsLogin, setNeedsLogin] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [page, setPage] = useState(0);
  const [hasMore, setHasMore] = useState(false);

  const op = useAsyncOperation(sessionGen);
  const generationRef = useRef(0);
  const ownerSessionRef = useRef(session.generation);
  const preferredOrderRef = useRef(preferredOrderParam);
  const selectedRef = useRef<any>(null);
  const ordersRef = useRef<any[]>([]);
  const invoiceRequestIdRef = useRef<string | null>(null);
  const invoiceRequestRef = useRef<{ session: number; body: Record<string, unknown> } | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  useEffect(() => {
    selectedRef.current = selected;
  }, [selected]);

  useEffect(() => {
    ordersRef.current = orders;
  }, [orders]);

  const loadOrderDetail = useCallback(async (order: any, prefetched?: any) => {
    const generation = ++generationRef.current;
    setLoadingDetail(true);
    setSelected(null);
    setError('');
    try {
      const detail =
        prefetched || (await session.request('GET', `/user/charge/${encodeURIComponent(order.order_no)}`));
      if (!mountedRef.current || generation !== generationRef.current) return;
      const paid = payableCents(detail);
      if (
        !detail ||
        detail.order_no !== order.order_no ||
        !invoiceOrder(detail) ||
        paid == null
      ) {
        throw new Error(invoiceUnavailableText(detail));
      }
      invoiceRequestIdRef.current = newRequestId();
      invoiceRequestRef.current = null;
      const insFee = Number(detail.insurance_fee_cents) || 0;
      const nextSelected = {
        order_id: order.order_id == null ? '' : String(order.order_id),
        order_no: order.order_no,
        amount_cents: paid,
        amountText: (paid / 100).toFixed(2),
        hasActiveInsurance: insFee > 0 && detail.insurance_refund_status !== 'refunded',
      };
      selectedRef.current = nextSelected;
      setSelected(nextSelected);
    } catch (err) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((err as Error).message || '订单详情读取失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoadingDetail(false);
      }
    }
  }, []);

  const preselect = useCallback(
    async (generation: number, currentOrders: any[]) => {
      const orderNo = preferredOrderRef.current;
      if (!orderNo || !mountedRef.current || generation !== generationRef.current) return;
      const found = currentOrders.findIndex((order) => order.order_no === orderNo);
      if (found >= 0) {
        setOrderIndex(found);
        setSelected(null);
        setError('');
        setNotice('');
        await loadOrderDetail(currentOrders[found]);
        return;
      }
      setLoadingDetail(true);
      setError('');
      setNotice('');
      let detail: any;
      try {
        detail = await session.request('GET', `/user/charge/${encodeURIComponent(orderNo)}`);
      } catch (err) {
        if (mountedRef.current && generation === generationRef.current) {
          setLoadingDetail(false);
          setError((err as Error).message || '订单详情读取失败');
        }
        return;
      }
      if (!mountedRef.current || generation !== generationRef.current) return;
      const paid = payableCents(detail);
      if (!detail || detail.order_no !== orderNo) {
        setLoadingDetail(false);
        setError('未找到要开票的订单');
        return;
      }
      if (!invoiceOrder(detail) || paid == null) {
        setLoadingDetail(false);
        setError(invoiceUnavailableText(detail));
        return;
      }
      const pinned = {
        order_id: detail.order_id,
        order_no: detail.order_no,
        station_name: detail.station_name,
        device_id: detail.device_id,
        business_status: detail.business_status,
        total_cents: paid,
      };
      const nextOrders = [pinned, ...currentOrders.filter((order) => order.order_no !== orderNo)];
      ordersRef.current = nextOrders;
      setOrders(nextOrders);
      setOrderIndex(0);
      setSelected(null);
      await loadOrderDetail(pinned, detail);
    },
    [loadOrderDetail],
  );

  const loadOrders = useCallback(
    async (reset = true, currentPage = page) => {
      const refresh = reset !== false;
      const generation = ++generationRef.current;
      if (!session.token) {
        setNeedsLogin(true);
        setLoading(false);
        setLoadingMore(false);
        setOrders([]);
        setOrderIndex(-1);
        setSelected(null);
        setPage(0);
        setHasMore(false);
        return;
      }
      const targetPage = refresh ? 1 : currentPage + 1;
      setLoading(refresh);
      setLoadingMore(!refresh);
      setLoadingDetail(false);
      setNeedsLogin(false);
      setError('');
      try {
        const result = await session.request('GET', '/user/charge/history', {
          page: targetPage,
          page_size: ORDER_PAGE_SIZE,
          business_status: INVOICEABLE_BUSINESS_STATUS,
        });
        if (!mountedRef.current || generation !== generationRef.current) return;
        const items = Array.isArray(result?.items) ? result.items : [];
        const previous = ordersRef.current;
        const base = refresh ? [] : previous;
        const seen = new Set(base.map((order) => order.order_no));
        const nextOrders = base.concat(
          items.filter((order: any) => invoiceOrder(order) && !seen.has(order.order_no)),
        );
        const selectedNo = selectedRef.current?.order_no;
        if (refresh && selectedNo && !nextOrders.some((order) => order.order_no === selectedNo)) {
          const current = previous.find((order) => order.order_no === selectedNo);
          if (current) nextOrders.unshift(current);
        }
        const total = Number(result?.total);
        const nextHasMore = Number.isInteger(total)
          ? targetPage * ORDER_PAGE_SIZE < total
          : items.length === ORDER_PAGE_SIZE;
        const nextIndex =
          refresh && selectedNo
            ? nextOrders.findIndex((order) => order.order_no === selectedNo)
            : orderIndex;
        ordersRef.current = nextOrders;
        setOrders(nextOrders);
        setPage(targetPage);
        setHasMore(nextHasMore);
        setLoading(false);
        setLoadingMore(false);
        if (refresh) setOrderIndex(nextIndex);
        if (refresh && preferredOrderRef.current && !selectedRef.current) {
          await preselect(generation, nextOrders);
        }
      } catch (err) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((err as Error).message || '订单读取失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
          setLoadingMore(false);
        }
      }
    },
    [orderIndex, page, preselect],
  );

  useEffect(() => {
    const changed = ownerSessionRef.current !== sessionGen;
    ownerSessionRef.current = sessionGen;
    if (changed) {
      preferredOrderRef.current = '';
      invoiceRequestRef.current = null;
      invoiceRequestIdRef.current = null;
      generationRef.current++;
      selectedRef.current = null;
      ordersRef.current = [];
      setOrders([]);
      setOrderIndex(-1);
      setSelected(null);
      setFrozen(false);
      setTitle('');
      setTaxNo('');
      setEmail('');
      setError('');
      setNotice('');
      setLoadingDetail(false);
      setPage(0);
      setHasMore(false);
    }
    loadOrders(true, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await loadOrders(true, 0);
    } catch (err) {
      if (mountedRef.current) setError((err as Error).message || '登录失败');
    }
  }

  async function submit() {
    if (op.busy || !selected) return;
    const cleanTitle = title.trim();
    const cleanTaxNo = taxNo.trim();
    const cleanEmail = email.trim();
    const invoiceType = invoiceTypeIndex === 1 ? 'vat_special' : 'normal';
    if (!cleanTitle || cleanTitle.length > 128) {
      setError('请填写有效的发票抬头（最多 128 字）');
      return;
    }
    if (cleanTaxNo.length > 32) {
      setError('税号最多 32 字符');
      return;
    }
    if (invoiceType === 'vat_special' && !cleanTaxNo) {
      setError('增值税专用发票必须填写税号');
      return;
    }
    if (cleanEmail && (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(cleanEmail) || cleanEmail.length > 128)) {
      setError('邮箱格式无效');
      return;
    }
    const operation = op.begin();
    if (!operation) return;
    setError('');
    setNotice('');
    try {
      if (!invoiceRequestRef.current || invoiceRequestRef.current.session !== session.generation) {
        const reqId = invoiceRequestIdRef.current || (invoiceRequestIdRef.current = newRequestId());
        invoiceRequestRef.current = {
          session: session.generation,
          body: {
            request_id: reqId,
            order_no: selected.order_no,
            invoice_type: invoiceType,
            title: cleanTitle,
            tax_no: cleanTaxNo,
            email: cleanEmail,
          },
        };
      }
      setFrozen(true);
      const response = await session.request('POST', '/user/invoice/apply', invoiceRequestRef.current.body);
      if (!op.isVisible(operation)) return;
      if (!response || !response.invoice_no) throw new Error('申请结果未确认，请到发票记录核实');
      setNotice(`发票申请已提交，编号 ${response.invoice_no}`);
      window.alert(`申请已提交，申请编号：${response.invoice_no}`);
      if (mountedRef.current && operation.session === session.generation) {
        if (window.history.length > 1) navigate(-1);
        else navigate('/invoice/my');
      }
    } catch (err) {
      if (!op.isVisible(operation)) return;
      const status = (err as { status?: number }).status;
      if (status && [400, 403, 404, 409, 422].includes(status)) {
        invoiceRequestRef.current = null;
        invoiceRequestIdRef.current = null;
        setFrozen(false);
        setError((err as Error).message || '发票申请失败');
      } else {
        setError('申请结果待确认，请查看发票记录或重试原申请。');
      }
    } finally {
      op.finish(operation);
    }
  }

  function selectOrder(idx: number) {
    const order = orders[idx];
    setOrderIndex(idx);
    setSelected(null);
    setError('');
    setNotice('');
    if (order) loadOrderDetail(order);
  }

  return (
    <div className="container account-page">
      <PageHeader title="申请发票" />
      {needsLogin && (
        <LoginGate desc="登录后可选择已完成订单申请电子发票" actionLabel="微信登录" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <div className="card">
          <div className="invoice-step-title" style={{ marginTop: 0 }}>1. 选择已完成订单</div>
          <div className="page-footnote">仅列出已完成且费用大于零的订单，可继续加载更早的订单</div>
          <select
            className="sr-only"
            aria-label="选择已完成的充电订单"
            disabled={frozen || op.busy}
            value={orderIndex}
            onChange={(e) => selectOrder(Number(e.target.value))}
          >
            <option value={-1}>选择已完成的充电订单</option>
            {orders.map((o, idx) => (
              <option key={o.order_no} value={idx}>
                {orderLabel(o)}
              </option>
            ))}
          </select>
          {orders.length > 0 && (
            <div className="invoice-order-list" role="radiogroup" aria-label="已完成充电订单列表">
              {orders.map((o, idx) => (
                <button
                  type="button"
                  role="radio"
                  aria-checked={orderIndex === idx}
                  key={o.order_no}
                  className={`invoice-order-option${orderIndex === idx ? ' active' : ''}`}
                  disabled={frozen || op.busy}
                  onClick={() => selectOrder(idx)}
                >
                  <div className="invoice-order-copy">
                    <div className="invoice-order-title">
                      {o.station_name || o.device_id || '已完成订单'}
                      {o.port_no != null ? ` · ${o.port_no} 号端口` : ''}
                    </div>
                    <div className="invoice-order-no">{o.order_no}</div>
                  </div>
                  <span className="invoice-order-amount">¥{orderAmountText(o)}</span>
                </button>
              ))}
            </div>
          )}
          {hasMore && (
            <button
              type="button"
              className="account-action"
              onClick={() => {
                if (!loading && !loadingMore && !loadingDetail && hasMore) loadOrders(false, page);
              }}
              disabled={loading || loadingMore || loadingDetail || op.busy}
            >
              {loadingMore ? '加载中…' : '加载更多'}
            </button>
          )}
          {loadingDetail && <div className="text-secondary">正在读取计费金额…</div>}
          {selected && <div className="invoice-amount-bar">
            <div>订单计费金额：¥{selected.amountText}</div>
            <div className="text-secondary">开票金额由系统核定，优惠和退款会影响金额。</div>
            {selected.hasActiveInsurance && (
              <div className="text-secondary">注意：申请发票后将无法单独退还充电保费。</div>
            )}
          </div>}
          <div className="invoice-step-title">2. 填写抬头信息</div>
          <div style={{ margin: '6px 0 4px' }}>
            <div style={{ fontSize: 13, fontWeight: 600, color: 'var(--text-secondary)', marginBottom: 6 }}>发票类型</div>
            <div className="filter-tabs" role="radiogroup" aria-label="发票类型" style={{ margin: '0 0 8px' }}>
              {invoiceTypes.map((label, idx) => (
                <button
                  type="button"
                  role="radio"
                  aria-checked={invoiceTypeIndex === idx}
                  key={label}
                  className={`filter-tab${invoiceTypeIndex === idx ? ' current' : ''}`}
                  disabled={frozen || op.busy}
                  onClick={() => setInvoiceTypeIndex(idx)}
                >
                  {label}
                </button>
              ))}
            </div>
          </div>
          <input
            placeholder="发票抬头"
            maxLength={128}
            disabled={frozen || op.busy}
            value={title}
            onChange={(e) => setTitle(e.target.value)}
          />
          {invoiceTypeIndex === 1 && (
            <input
              placeholder="纳税人识别号"
              maxLength={32}
              disabled={frozen || op.busy}
            value={taxNo}
              onChange={(e) => setTaxNo(e.target.value)}
            />
          )}
          <input
            placeholder="接收邮箱（选填）"
            maxLength={128}
            disabled={frozen || op.busy}
            value={email}
            onChange={(e) => setEmail(e.target.value)}
          />
          <button
            type="button"
            className="account-action"
            data-variant="primary"
            onClick={submit}
            disabled={op.busy || loadingDetail || !selected}
          >
            {op.busy ? '提交中…' : frozen ? '重试原申请' : '提交申请'}
          </button>
        </div>
      )}
      {loading && <div className="card">正在读取已完成订单…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button
            type="button"
            className="account-action"
            onClick={() => loadOrders(true, 0)}
            disabled={loading || op.busy}
          >
            重试
          </button>
        </div>
      )}
      {notice && <div className="card success">{notice}</div>}
      {!loading && !loadingMore && !error && !needsLogin && !orders.length && !hasMore && (
        <div className="card">没有可申请开票的已完成订单</div>
      )}
      {!loading && !loadingMore && !error && !needsLogin && !orders.length && hasMore && (
        <div className="card">当前页暂无可申请开票的订单，可点击“加载更多”继续查找</div>
      )}
    </div>
  );
}
