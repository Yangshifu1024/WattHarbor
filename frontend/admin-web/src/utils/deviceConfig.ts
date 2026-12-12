import type { ConfigSyncStatus, DeviceConfigSpec, LocalConfigSpec, RemoteControlAction } from '../api/deviceConfig';

export const RUN_MODE_OPTIONS: ReadonlyArray<{ value: number; label: string; isEnergy: boolean }> = [
  { value: 0, label: '0 - 按时间先消费', isEnergy: false },
  { value: 1, label: '1 - 按时间先按键', isEnergy: false },
  { value: 2, label: '2 - 免费充电', isEnergy: false },
  { value: 3, label: '3 - 按电量先消费', isEnergy: true },
  { value: 4, label: '4 - 按电量先按键', isEnergy: true },
];

export const SYNC_STATUS_META: Record<ConfigSyncStatus, { label: string; color: string }> = {
  unconfigured: { label: '未配置', color: 'default' },
  pending: { label: '待同步', color: 'processing' },
  synced: { label: '已同步', color: 'success' },
  failed: { label: '同步失败', color: 'error' },
};

export const REMOTE_CONTROL_OPTIONS: ReadonlyArray<{ value: RemoteControlAction; label: string; hint: string }> = [
  { value: 'reset', label: '远程复位（0x01）', hint: '主板将立即重启并重新注册上线' },
  { value: 'upgrade_mode_1', label: '版本更新 · 模式一（0x02）', hint: 'TCP/IP 直连厂商升级服务器下载固件' },
  { value: 'upgrade_mode_2', label: '版本更新 · 模式二（0x03）', hint: '4G 通信模块串口透传升级' },
];

export const TEMP_GUARD_DISABLED = 0xff;
export const POWER_CONTROL_FAILURE = 0xfff1;

export function createDefaultDeviceConfigSpec(): DeviceConfigSpec {
  return {
    local: {
      run_mode: 0,
      volume: 4,
      local_coin_quantity: 240,
      local_card_quantity: 240,
      card_deduct_deci_yuan: 10,
      card_refund: 0,
      tier_deci_watts: [1000, 2000, 3000, 4000, 5000],
      tier_ratio_percent: [100, 100, 100, 100, 100],
      stop_when_full: 1,
      float_deci_watts: 100,
      float_seconds: 1800,
      remove_seconds: 300,
      password: 8888,
      temperature_guard: TEMP_GUARD_DISABLED,
    },
    remove_power_deciwatts: 0,
    idle_heartbeat_seconds: 60,
    charging_heartbeat_seconds: 15,
  };
}

/** 便于表单输入的展示模型（瓦与元使用十进制数值，内部精确换算为 0.1 W / 0.1 元整数）。 */
export interface DeviceConfigFormValues {
  run_mode: number;
  volume: number;
  local_coin_quantity: number;
  local_card_quantity: number;
  card_deduct_yuan: number;
  card_refund: boolean;
  tier_watts: [number, number, number, number, number];
  tier_ratio_percent: [number, number, number, number, number];
  stop_when_full: boolean;
  float_watts: number;
  float_seconds: number;
  remove_seconds: number;
  password: number;
  temp_guard_enabled: boolean;
  temp_guard_celsius: number;
  remove_power_watts: number;
  idle_heartbeat_seconds: number;
  charging_heartbeat_seconds: number;
}

const toDeci = (v: number): number => Math.round(Number(v) * 10);
const fromDeci = (v: number): number => Math.round(Number(v)) / 10;

