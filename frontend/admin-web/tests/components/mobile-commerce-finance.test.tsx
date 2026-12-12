import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as billingModule from '../../src/api/billing';
import * as clientModule from '../../src/api/client';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import MobileBilling from '../../src/mobile/pages/MobileBilling';
import MobileCasework from '../../src/mobile/pages/MobileCasework';
import MobileChargeUsers from '../../src/mobile/pages/MobileChargeUsers';
import MobileOrders from '../../src/mobile/pages/MobileOrders';

function seedAccount(id: number, role: string, permissions: string[]) {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-c3');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, `ep-${id}`);
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({ admin_user_id: id, role, role_name: role, permissions }),
  );
}

describe('阶段 3：移动端订单、客服售后与财务双人审核工作流', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('MobileOrders 支持加载更多并从订单详情栈内下钻充电用户档案', async () => {
    const user = userEvent.setup();
    seedAccount(1, 'customer_cs', ['order.read', 'user.read', 'finance.refund.read']);

    vi.spyOn(clientModule.http, 'get').mockImplementation(async (url, config) => {
      const page = (config as { params?: { page?: number } } | undefined)?.params?.page;
      if (url === '/api/v1/admin/orders' && page === 1) {
        return {
          data: {
            data: {
              total: 2,
              page: 1,
              page_size: 10,
              items: [
                {
                  order_id: 101,
                  order_no: 'ORD-101',
                  user_id: '900000000000000123',
                  device_id: 'DEV-01',
                  port_no: 2,
                  station_id: 1,
                  station_name: '南山科技站',
                  business_status: 'completed',
                  payment_status: 'paid',
                  start_source: 'balance',
                  selected_scheme_name: '标准按时',
                  selected_package_name: '1小时',
                  created_at: '2026-12-12T05:00:00Z',
                  started_at: '2026-12-12T05:00:00Z',
                  ended_at: '2026-12-12T06:00:00Z',
                  duration_seconds: 3600,
                  meter_kwh: '1.200',
                  electric_fee_cents: 120,
                  service_fee_cents: 80,
                  total_fee_cents: 200,
                  refund_status: 'none',
                  refunded_cents: null,
                },
              ],
            },
          },
        } as never;
      }
      if (url === '/api/v1/admin/orders/101') {
        return {
          data: {
            data: {
              order_id: 101,
              order_no: 'ORD-101',
              user_id: '900000000000000123',
              device_id: 'DEV-01',
              port_no: 2,
              station_id: 1,
              station_name: '南山科技站',
              business_status: 'completed',
              payment_status: 'paid',
              start_source: 'balance',
              selected_scheme_name: null,
              selected_package_name: null,
              selected_package: null,
              refund_applicant_id: null,
              billing: { calculation_no: 'CALC-1' },
              payment_order_id: 11,
              payment_order_no: 'PAY-11',
              paid_cents: 200,
              created_at: '2026-12-12T05:00:00Z',
              started_at: '2026-12-12T05:00:00Z',
              ended_at: '2026-12-12T06:00:00Z',
              duration_seconds: 3600,
              meter_kwh: '1.200',
              electric_fee_cents: 120,
              service_fee_cents: 80,
              total_fee_cents: 200,
              refund_status: 'none',
              refunded_cents: null,
              failure_reason: null,
            },
          },
        } as never;
      }
      if (url === '/api/v1/admin/orders/101/timeline') {
        return { data: { data: { order_id: 101, timeline: [] } } } as never;
      }
      if (url === '/api/v1/admin/orders/101/refunds') {
        return {
          data: {
            data: {
              items: [
                {
                  refund_no: 'FEE-R00000000000000000005',
                  refund_cents: 19810,
                  insurance_fee_cents: 0,
                  status: 'success',
                  reason: '实际计费后的预付差额',
                  created_at: '2026-12-11T12:00:23.527Z',
                },
              ],
            },
          },
        } as never;
      }
      if (url === '/api/v1/admin/users/900000000000000123') {
        return {
          data: {
            data: {
              id: '900000000000000123',
              openid: 'wx-openid-1',
              union_id: null,
              nickname: '大整数测试车主',
              avatar_url: null,
              gender: 'unknown',
              status: 'active',
              first_seen_at: '2026-12-01T00:00:00Z',
              last_login_at: '2026-12-12T00:00:00Z',
              inviter_id: null,
              created_at: '2026-12-01T00:00:00Z',
              phone: '13900139000',
              phone_bound: true,
              balance_cents: 5000,
              frozen_cents: 0,
              order_count: 1,
              total_cents: 200,
              last_order_at: '2026-12-12T05:00:00Z',
              wallet_status: 'active',
              recent_orders: [],
              coupon_granted: 0,
              coupon_unused: 0,
              fault_reports: 0,
            },
          },
        } as never;
      }
      return { data: { data: { items: [], total: 0 } } } as never;
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={['/orders']}>
            <AdminSessionProvider>
              <MobileOrders />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('ORD-101')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /点击加载更多/ })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /详\s*情/ }));
    expect(await screen.findByRole('dialog', { name: '订单 ORD-101' })).toBeInTheDocument();

    // 详情分组胶囊完整展示「退款记录」且点击后以移动卡片呈现，不再使用横向裁切的表格
    const refundTab = screen.getByRole('tab', { name: '退款记录' });
    await user.click(refundTab);
    expect(await screen.findByText('FEE-R00000000000000000005')).toBeInTheDocument();
    expect(screen.getByText('实际计费后的预付差额')).toBeInTheDocument();
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
    await user.click(screen.getByRole('tab', { name: '基本信息' }));

    // 在全屏栈内点击大整数用户 ID 下钻至用户档案
    await user.click(screen.getByRole('button', { name: '查看用户 900000000000000123 档案' }));
    const profileDialog = await screen.findByRole('dialog', { name: '大整数测试车主' });
    expect(profileDialog).toBeInTheDocument();
    expect(within(profileDialog).getByRole('button', { name: '返回订单' })).toBeInTheDocument();
  });

  it('MobileCasework 严格按权限仅加载持有队列，不向无权接口发请求', async () => {
    seedAccount(5, 'customer_cs', ['fault.read']);
    const urls: string[] = [];
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url) => {
      urls.push(url);
      return { items: [], total: 0 };
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileCasework />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await waitFor(() => expect(urls.some((u) => u.includes('/device-fault-reports'))).toBe(true));
    expect(urls.some((u) => u.includes('/feedback'))).toBe(false);
  });

  it('MobileChargeUsers 保持大整数用户 ID 字符串精度并提供拨号入口', async () => {
    seedAccount(6, 'customer_cs', ['user.read']);
    vi.spyOn(clientModule, 'apiGet').mockResolvedValue({
      total: 1,
      page: 1,
      page_size: 10,
      items: [
        {
          id: '90071992547409931',
          openid: 'op-1',
          union_id: null,
          nickname: '李雷',
          avatar_url: null,
          gender: 'male',
          status: 'active',
          first_seen_at: '2026-12-01T00:00:00Z',
          last_login_at: '2026-12-10T00:00:00Z',
          inviter_id: null,
          created_at: '2026-12-01T00:00:00Z',
          phone: '13812345678',
          phone_bound: true,
          balance_cents: 1250,
          frozen_cents: 0,
          order_count: 3,
          total_cents: 4500,
          last_order_at: '2026-12-10T00:00:00Z',
        },
      ],
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileChargeUsers />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('90071992547409931')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /拨\s*号/ })).toHaveAttribute('href', 'tel:13812345678');
  });

  it('MobileBilling 对发票首审本人展示双人分离置灰防呆提示，且切换账号后拦截提交', async () => {
    const user = userEvent.setup();
    seedAccount(88, 'customer_finance', ['finance.read', 'invoice.review']);

    vi.spyOn(clientModule, 'apiGet').mockResolvedValue({ items: [], total: 0 });
    vi.spyOn(billingModule, 'listInvoices').mockResolvedValue({
      total: 2,
      items: [
        {
          invoice_request_id: 1,
          invoice_no: 'INV-SELF',
          user_id: '100',
          biz_type: 'charge',
          biz_id: 1,
          total_cents: 1000,
          invoice_type: 'vat_normal',
          title: '本人首审单',
          tax_no: null,
          email: null,
          review_status: 'awaiting_second',
          queue_review_status: 'awaiting_second',
          queue_reject_reason: null,
          first_reviewer_id: '88',
          second_reviewer_id: null,
          reject_reason: null,
          invoice_url: 'https://example.com/a.pdf',
          created_at: '2026-12-12T00:00:00Z',
        },
        {
          invoice_request_id: 2,
          invoice_no: 'INV-OTHER',
          user_id: '101',
          biz_type: 'charge',
          biz_id: 2,
          total_cents: 2000,
          invoice_type: 'vat_normal',
          title: '待复核单',
          tax_no: null,
          email: null,
          review_status: 'awaiting_second',
          queue_review_status: 'awaiting_second',
          queue_reject_reason: null,
          first_reviewer_id: '99',
          second_reviewer_id: null,
          reject_reason: null,
          invoice_url: 'https://example.com/b.pdf',
          created_at: '2026-12-12T00:00:00Z',
        },
      ],
    });
    const approveSpy = vi.spyOn(billingModule, 'approveInvoice').mockResolvedValue({});

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <Routes>
                <Route path="*" element={<MobileBilling />} />
              </Routes>
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(screen.getByText('发票审核'));
    expect(await screen.findByText('INV-SELF')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '您已完成首审，等待其他财务人员复核' })).toBeDisabled();

    await user.click(screen.getByRole('button', { name: '第二人复核' }));
    // 打开确认 Sheet 后模拟跨标签切号（epoch 变更），提交须被阻止
    window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-changed');
    await user.click(await screen.findByRole('button', { name: '确认提交' }));
    expect(approveSpy).not.toHaveBeenCalled();
  });
});
