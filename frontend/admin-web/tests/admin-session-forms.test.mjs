import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';
import {
  ADMIN_PROFILE_KEY,
  ADMIN_SESSION_EPOCH_KEY,
  ADMIN_SESSION_EVENT,
  ADMIN_TOKEN_KEY,
} from '../src/api/session.ts';
import { DASHBOARD_NAV, NAV_LINKS, NAV_SECTIONS } from '../src/routes/navConfig.ts';

const sessionStub = { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_SESSION_EVENT, ADMIN_TOKEN_KEY };
const navConfigStub = { DASHBOARD_NAV, NAV_LINKS, NAV_SECTIONS, resolveDefaultPath: (granted) => {
  for (const link of NAV_LINKS) {
    const req = link.permission;
    if (typeof req === 'string' ? granted.has(req) : req.some((c) => granted.has(c))) return link.key;
  }
  return '/security';
} };

async function compile(rel) {
  const [{ output: [{ code }] }] = await build({
    configFile: false,
    logLevel: 'silent',
    build: {
      write: false,
      minify: false,
      lib: { entry: fileURLToPath(new URL(rel, import.meta.url)), formats: ['cjs'] },
      rolldownOptions: { external: () => true, output: { exports: 'named' } },
    },
  });
  return code;
}

function renderPage(code, setup, props) {
  const hooks = [];
  let cursor = 0;
  const effects = [];
  let cleanups = [];
  const react = {
    useState(initial) {
      const i = cursor++;
      if (hooks[i] === undefined) hooks[i] = { value: typeof initial === 'function' ? initial() : initial };
      return [hooks[i].value, (value) => { hooks[i].value = typeof value === 'function' ? value(hooks[i].value) : value; }];
    },
    useEffect(fn) { effects.push(fn); cursor++; },
    useLayoutEffect(fn) { effects.push(fn); cursor++; },
    useRef(initial) {
      const i = cursor++;
      hooks[i] ??= { current: initial };
      return hooks[i];
    },
    useCallback(fn) { return fn; },
    useMemo(fn) { return fn(); },
    lazy(fn) { return fn; },
    Suspense: 'Suspense',
  };
  const jsx = (type, props, key) => ({ type, props, key });
  const env = setup({ react, jsx });
  const module = { exports: {} };
  vm.runInNewContext(code, {
    module,
    exports: module.exports,
    require: env.require,
    URLSearchParams,
    AbortController,
    ...env.globals,
  });
  let tree;
  function render() {
    cleanups.forEach((fn) => fn());
    cleanups = [];
    cursor = 0;
    effects.length = 0;
    tree = module.exports.default(props);
    effects.splice(0).forEach((fn) => {
      const cleanup = fn();
      if (typeof cleanup === 'function') cleanups.push(cleanup);
    });
    return tree;
  }
  function find(match, node = tree, seen = new WeakSet()) {
    if (!node || typeof node !== 'object') return null;
    if (seen.has(node)) return null;
    seen.add(node);
    if (Array.isArray(node)) {
      for (const item of node) {
        const found = find(match, item, seen);
        if (found) return found;
      }
      return null;
    }
    if (match(node)) return node;
    const inChildren = find(match, node.props?.children, seen);
    if (inChildren) return inChildren;
    return Array.isArray(node.props?.items) ? find(match, node.props.items, seen) : null;
  }
  render();
  return { render, find, get tree() { return tree; } };
}

const permissions = { current: new Set() };
const permissionModule = {
  readAdminPermissions: () => permissions.current,
  holdsPermission: (granted, required) => {
    const codes = typeof required === 'string' ? [required] : required;
    return codes.some((code) => granted.has(code));
  },
  canReviewInvoice: (profile) =>
    profile?.role === 'customer_finance' && Array.isArray(profile.permissions) && profile.permissions.includes('invoice.review'),
};

