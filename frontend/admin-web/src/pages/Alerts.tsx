import { useTablePagination } from '../utils/tablePagination';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Table, Tag, Space, Button, App, Select, Input } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { ackAlert, listAlerts, type AlertItem as Alert } from '../api/alerts';
import { isAbortError } from '../api/errorMessage';
import { formatTime } from '../utils/time';
import { LoadError } from '../components/LoadError';

const sevColor: Record<string, string> = {
  warning: 'gold', critical: 'orange', fatal: 'red',
};
const severityLabel: Record<string, string> = { warning: '警告', critical: '严重', fatal: '致命' };
const statusLabel: Record<string, string> = { active: '待处理', acknowledged: '已确认', resolved: '已恢复', auto_resolved: '自动恢复' };
const metricLabel: Record<string, string> = {
  smoke: '烟雾告警', high_temperature: '高温告警', device_fault: '设备故障', device_offline: '设备离线',
  voltage_v: '电压', current_a: '电流', temperature_c: '温度', battery_soc: '电池电量', power_w: '功率', meter_kwh: '累计电量',
};
const displayMetric = (metric: string) => metricLabel[metric] || (metric.startsWith('port_fault_') ? `端口 ${metric.slice('port_fault_'.length)} 故障` : metric);

export default function AlertsPage() {
  const [data, setData] = useState<Alert[]>([]);
  const [total, setTotal] = useState(0);
  const { pagination, tablePagination, setPagination } = useTablePagination();
  const [status, setStatus] = useState<string>('');
  const [severity, setSeverity] = useState<string>('');
  const [deviceInput, setDeviceInput] = useState('');
  const [deviceID, setDeviceID] = useState('');
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const { message } = App.useApp();
  const controllerRef = useRef<AbortController | null>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const result = await listAlerts(
        {
          page: pagination.page,
          page_size: pagination.page_size,
          ...(status ? { status } : {}),
          ...(severity ? { severity } : {}),
          ...(deviceID ? { device_id: deviceID } : {}),
        },
        signal,
      );
      if (signal?.aborted) return;
      setData(result?.items || []);
      setTotal(result?.total || 0);
      setLoadError(null);
    } catch (e: unknown) {
      if (isAbortError(e) || signal?.aborted) return;
      setData([]);
      setTotal(0);
      setLoadError(e instanceof Error ? e.message : '告警列表读取失败');
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [pagination, status, severity, deviceID]);

  useEffect(() => {
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    void load(controller.signal);
    return () => controller.abort();
  }, [load, reload]);

  const onAck = async (id: number) => {
    try {
      await ackAlert(id);
      message.success('已确认告警');
      setReload((n) => n + 1);
    } catch (e: unknown) {
      message.error(e instanceof Error ? e.message : '失败');
    }
  };

  return (
    <div className="page-container">
      <Space style={{ marginBottom: 12 }} wrap>
        <Select
          allowClear
          placeholder="全部状态"
          style={{ width: 130 }}
          value={status || undefined}
          onChange={(v) => { setStatus(v || ''); setPagination((p) => ({ ...p, page: 1 })); }}
          options={Object.entries(statusLabel).map(([value, label]) => ({ value, label }))}
        />
        <Select
          allowClear
          placeholder="全部级别"
          style={{ width: 120 }}
          value={severity || undefined}
          onChange={(v) => { setSeverity(v || ''); setPagination((p) => ({ ...p, page: 1 })); }}
          options={Object.entries(severityLabel).map(([value, label]) => ({ value, label }))}
        />
        <Input.Search
          allowClear
          placeholder="按设备编号搜索"
          style={{ width: 220 }}
          maxLength={64}
          value={deviceInput}
          onChange={(e) => {
            const val = e.target.value;
            setDeviceInput(val);
            if (!val) { setDeviceID(''); setPagination((p) => ({ ...p, page: 1 })); }
          }}
          onSearch={(val) => { setDeviceID(val.trim()); setPagination((p) => ({ ...p, page: 1 })); }}
        />
        <Button icon={<ReloadOutlined />} onClick={() => setReload((n) => n + 1)} loading={loading}>刷新</Button>
      </Space>
      {loadError && <LoadError title="告警列表加载失败" detail={loadError} onRetry={() => setReload((n) => n + 1)} />}
      <Table
        pagination={{ ...tablePagination, total, showTotal: (t) => `共 ${t} 条` }}
        size="middle"
        rowKey="id"
        loading={loading}
        dataSource={data}
        columns={[
          { title: '设备', dataIndex: 'device_id', width: 200 },
          { title: '严重度', dataIndex: 'severity', width: 100,
            render: (s: string) => <Tag color={sevColor[s] || 'default'}>{severityLabel[s] || s}</Tag> },
          { title: '指标', dataIndex: 'metric', width: 140, render: displayMetric },
          { title: '状态', dataIndex: 'status', width: 120, render: (value: string) => statusLabel[value] || value },
          { title: '时间', dataIndex: 'created_at', width: 180, render: formatTime },
          { title: '操作', width: 120,
            render: (_: unknown, r: Alert) => r.status === 'active' ? (
              <Button size="small" onClick={() => onAck(r.id)}>确认</Button>
            ) : <span style={{ color: 'var(--admin-text-tertiary)' }}>已处理</span> },
        ]}
      />
    </div>
  );
}
