import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';
import dayjs from 'dayjs';

const [{ output: [{ code: compiled }] }] = await build({
  configFile: false,
  logLevel: 'silent',
  build: {
    write: false,
    minify: false,
    lib: { entry: fileURLToPath(new URL('../src/pages/Coupons.tsx', import.meta.url)), formats: ['cjs'] },
    rolldownOptions: { external: () => true, output: { exports: 'named' } },
  },
});

function loadCouponsModule({ apiGet, apiPost, apiPut, message, useStateImpl, useCallbackImpl, useEffectImpl, useRefImpl, formRef }) {
  const components = {
    Tabs: 'Tabs',
    Table: 'Table',
    Typography: Object.assign('Typography', { Title: 'Title', Text: 'Text' }),
    Tag: 'Tag',
    Space: 'Space',
    Button: 'Button',
    Modal: 'Modal',
    Form: Object.assign(() => {}, {
      Item: 'Form.Item',
      useForm: () => [formRef.current],
      useWatch: (name) => formRef.store[name],
    }),
    Input: Object.assign('Input', { Search: 'Search' }),
    InputNumber: 'InputNumber',
    Select: 'Select',
    DatePicker: 'DatePicker',
    App: { useApp: () => ({ message }) },
  };
  const react = {
    useState: (...args) => useStateImpl(...args),
    useCallback: (...args) => useCallbackImpl(...args),
    useEffect: (...args) => useEffectImpl(...args),
    useRef: (...args) => useRefImpl(...args),
  };
  const module = { exports: {} };
  vm.runInNewContext(compiled, {
    module,
    exports: module.exports,
    AbortController,
    require(name) {
      if (name === 'react') return react;
      if (name === 'antd') return components;
      if (name === '@ant-design/icons') return { PlusOutlined: 'PlusOutlined', ReloadOutlined: 'ReloadOutlined' };
      if (name === 'dayjs') return dayjs;
      if (name === 'react/jsx-runtime') return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }), Fragment: 'Fragment' };
      if (name === '../api/client') return { apiGet, apiPost, apiPut };
      if (name === '../api/marketing') return {
        listCoupons: (q) => apiGet('/api/v1/admin/coupons', q),
        createCoupon: (body) => apiPost('/api/v1/admin/coupons', body),
        updateCoupon: (id, body) => apiPut(`/api/v1/admin/coupons/${id}`, body),
        grantCoupon: (id, body) => apiPost(`/api/v1/admin/coupons/${id}/grants`, body),
        getCouponStats: (id) => apiGet(`/api/v1/admin/coupons/${id}/stats`),
        listCouponActivities: (q) => apiGet('/api/v1/admin/coupon-activities', q),
        createCouponActivity: (body) => apiPost('/api/v1/admin/coupon-activities', body),
        updateCouponActivity: (id, body) => apiPut(`/api/v1/admin/coupon-activities/${id}`, body),
      };
      if (name === '../api/errorMessage') return {
        isAbortError: () => false,
        isFormValidationError: (cause) => Boolean(cause && typeof cause === 'object' && 'errorFields' in cause),
        errorText: (cause, fallback) => (cause instanceof Error && cause.message ? cause.message : fallback),
        isClientError: (cause) => {
          const status = cause?.response?.status;
          return typeof status === 'number' && status >= 400 && status < 500;
        },
      };
      if (name === '../context/AdminSessionContext') return {
        useAdminSession: () => ({
          token: 't',
          profile: null,
          permissions: new Set(['coupon.read', 'coupon.activity.read']),
          sessionEpoch: null,
          hasPermission: (required) => {
            const codes = typeof required === 'string' ? [required] : required;
            const granted = new Set(['coupon.read', 'coupon.activity.read']);
            return codes.some((code) => granted.has(code));
          },
        }),
      };
      if (name === '../utils/adminPermissions') return {
        readAdminPermissions: () => new Set(['coupon.read', 'coupon.activity.read']),
        holdsPermission: (granted, required) => {
          const codes = typeof required === 'string' ? [required] : required;
          return codes.some((code) => granted.has(code));
        },
      };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return { TABLE_PAGINATION: {}, useTablePagination: () => ({ pagination: { page: 1, page_size: 10 }, tablePagination: {}, setPagination: () => {} }) };
      if (name === '../utils/chargeUserID') return { isChargeUserID: () => true };
      throw Error(`unexpected import: ${name}`);
    },
  });
  return module.exports.default;
}

