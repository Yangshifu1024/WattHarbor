import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';

const [{ output: [{ code: compiled }] }] = await build({
  configFile: false,
  logLevel: 'silent',
  build: {
    write: false,
    minify: false,
    lib: { entry: fileURLToPath(new URL('../src/pages/Roles.tsx', import.meta.url)), formats: ['cjs'] },
    rolldownOptions: { external: () => true, output: { exports: 'named' } },
  },
});

const PERMISSIONS_FIXTURE = [
  { id: 1, code: 'station.read', name: '查看站点', module: 'station', description: '' },
  { id: 2, code: 'station.update', name: '编辑站点', module: 'station', description: '允许编辑站点信息' },
  { id: 3, code: 'role.create', name: '创建角色', module: 'role', description: '' },
  { id: 4, code: 'role.update', name: '编辑角色权限', module: 'role', description: '' },
  { id: 5, code: 'role.delete', name: '删除角色', module: 'role', description: '' },
  { id: 6, code: 'user.read', name: '查看充电用户', module: 'user', description: '含完整手机号' },
];

const ROLES_FIXTURE = [
  {
    id: 1,
    code: 'customer_admin',
    name: '客户管理员',
    description: null,
    is_builtin: true,
    active_code: 'customer_admin',
    permissions: ['station.read', 'station.update', 'role.create', 'role.update', 'role.delete', 'user.read'],
    user_count: 2,
  },
  {
    id: 2,
    code: 'ops_custom',
    name: '自定义运营',
    description: '只读站点和自定义维护',
    is_builtin: false,
    active_code: 'ops_custom',
    permissions: ['station.read', 'station.update'],
    user_count: 0,
  },
  {
    id: 3,
    code: 'ops_busy',
    name: '在用自定义角色',
    description: '有人使用中',
    is_builtin: false,
    active_code: 'ops_busy',
    permissions: ['station.read'],
    user_count: 3,
  },
];