const errorMessageStub = {
  isAbortError: () => false,
  isFormValidationError: (cause) => Boolean(cause && typeof cause === 'object' && 'errorFields' in cause),
  errorText: (cause, fallback) => (cause instanceof Error && cause.message ? cause.message : fallback),
};
const sessionContextStub = {
  AdminSessionProvider: 'AdminSessionProvider',
  useAdminSession: () => ({
    token: 't',
    profile: { admin_user_id: 1, role: 'customer_admin', permissions: [...permissions.current] },
    permissions: permissions.current,
    sessionEpoch: null,
    hasPermission: (req) => permissionModule.holdsPermission(permissions.current, req),
  }),
};

test('财务页只挂载当前有权限的页签，发票在打开该页签后才请求', async () => {
  const code = await compile('../src/pages/Billing.tsx');
  const gets = [];
  const posts = [];
  let epoch = 'epoch-a';
  permissions.current = new Set(['finance.wallet_risk.review', 'finance.read']);
  const page = renderPage(code, ({ react, jsx }) => ({
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'antd') return {
        App: { useApp: () => ({ message: { error(text) { posts.push({ error: String(text) }); }, success() {} } }) },
        Button: 'Button', Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [{ resetFields() {}, setFieldsValue() {}, async validateFields() { return { invoice_url: 'https://example.test/a', reason: 'no' }; } }] }),
        Input: Object.assign('Input', { TextArea: 'TextArea', Search: 'Search' }), Modal: 'Modal', Select: 'Select', Space: 'Space', Table: 'Table', Tabs: 'Tabs', Tag: 'Tag',
        Typography: { Text: 'Text' }, message: { error(text) { posts.push({ error: String(text) }); }, success() {} },
      };
      if (name === '@ant-design/icons') return {};
      if (name === '../api/client') return {
        adminSession: { epoch: () => epoch },
        apiGet: async (path) => { gets.push(path); return { items: [], total: 0 }; },
        apiPost: async (path) => { posts.push({ path }); return {}; },
      };
      if (name === '../api/billing') return {
        listInvoices: async (q) => { gets.push('/api/v1/admin/billing/invoices?' + JSON.stringify(q)); return { items: [], total: 0 }; },
        approveInvoice: async (id) => { posts.push({ path: `/api/v1/admin/billing/invoices/${id}/approve` }); return {}; },
        rejectInvoice: async (id) => { posts.push({ path: `/api/v1/admin/billing/invoices/${id}/reject` }); return {}; },
      };
      if (name === '../api/errorMessage') return errorMessageStub;
      if (name === '../context/AdminSessionContext') return sessionContextStub;
      if (name === '../api/session') return sessionStub;
      if (name === '../utils/adminPermissions') return permissionModule;
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return {
        TABLE_PAGINATION: {},
        useTablePagination: () => ({ pagination: { page: 1, page_size: 10 }, tablePagination: {}, setPagination: () => {} }),
      };
      if (name === './BillSearch') return { default: function BillSearch() { return 'bill-search'; } };
      if (name === './Refunds') return { default: function Refunds() { return 'refunds'; } };
      if (name === './MeterReviews') return { default: function MeterReviews() { return 'meter-reviews'; } };
      if (name === './WalletRisks') return { default: function WalletRisks() { return 'wallet-risks'; } };
      throw Error(name);
    },
  }));
  const tabs = () => page.find((node) => node.type === 'Tabs');
  assert.equal(tabs().props.destroyOnHidden, true);
  assert.equal(JSON.stringify(tabs().props.items.map((item) => item.key)), JSON.stringify(['wallet-risks', 'bills', 'meter-reviews', 'invoices']));
  assert.equal(tabs().props.activeKey, 'wallet-risks');
  assert.equal(gets.some((path) => String(path).includes('invoices')), false);

  tabs().props.onChange('invoices');
  page.render();
  assert.equal(gets.some((path) => String(path).includes('/billing/invoices')), true);

  permissions.current = new Set(['finance.refund.read']);
  const refundOnly = renderPage(code, ({ react, jsx }) => ({
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'antd') return {
        App: { useApp: () => ({ message: { error() {}, success() {} } }) },
        Button: 'Button', Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [{ resetFields() {}, setFieldsValue() {}, async validateFields() { return {}; } }] }),
        Input: Object.assign('Input', { TextArea: 'TextArea', Search: 'Search' }), Modal: 'Modal', Select: 'Select', Space: 'Space', Table: 'Table', Tabs: 'Tabs', Tag: 'Tag',
        Typography: { Text: 'Text' }, message: { error() {}, success() {} },
      };
      if (name === '@ant-design/icons') return {};
      if (name === '../api/client') return { adminSession: { epoch: () => epoch }, apiGet: async () => { throw Error('不应请求'); }, apiPost: async () => { throw Error('不应请求'); } };
      if (name === '../api/billing') return {
        listInvoices: async (q) => { gets.push('/api/v1/admin/billing/invoices?' + JSON.stringify(q)); return { items: [], total: 0 }; },
        approveInvoice: async (id) => { posts.push({ path: `/api/v1/admin/billing/invoices/${id}/approve` }); return {}; },
        rejectInvoice: async (id) => { posts.push({ path: `/api/v1/admin/billing/invoices/${id}/reject` }); return {}; },
      };
      if (name === '../api/errorMessage') return errorMessageStub;
      if (name === '../context/AdminSessionContext') return sessionContextStub;
      if (name === '../api/session') return sessionStub;
      if (name === '../utils/adminPermissions') return permissionModule;
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return {
        TABLE_PAGINATION: {},
        useTablePagination: () => ({ pagination: { page: 1, page_size: 10 }, tablePagination: {}, setPagination: () => {} }),
      };
      if (name === './BillSearch') return { default: function BillSearch() { return 'bill-search'; } };
      if (name === './Refunds') return { default: function Refunds() { return 'refunds'; } };
      if (name === './MeterReviews') return { default: function MeterReviews() { return 'meter-reviews'; } };
      if (name === './WalletRisks') return { default: function WalletRisks() { return 'wallet-risks'; } };
      throw Error(name);
    },
  }));
  const only = refundOnly.find((node) => node.type === 'Tabs');
  assert.equal(JSON.stringify(only.props.items.map((item) => item.key)), JSON.stringify(['refunds']));
  assert.equal(only.props.activeKey, 'refunds');
});

