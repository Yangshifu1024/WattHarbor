import { apiGet, apiPost } from './client';

export interface AlertItem {
  id: number;
  device_id: string;
  severity: string;
  metric: string;
  status: string;
  created_at?: string;
}

export interface AlertListQuery {
  page: number;
  page_size: number;
  status?: string;
  severity?: string;
  device_id?: string;
}

export interface AlertListReply {
  items: AlertItem[];
  total: number;
  page?: number;
  page_size?: number;
}

export const listAlerts = (query: AlertListQuery, signal?: AbortSignal) =>
  apiGet<AlertListReply>('/api/v1/admin/alerts', query as unknown as Record<string, unknown>, signal);

export const ackAlert = (id: number) =>
  apiPost(`/api/v1/admin/alerts/${id}/ack`);
