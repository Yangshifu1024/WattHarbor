import { useTablePagination } from '../utils/tablePagination';
import { useCallback, useEffect, useState } from 'react';
import { App, Table, Space, Button, Modal, Form, Input, DatePicker, Select } from 'antd';
import { PlusOutlined, ReloadOutlined } from '@ant-design/icons';
import { createAnnouncement, listAnnouncements, type AnnouncementItem as Announcement } from '../api/announcements';
import { isAbortError } from '../api/errorMessage';
import { LoadError } from '../components/LoadError';

export default function AnnouncementsPage() {
  const { message } = App.useApp();
  const [data, setData] = useState<Announcement[]>([]);
  const [total, setTotal] = useState(0);
  const { pagination, tablePagination, setPagination } = useTablePagination();
  const [statusFilter, setStatusFilter] = useState('');
  const [scopeFilter, setScopeFilter] = useState('');
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(false);
  const [open, setOpen] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [form] = Form.useForm();

  // 读失败不能吞成空列表：公告页一片空白，运营会以为没发过公告。
  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    try {
      const result = await listAnnouncements(
        {
          page: pagination.page,
          page_size: pagination.page_size,
          ...(statusFilter ? { status: statusFilter } : {}),
          ...(scopeFilter ? { scope: scopeFilter } : {}),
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
      setLoadError(e instanceof Error ? e.message : '公告列表读取失败');
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [pagination, statusFilter, scopeFilter]);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    return () => controller.abort();
  }, [load, reload]);

  const onCreate = async () => {
    try {
      const v = await form.validateFields();
      const payload = {
        ...v,
        target_ids: v.scope === 'global' ? [] : (v.target_ids || '').split(',').map((s: string) => s.trim()).filter(Boolean),
        start_at: v.start_at?.toISOString(),
        end_at: v.end_at?.toISOString(),
      };
      await createAnnouncement(payload);
      message.success('公告已发布'); setOpen(false); form.resetFields(); setReload((n) => n + 1);
    } catch (e: unknown) {
      if (e && typeof e === 'object' && 'errorFields' in e) return;
      message.error(e instanceof Error ? e.message : '失败');
    }
  };

  return (
    <div className="page-container">
      <Space style={{ marginBottom: 12 }} wrap>
        <Select
          allowClear
          placeholder="全部范围"
          style={{ width: 120 }}
          value={scopeFilter || undefined}
          onChange={(v) => { setScopeFilter(v || ''); setPagination((p) => ({ ...p, page: 1 })); }}
          options={[
            { value: 'global', label: '全局' },
            { value: 'station', label: '站点' },
            { value: 'city', label: '城市' },
          ]}
        />
        <Select
          allowClear
          placeholder="全部状态"
          style={{ width: 120 }}
          value={statusFilter || undefined}
          onChange={(v) => { setStatusFilter(v || ''); setPagination((p) => ({ ...p, page: 1 })); }}
          options={[
            { value: 'draft', label: '草稿' },
            { value: 'published', label: '已发布' },
            { value: 'expired', label: '已过期' },
          ]}
        />
        <Button icon={<ReloadOutlined />} onClick={() => setReload((n) => n + 1)} loading={loading}>刷新</Button>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>新建</Button>
      </Space>
      {loadError && <LoadError title="公告列表加载失败" detail={loadError} onRetry={() => setReload((n) => n + 1)} />}
      <Table pagination={{ ...tablePagination, total, showTotal: (t) => `共 ${t} 条` }} size="middle" rowKey="id" loading={loading} dataSource={data}
        columns={[
          { title: '标题', dataIndex: 'title' },
          { title: '范围', dataIndex: 'scope', width: 120 },
          { title: '状态', dataIndex: 'status', width: 100 },
        ]}
      />
      <Modal title="新建公告" open={open} onCancel={() => setOpen(false)} onOk={onCreate}>
        <Form form={form} layout="vertical">
          <Form.Item name="title" label="标题" rules={[{ required: true }]}><Input /></Form.Item>
          <Form.Item name="content" label="内容" rules={[{ required: true }]}><Input.TextArea rows={4} /></Form.Item>
          <Form.Item name="scope" label="范围" initialValue="global" rules={[{ required: true }]}
            extra="城市定向尚未启用。公告列表只返回全局公告，站点详情另包含本站生效公告。">
            <Select options={[
              { value: 'global', label: '全局' },
              { value: 'station', label: '站点' },
              // 发布校验接受 city 并会入库，公开列表与站点详情都不返回该范围。
              { value: 'city', label: '城市（未启用）', disabled: true },
            ]} />
          </Form.Item>
          <Form.Item name="target_ids" label="目标站点 ID（逗号分隔；全局可留空）"><Input /></Form.Item>
          <Form.Item name="start_at" label="开始时间" rules={[{ required: true }]}>
            <DatePicker showTime />
          </Form.Item>
          <Form.Item name="end_at" label="结束时间">
            <DatePicker showTime />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
}
