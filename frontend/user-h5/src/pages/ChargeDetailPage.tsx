import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { Icon } from '../components/Icon';
import { PowerCurve } from '../components/PowerCurve';
import { feedbackCategoryLabel, feedbackStatusLabel, formatFeedbackTime } from '../utils/feedback';
import { formatOrder } from '../utils/order';
import { useAsyncOperation } from '../utils/useAsyncOperation';

const feedbackRatings = ['1 星', '2 星', '3 星', '4 星', '5 星'];
const feedbackCategories = ['评价', '投诉', '建议'];
const feedbackCategoryValues = ['rating', 'complaint', 'suggestion'];

export function ChargeDetailPage() {
  const navigate = useNavigate();
  const params = useParams<{ orderNo: string }>();
  const [searchParams] = useSearchParams();
  const orderId = params.orderNo || searchParams.get('order_id') || searchParams.get('order_no') || '';
  const { token, generation: sessionGen } = useSession();

  const [order, setOrder] = useState<any>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);
  const [curve, setCurve] = useState<any>(null);
  const [curveTableOpen, setCurveTableOpen] = useState(false);
  const [curveLoading, setCurveLoading] = useState(false);
  const [curveError, setCurveError] = useState('');
  const [feedbackRatingIndex, setFeedbackRatingIndex] = useState(4);
  const [feedbackCategoryIndex, setFeedbackCategoryIndex] = useState(0);
  const [feedbackContent, setFeedbackContent] = useState('');
  const [feedbackError, setFeedbackError] = useState('');
  const [feedbackNotice, setFeedbackNotice] = useState('');

  const feedbackOp = useAsyncOperation(sessionGen);
  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  useEffect(() => {
    setFeedbackContent('');
    setFeedbackError('');
    setFeedbackNotice('');
  }, [sessionGen]);

  const load = useCallback(async () => {
    if (!orderId) {
      setError('缺少订单标识');
      return;
    }
    if (!session.token) {
      setNeedsLogin(true);
      setOrder(null);
      return;
    }
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    setOrder(null);
    setCurve(null);
    setCurveTableOpen(false);
    setNeedsLogin(false);
    try {
      const data = await session.request('GET', `/user/charge/${encodeURIComponent(orderId)}`);
      if (mountedRef.current && generation === generationRef.current) {
        setOrder(formatOrder(data));
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '订单详情加载失败');
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [orderId]);

  useEffect(() => {
    load();
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      await load();
    } catch (e) {
      setError((e as Error).message || '登录失败');
    }
  }

  async function loadCurve() {
    if (curveLoading || !order || order.business_status !== 'completed') return;
    const generation = generationRef.current;
    setCurveLoading(true);
    setCurveError('');
    try {
      const result = await session.request('GET', `/user/charge/${encodeURIComponent(order.order_no)}/curve`, {
        granularity: 'auto',
      });
      if (!mountedRef.current || generation !== generationRef.current) return;
      const series = Array.isArray(result.series) ? result.series : [];
      let maxPower: number | null = null;
      let maxTemp: number | null = null;
      const mapped = series.map((point: any) => {
        const power = point.power_w_avg ?? point.power_w;
        const temp = point.temperature_c_avg ?? point.temperature_c;
        if (typeof power === 'number' && Number.isFinite(power)) {
          maxPower = maxPower == null ? power : Math.max(maxPower, power);
        }
        if (typeof temp === 'number' && Number.isFinite(temp)) {
          maxTemp = maxTemp == null ? temp : Math.max(maxTemp, temp);
        }
        return {
          ...point,
          bucketText:
            point.bucket_start || point.ts ? new Date(point.bucket_start || point.ts).toLocaleString() : '—',
          power_w_avg: power,
          temperature_c_avg: temp,
          voltage_v_avg: point.voltage_v_avg ?? point.voltage_v,
          current_a_avg: point.current_a_avg ?? point.current_a,
        };
      });
      setCurve({
        ...result,
        maxPower,
        maxTemp,
        series: mapped,
      });
    } catch (err) {
      if (mountedRef.current && generation === generationRef.current) {
        setCurveError((err as Error).message || '历史曲线读取失败，请重试');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setCurveLoading(false);
      }
    }
  }

  async function submitFeedback() {
    if (feedbackOp.busy || !order || order.business_status !== 'completed' || order.feedback_submitted) return;
    const content = feedbackContent.trim();
    if (content.length > 2000) {
      setFeedbackError('反馈内容最多 2000 字');
      return;
    }
    const operation = feedbackOp.begin();
    if (!operation) return;
    setFeedbackError('');
    setFeedbackNotice('');
    try {
      const result = await session.request('POST', `/user/charge/${encodeURIComponent(order.order_no)}/feedback`, {
        rating: feedbackRatingIndex + 1,
        category: feedbackCategoryValues[feedbackCategoryIndex],
        content: content || null,
      });
      if (!feedbackOp.isVisible(operation)) return;
      if (!result || result.submitted !== true) throw new Error('反馈结果未确认，请刷新订单详情');
      const localFeedback = {
        id: result.feedback_id != null ? String(result.feedback_id) : '',
        rating: feedbackRatingIndex + 1,
        category: feedbackCategoryValues[feedbackCategoryIndex],
        content: content || null,
        status: 'pending',
        reply_content: null,
        replied_at: null,
        created_at: new Date().toISOString(),
      };
      setOrder((prev: any) => (prev ? { ...prev, feedback_submitted: true, feedback: localFeedback } : prev));
      setFeedbackContent('');
      setFeedbackNotice('感谢反馈，运营方会按流程处理。');
    } catch (err) {
      if (feedbackOp.isVisible(operation)) {
        setFeedbackError((err as Error).message || '反馈提交失败，请重试');
      }
    } finally {
      feedbackOp.finish(operation);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="订单详情" />
      {needsLogin && (
        <LoginGate desc="登录后查看订单结算明细与功率曲线" actionLabel="登录查看订单" onLogin={handleLogin} />
      )}
      {loading && <div className="card">正在加载…</div>}
      {error && (
        <div className="card">
          <span>{error}</span>
          <button type="button" className="account-action" onClick={load} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {order && (
        <>
          <div className="card">
            <div className="order-card-head">
              <span className="order-no">{order.order_no}</span>
              <div className="order-tags">
                <span
                  className={`tag ${
                    order.business_status === 'failed'
                      ? 'tag-red'
                      : order.business_status === 'charging' || order.business_status === 'completed'
                        ? 'tag-green'
                        : 'tag-grey'
                  }`}
                >
                  {order.statusLabel}
                </span>
                {order.paymentLabel && <span className="tag tag-grey">{order.paymentLabel}</span>}
              </div>
            </div>
            <div className="heading" style={{ marginBottom: 4 }}>
              {order.station_name || order.device_id} · {order.port_no} 号端口
            </div>
            <div className="kv-grid">
              <div>开始：{order.startedText}</div>
              <div>结束：{order.endedText}</div>
              {order.display?.show_energy && (
                <div>
                  电量：{order.meter_kwh ?? '—'} {order.display?.hide_unit ? '' : 'kWh'}
                </div>
              )}
              {order.display?.show_method && order.offer && (
                <div>
                  套餐：{order.offer.mode === 'amount' ? '金额' : order.offer.mode === 'duration' ? '时长' : '电量'} ·{' '}
                  {order.offer.name}
                </div>
              )}
            </div>
            {order.failure_reason && <div className="detail-alert-error">异常原因：{order.failure_reason}</div>}
          </div>
          <div className="card">
            <div className="detail-money-head">
              <span className="text-secondary">实付结算金额</span>
              <div className="detail-money-value">{order.payableText}</div>
            </div>
            <div className="detail-divider">
              {order.display?.show_fee_split && (
                <>
                  <div className="kv-row"><span>电费</span><span>{order.electricText}</span></div>
                  <div className="kv-row"><span>服务费</span><span>{order.serviceText}</span></div>
                </>
              )}
              {order.hasInsurance && (
                <div className="kv-row"><span>充电保费</span><span>{order.insuranceFeeText}</span></div>
              )}
              {(order.discount_cents > 0 || order.hasInsurance) && (
                <div className="kv-row"><span>费用合计</span><span>{order.totalText}</span></div>
              )}
              {order.discount_cents > 0 && (
                <div className="kv-row">
                  <span>优惠券抵扣{order.coupon_name ? `（${order.coupon_name}）` : ''}</span>
                  <span>{order.discountText}</span>
                </div>
              )}
              {order.hasInsurance && (
                <div className="kv-row">
                  <span>充电安心保障</span>
                  <span>
                    {order.insuranceRefundLabel
                      ? order.insuranceRefundLabel
                      : order.insuranceEffective
                        ? `已生效 · 最高保障 ${order.insurancePayoutText}`
                        : '未生效（启动前失败已退）'}
                  </span>
                </div>
              )}
              <div className="kv-row"><span>预付金额</span><span>{order.paidText}</span></div>
              <div className="kv-row">
                <span>结算与退款</span>
                <span className={order.refunded_cents > 0 ? 'refund-highlight' : ''}>
                  {order.billing_status === 'manual_review'
                    ? '待人工核对'
                    : order.billing_status === 'done'
                      ? '已结算'
                      : '状态待确认'}
                  {order.refundLabel ? ` · ${order.refundLabel}` : ''}
                  {order.refunded_cents > 0 ? ` (${order.refundedText})` : ''}
                </span>
              </div>
              {order.payment_order_no && (
                <div className="kv-row">
                  <span>支付单号</span>
                  <span className="order-no">{order.payment_order_no}</span>
                </div>
              )}
            </div>
          </div>
          {order.billing_status === 'manual_review' && (
            <div className="card">待核对：缺少可靠计量，管理员核对后结算退款。</div>
          )}
          {(order.tariff_lines || []).map((item: string, index: number) => (
            <div className="card" key={String(item ?? index)}>
              {item}
            </div>
          ))}
          {order.rule_description && <div className="card">{order.rule_description}</div>}
          {(order.card_operations || []).map((item: any, index: number) => (
            <div className="card" key={String(item?.operation_id ?? index)}>
              {item?.kind === 'extend' ? '加时' : '刷卡启动'} {item?.minutes} 分钟 ·{' '}
              {item?.status === 'confirming'
                ? '确认中'
                : item?.status === 'confirmed'
                  ? '已确认'
                  : '明确失败，已补偿退款'}
            </div>
          ))}
          {order.business_status === 'completed' && (
            <div className="card">
              <div className="curve-card-head">
                <span className="heading" style={{ marginBottom: 0 }}>充电历史曲线</span>
                <button type="button" className="inline-link-btn" onClick={loadCurve} disabled={curveLoading}>
                  {curveLoading ? '加载中…' : curve ? '刷新曲线' : '展开查看'}
                </button>
              </div>
              {!curve && !curveLoading && !curveError && (
                <div className="text-secondary">点击「展开查看」可回顾本次充电全程功率变化</div>
              )}
              {curveError && <div className="error">{curveError}</div>}
              {curve && (
                <div>
                  {!curve.series?.length && <div className="text-secondary">没有可显示的聚合遥测。</div>}
                  {order.display?.show_power && curve.series?.length > 0 && (
                    <PowerCurve
                      series={curve.series}
                      hideUnit={order.display?.hide_unit}
                      samplingIntervalSeconds={curve.sampling_interval_seconds}
                    />
                  )}
                  {curve.series?.length > 0 && (
                    <>
                      <div className="curve-summary-grid">
                        <div className="curve-summary-item">
                          <div className="curve-summary-label">峰值功率</div>
                          <div className="curve-summary-val">
                            {curve.maxPower != null ? `${Math.round(curve.maxPower)}${order.display?.hide_unit ? '' : ' W'}` : '—'}
                          </div>
                        </div>
                        <div className="curve-summary-item">
                          <div className="curve-summary-label">最高温度</div>
                          <div className="curve-summary-val">
                            {curve.maxTemp != null ? `${curve.maxTemp} °C` : '—'}
                          </div>
                        </div>
                        <div className="curve-summary-item">
                          <div className="curve-summary-label">
                            {order.display?.show_energy && curve.summary?.total_kwh != null ? '总电量' : '采样点数'}
                          </div>
                          <div className="curve-summary-val">
                            {order.display?.show_energy && curve.summary?.total_kwh != null
                              ? `${curve.summary.total_kwh}${order.display?.hide_unit ? '' : ' kWh'}`
                              : `${curve.series.length} 点`}
                          </div>
                        </div>
                      </div>
                      {Number(curve.sampling_interval_seconds) > 0 && (
                        <div className="text-secondary" style={{ marginTop: 8 }}>
                          采样间隔 {curve.sampling_interval_seconds} 秒
                        </div>
                      )}
                      <button
                        type="button"
                        className="curve-toggle-btn"
                        onClick={() => setCurveTableOpen((prev) => !prev)}
                      >
                        {curveTableOpen ? '收起采样明细 ▴' : `展开采样明细（共 ${curve.series.length} 条） ▾`}
                      </button>
                      {curveTableOpen && (
                        <div className="curve-detail-scroll">
                          {curve.series.map((item: any, index: number) => (
                            <div className="curve-row" key={String(item?.bucket_start ?? item?.ts ?? index)}>
                              <span className="curve-row-time">{item?.bucketText}</span>
                              <span className="curve-row-metrics">
                                {order.display?.show_power
                                  ? `${item?.power_w_avg ?? '—'}${order.display?.hide_unit ? '' : ' W'} · `
                                  : ''}
                                {item?.temperature_c_avg ?? '—'} °C · {item?.voltage_v_avg ?? '—'} V
                              </span>
                            </div>
                          ))}
                        </div>
                      )}
                    </>
                  )}
                </div>
              )}
            </div>
          )}
          {order.business_status === 'completed' && !order.feedback_submitted && (
            <div className="card feedback-card">
              <div className="heading">订单评价与反馈</div>
              <div className="star-pills" role="group" aria-label="快捷评分">
                {feedbackRatings.map((_, idx) => (
                  <button
                    type="button"
                    key={idx}
                    className={`star-pill${feedbackRatingIndex >= idx ? ' active' : ''}`}
                    onClick={() => setFeedbackRatingIndex(idx)}
                  >
                    {idx + 1}★
                  </button>
                ))}
              </div>
              <div className="filter-tabs" role="radiogroup" aria-label="反馈类型" style={{ margin: '0 0 10px' }}>
                {feedbackCategories.map((label, idx) => (
                  <button
                    type="button"
                    role="radio"
                    aria-checked={feedbackCategoryIndex === idx}
                    key={label}
                    className={`filter-tab${feedbackCategoryIndex === idx ? ' current' : ''}`}
                    onClick={() => setFeedbackCategoryIndex(idx)}
                  >
                    {label}
                  </button>
                ))}
              </div>
              <label className="sr-only">
                <span>评分</span>
                <select
                  aria-label="评分"
                  value={feedbackRatingIndex}
                  onChange={(e) => setFeedbackRatingIndex(Number(e.target.value))}
                >
                  {feedbackRatings.map((label, idx) => (
                    <option key={label} value={idx}>
                      {label}
                    </option>
                  ))}
                </select>
              </label>
              <label className="sr-only">
                <span>类型</span>
                <select
                  aria-label="类型"
                  value={feedbackCategoryIndex}
                  onChange={(e) => setFeedbackCategoryIndex(Number(e.target.value))}
                >
                  {feedbackCategories.map((label, idx) => (
                    <option key={label} value={idx}>
                      {label}
                    </option>
                  ))}
                </select>
              </label>
              <textarea
                className="account-description"
                placeholder="说说充电体验或需要跟进的问题（选填）"
                maxLength={2000}
                value={feedbackContent}
                onChange={(e) => setFeedbackContent(e.target.value)}
              />
              {feedbackError && <div className="error">{feedbackError}</div>}
              {feedbackNotice && <div className="success">{feedbackNotice}</div>}
              <button
                type="button"
                className="account-action"
                data-variant="primary"
                onClick={submitFeedback}
                disabled={feedbackOp.busy}
              >
                {feedbackOp.busy ? '提交中…' : '提交反馈'}
              </button>
            </div>
          )}
          {order.feedback_submitted && (
            <div className="card feedback-summary-card">
              {order.feedback ? (
                <>
                  <div className="feedback-summary-head">
                    <div className="heading">我的评价与反馈</div>
                    <span className={`tag${order.feedback.status === 'processed' ? ' tag-blue' : ''}`}>
                      {feedbackStatusLabel(order.feedback.status)}
                    </span>
                  </div>
                  <div className="feedback-meta text-secondary">
                    {order.feedback.rating ? `${order.feedback.rating} 星 · ` : ''}
                    {feedbackCategoryLabel(order.feedback.category)}
                    {order.feedback.created_at ? ` · ${formatFeedbackTime(order.feedback.created_at)}` : ''}
                  </div>
                  {order.feedback.content ? (
                    <div className="feedback-user-content">{order.feedback.content}</div>
                  ) : (
                    <div className="text-secondary">未填写文字说明</div>
                  )}
                  <div className="feedback-reply-box">
                    {order.feedback.reply_content ? (
                      <>
                        <div className="feedback-reply-head">
                          <span>官方回复</span>
                          {order.feedback.replied_at && (
                            <span className="text-secondary">{formatFeedbackTime(order.feedback.replied_at)}</span>
                          )}
                        </div>
                        <div className="feedback-reply-content">{order.feedback.reply_content}</div>
                      </>
                    ) : (
                      <div className="text-secondary">
                        {order.feedback.status === 'closed'
                          ? '该反馈已关闭处理。'
                          : '已收到本订单反馈，运营方回复后会展示在这里。'}
                      </div>
                    )}
                  </div>
                </>
              ) : (
                <div className="success">已收到本订单反馈，谢谢。</div>
              )}
            </div>
          )}
          {(order.business_status === 'completed' || order.device_id) && (
            <div className="card order-actions-card">
              <div className="heading">订单服务</div>
              <div className="order-action-grid">
                {order.business_status === 'completed' && (
                  <>
                    <button
                      type="button"
                      className="order-action-tile"
                      onClick={() => navigate('/invoice/apply?order_no=' + encodeURIComponent(order.order_no))}
                    >
                      <Icon name="file-generic" size={20} />
                      <span>申请发票</span>
                    </button>
                    <button type="button" className="order-action-tile" onClick={() => navigate('/bills')}>
                      <Icon name="list" size={20} />
                      <span>账单列表</span>
                    </button>
                  </>
                )}
                {order.device_id && (
                  <button
                    type="button"
                    className="order-action-tile"
                    onClick={() => navigate('/fault?device_id=' + encodeURIComponent(order.device_id))}
                  >
                    <Icon name="settings" size={20} />
                    <span>设备报修</span>
                  </button>
                )}
              </div>
            </div>
          )}
        </>
      )}
    </div>
  );
}
