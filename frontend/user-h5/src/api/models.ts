export interface UserSession {
  token: string;
  refresh_token: string;
  jwt: string;
  jwt_expires_in: number;
}

export interface UserLogin extends UserSession {
  user_id: string;
  is_new_user: boolean;
}

export interface ChargeUserProfile {
  user_id: string;
  nickname: string;
  avatar_url: string;
  phone_bound: boolean;
  phone: string;
  registered_at: string;
  wallet: { status: string; available_cents: number; frozen_cents: number };
  coupon_unused_count: number;
}

export interface OngoingCharge {
  order_no: string;
  business_status: string;
  payment_status: string;
  refund_status: string;
  device_id?: string;
  port_no?: number;
  started_at?: string | null;
  ended_at?: string | null;
}

export interface BillRow {
  id: string;
  bill_no: string;
  order_no: string;
  device_id: string;
  total_cents: number;
  electric_cents: number;
  service_cents: number;
  insurance_fee_cents?: number;
  insurance_refund_status?: 'none' | 'processing' | 'refunded';
  issued_at: string;
  read_at: string | null;
  read?: boolean;
}

export interface RedeemableCoupon {
  grant_id: string;
  coupon_id: string;
  name: string;
  discount_type: 'amount' | 'percentage' | 'time_free';
  min_charge_cents: number;
  expires_at: string | null;
}

export interface OrderFeedback {
  id: string;
  order_no?: string;
  device_id?: string | null;
  rating: number | null;
  category: 'rating' | 'complaint' | 'suggestion' | string;
  content: string | null;
  status: 'pending' | 'processed' | 'closed' | string;
  reply_content: string | null;
  replied_at: string | null;
  created_at: string;
}
