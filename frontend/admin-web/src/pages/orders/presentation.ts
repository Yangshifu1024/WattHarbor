export const businessStatuses: Record<string, { label: string; color: string }> = {
  pending_start: { label: '待启动', color: 'gold' },
  charging: { label: '充电中', color: 'green' },
  completed: { label: '已完成', color: 'cyan' },
  failed: { label: '启动失败', color: 'red' },
  cancelled: { label: '已取消', color: 'default' },
};

export const paymentStatuses: Record<string, { label: string; color: string }> = {
  pending: { label: '待支付', color: 'gold' },
  paid: { label: '已支付', color: 'blue' },
  refunded: { label: '全额退款', color: 'purple' },
  partial_refunded: { label: '部分退款', color: 'orange' },
};

export const paymentStatusColors: Record<string, string> = {
  pending: '#ffa940', paid: '#73d13d', refunded: '#ff4d4f', partial_refunded: '#ff7a45',
};

type StatusRow = {
  business_status: string;
  payment_status: string;
  refund_status?: string;
  payment_order_status?: string | null;
  failure_reason?: string | null;
};

type StatusInfo = { label: string; color?: string; hint?: string };

export function businessStatusInfo(row: StatusRow): StatusInfo {
  const info = businessStatuses[row.business_status] || { label: row.business_status || '—' };
  if (row.business_status === 'cancelled') {
    return { ...info, hint: `订单已取消，充电流程已终止。${row.failure_reason || ''}` };
  }
  if (row.business_status === 'failed') {
    return { ...info, hint: `设备启动失败，充电流程已终止。${row.failure_reason || '具体原因请查看订单详情。'}` };
  }
  if (row.business_status === 'completed' && row.failure_reason) {
    return { ...info, hint: `充电流程已终止。${row.failure_reason}` };
  }
  return info;
}

export function paymentStatusInfo(row: Omit<StatusRow, 'business_status'>): StatusInfo {
  const info = paymentStatuses[row.payment_status] || { label: row.payment_status || '—' };
  if (row.refund_status === 'processing') {
    return { ...info, hint: '退款处理中，支付状态将在退款成功后更新。' };
  }
  if (row.payment_status === 'pending') {
    const hints: Record<string, string> = {
      paying: '支付确认中，尚未确认到账。',
      failed: '支付失败，尚未确认到账。',
      closed: '支付单已关闭，尚未确认到账。',
    };
    const hint = hints[row.payment_order_status || ''];
    if (hint) return { ...info, hint };
  }
  return info;
}

type DurationRow = {
  business_status: string;
  started_at: string | null;
  ended_at: string | null;
  duration_seconds: number | null;
  live?: { at: string; stale: boolean; seconds: number };
  live_unavailable?: string;
};
type DurationInfo = {
  text: string;
  source: 'live' | 'measured' | 'estimated' | 'unavailable';
  hint?: string;
  sampledAt?: string;
};

function validSeconds(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= Number.MAX_SAFE_INTEGER;
}

export function formatDuration(seconds: number): string {
  if (!validSeconds(seconds)) return '—';
  const whole = Math.floor(seconds);
  const hours = Math.floor(whole / 3600);
  const minutes = Math.floor((whole % 3600) / 60);
  const remainder = whole % 60;
  return `${hours ? `${hours}小时` : ''}${hours || minutes ? `${minutes}分` : ''}${remainder}秒`;
}

// 来源决定可信程度：实时计量、最终计量、真实起止时间估算；缺失计量不补零。
export function chargingDuration(row: DurationRow): DurationInfo {
  if (row.business_status === 'pending_start') return { text: '—', source: 'unavailable' };
  if (row.business_status === 'charging') {
    if (row.live && validSeconds(row.live.seconds)) {
      return {
        text: `${formatDuration(row.live.seconds)}${row.live.stale ? '（旧）' : ''}`,
        source: 'live', sampledAt: row.live.at,
        hint: row.live.stale ? '读数已过期，保留最后采样时长。' : '设备上报的已充电时长。',
      };
    }
    return { text: '待上报', source: 'unavailable', hint: row.live_unavailable || '等待设备上报有效的充电时长。' };
  }
  if (row.business_status !== 'completed') return { text: '—', source: 'unavailable' };
  if (validSeconds(row.duration_seconds)) return { text: formatDuration(row.duration_seconds), source: 'measured' };
  if (row.started_at && row.ended_at) {
    const start = Date.parse(row.started_at), end = Date.parse(row.ended_at);
    if (Number.isFinite(start) && Number.isFinite(end) && end >= start) {
      return {
        text: `≈${formatDuration((end - start) / 1000)}`, source: 'estimated',
        hint: '最终计量时长尚未记录，按实际开始和结束时间估算。',
      };
    }
  }
  return { text: '—', source: 'unavailable' };
}

