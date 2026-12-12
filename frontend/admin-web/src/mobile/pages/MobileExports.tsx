import { DownloadOutlined, PlusOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, Select, Tag, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { apiDownloadBlob, apiGet, apiPost } from '../../api/client';
import { errorText, isAbortError, isFormValidationError } from '../../api/errorMessage';
import { ExportIdRangeFields } from '../../components/ExportIdRangeFields';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { formatTime } from '../../utils/time';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDateRangeField } from '../components/MobileDateRangeField';

const endpoint = '/api/v1/admin/exports';
const exportFormats = ['csv', 'xlsx'] as const;
type ExportFormat = (typeof exportFormats)[number];

interface ExportTask {
  id: number;
  task_no: string;
  resource: string;
  file_format: string;
  status: string;
  requested_by: number;
  row_count: number;
  error_msg: string | null;
  expires_at: string | null;
  created_at: string;
  completed_at: string | null;
}

function normalizeFormats(values: unknown): ExportFormat[] {
  if (!Array.isArray(values)) return [...exportFormats];
  const allowed = values.filter((value): value is ExportFormat => value === 'csv' || value === 'xlsx');
  return allowed.length > 0 ? allowed : [...exportFormats];
}

function selectedFormat(value: unknown): ExportFormat {
  return value === 'xlsx' ? 'xlsx' : 'csv';
}

function formatLabel(format: string): string {
  if (!format || format === 'csv') return 'CSV';
  if (format === 'xlsx') return 'XLSX';
  return format.toUpperCase();
}

const resourceLabel: Record<string, string> = {
  orders: '充电订单',
  stations: '站点',
  devices: '设备',
  bills: '账单',
};
const statusMeta: Record<string, { color: string; label: string }> = {
  pending: { color: 'default', label: '排队中' },
  running: { color: 'processing', label: '执行中' },
  completed: { color: 'green', label: '已完成' },
  failed: { color: 'red', label: '失败' },
  expired: { color: 'default', label: '已过期' },
};

/**
 * 移动端数据导出：
 * 任务状态卡片 + 一键下载 + 底部 Sheet 创建导出（账单日期使用 MobileDateRangeField 替代双月选择器）。
 */
