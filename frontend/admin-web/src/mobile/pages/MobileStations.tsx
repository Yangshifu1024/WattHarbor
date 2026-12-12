import {
  CompassOutlined,
  EditOutlined,
  PhoneOutlined,
  PlusOutlined,
  ReloadOutlined,
  SettingOutlined,
} from '@ant-design/icons';
import { Alert, App, Button, Descriptions, Form, Input, InputNumber, Segmented, Select, Spin, Switch, Tag, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { adminSession, apiGet, apiPost, http, type ApiEnvelope } from '../../api/client';
import { errorText, isFormValidationError } from '../../api/errorMessage';
import { ADMIN_SESSION_EVENT } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import AppliedScheme from '../../pages/schemes/AppliedScheme';
import { stationStatuses, type StationRecord } from '../../pages/stations/StationWorkspace';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import MobileDevices from './MobileDevices';

/**
 * 移动端站点详情全屏工作台：
 * 顶部分段切换「基础信息 / 站点设备 / 计费方案」，保留与桌面 StationWorkspace 一致的编辑保存与权限控制。
 */
export function MobileStationWorkspaceView({
  station,
  permissions,
  initialDeviceId = null,
  depth = 0,
  backLabel = '返回站点',
  onClose,
  onSaved,
}: {
  station: { id: number; name?: string | null };
  permissions: string[];
  initialDeviceId?: string | null;
  depth?: number;
  backLabel?: string;
  onClose: () => void;
  onSaved?: (updated: StationRecord) => void;
}) {
  const { message } = App.useApp();
  const [detail, setDetail] = useState<StationRecord | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [refresh, setRefresh] = useState(0);
  const [editing, setEditing] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState('');
  const [form] = Form.useForm<Omit<StationRecord, 'id'>>();
  const [tab, setTab] = useState<'info' | 'devices' | 'pricing'>(
    initialDeviceId && permissions.includes('pricing.read') ? 'pricing' : 'info',
  );
  const [deviceID, setDeviceID] = useState<string | null>(initialDeviceId);
  const generation = useRef(0);
  const loadRequest = useRef<AbortController | undefined>(undefined);
  const closeRef = useRef(onClose);

  useEffect(() => {
    closeRef.current = onClose;
  }, [onClose]);

  useEffect(() => {
    const session = adminSession.epoch();
    const closeExpired = () => {
      if (session !== adminSession.epoch()) closeRef.current();
    };
    window.addEventListener(ADMIN_SESSION_EVENT, closeExpired);
    window.addEventListener('storage', closeExpired);
    return () => {
      window.removeEventListener(ADMIN_SESSION_EVENT, closeExpired);
      window.removeEventListener('storage', closeExpired);
    };
  }, [station.id]);

  useEffect(() => {
    const current = ++generation.current;
    loadRequest.current?.abort();
    const controller = new AbortController();
    loadRequest.current = controller;
    const session = adminSession.epoch();
    const valid = () =>
      current === generation.current && !controller.signal.aborted && session === adminSession.epoch();

    void http
      .get<ApiEnvelope<StationRecord>>(`/api/v1/admin/stations/${station.id}`, { signal: controller.signal })
      .then((response) => {
        if (!valid()) return;
        const result = response.data.data;
        if (!result || result.id !== station.id) throw new Error('站点详情响应不完整，请重新读取');
        setDetail(result);
        setError('');
        setLoading(false);
      })
      .catch((cause: unknown) => {
        if (valid()) {
          setError(cause instanceof Error ? cause.message : '站点详情读取失败');
          setLoading(false);
        }
      });

    return () => {
      generation.current += 1;
      controller.abort();
    };
  }, [station.id, refresh]);

  const startEdit = () => {
    if (!detail) return;
    form.setFieldsValue({
      name: detail.name,
      status: detail.status,
      longitude: detail.longitude,
      latitude: detail.latitude,
      address: detail.address || '',
      contact_phone: detail.contact_phone || '',
      insurance_enabled: detail.insurance_enabled !== false,
    });
    setSaveError('');
    setEditing(true);
  };

  const saveEdit = async () => {
    if (!detail || saving || !permissions.includes('station.update')) return;
    const current = generation.current;
    const session = adminSession.epoch();
    const valid = () =>
      current === generation.current && session === adminSession.epoch() && !loadRequest.current?.signal.aborted;
    try {
      const values = await form.validateFields();
      if (!valid()) return;
      setSaving(true);
      setSaveError('');
      const response = await http.put<ApiEnvelope<StationRecord>>(`/api/v1/admin/stations/${detail.id}`, values);
      if (!valid()) return;
      const updated = response.data.data || { ...detail, ...values };
      setDetail(updated);
      setEditing(false);
      message.success('站点信息已保存');
      onSaved?.(updated);
    } catch (cause: unknown) {
      if (valid() && !(cause && typeof cause === 'object' && 'errorFields' in cause)) {
        setSaveError(cause instanceof Error ? cause.message : '保存失败');
      }
    } finally {
      if (valid()) setSaving(false);
    }
  };

  const segmentOptions = [
    { label: '基础信息', value: 'info' as const },
    ...(permissions.includes('device.read') ? [{ label: '站点设备', value: 'devices' as const }] : []),
    ...(permissions.includes('pricing.read') ? [{ label: '计费方案', value: 'pricing' as const }] : []),
  ];

  return (
    <MobileDetailView
      open
      depth={depth}
      onBack={onClose}
      backLabel={backLabel}
      title={detail?.name || station.name || `站点 #${station.id}`}
      extra={
        <Button
          type="text"
          size="small"
          icon={<ReloadOutlined />}
          disabled={editing || saving}
          onClick={() => setRefresh((v) => v + 1)}
        />
      }
    >
      {loading && (
        <div className="wh-mob-card" style={{ textAlign: 'center', padding: 32 }}>
          <Spin tip="加载站点工作台" />
        </div>
      )}
      {error && (
        <LoadError title="站点工作台加载失败" detail={error} onRetry={() => setRefresh((v) => v + 1)} />
      )}
      {detail && (
        <>
          <div style={{ marginBottom: 10 }}>
            <Segmented
              block
              value={segmentOptions.some((item) => item.value === tab) ? tab : 'info'}
              onChange={(val) => setTab(val as 'info' | 'devices' | 'pricing')}
              options={segmentOptions}
            />
          </div>

          {detail.status !== 'active' && (
            <Alert
              type="info"
              showIcon
              style={{ marginBottom: 10 }}
              message="当前站点尚未运营，启用后可新增设备并应用计费模板。"
            />
          )}

          {tab === 'info' && (
            <div className="wh-mob-card">
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
                <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                  <Tag color={stationStatuses[detail.status]?.color}>
                    {stationStatuses[detail.status]?.label || detail.status}
                  </Tag>
                  <Tag color={detail.insurance_enabled !== false ? 'blue' : 'default'}>
                    {detail.insurance_enabled !== false ? '安心保障开启' : '安心保障关闭'}
                  </Tag>
                </div>
                {permissions.includes('station.update') && !editing && (
                  <Button size="small" icon={<EditOutlined />} onClick={startEdit}>
                    编辑
                  </Button>
                )}
              </div>

              {editing ? (
                <Form form={form} layout="vertical" disabled={saving} onValuesChange={() => setSaveError('')}>
                  <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, message: '请输入站点名称' }]}>
                    <Input maxLength={128} />
                  </Form.Item>
                  <Form.Item name="status" label="运营状态" rules={[{ required: true, message: '请选择站点状态' }]}>
                    <Select options={Object.entries(stationStatuses).map(([value, item]) => ({ value, label: item.label }))} />
                  </Form.Item>
                  <Form.Item name="address" label="地址">
                    <Input maxLength={255} />
                  </Form.Item>
                  <Form.Item name="contact_phone" label="联系电话">
                    <Input maxLength={32} inputMode="tel" />
                  </Form.Item>
                  <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 10 }}>
                    <Form.Item name="longitude" label="经度" rules={[{ required: true, message: '请输入经度' }]}>
                      <InputNumber min={-180} max={180} precision={8} style={{ width: '100%' }} />
                    </Form.Item>
                    <Form.Item name="latitude" label="纬度" rules={[{ required: true, message: '请输入纬度' }]}>
                      <InputNumber min={-90} max={90} precision={8} style={{ width: '100%' }} />
                    </Form.Item>
                  </div>
                  <Form.Item name="insurance_enabled" label="充电安心保障" valuePropName="checked">
                    <Switch checkedChildren="开启" unCheckedChildren="关闭" />
                  </Form.Item>
                  {saveError && <Alert role="alert" type="error" showIcon message={saveError} style={{ marginBottom: 12 }} />}
                  <div style={{ display: 'flex', gap: 12 }}>
                    <Button disabled={saving} onClick={() => setEditing(false)} style={{ flex: 1, minHeight: 44 }}>
                      取消
                    </Button>
                    <Button type="primary" loading={saving} onClick={() => void saveEdit()} style={{ flex: 1, minHeight: 44 }}>
                      保存
                    </Button>
                  </div>
                </Form>
              ) : (
                <Descriptions
                  size="small"
                  column={1}
                  items={[
                    { key: 'id', label: '站点 ID', children: String(detail.id) },
                    { key: 'address', label: '地址', children: detail.address || '未填写' },
                    {
                      key: 'contact',
                      label: '联系电话',
                      children: detail.contact_phone ? (
                        <a href={`tel:${detail.contact_phone}`}>{detail.contact_phone}</a>
                      ) : (
                        '未填写'
                      ),
                    },
                    {
                      key: 'coordinates',
                      label: '经纬度',
                      children: <MobileCopyText text={`${detail.longitude}, ${detail.latitude}`} label="站点坐标" />,
                    },
                  ]}
                />
              )}
            </div>
          )}

          {tab === 'devices' && (
            <MobileDevices
              station={detail}
              embedded
              onConfigure={(id) => {
                setDeviceID(id);
                setTab('pricing');
              }}
            />
          )}

          {tab === 'pricing' && (
            <div className="wh-mob-card">
              <AppliedScheme station={detail} deviceId={deviceID} onDeviceChange={setDeviceID} />
            </div>
          )}
        </>
      )}
    </MobileDetailView>
  );
}

