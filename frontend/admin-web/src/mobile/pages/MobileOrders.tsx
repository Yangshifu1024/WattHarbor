import { Button, Form, Input, Select } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { type ApiEnvelope, http } from '../../api/client';
import { ADMIN_SESSION_EVENT } from '../../api/session';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import OrderStationSelect from '../../pages/orders/OrderStationSelect';
import {
  cachedPermissions,
  errorMessage,
  orderDuration,
  orderFee,
  orderMeter,
  startSources,
  statusTag,
  time,
  type Order,
} from '../../pages/orders/OrderDetailsDrawer';
import { paymentStatuses } from '../../pages/orders/presentation';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDateRangeField } from '../components/MobileDateRangeField';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import { MobileChargeUserDetail } from './MobileChargeUserDetail';
import { MobileOrderDetail } from './MobileOrderDetail';
import type { Dayjs } from 'dayjs';

interface OrderPage {
  items: Order[];
  total: number;
  page: number;
  page_size: number;
}

interface OrderFilters {
  order_no?: string;
  device_id?: string;
  station_id?: number;
  business_status?: string;
  payment_status?: string;
  start_source?: string;
  period?: [Dayjs, Dayjs];
}

/**
 * 移动端充电订单列表：
 * - 支持 ?order_no= 与 ?business_status= 深链；
 * - 卡片聚焦单号+双状态+站点设备端口+时长/电量/总费用四要素；
 * - 存在充电中订单时每 5 秒静默轮询原地合并更新已加载记录，不打断滚动与翻页。
 */
