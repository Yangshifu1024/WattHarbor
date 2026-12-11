import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, DatePicker, Form, Modal, Select, Space, Table, Tag, Typography } from 'antd';
import { DownloadOutlined, ReloadOutlined } from '@ant-design/icons';
import { apiDownloadBlob, apiGet, apiPost } from '../api/client';
import { errorText, isAbortError, isFormValidationError } from '../api/errorMessage';
import { useAdminSession } from '../context/AdminSessionContext';
import { formatTime } from '../utils/time';
import { LoadError } from '../components/LoadError';
import { useTablePagination } from '../utils/tablePagination';

import { ExportIdRangeFields } from '../components/ExportIdRangeFields';

const { Text, Paragraph } = Typography;
const endpoint = '/api/v1/admin/exports';
const exportFormats = ['csv', 'xlsx'] as const;
type ExportFormat = (typeof exportFormats)[number];

/** 导出任务列表项，字段与 export_task 公开投影一致。
 * id 为任务主键。task_no 是任务号，也是下载文件名的主干。
 * resource 为 orders、stations、devices 或 bills。file_format 为 csv 或 xlsx，空值按 csv 处理。
 * status 为 pending、running、completed、failed 或 expired。requested_by 为创建人管理员 ID。
 * row_count 为导出行数。error_msg 无错误时为 null。
 * expires_at、created_at、completed_at 为 RFC3339 时间；未设过期或尚未完成时对应字段为 null。
 */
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

/** normalizeFormats 只保留后端资源入口声明且本页支持的 csv、xlsx。缺省或空列表时两种都可选。 */
function normalizeFormats(values: unknown): ExportFormat[] {
  if (!Array.isArray(values)) return [...exportFormats];
  const allowed = values.filter((value): value is ExportFormat => value === 'csv' || value === 'xlsx');
  return allowed.length > 0 ? allowed : [...exportFormats];
}

/** selectedFormat 把表单值收成创建请求的 format。缺省和未知值按后端一样落到 csv。 */
function selectedFormat(value: unknown): ExportFormat {
  return value === 'xlsx' ? 'xlsx' : 'csv';
}

/** formatLabel 把格式码显示为 CSV 或 XLSX。空值与 csv 相同。 */
function formatLabel(format: string): string {
  if (!format || format === 'csv') return 'CSV';
  if (format === 'xlsx') return 'XLSX';
  return format.toUpperCase();
}

const resourceLabel: Record<string, string> = {
  orders: '充电订单', stations: '站点', devices: '设备', bills: '账单',
};
const statusMeta: Record<string, { color: string; label: string }> = {
  pending: { color: 'default', label: '排队中' },
  running: { color: 'processing', label: '执行中' },
  completed: { color: 'green', label: '已完成' },
  failed: { color: 'red', label: '失败' },
  expired: { color: 'default', label: '已过期' },
};

