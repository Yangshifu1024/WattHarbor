import { Alert, Button, Descriptions, Skeleton, Space, Spin, Tag, Timeline, Typography } from 'antd';
import axios from 'axios';
import { useEffect, useRef, useState } from 'react';
import { adminSession, type ApiEnvelope, http } from '../../api/client';
import { createInsurancePremiumRefund } from '../../api/insurance';
import { ADMIN_SESSION_EVENT } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import ManualRefund from '../../pages/ManualRefund';
import OrderPackageDetails, { type SelectedPackage } from '../../pages/orders/OrderPackageDetails';
import OrderPowerCurve from '../../pages/orders/OrderPowerCurve';
import {
  cachedPermissions,
  errorMessage,
  money,
  orderDuration,
  orderFee,
  orderMeter,
  startSourceTag,
  statusTag,
  time,
  type Order,
} from '../../pages/orders/OrderDetailsDrawer';
import {
  actualOrderPayableCents,
  discountAmount,
  insuranceRefundBlockText,
  insuranceRefundStatusLabel,
  isEffectiveInsuranceOrder,
  refundRecordStatusLabel,
  refundedAmount,
} from '../../pages/orders/presentation';
import { isChargeUserID } from '../../utils/chargeUserID';
import { MobileCard } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStationWorkspaceView } from './MobileStations';

interface OrderTimeline {
  order_id: number;
  timeline: { event_id: string; at: string; event: string; actor: string; detail: string }[];
}

interface OrderDetail extends Order {
  selected_package: SelectedPackage | null;
  refund_applicant_id: string | null;
  billing: { calculation_no: string | null } | null;
  payment_order_id: number | null;
  payment_order_no: string | null;
  paid_cents: number | null;
  failure_reason: string | null;
}

const refunds: Record<string, string> = {
  none: '无退款',
  processing: '退款中',
  refunded: '已全额退款',
  partial_refunded: '部分退款',
};

interface OrderRefundRecord {
  refund_no: string;
  refund_cents: number;
  insurance_fee_cents?: number;
  status: string;
  reason: string;
  created_at: string;
}

