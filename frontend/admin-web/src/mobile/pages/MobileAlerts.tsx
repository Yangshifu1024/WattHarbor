import { CheckOutlined, ToolOutlined } from '@ant-design/icons';
import { App, Button, Form, Select, Tag } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { ackAlert, listAlerts, type AlertItem } from '../../api/alerts';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { formatTime } from '../../utils/time';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import { triggerMobileBadgesRefresh } from '../layout/useMobileBadges';

const sevColor: Record<string, string> = {
  warning: 'gold',
  critical: 'orange',
  fatal: 'red',
};
const severityLabel: Record<string, string> = {
  warning: '警告',
  critical: '严重',
  fatal: '致命',
};
const statusLabel: Record<string, string> = {
  active: '待处理',
  acknowledged: '已确认',
  resolved: '已恢复',
  auto_resolved: '自动恢复',
};
const statusColor: Record<string, string> = {
  active: 'red',
  acknowledged: 'blue',
  resolved: 'green',
  auto_resolved: 'cyan',
};
const metricLabel: Record<string, string> = {
  smoke: '烟雾告警',
  high_temperature: '高温告警',
  device_fault: '设备故障',
  device_offline: '设备离线',
  voltage_v: '电压',
  current_a: '电流',
  temperature_c: '温度',
  battery_soc: '电池电量',
  power_w: '功率',
  meter_kwh: '累计电量',
};
const displayMetric = (metric: string) =>
  metricLabel[metric] || (metric.startsWith('port_fault_') ? `端口 ${metric.slice('port_fault_'.length)} 故障` : metric);

function resolveAlertStatusParam(raw: string | null): string {
  if (raw === 'all') return '';
  if (raw === 'active' || raw === 'acknowledged' || raw === 'resolved' || raw === 'auto_resolved') {
    return raw;
  }
  return 'active';
}

/**
 * 移动端告警中心：
 * 支持“待处理”一键快筛与 ?status= 深链参数、严重度左侧色条、一键确认并联动刷新待办红点，以及跳转关联设备。
 */
export default function MobileAlerts() {
  const { message } = App.useApp();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const { hasPermission } = useAdminSession();
  const canReadDevices = hasPermission('device.read');

  const urlStatusParam = searchParams.get('status');
  const [status, setStatus] = useState(() => resolveAlertStatusParam(urlStatusParam));
  const [severity, setSeverity] = useState('');
  const [deviceInput, setDeviceInput] = useState('');
  const [deviceID, setDeviceID] = useState('');
  const [filterOpen, setFilterOpen] = useState(false);
  const [ackingId, setAckingId] = useState<number | null>(null);
  const [filterForm] = Form.useForm<{ severity?: string }>();
  const prevUrlStatusRef = useRef(urlStatusParam);

  useEffect(() => {
    if (prevUrlStatusRef.current === urlStatusParam) return;
    prevUrlStatusRef.current = urlStatusParam;
    setStatus(resolveAlertStatusParam(urlStatusParam));
  }, [urlStatusParam]);

  const list = useMobileListPagination<AlertItem>({
    getKey: (item) => item.id,
    errorFallback: '告警列表读取失败',
    deps: [status, severity, deviceID],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        listAlerts(
          {
            page,
            page_size: pageSize,
            ...(status ? { status } : {}),
            ...(severity ? { severity } : {}),
            ...(deviceID ? { device_id: deviceID } : {}),
          },
          signal,
        ),
      [status, severity, deviceID],
    ),
  });

  const pills = useMemo(
    () => [
      { value: 'active', label: '待处理' },
      { value: '', label: '全部' },
      { value: 'acknowledged', label: '已确认' },
      { value: 'resolved', label: '已恢复' },
      { value: 'auto_resolved', label: '自动恢复' },
    ],
    [],
  );

  const onAck = async (alertItem: AlertItem) => {
    if (ackingId != null) return;
    setAckingId(alertItem.id);
    try {
      await ackAlert(alertItem.id);
      message.success('已确认告警');
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (e: unknown) {
      message.error(e instanceof Error ? e.message : '确认失败');
    } finally {
      setAckingId(null);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={deviceInput}
        searchPlaceholder="搜索设备编号"
        searchAriaLabel="按设备编号搜索"
        onSearchChange={setDeviceInput}
        onSearchSubmit={(val) => setDeviceID(val.trim())}
        filterCount={severity ? 1 : 0}
        onOpenFilter={() => {
          filterForm.setFieldsValue({ severity: severity || undefined });
          setFilterOpen(true);
        }}
        pills={pills}
        activePill={status}
        onPillChange={(next) => {
          setStatus(next);
          if (urlStatusParam != null) {
            const params = new URLSearchParams(searchParams);
            params.delete('status');
            setSearchParams(params, { replace: true });
          }
        }}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="告警列表加载失败"
        emptyText={status === 'active' ? '暂无待处理告警，可切换上方「全部」查看已确认或历史告警' : '当前条件下暂无告警'}
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => {
          void list.refresh();
          triggerMobileBadgesRefresh();
        }}
        onLoadMore={() => void list.loadMore()}
        renderCard={(item) => {
          const accent =
            item.severity === 'fatal'
              ? 'fatal'
              : item.severity === 'critical'
                ? 'critical'
                : item.severity === 'warning'
                  ? 'warning'
                  : undefined;
          return (
            <MobileCard
              accent={accent}
              title={<MobileCopyText text={item.device_id} label="设备编号" />}
              status={
                <Tag color={sevColor[item.severity] || 'default'}>
                  {severityLabel[item.severity] || item.severity}
                </Tag>
              }
              fields={[
                { label: '告警指标', value: displayMetric(item.metric) },
                {
                  label: '处理状态',
                  value: (
                    <Tag color={statusColor[item.status] || 'default'}>
                      {statusLabel[item.status] || item.status}
                    </Tag>
                  ),
                },
              ]}
              footerLeft={formatTime(item.created_at)}
              actions={
                <>
                  {canReadDevices && (
                    <Button
                      size="small"
                      icon={<ToolOutlined />}
                      onClick={() => navigate(`/devices?keyword=${encodeURIComponent(item.device_id)}`)}
                    >
                      查设备
                    </Button>
                  )}
                  {item.status === 'active' && (
                    <Button
                      size="small"
                      type="primary"
                      icon={<CheckOutlined />}
                      loading={ackingId === item.id}
                      disabled={ackingId != null && ackingId !== item.id}
                      onClick={() => void onAck(item)}
                    >
                      确认告警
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
        title="高级筛选"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setSeverity('');
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={() => {
                setSeverity(filterForm.getFieldValue('severity') || '');
                setFilterOpen(false);
              }}
            >
              应用筛选
            </Button>
          </>
        }
      >
        <Form form={filterForm} layout="vertical">
          <Form.Item name="severity" label="严重级别">
            <Select
              allowClear
              placeholder="全部级别"
              options={Object.entries(severityLabel).map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
        </Form>
      </BottomSheet>
    </div>
  );
}
