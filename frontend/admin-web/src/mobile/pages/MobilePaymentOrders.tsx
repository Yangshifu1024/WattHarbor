import { Button, Descriptions, Form, Select, Tag } from 'antd';
import axios from 'axios';
import dayjs, { type Dayjs } from 'dayjs';
import { useCallback, useMemo, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { type ApiEnvelope, http } from '../../api/client';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import {
  paymentStatusColors,
  paymentStatuses,
  paymentStatusInfo,
  refundedAmount,
} from '../../pages/orders/presentation';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDateRangeField } from '../components/MobileDateRangeField';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

interface PaymentOrder {
  payment_order_id: number;
  order_no: string;
  user_id: string;
  biz_type: string;
  pay_method: string;
  status: string;
  payment_status: string;
  total_cents: number;
  paid_cents: number | null;
  refunded_cents: number | null;
  paid_at: string | null;
  created_at: string;
  charge_order_id: number | null;
  charge_order_no: string | null;
}

interface PaymentOrderPage {
  items: PaymentOrder[];
  total: number;
  page: number;
  page_size: number;
}

interface Filters {
  order_no?: string;
  biz_type?: string;
  payment_status?: string;
  pay_method?: string;
  period?: [Dayjs, Dayjs];
}

const businessTypes: Record<string, string> = { charge: '充电支付', wallet_recharge: '余额充值' };
const paymentMethods: Record<string, string> = { wechat: '微信支付', balance: '余额支付' };
const formatDateTime = (value: string | null) => (value ? dayjs(value).format('YYYY-MM-DD HH:mm:ss') : '—');
const errorMessage = (cause: unknown) =>
  axios.isAxiosError<ApiEnvelope>(cause)
    ? cause.response?.data?.message || cause.message
    : cause instanceof Error
      ? cause.message
      : '支付订单读取失败，请稍后重试';

/**
 * 移动端支付订单列表：支付状态快筛 + 单号一键复制 + 支付明细卡片与全屏详情（支持跳转关联充电订单）。
 */