/** 移动端订单退款记录卡片流，替代桌面端宽表格避免窄屏截断。 */
function MobileOrderRefunds({ orderID }: { orderID: number }) {
  const [items, setItems] = useState<OrderRefundRecord[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string>();
  const [reload, setReload] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    http
      .get<ApiEnvelope<{ items: OrderRefundRecord[] }>>(`/api/v1/admin/orders/${orderID}/refunds`, {
        signal: controller.signal,
      })
      .then(({ data }) => {
        if (!controller.signal.aborted) {
          setItems(data.data?.items ?? []);
          setError(undefined);
        }
      })
      .catch(() => {
        if (!controller.signal.aborted) setError('退款记录暂时无法读取');
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [orderID, reload]);

  if (error) {
    return (
      <LoadError
        title={error}
        onRetry={() => {
          setLoading(true);
          setReload((value) => value + 1);
        }}
      />
    );
  }
  if (loading) {
    return (
      <div className="wh-mob-card">
        <Skeleton active paragraph={{ rows: 2 }} />
      </div>
    );
  }
  if (items.length === 0) {
    return (
      <div className="wh-mob-card">
        <Typography.Text type="secondary">暂无退款记录</Typography.Text>
      </div>
    );
  }

  return (
    <div className="wh-mob-card-stack">
      {items.map((item) => (
        <MobileCard
          key={item.refund_no}
          title={<MobileCopyText text={item.refund_no} label="退款单号" />}
          status={
            <Tag color={item.status === 'success' ? 'green' : item.status === 'failed' || item.status === 'rejected' ? 'red' : 'gold'}>
              {refundRecordStatusLabel(item.status)}
            </Tag>
          }
          fields={[
            { label: '退款金额', value: `¥${(item.refund_cents / 100).toFixed(2)}`, tabular: true },
            {
              label: '含退保费',
              value: item.insurance_fee_cents && item.insurance_fee_cents > 0 ? `¥${(item.insurance_fee_cents / 100).toFixed(2)}` : '—',
              tabular: true,
            },
            { label: '退款原因', value: item.reason || '—', fullWidth: true },
          ]}
          footerLeft={`申请时间：${time(item.created_at)}`}
        />
      ))}
    </div>
  );
}

/**
 * 移动端全屏栈式订单详情组件：
 * 支持充电中 5s 自动刷新、功率曲线、费用拆解、套餐明细、退款记录、时间线、人工退款与独立退保，
 * 并在同一全屏栈内支持关联站点或用户档案下钻。
 */
export function MobileOrderDetail({
  orderID,
  depth = 0,
  backLabel = '返回订单',
  onClose,
  onChanged,
  onUserSelect,
}: {
  orderID: number;
  depth?: number;
  backLabel?: string;
  onClose: () => void;
  onChanged?: () => void;
  onUserSelect?: (userID: string) => void;
}) {
  const [detail, setDetail] = useState<OrderDetail | null>(null);
  const [timeline, setTimeline] = useState<OrderTimeline | null>(null);
  const [detailError, setDetailError] = useState<string | null>(null);
  const [detailLoading, setDetailLoading] = useState(true);
  const [detailReload, setDetailReload] = useState(0);
  const [detailTab, setDetailTab] = useState<'basic' | 'power' | 'payment' | 'package' | 'refunds' | 'timeline'>('basic');
  const [permissions, setPermissions] = useState(cachedPermissions);
  const [orderStation, setOrderStation] = useState<{ id: number; name?: string | null } | null>(null);
  const [expired, setExpired] = useState(false);

  const [insRefundOpen, setInsRefundOpen] = useState(false);
  const [insRefundReason, setInsRefundReason] = useState('');
  const [insRefundBusy, setInsRefundBusy] = useState(false);
  const [insRefundError, setInsRefundError] = useState('');
  const [insRefundNotice, setInsRefundNotice] = useState('');

  const insRefundReqIdRef = useRef<string | null>(null);
  const session = useRef(adminSession.epoch());
  const mounted = useRef(true);
  const request = useRef<AbortController | undefined>(undefined);
  const closeRef = useRef(onClose);
  const changedRef = useRef(onChanged);

  useEffect(() => {
    closeRef.current = onClose;
    changedRef.current = onChanged;
  }, [onClose, onChanged]);

  const canReadChargeUsers = permissions.includes('user.read');
  const canReadStations = permissions.includes('station.read');
  const canRefundPremium = permissions.includes('insurance.premium.refund');
  const canReadRefunds = permissions.includes('order.read') && permissions.includes('finance.refund.read');

  useEffect(() => {
    mounted.current = true;
    const updateSession = () => {
      setPermissions(cachedPermissions());
      if (session.current === adminSession.epoch()) return;
      request.current?.abort();
      setExpired(true);
      setDetail(null);
      setTimeline(null);
      setOrderStation(null);
      setInsRefundOpen(false);
      insRefundReqIdRef.current = null;
      closeRef.current();
    };
    window.addEventListener(ADMIN_SESSION_EVENT, updateSession);
    window.addEventListener('storage', updateSession);
    return () => {
      mounted.current = false;
      request.current?.abort();
      window.removeEventListener(ADMIN_SESSION_EVENT, updateSession);
      window.removeEventListener('storage', updateSession);
    };
  }, []);

  useEffect(() => {
    if (expired || session.current !== adminSession.epoch()) return;
    if (!Number.isSafeInteger(orderID) || orderID <= 0) return;
    const controller = new AbortController();
    request.current = controller;
    const requestConfig = { signal: controller.signal, sessionEpoch: session.current } as never;
    const isValid = () => mounted.current && !expired && session.current === adminSession.epoch() && !controller.signal.aborted;

    Promise.all([
      http.get<ApiEnvelope<OrderDetail>>(`/api/v1/admin/orders/${orderID}`, requestConfig),
      http.get<ApiEnvelope<OrderTimeline>>(`/api/v1/admin/orders/${orderID}/timeline`, requestConfig),
    ])
      .then(([response, events]) => {
        if (!isValid()) return;
        const next = response.data.data;
        const nextTimeline = events.data.data;
        if (
          !next
          || next.order_id !== orderID
          || !nextTimeline
          || nextTimeline.order_id !== orderID
          || !Array.isArray(nextTimeline.timeline)
        ) {
          throw new Error('订单详情响应不完整，请重新读取');
        }
        setDetail(next);
        setTimeline(nextTimeline);
        setDetailError(null);
      })
      .catch((cause) => {
        if (isValid()) setDetailError(errorMessage(cause));
      })
      .finally(() => {
        if (isValid()) setDetailLoading(false);
      });

    return () => controller.abort();
  }, [orderID, detailReload, expired]);

  useEffect(() => {
    if (expired || detail?.business_status !== 'charging') return;
    const timer = window.setInterval(() => {
      if (mounted.current && session.current === adminSession.epoch()) {
        setDetailReload((value) => value + 1);
      }
    }, 5000);
    return () => window.clearInterval(timer);
  }, [detail?.business_status, expired]);

  const changed = () => {
    if (!mounted.current || session.current !== adminSession.epoch()) return;
    setDetailReload((value) => value + 1);
    changedRef.current?.();
  };

  const submitInsuranceRefund = async () => {
    if (!detail || insRefundBusy || session.current !== adminSession.epoch()) return;
    const reason = insRefundReason.trim();
    if (!reason || reason.length > 255) {
      setInsRefundError('请填写 1～255 字的退保原因');
      return;
    }
    const reqID = insRefundReqIdRef.current || (insRefundReqIdRef.current = crypto.randomUUID());
    const requestEpoch = session.current;
    setInsRefundBusy(true);
    setInsRefundError('');
    try {
      const reply = await createInsurancePremiumRefund(detail.order_id, { request_id: reqID, reason });
      if (!mounted.current || requestEpoch !== adminSession.epoch()) return;
      insRefundReqIdRef.current = null;
      setInsRefundOpen(false);
      setInsRefundReason('');
      setInsRefundNotice(
        reply.pay_method === 'balance'
          ? `保费退还成功：已原路退回用户钱包余额（退款单号 ${reply.refund_no}）`
          : `保费退还申请已提交，请财务人员在退款管理中人工审核后打款（退款单号 ${reply.refund_no}）`,
      );
      changed();
    } catch (error: unknown) {
      if (!mounted.current) return;
      const status = axios.isAxiosError(error) ? error.response?.status : undefined;
      if (status && [400, 403, 404, 409, 422].includes(status)) {
        insRefundReqIdRef.current = null;
      }
      setInsRefundError(errorMessage(error));
    } finally {
      if (mounted.current) setInsRefundBusy(false);
    }
  };

  if (expired || session.current !== adminSession.epoch()) return null;

  const invalidOrderID = !Number.isSafeInteger(orderID) || orderID <= 0;

  return (
    <>
      <MobileDetailView
        open
        depth={depth}
        onBack={onClose}
        backLabel={backLabel}
        title={detail ? `订单 ${detail.order_no}` : '订单详情'}
      >
        {invalidOrderID ? (
          <LoadError title="详情加载失败" detail="订单编号无效，请重新打开详情" />
        ) : detailLoading && !detail ? (
          <div className="wh-mob-card" style={{ textAlign: 'center', padding: 32 }}>
            <Spin />
          </div>
        ) : null}

        {detailError && (
          <LoadError
            title="详情加载失败"
            detail={detailError}
            onRetry={() => {
              setDetailLoading(true);
              setDetailReload((v) => v + 1);
            }}
          />
        )}

        {detail && (
          <Space direction="vertical" size="small" style={{ width: '100%' }}>
            <div className="wh-mob-card">
              <div className="wh-mob-card-top">
                <MobileCopyText text={detail.order_no} label="订单号" />
                <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap' }}>
                  {statusTag(detail, 'business')}
                  {statusTag(detail, 'payment')}
                </div>
              </div>
              {detail.failure_reason && (
                <Alert type="warning" message="异常原因" description={detail.failure_reason} showIcon />
              )}
            </div>

            <div className="wh-mob-tab-grid" role="tablist" aria-label="订单详情分组">
              {(
                [
                  { label: '基本信息', value: 'basic' },
                  { label: '费用与支付', value: 'payment' },
                  { label: '功率曲线', value: 'power' },
                  { label: '所选套餐', value: 'package' },
                  ...(canReadRefunds ? [{ label: '退款记录', value: 'refunds' as const }] : []),
                  { label: '时间线', value: 'timeline' },
                ] as const
              ).map((item) => {
                const active = detailTab === item.value;
                return (
                  <button
                    key={item.value}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    className={`wh-mob-pill${active ? ' is-active' : ''}`}
                    onClick={() => setDetailTab(item.value)}
                  >
                    {item.label}
                  </button>
                );
              })}
            </div>

            {detailTab === 'basic' && (
              <div className="wh-mob-card">
                <Descriptions
                  bordered
                  size="small"
                  column={1}
                  items={[
                    { key: 'business', label: '业务状态', children: statusTag(detail, 'business') },
                    { key: 'payment', label: '支付状态', children: statusTag(detail, 'payment') },
                    { key: 'start', label: '启动来源', children: startSourceTag(detail.start_source) },
                    {
                      key: 'user',
                      label: '用户 ID',
                      children:
                        onUserSelect && canReadChargeUsers && isChargeUserID(detail.user_id) ? (
                          <Button
                            type="link"
                            size="small"
                            style={{ padding: 0, height: 'auto' }}
                            aria-label={`查看用户 ${detail.user_id} 档案`}
                            onClick={() => onUserSelect(detail.user_id)}
                          >
                            {detail.user_id}
                          </Button>
                        ) : isChargeUserID(detail.user_id) ? (
                          <MobileCopyText text={detail.user_id} label="用户 ID" />
                        ) : (
                          '—'
                        ),
                    },
                    {
                      key: 'station',
                      label: '所属站点',
                      children:
                        canReadStations && detail.station_id && Number.isSafeInteger(detail.station_id) && detail.station_id > 0 ? (
                          <Button
                            type="link"
                            size="small"
                            style={{ padding: 0, height: 'auto' }}
                            onClick={() => setOrderStation({ id: detail.station_id!, name: detail.station_name })}
                          >
                            {detail.station_name || `站点 #${detail.station_id}`}
                          </Button>
                        ) : (
                          detail.station_name || (detail.station_id ? `站点 #${detail.station_id}` : '未关联站点')
                        ),
                    },
                    { key: 'device', label: '设备 / 端口', children: `${detail.device_id} / ${detail.port_no} 号口` },
                    { key: 'duration', label: '充电时长', children: orderDuration(detail) },
                    { key: 'meter', label: '电量 (kWh)', children: orderMeter(detail) },
                    { key: 'created', label: '创建时间', children: time(detail.created_at) },
                    { key: 'started', label: '开始时间', children: time(detail.started_at) },
                    { key: 'ended', label: '结束时间', children: time(detail.ended_at) },
                  ]}
                />
              </div>
            )}

            {detailTab === 'payment' && (
              <div className="wh-mob-card">
                <Space direction="vertical" size="middle" style={{ width: '100%' }}>
                  {detail.business_status === 'charging' && (
                    <Alert type="info" showIcon message="充电中费用为估算值，结束后以最终结算为准。" />
                  )}
                  <Descriptions
                    bordered
                    size="small"
                    column={1}
                    items={[
                      { key: 'electric', label: '电费', children: orderFee(detail, 'electric') },
                      { key: 'service', label: '服务费', children: orderFee(detail, 'service') },
                      {
                        key: 'ins-fee',
                        label: '充电保费',
                        children: detail.insurance_fee_cents && detail.insurance_fee_cents > 0 ? money(detail.insurance_fee_cents) : '未投保',
                      },
                      ...(detail.insurance_fee_cents && detail.insurance_fee_cents > 0
                        ? [
                            { key: 'ins-payout', label: '冻结保额', children: detail.insurance_payout_cents ? money(detail.insurance_payout_cents) : '—' },
                            { key: 'ins-status', label: '保障/退保状态', children: insuranceRefundStatusLabel(detail.insurance_refund_status) },
                          ]
                        : []),
                      {
                        key: 'total',
                        label: '总费用',
                        children:
                          detail.business_status === 'charging'
                            ? orderFee(detail, 'total')
                            : money(
                                detail.total_fee_cents == null
                                  ? null
                                  : detail.total_fee_cents + (isEffectiveInsuranceOrder(detail) ? detail.insurance_fee_cents || 0 : 0),
                              ),
                      },
                      {
                        key: 'discount',
                        label: '优惠券抵扣',
                        children:
                          detail.discount_cents && detail.discount_cents > 0
                            ? `${discountAmount(detail.discount_cents)}${detail.coupon_name ? `（${detail.coupon_name}）` : ''}`
                            : '未使用',
                      },
                      {
                        key: 'payable',
                        label: '折后应付',
                        children: detail.business_status === 'charging' ? '待结算' : money(actualOrderPayableCents(detail)),
                      },
                      { key: 'paid', label: '预付实付', children: detail.paid_cents == null ? '—' : money(detail.paid_cents) },
                      { key: 'pay-no', label: '支付单号', children: <MobileCopyText text={detail.payment_order_no} label="支付单号" /> },
                      { key: 'receipt', label: '计费单号', children: detail.billing?.calculation_no || '尚未生成' },
                      { key: 'refund', label: '退款进度', children: refunds[detail.refund_status] || detail.refund_status },
                      { key: 'refunded', label: '退款金额', children: refundedAmount(detail.refunded_cents) },
                    ]}
                  />
                  {canRefundPremium && (detail.insurance_fee_cents ?? 0) > 0 && (
                    <Space direction="vertical" size="small" style={{ width: '100%' }}>
                      <Button
                        block
                        style={{ minHeight: 44 }}
                        disabled={!detail.can_refund_premium}
                        onClick={() => {
                          setInsRefundError('');
                          setInsRefundOpen(true);
                        }}
                      >
                        单独退还保费
                      </Button>
                      {!detail.can_refund_premium && (
                        <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                          {insuranceRefundBlockText(detail.insurance_refund_block_reason)}
                        </Typography.Text>
                      )}
                      {insRefundNotice && <Alert type="success" showIcon message={insRefundNotice} />}
                    </Space>
                  )}
                  {detail.refund_applicant_id && (
                    <ManualRefund
                      key={`${detail.order_id}:${detail.refund_applicant_id}:${session.current}`}
                      orderId={detail.order_id}
                      orderNo={detail.order_no}
                      actorId={detail.refund_applicant_id}
                      onCreated={changed}
                    />
                  )}
                </Space>
              </div>
            )}

            {detailTab === 'power' && (
              <div className="wh-mob-card">
                <OrderPowerCurve
                  key={detail.order_id}
                  orderID={detail.order_id}
                  active={detailTab === 'power'}
                  charging={detail.business_status === 'charging'}
                />
              </div>
            )}

            {detailTab === 'package' && (
              <div className="wh-mob-card">
                <OrderPackageDetails value={detail.selected_package} />
              </div>
            )}

            {detailTab === 'refunds' && canReadRefunds && (
              <MobileOrderRefunds orderID={detail.order_id} />
            )}

            {detailTab === 'timeline' && (
              <div className="wh-mob-card">
                {!timeline?.timeline.length ? (
                  <Typography.Text type="secondary">暂无已记录的事件</Typography.Text>
                ) : (
                  <Timeline
                    items={timeline.timeline.map((event) => ({
                      key: event.event_id,
                      children: (
                        <div>
                          <div style={{ fontSize: 13 }}>{time(event.at)} · {event.detail}</div>
                          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                            {event.actor} · {event.event}
                          </Typography.Text>
                        </div>
                      ),
                    }))}
                  />
                )}
              </div>
            )}
          </Space>
        )}
      </MobileDetailView>

      <MobileConfirmSheet
        open={insRefundOpen}
        onClose={() => {
          if (!insRefundBusy) {
            setInsRefundOpen(false);
            insRefundReqIdRef.current = null;
          }
        }}
        onConfirm={() => void submitInsuranceRefund()}
        title="单独退还充电保费"
        danger
        loading={insRefundBusy}
        error={insRefundError}
        confirmText={insRefundReqIdRef.current && insRefundError ? '重试同一申请' : '确认退保'}
        summary={
          detail && (
            <>
              <div>订单号：{detail.order_no}</div>
              <div>拟退还保费：{money(detail.insurance_fee_cents ?? 0)}</div>
            </>
          )
        }
      >
        <textarea
          aria-label="退保原因"
          placeholder="请填写单独退还保费原因（如用户联系客服要求退保）"
          rows={3}
          maxLength={255}
          disabled={insRefundBusy}
          value={insRefundReason}
          onChange={(e) => setInsRefundReason(e.target.value)}
          style={{
            width: '100%',
            padding: 10,
            borderRadius: 8,
            border: '1px solid var(--admin-border-strong)',
            background: 'var(--wh-mob-bg-elevated)',
            color: 'var(--admin-text-primary)',
            boxSizing: 'border-box',
          }}
        />
      </MobileConfirmSheet>

      {canReadStations && orderStation && (
        <MobileStationWorkspaceView
          station={orderStation}
          permissions={permissions}
          depth={depth + 1}
          backLabel="返回订单"
          onClose={() => setOrderStation(null)}
          onSaved={() => changed()}
        />
      )}
    </>
  );
}
