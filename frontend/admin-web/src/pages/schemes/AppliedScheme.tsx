import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  App,
  Button,
  Card,
  Drawer,
  Popconfirm,
  Select,
  Space,
  Tag,
  Typography,
} from 'antd';
import { adminSession, apiGet, apiPost } from '../../api/client';
import { Scheme, Template } from './model';
import SchemeEditor from './SchemeEditor';
import DeviceCapabilities from './DeviceCapabilities';
import SchemeDetails from './SchemeDetails';
type Effective = {
  scheme: Scheme | null;
  version: number;
  inherited: boolean;
  permissions?: string[];
};
export default function AppliedScheme({
  station,
  deviceId,
  onDeviceChange,
}: {
  station: { id: number; name: string };
  deviceId: string | null;
  onDeviceChange: (id: string | null) => void;
}) {
  const { message } = App.useApp();
  const [effective, setEffective] = useState<Effective>();
  const [templates, setTemplates] = useState<Template[]>([]);
  const [devices, setDevices] = useState<{ device_id: string }[]>([]);
  const [deviceKeyword, setDeviceKeyword] = useState('');
  const [deviceQuery, setDeviceQuery] = useState('');
  const [deviceTotal, setDeviceTotal] = useState(0);
  const [devicesLoading, setDevicesLoading] = useState(false);
  const [devicesError, setDevicesError] = useState('');
  const [deviceReload, setDeviceReload] = useState(0);
  const [deviceScope, setDeviceScope] = useState(station.id);
  const [selected, setSelected] = useState<number>();
  const [editing, setEditing] = useState<Scheme>();
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [permissions, setPermissions] = useState<string[]>([]);
  const epoch = useRef(0);
  const deviceEpoch = useRef(0);
  // 切换站点时丢掉上一站点的搜索词和设备列表，避免下拉仍指向别的站点。
  if (deviceScope !== station.id) {
    setDeviceScope(station.id);
    setDeviceKeyword('');
    setDeviceQuery('');
    setDevices([]);
    setDeviceTotal(0);
    setDevicesError('');
  }
  const loadedSession = useRef(adminSession.epoch());
  const assertSession = () => {
    if (loadedSession.current !== adminSession.epoch())
      throw new Error('账号已变化，请重新打开页面');
  };
  const intent = useRef<{ payload: string; request: string } | undefined>(undefined);
  const load = async () => {
    const current = ++epoch.current;
    setEffective(undefined);
    setError('');
    setSelected(undefined);
    try {
      assertSession();
      const [data, list] = await Promise.all([
        apiGet<Effective>(
          `/api/v1/admin/stations/${station.id}/charging-scheme`,
          deviceId ? { device_id: deviceId } : {},
        ),
        apiGet<{ items: Template[]; permissions: string[] }>(
          '/api/v1/admin/settings/charging-schemes',
        ),
      ]);
      if (current !== epoch.current) return;
      setEffective(data);
      setTemplates(list.items.filter((t) => t.status === 'active'));
      setPermissions(list.permissions);
    } catch (e: unknown) {
      if (current === epoch.current) setError(e instanceof Error ? e.message : '充电方案读取失败');
    }
  };
  useEffect(() => {
    setEditing(undefined);
    intent.current = undefined;
    void load();
    return () => {
      epoch.current++;
    };
  }, [station.id, deviceId]);
  useEffect(() => {
    const timer = window.setTimeout(() => {
      const next = deviceKeyword.trim().slice(0, 128);
      setDeviceQuery((current) => (current === next ? current : next));
    }, 250);
    return () => window.clearTimeout(timer);
  }, [deviceKeyword]);
  useEffect(() => {
    // 设备下拉沿用列表接口 page_size=100。总数超过本页时提示继续用 keyword 搜索，不改查询字段。
    const current = ++deviceEpoch.current;
    const stationId = station.id;
    const keyword = deviceQuery;
    setDevicesLoading(true);
    setDevicesError('');
    void (async () => {
      try {
        assertSession();
        const devs = await apiGet<{ items: { device_id: string }[]; total: number }>(
          '/api/v1/admin/devices',
          { station_id: stationId, page_size: 100, ...(keyword ? { keyword } : {}) },
        );
        if (current !== deviceEpoch.current) return;
        const items = Array.isArray(devs?.items) ? devs.items : [];
        setDevices(items);
        setDeviceTotal(typeof devs?.total === 'number' ? devs.total : items.length);
      } catch (e: unknown) {
        if (current !== deviceEpoch.current) return;
        setDevicesError(e instanceof Error ? e.message : '设备列表读取失败');
      } finally {
        if (current === deviceEpoch.current) setDevicesLoading(false);
      }
    })();
    return () => {
      deviceEpoch.current += 1;
    };
  }, [station.id, deviceQuery, deviceReload]);
  const apply = async (scheme?: Scheme) => {
    if (busy || !effective) return;
    const t = templates.find((t) => t.id === selected);
    if (!scheme && !t) return;
    const body = {
      station_id: station.id,
      device_id: deviceId || '',
      expected_version: effective.version,
      ...(scheme ? { scheme } : { template_id: t!.id, template_version: t!.version }),
    };
    const payload = JSON.stringify(body);
    if (intent.current?.payload !== payload)
      intent.current = { payload, request: crypto.randomUUID() };
    assertSession();
    setBusy(true);
    const current = epoch.current;
    try {
      await apiPost('/api/v1/admin/settings/charging-schemes/apply', {
        ...body,
        request_id: intent.current.request,
      });
      if (current !== epoch.current) return;
      setEditing(undefined);
      message.success('完整方案已应用，新订单使用此副本');
      await load();
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : '方案应用失败');
      throw e;
    } finally {
      setBusy(false);
    }
  };
  return (
    <Space direction="vertical" style={{ width: '100%' }}>
      <Space direction="vertical" size={4}>
        <Space wrap>
          <Select
            aria-label="配置范围"
            showSearch
            filterOption={false}
            onSearch={setDeviceKeyword}
            loading={devicesLoading}
            notFoundContent={devicesLoading ? '加载中…' : devicesError || '没有匹配的设备'}
            style={{ width: 280 }}
            disabled={busy}
            value={deviceId || ''}
            onChange={(v) => {
              onDeviceChange(v || null);
              setDeviceKeyword('');
            }}
            options={[
              { value: '', label: `${station.name} · 站点生效方案` },
              ...(deviceId && !devices.some((d) => d.device_id === deviceId)
                ? [{ value: deviceId, label: `设备 ${deviceId}` }]
                : []),
              ...devices.map((d) => ({ value: d.device_id, label: `设备 ${d.device_id}` })),
            ]}
          />
          <Button
            disabled={busy}
            onClick={() => {
              void load();
              setDeviceReload((n) => n + 1);
            }}
          >
            刷新
          </Button>
        </Space>
        {devicesError && (
          <Space size={4}>
            <Typography.Text type="danger">{devicesError}</Typography.Text>
            <Button type="link" size="small" onClick={() => setDeviceReload((n) => n + 1)}>
              重试
            </Button>
          </Space>
        )}
        {!devicesError && !devicesLoading && deviceTotal > devices.length && (
          <Typography.Text type="secondary">
            共 {deviceTotal} 台设备，下拉仅显示前 {devices.length} 台。请输入设备编号或型号缩小范围。
          </Typography.Text>
        )}
      </Space>
      {error && <Alert type="error" showIcon message={error} />}
      {deviceId && <DeviceCapabilities station={station.id} device={deviceId} />}
      {effective && (
        <Card
          title={deviceId ? '设备生效方案' : '站点生效方案'}
          extra={
            <Tag>{effective.inherited ? '继承站点' : deviceId ? '设备独立配置' : '站点默认'}</Tag>
          }
        >
          {(permissions.includes('pricing.rule.create') ||
            (deviceId &&
              !effective.inherited &&
              effective.scheme &&
              permissions.includes('pricing.rule.update'))) && (
            <Space wrap style={{ display: 'flex', marginBottom: 16 }}>
              {permissions.includes('pricing.rule.create') && (
                <>
                  <Select
                    aria-label="选择完整方案模板"
                    style={{ width: 300 }}
                    value={selected}
                    onChange={setSelected}
                    options={templates.map((t) => ({
                      value: t.id,
                      label: `${t.scheme.name} · v${t.version}`,
                    }))}
                    placeholder="选择完整方案模板"
                  />
                  <Button
                    type="primary"
                    disabled={!selected || busy}
                    loading={busy}
                    onClick={() => void apply().catch(() => {})}
                  >
                    复制并应用整套方案
                  </Button>
                  {effective.scheme && (
                    <Button
                      disabled={busy}
                      onClick={() => setEditing(structuredClone(effective.scheme!))}
                    >
                      {deviceId ? '编辑设备独立方案' : '编辑站点方案'}
                    </Button>
                  )}
                </>
              )}
              {deviceId &&
                !effective.inherited &&
                effective.scheme &&
                permissions.includes('pricing.rule.update') && (
                  <Popconfirm
                    title="清除设备独立方案并恢复整套站点方案？"
                    onConfirm={async () => {
                      setBusy(true);
                      try {
                        assertSession();
                        await apiPost(
                          `/api/v1/admin/stations/${station.id}/charging-scheme/inherit`,
                          { device_id: deviceId, expected_version: effective.version },
                        );
                        await load();
                      } catch (e: unknown) {
                        setError(e instanceof Error ? e.message : '恢复继承失败');
                      } finally {
                        setBusy(false);
                      }
                    }}
                  >
                    <Button disabled={busy}>恢复继承站点</Button>
                  </Popconfirm>
                )}
            </Space>
          )}
          {effective.scheme ? (
            <SchemeDetails scheme={effective.scheme} />
          ) : (
            <Typography.Text>尚未应用完整充电方案</Typography.Text>
          )}
        </Card>
      )}
      <Drawer
        title={deviceId ? '设备独立方案' : '编辑站点生效方案'}
        width={1100}
        open={!!editing}
        onClose={() => {
          if (!busy) setEditing(undefined);
        }}
        closable={!busy}
        maskClosable={!busy}
        destroyOnHidden
      >
        {editing && <SchemeEditor value={editing} saving={busy} onSave={apply} />}
      </Drawer>
    </Space>
  );
}
