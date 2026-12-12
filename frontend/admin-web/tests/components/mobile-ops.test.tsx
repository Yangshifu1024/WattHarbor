import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import * as clientModule from '../../src/api/client';
import * as alertsModule from '../../src/api/alerts';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import { MobileBadgesContext } from '../../src/mobile/layout/useMobileBadges';
import MobileAlerts from '../../src/mobile/pages/MobileAlerts';
import MobileDashboard from '../../src/mobile/pages/MobileDashboard';
import MobileDevices from '../../src/mobile/pages/MobileDevices';
import MobileStations from '../../src/mobile/pages/MobileStations';

function seedSession(role: string, permissions: string[]) {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-ops');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-ops');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({ admin_user_id: 2, role, role_name: '运营人员', permissions }),
  );
}

describe('阶段 2：角色化移动工作台与现场运维核心流', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('MobileDashboard 渲染 Hero 主卡、角色待办条并支持近 7 天单图分段切换', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['dashboard.read', 'order.read', 'alert.read', 'fault.read']);

    vi.spyOn(clientModule, 'apiGet').mockResolvedValue({
      charging_orders: 14,
      today_orders: 120,
      today_settled_cents: 86500,
      total_users: 420,
      new_users: 9,
      today_charging_users: 88,
      station_count: 16,
      device_count: 64,
      active_alerts: 3,
      insurance: { insured_orders_count: 45, premium_income_cents: 9000 },
      daily_trend: [
        { day: '2026-12-10', completed_orders: 50, settled_cents: 42000 },
        { day: '2026-12-11', completed_orders: 62, settled_cents: 51000 },
      ],
      updated_at: '2026-12-12T06:00:00Z',
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={['/']}>
            <AdminSessionProvider>
              <MobileBadgesContext.Provider
                value={{
                  badges: {
                    alerts: 1,
                    feedback: 0,
                    faults: 2,
                    casework: 2,
                    walletRisks: 0,
                    refunds: 0,
                    meterReviews: 0,
                    invoices: 0,
                    billing: 0,
                  },
                  refresh: vi.fn(),
                }}
              >
                <Routes>
                  <Route path="/" element={<MobileDashboard />} />
                  <Route path="/orders" element={<div>ORDERS_TARGET</div>} />
                </Routes>
              </MobileBadgesContext.Provider>
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('865.00', { exact: false })).toBeInTheDocument();
    expect(screen.getByText('待确认告警')).toBeInTheDocument();
    expect(screen.getByText('待派单报修')).toBeInTheDocument();

    // 默认隐藏次要 KPI，点击展开后显示
    expect(screen.queryByText('新用户数')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /展开全部/ }));
    expect(screen.getByText('新用户数')).toBeInTheDocument();

    // 切换趋势图维度
    expect(screen.getByRole('img', { name: '近7天完成订单趋势' })).toBeInTheDocument();
    await user.click(screen.getByText('结算金额'));
    expect(screen.getByRole('img', { name: '近7天结算金额趋势' })).toBeInTheDocument();

    // 点击 Hero 主卡跳转充电中订单
    await user.click(screen.getByRole('button', { name: '当前充电中订单与今日结算额' }));
    expect(await screen.findByText('ORDERS_TARGET')).toBeInTheDocument();
  });

  it('MobileAlerts 默认拉取待处理告警，支持一键确认并刷新列表', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['alert.read', 'device.read']);

    let acked = false;
    vi.spyOn(alertsModule, 'listAlerts').mockImplementation(async () => ({
      items: acked
        ? []
        : [{ id: 88, device_id: 'CP-1001', severity: 'fatal', metric: 'smoke', status: 'active', created_at: '2026-12-12T06:00:00Z' }],
      total: acked ? 0 : 1,
    }));
    const ackSpy = vi.spyOn(alertsModule, 'ackAlert').mockImplementation(async () => {
      acked = true;
      return {};
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={['/alerts']}>
            <AdminSessionProvider>
              <MobileAlerts />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('烟雾告警')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /确认告警/ }));

    await waitFor(() => expect(ackSpy).toHaveBeenCalledWith(88));
    expect(await screen.findByText(/暂无待处理告警/)).toBeInTheDocument();
  });

  it('MobileDevices 展示 5 列可点击端口矩阵与禁用确认 Sheet', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['device.read', 'device.operate', 'station.read']);

    vi.spyOn(clientModule, 'apiGet').mockResolvedValue({
      total: 1,
      permissions: ['device.read', 'device.operate', 'station.read'],
      items: [
        {
          id: 1,
          device_id: 'DEV-0001',
          station_id: 10,
          station_name: '科技园南站',
          vendor_name: '华港电装',
          model: 'WH-10',
          status: 'enabled',
          online: true,
          signal_strength: 26,
          last_heartbeat_at: '2026-12-12T06:00:00Z',
          ports: [{ port_no: 1, status_code: 3, status_at: '2026-12-12T06:00:00Z' }],
        },
      ],
    });
    const putSpy = vi.spyOn(clientModule, 'apiPut').mockResolvedValue({});

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={['/devices']}>
            <MobileDevices />
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('DEV-0001')).toBeInTheDocument();
    expect(screen.queryByText('型号')).not.toBeInTheDocument();
    expect(screen.queryByText('厂商')).not.toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '端口 1：输出故障' }));
    expect(screen.getByText(/端口 1：输出故障/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /禁\s*用/ }));
    expect(await screen.findByText(/禁用后设备不接受新充电/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '确认禁用设备' }));
    await waitFor(() => expect(putSpy).toHaveBeenCalledWith('/api/v1/admin/devices/DEV-0001/status', { status: 'disabled' }));
  });

  it('MobileStations 提供导航菜单与 ?station_id 深链全屏站点工作台', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['station.read', 'station.update', 'device.read']);

    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (path) => {
      if (path === '/api/v1/admin/stations/5') {
        return {
          id: 5,
          name: '市民中心东站',
          address: '福中三路 1 号',
          longitude: 114.0578,
          latitude: 22.5431,
          status: 'active',
          contact_phone: '13800138000',
          insurance_enabled: true,
        };
      }
      if (path === '/api/v1/admin/stations') {
        return {
          total: 1,
          permissions: ['station.read', 'station.update', 'device.read'],
          items: [
            {
              id: 5,
              name: '市民中心东站',
              address: '福中三路 1 号',
              longitude: 114.0578,
              latitude: 22.5431,
              status: 'active',
              contact_phone: '13800138000',
              insurance_enabled: true,
            },
          ],
        };
      }
      return { total: 0, items: [], permissions: [] };
    });

    vi.spyOn(clientModule.http, 'get').mockResolvedValue({
      data: {
        data: {
          id: 5,
          name: '市民中心东站',
          address: '福中三路 1 号',
          longitude: 114.0578,
          latitude: 22.5431,
          status: 'active',
          contact_phone: '13800138000',
          insurance_enabled: true,
        },
      },
    } as never);

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter initialEntries={['/stations?station_id=5']}>
            <MobileStations />
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    // 自动根据 URL ?station_id=5 打开全屏站点工作台
    expect(await screen.findByRole('dialog', { name: '市民中心东站' })).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '返回站点' }));

    // 卡片具备导航与一键拨号链接
    expect(screen.getByRole('link', { name: /拨\s*号/ })).toHaveAttribute('href', 'tel:13800138000');
    await user.click(screen.getByRole('button', { name: /导\s*航/ }));
    expect(await screen.findByRole('link', { name: '高德地图导航' })).toHaveAttribute(
      'href',
      expect.stringContaining('114.0578,22.5431'),
    );
  });
});
