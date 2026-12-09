import { apiGet, apiPost } from './client';

export interface DeviceImportJob {
  import_id: string;
  status: string;
  last_error: string | null;
}

export interface DeviceImportListQuery {
  page: number;
  page_size: number;
  status?: string;
}

export interface DeviceImportListReply {
  items: DeviceImportJob[];
  total: number;
  page?: number;
  page_size?: number;
}

export const listDeviceImports = (query: DeviceImportListQuery, signal?: AbortSignal) =>
  apiGet<DeviceImportListReply>('/api/v1/admin/device-imports', query as unknown as Record<string, unknown>, signal);

export const createDeviceImport = <T = DeviceImportJob>(payload: Record<string, unknown>) =>
  apiPost<T>('/api/v1/admin/device-imports', payload);

export const retryDeviceImport = <T = DeviceImportJob>(importId: string) =>
  apiPost<T>(`/api/v1/admin/device-imports/${importId}/retry`);
