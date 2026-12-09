import { useEffect, useMemo, useRef, useState } from 'react';
import { curveMaxGapMs, powerSegments } from '../utils/curve';

/**
 * 原生 Canvas 功率曲线组件。
 * 仅使用真实功率采样绘制折线与采样点；缺失值与超阈值空档断开，不补零。
 */
export function PowerCurve({
  series,
  hideUnit = false,
  samplingIntervalSeconds,
}: {
  series: any[];
  hideUnit?: boolean;
  samplingIntervalSeconds?: number;
}) {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const [drawError, setDrawError] = useState(false);
  const maxGapMs = curveMaxGapMs(samplingIntervalSeconds);
  const groups = useMemo(() => powerSegments(series, maxGapMs), [series, maxGapMs]);
  const points = useMemo(() => groups.flat(), [groups]);
  const width = typeof window !== 'undefined' ? Math.max(160, Math.min(640, window.innerWidth - 64)) : 300;
  const height = 150;

  useEffect(() => {
    if (!points.length) return;
    const canvas = canvasRef.current;
    if (!canvas) return;
    try {
      setDrawError(false);
      const ctx = canvas.getContext('2d');
      if (!ctx) {
        setDrawError(true);
        return;
      }
      const left = 34;
      const right = width - 12;
      const top = 16;
      const bottom = height - 24;
      const first = Math.min(...points.map((p) => p.at));
      const last = Math.max(...points.map((p) => p.at));
      const max = Math.max(1, ...points.map((p) => p.value)) * 1.15;
      const x = (at: number) => left + (last === first ? 0.5 : (at - first) / (last - first)) * (right - left);
      const y = (value: number) => bottom - (value / max) * (bottom - top);

      ctx.clearRect(0, 0, width, height);
      ctx.font = '10px sans-serif';
      for (let i = 0; i < 3; i++) {
        const v = (max * i) / 2;
        ctx.strokeStyle = '#e7eee9';
        ctx.lineWidth = 1;
        ctx.beginPath();
        ctx.moveTo(left, y(v));
        ctx.lineTo(right, y(v));
        ctx.stroke();
        ctx.fillStyle = '#718078';
        ctx.fillText(String(Math.round(v)), 0, y(v) + 3);
      }
      ctx.strokeStyle = '#168665';
      ctx.lineWidth = 2;
      for (const group of groups) {
        ctx.beginPath();
        group.forEach((p, i) => (i ? ctx.lineTo(x(p.at), y(p.value)) : ctx.moveTo(x(p.at), y(p.value))));
        ctx.stroke();
        for (const p of group) {
          ctx.beginPath();
          ctx.fillStyle = '#168665';
          ctx.arc(x(p.at), y(p.value), 2, 0, Math.PI * 2);
          ctx.fill();
        }
      }
      ctx.fillStyle = '#718078';
      const crossDay = last - first >= 86400000;
      const time = (at: number) =>
        crossDay
          ? new Date(at).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
          : new Date(at).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
      ctx.fillText(time(first), left, height - 6);
      if (last !== first) {
        const endOffset = crossDay ? 72 : 34;
        ctx.fillText(time(last), Math.max(left + 56, right - endOffset), height - 6);
      }
    } catch {
      setDrawError(true);
    }
  }, [groups, points, width, height]);

  return (
    <div>
      {points.length ? (
        <>
          <span className="text-secondary">功率{hideUnit ? '' : '（W）'}</span>
          {drawError && <span className="text-secondary">曲线暂时无法绘制，请刷新重试</span>}
          <canvas
            ref={canvasRef}
            width={width}
            height={height}
            style={{ width: `${width}px`, height: `${height}px`, maxWidth: '100%', display: 'block' }}
          />
        </>
      ) : (
        <div className="text-secondary">暂无可绘制的功率采样</div>
      )}
    </div>
  );
}
