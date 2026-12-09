const { confirmationLabel } = require('./scheme.js');
const businessStatuses = { pending_start: '等待设备启动', charging: '充电中', completed: '已完成', failed: '启动失败', cancelled: '已取消' };
const paymentStatuses = { pending: '待支付', paid: '已支付', partial_refunded: '部分退款', refunded: '全额退款' };
const refunds = { none: '无退款', processing: '退款处理中', partial_refunded: '部分退款', refunded: '已全额退款' };
function money(value) { return value == null ? '待结算' : `¥${(value / 100).toFixed(2)}`; }
function dateText(value, empty) {
  if (!value) return empty;
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', { hour12: false }) : '时间无效';
}
function formatOrder(order) {
  const rawTotal = order.total_fee_cents != null ? order.total_fee_cents : order.total_cents;
  const discountCents = typeof order.discount_cents === 'number' && Number.isFinite(order.discount_cents) && order.discount_cents > 0 ? order.discount_cents : 0;
  return {
    ...order,
    display: order.display || {},
    meter_kwh: order.meter_kwh != null ? order.meter_kwh : order.charged_kwh,
    payment_order_no: order.payment_order_no != null ? order.payment_order_no : (order.payment && order.payment.order_no),
    discount_cents: discountCents,
    statusLabel: confirmationLabel(order) || businessStatuses[order.business_status] || order.business_status || '',
    paymentLabel: order.refund_status === 'processing' ? '退款处理中' : (paymentStatuses[order.payment_status] || order.payment_status || ''),
    refundLabel: refunds[order.refund_status || (order.payment && order.payment.status)] || order.refund_status || '无退款',
    totalText: money(rawTotal),
    discountText: discountCents > 0 ? `-¥${(discountCents / 100).toFixed(2)}` : '',
    payableText: money(rawTotal == null ? null : Math.max(rawTotal - discountCents, 0)),
    electricText: money(order.electric_fee_cents != null ? order.electric_fee_cents : order.electric_cents),
    serviceText: money(order.service_fee_cents != null ? order.service_fee_cents : order.service_cents),
    paidText: money(order.paid_fee_cents != null ? order.paid_fee_cents : (order.payment && order.payment.paid_cents)),
    refundedText: money(order.refunded_cents != null ? order.refunded_cents : (order.payment && order.payment.refunded_cents)),
    startedText: dateText(order.started_at, '尚未开始'),
    endedText: dateText(order.ended_at, '—'),
  };
}
module.exports = { formatOrder };
