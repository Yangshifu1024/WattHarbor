import { apiGet, apiPost, apiPut } from './client';

export interface AnnouncementItem {
  id: number;
  title: string;
  content: string;
  scope: string;
  status: string;
  target_ids?: string[] | null;
  start_at?: string;
  end_at?: string | null;
}

export interface AnnouncementListQuery {
  page: number;
  page_size: number;
  status?: string;
  scope?: string;
}

export interface AnnouncementListReply {
  items: AnnouncementItem[];
  total: number;
  page?: number;
  page_size?: number;
}

export const listAnnouncements = (query: AnnouncementListQuery, signal?: AbortSignal) =>
  apiGet<AnnouncementListReply>('/api/v1/admin/announcements', query as unknown as Record<string, unknown>, signal);

export const createAnnouncement = (payload: Record<string, unknown>) =>
  apiPost('/api/v1/admin/announcements', payload);


export const updateAnnouncement = (id: number, payload: Record<string, unknown>) =>
  apiPut(`/api/v1/admin/announcements/${id}`, payload);

export const withdrawAnnouncement = (id: number) =>
  apiPost(`/api/v1/admin/announcements/${id}/withdraw`);