function flush() {
  return new Promise((resolve) => setImmediate(resolve));
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function createHarness({
  actorRole = 'customer_admin',
  actorPermissions = ['admin_user.read', 'station.read', 'station.update', 'role.create', 'role.update', 'role.delete'],
  roles = structuredClone(ROLES_FIXTURE),
  permissions = structuredClone(PERMISSIONS_FIXTURE),
  rolesError = null,
  postImpl,
  putImpl,
  deleteImpl,
  syncProfileImpl,
} = {}) {
  let cursor = 0;
  let tree;
  let currentEpoch = 'epoch-1';
  let currentAdmin = { role: actorRole, permissions: actorPermissions };
  const hooks = [];
  const effects = [];
  const listeners = new Map();
  const requests = [];
  const messages = { success: [], error: [] };
  const formStore = {};

  function findAll(type, match = () => true, root = tree) {
    const out = [];
    function walk(node) {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.type === type && match(node.props || {})) out.push(node);
      if (typeof node.type === 'function' && node.type !== components.Form) {
        walk(node.type(node.props || {}));
      }
      walk(node.props?.children);
      if (node.props?.footer) walk(node.props.footer);
      if (node.props?.title && typeof node.props.title === 'object') walk(node.props.title);
    }
    walk(root);
    return out;
  }

  function find(type, match = () => true, root = tree) {
    return findAll(type, match, root)[0] ?? null;
  }

  function renderComponentNode(node) {
    if (!node || typeof node !== 'object') return node;
    if (typeof node.type === 'function') return node.type(node.props || {});
    return node;
  }

  const form = {
    resetFields() {
      for (const key of Object.keys(formStore)) delete formStore[key];
    },
    setFieldsValue(patch) {
      Object.assign(formStore, patch);
    },
    setFieldValue(name, value) {
      formStore[name] = value;
    },
    getFieldValue(name) {
      return formStore[name];
    },
    async validateFields() {
      const items = findAll('Form.Item');
      const errorFields = [];
      const values = {};
      for (const item of items) {
        const name = item.props?.name;
        if (!name) continue;
        const value = formStore[name];
        values[name] = value;
        for (const rawRule of item.props?.rules || []) {
          const rule = typeof rawRule === 'function' ? rawRule({ getFieldValue: form.getFieldValue }) : rawRule;
          if (rule.required) {
            const empty = value === undefined || value === null || value === ''
              || (Array.isArray(value) && value.length === 0);
            if (empty) {
              errorFields.push({ name, errors: [rule.message || '必填'] });
              break;
            }
          }
          if (rule.pattern && typeof value === 'string' && !rule.pattern.test(value)) {
            errorFields.push({ name, errors: [rule.message || '格式无效'] });
            break;
          }
          if (rule.validator) {
            try {
              await rule.validator(rule, value);
            } catch (err) {
              errorFields.push({ name, errors: [err instanceof Error ? err.message : String(err)] });
              break;
            }
          }
        }
      }
      if (errorFields.length) throw { errorFields };
      return values;
    },
  };

  const components = {
    Alert: 'Alert',
    App: { useApp: () => ({ message: { success: (m) => messages.success.push(m), error: (m) => messages.error.push(m) } }) },
    Button: 'Button',
    Card: 'Card',
    Checkbox: 'Checkbox',
    Drawer: 'Drawer',
    Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [form] }),
    Input: Object.assign('Input', { TextArea: 'Input.TextArea' }),
    Popconfirm: 'Popconfirm',
    Space: 'Space',
    Table: 'Table',
    Tag: 'Tag',
    Tooltip: 'Tooltip',
    Typography: { Text: 'Text', Paragraph: 'Paragraph' },
  };

  const react = {
    useState(initial) {
      const i = cursor++;
      hooks[i] ??= { value: typeof initial === 'function' ? initial() : initial };
      return [hooks[i].value, (next) => {
        hooks[i].value = typeof next === 'function' ? next(hooks[i].value) : next;
      }];
    },
    useCallback(fn) { return fn; },
    useMemo(fn) { return fn(); },
    useEffect(fn) { cursor++; effects.push(fn); },
    useRef(initial) {
      const i = cursor++;
      hooks[i] ??= { value: { current: initial } };
      return hooks[i].value;
    },
  };

  const windowObj = {
    addEventListener(type, fn) {
      const set = listeners.get(type) || new Set();
      set.add(fn);
      listeners.set(type, set);
    },
    removeEventListener(type, fn) {
      listeners.get(type)?.delete(fn);
    },
  };

  const module = { exports: {} };
  vm.runInNewContext(compiled, {
    module,
    exports: module.exports,
    window: windowObj,
    localStorage: {
      getItem: (key) => (key === 'cp_admin' ? JSON.stringify(currentAdmin) : null),
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'antd') return components;
      if (name === '@ant-design/icons') return { PlusOutlined: 'PlusOutlined', ReloadOutlined: 'ReloadOutlined' };
      if (name === 'react/jsx-runtime') return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }), Fragment: 'Fragment' };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../api/client') {
        return {
          adminSession: {
            epoch: () => currentEpoch,
            syncProfile: async (fn) => (syncProfileImpl ? syncProfileImpl(fn) : false),
          },
          apiGet: async (path) => {
            requests.push({ method: 'GET', path });
            if (rolesError && path.endsWith('/roles')) throw new Error(rolesError);
            if (path.endsWith('/roles')) return { items: structuredClone(roles) };
            if (path.endsWith('/permissions')) return { items: structuredClone(permissions) };
            throw Error(`unexpected GET ${path}`);
          },
          apiPost: async (path, body) => {
            requests.push({ method: 'POST', path, body: JSON.parse(JSON.stringify(body)) });
            return postImpl ? postImpl(path, body) : { id: 99 };
          },
          apiPut: async (path, body) => {
            requests.push({ method: 'PUT', path, body: JSON.parse(JSON.stringify(body)) });
            return putImpl ? putImpl(path, body) : { id: 2, permissions_locked: false };
          },
          apiDelete: async (path) => {
            requests.push({ method: 'DELETE', path });
            return deleteImpl ? deleteImpl(path) : { id: 2 };
          },
        };
      }
      throw Error(`unexpected import: ${name}`);
    },
  });

  const RolesPage = module.exports.default;
  const PermissionGroupPicker = module.exports.PermissionGroupPicker;

  function render() {
    cursor = 0;
    tree = RolesPage();
    while (effects.length) effects.shift()();
  }

  async function mount() {
    render();
    await flush();
    render();
  }

  function tableRowActions(row) {
    const table = find('Table');
    const opCol = table.props.columns.find((c) => c.title === '操作');
    const rendered = opCol.render(undefined, row);
    const items = [];
    function collect(node) {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(collect); return; }
      if (node.type === 'Button' || node.type === 'Popconfirm' || node.type === 'Tooltip') items.push(node);
      collect(node.props?.children);
    }
    collect(rendered);
    return items;
  }

  function findDrawerButton(label) {
    const drawer = find('Drawer');
    const btns = findAll('Button', (p) => p.children === label, drawer?.props?.footer);
    return btns[0] ?? null;
  }

  return {
    render,
    mount,
    find,
    findAll,
    renderComponentNode,
    tableRowActions,
    findDrawerButton,
    formStore,
    requests,
    messages,
    PermissionGroupPicker,
    setEpoch(epoch, admin) {
      currentEpoch = epoch;
      if (admin) currentAdmin = admin;
      for (const fn of listeners.get('cp-session') || []) fn();
    },
  };
}

