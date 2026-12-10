import { useCallback, useEffect, useRef, useState } from 'react';
import { App, Tabs, Table, Typography, Tag, Space, Button, Modal, Form, Input, InputNumber, Select, DatePicker } from 'antd';
import { PlusOutlined, ReloadOutlined } from '@ant-design/icons';
import dayjs, { type Dayjs } from 'dayjs';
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
} from '../api/marketing';
import { errorText, isAbortError, isClientError, isFormValidationError } from '../api/errorMessage';
import { useAdminSession } from '../context/AdminSessionContext';
import { LoadError } from '../components/LoadError';
import { useTablePagination } from '../utils/tablePagination';
import { isChargeUserID } from '../utils/chargeUserID';

const { Title } = Typography;

/** formatCouponBenefit 把券模板的优惠参数显示成可读文本。
 * 入参 row 为列表行。time_free 使用 free_minutes，单位为分钟；满减使用分；百分比使用百分数。
 * 当前券型对应字段缺失时返回破折号，不用另一种券型的数值冒充。
 */
function formatCouponBenefit(row: Coupon): string {
  if (row.discount_type === 'time_free') return row.free_minutes != null ? `${row.free_minutes} 分钟` : '—';
  if (row.discount_value_cents != null) return `${row.discount_value_cents} 分`;
  if (row.discount_percent != null) return `${row.discount_percent}%`;
  return '—';
}

