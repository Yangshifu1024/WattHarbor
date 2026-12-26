import { EditOutlined, EnvironmentOutlined, FundOutlined, PoweroffOutlined, SendOutlined, SlidersOutlined } from '@ant-design/icons';
import { Alert, App, Button, Descriptions, Form, Input, Radio, Select, Space, Spin, Tag, Typography } from 'antd';
import axios from 'axios';
import dayjs, { type Dayjs } from 'dayjs';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { adminSession, apiGet, apiPut } from '../../api/client';
import {
  batchApplyDeviceConfig,
  listDeviceParamTemplates,
  type BatchApplyConfigReply,
  type ConfigTemplateEntity,
} from '../../api/deviceConfig';
import { errorText } from '../../api/errorMessage';
import { ADMIN_SESSION_EVENT } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import DeviceCreate from '../../pages/DeviceCreate';
import { SYNC_STATUS_META } from '../../utils/deviceConfig';
import { lastOnlineText, onlineStatusTag, signalStrengthText } from '../../utils/deviceTelemetry';
import MobileDeviceConfig from './MobileDeviceConfig';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobilePortMatrix, type MobilePortState } from '../components/MobilePortMatrix';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

export interface MobileDeviceRecord {
  id: number;
  device_id: string;
  station_id?: number;
  station_name?: string;
  vendor_id?: number;
  vendor_name?: string;
  online?: boolean;
  last_heartbeat_at?: string | null;
  runtime_available?: boolean;
  model?: string;
  status: string;
  signal_strength?: number | null;
  signal_at?: string | null;
  ports?: MobilePortState[] | null;
}

type DeviceDetails = {
  device_id: string;
  station_id?: number;
  station_name?: string;
  vendor_id?: number;
  vendor_name?: string;
  online?: boolean;
  protocol_adapter: string;
  runtime_available?: boolean;
  model?: string | null;
  serial_no?: string | null;
  warranty_until?: string | null;
  tags: string[];
  updated_at: string;
};

type DeviceEditFormValues = {
  model?: string;
  serial_no?: string;
  warranty_until?: string;
  tags: string[];
};

const statuses: Record<string, { label: string; color: string }> = {
  enabled: { label: '已启用', color: 'green' },
  disabled: { label: '已禁用', color: 'red' },
  retired: { label: '已退役', color: 'red' },
  fault: { label: '故障', color: 'volcano' },
};

