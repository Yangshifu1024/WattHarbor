import { BarChartOutlined, EditOutlined, GiftOutlined, PlusOutlined } from '@ant-design/icons';
import { App, Button, Form, Input, InputNumber, Segmented, Select, Space, Tag, Typography } from 'antd';
import dayjs, { type Dayjs } from 'dayjs';
import { useCallback, useEffect, useRef, useState } from 'react';
import { errorText, isAbortError, isClientError, isFormValidationError } from '../../api/errorMessage';
import {
  createCoupon,
  createCouponActivity,
  getCouponStats,
  grantCoupon as grantCouponApi,
  listCouponActivities,
  listCoupons,
  updateCoupon,
  updateCouponActivity,
  type CouponItem as Coupon,
  type CouponStatsReply,
} from '../../api/marketing';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { isChargeUserID } from '../../utils/chargeUserID';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

function formatCouponBenefit(row: Coupon): string {
  if (row.discount_type === 'time_free') return row.free_minutes != null ? `免 ${row.free_minutes} 分钟` : '—';
  if (row.discount_value_cents != null) return `减 ¥${(row.discount_value_cents / 100).toFixed(2)}`;
  if (row.discount_percent != null) return `${row.discount_percent}% 折扣`;
  return '—';
}

const discountTypeLabel: Record<string, string> = {
  amount: '满减',
  percentage: '百分比折扣',
  time_free: '免费时长',
};

const triggerLabel: Record<string, string> = {
  first_recharge: '首充优惠',
  invite_reward: '邀请有奖（暂不可用）',
  threshold_redeem: '满减满返',
  holiday: '节日活动',
};

interface ActivityRule {
  id: number;
  name: string;
  trigger_type: string;
  coupon_id: number;
  coupon_name: string;
  inviter_coupon_id?: number | null;
  threshold_cents: number;
  max_grants: number;
  per_user_limit: number;
  status: string;
  start_at: string;
  end_at?: string | null;
  granted_count: number;
}

const YEAR_MS = 365 * 24 * 60 * 60 * 1000;

function couponChoices(coupons: Coupon[], extraIds: Array<number | null | undefined>) {
  const options = coupons
    .filter((coupon) => coupon.status === 'active')
    .map((coupon) => ({ value: coupon.id, label: coupon.name, disabled: false }));
  const seen = new Set(options.map((option) => option.value));
  for (const id of extraIds) {
    if (id == null || seen.has(id)) continue;
    const found = coupons.find((coupon) => coupon.id === id);
    options.push({ value: id, label: found ? `${found.name}（未启用）` : `券 ${id}（未启用）`, disabled: true });
    seen.add(id);
  }
  return options;
}

