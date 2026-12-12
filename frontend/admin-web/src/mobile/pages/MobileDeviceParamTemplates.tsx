import { CopyOutlined, DeleteOutlined, EditOutlined, PlusOutlined, SendOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, Input, Select, Tag, Typography } from 'antd';
import { useCallback, useEffect, useState } from 'react';
import { apiGet } from '../../api/client';
import {
  batchApplyDeviceConfig,
  createDeviceParamTemplate,
  deleteDeviceParamTemplate,
  listDeviceParamTemplates,
  updateDeviceParamTemplate,
  type BatchApplyConfigReply,
  type ConfigTemplateEntity,
} from '../../api/deviceConfig';
import { errorText } from '../../api/errorMessage';
import {
  DeviceConfigFormFields,
  extractFirstFormError,
  type DeviceConfigSectionKey,
} from '../../components/DeviceConfigFormFields';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import {
  createDefaultDeviceConfigSpec,
  formValuesToSpec,
  specToFormValues,
  SYNC_STATUS_META,
  validateDeviceConfigSpecDetail,
  type DeviceConfigFormValues,
} from '../../utils/deviceConfig';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

type TemplateFormValues = DeviceConfigFormValues & {
  name: string;
  description?: string;
};

interface StationOption {
  id: number;
  name: string;
}

const SECTIONS: ReadonlyArray<{ key: DeviceConfigSectionKey; label: string }> = [
  { key: 'basic', label: '基础安全' },
  { key: 'local_consume', label: '本地消费' },
  { key: 'tiers', label: '五档功率' },
  { key: 'heartbeat', label: '心跳' },
];

