import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, Notice, PageHeader } from '../components/Header';
import { Icon } from '../components/Icon';
import { PowerCurve } from '../components/PowerCurve';
import { formatOrder } from '../utils/order';
import { findPaymentOrder } from '../utils/payment-order';
import { formatPayoutYuan } from '../utils/scheme';

const display = (value: unknown) => (value == null ? '暂无数据' : String(value));

function chargingFee(snapshot: any) {
  if (snapshot.total_cents != null) {
    return { feeText: '¥' + (snapshot.total_cents / 100).toFixed(2), feeLabel: '当前费用', feeNotice: '' };
  }
  const live = snapshot.business_status === 'charging' ? snapshot.live : null;
  const unavailable =
    snapshot.business_status === 'charging' ? snapshot.live_unavailable || live?.fee_unavailable || '' : '';
  if (!unavailable && Number.isFinite(live?.fee?.total_cents)) {
    return {
      feeText: '≈¥' + (live.fee.total_cents / 100).toFixed(2) + (live.stale ? '（旧）' : ''),
      feeLabel: '预估费用',
      feeNotice: live.stale
        ? '计量数据超过 30 秒未更新，显示上次预估；最终以结算账单为准。'
        : '预估费用仅供参考，最终以结算账单为准。',
    };
  }
  return { feeText: '待结算', feeLabel: '当前费用', feeNotice: unavailable };
}

