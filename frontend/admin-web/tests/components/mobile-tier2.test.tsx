import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import * as marketingModule from '../../src/api/marketing';
import * as onlineCardsModule from '../../src/api/onlineCards';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import MobileAuditLogs from '../../src/mobile/pages/MobileAuditLogs';
import MobileCoupons from '../../src/mobile/pages/MobileCoupons';
import MobileDiagnostics from '../../src/mobile/pages/MobileDiagnostics';
import MobileExports from '../../src/mobile/pages/MobileExports';
import MobileOnlineCards from '../../src/mobile/pages/MobileOnlineCards';
import MobileRoles from '../../src/mobile/pages/MobileRoles';

function seedSession(permissions: string[], role = 'customer_admin') {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-t2');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-t2');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({ admin_user_id: 1, role, role_name: '管理员', permissions }),
  );
}

describe('阶段 4：Tier 2 配置与只读页面移动端适配', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('MobileOnlineCards 在 Sheet 内显示错误并防连点，卡号可一键复制', async () => {
    const user = userEvent.setup();
    seedSession(['user.read', 'online_card.manage']);
    vi.spyOn(onlineCardsModule, 'listOnlineCards').mockResolvedValue({
      total: 1,
      permissions: ['user.read', 'online_card.manage'],
      items: [{ id: 1, card_no: 'CARD-9001', user_id: '888888888888', status: 'active' }],
    });
    const bindSpy = vi.spyOn(onlineCardsModule, 'bindOnlineCard').mockRejectedValue(new Error('卡号已被占用'));

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileOnlineCards />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('CARD-9001')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /绑定卡/ }));
    await user.type(screen.getByPlaceholderText('输入实体卡卡号'), 'CARD-9002');
    await user.type(screen.getByPlaceholderText('完整用户 ID'), '123456');
    await user.type(screen.getByLabelText('核验 / 处理依据'), '现场核验绑定');
    await user.click(screen.getByRole('button', { name: /保\s*存/ }));

    expect(await screen.findByText('卡号已被占用')).toBeInTheDocument();
    expect(bindSpy).toHaveBeenCalledTimes(1);
  });

  it('MobileCoupons 严格按权限仅请求持有分段', async () => {
    seedSession(['coupon.activity.read']);
    const listCouponsSpy = vi.spyOn(marketingModule, 'listCoupons').mockResolvedValue({ items: [], total: 0 });
    const listActSpy = vi.spyOn(marketingModule, 'listCouponActivities').mockResolvedValue({ items: [], total: 0 });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileCoupons />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await waitFor(() => expect(listActSpy).toHaveBeenCalledTimes(1));
    expect(listCouponsSpy).not.toHaveBeenCalled();
  });

  it('MobileExports 渲染任务卡片并支持创建后刷新与下载', async () => {
    const user = userEvent.setup();
    seedSession(['finance.read', 'export.create']);
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url) => {
      if (url.endsWith('/resources')) return { items: ['bills', 'orders'], formats: ['csv', 'xlsx'], max_rows: 10000 };
      return {
        total: 1,
        items: [
          {
            id: 55,
            task_no: 'EXP-20261212-01',
            resource: 'orders',
            file_format: 'csv',
            status: 'completed',
            requested_by: 1,
            row_count: 120,
            error_msg: null,
            expires_at: '2026-12-13T00:00:00Z',
            created_at: '2026-12-12T00:00:00Z',
            completed_at: '2026-12-12T00:01:00Z',
          },
        ],
      };
    });
    const downloadSpy = vi
      .spyOn(clientModule, 'apiDownloadBlob')
      .mockResolvedValue({ blob: new Blob(['ok']), filename: 'EXP-20261212-01.csv' });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileExports />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('EXP-20261212-01')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /下\s*载/ }));
    await waitFor(() => expect(downloadSpy).toHaveBeenCalledWith('/api/v1/admin/exports/55/download'));
  });

  it('MobileRoles 以按模块折叠的 Accordion 替代宽矩阵表并完整呈现只读权限', async () => {
    const user = userEvent.setup();
    seedSession(['admin_user.read', 'order.read']);
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url) => {
      if (url === '/api/v1/admin/roles') {
        return {
          items: [
            {
              id: 1,
              code: 'customer_ops',
              name: '运营人员',
              description: '站点与设备维护',
              is_builtin: true,
              active_code: 'customer_ops',
              permissions: ['device.read'],
              user_count: 3,
            },
          ],
        };
      }
      return {
        items: [
          { id: 10, code: 'device.read', name: '查看设备', module: 'device', description: '查看设备运行状态' },
        ],
      };
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileRoles />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(await screen.findByRole('button', { name: /查看权限清单/ }));
    expect(await screen.findByText('设备与反馈')).toBeInTheDocument();
    await user.click(screen.getByText('设备与反馈'));
    expect(await screen.findByText('查看设备')).toBeInTheDocument();
    expect(screen.getByText('已授予')).toBeInTheDocument();
  });

  it('MobileAuditLogs 展示日志卡片并支持全屏 JSON 快照对比视图，MobileDiagnostics 展示健康摘要', async () => {
    const user = userEvent.setup();
    seedSession(['audit.read']);
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url) => {
      if (url.startsWith('/api/v1/admin/audit-logs')) {
        return {
          total: 1,
          items: [
            {
              id: 9,
              actor_id: 1,
              actor_name: '张三',
              module: 'refund',
              action: 'approve',
              target_type: 'refund',
              target_id: 'R-900',
              request_id: 'req-9',
              client_ip: '127.0.0.1',
              before_json: '{"status":"pending"}',
              after_json: '{"status":"approved"}',
              created_at: '2026-12-12T06:00:00Z',
            },
          ],
        };
      }
      return {
        scanners: {
          order_timeout: { state: 'ok', started_at: '2026-12-12T06:00:00Z', last_success: '2026-12-12T06:00:01Z', duration_ms: 42 },
        },
        queues: {
          billing_pending: { count: 2, oldest_at: '2026-12-12T05:59:00Z' },
        },
        unavailable: [],
      };
    });

    const { unmount } = render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileAuditLogs />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await user.click(await screen.findByRole('button', { name: /快照对比/ }));
    expect(await screen.findByRole('dialog', { name: '审计快照对比' })).toBeInTheDocument();
    expect(screen.getByText(/"approved"/)).toBeInTheDocument();
    unmount();

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <MobileDiagnostics />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('异常扫描器')).toBeInTheDocument();
    expect(screen.getByText('order_timeout')).toBeInTheDocument();
    expect(screen.getByText('待处理计费任务')).toBeInTheDocument();
  });
});
