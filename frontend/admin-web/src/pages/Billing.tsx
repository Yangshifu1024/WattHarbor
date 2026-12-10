import { useCallback, useEffect, useRef, useState } from 'react';
import { App, Button, Form, Input, Modal, Select, Space, Table, Tabs, Tag, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { adminSession } from '../api/client';
import { approveInvoice, listInvoices, rejectInvoice, type InvoiceItem as Invoice } from '../api/billing';
import { errorText, isAbortError, isFormValidationError } from '../api/errorMessage';
import { useAdminSession } from '../context/AdminSessionContext';
import { canReviewInvoice } from '../utils/adminPermissions';
import Refunds from './Refunds';
import BillSearch from './BillSearch';
import MeterReviews from './MeterReviews';
import WalletRisks from './WalletRisks';
import { LoadError } from '../components/LoadError';
import { useTablePagination } from '../utils/tablePagination';

const { Text } = Typography;

const statusLabel: Record<string, string> = { pending: '待首次审核', awaiting_second: '待第二人复核', approved: '已复核并开具', rejected: '已拒绝', issued: '已开具' };

export default function BillingPage() {
  const { message } = App.useApp();
  const [invoices, setInvoices] = useState<Invoice[]>([]);
  const [invoiceTotal, setInvoiceTotal] = useState(0);
  const { pagination: invoicePagination, tablePagination: invoiceTablePagination, setPagination: setInvoicePagination } = useTablePagination();
  const [invoiceStatus, setInvoiceStatus] = useState('');
  const [invoiceKeywordInput, setInvoiceKeywordInput] = useState('');
  const [invoiceKeyword, setInvoiceKeyword] = useState('');
  const [invoiceReload, setInvoiceReload] = useState(0);
  const [loadingInvoices, setLoadingInvoices] = useState(false);
  const [invoiceError, setInvoiceError] = useState('');
  const [selected, setSelected] = useState<Invoice | null>(null);
  const [decision, setDecision] = useState<'approve' | 'reject' | null>(null);
  const [saving, setSaving] = useState(false);
  const [tab, setTab] = useState('');
  const [form] = Form.useForm();
  const decisionEpoch = useRef<string | null>(null);
  const submitting = useRef(false);
  const { profile: currentProfile, hasPermission } = useAdminSession();
  const currentAdminId = String(currentProfile?.admin_user_id || '');

  const loadInvoices = useCallback(async (signal?: AbortSignal) => {
    setLoadingInvoices(true);
    setInvoiceError('');
    try {
      const result = await listInvoices(
        {
          page: invoicePagination.page,
          page_size: invoicePagination.page_size,
          ...(invoiceStatus ? { review_status: invoiceStatus } : {}),
          ...(invoiceKeyword ? { keyword: invoiceKeyword } : {}),
        },
        signal,
      );
      if (signal?.aborted) return;
      setInvoices(Array.isArray(result?.items) ? result.items : []);
      setInvoiceTotal(result?.total || 0);
    } catch (error: unknown) {
      if (isAbortError(error) || signal?.aborted) return;
      setInvoiceError(errorText(error, '发票队列读取失败'));
    } finally {
      if (!signal?.aborted) setLoadingInvoices(false);
    }
  }, [invoicePagination, invoiceStatus, invoiceKeyword]);

  const canReadFinance = hasPermission('finance.read');
  const canReviewWallet = hasPermission('finance.wallet_risk.review');
  const canReadRefunds = hasPermission('finance.refund.read');
  const activeTab = (
    (tab === 'wallet-risks' && canReviewWallet)
    || (tab === 'refunds' && canReadRefunds)
    || ((tab === 'meter-reviews' || tab === 'invoices' || tab === 'bills') && canReadFinance)
  ) ? tab
    : canReviewWallet ? 'wallet-risks'
    : canReadRefunds ? 'refunds'
    : canReadFinance ? 'meter-reviews'
    : '';

  useEffect(() => {
    // 发票列表要求 finance.read。只在打开发票页签时请求，避免进入财务页就拉取无关队列。
    if (activeTab !== 'invoices' || !canReadFinance) return;
    const controller = new AbortController();
    void loadInvoices(controller.signal);
    return () => controller.abort();
  }, [activeTab, canReadFinance, loadInvoices, invoiceReload]);

  const openDecision = (invoice: Invoice, next: 'approve' | 'reject') => {
    decisionEpoch.current = adminSession.epoch();
    setSelected(invoice);
    setDecision(next);
    form.resetFields();
    if (next === 'approve' && invoice.invoice_url) form.setFieldsValue({ invoice_url: invoice.invoice_url });
  };

  const closeDecision = () => {
    if (submitting.current) return;
    setSelected(null);
    setDecision(null);
  };

  const submitDecision = async () => {
    if (!selected || !decision || submitting.current) return;
    if (decisionEpoch.current !== adminSession.epoch()) {
      message.error('登录账号已变化，请重新打开记录');
      return;
    }
    submitting.current = true;
    try {
      const values = await form.validateFields();
      if (decisionEpoch.current !== adminSession.epoch()) {
        message.error('登录账号已变化，请重新打开记录');
        return;
      }
      setSaving(true);
      let result: { review_status?: string } | null = null;
      if (decision === 'approve') {
        result = await approveInvoice(selected.invoice_request_id, values.invoice_url.trim());
      } else {
        await rejectInvoice(selected.invoice_request_id, values.reason.trim());
      }
      if (decision === 'approve') {
        message.success(result?.review_status === 'awaiting_second' ? '首次审核已保存，等待另一名财务复核' : '第二人复核完成，发票已登记开具');
      } else message.success('已拒绝发票申请');
      if (decisionEpoch.current !== adminSession.epoch()) return;
      setSelected(null);
      setDecision(null);
      await loadInvoices();
    } catch (error: unknown) {
      if (decisionEpoch.current !== adminSession.epoch()) return;
      if (!isFormValidationError(error)) message.error(errorText(error, '审核失败'));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  const tabs = [
    ...(canReviewWallet ? [{ key: 'wallet-risks', label: '钱包风控审核', children: <WalletRisks /> }] : []),
    ...(canReadRefunds ? [{ key: 'refunds', label: '退款审核', children: <Refunds /> }] : []),
    ...(canReadFinance ? [{ key: 'bills', label: '账单查询', children: <BillSearch /> }] : []),
    ...(canReadFinance ? [{ key: 'meter-reviews', label: '计量核实', children: <MeterReviews /> }] : []),
    ...(canReadFinance ? [{
          key: 'invoices', label: '发票审核', children: (
            <>
              <Space style={{ marginBottom: 12 }} wrap>
                <Select
                  allowClear
                  placeholder="全部状态"
                  style={{ width: 150 }}
                  value={invoiceStatus || undefined}
                  onChange={(v) => { setInvoiceStatus(v || ''); setInvoicePagination((p) => ({ ...p, page: 1 })); }}
                  options={Object.entries(statusLabel).map(([value, label]) => ({ value, label }))}
                />
                <Input.Search
                  allowClear
                  placeholder="搜索发票号或抬头"
                  style={{ width: 220 }}
                  maxLength={128}
                  value={invoiceKeywordInput}
                  onChange={(e) => {
                    const val = e.target.value;
                    setInvoiceKeywordInput(val);
                    if (!val) { setInvoiceKeyword(''); setInvoicePagination((p) => ({ ...p, page: 1 })); }
                  }}
                  onSearch={(val) => { setInvoiceKeyword(val.trim()); setInvoicePagination((p) => ({ ...p, page: 1 })); }}
                />
                <Button icon={<ReloadOutlined />} onClick={() => setInvoiceReload((n) => n + 1)} loading={loadingInvoices}>刷新</Button>
                {invoiceError && <LoadError title="发票队列加载失败" detail={invoiceError} onRetry={() => setInvoiceReload((n) => n + 1)} />}
              </Space>
              <Table size="middle" rowKey="invoice_request_id" loading={loadingInvoices} dataSource={invoices} scroll={{ x: 1120 }} pagination={{ ...invoiceTablePagination, total: invoiceTotal, showTotal: (t) => `共 ${t} 条` }} columns={[
                { title: '申请单', dataIndex: 'invoice_no', width: 190 },
                { title: '抬头 / 税号', render: (_: unknown, row: Invoice) => <><div>{row.title}</div><Text type="secondary">{row.tax_no || '个人抬头'}</Text></> },
                { title: '用户', dataIndex: 'user_id', width: 90 },
                { title: '金额', dataIndex: 'total_cents', width: 110, render: (cents: number) => `¥${(cents / 100).toFixed(2)}` },
                { title: '类型', dataIndex: 'invoice_type', width: 130, render: (type: string) => type === 'vat_special' ? '增值税专用' : '普通发票' },
                { title: '状态', width: 130, render: (_: unknown, row: Invoice) => { const status = row.queue_review_status || row.review_status; return <Tag color={status === 'pending' ? 'gold' : status === 'awaiting_second' ? 'processing' : status === 'rejected' ? 'red' : 'green'}>{statusLabel[status] || status}</Tag>; } },
                { title: '审核记录', width: 180, render: (_: unknown, row: Invoice) => <><div>首审：{row.first_reviewer_id || '—'}</div><Text type="secondary">复核：{row.second_reviewer_id || '—'}</Text></> },
                { title: '拒绝原因', width: 180, render: (_: unknown, row: Invoice) => row.queue_reject_reason || row.reject_reason },
                { title: '操作', fixed: 'right', width: 190, render: (_: unknown, row: Invoice) => {
                  const status = row.queue_review_status || row.review_status;
                  if (['pending','awaiting_second'].includes(status) && !canReviewInvoice(currentProfile)) return <Text type="secondary">等待财务审核</Text>;
                  if (status === 'pending') return <Space><Button type="link" onClick={() => openDecision(row, 'approve')}>首次审核</Button><Button type="link" danger onClick={() => openDecision(row, 'reject')}>拒绝</Button></Space>;
                  if (status === 'awaiting_second') return row.first_reviewer_id === currentAdminId
                    ? <Text type="secondary">等待其他财务复核</Text>
                    : <Space><Button type="link" onClick={() => openDecision(row, 'approve')}>第二人复核</Button><Button type="link" danger onClick={() => openDecision(row, 'reject')}>拒绝</Button></Space>;
                  return row.invoice_url ? <a href={row.invoice_url} target="_blank" rel="noreferrer">查看发票</a> : null;
                } },
              ]} />
            </>
          ),
        }] : []),
  ];

  return (
    <div className="page-container">
      {tabs.length === 0
        ? <Typography.Text type="secondary">当前账号没有财务队列的查看权限。</Typography.Text>
        : <Tabs activeKey={activeTab} onChange={setTab} destroyOnHidden items={tabs} />}
      <Modal
        title={decision === 'approve' ? (selected?.queue_review_status === 'awaiting_second' ? '第二人复核' : '发票首次审核') : '拒绝发票申请'}
        open={!!selected && !!decision}
        onCancel={closeDecision}
        onOk={() => void submitDecision()}
        confirmLoading={saving}
        closable={!saving}
        maskClosable={!saving}
        keyboard={!saving}
        cancelButtonProps={{ disabled: saving }}
        destroyOnHidden
      >
        {selected && <div style={{ marginBottom: 16 }}>
          <div>{selected.invoice_no} · {selected.title}</div>
          <Text type="secondary">用户 {selected.user_id} · ¥{(selected.total_cents / 100).toFixed(2)}{selected.first_reviewer_id ? ` · 首审人 ${selected.first_reviewer_id}` : ''}</Text>
        </div>}
        <Form form={form} layout="vertical">
          {decision === 'approve'
            ? <Form.Item name="invoice_url" label="已开具的 HTTPS 发票链接（复核时须与首审一致）" rules={[{ required: true, type: 'url', message: '请填写有效的 HTTPS 链接' }, { validator: async (_, value) => { if (value && !value.startsWith('https://')) throw new Error('链接必须使用 HTTPS'); } }]}><Input maxLength={512} placeholder="https://..." /></Form.Item>
            : <Form.Item name="reason" label="拒绝原因" rules={[{ required: true, whitespace: true, max: 255 }]}><Input.TextArea rows={3} maxLength={255} showCount /></Form.Item>}
        </Form>
      </Modal>
    </div>
  );
}
