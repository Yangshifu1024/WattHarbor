import {
  CloudDownloadOutlined,
  RedoOutlined,
  SaveOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';
import { Alert, App, Button, Form, Input, Radio, Select, Space, Spin, Switch, Tag, Typography } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  getDeviceConfig,
  listDeviceParamTemplates,
  readLiveDeviceConfig,
  retryDeviceConfigSync,
  saveDeviceConfig,
  sendDeviceRemoteControl,
  type ConfigTemplateEntity,
  type DeviceConfigReply,
  type DeviceConfigSpec,
  type RemoteControlAction,
} from '../../api/deviceConfig';
import { errorText } from '../../api/errorMessage';
import {
  DeviceConfigFormFields,
  extractFirstFormError,
  type DeviceConfigSectionKey,
} from '../../components/DeviceConfigFormFields';
import { LoadError } from '../../components/LoadError';
import {
  computeDeviceConfigDiffs,
  createDefaultDeviceConfigSpec,
  formValuesToSpec,
  REMOTE_CONTROL_OPTIONS,
  resolveInitialDeviceConfigSpec,
  specToFormValues,
  SYNC_STATUS_META,
  validateDeviceConfigSpecDetail,
  validateUpgradeID,
  type DeviceConfigFormValues,
} from '../../utils/deviceConfig';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileDetailView } from '../components/MobileDetailView';

const SECTIONS: ReadonlyArray<{ key: DeviceConfigSectionKey; label: string }> = [
  { key: 'basic', label: '基础安全' },
  { key: 'local_consume', label: '本地消费' },
  { key: 'tiers', label: '五档功率' },
  { key: 'heartbeat', label: '心跳与控制' },
];

