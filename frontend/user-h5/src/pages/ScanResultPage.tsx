import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { executeH5Payment, session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { ChargingBanner } from '../components/ChargingBanner';
import { MobileHeader, Notice } from '../components/Header';
import { TabBar } from '../components/TabBar';
import { newRequestId, paymentParams } from '../utils/payment';
import { deviceView, normalizeCode, portView } from '../utils/scan';
import { offerView, type OfferView } from '../utils/scheme';

const modes: { key: 'amount' | 'duration' | 'energy'; label: string }[] = [
  { key: 'amount', label: '按金额' },
  { key: 'duration', label: '按时长' },
  { key: 'energy', label: '按电量' },
];

const centsText = (cents: number) => '¥' + (Math.trunc(cents) / 100).toFixed(2);

export function ScanResultPage() {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const { token, generation: sessionGen, paymentMode } = useSession();

  const rawCode = searchParams.get('code') || '';
  const stationName = searchParams.get('station') || '';
  const rawNumber = searchParams.get('number') || '';
  const deviceNumber = /^\d+$/.test(rawNumber) ? rawNumber : '';

  const [deviceId, setDeviceId] = useState('');
  const [singlePort, setSinglePort] = useState(false);
  const [deviceNotice, setDeviceNotice] = useState('');
  const [ports, setPorts] = useState<any[]>([]);
  const [selected, setSelected] = useState<any>(null);
  const [offers, setOffers] = useState<OfferView[]>([]);
  const [selectedOffer, setSelectedOffer] = useState<OfferView | null>(null);
  const [offerMode, setOfferMode] = useState<'amount' | 'duration' | 'energy'>('amount');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [paying, setPaying] = useState(false);
  const [paymentNotice, setPaymentNotice] = useState('');
  const [paymentNo, setPaymentNo] = useState('');
  const [startAttempted, setStartAttempted] = useState(false);
  const [canRetryPayment, setCanRetryPayment] = useState(false);
  const [feeText, setFeeText] = useState('');
  const [display, setDisplay] = useState<any>({});
  const [stopWhenFull, setStopWhenFull] = useState(false);
  const [coupons, setCoupons] = useState<any[]>([]);
  const [couponGrantId, setCouponGrantId] = useState(0);
  const [quote, setQuote] = useState<any>(null);
  const [quoteError, setQuoteError] = useState('');
  const [payMethod, setPayMethod] = useState<'wechat' | 'balance'>('wechat');
  const [walletBalance, setWalletBalance] = useState<{ available_cents: number; status: string } | null>(null);

  const generationRef = useRef(0);
  const quoteTicketRef = useRef(0);
  const payingRef = useRef(false);
  const startAttemptedRef = useRef(false);
  const requestIdRef = useRef<string | null>(null);
  const checkoutRef = useRef<any>(null);
  const checkoutGenRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const loadBalance = useCallback(async () => {
    if (!session.token) {
      if (mountedRef.current) setWalletBalance(null);
      return null;
    }
    try {
      const res = await session.request<any>('GET', '/user/wallet/balance');
      if (mountedRef.current && Number.isSafeInteger(res?.available_cents)) {
        const next = {
          available_cents: res.available_cents,
          status: typeof res.status === 'string' && res.status ? res.status : 'active',
        };
        setWalletBalance(next);
        return next;
      }
    } catch {
      // 余额查询失败时不阻塞在线支付
    }
    if (mountedRef.current) setWalletBalance(null);
    return null;
  }, []);

  useEffect(() => {
    void loadBalance();
  }, [loadBalance, token, sessionGen]);

  const loadOffers = useCallback(async (portID: string, generation: number) => {
    const result = await session.request('POST', '/user/scan/offers', { port_id: portID }, false);
    if (!mountedRef.current || generation !== generationRef.current) return;
    if (!result || result.port_id !== portID || !Array.isArray(result.items)) {
      throw new Error('充电方案响应异常');
    }
    const nextOffers = result.items.map(offerView);
    const nextMode =
      (['amount', 'duration', 'energy'] as const).find((mode) =>
        nextOffers.some((offer: OfferView) => offer.mode === mode),
      ) || 'amount';
    setOffers(nextOffers);
    setOfferMode(nextMode);
    setSelectedOffer(null);
    setDisplay(result.display || {});
    setStopWhenFull(!!result.stop_when_full);
    setCoupons([]);
    setCouponGrantId(0);
    setQuote(null);
    setQuoteError('');
  }, []);

  const load = useCallback(async () => {
    if (payingRef.current || startAttemptedRef.current) return;
    const generation = ++generationRef.current;
    setDeviceId('');
    setDeviceNotice('');
    setPorts([]);
    setSelected(null);
    setOffers([]);
    setSelectedOffer(null);
    setError('');
    setLoading(true);
    setCoupons([]);
    setCouponGrantId(0);
    setQuote(null);
    setQuoteError('');
    try {
      const code = normalizeCode(rawCode);
      const result = await session.request('POST', '/user/scan/resolve', { code }, false);
      if (!mountedRef.current || generation !== generationRef.current) return;
      if (
        !result ||
        !['port', 'device'].includes(result.kind) ||
        typeof result.device_id !== 'string' ||
        (result.kind === 'device' && !Array.isArray(result.ports))
      ) {
        throw new Error('二维码解析结果异常，请重试');
      }
      const operation = deviceView(result.device_status);
      const nextPorts = (result.kind === 'port' ? [result.port] : result.ports).map(portView);
      if (
        nextPorts.some((p: any) => p.device_id !== result.device_id || p.device_status !== operation.deviceStatus) ||
        new Set(nextPorts.map((p: any) => p.port_id)).size !== nextPorts.length
      ) {
        throw new Error('端口信息异常，请重试');
      }
      setDeviceId(result.device_id);
      setSinglePort(result.kind === 'port');
      setDeviceNotice(operation.deviceNotice);
      setPorts(nextPorts);
      setSelected(result.kind === 'port' ? nextPorts[0] : null);
      if (result.kind === 'port' && nextPorts[0].selectable) {
        await loadOffers(nextPorts[0].port_id, generation);
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '二维码解析失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [rawCode, loadOffers]);

  useEffect(() => {
    load();
  }, [load]);

  const loadQuote = useCallback(async (portID: string, offerID: number, grantID: number) => {
    const ticket = ++quoteTicketRef.current;
    const result = await session.request('POST', '/user/scan/coupon-quote', {
      port_id: portID,
      offer_id: offerID,
      coupon_grant_id: grantID || 0,
    });
    if (!mountedRef.current || ticket !== quoteTicketRef.current) return null;
    if (
      !result ||
      !Array.isArray(result.items) ||
      !Number.isSafeInteger(result.payable_cents) ||
      !Number.isSafeInteger(result.discount_cents) ||
      !Number.isSafeInteger(result.total_cents) ||
      !Number.isSafeInteger(result.coupon_grant_id)
    ) {
      throw new Error('优惠券报价响应异常');
    }
    const nextCoupons = result.items.map((item: any) => ({
      ...item,
      discountText: centsText(item.discount_cents || 0),
      payableText: centsText(item.payable_cents || 0),
    }));
    const applied = result.coupon_grant_id;
    const nextQuote = {
      total_cents: result.total_cents,
      discount_cents: result.discount_cents,
      payable_cents: result.payable_cents,
      coupon_grant_id: applied,
      payableText: centsText(result.payable_cents),
      discountText: centsText(result.discount_cents),
    };
    setCoupons(nextCoupons);
    setCouponGrantId(applied);
    setQuote(nextQuote);
    setQuoteError(grantID && applied !== grantID ? result.selection_reason || '优惠券不可用' : '');
    return nextQuote;
  }, []);

  async function selectPort(id: string) {
    const chosen = ports.find((p) => p.port_id === id);
    if (!chosen || !chosen.selectable || loading || payingRef.current || startAttemptedRef.current) return;
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    setSelected(null);
    setOffers([]);
    setSelectedOffer(null);
    setCoupons([]);
    setCouponGrantId(0);
    setQuote(null);
    setQuoteError('');
    try {
      const port = portView(await session.request('POST', '/user/scan/port', { port_id: id }, false));
      if (!mountedRef.current || generation !== generationRef.current) return;
      if (port.port_id !== id || port.device_id !== deviceId) throw new Error('端口信息不匹配，请刷新重试');
      const operation = deviceView(port.device_status);
      setDeviceNotice(operation.deviceNotice);
      setSelected(port);
      setPorts((prev) =>
        prev.map((p) =>
          portView({ ...p, ...(p.port_id === id ? port : {}), device_status: operation.deviceStatus }),
        ),
      );
      if (port.selectable) await loadOffers(id, generation);
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '端口读取失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }

  function selectMode(mode: 'amount' | 'duration' | 'energy') {
    if (loading || payingRef.current || startAttemptedRef.current || mode === offerMode) return;
    requestIdRef.current = null;
    setOfferMode(mode);
    setSelectedOffer(null);
    setError('');
    setCoupons([]);
    setCouponGrantId(0);
    setQuote(null);
    setQuoteError('');
  }

  async function selectOffer(id: number) {
    if (loading || startAttemptedRef.current || payingRef.current) return;
    const chosen = offers.find((item) => item.id === id && item.mode === offerMode);
    if (!chosen) return;
    requestIdRef.current = null;
    setSelectedOffer(chosen);
    setError('');
    setCouponGrantId(0);
    setCoupons([]);
    setQuote(null);
    setQuoteError('');
    if (!token || !selected) return;
    try {
      await loadQuote(selected.port_id, chosen.id, 0);
    } catch (e) {
      if (mountedRef.current) setQuoteError((e as Error).message || '优惠券报价失败');
    }
  }

  async function selectCoupon(id: number) {
    if (loading || payingRef.current || startAttemptedRef.current || !selectedOffer || !selected) return;
    if (!Number.isSafeInteger(id) || id < 0) return;
    const item = id === 0 ? null : coupons.find((c) => c.grant_id === id);
    if (id !== 0 && (!item || !item.usable)) return;
    requestIdRef.current = null;
    setCouponGrantId(id);
    setError('');
    try {
      await loadQuote(selected.port_id, selectedOffer.id, id);
    } catch (e) {
      if (mountedRef.current) {
        setQuoteError((e as Error).message || '优惠券报价失败');
        setQuote(null);
        setCouponGrantId(0);
      }
    }
  }

  function selectPayMethod(next: 'wechat' | 'balance') {
    if (loading || payingRef.current || startAttemptedRef.current || next === payMethod) return;
    requestIdRef.current = null;
    setPayMethod(next);
    setError('');
    setPaymentNotice('');
  }

  function openCharging() {
    const orderNo = checkoutRef.current?.charge_order_no;
    if (orderNo) {
      navigate(
        `/charge/charging?order_id=${encodeURIComponent(orderNo)}&device_id=${encodeURIComponent(deviceId)}&port_no=${selected?.port_no ?? ''}`,
        { replace: true },
      );
      return;
    }
    const pNo = checkoutRef.current?.merchant_order_no;
    if (!pNo) {
      navigate('/charge/history');
      return;
    }
    navigate(
      `/charge/charging?payment_no=${encodeURIComponent(pNo)}&device_id=${encodeURIComponent(deviceId)}&port_no=${selected?.port_no ?? ''}`,
      { replace: true },
    );
  }

  async function pay() {
    if (payingRef.current || loading || !mountedRef.current) return;
    if (startAttemptedRef.current && checkoutRef.current && !canRetryPayment) return;
    const port = selected;
    if (!port?.selectable && !checkoutRef.current) {
      setError('请先选择空闲端口');
      return;
    }
    const offer = selectedOffer;
    if (!offer && !checkoutRef.current) {
      setError('请先选择充电方案');
      return;
    }
    payingRef.current = true;
    setPaying(true);
    setPaymentNotice('');
    setError('');
    let balanceRequestedInAttempt = false;
    try {
      if (!session.token) {
        const proceed = window.confirm('登录后继续支付：查看设备无需登录，发起支付前需先登录。');
        if (!proceed || !mountedRef.current) return;
        await session.login();
      }
      if (!mountedRef.current) return;
      const currentGen = session.generation;
      let payableCentsVal = offer!.price_cents;
      let payableText = offer!.priceText;
      let discountNote = '';
      if (!checkoutRef.current && session.token) {
        try {
          const freshQuote = await loadQuote(port.port_id, offer!.id, couponGrantId);
          if (freshQuote && Number.isSafeInteger(freshQuote.payable_cents)) {
            payableCentsVal = freshQuote.payable_cents;
            payableText = freshQuote.payableText;
            if (freshQuote.discount_cents > 0) discountNote = '优惠 ' + freshQuote.discountText + '，';
          }
        } catch (e) {
          if (couponGrantId) throw e;
          setQuoteError((e as Error).message || '优惠券报价失败');
        }
      }
      if (!checkoutRef.current && payMethod === 'balance') {
        const latestBal = await loadBalance();
        if (!mountedRef.current) return;
        if (latestBal) {
          if (latestBal.status !== 'active') {
            throw new Error('钱包已冻结，暂不可使用余额支付');
          }
          if (latestBal.available_cents < payableCentsVal) {
            throw new Error('钱包可用余额不足，请先充值或改用在线支付');
          }
        }
      }
      const methodNote = payMethod === 'balance' ? '（钱包余额支付）' : '';
      const confirmed = window.confirm(
        `确认充电方案：${stationName ? stationName + '，' : ''}设备 ${port.device_id}，端口 ${port.port_no}，${offer!.name}，支付 ${payableText}${methodNote}。${discountNote}${offer!.ruleText}`,
      );
      if (!confirmed || !mountedRef.current) return;
      if (currentGen !== session.generation || (checkoutRef.current && checkoutGenRef.current !== currentGen)) {
        throw new Error('登录账号已变化，请重新核实');
      }
      if (!checkoutRef.current) {
        if (!requestIdRef.current) requestIdRef.current = newRequestId();
        balanceRequestedInAttempt = payMethod === 'balance';
        startAttemptedRef.current = true;
        setStartAttempted(true);
        const startBody: Record<string, unknown> = {
          client_request_id: requestIdRef.current,
          port_id: port.port_id,
          offer_id: offer!.id,
          coupon_grant_id: couponGrantId || 0,
        };
        if (payMethod === 'balance') {
          startBody.pay_method = 'balance';
        }
        const checkout = await session.request('POST', '/user/scan/start', startBody);
        if (currentGen !== session.generation) throw new Error('登录账号已变化，请重新核实');
        if (
          !checkout ||
          !checkout.merchant_order_no ||
          !Number.isSafeInteger(checkout.payable_cents) ||
          (!checkout.paid && !checkout.payment_params)
        ) {
          throw new Error('支付意图响应异常，请核实支付状态');
        }
        checkoutRef.current = checkout;
        checkoutGenRef.current = currentGen;
        if (mountedRef.current) {
          setPaymentNo(checkout.merchant_order_no);
          setFeeText(centsText(checkout.payable_cents));
        }
      }
      if (checkoutRef.current.paid) {
        void loadBalance();
        if (!mountedRef.current) return;
        setCanRetryPayment(false);
        setPaymentNotice('余额已扣除，正在启动充电设备。');
        openCharging();
        return;
      }
      const expiresAt = Date.parse(checkoutRef.current.expires_at);
      if (!Number.isFinite(expiresAt) || expiresAt <= Date.now()) {
        setCanRetryPayment(false);
        throw new Error('支付意图已过期，请查看订单记录');
      }
      const params = paymentParams(checkoutRef.current.payment_params);
      setCanRetryPayment(true);
      await executeH5Payment(params);
      if (!mountedRef.current) return;
      if (currentGen !== session.generation) {
        setCanRetryPayment(false);
        setPaymentNotice('登录账号已变化，请登录原账号核实支付。');
        return;
      }
      setCanRetryPayment(false);
      setPaymentNotice('付款操作已完成，正在等待服务端确认支付和设备启动。');
      openCharging();
    } catch (e: any) {
      if (mountedRef.current) {
        if (balanceRequestedInAttempt && (e?.status === 400 || e?.status === 409)) {
          startAttemptedRef.current = false;
          setStartAttempted(false);
          requestIdRef.current = null;
          void loadBalance();
        }
        setPaymentNotice(
          !startAttemptedRef.current && (!session.token || e?.status === 401)
            ? '登录已失效，请重新登录后支付。'
            : /cancel/i.test(e?.errMsg || '')
              ? '已取消付款，可继续支付同一支付单，或查看订单记录。'
              : e?.message || '支付结果暂不确定，请查看订单记录，避免重复付款。',
        );
      }
    } finally {
      payingRef.current = false;
      if (mountedRef.current) setPaying(false);
    }
  }

  const locked = paying || startAttempted;
  const canChoose = selected?.selectable;
  const availableModes = modes.filter((mode) => offers.some((offer) => offer.mode === mode.key));
  const visibleOffers = offers.filter((offer) => offer.mode === offerMode);
  const payableCentsVal = quote?.payable_cents ?? selectedOffer?.price_cents ?? null;
  const payableText = quote?.payableText || selectedOffer?.priceText;
  const walletFrozen = !!walletBalance && walletBalance.status !== 'active';
  const balanceInsufficient =
    !!walletBalance && payableCentsVal != null && walletBalance.available_cents < payableCentsVal;
  const balanceBlocked = payMethod === 'balance' && (walletFrozen || balanceInsufficient);
  const submitLabel = canRetryPayment
    ? '继续原支付单'
    : startAttempted
      ? '核实原操作'
      : !canChoose
        ? '请选择端口'
        : !selectedOffer
          ? '请选择套餐'
          : payMethod === 'balance' && walletFrozen
            ? '钱包已冻结'
            : payMethod === 'balance' && balanceInsufficient
              ? '余额不足，请充值'
              : payMethod === 'balance'
                ? '余额支付 ' + payableText + ' 并充电'
                : '预付 ' + payableText + ' 并充电';

  return (
    <div className="mobile-shell">
      <div className="mobile-page device-page">
        <MobileHeader parent={stationName || '返回'} />
        <ChargingBanner compact />
        {loading && <Notice>正在读取端口与套餐…</Notice>}
        {error && (
          <Notice tone="error" retry={load} busy={loading || locked}>
            {error}
          </Notice>
        )}
        {deviceId && (
          <>
            <div className="card">
              <span className="section-title serial">
                {deviceNumber ? deviceNumber + ' 号设备' : '充电设备'}
              </span>
              <span className="muted">
                {stationName} {deviceId}
                {deviceNotice && ' · ' + deviceNotice}
              </span>
            </div>

            <div className="card">
              <div className="section-line" style={{ marginBottom: 10 }}>
                <span className="section-subtitle">选择端口</span>
                <span className="muted">
                  {singlePort
                    ? '已识别端口'
                    : '空闲 ' + ports.filter((p) => p.selectable).length + ' / ' + ports.length}
                </span>
              </div>
              <div className="metal-ports">
                {ports.map((p) => (
                  <button
                    type="button"
                    className={'metal-option' + (selected?.port_id === p.port_id ? ' chosen' : '')}
                    key={p.port_id}
                    disabled={loading || locked || !p.selectable}
                    onClick={() => selectPort(p.port_id)}
                  >
                    <span className="port-number">{String(p.port_no).padStart(2, '0')}</span>
                    <span className="muted">{p.statusLabel}</span>
                  </button>
                ))}
              </div>
              {!ports.length && <Notice>该设备暂无端口信息</Notice>}
            </div>

            <div className="card">
              <div className="section-subtitle" style={{ marginBottom: 8 }}>充电套餐</div>
              {canChoose ? (
                <>
                  {availableModes.length > 0 && (
                    <div className="metal-modes">
                      {availableModes.map((mode) => (
                        <button
                          type="button"
                          className={offerMode === mode.key ? 'mode-current' : ''}
                          key={mode.key}
                          disabled={loading || locked}
                          onClick={() => selectMode(mode.key)}
                        >
                          {mode.label}
                        </button>
                      ))}
                    </div>
                  )}
                  <div className="metal-offers">
                    {visibleOffers.map((offer) => (
                      <button
                        type="button"
                        className={'metal-option' + (selectedOffer?.id === offer.id ? ' chosen' : '')}
                        key={offer.id}
                        disabled={loading || locked}
                        onClick={() => selectOffer(offer.id)}
                      >
                        <span className="offer-value">{offer.priceText}</span>
                        <span>{offer.name}</span>
                        {offer.mode !== 'amount' && (
                          <span className="muted">
                            {offer.mode === 'duration'
                              ? `${offer.duration_minutes} 分钟`
                              : `${(offer.energy_wh ?? 0) / 1000} 度`}
                          </span>
                        )}
                      </button>
                    ))}
                  </div>
                  {!loading && !visibleOffers.length && (
                    <Notice>{availableModes.length > 1 ? '暂无可用套餐，请切换其他模式' : '暂无可用充电套餐'}</Notice>
                  )}
                  {selectedOffer && (
                    <div className="rule-tip">
                      {selectedOffer.ruleText}
                      {display?.fee_split_inline && (
                        <div>
                          {selectedOffer.mode === 'duration'
                            ? '支付价格为时长套餐费'
                            : '按冻结电费与服务费单价结算'}
                        </div>
                      )}
                    </div>
                  )}
                  {stopWhenFull && <div className="rule-tip">支持满充停止，按实际消费退款</div>}
                </>
              ) : (
                <span className="muted">{selected ? '此端口当前不可充电。' : '请先选择一个空闲端口。'}</span>
              )}
            </div>

            {canChoose && selectedOffer && quote && (
              <div className="card">
                <div className="section-subtitle" style={{ marginBottom: 4 }}>优惠券</div>
                <div className="coupon-choices">
                  <button
                    type="button"
                    className={'metal-option' + (!couponGrantId ? ' chosen' : '')}
                    disabled={loading || locked}
                    onClick={() => selectCoupon(0)}
                  >
                    不使用优惠券
                  </button>
                  {coupons.map((item) =>
                    item.usable ? (
                      <button
                        type="button"
                        className={'metal-option' + (couponGrantId === item.grant_id ? ' chosen' : '')}
                        key={item.grant_id}
                        disabled={loading || locked}
                        onClick={() => selectCoupon(item.grant_id)}
                      >
                        <span>{item.name}</span>
                        <span className="muted">
                          优惠 {item.discountText}，实付 {item.payableText}
                        </span>
                      </button>
                    ) : (
                      <span className="muted" key={item.grant_id}>
                        {item.name}：{item.reason}
                      </span>
                    ),
                  )}
                </div>
                {!coupons.length && <span className="muted">当前没有可用优惠券</span>}
                {quote.discount_cents > 0 && (
                  <div className="rule-tip">
                    优惠 {quote.discountText}，实付 {quote.payableText}
                  </div>
                )}
              </div>
            )}
            {quoteError && <Notice tone="error">{quoteError}</Notice>}

            {canChoose && selectedOffer && (
              <div className="card">
                <div className="section-subtitle">支付方式</div>
                <div className="pay-method-list" role="radiogroup" aria-label="支付方式">
                  <button
                    type="button"
                    role="radio"
                    aria-checked={payMethod === 'wechat'}
                    className={`pay-method-option${payMethod === 'wechat' ? ' chosen' : ''}`}
                    disabled={loading || locked}
                    onClick={() => selectPayMethod('wechat')}
                  >
                    <div className="pay-method-copy">
                      <span className="pay-method-title">
                        {paymentMode === 'simulation' ? '在线支付（模拟支付）' : '微信支付'}
                      </span>
                      <span className="pay-method-sub">预付扣款，结束后差额自动原路退回</span>
                    </div>
                    <div className="pay-method-right">
                      <span className="pay-method-radio" />
                    </div>
                  </button>
                  <button
                    type="button"
                    role="radio"
                    aria-checked={payMethod === 'balance'}
                    className={`pay-method-option${payMethod === 'balance' ? ' chosen' : ''}`}
                    disabled={loading || locked}
                    onClick={() => selectPayMethod('balance')}
                  >
                    <div className="pay-method-copy">
                      <span className="pay-method-title">钱包余额</span>
                      <span className={`pay-method-sub${walletFrozen || balanceInsufficient ? ' warn' : ''}`}>
                        {!token
                          ? '登录后可使用钱包余额扣款'
                          : !walletBalance
                            ? '优先使用账户可用余额直接扣除'
                            : walletFrozen
                              ? '钱包已冻结，暂不可用'
                              : balanceInsufficient
                                ? `可用 ${centsText(walletBalance.available_cents)}（余额不足）`
                                : `可用 ${centsText(walletBalance.available_cents)}`}
                      </span>
                    </div>
                    <div className="pay-method-right">
                      <span className="pay-method-radio" />
                    </div>
                  </button>
                </div>
                {token && walletBalance && !walletFrozen && balanceInsufficient && (
                  <div
                    className="detail-alert-error"
                    style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}
                  >
                    <span>当前可用余额不足，可充值后使用余额或选择在线支付</span>
                    <button
                      type="button"
                      className="pay-method-recharge"
                      disabled={paying}
                      onClick={() => navigate('/wallet/recharge')}
                    >
                      去充值 ›
                    </button>
                  </div>
                )}
              </div>
            )}

            <div className="checkout-bar-card">
              <div className="checkout-price-col">
                <span className="checkout-price-label">
                  {quote?.discount_cents > 0 ? `实付金额（已优惠 ${quote.discountText}）` : '预付金额'}
                </span>
                <span className="checkout-price-value">{payableText || '—'}</span>
              </div>
              <button
                type="button"
                className="checkout-submit-btn"
                data-variant="primary"
                onClick={pay}
                disabled={
                  loading ||
                  paying ||
                  !canChoose ||
                  !selectedOffer ||
                  (!startAttempted && balanceBlocked) ||
                  (startAttempted && !!paymentNo && !canRetryPayment)
                }
              >
                {paying ? '处理中…' : submitLabel}
              </button>
            </div>
          </>
        )}
        {paymentNotice && <Notice>{paymentNotice}</Notice>}
        {startAttempted && (
          <div>
            {paymentNo && (
              <span className="muted">
                支付单 {paymentNo} · {feeText}
              </span>
            )}
            <button type="button" disabled={paying} onClick={openCharging}>
              查看充电状态
            </button>
            <button type="button" onClick={() => navigate('/charge/history')}>
              查看订单记录
            </button>
          </div>
        )}
      </div>
      <TabBar active="home" disabled={paying} />
    </div>
  );
}