export function specToFormValues(spec: DeviceConfigSpec): DeviceConfigFormValues {
  const tg = spec.local.temperature_guard;
  const tempEnabled = tg !== TEMP_GUARD_DISABLED && tg >= 50 && tg <= 100;
  return {
    run_mode: spec.local.run_mode,
    volume: spec.local.volume,
    local_coin_quantity: spec.local.local_coin_quantity,
    local_card_quantity: spec.local.local_card_quantity,
    card_deduct_yuan: fromDeci(spec.local.card_deduct_deci_yuan),
    card_refund: spec.local.card_refund === 1,
    tier_watts: [
      fromDeci(spec.local.tier_deci_watts[0]),
      fromDeci(spec.local.tier_deci_watts[1]),
      fromDeci(spec.local.tier_deci_watts[2]),
      fromDeci(spec.local.tier_deci_watts[3]),
      fromDeci(spec.local.tier_deci_watts[4]),
    ],
    tier_ratio_percent: [
      spec.local.tier_ratio_percent[0],
      spec.local.tier_ratio_percent[1],
      spec.local.tier_ratio_percent[2],
      spec.local.tier_ratio_percent[3],
      spec.local.tier_ratio_percent[4],
    ],
    stop_when_full: spec.local.stop_when_full === 1,
    float_watts: fromDeci(spec.local.float_deci_watts),
    float_seconds: spec.local.float_seconds,
    remove_seconds: spec.local.remove_seconds,
    password: spec.local.password,
    temp_guard_enabled: tempEnabled,
    temp_guard_celsius: tempEnabled ? tg : 80,
    remove_power_watts: fromDeci(spec.remove_power_deciwatts),
    idle_heartbeat_seconds: spec.idle_heartbeat_seconds,
    charging_heartbeat_seconds: spec.charging_heartbeat_seconds,
  };
}

export function formValuesToSpec(values: DeviceConfigFormValues): DeviceConfigSpec {
  return {
    local: {
      run_mode: Math.trunc(values.run_mode),
      volume: Math.trunc(values.volume),
      local_coin_quantity: Math.trunc(values.local_coin_quantity),
      local_card_quantity: Math.trunc(values.local_card_quantity),
      card_deduct_deci_yuan: toDeci(values.card_deduct_yuan),
      card_refund: values.card_refund ? 1 : 0,
      tier_deci_watts: [
        toDeci(values.tier_watts[0]),
        toDeci(values.tier_watts[1]),
        toDeci(values.tier_watts[2]),
        toDeci(values.tier_watts[3]),
        toDeci(values.tier_watts[4]),
      ],
      tier_ratio_percent: [
        100,
        Math.trunc(values.tier_ratio_percent[1]),
        Math.trunc(values.tier_ratio_percent[2]),
        Math.trunc(values.tier_ratio_percent[3]),
        Math.trunc(values.tier_ratio_percent[4]),
      ],
      stop_when_full: values.stop_when_full ? 1 : 0,
      float_deci_watts: toDeci(values.float_watts),
      float_seconds: Math.trunc(values.float_seconds),
      remove_seconds: Math.trunc(values.remove_seconds),
      password: Math.trunc(values.password),
      temperature_guard: values.temp_guard_enabled ? Math.trunc(values.temp_guard_celsius) : TEMP_GUARD_DISABLED,
    },
    remove_power_deciwatts: toDeci(values.remove_power_watts),
    idle_heartbeat_seconds: Math.trunc(values.idle_heartbeat_seconds),
    charging_heartbeat_seconds: Math.trunc(values.charging_heartbeat_seconds),
  };
}

export type DeviceConfigSectionKey = 'basic' | 'local_consume' | 'tiers' | 'heartbeat';

export interface DeviceConfigValidationError {
  section: DeviceConfigSectionKey;
  message: string;
}

/** 根据是否存在期望配置与实机快照决定表单初始值，避免无期望配置但已有实机快照时用出厂默认值覆盖主板参数。 */
export function resolveInitialDeviceConfigSpec(reply: {
  desired?: DeviceConfigSpec | null;
  defaults?: DeviceConfigSpec | null;
  reported_local?: LocalConfigSpec | null;
  reported_remove_power_deciwatts?: number | null;
}): { spec: DeviceConfigSpec; source: 'desired' | 'reported' | 'defaults' } {
  if (reply.desired) {
    return { spec: reply.desired, source: 'desired' };
  }
  const fallback = reply.defaults ?? createDefaultDeviceConfigSpec();
  if (reply.reported_local) {
    return {
      spec: {
        ...fallback,
        local: reply.reported_local,
        remove_power_deciwatts: reply.reported_remove_power_deciwatts ?? fallback.remove_power_deciwatts,
      },
      source: 'reported',
    };
  }
  return { spec: fallback, source: 'defaults' };
}

