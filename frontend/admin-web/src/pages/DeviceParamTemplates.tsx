import { CopyOutlined, DeleteOutlined, EditOutlined, PlusOutlined, SendOutlined } from '@ant-design/icons';
import { Alert, App, Button, Drawer, Form, Input, Popconfirm, Space, Table, Tag, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import {
  createDeviceParamTemplate,
  deleteDeviceParamTemplate,
  listDeviceParamTemplates,
  updateDeviceParamTemplate,
  type ConfigTemplateEntity,
} from '../api/deviceConfig';
import { errorText, isAbortError } from '../api/errorMessage';
import {
  ALL_DEVICE_CONFIG_SECTIONS,
  DeviceConfigFormFields,
  extractFirstFormError,
  type DeviceConfigSectionKey,
} from '../components/DeviceConfigFormFields';
import { LoadError } from '../components/LoadError';
import { useAdminSession } from '../context/AdminSessionContext';
import {
  createDefaultDeviceConfigSpec,
  formValuesToSpec,
  specToFormValues,
  validateDeviceConfigSpecDetail,
  type DeviceConfigFormValues,
} from '../utils/deviceConfig';
import { DEFAULT_PAGE_SIZE, TABLE_PAGINATION } from '../utils/tablePagination';
import DeviceBatchConfigModal from './DeviceBatchConfigModal';

type TemplateFormValues = DeviceConfigFormValues & {
  name: string;
  description?: string;
};

export default function DeviceParamTemplatesPage() {
  const { message } = App.useApp();
  const { permissions } = useAdminSession();
  const canOperate = permissions.has('device.operate');
  const canReadStations = permissions.has('station.read');
  const [form] = Form.useForm<TemplateFormValues>();
  const [items, setItems] = useState<ConfigTemplateEntity[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [keyword, setKeyword] = useState('');
  const [query, setQuery] = useState({ page: 1, page_size: DEFAULT_PAGE_SIZE, keyword: '' });

  const [drawerOpen, setDrawerOpen] = useState(false);
  const [editing, setEditing] = useState<ConfigTemplateEntity | null>(null);
  const [expandedSections, setExpandedSections] = useState<DeviceConfigSectionKey[]>(ALL_DEVICE_CONFIG_SECTIONS);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState('');
  const [applyTarget, setApplyTarget] = useState<ConfigTemplateEntity>();

  const genRef = useRef(0);
  const ctrlRef = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    ctrlRef.current?.abort();
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    const gen = ++genRef.current;
    setLoading(true);
    setError('');
    try {
      const res = await listDeviceParamTemplates(query, ctrl.signal);
      if (gen === genRef.current && !ctrl.signal.aborted) {
        setItems(res.items || []);
        setTotal(res.total || 0);
      }
    } catch (cause: unknown) {
      if (isAbortError(cause) || ctrl.signal.aborted) return;
      if (gen === genRef.current) setError(errorText(cause, '设备参数模板列表读取失败'));
    } finally {
      if (gen === genRef.current && !ctrl.signal.aborted) setLoading(false);
    }
  }, [query]);

  useEffect(() => {
    void load();
    return () => {
      genRef.current += 1;
      ctrlRef.current?.abort();
    };
  }, [load]);

  const openEditor = (tpl?: ConfigTemplateEntity) => {
    setSaveError('');
    setEditing(tpl ?? null);
    setExpandedSections(ALL_DEVICE_CONFIG_SECTIONS);
    const spec = tpl ? tpl.config : createDefaultDeviceConfigSpec();
    form.setFieldsValue({
      name: tpl ? tpl.name : '',
      description: tpl?.description || '',
      ...specToFormValues(spec),
    });
    setDrawerOpen(true);
  };

  const openCopy = (tpl: ConfigTemplateEntity) => {
    setSaveError('');
    setEditing(null);
    setExpandedSections(ALL_DEVICE_CONFIG_SECTIONS);
    const suffix = ' 副本';
    const maxBase = 64 - suffix.length;
    const copyName = `${Array.from(tpl.name).slice(0, maxBase).join('')}${suffix}`;
    form.setFieldsValue({
      name: copyName,
      description: tpl.description || '',
      ...specToFormValues(tpl.config),
    });
    setDrawerOpen(true);
  };

  const handleSave = async () => {
    if (saving) return;
    setSaveError('');
    try {
      const vals = await form.validateFields();
      const spec = formValuesToSpec(vals);
      const bad = validateDeviceConfigSpecDetail(spec);
      if (bad) {
        setExpandedSections((prev) => (prev.includes(bad.section) ? prev : [...prev, bad.section]));
        setSaveError(bad.message);
        return;
      }
      setSaving(true);
      if (editing) {
        await updateDeviceParamTemplate(editing.id, {
          name: vals.name.trim(),
          description: vals.description?.trim() || null,
          config: spec,
          expected_updated_at: editing.updated_at,
        });
        message.success('参数模板已更新（历史已下发设备不受影响）');
      } else {
        await createDeviceParamTemplate({
          name: vals.name.trim(),
          description: vals.description?.trim() || null,
          config: spec,
        });
        message.success('参数模板已创建');
      }
      setDrawerOpen(false);
      await load();
    } catch (cause: unknown) {
      const formErr = extractFirstFormError(cause);
      if (formErr) {
        setExpandedSections((prev) => (prev.includes(formErr.section) ? prev : [...prev, formErr.section]));
        setSaveError(formErr.message);
        return;
      }
      setSaveError(errorText(cause, '保存参数模板失败'));
    } finally {
      setSaving(false);
    }
  };

  const handleDelete = async (id: number) => {
    try {
      await deleteDeviceParamTemplate(id);
      message.success('参数模板已删除');
      await load();
    } catch (cause: unknown) {
      message.error(errorText(cause, '删除参数模板失败'));
    }
  };

  return (
    <div className="page-container">
      <div className="list-search-row">
        <Space wrap>
          <Input
            aria-label="模板关键词"
            placeholder="搜索模板名称或备注"
            style={{ width: 280, maxWidth: '100%' }}
            maxLength={64}
            value={keyword}
            onChange={(e) => setKeyword(e.target.value)}
            onPressEnter={() => setQuery({ ...query, page: 1, keyword: keyword.trim() })}
            allowClear
          />
          <Button onClick={() => setQuery({ ...query, page: 1, keyword: keyword.trim() })}>查询</Button>
          <Button onClick={() => { setKeyword(''); setQuery({ page: 1, page_size: query.page_size, keyword: '' }); }}>重置</Button>
        </Space>
        {canOperate && (
          <Button type="primary" icon={<PlusOutlined />} onClick={() => openEditor()}>
            新建参数模板
          </Button>
        )}
      </div>

      {error && <LoadError title="参数模板加载失败" detail={error} onRetry={() => void load()} />}

      <Table<ConfigTemplateEntity>
        size="middle"
        rowKey="id"
        loading={loading}
        dataSource={items}
        scroll={{ x: 'max-content' }}
        pagination={{
          ...TABLE_PAGINATION,
          current: query.page,
          pageSize: query.page_size,
          total,
          showTotal: (n) => `共 ${n} 套模板`,
          onChange: (page, page_size) => setQuery({ ...query, page: page_size === query.page_size ? page : 1, page_size }),
        }}
        columns={[
          { title: '模板名称', dataIndex: 'name' },
          { title: '协议', dataIndex: 'protocol_adapter', render: (v: string) => <Tag color="blue">{v.toUpperCase()}</Tag> },
          { title: '用途备注', dataIndex: 'description', render: (v?: string | null) => v || '—' },
          {
            title: '核心参数摘要',
            key: 'summary',
            render: (_: unknown, tpl: ConfigTemplateEntity) => (
              <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                模式 {tpl.config.local.run_mode} · 音量 {tpl.config.local.volume} · 浮充 {(tpl.config.local.float_deci_watts / 10).toFixed(1)} W ·
                心跳 {tpl.config.idle_heartbeat_seconds}/{tpl.config.charging_heartbeat_seconds}s
              </Typography.Text>
            ),
          },
          { title: '更新时间', dataIndex: 'updated_at', render: (v: string) => new Date(v).toLocaleString() },
          {
            title: '操作',
            key: 'actions',
            render: (_: unknown, tpl: ConfigTemplateEntity) => (
              <Space>
                <Button type="link" icon={<EditOutlined />} onClick={() => openEditor(tpl)}>
                  {canOperate ? '编辑' : '查看'}
                </Button>
                {canOperate && (
                  <Button type="link" icon={<CopyOutlined />} onClick={() => openCopy(tpl)}>
                    复制
                  </Button>
                )}
                {canOperate && (
                  <Button type="link" icon={<SendOutlined />} disabled={!canReadStations} onClick={() => setApplyTarget(tpl)}>
                    按站点下发
                  </Button>
                )}
                {canOperate && (
                  <Popconfirm title={`确认删除模板「${tpl.name}」？`} description="删除后不可恢复，但不影响已下发到设备的配置快照。" onConfirm={() => void handleDelete(tpl.id)}>
                    <Button type="link" danger icon={<DeleteOutlined />}>删除</Button>
                  </Popconfirm>
                )}
              </Space>
            ),
          },
        ]}
      />

      <Drawer
        open={drawerOpen}
        width={740}
        title={editing ? (canOperate ? `编辑模板 · ${editing.name}` : `查看模板 · ${editing.name}`) : '新建设备参数模板'}
        onClose={() => { if (!saving) setDrawerOpen(false); }}
        destroyOnClose
        extra={
          canOperate && (
            <Button type="primary" loading={saving} onClick={() => void handleSave()}>
              保存模板
            </Button>
          )
        }
      >
        {saveError && <Alert type="error" showIcon message={saveError} style={{ marginBottom: 12 }} />}
        <Form form={form} layout="vertical" disabled={!canOperate || saving}>
          <Form.Item name="name" label="模板名称" rules={[{ required: true, message: '请输入模板名称' }, { max: 64, message: '最多 64 个字符' }]}>
            <Input maxLength={64} placeholder="如：社区标准十路五档配置" />
          </Form.Item>
          <Form.Item name="description" label="用途备注" rules={[{ max: 255, message: '最多 255 个字符' }]}>
            <Input maxLength={255} placeholder="选填，描述适用站点或主板版本" />
          </Form.Item>
          <DeviceConfigFormFields
            form={form as unknown as ReturnType<typeof Form.useForm<DeviceConfigFormValues>>[0]}
            disabled={!canOperate || saving}
            expandedKeys={expandedSections}
            onExpandedKeysChange={setExpandedSections}
          />
        </Form>
      </Drawer>

      <DeviceBatchConfigModal
        open={Boolean(applyTarget)}
        selectedDeviceIDs={[]}
        fixedTemplate={applyTarget}
        canReadStations={canReadStations}
        onClose={() => setApplyTarget(undefined)}
      />
    </div>
  );
}
