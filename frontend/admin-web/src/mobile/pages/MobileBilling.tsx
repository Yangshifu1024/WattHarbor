import { Alert, App, Button, Descriptions, Form, Input, InputNumber, Space, Tag, Typography } from 'antd';
import dayjs, { type Dayjs } from 'dayjs';
import { useCallback, useRef, useState } from 'react';
import { adminSession, apiGet, apiPost } from '../../api/client';
import { approveInvoice, listInvoices, rejectInvoice, type InvoiceItem } from '../../api/billing';
import { errorText, isFormValidationError } from '../../api/errorMessage';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { billDateFilters } from '../../pages/BillSearch';
import { refundRecordStatusLabel, refundRecordStatuses } from '../../pages/orders/presentation';
import { money as schemeMoney } from '../../pages/schemes/model';
import { canReviewInvoice, canReviewMeter } from '../../utils/adminPermissions';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDateRangeField } from '../components/MobileDateRangeField';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import { triggerMobileBadgesRefresh, useMobileBadgesContext } from '../layout/useMobileBadges';

const centsYuan = (cents: number) => `¥${(cents / 100).toFixed(2)}`;
const displayCents = (cents: number) => (cents / 100).toFixed(2);
const dateTime = (value?: string | null) => (value ? new Date(value).toLocaleString() : '—');
const beijingTime = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai',
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
});

/* ---------------- 1. 钱包风控审核 ---------------- */
interface RiskReview {
  actor_id: string;
  approved: boolean;
  comment: string;
}
interface RiskRelease {
  actor_id: string;
  comment: string;
  wallet_active: boolean;
}
interface Risk {
  request_id: string;
  user_id: string;
  amount_cents: number;
  reason: string | null;
  created_at: string;
  review?: RiskReview | null;
  review_created_at?: string | null;
  release?: RiskRelease | null;
  release_created_at?: string | null;
  freeze_status?: string | null;
  freeze_linked: boolean;
  can_release: boolean;
  can_review?: boolean;
}
type RiskAction = 'approve' | 'reject' | 'release';

function MobileWalletRisksQueue() {
  const [status, setStatus] = useState<'pending' | 'reviewed'>('pending');
  const [notice, setNotice] = useState('');
  const [selected, setSelected] = useState<{ item: Risk; action: RiskAction } | null>(null);
  const [comment, setComment] = useState('');
  const [submitError, setSubmitError] = useState('');
  const [busy, setBusy] = useState(false);
  const sessionRef = useRef('');
  const flightRef = useRef(false);

  const list = useMobileListPagination<Risk>({
    getKey: (item) => item.request_id,
    errorFallback: '风控记录读取失败',
    deps: [status],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<{ items: Risk[]; total: number }>(
          `/api/v1/admin/billing/wallet-risks?page=${page}&page_size=${pageSize}&status=${status}`,
          undefined,
          signal,
        ),
      [status],
    ),
  });

  const openAction = (item: Risk, action: RiskAction) => {
    sessionRef.current = adminSession.epoch() || '';
    setSelected({ item, action });
    setComment('');
    setSubmitError('');
  };

  const submit = async () => {
    if (flightRef.current || !selected) return;
    const reason = comment.trim();
    if (!reason) {
      setSubmitError(selected.action === 'release' ? '请填写解冻依据' : '请填写审核依据');
      return;
    }
    if (reason.length > 255 || /[\u0000-\u001f\u007f]/.test(reason)) {
      setSubmitError('依据不得超过 255 个字符或包含控制字符');
      return;
    }
    if (sessionRef.current !== (adminSession.epoch() || '')) {
      setSubmitError('登录账号已变化，请关闭窗口后刷新');
      return;
    }
    flightRef.current = true;
    setBusy(true);
    setSubmitError('');
    const { item, action } = selected;
    try {
      if (action === 'release') {
        await apiPost(`/api/v1/admin/billing/wallet-risks/${item.request_id}/release`, { comment: reason });
      } else {
        await apiPost(`/api/v1/admin/billing/wallet-risks/${item.request_id}/review`, {
          approved: action === 'approve',
          comment: reason,
        });
      }
      if (sessionRef.current !== (adminSession.epoch() || '')) return;
      setSelected(null);
      setNotice(
        action === 'release'
          ? '已解除该退款频次冻结。'
          : action === 'approve'
            ? '已通过审核并进入原路退款处理。'
            : '已拒绝该退款申请。',
      );
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (cause) {
      if (sessionRef.current === (adminSession.epoch() || '')) {
        setSubmitError(cause instanceof Error ? cause.message : '操作结果未确认，请使用相同依据重试');
      }
    } finally {
      flightRef.current = false;
      setBusy(false);
    }
  };

  return (
    <div>
      {notice && <Alert type="success" message={notice} closable onClose={() => setNotice('')} style={{ marginBottom: 10 }} />}
      <MobileStickyFilterBar
        showSearch={false}
        pills={[
          { value: 'pending', label: '待审核申请' },
          { value: 'reviewed', label: '审核历史' },
        ]}
        activePill={status}
        onPillChange={(val) => {
          setStatus(val as 'pending' | 'reviewed');
          setNotice('');
        }}
      />
      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="钱包风控记录加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.request_id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(item) => (
          <MobileCard
            title={<MobileCopyText text={item.request_id} label="申请编号" />}
            status={
              item.review ? (
                <Tag color={item.review.approved ? 'green' : 'red'}>
                  {item.review.approved ? '已通过' : '已拒绝'}
                </Tag>
              ) : (
                <Tag color="gold">待审核</Tag>
              )
            }
            fields={[
              { label: '用户 ID', value: <MobileCopyText text={item.user_id} label="用户 ID" /> },
              { label: '申请金额', value: centsYuan(item.amount_cents), tabular: true },
              {
                label: '钱包冻结状态',
                value: item.freeze_status === 'frozen' ? '已冻结' : item.freeze_status ? '未冻结' : '无关联记录',
              },
              { label: '申请原因', value: item.reason || '—' },
            ]}
            bodyExtra={
              (item.review || item.release) && (
                <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)' }}>
                  {item.review && <div>审核：{item.review.comment}</div>}
                  {item.release && <div>解冻：{item.release.comment}</div>}
                </div>
              )
            }
            footerLeft={dateTime(item.created_at)}
            actions={
              <>
                {!item.review && status === 'pending' && item.can_review !== false && (
                  <>
                    <Button size="small" danger disabled={busy} onClick={() => openAction(item, 'reject')}>
                      拒绝
                    </Button>
                    <Button size="small" type="primary" disabled={busy} onClick={() => openAction(item, 'approve')}>
                      通过
                    </Button>
                  </>
                )}
                {item.can_release && (
                  <Button size="small" type="primary" ghost disabled={busy} onClick={() => openAction(item, 'release')}>
                    解除冻结
                  </Button>
                )}
              </>
            }
          />
        )}
      />

      <MobileConfirmSheet
        open={Boolean(selected)}
        onClose={() => !busy && setSelected(null)}
        onConfirm={() => void submit()}
        title={
          selected?.action === 'approve'
            ? '通过钱包退款审核'
            : selected?.action === 'reject'
              ? '拒绝钱包退款申请'
              : '解除退款风控冻结'
        }
        danger={selected?.action !== 'approve'}
        loading={busy}
        error={submitError}
        confirmText={selected?.action === 'release' ? '确认解冻' : selected?.action === 'approve' ? '通过审核' : '拒绝申请'}
        summary={
          selected && (
            <>
              <div>申请编号：{selected.item.request_id}</div>
              <div>用户 ID：{selected.item.user_id} · 金额 {centsYuan(selected.item.amount_cents)}</div>
            </>
          )
        }
        warning={
          selected?.action === 'release'
            ? '仅解除与此申请关联的退款频次冻结，不会解冻其他原因造成的冻结。'
            : undefined
        }
      >
        <Input.TextArea
          aria-label={selected?.action === 'release' ? '解冻依据' : '审核依据'}
          value={comment}
          onChange={(e) => setComment(e.target.value)}
          maxLength={255}
          showCount
          rows={4}
          disabled={busy}
          placeholder={selected?.action === 'release' ? '填写核实情况和解冻依据' : '填写核实情况和审核依据'}
        />
      </MobileConfirmSheet>
    </div>
  );
}