export function validateDeviceConfigSpecDetail(spec: DeviceConfigSpec): DeviceConfigValidationError | null {
  const l = spec.local;
  if (!Number.isInteger(l.run_mode) || l.run_mode < 0 || l.run_mode > 4) {
    return { section: 'basic', message: '设备运行模式必须为 0 至 4' };
  }
  if (!Number.isInteger(l.volume) || l.volume < 0 || l.volume > 8) {
    return { section: 'basic', message: '音量必须为 0 至 8 级' };
  }
  if (!Number.isInteger(l.local_coin_quantity) || l.local_coin_quantity < 0 || l.local_coin_quantity > 999) {
    return { section: 'local_consume', message: '投币时间/电量必须为 0 至 999' };
  }
  if (!Number.isInteger(l.local_card_quantity) || l.local_card_quantity < 0 || l.local_card_quantity > 999) {
    return { section: 'local_consume', message: '刷卡时间/电量必须为 0 至 999' };
  }
  if (!Number.isInteger(l.card_deduct_deci_yuan) || l.card_deduct_deci_yuan < 0 || l.card_deduct_deci_yuan > 250) {
    return { section: 'local_consume', message: '刷卡扣费金额必须为 0.0 至 25.0 元（精度 0.1 元）' };
  }
  if (l.card_refund !== 0 && l.card_refund !== 1) {
    return { section: 'local_consume', message: '刷卡退费开关无效' };
  }
  let prev = 0;
  for (let i = 0; i < 5; i += 1) {
    const p = l.tier_deci_watts[i];
    const r = l.tier_ratio_percent[i];
    if (!Number.isInteger(p) || p < 0 || p > 9990) {
      return { section: 'tiers', message: `第 ${i + 1} 档功率必须为 0 至 999.0 W（精度 0.1 W）` };
    }
    if (p !== 0 && p <= prev) {
      return { section: 'tiers', message: `第 ${i + 1} 档非零功率必须严格大于前档功率` };
    }
    if (p !== 0) prev = p;
    if (i === 0 && r !== 100) {
      return { section: 'tiers', message: '第 1 档分档比例固定为 100%' };
    }
    if (p !== 0 && (!Number.isInteger(r) || r < 1 || r > 100)) {
      return { section: 'tiers', message: `第 ${i + 1} 档分档比例必须为 1% 至 100%` };
    }
  }
  if (l.stop_when_full !== 0 && l.stop_when_full !== 1) {
    return { section: 'basic', message: '充满自停开关无效' };
  }
  if (!Number.isInteger(l.float_deci_watts) || l.float_deci_watts < 10 || l.float_deci_watts > 500) {
    return { section: 'basic', message: '浮充功率必须为 1.0 至 50.0 W（精度 0.1 W）' };
  }
  if (!Number.isInteger(l.float_seconds) || l.float_seconds < 120 || l.float_seconds > 10800) {
    return { section: 'basic', message: '浮充时间必须为 120 至 10800 秒' };
  }
  if (!Number.isInteger(l.remove_seconds) || l.remove_seconds < 5 || l.remove_seconds > 3600) {
    return { section: 'basic', message: '拔除检测时间必须为 5 至 3600 秒' };
  }
  if (!Number.isInteger(l.password) || l.password < 0 || l.password > 65535) {
    return { section: 'basic', message: '分体板密码必须为 0 至 65535 整数' };
  }
  if (l.temperature_guard !== TEMP_GUARD_DISABLED && (!Number.isInteger(l.temperature_guard) || l.temperature_guard < 50 || l.temperature_guard > 100)) {
    return { section: 'basic', message: '温度保护值须为关闭或 50 至 100 °C' };
  }
  if (
    !Number.isInteger(spec.remove_power_deciwatts)
    || spec.remove_power_deciwatts < 0
    || spec.remove_power_deciwatts > 9999
    || spec.remove_power_deciwatts === POWER_CONTROL_FAILURE
  ) {
    return { section: 'basic', message: '移除检测功率必须为 0 至 999.9 W（且不可为保留失败值）' };
  }
  if (!Number.isInteger(spec.idle_heartbeat_seconds) || spec.idle_heartbeat_seconds < 10 || spec.idle_heartbeat_seconds > 300) {
    return { section: 'heartbeat', message: '空闲心跳间隔必须为 10 至 300 秒' };
  }
  if (!Number.isInteger(spec.charging_heartbeat_seconds) || spec.charging_heartbeat_seconds < 5 || spec.charging_heartbeat_seconds > 60) {
    return { section: 'heartbeat', message: '充电中心跳间隔必须为 5 至 60 秒' };
  }
  if (spec.charging_heartbeat_seconds > spec.idle_heartbeat_seconds) {
    return { section: 'heartbeat', message: '充电中心跳间隔不应大于空闲心跳间隔' };
  }
  return null;
}

