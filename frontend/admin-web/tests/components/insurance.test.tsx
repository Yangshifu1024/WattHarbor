import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App, ConfigProvider } from 'antd';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as client from '../../src/api/client';
import * as insuranceApi from '../../src/api/insurance';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY } from '../../src/api/session';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import DashboardPage from '../../src/pages/Dashboard';
import InsuranceSettingsPage from '../../src/pages/InsuranceSettings';
import OrderDetailsDrawer from '../../src/pages/orders/OrderDetailsDrawer';

beforeEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
});

function seedProfile(permissions: string[], role = 'customer_cs') {
  localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-ins');
  localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({
      admin_user_id: 9,
      role,
      permissions,
    }),
  );
}

function renderWithApp(element: React.ReactElement) {
  return render(
    <ConfigProvider>
      <App>
        <AdminSessionProvider>{element}</AdminSessionProvider>
      </App>
    </ConfigProvider>,
  );
}

describe('管理端充电安心保障配置、独立退保与仪表盘', () => {
  it('centsToYuan 与 yuanToCents 无浮点漂移换算', () => {
    expect(insuranceApi.centsToYuan(200000)).toBe(2000);
    expect(insuranceApi.centsToYuan(10)).toBe(0.1);
    expect(insuranceApi.yuanToCents(2000)).toBe(200000);
    expect(insuranceApi.yuanToCents(0.1)).toBe(10);
    expect(insuranceApi.yuanToCents(19.99)).toBe(1999);
    expect(insuranceApi.yuanToCents(-1)).toBeNull();
  });

  it('InsuranceSettingsPage: 回显并保存动态保额（元↔分无损转换）', async () => {
    seedProfile(['insurance.config.read', 'insurance.config.manage'], 'customer_admin');
    vi.spyOn(insuranceApi, 'getInsuranceSettings').mockResolvedValue({
      enabled: true,
      payout_cents: 200000,
      updated_at: '2026-10-01T10:00:00Z',
    });
    const updateSpy = vi.spyOn(insuranceApi, 'updateInsuranceSettings').mockResolvedValue({
      enabled: false,
      payout_cents: 150000,
      updated_at: '2026-10-01T10:05:00Z',
    });

    const user = userEvent.setup();
    renderWithApp(<InsuranceSettingsPage />);

    const payoutInput = await screen.findByLabelText('最高保额（元）');
    expect(payoutInput).toHaveValue('2000.00');
    const toggle = screen.getByRole('switch', { name: '启用全局充电安心保障' });
    expect(toggle).toBeChecked();

    await user.click(toggle);
    await user.clear(payoutInput);
    await user.type(payoutInput, '1500');
    await user.click(screen.getByRole('button', { name: /保存配置/ }));

    await waitFor(() =>
      expect(updateSpy).toHaveBeenCalledWith({ enabled: false, payout_cents: 150000 }),
    );
  });

  it('OrderDetailsDrawer: 仅凭 insurance.premium.refund 即可独立退保，区分已开票禁用与微信/余额反馈', async () => {
    seedProfile(['order.read', 'insurance.premium.refund'], 'customer_cs');
    const orderDetail = {
      order_id: 77,
      order_no: 'ORD-77',
      user_id: '10001',
      device_id: 'DEV1',
      port_no: 1,
      station_id: 1,
      station_name: '测试站',
      business_status: 'completed',
      payment_status: 'paid',
      start_source: 'payment',
      selected_scheme_name: '默认方案',
      selected_package_name: '2元',
      created_at: '2026-10-01T08:00:00Z',
      started_at: '2026-10-01T08:01:00Z',
      ended_at: '2026-10-01T08:30:00Z',
      duration_seconds: 1740,
      meter_kwh: '1.200',
      electric_fee_cents: 350,
      service_fee_cents: 150,
      total_fee_cents: 500,
      discount_cents: 500,
      paid_cents: 10,
      refund_status: 'none',
      refunded_cents: 0,
      insurance_fee_cents: 10,
      insurance_payout_cents: 200000,
      insurance_refund_status: 'none',
      can_refund_premium: true,
      insurance_refund_block_reason: '',
      selected_package: null,
      refund_applicant_id: null,
      billing: { calculation_no: 'REC77' },
      payment_order_id: 1,
      payment_order_no: 'P77',
      failure_reason: null,
    };

    vi.spyOn(client.http, 'get').mockImplementation(async (url: string) => {
      if (url.endsWith('/timeline')) {
        return { data: { code: 0, message: 'ok', request_id: 'r2', data: { order_id: 77, timeline: [] } } } as any;
      }
      return { data: { code: 0, message: 'ok', request_id: 'r1', data: orderDetail } } as any;
    });
    const refundSpy = vi.spyOn(insuranceApi, 'createInsurancePremiumRefund').mockResolvedValueOnce({
      created: true,
      refund_no: 'RF77',
      request_id: 'req-77',
      pay_method: 'wechat',
      status: 'pending',
      refund_cents: 10,
    });

    const user = userEvent.setup();
    const firstRender = renderWithApp(<OrderDetailsDrawer orderID={77} onClose={() => {}} />);

    await screen.findByText('ORD-77');
    await user.click(screen.getByRole('tab', { name: '费用与支付' }));

    expect(await screen.findByText('¥2000.00')).toBeInTheDocument();
    expect(screen.getByText('¥5.10')).toBeInTheDocument();
    expect(screen.getAllByText('¥0.10').length).toBeGreaterThanOrEqual(2);
    expect(screen.queryByText(/理赔/)).not.toBeInTheDocument();

    const btn = screen.getByRole('button', { name: '单独退还保费' });
    expect(btn).toBeEnabled();
    await user.click(btn);
    await user.type(await screen.findByLabelText('退保原因'), '用户线下取消保障');
    // 模拟退保完成后详情刷新变为处理中不可再退保
    orderDetail.can_refund_premium = false;
    orderDetail.insurance_refund_status = 'pending_review';
    orderDetail.insurance_refund_block_reason = 'refund_in_progress';
    await user.click(screen.getByRole('button', { name: /确认退保/ }));

    await waitFor(() =>
      expect(refundSpy).toHaveBeenCalledWith(77, {
        request_id: expect.any(String),
        reason: '用户线下取消保障',
      }),
    );
    expect(await screen.findByText(/人工审核后打款.*RF77/)).toBeInTheDocument();
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '单独退还保费' })).toBeDisabled();
    });
    expect(screen.getByText(/保费退款处于处理中或待审核/)).toBeInTheDocument();
    firstRender.unmount();

    // 验证已开票拦截与余额极速退保文案
    const invoicedDetail = {
      ...orderDetail,
      order_id: 78,
      order_no: 'ORD-78',
      insurance_refund_status: 'none',
      can_refund_premium: false,
      insurance_refund_block_reason: 'invoice_issued',
    };
    const balanceDetail = {
      ...orderDetail,
      order_id: 79,
      order_no: 'ORD-79',
      insurance_refund_status: 'none',
      can_refund_premium: true,
      insurance_refund_block_reason: '',
    };
    vi.spyOn(client.http, 'get').mockImplementation(async (url: string) => {
      if (url.endsWith('/timeline')) {
        const oid = url.includes('/78/') ? 78 : 79;
        return { data: { code: 0, message: 'ok', request_id: 'rt', data: { order_id: oid, timeline: [] } } } as any;
      }
      return {
        data: {
          code: 0,
          message: 'ok',
          request_id: 'rd',
          data: url.includes('/78') ? invoicedDetail : balanceDetail,
        },
      } as any;
    });
    refundSpy.mockResolvedValueOnce({
      created: true,
      refund_no: 'RF79',
      request_id: 'req-79',
      pay_method: 'balance',
      status: 'success',
      refund_cents: 10,
    });

    const invView = renderWithApp(<OrderDetailsDrawer orderID={78} onClose={() => {}} />);
    await screen.findByText('ORD-78');
    await user.click(screen.getByRole('tab', { name: '费用与支付' }));
    expect(await screen.findByRole('button', { name: '单独退还保费' })).toBeDisabled();
    expect(screen.getByText(/已开具发票/)).toBeInTheDocument();
    invView.unmount();

    renderWithApp(<OrderDetailsDrawer orderID={79} onClose={() => {}} />);
    await screen.findByText('ORD-79');
    await user.click(screen.getByRole('tab', { name: '费用与支付' }));
    await user.click(await screen.findByRole('button', { name: '单独退还保费' }));
    await user.type(await screen.findByLabelText('退保原因'), '余额订单退保');
    await user.click(screen.getByRole('button', { name: /确认退保/ }));
    expect(await screen.findByText(/原路退回用户钱包余额.*RF79/)).toBeInTheDocument();
  });

  it('DashboardPage: 展示净生效保费收入（生效投保单数）且无理赔统计', async () => {
    seedProfile(['dashboard.read'], 'customer_admin');
    vi.spyOn(client, 'apiGet').mockResolvedValue({
      charging_orders: 1,
      today_orders: 5,
      today_settled_cents: 1200,
      total_users: 10,
      new_users: 2,
      today_charging_users: 4,
      station_count: 2,
      device_count: 6,
      active_alerts: 0,
      insurance: {
        insured_orders_count: 3,
        premium_income_cents: 30,
      },
      daily_trend: [],
      updated_at: '2026-10-01T10:00:00Z',
    });

    renderWithApp(<DashboardPage />);
    expect(await screen.findByText('净生效保费收入（生效投保单数）')).toBeInTheDocument();
    expect(
      screen.getByText(
        (_, el) => el?.classList?.contains('ant-statistic-content-value') === true && el.textContent === '0.30',
      ),
    ).toBeInTheDocument();
    expect(screen.getByText('元（3 单）')).toBeInTheDocument();
    expect(screen.queryByText(/理赔/)).not.toBeInTheDocument();
  });
});