test('反馈报修只请求当前页签对应权限的列表，且首次加载不自取消请求信号', async () => {
  const code = await compile('../src/pages/Casework.tsx');
  const renderWithPerm = (permSet) => {
    const gets = [];
    permissions.current = permSet;
    const page = renderPage(code, ({ react, jsx }) => ({
      require(name) {
        if (name === 'react') return react;
        if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx, Fragment: 'Fragment' };
        if (name === 'antd') return {
          App: { useApp: () => ({ message: { success() {}, error() {} }, modal: { confirm() {} } }) },
          Button: 'Button', Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [{ resetFields() {}, setFieldsValue() {} }] }),
          Image: 'Image', Input: Object.assign('Input', { TextArea: 'TextArea' }), Modal: Object.assign('Modal', { confirm() {} }),
          Select: 'Select', Space: 'Space', Table: 'Table', Tabs: 'Tabs', Tag: 'Tag', Typography: { Text: 'Text' }, message: { success() {}, error() {} },
        };
        if (name === '@ant-design/icons') return {};
        if (name === '../api/client') return {
          apiGet: async (path, _params, signal) => { gets.push({ path, aborted: signal?.aborted, hasSignal: Boolean(signal) }); return { items: [], total: 0 }; },
          apiPost: async () => ({}),
        };
        if (name === '../api/errorMessage') return errorMessageStub;
        if (name === '../context/AdminSessionContext') return sessionContextStub;
        if (name === '../utils/time') return { formatTime: (value) => value };
        if (name === '../components/LoadError') return { LoadError: 'LoadError' };
        if (name === '../api/session') return sessionStub;
        if (name === '../utils/adminPermissions') return permissionModule;
        if (name === '../utils/tablePagination') return { DEFAULT_PAGE_SIZE: 20, TABLE_PAGINATION: {} };
        throw Error(name);
      },
    }));
    return { page, gets };
  };

  const faultOnly = renderWithPerm(new Set(['fault.read']));
  const tabs = faultOnly.page.find((node) => node.type === 'Tabs');
  assert.equal(JSON.stringify(tabs.props.items.map((item) => item.key)), JSON.stringify(['faults']));
  assert.equal(faultOnly.gets.some((item) => String(item.path).includes('/feedback')), false);
  const faultReq = faultOnly.gets.find((item) => String(item.path).includes('device-fault-reports'));
  assert.ok(faultReq && faultReq.hasSignal && faultReq.aborted === false);

  const feedbackOnly = renderWithPerm(new Set(['feedback.read']));
  const feedbackTabs = feedbackOnly.page.find((node) => node.type === 'Tabs');
  assert.equal(JSON.stringify(feedbackTabs.props.items.map((item) => item.key)), JSON.stringify(['feedback']));
  const fbReq = feedbackOnly.gets.find((item) => String(item.path).includes('/feedback'));
  assert.ok(fbReq && fbReq.hasSignal && fbReq.aborted === false);
});