/* ---------------- 2. 退款审核 ---------------- */
interface Refund {
  id: string;
  refund_no: string;
  user_id: string;
  payment_order_id: string;
  refund_cents: number;
  insurance_fee_cents?: number;
  status: string;
  reason: string | null;
  failure_reason: string | null;
  created_at: string | null;
  completed_at: string | null;
  can_retry: boolean;
  execution_policy: string;
  approved_at: string | null;
  can_approve: boolean;
  can_reject: boolean;
}

function MobileRefundsQueue() {
  const [status, setStatus] = useState('');
  const [refundNoInput, setRefundNoInput] = useState('');
  const [refundNo, setRefundNo] = useState('');
  const [notice, setNotice] = useState('');
  const [selected, setSelected] = useState<Refund | null>(null);
  const [action, setAction] = useState<'retry' | 'approve' | 'reject'>('approve');
  const [reason, setReason] = useState('');
  const [submitError, setSubmitError] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const epochRef = useRef<string | null>(null);
  const flightRef = useRef(false);

  const list = useMobileListPagination<Refund>({
    getKey: (item) => item.id,
    errorFallback: '退款记录读取失败',
    deps: [status, refundNo],
    fetchPage: useCallback(
      (page, pageSize, signal) => {
        const params = new URLSearchParams({ page: String(page), page_size: String(pageSize) });
        if (status) params.set('status', status);
        if (refundNo) params.set('refund_no', refundNo);
        return apiGet<{ items: Refund[]; total: number }>('/api/v1/admin/billing/refunds?' + params, undefined, signal);
      },
      [status, refundNo],
    ),
  });

  const openAction = (row: Refund, next: 'retry' | 'approve' | 'reject') => {
    epochRef.current = adminSession.epoch();
    setSelected(row);
    setAction(next);
    setReason('');
    setSubmitError('');
    setNotice('');
  };

  const submit = async () => {
    if (!selected || flightRef.current) return;
    if (!reason.trim()) {
      setSubmitError(action === 'reject' ? '请填写拒绝原因' : action === 'approve' ? '请填写审核意见' : '请填写重试原因');
      return;
    }
    if (epochRef.current !== adminSession.epoch()) {
      setSubmitError('登录账号已变化，请重新打开记录');
      return;
    }
    flightRef.current = true;
    setSubmitting(true);
    setSubmitError('');
    try {
      await apiPost(
        '/api/v1/admin/billing/refunds/' + encodeURIComponent(selected.refund_no) + '/' + action,
        action === 'approve' ? { approve_comment: reason.trim() } : { reason: reason.trim() },
      );
      if (epochRef.current !== adminSession.epoch()) return;
      setSelected(null);
      setNotice(
        action === 'reject'
          ? '已拒绝退款申请，并保存审核原因。'
          : action === 'retry'
            ? '已安排重试原退款任务。'
            : '审核通过，已交由退款任务处理。',
      );
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (e: unknown) {
      if (epochRef.current !== adminSession.epoch()) return;
      setSubmitError(e instanceof Error ? e.message : '操作失败，请稍后再试');
    } finally {
      flightRef.current = false;
      setSubmitting(false);
    }
  };

  return (
    <div>
      {notice && <Alert type="success" showIcon message={notice} closable onClose={() => setNotice('')} style={{ marginBottom: 10 }} />}
      <MobileStickyFilterBar
        searchValue={refundNoInput}
        searchPlaceholder="搜索完整退款单号"
        searchAriaLabel="退款单号"
        onSearchChange={setRefundNoInput}
        onSearchSubmit={(val) => setRefundNo(val.trim())}
        pills={[
          { value: '', label: '全部' },
          ...Object.entries(refundRecordStatuses).map(([value, label]) => ({ value, label })),
        ]}
        activePill={status}
        onPillChange={setStatus}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="退款记录加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={<MobileCopyText text={row.refund_no} label="退款单号" />}
            status={<Tag>{refundRecordStatusLabel(row.status)}</Tag>}
            fields={[
              { label: '用户 ID', value: <MobileCopyText text={row.user_id} label="用户 ID" /> },
              { label: '退款金额', value: centsYuan(row.refund_cents), tabular: true },
              {
                label: '含退保费',
                value: row.insurance_fee_cents && row.insurance_fee_cents > 0 ? centsYuan(row.insurance_fee_cents) : '—',
                tabular: true,
              },
              {
                label: '审核状态',
                value:
                  row.status === 'rejected'
                    ? '已拒绝'
                    : row.approved_at
                      ? '审核通过'
                      : row.execution_policy === 'manual_review'
                        ? '待审核'
                        : '—',
              },
              ...(row.reason ? [{ label: '申请原因', value: row.reason, fullWidth: true }] : []),
              ...(row.failure_reason ? [{ label: '异常说明', value: row.failure_reason, fullWidth: true }] : []),
            ]}
            footerLeft={`创建：${dateTime(row.created_at)}`}
            actions={
              <>
                {row.can_reject && (
                  <Button size="small" danger onClick={() => openAction(row, 'reject')}>
                    拒绝申请
                  </Button>
                )}
                {row.can_approve && (
                  <Button size="small" type="primary" onClick={() => openAction(row, 'approve')}>
                    审核通过
                  </Button>
                )}
                {row.can_retry && (
                  <Button size="small" onClick={() => openAction(row, 'retry')}>
                    重试任务
                  </Button>
                )}
              </>
            }
          />
        )}
      />

      <MobileConfirmSheet
        open={Boolean(selected)}
        onClose={() => !submitting && !flightRef.current && setSelected(null)}
        onConfirm={() => void submit()}
        title={action === 'reject' ? '拒绝退款申请' : action === 'approve' ? '退款审核确认' : '重试退款任务'}
        danger={action === 'reject'}
        loading={submitting}
        error={submitError}
        confirmText={action === 'reject' ? '确认拒绝' : action === 'approve' ? '同意退款' : '确认重试'}
        summary={
          selected && (
            <>
              <div>退款单号：{selected.refund_no}</div>
              <div>用户 ID：{selected.user_id} · 退款金额 {centsYuan(selected.refund_cents)}</div>
            </>
          )
        }
        warning={
          action === 'reject'
            ? '拒绝后此申请不再执行退款，请填写具体原因。'
            : action === 'approve'
              ? '由发起人以外的财务人员审核。通过后安排退款，请以实际到账为准。'
              : '继续处理这笔退款，受理后请刷新关注结果。'
        }
      >
        <Input.TextArea
          aria-label={action === 'reject' ? '拒绝原因' : action === 'approve' ? '审核意见' : '重试原因'}
          placeholder={
            action === 'reject' ? '填写拒绝退款的具体原因' : action === 'approve' ? '填写审核依据与意见' : '填写已核实的异常及重试原因'
          }
          value={reason}
          maxLength={255}
          showCount
          rows={3}
          disabled={submitting}
          onChange={(e) => setReason(e.target.value)}
        />
      </MobileConfirmSheet>
    </div>
  );
}