export function refundedAmount(cents: number | null | undefined): string {
  return cents == null || !Number.isFinite(cents) ? '—' : `¥${(cents / 100).toFixed(2)}`;
}

// 折后应付：总费用扣减优惠券抵扣（最低 0 分），未结算保留 null。
export function actualPayableCents(totalFeeCents: number | null | undefined, discountCents: number | null | undefined): number | null {
  if (totalFeeCents == null || !Number.isFinite(totalFeeCents)) return null;
  const discount = discountCents != null && Number.isFinite(discountCents) ? Math.max(discountCents, 0) : 0;
  return Math.max(totalFeeCents - discount, 0);
}

export function discountAmount(discountCents: number | null | undefined): string {
  return discountCents != null && Number.isFinite(discountCents) && discountCents > 0
    ? `-¥${(discountCents / 100).toFixed(2)}`
    : '¥0.00';
}

// 退款记录状态文案，键与 refund_record.status 枚举保持一致。
export const refundRecordStatuses: Record<string, string> = {
  pending: '待处理',
  processing: '处理中',
  success: '已退款',
  failed: '退款异常',
  rejected: '审核已拒绝',
};

// 将 refund_record.status 映射为运营后台统一中文标签，未识别状态原样回退。
export function refundRecordStatusLabel(status: string): string {
  return refundRecordStatuses[status] ?? status;
}

export const insuranceRefundStatuses: Record<string, string> = {
  none: '未退保',
  pending_review: '退保待审核',
  processing: '退保处理中',
  refunded: '保费已退还',
};

export function insuranceRefundStatusLabel(status?: string | null): string {
  if (!status) return insuranceRefundStatuses.none;
  return insuranceRefundStatuses[status] ?? status;
}

export const insuranceRefundBlockReasons: Record<string, string> = {
  not_insured: '该订单未随单投保',
  not_started: '设备未成功启动，未触发投保生效',
  order_not_completed: '订单尚未结束，暂不可单独退还保费',
  order_unsettled: '账单尚未出账结算，请等待或完成核对后再退保',
  already_refunded: '该订单保费已退还，不可重复退保',
  refund_in_progress: '当前已有保费退款处于处理中或待审核',
  invoice_issued: '该订单已开具发票，不支持单独退还保费',
  invoice_pending: '该订单存在审核中的发票申请，暂不可单独退还保费',
};

export function insuranceRefundBlockText(reason?: string | null): string {
  if (!reason) return '当前状态不满足单独退还保费条件';
  return insuranceRefundBlockReasons[reason] ?? reason;
}

export function isEffectiveInsuranceOrder(row: {
  business_status?: string;
  started_at?: string | null;
  insurance_fee_cents?: number | null;
}): boolean {
  const ins = row.insurance_fee_cents;
  return (
    typeof ins === 'number' &&
    Number.isFinite(ins) &&
    ins > 0 &&
    row.business_status !== 'failed' &&
    row.business_status !== 'cancelled' &&
    row.started_at !== null
  );
}

// 含保险的折后应付（分）：优惠券仅抵扣充电费；保费已全额退还时不再计入净应付。
export function actualOrderPayableCents(row: {
  business_status?: string;
  started_at?: string | null;
  total_fee_cents: number | null | undefined;
  discount_cents?: number | null | undefined;
  insurance_fee_cents?: number | null | undefined;
  insurance_refund_status?: string | null | undefined;
}): number | null {
  const chargingAfterDiscount = actualPayableCents(row.total_fee_cents, row.discount_cents);
  if (chargingAfterDiscount == null) return null;
  if (!isEffectiveInsuranceOrder(row) || row.insurance_refund_status === 'refunded') {
    return chargingAfterDiscount;
  }
  return chargingAfterDiscount + (row.insurance_fee_cents || 0);
}