test('管理员校验失败不产生未处理拒绝，MFA 不预填验证码，且只有当前行转圈', async () => {
  const code = await compile('../src/pages/Users.tsx');
  const fields = [];
  let postResult = {};
  let posts = 0;
  let releasePost = () => {};
  const forms = [];
  const page = renderPage(code, ({ react, jsx }) => ({
    globals: { localStorage: { getItem: () => JSON.stringify({ admin_user_id: 9 }) } },
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'react-router-dom') return { useNavigate: () => () => {} };
      if (name === 'antd') return {
        Alert: 'Alert', Button: 'Button', Input: Object.assign('Input', { Password: 'Password' }),
        Modal: 'Modal', Popconfirm: 'Popconfirm', Select: 'Select', Space: 'Space', Table: 'Table', Tag: 'Tag',
        Typography: { Text: 'Text', Paragraph: 'Paragraph' },
        App: { useApp: () => ({ message: { success() {}, error() {} } }) },
        Form: Object.assign(() => {}, {
          Item: 'Form.Item',
          useForm: () => {
            const form = {
              async validateFields() { throw { errorFields: [{ name: 'username' }] }; },
              resetFields() {},
              setFieldsValue(value) { fields.push(value); },
            };
            forms.push(form);
            return [form];
          },
        }),
      };
      if (name === '@ant-design/icons') return { KeyOutlined: 'KeyOutlined', PlusOutlined: 'PlusOutlined', ReloadOutlined: 'ReloadOutlined' };
      if (name === '../api/client') return {
        adminSession: { syncProfile: async () => false },
        apiGet: async (path) => path.includes('/roles') ? { items: [] } : { items: [
          { id: 1, username: 'a', status: 'active', mfa_enabled: false, failed_login_count: 0 },
          { id: 2, username: 'b', status: 'active', mfa_enabled: false, failed_login_count: 0 },
        ], total: 2 },
        apiPost: () => new Promise((resolve) => { posts += 1; releasePost = () => resolve(postResult); }),
        apiPut: async () => ({ sessions_revoked: false }),
        apiDelete: async () => ({}),
      };
      if (name === '../api/errorMessage') return errorMessageStub;
      if (name === '../context/AdminSessionContext') return {
        useAdminSession: () => ({
          token: 't',
          profile: { admin_user_id: 9, role: 'customer_admin', permissions: [] },
          permissions: new Set(),
          sessionEpoch: null,
          hasPermission: () => false,
        }),
      };
      if (name === '../api/session') return sessionStub;
      if (name === '../utils/time') return { formatTime: (value) => value };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return { DEFAULT_PAGE_SIZE: 20, TABLE_PAGINATION: {} };
      throw Error(name);
    },
  }));
  const unhandled = [];
  const onUnhandled = (reason) => unhandled.push(reason);
  process.on('unhandledRejection', onUnhandled);
  const createModal = page.find((node) => node.type === 'Modal' && node.props.title === '新建管理员');
  createModal.props.onOk();
  await new Promise((resolve) => setImmediate(resolve));
  process.off('unhandledRejection', onUnhandled);
  assert.deepEqual(unhandled, []);

  page.render();
  const column = page.find((node) => node.type === 'Table').props.columns.find((item) => item.title === '操作');
  const buttons = (row) => {
    const found = [];
    const walk = (node) => {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.type === 'Button') found.push(node);
      walk(node.props?.children);
    };
    walk(column.render(null, row));
    return found;
  };
  const mfa = (row) => buttons(row).find((node) => node.props.children === 'MFA');
  postResult = { secret: 'SECRET', otpauth_uri: 'otpauth://x', code: '654321' };
  let pending;
  page.find((node) => node.type === 'Table');
  const clientPost = mfa({ id: 1, username: 'a', status: 'active', mfa_enabled: false }).props.onClick;
  // 替换尚未发生。直接调用后在请求返回前检查转圈范围。
  clientPost();
  page.render();
  const columnNow = page.find((node) => node.type === 'Table').props.columns.find((item) => item.title === '操作');
  const mfaNow = (row) => {
    const found = [];
    const walk = (node) => {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.type === 'Button') found.push(node);
      walk(node.props?.children);
    };
    walk(columnNow.render(null, row));
    return found.find((node) => node.props.children === 'MFA');
  };
  assert.equal(mfaNow({ id: 1, username: 'a', status: 'active', mfa_enabled: false }).props.loading, true);
  assert.equal(mfaNow({ id: 2, username: 'b', status: 'active', mfa_enabled: false }).props.loading, false);
  releasePost();
  await new Promise((resolve) => setImmediate(resolve));
  page.render();
  assert.equal(fields.some((value) => value.code === '654321'), false);
  assert.equal(fields.some((value) => value.secret === 'SECRET'), true);
});

