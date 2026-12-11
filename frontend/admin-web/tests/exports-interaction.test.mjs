import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import { build } from 'vite';
import dayjs from 'dayjs';

import { ADMIN_PROFILE_KEY, ADMIN_TOKEN_KEY } from '../src/api/session.ts';

const [{ output: [{ code: compiled }] }] = await build({
  configFile: false,
  logLevel: 'silent',
  build: {
    write: false,
    minify: false,
    lib: { entry: fileURLToPath(new URL('../src/pages/Exports.tsx', import.meta.url)), formats: ['cjs'] },
    rolldownOptions: { external: () => true, output: { exports: 'named' } },
  },
});
// 执行真实表单 validator 和 create 事件，轻量 JSX 宿主不复制导出提交逻辑。
function harness(values, options = {}) {
  let cursor = 0, tree, markSaved = () => {};
  const saved = new Promise(resolve => { markSaved = resolve; });
  const hooks = [], effects = [], requests = [], downloads = [], errors = [];
  const react = {
    useState(initial) { const i = cursor++; hooks[i] ??= { value: initial }; return [hooks[i].value, value => { hooks[i].value = value; }]; },
    useRef(initial) { const i = cursor++; return hooks[i] ??= { current: initial }; },
    useCallback(fn) { return fn; },
    useEffect(fn) { cursor++; effects.push(fn); },
  };
  const form = { async validateFields() {
    if (values.resource === 'bills') {
      const field = find('Form.Item', props => props.name === 'period');
      assert.ok(field, '账单日期输入必须出现在实际表单');
      try { await field.props.rules.find(rule => rule.validator).validator(null, values.period); }
      catch { throw { errorFields: [{ name: 'period' }] }; }
    }
    return values;
  }, setFieldsValue(fields) { Object.assign(values, fields); }, resetFields() {} };
  const components = {
    Alert: 'Alert', Button: 'Button', Modal: 'Modal', Select: 'Select', Space: 'Space', Table: 'Table', Tag: 'Tag',
    App: { useApp: () => ({ message: { success() {}, warning() {}, error(text) { errors.push(String(text)); markSaved(); } } }) },
    Form: Object.assign(() => {}, { Item: 'Form.Item', useForm: () => [form], useWatch: () => values.resource }),
    DatePicker: { RangePicker: 'RangePicker' }, Typography: { Text: 'Text', Paragraph: 'Paragraph' },
  };
  const module = { exports: {} };
  vm.runInNewContext(compiled, {
    module, exports: module.exports, AbortController, crypto: { randomUUID: () => options.uuid?.() ?? '11111111-1111-4111-8111-111111111111' },
    localStorage: { getItem: key => {
      if (key === ADMIN_TOKEN_KEY) throw new Error('下载不得读取令牌');
      if (key === ADMIN_PROFILE_KEY) return JSON.stringify({ permissions: options.permissions ?? ['export.create'] });
      return null;
    } },
    URL: { createObjectURL: () => 'blob:export', revokeObjectURL() {} },
    document: {
      body: { appendChild(node) { downloads.push(node); markSaved(); } },
      createElement: () => ({ click() {}, remove() {} }),
    },
    setTimeout(fn) { fn(); },
    require(name) {
      if (name === 'react') return react;
      if (name === 'antd') return components;
      if (name === '@ant-design/icons') return {};
      if (name === 'react/jsx-runtime') return { jsx: (type, props) => ({ type, props }), jsxs: (type, props) => ({ type, props }) };
      if (name === '../api/client') return {
        apiGet: async path => {
          options.gets?.push(path);
          if (path.endsWith('/resources') && options.resourceError) throw new Error('加载失败');
          return path.endsWith('/resources')
            ? { items: ['bills', 'devices'], formats: ['csv', 'xlsx'], max_rows: 100 }
            : { items: options.rows || [], total: options.rows?.length || 0 };
        },
        apiPost: async (path, body) => { requests.push({ path, body }); if (options.failFirst && requests.length === 1) throw new Error('网络中断'); return { status: 'completed', row_count: 1 }; },
        apiDownloadBlob: async path => {
          requests.push({ path, body: null });
          return { blob: { kind: 'file' }, filename: options.filename ?? null };
        },
      };
      if (name === '../api/session') return { ADMIN_PROFILE_KEY };
      if (name === '../context/AdminSessionContext') return {
        useAdminSession: () => {
          const perms = options.permissions ?? ['export.create'];
          const set = new Set(perms);
          return {
            token: null,
            profile: { permissions: perms },
            permissions: set,
            sessionEpoch: null,
            hasPermission: (req) => (typeof req === 'string' ? set.has(req) : req.some((c) => set.has(c))),
          };
        },
      };
      if (name === '../api/errorMessage') return {
        isAbortError: () => false,
        isFormValidationError: (cause) => Boolean(cause && typeof cause === 'object' && 'errorFields' in cause),
        errorText: (cause, fallback) => (cause instanceof Error && cause.message ? cause.message : fallback),
      };
      if (name === '../components/ExportIdRangeFields') return { ExportIdRangeFields: 'ExportIdRangeFields' };
      if (name === '../utils/time') return { formatTime: value => value };
      if (name === '../components/LoadError') return { LoadError: 'LoadError' };
      if (name === '../utils/tablePagination') return { useTablePagination: () => ({ pagination: { page: 1, page_size: 20 }, tablePagination: {} }) };
      throw Error(name);
    },
  });
  function render() { cursor = 0; tree = module.exports.default(); effects.splice(0).forEach(fn => fn()); }
  function find(type, match = () => true) {
    function walk(node) {
      if (!node || typeof node !== 'object') return null;
      if (Array.isArray(node)) return node.map(walk).find(Boolean);
      if (node.type === type && match(node.props)) return node;
      if (typeof node.type === 'function' && node.type !== components.Form) return walk(node.type(node.props));
      return walk(node.props?.children);
    }
    return walk(tree);
  }
  render();
  return { render, find, requests, downloads, errors, saved, async submit() { await find('Modal').props.onOk(); } };
}
for (const [from, to] of [['2026-10-01', '2026-10-01'], ['2026-10-01', '2026-10-31']]) {
  test(`账单 ${from} 至 ${to} 提交准确日期`, async () => {
    const f = harness({ resource: 'bills', period: [dayjs(from), dayjs(to)] }); await f.submit();
    assert.equal(f.requests.length, 1);
    assert.deepEqual(JSON.parse(JSON.stringify(f.requests[0].body.filter)), { from, to });
  });
}
for (const period of [undefined, [dayjs('2026-10-01')], [null, dayjs('2026-10-01')], [dayjs('2026-10-01'), dayjs('2026-11-01')], [dayjs('2026-10-02'), dayjs('2026-10-01')]]) {
  test(`无效账单日期不发送导出请求 ${period?.map(value => value?.format('YYYY-MM-DD') || 'missing').join('/') || 'missing'}`, async () => {
    const f = harness({ resource: 'bills', period }); await f.submit(); assert.equal(f.requests.length, 0);
  });
}
test('导出响应丢失后，同一表单重试复用请求号', async () => {
  let generated = 0;
  const f = harness({ resource: 'devices' }, { failFirst: true, uuid: () => String(++generated) });
  await f.submit();
  f.render();
  await f.submit();
  assert.equal(f.requests.length, 2);
  assert.equal(f.requests[0].body.request_id, f.requests[1].body.request_id);
  assert.equal(generated, 1);
});

