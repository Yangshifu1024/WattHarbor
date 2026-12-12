import { Typography } from 'antd';
import { useState } from 'react';
import { portStatusText } from '../../utils/deviceTelemetry';

export interface MobilePortState {
  port_no: number;
  status_code: number | null;
  status_at: string | null;
}

export interface MobilePortMatrixProps {
  ports?: readonly MobilePortState[] | null;
  runtimeAvailable?: boolean;
}

function portClassName(code: number | null): string {
  if (code == null) return 'wh-mob-port-unknown';
  if (code === 0) return 'wh-mob-port-idle';
  if (code === 1) return 'wh-mob-port-charging';
  if (code === 3) return 'wh-mob-port-fault';
  if (code === 4) return 'wh-mob-port-abnormal';
  return 'wh-mob-port-unknown';
}

/**
 * 替代桌面端 10 列 Hover Tooltip 的移动端 5 列自适应可点击端口状态矩阵。
 * 轻点任意端口块在矩阵下方展开该端口的当前状态与最近上报时间。
 */
export function MobilePortMatrix({ ports, runtimeAvailable = true }: MobilePortMatrixProps) {
  const [selectedPort, setSelectedPort] = useState<number | null>(null);

  if (runtimeAvailable === false) {
    return <Typography.Text type="secondary">端口状态暂不可读取</Typography.Text>;
  }
  if (!ports || ports.length === 0) {
    return <Typography.Text type="secondary">暂无端口状态数据</Typography.Text>;
  }

  const sorted = [...ports].sort((a, b) => a.port_no - b.port_no);
  const current = sorted.find((port) => port.port_no === selectedPort) || null;

  return (
    <div>
      <div className="wh-mob-port-grid" role="group" aria-label="设备端口状态矩阵">
        {sorted.map((port) => {
          const stateText = port.status_code == null ? '未上报' : portStatusText(port.status_code);
          const selected = selectedPort === port.port_no;
          return (
            <button
              key={port.port_no}
              type="button"
              aria-pressed={selected}
              aria-label={`端口 ${port.port_no}：${stateText}`}
              className={`wh-mob-port-cell ${portClassName(port.status_code)}${selected ? ' is-selected' : ''}`}
              onClick={(e) => {
                e.stopPropagation();
                setSelectedPort((prev) => (prev === port.port_no ? null : port.port_no));
              }}
            >
              {port.port_no}
            </button>
          );
        })}
      </div>
      {current && (
        <div className="wh-mob-port-detail wh-mob-tabular">
          端口 {current.port_no}：{current.status_code == null ? '未上报' : portStatusText(current.status_code)}
          {' · '}
          最近上报：{current.status_at ? new Date(current.status_at).toLocaleString() : '—'}
        </div>
      )}
    </div>
  );
}
