import { App, Button, Form, Image, Input, Segmented, Select, Tag, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { apiGet, apiPost } from '../../api/client';
import { errorText, isAbortError, isFormValidationError } from '../../api/errorMessage';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { formatTime } from '../../utils/time';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import { triggerMobileBadgesRefresh } from '../layout/useMobileBadges';

const feedbackEndpoint = '/api/v1/admin/feedback';
const faultsEndpoint = '/api/v1/admin/device-fault-reports';

interface Feedback {
  id: string;
  user_id: string;
  order_id: string | null;
  rating: number | null;
  category: string;
  content: string | null;
  images: string[];
  status: 'pending' | 'processed' | 'closed';
  reply_content: string | null;
  created_at: string;
}

interface Fault {
  id: string;
  device_id: string;
  port_no?: number | null;
  user_id: string | null;
  report_source: string;
  fault_type: string;
  description: string | null;
  images: string[];
  status: 'open' | 'dispatched' | 'fixed' | 'closed';
  assigned_to: string | null;
  assignee_name: string | null;
  created_at: string;
}

interface FaultEvent {
  event_id: string;
  event_type: string;
  actor_id?: string | null;
  assigned_to?: string | null;
  from_status: string | null;
  to_status: string | null;
  note: string | null;
  created_at: string;
}

interface Assignee {
  id: string;
  name: string;
}

interface ListResult<T> {
  items: T[];
  total: number;
  page: number;
  page_size: number;
}

const feedbackStatus: Record<string, string> = { pending: '待处理', processed: '已回复', closed: '已关闭' };
const faultStatus: Record<string, string> = { open: '待派单', dispatched: '处理中', fixed: '已修复', closed: '已关闭' };
const faultType: Record<string, string> = {
  mechanical: '机械故障',
  electrical: '电气故障',
  communication: '通讯故障',
  display: '显示故障',
  other: '其他',
};
const category: Record<string, string> = { rating: '评价', complaint: '投诉', suggestion: '建议' };
const faultEventLabel: Record<string, string> = {
  reported: '用户提交报修',
  dispatched: '首次派单',
  reassigned: '改派',
  fixed: '标记已修复',
  closed: '关闭报修',
  migration_baseline: '迁移时状态快照',
};

function PhotoGrid({ urls }: { urls: string[] }) {
  if (!urls?.length) return null;
  return (
    <Image.PreviewGroup>
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(3, 1fr)', gap: 6, marginTop: 8 }}>
        {urls.map((url) => (
          <Image
            key={url}
            src={url}
            height={72}
            style={{ width: '100%', objectFit: 'cover', borderRadius: 6 }}
          />
        ))}
      </div>
    </Image.PreviewGroup>
  );
}

/**
 * 移动端客服反馈与设备报修中心：
 * 严格遵循 feedback.read / fault.read 权限按需加载（未激活或无权限绝不请求）；
 * 图片 3 列缩略图点击全屏预览；回复/关闭/派单/修复与时间轴全部采用移动 BottomSheet。
 */
export default function MobileCasework() {
  const { message } = App.useApp();
  const { profile, hasPermission } = useAdminSession();
  const currentAdminId = String(profile?.admin_user_id || '');

  const canFeedback = hasPermission('feedback.read');
  const canFaults = hasPermission('fault.read');
  const canDispatch = hasPermission('fault.dispatch');

  const [tab, setTab] = useState('');
  const activeTab =
    (tab === 'feedback' && canFeedback) || (tab === 'faults' && canFaults)
      ? tab
      : canFeedback
        ? 'feedback'
        : canFaults
          ? 'faults'
          : '';

  const [feedbackStatusFilter, setFeedbackStatusFilter] = useState('');
  const [faultStatusFilter, setFaultStatusFilter] = useState('');

  const [replying, setReplying] = useState<Feedback | null>(null);
  const [closingFeedback, setClosingFeedback] = useState<Feedback | null>(null);
  const [assigning, setAssigning] = useState<Fault | null>(null);
  const [resolving, setResolving] = useState<{ fault: Fault; status: 'fixed' | 'closed' } | null>(null);
  const [historyFault, setHistoryFault] = useState<Fault | null>(null);
  const [history, setHistory] = useState<FaultEvent[]>([]);
  const [historyLoading, setHistoryLoading] = useState(false);
  const [historyError, setHistoryError] = useState<string | null>(null);
  const [assignees, setAssignees] = useState<Assignee[]>([]);
  const [assigneesLoading, setAssigneesLoading] = useState(false);
  const [assigneesError, setAssigneesError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const [replyForm] = Form.useForm();
  const [dispatchForm] = Form.useForm();
  const [resolveForm] = Form.useForm();
  const historyController = useRef<AbortController | null>(null);
  const assigneeController = useRef<AbortController | null>(null);
  const historyGeneration = useRef(0);

  useEffect(
    () => () => {
      historyController.current?.abort();
      assigneeController.current?.abort();
    },
    [],
  );

  const feedbackList = useMobileListPagination<Feedback>({
    enabled: activeTab === 'feedback',
    getKey: (item) => item.id,
    errorFallback: '反馈队列读取失败',
    deps: [feedbackStatusFilter],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<ListResult<Feedback>>(
          feedbackEndpoint,
          { page, page_size: pageSize, ...(feedbackStatusFilter ? { status: feedbackStatusFilter } : {}) },
          signal,
        ),
      [feedbackStatusFilter],
    ),
  });

  const faultList = useMobileListPagination<Fault>({
    enabled: activeTab === 'faults',
    getKey: (item) => item.id,
    errorFallback: '报修队列读取失败',
    deps: [faultStatusFilter],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<ListResult<Fault>>(
          faultsEndpoint,
          { page, page_size: pageSize, ...(faultStatusFilter ? { status: faultStatusFilter } : {}) },
          signal,
        ),
      [faultStatusFilter],
    ),
  });

  const submitReply = async () => {
    if (!replying || saving) return;
    try {
      const values = await replyForm.validateFields();
      setSaving(true);
      await apiPost(`${feedbackEndpoint}/${replying.id}/reply`, {
        action: 'reply',
        reply_content: values.reply_content.trim(),
      });
      message.success('回复已保存');
      setReplying(null);
      triggerMobileBadgesRefresh();
      await feedbackList.refresh();
    } catch (error: unknown) {
      if (!isFormValidationError(error)) message.error(errorText(error, '回复失败'));
    } finally {
      setSaving(false);
    }
  };

  const confirmCloseFeedback = async () => {
    if (!closingFeedback || saving) return;
    setSaving(true);
    try {
      await apiPost(`${feedbackEndpoint}/${closingFeedback.id}/reply`, { action: 'close' });
      message.success('反馈已关闭');
      setClosingFeedback(null);
      triggerMobileBadgesRefresh();
      await feedbackList.refresh();
    } catch (error: unknown) {
      message.error(errorText(error, '关闭失败'));
    } finally {
      setSaving(false);
    }
  };

  const loadAssignees = async (item: Fault) => {
    assigneeController.current?.abort();
    const controller = new AbortController();
    assigneeController.current = controller;
    setAssignees([]);
    setAssigneesError(null);
    setAssigneesLoading(true);
    try {
      const result = await apiGet<{ items: Assignee[] }>(
        `${faultsEndpoint}/${item.id}/assignees`,
        undefined,
        controller.signal,
      );
      if (controller.signal.aborted) return;
      const items = result.items || [];
      setAssignees(items);
      dispatchForm.setFieldsValue({ assigned_to: items.find((c) => c.id === item.assigned_to)?.id });
    } catch (error: unknown) {
      if (isAbortError(error) || controller.signal.aborted) return;
      setAssigneesError(errorText(error, '巡检人员列表读取失败'));
    } finally {
      if (!controller.signal.aborted) setAssigneesLoading(false);
    }
  };

  const openDispatch = (item: Fault) => {
    setAssigning(item);
    dispatchForm.resetFields();
    void loadAssignees(item);
  };

  const submitDispatch = async () => {
    if (!assigning || saving || assigneesLoading || assignees.length === 0) return;
    try {
      const values = await dispatchForm.validateFields();
      setSaving(true);
      await apiPost(`${faultsEndpoint}/${assigning.id}/dispatch`, {
        assigned_to: values.assigned_to,
        note: values.note?.trim() || null,
      });
      message.success('报修已派单');
      assigneeController.current?.abort();
      setAssigning(null);
      triggerMobileBadgesRefresh();
      await faultList.refresh();
    } catch (error: unknown) {
      if (!isFormValidationError(error)) message.error(errorText(error, '派单失败'));
    } finally {
      setSaving(false);
    }
  };

  const submitResolution = async () => {
    if (!resolving || saving) return;
    try {
      const values = await resolveForm.validateFields();
      setSaving(true);
      await apiPost(`${faultsEndpoint}/${resolving.fault.id}/resolve`, {
        status: resolving.status,
        note: values.note?.trim() || null,
      });
      message.success(resolving.status === 'fixed' ? '报修已标记修复' : '报修已关闭');
      setResolving(null);
      triggerMobileBadgesRefresh();
      await faultList.refresh();
    } catch (error: unknown) {
      if (!isFormValidationError(error)) message.error(errorText(error, '处理失败'));
    } finally {
      setSaving(false);
    }
  };

  const openFaultHistory = async (fault: Fault) => {
    historyController.current?.abort();
    const controller = new AbortController();
    historyController.current = controller;
    const current = ++historyGeneration.current;
    setHistoryFault(fault);
    setHistory([]);
    setHistoryError(null);
    setHistoryLoading(true);
    try {
      const result = await apiGet<ListResult<FaultEvent>>(
        `${faultsEndpoint}/${fault.id}/history`,
        { page: 1, page_size: 100 },
        controller.signal,
      );
      if (current !== historyGeneration.current || controller.signal.aborted) return;
      setHistory(Array.isArray(result?.items) ? result.items : []);
    } catch (error: unknown) {
      if (isAbortError(error) || controller.signal.aborted || current !== historyGeneration.current) return;
      setHistoryError(errorText(error, '处理记录读取失败'));
    } finally {
      if (current === historyGeneration.current && !controller.signal.aborted) setHistoryLoading(false);
    }
  };

  if (!canFeedback && !canFaults) {
    return (
      <div className="wh-mob-card">
        <Typography.Text type="secondary">当前账号没有评价或报修的查看权限。</Typography.Text>
      </div>
    );
  }

  const segmentOptions = [
    ...(canFeedback ? [{ label: '评价与投诉', value: 'feedback' }] : []),
    ...(canFaults ? [{ label: '设备报修', value: 'faults' }] : []),
  ];

  return (
    <div>
      {segmentOptions.length > 1 && (
        <div style={{ marginBottom: 10 }}>
          <Segmented
            block
            value={activeTab}
            onChange={(val) => setTab(String(val))}
            options={segmentOptions}
          />
        </div>
      )}

      {activeTab === 'feedback' && (
        <>
          <MobileStickyFilterBar
            showSearch={false}
            pills={[
              { value: '', label: '全部' },
              { value: 'pending', label: '待处理' },
              { value: 'processed', label: '已回复' },
              { value: 'closed', label: '已关闭' },
            ]}
            activePill={feedbackStatusFilter}
            onPillChange={setFeedbackStatusFilter}
          />
          <MobileCardList
            items={feedbackList.items}
            total={feedbackList.total}
            loading={feedbackList.loading}
            loadingMore={feedbackList.loadingMore}
            refreshing={feedbackList.refreshing}
            error={feedbackList.error}
            errorTitle="评价与投诉加载失败"
            emptyText="暂无评价与投诉记录"
            unit="条"
            hasMore={feedbackList.hasMore}
            getKey={(item) => item.id}
            onRefresh={() => void feedbackList.refresh()}
            onLoadMore={() => void feedbackList.loadMore()}
            renderCard={(row) => (
              <MobileCard
                title={`${category[row.category] || row.category}${row.rating ? ` · ${row.rating} 星` : ''}`}
                status={
                  <Tag color={row.status === 'pending' ? 'orange' : row.status === 'processed' ? 'blue' : 'default'}>
                    {feedbackStatus[row.status] || row.status}
                  </Tag>
                }
                fields={[
                  { label: '用户 ID', value: <MobileCopyText text={row.user_id} label="用户 ID" /> },
                  { label: '关联订单', value: <MobileCopyText text={row.order_id} label="订单 ID" /> },
                ]}
                bodyExtra={
                  <div>
                    <div style={{ fontSize: 13, whiteSpace: 'pre-wrap' }}>{row.content || '未填写文字说明'}</div>
                    <PhotoGrid urls={row.images} />
                    {row.reply_content && (
                      <div
                        style={{
                          marginTop: 8,
                          padding: '8px 10px',
                          borderRadius: 8,
                          background: 'var(--admin-surface-subtle)',
                          fontSize: 12,
                        }}
                      >
                        <Typography.Text type="secondary">客服回复：{row.reply_content}</Typography.Text>
                      </div>
                    )}
                  </div>
                }
                footerLeft={formatTime(row.created_at)}
                actions={
                  <>
                    {row.status === 'pending' && (
                      <Button
                        size="small"
                        type="primary"
                        onClick={() => {
                          replyForm.resetFields();
                          setReplying(row);
                        }}
                      >
                        回复
                      </Button>
                    )}
                    {row.status !== 'closed' && (
                      <Button size="small" danger onClick={() => setClosingFeedback(row)}>
                        关闭
                      </Button>
                    )}
                  </>
                }
              />
            )}
          />
        </>
      )}

      {activeTab === 'faults' && (
        <>
          <MobileStickyFilterBar
            showSearch={false}
            pills={[
              { value: '', label: '全部' },
              { value: 'open', label: '待派单' },
              { value: 'dispatched', label: '处理中' },
              { value: 'fixed', label: '已修复' },
              { value: 'closed', label: '已关闭' },
            ]}
            activePill={faultStatusFilter}
            onPillChange={setFaultStatusFilter}
          />
          <MobileCardList
            items={faultList.items}
            total={faultList.total}
            loading={faultList.loading}
            loadingMore={faultList.loadingMore}
            refreshing={faultList.refreshing}
            error={faultList.error}
            errorTitle="设备报修加载失败"
            emptyText="暂无设备报修记录"
            unit="条"
            hasMore={faultList.hasMore}
            getKey={(item) => item.id}
            onRefresh={() => void faultList.refresh()}
            onLoadMore={() => void faultList.loadMore()}
            renderCard={(row) => (
              <MobileCard
                title={
                  <MobileCopyText
                    text={row.device_id}
                    label="设备编号"
                  />
                }
                status={
                  <Tag
                    color={
                      row.status === 'open'
                        ? 'orange'
                        : row.status === 'dispatched'
                          ? 'blue'
                          : row.status === 'fixed'
                            ? 'green'
                            : 'default'
                    }
                  >
                    {faultStatus[row.status] || row.status}
                  </Tag>
                }
                fields={[
                  {
                    label: '故障类型 / 端口',
                    value: `${faultType[row.fault_type] || row.fault_type}${row.port_no ? ` · ${row.port_no} 号口` : ''}`,
                  },
                  { label: '指派巡检', value: row.assignee_name || row.assigned_to || '未指派' },
                ]}
                bodyExtra={
                  <div>
                    <div style={{ fontSize: 13, whiteSpace: 'pre-wrap' }}>{row.description || '未填写故障描述'}</div>
                    <PhotoGrid urls={row.images} />
                  </div>
                }
                footerLeft={`${formatTime(row.created_at)} · 用户 ${row.user_id || '巡检/监控'}`}
                actions={
                  <>
                    <Button size="small" onClick={() => void openFaultHistory(row)}>
                      记录
                    </Button>
                    {canDispatch && ['open', 'dispatched'].includes(row.status) && (
                      <Button size="small" type="primary" ghost onClick={() => openDispatch(row)}>
                        {row.assigned_to ? '改派' : '派单'}
                      </Button>
                    )}
                    {row.status === 'dispatched' && row.assigned_to === currentAdminId && (
                      <Button
                        size="small"
                        type="primary"
                        onClick={() => {
                          resolveForm.resetFields();
                          setResolving({ fault: row, status: 'fixed' });
                        }}
                      >
                        标记修复
                      </Button>
                    )}
                    {row.status === 'fixed' && row.assigned_to === currentAdminId && (
                      <Button
                        size="small"
                        danger
                        onClick={() => {
                          resolveForm.resetFields();
                          setResolving({ fault: row, status: 'closed' });
                        }}
                      >
                        关闭
                      </Button>
                    )}
                  </>
                }
              />
            )}
          />
        </>
      )}

      {/* 回复用户反馈 Sheet */}
      <BottomSheet
        open={Boolean(replying)}
        onClose={() => setReplying(null)}
        title="回复用户反馈"
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setReplying(null)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void submitReply()}>
              发送回复
            </Button>
          </>
        }
      >
        {replying && (
          <>
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              用户 {replying.user_id} · {category[replying.category] || replying.category}
            </Typography.Text>
            <p style={{ whiteSpace: 'pre-wrap', margin: '8px 0 12px' }}>{replying.content || '未填写文字'}</p>
            <Form form={replyForm} layout="vertical" disabled={saving}>
              <Form.Item
                name="reply_content"
                label="回复内容"
                rules={[{ required: true, whitespace: true, max: 2000 }]}
              >
                <Input.TextArea rows={4} maxLength={2000} showCount />
              </Form.Item>
            </Form>
          </>
        )}
      </BottomSheet>

      {/* 关闭反馈确认 Sheet */}
      <MobileConfirmSheet
        open={Boolean(closingFeedback)}
        onClose={() => setClosingFeedback(null)}
        onConfirm={() => void confirmCloseFeedback()}
        title="关闭反馈确认"
        danger
        loading={saving}
        confirmText="确认关闭"
        summary={closingFeedback ? `关闭用户 ${closingFeedback.user_id} 的反馈记录` : undefined}
      />

      {/* 派单 / 改派 Sheet */}
      <BottomSheet
        open={Boolean(assigning)}
        onClose={() => {
          assigneeController.current?.abort();
          setAssigning(null);
        }}
        title="指派巡检人员"
        saving={saving}
        footer={
          <>
            <Button
              disabled={saving}
              onClick={() => {
                assigneeController.current?.abort();
                setAssigning(null);
              }}
            >
              取消
            </Button>
            <Button
              type="primary"
              loading={saving}
              disabled={assigneesLoading || assignees.length === 0}
              onClick={() => void submitDispatch()}
            >
              确认派单
            </Button>
          </>
        }
      >
        {assigning && (
          <>
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              设备 {assigning.device_id} · {faultType[assigning.fault_type] || assigning.fault_type}
            </Typography.Text>
            <Form form={dispatchForm} layout="vertical" style={{ marginTop: 12 }} disabled={saving}>
              {assigneesError && (
                <LoadError
                  title="巡检人员列表加载失败"
                  detail={assigneesError}
                  onRetry={() => void loadAssignees(assigning)}
                />
              )}
              <Form.Item name="assigned_to" label="指派账号" rules={[{ required: true }]}>
                <Select
                  showSearch
                  optionFilterProp="label"
                  loading={assigneesLoading}
                  options={assignees.map(({ id, name }) => ({ value: id, label: name }))}
                />
              </Form.Item>
              <Form.Item name="note" label="处理备注（报修人可见）" rules={[{ max: 2000 }]}>
                <Input.TextArea rows={3} maxLength={2000} showCount />
              </Form.Item>
            </Form>
          </>
        )}
      </BottomSheet>

      {/* 标记修复 / 关闭报修 Sheet */}
      <BottomSheet
        open={Boolean(resolving)}
        onClose={() => setResolving(null)}
        title={resolving?.status === 'fixed' ? '记录现场修复' : '关闭报修'}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setResolving(null)}>
              取消
            </Button>
            <Button
              type="primary"
              danger={resolving?.status === 'closed'}
              loading={saving}
              onClick={() => void submitResolution()}
            >
              {resolving?.status === 'fixed' ? '确认修复' : '确认关闭'}
            </Button>
          </>
        }
      >
        {resolving && (
          <>
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              设备 {resolving.fault.device_id} · 处理备注会显示给报修人
            </Typography.Text>
            <Form form={resolveForm} layout="vertical" style={{ marginTop: 12 }} disabled={saving}>
              <Form.Item
                name="note"
                label={resolving.status === 'fixed' ? '修复说明' : '关闭说明'}
                rules={[{ required: resolving.status === 'fixed', whitespace: true, max: 2000 }]}
              >
                <Input.TextArea rows={4} maxLength={2000} showCount />
              </Form.Item>
            </Form>
          </>
        )}
      </BottomSheet>

      {/* 报修处理竖向时间轴 Sheet */}
      <BottomSheet
        open={Boolean(historyFault)}
        onClose={() => {
          historyGeneration.current += 1;
          setHistoryFault(null);
        }}
        title={`报修处理记录 · ${historyFault?.device_id || ''}`}
      >
        {historyError ? (
          <LoadError
            title="处理记录加载失败"
            detail={historyError}
            onRetry={() => {
              if (historyFault) void openFaultHistory(historyFault);
            }}
          />
        ) : historyLoading ? (
          <Typography.Text type="secondary">正在读取处理记录…</Typography.Text>
        ) : history.length ? (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            {history.map((event) => (
              <div
                key={event.event_id}
                style={{
                  borderLeft: '2px solid var(--admin-primary)',
                  paddingLeft: 12,
                  paddingBottom: 8,
                }}
              >
                <Typography.Text strong>
                  {faultEventLabel[event.event_type] || event.event_type}
                </Typography.Text>
                <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)' }} className="wh-mob-tabular">
                  {new Date(event.created_at).toLocaleString()} · {faultStatus[event.from_status || ''] || event.from_status || '—'} → {faultStatus[event.to_status || ''] || event.to_status || '—'}
                </div>
                <div style={{ fontSize: 12, color: 'var(--admin-text-tertiary)' }}>
                  操作人 {event.actor_id || '—'} · 指派 {event.assigned_to || '—'}
                </div>
                {event.note && <div style={{ marginTop: 4, whiteSpace: 'pre-wrap', fontSize: 13 }}>{event.note}</div>}
              </div>
            ))}
          </div>
        ) : (
          <Typography.Text type="secondary">暂无处理记录</Typography.Text>
        )}
      </BottomSheet>
    </div>
  );
}
