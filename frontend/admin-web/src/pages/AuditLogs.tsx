import { useEffect, useRef, useState } from 'react';
import type { Dayjs } from 'dayjs';
import { Table, Typography, Tag, Space, Button, Input, Select, DatePicker, Drawer, Descriptions } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { apiGet } from '../api/client';
import { isAbortError } from '../api/errorMessage';
import { LoadError } from '../components/LoadError';
import { DEFAULT_PAGE_SIZE, TABLE_PAGINATION } from '../utils/tablePagination';

const { Text, Paragraph } = Typography;

const auditModules: Record<string, string> = {
  auth: '认证', admin_user: '管理员', station: '站点', device: '设备', device_import: '设备导入',
  vendor: '厂商', announcement: '公告', feedback: '反馈', device_fault_report: '设备报修',
  coupon: '优惠券', coupon_activity: '营销活动', refund: '退款', invoice: '发票', billing: '账单',
  payment: '支付', wallet_risk: '钱包风控', export_task: '导出', alert: '告警', diagnostics: '诊断',
  pricing_template: '计价模板', pricing_rule: '计价规则', meter_review: '计量复核', manual_settlement: '人工结算',
};

interface AuditRow {
  id: number;
  actor_id: number;
  actor_name: string;
  module: string;
  action: string;
  target_type: string | null;
  target_id: string | null;
  request_id: string | null;
  client_ip: string | null;
  before_json: string | null;
  after_json: string | null;
  created_at: string;
}

/** 操作人关键字提交前的等待。与页码重置放在同一次更新里，避免旧页码的响应覆盖新条件。 */
const ACTOR_SEARCH_DELAY_MS = 300;