export function ChargingPage() {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const { token, generation: sessionGen } = useSession();

  const initialOrderId = searchParams.get('order_id') || searchParams.get('order_no') || '';
  const paymentNo = searchParams.get('payment_no') || '';
  const deviceId = searchParams.get('device_id') || '';
  const portNo = Number(searchParams.get('port_no'));

  const [snapshot, setSnapshot] = useState<any>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [stopNotice, setStopNotice] = useState('');
  const [curve, setCurve] = useState<any>(null);
  const [curveLoading, setCurveLoading] = useState(false);
  const [curveError, setCurveError] = useState('');
  const [waitingOrder, setWaitingOrder] = useState(false);

  const orderIdRef = useRef(initialOrderId);
  const generationRef = useRef(0);
  const viewVersionRef = useRef(0);
  const curveGenRef = useRef(0);
  const curveLoadingRef = useRef(false);
  const stoppingRef = useRef(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    orderIdRef.current = initialOrderId;
  }, [initialOrderId]);

  const loadCurve = useCallback(async (businessStatus?: string) => {
    if (curveLoadingRef.current) return;
    if (businessStatus !== 'charging') return;
    const generation = ++curveGenRef.current;
    const view = viewVersionRef.current;
    const sess = session.generation;
    curveLoadingRef.current = true;
    setCurveLoading(true);
    setCurveError('');
    try {
      const result = await session.request('GET', '/user/charge/ongoing/curve', {
        order_id: orderIdRef.current,
        window: 'last_30min',
      });
      if (
        !mountedRef.current ||
        generation !== curveGenRef.current ||
        view !== viewVersionRef.current ||
        sess !== session.generation
      ) {
        return;
      }
      const series = Array.isArray(result.series) ? result.series : [];
      setCurve({
        ...result,
        series: series.map((point: any) => ({
          ...point,
          tsText: point.ts ? new Date(point.ts).toLocaleTimeString() : '—',
          powerText: display(point.power_w),
          currentText: display(point.current_a),
          voltageText: display(point.voltage_v),
          temperatureText: display(point.temperature_c),
        })),
      });
    } catch (err) {
      if (
        mountedRef.current &&
        generation === curveGenRef.current &&
        view === viewVersionRef.current &&
        sess === session.generation
      ) {
        setCurveError((err as Error).message || '曲线读取失败，请重试');
      }
    } finally {
      curveLoadingRef.current = false;
      if (
        mountedRef.current &&
        generation === curveGenRef.current &&
        view === viewVersionRef.current &&
        sess === session.generation
      ) {
        setCurveLoading(false);
      }
    }
  }, []);

  const load = useCallback(async () => {
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    if (!mountedRef.current) return;
    const generation = ++generationRef.current;
    const sess = session.generation;
    if (!orderIdRef.current && !paymentNo) {
      setError('缺少订单标识');
      setSnapshot(null);
      return;
    }
    if (!session.token) {
      setNeedsLogin(true);
      setSnapshot(null);
      setLoading(false);
      return;
    }
    setLoading(true);
    setError('');
    setNeedsLogin(false);
    try {
      if (!orderIdRef.current && paymentNo) {
        const current = () =>
          mountedRef.current && generation === generationRef.current && sess === session.generation;
        const no = await findPaymentOrder(session, paymentNo, deviceId, portNo, current);
        if (!current()) return;
        if (!no) {
          setWaitingOrder(true);
          setSnapshot(null);
          timerRef.current = setTimeout(() => load(), 5000);
          return;
        }
        orderIdRef.current = no;
        setWaitingOrder(false);
      }
      const s = await session.request('GET', '/user/charge/ongoing/snapshot', {
        order_id: orderIdRef.current,
      });
      if (!mountedRef.current || generation !== generationRef.current || sess !== session.generation) return;
      const elapsed = s.elapsed_seconds ?? s.charged_seconds;
      setSnapshot({
        ...s,
        display: s.display || {},
        statusLabel: formatOrder(s).statusLabel,
        powerText: display(s.current_power_w ?? s.power_w),
        voltageText: display(s.voltage_v),
        temperatureText: display(s.temperature_c),
        energyText: display(s.charged_kwh),
        durationText:
          elapsed == null ? '暂无数据' : `${Math.floor(elapsed / 60)} 分 ${elapsed % 60} 秒`,
        insurance_fee_cents: Number(s.insurance_fee_cents) || 0,
        insurance_payout_cents: Number(s.insurance_payout_cents) || 0,
        insuranceFeeText:
          Number(s.insurance_fee_cents) > 0 ? '¥' + ((Number(s.insurance_fee_cents) || 0) / 100).toFixed(2) : '',
        insurancePayoutText: formatPayoutYuan(s.insurance_payout_cents),
        ...chargingFee(s),
      });
      if (s.business_status === 'charging' && s.display?.show_power) {
        await loadCurve(s.business_status);
      }
      if (!mountedRef.current || generation !== generationRef.current || sess !== session.generation) return;
      if (!s.poll_continue) setStopNotice('');
      if (s.business_status !== 'charging') {
        curveGenRef.current++;
        setCurve(null);
        setCurveError('');
        setCurveLoading(false);
      }
      if (s.poll_continue) {
        const delay = Math.min(30000, Math.max(3000, Number(s.next_poll_after_ms) || 5000));
        timerRef.current = setTimeout(() => load(), delay);
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current && sess === session.generation) {
        setError((e as Error).message || '充电状态读取失败');
        setSnapshot(null);
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [deviceId, loadCurve, paymentNo, portNo]);

  useEffect(() => {
    mountedRef.current = true;
    load();
    return () => {
      mountedRef.current = false;
      generationRef.current++;
      viewVersionRef.current++;
      curveGenRef.current++;
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  async function stopCharge() {
    if (stoppingRef.current || snapshot?.business_status !== 'charging') return;
    stoppingRef.current = true;
    const viewVersion = viewVersionRef.current;
    const sess = session.generation;
    const orderNo = snapshot.order_no;
    setStopping(true);
    setStopNotice('');
    try {
      const confirmed = window.confirm('确认停止充电？将向设备提交停止请求，请等待设备确认。');
      if (!confirmed || !mountedRef.current || viewVersion !== viewVersionRef.current || sess !== session.generation) {
        return;
      }
      await session.request('POST', '/user/charge/stop', { order_no: orderNo });
      if (mountedRef.current && viewVersion === viewVersionRef.current && sess === session.generation) {
        setStopNotice('停止请求已提交，等待设备确认。');
        await load();
      }
    } catch (e) {
      if (mountedRef.current && viewVersion === viewVersionRef.current && sess === session.generation) {
        setStopNotice((e as Error).message || '停止请求失败，请重试');
      }
    } finally {
      stoppingRef.current = false;
      if (mountedRef.current) setStopping(false);
    }
  }

  const s = snapshot;
  return (
    <div className="container account-page">
      <PageHeader title="充电状态" />
      {needsLogin && (
        <LoginGate desc="登录后查看实时充电遥测与费用预估" actionLabel="登录查看充电状态" onLogin={handleLogin} />
      )}
      {loading && !s && <Notice>正在读取订单状态…</Notice>}
      {waitingOrder && !needsLogin && (
        <Notice>
          支付与订单结果确认中，请勿重复付款。
          <button type="button" onClick={() => navigate('/charge/history')}>
            查看订单记录
          </button>
        </Notice>
      )}
      {error && (
        <Notice tone="error" retry={load} busy={loading}>
          {error}
        </Notice>
      )}
      {s && (
        <>
          <div className="charging-hero">
            <span className={`tag ${s.business_status === 'charging' ? 'tag-green' : 'tag-orange'}`}>
              {s.statusLabel}
            </span>
            <div className="charging-ring">
              <Icon name="lightning-bolt" size={48} />
            </div>
            <div className="money-large" style={{ fontSize: '30px' }}>
              {s.durationText}
            </div>
            <div className="text-secondary">已充电时长</div>
            <div className="text-secondary">
              设备 {s.device_id || '—'} · {s.port_no ?? '—'} 号插座
            </div>
          </div>
          {s.business_status === 'pending_start' && (
            <Notice>支付已确认，设备启动确认中；系统核实同一个启动操作，请勿重复下单。</Notice>
          )}
          {!s.poll_continue && <Notice>订单已结束，状态刷新已停止。</Notice>}
          <div className="card metric-grid">
            {s.display?.show_power && (
              <div>
                <span className="text-secondary">实时功率</span>
                <span className="metric-value">
                  {s.powerText}
                  {s.powerText !== '暂无数据' && !s.display.hide_unit ? ' W' : ''}
                </span>
              </div>
            )}
            {s.display?.show_energy && (
              <div>
                <span className="text-secondary">累计电量</span>
                <span className="metric-value">
                  {s.energyText}
                  {s.energyText !== '暂无数据' && !s.display.hide_unit ? ' kWh' : ''}
                </span>
              </div>
            )}
            <div>
              <span className="text-secondary">{s.feeLabel}</span>
              <span className="metric-value">{s.feeText}</span>
            </div>
          </div>
          {s.feeNotice && <Notice>{s.feeNotice}</Notice>}
          {s.insurance_fee_cents > 0 && (
            <Notice>
              充电安心保障{s.business_status === 'pending_start' ? '待启动生效' : '已生效'} · 保费 {s.insuranceFeeText} · 最高保障 {s.insurancePayoutText}（启动失败自动退还，理赔请线下联系客服）
            </Notice>
          )}
          {s.business_status === 'charging' && (
            <div className="card">
              {!s.telemetry_available && <div className="text-secondary" style={{ marginBottom: 8 }}>暂未收到实时遥测数据。</div>}
              <div className="telemetry-pills">
                <div className="telemetry-pill">
                  <span>电压</span>
                  <span>
                    {s.voltageText}
                    {s.voltageText !== '暂无数据' ? ' V' : ''}
                  </span>
                </div>
                <div className="telemetry-pill">
                  <span>温度</span>
                  <span>
                    {s.temperatureText}
                    {s.temperatureText !== '暂无数据' ? ' °C' : ''}
                  </span>
                </div>
              </div>
              <div className="row">
                <span className="heading">近 30 分钟遥测</span>
                <button
                  type="button"
                  data-size="mini"
                  disabled={curveLoading}
                  onClick={() => loadCurve(s.business_status)}
                >
                  {curveLoading ? '刷新中…' : '刷新'}
                </button>
              </div>
              {curveError && (
                <Notice tone="error" retry={() => loadCurve(s.business_status)} busy={curveLoading}>
                  {curveError}
                </Notice>
              )}
              {curve && (
                <>
                  {s.display?.show_power && (
                    <PowerCurve series={curve.series || []} hideUnit={s.display.hide_unit} />
                  )}
                  {!curve.series?.length && <div className="text-secondary">该时间段没有设备遥测。</div>}
                  <div className="text-secondary">采样间隔 {curve.sample_interval_seconds ?? '—'} 秒</div>
                  {!s.display?.show_power &&
                    (curve.series || []).map((point: any, i: number) => (
                      <div className="curve-row" key={point.ts ?? i}>
                        {point.tsText} · {point.currentText} A · {point.voltageText} V · {point.temperatureText} °C
                      </div>
                    ))}
                </>
              )}
            </div>
          )}
          {s.billing_status === 'manual_review' && (
            <Notice>计量不足，待管理员核对。暂不猜算收费。</Notice>
          )}
          {(s.card_operations || []).map((item: any) => (
            <div className="card" key={item.operation_id}>
              {item.kind === 'extend' ? '加时' : '刷卡启动'} {item.minutes} 分钟 ·{' '}
              {item.status === 'confirming'
                ? '确认中'
                : item.status === 'confirmed'
                  ? '已确认'
                  : '失败，已补偿退款'}
            </div>
          ))}
          {(s.tariff_lines || []).map((line: string, i: number) => (
            <div className="card" key={i}>
              {line}
            </div>
          ))}
          {s.rule_description && <div className="card">{s.rule_description}</div>}
          <button
            type="button"
            onClick={() => {
              if (orderIdRef.current) {
                navigate('/charge/detail?order_id=' + encodeURIComponent(orderIdRef.current));
              }
            }}
          >
            查看订单详情
          </button>
          {s.business_status === 'charging' && (
            <button
              type="button"
              className="danger-button"
              disabled={stopping || loading}
              onClick={stopCharge}
            >
              {stopping ? '正在提交…' : '停止充电'}
            </button>
          )}
          {stopNotice && <Notice>{stopNotice}</Notice>}
          {!s.poll_continue && s.business_status === 'completed' && (
            <button
              type="button"
              onClick={() => {
                if (s.order_no) navigate('/invoice/apply?order_no=' + encodeURIComponent(s.order_no));
              }}
            >
              申请发票
            </button>
          )}
        </>
      )}
    </div>
  );
}
