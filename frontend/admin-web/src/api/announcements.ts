import { apiGet, apiPost } from './client';

export interface AnnouncementItem {
  id: number;
  title: string;
  content: string;
  scope: string;
  status: string;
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