function findTabs(node) {
  if (!node || typeof node !== 'object') return null;
  if (Array.isArray(node)) return node.map(findTabs).find(Boolean);
  if (node.type === 'Tabs') return node;
  return findTabs(node.props?.children);
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function harness({ coupons = [], rows = [], postImpl, putImpl } = {}) {
  let cursor = 0;
  let tree;
  let reloadCalls = 0;
  let extracting = true;
  const hooks = [];
  const effects = [];
  const requests = [];
  const messages = { success: [], error: [] };

  const formRef = { current: null, store: {} };
  const defaultInitials = () => ({ trigger_type: 'first_recharge', per_user_limit: 1, max_grants: 0, threshold_cents: 0 });

  function findAll(type, match = () => true, root = tree) {
    const out = [];
    function walk(node) {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.type === type && match(node.props || {})) out.push(node);
      walk(node.props?.children);
    }
    walk(root);
    return out;
  }

  function find(type, match = () => true) {
    return findAll(type, match)[0] ?? null;
  }

  const form = {
    resetFields() {
      formRef.store = { ...defaultInitials() };
    },
    setFieldsValue(patch) {
      Object.assign(formRef.store, patch);
    },
    getFieldValue(name) {
      return formRef.store[name];
    },
    async validateFields() {
      const items = findAll('Form.Item');
      const errorFields = [];
      const values = {};
      for (const item of items) {
        const name = item.props?.name;
        if (!name) continue;
        const value = formRef.store[name];
        values[name] = value;
        for (const rawRule of item.props?.rules || []) {
          const rule = typeof rawRule === 'function' ? rawRule({ getFieldValue: form.getFieldValue }) : rawRule;
          if (rule.required) {
            const empty = value === undefined || value === null || value === ''
              || (rule.whitespace && typeof value === 'string' && value.trim() === '');
            if (empty) {
              errorFields.push({ name, errors: [rule.message || `${name} required`] });
              break;
            }
          }
          if (rule.type === 'number' && value != null) {
            if (typeof value !== 'number' || Number.isNaN(value) || (rule.min != null && value < rule.min)) {
              errorFields.push({ name, errors: [rule.message || `${name} invalid`] });
              break;
            }
          }
          if (rule.max != null && typeof value === 'string' && value.length > rule.max) {
            errorFields.push({ name, errors: [rule.message || `${name} too long`] });
            break;
          }
          if (typeof rule.validator === 'function') {
            try {
              await rule.validator(rule, value);
            } catch (err) {
              errorFields.push({ name, errors: [err?.message || 'invalid'] });
              break;
            }
          }
        }
      }
      if (errorFields.length) throw { errorFields };
      return values;
    },
  };
  formRef.current = form;
  form.resetFields();

  const apiGet = async (path) => {
    requests.push({ method: 'GET', path });
    return { items: rows, total: rows.length };
  };
  const apiPost = async (path, body) => {
    requests.push({ method: 'POST', path, body });
    return postImpl ? postImpl(path, body) : { id: 99 };
  };
  const apiPut = async (path, body) => {
    requests.push({ method: 'PUT', path, body });
    return putImpl ? putImpl(path, body) : { id: 1 };
  };

  const CouponsPage = loadCouponsModule({
    apiGet,
    apiPost,
    apiPut,
    message: {
      success(text) { messages.success.push(String(text)); },
      error(text) { messages.error.push(String(text)); },
    },
    useStateImpl(initial) {
      if (extracting) return [typeof initial === 'function' ? initial() : initial, () => {}];
      const idx = cursor++;
      hooks[idx] ??= { value: typeof initial === 'function' ? initial() : initial };
      return [hooks[idx].value, (next) => {
        hooks[idx].value = typeof next === 'function' ? next(hooks[idx].value) : next;
      }];
    },
    useCallbackImpl(fn) { return fn; },
    useEffectImpl(fn, deps) {
      if (extracting) return;
      const idx = cursor++;
      const prev = hooks[idx];
      if (!prev || !deps || deps.some((dep, i) => dep !== prev.deps[i])) {
        hooks[idx] = { deps };
        effects.push(fn);
      }
    },
    useRefImpl(initial) {
      if (extracting) return { current: initial };
      const idx = cursor++;
      hooks[idx] ??= { current: initial };
      return hooks[idx];
    },
    formRef,
  });

  const tabs = findTabs(CouponsPage());
  const tab = tabs.props.items.find((item) => item.key === 'activities');
  assert.ok(tab, '活动规则页签必须存在');
  const ActivityRules = tab.children.type;
  extracting = false;

  function render() {
    cursor = 0;
    tree = ActivityRules({ coupons, reloadCoupons: () => { reloadCalls++; } });
    effects.splice(0).forEach((fn) => fn());
  }

  render();
  return {
    render,
    find,
    findAll,
    form,
    setFields(patch) { Object.assign(formRef.store, patch); render(); },
    requests,
    messages,
    get reloadCalls() { return reloadCalls; },
    async flush() { await new Promise((resolve) => setImmediate(resolve)); render(); },
  };
}

