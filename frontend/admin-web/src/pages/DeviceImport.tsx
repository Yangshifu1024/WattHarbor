import { TABLE_PAGINATION, useTablePagination } from '../utils/tablePagination';
import { Alert, Button, Modal, Select, Space, Table, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import axios from 'axios';
import { createDeviceImport, listDeviceImports, retryDeviceImport, type DeviceImportJob as Job } from '../api/deviceImports';
import { isAbortError } from '../api/errorMessage';

import { parseDeviceCsv as parseCsv, type ImportedDevice as Device } from '../utils/deviceCsv';
import { LoadError } from '../components/LoadError';
function describe(error: unknown, fallback: string): string {
  if (axios.isAxiosError<{ message?: string }>(error)) return error.response?.data?.message || fallback;
  return error instanceof Error ? error.message : fallback;
}

export default function DeviceImport({ onComplete }: { onComplete: () => void }) {
  const [open, setOpen] = useState(false), [busy, setBusy] = useState(false);
  const [devices, setDevices] = useState<Device[]>([]), [jobs, setJobs] = useState<Job[]>([]);
  const [jobsTotal, setJobsTotal] = useState(0);
  const { pagination: jobPagination, tablePagination: jobTablePagination, setPagination: setJobPagination } = useTablePagination();
  const [statusFilter, setStatusFilter] = useState('');
  const [reloadJobs, setReloadJobs] = useState(0);
  const [loadError, setLoadError] = useState('');
  const [csvError, setCsvError] = useState('');
  const [submitError, setSubmitError] = useState('');
  const [id, setId] = useState('');
  // busyRef 在渲染前提前占用，避免确认按钮的 loading 尚未出现时重复提交同一批。
  const busyRef = useRef(false);
  const refresh = useCallback(async (signal?: AbortSignal) => {
    const result = await listDeviceImports(
      {
        page: jobPagination.page,
        page_size: jobPagination.page_size,
        ...(statusFilter ? { status: statusFilter } : {}),
      },
      signal,
    );
    if (signal?.aborted) return;
    setJobs(result?.items || []);
    setJobsTotal(result?.total || 0);
    setLoadError('');
  }, [jobPagination, statusFilter]);

  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    refresh(controller.signal).catch((e) => {
      if (isAbortError(e) || controller.signal.aborted) return;
      setLoadError(describe(e, '导入记录读取失败，请稍后重试'));
    });
    return () => controller.abort();
  }, [open, refresh, reloadJobs]);

  const reload = () => setReloadJobs((n) => n + 1);
  const perform = async (retry?: string) => {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setSubmitError('');
    try {
      const job = retry
        ? await retryDeviceImport(retry)
        : await createDeviceImport({ import_id: id, devices });
      if (job.status === 'completed') { setDevices([]); onComplete(); }
      else setSubmitError(job.last_error || '同步尚未完成，可在记录中重试');
      try { await refresh(); }
      catch (e) { setLoadError(describe(e, '导入记录读取失败，请稍后重试')); }
    } catch (e) { setSubmitError(describe(e, '请求失败，请刷新导入记录后重试')); }
    finally { busyRef.current = false; setBusy(false); }
  };
  return <>
    <Button onClick={() => setOpen(true)}>导入设备</Button>
    <Modal title="批量导入设备" open={open} width={900} footer={null} onCancel={() => { if (!busy) setOpen(false); }}>
      <Space direction="vertical" style={{ width: '100%' }}>
        <Typography.Paragraph>选择 UTF-8 CSV 文件，每批最多 100 台。站点和启用的厂商须已存在；重复导入相同配置不会新增设备。</Typography.Paragraph>
        <a download="devices.csv" href={`${import.meta.env.BASE_URL}device-import-template.csv`}>下载 CSV 模板</a>
        <input aria-label="选择设备 CSV" type="file" accept=".csv" disabled={busy} onChange={async event => {
          const file = event.target.files?.[0]; event.target.value = '';
          if (busyRef.current) return;
          setDevices([]); setCsvError(''); setSubmitError('');
          if (!file) return;
          busyRef.current = true; setBusy(true);
          try {
            if (file.size > 256 * 1024) throw new Error('文件不能超过 256 KB');
            setDevices(parseCsv(await file.text()));
            setId(crypto.randomUUID());
          } catch (e) { setCsvError(describe(e, 'CSV 校验失败')); }
          finally { busyRef.current = false; setBusy(false); }
        }} />
        {loadError && <LoadError title="导入记录加载失败" detail={loadError} onRetry={reload} />}
        {csvError && <Alert type="error" showIcon message="CSV 校验失败" description={csvError} />}
        {submitError && <Alert type="error" showIcon message="导入提交失败" description={submitError} />}
        <Table rowKey="device_id" size="middle" dataSource={devices} pagination={TABLE_PAGINATION} columns={[
          { title: '设备 ID', dataIndex: 'device_id' }, { title: '厂商 ID', dataIndex: 'vendor_id' },
          { title: '站点 ID', dataIndex: 'station_id' }, { title: '端口数', dataIndex: 'port_count' }, { title: '型号', dataIndex: 'model' },
        ]} />
        <Space>
          <Button type="primary" disabled={!devices.length} loading={busy} onClick={() => perform()}>确认导入 {devices.length} 台</Button>
          <Select
            allowClear
            placeholder="全部状态"
            style={{ width: 120 }}
            value={statusFilter || undefined}
            onChange={(v) => { setStatusFilter(v || ''); setJobPagination((p) => ({ ...p, page: 1 })); }}
            options={[
              { value: 'pending', label: '待同步' },
              { value: 'completed', label: '已完成' },
              { value: 'failed', label: '失败' },
            ]}
          />
          <Button disabled={busy} onClick={reload}>刷新导入记录</Button>
        </Space>
        <Table rowKey="import_id" size="middle" dataSource={jobs} pagination={{ ...jobTablePagination, total: jobsTotal, showTotal: (t) => `共 ${t} 条` }} columns={[
          { title: '批次', dataIndex: 'import_id' }, { title: '状态', dataIndex: 'status', render: value => ({ completed: '已完成', failed: '失败', pending: '待同步' }[value as string] || value) },
          { title: '错误', dataIndex: 'last_error' }, { title: '操作', render: (_, job) => job.status !== 'completed' && <Button disabled={busy} onClick={() => perform(job.import_id)}>重试</Button> },
        ]} />
      </Space>
    </Modal>
  </>;
}
