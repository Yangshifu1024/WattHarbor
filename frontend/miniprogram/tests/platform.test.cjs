const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { createRequire } = require('node:module');
const { miniprogramRoot, sessionSource } = require('./source.cjs');

const { resolveConfig } = require(path.join(miniprogramRoot, 'config.js'));

function createApp({ envVersion = 'develop', developmentLogin = false, wx: wxMock } = {}) {
  let app;
  const baseRequire = createRequire(path.join(miniprogramRoot, 'app.js'));
  const customRequire = (id) => {
    if (id === './config') {
      return {
        resolveConfig: () => ({ envVersion, apiBase: '/api/v1', developmentLogin }),
      };
    }
    return baseRequire(id);
  };
  vm.runInNewContext(sessionSource(), {
    wx: wxMock,
    require: customRequire,
    App: (value) => { app = value; },
    Promise,
    console,
  });
  return app;
}

function ok(data) {
  return { statusCode: 200, data: { code: 0, data } };
}
function httpError(statusCode, message) {
  return { statusCode, data: { code: 1001, message } };
}

test('config.js 按 envVersion 切换配置并在 release 强制禁用开发登录', () => {
  const devCfg = resolveConfig({ envVersion: 'develop', local: {} });
  assert.equal(devCfg.developmentLogin, true);
  assert.equal(devCfg.apiBase, 'http://127.0.0.1:8080/api/v1');

  const trialCfg = resolveConfig({ envVersion: 'trial', local: {} });
  assert.equal(trialCfg.developmentLogin, false);

  const releaseCfg = resolveConfig({
    envVersion: 'release',
    local: { apiBase: 'https://prod.example.com/api/v1/', developmentLogin: true },
  });
  assert.equal(releaseCfg.developmentLogin, false);
  assert.equal(releaseCfg.apiBase, 'https://prod.example.com/api/v1');
});

test('config.js 缺少 config.local.js 时不抛错，且支持本地覆盖', () => {
  const withoutLocal = resolveConfig({
    envVersion: 'develop',
    require: () => { throw new Error('MODULE_NOT_FOUND'); },
  });
  assert.equal(withoutLocal.apiBase, 'http://127.0.0.1:8080/api/v1');

  const withLocal = resolveConfig({
    envVersion: 'develop',
    require: () => ({ apiBase: 'http://10.0.0.2:8080/api/v1/', developmentLogin: false }),
  });
  assert.equal(withLocal.apiBase, 'http://10.0.0.2:8080/api/v1');
  assert.equal(withLocal.developmentLogin, false);
});

test('开发模拟支付在访问令牌过期后刷新并重试', async () => {
  const storage = new Map();
  const seen = [];
  const wxMock = {
    request(options) {
      seen.push({ url: options.url, authorization: options.header && options.header.Authorization, data: options.data });
      const body = options.url.endsWith('/user/auth/refresh')
        ? ok({ token: 'new-access', refresh_token: 'new-refresh' })
        : options.header && options.header.Authorization === 'Bearer old-access'
          ? httpError(401, 'expired')
          : ok({ confirmed: true });
      options.success?.(body);
    },
    showModal: (opts) => opts.success?.({ confirm: true }),
    getStorageSync: (key) => storage.get(key),
    setStorageSync: (key, value) => storage.set(key, value),
    removeStorageSync: (key) => storage.delete(key),
  };
  const app = createApp({ envVersion: 'develop', developmentLogin: true, wx: wxMock });
  app.saveSession({ token: 'old-access', refresh_token: 'old-refresh' });

  let result;
  await app.requestPayment({
    provider: 'simulation',
    merchantOrderNo: 'P10001',
    success: (value) => { result = value; },
    fail: (error) => { result = error; },
  });

  assert.equal(result.errMsg, 'requestPayment:ok');
  assert.equal(app.globalData.token, 'new-access');
  const confirms = seen.filter((item) => item.url.endsWith('/user/development/payments/confirm'));
  assert.equal(confirms.length, 2);
  assert.equal(confirms[0].authorization, 'Bearer old-access');
  assert.equal(confirms[0].data.merchant_order_no, 'P10001');
  assert.equal(confirms[1].authorization, 'Bearer new-access');
  assert.equal(confirms[1].data.merchant_order_no, 'P10001');
  assert.ok(seen.some((item) => item.url.endsWith('/user/auth/refresh')));
});

test('取消开发模拟支付时不请求确认接口', async () => {
  let calls = 0;
  const wxMock = {
    request() { calls++; },
    showModal: (opts) => opts.success?.({ confirm: false }),
    getStorageSync: () => '',
  };
  const app = createApp({ envVersion: 'develop', developmentLogin: true, wx: wxMock });
  let failed;
  await assert.rejects(
    app.requestPayment({ provider: 'simulation', merchantOrderNo: 'P1', fail: (error) => { failed = error; } }),
  );
  assert.match(failed.errMsg, /cancel/);
  assert.equal(calls, 0);
});

test('正式环境下拒绝开发模拟支付，并直接透传微信支付参数给 wx.requestPayment', async () => {
  let wxPayCalled = null;
  const wxMock = {
    requestPayment: (opts) => { wxPayCalled = opts; opts.success?.({ errMsg: 'requestPayment:ok' }); },
    getStorageSync: () => '',
  };
  const app = createApp({ envVersion: 'release', developmentLogin: false, wx: wxMock });

  await assert.rejects(
    app.requestPayment({ provider: 'simulation', merchantOrderNo: 'P2' }),
    (err) => /正式环境不支持/.test(err.errMsg),
  );

  const res = await app.requestPayment({
    timeStamp: '123', nonceStr: 'n', package: 'prepay_id=wx123', signType: 'RSA', paySign: 'sig',
  });
  assert.equal(res.errMsg, 'requestPayment:ok');
  assert.equal(wxPayCalled.package, 'prepay_id=wx123');
});

test('开发模拟支付业务失败把服务端消息交给 fail', async () => {
  const wxMock = {
    showModal: (opts) => opts.success?.({ confirm: true }),
    request: (opts) => opts.success?.(httpError(409, '订单已关闭')),
    getStorageSync: () => '',
  };
  const app = createApp({ envVersion: 'develop', developmentLogin: true, wx: wxMock });
  let failed;
  await assert.rejects(
    app.requestPayment({ provider: 'simulation', merchantOrderNo: 'P2', fail: (error) => { failed = error; } }),
  );
  assert.equal(failed.errMsg, '订单已关闭');
});