export function validateDeviceConfigSpec(spec: DeviceConfigSpec): string | null {
  return validateDeviceConfigSpecDetail(spec)?.message ?? null;
}

export function validateUpgradeID(upgradeID: string, useNew: boolean, action: RemoteControlAction): string | null {
  const trimmed = upgradeID.trim();
  if (action === 'reset') {
    if (useNew || trimmed !== '') return '远程复位不允许携带升级 ID';
    return null;
  }
  if (!useNew) {
    if (trimmed !== '') return '未启用新升级 ID 时请留空升级标识';
    return null;
  }
  if (trimmed.length === 0 || trimmed.length > 8) {
    return '升级 ID 须为 1 至 8 个字符';
  }
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i);
    if (code < 0x21 || code > 0x7e) {
      return '升级 ID 仅支持可见 ASCII 字符（无空格或中文）';
    }
  }
  return null;
}

export interface DeviceConfigDiffItem {
  key: string;
  label: string;
  desiredText: string;
  reportedText: string;
}

/** 对比管理员当前编辑配置与实机最新上报快照（忽略隐式心跳，仅核对实机读取覆盖字段）。 */
export function computeDeviceConfigDiffs(
  desired: DeviceConfigSpec,
  reportedLocal: LocalConfigSpec | null,
  reportedRemovePowerDeciWatts: number | null,
): DeviceConfigDiffItem[] {
  const diffs: DeviceConfigDiffItem[] = [];
  if (reportedLocal) {
    const d = desired.local;
    const r = reportedLocal;
    const add = (key: string, label: string, desiredText: string, reportedText: string) => {
      if (desiredText !== reportedText) {
        diffs.push({ key, label, desiredText, reportedText });
      }
    };
    add('run_mode', '运行模式', `模式 ${d.run_mode}`, `模式 ${r.run_mode}`);
    add('volume', '音量', `${d.volume}`, `${r.volume}`);
    add('local_coin_quantity', '投币时长/电量', `${d.local_coin_quantity}`, `${r.local_coin_quantity}`);
    add('local_card_quantity', '刷卡时长/电量', `${d.local_card_quantity}`, `${r.local_card_quantity}`);
    add('card_deduct_deci_yuan', '刷卡扣费', `${fromDeci(d.card_deduct_deci_yuan)} 元`, `${fromDeci(r.card_deduct_deci_yuan)} 元`);
    add('card_refund', '刷卡退费', d.card_refund === 1 ? '开启' : '关闭', r.card_refund === 1 ? '开启' : '关闭');
    add('stop_when_full', '充满自停', d.stop_when_full === 1 ? '开启' : '关闭', r.stop_when_full === 1 ? '开启' : '关闭');
    add('float_deci_watts', '浮充功率', `${fromDeci(d.float_deci_watts)} W`, `${fromDeci(r.float_deci_watts)} W`);
    add('float_seconds', '浮充时间', `${d.float_seconds} 秒`, `${r.float_seconds} 秒`);
    add('remove_seconds', '拔除检测时间', `${d.remove_seconds} 秒`, `${r.remove_seconds} 秒`);
    add(
      'temperature_guard',
      '温度保护',
      d.temperature_guard === TEMP_GUARD_DISABLED ? '关闭' : `${d.temperature_guard} °C`,
      r.temperature_guard === TEMP_GUARD_DISABLED ? '关闭' : `${r.temperature_guard} °C`,
    );
    add('password', '分体板密码', d.password === r.password ? '一致' : '不同', d.password === r.password ? '一致' : '与当前输入不同');
    for (let i = 0; i < 5; i += 1) {
      add(
        `tier_${i + 1}`,
        `第 ${i + 1} 档功率/比例`,
        `${fromDeci(d.tier_deci_watts[i])} W / ${d.tier_ratio_percent[i]}%`,
        `${fromDeci(r.tier_deci_watts[i])} W / ${r.tier_ratio_percent[i]}%`,
      );
    }
  }
  if (reportedRemovePowerDeciWatts != null && desired.remove_power_deciwatts !== reportedRemovePowerDeciWatts) {
    diffs.push({
      key: 'remove_power_deciwatts',
      label: '移除检测功率',
      desiredText: `${fromDeci(desired.remove_power_deciwatts)} W`,
      reportedText: `${fromDeci(reportedRemovePowerDeciWatts)} W`,
    });
  }
  return diffs;
}