test('只读管理员隐藏新建编辑删除，仅可打开只读查看抽屉', async () => {
  const h = createHarness({
    actorRole: 'customer_ops',
    actorPermissions: ['admin_user.read'],
  });
  await h.mount();

  assert.equal(h.find('Button', (p) => p.children === '新建角色'), null);
  const actions = h.tableRowActions(ROLES_FIXTURE[1]);
  assert.equal(actions.some((n) => n.type === 'Button' && n.props.children === '编辑'), false);
  assert.equal(actions.some((n) => n.type === 'Button' && n.props.children === '删除'), false);
  const viewBtn = actions.find((n) => n.type === 'Button' && n.props.children === '查看权限');
  assert.ok(viewBtn);

  viewBtn.props.onClick();
  h.render();
  const drawer = h.find('Drawer');
  assert.equal(drawer.props.open, true);
  assert.equal(h.findDrawerButton('保存修改'), null);
  assert.ok(h.findDrawerButton('关闭'));
});

test('模块权限选择器：全选仅授予已持有权限，未持有项不可新勾选', async () => {
  const h = createHarness({
    actorPermissions: ['admin_user.read', 'station.read', 'role.create'],
  });
  await h.mount();

  const createBtn = h.find('Button', (p) => p.children === '新建角色');
  createBtn.props.onClick();
  h.render();

  const pickerItem = h.find('Form.Item', (p) => p.name === 'permissions');
  const pickerEl = pickerItem.props.children;
  const renderedPicker = pickerEl.type({ ...pickerEl.props, value: h.formStore.permissions, onChange: (v) => { h.formStore.permissions = v; } });

  // 站点模块共有 station.read(持有) 和 station.update(未持有)
  const stationCard = h.findAll('Card', () => true, renderedPicker)[0];
  const groupSelectAll = h.find('Checkbox', () => true, stationCard.props.title);
  groupSelectAll.props.onChange({ target: { checked: true } });

  assert.deepEqual(JSON.parse(JSON.stringify(h.formStore.permissions)), ['station.read']);

  // 未持有且未选中的 user.read 复选框禁用
  const userCheckbox = h.find('Checkbox', (p) => {
    const texts = h.findAll('Text', () => true, p.children);
    return texts.some((t) => t.props.children === 'user.read');
  }, renderedPicker);
  assert.equal(userCheckbox.props.disabled, true);
});

test('新建角色校验编码格式、名称空白与权限非空，校验通过后提交 POST', async () => {
  const h = createHarness();
  await h.mount();

  h.find('Button', (p) => p.children === '新建角色').props.onClick();
  h.render();

  // 非法编码 + 空权限不发请求
  Object.assign(h.formStore, { code: 'InvalidCode', name: '  ', description: '', permissions: [] });
  await h.findDrawerButton('创建角色').props.onClick();
  await flush();
  assert.equal(h.requests.filter((r) => r.method === 'POST').length, 0);

  // 合法输入提交 POST，空说明转 null
  Object.assign(h.formStore, {
    code: 'ops_leader',
    name: ' 运营组长 ',
    description: '   ',
    permissions: ['station.read', 'station.update'],
  });
  await h.findDrawerButton('创建角色').props.onClick();
  await flush();
  h.render();

  const postReq = h.requests.find((r) => r.method === 'POST');
  assert.ok(postReq);
  assert.equal(postReq.path, '/api/v1/admin/roles');
  assert.deepEqual(postReq.body, {
    code: 'ops_leader',
    name: '运营组长',
    description: null,
    permissions: ['station.read', 'station.update'],
  });
  assert.equal(h.messages.success.at(-1), '角色已创建');
});

test('编辑自定义角色时 PUT 携带原 code 与新权限集合', async () => {
  const h = createHarness();
  await h.mount();

  const actions = h.tableRowActions(ROLES_FIXTURE[1]);
  actions.find((n) => n.type === 'Button' && n.props.children === '编辑').props.onClick();
  h.render();

  assert.equal(h.formStore.code, 'ops_custom');
  h.formStore.name = '自定义运营新名';
  h.formStore.description = '更新说明';
  h.formStore.permissions = ['station.read'];

  await h.findDrawerButton('保存修改').props.onClick();
  await flush();

  const putReq = h.requests.find((r) => r.method === 'PUT');
  assert.ok(putReq);
  assert.equal(putReq.path, '/api/v1/admin/roles/2');
  assert.deepEqual(putReq.body, {
    code: 'ops_custom',
    name: '自定义运营新名',
    description: '更新说明',
    permissions: ['station.read'],
  });
});