export default function CouponsPage() {
  const { message } = App.useApp();
  const [data, setData] = useState<Coupon[]>([]);
  const [couponTotal, setCouponTotal] = useState(0);
  const { pagination: couponPagination, tablePagination: couponTablePagination, setPagination: setCouponPagination } = useTablePagination();
  const [couponStatus, setCouponStatus] = useState('');
  const [couponKeywordInput, setCouponKeywordInput] = useState('');
  const [couponKeyword, setCouponKeyword] = useState('');
  const [couponReload, setCouponReload] = useState(0);
  const [activeCoupons, setActiveCoupons] = useState<Coupon[]>([]);
  const [loading, setLoading] = useState(false);
  const [open, setOpen] = useState(false);
  const [grantCoupon, setGrantCoupon] = useState<Coupon | null>(null);
  const [editCoupon, setEditCoupon] = useState<Coupon | null>(null);
  const [couponStats, setCouponStats] = useState<CouponStatsReply | null>(null);
  const [statsError, setStatsError] = useState<string | null>(null);
  // 记住正在看哪张券的统计，否则失败后没有可重试的目标。
  const [statsTarget, setStatsTarget] = useState<Coupon | null>(null);
  const [form] = Form.useForm();
  const [grantForm] = Form.useForm<{ user_id: string }>();
  const [loadError, setLoadError] = useState<string | null>(null);
  const [editForm] = Form.useForm();
  const { hasPermission } = useAdminSession();
  const canReadCoupons = hasPermission('coupon.read');
  const canReadActivities = hasPermission('coupon.activity.read');
  const [tab, setTab] = useState('');
  const activeTab = (tab === 'coupons' && canReadCoupons) || (tab === 'activities' && canReadActivities)
    ? tab
    : canReadCoupons ? 'coupons' : canReadActivities ? 'activities' : '';
  const discountType = Form.useWatch('discount_type', form);
  const grantLock = useRef(false);
  const grantCouponRef = useRef<Coupon | null>(null);
  const [granting, setGranting] = useState(false);
  const statsGeneration = useRef(0);
  const activeCouponsController = useRef<AbortController | null>(null);
  grantCouponRef.current = grantCoupon;

  const load = useCallback(async (signal?: AbortSignal) => {
    if (!canReadCoupons) return;
    setLoading(true);
    setLoadError(null);
    try {
      const result = await listCoupons(
        {
          page: couponPagination.page,
          page_size: couponPagination.page_size,
          ...(couponStatus ? { status: couponStatus } : {}),
          ...(couponKeyword ? { keyword: couponKeyword } : {}),
        },
        signal,
      );
      if (signal?.aborted) return;
      setData(result?.items || []);
      setCouponTotal(result?.total || 0);
    } catch (error: unknown) {
      if (isAbortError(error) || signal?.aborted) return;
      setLoadError(errorText(error, '优惠券读取失败'));
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [canReadCoupons, couponPagination, couponStatus, couponKeyword]);

  const loadActiveCoupons = useCallback(async () => {
    if (!canReadCoupons) return;
    activeCouponsController.current?.abort();
    const controller = new AbortController();
    activeCouponsController.current = controller;
    try {
      const collected: Coupon[] = [];
      let page = 1;
      for (; page <= 20; page++) {
        const res = await listCoupons(
          { status: 'active', page, page_size: 100 },
          controller.signal,
        );
        if (controller.signal.aborted) return;
        const batch = res?.items || [];
        collected.push(...batch);
        if (collected.length >= (res?.total || 0) || batch.length < 100) break;
      }
      if (!controller.signal.aborted) setActiveCoupons(collected);
    } catch (error: unknown) {
      if (!isAbortError(error)) {
        // 奖品券选项单独拉取失败时不阻塞当前活动规则列表渲染。
      }
    }
  }, [canReadCoupons]);

  useEffect(() => () => activeCouponsController.current?.abort(), []);

  useEffect(() => {
    if (activeTab !== 'coupons') return;
    const controller = new AbortController();
    void load(controller.signal);
    return () => controller.abort();
  }, [activeTab, load, couponReload]);

  useEffect(() => {
    if (activeTab !== 'activities') return;
    void loadActiveCoupons();
  }, [activeTab, loadActiveCoupons]);

  const onCreate = async () => {
    try {
      const v = await form.validateFields();
      if (v.discount_type === 'amount') { v.discount_percent = undefined; v.free_minutes = undefined; }
      else if (v.discount_type === 'percentage') { v.discount_value_cents = undefined; v.free_minutes = undefined; }
      else { v.discount_percent = undefined; v.discount_value_cents = undefined; }
      if (!v.start_at) delete v.start_at; if (!v.end_at) delete v.end_at;
      await createCoupon(v);
      message.success('已创建'); setOpen(false); form.resetFields(); setCouponReload((n) => n + 1);
    } catch (e: unknown) { if (isFormValidationError(e)) return; message.error(errorText(e, '失败')); }
  };

  const onGrant = async () => {
    const coupon = grantCouponRef.current;
    if (grantLock.current || !coupon) return;
    // 锁在第一次 await 之前占用，连点不会各生成一个请求编号。
    grantLock.current = true;
    let storageKey = '';
    try {
      const values = await grantForm.validateFields();
      if (grantCouponRef.current?.id !== coupon.id) return;
      setGranting(true);
      storageKey = `cp_coupon_grant:${coupon.id}:${values.user_id}`;
      const requestId = localStorage.getItem(storageKey) || crypto.randomUUID();
      localStorage.setItem(storageKey, requestId);
      await grantCouponApi(coupon.id, { request_id: requestId, user_id: values.user_id });
      localStorage.removeItem(storageKey);
      message.success('优惠券已发放'); setGrantCoupon(null); grantForm.resetFields(); setCouponReload((n) => n + 1);
    } catch (error: unknown) {
      if (isFormValidationError(error)) return;
      // 4xx 表示服务端已拒绝且发放事务未提交。保留该幂等键只会重复同一次失败。
      const rejected = isClientError(error);
      if (storageKey && rejected) localStorage.removeItem(storageKey);
      message.error(errorText(error, rejected ? '发券失败' : '发券失败；网络结果未确认，请保持此窗口用相同请求重试'));
    } finally {
      grantLock.current = false;
      setGranting(false);
    }
  };

  const onUpdate = async () => {
    try {
      const v = await editForm.validateFields();
      await updateCoupon(editCoupon!.id, v);
      message.success('优惠券已更新'); setEditCoupon(null); setCouponReload((n) => n + 1);
    } catch (error: unknown) { if (isFormValidationError(error)) return; message.error(errorText(error, '更新失败')); }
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

  return (
    <div className="page-container">
      {!canReadCoupons && !canReadActivities
        ? <Typography.Text type="secondary">当前账号没有优惠券或活动规则的查看权限。</Typography.Text>
        : <Tabs activeKey={activeTab} onChange={setTab} destroyOnHidden items={[
        ...(canReadCoupons ? [{ key: 'coupons', label: '优惠券', children: (
      <>
      <Space style={{ marginBottom: 12 }} wrap>
        <Select
          allowClear
          placeholder="全部状态"
          style={{ width: 120 }}
          value={couponStatus || undefined}
          onChange={(v) => { setCouponStatus(v || ''); setCouponPagination((p) => ({ ...p, page: 1 })); }}
          options={[{ value: 'active', label: '启用' }, { value: 'disabled', label: '停用' }]}
        />
        <Input.Search
          allowClear
          placeholder="按券名称搜索"
          style={{ width: 220 }}
          maxLength={128}
          value={couponKeywordInput}
          onChange={(e) => {
            const val = e.target.value;
            setCouponKeywordInput(val);
            if (!val) { setCouponKeyword(''); setCouponPagination((p) => ({ ...p, page: 1 })); }
          }}
          onSearch={(val) => { setCouponKeyword(val.trim()); setCouponPagination((p) => ({ ...p, page: 1 })); }}
        />
        <Button icon={<ReloadOutlined />} onClick={() => setCouponReload((n) => n + 1)} loading={loading}>刷新</Button>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>新建</Button>
      </Space>
      {loadError && <LoadError title="优惠券列表加载失败" detail={loadError} onRetry={() => setCouponReload((n) => n + 1)} />}
      <Table size="middle" rowKey="id" loading={loading} dataSource={data} pagination={{ ...couponTablePagination, total: couponTotal, showTotal: (t) => `共 ${t} 条` }}
        columns={[
          { title: '名称', dataIndex: 'name' },
          { title: '类型', dataIndex: 'discount_type', width: 100 },
          { title: '优惠', key: 'benefit', render: (_: unknown, row: Coupon) => formatCouponBenefit(row) },
          { title: '门槛', dataIndex: 'min_charge_cents', width: 100,
            render: (v: number) => `${v / 100} 元` },
          { title: '额度', key: 'quota', width: 120, render: (_: unknown, r: Coupon) => `${r.total_quota || '不限'} / 每人 ${r.per_user_quota}` },
          { title: '状态', dataIndex: 'status', width: 100,
            render: (s: string) => <Tag color={s === 'active' ? 'green' : 'default'}>{s}</Tag> },
          { title: '操作', key: 'actions', width: 260, render: (_: unknown, row: Coupon) => <Space>
            <Button size="small" onClick={() => { setEditCoupon(row); editForm.setFieldsValue({ name: row.name, status: row.status }); }}>编辑</Button>
            <Button size="small" onClick={() => showStats(row)}>统计</Button>
            <Button size="small" disabled={row.status !== 'active'} onClick={() => setGrantCoupon(row)}>发放</Button>
          </Space> },
        ]}
      />
      <Modal title="新建优惠券" open={open} onCancel={() => setOpen(false)} onOk={onCreate}>
        <Form name="coupon_create" form={form} layout="vertical">
          <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, max: 128, message: '请填写不超过 128 字的名称' }]}><Input maxLength={128} /></Form.Item>
          <Form.Item name="discount_type" label="类型" rules={[{ required: true, message: '请选择优惠类型' }]}>
            <Select options={[
              { value: 'amount', label: '满减' },
              { value: 'percentage', label: '百分比折扣' },
              { value: 'time_free', label: '免费时长' },
            ]} />
          </Form.Item>
          {discountType === 'amount' && <Form.Item name="discount_value_cents" label="满减值（分）" rules={[{ required: true, type: 'number', min: 1, message: '满减分值须为大于 0 的整数分' }]}><InputNumber min={1} precision={0} style={{ width: '100%' }} /></Form.Item>}
          {discountType === 'percentage' && <Form.Item name="discount_percent" label="折扣百分比" rules={[{ required: true, type: 'number', min: 0.01, max: 99.99, message: '折扣须大于 0 且小于 100，最多两位小数' }]}><InputNumber min={0.01} max={99.99} precision={2} step={0.1} style={{ width: '100%' }} /></Form.Item>}
          {discountType === 'time_free' && <Form.Item name="free_minutes" label="免费时长（分钟）" rules={[{ required: true, type: 'number', min: 1, max: 1440, message: '免费时长为 1–1440 的整数分钟' }]}><InputNumber min={1} max={1440} precision={0} style={{ width: '100%' }} /></Form.Item>}
          <Form.Item name="min_charge_cents" label="最低消费（分）" initialValue={0} rules={[{ required: true, type: 'number', min: 0, message: '最低消费须为不小于 0 的整数分' }]}><InputNumber min={0} precision={0} style={{ width: '100%' }} /></Form.Item>
          <Form.Item name="valid_hours" label="有效小时" initialValue={24} rules={[{ required: true, type: 'number', min: 1, max: 87600, message: '有效小时为 1–87600 的整数' }]}><InputNumber min={1} max={87600} precision={0} style={{ width: '100%' }} /></Form.Item>
          <Form.Item name="total_quota" label="总发放量（0 表示不限）" initialValue={0} rules={[{ required: true, type: 'number', min: 0, message: '总发放量须为不小于 0 的整数' }]}><InputNumber min={0} precision={0} style={{ width: '100%' }} /></Form.Item>
          <Form.Item name="per_user_quota" label="每位用户最多领取" initialValue={1} rules={[{ required: true, type: 'number', min: 1, message: '每人额度至少为 1' }]}><InputNumber min={1} precision={0} style={{ width: '100%' }} /></Form.Item>
          <Form.Item name="start_at" label="开始时间（可选，ISO 8601）"><Input placeholder="2026-10-01T00:00:00Z" /></Form.Item>
          <Form.Item name="end_at" label="结束时间（可选，ISO 8601）"><Input placeholder="2026-12-31T23:59:59Z" /></Form.Item>
        </Form>
      </Modal>
      <Modal title={`发放优惠券${grantCoupon ? `：${grantCoupon.name}` : ''}`} open={!!grantCoupon} confirmLoading={granting} closable={!granting} maskClosable={!granting} keyboard={!granting} cancelButtonProps={{ disabled: granting }} onCancel={() => { if (grantLock.current) return; setGrantCoupon(null); grantForm.resetFields(); }} onOk={() => void onGrant()}>
        <Form name="coupon_grant" form={grantForm} layout="vertical">
          <Form.Item name="user_id" label="用户编号" normalize={(value: string) => value.trim()}
            rules={[{ required: true, message: '请输入用户编号' }, { validator: (_: unknown, value?: string) =>
              !value || isChargeUserID(value) ? Promise.resolve() : Promise.reject(new Error('请输入有效的纯数字用户编号')) }]}>
            <Input inputMode="numeric" placeholder="完整用户编号" />
          </Form.Item>
          <Typography.Text type="secondary">服务端会检查用户状态、模板有效期、总发放量和每人额度。网络结果不确定时保持此弹窗并重试，避免重复发券。</Typography.Text>
        </Form>
      </Modal>
      <Modal title={`编辑优惠券${editCoupon ? `：${editCoupon.name}` : ''}`} open={!!editCoupon} onCancel={() => setEditCoupon(null)} onOk={onUpdate}>
        <Form name="coupon_edit" form={editForm} layout="vertical">
          <Form.Item name="name" label="名称" rules={[{ required: true }]}><Input /></Form.Item>
          <Form.Item name="status" label="状态" rules={[{ required: true }]}><Select options={[{ value: 'active', label: '启用' }, { value: 'disabled', label: '停用' }]} /></Form.Item>
        </Form>
      </Modal>
      <Modal title="优惠券发放统计" open={statsTarget !== null} onCancel={() => { statsGeneration.current += 1; setCouponStats(null); setStatsError(null); setStatsTarget(null); }} footer={null}>
        {statsError && <LoadError title="发放统计加载失败" detail={statsError} onRetry={() => statsTarget && void showStats(statsTarget)} />}
        {!statsError && !couponStats && statsTarget && <Typography.Text>正在读取…</Typography.Text>}
        {couponStats && <Space direction="vertical">
          <Typography.Text>总额度：{couponStats.total_quota || '不限'}</Typography.Text>
          <Typography.Text>已发放：{couponStats.granted_count}</Typography.Text>
          <Typography.Text>可用：{couponStats.unused_count}</Typography.Text>
          <Typography.Text>已使用：{couponStats.used_count}</Typography.Text>
          <Typography.Text>已过期：{couponStats.expired_count}</Typography.Text>
          <Typography.Text>使用率：{(Number(couponStats.usage_rate || 0) * 100).toFixed(1)}%</Typography.Text>
        </Space>}
      </Modal>
      </>
        ) }] : []),
        ...(canReadActivities ? [{ key: 'activities', label: '活动规则', children: <ActivityRules coupons={activeCoupons.length > 0 ? activeCoupons : data} reloadCoupons={loadActiveCoupons} /> }] : []),
      ]} />}
    </div>
  );
}