export default function MobilePaymentOrders() {
  const navigate = useNavigate();
  const [orderNoInput, setOrderNoInput] = useState('');
  const [filters, setFilters] = useState<Filters>({});
  const [filterOpen, setFilterOpen] = useState(false);
  const [selected, setSelected] = useState<PaymentOrder | null>(null);
  const [filterForm] = Form.useForm<Filters>();

  const list = useMobileListPagination<PaymentOrder>({
    getKey: (item) => item.payment_order_id,
    errorFallback: '支付订单读取失败',
    deps: [filters],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const { period, ...values } = filters;
        try {
          const response = await http.get<ApiEnvelope<PaymentOrderPage>>('/api/v1/admin/payment-orders', {
            signal,
            params: {
              ...values,
              page,
              page_size: pageSize,
              order_no: values.order_no?.trim() || undefined,
              created_from: period?.[0]?.toISOString(),
              created_to: period?.[1]?.toISOString(),
            },
          });
          return response.data.data || { items: [], total: 0, page, page_size: pageSize };
        } catch (cause) {
          throw new Error(errorMessage(cause));
        }
      },
      [filters],
    ),
  });

  const advCount = useMemo(
    () =>
      Number(Boolean(filters.biz_type))
      + Number(Boolean(filters.pay_method))
      + Number(Boolean(filters.period)),
    [filters],
  );

  const pills = [
    { value: '', label: '全部' },
    ...Object.entries(paymentStatuses).map(([value, status]) => ({ value, label: status.label })),
  ];

  const statusBadge = (row: PaymentOrder) => {
    const info = paymentStatusInfo({ payment_status: row.payment_status, payment_order_status: row.status });
    const color = paymentStatusColors[row.payment_status];
    return <Tag style={color ? { color } : undefined}>{info.label}</Tag>;
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={orderNoInput}
        searchPlaceholder="搜索完整支付单号"
        searchAriaLabel="支付单号"
        onSearchChange={setOrderNoInput}
        onSearchSubmit={(val) => setFilters((prev) => ({ ...prev, order_no: val.trim() || undefined }))}
        filterCount={advCount}
        onOpenFilter={() => {
          filterForm.setFieldsValue(filters);
          setFilterOpen(true);
        }}
        pills={pills}
        activePill={filters.payment_status || ''}
        onPillChange={(val) => setFilters((prev) => ({ ...prev, payment_status: val || undefined }))}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="支付订单加载失败"
        emptyText="当前条件下没有支付订单"
        unit="笔"
        hasMore={list.hasMore}
        getKey={(item) => item.payment_order_id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={<MobileCopyText text={row.order_no} label="支付单号" />}
            onClick={() => setSelected(row)}
            status={statusBadge(row)}
            fields={[
              {
                label: '用途 / 方式',
                value: `${businessTypes[row.biz_type] || row.biz_type} · ${paymentMethods[row.pay_method] || row.pay_method}`,
              },
              {
                label: '应付 / 实付',
                value: `${refundedAmount(row.total_cents)} / ${refundedAmount(row.paid_cents)}`,
                tabular: true,
              },
              ...(row.refunded_cents && row.refunded_cents > 0
                ? [{ label: '已退款金额', value: refundedAmount(row.refunded_cents), tabular: true }]
                : []),
              ...(row.charge_order_no
                ? [{ label: '关联充电单', value: row.charge_order_no, tabular: true }]
                : []),
            ]}
            footerLeft={`创建：${formatDateTime(row.created_at)}`}
            actions={
              <>
                {row.charge_order_no && (
                  <Button
                    size="small"
                    onClick={() => navigate(`/orders?${new URLSearchParams({ order_no: row.charge_order_no! }).toString()}`)}
                  >
                    查充电单
                  </Button>
                )}
                <Button size="small" type="primary" ghost onClick={() => setSelected(row)}>
                  详情
                </Button>
              </>
            }
          />
        )}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="支付订单筛选"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setOrderNoInput('');
                setFilters({});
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
                  biz_type: values.biz_type || undefined,
                  pay_method: values.pay_method || undefined,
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
          <Form.Item name="biz_type" label="交易用途">
            <Select
              allowClear
              placeholder="全部用途"
              options={Object.entries(businessTypes).map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
          <Form.Item name="pay_method" label="支付方式">
            <Select
              allowClear
              placeholder="全部方式"
              options={Object.entries(paymentMethods).map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
          <Form.Item name="period" label="创建时间范围">
            <MobileDateRangeField showTime />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileDetailView
        open={Boolean(selected)}
        onBack={() => setSelected(null)}
        backLabel="返回列表"
        title="支付订单详情"
      >
        {selected && (
          <div className="wh-mob-card">
            <Descriptions
              bordered
              size="small"
              column={1}
              items={[
                { key: 'no', label: '支付单号', children: <MobileCopyText text={selected.order_no} label="支付单号" /> },
                { key: 'user', label: '用户 ID', children: <MobileCopyText text={selected.user_id} label="用户 ID" /> },
                { key: 'biz', label: '交易用途', children: businessTypes[selected.biz_type] || selected.biz_type },
                { key: 'method', label: '支付方式', children: paymentMethods[selected.pay_method] || selected.pay_method },
                { key: 'status', label: '支付状态', children: statusBadge(selected) },
                { key: 'total', label: '应付金额', children: refundedAmount(selected.total_cents) },
                { key: 'paid', label: '实付金额', children: refundedAmount(selected.paid_cents) },
                { key: 'refunded', label: '退款金额', children: refundedAmount(selected.refunded_cents) },
                { key: 'paid_at', label: '支付时间', children: formatDateTime(selected.paid_at) },
                { key: 'created_at', label: '创建时间', children: formatDateTime(selected.created_at) },
                {
                  key: 'charge_order',
                  label: '关联充电订单',
                  children: selected.charge_order_no ? (
                    <Button
                      type="link"
                      size="small"
                      style={{ padding: 0, height: 'auto' }}
                      onClick={() => {
                        const orderNo = selected.charge_order_no!;
                        setSelected(null);
                        navigate(`/orders?${new URLSearchParams({ order_no: orderNo }).toString()}`);
                      }}
                    >
                      {selected.charge_order_no}
                    </Button>
                  ) : (
                    '—'
                  ),
                },
              ]}
            />
          </div>
        )}
      </MobileDetailView>
    </div>
  );
}
