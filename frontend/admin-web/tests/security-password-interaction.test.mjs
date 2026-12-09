import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';
import { ADMIN_SESSION_EVENT } from '../src/api/session.ts';

const [{ output: [{ code: compiled }] }] = await build({
  configFile: false,
  logLevel: 'silent',
  build: {
    write: false,
    minify: false,
    lib: { entry: fileURLToPath(new URL('../src/pages/Security.tsx', import.meta.url)), formats: ['cjs'] },
    rolldownOptions: { external: () => true, output: { exports: 'named' } },
  },
});

function flush() {
  return new Promise((resolve) => setImmediate(resolve));
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

function createHarness({ postImpl, meResult = { admin_user_id: 1, username: 'admin', role: 'customer_admin', permissions: [], mfa_enabled: false } } = {}) {
  let cursor = 0;
  let tree;
  let currentEpoch = 'epoch-1';
  let formCount = 0;
  const hooks = [];
  const effects = [];
  const listeners = new Map();
  const requests = [];
  const clears = [];
  const navigations = [];
  const messages = { success: [], error: [] };

  const forms = [];
  function createFormController(formName) {
    const store = {};
    return {
      store,
      resetFields() {
        for (const key of Object.keys(store)) delete store[key];
      },
      setFieldsValue(patch) {
        Object.assign(store, patch);
      },
      getFieldValue(name) {
        return store[name];
      },
      async validateFields() {
        const formNode = find('Form', (p) => p.name === formName);
        const items = findAll('Form.Item', () => true, formNode);
        const errorFields = [];
        const values = {};
        for (const item of items) {
          const name = item.props?.name;
          if (!name) continue;
          const value = store[name];
          values[name] = value;
          for (const rawRule of item.props?.rules || []) {
            const rule = typeof rawRule === 'function' ? rawRule({ getFieldValue: (k) => store[k] }) : rawRule;
            if (rule.required && (value === undefined || value === null || value === '')) {
              errorFields.push({ name, errors: [rule.message || '必填'] });
              break;
            }
            if (rule.max && typeof value === 'string' && value.length > rule.max) {
              errorFields.push({ name, errors: [rule.message || '过长'] });
              break;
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
  }

  function findAll(type, match = () => true, root = tree) {
    const targetType = type === 'Form' ? components.Form : type;
    const out = [];
    function walk(node) {
      if (!node || typeof node !== 'object') return;
      if (Array.isArray(node)) { node.forEach(walk); return; }
      if (node.type === targetType && match(node.props || {})) out.push(node);
      walk(node.props?.children);
      if (node.props?.title && typeof node.props.title === 'object') walk(node.props.title);
    }
    walk(root);
    return out;
  }

  function find(type, match = () => true, root = tree) {
    return findAll(type, match, root)[0] ?? null;
  }

  const FormComponent = Object.assign(() => {}, {
    Item: 'Form.Item',
    useForm() {
      if (!forms[formCount]) {
        forms[formCount] = createFormController(formCount === 0 ? 'self_mfa_settings' : 'self_change_password');
      }
      return [forms[formCount++]];
    },
  });

  const components = {
    Alert: 'Alert',
    Button: 'Button',
    Card: 'Card',
    QRCode: 'QRCode',
    Space: 'Space',
    Spin: 'Spin',
    Tag: 'Tag',
    Input: Object.assign(() => {}, { Password: 'Input.Password' }),
    Typography: { Text: 'Text', Paragraph: 'Paragraph' },
    App: { useApp: () => ({ message: { success: (m) => messages.success.push(m), error: (m) => messages.error.push(m) } }) },
    Form: FormComponent,
  };

  const react = {
    useState(initial) {
      const i = cursor++;
      hooks[i] ??= { value: typeof initial === 'function' ? initial() : initial };
      return [hooks[i].value, (next) => {
        hooks[i].value = typeof next === 'function' ? next(hooks[i].value) : next;
      }];
    },
    useEffect(fn, deps) {
      const i = cursor++;
      const prev = hooks[i]?.deps;
      const changed = !hooks[i] || !Array.isArray(deps) || !prev
        || deps.length !== prev.length || deps.some((dep, idx) => !Object.is(dep, prev[idx]));
      hooks[i] = { deps };
      if (changed) effects.push(fn);
    },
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
    TextEncoder,
    require(name) {
      if (name === 'react') return react;
      if (name === 'antd') return components;
      if (name === 'axios') return { default: { isAxiosError: () => false }, isAxiosError: () => false };
      if (name === 'react-router-dom') return { useNavigate: () => (to, opts) => navigations.push({ to, opts }) };
      if (name === 'react/jsx-runtime') return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }), Fragment: 'Fragment' };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../api/session') return { ADMIN_SESSION_EVENT };
      if (name === '../api/client') {
        return {
          adminSession: {
            epoch: () => currentEpoch,
            clear: async (expected) => {
              clears.push(expected);
              return expected === currentEpoch;
            },
          },
          apiGet: async (path) => {
            requests.push({ method: 'GET', path });
            return structuredClone(meResult);
          },
          apiPost: async (path, body) => {
            requests.push({ method: 'POST', path, body: JSON.parse(JSON.stringify(body)) });
            return postImpl ? postImpl(path, body) : { changed: true, sessions_revoked: true };
          },
        };
      }
      throw Error(`unexpected import: ${name}`);
    },
  });

  const SecurityPage = module.exports.default;

  function render() {
    cursor = 0;
    formCount = 0;
    tree = SecurityPage();
    while (effects.length) effects.shift()();
  }

  async function mount() {
    render();
    await flush();
    render();
  }

  return {
    render,
    mount,
    find,
    findAll,
    get mfaForm() { return forms[0]; },
    get passwordForm() { return forms[1]; },
    requests,
    clears,
    navigations,
    messages,
    setEpoch(next) {
      currentEpoch = next;
      for (const fn of listeners.get(ADMIN_SESSION_EVENT) || []) fn();
    },
  };
}

test('前端校验拦截过短、超出 72 UTF-8 字节、与旧密码相同及两次不一致的输入', async () => {
  const h = createHarness();
  await h.mount();

  const passwordFormNode = () => h.find('Form', (p) => p.name === 'self_change_password');
  const submit = async () => {
    await passwordFormNode().props.onFinish();
    await flush();
    h.render();
  };

  // 1. 短密码（11 个字符 < 12）
  Object.assign(h.passwordForm.store, { old_password: 'old-password-1', new_password: 'short-12345', confirm_password: 'short-12345' });
  await submit();

  // 2. 25 个中文字符 = 25 chars 但 UTF-8 75 bytes > 72 bytes
  const tooManyBytes = '密'.repeat(25);
  Object.assign(h.passwordForm.store, { old_password: 'old-password-1', new_password: tooManyBytes, confirm_password: tooManyBytes });
  await submit();

  // 3. 与当前密码相同
  Object.assign(h.passwordForm.store, { old_password: 'same-password-123', new_password: 'same-password-123', confirm_password: 'same-password-123' });
  await submit();

  // 4. 确认新密码不一致
  Object.assign(h.passwordForm.store, { old_password: 'old-password-1', new_password: 'valid-new-password-1', confirm_password: 'valid-new-password-2' });
  await submit();

  assert.equal(h.requests.filter((r) => r.method === 'POST').length, 0);
  assert.equal(h.clears.length, 0);
  assert.equal(h.navigations.length, 0);
});

test('合法修改密码仅发送 old_password/new_password，成功后注销全部会话并跳转登录页', async () => {
  const h = createHarness();
  await h.mount();

  Object.assign(h.passwordForm.store, {
    old_password: 'current-secret-123',
    new_password: 'next-strong-secret-456',
    confirm_password: 'next-strong-secret-456',
  });

  await h.find('Form', (p) => p.name === 'self_change_password').props.onFinish();
  await flush();
  h.render();

  const postReq = h.requests.find((r) => r.method === 'POST');
  assert.ok(postReq);
  assert.equal(postReq.path, '/api/v1/admin/auth/change-password');
  assert.deepEqual(postReq.body, {
    old_password: 'current-secret-123',
    new_password: 'next-strong-secret-456',
  });
  assert.deepEqual(h.clears, ['epoch-1']);
  assert.deepEqual(JSON.parse(JSON.stringify(h.navigations)), [{ to: '/login', opts: { replace: true } }]);
  assert.match(h.messages.success.at(-1), /所有登录会话已失效/);
});

test('当前密码错误时显示错误提示并保留当前登录会话', async () => {
  const h = createHarness({
    postImpl: async () => { throw new Error('当前密码不正确'); },
  });
  await h.mount();

  Object.assign(h.passwordForm.store, {
    old_password: 'wrong-password-1',
    new_password: 'next-strong-secret-456',
    confirm_password: 'next-strong-secret-456',
  });

  await h.find('Form', (p) => p.name === 'self_change_password').props.onFinish();
  await flush();
  h.render();

  const alert = h.find('Alert', (p) => p.message === '修改密码未完成');
  assert.ok(alert);
  assert.equal(alert.props.description, '当前密码不正确');
  assert.equal(h.clears.length, 0);
  assert.equal(h.navigations.length, 0);
});

test('并发提交锁阻止重复修改密码及同时操作 MFA', async () => {
  const pending = deferred();
  const h = createHarness({ postImpl: () => pending.promise });
  await h.mount();

  Object.assign(h.passwordForm.store, {
    old_password: 'current-secret-123',
    new_password: 'next-strong-secret-456',
    confirm_password: 'next-strong-secret-456',
  });
  Object.assign(h.mfaForm.store, { password: 'current-secret-123' });

  const pwForm = h.find('Form', (p) => p.name === 'self_change_password');
  const mfaForm = h.find('Form', (p) => p.name === 'self_mfa_settings');

  const first = pwForm.props.onFinish();
  await flush();
  const second = pwForm.props.onFinish();
  const mfaAttempt = mfaForm.props.onFinish();
  await flush();

  assert.equal(h.requests.filter((r) => r.method === 'POST').length, 1);

  pending.resolve({ changed: true, sessions_revoked: true });
  await Promise.all([first, second, mfaAttempt]);
});

test('会话在改密请求期间切换后丢弃迟到响应，不误注销新账号', async () => {
  const pending = deferred();
  const h = createHarness({ postImpl: () => pending.promise });
  await h.mount();

  Object.assign(h.passwordForm.store, {
    old_password: 'current-secret-123',
    new_password: 'next-strong-secret-456',
    confirm_password: 'next-strong-secret-456',
  });

  const req = h.find('Form', (p) => p.name === 'self_change_password').props.onFinish();
  await flush();
  h.setEpoch('epoch-2');
  pending.resolve({ changed: true, sessions_revoked: true });
  await req;
  h.render();

  assert.equal(h.clears.length, 0);
  assert.equal(h.navigations.length, 0);
  assert.equal(h.find('LoadError').props.detail, '登录账号已变化，请重新打开账号安全页面');
});