export default function MobileExports() {
  const { message } = App.useApp();
  const { hasPermission } = useAdminSession();
  const canCreate = hasPermission('export.create');

  const [allowed, setAllowed] = useState<string[]>([]);
  const [formats, setFormats] = useState<ExportFormat[]>([...exportFormats]);
  const [resourceStatus, setResourceStatus] = useState<'loading' | 'ready' | 'error'>(canCreate ? 'loading' : 'ready');
  const [resourceError, setResourceError] = useState('');
  const [maxRows, setMaxRows] = useState(0);
  const [creating, setCreating] = useState(false);
  const [saving, setSaving] = useState(false);
  const retryRef = useRef<{ key: string; requestId: string } | null>(null);
  const [form] = Form.useForm();
  const selectedResource = Form.useWatch('resource', form);

  const list = useMobileListPagination<ExportTask>({
    getKey: (item) => item.id,
    errorFallback: '导出记录读取失败',
    deps: [],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<{ items: ExportTask[]; total: number }>(`${endpoint}?page=${page}&page_size=${pageSize}`, undefined, signal),
      [],
    ),
  });

  const loadResources = useCallback(
    async (signal?: AbortSignal) => {
      if (!canCreate) return;
      setResourceStatus('loading');
      try {
        const resources = await apiGet<{ items: string[]; formats?: string[]; max_rows: number }>(
          `${endpoint}/resources`,
          undefined,
          signal,
        );
        if (signal?.aborted) return;
        setResourceStatus('ready');
        setAllowed(resources.items || []);
        setFormats(normalizeFormats(resources.formats));
        setMaxRows(resources.max_rows || 0);
      } catch (cause: unknown) {
        if (isAbortError(cause) || signal?.aborted) return;
        setResourceError(errorText(cause, '导出资源读取失败'));
        setResourceStatus('error');
        setAllowed([]);
        setFormats([...exportFormats]);
        setMaxRows(0);
      }
    },
    [canCreate],
  );

  useEffect(() => {
    if (!canCreate) return;
    const controller = new AbortController();
    void apiGet<{ items: string[]; formats?: string[]; max_rows: number }>(`${endpoint}/resources`, undefined, controller.signal)
      .then((resources) => {
        if (controller.signal.aborted) return;
        setResourceStatus('ready');
        setAllowed(resources.items || []);
        setFormats(normalizeFormats(resources.formats));
        setMaxRows(resources.max_rows || 0);
      })
      .catch((cause: unknown) => {
        if (isAbortError(cause) || controller.signal.aborted) return;
        setResourceError(errorText(cause, '导出资源读取失败'));
        setResourceStatus('error');
        setAllowed([]);
        setFormats([...exportFormats]);
        setMaxRows(0);
      });
    return () => controller.abort();
  }, [canCreate]);

  const createExport = async () => {
    if (saving) return;
    try {
      const values = await form.validateFields();
      setSaving(true);
      const payload = {
        resource: values.resource as string,
        format: selectedFormat(values.format),
        filter:
          values.resource === 'bills'
            ? { from: values.period[0].format('YYYY-MM-DD'), to: values.period[1].format('YYYY-MM-DD') }
            : {
                ...(values.min_id ? { min_id: values.min_id } : {}),
                ...(values.max_id ? { max_id: values.max_id } : {}),
              },
      };
      const key = JSON.stringify(payload);
      if (retryRef.current?.key !== key) retryRef.current = { key, requestId: crypto.randomUUID() };
      const result = await apiPost<{ status: string; row_count: number }>(endpoint, {
        ...payload,
        request_id: retryRef.current.requestId,
      });
      retryRef.current = null;
      if (result?.status === 'completed') message.success(`导出完成，共 ${result.row_count} 行`);
      else message.warning('导出未完成，请刷新查看详情');
      setCreating(false);
      form.resetFields();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '导出失败'));
    } finally {
      setSaving(false);
    }
  };

  const download = async (row: ExportTask) => {
    try {
      const { blob, filename } = await apiDownloadBlob(`${endpoint}/${row.id}/download`);
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = filename || `${row.task_no}.${selectedFormat(row.file_format)}`;
      document.body.appendChild(link);
      link.click();
      link.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e: unknown) {
      message.error(errorText(e, '下载失败'));
    }
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      {!canCreate ? (
        <Alert
          type="info"
          showIcon
          message="当前账号仅可查看导出记录"
          description="创建与下载导出文件需要 export.create 权限，请联系客户管理员开通。"
        />
      ) : resourceStatus === 'error' ? (
        <LoadError title="导出资源读取失败" detail={resourceError} onRetry={() => void loadResources()} />
      ) : resourceStatus === 'ready' && allowed.length === 0 ? (
        <Alert type="warning" showIcon message="当前账号没有任何可导出的资源权限" />
      ) : (
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            导出文件 24 小时后过期
          </Typography.Text>
          <Button
            type="primary"
            icon={<PlusOutlined />}
            disabled={!canCreate || resourceStatus !== 'ready' || allowed.length === 0}
            style={{ minHeight: 44 }}
            onClick={() => setCreating(true)}
          >
            创建导出
          </Button>
        </div>
      )}

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="导出记录加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => {
          void list.refresh();
          void loadResources();
        }}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={<MobileCopyText text={row.task_no} label="任务号" />}
            status={<Tag color={statusMeta[row.status]?.color}>{statusMeta[row.status]?.label || row.status}</Tag>}
            fields={[
              { label: '资源类型', value: resourceLabel[row.resource] || row.resource },
              { label: '格式 / 行数', value: `${formatLabel(row.file_format)} · ${row.row_count} 行`, tabular: true },
              ...(row.error_msg ? [{ label: '错误说明', value: row.error_msg, fullWidth: true }] : []),
            ]}
            footerLeft={`过期：${formatTime(row.expires_at)}`}
            actions={
              row.status === 'completed' && canCreate ? (
                <Button size="small" type="primary" icon={<DownloadOutlined />} onClick={() => void download(row)}>
                  下载
                </Button>
              ) : undefined
            }
          />
        )}
      />

      <BottomSheet
        open={creating}
        onClose={() => !saving && setCreating(false)}
        title="创建导出任务"
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setCreating(false)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void createExport()}>
              开始导出
            </Button>
          </>
        }
      >
        <Form form={form} layout="vertical" preserve={false} disabled={saving}>
          <Form.Item name="resource" label="导出资源" rules={[{ required: true, message: '请选择资源' }]}>
            <Select
              onChange={() => form.setFieldsValue({ min_id: undefined, max_id: undefined })}
              options={allowed.map((v) => ({ value: v, label: resourceLabel[v] || v }))}
            />
          </Form.Item>
          <Form.Item name="format" label="文件格式" initialValue="csv" rules={[{ required: true, message: '请选择格式' }]}>
            <Select options={formats.map((v) => ({ value: v, label: formatLabel(v) }))} />
          </Form.Item>
          {selectedResource && selectedResource !== 'bills' && (
            <>
              <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
                区间按导出文件中的「记录 ID」过滤{selectedResource === 'devices' ? '（与设备号不同）' : ''}。
              </Typography.Paragraph>
              <ExportIdRangeFields />
            </>
          )}
          {selectedResource === 'bills' && (
            <Form.Item
              name="period"
              label="账单日期（最多 31 天）"
              rules={[
                { required: true, message: '请选择账单日期范围' },
                {
                  validator: async (_, period) => {
                    if (!period?.[0] || !period?.[1]) throw Error('请选择完整日期范围');
                    const days = period[1].startOf('day').diff(period[0].startOf('day'), 'day');
                    if (days < 0 || days > 30) throw Error('日期范围最多包含 31 天，结束日期不能早于开始日期');
                  },
                },
              ]}
            >
              <MobileDateRangeField includeAll={false} />
            </Form.Item>
          )}
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            单次最多导出 {maxRows || 50000} 行。
          </Typography.Text>
        </Form>
      </BottomSheet>
    </div>
  );
}
