import { Alert, App, Button, Form, Modal, Radio, Select, Space, Table, Tag, Typography } from 'antd';
import { useEffect, useState } from 'react';
import { apiGet } from '../api/client';
import {
  batchApplyDeviceConfig,
  listDeviceParamTemplates,
  type BatchApplyConfigReply,
  type ConfigTemplateEntity,
} from '../api/deviceConfig';
import { errorText } from '../api/errorMessage';
import {
  ALL_DEVICE_CONFIG_SECTIONS,
  DeviceConfigFormFields,
  extractFirstFormError,
  type DeviceConfigSectionKey,
} from '../components/DeviceConfigFormFields';
import { useAdminSession } from '../context/AdminSessionContext';
import {
  createDefaultDeviceConfigSpec,
  formValuesToSpec,
  specToFormValues,
  SYNC_STATUS_META,
  validateDeviceConfigSpecDetail,
  type DeviceConfigFormValues,
} from '../utils/deviceConfig';

interface StationOption {
  id: number;
  name: string;
}

export default function DeviceBatchConfigModal({
  open,
  selectedDeviceIDs,
  defaultStationID,
  fixedTemplate,
  canReadStations,
  onClose,
  onComplete,
}: {
  open: boolean;
  selectedDeviceIDs: string[];
  defaultStationID?: number;
  fixedTemplate?: ConfigTemplateEntity;
  canReadStations?: boolean;
  onClose: () => void;
  onComplete?: () => void;
}) {
  const { message } = App.useApp();
  const { hasPermission } = useAdminSession();
  const effectiveCanReadStations = canReadStations ?? hasPermission('station.read');
  const [form] = Form.useForm<DeviceConfigFormValues>();
  const [targetType, setTargetType] = useState<'devices' | 'station'>(
    selectedDeviceIDs.length > 0 && !fixedTemplate ? 'devices' : 'station',
  );
  const [stationID, setStationID] = useState<number | undefined>(defaultStationID);
  const [sourceType, setSourceType] = useState<'template' | 'custom'>('template');
  const [templateID, setTemplateID] = useState<number | undefined>(fixedTemplate?.id);
  const [templates, setTemplates] = useState<ConfigTemplateEntity[]>([]);
  const [stations, setStations] = useState<StationOption[]>([]);
  const [expandedSections, setExpandedSections] = useState<DeviceConfigSectionKey[]>(ALL_DEVICE_CONFIG_SECTIONS);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState('');
  const [outcome, setOutcome] = useState<BatchApplyConfigReply>();

  useEffect(() => {
    if (!open) return;
    setOutcome(undefined);
    setSubmitError('');
    setExpandedSections(ALL_DEVICE_CONFIG_SECTIONS);
    setTargetType(selectedDeviceIDs.length > 0 && !fixedTemplate ? 'devices' : 'station');
    setStationID(defaultStationID);
    setSourceType('template');
    setTemplateID(fixedTemplate?.id);
    form.setFieldsValue(specToFormValues(createDefaultDeviceConfigSpec()));
    const tplPromise = fixedTemplate
      ? Promise.resolve([fixedTemplate])
      : listDeviceParamTemplates({ page: 1, page_size: 100 })
          .then((r) => r.items || [])
          .catch(() => [] as ConfigTemplateEntity[]);
    const stPromise = effectiveCanReadStations
      ? apiGet<{ items: StationOption[] }>('/api/v1/admin/stations', { page: 1, page_size: 100 })
          .then((r) => r.items || [])
          .catch(() => [] as StationOption[])
      : Promise.resolve([] as StationOption[]);
    void Promise.all([tplPromise, stPromise]).then(([tplList, stList]) => {
      setTemplates(tplList);
      setStations(stList);
    });
  }, [defaultStationID, effectiveCanReadStations, fixedTemplate, form, open, selectedDeviceIDs.length]);

  const handleSubmit = async () => {
    if (submitting) return;
    setSubmitError('');
    if (targetType === 'devices' && selectedDeviceIDs.length === 0) {
      setSubmitError('请先勾选至少一台设备');
      return;
    }
    if (targetType === 'station' && !stationID) {
      setSubmitError('请选择目标站点');
      return;
    }
    if (sourceType === 'template' && !templateID) {
      setSubmitError('请选择一个参数模板');
      return;
    }
    try {
      let customSpec;
      if (sourceType === 'custom') {
        const vals = await form.validateFields();
        customSpec = formValuesToSpec(vals);
        const bad = validateDeviceConfigSpecDetail(customSpec);
        if (bad) {
          setExpandedSections((prev) => (prev.includes(bad.section) ? prev : [...prev, bad.section]));
          setSubmitError(bad.message);
          return;
        }
      }
      setSubmitting(true);
      const reply = await batchApplyDeviceConfig({
        device_ids: targetType === 'devices' ? selectedDeviceIDs : undefined,
        station_id: targetType === 'station' ? stationID : undefined,
        template_id: sourceType === 'template' ? templateID : undefined,
        config: sourceType === 'custom' ? customSpec : undefined,
      });
      setOutcome(reply);
      const hasPendingError = reply.items.some((item) => item.sync_status === 'pending' && Boolean(item.error_msg));
      const summaryMsg = `批量任务完成：成功 ${reply.synced_count} 台，待同步 ${reply.pending_count} 台，失败 ${reply.failed_count} 台`;
      if (reply.failed_count > 0 || hasPendingError) {
        message.warning(summaryMsg);
      } else {
        message.success(summaryMsg);
      }
      onComplete?.();
    } catch (cause: unknown) {
      const formErr = extractFirstFormError(cause);
      if (formErr) {
        setExpandedSections((prev) => (prev.includes(formErr.section) ? prev : [...prev, formErr.section]));
        setSubmitError(formErr.message);
        return;
      }
      setSubmitError(errorText(cause, '批量下发参数失败'));
    } finally {
      setSubmitting(false);
    }
  };

  const stationSelectionAllowed = effectiveCanReadStations || Boolean(defaultStationID);
  const outcomeHasPendingError = Boolean(
    outcome?.items.some((item) => item.sync_status === 'pending' && Boolean(item.error_msg)),
  );

  return (
    <Modal
      open={open}
      title={fixedTemplate ? `套用模板「${fixedTemplate.name}」` : '批量下发设备参数'}
      width={720}
      onCancel={() => { if (!submitting) onClose(); }}
      footer={
        outcome ? (
          <Button type="primary" onClick={onClose}>
            完成
          </Button>
        ) : (
          <Space>
            <Button disabled={submitting} onClick={onClose}>取消</Button>
            <Button type="primary" loading={submitting} onClick={() => void handleSubmit()}>
              确认快照下发
            </Button>
          </Space>
        )
      }
    >
      {submitError && <Alert type="error" showIcon message={submitError} style={{ marginBottom: 12 }} />}

      {!outcome ? (
        <Space direction="vertical" size={14} style={{ width: '100%' }}>
          <Alert
            type="info"
            showIcon
            message="套用即快照拷贝：系统将参数快照保存到各台设备，在线设备立即下发，离线设备记为待同步；后续修改模板不会影响本次已套用的设备。"
          />

          {!fixedTemplate && (
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>目标设备范围</Typography.Text>
              <Radio.Group value={targetType} onChange={(e) => setTargetType(e.target.value as 'devices' | 'station')}>
                <Radio value="devices" disabled={selectedDeviceIDs.length === 0}>
                  已勾选设备（{selectedDeviceIDs.length} 台）
                </Radio>
                <Radio value="station" disabled={!stationSelectionAllowed}>
                  按站点批量下发
                </Radio>
              </Radio.Group>
            </div>
          )}

          {targetType === 'station' && (
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>选择站点</Typography.Text>
              {!stationSelectionAllowed ? (
                <Alert
                  type="warning"
                  showIcon
                  message="当前账号缺少站点读取权限（station.read），请在设备列表勾选设备后批量下发。"
                />
              ) : (
                <Select
                  aria-label="选择目标站点"
                  style={{ width: '100%' }}
                  placeholder="请选择要整站下发参数的站点"
                  disabled={!effectiveCanReadStations && Boolean(defaultStationID)}
                  value={stationID}
                  onChange={setStationID}
                  showSearch
                  optionFilterProp="label"
                  options={stations.map((s) => ({ value: s.id, label: `${s.name}（#${s.id}）` }))}
                />
              )}
            </div>
          )}

          {!fixedTemplate && (
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>参数来源</Typography.Text>
              <Radio.Group value={sourceType} onChange={(e) => setSourceType(e.target.value as 'template' | 'custom')}>
                <Radio value="template">使用参数模板</Radio>
                <Radio value="custom">自定义填写</Radio>
              </Radio.Group>
            </div>
          )}

          {sourceType === 'template' && (
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>选择参数模板</Typography.Text>
              <Select
                aria-label="选择参数模板"
                style={{ width: '100%' }}
                placeholder="请选择参数模板"
                disabled={Boolean(fixedTemplate)}
                value={templateID}
                onChange={setTemplateID}
                options={templates.map((t) => ({ value: t.id, label: t.description ? `${t.name}（${t.description}）` : t.name }))}
              />
            </div>
          )}

          {sourceType === 'custom' && (
            <Form form={form} layout="vertical">
              <DeviceConfigFormFields
                form={form}
                expandedKeys={expandedSections}
                onExpandedKeysChange={setExpandedSections}
              />
            </Form>
          )}
        </Space>
      ) : (
        <Space direction="vertical" size={12} style={{ width: '100%' }}>
          <Alert
            type={outcome.failed_count > 0 || outcomeHasPendingError ? 'warning' : 'success'}
            showIcon
            message={`共处理 ${outcome.total} 台：已同步 ${outcome.synced_count} 台，待同步 ${outcome.pending_count} 台，失败 ${outcome.failed_count} 台`}
          />
          <Table
            size="small"
            rowKey="device_id"
            pagination={false}
            scroll={{ y: 320 }}
            dataSource={outcome.items}
            columns={[
              { title: '设备编号', dataIndex: 'device_id' },
              { title: '在线', dataIndex: 'online', render: (v: boolean) => <Tag color={v ? 'green' : 'default'}>{v ? '在线' : '离线'}</Tag> },
              {
                title: '同步状态',
                dataIndex: 'sync_status',
                render: (s: keyof typeof SYNC_STATUS_META, record) =>
                  s === 'pending' && record.error_msg ? (
                    <Tag color="warning">待同步（异常）</Tag>
                  ) : (
                    <Tag color={SYNC_STATUS_META[s]?.color || 'default'}>{SYNC_STATUS_META[s]?.label || s}</Tag>
                  ),
              },
              { title: '结果说明', dataIndex: 'error_msg', render: (v?: string | null) => v || '—' },
            ]}
          />
        </Space>
      )}
    </Modal>
  );
}
