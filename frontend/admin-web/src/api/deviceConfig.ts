import { apiDelete, apiGet, apiPost, apiPut } from './client';

export type ConfigSyncStatus = 'unconfigured' | 'pending' | 'synced' | 'failed';
export type RemoteControlAction = 'reset' | 'upgrade_mode_1' | 'upgrade_mode_2';

export interface LocalConfigSpec {
  run_mode: number;
  volume: number;
  local_coin_quantity: number;
  local_card_quantity: number;
  card_deduct_deci_yuan: number;
  card_refund: number;
  tier_deci_watts: [number, number, number, number, number];
  tier_ratio_percent: [number, number, number, number, number];
  stop_when_full: number;
  float_deci_watts: number;
  float_seconds: number;
  remove_seconds: number;
  password: number;
  temperature_guard: number;
}

export interface DeviceConfigSpec {
  local: LocalConfigSpec;
  remove_power_deciwatts: number;
  idle_heartbeat_seconds: number;
  charging_heartbeat_seconds: number;
}

export interface DeviceConfigReply {
  device_id: string;
  protocol_adapter: string;
  online: boolean;
  has_charging_port: boolean;
  desired_version: number;
  desired: DeviceConfigSpec | null;
  defaults: DeviceConfigSpec;
  source_template_id: number | null;
  source_template_name: string | null;
  reported_local: LocalConfigSpec | null;
  reported_remove_power_deciwatts: number | null;
  reported_at: string | null;
  sync_status: ConfigSyncStatus;
  local_sync_status: ConfigSyncStatus;
  remove_power_sync_status: ConfigSyncStatus;
  heartbeat_sync_status: ConfigSyncStatus;
  synced_version: number;
  last_error_code: number | null;
  last_error_msg: string | null;
  last_synced_at: string | null;
  updated_at: string | null;
}

export interface ConfigTemplateEntity {
  id: number;
  name: string;
  protocol_adapter: string;
  description: string | null;
  config: DeviceConfigSpec;
  created_by: number;
  updated_by: number;
  created_at: string;
  updated_at: string;
}

export interface DeviceRemoteControlReply {
  device_id: string;
  action: RemoteControlAction;
  upgrade_id?: string;
  accepted: boolean;
  message: string;
}

export interface BatchApplyDeviceOutcome {
  device_id: string;
  online: boolean;
  sync_status: ConfigSyncStatus;
  error_msg?: string | null;
}

export interface BatchApplyConfigReply {
  total: number;
  synced_count: number;
  pending_count: number;
  failed_count: number;
  source_template_id?: number | null;
  source_template_name?: string | null;
  items: BatchApplyDeviceOutcome[];
}

export function getDeviceConfig(deviceID: string, signal?: AbortSignal) {
  return apiGet<DeviceConfigReply>(`/api/v1/admin/devices/${encodeURIComponent(deviceID)}/config`, undefined, signal);
}

export function saveDeviceConfig(
  deviceID: string,
  payload: { config: DeviceConfigSpec; expected_version: number; source_template_id?: number | null },
) {
  return apiPut<DeviceConfigReply>(`/api/v1/admin/devices/${encodeURIComponent(deviceID)}/config`, payload);
}

export function readLiveDeviceConfig(deviceID: string) {
  return apiPost<DeviceConfigReply>(`/api/v1/admin/devices/${encodeURIComponent(deviceID)}/config/read`);
}

export function retryDeviceConfigSync(deviceID: string) {
  return apiPost<DeviceConfigReply>(`/api/v1/admin/devices/${encodeURIComponent(deviceID)}/config/retry`);
}

export function sendDeviceRemoteControl(
  deviceID: string,
  payload: { action: RemoteControlAction; use_new_upgrade_id: boolean; upgrade_id?: string },
) {
  return apiPost<DeviceRemoteControlReply>(`/api/v1/admin/devices/${encodeURIComponent(deviceID)}/remote-control`, payload);
}

export function listDeviceParamTemplates(params: { page?: number; page_size?: number; keyword?: string }, signal?: AbortSignal) {
  return apiGet<{ items: ConfigTemplateEntity[]; total: number; page: number; page_size: number }>(
    '/api/v1/admin/device-param-templates',
    params,
    signal,
  );
}

export function getDeviceParamTemplate(id: number, signal?: AbortSignal) {
  return apiGet<ConfigTemplateEntity>(`/api/v1/admin/device-param-templates/${id}`, undefined, signal);
}

export function createDeviceParamTemplate(payload: { name: string; description?: string | null; config: DeviceConfigSpec }) {
  return apiPost<ConfigTemplateEntity>('/api/v1/admin/device-param-templates', payload);
}

export function updateDeviceParamTemplate(
  id: number,
  payload: { name: string; description?: string | null; config: DeviceConfigSpec; expected_updated_at: string },
) {
  return apiPut<ConfigTemplateEntity>(`/api/v1/admin/device-param-templates/${id}`, payload);
}

export function deleteDeviceParamTemplate(id: number) {
  return apiDelete<{ deleted: boolean; id: number }>(`/api/v1/admin/device-param-templates/${id}`);
}

export function batchApplyDeviceConfig(payload: {
  device_ids?: string[];
  station_id?: number;
  template_id?: number;
  config?: DeviceConfigSpec;
}) {
  return apiPost<BatchApplyConfigReply>('/api/v1/admin/devices/batch-config', payload);
}
