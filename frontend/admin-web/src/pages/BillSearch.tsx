import { useCallback, useEffect, useState } from 'react';
import { Button, DatePicker, Form, Input, Space, Table } from 'antd';
import type { Dayjs } from 'dayjs';
import { apiGet } from '../api/client';
import { LoadError } from '../components/LoadError';
import { useTablePagination } from '../utils/tablePagination';

interface Bill {
  bill_no: string;
  order_no: string | null;
  station_id: number | null;
  total_cents: number;
  insurance_fee_cents?: number;
  discount_cents: number;
  prepaid_cents: number;
  refund_cents: number;
  shortfall_cents: number;
  issued_at: string;
}

interface SearchForm {
  number?: string;
  station_id?: string;
  dates?: [Dayjs, Dayjs];
}

const displayCents = (cents: number) => (cents / 100).toFixed(2);
const beijingTime = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
});

export function billDateFilters([from, to]: NonNullable<SearchForm['dates']>) {
  return {
    issued_from: from.format('YYYY-MM-DD') + 'T00:00:00+08:00',
    issued_to: to.clone().add(1, 'day').format('YYYY-MM-DD') + 'T00:00:00+08:00',
  };
}

export default function BillSearch() {
  const { pagination, tablePagination, setPagination } = useTablePagination();
  const [items, setItems] = useState<Bill[]>([]);
  const [total, setTotal] = useState(0);
  const [filters, setFilters] = useState<Record<string, string>>({});
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  const load = useCallback((signal: AbortSignal) => {
    setLoading(true);
    void apiGet<{ items: Bill[]; total: number }>('/api/v1/admin/bills', {
      ...filters, ...pagination,
    }, signal).then((reply) => {
      if (signal.aborted) return;
      setItems(reply.items);
      setTotal(reply.total);
      setError('');
    }).catch((cause: unknown) => {
      if (signal.aborted) return;
      setItems([]);
      setTotal(0);
      setError(cause instanceof Error ? cause.message : '账单读取失败');
    }).finally(() => {
      if (!signal.aborted) setLoading(false);
    });
  }, [filters, pagination]);

  useEffect(() => {
    const controller = new AbortController();
    load(controller.signal);
    return () => controller.abort();
  }, [load, reload]);

  const search = (values: SearchForm) => {
    const fields: Record<string, string> = {};
    const number = values.number?.trim();
    const station = values.station_id?.trim();
    if (number) fields.number = number;
    if (station) fields.station_id = station;
    if (values.dates) Object.assign(fields, billDateFilters(values.dates));
    setPagination((page) => ({ ...page, page: 1 }));
    setFilters(fields);
  };

  return <Space direction="vertical" size="middle" style={{ display: 'flex' }}>
    <Form<SearchForm> layout="inline" onFinish={search}>
      <Form.Item name="number" label="单号"><Input maxLength={64} placeholder="账单号或订单号" /></Form.Item>
      <Form.Item name="station_id" label="站点" rules={[{ pattern: /^[1-9]\d*$/, message: '请输入站点编号' }]}>
        <Input inputMode="numeric" />
      </Form.Item>
      <Form.Item name="dates" label="签发日期（北京时间）"><DatePicker.RangePicker /></Form.Item>
      <Button htmlType="submit" type="primary">查询</Button>
    </Form>
    {error && <LoadError title="账单查询失败" detail={error} onRetry={() => setReload((value) => value + 1)} />}
    <Table<Bill> rowKey="bill_no" dataSource={items} loading={loading} scroll={{ x: 1020 }}
      pagination={{ ...tablePagination, total, showTotal: (count) => '共 ' + count + ' 条' }} columns={[
        { title: '账单号', dataIndex: 'bill_no' },
        { title: '订单号', dataIndex: 'order_no', render: (value: string | null) => value ?? '—' },
        { title: '站点', dataIndex: 'station_id', render: (value: number | null) => value ?? '—' },
        { title: '折扣前计费（元）', dataIndex: 'total_cents', render: displayCents },
        { title: '充电保费（元）', dataIndex: 'insurance_fee_cents', render: (v?: number) => displayCents(v || 0) },
        { title: '优惠（元）', dataIndex: 'discount_cents', render: displayCents },
        { title: '预付（元）', dataIndex: 'prepaid_cents', render: displayCents },
        { title: '已退款（元）', dataIndex: 'refund_cents', render: displayCents },
        { title: '差额（元）', dataIndex: 'shortfall_cents', render: displayCents },
        { title: '签发时间', dataIndex: 'issued_at', render: (value: string) => beijingTime.format(new Date(value)) },
      ]} />
  </Space>;
}
