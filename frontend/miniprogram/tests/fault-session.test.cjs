const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const { createRequire } = require('node:module');
const { controllerPath, controllerSource } = require('./source.cjs');

function loadPage(app, wx = {}) {
  let page;
  const filename = controllerPath('pages/dev/fault.js');
  vm.runInNewContext(controllerSource(filename), {
    require: createRequire(filename),
    getApp: () => app,
    Page: value => { page = value; },
    wx,
    Promise,
  }, { filename });
  page.setData = (value, callback) => { Object.assign(page.data, value); callback?.(); };
  page._gone = false;
  return page;
}

function report(id, status = 'open') {
  return { id, status, created_at: '2026-01-01T00:00:00Z', description: '现象 ' + id };
}

function deferredApp() {
  const pending = [];
  const app = {
    globalData: { token: 'token' },
    _generation: 1,
    request: (method, url) => new Promise((resolve, reject) => pending.push({ method, url, resolve, reject })),
  };
  return { app, pending };
}

async function shownWith(app, pending, page, body) {
  const showing = page.onShow();
  pending[0].resolve(body);
  await showing;
}

test('未登录时 onShow 清空上一账号的报修且不再请求', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({});
  await shownWith(app, pending, page, { items: [report('11')], total: 1 });
  assert.equal(page.data.reports[0].report_id, '11');
  app.globalData.token = '';
  const again = page.onShow();
  assert.equal(again, undefined);
  assert.equal(page.data.reports.length, 0);
  assert.equal(page.data.needsLogin, true);
  assert.equal(page.data.notice, '');
  assert.equal(pending.length, 1);
});

test('换号后 onShow 先清空再展示新账号的报修', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({});
  await shownWith(app, pending, page, { items: [report('11')], total: 1 });
  page.setData({ notice: '报修已收到（11），可在下方查看处理进度。', expandedReport: '11', reportHistory: [{ eventText: '已提交报修' }] });
  app._generation++;
  app.globalData.token = 'other';
  const again = page.onShow();
  assert.equal(page.data.reports.length, 0);
  assert.equal(page.data.notice, '');
  assert.equal(page.data.expandedReport, '');
  assert.equal(page.data.reportHistory.length, 0);
  pending.at(-1).resolve({ items: [report('22', 'fixed')], total: 1 });
  await again;
  assert.deepEqual(Array.from(page.data.reports, item => item.report_id), ['22']);
  assert.equal(page.data.needsLogin, false);
});

test('同一会话回到页面时，新列表返回前保留已加载的报修', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({});
  await shownWith(app, pending, page, { items: [report('11')], total: 1 });
  const again = page.onShow();
  assert.equal(page.data.reports[0].report_id, '11');
  pending.at(-1).resolve({ items: [report('11'), report('12')], total: 2 });
  await again;
  assert.deepEqual(Array.from(page.data.reports, item => item.report_id), ['11', '12']);
});

test('页内登录换号后，新列表返回前不保留旧报修', async () => {
  const { app, pending } = deferredApp();
  app.login = async function () { this._generation++; this.globalData.token = 'new'; };
  const page = loadPage(app);
  page.onLoad({});
  await shownWith(app, pending, page, { items: [report('11')], total: 1 });
  const logging = page.login();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(page.data.reports.length, 0);
  pending.at(-1).resolve({ items: [report('22', 'fixed')], total: 1 });
  await logging;
  assert.deepEqual(Array.from(page.data.reports, item => item.report_id), ['22']);
  assert.equal(page.data.needsLogin, false);
});

test('报修在页面隐藏期间完成会释放提交按钮', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({ device_id: 'DEV_01' });
  await shownWith(app, pending, page, { items: [], total: 0 });
  page.onDescription({ detail: { value: '接口松动' } });
  const submit = page.submit();
  await Promise.resolve();
  assert.equal(page.data.submitting, true);
  page.onHide();
  pending.find(item => item.method === 'POST').resolve({ id: '8996759476100806145', status: 'open' });
  await submit;
  assert.equal(page.data.submitting, false);
  assert.equal(page.data.notice, '');
  const back = page.onShow();
  pending.filter(item => item.method === 'GET').at(-1).resolve({ items: [report('8996759476100806145')], total: 1 });
  await back;
  assert.equal(page.data.submitting, false);
  page.onDescription({ detail: { value: '再次提交' } });
  const again = page.submit();
  await Promise.resolve();
  assert.equal(pending.filter(item => item.method === 'POST').length, 2);
  pending.filter(item => item.method === 'POST').at(-1).reject(Error('停止'));
  await again;
  assert.equal(page.data.submitting, false);
});

test('返回页面时原报修请求未结束，不能重复提交', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({ device_id: 'DEV_01' });
  await shownWith(app, pending, page, { items: [], total: 0 });
  page.onDescription({ detail: { value: '接口松动' } });
  const submit = page.submit();
  await Promise.resolve();
  page.onHide();
  const back = page.onShow();
  assert.equal(page.data.submitting, true);
  pending.filter(item => item.method === 'GET').at(-1).resolve({ items: [], total: 0 });
  await back;
  page.onDescription({ detail: { value: '重复点击' } });
  await page.submit();
  assert.equal(pending.filter(item => item.method === 'POST').length, 1);
  pending.find(item => item.method === 'POST').reject(Error('响应丢失'));
  await submit;
  assert.equal(page.data.submitting, false);
});

test('旧会话的提交成功不会写入新账号的报修列表', async () => {
  const { app, pending } = deferredApp();
  const page = loadPage(app);
  page.onLoad({ device_id: 'DEV_01' });
  await shownWith(app, pending, page, { items: [report('11')], total: 1 });
  page.onDescription({ detail: { value: '松动' } });
  const submit = page.submit();
  await Promise.resolve();
  const post = pending.find(item => item.method === 'POST');
  page.onHide();
  app._generation++;
  app.globalData.token = 'other';
  const back = page.onShow();
  assert.equal(page.data.reports.length, 0);
  pending.filter(item => item.method === 'GET').at(-1).resolve({ items: [report('22', 'fixed')], total: 1 });
  await back;
  post.resolve({ id: '33', status: 'open' });
  await submit;
  assert.deepEqual(Array.from(page.data.reports, item => item.report_id), ['22']);
  assert.equal(page.data.notice, '');
  assert.equal(page.data.submitting, false);
});

test('报修扫码被拒绝时展示输入提示', async () => {
  const hint = '当前浏览器请使用下方二维码内容输入框，可输入设备编号或端口码。';
  const { app } = deferredApp();
  const page = loadPage(app, { scanCode: () => Promise.reject({ errMsg: hint, message: hint }) });
  page.onLoad({});
  await page.scanDevice();
  assert.equal(page.data.deviceError, hint);
  assert.equal(page.data.resolving, false);
  assert.equal(page.data.deviceId, '');
});