function MobileActivityRules({ coupons, reloadCoupons }: { coupons: Coupon[]; reloadCoupons: () => void }) {
  const { message } = App.useApp();
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<ActivityRule | null>(null);
  const [saving, setSaving] = useState(false);
  const submitting = useRef(false);
  const [form] = Form.useForm();
  const trigger = Form.useWatch('trigger_type', form);

  const list = useMobileListPagination<ActivityRule>({
    getKey: (item) => item.id,
    errorFallback: '活动规则读取失败',
    deps: [],
    fetchPage: useCallback(
      (page, pageSize, signal) => listCouponActivities<ActivityRule>({ page, page_size: pageSize }, signal),
      [],
    ),
  });

  const openActivity = (rule?: ActivityRule) => {
    if (submitting.current) return;
    form.resetFields();
    if (rule) {
      form.setFieldsValue({
        name: rule.name,
        trigger_type: rule.trigger_type,
        coupon_id: rule.coupon_id,
        inviter_coupon_id: rule.inviter_coupon_id ?? undefined,
        threshold_cents: rule.threshold_cents,
        max_grants: rule.max_grants,
        per_user_limit: rule.per_user_limit,
        start_at_str: dayjs(rule.start_at).format('YYYY-MM-DDTHH:mm'),
        end_at_str: rule.end_at ? dayjs(rule.end_at).format('YYYY-MM-DDTHH:mm') : '',
      });
    } else {
      form.setFieldsValue({ trigger_type: 'first_recharge', per_user_limit: 1, max_grants: 0, threshold_cents: 0 });
    }
    setEditing(rule ?? null);
    setOpen(true);
    reloadCoupons();
  };

  const saveActivity = async () => {
    if (submitting.current) return;
    submitting.current = true;
    try {
      const values = await form.validateFields();
      const start: Dayjs = dayjs(values.start_at_str);
      const end: Dayjs = dayjs(values.end_at_str);
      if (!start.isValid() || !end.isValid()) {
        message.error('请选择有效的活动起止时间');
        return;
      }
      if (!end.isAfter(start)) {
        message.error('结束时间须晚于开始时间');
        return;
      }
      if (end.valueOf() > Date.now() + YEAR_MS) {
        message.error('结束时间不能晚于当前时间 365 天');
        return;
      }
      setSaving(true);
      const triggerType = editing ? editing.trigger_type : values.trigger_type;
      const body: Record<string, unknown> = {
        name: values.name.trim(),
        trigger_type: triggerType,
        coupon_id: values.coupon_id,
        threshold_cents:
          triggerType === 'threshold_redeem'
            ? values.threshold_cents ?? 0
            : triggerType === 'invite_reward' && editing
              ? editing.threshold_cents
              : 0,
        max_grants: values.max_grants ?? 0,
        per_user_limit: values.per_user_limit,
        start_at: start.toISOString(),
        end_at: end.toISOString(),
      };
      if (editing) {
        body.status = editing.status;
        await updateCouponActivity(editing.id, body);
        message.success('活动规则已更新');
      } else {
        await createCouponActivity(body);
        message.success('已创建活动规则');
      }
      setOpen(false);
      setEditing(null);
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, editing ? '更新失败' : '创建失败'));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  const toggleStatus = async (row: ActivityRule, nextStatus: string) => {
    if (row.trigger_type !== 'invite_reward' && !row.end_at) {
      message.error('该活动缺少结束时间，请先编辑补全后再切换状态');
      return;
    }
    try {
      await updateCouponActivity(
        row.id,
        row.trigger_type === 'invite_reward'
          ? { trigger_type: row.trigger_type, status: nextStatus }
          : {
              name: row.name,
              trigger_type: row.trigger_type,
              coupon_id: row.coupon_id,
              inviter_coupon_id: row.inviter_coupon_id ?? undefined,
              threshold_cents: row.threshold_cents,
              max_grants: row.max_grants,
              per_user_limit: row.per_user_limit,
              status: nextStatus,
              start_at: new Date(row.start_at).toISOString(),
              end_at: row.end_at ? new Date(row.end_at).toISOString() : undefined,
            },
      );
      message.success(nextStatus === 'active' ? '已启用' : '已停用');
      await list.refresh();
    } catch (e: unknown) {
      message.error(errorText(e, '操作失败'));
    }
  };

  const couponOptions = couponChoices(coupons, editing ? [editing.coupon_id, editing.inviter_coupon_id] : []);

  return (
    <div>
      <div style={{ display: 'flex', justifyContent: 'flex-end', marginBottom: 8 }}>
        <Button type="primary" icon={<PlusOutlined />} style={{ minHeight: 44 }} onClick={() => openActivity()}>
          新建活动
        </Button>
      </div>
      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="活动规则加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(r) => (
          <MobileCard
            title={r.name}
            status={<Tag color={r.status === 'active' ? 'green' : 'default'}>{r.status === 'active' ? '启用' : '停用'}</Tag>}
            fields={[
              { label: '触发类型', value: triggerLabel[r.trigger_type] || r.trigger_type },
              { label: '奖品券', value: r.coupon_name || `券 #${r.coupon_id}` },
              {
                label: '门槛',
                value: r.trigger_type === 'threshold_redeem' ? `${r.threshold_cents / 100} 元` : '—',
                tabular: true,
              },
              {
                label: '已发 / 上限',
                value: `${r.granted_count} / ${r.max_grants || '不限'}（每人${r.per_user_limit}）`,
                tabular: true,
              },
            ]}
            footerLeft={`${new Date(r.start_at).toLocaleDateString()} → ${r.end_at ? new Date(r.end_at).toLocaleDateString() : '—'}`}
            actions={
              <>
                {r.trigger_type !== 'invite_reward' && (
                  <Button size="small" onClick={() => openActivity(r)}>
                    编辑
                  </Button>
                )}
                {r.status === 'active' ? (
                  <Button size="small" onClick={() => void toggleStatus(r, 'disabled')}>
                    停用
                  </Button>
                ) : (
                  r.trigger_type !== 'invite_reward' && (
                    <Button size="small" type="primary" ghost onClick={() => void toggleStatus(r, 'active')}>
                      启用
                    </Button>
                  )
                )}
              </>
            }
          />
        )}
      />

      <BottomSheet
        open={open}
        onClose={() => !submitting.current && (setOpen(false), setEditing(null))}
        title={editing ? '编辑活动规则' : '新建活动规则'}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => !submitting.current && (setOpen(false), setEditing(null))}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void saveActivity()}>
              {editing ? '保存' : '创建'}
            </Button>
          </>
        }
      >
        <Form form={form} layout="vertical" disabled={saving}>
          <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, max: 128 }]}>
            <Input maxLength={128} />
          </Form.Item>
          <Form.Item name="trigger_type" label="触发方式" rules={[{ required: true }]}>
            <Select
              disabled={editing !== null}
              options={Object.entries(triggerLabel)
                .filter(([val]) => val !== 'invite_reward')
                .map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
          <Form.Item name="coupon_id" label="活动奖品券" rules={[{ required: true, message: '请选择活动券' }]}>
            <Select options={couponOptions} placeholder="选择已启用的券" />
          </Form.Item>
          {trigger === 'threshold_redeem' && (
            <Form.Item
              name="threshold_cents"
              label="订单门槛（分）"
              rules={[{ required: true, type: 'number', min: 1 }]}
            >
              <InputNumber min={1} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          )}
          <Form.Item name="max_grants" label="活动总发放上限（0 表示不限）">
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="per_user_limit" label="每人上限" rules={[{ required: true, type: 'number', min: 1 }]}>
            <InputNumber min={1} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="start_at_str" label="开始时间" rules={[{ required: true, message: '请选择开始时间' }]}>
            <input type="datetime-local" aria-label="活动开始时间" className="wh-mob-native-date" />
          </Form.Item>
          <Form.Item name="end_at_str" label="结束时间" rules={[{ required: true, message: '请选择结束时间' }]}>
            <input type="datetime-local" aria-label="活动结束时间" className="wh-mob-native-date" />
          </Form.Item>
        </Form>
      </BottomSheet>
    </div>
  );
}

