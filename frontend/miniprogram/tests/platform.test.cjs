const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { stripTypeScriptTypes } = require('node:module');
const { sessionSource } = require('./source.cjs');

function loadPlatform({ env, taro, application }) {
  const filename = path.join(__dirname, '../src/runtime/platform.ts');
  let source = stripTypeScriptTypes(fs.readFileSync(filename, 'utf8'));
  source = source
    .replace(/import Taro from '@tarojs\/taro'\s*;?/, 'const Taro = __Taro;')
    .replace(/import \{ application \} from '\.\/session'\s*;?/, 'const application = __application;')
    .replace(/export const /g, 'const ');
  if (/\bimport\b|\bexport\b/.test(source)) throw new Error('platform 源码转换后仍有模块语法:\n' + source);
  source += '\n__exports = { wx, isH5, developmentLogin };\n';
  const sandbox = { __Taro: taro, __application: application, __exports: null, process: { env }, Promise, console };
  vm.runInNewContext(source, sandbox, { filename });
  return sandbox.__exports;
}

const h5Env = { TARO_ENV: 'h5', TARO_APP_LOGIN_MODE: '', TARO_APP_API_BASE: '/api/v1' };
const hint = '当前浏览器请使用下方二维码内容输入框，可输入设备编号或端口码。';

function ok(data) {
  return { statusCode: 200, data: { code: 0, data } };
}
function httpError(statusCode, message) {
  return { statusCode, data: { code: 1001, message } };
}

test('H5 scanCode 返回拒绝的 Promise，await 不会读到空结果', async () => {
  const { wx } = loadPlatform({ env: h5Env, taro: { scanCode: async () => ({ result: '不应使用' }) }, application: {} });
  let failed;
  const pending = wx.scanCode({ fail(error) { failed = error; }, complete() {} });
  await assert.rejects(pending, error => {
    assert.equal(error, failed);
    assert.equal(error.errMsg, hint);
    assert.equal(error.message, hint);
    return true;
  });
});

test('只使用回调的 H5 scanCode 不会留下未处理拒绝', async () => {
  const unhandled = [];
  const onUnhandled = error => unhandled.push(error);
  process.on('unhandledRejection', onUnhandled);
  try {
    const { wx } = loadPlatform({ env: h5Env, taro: {}, application: {} });
    const result = await new Promise((resolve, reject) => wx.scanCode({ success: resolve, fail: reject }));
    assert.fail('应当拒绝，实际得到 ' + JSON.stringify(result));
  } catch (error) {
    assert.equal(error.errMsg, hint);
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(unhandled, []);
  } finally {
    process.off('unhandledRejection', onUnhandled);
  }
});

test('微信端 scanCode 转给 Taro 并返回其 Promise', async () => {
  let received;
  const taro = { scanCode: options => { received = options; return Promise.resolve({ result: 'DEV:1' }); } };
  const { wx, isH5 } = loadPlatform({ env: { TARO_ENV: 'weapp', TARO_APP_LOGIN_MODE: '' }, taro, application: {} });
  assert.equal(isH5, false);
  const options = { onlyFromCamera: true };
  assert.equal((await wx.scanCode(options)).result, 'DEV:1');
  assert.equal(received, options);
});

test('开发模拟支付在访问令牌过期后刷新并重试', async () => {
  const storage = new Map();
  const seen = [];
  const taro = {
    request(options) {
      seen.push({ url: options.url, authorization: options.header && options.header.Authorization, data: options.data });
      const body = options.url.endsWith('/user/auth/refresh')
        ? ok({ token: 'new-access', refresh_token: 'new-refresh' })
        : options.header && options.header.Authorization === 'Bearer old-access'
          ? httpError(401, 'expired')
          : ok({ confirmed: true });
      options.success?.(body);
      return Promise.resolve(body);
    },
    showModal: async () => ({ confirm: true }),
    getStorageSync: key => storage.get(key),
    setStorageSync: (key, value) => storage.set(key, value),
    removeStorageSync: key => storage.delete(key),
  };
  let app;
  vm.runInNewContext(sessionSource(), { wx: taro, App: value => { app = value; }, Promise });
  app.saveSession({ token: 'old-access', refresh_token: 'old-refresh' });
  const { wx } = loadPlatform({ env: h5Env, taro, application: app });
  let result;
  await wx.requestPayment({
    provider: 'simulation',
    merchantOrderNo: 'P10001',
    success: value => { result = value; },
    fail: error => { result = error; },
  });
  assert.equal(result.errMsg, 'requestPayment:ok');
  assert.equal(app.globalData.token, 'new-access');
  const confirms = seen.filter(item => item.url.endsWith('/user/development/payments/confirm'));
  assert.equal(confirms.length, 2);
  assert.equal(confirms[0].authorization, 'Bearer old-access');
  assert.equal(confirms[0].data.merchant_order_no, 'P10001');
  assert.equal(confirms[1].authorization, 'Bearer new-access');
  assert.equal(confirms[1].data.merchant_order_no, 'P10001');
  assert.ok(seen.some(item => item.url.endsWith('/user/auth/refresh')));
});

test('取消开发模拟支付时不请求确认接口', async () => {
  let calls = 0;
  const taro = { request() { calls++; }, showModal: async () => ({ confirm: false }) };
  const { wx } = loadPlatform({ env: h5Env, taro, application: { request() { calls++; } } });
  let failed;
  await wx.requestPayment({ provider: 'simulation', merchantOrderNo: 'P1', fail: error => { failed = error; } });
  assert.match(failed.errMsg, /cancel/);
  assert.equal(calls, 0);
});

test('开发模拟支付业务失败把服务端消息交给 fail', async () => {
  const taro = { showModal: async () => ({ confirm: true }) };
  const application = { request: async () => { const error = new Error('订单已关闭'); error.status = 409; throw error; } };
  const { wx } = loadPlatform({ env: h5Env, taro, application });
  let failed;
  await wx.requestPayment({ provider: 'simulation', merchantOrderNo: 'P2', fail: error => { failed = error; } });
  assert.equal(failed.errMsg, '订单已关闭');
});