test('退款提交发现会话代际变化时不发送审核请求', async () => {
  const code = await compile('../src/pages/Refunds.tsx');
  const posts = [];
  let epoch = 'epoch-a';
  const page = renderPage(code, ({ react, jsx }) => ({
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx, Fragment: 'Fragment' };
      if (name === 'antd') return { Alert: 'Alert', Button: 'Button', Input: Object.assign('Input', { TextArea: 'TextArea', Search: 'Search' }), Modal: 'Modal', Select: 'Select', Table: 'Table' };
      if (name === '../api/client') return {
        adminSession: { epoch: () => epoch },
        apiGet: async () => ({ items: [{ id: '1', refund_no: 'R1', refund_cents: 100, can_approve: true, can_reject: false, can_retry: false }], total: 1 }),
        apiPost: async (path) => { posts.push(path); return {}; },
      };
      if (name === '../api/errorMessage') return { isAbortError: () => false };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return { DEFAULT_PAGE_SIZE: 20, TABLE_PAGINATION: {} };
      if (name === './orders/presentation') return { refundRecordStatuses: { pending: '待处理' }, refundRecordStatusLabel: (value) => value };
      throw Error(name);
    },
  }));
  page.render();
  const column = page.find((node) => node.type === 'Table').props.columns.find((item) => item.title === '操作');
  const action = column.render(null, { id: '1', refund_no: 'R1', refund_cents: 100, can_approve: true, can_reject: false, can_retry: false });
  const button = Array.isArray(action.props.children) ? action.props.children.find(Boolean) : action;
  button.props.onClick();
  page.render();
  const modal = page.find((node) => node.type === 'Modal');
  page.find((node) => node.type === 'TextArea').props.onChange({ target: { value: '同意退款' } });
  page.render();
  epoch = 'epoch-b';
  await page.find((node) => node.type === 'Modal').props.onOk();
  page.render();
  assert.deepEqual(posts, []);
  const alert = page.find((node) => node.type === 'Alert' && node.props.type === 'error');
  assert.match(alert.props.message, /登录账号已变化/);
});

