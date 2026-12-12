import { confirmationLabel, formatPayoutYuan } from './scheme';

const businessStatuses: Record<string, string> = {
  pending_start: '等待设备启动',
  charging: '充电中',
  completed: '已完成',
  failed: '启动失败',
  cancelled: '已取消',
};
const paymentStatuses: Record<string, string> = {
  pending: '待支付',
  paid: '已支付',
  partial_refunded: '部分退款',
  refunded: '全额退款',
};
const refunds: Record<string, string> = {
  none: '无退款',
  processing: '退款处理中',
  partial_refunded: '部分退款',
  refunded: '已全额退款',
};
const insuranceRefundLabels: Record<string, string> = {
  processing: '保费退还处理中',
  refunded: '保费已退还',
};

function money(value: number | null | undefined): string {
  return value == null ? '待结算' : `¥${(value / 100).toFixed(2)}`;
}

function dateText(value: string | null | undefined, empty: string): string {
  if (!value) return empty;
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', { hour12: false }) : '时间无效';
}

export function formatOrder(order: any): any {
  const rawTotal = order.total_fee_cents ?? order.total_cents;
  const discountCents =
    typeof order.discount_cents === 'number' && Number.isFinite(order.discount_cents) && order.discount_cents > 0
      ? order.discount_cents
      : 0;
  const insFeeCents =
    typeof order.insurance_fee_cents === 'number' &&
    Number.isFinite(order.insurance_fee_cents) &&
    order.insurance_fee_cents > 0
      ? order.insurance_fee_cents
      : 0;
  const insPayoutCents =
    typeof order.insurance_payout_cents === 'number' &&
    Number.isFinite(order.insurance_payout_cents) &&
    order.insurance_payout_cents > 0
      ? order.insurance_payout_cents
      : 0;
  const insuranceRefundStatus =
    typeof order.insurance_refund_status === 'string' && order.insurance_refund_status
      ? order.insurance_refund_status
      : 'none';
  // 未启动失败/已取消或未实际启动的订单不把保费计入生效费用，已启动订单折前总额 = 充电费 + 保费，优惠仅抵扣充电费。
  const preStartVoided = order.business_status === 'failed' || order.business_status === 'cancelled';
  const insuranceEffective = insFeeCents > 0 && !preStartVoided && !!order.started_at;
  const insurancePayoutText = formatPayoutYuan(insPayoutCents);
  const insuranceRefundLabel = insuranceRefundLabels[insuranceRefundStatus] || '';
  const insuranceStatusText = preStartVoided
    ? (insuranceRefundStatus === 'refunded' ? '未生效（启动前失败已退）' : ['未生效', insuranceRefundLabel].filter(Boolean).join(' · '))
    : insuranceRefundLabel || (insuranceEffective ? `已生效 · 最高保障 ${insurancePayoutText}` : '待启动生效');
  const grossTotal = rawTotal == null ? null : rawTotal + (insuranceEffective ? insFeeCents : 0);
  const chargingAfterDiscount = rawTotal == null ? null : Math.max(rawTotal - discountCents, 0);
  const effectivePayable =
    chargingAfterDiscount == null
      ? null
      : chargingAfterDiscount + (insuranceEffective && insuranceRefundStatus !== 'refunded' ? insFeeCents : 0);

  return {
    ...order,
    display: order.display || {},
    meter_kwh: order.meter_kwh ?? order.charged_kwh,
    payment_order_no: order.payment_order_no ?? order.payment?.order_no,
    discount_cents: discountCents,
    insurance_fee_cents: insFeeCents,
    insurance_payout_cents: insPayoutCents,
    insurance_refund_status: insuranceRefundStatus,
    hasInsurance: insFeeCents > 0,
    insuranceEffective,
    insuranceFeeText: money(insFeeCents),
    insurancePayoutText,
    insuranceRefundLabel,
    insuranceStatusText,
    statusLabel: confirmationLabel(order) || businessStatuses[order.business_status] || order.business_status || '',
    paymentLabel:
      order.refund_status === 'processing'
        ? '退款处理中'
        : paymentStatuses[order.payment_status] || order.payment_status || '',
    refundLabel: refunds[order.refund_status || order.payment?.status] || order.refund_status || '无退款',
    totalText: money(grossTotal),
    chargingTotalText: money(rawTotal),
    discountText: discountCents > 0 ? `-¥${(discountCents / 100).toFixed(2)}` : '',
    payableText: money(effectivePayable),
    electricText: money(order.electric_fee_cents ?? order.electric_cents),
    serviceText: money(order.service_fee_cents ?? order.service_cents),
    paidText: money(order.paid_fee_cents ?? order.payment?.paid_cents),
    refundedText: money(order.refunded_cents ?? order.payment?.refunded_cents),
    startedText: dateText(order.started_at, '尚未开始'),
    endedText: dateText(order.ended_at, '—'),
  };
}
