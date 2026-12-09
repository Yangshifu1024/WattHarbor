import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as billingApi from '../../src/api/billing';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import { ErrorBoundary } from '../../src/components/ErrorBoundary';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import BillingPage from '../../src/pages/Billing';

vi.mock('../../src/pages/Refunds', () => ({ default: () => <div>REFUNDS_TAB</div> }));
vi.mock('../../src/pages/MeterReviews', () => ({ default: () => <div>METER_REVIEWS_TAB</div> }));
vi.mock('../../src/pages/WalletRisks', () => ({ default: () => <div>WALLET_RISKS_TAB</div> }));

function Bomb({ shouldThrow }: { shouldThrow: () => boolean }) {
  if (shouldThrow()) throw new Error('渲染发生意外异常');
  return <div>NORMAL_CONTENT</div>;
}

describe('ErrorBoundary 与 Billing 发票双审权限', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('ErrorBoundary 捕获渲染错误，支持重试与 resetKey 变化自动恢复', async () => {
    const user = userEvent.setup();
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    let broken = true;

    function Wrapper({ resetKey }: { resetKey: string }) {
      return (
        <ConfigProvider>
          <ErrorBoundary resetKey={resetKey}>
            <Bomb shouldThrow={() => broken} />
          </ErrorBoundary>
        </ConfigProvider>
      );
    }

    const { rerender } = render(<Wrapper resetKey="page-a" />);
    expect(screen.getByText('页面渲染出现异常')).toBeInTheDocument();
    expect(screen.getByText('渲染发生意外异常')).toBeInTheDocument();

    broken = false;
    await user.click(screen.getByRole('button', { name: /重\s*试/ }));
    expect(screen.getByText('NORMAL_CONTENT')).toBeInTheDocument();

    broken = true;
    rerender(<Wrapper resetKey="page-b" />);
    expect(screen.getByText('页面渲染出现异常')).toBeInTheDocument();

    broken = false;
    rerender(<Wrapper resetKey="page-c" />);
    expect(screen.getByText('NORMAL_CONTENT')).toBeInTheDocument();
    consoleSpy.mockRestore();
  });

  it('发票审核同时检查 customer_finance 角色、invoice.review 权限及双人分离', async () => {
    const sampleInvoices = [
      {
        invoice_request_id: 1,
        invoice_no: 'INV-100',
        user_id: '10001',
        biz_type: 'charge',
        biz_id: 1,
        total_cents: 1200,
        invoice_type: 'normal',
        title: '测试抬头A',
        tax_no: null,
        email: null,
        review_status: 'pending',
        queue_review_status: 'pending',
        queue_reject_reason: null,
        first_reviewer_id: null,
        second_reviewer_id: null,
        reject_reason: null,
        invoice_url: null,
        created_at: '2026-10-01T00:00:00Z',
      },
      {
        invoice_request_id: 2,
        invoice_no: 'INV-200',
        user_id: '10002',
        biz_type: 'charge',
        biz_id: 2,
        total_cents: 2500,
        invoice_type: 'vat_special',
        title: '测试抬头B',
        tax_no: '91110000',
        email: null,
        review_status: 'pending',
        queue_review_status: 'awaiting_second',
        queue_reject_reason: null,
        first_reviewer_id: '99',
        second_reviewer_id: null,
        reject_reason: null,
        invoice_url: 'https://example.test/inv-200.pdf',
        created_at: '2026-10-02T00:00:00Z',
      },
    ];

    vi.spyOn(billingApi, 'listInvoices').mockResolvedValue({ items: sampleInvoices, total: 2 });

    // 场景 1：仅具备 finance.read 的 customer_finance，缺失 invoice.review 时禁止操作。
    window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-fin');
    window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-1');
    window.localStorage.setItem(
      ADMIN_PROFILE_KEY,
      JSON.stringify({ admin_user_id: 88, role: 'customer_finance', permissions: ['finance.read'] }),
    );

    const user = userEvent.setup();
    const view = render(
      <ConfigProvider>
        <AntApp>
          <AdminSessionProvider>
            <BillingPage />
          </AdminSessionProvider>
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(screen.getByRole('tab', { name: '发票审核' }));
    await waitFor(() => expect(screen.getByText('INV-100')).toBeInTheDocument());
    expect(screen.getAllByText('等待财务审核').length).toBe(2);
    expect(screen.queryByRole('button', { name: '首次审核' })).not.toBeInTheDocument();

    // 场景 2：具备 customer_finance + invoice.review 且 admin_user_id=99，对 INV-100 可首审，对 INV-200 自己首审的单等待他人复核。
    view.unmount();
    window.localStorage.setItem(
      ADMIN_PROFILE_KEY,
      JSON.stringify({
        admin_user_id: 99,
        role: 'customer_finance',
        permissions: ['finance.read', 'invoice.review'],
      }),
    );

    render(
      <ConfigProvider>
        <AntApp>
          <AdminSessionProvider>
            <BillingPage />
          </AdminSessionProvider>
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(screen.getByRole('tab', { name: '发票审核' }));
    await waitFor(() => expect(screen.getByText('INV-100')).toBeInTheDocument());
    expect(screen.getByRole('button', { name: '首次审核' })).toBeInTheDocument();
    expect(screen.getByText('等待其他财务复核')).toBeInTheDocument();
  });
});