export default function MobileOrders() {
  const [searchParams, setSearchParams] = useSearchParams();
  const linkedOrderNo = searchParams.get('order_no')?.trim() || '';
  const linkedBizStatus = searchParams.get('business_status')?.trim() || '';

  const [orderNoInput, setOrderNoInput] = useState(linkedOrderNo);
  const [filters, setFilters] = useState<OrderFilters>(() => ({
    order_no: linkedOrderNo || undefined,
    business_status: linkedBizStatus || undefined,
    station_id: 0,
  }));
  const [filterOpen, setFilterOpen] = useState(false);
  const [selectedOrderID, setSelectedOrderID] = useState<number | null>(null);
  const [profileUserID, setProfileUserID] = useState<string | null>(null);
  const [permissions, setPermissions] = useState(cachedPermissions);
  const [filterForm] = Form.useForm<OrderFilters>();
  const prevLinkedRef = useRef({ orderNo: linkedOrderNo, biz: linkedBizStatus });

  useEffect(() => {
    const update = () => setPermissions(cachedPermissions());
    window.addEventListener(ADMIN_SESSION_EVENT, update);
    window.addEventListener('storage', update);
    return () => {
      window.removeEventListener(ADMIN_SESSION_EVENT, update);
      window.removeEventListener('storage', update);
    };
  }, []);

  useEffect(() => {
    if (prevLinkedRef.current.orderNo === linkedOrderNo && prevLinkedRef.current.biz === linkedBizStatus) return;
    prevLinkedRef.current = { orderNo: linkedOrderNo, biz: linkedBizStatus };
    setOrderNoInput(linkedOrderNo);
    setFilters({
      order_no: linkedOrderNo || undefined,
      business_status: linkedBizStatus || undefined,
      station_id: 0,
    });
    setSelectedOrderID(null);
    setProfileUserID(null);
  }, [linkedBizStatus, linkedOrderNo]);

  const list = useMobileListPagination<Order>({
    getKey: (item) => item.order_id,
    errorFallback: '订单加载失败',
    deps: [filters],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const { period, ...values } = filters;
        try {
          const response = await http.get<ApiEnvelope<OrderPage>>('/api/v1/admin/orders', {
            signal,
            params: {
              ...values,
              page,
              page_size: pageSize,
              station_id: values.station_id || undefined,
              order_no: values.order_no?.trim() || undefined,
              device_id: values.device_id?.trim() || undefined,
              started_from: period?.[0]?.toISOString(),
              started_to: period?.[1]?.toISOString(),
            },
          });
          return response.data.data || { items: [], total: 0, page, page_size: pageSize };
        } catch (err) {
          throw new Error(errorMessage(err));
        }
      },
      [filters],
    ),
  });

  // 存在充电中订单时启用 5 秒后台静默轮询，原地更新已加载订单而不重置翻页。
  useEffect(() => {
    if (!list.items.some((row) => row.business_status === 'charging')) return;
    const timer = window.setInterval(() => {
      void list.silentRefreshLoaded();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [list]);

  const advCount = useMemo(
    () =>
      Number(Boolean(filters.device_id))
      + Number(Boolean(filters.station_id))
      + Number(Boolean(filters.payment_status))
      + Number(Boolean(filters.start_source))
      + Number(Boolean(filters.period)),
    [filters],
  );

  const pills = [
    { value: '', label: '全部' },
    { value: 'charging', label: '充电中' },
    { value: 'pending_start', label: '待启动' },
    { value: 'completed', label: '已完成' },
    { value: 'failed', label: '启动失败' },
    { value: 'cancelled', label: '已取消' },
  ];

  const clearLinkedParams = () => {
    if (linkedOrderNo || linkedBizStatus) {
      const next = new URLSearchParams(searchParams);
      next.delete('order_no');
      next.delete('business_status');
      setSearchParams(next, { replace: true });
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={orderNoInput}
        searchPlaceholder="搜索完整订单号"
        searchAriaLabel="订单号"
        onSearchChange={setOrderNoInput}
        onSearchSubmit={(val) => {
          setFilters((prev) => ({ ...prev, order_no: val.trim() || undefined }));
        }}
        filterCount={advCount}
        onOpenFilter={() => {
          filterForm.setFieldsValue(filters);
          setFilterOpen(true);
        }}
        pills={pills}
        activePill={filters.business_status || ''}
        onPillChange={(val) => {
          clearLinkedParams();
          setFilters((prev) => ({ ...prev, business_status: val || undefined }));
        }}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="订单加载失败"
        emptyText="当前条件下没有订单"
        unit="笔"
        hasMore={list.hasMore}
        getKey={(item) => item.order_id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={<MobileCopyText text={row.order_no} label="订单号" />}
            onClick={() => {
              setProfileUserID(null);
              setSelectedOrderID(row.order_id);
            }}
            status={
              <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
                {statusTag(row, 'business')}
                {statusTag(row, 'payment')}
              </div>
            }
            fields={[
              {
                label: '站点 / 设备端口',
                value: `${row.station_name || (row.station_id ? `站点 #${row.station_id}` : '未关联站点')} · ${row.device_id} #${row.port_no}`,
                fullWidth: true,
              },
              { label: '充电时长 / 电量', value: <>{orderDuration(row)} · {orderMeter(row)} kWh</>, tabular: true },
              { label: '订单费用', value: orderFee(row, 'total'), tabular: true },
            ]}
            footerLeft={`开始：${time(row.started_at || row.created_at)}`}
            actions={
              <Button
                size="small"
                type="primary"
                ghost
                onClick={() => {
                  setProfileUserID(null);
                  setSelectedOrderID(row.order_id);
                }}
              >
                详情
              </Button>
            }
          />
        )}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="订单高级筛选"
        footer={
          <>
            <Button
              onClick={() => {
                clearLinkedParams();
                filterForm.resetFields();
                setOrderNoInput('');
                setFilters({ station_id: 0 });
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={() => {
                const values = filterForm.getFieldsValue();
                setFilters((prev) => ({
                  ...prev,
                  device_id: values.device_id?.trim() || undefined,
                  station_id: values.station_id || 0,
                  payment_status: values.payment_status || undefined,
                  start_source: values.start_source || undefined,
                  period: values.period,
                }));
                setFilterOpen(false);
              }}
            >
              应用筛选
            </Button>
          </>
        }
      >
        <Form form={filterForm} layout="vertical">
          <Form.Item name="device_id" label="设备编号">
            <Input allowClear maxLength={64} placeholder="设备编号" />
          </Form.Item>
          <Form.Item name="station_id" label="站点">
            <OrderStationSelect />
          </Form.Item>
          <Form.Item name="payment_status" label="支付状态">
            <Select
              allowClear
              placeholder="全部支付状态"
              options={Object.entries(paymentStatuses).map(([value, status]) => ({ value, label: status.label }))}
            />
          </Form.Item>
          <Form.Item name="start_source" label="启动来源">
            <Select
              allowClear
              placeholder="全部来源"
              options={Object.entries(startSources).map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
          <Form.Item name="period" label="开始时间范围">
            <MobileDateRangeField showTime />
          </Form.Item>
        </Form>
      </BottomSheet>

      {selectedOrderID != null && (
        <MobileOrderDetail
          orderID={selectedOrderID}
          depth={0}
          backLabel="返回订单"
          onClose={() => {
            setProfileUserID(null);
            setSelectedOrderID(null);
          }}
          onChanged={() => void list.silentRefreshLoaded()}
          onUserSelect={(userID) => {
            if (permissions.includes('user.read')) setProfileUserID(userID);
          }}
        />
      )}

      {selectedOrderID != null && profileUserID && permissions.includes('user.read') && (
        <MobileChargeUserDetail
          userID={profileUserID}
          depth={1}
          backLabel="返回订单"
          onClose={() => setProfileUserID(null)}
        />
      )}
    </div>
  );
}