const triggerLabel: Record<string, string> = {
  first_recharge: '首充优惠', invite_reward: '邀请有奖（暂不可用）', threshold_redeem: '满减满返', holiday: '节日活动',
};

/** 活动规则列表行。时间来自接口的 RFC3339 字符串；金额字段单位为分。 */
interface ActivityRule {
  /** 规则主键。更新路径使用该值，不可为空。 */
  id: number;
  /** 活动名称。服务端限制最多 128 个字符，空字符串无效。 */
  name: string;
  /** 触发类型。创建后不可改；取值见 triggerLabel。 */
  trigger_type: string;
  /** 活动奖品券模板编号。须指向未删除且已启用的券。 */
  coupon_id: number;
  /** 奖品券名称，列表联表得到；模板缺失时为空字符串。 */
  coupon_name: string;
  /** 邀请人奖品券。仅邀请有奖使用；其他触发类型为空。 */
  inviter_coupon_id?: number | null;
  /** 满减门槛，单位分。满减须大于 0；首充和节日须为 0；邀请有奖可保留原值。 */
  threshold_cents: number;
  /** 活动总发放上限。0 表示不限。 */
  max_grants: number;
  /** 每位用户在该活动中的发放上限。表单要求至少为 1。 */
  per_user_limit: number;
  /** 启用状态：active 或 disabled。编辑表单不改它，由列表开关单独提交。 */
  status: string;
  /** 生效开始，RFC3339。 */
  start_at: string;
  /** 生效结束，RFC3339。接口可能为空；空值时编辑须重新选择。 */
  end_at?: string | null;
  /** 按奖品券汇总的已发放次数，只读。 */
  granted_count: number;
}

