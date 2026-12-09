import { apiGet, apiPost, apiPut } from './client';

export interface CouponItem {
  id: number;
  name: string;
  discount_type: string;
  discount_value_cents?: number;
  discount_percent?: number;
  free_minutes?: number;
  min_charge_cents: number;
  total_quota: number;
  per_user_quota: number;
  status: string;
}

export interface CouponStatsReply {
  total_quota: number;
  granted_count: number;
  unused_count: number;
  used_count: number;
  expired_count: number;
  usage_rate: number;
}

export interface CouponListQuery {
  page: number;
  page_size: number;
  status?: string;
  keyword?: string;
}

export interface CouponListReply {
  items: CouponItem[];
  total: number;
}

export const listCoupons = (query: CouponListQuery, signal?: AbortSignal) =>
  apiGet<CouponListReply>('/api/v1/admin/coupons', query as unknown as Record<string, unknown>, signal);

export const createCoupon = (payload: Record<string, unknown>) =>
  apiPost('/api/v1/admin/coupons', payload);

export const updateCoupon = (couponId: number, payload: Record<string, unknown>) =>
  apiPut(`/api/v1/admin/coupons/${couponId}`, payload);

export const grantCoupon = (couponId: number, payload: { request_id: string; user_id: string }) =>
  apiPost(`/api/v1/admin/coupons/${couponId}/grants`, payload);

export const getCouponStats = (couponId: number) =>
  apiGet<CouponStatsReply>(`/api/v1/admin/coupons/${couponId}/stats`);

export const listCouponActivities = <T>(query: { page: number; page_size: number }, signal?: AbortSignal) =>
  apiGet<{ items: T[]; total: number }>('/api/v1/admin/coupon-activities', query, signal);

export const createCouponActivity = (payload: object) =>
  apiPost('/api/v1/admin/coupon-activities', payload);

export const updateCouponActivity = (activityId: number, payload: object) =>
  apiPut(`/api/v1/admin/coupon-activities/${activityId}`, payload);