export default function MobileDeviceConfig({
  deviceID,
  canOperate,
  onBack,
  onComplete,
}: {
  deviceID: string;
  canOperate: boolean;
  onBack: () => void;
  onComplete?: () => void;
}) {
  const { message } = App.useApp();
  const [form] = Form.useForm<DeviceConfigFormValues>();
  const [section, setSection] = useState<DeviceConfigSectionKey>('basic');
  const [detail, setDetail] = useState<DeviceConfigReply>();
  const [templates, setTemplates] = useState<ConfigTemplateEntity[]>([]);
  const [importedTemplateID, setImportedTemplateID] = useState<number>();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [actionError, setActionError] = useState('');
  const [saving, setSaving] = useState(false);
  const [blindSaveSpec, setBlindSaveSpec] = useState<DeviceConfigSpec | null>(null);
  const [readingLive, setReadingLive] = useState(false);
  const [retrying, setRetrying] = useState(false);

  const [rcAction, setRcAction] = useState<RemoteControlAction>('reset');
  const [useNewUpgradeID, setUseNewUpgradeID] = useState(false);
  const [upgradeID, setUpgradeID] = useState('');
  const [rcConfirmOpen, setRcConfirmOpen] = useState(false);
  const [rcSending, setRcSending] = useState(false);
  const [rcError, setRcError] = useState('');

  const genRef = useRef(0);
  const watchedValues = Form.useWatch([], form);

  const applyFormFromReply = useCallback((reply: DeviceConfigReply) => {
    const { spec } = resolveInitialDeviceConfigSpec(reply);
    form.setFieldsValue(specToFormValues(spec));
    setImportedTemplateID(undefined);
  }, [form]);

  const load = useCallback(async () => {
    const gen = ++genRef.current;
    setLoading(true);
    setLoadError('');
    setActionError('');
    try {
      const [cfgReply, tplReply] = await Promise.all([
        getDeviceConfig(deviceID),
        listDeviceParamTemplates({ page: 1, page_size: 100 }).catch(() => ({ items: [] as ConfigTemplateEntity[] })),
      ]);
      if (gen !== genRef.current) return;
      setDetail(cfgReply);
      setTemplates(tplReply.items || []);
      applyFormFromReply(cfgReply);
    } catch (cause: unknown) {
      if (gen === genRef.current) setLoadError(errorText(cause, '加载设备参数失败'));
    } finally {
      if (gen === genRef.current) setLoading(false);
    }
  }, [applyFormFromReply, deviceID]);

  useEffect(() => {
    void load();
    return () => {
      genRef.current += 1;
    };
  }, [load]);

  const diffs = useMemo(() => {
    if (!detail || !watchedValues) return [];
    try {
      const spec = formValuesToSpec(watchedValues as DeviceConfigFormValues);
      return computeDeviceConfigDiffs(spec, detail.reported_local, detail.reported_remove_power_deciwatts);
    } catch {
      return [];
    }
  }, [detail, watchedValues]);

  const performSave = async (spec: DeviceConfigSpec) => {
    if (!detail || saving) return;
    setSaving(true);
    setActionError('');
    try {
      const updated = await saveDeviceConfig(deviceID, {
        config: spec,
        expected_version: detail.desired_version,
        source_template_id: importedTemplateID,
      });
      setBlindSaveSpec(null);
      setDetail(updated);
      applyFormFromReply(updated);
      if (updated.sync_status === 'synced') {
        message.success('期望参数已保存并同步至实机');
      } else if (updated.sync_status === 'failed') {
        message.warning(updated.last_error_msg || '期望参数已保存，但设备拒绝了部分参数');
      } else {
        message.info('期望参数已保存，设备离线或未回执，已记为待同步');
      }
      onComplete?.();
    } catch (cause: unknown) {
      setBlindSaveSpec(null);
      setActionError(errorText(cause, '保存设备参数失败'));
    } finally {
      setSaving(false);
    }
  };

  const handleSave = async () => {
    if (!detail || saving) return;
    setActionError('');
    try {
      const vals = await form.validateFields();
      const spec = formValuesToSpec(vals);
      const specErr = validateDeviceConfigSpecDetail(spec);
      if (specErr) {
        setSection(specErr.section);
        setActionError(specErr.message);
        return;
      }
      if (!detail.desired && !detail.reported_local) {
        setBlindSaveSpec(spec);
        return;
      }
      await performSave(spec);
    } catch (cause: unknown) {
      const formErr = extractFirstFormError(cause);
      if (formErr) {
        setSection(formErr.section);
        setActionError(formErr.message);
        return;
      }
      setActionError(errorText(cause, '保存设备参数失败'));
    }
  };

  const handleReadLive = async () => {
    if (readingLive) return;
    setReadingLive(true);
    setActionError('');
    try {
      const updated = await readLiveDeviceConfig(deviceID);
      setDetail(updated);
      if (!updated.desired && !form.isFieldsTouched()) {
        applyFormFromReply(updated);
        message.success('已读取实机参数并预填表单');
      } else {
        message.success('已读取实机当前参数');
      }
    } catch (cause: unknown) {
      setActionError(errorText(cause, '读取实机参数失败'));
    } finally {
      setReadingLive(false);
    }
  };

  const handleRetry = async () => {
    if (retrying) return;
    setRetrying(true);
    setActionError('');
    try {
      const updated = await retryDeviceConfigSync(deviceID);
      setDetail(updated);
      if (updated.sync_status === 'synced') {
        message.success('参数重新下发成功');
      } else if (updated.sync_status === 'failed') {
        message.warning(updated.last_error_msg || '设备拒绝参数设置');
      } else {
        message.info('已重新标记待同步');
      }
      onComplete?.();
    } catch (cause: unknown) {
      setActionError(errorText(cause, '重新下发失败'));
    } finally {
      setRetrying(false);
    }
  };

  const confirmRemoteControl = async () => {
    if (rcSending) return;
    setRcSending(true);
    setRcError('');
    try {
      const reply = await sendDeviceRemoteControl(deviceID, {
        action: rcAction,
        use_new_upgrade_id: rcAction !== 'reset' && useNewUpgradeID,
        upgrade_id: rcAction !== 'reset' && useNewUpgradeID ? upgradeID.trim() : undefined,
      });
      message.success(reply.message || '远程控制指令已发送');
      setRcConfirmOpen(false);
      void load();
    } catch (cause: unknown) {
      setRcError(errorText(cause, '下发远程控制失败'));
    } finally {
      setRcSending(false);
    }
  };

  const busy = saving || readingLive || retrying || rcSending;
  const statusMeta = detail ? SYNC_STATUS_META[detail.sync_status] : SYNC_STATUS_META.unconfigured;

  return (
    <MobileDetailView
      open
      onBack={() => { if (!busy) onBack(); }}
      title={`参数设置 · ${deviceID}`}
      footer={
        detail && (
          <div style={{ display: 'flex', gap: 8, width: '100%' }}>
            <Button
              block
              icon={<CloudDownloadOutlined />}
              loading={readingLive}
              disabled={!detail.online || busy}
              onClick={() => void handleReadLive()}
            >
              实机读取
            </Button>
            {canOperate && (
              <Button
                block
                type="primary"
                icon={<SaveOutlined />}
                loading={saving}
                disabled={busy}
                onClick={() => void handleSave()}
              >
                保存并下发
              </Button>
            )}
          </div>
        )
      }
    >
      {loading && <div style={{ padding: 48, textAlign: 'center' }}><Spin tip="正在读取设备参数" /></div>}
      {loadError && <LoadError title="设备参数加载失败" detail={loadError} onRetry={() => void load()} />}
      {actionError && <Alert type="error" showIcon message={actionError} style={{ marginBottom: 10 }} />}

      {detail && (
        <Space direction="vertical" size={10} style={{ width: '100%' }}>
          <div className="wh-mob-card">
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, alignItems: 'center', justifyContent: 'space-between', marginBottom: 6 }}>
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, alignItems: 'center' }}>
                <Tag color={detail.online ? 'green' : 'default'}>{detail.online ? '在线' : '离线'}</Tag>
                <Tag color={statusMeta.color}>{statusMeta.label}</Tag>
                {detail.has_charging_port && <Tag color="blue">充电中</Tag>}
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  版本 v{detail.desired_version}
                </Typography.Text>
                {detail.source_template_name && (
                  <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                    模板：{detail.source_template_name}
                  </Typography.Text>
                )}
              </div>
              {canOperate && detail.sync_status !== 'unconfigured' && (
                <Button size="small" icon={<RedoOutlined />} loading={retrying} disabled={busy} onClick={() => void handleRetry()}>
                  重新下发
                </Button>
              )}
            </div>
            {detail.sync_status === 'failed' && (
              <Alert
                type="error"
                showIcon
                style={{ marginBottom: 8 }}
                message={detail.last_error_msg || '设备拒绝了部分参数，请检查后重试'}
              />
            )}
            {!detail.desired && (
              <Alert
                type={detail.reported_local ? 'info' : 'warning'}
                showIcon
                style={{ marginBottom: 8 }}
                message={
                  detail.reported_local
                    ? '尚无期望配置，已按实机快照预填，保存后生效。'
                    : '尚无期望配置与实机快照，表单为平台默认值，建议先读取实机。'
                }
              />
            )}
            {detail.reported_local && diffs.length > 0 && (
              <Alert
                type="warning"
                showIcon
                message={`与实机快照有 ${diffs.length} 项差异`}
                action={
                  canOperate && (
                    <Button
                      size="small"
                      onClick={() => {
                        const base = detail.desired ?? detail.defaults ?? createDefaultDeviceConfigSpec();
                        form.setFieldsValue(specToFormValues({
                          ...base,
                          local: detail.reported_local!,
                          remove_power_deciwatts: detail.reported_remove_power_deciwatts ?? base.remove_power_deciwatts,
                        }));
                        setImportedTemplateID(undefined);
                        message.info('已按实机值填充表单');
                      }}
                    >
                      采纳实机
                    </Button>
                  )
                }
              />
            )}
          </div>

          {canOperate && templates.length > 0 && (
            <div className="wh-mob-card">
              <Typography.Text strong style={{ display: 'block', marginBottom: 6, fontSize: 13 }}>
                套用参数模板（本地填入）
              </Typography.Text>
              <Select
                style={{ width: '100%' }}
                placeholder="选择已保存模板快速填充"
                allowClear
                value={importedTemplateID}
                options={templates.map((t) => ({ value: t.id, label: t.name }))}
                onChange={(tplID) => {
                  const hit = templates.find((item) => item.id === tplID);
                  if (!hit) {
                    setImportedTemplateID(undefined);
                    return;
                  }
                  form.setFieldsValue(specToFormValues(hit.config));
                  setImportedTemplateID(hit.id);
                  message.info(`已填充模板「${hit.name}」`);
                }}
              />
            </div>
          )}

          <div className="wh-mob-pill-wrap" role="tablist" aria-label="参数分组">
            {SECTIONS.map((item) => {
              const active = section === item.key;
              return (
                <button
                  key={item.key}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  className={`wh-mob-pill${active ? ' is-active' : ''}`}
                  onClick={() => setSection(item.key)}
                >
                  {item.label}
                </button>
              );
            })}
          </div>

          <div className="wh-mob-card">
            <Form
              form={form}
              layout="vertical"
              disabled={!canOperate || busy}
              onValuesChange={() => {
                if (importedTemplateID !== undefined) setImportedTemplateID(undefined);
              }}
            >
              <DeviceConfigFormFields form={form} disabled={!canOperate || busy} compact activeSection={section} diffs={diffs} />
            </Form>
          </div>

          {canOperate && section === 'heartbeat' && (
            <div className="wh-mob-card">
              <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginBottom: 8, fontWeight: 600 }}>
                <ThunderboltOutlined style={{ color: '#cf1322' }} />
                <span>远程控制（0xA2）</span>
              </div>
              {(!detail.online || detail.has_charging_port) && (
                <Alert
                  type="warning"
                  showIcon
                  style={{ marginBottom: 10 }}
                  message={
                    !detail.online
                      ? '设备当前离线，仅在线设备可执行远程复位或升级。'
                      : '设备当前有端口正在充电，服务端严格禁止执行 0xA2 复位或升级。'
                  }
                />
              )}
              <Radio.Group
                value={rcAction}
                onChange={(e) => {
                  const next = e.target.value as RemoteControlAction;
                  setRcAction(next);
                  if (next === 'reset') {
                    setUseNewUpgradeID(false);
                    setUpgradeID('');
                  }
                }}
              >
                <Space direction="vertical" style={{ marginBottom: 10 }}>
                  {REMOTE_CONTROL_OPTIONS.map((opt) => (
                    <Radio key={opt.value} value={opt.value}>{opt.label}</Radio>
                  ))}
                </Space>
              </Radio.Group>
              {rcAction !== 'reset' && (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8, marginBottom: 10 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                    <span>使用新升级 ID：</span>
                    <Switch
                      checked={useNewUpgradeID}
                      onChange={(checked) => {
                        setUseNewUpgradeID(checked);
                        if (!checked) setUpgradeID('');
                      }}
                    />
                  </div>
                  {useNewUpgradeID && (
                    <Input
                      maxLength={8}
                      placeholder="1–8 位可见 ASCII，如 SH10SP09"
                      value={upgradeID}
                      onChange={(e) => setUpgradeID(e.target.value)}
                    />
                  )}
                </div>
              )}
              <Button
                block
                danger
                disabled={!detail.online || detail.has_charging_port || busy}
                onClick={() => {
                  const bad = validateUpgradeID(upgradeID, useNewUpgradeID, rcAction);
                  if (bad) {
                    setActionError(bad);
                    return;
                  }
                  setRcError('');
                  setRcConfirmOpen(true);
                }}
              >
                下发 0xA2 远程控制
              </Button>
            </div>
          )}
        </Space>
      )}

      <MobileConfirmSheet
        open={rcConfirmOpen}
        onClose={() => { if (!rcSending) setRcConfirmOpen(false); }}
        onConfirm={() => void confirmRemoteControl()}
        title="确认执行 0xA2 远程控制"
        danger
        loading={rcSending}
        error={rcError}
        confirmText="确认下发控制"
        summary={
          <div>
            <div>设备编号：{deviceID}</div>
            <div>指令：{REMOTE_CONTROL_OPTIONS.find((o) => o.value === rcAction)?.label}</div>
            {rcAction !== 'reset' && useNewUpgradeID && <div>新升级 ID：{upgradeID.trim()}</div>}
          </div>
        }
        warning="按 DC589 协议，主板复位或升级成功时不回复应答帧，将直接断开并重新上线。"
      />

      <MobileConfirmSheet
        open={Boolean(blindSaveSpec)}
        onClose={() => { if (!saving) setBlindSaveSpec(null); }}
        onConfirm={() => { if (blindSaveSpec) void performSave(blindSaveSpec); }}
        title="确认首次写入整表参数"
        loading={saving}
        error=""
        confirmText="确认下发"
        summary={<div>设备编号：{deviceID}</div>}
        warning="当前设备尚无期望配置与实机快照，直接提交将把页面默认值（含分体板密码与功率档位）完整写入主板，建议先读取实机参数后再修改。"
      />
    </MobileDetailView>
  );
}