/* ---------------- 3. 计量核实 ---------------- */
type Segment = { started_at: string; ended_at: string; energy_wh: number };
type MeterSource = {
  offer?: { price_cents: number };
  suspect_end_energy_wh?: number;
  no_billable_interval?: boolean;
  meter: { started_at: string; ended_at: string; charged_wh: number; charged_seconds: number; segments?: Segment[] };
  rule: { spec: { electric?: { periods: { end_minute: number; electric_cents: number; service_cents: number }[] } } };
};
type MeterReviewRecord = {
  id: number;
  status: string;
  first_reviewer_id: number;
  second_reviewer_id: number | null;
  reason: string;
  reject_reason: string | null;
  zero_amount?: boolean;
  corrected: MeterSource;
  original: MeterSource;
};
type MeterEntry = {
  charge_order_id: number;
  order_no: string;
  reason: string;
  status: string;
  source: MeterSource;
  reviews: MeterReviewRecord[];
};
const meterLabels: Record<string, string> = {
  pending: '待核实',
  resolved: '已完成计费',
  awaiting_second: '待第二人复核',
  approved: '已复核通过',
  rejected: '已拒绝',
};
const meterFmt = (v: string) => dayjs(v).format('YYYY-MM-DD HH:mm:ss');

function MobileMeterReviewsQueue() {
  const { message } = App.useApp();
  const { profile } = useAdminSession();
  const actor = Number(profile?.admin_user_id || 0);
  const canReview = canReviewMeter(profile);

  const [status, setStatus] = useState('pending');
  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [selected, setSelected] = useState<MeterEntry | null>(null);
  const [editing, setEditing] = useState(false);
  const [amountOpen, setAmountOpen] = useState(false);
  const [rejecting, setRejecting] = useState(false);
  const [rejectReason, setRejectReason] = useState('');
  const [saving, setSaving] = useState(false);
  const [reqID, setReqID] = useState('');
  const [epoch, setEpoch] = useState<string | null>(null);
  const [form] = Form.useForm();
  const [amountForm] = Form.useForm();

  const list = useMobileListPagination<MeterEntry>({
    getKey: (item) => item.charge_order_id,
    errorFallback: '核实队列读取失败',
    deps: [status, keyword],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<{ items: MeterEntry[]; total: number }>(
          '/api/v1/admin/billing/meter-reviews',
          { page, page_size: pageSize, status, keyword },
          signal,
        ),
      [status, keyword],
    ),
  });

  const latest = selected?.reviews.find(
    (review) =>
      selected.source?.suspect_end_energy_wh == null
      || review.status !== 'approved'
      || review.original?.suspect_end_energy_wh != null,
  );

  const openEntry = (row: MeterEntry) => {
    setEpoch(adminSession.epoch());
    setSelected(row);
    setEditing(false);
  };

  const propose = () => {
    if (!selected) return;
    setReqID(crypto.randomUUID());
    setEditing(true);
    form.setFieldsValue({
      reason: '',
      segments: [
        {
          started_at: dayjs(selected.source.meter.started_at).format('YYYY-MM-DD HH:mm:ss.SSS'),
          ended_at: dayjs(selected.source.meter.ended_at).format('YYYY-MM-DD HH:mm:ss.SSS'),
          energy_wh: selected.source.suspect_end_energy_wh == null ? selected.source.meter.charged_wh : undefined,
        },
      ],
    });
  };

  const saveSegments = async () => {
    if (!selected || saving) return;
    try {
      const values = await form.validateFields();
      if (epoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开记录');
      setSaving(true);
      const segments = values.segments.map((s: Segment) => {
        const start = dayjs(s.started_at);
        const end = dayjs(s.ended_at);
        if (!start.isValid() || !end.isValid()) throw new Error('请填写有效的起止时间');
        return { ...s, started_at: start.toISOString(), ended_at: end.toISOString() };
      });
      await apiPost(`/api/v1/admin/billing/meter-reviews/${selected.charge_order_id}/propose`, {
        request_id: reqID,
        reason: values.reason,
        segments,
      });
      message.success('首次核实已保存，等待另一名财务复核');
      setSelected(null);
      setEditing(false);
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '提交失败'));
    } finally {
      setSaving(false);
    }
  };

  const decide = async (approve: boolean) => {
    if (!selected || !latest || saving) return;
    try {
      if (epoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开记录');
      setSaving(true);
      await apiPost(`/api/v1/admin/billing/meter-reviews/${selected.charge_order_id}/decide`, {
        review_id: latest.id,
        approve,
        reason: rejectReason,
      });
      message.success(approve ? '复核通过，订单已恢复计费' : '已拒绝，可补充依据后重新提交');
      setSelected(null);
      setRejecting(false);
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (e: unknown) {
      message.error(errorText(e, '审核失败'));
    } finally {
      setSaving(false);
    }
  };

  const settleAmount = async () => {
    if (!selected || saving) return;
    try {
      const v = await amountForm.validateFields();
      const electricCents = Math.round(v.electric * 100);
      const serviceCents = Math.round(v.service * 100);
      if (electricCents + serviceCents === 0 && Array.from(String(v.reason).trim()).length > 500) {
        throw new Error('免单依据最多 500 字');
      }
      if (epoch !== adminSession.epoch()) throw new Error('登录账号已变化，请重新打开');
      setSaving(true);
      const resolution = await apiPost<{ queued: boolean; awaiting_review: boolean }>(
        '/api/v1/admin/billing/meter-reviews/' + selected.charge_order_id + '/resolve-amount',
        {
          request_id: reqID,
          reason: v.reason,
          electric_cents: electricCents,
          service_cents: serviceCents,
        },
      );
      message.success(
        resolution.awaiting_review ? '已提交免单申请，等待另一名财务审核' : '最终收费依据已保存，系统将结算并退还剩余预付',
      );
      setAmountOpen(false);
      setSelected(null);
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '结算提交失败'));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="搜索订单号"
        searchAriaLabel="核实订单号"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        pills={[
          { value: 'pending', label: '待核实' },
          { value: 'resolved', label: '已完成计费' },
          { value: '', label: '全部' },
        ]}
        activePill={status}
        onPillChange={setStatus}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="计量核实队列加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.charge_order_id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(r) => {
          const latestRec = r.reviews[0];
          const displayStatus = r.status === 'resolved' ? 'resolved' : latestRec?.status || r.status;
          const isSelfFirstReviewer = latestRec?.status === 'awaiting_second' && latestRec.first_reviewer_id === actor;
          return (
            <MobileCard
              title={<MobileCopyText text={r.order_no} label="订单号" />}
              status={<Tag color={displayStatus === 'awaiting_second' ? 'processing' : undefined}>{meterLabels[displayStatus] || displayStatus}</Tag>}
              fields={[
                { label: '异常原因', value: r.reason, fullWidth: true },
                {
                  label: '结束电量',
                  value:
                    r.source?.suspect_end_energy_wh == null
                      ? `${r.source?.meter?.charged_wh ?? '—'} Wh`
                      : `${r.source.suspect_end_energy_wh} Wh（原始读数）`,
                  tabular: true,
                },
                {
                  label: '双人复核记录',
                  value: latestRec
                    ? `首审 ${latestRec.first_reviewer_id} · 复核 ${latestRec.second_reviewer_id || '—'}`
                    : '尚未核实',
                },
              ]}
              footerLeft={isSelfFirstReviewer ? '您已完成首审，等待其他财务人员复核' : undefined}
              actions={
                <Button
                  size="small"
                  type="primary"
                  ghost
                  disabled={!r.source?.meter || !r.source?.rule}
                  onClick={() => openEntry(r)}
                >
                  查看核实
                </Button>
              }
            />
          );
        }}
      />

      <MobileDetailView
        open={Boolean(selected)}
        onBack={() => {
          if (!saving) {
            setSelected(null);
            setEditing(false);
          }
        }}
        backLabel="返回核实列表"
        title="实际计量核实"
        footer={
          selected &&
          canReview &&
          latest?.status === 'awaiting_second' &&
          latest.first_reviewer_id !== actor ? (
            <>
              <Button
                danger
                disabled={saving}
                onClick={() => {
                  setRejectReason('');
                  setRejecting(true);
                }}
              >
                {latest.zero_amount ? '拒绝免单' : '拒绝读数'}
              </Button>
              <Button type="primary" loading={saving} onClick={() => void decide(true)}>
                {latest.zero_amount ? '确认免单并全额退款' : '确认读数并恢复计费'}
              </Button>
            </>
          ) : undefined
        }
      >
        {selected && (
          <Space direction="vertical" size="small" style={{ width: '100%' }}>
            <Alert
              type="info"
              showIcon
              message={
                selected.source.suspect_end_energy_wh == null
                  ? '可补充可靠分段读数，或依据原始记录填写最终收费金额。免单须由另一名财务审核。'
                  : '请根据原始记录填写实测分段电量，并由另一名财务人员复核。'
              }
            />
            {latest?.status === 'awaiting_second' && latest.first_reviewer_id === actor && (
              <Alert type="warning" showIcon message="您已完成首审，等待其他财务人员复核，不能自行确认。" />
            )}
            <div className="wh-mob-card">
              <Descriptions
                bordered
                size="small"
                column={1}
                items={[
                  { key: 'order', label: '订单号', children: <MobileCopyText text={selected.order_no} label="订单号" /> },
                  {
                    key: 'time',
                    label: '原始时段',
                    children: `${meterFmt(selected.source.meter.started_at)} 至 ${meterFmt(selected.source.meter.ended_at)}`,
                  },
                  { key: 'budget', label: '预付上限', children: schemeMoney(selected.source.offer?.price_cents ?? 0) },
                  {
                    key: 'wh',
                    label: selected.source.suspect_end_energy_wh == null ? '实际总电量' : '待核实原始电量',
                    children: `${selected.source.suspect_end_energy_wh ?? selected.source.meter.charged_wh} Wh`,
                  },
                ]}
              />
            </div>

            {selected.reviews.map((r) => (
              <div key={r.id} className="wh-mob-card">
                <Typography.Text strong>
                  {r.zero_amount ? '免单申请 · ' : ''}{meterLabels[r.status] || r.status}
                </Typography.Text>
                <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)', marginTop: 4 }}>
                  首审人 {r.first_reviewer_id} · 复核人 {r.second_reviewer_id || '—'}
                </div>
                <div style={{ fontSize: 13, marginTop: 6 }}>
                  依据：{r.reason}
                  {r.reject_reason ? `；拒绝：${r.reject_reason}` : ''}
                </div>
                {!r.zero_amount &&
                  r.corrected.meter.segments?.map((seg, idx) => (
                    <div
                      key={idx}
                      style={{ fontSize: 12, color: 'var(--admin-text-secondary)', marginTop: 4 }}
                      className="wh-mob-tabular"
                    >
                      段 {idx + 1}：{meterFmt(seg.started_at)} ~ {meterFmt(seg.ended_at)} · {seg.energy_wh} Wh
                    </div>
                  ))}
              </div>
            ))}

            {canReview && selected.status === 'pending' && selected.source.suspect_end_energy_wh == null && (
              <Button
                block
                style={{ minHeight: 44 }}
                onClick={() => {
                  setReqID(crypto.randomUUID());
                  amountForm.setFieldsValue({ electric: 0, service: 0, reason: '' });
                  setAmountOpen(true);
                }}
              >
                填写最终收费 / 申请免单
              </Button>
            )}

            {canReview
              && selected.status === 'pending'
              && !editing
              && (selected.source.suspect_end_energy_wh != null || (selected.source.rule.spec.electric?.periods?.length ?? 0) > 0)
              && (!latest || latest.status === 'rejected') && (
                <Button type="primary" block style={{ minHeight: 44 }} onClick={propose}>
                  填写分段读数
                </Button>
              )}

            {editing && (
              <div className="wh-mob-card">
                <Form form={form} layout="vertical" disabled={saving}>
                  <Form.Item name="reason" label="核实依据" rules={[{ required: true, whitespace: true, max: 500 }]}>
                    <Input.TextArea rows={2} />
                  </Form.Item>
                  <Form.List name="segments">
                    {(fields, { add, remove }) => (
                      <>
                        {fields.map((field) => (
                          <div key={field.key} style={{ borderBottom: '1px solid var(--admin-border-subtle)', paddingBottom: 8, marginBottom: 8 }}>
                            <Form.Item name={[field.name, 'started_at']} label="开始时间" rules={[{ required: true }]}>
                              <Input placeholder="YYYY-MM-DD HH:mm:ss" />
                            </Form.Item>
                            <Form.Item name={[field.name, 'ended_at']} label="结束时间" rules={[{ required: true }]}>
                              <Input placeholder="YYYY-MM-DD HH:mm:ss" />
                            </Form.Item>
                            <Form.Item name={[field.name, 'energy_wh']} label="实际 Wh" rules={[{ required: true }]}>
                              <InputNumber min={0} max={4294967295} precision={0} style={{ width: '100%' }} />
                            </Form.Item>
                            <Button size="small" danger onClick={() => remove(field.name)}>
                              删除该段
                            </Button>
                          </div>
                        ))}
                        <Button
                          block
                          style={{ marginBottom: 12 }}
                          onClick={() => add(selected.source.suspect_end_energy_wh == null ? { energy_wh: 0 } : {})}
                        >
                          添加计量分段
                        </Button>
                      </>
                    )}
                  </Form.List>
                  <div style={{ display: 'flex', gap: 12 }}>
                    <Button disabled={saving} onClick={() => setEditing(false)} style={{ flex: 1, minHeight: 44 }}>
                      取消填写
                    </Button>
                    <Button type="primary" loading={saving} onClick={() => void saveSegments()} style={{ flex: 1, minHeight: 44 }}>
                      提交首次核实
                    </Button>
                  </div>
                </Form>
              </div>
            )}
          </Space>
        )}
      </MobileDetailView>

      <BottomSheet
        open={amountOpen}
        onClose={() => !saving && setAmountOpen(false)}
        title="记录最终收费金额"
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setAmountOpen(false)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void settleAmount()}>
              提交结算
            </Button>
          </>
        }
      >
        <Alert
          type="info"
          style={{ marginBottom: 12 }}
          message={`预付 ${schemeMoney(selected?.source.offer?.price_cents ?? 0)}。两项均为 0 时提交免单，复核通过后全额退款。`}
        />
        <Form form={amountForm} layout="vertical" disabled={saving}>
          <Form.Item name="electric" label="最终电费（元）" rules={[{ required: true }]}>
            <InputNumber min={0} precision={2} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="service" label="最终服务费 / 套餐消费（元）" rules={[{ required: true }]}>
            <InputNumber min={0} precision={2} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="reason" label="核对依据" rules={[{ required: true, whitespace: true, max: 1000 }]}>
            <Input.TextArea rows={3} />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileConfirmSheet
        open={rejecting}
        onClose={() => !saving && setRejecting(false)}
        onConfirm={() => void decide(false)}
        title="拒绝分段读数"
        danger
        loading={saving}
        confirmDisabled={!rejectReason.trim()}
        confirmText="确认拒绝"
      >
        <Input.TextArea
          aria-label="拒绝依据"
          value={rejectReason}
          maxLength={500}
          rows={3}
          onChange={(e) => setRejectReason(e.target.value)}
          placeholder="填写拒绝依据"
        />
      </MobileConfirmSheet>
    </div>
  );
}

