import { Button, Descriptions, Form, Select, Tag, Typography } from 'antd';
import type { Dayjs } from 'dayjs';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { apiGet } from '../../api/client';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDateRangeField } from '../components/MobileDateRangeField';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

const auditModules: Record<string, string> = {
  auth: '认证',
  admin_user: '管理员',
  station: '站点',
  device: '设备',
  device_import: '设备导入',
  vendor: '厂商',
  announcement: '公告',
  feedback: '反馈',
  device_fault_report: '设备报修',
  coupon: '优惠券',
  coupon_activity: '营销活动',
  refund: '退款',
  invoice: '发票',
  billing: '账单',
  payment: '支付',
  wallet_risk: '钱包风控',
  export_task: '导出',
  alert: '告警',
  diagnostics: '诊断',
  pricing_template: '计价模板',
  pricing_rule: '计价规则',
  meter_review: '计量复核',
  manual_settlement: '人工结算',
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

const ACTOR_SEARCH_DELAY_MS = 300;

function formatSnapshotJson(raw: string | null): string {
  if (!raw) return '—';
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

/**
 * 移动端审计日志：
 * 操作人防抖搜索 + 模块快筛 + 移动日期筛选 + 倒序日志卡片 + 全屏等宽折行 JSON 快照对比。
 */
export default function MobileAuditLogs() {
  const [actorInput, setActorInput] = useState('');
  const [actor, setActor] = useState('');
  const [module, setModule] = useState('');
  const [range, setRange] = useState<[Dayjs, Dayjs] | undefined>(undefined);
  const [filterOpen, setFilterOpen] = useState(false);
  const [detail, setDetail] = useState<AuditRow | null>(null);
  const [filterForm] = Form.useForm<{ module?: string; range?: [Dayjs, Dayjs] }>();
  const actorQueryRef = useRef('');

  useEffect(() => {
    const timer = window.setTimeout(() => {
      const next = actorInput.trim();
      if (actorQueryRef.current !== next) {
        actorQueryRef.current = next;
        setActor(next);
      }
    }, ACTOR_SEARCH_DELAY_MS);
    return () => window.clearTimeout(timer);
  }, [actorInput]);

  const list = useMobileListPagination<AuditRow>({
    getKey: (item) => item.id,
    errorFallback: '审计日志读取失败',
    deps: [module, actor, range],
    fetchPage: useCallback(
      (page, pageSize, signal) => {
        const params = new URLSearchParams({ page: String(page), page_size: String(pageSize) });
        if (module) params.set('module', module);
        if (actor) params.set('actor', actor);
        if (range?.[0] && range?.[1]) {
          params.set('from', range[0].startOf('day').toISOString());
          params.set('to', range[1].endOf('day').toISOString());
        }
        return apiGet<{ items: AuditRow[]; total: number }>(`/api/v1/admin/audit-logs?${params}`, undefined, signal);
      },
      [module, actor, range],
    ),
  });

  const advCount = useMemo(() => Number(Boolean(module)) + Number(Boolean(range)), [module, range]);

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={actorInput}
        searchPlaceholder="按操作人姓名筛选"
        searchAriaLabel="操作人"
        onSearchChange={setActorInput}
        onSearchSubmit={(val) => {
          const next = val.trim();
          actorQueryRef.current = next;
          setActor(next);
        }}
        filterCount={advCount}
        onOpenFilter={() => {
          filterForm.setFieldsValue({ module: module || undefined, range });
          setFilterOpen(true);
        }}
        pills={[
          { value: '', label: '全部模块' },
          { value: 'refund', label: '退款' },
          { value: 'invoice', label: '发票' },
          { value: 'wallet_risk', label: '钱包风控' },
          { value: 'device', label: '设备' },
          { value: 'admin_user', label: '管理员' },
        ]}
        activePill={module}
        onPillChange={setModule}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="审计日志加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            onClick={() => setDetail(row)}
            title={`${row.actor_name} · ${row.action}`}
            status={<Tag>{auditModules[row.module] || row.module}</Tag>}
            fields={[
              {
                label: '目标对象',
                value: row.target_type ? `${row.target_type}#${row.target_id ?? '—'}` : '—',
                fullWidth: true,
              },
              { label: '来源 IP', value: row.client_ip || '—', tabular: true },
              { label: '请求 ID', value: row.request_id || '—', tabular: true },
            ]}
            footerLeft={new Date(row.created_at).toLocaleString()}
            actions={
              <Button size="small" type="primary" ghost onClick={() => setDetail(row)}>
                快照对比
              </Button>
            }
          />
        )}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="审计日志筛选"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setModule('');
                setRange(undefined);
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={() => {
                const values = filterForm.getFieldsValue();
                setModule(values.module || '');
                setRange(values.range);
                setFilterOpen(false);
              }}
            >
              应用筛选
            </Button>
          </>
        }
      >
        <Form form={filterForm} layout="vertical">
          <Form.Item name="module" label="业务模块">
            <Select
              allowClear
              showSearch
              optionFilterProp="label"
              placeholder="全部模块"
              options={Object.entries(auditModules).map(([value, name]) => ({ value, label: `${name} (${value})` }))}
            />
          </Form.Item>
          <Form.Item name="range" label="日期范围">
            <MobileDateRangeField />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileDetailView
        open={detail !== null}
        onBack={() => setDetail(null)}
        backLabel="返回日志"
        title="审计快照对比"
      >
        {detail && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <div className="wh-mob-card">
              <Descriptions
                size="small"
                column={1}
                bordered
                items={[
                  { key: 't', label: '时间', children: new Date(detail.created_at).toLocaleString() },
                  { key: 'a', label: '操作人', children: `${detail.actor_name}（#${detail.actor_id}）` },
                  { key: 'm', label: '模块 / 动作', children: `${auditModules[detail.module] || detail.module} · ${detail.action}` },
                  {
                    key: 'tt',
                    label: '对象',
                    children: detail.target_type ? `${detail.target_type}#${detail.target_id ?? '—'}` : '—',
                  },
                  { key: 'ip', label: '来源 IP', children: detail.client_ip || '—' },
                  { key: 'rq', label: '请求 ID', children: <MobileCopyText text={detail.request_id} label="请求 ID" /> },
                ]}
              />
            </div>

            <div className="wh-mob-card">
              <Typography.Text strong style={{ display: 'block', marginBottom: 8 }}>
                操作前快照
              </Typography.Text>
              <pre className="wh-mob-json-pre">{formatSnapshotJson(detail.before_json)}</pre>
            </div>

            <div className="wh-mob-card">
              <Typography.Text strong style={{ display: 'block', marginBottom: 8 }}>
                操作后快照
              </Typography.Text>
              <pre className="wh-mob-json-pre">{formatSnapshotJson(detail.after_json)}</pre>
            </div>
          </div>
        )}
      </MobileDetailView>
    </div>
  );
}
