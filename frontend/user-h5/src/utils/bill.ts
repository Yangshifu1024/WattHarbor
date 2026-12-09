export interface BillView {
  id: string;
  bill_no: string;
  order_no: string;
  device_id: string;
  total_cents: number | null;
  electric_cents: number | null;
  service_cents: number | null;
  discount_cents: number;
  issued_at: string;
  read_at: string | null;
  read?: boolean;
  totalText: string;
  discountText: string;
  payableText: string;
  electricText: string;
  serviceText: string;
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
  return {
    ...bill,
    discount_cents: discountCents,
    totalText: money(bill.total_cents),
    discountText: discountCents > 0 ? `-¥${(discountCents / 100).toFixed(2)}` : '',
    payableText: money(bill.total_cents == null ? null : Math.max(bill.total_cents - discountCents, 0)),
    electricText: money(bill.electric_cents),
    serviceText: money(bill.service_cents),
    issuedText: timeText(bill.issued_at, '出账时间未知'),
    readText: timeText(bill.read_at, ''),
    unread: !(bill.read === true || bill.read_at),
  };
}