/** 创建与编辑共用的表单值。时间为 dayjs 对象，提交前再转为 RFC3339。 */
interface ActivityFormValues {
  name: string;
  trigger_type: string;
  coupon_id: number;
  inviter_coupon_id?: number;
  /** 门槛，单位分。非满减时表单可能不挂载该字段。 */
  threshold_cents?: number | null;
  /** 总发放上限。清空时按 0（不限）提交。 */
  max_grants?: number | null;
  per_user_limit: number;
  start_at: Dayjs;
  end_at: Dayjs;
}

/** 活动创建与更新的请求体。未出现的字段不传，以免触发后端 deny_unknown_fields。 */
interface ActivityPayload {
  name: string;
  trigger_type: string;
  coupon_id: number;
  inviter_coupon_id?: number;
  threshold_cents: number;
  max_grants: number;
  per_user_limit: number;
  /** 空则省略。创建因此由服务端默认启用；更新必须带回原状态。 */
  status?: string;
  start_at: string;
  end_at: string;
}

/** 活动结束时间相对当前时刻的上限，与服务端 365 天窗口一致。 */
const YEAR_MS = 365 * 24 * 60 * 60 * 1000;

/**
 * activityBody 把校验后的表单收成活动写入请求。
 * 入参 values 为表单值；triggerType 为实际提交的触发类型，编辑时必须是原值；status 为空则不传；preservedThreshold 是邀请有奖沿用的原门槛（分），该类型的表单不编辑门槛。
 * 满减门槛取表单且单位为分；首充和节日固定为 0，否则服务端拒绝。仅邀请有奖携带邀请人券编号。
 * 出参时间为 UTC RFC3339，字段与 POST、PUT /api/v1/admin/coupon-activities 一致。
 */