export default function ExportsPage() {
  const { message } = App.useApp();
  const [rows, setRows] = useState<ExportTask[]>([]);
  const [total, setTotal] = useState(0);
  const { pagination, tablePagination } = useTablePagination();
  const [allowed, setAllowed] = useState<string[]>([]);
  const [formats, setFormats] = useState<ExportFormat[]>([...exportFormats]);
  const [resourceStatus, setResourceStatus] = useState<'loading' | 'ready' | 'error'>('loading');
  const [resourceError, setResourceError] = useState('');
  const [maxRows, setMaxRows] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  // 未收到服务端确认时保留原请求号，以便重放同一任务。
  const retry = useRef<{ key: string; requestId: string } | null>(null);
  const [creating, setCreating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [form] = Form.useForm();

  const { hasPermission } = useAdminSession();
  // 导出创建者可查看本人任务。创建和下载仍需 export.create。
  const canCreate = hasPermission('export.create');

  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setError('');
    try {
      const tasks = await apiGet<{ items: ExportTask[]; total: number }>(`${endpoint}?page=${pagination.page}&page_size=${pagination.page_size}`, undefined, signal);
      if (signal?.aborted) return;
      setRows(tasks.items || []);
      setTotal(tasks.total || 0);
    } catch (cause: unknown) {
      if (isAbortError(cause) || signal?.aborted) return;
      setError(errorText(cause, '导出记录读取失败'));
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [pagination.page, pagination.page_size]);

  // 资源清单只用于创建导出，接口要求 export.create。查看列表的账号没有该权限时不请求。
  const loadResources = useCallback(async (signal?: AbortSignal) => {
    if (!canCreate) return;
    setResourceStatus('loading');
    try {
      const resources = await apiGet<{ items: string[]; formats?: string[]; max_rows: number }>(`${endpoint}/resources`, undefined, signal);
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
  }, [canCreate]);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    return () => controller.abort();
  }, [load]);
  useEffect(() => {
    const controller = new AbortController();
    void loadResources(controller.signal);
    return () => controller.abort();
  }, [loadResources]);

  const postExport = async (payload: { resource: string; format: ExportFormat; filter: Record<string, string> }) => {
    const key = JSON.stringify(payload);
    if (retry.current?.key !== key) retry.current = { key, requestId: crypto.randomUUID() };
    const result = await apiPost<{ status: string; row_count: number }>(endpoint, {
      ...payload, request_id: retry.current.requestId,
    });
    retry.current = null;
    return result;
  };

  const create = async () => {
    try {
      const values = await form.validateFields();
      setSaving(true);
      const result = await postExport({
        resource: values.resource, format: selectedFormat(values.format),
        filter: values.resource === 'bills'
          ? { from: values.period[0].format('YYYY-MM-DD'), to: values.period[1].format('YYYY-MM-DD') }
          : {
            ...(values.min_id ? { min_id: values.min_id } : {}),
            ...(values.max_id ? { max_id: values.max_id } : {}),
          },
      });
      if (result?.status === 'completed') message.success(`导出完成，共 ${result.row_count} 行`);
      else message.warning('导出未完成，请刷新查看详情');
      setCreating(false);
      form.resetFields();
      await load();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '导出失败'));
    } finally {
      setSaving(false);
    }
  };

  const download = async (row: ExportTask) => {
    try {
      // 走 http 下载，临期或刚过期的访问令牌会先刷新再重试。文件名优先用响应头，否则用任务格式补后缀。
      const { blob, filename } = await apiDownloadBlob(`${endpoint}/${row.id}/download`);
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = filename || `${row.task_no}.${selectedFormat(row.file_format)}`;
      document.body.appendChild(link);
      link.click();
      link.remove();
      // 延后回收 Blob URL，让浏览器先开始下载。
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e: unknown) {
      message.error(errorText(e, '下载失败'));
    }
  };

  return (
    <div className="page-container">
      <Space style={{ marginBottom: 12 }} wrap>
        <Button icon={<ReloadOutlined />} onClick={() => { void load(); void loadResources(); }} loading={loading}>刷新</Button>
        <Button type="primary" disabled={!canCreate || resourceStatus !== 'ready' || allowed.length === 0} onClick={() => setCreating(true)}>创建导出</Button>
        {error && <LoadError title="导出记录加载失败" detail={error} onRetry={() => void load()} />}
      </Space>
      {!canCreate ? (
        <Alert type="info" showIcon message="当前账号可查看导出记录，但无导出权限" description="创建与下载需要 export.create，导出属于批量数据出域操作，仅授予客户管理员。请联系客户管理员开通。" />
      ) : resourceStatus === 'error' ? (
        <LoadError title="导出资源读取失败" detail={resourceError} onRetry={() => void loadResources()} />
      ) : resourceStatus === 'loading' ? (
        <Text type="secondary">正在读取可导出的资源…</Text>
      ) : allowed.length === 0 ? (
        <Alert type="warning" showIcon message="当前账号没有任何导出权限" description="请联系客户管理员授予 export.create 及对应资源权限。" />
      ) : (
        <Paragraph type="secondary">导出文件 24 小时后过期，下载时会再次校验权限。</Paragraph>
      )}
      <Table<ExportTask> size="middle"
        rowKey="id" loading={loading} dataSource={rows} scroll={{ x: 990 }} pagination={{ ...tablePagination, total }}
        columns={[
          { title: '任务号', dataIndex: 'task_no', width: 220 },
          { title: '资源', dataIndex: 'resource', width: 120, render: (v: string) => resourceLabel[v] || v },
          { title: '格式', dataIndex: 'file_format', width: 90, render: (v: string) => formatLabel(v) },
          { title: '行数', dataIndex: 'row_count', width: 90 },
          { title: '状态', dataIndex: 'status', width: 100, render: (v: string) => <Tag color={statusMeta[v]?.color}>{statusMeta[v]?.label || v}</Tag> },
          { title: '错误', dataIndex: 'error_msg', ellipsis: true, render: (v: string | null) => v || '—' },
          { title: '过期时间', dataIndex: 'expires_at', width: 180, render: formatTime },
          {
            title: '操作', width: 120, render: (_, row) => (
              row.status === 'completed' && canCreate
                ? <Button type="link" icon={<DownloadOutlined />} onClick={() => void download(row)}>下载</Button>
                : <Text type="secondary">—</Text>
            ),
          },
        ]}
      />
      <ModalLazy open={creating} onCancel={() => setCreating(false)} onOk={() => create()}
        saving={saving} form={form} options={allowed} formats={formats} maxRows={maxRows} />
    </div>
  );
}

