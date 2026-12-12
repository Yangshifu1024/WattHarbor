const { controllerPath, controllerSource } = require('./source.cjs');
const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const { createRequire } = require('node:module');

const { offerView, formatPayoutYuan } = require('../miniprogram/utils/scheme');
const { formatOrder } = require('../miniprogram/utils/order');
const { formatBill } = require('../miniprogram/utils/bill');

function page(relative, app, overrides = {}) {
  const filename = controllerPath(relative);
  let definition;
  const routes = [];
  vm.runInNewContext(
    controllerSource(filename),
    {
      getApp: () => app,
      Page: (p) => (definition = p),
      require: createRequire(filename),
      setTimeout: () => 1,
      clearTimeout() {},
      wx: {
        navigateTo: (options) => {
          routes.push(options.url);
          options.success?.();
        },
        reLaunch: (options) => {
          routes.push(options.url);
          options.success?.();
        },
        showModal: (options) => options.success?.({ confirm: true }),
        stopPullDownRefresh() {},
        ...overrides,
      },
    },
    { filename },
  );
  const p = { ...definition, data: structuredClone(definition.data) };
  p.setData = (patch) => Object.assign(p.data, patch);
  return { p, routes };
}

test('utils: 动态保费、冻结保额与仅抵扣充电费的分层结算展示', () => {
  assert.equal(formatPayoutYuan(200000), '¥2000');
  assert.equal(formatPayoutYuan(100000), '¥1000');
  assert.equal(formatPayoutYuan(1550), '¥15.50');

  const off = offerView({ id: 1, name: '2元套餐', mode: 'amount', price_cents: 200, max_minutes: 600, insurance_fee_cents: 20 });
  assert.equal(off.insurance_fee_cents, 20);
  assert.equal(off.insuranceFeeText, '¥0.20');

  const insured = formatOrder({
    business_status: 'completed',
    started_at: '2026-10-01T10:00:00Z',
    total_cents: 500,
    discount_cents: 500,
    insurance_fee_cents: 10,
    insurance_payout_cents: 200000,
    insurance_refund_status: 'none',
  });
  assert.equal(insured.totalText, '¥5.10');
  assert.equal(insured.discountText, '-¥5.00');
  assert.equal(insured.payableText, '¥0.10');
  assert.equal(insured.insurancePayoutText, '¥2000');

  const refunded = formatOrder({
    business_status: 'completed',
    started_at: '2026-10-01T10:00:00Z',
    total_cents: 500,
    discount_cents: 500,
    insurance_fee_cents: 10,
    insurance_payout_cents: 100000,
    insurance_refund_status: 'refunded',
  });
  assert.equal(refunded.insurancePayoutText, '¥1000');
  assert.equal(refunded.insuranceRefundLabel, '保费已退还');
  assert.equal(refunded.payableText, '¥0.00');
  assert.equal(formatOrder({
    business_status: 'failed', started_at: null, insurance_fee_cents: 10, insurance_refund_status: 'refunded',
  }).insuranceStatusText, '未生效（启动前失败已退）');

  const bill = formatBill({
    id: '22',
    total_cents: 510,
    electric_cents: 350,
    service_cents: 150,
    insurance_fee_cents: 10,
    discount_cents: 500,
    read: true,
    issued_at: '2026-10-01T10:10:00Z',
  });
  assert.equal(bill.totalText, '¥5.10');
  assert.equal(bill.discountText, '-¥5.00');
  assert.equal(bill.payableText, '¥0.10');
  assert.equal(bill.insuranceFeeText, '¥0.10');
  const refundedBill = formatBill({ ...bill, insurance_refund_status: 'refunded' });
  assert.equal(refundedBill.totalText, '¥5.10');
  assert.equal(refundedBill.payableText, '¥0.00');
  assert.equal(refundedBill.insuranceRefundLabel, '保费已退还');
});

