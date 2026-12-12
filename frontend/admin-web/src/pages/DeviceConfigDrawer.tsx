import {
  CloudDownloadOutlined,
  ExclamationCircleOutlined,
  RedoOutlined,
  SaveOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';
import { Alert, App, Button, Card, Drawer, Form, Input, Radio, Select, Space, Spin, Switch, Tag, Typography } from 'antd';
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
} from '../api/deviceConfig';
import { errorText } from '../api/errorMessage';
import {
  ALL_DEVICE_CONFIG_SECTIONS,
  DeviceConfigFormFields,
  extractFirstFormError,
  type DeviceConfigSectionKey,
} from '../components/DeviceConfigFormFields';
import { LoadError } from '../components/LoadError';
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
} from '../utils/deviceConfig';

export default function DeviceConfigDrawer({
  deviceID,
  canOperate,
  onClose,
  onComplete,
}: {
  deviceID: string;
  canOperate: boolean;
  onClose: () => void;
  onComplete?: () => void;
}) {
  const { message, modal } = App.useApp();
  const [form] = Form.useForm<DeviceConfigFormValues>();
  const [detail, setDetail] = useState<DeviceConfigReply>();
  const [templates, setTemplates] = useState<ConfigTemplateEntity[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [actionError, setActionError] = useState('');
  const [saving, setSaving] = useState(false);
  const [readingLive, setReadingLive] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [expandedSections, setExpandedSections] = useState<DeviceConfigSectionKey[]>(ALL_DEVICE_CONFIG_SECTIONS);
  const [importedTemplateID, setImportedTemplateID] = useState<number>();

  const [rcAction, setRcAction] = useState<RemoteControlAction>('reset');
  const [useNewUpgradeID, setUseNewUpgradeID] = useState(false);
  const [upgradeID, setUpgradeID] = useState('');
  const [rcSending, setRcSending] = useState(false);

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
      const currentSpec = formValuesToSpec(watchedValues as DeviceConfigFormValues);
      return computeDeviceConfigDiffs(currentSpec, detail.reported_local, detail.reported_remove_power_deciwatts);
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
      setActionError(errorText(cause, '保存或下发参数失败'));
    } finally {
      setSaving(false);
    }
  };

  const handleSaveAndSync = async () => {
    if (!detail || saving) return;
    setActionError('');
    try {
      const vals = await form.validateFields();
      const spec = formValuesToSpec(vals);
      const specErr = validateDeviceConfigSpecDetail(spec);
      if (specErr) {
        setExpandedSections((prev) => (prev.includes(specErr.section) ? prev : [...prev, specErr.section]));
        setActionError(specErr.message);
        return;
      }
      if (!detail.desired && !detail.reported_local) {
        modal.confirm({
          title: '确认首次写入整表参数',
          icon: <ExclamationCircleOutlined />,
          content: '当前设备尚无期望配置与实机快照，直接提交将把当前默认值（含分体板密码与功率档位）完整写入主板。建议先点击「从实机读取」获取现有参数后再修改；确定继续覆盖下发吗？',
          okText: '确认下发',
          cancelText: '取消',
          onOk: () => performSave(spec),
        });
        return;
      }
      await performSave(spec);
    } catch (cause: unknown) {
      const formErr = extractFirstFormError(cause);
      if (formErr) {
        setExpandedSections((prev) => (prev.includes(formErr.section) ? prev : [...prev, formErr.section]));
        setActionError(formErr.message);
        return;
      }
      setActionError(errorText(cause, '保存或下发参数失败'));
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
        message.success('已读取实机当前参数并预填至表单');
      } else {
        message.success('已读取实机当前参数快照');
      }
    } catch (cause: unknown) {
      setActionError(errorText(cause, '从实机读取参数失败'));
    } finally {
      setReadingLive(false);
    }
  };

  const handleAdoptReported = () => {
    if (!detail?.reported_local) return;
    const base = detail.desired ?? detail.defaults ?? createDefaultDeviceConfigSpec();
    form.setFieldsValue(
      specToFormValues({
        ...base,
        local: detail.reported_local,
        remove_power_deciwatts: detail.reported_remove_power_deciwatts ?? base.remove_power_deciwatts,
      }),
    );
    setImportedTemplateID(undefined);
    message.info('已将实机快照填入编辑表单，保存后生效');
  };

  const handleRetrySync = async () => {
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
        message.info('已重置待同步状态');
      }
      onComplete?.();
    } catch (cause: unknown) {
      setActionError(errorText(cause, '重试下发失败'));
    } finally {
      setRetrying(false);
    }
  };

  const handleSendRemoteControl = () => {
    if (!detail) return;
    const bad = validateUpgradeID(upgradeID, useNewUpgradeID, rcAction);
    if (bad) {
      setActionError(bad);
      return;
    }
    const opt = REMOTE_CONTROL_OPTIONS.find((item) => item.value === rcAction);
    modal.confirm({
      title: `确认执行：${opt?.label || rcAction}`,
      icon: <ExclamationCircleOutlined />,
      content: (
        <div>
          <p>目标设备：{detail.device_id}</p>
          <p>提示：按 DC589 协议，主板执行复位或升级成功时不回复应答帧，将直接断开并重新注册上线。</p>
          {rcAction !== 'reset' && useNewUpgradeID && <p>新升级 ID：{upgradeID.trim()}</p>}
        </div>
      ),
      okText: '确认下发',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        setRcSending(true);
        setActionError('');
        try {
          const reply = await sendDeviceRemoteControl(deviceID, {
            action: rcAction,
            use_new_upgrade_id: rcAction !== 'reset' && useNewUpgradeID,
            upgrade_id: rcAction !== 'reset' && useNewUpgradeID ? upgradeID.trim() : undefined,
          });
          message.success(reply.message || '远程控制指令已送达设备');
          void load();
        } catch (cause: unknown) {
          setActionError(errorText(cause, '下发远程控制指令失败'));
        } finally {
          setRcSending(false);
        }
      },
    });
  };

  const statusMeta = detail ? SYNC_STATUS_META[detail.sync_status] : SYNC_STATUS_META.unconfigured;
  const busy = saving || readingLive || retrying || rcSending;

  return (
    <Drawer
      title={`设备参数设置 · ${deviceID}`}
      open
      width={760}
      onClose={() => { if (!busy) onClose(); }}
      destroyOnClose
      extra={
        <Space>
          <Button
            icon={<CloudDownloadOutlined />}
            loading={readingLive}
            disabled={loading || !detail?.online || busy}
            onClick={() => void handleReadLive()}
          >
            从实机读取
          </Button>
          {canOperate && detail && detail.sync_status !== 'unconfigured' && (
            <Button
              icon={<RedoOutlined />}
              loading={retrying}
              disabled={loading || busy}
              onClick={() => void handleRetrySync()}
            >
              重新下发
            </Button>
          )}
          {canOperate && (
            <Button
              type="primary"
              icon={<SaveOutlined />}
              loading={saving}
              disabled={loading || !detail || busy}
              onClick={() => void handleSaveAndSync()}
            >
              保存并下发
            </Button>
          )}
        </Space>
      }
    >
      {loading && <div style={{ padding: 48, textAlign: 'center' }}><Spin tip="正在读取设备参数状态" /></div>}
      {loadError && <LoadError title="设备参数加载失败" detail={loadError} onRetry={() => void load()} />}
      {actionError && <Alert type="error" showIcon message={actionError} style={{ marginBottom: 12 }} />}

      {detail && (
        <Space direction="vertical" size={12} style={{ width: '100%' }}>
          <Card size="small">
            <Space wrap style={{ width: '100%', justifyContent: 'space-between' }}>
              <Space wrap>
                <Tag color={detail.online ? 'green' : 'default'}>{detail.online ? '设备在线' : '设备离线'}</Tag>
                <Tag color={statusMeta.color}>{statusMeta.label}</Tag>
                {detail.has_charging_port && <Tag color="blue">有端口充电中</Tag>}
                <Typography.Text type="secondary">期望版本 v{detail.desired_version}</Typography.Text>
                {detail.source_template_name && (
                  <Typography.Text type="secondary">来源模板：{detail.source_template_name}</Typography.Text>
                )}
              </Space>
              {detail.reported_at && (
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  实机快照时间：{new Date(detail.reported_at).toLocaleString()}
                </Typography.Text>
              )}
            </Space>
            {detail.sync_status === 'failed' && detail.last_error_msg && (
              <Alert
                type="error"
                showIcon
                style={{ marginTop: 8 }}
                message={`设备拒绝部分参数${detail.last_error_code != null ? `（错误码 ${detail.last_error_code}）` : ''}：${detail.last_error_msg}`}
              />
            )}
            {!detail.desired && (
              <Alert
                type={detail.reported_local ? 'info' : 'warning'}
                showIcon
                style={{ marginTop: 8 }}
                message={
                  detail.reported_local
                    ? '当前尚无期望配置，表单已优先按实机快照预填，保存并下发后生效。'
                    : '当前设备尚无期望配置与实机快照，表单为平台默认值，建议先从实机读取参数。'
                }
              />
            )}
            {detail.reported_local && diffs.length > 0 && (
              <Alert
                type="warning"
                showIcon
                style={{ marginTop: 8 }}
                message={`当前编辑值与实机快照有 ${diffs.length} 项不一致`}
                action={
                  canOperate && (
                    <Button size="small" onClick={handleAdoptReported}>
                      以实机值填充表单
                    </Button>
                  )
                }
              />
            )}
          </Card>

          {canOperate && templates.length > 0 && (
            <Card size="small" title="从参数模板导入">
              <Select
                style={{ width: '100%' }}
                placeholder="选择一个已保存的参数模板快速填入下方表单（仅填入本地编辑，保存后生效）"
                allowClear
                value={importedTemplateID}
                options={templates.map((tpl) => ({ value: tpl.id, label: tpl.description ? `${tpl.name}（${tpl.description}）` : tpl.name }))}
                onChange={(tplID) => {
                  const hit = templates.find((item) => item.id === tplID);
                  if (!hit) {
                    setImportedTemplateID(undefined);
                    return;
                  }
                  form.setFieldsValue(specToFormValues(hit.config));
                  setImportedTemplateID(hit.id);
                  message.info(`已填入模板「${hit.name}」，请确认后点击「保存并下发」`);
                }}
              />
            </Card>
          )}

          <Form
            form={form}
            layout="vertical"
            disabled={!canOperate || busy}
            onValuesChange={() => {
              if (importedTemplateID !== undefined) setImportedTemplateID(undefined);
            }}
          >
            <DeviceConfigFormFields
              form={form}
              disabled={!canOperate || busy}
              expandedKeys={expandedSections}
              onExpandedKeysChange={setExpandedSections}
              diffs={diffs}
            />
          </Form>

          {canOperate && (
            <Card
              size="small"
              title={<Space><ThunderboltOutlined style={{ color: '#cf1322' }} /><span>远程控制（0xA2 断电重启 / OTA 升级）</span></Space>}
            >
              {(detail.has_charging_port || !detail.online) && (
                <Alert
                  type="warning"
                  showIcon
                  style={{ marginBottom: 12 }}
                  message={
                    !detail.online
                      ? '设备当前离线，0xA2 远程控制仅限在线实时触发，不排队下发。'
                      : '当前设备存在正在充电的端口，服务端严格禁止执行 0xA2 复位或升级，请先结束在充订单。'
                  }
                />
              )}
              <Space direction="vertical" size={10} style={{ width: '100%' }}>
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
                  <Space direction="vertical">
                    {REMOTE_CONTROL_OPTIONS.map((opt) => (
                      <Radio key={opt.value} value={opt.value}>
                        <span>{opt.label}</span>
                        <Typography.Text type="secondary" style={{ marginLeft: 8, fontSize: 12 }}>
                          {opt.hint}
                        </Typography.Text>
                      </Radio>
                    ))}
                  </Space>
                </Radio.Group>
                {rcAction !== 'reset' && (
                  <Space wrap>
                    <span>使用新升级 ID：</span>
                    <Switch
                      checked={useNewUpgradeID}
                      onChange={(checked) => {
                        setUseNewUpgradeID(checked);
                        if (!checked) setUpgradeID('');
                      }}
                    />
                    {useNewUpgradeID && (
                      <Input
                        style={{ width: 200 }}
                        maxLength={8}
                        placeholder="1–8 位可见 ASCII，如 SH10SP09"
                        value={upgradeID}
                        onChange={(e) => setUpgradeID(e.target.value)}
                      />
                    )}
                  </Space>
                )}
                <Button
                  danger
                  loading={rcSending}
                  disabled={!detail.online || detail.has_charging_port || busy}
                  onClick={handleSendRemoteControl}
                >
                  执行 0xA2 远程控制
                </Button>
              </Space>
            </Card>
          )}
        </Space>
      )}
    </Drawer>
  );
}