function ModalLazy(props: {
  open: boolean;
  onCancel: () => void;
  onOk: () => void;
  saving: boolean;
  form: ReturnType<typeof Form.useForm>[0];
  options: string[];
  formats: ExportFormat[];
  maxRows: number;
}) {
  const resource = Form.useWatch('resource', props.form);
  return (
    <Modal title="创建导出任务" open={props.open} onCancel={props.onCancel} onOk={props.onOk} confirmLoading={props.saving} okText="开始导出" cancelText="取消" destroyOnHidden>
      <Form form={props.form} layout="vertical" preserve={false}>
        <Form.Item name="resource" label="导出资源" rules={[{ required: true, message: '请选择资源' }]}>
          <Select onChange={() => props.form.setFieldsValue({ min_id: undefined, max_id: undefined })}
            options={props.options.map((v) => ({ value: v, label: resourceLabel[v] || v }))} />
        </Form.Item>
        <Form.Item name="format" label="文件格式" initialValue="csv" rules={[{ required: true, message: '请选择文件格式' }]}>
          <Select options={props.formats.map((value) => ({ value, label: formatLabel(value) }))} />
        </Form.Item>
        {resource && resource !== 'bills' && <>
          <Paragraph type="secondary">区间使用导出文件中的「记录 ID」{resource === 'devices' && '（与设备号不同）'}。下一批可从上一批最后一条记录的 ID 加 1 开始。</Paragraph>
          <ExportIdRangeFields />
        </>}
        {resource === 'bills' && <Form.Item name="period" label="账单日期" rules={[
          { required: true, message: '请选择账单日期范围' },
          { validator: async (_, period) => {
            if (!period?.[0] || !period?.[1]) throw Error('请选择完整日期范围');
            const days = period[1].startOf('day').diff(period[0].startOf('day'), 'day');
            if (days < 0 || days > 30) throw Error('日期范围最多包含 31 天，结束日期不能早于开始日期');
          } },
        ]}>
          <DatePicker.RangePicker format="YYYY-MM-DD" style={{ width: '100%' }} />
        </Form.Item>}
      </Form>
      <Paragraph type="secondary">单次最多导出 {props.maxRows || 50000} 行。</Paragraph>
    </Modal>
  );
}
