import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EVENT } from '../src/api/session.ts';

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
  { id: 2, code: 'station.read', name: '查看站点', module: 'station', description: '' },
  { id: 4, code: 'station.update', name: '编辑站点', module: 'station', description: '允许编辑站点信息' },
  { id: 81, code: 'user.read', name: '查看充电用户', module: 'user', description: '含完整手机号' },
];

const ROLES_FIXTURE = [
  {
    id: 1,
    code: 'customer_admin',
    name: '客户管理员',
    description: '持有全部后台现役权限',
    is_builtin: true,
    active_code: 'customer_admin',
    permissions: ['station.read', 'station.update', 'user.read'],
    user_count: 2,
  },
  {
    id: 2,
    code: 'customer_ops',
    name: '运营',
    description: '负责日常运营',
    is_builtin: true,
    active_code: 'customer_ops',
    permissions: ['station.read', 'station.update'],
    user_count: 1,
  },
];

function flush() {
  return new Promise((resolve) => setImmediate(resolve));
}

function createHarness({
  actorRole = 'customer_admin',
  actorPermissions = ['admin_user.read', 'station.read', 'station.update'],
  roles = structuredClone(ROLES_FIXTURE),
  permissions = structuredClone(PERMISSIONS_FIXTURE),
  rolesError = null,
} = {}) {
  let cursor = 0;
  let tree;
  let currentEpoch = 'epoch-1';
  let currentAdmin = { role: actorRole, permissions: actorPermissions };
  const hooks = [];
  const effects = [];
  const listeners = new Map();
  const requests = [];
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

  const form = {
    resetFields() {
      for (const key of Object.keys(formStore)) delete formStore[key];
    },
    setFieldsValue(patch) {
      Object.assign(formStore, patch);
    },
  };

  const components = {
    Alert: 'Alert',
    Button: 'Button',
    Card: 'Card',
    Checkbox: 'Checkbox',
    Drawer: 'Drawer',
    Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [form] }),
    Input: Object.assign('Input', { TextArea: 'Input.TextArea' }),
    Space: 'Space',
    Table: 'Table',
    Tag: 'Tag',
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
    AbortController,
    window: windowObj,
    localStorage: {
      getItem: (key) => (key === ADMIN_PROFILE_KEY ? JSON.stringify(currentAdmin) : null),
    },
    require(name) {
      if (name === 'react') return react;
      if (name === 'antd') return components;
      if (name === '@ant-design/icons') return { ReloadOutlined: 'ReloadOutlined' };
      if (name === 'react/jsx-runtime') return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }), Fragment: 'Fragment' };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../api/errorMessage') return { isAbortError: () => false };
      if (name === '../context/AdminSessionContext') return {
        useAdminSession: () => ({
          token: 't',
          profile: currentAdmin,
          permissions: new Set(Array.isArray(currentAdmin?.permissions) ? currentAdmin.permissions : []),
          sessionEpoch: currentEpoch,
          hasPermission: (req) => {
            const set = new Set(Array.isArray(currentAdmin?.permissions) ? currentAdmin.permissions : []);
            return typeof req === 'string' ? set.has(req) : req.some((c) => set.has(c));
          },
        }),
      };
      if (name === '../api/session') return { ADMIN_PROFILE_KEY, ADMIN_SESSION_EVENT };
      if (name === '../api/client') {
        return {
          adminSession: {
            epoch: () => currentEpoch,
          },
          apiGet: async (path) => {
            requests.push({ method: 'GET', path });
            if (rolesError && path.endsWith('/roles')) throw new Error(rolesError);
            if (path.endsWith('/roles')) return { items: structuredClone(roles) };
            if (path.endsWith('/permissions')) return { items: structuredClone(permissions) };
            throw Error(`unexpected GET ${path}`);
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
      if (node.type === 'Button') items.push(node);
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
    tableRowActions,
    findDrawerButton,
    formStore,
    requests,
    PermissionGroupPicker,
    setEpoch(epoch, admin) {
      currentEpoch = epoch;
      if (admin) currentAdmin = admin;
      for (const fn of listeners.get(ADMIN_SESSION_EVENT) || []) fn();
    },
  };
}

test('静态只读角色页面：隐藏新建编辑删除按钮，展示静态模型提示并支持只读查看抽屉', async () => {
  const h = createHarness();
  await h.mount();

  assert.equal(h.requests.filter((r) => r.method !== 'GET').length, 0);
  assert.ok(h.find('Alert', (p) => String(p.message).includes('静态内置角色模型')));
  assert.equal(h.find('Button', (p) => p.children === '新建角色'), null);

  const actions = h.tableRowActions(ROLES_FIXTURE[1]);
  assert.equal(actions.some((n) => n.props.children === '编辑'), false);
  assert.equal(actions.some((n) => n.props.children === '删除'), false);
  const viewBtn = actions.find((n) => n.props.children === '查看权限');
  assert.ok(viewBtn);

  viewBtn.props.onClick();
  h.render();
  const drawer = h.find('Drawer');
  assert.equal(drawer.props.open, true);
  assert.equal(h.formStore.code, 'customer_ops');
  assert.equal(h.findDrawerButton('保存修改'), null);
  assert.ok(h.findDrawerButton('关闭'));

  const picker = h.find('Form.Item', (p) => p.name === 'permissions').props.children;
  assert.equal(picker.props.locked, true);
  const renderedPicker = picker.type({ ...picker.props, value: h.formStore.permissions });
  const checkboxes = h.findAll('Checkbox', () => true, renderedPicker);
  assert.ok(checkboxes.length > 0 && checkboxes.every((cb) => cb.props.disabled === true));
});

test('角色读取失败时展示 LoadError', async () => {
  const h = createHarness({ rolesError: '权限不足或服务异常' });
  await h.mount();
  const errNode = h.find('LoadError');
  assert.ok(errNode);
  assert.equal(errNode.props.detail, '权限不足或服务异常');
});

test('会话切换后立即关闭只读抽屉并清空数据', async () => {
  const h = createHarness();
  await h.mount();

  h.tableRowActions(ROLES_FIXTURE[0])[0].props.onClick();
  h.render();
  assert.equal(h.find('Drawer').props.open, true);

  h.setEpoch('epoch-2', { role: 'customer_ops', permissions: ['admin_user.read'] });
  h.render();
  assert.equal(h.find('Drawer').props.open, false);
});
