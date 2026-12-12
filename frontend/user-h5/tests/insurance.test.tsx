import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { describe, expect, it, vi } from 'vitest';
import { AppRoutes } from '../src/App';
import { SessionProvider } from '../src/api/SessionContext';
import { session } from '../src/api/session';
import { formatBill } from '../src/utils/bill';
import { formatOrder } from '../src/utils/order';
import { formatPayoutYuan, offerView } from '../src/utils/scheme';

function jsonResponse(status: number, body: unknown) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function renderAt(initialEntry: string) {
  return render(
    <SessionProvider>
      <MemoryRouter initialEntries={[initialEntry]}>
        <AppRoutes />
      </MemoryRouter>
    </SessionProvider>,
  );
}

describe('充电安心保障全链路工具与页面', () => {
  it('scheme/order/bill: 正确展示动态保费、冻结保额与仅抵扣充电费的分层金额', () => {
    expect(formatPayoutYuan(200000)).toBe('¥2000');
    expect(formatPayoutYuan(100000)).toBe('¥1000');
    expect(formatPayoutYuan(1550)).toBe('¥15.50');

    const off = offerView({ id: 1, name: '2元套餐', mode: 'amount', price_cents: 200, max_minutes: 600, insurance_fee_cents: 20 });
    expect(off.insurance_fee_cents).toBe(20);
    expect(off.insuranceFeeText).toBe('¥0.20');

    const insuredOrder = formatOrder({
      business_status: 'completed',
      started_at: '2026-10-01T10:00:00Z',
      total_cents: 500,
      electric_cents: 350,
      service_cents: 150,
      discount_cents: 500,
      insurance_fee_cents: 10,
      insurance_payout_cents: 200000,
      insurance_refund_status: 'none',
    });
    expect(insuredOrder.totalText).toBe('¥5.10');
    expect(insuredOrder.discountText).toBe('-¥5.00');
    expect(insuredOrder.payableText).toBe('¥0.10');
    expect(insuredOrder.insuranceFeeText).toBe('¥0.10');
    expect(insuredOrder.insurancePayoutText).toBe('¥2000');

    const refundedInsOrder = formatOrder({
      business_status: 'completed',
      started_at: '2026-10-01T10:00:00Z',
      total_cents: 500,
      discount_cents: 500,
      insurance_fee_cents: 10,
      insurance_payout_cents: 100000,
      insurance_refund_status: 'refunded',
    });
    expect(refundedInsOrder.insurancePayoutText).toBe('¥1000');
    expect(refundedInsOrder.insuranceRefundLabel).toBe('保费已退还');
    expect(refundedInsOrder.payableText).toBe('¥0.00');
    expect(formatOrder({
      business_status: 'failed', started_at: null, insurance_fee_cents: 10, insurance_refund_status: 'refunded',
    }).insuranceStatusText).toBe('未生效（启动前失败已退）');

    const bill = formatBill({
      id: '11',
      bill_no: 'BL11',
      order_no: 'ORD11',
      device_id: 'DEV1',
      total_cents: 510,
      electric_cents: 350,
      service_cents: 150,
      insurance_fee_cents: 10,
      discount_cents: 500,
      issued_at: '2026-10-01T10:10:00Z',
      read: true,
    });
    expect(bill.totalText).toBe('¥5.10');
    expect(bill.discountText).toBe('-¥5.00');
    expect(bill.payableText).toBe('¥0.10');
    expect(bill.insuranceFeeText).toBe('¥0.10');
  });

  it('ScanResultPage: 切换套餐后保留投保偏好并按当前选择报价', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    const quoteCalls: any[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith('/user/wallet/balance')) {
          return jsonResponse(200, { code: 0, data: { available_cents: 1000, status: 'active' } });
        }
        if (url.endsWith('/user/scan/resolve')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              kind: 'port',
              device_id: 'DEV00001',
              device_status: 'enabled',
              port: {
                port_id: 'DEV00001:1',
                device_id: 'DEV00001',
                port_no: 1,
                port_status: 'idle',
                device_status: 'enabled',
                online: true,
                available: true,
              },
            },
          });
        }
        if (url.endsWith('/user/scan/offers')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              port_id: 'DEV00001:1',
              insurance: { enabled: true, payout_cents: 200000 },
              items: [
                { id: 1, name: '套餐A', mode: 'amount', price_cents: 200, max_minutes: 480, insurance_fee_cents: 10 },
                { id: 2, name: '套餐B无险', mode: 'amount', price_cents: 300, max_minutes: 480, insurance_fee_cents: 0 },
                { id: 3, name: '套餐C', mode: 'amount', price_cents: 500, max_minutes: 600, insurance_fee_cents: 20 },
              ],
            },
          });
        }
        if (url.endsWith('/user/scan/coupon-quote')) {
          const req = JSON.parse(String(init?.body || '{}'));
          quoteCalls.push(req);
          const fee = req.offer_id === 1 ? 10 : req.offer_id === 3 ? 20 : 0;
          const total = req.offer_id === 1 ? 200 : req.offer_id === 3 ? 500 : 300;
          const ins = req.buy_insurance && fee > 0 ? fee : 0;
          return jsonResponse(200, {
            code: 0,
            data: {
              offer_id: req.offer_id,
              total_cents: total,
              discount_cents: 0,
              payable_cents: total + ins,
              coupon_grant_id: 0,
              insurance_enabled: fee > 0,
              insurance_policy_enabled: true,
              buy_insurance: ins > 0,
              insurance_fee_cents: ins,
              insurance_payout_cents: ins > 0 ? 200000 : 0,
              offer_insurance_fee_cents: fee,
              policy_payout_cents: 200000,
              items: [],
            },
          });
        }
        return jsonResponse(200, { code: 0, data: { items: [] } });
      }),
    );

    renderAt('/scan-result?code=DEV00001%3A1');
    await user.click(await screen.findByRole('button', { name: /套餐A/ }));
    const checkbox = await screen.findByRole('checkbox', { name: '勾选充电安心保障' });
    expect(checkbox).toBeChecked();
    expect(screen.getByText(/最高保障 ¥2000/)).toBeInTheDocument();
    expect(screen.getByText(/\+¥0\.10/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /申请退保|申请理赔/ })).not.toBeInTheDocument();

    // 默认勾选切过零保费套餐后，报价仍应包含所选套餐的保费。
    await user.click(screen.getByRole('button', { name: /套餐B无险/ }));
    await screen.findByRole('button', { name: '预付 ¥3.00 并充电' });
    await user.click(screen.getByRole('button', { name: /套餐A/ }));
    await waitFor(() => expect(quoteCalls[quoteCalls.length - 1]).toMatchObject({ offer_id: 1, buy_insurance: true }));
    await screen.findByRole('button', { name: '预付 ¥2.10 并充电' });

    await user.click(screen.getByText(/启动后生效/));
    expect(screen.getByRole('checkbox', { name: '勾选充电安心保障' })).not.toBeChecked();
    await waitFor(() => expect(quoteCalls[quoteCalls.length - 1]?.buy_insurance).toBe(false));

    // 点击卡片区域即可重新勾选
    await user.click(screen.getByText(/启动后生效/));
    expect(screen.getByRole('checkbox', { name: '勾选充电安心保障' })).toBeChecked();
    await waitFor(() => expect(quoteCalls[quoteCalls.length - 1]?.buy_insurance).toBe(true));

    await user.click(screen.getByRole('checkbox', { name: '勾选充电安心保障' }));
    expect(screen.getByRole('checkbox', { name: '勾选充电安心保障' })).not.toBeChecked();
    await waitFor(() => expect(quoteCalls[quoteCalls.length - 1]?.buy_insurance).toBe(false));

    // 第 2 步：切换到无保费套餐B（卡片隐藏）
    await user.click(screen.getByRole('button', { name: /套餐B无险/ }));
    expect(screen.queryByRole('checkbox', { name: '勾选充电安心保障' })).not.toBeInTheDocument();

    // 第 3 步：切回有保费套餐C（卡片重现且仍保持未勾选）
    await user.click(screen.getByRole('button', { name: /套餐C/ }));
    const restored = await screen.findByRole('checkbox', { name: '勾选充电安心保障' });
    expect(restored).not.toBeChecked();
    expect(screen.getByText(/\+¥0\.20/)).toBeInTheDocument();
    await waitFor(() => expect(quoteCalls[quoteCalls.length - 1]).toMatchObject({ offer_id: 3, buy_insurance: false }));
  });

  it('InvoiceApplyPage: 从待退保订单进入时提示互斥原因且禁止提交', async () => {
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.stubGlobal('fetch', vi.fn(async (url: string) => {
      if (url.includes('/user/charge/ORD-REFUND-PENDING')) {
        return jsonResponse(200, { code: 0, data: {
          order_no: 'ORD-REFUND-PENDING', business_status: 'completed', payment_status: 'paid',
          total_cents: 500, insurance_fee_cents: 10, insurance_refund_status: 'processing',
        } });
      }
      return jsonResponse(200, { code: 0, data: { items: [], total: 0 } });
    }));

    renderAt('/invoice/apply?order_no=ORD-REFUND-PENDING');
    expect(await screen.findByText('该订单保费退还处理中，暂不能申请发票')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '提交申请' })).toBeDisabled();
  });

  it('ScanResultPage: 下单返回 2012 时刷新最新报价并保留重新下单能力', async () => {
    const user = userEvent.setup();
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    let payoutNow = 200000;
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.endsWith('/user/wallet/balance')) {
          return jsonResponse(200, { code: 0, data: { available_cents: 1000, status: 'active' } });
        }
        if (url.endsWith('/user/scan/resolve')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              kind: 'port',
              device_id: 'DEV00001',
              device_status: 'enabled',
              port: { port_id: 'DEV00001:1', device_id: 'DEV00001', port_no: 1, port_status: 'idle', device_status: 'enabled', online: true, available: true },
            },
          });
        }
        if (url.endsWith('/user/scan/offers')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              port_id: 'DEV00001:1',
              insurance: { enabled: true, payout_cents: payoutNow },
              items: [{ id: 1, name: '2 元套餐', mode: 'amount', price_cents: 200, max_minutes: 480, insurance_fee_cents: 10 }],
            },
          });
        }
        if (url.endsWith('/user/scan/coupon-quote')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              offer_id: 1,
              total_cents: 200,
              discount_cents: 0,
              payable_cents: 210,
              coupon_grant_id: 0,
              insurance_enabled: true,
              buy_insurance: true,
              insurance_fee_cents: 10,
              insurance_payout_cents: payoutNow,
              offer_insurance_fee_cents: 10,
              policy_payout_cents: payoutNow,
              items: [],
            },
          });
        }
        if (url.endsWith('/user/scan/start')) {
          payoutNow = 100000;
          return jsonResponse(409, {
            code: 2012,
            message: '保障政策或报价已更新，请核对最新费用后重新确认',
            data: {
              offer_id: 1,
              total_cents: 200,
              discount_cents: 0,
              payable_cents: 210,
              coupon_grant_id: 0,
              insurance_enabled: true,
              buy_insurance: true,
              insurance_fee_cents: 10,
              insurance_payout_cents: 100000,
              offer_insurance_fee_cents: 10,
              policy_payout_cents: 100000,
              items: [],
            },
          });
        }
        return jsonResponse(200, { code: 0, data: { items: [] } });
      }),
    );

    renderAt('/scan-result?code=DEV00001%3A1');
    await user.click(await screen.findByRole('button', { name: /2 元套餐/ }));
    expect(await screen.findByText(/最高保障 ¥2000/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /预付 ¥2\.10 并充电/ }));
    expect(await screen.findByText(/保障政策或报价已更新/)).toBeInTheDocument();
    expect(await screen.findByText(/最高保障 ¥1000/)).toBeInTheDocument();
  });

  it('订单详情、账单详情与开票页：展示冻结保额、退保状态与开票互斥提示，无退保理赔入口', async () => {
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.includes('/user/charge/ongoing/snapshot')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'ORD-INS-1',
              device_id: 'DEV1',
              port_no: 1,
              business_status: 'charging',
              elapsed_seconds: 120,
              insurance_fee_cents: 10,
              insurance_payout_cents: 100000,
              poll_continue: false,
              display: {},
            },
          });
        }
        if (url.includes('/user/charge/ORD-INS-1')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_id: 1,
              order_no: 'ORD-INS-1',
              device_id: 'DEV1',
              port_no: 1,
              business_status: 'completed',
              payment_status: 'partial_refunded',
              refund_status: 'partial_refunded',
              billing_status: 'done',
              started_at: '2026-10-01T08:00:00Z',
              ended_at: '2026-10-01T09:00:00Z',
              electric_cents: 350,
              service_cents: 150,
              total_cents: 500,
              discount_cents: 500,
              insurance_fee_cents: 10,
              insurance_payout_cents: 200000,
              insurance_refund_status: 'refunded',
              refunded_cents: 10,
              display: { show_fee_split: true },
            },
          });
        }
        if (url.includes('/user/bills/22')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              id: '22',
              bill_no: 'BL22',
              order_no: 'ORD-INS-1',
              device_id: 'DEV1',
              total_cents: 510,
              electric_cents: 350,
              service_cents: 150,
              insurance_fee_cents: 10,
              discount_cents: 500,
              insurance_refund_status: 'refunded',
              issued_at: '2026-10-01T09:00:00Z',
              read: true,
            },
          });
        }
        if (url.includes('/user/charge/history')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  order_id: 2,
                  order_no: 'ORD-INV-2',
                  device_id: 'DEV1',
                  business_status: 'completed',
                  payment_status: 'paid',
                  total_cents: 500,
                  discount_cents: 500,
                  insurance_fee_cents: 10,
                  insurance_refund_status: 'none',
                },
              ],
              total: 1,
            },
          });
        }
        if (url.includes('/user/charge/ORD-INV-2')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_id: 2,
              order_no: 'ORD-INV-2',
              business_status: 'completed',
              payment_status: 'paid',
              total_cents: 500,
              discount_cents: 500,
              insurance_fee_cents: 10,
              insurance_refund_status: 'none',
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    const view1 = renderAt('/charge/detail?order_id=ORD-INS-1');
    expect(await screen.findByText('保费已退还')).toBeInTheDocument();
    expect(screen.getByText('¥5.10')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /退保|理赔/ })).not.toBeInTheDocument();
    view1.unmount();

    const view2 = renderAt('/bills/detail?id=22');
    expect(await screen.findByText('¥5.10')).toBeInTheDocument();
    expect(screen.getByText(/充电保费 ¥0\.10/)).toBeInTheDocument();
    expect(screen.getByText('-¥5.00')).toBeInTheDocument();
    expect(screen.getByText('保费已退还')).toBeInTheDocument();
    expect(screen.getByText('¥0.00')).toBeInTheDocument();
    view2.unmount();

    const view3 = renderAt('/charge/charging?order_id=ORD-INS-1');
    expect(await screen.findByText(/充电安心保障已生效 · 保费 ¥0\.10 · 最高保障 ¥1000/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /退保|理赔/ })).not.toBeInTheDocument();
    view3.unmount();

    renderAt('/invoice/apply?order_no=ORD-INV-2');
    expect(await screen.findByText(/申请发票后将无法单独退还充电保费/)).toBeInTheDocument();
  });
});