export default function MobileDeviceParamTemplates() {
  const { message } = App.useApp();
  const { permissions } = useAdminSession();
  const canOperate = permissions.has('device.operate');
  const canReadStations = permissions.has('station.read');
  const [form] = Form.useForm<TemplateFormValues>();

  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [editing, setEditing] = useState<ConfigTemplateEntity | null>(null);
  const [editorOpen, setEditorOpen] = useState(false);
  const [section, setSection] = useState<DeviceConfigSectionKey>('basic');
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState('');

  const [deleteTarget, setDeleteTarget] = useState<ConfigTemplateEntity | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState('');

  const [applyTarget, setApplyTarget] = useState<ConfigTemplateEntity | null>(null);
  const [stations, setStations] = useState<StationOption[]>([]);
  const [stationID, setStationID] = useState<number>();
  const [applying, setApplying] = useState(false);
  const [applyError, setApplyError] = useState('');
  const [applyOutcome, setApplyOutcome] = useState<BatchApplyConfigReply>();

  const fetchPage = useCallback(
    (page: number, pageSize: number, signal: AbortSignal) =>
      listDeviceParamTemplates({ page, page_size: pageSize, keyword }, signal),
    [keyword],
  );
  const list = useMobileListPagination<ConfigTemplateEntity>({
    fetchPage,
    getKey: (item) => item.id,
    deps: [keyword],
  });

  useEffect(() => {
    if (!applyTarget) return;
    setApplyOutcome(undefined);
    setApplyError('');
    setStationID(undefined);
    if (!canReadStations) {
      setStations([]);
      return;
    }
    void apiGet<{ items: StationOption[] }>('/api/v1/admin/stations', { page: 1, page_size: 100 })
      .then((res) => setStations(res.items || []))
      .catch(() => setStations([]));
  }, [applyTarget, canReadStations]);

  const openEditor = (tpl?: ConfigTemplateEntity) => {
    setSaveError('');
    setSection('basic');
    setEditing(tpl ?? null);
    form.setFieldsValue({
      name: tpl ? tpl.name : '',
      description: tpl?.description || '',
      ...specToFormValues(tpl ? tpl.config : createDefaultDeviceConfigSpec()),
    });
    setEditorOpen(true);
  };

  const openCopy = (tpl: ConfigTemplateEntity) => {
    setSaveError('');
    setSection('basic');
    setEditing(null);
    const suffix = ' 副本';
    const maxBase = 64 - suffix.length;
    const copyName = `${Array.from(tpl.name).slice(0, maxBase).join('')}${suffix}`;
    form.setFieldsValue({
      name: copyName,
      description: tpl.description || '',
      ...specToFormValues(tpl.config),
    });
    setEditorOpen(true);
  };

  const handleSave = async () => {
    if (saving) return;
    setSaveError('');
    try {
      const vals = await form.validateFields();
      const spec = formValuesToSpec(vals);
      const bad = validateDeviceConfigSpecDetail(spec);
      if (bad) {
        setSection(bad.section);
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
        message.success('参数模板已更新');
      } else {
        await createDeviceParamTemplate({
          name: vals.name.trim(),
          description: vals.description?.trim() || null,
          config: spec,
        });
        message.success('参数模板已创建');
      }
      setEditorOpen(false);
      await list.refresh();
    } catch (cause: unknown) {
      const formErr = extractFirstFormError(cause);
      if (formErr) {
        setSection(formErr.section);
        setSaveError(formErr.message);
        return;
      }
      setSaveError(errorText(cause, '保存参数模板失败'));
    } finally {
      setSaving(false);
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget || deleting) return;
    setDeleting(true);
    setDeleteError('');
    try {
      await deleteDeviceParamTemplate(deleteTarget.id);
      message.success('参数模板已删除');
      setDeleteTarget(null);
      await list.refresh();
    } catch (cause: unknown) {
      setDeleteError(errorText(cause, '删除失败'));
    } finally {
      setDeleting(false);
    }
  };

  const handleApplyStation = async () => {
    if (!applyTarget || applying) return;
    if (!stationID) {
      setApplyError('请选择目标站点');
      return;
    }
    setApplying(true);
    setApplyError('');
    try {
      const reply = await batchApplyDeviceConfig({ station_id: stationID, template_id: applyTarget.id });
      setApplyOutcome(reply);
    } catch (cause: unknown) {
      setApplyError(errorText(cause, '批量下发失败'));
    } finally {
      setApplying(false);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="搜索模板名称或备注"
        searchAriaLabel="模板关键词"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        extraRight={
          canOperate ? (
            <Button size="small" type="primary" icon={<PlusOutlined />} onClick={() => openEditor()}>
              新建
            </Button>
          ) : undefined
        }
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="模板列表加载失败"
        emptyText="暂无设备参数模板"
        unit="套"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(tpl) => (
          <MobileCard
            title={tpl.name}
            status={<Tag color="blue">{tpl.protocol_adapter.toUpperCase()}</Tag>}
            fields={[
              { label: '备注', value: tpl.description || '—' },
              {
                label: '核心参数',
                value: `模式 ${tpl.config.local.run_mode} · 音量 ${tpl.config.local.volume} · 浮充 ${(tpl.config.local.float_deci_watts / 10).toFixed(1)}W`,
              },
              { label: '心跳', value: `${tpl.config.idle_heartbeat_seconds}s / ${tpl.config.charging_heartbeat_seconds}s`, tabular: true },
            ]}
            footerLeft={new Date(tpl.updated_at).toLocaleString()}
            actions={
              <>
                <Button size="small" icon={<EditOutlined />} onClick={() => openEditor(tpl)}>
                  {canOperate ? '编辑' : '查看'}
                </Button>
                {canOperate && (
                  <Button size="small" icon={<CopyOutlined />} onClick={() => openCopy(tpl)}>
                    复制
                  </Button>
                )}
                {canOperate && (
                  <Button size="small" icon={<SendOutlined />} disabled={!canReadStations} onClick={() => setApplyTarget(tpl)}>
                    按站点下发
                  </Button>
                )}
                {canOperate && (
                  <Button size="small" danger icon={<DeleteOutlined />} onClick={() => { setDeleteError(''); setDeleteTarget(tpl); }}>
                    删除
                  </Button>
                )}
              </>
            }
          />
        )}
      />

      <MobileDetailView
        open={editorOpen}
        onBack={() => { if (!saving) setEditorOpen(false); }}
        title={editing ? `编辑模板 · ${editing.name}` : '新建参数模板'}
        footer={
          canOperate && (
            <Button block type="primary" loading={saving} onClick={() => void handleSave()}>
              保存模板
            </Button>
          )
        }
      >
        {saveError && <Alert type="error" showIcon message={saveError} style={{ marginBottom: 10 }} />}
        <Form form={form} layout="vertical" disabled={!canOperate || saving}>
          <div className="wh-mob-card" style={{ marginBottom: 10 }}>
            <Form.Item name="name" label="模板名称" rules={[{ required: true, message: '请输入模板名称' }, { max: 64 }]}>
              <Input maxLength={64} placeholder="模板名称" />
            </Form.Item>
            <Form.Item name="description" label="用途备注" rules={[{ max: 255 }]}>
              <Input maxLength={255} placeholder="选填" />
            </Form.Item>
          </div>
          <div className="wh-mob-pill-wrap" style={{ marginBottom: 10 }}>
            {SECTIONS.map((s) => (
              <button
                key={s.key}
                type="button"
                className={`wh-mob-pill${section === s.key ? ' is-active' : ''}`}
                onClick={() => setSection(s.key)}
              >
                {s.label}
              </button>
            ))}
          </div>
          <div className="wh-mob-card">
            <DeviceConfigFormFields
              form={form as unknown as ReturnType<typeof Form.useForm<DeviceConfigFormValues>>[0]}
              disabled={!canOperate || saving}
              compact
              activeSection={section}
            />
          </div>
        </Form>
      </MobileDetailView>

      <MobileConfirmSheet
        open={Boolean(deleteTarget)}
        onClose={() => { if (!deleting) setDeleteTarget(null); }}
        onConfirm={() => void confirmDelete()}
        title="删除参数模板"
        danger
        loading={deleting}
        error={deleteError}
        confirmText="确认删除"
        summary={deleteTarget && <div>模板：{deleteTarget.name}</div>}
        warning="删除模板不影响已下发到设备的配置快照。"
      />

      <BottomSheet
        open={Boolean(applyTarget)}
        onClose={() => { if (!applying) setApplyTarget(null); }}
        title={applyTarget ? `按站点套用：${applyTarget.name}` : '按站点套用模板'}
        footer={
          applyOutcome ? (
            <Button type="primary" block onClick={() => setApplyTarget(null)}>完成</Button>
          ) : (
            <Button type="primary" block loading={applying} disabled={!canReadStations} onClick={() => void handleApplyStation()}>确认批量下发</Button>
          )
        }
      >
        {applyError && <Alert type="error" showIcon message={applyError} style={{ marginBottom: 10 }} />}
        {!applyOutcome ? (
          <div>
            <Alert type="info" showIcon style={{ marginBottom: 10 }} message="套用即快照拷贝：离线设备将在重新上线后自动下发。" />
            {!canReadStations ? (
              <Alert type="warning" showIcon message="当前账号缺少站点读取权限（station.read），无法按站点下发。" />
            ) : (
              <>
                <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>目标站点</Typography.Text>
                <Select
                  style={{ width: '100%' }}
                  placeholder="请选择要整站套用模板的站点"
                  value={stationID}
                  onChange={setStationID}
                  options={stations.map((s) => ({ value: s.id, label: s.name }))}
                />
              </>
            )}
          </div>
        ) : (
          <div>
            <Alert
              type={applyOutcome.failed_count > 0 || applyOutcome.items.some((item) => item.sync_status === 'pending' && Boolean(item.error_msg)) ? 'warning' : 'success'}
              showIcon
              style={{ marginBottom: 10 }}
              message={`共 ${applyOutcome.total} 台：成功 ${applyOutcome.synced_count}，待同步 ${applyOutcome.pending_count}，失败 ${applyOutcome.failed_count}`}
            />
            {applyOutcome.items.map((item) => (
              <div key={item.device_id} style={{ padding: '6px 0', borderBottom: '1px solid var(--admin-border)' }}>
                <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                  <span>{item.device_id}</span>
                  {item.sync_status === 'pending' && item.error_msg ? (
                    <Tag color="warning">待同步（异常）</Tag>
                  ) : (
                    <Tag color={SYNC_STATUS_META[item.sync_status]?.color || 'default'}>{SYNC_STATUS_META[item.sync_status]?.label || item.sync_status}</Tag>
                  )}
                </div>
                {item.error_msg && (
                  <Typography.Text type="danger" style={{ fontSize: 12, display: 'block', marginTop: 2 }}>
                    {item.error_msg}
                  </Typography.Text>
                )}
              </div>
            ))}
          </div>
        )}
      </BottomSheet>
    </div>
  );
}