test('scan-result: 3步切套餐保留取消勾选偏好，且 2012 刷新最新报价与保额', async () => {
  const quoteBodies = [];
  let payoutNow = 200000;
  const port = { port_id: 'DEV001:1', device_id: 'DEV001', port_no: 1, port_status: 'idle', device_status: 'enabled', online: true, available: true };
  const app = {
    _generation: 1,
    globalData: { token: 'tok' },
    request: async (_m, url, body) => {
      if (url.endsWith('/resolve')) return { kind: 'port', device_id: 'DEV001', device_status: 'enabled', port };
      if (url.endsWith('/balance')) return { available_cents: 1000, status: 'active' };
      if (url.endsWith('/offers')) {
        return {
          port_id: port.port_id,
          insurance: { enabled: true, payout_cents: payoutNow },
          items: [
            { id: 1, name: '套餐A', mode: 'amount', price_cents: 200, max_minutes: 480, insurance_fee_cents: 10 },
            { id: 2, name: '套餐B无险', mode: 'amount', price_cents: 300, max_minutes: 480, insurance_fee_cents: 0 },
            { id: 3, name: '套餐C', mode: 'amount', price_cents: 500, max_minutes: 600, insurance_fee_cents: 20 },
          ],
        };
      }
      if (url.endsWith('/coupon-quote')) {
        quoteBodies.push(body);
        const fee = body.offer_id === 1 ? 10 : body.offer_id === 3 ? 20 : 0;
        const total = body.offer_id === 1 ? 200 : body.offer_id === 3 ? 500 : 300;
        const ins = body.buy_insurance && fee > 0 ? fee : 0;
        return {
          offer_id: body.offer_id,
          total_cents: total,
          discount_cents: 0,
          payable_cents: total + ins,
          coupon_grant_id: 0,
          insurance_enabled: fee > 0,
          insurance_policy_enabled: true,
          buy_insurance: ins > 0,
          insurance_fee_cents: ins,
          insurance_payout_cents: ins > 0 ? payoutNow : 0,
          offer_insurance_fee_cents: fee,
          policy_payout_cents: payoutNow,
          items: [],
        };
      }
      if (url.endsWith('/start')) {
        payoutNow = 100000;
        const err = new Error('保障政策或报价已更新，请重新确认');
        err.status = 409;
        err.code = 2012;
        err.data = {
          offer_id: body.offer_id,
          total_cents: 500,
          discount_cents: 0,
          payable_cents: 520,
          coupon_grant_id: 0,
          insurance_enabled: true,
          buy_insurance: true,
          insurance_fee_cents: 20,
          insurance_payout_cents: 100000,
          offer_insurance_fee_cents: 20,
          policy_payout_cents: 100000,
          items: [],
        };
        throw err;
      }
      return {};
    },
  };

  const { p } = page('pages/scan-result/scan-result.js', app);
  p.onLoad({ code: 'DEV001:1' });
  await p.onShow();

  await p.selectOffer({ currentTarget: { dataset: { id: 1 } } });
  assert.equal(p.data.showInsuranceCard, true);
  assert.equal(p.data.buyInsurance, true);
  assert.equal(p.data.insurancePayoutText, '¥2000');

  await p.selectOffer({ currentTarget: { dataset: { id: 2 } } });
  assert.equal(p.data.payableText, '¥3.00');
  await p.selectOffer({ currentTarget: { dataset: { id: 1 } } });
  assert.equal(quoteBodies.at(-1).buy_insurance, true);
  assert.equal(p.data.payableText, '¥2.10');

  // 整卡点击取消 -> 切至 0 保费套餐 B -> 切回套餐 C，仍保持取消勾选
  await p.toggleInsurance({});
  assert.equal(p.data.buyInsurance, false);
  assert.equal(quoteBodies.at(-1).buy_insurance, false);
  await p.selectOffer({ currentTarget: { dataset: { id: 2 } } });
  assert.equal(p.data.showInsuranceCard, false);
  await p.selectOffer({ currentTarget: { dataset: { id: 3 } } });
  assert.equal(p.data.showInsuranceCard, true);
  assert.equal(p.data.buyInsurance, false);
  assert.equal(quoteBodies[quoteBodies.length - 1].buy_insurance, false);

  // 整卡再次点击勾选后触发下单 2012 冲突，刷新为 ¥1000 且解冻可重下单状态
  await p.toggleInsurance({});
  assert.equal(p.data.buyInsurance, true);
  assert.equal(quoteBodies.at(-1).buy_insurance, true);
  await p.pay();
  assert.equal(p.data.startAttempted, false);
  assert.equal(p.data.insurancePayoutText, '¥1000');
  assert.match(p.data.quoteError, /报价|政策|更新/);
});

test('charging & invoice/apply: 展示冻结保额及开票互斥提醒', async () => {
  const chargingApp = {
    _generation: 1,
    globalData: { token: 'tok' },
    request: async () => ({
      order_no: 'ORD1',
      device_id: 'DEV1',
      port_no: 1,
      business_status: 'charging',
      elapsed_seconds: 60,
      insurance_fee_cents: 10,
      insurance_payout_cents: 100000,
      poll_continue: false,
      display: {},
    }),
  };
  const { p: cp } = page('pages/charge/charging.js', chargingApp);
  cp.onLoad({ order_id: 'ORD1' });
  await cp.onShow();
  assert.equal(cp.data.snapshot.insuranceFeeText, '¥0.10');
  assert.equal(cp.data.snapshot.insurancePayoutText, '¥1000');

  const invoiceApp = {
    _generation: 1,
    globalData: { token: 'tok' },
    request: async (_m, url) => {
      if (url.includes('/history')) {
        return {
          items: [{ order_id: 1, order_no: 'ORD-INV', business_status: 'completed', payment_status: 'paid', total_cents: 500, discount_cents: 500, insurance_fee_cents: 10, insurance_refund_status: 'none' }],
          total: 1,
        };
      }
      return { order_id: 1, order_no: 'ORD-INV', business_status: 'completed', payment_status: 'paid', total_cents: 500, discount_cents: 500, insurance_fee_cents: 10, insurance_refund_status: 'none' };
    },
  };
  const { p: ip } = page('pages/invoice/apply.js', invoiceApp);
  await ip.onLoad({ order_no: 'ORD-INV' });
  assert.equal(ip.data.selected.amountText, '0.10');
  assert.equal(ip.data.selected.hasActiveInsurance, true);
});
