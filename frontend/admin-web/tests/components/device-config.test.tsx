import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider } from 'antd';
import { MemoryRouter } from 'react-router-dom';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as clientModule from '../../src/api/client';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import MobileDeviceConfig from '../../src/mobile/pages/MobileDeviceConfig';
import DeviceConfigDrawer from '../../src/pages/DeviceConfigDrawer';
import DeviceParamTemplatesPage from '../../src/pages/DeviceParamTemplates';
import { createDefaultDeviceConfigSpec } from '../../src/utils/deviceConfig';

function seedSession(role: string, permissions: string[]) {
  window.localStorage.setItem(ADMIN_TOKEN_KEY, 'tok-devcfg');
  window.localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, 'ep-devcfg');
  window.localStorage.setItem(
    ADMIN_PROFILE_KEY,
    JSON.stringify({ admin_user_id: 1, role, role_name: '运营人员', permissions }),
  );
}

function makeConfigReply(overrides: Partial<Record<string, unknown>> = {}) {
  const defaults = createDefaultDeviceConfigSpec();
  return {
    device_id: 'DEV-9001',
    protocol_adapter: 'dc589',
    online: true,
    has_charging_port: false,
    desired_version: 1,
    desired: defaults,
    defaults,
    source_template_id: null,
    source_template_name: null,
    reported_local: null,
    reported_remove_power_deciwatts: null,
    reported_at: null,
    sync_status: 'synced',
    local_sync_status: 'synced',
    remove_power_sync_status: 'synced',
    heartbeat_sync_status: 'synced',
    synced_version: 1,
    last_error_code: null,
    last_error_msg: null,
    last_synced_at: '2026-12-12T08:00:00Z',
    updated_at: '2026-12-12T08:00:00Z',
    ...overrides,
  };
}

describe('设备参数设置与模板管理桌面及移动端组件', () => {
  beforeEach(() => {
    window.localStorage.clear();
    vi.restoreAllMocks();
  });

  it('DeviceConfigDrawer：展示实机差异、支持只读隔离并拦截在充设备 0xA2 控制', async () => {
    const user = userEvent.setup();
    const defaults = createDefaultDeviceConfigSpec();
    const reportedLocal = structuredClone(defaults.local);
    reportedLocal.volume = 2;

    const getSpy = vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) {
        return makeConfigReply({
          has_charging_port: true,
          reported_local: reportedLocal,
          reported_remove_power_deciwatts: 120,
          reported_at: '2026-12-12T08:05:00Z',
        });
      }
      return { items: [], total: 0, page: 1, page_size: 100 };
    });
    const postSpy = vi.spyOn(clientModule, 'apiPost').mockResolvedValue(makeConfigReply());

    const { rerender } = render(
      <ConfigProvider>
        <AntApp>
          <DeviceConfigDrawer deviceID="DEV-9001" canOperate={false} onClose={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    await waitFor(() => expect(getSpy).toHaveBeenCalled());
    expect(await screen.findByText(/与实机快照有 2 项不一致/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /保存并下发/ })).not.toBeInTheDocument();

    // 切换到拥有 device.operate 权限视图：在充时禁用 0xA2 按钮，允许实机读取。
    rerender(
      <ConfigProvider>
        <AntApp>
          <DeviceConfigDrawer deviceID="DEV-9001" canOperate onClose={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );
    const rcBtn = screen.getByRole('button', { name: /执行 0xA2 远程控制/ });
    expect(rcBtn).toBeDisabled();

    await user.click(screen.getByRole('button', { name: /从实机读取/ }));
    await waitFor(() => expect(postSpy).toHaveBeenCalledWith('/api/v1/admin/devices/DEV-9001/config/read'));
  });

  it('DeviceParamTemplatesPage：支持列表加载并按站点批量快照套用', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['device.read', 'device.operate', 'station.read']);
    const defaults = createDefaultDeviceConfigSpec();

    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url === '/api/v1/admin/device-param-templates') {
        return {
          items: [
            {
              id: 7,
              name: '十路标准模板',
              protocol_adapter: 'dc589',
              description: '小区通用',
              config: defaults,
              created_by: 1,
              updated_by: 1,
              created_at: '2026-12-12T08:00:00Z',
              updated_at: '2026-12-12T08:00:00Z',
            },
          ],
          total: 1,
          page: 1,
          page_size: 20,
        };
      }
      if (url === '/api/v1/admin/stations') {
        return { items: [{ id: 12, name: '南沙万达站' }], total: 1 };
      }
      return {};
    });

    const postSpy = vi.spyOn(clientModule, 'apiPost').mockResolvedValue({
      total: 2,
      synced_count: 1,
      pending_count: 1,
      failed_count: 0,
      items: [
        { device_id: 'DEV-1', online: true, sync_status: 'synced' },
        { device_id: 'DEV-2', online: false, sync_status: 'pending' },
      ],
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <DeviceParamTemplatesPage />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('十路标准模板')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /按站点下发/ }));
    await screen.findByText(/套用模板「十路标准模板」/);

    await user.click(screen.getByRole('combobox', { name: '选择目标站点' }));
    await user.click(await screen.findByText(/南沙万达站/));
    await user.click(screen.getByRole('button', { name: /确认快照下发/ }));

    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith('/api/v1/admin/devices/batch-config', {
        device_ids: undefined,
        station_id: 12,
        template_id: 7,
        config: undefined,
      }),
    );
    expect(await screen.findByText(/已同步 1 台，待同步 1 台，失败 0 台/)).toBeInTheDocument();
  });

  it('MobileDeviceConfig：支持分组切换并保留心跳锁定提示与保存下发', async () => {
    const user = userEvent.setup();
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) return makeConfigReply({ online: false });
      return { items: [], total: 0, page: 1, page_size: 100 };
    });
    const putSpy = vi.spyOn(clientModule, 'apiPut').mockResolvedValue(makeConfigReply({ sync_status: 'pending' }));

    render(
      <ConfigProvider>
        <AntApp>
          <MobileDeviceConfig deviceID="DEV-9001" canOperate onBack={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('参数设置 · DEV-9001')).toBeInTheDocument();
    await user.click(screen.getByRole('tab', { name: '心跳与控制' }));
    expect(await screen.findByText(/设备当前离线，仅在线设备可执行远程复位或升级/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    await waitFor(() => expect(putSpy).toHaveBeenCalled());
  });
});
