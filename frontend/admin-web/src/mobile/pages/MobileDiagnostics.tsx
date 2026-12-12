import { ReloadOutlined } from '@ant-design/icons';
import { Alert, Button, Collapse, Skeleton, Tag } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { apiGet } from '../../api/client';
import { isAbortError } from '../../api/errorMessage';
import { LoadError } from '../../components/LoadError';
import { MobileCard } from '../components/MobileCardList';

interface Scanner {
  state: 'running' | 'failed' | 'ok';
  started_at: string;
  last_success: string | null;
  duration_ms: number;
}

interface Queue {
  count: number;
  oldest_at: string | null;
}

interface Diagnostics {
  scanners: Record<string, Scanner>;
  queues: Record<string, Queue>;
  unavailable: string[];
}

const statuses = {
  running: { color: 'processing', label: '执行中' },
  ok: { color: 'success', label: '成功' },
  failed: { color: 'error', label: '失败' },
};

const queueNames: Record<string, string> = {
  domain_events_pending: '待发布业务事件',
  domain_events_failed: '发布失败业务事件',
  billing_pending: '待处理计费任务',
  charging_over_2h: '充电超过两小时的订单',
  exports_processing: '正在处理的导出任务',
  start_commands_sent: '待确认启动命令',
  stop_commands_unacked: '待确认停止命令',
};

const formatTime = (value: string | null) => (value ? new Date(value).toLocaleString() : '—');

/**
 * 移动端系统运行诊断：
 * 运行健康摘要卡片 + 后台扫描器与积压队列折叠卡片流。
 */
export default function MobileDiagnostics() {
  const [data, setData] = useState<Diagnostics>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    setLoading(true);
    setError('');
    try {
      const next = await apiGet<Diagnostics>('/api/v1/admin/diagnostics', undefined, controller.signal);
      if (current !== generation.current || controller.signal.aborted) return;
      setData(next);
    } catch (err) {
      if (isAbortError(err) || controller.signal.aborted || current !== generation.current) return;
      setData(undefined);
      setError(err instanceof Error ? err.message : '诊断读取失败');
    } finally {
      if (current === generation.current && !controller.signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    void apiGet<Diagnostics>('/api/v1/admin/diagnostics', undefined, controller.signal)
      .then((next) => {
        if (current !== generation.current || controller.signal.aborted) return;
        setData(next);
        setError('');
        setLoading(false);
      })
      .catch((err) => {
        if (isAbortError(err) || controller.signal.aborted || current !== generation.current) return;
        setData(undefined);
        setError(err instanceof Error ? err.message : '诊断读取失败');
        setLoading(false);
      });
    return () => {
      generation.current += 1;
      controller.abort();
    };
  }, []);

  const scanners = Object.entries(data?.scanners ?? {})
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([name, status]) => ({ name, ...status }));
  const queues = Object.entries(data?.queues ?? {}).map(([name, queue]) => ({ name, ...queue }));
  const failedScanners = scanners.filter((s) => s.state === 'failed').length;
  const totalQueued = queues.reduce((sum, q) => sum + (q.count || 0), 0);

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      <div className="wh-mob-list-meta" style={{ marginBottom: 0 }}>
        <span>系统后台任务与积压监控</span>
        <Button type="text" size="small" icon={<ReloadOutlined />} loading={loading} onClick={() => void load()}>
          刷新
        </Button>
      </div>

      {error && <LoadError title="运行诊断加载失败" detail={error} onRetry={() => void load()} />}
      {Boolean(data?.unavailable?.length) && (
        <Alert
          showIcon
          type="warning"
          message="部分诊断暂不可用"
          description={data?.unavailable.map((name) => queueNames[name] ?? name).join('、')}
        />
      )}

      {loading && !data ? (
        <div className="wh-mob-card">
          <Skeleton active paragraph={{ rows: 4 }} />
        </div>
      ) : (
        <>
          <div className="wh-mob-kpi-grid">
            <div className="wh-mob-kpi-box">
              <div style={{ fontSize: 11, color: 'var(--admin-text-tertiary)' }}>异常扫描器</div>
              <div
                style={{ fontSize: 20, fontWeight: 700, color: failedScanners > 0 ? 'var(--admin-error)' : 'var(--admin-tag-green)' }}
                className="wh-mob-tabular"
              >
                {failedScanners} / {scanners.length}
              </div>
            </div>
            <div className="wh-mob-kpi-box">
              <div style={{ fontSize: 11, color: 'var(--admin-text-tertiary)' }}>队列待处理总数</div>
              <div style={{ fontSize: 20, fontWeight: 700 }} className="wh-mob-tabular">
                {totalQueued}
              </div>
            </div>
          </div>

          <Collapse
            defaultActiveKey={['scanners', 'queues']}
            items={[
              {
                key: 'scanners',
                label: `后台任务扫描器（${scanners.length}）`,
                children: (
                  <div className="wh-mob-card-stack">
                    {scanners.map((row) => (
                      <MobileCard
                        key={row.name}
                        title={row.name}
                        status={<Tag color={statuses[row.state].color}>{statuses[row.state].label}</Tag>}
                        fields={[
                          { label: '最近开始', value: formatTime(row.started_at), tabular: true },
                          { label: '最近成功', value: formatTime(row.last_success), tabular: true },
                          {
                            label: '执行耗时',
                            value: row.state === 'running' ? '执行中' : `${row.duration_ms} ms`,
                            tabular: true,
                          },
                        ]}
                      />
                    ))}
                  </div>
                ),
              },
              {
                key: 'queues',
                label: `待处理队列明细（${queues.length}）`,
                children: (
                  <div className="wh-mob-card-stack">
                    {queues.map((row) => (
                      <MobileCard
                        key={row.name}
                        title={queueNames[row.name] ?? row.name}
                        status={<Tag color={row.count > 0 ? 'orange' : 'green'}>{row.count} 条</Tag>}
                        fields={[
                          { label: '最早滞留时间', value: formatTime(row.oldest_at), fullWidth: true, tabular: true },
                        ]}
                      />
                    ))}
                  </div>
                ),
              },
            ]}
          />
        </>
      )}
    </div>
  );
}