function activityBody(values: ActivityFormValues, triggerType: string, status: string, preservedThreshold: number): ActivityPayload {
  const body: ActivityPayload = {
    name: values.name.trim(),
    trigger_type: triggerType,
    coupon_id: values.coupon_id,
    threshold_cents: triggerType === 'threshold_redeem'
      ? values.threshold_cents ?? 0
      : triggerType === 'invite_reward' ? preservedThreshold : 0,
    max_grants: values.max_grants ?? 0,
    per_user_limit: values.per_user_limit,
    start_at: values.start_at.toISOString(),
    end_at: values.end_at.toISOString(),
  };
  if (triggerType === 'invite_reward' && typeof values.inviter_coupon_id === 'number') {
    body.inviter_coupon_id = values.inviter_coupon_id;
  }
  if (status) body.status = status;
  return body;
}

/**
 * couponChoices 生成奖品券下拉。
 * 只列出已启用模板。extraIds 中当前绑定、但已停用或列表里没有的券追加为禁用项，避免编辑时下拉空白，同时不能再选它。空编号忽略。
 */
function couponChoices(coupons: Coupon[], extraIds: Array<number | null | undefined>) {
  const options = coupons.filter((coupon) => coupon.status === 'active').map((coupon) => ({
    value: coupon.id, label: coupon.name, disabled: false,
  }));
  const seen = new Set(options.map((option) => option.value));
  for (const id of extraIds) {
    if (id == null || seen.has(id)) continue;
    const found = coupons.find((coupon) => coupon.id === id);
    options.push({ value: id, label: found ? `${found.name}（未启用）` : `券 ${id}（未启用）`, disabled: true });
    seen.add(id);
  }
  return options;
}

