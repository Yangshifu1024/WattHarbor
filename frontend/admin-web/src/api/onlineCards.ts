import { apiGet, apiPost } from './client';

export interface OnlineCardItem {
  id: number;
  card_no: string;
  user_id: string;
  status: string;
}

export interface OnlineCardListQuery {
  page: number;
  page_size: number;
  status?: string;
  card_no?: string;
  user_id?: string;
}

export interface OnlineCardListReply {
  items: OnlineCardItem[];
  total: number;
  permissions: string[];
  page?: number;
  page_size?: number;
}

export const listOnlineCards = (query: OnlineCardListQuery, signal?: AbortSignal) =>
  apiGet<OnlineCardListReply>('/api/v1/admin/online-cards', query as unknown as Record<string, unknown>, signal);

export const bindOnlineCard = (payload: Record<string, unknown>) =>
  apiPost('/api/v1/admin/online-cards/bind', payload);

export const updateOnlineCardStatus = (cardId: number, payload: Record<string, unknown>) =>
  apiPost(`/api/v1/admin/online-cards/${cardId}/status`, payload);
