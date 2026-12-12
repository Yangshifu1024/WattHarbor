export interface BillView {
  id: string;
  bill_no: string;
  order_no: string;
  device_id: string;
  total_cents: number | null;
  electric_cents: number | null;
  service_cents: number | null;
  insurance_fee_cents: number;
  hasInsurance: boolean;
  discount_cents: number;
  issued_at: string;
  read_at: string | null;
  read?: boolean;
  totalText: string;
  discountText: string;
  payableText: string;
  electricText: string;
  serviceText: string;
  insuranceFeeText: string;
  insuranceRefundLabel: string;
  issuedText: string;
  readText: string;
  unread: boolean;
}

// 账单展示格式化：金额为整数分，时间缺失时不以零值伪装为已出账。
function money(cents: number | null | undefined): string {
  return cents == null ? '待结算' : `¥${(cents / 100).toFixed(2)}`;
}

function timeText(value: string | null | undefined, empty: string): string {
  if (!value) return empty;
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date.toLocaleString('zh-CN', { hour12: false }) : '时间无效';
}

// 当前接口使用 read 布尔凭据；兼容已有 read_at，时间只用于展示。
export function formatBill(bill: any): BillView {
  const discountCents =
    typeof bill.discount_cents === 'number' && Number.isFinite(bill.discount_cents) && bill.discount_cents > 0
      ? bill.discount_cents
      : 0;
  const insFeeCents =
    typeof bill.insurance_fee_cents === 'number' && Number.isFinite(bill.insurance_fee_cents) && bill.insurance_fee_cents > 0
      ? bill.insurance_fee_cents
      : 0;
  const refunded = bill.insurance_refund_status === 'refunded';
  const payableCents =
    bill.total_cents == null
      ? null
      : Math.max(bill.total_cents - insFeeCents - discountCents, 0) + (refunded ? 0 : Math.min(bill.total_cents, insFeeCents));
  return {
    ...bill,
    discount_cents: discountCents,
    insurance_fee_cents: insFeeCents,
    hasInsurance: insFeeCents > 0,
    totalText: money(bill.total_cents),
    discountText: discountCents > 0 ? `-¥${(discountCents / 100).toFixed(2)}` : '',
    payableText: money(payableCents),
    electricText: money(bill.electric_cents),
    serviceText: money(bill.service_cents),
    insuranceFeeText: money(insFeeCents),
    insuranceRefundLabel: refunded ? '保费已退还' : bill.insurance_refund_status === 'processing' ? '保费退还处理中' : '',
    issuedText: timeText(bill.issued_at, '出账时间未知'),
    readText: timeText(bill.read_at, ''),
    unread: !(bill.read === true || bill.read_at),
  };
}