/* ---------------- 4. 发票审核（双人分离） ---------------- */
const invoiceStatusLabel: Record<string, string> = {
  pending: '待首次审核',
  awaiting_second: '待第二人复核',
  approved: '已复核并开具',
  rejected: '已拒绝',
  issued: '已开具',
};

function MobileInvoicesQueue() {
  const { message } = App.useApp();
  const { profile } = useAdminSession();
  const currentAdminId = String(profile?.admin_user_id || '');
  const canReview = canReviewInvoice(profile);

  const [invoiceStatus, setInvoiceStatus] = useState('');
  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [selected, setSelected] = useState<InvoiceItem | null>(null);
  const [decision, setDecision] = useState<'approve' | 'reject' | null>(null);
  const [saving, setSaving] = useState(false);
  const [form] = Form.useForm();
  const decisionEpoch = useRef<string | null>(null);
  const submitting = useRef(false);

  const list = useMobileListPagination<InvoiceItem>({
    getKey: (item) => item.invoice_request_id,
    errorFallback: '发票队列读取失败',
    deps: [invoiceStatus, keyword],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        listInvoices(
          {
            page,
            page_size: pageSize,
            ...(invoiceStatus ? { review_status: invoiceStatus } : {}),
            ...(keyword ? { keyword } : {}),
          },
          signal,
        ),
      [invoiceStatus, keyword],
    ),
  });

  const openDecision = (invoice: InvoiceItem, next: 'approve' | 'reject') => {
    decisionEpoch.current = adminSession.epoch();
    setSelected(invoice);
    setDecision(next);
    form.resetFields();
    if (next === 'approve' && invoice.invoice_url) form.setFieldsValue({ invoice_url: invoice.invoice_url });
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
        message.success(
          result?.review_status === 'awaiting_second' ? '首次审核已保存，等待另一名财务复核' : '第二人复核完成，发票已登记开具',
        );
      } else {
        message.success('已拒绝发票申请');
      }
      if (decisionEpoch.current !== adminSession.epoch()) return;
      setSelected(null);
      setDecision(null);
      triggerMobileBadgesRefresh();
      await list.refresh();
    } catch (error: unknown) {
      if (decisionEpoch.current !== adminSession.epoch()) return;
      if (!isFormValidationError(error)) message.error(errorText(error, '审核失败'));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="搜索发票号或抬头"
        searchAriaLabel="搜索发票号或抬头"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        pills={[
          { value: '', label: '全部' },
          ...Object.entries(invoiceStatusLabel).map(([value, label]) => ({ value, label })),
        ]}
        activePill={invoiceStatus}
        onPillChange={setInvoiceStatus}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="发票队列加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.invoice_request_id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => {
          const status = row.queue_review_status || row.review_status;
          const isSelfFirstReviewer = status === 'awaiting_second' && row.first_reviewer_id === currentAdminId;
          return (
            <MobileCard
              title={<MobileCopyText text={row.invoice_no} label="发票申请单号" />}
              status={
                <Tag
                  color={
                    status === 'pending'
                      ? 'gold'
                      : status === 'awaiting_second'
                        ? 'processing'
                        : status === 'rejected'
                          ? 'red'
                          : 'green'
                  }
                >
                  {invoiceStatusLabel[status] || status}
                </Tag>
              }
              fields={[
                { label: '抬头 / 税号', value: `${row.title}（${row.tax_no || '个人抬头'}）`, fullWidth: true },
                { label: '开票金额', value: centsYuan(row.total_cents), tabular: true },
                { label: '发票类型', value: row.invoice_type === 'vat_special' ? '增值税专用' : '普通发票' },
                { label: '用户 ID', value: <MobileCopyText text={row.user_id} label="用户 ID" /> },
                {
                  label: '双人审核记录',
                  value: `首审 ${row.first_reviewer_id || '—'} · 复核 ${row.second_reviewer_id || '—'}`,
                },
                ...(row.queue_reject_reason || row.reject_reason
                  ? [{ label: '拒绝原因', value: row.queue_reject_reason || row.reject_reason, fullWidth: true }]
                  : []),
              ]}
              footerLeft={
                isSelfFirstReviewer ? (
                  <Button size="small" disabled>
                    您已完成首审，等待其他财务人员复核
                  </Button>
                ) : undefined
              }
              actions={
                <>
                  {['pending', 'awaiting_second'].includes(status) && !canReview && (
                    <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                      等待财务审核
                    </Typography.Text>
                  )}
                  {canReview && status === 'pending' && (
                    <>
                      <Button size="small" danger onClick={() => openDecision(row, 'reject')}>
                        拒绝
                      </Button>
                      <Button size="small" type="primary" onClick={() => openDecision(row, 'approve')}>
                        首次审核
                      </Button>
                    </>
                  )}
                  {canReview && status === 'awaiting_second' && !isSelfFirstReviewer && (
                    <>
                      <Button size="small" danger onClick={() => openDecision(row, 'reject')}>
                        拒绝
                      </Button>
                      <Button size="small" type="primary" onClick={() => openDecision(row, 'approve')}>
                        第二人复核
                      </Button>
                    </>
                  )}
                  {!['pending', 'awaiting_second'].includes(status) && row.invoice_url && (
                    <Button size="small" type="link" href={row.invoice_url} target="_blank" rel="noreferrer">
                      查看发票
                    </Button>
                  )}
                </>
              }
            />
          );
        }}
      />

      <MobileConfirmSheet
        open={Boolean(selected && decision)}
        onClose={() => !submitting.current && (setSelected(null), setDecision(null))}
        onConfirm={() => void submitDecision()}
        title={
          decision === 'approve'
            ? selected?.queue_review_status === 'awaiting_second'
              ? '第二人复核确认'
              : '发票首次审核'
            : '拒绝发票申请'
        }
        danger={decision === 'reject'}
        loading={saving}
        confirmText={decision === 'approve' ? '确认提交' : '确认拒绝'}
        summary={
          selected && (
            <>
              <div>{selected.invoice_no} · {selected.title}</div>
              <div>
                用户 {selected.user_id} · {centsYuan(selected.total_cents)}
                {selected.first_reviewer_id ? ` · 首审人 ${selected.first_reviewer_id}` : ''}
              </div>
            </>
          )
        }
      >
        <Form form={form} layout="vertical" disabled={saving}>
          {decision === 'approve' ? (
            <Form.Item
              name="invoice_url"
              label="已开具的 HTTPS 发票链接（复核时须与首审一致）"
              rules={[
                { required: true, type: 'url', message: '请填写有效的 HTTPS 链接' },
                {
                  validator: async (_, value) => {
                    if (value && !value.startsWith('https://')) throw new Error('链接必须使用 HTTPS');
                  },
                },
              ]}
            >
              <Input maxLength={512} placeholder="https://..." />
            </Form.Item>
          ) : (
            <Form.Item name="reason" label="拒绝原因" rules={[{ required: true, whitespace: true, max: 255 }]}>
              <Input.TextArea rows={3} maxLength={255} showCount />
            </Form.Item>
          )}
        </Form>
      </MobileConfirmSheet>
    </div>
  );
}

