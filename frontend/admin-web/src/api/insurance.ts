import { apiGet, apiPost, apiPut } from './client';

export interface InsuranceSetting {
  enabled: boolean;
  payout_cents: number;
  updated_at?: string;
}

export interface InsuranceRefundRequest {
  request_id: string;
  reason: string;
}

export interface InsuranceRefundReply {
  created: boolean;
  refund_no: string;
  request_id: string;
  pay_method: string;
  status: string;
  refund_cents: number;
}

/** 整数分转表单展示元（保留 2 位小数）。 */
export function centsToYuan(cents: number): number {
  if (!Number.isFinite(cents)) return 0;
  return Number((cents / 100).toFixed(2));
}

/** 元转非负整数分（四舍五入至分）；非法值返回 null。 */
export function yuanToCents(yuan: number | null | undefined): number | null {
  if (typeof yuan !== 'number' || !Number.isFinite(yuan) || yuan < 0) return null;
  return Math.round(yuan * 100);
}

export function getInsuranceSettings(signal?: AbortSignal): Promise<InsuranceSetting> {
  return apiGet<InsuranceSetting>('/api/v1/admin/insurance/settings', undefined, signal);
}

export function updateInsuranceSettings(body: { enabled: boolean; payout_cents: number }): Promise<InsuranceSetting> {
  return apiPut<InsuranceSetting>('/api/v1/admin/insurance/settings', body);
}

export function createInsurancePremiumRefund(orderID: number, body: InsuranceRefundRequest): Promise<InsuranceRefundReply> {
  return apiPost<InsuranceRefundReply>(`/api/v1/admin/orders/${orderID}/insurance-refund`, body);
}