// 审计日志记录资金、优惠券、设备和权限变更；查看日志与执行变更使用不同权限。
export default function AuditLogsPage() {
  const [rows, setRows] = useState<AuditRow[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(DEFAULT_PAGE_SIZE);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [module, setModule] = useState('');
  const [actorInput, setActorInput] = useState('');
  const [actor, setActor] = useState('');
  const [range, setRange] = useState<[Dayjs | null, Dayjs | null] | null>(null);
  const [detail, setDetail] = useState<AuditRow | null>(null);
  const [reload, setReload] = useState(0);
  const actorQuery = useRef('');

  const commitActor = (raw: string) => {
    const next = raw.trim();
    if (actorQuery.current === next) return;
    actorQuery.current = next;
    setActor(next);
    setPage(1);
  };

  useEffect(() => {
    const timer = window.setTimeout(() => commitActor(actorInput), ACTOR_SEARCH_DELAY_MS);
    return () => window.clearTimeout(timer);
  }, [actorInput]);

  useEffect(() => {
    const controller = new AbortController();
    let active = true;
    setLoading(true);
    setError('');
    const params = new URLSearchParams({ page: String(page), page_size: String(pageSize) });
    if (module) params.set('module', module);
    if (actor) params.set('actor', actor);
    if (range?.[0] && range?.[1]) {
      params.set('from', range[0].startOf('day').toISOString());
      params.set('to', range[1].endOf('day').toISOString());
    }
    apiGet<{ items: AuditRow[]; total: number }>(`/api/v1/admin/audit-logs?${params}`, undefined, controller.signal)
      .then((data) => {
        if (!active) return;
        setRows(data?.items || []);
        setTotal(data?.total || 0);
      })
      .catch((cause: unknown) => {
        if (!active || isAbortError(cause)) return;
        setError(cause instanceof Error && cause.message ? cause.message : '审计日志读取失败');
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
      controller.abort();
    };
  }, [page, pageSize, module, actor, range, reload]);

  const renderJSON = (raw: string | null) => {
    if (!raw) return '—';
    try { return JSON.stringify(JSON.parse(raw), null, 2); } catch { return raw; }
  };

  return (
    <div className="page-container">
      <Space style={{ marginBottom: 12 }} wrap>
        <Button icon={<ReloadOutlined />} onClick={() => setReload((value) => value + 1)} loading={loading}>刷新</Button>
        <Input aria-label="操作人" placeholder="按操作人筛选" style={{ width: 200 }} maxLength={64}
          value={actorInput} onChange={(e) => setActorInput(e.target.value)}
          onPressEnter={() => commitActor(actorInput)} allowClear />
        <Select aria-label="模块" placeholder="全部模块" style={{ width: 160 }} value={module || undefined}
          onChange={v => { setModule(v || ''); setPage(1); }}
          showSearch optionFilterProp="label"
          options={Object.entries(auditModules).map(([value, name]) => ({ value, label: `${name} (${value})` }))} allowClear />
        <DatePicker.RangePicker onChange={v => { setRange(v); setPage(1); }} />
      </Space>
      {error && <LoadError title="审计日志加载失败" detail={error} onRetry={() => setReload((value) => value + 1)} />}
      <Paragraph type="secondary">
        记录只追加不可修改。退款、发票复核、钱包风险审核等资金与风控操作，以及账号权限变更，均在此留痕，可按操作前后快照核对。
      </Paragraph>
      <Table<AuditRow> size="middle" rowKey="id" loading={loading} dataSource={rows} scroll={{ x: 1000 }}
        pagination={{ ...TABLE_PAGINATION, current: page, pageSize, total, onChange: (p, s) => { setPage(s === pageSize ? p : 1); setPageSize(s); } }}
        columns={[
          { title: '时间', dataIndex: 'created_at', width: 200, render: (v: string) => new Date(v).toLocaleString() },
          { title: '操作人', dataIndex: 'actor_name', width: 120 },
          { title: '模块', dataIndex: 'module', width: 130, render: (v: string) => <Tag>{v}</Tag> },
          { title: '动作', dataIndex: 'action', width: 120 },
          { title: '对象', key: 'target', width: 200,
            render: (_: unknown, r: AuditRow) => r.target_type ? `${r.target_type}#${r.target_id ?? '—'}` : '—' },
          { title: '来源 IP', dataIndex: 'client_ip', width: 130, render: (v: string | null) => v || '—' },
          { title: '操作', key: 'actions', width: 90, render: (_: unknown, r: AuditRow) =>
            <Button size="small" onClick={() => setDetail(r)}>详情</Button> },
        ]} />
      <Drawer title="审计详情" width={720} open={detail !== null} onClose={() => setDetail(null)}>
        {detail && <Space direction="vertical" style={{ width: '100%' }}>
          <Descriptions size="small" column={2} bordered items={[
            { key: 't', label: '时间', children: new Date(detail.created_at).toLocaleString() },
            { key: 'a', label: '操作人', children: `${detail.actor_name}（#${detail.actor_id}）` },
            { key: 'm', label: '模块', children: detail.module },
            { key: 'ac', label: '动作', children: detail.action },
            { key: 'tt', label: '对象', children: detail.target_type ? `${detail.target_type}#${detail.target_id ?? '—'}` : '—' },
            { key: 'ip', label: '来源 IP', children: detail.client_ip || '—' },
            { key: 'rq', label: '请求 ID', span: 2, children: detail.request_id || '—' },
          ]} />
          <Text strong>操作前</Text>
          <pre style={{ maxHeight: 260, overflow: 'auto', background: 'var(--admin-surface-subtle)', color: 'var(--admin-text-primary)', border: '1px solid var(--admin-border-subtle)', borderRadius: 6, padding: 12, fontSize: 12 }}>
            {renderJSON(detail.before_json)}</pre>
          <Text strong>操作后</Text>
          <pre style={{ maxHeight: 260, overflow: 'auto', background: 'var(--admin-surface-subtle)', color: 'var(--admin-text-primary)', border: '1px solid var(--admin-border-subtle)', borderRadius: 6, padding: 12, fontSize: 12 }}>
            {renderJSON(detail.after_json)}</pre>
        </Space>}
      </Drawer>
    </div>
  );
}