const activeCoupons = [
  { id: 10, name: '满减券A', discount_type: 'amount', min_charge_cents: 0, total_quota: 0, per_user_quota: 1, status: 'active' },
  { id: 11, name: '邀请人券B', discount_type: 'amount', min_charge_cents: 0, total_quota: 0, per_user_quota: 1, status: 'active' },
  { id: 12, name: '停用券C', discount_type: 'amount', min_charge_cents: 0, total_quota: 0, per_user_quota: 1, status: 'disabled' },
];

test('创建活动提交期间锁定重复点击与关闭操作，失败释放锁后可重试并成功关闭', async () => {
  let attempt = 0;
  let pendingPost;
  const h = harness({
    coupons: activeCoupons,
    postImpl: () => {
      attempt++;
      pendingPost = deferred();
      return pendingPost.promise;
    },
  });
  await h.flush();

  const createBtn = h.find('Button', (p) => p.type === 'primary');
  createBtn.props.onClick();
  h.render();
  assert.equal(h.reloadCalls, 1);

  const modal = h.find('Modal');
  assert.equal(modal.props.open, true);
  assert.equal(modal.props.forceRender, true);

  const start = dayjs('2026-12-10T00:00:00Z');
  const end = dayjs('2026-12-20T00:00:00Z');
  h.setFields({ name: '  首充送券  ', trigger_type: 'first_recharge', coupon_id: 10, max_grants: 100, per_user_limit: 2, start_at: start, end_at: end });

  h.find('Modal').props.onOk();
  h.find('Modal').props.onOk();
  await h.flush();

  assert.equal(attempt, 1);
  const busyModal = h.find('Modal');
  assert.equal(busyModal.props.confirmLoading, true);
  assert.equal(busyModal.props.okButtonProps.disabled, true);
  assert.equal(busyModal.props.cancelButtonProps.disabled, true);
  assert.equal(busyModal.props.closable, false);
  assert.equal(busyModal.props.maskClosable, false);
  assert.equal(busyModal.props.keyboard, false);
  busyModal.props.onCancel();
  h.render();
  assert.equal(h.find('Modal').props.open, true);

  pendingPost.reject(new Error('服务繁忙'));
  await h.flush();

  assert.equal(h.find('Modal').props.open, true);
  assert.equal(h.find('Modal').props.confirmLoading, false);
  assert.deepEqual(h.messages.error, ['服务繁忙']);

  h.find('Modal').props.onOk();
  await h.flush();
  assert.equal(attempt, 2);
  pendingPost.resolve({ id: 77 });
  await h.flush();

  assert.equal(h.find('Modal').props.open, false);
  const postReq = h.requests.filter((r) => r.method === 'POST').at(-1);
  assert.equal(postReq.path, '/api/v1/admin/coupon-activities');
  assert.equal(postReq.body.name, '首充送券');
  assert.equal(postReq.body.status, undefined);
  assert.equal(postReq.body.threshold_cents, 0);
  assert.ok(h.requests.filter((r) => r.method === 'GET').length >= 2);
});

