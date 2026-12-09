const portStatuses: Record<number, string> = { 0: '空闲', 1: '充电', 3: '输出故障', 4: '粘连' };

export function signalStrengthText(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(value)) return '—';
  return `CSQ ${value}${value === 99 ? '（未知）' : ''}`;
}

export function portStatusText(value: number | null | undefined): string {
  return value == null ? '—' : portStatuses[value] || `未知（${value}）`;
}

export function onlineStatusTag(
  online: boolean | undefined,
  runtimeAvailable: boolean | undefined,
): { label: string; color?: string } {
  if (runtimeAvailable === false) return { label: '暂不可读取' };
  if (online === true) return { label: '在线', color: 'green' };
  return { label: '离线', color: 'default' };
}

export function lastOnlineText(value: string | null | undefined, now = Date.now()): string {
  if (value == null || !value.trim()) return '从未上报';
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp) || !Number.isFinite(now)) return '—';
  const elapsed = now - timestamp;
  if (elapsed < 5 * 60_000) return '刚刚';
  if (elapsed < 60 * 60_000) return `${Math.floor(elapsed / 60_000)} 分钟前`;
  if (elapsed < 24 * 60 * 60_000) return `${Math.floor(elapsed / (60 * 60_000))} 小时前`;
  return `${Math.floor(elapsed / (24 * 60 * 60_000))} 天前`;
}
