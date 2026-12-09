// 统一处理时段边界时间的格式转换与合法性校验。

export const minuteToClock = (minute: number) => {
  const m = Math.max(0, Math.min(1440, Math.round(minute || 0)));
  return `${String(Math.floor(m / 60)).padStart(2, '0')}:${String(m % 60).padStart(2, '0')}`;
};

export const clockToMinute = (value: string): number | undefined => {
  if (typeof value !== 'string' || !/^(?:[01]\d|2[0-3]):[0-5]\d$|^24:00$/.test(value)) return undefined;
  const [hours, minutes] = value.split(':').map(Number);
  return hours * 60 + minutes;
};

// 修改分界只影响相邻两段的覆盖范围，保留其它分界并禁止产生空时段。
export function validatePeriodEndMinute(periods: readonly { end_minute: number }[], at: number, end: number | undefined): string | undefined {
  if (!Number.isInteger(at) || at < 0 || at >= periods.length) return '时段不存在';
  if (end === undefined || !Number.isInteger(end) || end < 1 || end > 1440) {
    return '请输入有效时间（HH:mm），范围为 00:01–24:00';
  }
  const start = at > 0 ? Number(periods[at - 1].end_minute) : 0;
  if (!Number.isInteger(start) || start < 0 || start >= 1440) return '相邻时段时间无效，请先修正';
  if (at === periods.length - 1) return end === 1440 ? undefined : '最后一段结束时间固定为 24:00';
  const next = Number(periods[at + 1].end_minute);
  if (!Number.isInteger(next) || next > 1440 || next <= start) {
    return '相邻时段时间无效，请先修正';
  }
  if (end <= start || end >= next) return `结束时间须晚于 ${minuteToClock(start)}，且早于 ${minuteToClock(next)}`;
  return undefined;
}