test('编辑已有活动锁定触发类型并保留原启用/停用状态与业务字段', async () => {
  const rules = [
    {
      id: 21,
      name: '满30返券',
      trigger_type: 'threshold_redeem',
      coupon_id: 10,
      coupon_name: '满减券A',
      inviter_coupon_id: null,
      threshold_cents: 3000,
      max_grants: 50,
      per_user_limit: 1,
      status: 'disabled',
      start_at: '2026-12-08T00:00:00Z',
      end_at: '2026-12-30T00:00:00Z',
      granted_count: 3,
    },
    {
      id: 22,
      name: '邀请双享',
      trigger_type: 'invite_reward',
      coupon_id: 10,
      coupon_name: '满减券A',
      inviter_coupon_id: 11,
      threshold_cents: 500,
      max_grants: 0,
      per_user_limit: 3,
      status: 'active',
      start_at: '2026-12-08T00:00:00Z',
      end_at: '2026-12-30T00:00:00Z',
      granted_count: 0,
    },
  ];
  const h = harness({ coupons: activeCoupons, rows: rules });
  await h.flush();

  const actionCol = h.find('Table').props.columns.find((c) => c.key === 'actions');
  const row0Actions = actionCol.render(null, rules[0]);
  const editBtn0 = row0Actions.props.children[0];
  editBtn0.props.onClick();
  h.render();

  assert.equal(h.reloadCalls, 1);
  assert.equal(h.find('Modal').props.title, '编辑活动');
  const triggerItem = h.find('Form.Item', (p) => p.name === 'trigger_type');
  assert.equal(triggerItem.props.children.props.disabled, true);

  h.setFields({ name: '满50返券', threshold_cents: 5000, max_grants: 80 });
  h.find('Modal').props.onOk();
  await h.flush();

  const putReq0 = h.requests.find((r) => r.method === 'PUT' && r.path === '/api/v1/admin/coupon-activities/21');
  assert.ok(putReq0);
  assert.equal(putReq0.body.trigger_type, 'threshold_redeem');
  assert.equal(putReq0.body.status, 'disabled');
  assert.equal(putReq0.body.threshold_cents, 5000);
  assert.equal(putReq0.body.name, '满50返券');
  assert.equal(putReq0.body.inviter_coupon_id, undefined);

  h.find('Button', (p) => p.children === '新建活动')?.props.onClick();
  h.render();
  const createTrigger = h.find('Form.Item', (p) => p.name === 'trigger_type').props.children;
  assert.ok(!createTrigger.props.options.some((option) => option.value === 'invite_reward'));
  const row1Actions = actionCol.render(null, rules[1]);
  assert.equal(row1Actions.props.children[0], false);
  row1Actions.props.children[1].props.onClick();
  await h.flush();
  const putReq1 = h.requests.find((r) => r.method === 'PUT' && r.path === '/api/v1/admin/coupon-activities/22');
  assert.deepEqual(JSON.parse(JSON.stringify(putReq1?.body)), { trigger_type: 'invite_reward', status: 'disabled' });
  const disabled = actionCol.render(null, { ...rules[1], status: 'disabled' });
  assert.ok(disabled.props.children.every((control) => !control));
});

test('编辑绑定已停用券的活动时展示禁用项并拒绝直接保存', async () => {
  const ruleWithDisabledCoupon = {
    id: 31,
    name: '旧券活动',
    trigger_type: 'holiday',
    coupon_id: 12,
    coupon_name: '停用券C',
    inviter_coupon_id: null,
    threshold_cents: 0,
    max_grants: 0,
    per_user_limit: 1,
    status: 'active',
    start_at: '2026-12-08T00:00:00Z',
    end_at: '2026-12-30T00:00:00Z',
    granted_count: 1,
  };
  const h = harness({ coupons: activeCoupons, rows: [ruleWithDisabledCoupon] });
  await h.flush();

  const actionCol = h.find('Table').props.columns.find((c) => c.key === 'actions');
  actionCol.render(null, ruleWithDisabledCoupon).props.children[0].props.onClick();
  h.render();

  const couponItem = h.find('Form.Item', (p) => p.name === 'coupon_id');
  const disabledOption = couponItem.props.children.props.options.find((o) => o.value === 12);
  assert.deepEqual(JSON.parse(JSON.stringify(disabledOption)), { value: 12, label: '停用券C（未启用）', disabled: true });

  h.find('Modal').props.onOk();
  await h.flush();
  assert.equal(h.requests.filter((r) => r.method === 'PUT').length, 0);
  assert.equal(h.find('Modal').props.open, true);
});

test('缺少结束时间的活动在列表显示破折号且阻止直接切换状态', async () => {
  const ruleWithoutEnd = {
    id: 41,
    name: '无结束时间活动',
    trigger_type: 'first_recharge',
    coupon_id: 10,
    coupon_name: '满减券A',
    inviter_coupon_id: null,
    threshold_cents: 0,
    max_grants: 0,
    per_user_limit: 1,
    status: 'disabled',
    start_at: '2026-12-08T00:00:00Z',
    end_at: null,
    granted_count: 0,
  };
  const h = harness({ coupons: activeCoupons, rows: [ruleWithoutEnd] });
  await h.flush();

  const windowCol = h.find('Table').props.columns.find((c) => c.key === 'window');
  const windowText = windowCol.render(null, ruleWithoutEnd);
  assert.match(windowText, /→\s*—$/);
  assert.equal(windowText.includes('1970'), false);

  const actionCol = h.find('Table').props.columns.find((c) => c.key === 'actions');
  const toggleBtn = actionCol.render(null, ruleWithoutEnd).props.children[1];
  await toggleBtn.props.onClick();
  assert.equal(h.requests.filter((r) => r.method === 'PUT').length, 0);
  assert.match(h.messages.error[0], /缺少结束时间/);
});