test('审计操作人搜索防抖并回到第一页，取消的响应不覆盖新结果', async () => {
  const code = await compile('../src/pages/AuditLogs.tsx');
  const timers = [];
  const requests = [];
  let release;
  const page = renderPage(code, ({ react, jsx }) => ({
    globals: {
      window: {
        setTimeout(fn) { const id = timers.push({ fn, fired: false }) - 1; return id; },
        clearTimeout(id) { if (timers[id]) timers[id].fired = true; },
      },
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'antd') return {
        Table: 'Table', Typography: { Text: 'Text', Paragraph: 'Paragraph' }, Tag: 'Tag', Space: 'Space', Button: 'Button',
        Input: 'Input', Select: 'Select', DatePicker: { RangePicker: 'RangePicker' }, Drawer: 'Drawer', Descriptions: 'Descriptions',
      };
      if (name === '@ant-design/icons') return {};
      if (name === '../api/client') return {
        apiGet: (path) => {
          requests.push(path);
          return new Promise((resolve) => { release = resolve; });
        },
      };
      if (name === '../api/errorMessage') return { isAbortError: (cause) => cause?.name === 'AbortError' || cause?.code === 'ERR_CANCELED' };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return { DEFAULT_PAGE_SIZE: 20, TABLE_PAGINATION: {} };
      throw Error(name);
    },
  }));
  const input = page.find((node) => node.type === 'Input');
  const modules = page.find((node) => node.type === 'Select').props;
  for (const code of ['vendor', 'announcement', 'feedback']) {
    assert.ok(modules.options.some((option) => option.value === code));
    modules.onChange(code);
    page.render();
    assert.equal(new URLSearchParams(requests.at(-1).split('?')[1]).get('module'), code);
  }
  const beforeActor = requests.length;
  input.props.onChange({ target: { value: '张' } });
  page.render();
  input.props.onChange({ target: { value: '张三' } });
  page.render();
  assert.equal(requests.slice(beforeActor).some((path) => String(path).includes('actor=')), false);
  timers.filter((timer) => !timer.fired).forEach((timer) => timer.fn());
  page.render();
  assert.equal(requests.at(-1).includes('actor='), true);
  assert.match(requests.at(-1), /page=1/);
  const stale = release;
  const table = page.find((node) => node.type === 'Table');
  table.props.pagination.onChange(3, 20);
  page.render();
  stale({ items: [{ id: 1, actor_name: '过期', created_at: '2026-01-01T00:00:00Z' }], total: 1 });
  await new Promise((resolve) => setImmediate(resolve));
  page.render();
  const rows = page.find((node) => node.type === 'Table').props.dataSource;
  assert.equal(rows.some((row) => row.actor_name === '过期'), false);
  const day = (await import('dayjs')).default('2026-08-31');
  page.find((node) => node.type === 'RangePicker').props.onChange([day, day]);
  page.render();
  const query = new URLSearchParams(requests.at(-1).split('?')[1]);
  assert.equal(query.get('from'), day.startOf('day').toISOString());
  assert.equal(query.get('to'), day.endOf('day').toISOString());
});