function MobileDeviceEditView({
  deviceID,
  onClose,
  onComplete,
}: {
  deviceID: string;
  onClose: () => void;
  onComplete: () => void;
}) {
  const { message } = App.useApp();
  const [form] = Form.useForm<DeviceEditFormValues>();
  const [device, setDevice] = useState<DeviceDetails>();
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [saveError, setSaveError] = useState('');
  const [conflict, setConflict] = useState(false);
  const [saving, setSaving] = useState(false);
  const generation = useRef(0);
  const submitting = useRef(false);
  const session = useRef(adminSession.epoch());
  const onCloseRef = useRef(onClose);

  useEffect(() => {
    onCloseRef.current = onClose;
  }, [onClose]);

  const load = useCallback(async () => {
    const current = ++generation.current;
    const requestSession = session.current;
    setLoading(true);
    setLoadError('');
    setSaveError('');
    setConflict(false);
    setDevice(undefined);
    form.resetFields();
    try {
      const details = await apiGet<DeviceDetails>('/api/v1/admin/devices/' + encodeURIComponent(deviceID));
      if (current !== generation.current || requestSession !== adminSession.epoch()) return;
      if (
        !details.updated_at
        || !dayjs(details.updated_at).isValid()
        || !Array.isArray(details.tags)
        || details.tags.some((tag) => typeof tag !== 'string')
        || (details.warranty_until && !dayjs(details.warranty_until).isValid())
      ) {
        throw new Error('设备资料格式不完整，请重新加载后重试');
      }
      form.setFieldsValue({
        model: details.model || '',
        serial_no: details.serial_no || '',
        warranty_until: details.warranty_until ? dayjs(details.warranty_until).format('YYYY-MM-DDTHH:mm') : '',
        tags: details.tags,
      });
      setDevice(details);
    } catch (cause: unknown) {
      if (current === generation.current && requestSession === adminSession.epoch()) {
        setLoadError(cause instanceof Error ? cause.message : '设备资料读取失败');
      }
    } finally {
      if (current === generation.current && requestSession === adminSession.epoch()) setLoading(false);
    }
  }, [deviceID, form]);

  useEffect(() => {
    const current = ++generation.current;
    const requestSession = session.current;
    const controller = new AbortController();
    void apiGet<DeviceDetails>('/api/v1/admin/devices/' + encodeURIComponent(deviceID), undefined, controller.signal)
      .then((details) => {
        if (current !== generation.current || requestSession !== adminSession.epoch() || controller.signal.aborted) return;
        if (
          !details.updated_at
          || !dayjs(details.updated_at).isValid()
          || !Array.isArray(details.tags)
          || details.tags.some((tag) => typeof tag !== 'string')
          || (details.warranty_until && !dayjs(details.warranty_until).isValid())
        ) {
          throw new Error('设备资料格式不完整，请重新加载后重试');
        }
        form.setFieldsValue({
          model: details.model || '',
          serial_no: details.serial_no || '',
          warranty_until: details.warranty_until ? dayjs(details.warranty_until).format('YYYY-MM-DDTHH:mm') : '',
          tags: details.tags,
        });
        setDevice(details);
        setLoading(false);
      })
      .catch((cause: unknown) => {
        if (current === generation.current && requestSession === adminSession.epoch() && !controller.signal.aborted) {
          setLoadError(cause instanceof Error ? cause.message : '设备资料读取失败');
          setLoading(false);
        }
      });

    const closeExpiredEditor = () => {
      if (session.current !== adminSession.epoch()) {
        generation.current += 1;
        onCloseRef.current();
      }
    };
    window.addEventListener(ADMIN_SESSION_EVENT, closeExpiredEditor);
    window.addEventListener('storage', closeExpiredEditor);
    return () => {
      generation.current += 1;
      controller.abort();
      window.removeEventListener(ADMIN_SESSION_EVENT, closeExpiredEditor);
      window.removeEventListener('storage', closeExpiredEditor);
    };
  }, [deviceID, form]);

  const save = async () => {
    if (submitting.current || loading || !device || conflict) return;
    const current = generation.current;
    const requestSession = session.current;
    submitting.current = true;
    setSaving(true);
    setSaveError('');
    try {
      const values = await form.validateFields();
      if (current !== generation.current || requestSession !== adminSession.epoch()) return;
      let warrantyISO: string | null = null;
      if (values.warranty_until) {
        const parsed: Dayjs = dayjs(values.warranty_until);
        const utcYear = parsed.toDate().getUTCFullYear();
        if (!parsed.isValid() || utcYear < 1000 || utcYear > 9999) {
          throw new Error('请选择 1000–9999 年范围内的有效质保到期时间');
        }
        warrantyISO = parsed.toISOString();
      }
      await apiPut<DeviceDetails>('/api/v1/admin/devices/' + encodeURIComponent(deviceID), {
        model: values.model?.trim() || null,
        serial_no: values.serial_no?.trim() || null,
        warranty_until: warrantyISO,
        tags: (values.tags || []).map((tag) => tag.trim()),
        expected_updated_at: device.updated_at,
      });
      if (current !== generation.current || requestSession !== adminSession.epoch()) return;
      message.success('设备信息已保存');
      onClose();
      onComplete();
    } catch (cause: unknown) {
      if (current !== generation.current || requestSession !== adminSession.epoch()) return;
      if (cause && typeof cause === 'object' && 'errorFields' in cause) return;
      if (axios.isAxiosError(cause) && cause.response?.status === 409) {
        setConflict(true);
        setSaveError('设备信息已被其他操作修改，请重新加载最新信息后再编辑保存。');
      } else {
        setSaveError(cause instanceof Error ? cause.message : '设备信息保存失败，请稍后重试');
      }
    } finally {
      submitting.current = false;
      if (current === generation.current && requestSession === adminSession.epoch()) setSaving(false);
    }
  };

  return (
    <MobileDetailView
      open
      onBack={() => {
        if (!submitting.current) onClose();
      }}
      title="编辑设备信息"
      backLabel="返回设备"
      footer={
        <>
          <Button disabled={saving} onClick={() => !submitting.current && onClose()}>
            取消
          </Button>
          <Button
            type="primary"
            loading={saving}
            disabled={loading || !device || conflict}
            onClick={() => void save()}
          >
            保存修改
          </Button>
        </>
      }
    >
      {loading && (
        <div className="wh-mob-card" style={{ textAlign: 'center', padding: 32 }}>
          <Spin tip="正在读取设备资料" />
        </div>
      )}
      {loadError && <LoadError title="设备资料加载失败" detail={loadError} onRetry={() => void load()} />}
      {saveError && (
        <Alert
          type="error"
          showIcon
          style={{ marginBottom: 12 }}
          message={conflict ? '设备信息已更新' : '设备信息保存失败'}
          description={saveError}
          action={
            conflict && (
              <Button size="small" disabled={saving} onClick={() => void load()}>
                重新加载
              </Button>
            )
          }
        />
      )}
      {device && (
        <div className="wh-mob-card" style={{ marginBottom: 12 }}>
          <Descriptions
            size="small"
            column={1}
            items={[
              { key: 'device_id', label: '设备编号', children: <MobileCopyText text={device.device_id} label="设备编号" /> },
              {
                key: 'station',
                label: '所属站点',
                children: device.station_name || (device.station_id ? `站点 #${device.station_id}` : '未分配'),
              },
              {
                key: 'vendor',
                label: '厂商',
                children: device.runtime_available === false ? '暂不可读取' : device.vendor_name || '未登记',
              },
              {
                key: 'online',
                label: '在线状态',
                children: device.runtime_available === false ? '暂不可读取' : device.online ? '在线' : '离线',
              },
              {
                key: 'protocol',
                label: '通信协议',
                children: device.protocol_adapter === 'dc589' ? 'DC589' : device.protocol_adapter || '未登记',
              },
            ]}
          />
        </div>
      )}
      <div className="wh-mob-card" style={{ display: device ? 'block' : 'none' }}>
        <Form form={form} name="mobile_device_edit" layout="vertical" disabled={saving || conflict || loading || !device}>
          <Form.Item
            name="model"
            label="型号"
            rules={[
              {
                validator: (_, val?: string) =>
                  !val || Array.from(val.trim()).length <= 128
                    ? Promise.resolve()
                    : Promise.reject(new Error('型号最多 128 个字符')),
              },
            ]}
          >
            <Input maxLength={256} placeholder="设备型号（选填）" />
          </Form.Item>
          <Form.Item
            name="serial_no"
            label="序列号"
            rules={[
              {
                validator: (_, val?: string) =>
                  !val || Array.from(val.trim()).length <= 128
                    ? Promise.resolve()
                    : Promise.reject(new Error('序列号最多 128 个字符')),
              },
            ]}
          >
            <Input maxLength={256} placeholder="设备序列号（选填）" />
          </Form.Item>
          <Form.Item name="warranty_until" label="质保到期时间">
            <input type="datetime-local" aria-label="质保到期时间" className="wh-mob-native-date" />
          </Form.Item>
          <Form.Item
            name="tags"
            label="标签"
            extra="最多 20 项，每项最多 32 个字符。"
            rules={[
              {
                validator: (_, values: string[] = []) => {
                  const tags = values.map((tag) => tag.trim());
                  if (tags.length > 20) return Promise.reject(new Error('最多添加 20 个标签'));
                  if (tags.some((tag) => !tag || Array.from(tag).length > 32)) {
                    return Promise.reject(new Error('标签须为 1–32 个字符'));
                  }
                  if (new Set(tags).size !== tags.length) return Promise.reject(new Error('标签不能重复'));
                  return Promise.resolve();
                },
              },
            ]}
          >
            <Select mode="tags" maxCount={20} maxTagCount="responsive" placeholder="输入标签后按回车" allowClear />
          </Form.Item>
        </Form>
      </div>
    </MobileDetailView>
  );
}

