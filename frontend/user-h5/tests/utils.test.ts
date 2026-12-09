import { describe, expect, it } from 'vitest';
import { formatBill } from '../src/utils/bill';
import { curveMaxGapMs, powerSegments } from '../src/utils/curve';
import { formatOrder } from '../src/utils/order';
import { newRequestId, paymentParams } from '../src/utils/payment';
import { findPaymentOrder } from '../src/utils/payment-order';
import { deviceView, normalizeCode, portView } from '../src/utils/scan';
import { confirmationLabel, offerView } from '../src/utils/scheme';
import { formatWalletTxn } from '../src/utils/wallet-txn';

describe('纯业务计算工具', () => {
  it('bill: 保留未结算与未读语义', () => {
    const unread = formatBill({
      id: '9007199254740993',
      bill_no: 'B1',
      order_no: 'O1',
      device_id: 'D1',
      total_cents: null,
      electric_cents: 0,
      service_cents: 100,
      issued_at: '',
      read_at: null,
    });
    expect(unread.totalText).toBe('待结算');
    expect(unread.electricText).toBe('¥0.00');
    expect(unread.issuedText).toBe('出账时间未知');
    expect(unread.unread).toBe(true);

    const read = formatBill({ id: '1', total_cents: 550, read: true, issued_at: '2026-10-01T00:00:00Z' });
    expect(read.totalText).toBe('¥5.50');
    expect(read.unread).toBe(false);

    const discounted = formatBill({ id: '2', total_cents: 30, discount_cents: 50, read: true, issued_at: '2026-10-01T00:00:00Z' });
    expect(discounted.totalText).toBe('¥0.30');
    expect(discounted.discountText).toBe('-¥0.50');
    expect(discounted.payableText).toBe('¥0.00');
  });

  it('curve: 缺失值与超阈值空档断开，不补零', () => {
    expect(curveMaxGapMs()).toBe(180000);
    expect(curveMaxGapMs(900)).toBe(2250000);
    const groups = powerSegments(
      [
        { ts: '2026-10-01T00:00:00Z', power_w: 120 },
        { ts: '2026-10-01T00:01:00Z', power_w: 130 },
        { ts: '2026-10-01T00:02:00Z', power_w: null },
        { ts: '2026-10-01T00:03:00Z', power_w: 140 },
        { ts: '2026-10-01T00:10:00Z', power_w: 150 },
      ],
      180000,
    );
    expect(groups.length).toBe(3);
    expect(groups[0].length).toBe(2);
    expect(groups[1].length).toBe(1);
    expect(groups[2].length).toBe(1);
  });

  it('order: 区分未结算与零元消费并计算优惠折后应付', () => {
    const pending = formatOrder({ business_status: 'completed', total_cents: null, electric_cents: null });
    expect(pending.totalText).toBe('待结算');
    expect(pending.payableText).toBe('待结算');
    expect(pending.electricText).toBe('待结算');
    const free = formatOrder({ business_status: 'completed', total_cents: 0, electric_cents: 0 });
    expect(free.totalText).toBe('¥0.00');
    const discounted = formatOrder({ business_status: 'completed', total_cents: 30, discount_cents: 50 });
    expect(discounted.totalText).toBe('¥0.30');
    expect(discounted.discountText).toBe('-¥0.50');
    expect(discounted.payableText).toBe('¥0.00');
  });

  it('scheme: 三种套餐规则说明与确认状态标签', () => {
    const common = { id: 1, name: '套餐', price_cents: 300 };
    expect(offerView({ ...common, mode: 'amount', max_minutes: 600 }).ruleText).toMatch(/10 小时/);
    expect(offerView({ ...common, mode: 'duration', duration_minutes: 120 }).ruleText).toMatch(/完整分钟/);
    expect(offerView({ ...common, mode: 'energy', energy_wh: 3000 }).ruleText).toMatch(/购买 3 度/);
    expect(() => offerView({ ...common, mode: 'package' })).toThrow();

    expect(confirmationLabel({ business_status: 'pending_start' })).toBe('启动确认中');
    expect(
      confirmationLabel({ business_status: 'charging', card_operations: [{ kind: 'extend', status: 'confirming' }] }),
    ).toBe('充电中 · 加时确认中');
    expect(confirmationLabel({ business_status: 'completed', billing_status: 'manual_review' })).toBe('待核对');
  });

  it('payment: 校验模拟与微信支付参数，拒绝非法格式', () => {
    for (const no of ['P9223372036854775807', 'P12345', 'PAYabcdef0123456789']) {
      expect(paymentParams({ provider: 'simulation', prepay_id: 'SIM' + no })).toEqual({
        provider: 'simulation',
        merchantOrderNo: no,
      });
    }
    for (const bad of ['SIMP0', 'SIMP1234', 'SIMP012345', 'SIMP12345suffix']) {
      expect(() => paymentParams({ provider: 'simulation', prepay_id: bad })).toThrow(/支付参数异常/);
    }
    expect(newRequestId()).toMatch(/^[a-f0-9-]{36}$/);
  });

  it('scan: 二维码校验、设备与端口离线/禁用状态判断', () => {
    expect(normalizeCode('DEV001:1')).toBe('DEV001:1');
    expect(() => normalizeCode('')).toThrow();
    expect(() => normalizeCode('bad\ncode')).toThrow();
    expect(deviceView('disabled').deviceNotice).toMatch(/暂停服务/);

    const offlinePort = portView({
      device_id: 'DEV001',
      port_id: 'DEV001:1',
      port_no: 1,
      port_status: 'idle',
      device_status: 'enabled',
      online: false,
      available: true,
    });
    expect(offlinePort.statusLabel).toBe('离线');
    expect(offlinePort.selectable).toBe(false);
  });

  it('payment-order: 通过支付单号精确匹配订单', async () => {
    const fakeApp = {
      request: async (_m: string, url: string) => {
        if (url === '/user/charge/ongoing') return { order_no: 'ORD-1', device_id: 'D1', port_no: 1 };
        if (url === '/user/charge/history') return { items: [] };
        return { order_no: 'ORD-1', payment: { order_no: 'PAY-99' } };
      },
    };
    const found = await findPaymentOrder(fakeApp as any, 'PAY-99', 'D1', 1, () => true);
    expect(found).toBe('ORD-1');
  });

  it('wallet-txn: 格式化收支金额与余额', () => {
    const txn = formatWalletTxn({
      biz_type: 'recharge',
      direction: 'in',
      amount_cents: 1000,
      balance_after_cents: 2500,
      created_at: '2026-10-01T00:00:00Z',
      note: 'wechat recharge settled',
    });
    expect(txn.typeText).toBe('充值 · 收入');
    expect(txn.amountText).toBe('+10.00');
    expect(txn.amountCurrency).toBe('+¥10.00');
    expect(txn.balanceText).toBe('25.00');
    expect(txn.remark).toBe('充值已到账');

    const scanPay = formatWalletTxn({
      biz_type: 'pay',
      direction: 'out',
      amount_cents: 19950,
      balance_after_cents: 1050,
      created_at: '2026-12-09T18:51:57Z',
      note: 'scan balance charge',
    });
    expect(scanPay.remark).toBe('扫码余额支付');
  });
});