test('从账单切到设备导出，不提交旧日期筛选', async () => {
  const values = { resource: 'bills', period: [dayjs('2026-10-01'), dayjs('2026-10-31')] }, f = harness(values);
  values.resource = 'devices'; f.render(); await f.submit();
  assert.equal(f.requests.length, 1); assert.equal(f.requests[0].body.resource, 'devices');
  assert.equal(f.requests[0].body.format, 'csv');
  assert.deepEqual(JSON.parse(JSON.stringify(f.requests[0].body.filter)), {});
});
test('从订单切到设备时清除两个记录 ID 边界', async () => {
  const values = { resource: 'orders', min_id: '20', max_id: '30' };
  const f = harness(values);
  values.resource = 'devices';
  f.find('Form.Item', props => props.name === 'resource').props.children.props.onChange('devices');
  f.render();
  await f.submit();
  assert.equal(f.requests[0].body.resource, 'devices');
  assert.deepEqual(JSON.parse(JSON.stringify(f.requests[0].body.filter)), {});
});

test('非账单资源提交完整的十进制记录编号', async () => {
  const f = harness({ resource: 'orders', min_id: '9007199254740993', max_id: '9007199254790992' });
  await f.submit();
  assert.deepEqual(JSON.parse(JSON.stringify(f.requests[0].body.filter)), {
    min_id: '9007199254740993', max_id: '9007199254790992',
  });
});