/**
 * 移动端设备管理：
 * 支持独立路由（含 ?keyword= 深链）及站点工作台嵌入模式；
 * 提供在线/运营状态快筛、5 列可点击端口矩阵、60s 静默轮询原地合并、全屏编辑与启停确认 Sheet。
 */
export default function MobileDevices({
  station,
  embedded = false,
  onConfigure,
}: {
  station?: { id: number; name: string; status: string };
  embedded?: boolean;
  onConfigure?: (deviceID: string) => void;
} = {}) {
  const { message } = App.useApp();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const initialKeyword = embedded ? '' : searchParams.get('keyword')?.trim() || '';

  const [keywordInput, setKeywordInput] = useState(initialKeyword);
  const [keyword, setKeyword] = useState(initialKeyword);
  const [quickFilter, setQuickFilter] = useState('');
  const [filterOpen, setFilterOpen] = useState(false);
  const [statusFilter, setStatusFilter] = useState('');
  const [onlineFilter, setOnlineFilter] = useState('');
  const [permissions, setPermissions] = useState<string[]>([]);
  const [now, setNow] = useState(Date.now);
  const [editing, setEditing] = useState<string>();
  const [configuring, setConfiguring] = useState<string>();
  const [batchOpen, setBatchOpen] = useState(false);
  const [batchTargetType, setBatchTargetType] = useState<'station' | 'devices'>('station');
  const [batchStations, setBatchStations] = useState<{ id: number; name: string }[]>([]);
  const [batchTemplates, setBatchTemplates] = useState<ConfigTemplateEntity[]>([]);
  const [batchStationID, setBatchStationID] = useState<number | undefined>(station?.id);
  const [batchSelectedIDs, setBatchSelectedIDs] = useState<string[]>([]);
  const [batchTemplateID, setBatchTemplateID] = useState<number | undefined>();
  const [batchSubmitting, setBatchSubmitting] = useState(false);
  const [batchError, setBatchError] = useState('');
  const [batchOutcome, setBatchOutcome] = useState<BatchApplyConfigReply>();
  const [toggleTarget, setToggleTarget] = useState<MobileDeviceRecord | null>(null);
  const [toggleLoading, setToggleLoading] = useState(false);
  const [toggleError, setToggleError] = useState('');
  const operatingRef = useRef(false);
  const [filterForm] = Form.useForm<{ status?: string; online?: string }>();

  const effectiveStatus = useMemo(() => {
    if (quickFilter === 'status:fault') return 'fault';
    if (quickFilter === 'status:disabled') return 'disabled';
    return statusFilter;
  }, [quickFilter, statusFilter]);

  const effectiveOnline = useMemo(() => {
    if (quickFilter === 'online:true') return 'true';
    if (quickFilter === 'online:false') return 'false';
    return onlineFilter;
  }, [quickFilter, onlineFilter]);

  const list = useMobileListPagination<MobileDeviceRecord>({
    getKey: (item) => item.id,
    errorFallback: '设备读取失败',
    deps: [keyword, effectiveStatus, effectiveOnline, station?.id],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const params: Record<string, unknown> = {
          page,
          page_size: pageSize,
          keyword,
          status: effectiveStatus,
          station_id: station?.id,
        };
        if (effectiveOnline) params.online = effectiveOnline;
        const result = await apiGet<{
          items: MobileDeviceRecord[];
          total: number;
          permissions: string[];
        }>('/api/v1/admin/devices', params, signal);
        if (!signal.aborted) {
          setPermissions(Array.isArray(result.permissions) ? result.permissions : []);
          setNow(Date.now());
        }
        return result;
      },
      [effectiveOnline, effectiveStatus, keyword, station?.id],
    ),
  });

  useEffect(() => {
    const timer = window.setInterval(() => {
      setNow(Date.now());
      if (!operatingRef.current) void list.silentRefreshLoaded();
    }, 60_000);
    return () => window.clearInterval(timer);
  }, [list]);

  const confirmToggleStatus = async () => {
    if (!toggleTarget || operatingRef.current) return;
    operatingRef.current = true;
    setToggleLoading(true);
    setToggleError('');
    const session = adminSession.epoch();
    try {
      const nextStatus = toggleTarget.status === 'enabled' ? 'disabled' : 'enabled';
      await apiPut('/api/v1/admin/devices/' + encodeURIComponent(toggleTarget.device_id) + '/status', {
        status: nextStatus,
      });
      if (session !== adminSession.epoch()) return;
      message.success(toggleTarget.status === 'enabled' ? '设备已禁用' : '设备已启用');
      setToggleTarget(null);
      await list.refresh();
    } catch (e: unknown) {
      if (session === adminSession.epoch()) {
        setToggleError(errorText(e, '运营状态保存失败'));
      }
    } finally {
      operatingRef.current = false;
      setToggleLoading(false);
    }
  };

  const openStation = (device: MobileDeviceRecord, configure = false) => {
    if (!device.station_id) return;
    const params = new URLSearchParams({ station_id: String(device.station_id) });
    if (configure) params.set('device_id', device.device_id);
    navigate(`/stations?${params.toString()}`);
  };

  const quickPills = [
    { value: '', label: '全部' },
    { value: 'online:true', label: '在线' },
    { value: 'online:false', label: '离线' },
    { value: 'status:fault', label: '故障' },
    { value: 'status:disabled', label: '已禁用' },
  ];

  const advFilterCount = Number(Boolean(statusFilter)) + Number(Boolean(onlineFilter));
  const canReadStations = Boolean(station) || permissions.includes('station.read');
  const openBatchSheet = () => {
    setBatchOutcome(undefined);
    setBatchError('');
    setBatchTargetType(canReadStations ? 'station' : 'devices');
    setBatchStationID(station?.id);
    setBatchSelectedIDs([]);
    setBatchTemplateID(undefined);
    setBatchOpen(true);
    const tplPromise = listDeviceParamTemplates({ page: 1, page_size: 100 })
      .then((r) => r.items || [])
      .catch(() => [] as ConfigTemplateEntity[]);
    const stPromise = station
      ? Promise.resolve([{ id: station.id, name: station.name }])
      : canReadStations
        ? apiGet<{ items: { id: number; name: string }[] }>('/api/v1/admin/stations', { page: 1, page_size: 100 })
            .then((r) => r.items || [])
            .catch(() => [] as { id: number; name: string }[])
        : Promise.resolve([] as { id: number; name: string }[]);
    void Promise.all([tplPromise, stPromise]).then(([tpls, sts]) => {
      setBatchTemplates(tpls);
      setBatchStations(sts);
    });
  };
  const submitMobileBatch = async () => {
    if (batchSubmitting) return;
    if (batchTargetType === 'station' && !batchStationID) { setBatchError('请选择站点'); return; }
    if (batchTargetType === 'devices' && batchSelectedIDs.length === 0) { setBatchError('请选择至少一台设备'); return; }
    if (!batchTemplateID) { setBatchError('请选择参数模板'); return; }
    setBatchSubmitting(true);
    setBatchError('');
    try {
      const reply = await batchApplyDeviceConfig({
        station_id: batchTargetType === 'station' ? batchStationID : undefined,
        device_ids: batchTargetType === 'devices' ? batchSelectedIDs : undefined,
        template_id: batchTemplateID,
      });
      setBatchOutcome(reply);
      void list.refresh();
    } catch (cause: unknown) {
      setBatchError(errorText(cause, '批量套用失败'));
    } finally {
      setBatchSubmitting(false);
    }
  };

  return (
    <div>
      {!embedded && (
        <MobileStickyFilterBar
          searchValue={keywordInput}
          searchPlaceholder="设备编号、型号或站点名"
          searchAriaLabel="设备关键词"
          onSearchChange={setKeywordInput}
          onSearchSubmit={(val) => setKeyword(val.trim())}
          filterCount={advFilterCount}
          onOpenFilter={() => {
            filterForm.setFieldsValue({
              status: statusFilter || undefined,
              online: onlineFilter || undefined,
            });
            setFilterOpen(true);
          }}
          pills={quickPills}
          activePill={quickFilter}
          onPillChange={setQuickFilter}
          extraRight={
            (permissions.includes('device.import') || permissions.includes('device.operate')) ? (
              <Space size={6}>
                {permissions.includes('device.operate') && (
                  <Button size="small" icon={<SendOutlined />} onClick={openBatchSheet}>
                    批量
                  </Button>
                )}
                {permissions.includes('device.import') && (
                  <DeviceCreate
                    station={station}
                    canReadStations={permissions.includes('station.read')}
                    onComplete={() => void list.refresh()}
                  />
                )}
              </Space>
            ) : undefined
          }
        />
      )}

      {embedded && (permissions.includes('device.operate') || (permissions.includes('device.import') && (!station || station.status === 'active'))) && (
        <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 6, marginBottom: 8 }}>
          {permissions.includes('device.operate') && (
            <Button size="small" icon={<SendOutlined />} onClick={openBatchSheet}>
              批量下发
            </Button>
          )}
          {permissions.includes('device.import') && (!station || station.status === 'active') && (
            <DeviceCreate
              station={station}
              canReadStations={permissions.includes('station.read')}
              onComplete={() => void list.refresh()}
            />
          )}
        </div>
      )}

      {!list.loading && list.items.some((d) => d.runtime_available === false) && (
        <Alert
          type="warning"
          showIcon
          style={{ marginBottom: 10 }}
          message="部分设备的厂商及心跳信息暂不可读取，请刷新重试。"
        />
      )}

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="设备列表加载失败"
        emptyText="当前条件下暂无设备"
        unit="台"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(device) => {
          const onlineTag = onlineStatusTag(device.online, device.runtime_available);
          const opStatus = statuses[device.status];
          const canOperate = permissions.includes('device.operate');
          const canReadConfig = permissions.includes('device.read') || canOperate;
          const canConfigPricing =
            permissions.includes('pricing.read') && Boolean(onConfigure || permissions.includes('station.read'));

          return (
            <MobileCard
              title={<MobileCopyText text={device.device_id} label="设备编号" />}
              status={
                <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
                  {onlineTag.color ? (
                    <Tag color={onlineTag.color} style={{ marginInlineEnd: 0 }}>
                      {onlineTag.label}
                    </Tag>
                  ) : (
                    <Tag style={{ marginInlineEnd: 0 }}>{onlineTag.label}</Tag>
                  )}
                  <Tag color={opStatus?.color || 'default'} style={{ marginInlineEnd: 0 }}>
                    {opStatus?.label || device.status}
                  </Tag>
                </div>
              }
              fields={[
                ...(!station
                  ? [
                      {
                        label: '所属站点',
                        value:
                          device.station_id && permissions.includes('station.read') ? (
                            <Button
                              type="link"
                              size="small"
                              style={{ padding: 0, height: 'auto' }}
                              icon={<EnvironmentOutlined />}
                              onClick={() => openStation(device)}
                            >
                              {device.station_name || `站点 #${device.station_id}`}
                            </Button>
                          ) : (
                            device.station_name || (device.station_id ? `站点 #${device.station_id}` : '未分配')
                          ),
                      },
                    ]
                  : []),
                {
                  label: '信号强度',
                  value:
                    device.runtime_available === false
                      ? '暂不可读取'
                      : device.signal_strength == null
                        ? '—'
                        : signalStrengthText(device.signal_strength),
                  tabular: true,
                },
              ]}
              bodyExtra={
                <div>
                  <Typography.Text type="secondary" style={{ fontSize: 11, display: 'block', marginBottom: 6 }}>
                    端口状态（轻点端口块查看采样详情）
                  </Typography.Text>
                  <MobilePortMatrix ports={device.ports} runtimeAvailable={device.runtime_available} />
                </div>
              }
              footerLeft={`心跳：${
                device.runtime_available === false ? '暂不可读取' : lastOnlineText(device.last_heartbeat_at, now)
              }`}
              actions={
                <>
                  {canReadConfig && (
                    <Button size="small" icon={<SlidersOutlined />} onClick={() => setConfiguring(device.device_id)}>
                      参数
                    </Button>
                  )}
                  {canOperate && (
                    <Button size="small" icon={<EditOutlined />} onClick={() => setEditing(device.device_id)}>
                      编辑
                    </Button>
                  )}
                  {canConfigPricing && (
                    <Button
                      size="small"
                      icon={<FundOutlined />}
                      disabled={!device.station_id}
                      onClick={() => (onConfigure ? onConfigure(device.device_id) : openStation(device, true))}
                    >
                      计费方案
                    </Button>
                  )}
                  {canOperate && ['enabled', 'disabled'].includes(device.status) && (
                    <Button
                      size="small"
                      danger={device.status === 'enabled'}
                      icon={<PoweroffOutlined />}
                      onClick={() => {
                        setToggleError('');
                        setToggleTarget(device);
                      }}
                    >
                      {device.status === 'enabled' ? '禁用' : '启用'}
                    </Button>
                  )}
                </>
              }
            />
          );
        }}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="设备高级筛选"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setStatusFilter('');
                setOnlineFilter('');
                setQuickFilter('');
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={() => {
                const vals = filterForm.getFieldsValue();
                setStatusFilter(vals.status || '');
                setOnlineFilter(vals.online || '');
                setQuickFilter('');
                setFilterOpen(false);
              }}
            >
              应用筛选
            </Button>
          </>
        }
      >
        <Form form={filterForm} layout="vertical">
          <Form.Item name="status" label="运营状态">
            <Select
              allowClear
              placeholder="全部运营状态"
              options={Object.entries(statuses).map(([value, s]) => ({ value, label: s.label }))}
            />
          </Form.Item>
          <Form.Item name="online" label="在线状态">
            <Select
              allowClear
              placeholder="全部在线状态"
              options={[
                { value: 'true', label: '在线' },
                { value: 'false', label: '离线' },
              ]}
            />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileConfirmSheet
        open={Boolean(toggleTarget)}
        onClose={() => {
          if (!toggleLoading) setToggleTarget(null);
        }}
        onConfirm={() => void confirmToggleStatus()}
        title={toggleTarget?.status === 'enabled' ? '禁用设备确认' : '启用设备确认'}
        danger={toggleTarget?.status === 'enabled'}
        loading={toggleLoading}
        error={toggleError}
        confirmText={toggleTarget?.status === 'enabled' ? '确认禁用设备' : '确认启用设备'}
        summary={
          toggleTarget && (
            <>
              <div>设备编号：{toggleTarget.device_id}</div>
              <div>所属站点：{toggleTarget.station_name || '未分配'}</div>
            </>
          )
        }
        warning={
          toggleTarget?.status === 'enabled'
            ? '禁用后设备不接受新充电和刷卡加时，已有在充订单可继续充电并正常结束。'
            : '启用后，设备在线且空闲的端口即可发起新充电。'
        }
      />

      {editing && (
        <MobileDeviceEditView
          deviceID={editing}
          onClose={() => setEditing(undefined)}
          onComplete={() => void list.refresh()}
        />
      )}

      {configuring && (
        <MobileDeviceConfig
          deviceID={configuring}
          canOperate={permissions.includes('device.operate')}
          onBack={() => setConfiguring(undefined)}
          onComplete={() => void list.refresh()}
        />
      )}

      <BottomSheet
        open={batchOpen}
        onClose={() => { if (!batchSubmitting) setBatchOpen(false); }}
        title="批量下发参数模板"
        footer={
          batchOutcome ? (
            <Button type="primary" block onClick={() => setBatchOpen(false)}>完成</Button>
          ) : (
            <Button type="primary" block loading={batchSubmitting} onClick={() => void submitMobileBatch()}>
              确认批量下发
            </Button>
          )
        }
      >
        {batchError && <Alert type="error" showIcon message={batchError} style={{ marginBottom: 10 }} />}
        {!batchOutcome ? (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <Alert type="info" showIcon message="按快照下发：离线设备将在重新上线后自动补发。" />
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>下发方式</Typography.Text>
              <Radio.Group
                value={batchTargetType}
                onChange={(e) => setBatchTargetType(e.target.value as 'station' | 'devices')}
              >
                <Radio value="station" disabled={!canReadStations}>按站点</Radio>
                <Radio value="devices">从已加载列表多选</Radio>
              </Radio.Group>
            </div>
            {batchTargetType === 'station' ? (
              <div>
                <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>目标站点</Typography.Text>
                <Select
                  style={{ width: '100%' }}
                  disabled={Boolean(station)}
                  placeholder="选择站点"
                  value={batchStationID}
                  onChange={setBatchStationID}
                  options={batchStations.map((s) => ({ value: s.id, label: s.name }))}
                />
              </div>
            ) : (
              <div>
                <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>
                  选择设备（已加载 {list.items.length} 台，最多选 100 台）
                </Typography.Text>
                <Select
                  mode="multiple"
                  style={{ width: '100%' }}
                  maxCount={100}
                  placeholder="勾选要批量套用模板的设备"
                  value={batchSelectedIDs}
                  onChange={setBatchSelectedIDs}
                  options={list.items.map((d) => ({
                    value: d.device_id,
                    label: d.station_name ? `${d.device_id}（${d.station_name}）` : d.device_id,
                  }))}
                />
              </div>
            )}
            <div>
              <Typography.Text strong style={{ display: 'block', marginBottom: 6 }}>参数模板</Typography.Text>
              <Select
                style={{ width: '100%' }}
                placeholder="选择参数模板"
                value={batchTemplateID}
                onChange={setBatchTemplateID}
                options={batchTemplates.map((t) => ({ value: t.id, label: t.name }))}
              />
            </div>
          </div>
        ) : (
          <div>
            <Alert
              type={batchOutcome.failed_count > 0 || batchOutcome.items.some((item) => item.sync_status === 'pending' && Boolean(item.error_msg)) ? 'warning' : 'success'}
              showIcon
              style={{ marginBottom: 10 }}
              message={`共 ${batchOutcome.total} 台：成功 ${batchOutcome.synced_count}，待同步 ${batchOutcome.pending_count}，失败 ${batchOutcome.failed_count}`}
            />
            {batchOutcome.items.map((item) => (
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