/* ---------------- 5. 账单查询 ---------------- */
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

interface BillFilters {
  number?: string;
  station_id?: string;
  dates?: [Dayjs, Dayjs];
}

function MobileBillSearchQueue() {
  const [numberInput, setNumberInput] = useState('');
  const [filterOpen, setFilterOpen] = useState(false);
  const [filterValues, setFilterValues] = useState<BillFilters>({});
  const [filterForm] = Form.useForm<BillFilters>();

  const list = useMobileListPagination<Bill>({
    getKey: (item) => item.bill_no,
    errorFallback: '账单读取失败',
    deps: [filterValues],
    fetchPage: useCallback(
      (page, pageSize, signal) => {
        const params: Record<string, unknown> = { page, page_size: pageSize };
        if (filterValues.number?.trim()) params.number = filterValues.number.trim();
        if (filterValues.station_id?.trim()) params.station_id = filterValues.station_id.trim();
        if (filterValues.dates) Object.assign(params, billDateFilters(filterValues.dates));
        return apiGet<{ items: Bill[]; total: number }>('/api/v1/admin/bills', params, signal);
      },
      [filterValues],
    ),
  });

  const advCount = Number(Boolean(filterValues.station_id)) + Number(Boolean(filterValues.dates));

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={numberInput}
        searchPlaceholder="搜索账单号或订单号"
        searchAriaLabel="单号"
        onSearchChange={setNumberInput}
        onSearchSubmit={(val) => setFilterValues((prev) => ({ ...prev, number: val.trim() || undefined }))}
        filterCount={advCount}
        onOpenFilter={() => {
          filterForm.setFieldsValue(filterValues);
          setFilterOpen(true);
        }}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="账单查询失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.bill_no}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(bill) => (
          <MobileCard
            title={<MobileCopyText text={bill.bill_no} label="账单号" />}
            fields={[
              { label: '订单号', value: <MobileCopyText text={bill.order_no} label="订单号" /> },
              { label: '站点编号', value: bill.station_id ?? '—' },
              { label: '折扣前计费', value: `¥${displayCents(bill.total_cents)}`, tabular: true },
              { label: '优惠 / 预付', value: `¥${displayCents(bill.discount_cents)} / ¥${displayCents(bill.prepaid_cents)}`, tabular: true },
              { label: '已退款 / 差额', value: `¥${displayCents(bill.refund_cents)} / ¥${displayCents(bill.shortfall_cents)}`, tabular: true },
              { label: '充电保费', value: `¥${displayCents(bill.insurance_fee_cents || 0)}`, tabular: true },
            ]}
            footerLeft={`签发（北京时间）：${beijingTime.format(new Date(bill.issued_at))}`}
          />
        )}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="账单筛选（北京时间）"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setNumberInput('');
                setFilterValues({});
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={async () => {
                const values = await filterForm.validateFields();
                setFilterValues((prev) => ({
                  ...prev,
                  station_id: values.station_id?.trim() || undefined,
                  dates: values.dates,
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
          <Form.Item
            name="station_id"
            label="站点编号"
            rules={[{ pattern: /^[1-9]\d*$/, message: '请输入正整数站点编号' }]}
          >
            <Input allowClear inputMode="numeric" placeholder="站点编号" />
          </Form.Item>
          <Form.Item name="dates" label="签发日期范围（北京时间）">
            <MobileDateRangeField />
          </Form.Item>
        </Form>
      </BottomSheet>
    </div>
  );
}

/**
 * 移动端财务双人审核与账单中心：
 * 严格按权限仅挂载持有权限的子队列胶囊，切换后再触发对应队列请求。
 */
export default function MobileBilling() {
  const { hasPermission } = useAdminSession();
  const { badges } = useMobileBadgesContext();
  const canReadFinance = hasPermission('finance.read');
  const canReviewWallet = hasPermission('finance.wallet_risk.review');
  const canReadRefunds = hasPermission('finance.refund.read');

  const [tab, setTab] = useState('');
  const activeTab =
    (tab === 'wallet-risks' && canReviewWallet)
    || (tab === 'refunds' && canReadRefunds)
    || ((tab === 'meter-reviews' || tab === 'invoices' || tab === 'bills') && canReadFinance)
      ? tab
      : canReviewWallet
        ? 'wallet-risks'
        : canReadRefunds
          ? 'refunds'
          : canReadFinance
            ? 'meter-reviews'
            : '';

  const options = [
    ...(canReviewWallet
      ? [{ label: `钱包风控${badges.walletRisks ? `(${badges.walletRisks})` : ''}`, value: 'wallet-risks' }]
      : []),
    ...(canReadRefunds
      ? [{ label: `退款审核${badges.refunds ? `(${badges.refunds})` : ''}`, value: 'refunds' }]
      : []),
    ...(canReadFinance
      ? [
          { label: `计量核实${badges.meterReviews ? `(${badges.meterReviews})` : ''}`, value: 'meter-reviews' },
          { label: `发票审核${badges.invoices ? `(${badges.invoices})` : ''}`, value: 'invoices' },
          { label: '账单查询', value: 'bills' },
        ]
      : []),
  ];

  if (options.length === 0) {
    return (
      <div className="wh-mob-card">
        <Typography.Text type="secondary">当前账号没有财务队列的查看权限。</Typography.Text>
      </div>
    );
  }

  return (
    <div>
      <div className="wh-mob-pill-wrap" role="tablist" aria-label="财务子队列" style={{ marginBottom: 10 }}>
        {options.map((opt) => {
          const active = activeTab === opt.value;
          return (
            <button
              key={opt.value}
              type="button"
              role="tab"
              aria-selected={active}
              className={`wh-mob-pill${active ? ' is-active' : ''}`}
              onClick={() => setTab(opt.value)}
            >
              {opt.label}
            </button>
          );
        })}
      </div>

      {activeTab === 'wallet-risks' && canReviewWallet && <MobileWalletRisksQueue />}
      {activeTab === 'refunds' && canReadRefunds && <MobileRefundsQueue />}
      {activeTab === 'meter-reviews' && canReadFinance && <MobileMeterReviewsQueue />}
      {activeTab === 'invoices' && canReadFinance && <MobileInvoicesQueue />}
      {activeTab === 'bills' && canReadFinance && <MobileBillSearchQueue />}
    </div>
  );
}