test('在线卡保存失败显示在弹窗内，连点只发一次请求', async () => {
  const code = await compile('../src/pages/OnlineCards.tsx');
  let posts = 0;
  let epoch = 'epoch-a';
  const page = renderPage(code, ({ react, jsx }) => ({
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx, Fragment: 'Fragment' };
      if (name === 'antd') return {
        Alert: 'Alert', App: { useApp: () => ({ message: { success() {}, error() {} } }) }, Button: 'Button', Form: Object.assign(() => {}, {
          Item: 'Form.Item',
          useForm: () => [{ resetFields() {}, setFieldsValue() {}, async validateFields() { return { card_no: 'C1', user_id: '1', reason: '核对' }; } }],
        }),
        Input: Object.assign('Input', { TextArea: 'TextArea', Search: 'Search' }), Modal: 'Modal', Select: 'Select', Space: 'Space', Table: 'Table', Tag: 'Tag',
        message: { success() {}, warning() {} },
      };
      if (name === '../api/client') return {
        adminSession: { epoch: () => epoch },
        apiGet: async () => ({ items: [], total: 0, permissions: ['online_card.manage'] }),
        apiPost: async () => { posts += 1; throw Object.assign(new Error('卡号已绑定'), { response: { status: 409 } }); },
      };
      if (name === '../api/onlineCards') return {
        listOnlineCards: async () => ({ items: [], total: 0, permissions: ['online_card.manage'] }),
        bindOnlineCard: async () => { posts += 1; throw Object.assign(new Error('卡号已绑定'), { response: { status: 409 } }); },
        updateOnlineCardStatus: async () => { posts += 1; throw Object.assign(new Error('卡号已绑定'), { response: { status: 409 } }); },
      };
      if (name === '../api/errorMessage') return errorMessageStub;
      if (name === '../utils/chargeUserID') return { isChargeUserID: () => true };
      if (name === '../utils/tablePagination') return {
        TABLE_PAGINATION: {},
        useTablePagination: () => ({ pagination: { page: 1, page_size: 10 }, tablePagination: {}, setPagination: () => {} }),
      };
      throw Error(name);
    },
  }));
  await new Promise((resolve) => setImmediate(resolve));
  page.render();
  const open = page.find((node) => node.type === 'Button' && node.props.type === 'primary');
  open.props.onClick();
  page.render();
  const modal = page.find((node) => node.type === 'Modal');
  modal.props.onOk();
  modal.props.onOk();
  await new Promise((resolve) => setImmediate(resolve));
  page.render();
  assert.equal(posts, 1);
  const alert = page.find((node) => node.type === 'Alert' && node.props.type === 'error');
  assert.equal(alert.props.message, '卡号已绑定');
  const modalAfter = page.find((node) => node.type === 'Modal');
  const inside = JSON.stringify(modalAfter.props.children);
  assert.match(inside, /卡号已绑定/);
});

test('无令牌时进入登录页，Outlet 使用会话代际作为 key', async () => {
  const appCode = await compile('../src/App.tsx');
  const layoutCode = await compile('../src/layouts/MainLayout.tsx');
  let token = '';
  let epoch = null;
  const navigated = [];
  const app = renderPage(appCode, ({ react, jsx }) => ({
    globals: {
      localStorage: { getItem: (key) => key === ADMIN_TOKEN_KEY ? token : null },
      window: { addEventListener() {}, removeEventListener() {} },
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'antd') return { Button: 'Button', Result: 'Result', Spin: 'Spin' };
      if (name === 'react-router-dom') return {
        useLocation: () => ({ pathname: '/billing' }),
        useNavigate: () => () => {},
        Routes: 'Routes', Route: 'Route', Navigate: 'Navigate',
      };
      if (name === './api/session') return sessionStub;
      if (name === './context/AdminSessionContext') return {
        AdminSessionProvider: 'AdminSessionProvider',
        useAdminSession: () => ({
          token,
          profile: null,
          permissions: permissions.current,
          sessionEpoch: epoch,
          hasPermission: (req) => permissionModule.holdsPermission(permissions.current, req),
        }),
      };
      if (name === './utils/adminPermissions') return permissionModule;
      if (name === './context/AdminViewportContext') return { AdminViewportProvider: 'AdminViewportProvider', useAdminViewport: () => ({ mode: 'auto', isMobileMedia: false, isMobileView: false, setMode: () => {} }) };
      if (name === './routes/navConfig') return navConfigStub;
      if (name.startsWith('./')) return { default: () => null };
      throw Error(name);
    },
  }));
  const route = app.find((node) => node.props?.path === '/');
  const auth = route.props.element.type(route.props.element.props);
  assert.equal(auth.type, 'Navigate');
  assert.equal(auth.props.to, '/login');

  const layout = renderPage(layoutCode, ({ react, jsx }) => ({
    globals: {
      localStorage: { getItem: (key) => key === ADMIN_TOKEN_KEY ? token : key === ADMIN_PROFILE_KEY ? JSON.stringify({ permissions: ['dashboard.read'] }) : epoch },
      window: { addEventListener() {}, removeEventListener() {} },
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'react-router-dom') return {
        useNavigate: () => (path) => navigated.push(path),
        useLocation: () => ({ pathname: '/' }),
        Outlet: 'Outlet',
      };
      if (name === 'antd') return {
        Layout: Object.assign('Layout', { Header: 'Header', Sider: 'Sider', Content: 'Content' }),
        Menu: 'Menu', Avatar: 'Avatar', Button: 'Button', Dropdown: 'Dropdown', Drawer: 'Drawer',
        Typography: Object.assign('Typography', { Text: 'Text', Title: 'Title' }),
      };
      if (name === '@ant-design/icons') return new Proxy({}, { get: () => 'Icon' });
      if (name === '../api/client') return { apiGet: async () => ({}), apiPost: async () => ({}), adminSession: { epoch: () => epoch, syncProfile: async () => false } };
      if (name === '../api/session') return sessionStub;
      if (name === '../context/AdminSessionContext') return {
        useAdminSession: () => ({
          token,
          profile: { permissions: [...permissions.current] },
          permissions: permissions.current,
          sessionEpoch: epoch,
          hasPermission: (req) => permissionModule.holdsPermission(permissions.current, req),
        }),
      };
      if (name === '../context/AdminViewportContext') return { useAdminViewport: () => ({ mode: 'auto', isMobileMedia: false, isMobileView: false, setMode: () => {} }) };
      if (name === '../routes/navIcons') return { linkIcons: {}, sectionIcons: {} };
      if (name === '../mobile/layout/MobileLayout') return { default: 'MobileLayout' };
      if (name === '../routes/navConfig') return navConfigStub;
      if (name === '../components/ErrorBoundary') return { ErrorBoundary: ({ children }) => children };
      if (name === '../components/ThemeToggle') return { ThemeToggle: 'ThemeToggle' };
      if (name === '../utils/adminPermissions') return permissionModule;
      throw Error(name);
    },
  }));
  navigated.length = 0;
  token = 'token';
  epoch = 'epoch-1';
  permissions.current = new Set(['dashboard.read']);
  layout.render();
  const desktop = layout.find((node) => typeof node.type === 'function');
  const tree = desktop ? desktop.type(desktop.props) : layout.tree;
  const outlet = (() => {
    const walk = (node) => {
      if (!node || typeof node !== 'object') return null;
      if (Array.isArray(node)) {
        for (const item of node) { const r = walk(item); if (r) return r; }
        return null;
      }
      if (node.type === 'Outlet') return node;
      return walk(node.props?.children);
    };
    return walk(tree);
  })();
  assert.equal(outlet.key ?? outlet.props?.key, 'epoch-1');
  token = '';
  epoch = null;
  layout.render();
  assert.deepEqual(navigated, ['/login']);
});