/** activeCoupon 判断编号是否指向当前列表中已启用的券。空值由必填规则处理，这里视为通过。 */
const activeCoupon = (coupons: Coupon[], id: unknown) =>
  typeof id === 'number' && coupons.some((coupon) => coupon.id === id && coupon.status === 'active');

// 通过页面配置活动时间和预算，无需直接修改数据库。
function ActivityRules({ coupons, reloadCoupons }: { coupons: Coupon[]; reloadCoupons: () => void }) {
  const { message } = App.useApp();
  const [rows, setRows] = useState<ActivityRule[]>([]);
  const [total, setTotal] = useState(0);
  const { pagination, tablePagination } = useTablePagination();
  const [loadError, setLoadError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<ActivityRule | null>(null);
  const [saving, setSaving] = useState(false);
  // submitting 在 await 之前同步占用。saving 要等渲染后才让确认按钮进入 loading，连点会在此之前再次进入。
  const submitting = useRef(false);
  const [form] = Form.useForm<ActivityFormValues>();
  const trigger = Form.useWatch('trigger_type', form);

  const load = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setLoadError(null);
    try {
      const result = await listCouponActivities<ActivityRule>(pagination, signal);
      if (signal?.aborted) return;
      setRows(result.items || []); setTotal(result.total);
    }
    catch (e: unknown) {
      if (isAbortError(e) || signal?.aborted) return;
      setLoadError(errorText(e, '活动规则读取失败'));
    } finally {
      if (!signal?.aborted) setLoading(false);
    }
  }, [pagination]);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    return () => controller.abort();
  }, [load]);

  /**
   * openActivity 打开创建或编辑弹窗，二者共用同一表单。
   * 入参 rule 缺省表示创建并恢复初值；传入规则时填入该行，编辑态随后锁定触发类型。
   * 提交进行中不切换。打开后刷新券模板，避免奖品券下拉仍是进入页面时的快照。
   */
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
        start_at: dayjs(rule.start_at),
        ...(rule.end_at ? { end_at: dayjs(rule.end_at) } : {}),
      });
    }
    setEditing(rule ?? null);
    setOpen(true);
    void reloadCoupons();
  };

  /** closeActivity 关闭弹窗并清空表单。提交进行中不关闭，避免请求返回前丢掉尚未完成的内容。 */
  const closeActivity = () => {
    if (submitting.current) return;
    setOpen(false);
    setEditing(null);
    form.resetFields();
  };

  /** finishActivity 在创建或更新成功后关闭弹窗、清空表单并刷新活动列表。 */
  const finishActivity = () => {
    setOpen(false);
    setEditing(null);
    form.resetFields();
    void load();
  };

  /**
   * onCreate 校验并创建活动规则。
   * 读取当前表单，写入 POST /api/v1/admin/coupon-activities。状态不传，由服务端创建为启用。
   * 已有提交进行中时直接返回。表单校验失败不提示；请求失败展示接口消息。成功后关闭弹窗并刷新列表。
   * 校验通过后 setSaving(true)，确认按钮进入 loading。finally 同时释放 saving 与提交锁，失败后可以修改再提交。
   */
  const onCreate = async () => {
    if (submitting.current) return;
    submitting.current = true;
    try {
      const values = await form.validateFields();
      setSaving(true);
      await createCouponActivity(activityBody(values, values.trigger_type, '', 0));
      message.success('已创建活动规则');
      finishActivity();
    } catch (e: unknown) {
      if (isFormValidationError(e)) return;
      message.error(errorText(e, '创建失败'));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  /**
   * onUpdate 校验并更新正在编辑的活动。
   * 路径为该规则编号，请求 PUT /api/v1/admin/coupon-activities/{id}。触发类型固定为原值，后端拒绝修改。
   * 可改名称、奖品券、满减门槛、总发放上限、每人上限和生效窗口；启用状态保持原值。
   * 未打开编辑或提交进行中时直接返回。校验失败不提示；请求失败展示接口消息。成功后关闭弹窗并刷新列表。
   * 校验通过后 setSaving(true)。finally 释放提交锁。省略状态会被服务端当成启用，因此必须带回原 status。
   */
  const onUpdate = async () => {
    if (!editing || submitting.current) return;
    submitting.current = true;
    try {
      const values = await form.validateFields();
      setSaving(true);
      await updateCouponActivity(editing.id, activityBody(values, editing.trigger_type, editing.status, editing.threshold_cents));
      message.success('活动规则已更新');
      finishActivity();
    } catch (e: unknown) {
      if (isFormValidationError(e)) return;
      message.error(errorText(e, '更新失败'));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  const setStatus = async (row: ActivityRule, status: string) => {
    const endAt = row.end_at;
    if (row.trigger_type !== 'invite_reward' && !endAt) {
      message.error('该活动缺少结束时间，请先点击编辑补全后再切换状态');
      return;
    }
    try {
      await updateCouponActivity(row.id, row.trigger_type === 'invite_reward' ? { trigger_type: row.trigger_type, status } : {
        name: row.name, trigger_type: row.trigger_type, coupon_id: row.coupon_id,
        inviter_coupon_id: row.inviter_coupon_id ?? undefined, threshold_cents: row.threshold_cents,
        max_grants: row.max_grants, per_user_limit: row.per_user_limit, status,
        start_at: new Date(row.start_at).toISOString(), end_at: endAt ? new Date(endAt).toISOString() : undefined,
      });
      message.success(status === 'active' ? '已启用' : '已停用');
      void load();
    } catch (e: unknown) { message.error(errorText(e, '操作失败')); }
  };

  const couponOptions = couponChoices(coupons, editing ? [editing.coupon_id, editing.inviter_coupon_id] : []);
  const requireActiveCoupon = (_: unknown, value: unknown) =>
    value == null || value === '' || activeCoupon(coupons, value)
      ? Promise.resolve()
      : Promise.reject(new Error('请选择一张已启用的券'));

  return (
    <Space direction="vertical" style={{ width: '100%' }}>
      <Space>
        <Title level={3} style={{ margin: 0 }}>活动规则</Title>
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>刷新</Button>
        <Button type="primary" icon={<PlusOutlined />} onClick={() => openActivity()}>新建活动</Button>
      </Space>
      <Typography.Text type="secondary">
        规则在触发事实发生的同一事务内评估。满减未达门槛、活动过期、预算耗尽都不会发放，也不会影响支付或订单本身。
      </Typography.Text>
      {loadError && <LoadError title="活动规则加载失败" detail={loadError} onRetry={() => void load()} />}
      <Table size="middle" rowKey="id" loading={loading} dataSource={rows} scroll={{ x: 1100 }} pagination={{ ...tablePagination, total }}
        columns={[
          { title: '名称', dataIndex: 'name' },
          { title: '触发', dataIndex: 'trigger_type', width: 180, render: (v: string) => triggerLabel[v] || v },
          { title: '活动券', dataIndex: 'coupon_name', width: 180 },
          { title: '门槛', dataIndex: 'threshold_cents', width: 110,
            render: (v: number, r: ActivityRule) => r.trigger_type === 'threshold_redeem' ? `${v / 100} 元` : '—' },
          { title: '预算 / 单人', key: 'quota', width: 130,
            render: (_: unknown, r: ActivityRule) => `${r.max_grants || '不限'} / 每人 ${r.per_user_limit}` },
          { title: '已发放', dataIndex: 'granted_count', width: 90 },
          { title: '窗口', key: 'window', width: 200,
            render: (_: unknown, r: ActivityRule) => `${new Date(r.start_at).toLocaleDateString()} → ${r.end_at ? new Date(r.end_at).toLocaleDateString() : '—'}` },
          { title: '状态', dataIndex: 'status', width: 90,
            render: (s: string) => <Tag color={s === 'active' ? 'green' : 'default'}>{s === 'active' ? '启用' : '停用'}</Tag> },
          { title: '操作', key: 'actions', width: 170, render: (_: unknown, r: ActivityRule) => <Space>
            {r.trigger_type !== 'invite_reward' && <Button size="small" onClick={() => openActivity(r)}>编辑</Button>}
            {r.status === 'active'
              ? <Button size="small" onClick={() => void setStatus(r, 'disabled')}>停用</Button>
              : r.trigger_type !== 'invite_reward' && <Button size="small" onClick={() => void setStatus(r, 'active')}>启用</Button>}
          </Space> },
        ]} />
      {/* forceRender 提前挂载表单，避免首次打开弹窗前 resetFields/setFieldsValue 触发未连接警告。 */}
      <Modal
        forceRender
        title={editing ? '编辑活动' : '新建活动'}
        open={open}
        onCancel={closeActivity}
        onOk={() => void (editing ? onUpdate() : onCreate())}
        confirmLoading={saving}
        okButtonProps={{ disabled: saving }}
        cancelButtonProps={{ disabled: saving }}
        closable={!saving}
        maskClosable={!saving}
        keyboard={!saving}
        okText={editing ? '保存' : '创建'}
      >
        <Form form={form} layout="vertical" initialValues={{ trigger_type: 'first_recharge', per_user_limit: 1, max_grants: 0, threshold_cents: 0 }}>
          <Form.Item name="name" label="名称" rules={[{ required: true, whitespace: true, max: 128, message: '请填写不超过 128 字的名称' }]}><Input maxLength={128} /></Form.Item>
          <Form.Item name="trigger_type" label="触发方式" extra={editing ? '触发类型创建后不可修改' : undefined} rules={[{ required: true }]}>
            <Select
              disabled={editing !== null}
              options={Object.entries(triggerLabel)
                .filter(([value]) => value !== 'invite_reward')
                .map(([value, label]) => ({ value, label }))}
            />
          </Form.Item>
          <Form.Item name="coupon_id" label="活动券" rules={[{ required: true, message: '请选择活动券' }, { validator: requireActiveCoupon }]}>
            <Select options={couponOptions} placeholder={couponOptions.some((option) => !option.disabled) ? '选择一张已启用的券' : '请先在“优惠券”页创建并启用一张券'} />
          </Form.Item>
          {trigger === 'invite_reward' && (
            <Form.Item name="inviter_coupon_id" label="邀请人奖励券" rules={[{ required: true, message: '邀请有奖必须设置邀请人奖励' }, { validator: requireActiveCoupon }]}>
              <Select options={couponOptions} />
            </Form.Item>
          )}
          {trigger === 'threshold_redeem' && (
            <Form.Item name="threshold_cents" label="订单门槛（分）" rules={[{ required: true, type: 'number', min: 1, message: '请填写大于 0 的订单门槛（分）' }]}>
              <InputNumber min={1} precision={0} style={{ width: '100%' }} placeholder="例如 3000 表示满 30 元" />
            </Form.Item>
          )}
          <Form.Item name="max_grants" label="活动总发放上限" extra="0 表示不限">
            <InputNumber min={0} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="per_user_limit" label="每人上限" rules={[{ required: true, type: 'number', min: 1, message: '请填写至少为 1 的每人上限' }]}>
            <InputNumber min={1} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item name="start_at" label="开始时间" rules={[{ required: true, message: '请选择开始时间' }]}><DatePicker showTime style={{ width: '100%' }} /></Form.Item>
          <Form.Item name="end_at" label="结束时间" dependencies={['start_at']} rules={[
            { required: true, message: '请选择结束时间' },
            ({ getFieldValue }) => ({
              validator(_: unknown, value?: Dayjs) {
                const start = getFieldValue('start_at') as Dayjs | undefined;
                if (!value || !start) return Promise.resolve();
                if (!value.isAfter(start)) return Promise.reject(new Error('结束时间须晚于开始时间'));
                if (value.valueOf() > Date.now() + YEAR_MS) return Promise.reject(new Error('结束时间不能晚于当前时间 365 天'));
                return Promise.resolve();
              },
            }),
          ]}><DatePicker showTime style={{ width: '100%' }} /></Form.Item>
        </Form>
      </Modal>
    </Space>
  );
}