/**
 * 移动端优惠券与活动管理：
 * 严格按 coupon.read / coupon.activity.read 权限分段延迟加载，未激活段绝不请求；
 * 提供面额卡片、发券幂等防连点 BottomSheet 及统计抽屉。
 */
export default function MobileCoupons() {
  const { message } = App.useApp();
  const { hasPermission } = useAdminSession();
  const canReadCoupons = hasPermission('coupon.read');
  const canReadActivities = hasPermission('coupon.activity.read');

  const [tab, setTab] = useState('');
  const activeTab =
    (tab === 'coupons' && canReadCoupons) || (tab === 'activities' && canReadActivities)
      ? tab
      : canReadCoupons
        ? 'coupons'
        : canReadActivities
          ? 'activities'
          : '';

  const [couponStatus, setCouponStatus] = useState('');
  const [couponKeywordInput, setCouponKeywordInput] = useState('');
  const [couponKeyword, setCouponKeyword] = useState('');
  const [activeCoupons, setActiveCoupons] = useState<Coupon[]>([]);
  const [createOpen, setCreateOpen] = useState(false);
  const [grantCoupon, setGrantCoupon] = useState<Coupon | null>(null);
  const [editCoupon, setEditCoupon] = useState<Coupon | null>(null);
  const [couponStats, setCouponStats] = useState<CouponStatsReply | null>(null);
  const [statsError, setStatsError] = useState<string | null>(null);
  const [statsTarget, setStatsTarget] = useState<Coupon | null>(null);
  const [granting, setGranting] = useState(false);

  const [form] = Form.useForm();
  const [grantForm] = Form.useForm<{ user_id: string }>();
  const [editForm] = Form.useForm();
  const discountType = Form.useWatch('discount_type', form);
  const grantLock = useRef(false);
  const statsGeneration = useRef(0);
  const activeCouponsController = useRef<AbortController | null>(null);

  const list = useMobileListPagination<Coupon>({
    enabled: activeTab === 'coupons' && canReadCoupons,
    getKey: (item) => item.id,
    errorFallback: '优惠券读取失败',
    deps: [couponStatus, couponKeyword],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        listCoupons(
          {
            page,
            page_size: pageSize,
            ...(couponStatus ? { status: couponStatus } : {}),
            ...(couponKeyword ? { keyword: couponKeyword } : {}),
          },
          signal,
        ),
      [couponStatus, couponKeyword],
    ),
  });

  const loadActiveCoupons = useCallback(async () => {
    if (!canReadCoupons) return;
    activeCouponsController.current?.abort();
    const controller = new AbortController();
    activeCouponsController.current = controller;
    try {
      const res = await listCoupons({ status: 'active', page: 1, page_size: 100 }, controller.signal);
      if (!controller.signal.aborted) setActiveCoupons(res?.items || []);
    } catch (e: unknown) {
      if (!isAbortError(e)) {
        // 静默忽略奖品券补充拉取异常
      }
    }
  }, [canReadCoupons]);

  useEffect(() => () => activeCouponsController.current?.abort(), []);
  useEffect(() => {
    if (activeTab !== 'activities' || !canReadCoupons) return;
    const controller = new AbortController();
    activeCouponsController.current = controller;
    void listCoupons({ status: 'active', page: 1, page_size: 100 }, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) setActiveCoupons(res?.items || []);
      })
      .catch(() => undefined);
    return () => controller.abort();
  }, [activeTab, canReadCoupons]);

  const onCreate = async () => {
    try {
      const v = await form.validateFields();
      if (v.discount_type === 'amount') {
        v.discount_percent = undefined;
        v.free_minutes = undefined;
      } else if (v.discount_type === 'percentage') {
        v.discount_value_cents = undefined;
        v.free_minutes = undefined;
      } else {
        v.discount_percent = undefined;
        v.discount_value_cents = undefined;
      }
      if (!v.start_at) delete v.start_at;
      if (!v.end_at) delete v.end_at;
      await createCoupon(v);
      message.success('已创建');
      setCreateOpen(false);
      form.resetFields();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '创建失败'));
    }
  };

  const onGrant = async () => {
    if (grantLock.current || !grantCoupon) return;
    const targetCoupon = grantCoupon;
    grantLock.current = true;
    let storageKey = '';
    try {
      const values = await grantForm.validateFields();
      setGranting(true);
      storageKey = `cp_coupon_grant:${targetCoupon.id}:${values.user_id}`;
      const requestId = localStorage.getItem(storageKey) || crypto.randomUUID();
      localStorage.setItem(storageKey, requestId);
      await grantCouponApi(targetCoupon.id, { request_id: requestId, user_id: values.user_id });
      localStorage.removeItem(storageKey);
      message.success('优惠券已发放');
      setGrantCoupon(null);
      grantForm.resetFields();
      await list.refresh();
    } catch (error: unknown) {
      if (!isFormValidationError(error)) {
        const rejected = isClientError(error);
        if (storageKey && rejected) localStorage.removeItem(storageKey);
        message.error(errorText(error, rejected ? '发券失败' : '发券失败；请保持窗口用相同请求重试'));
      }
    } finally {
      grantLock.current = false;
      setGranting(false);
    }
  };

  const onUpdate = async () => {
    if (!editCoupon) return;
    try {
      const v = await editForm.validateFields();
      await updateCoupon(editCoupon.id, v);
      message.success('优惠券已更新');
      setEditCoupon(null);
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '更新失败'));
    }
  };

  const showStats = async (coupon: Coupon) => {
    const current = ++statsGeneration.current;
    setStatsTarget(coupon);
    setCouponStats(null);
    setStatsError(null);
    try {
      const stats = await getCouponStats(coupon.id);
      if (current !== statsGeneration.current) return;
      setCouponStats(stats);
    } catch (error: unknown) {
      if (current !== statsGeneration.current) return;
      setStatsError(errorText(error, '统计读取失败'));
    }
  };

  if (!canReadCoupons && !canReadActivities) {
    return (
      <div className="wh-mob-card">
        <Typography.Text type="secondary">当前账号没有优惠券或活动规则的查看权限。</Typography.Text>
      </div>
    );
  }

  const segmentOptions = [
    ...(canReadCoupons ? [{ label: '优惠券模板', value: 'coupons' }] : []),
    ...(canReadActivities ? [{ label: '活动规则', value: 'activities' }] : []),
  ];

  return (
    <div>
      {segmentOptions.length > 1 && (
        <div style={{ marginBottom: 10 }}>
          <Segmented block value={activeTab} onChange={(v) => setTab(String(v))} options={segmentOptions} />
        </div>
      )}

      {activeTab === 'coupons' && canReadCoupons && (
        <>
          <MobileStickyFilterBar
            searchValue={couponKeywordInput}
            searchPlaceholder="搜索优惠券名称"
            searchAriaLabel="按券名称搜索"
            onSearchChange={setCouponKeywordInput}
            onSearchSubmit={(val) => setCouponKeyword(val.trim())}
            pills={[
              { value: '', label: '全部' },
              { value: 'active', label: '启用' },
              { value: 'disabled', label: '停用' },
            ]}
            activePill={couponStatus}
            onPillChange={setCouponStatus}
            extraRight={
              <Button type="primary" icon={<PlusOutlined />} style={{ minHeight: 44 }} onClick={() => setCreateOpen(true)}>
                新建
              </Button>
            }
          />
          <MobileCardList
            items={list.items}
            total={list.total}
            loading={list.loading}
            loadingMore={list.loadingMore}
            refreshing={list.refreshing}
            error={list.error}
            errorTitle="优惠券列表加载失败"
            unit="张"
            hasMore={list.hasMore}
            getKey={(item) => item.id}
            onRefresh={() => void list.refresh()}
            onLoadMore={() => void list.loadMore()}
            renderCard={(row) => (
              <MobileCard
                title={row.name}
                status={<Tag color={row.status === 'active' ? 'green' : 'default'}>{row.status === 'active' ? '启用' : '停用'}</Tag>}
                fields={[
                  {
                    label: '优惠面额 / 类型',
                    value: (
                      <Typography.Text strong style={{ color: 'var(--admin-primary)' }}>
                        {formatCouponBenefit(row)}（{discountTypeLabel[row.discount_type] || row.discount_type}）
                      </Typography.Text>
                    ),
                  },
                  { label: '使用门槛', value: `满 ${row.min_charge_cents / 100} 元`, tabular: true },
                  {
                    label: '发放额度',
                    value: `${row.total_quota || '不限'} / 每人 ${row.per_user_quota}`,
                    tabular: true,
                    fullWidth: true,
                  },
                ]}
                actions={
                  <>
                    <Button
                      size="small"
                      icon={<EditOutlined />}
                      onClick={() => {
                        setEditCoupon(row);
                        editForm.setFieldsValue({ name: row.name, status: row.status });
                      }}
                    >
                      编辑
                    </Button>
                    <Button size="small" icon={<BarChartOutlined />} onClick={() => void showStats(row)}>
                      统计
                    </Button>
                    <Button
                      size="small"
                      type="primary"
                      ghost
                      icon={<GiftOutlined />}
                      disabled={row.status !== 'active'}
                      onClick={() => setGrantCoupon(row)}
                    >
                      发券
                    </Button>
                  </>
                }
              />
            )}
          />
        </>
      )}

      {activeTab === 'activities' && canReadActivities && (
        <MobileActivityRules
          coupons={activeCoupons.length > 0 ? activeCoupons : list.items}
          reloadCoupons={() => void loadActiveCoupons()}
        />
      )}

      <BottomSheet
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        title="新建优惠券"
        footer={
          <>
            <Button onClick={() => setCreateOpen(false)}>取消</Button>
            <Button type="primary" onClick={() => void onCreate()}>
              创建
            </Button>
          </>
        }
      >
        <Form name="mobile_coupon_create" form={form} layout="vertical">
          <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, max: 128 }]}>
            <Input maxLength={128} />
          </Form.Item>
          <Form.Item name="discount_type" label="优惠类型" rules={[{ required: true }]}>
            <Select
              options={[
                { value: 'amount', label: '满减' },
                { value: 'percentage', label: '百分比折扣' },
                { value: 'time_free', label: '免费时长' },
              ]}
            />
          </Form.Item>
          {discountType === 'amount' && (
            <Form.Item name="discount_value_cents" label="满减值（分）" rules={[{ required: true, type: 'number', min: 1 }]}>
              <InputNumber min={1} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          )}
          {discountType === 'percentage' && (
            <Form.Item name="discount_percent" label="折扣百分比" rules={[{ required: true, type: 'number', min: 0.01, max: 99.99 }]}>
              <InputNumber min={0.01} max={99.99} precision={2} step={0.1} style={{ width: '100%' }} />
            </Form.Item>
          )}
          {discountType === 'time_free' && (
            <Form.Item name="free_minutes" label="免费时长（分钟）" rules={[{ required: true, type: 'number', min: 1, max: 1440 }]}>
              <InputNumber min={1} max={1440} precision={0} style={{ width: '100%' }} />
            </Form.Item>
          )}
          <Form.Item name="min_charge_cents" label="最低消费（分）" initialValue={0} rules={[{ required: true, type: 'number', min: 0 }]}>
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="valid_hours" label="有效小时" initialValue={24} rules={[{ required: true, type: 'number', min: 1, max: 87600 }]}>
            <InputNumber min={1} max={87600} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="total_quota" label="总发放量（0 表示不限）" initialValue={0} rules={[{ required: true, type: 'number', min: 0 }]}>
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="per_user_quota" label="每位用户最多领取" initialValue={1} rules={[{ required: true, type: 'number', min: 1 }]}>
            <InputNumber min={1} precision={0} style={{ width: '100%' }} />
          </Form.Item>
        </Form>
      </BottomSheet>

      <BottomSheet
        open={Boolean(grantCoupon)}
        onClose={() => !grantLock.current && (setGrantCoupon(null), grantForm.resetFields())}
        title={`向用户发放：${grantCoupon?.name || ''}`}
        saving={granting}
        footer={
          <>
            <Button disabled={granting} onClick={() => !grantLock.current && (setGrantCoupon(null), grantForm.resetFields())}>
              取消
            </Button>
            <Button type="primary" loading={granting} onClick={() => void onGrant()}>
              确认发券
            </Button>
          </>
        }
      >
        <Form name="mobile_coupon_grant" form={grantForm} layout="vertical" disabled={granting}>
          <Form.Item
            name="user_id"
            label="用户编号"
            normalize={(value: string) => value.trim()}
            rules={[
              { required: true, message: '请输入用户编号' },
              {
                validator: (_: unknown, value?: string) =>
                  !value || isChargeUserID(value) ? Promise.resolve() : Promise.reject(new Error('请输入有效的纯数字用户编号')),
              },
            ]}
          >
            <Input inputMode="numeric" placeholder="完整用户编号" />
          </Form.Item>
          <Typography.Text type="secondary" style={{ fontSize: 12 }}>
            服务端会校验用户状态、模板有效期、总发放量和每人额度。网络异常时保持当前面板重试可自动复用幂等请求。
          </Typography.Text>
        </Form>
      </BottomSheet>

      <BottomSheet
        open={Boolean(editCoupon)}
        onClose={() => setEditCoupon(null)}
        title={`编辑优惠券：${editCoupon?.name || ''}`}
        footer={
          <>
            <Button onClick={() => setEditCoupon(null)}>取消</Button>
            <Button type="primary" onClick={() => void onUpdate()}>
              保存
            </Button>
          </>
        }
      >
        <Form name="mobile_coupon_edit" form={editForm} layout="vertical">
          <Form.Item name="name" label="名称" rules={[{ required: true }]}>
            <Input />
          </Form.Item>
          <Form.Item name="status" label="状态" rules={[{ required: true }]}>
            <Select options={[{ value: 'active', label: '启用' }, { value: 'disabled', label: '停用' }]} />
          </Form.Item>
        </Form>
      </BottomSheet>

      <BottomSheet
        open={statsTarget !== null}
        onClose={() => {
          statsGeneration.current += 1;
          setCouponStats(null);
          setStatsError(null);
          setStatsTarget(null);
        }}
        title={`发放统计 · ${statsTarget?.name || ''}`}
      >
        {statsError && (
          <LoadError title="发放统计加载失败" detail={statsError} onRetry={() => statsTarget && void showStats(statsTarget)} />
        )}
        {!statsError && !couponStats && statsTarget && <Typography.Text>正在读取…</Typography.Text>}
        {couponStats && (
          <Space direction="vertical" style={{ width: '100%' }}>
            <Typography.Text>总额度：{couponStats.total_quota || '不限'}</Typography.Text>
            <Typography.Text>已发放：{couponStats.granted_count}</Typography.Text>
            <Typography.Text>可用：{couponStats.unused_count}</Typography.Text>
            <Typography.Text>已使用：{couponStats.used_count}</Typography.Text>
            <Typography.Text>已过期：{couponStats.expired_count}</Typography.Text>
            <Typography.Text>使用率：{(Number(couponStats.usage_rate || 0) * 100).toFixed(1)}%</Typography.Text>
          </Space>
        )}
      </BottomSheet>
    </div>
  );
}
