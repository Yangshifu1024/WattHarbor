export interface CurvePoint {
  at: number;
  value: number;
}

// 根据服务端采样间隔计算曲线相邻有效点的最大断线阈值（毫秒）。
export function curveMaxGapMs(samplingIntervalSeconds?: number): number {
  const sec = Number(samplingIntervalSeconds);
  if (Number.isFinite(sec) && sec > 0) {
    return Math.max(180000, Math.round(sec * 1000 * 2.5));
  }
  return 180000;
}

// 曲线仅接受有时间和数值的采样；null、缺失和非法时间不转换为零，超过 maxGapMs 时断开线段。
export function powerSegments(series: any[], maxGapMs = 180000): CurvePoint[][] {
  const limit = Number.isFinite(maxGapMs) && maxGapMs > 0 ? maxGapMs : 180000;
  const groups: CurvePoint[][] = [];
  let group: CurvePoint[] = [];
  let last: number | null = null;
  for (const point of series || []) {
    const at = Date.parse(point?.ts ?? point?.bucket_start);
    const value = point?.power_w ?? point?.power_w_avg;
    const numeric = value !== null && value !== undefined && value !== '' ? Number(value) : NaN;
    if (!Number.isFinite(at) || !Number.isFinite(numeric) || numeric < 0) {
      if (group.length) groups.push(group);
      group = [];
      last = null;
      continue;
    }
    if (last !== null && (at <= last || at - last > limit)) {
      if (group.length) groups.push(group);
      group = [];
    }
    group.push({ at, value: numeric });
    last = at;
  }
  if (group.length) groups.push(group);
  return groups;
}