test('创建 xlsx 成功后关闭弹窗并提交格式', async () => {
  const f = harness({ resource: 'devices', format: 'xlsx' });
  f.find('Button', props => props.type === 'primary').props.onClick();
  f.render();
  assert.equal(f.find('Modal').props.open, true);
  const format = f.find('Form.Item', props => props.name === 'format');
  assert.equal(JSON.stringify(format.props.children.props.options.map(option => option.value)), JSON.stringify(['csv', 'xlsx']));
  await f.submit();
  f.render();
  assert.equal(f.find('Modal').props.open, false);
  assert.equal(f.requests.length, 1);
  assert.equal(f.requests[0].body.format, 'xlsx');
  assert.deepEqual(JSON.parse(JSON.stringify(f.requests[0].body.filter)), {});
});
test('列表展示文件格式', () => {
  const f = harness({ resource: 'devices' });
  const column = f.find('Table').props.columns.find(item => item.title === '格式');
  assert.equal(column.dataIndex, 'file_format');
  assert.equal(column.render('xlsx'), 'XLSX');
  assert.equal(column.render('csv'), 'CSV');
  assert.equal(column.render(''), 'CSV');
});
for (const [filename, fileFormat, expected] of [
  ['EXP1.xlsx', 'csv', 'EXP1.xlsx'],
  [null, 'xlsx', 'EXPABC.xlsx'],
  [null, 'csv', 'EXPABC.csv'],
  [null, '', 'EXPABC.csv'],
]) {
  test(`下载文件名 ${filename || '无响应头'} / ${fileFormat || '空格式'}`, async () => {
    const row = { id: 7, task_no: 'EXPABC', file_format: fileFormat, status: 'completed' };
    const f = harness({ resource: 'devices' }, { filename });
    const action = f.find('Table').props.columns.find(item => item.title === '操作');
    const button = action.render(null, row);
    button.props.onClick();
    await f.saved;
    assert.deepEqual(f.errors, []);
    assert.equal(f.requests.at(-1).path, '/api/v1/admin/exports/7/download');
    assert.equal(f.downloads[0].download, expected);
  });
}
test('没有 export.create 时不请求资源清单', () => {
  const gets = [];
  harness({ resource: 'devices' }, { permissions: ['finance.read'], gets });
  assert.equal(gets.some(path => String(path).endsWith('/resources')), false);
  assert.equal(gets.some(path => String(path).includes('/exports?')), true);
});
test('持有 export.create 时才请求资源清单', () => {
  const gets = [];
  harness({ resource: 'devices' }, { permissions: ['finance.read', 'export.create'], gets });
  assert.equal(gets.some(path => String(path).endsWith('/resources')), true);
});

test('资源清单加载失败时显示可重试的读取错误', async () => {
  const f = harness({ resource: 'devices' }, { resourceError: true });
  await new Promise(resolve => setImmediate(resolve));
  f.render();
  assert.ok(f.find('LoadError', props => props.title === '导出资源读取失败'));
  assert.ok(!f.find('Alert', props => props.message === '当前账号没有任何导出权限'));
});
