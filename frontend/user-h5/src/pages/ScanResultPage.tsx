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
  const { token } = useSession();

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

  function openCharging() {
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
    try {
      if (!session.token) {
        const proceed = window.confirm('登录后继续支付：查看设备无需登录，发起支付前需先登录。');
        if (!proceed || !mountedRef.current) return;
        await session.login();
      }
      if (!mountedRef.current) return;
      const currentGen = session.generation;
      let payableText = offer!.priceText;
      let discountNote = '';
      if (!checkoutRef.current && session.token) {
        try {
          const freshQuote = await loadQuote(port.port_id, offer!.id, couponGrantId);
          if (freshQuote && Number.isSafeInteger(freshQuote.payable_cents)) {
            payableText = freshQuote.payableText;
            if (freshQuote.discount_cents > 0) discountNote = '优惠 ' + freshQuote.discountText + '，';
          }
        } catch (e) {
          if (couponGrantId) throw e;
          setQuoteError((e as Error).message || '优惠券报价失败');
        }
      }
      const confirmed = window.confirm(
        `确认充电方案：${stationName ? stationName + '，' : ''}设备 ${port.device_id}，端口 ${port.port_no}，${offer!.name}，支付 ${payableText}。${discountNote}${offer!.ruleText}`,
      );
      if (!confirmed || !mountedRef.current) return;
      if (currentGen !== session.generation || (checkoutRef.current && checkoutGenRef.current !== currentGen)) {
        throw new Error('登录账号已变化，请重新核实');
      }
      if (!checkoutRef.current) {
        if (!requestIdRef.current) requestIdRef.current = newRequestId();
        startAttemptedRef.current = true;
        setStartAttempted(true);
        const checkout = await session.request('POST', '/user/scan/start', {
          client_request_id: requestIdRef.current,
          port_id: port.port_id,
          offer_id: offer!.id,
          coupon_grant_id: couponGrantId || 0,
        });
        if (currentGen !== session.generation) throw new Error('登录账号已变化，请重新核实');
        if (
          !checkout ||
          !checkout.merchant_order_no ||
          !checkout.payment_params ||
          !Number.isSafeInteger(checkout.payable_cents)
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
  const payableText = quote?.payableText || selectedOffer?.priceText;
  const submitLabel = canRetryPayment
    ? '继续原支付单'
    : startAttempted
      ? '核实原操作'
      : !canChoose
        ? '请选择端口'
        : !selectedOffer
          ? '请选择套餐'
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
            <span className="section-title serial">
              {deviceNumber ? deviceNumber + ' 号设备' : '充电设备'}
            </span>
            <span className="muted">
              {stationName} {deviceId}
              {deviceNotice && ' · ' + deviceNotice}
            </span>
            <div className="section-line spaced">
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
            <div className="section-subtitle spaced">充电套餐</div>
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
                  <div className="muted spaced-small">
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
                {selectedOffer && quote && (
                  <>
                    <div className="section-subtitle spaced">优惠券</div>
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
                      <span className="muted">
                        优惠 {quote.discountText}，实付 {quote.payableText}
                      </span>
                    )}
                  </>
                )}
                {quoteError && <Notice tone="error">{quoteError}</Notice>}
                {stopWhenFull && <span className="muted">支持满充停止，按实际消费退款</span>}
              </>
            ) : (
              <span className="muted">{selected ? '此端口当前不可充电。' : '请先选择一个空闲端口。'}</span>
            )}
            <button
              type="button"
              data-variant="primary"
              onClick={pay}
              disabled={
                loading ||
                paying ||
                !canChoose ||
                !selectedOffer ||
                (startAttempted && !!paymentNo && !canRetryPayment)
              }
            >
              {paying ? '处理中…' : submitLabel}
            </button>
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
