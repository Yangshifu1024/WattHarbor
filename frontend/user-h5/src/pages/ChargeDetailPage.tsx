import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { PageHeader } from '../components/Header';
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
      setCurve({
        ...result,
        series: series.map((point: any) => ({
          ...point,
          bucketText:
            point.bucket_start || point.ts ? new Date(point.bucket_start || point.ts).toLocaleString() : '—',
          power_w_avg: point.power_w_avg ?? point.power_w,
          temperature_c_avg: point.temperature_c_avg ?? point.temperature_c,
          voltage_v_avg: point.voltage_v_avg ?? point.voltage_v,
          current_a_avg: point.current_a_avg ?? point.current_a,
        })),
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
        <button type="button" className="account-action" onClick={handleLogin}>
          登录查看订单
        </button>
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
            <div className="text-secondary">{order.order_no}</div>
            <div className="tag tag-blue">{order.statusLabel}</div>
            {order.paymentLabel && <div className="tag">{order.paymentLabel}</div>}
            <div>
              {order.station_name || order.device_id} · 端口 {order.port_no}
            </div>
            <div>开始：{order.startedText}</div>
            <div>结束：{order.endedText}</div>
            {order.display?.show_energy && (
              <div>
                电量：{order.meter_kwh ?? '暂无数据'} {order.display?.hide_unit ? '' : 'kWh'}
              </div>
            )}
          </div>
          <div className="card">
            {order.display?.show_fee_split && <div>电费：{order.electricText}</div>}
            {order.display?.show_fee_split && <div>服务费：{order.serviceText}</div>}
            <div className="text-secondary">结算费用</div>
            <div className="money-large">{order.totalText}</div>
            <div className="tag">
              {order.billing_status === 'manual_review'
                ? '待人工核对'
                : order.billing_status === 'done'
                  ? '已结算'
                  : '结算状态待确认'}
            </div>
            <div>预付金额：{order.paidText}</div>
          </div>
          <div className="card">
            <div className="heading">退款状态：{order.refundLabel}</div>
            <div>已退款金额：{order.refundedText}</div>
            <div>支付单号：{order.payment_order_no || '—'}</div>
          </div>
          {order.billing_status === 'manual_review' && (
            <div className="card">待核对：缺少可靠计量，管理员核对后结算退款。</div>
          )}
          {order.display?.show_method && order.offer && (
            <div className="card">
              {order.offer.mode === 'amount' ? '金额' : order.offer.mode === 'duration' ? '时长' : '电量'} ·{' '}
              {order.offer.name}
            </div>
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
          {order.failure_reason && <div className="card">异常原因：{order.failure_reason}</div>}
          {order.business_status === 'completed' && (
            <div className="card">
              <button type="button" className="account-action" onClick={loadCurve} disabled={curveLoading}>
                {curveLoading ? '加载中…' : curve ? '刷新历史曲线' : '查看历史曲线'}
              </button>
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
                  {curve.sampling_interval_seconds && (
                    <div className="text-secondary">采样间隔 {curve.sampling_interval_seconds} 秒</div>
                  )}
                  {(curve.series || []).map((item: any, index: number) => (
                    <div className="curve-row" key={String(item?.bucket_start ?? item?.ts ?? index)}>
                      <div>{item?.bucketText}</div>
                      <div>
                        {order.display?.show_power && (
                          <span>
                            功率 {item?.power_w_avg ?? '暂无数据'} {order.display?.hide_unit ? '' : 'W'} ·{' '}
                          </span>
                        )}
                        温度 {item?.temperature_c_avg ?? '暂无数据'} °C
                      </div>
                      <div>
                        电压 {item?.voltage_v_avg ?? '暂无数据'} V · 电流 {item?.current_a_avg ?? '暂无数据'} A
                      </div>
                    </div>
                  ))}
                  {order.display?.show_energy && curve.summary?.total_kwh != null && (
                    <div>
                      总电量：{curve.summary.total_kwh}
                      {order.display?.hide_unit ? '' : ' kWh'}
                    </div>
                  )}
                </div>
              )}
            </div>
          )}
          {order.business_status === 'completed' && !order.feedback_submitted && (
            <div className="card feedback-card">
              <div className="heading">订单评价与反馈</div>
              <div className="feedback-fields">
                <label className="field">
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
                <label className="field">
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
              </div>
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