/**
 * 移动端站点管理：
 * 状态快筛 + 卡片底部直达一键地图导航（基于经纬度）、一键拨号（tel:）与全屏站点工作台（保留 URL 深链）。
 */
export default function MobileStations() {
  const { message } = App.useApp();
  const [searchParams, setSearchParams] = useSearchParams();
  const linkedStationID = searchParams.get('station_id');
  const linkedDeviceID = searchParams.get('device_id');

  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [status, setStatus] = useState('');
  const [permissions, setPermissions] = useState<string[]>([]);
  const [createOpen, setCreateOpen] = useState(false);
  const [creating, setCreating] = useState(false);
  const [navTarget, setNavTarget] = useState<StationRecord | null>(null);
  const [selectedStation, setSelectedStation] = useState<{ id: number; name?: string | null } | null>(null);
  const [initialDeviceID, setInitialDeviceID] = useState<string | null>(null);
  const [createForm] = Form.useForm();

  useEffect(() => {
    if (!linkedStationID) return;
    const id = Number(linkedStationID);
    if (!/^\d+$/.test(linkedStationID) || !Number.isSafeInteger(id) || id <= 0) {
      message.error('站点 ID 无效');
      return;
    }
    const controller = new AbortController();
    void apiGet<StationRecord>(`/api/v1/admin/stations/${id}`, undefined, controller.signal)
      .then((station) => {
        if (controller.signal.aborted) return;
        setInitialDeviceID(linkedDeviceID);
        setSelectedStation(station);
      })
      .catch((cause) => {
        if (!controller.signal.aborted) {
          message.error(cause instanceof Error ? cause.message : '站点读取失败');
        }
      });
    return () => controller.abort();
  }, [linkedDeviceID, linkedStationID, message]);

  const clearWorkspaceLink = () => {
    if (linkedStationID || linkedDeviceID) {
      const params = new URLSearchParams(searchParams);
      params.delete('station_id');
      params.delete('device_id');
      setSearchParams(params, { replace: true });
    }
  };

  const list = useMobileListPagination<StationRecord>({
    getKey: (item) => item.id,
    errorFallback: '站点读取失败',
    deps: [keyword, status],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const result = await apiGet<{
          items: StationRecord[];
          permissions: string[];
          total: number;
        }>('/api/v1/admin/stations', { page, page_size: pageSize, keyword, status }, signal);
        if (!signal.aborted) {
          setPermissions(Array.isArray(result.permissions) ? result.permissions : []);
        }
        return result;
      },
      [keyword, status],
    ),
  });

  const onSaveCreate = async () => {
    if (creating) return;
    try {
      const values = await createForm.validateFields();
      setCreating(true);
      await apiPost('/api/v1/admin/stations', values);
      message.success('站点已创建');
      setCreateOpen(false);
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '保存失败'));
    } finally {
      setCreating(false);
    }
  };

  const openNavigateSheet = (station: StationRecord) => {
    setNavTarget(station);
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="搜索站点名称或地址"
        searchAriaLabel="站点关键词"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        pills={[
          { value: '', label: '全部' },
          { value: 'active', label: '运营中' },
          { value: 'disabled', label: '已停用' },
          { value: 'construction', label: '建设中' },
        ]}
        activePill={status}
        onPillChange={setStatus}
        extraRight={
          permissions.includes('station.create') ? (
            <Button
              type="primary"
              icon={<PlusOutlined />}
              style={{ minHeight: 44 }}
              onClick={() => {
                createForm.resetFields();
                createForm.setFieldsValue({ status: 'active', insurance_enabled: true });
                setCreateOpen(true);
              }}
            >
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
        errorTitle="站点列表加载失败"
        emptyText="当前条件下暂无站点"
        unit="个"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(station) => (
          <MobileCard
            title={station.name}
            onClick={() => {
              clearWorkspaceLink();
              setInitialDeviceID(null);
              setSelectedStation(station);
            }}
            status={
              <Tag color={stationStatuses[station.status]?.color}>
                {stationStatuses[station.status]?.label || station.status}
              </Tag>
            }
            fields={[
              { label: '地址', value: station.address || '未填写', fullWidth: true },
              {
                label: '安心保障',
                value: (
                  <Tag color={station.insurance_enabled !== false ? 'blue' : 'default'}>
                    {station.insurance_enabled !== false ? '开启' : '关闭'}
                  </Tag>
                ),
              },
              { label: '联系电话', value: station.contact_phone || '—', tabular: true },
            ]}
            footerLeft={`坐标 ${station.longitude}, ${station.latitude}`}
            actions={
              <>
                <Button
                  size="small"
                  icon={<CompassOutlined />}
                  onClick={() => openNavigateSheet(station)}
                >
                  导航
                </Button>
                {station.contact_phone && (
                  <Button
                    size="small"
                    icon={<PhoneOutlined />}
                    href={`tel:${station.contact_phone}`}
                  >
                    拨号
                  </Button>
                )}
                <Button
                  size="small"
                  type="primary"
                  ghost
                  icon={<SettingOutlined />}
                  onClick={() => {
                    clearWorkspaceLink();
                    setInitialDeviceID(null);
                    setSelectedStation(station);
                  }}
                >
                  管理
                </Button>
              </>
            }
          />
        )}
      />

      {/* 新建站点底部 Sheet */}
      <BottomSheet
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        title="新建站点"
        saving={creating}
        footer={
          <>
            <Button disabled={creating} onClick={() => setCreateOpen(false)}>
              取消
            </Button>
            <Button type="primary" loading={creating} onClick={() => void onSaveCreate()}>
              保存站点
            </Button>
          </>
        }
      >
        <Form form={createForm} layout="vertical" disabled={creating}>
          <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, message: '请输入站点名称' }]}>
            <Input maxLength={128} placeholder="如：高新科技园南区充电站" />
          </Form.Item>
          <Form.Item name="address" label="地址">
            <Input maxLength={255} placeholder="详细地址" />
          </Form.Item>
          <div style={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 10 }}>
            <Form.Item name="longitude" label="经度" rules={[{ required: true, message: '请输入经度' }]}>
              <InputNumber min={-180} max={180} precision={8} style={{ width: '100%' }} />
            </Form.Item>
            <Form.Item name="latitude" label="纬度" rules={[{ required: true, message: '请输入纬度' }]}>
              <InputNumber min={-90} max={90} precision={8} style={{ width: '100%' }} />
            </Form.Item>
          </div>
          <Typography.Link href="https://lbs.qq.com/getPoint" target="_blank" rel="noopener noreferrer" style={{ display: 'inline-block', marginBottom: 12, fontSize: 12 }}>
            打开腾讯坐标拾取器获取经纬度
          </Typography.Link>
          <Form.Item name="contact_phone" label="联系电话">
            <Input maxLength={32} inputMode="tel" />
          </Form.Item>
          <Form.Item name="status" label="状态" rules={[{ required: true }]}>
            <Select
              options={[
                { value: 'active', label: '运营中' },
                { value: 'disabled', label: '已停用' },
                { value: 'construction', label: '建设中' },
              ]}
            />
          </Form.Item>
          <Form.Item name="insurance_enabled" label="充电安心保障" valuePropName="checked">
            <Switch aria-label="站点开启充电安心保障" checkedChildren="开启" unCheckedChildren="关闭" />
          </Form.Item>
        </Form>
      </BottomSheet>

      {/* 一键地图导航选择面板 */}
      <BottomSheet
        open={Boolean(navTarget)}
        onClose={() => setNavTarget(null)}
        title="站点地图导航"
      >
        {navTarget && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <div>
              <Typography.Text strong>{navTarget.name}</Typography.Text>
              <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)', marginTop: 2 }}>
                {navTarget.address || '未填写地址'}
              </div>
              <div style={{ marginTop: 6 }}>
                <MobileCopyText text={`${navTarget.longitude},${navTarget.latitude}`} label="经纬度坐标" />
              </div>
            </div>
            <Button
              block
              type="primary"
              style={{ minHeight: 44 }}
              href={`https://uri.amap.com/marker?position=${navTarget.longitude},${navTarget.latitude}&name=${encodeURIComponent(navTarget.name)}`}
              target="_blank"
              rel="noopener noreferrer"
            >
              高德地图导航
            </Button>
            <Button
              block
              style={{ minHeight: 44 }}
              href={`https://api.map.baidu.com/marker?location=${navTarget.latitude},${navTarget.longitude}&title=${encodeURIComponent(navTarget.name)}&output=html`}
              target="_blank"
              rel="noopener noreferrer"
            >
              百度地图导航
            </Button>
            <Button
              block
              style={{ minHeight: 44 }}
              href={`https://maps.apple.com/?ll=${navTarget.latitude},${navTarget.longitude}&q=${encodeURIComponent(navTarget.name)}`}
              target="_blank"
              rel="noopener noreferrer"
            >
              Apple 地图
            </Button>
          </div>
        )}
      </BottomSheet>

      {selectedStation && (
        <MobileStationWorkspaceView
          station={selectedStation}
          permissions={permissions}
          initialDeviceId={initialDeviceID}
          onClose={() => {
            clearWorkspaceLink();
            setSelectedStation(null);
            setInitialDeviceID(null);
          }}
          onSaved={() => void list.refresh()}
        />
      )}
    </div>
  );
}