test('设备编辑监听其他标签页的 storage 并关闭过期会话', async () => {
  const code = await compile('../src/pages/DeviceEdit.tsx');
  const listeners = {};
  let epoch = 'epoch-a';
  let closed = 0;
  renderPage(code, ({ react, jsx }) => ({
    globals: {
      window: {
        addEventListener(name, fn) { (listeners[name] ||= []).push(fn); },
        removeEventListener() {},
      },
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'react/jsx-runtime') return { jsx, jsxs: jsx };
      if (name === 'antd') return {
        Alert: 'Alert', App: { useApp: () => ({ message: { success() {}, error() {} } }) }, Button: 'Button', DatePicker: 'DatePicker', Descriptions: 'Descriptions',
        Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [{ resetFields() {}, setFieldsValue() {}, async validateFields() { return { tags: [] }; } }] }),
        Input: 'Input', Modal: 'Modal', Select: 'Select', Spin: 'Spin', message: { success() {} },
      };
      if (name === 'axios') return { isAxiosError: () => false };
      if (name === 'dayjs') return () => ({ isValid: () => true });
      if (name === '../api/client') return { adminSession: { epoch: () => epoch }, apiGet: () => new Promise(() => {}), apiPut: async () => ({}) };
      if (name === '../api/session') return sessionStub;
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      throw Error(name);
    },
  }), { deviceID: 'D1', onClose: () => { closed += 1; }, onComplete() {} });
  assert.equal(listeners.storage?.length, 1);
  assert.equal(listeners[ADMIN_SESSION_EVENT]?.length, 1);
  listeners.storage[0]();
  assert.equal(closed, 0);
  epoch = 'epoch-b';
  listeners.storage[0]();
  assert.equal(closed, 1);
});