test('编辑内置角色时锁定权限勾选，且只发送操作者持有的有效权限子集', async () => {
  const h = createHarness({
    actorPermissions: ['admin_user.read', 'role.update', 'station.read'],
    putImpl: async () => ({ id: 1, permissions_locked: true }),
  });
  await h.mount();

  const actions = h.tableRowActions(ROLES_FIXTURE[0]);
  actions.find((n) => n.type === 'Button' && n.props.children === '编辑').props.onClick();
  h.render();

  assert.ok(h.find('Alert', (p) => String(p.message).includes('内置角色权限已锁定')));
  const picker = h.find('Form.Item', (p) => p.name === 'permissions').props.children;
  assert.equal(picker.props.locked, true);

  h.formStore.name = '客户主管理员';
  await h.findDrawerButton('保存修改').props.onClick();
  await flush();

  const putReq = h.requests.find((r) => r.method === 'PUT');
  assert.ok(putReq);
  assert.equal(putReq.path, '/api/v1/admin/roles/1');
  // ROLES_FIXTURE[0] 含 user.read 等操作者未持有的权限，前端只发送操作者持有交集 ['station.read', 'role.update']
  assert.deepEqual(putReq.body.permissions, ['station.read', 'role.update']);
  assert.equal(h.messages.success.at(-1), '角色名称与说明已更新（内置角色权限保持不变）');
});

test('删除保护：内置、当前自身与在用角色禁用删除；空闲自定义角色可执行删除', async () => {
  const h = createHarness({ actorRole: 'ops_custom' });
  await h.mount();

  // 内置角色禁用删除
  const builtinActions = h.tableRowActions(ROLES_FIXTURE[0]);
  const builtinDel = builtinActions.find((n) => n.type === 'Button' && n.props.children === '删除');
  assert.equal(builtinDel.props.disabled, true);
  assert.equal(builtinActions.some((n) => n.type === 'Popconfirm'), false);

  // 当前自己使用的角色禁用删除
  const selfActions = h.tableRowActions(ROLES_FIXTURE[1]);
  assert.equal(selfActions.find((n) => n.type === 'Button' && n.props.children === '删除').props.disabled, true);

  // user_count > 0 的角色禁用删除
  const busyActions = h.tableRowActions(ROLES_FIXTURE[2]);
  assert.equal(busyActions.find((n) => n.type === 'Button' && n.props.children === '删除').props.disabled, true);

  // 切换到其他角色作为当前角色后，ops_custom 允许删除
  const h2 = createHarness({ actorRole: 'customer_admin' });
  await h2.mount();
  const deletableActions = h2.tableRowActions(ROLES_FIXTURE[1]);
  const pop = deletableActions.find((n) => n.type === 'Popconfirm');
  assert.ok(pop);
  await pop.props.onConfirm();
  await flush();
  assert.ok(h2.requests.some((r) => r.method === 'DELETE' && r.path === '/api/v1/admin/roles/2'));
  assert.equal(h2.messages.success.at(-1), '角色已删除');
});

test('并发提交锁阻止重复 POST，且读取失败展示 LoadError', async () => {
  const pending = deferred();
  const h = createHarness({ postImpl: () => pending.promise });
  await h.mount();

  h.find('Button', (p) => p.children === '新建角色').props.onClick();
  h.render();
  Object.assign(h.formStore, { code: 'ops_second', name: '二号运营', permissions: ['station.read'] });

  const first = h.findDrawerButton('创建角色').props.onClick();
  await flush();
  const second = h.findDrawerButton('创建角色').props.onClick();
  await flush();
  assert.equal(h.requests.filter((r) => r.method === 'POST').length, 1);

  pending.resolve({ id: 100 });
  await first;
  await second;

  const hErr = createHarness({ rolesError: '权限不足或服务异常' });
  await hErr.mount();
  const errNode = hErr.find('LoadError');
  assert.ok(errNode);
  assert.equal(errNode.props.detail, '权限不足或服务异常');
});

test('会话切换后立即清理抽屉并忽略迟到保存响应', async () => {
  const pending = deferred();
  const h = createHarness({ postImpl: () => pending.promise });
  await h.mount();

  h.find('Button', (p) => p.children === '新建角色').props.onClick();
  h.render();
  Object.assign(h.formStore, { code: 'ops_stale', name: '过期提交', permissions: ['station.read'] });

  const req = h.findDrawerButton('创建角色').props.onClick();
  await flush();

  h.setEpoch('epoch-2', { role: 'customer_ops', permissions: ['admin_user.read'] });
  pending.resolve({ id: 101 });
  await req;
  h.render();

  assert.equal(h.find('Drawer').props.open, false);
  assert.equal(h.messages.success.length, 0);
});
