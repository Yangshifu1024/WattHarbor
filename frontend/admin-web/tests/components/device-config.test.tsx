import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp, ConfigProvider, Modal } from 'antd';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as clientModule from '../../src/api/client';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_TOKEN_KEY } from '../../src/api/session';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import MobileDeviceConfig from '../../src/mobile/pages/MobileDeviceConfig';
import DeviceBatchConfigModal from '../../src/pages/DeviceBatchConfigModal';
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

  afterEach(() => {
    Modal.destroyAll();
    cleanup();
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

  it('DeviceConfigDrawer：密码字段使用掩码输入且关闭升级 ID 开关时清空旧值', async () => {
    const user = userEvent.setup();
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) return makeConfigReply({ online: true, has_charging_port: false });
      return { items: [], total: 0, page: 1, page_size: 100 };
    });
    const postSpy = vi.spyOn(clientModule, 'apiPost').mockResolvedValue({
      device_id: 'DEV-9001',
      action: 'upgrade_mode_1',
      accepted: true,
      message: '已下发远程升级指令',
    });

    render(
      <ConfigProvider>
        <AntApp>
          <DeviceConfigDrawer deviceID="DEV-9001" canOperate onClose={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    const pwdInput = await screen.findByLabelText('分体板密码');
    expect(pwdInput).toHaveAttribute('type', 'password');

    await user.click(screen.getByRole('radio', { name: /版本更新 · 模式一/ }));
    const upgWrap = screen.getByText('使用新升级 ID：').closest('.ant-space') as HTMLElement;
    const upgSwitch = within(upgWrap).getByRole('switch');

    await user.click(upgSwitch);
    const upgInput = await screen.findByPlaceholderText('1–8 位可见 ASCII，如 SH10SP09');
    await user.type(upgInput, 'SH10SP09');

    await user.click(upgSwitch);
    expect(screen.queryByPlaceholderText('1–8 位可见 ASCII，如 SH10SP09')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /执行 0xA2 远程控制/ }));
    await user.click(await screen.findByRole('button', { name: '确认下发' }));

    await waitFor(() =>
      expect(postSpy).toHaveBeenCalledWith('/api/v1/admin/devices/DEV-9001/remote-control', {
        action: 'upgrade_mode_1',
        use_new_upgrade_id: false,
        upgrade_id: undefined,
      }),
    );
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

  it('DeviceParamTemplatesPage：点击复制预填模板副本并打开新建抽屉', async () => {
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
      return {};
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
    await user.click(screen.getByRole('button', { name: /复\s*制|复制/ }));
    expect(await screen.findByText('新建设备参数模板')).toBeInTheDocument();
    expect(screen.getByLabelText('模板名称')).toHaveValue('十路标准模板 副本');
  });

  it('DeviceBatchConfigModal：站点 403 不阻断模板加载，无 station.read 不请求站点接口', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['device.read', 'device.operate', 'station.read']);
    const defaults = createDefaultDeviceConfigSpec();

    const getSpy = vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url === '/api/v1/admin/stations') {
        throw Object.assign(new Error('forbidden'), { response: { status: 403 } });
      }
      if (url === '/api/v1/admin/device-param-templates') {
        return {
          items: [
            {
              id: 8,
              name: '断网独立模板',
              protocol_adapter: 'dc589',
              description: '独立加载',
              config: defaults,
              created_by: 1,
              updated_by: 1,
              created_at: '2026-12-12T08:00:00Z',
              updated_at: '2026-12-12T08:00:00Z',
            },
          ],
          total: 1,
          page: 1,
          page_size: 100,
        };
      }
      return {};
    });

    const { unmount } = render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <DeviceBatchConfigModal open selectedDeviceIDs={['DEV-1']} onClose={() => undefined} />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    const tplSelect = await screen.findByRole('combobox', { name: '选择参数模板' });
    await user.click(tplSelect);
    expect(await screen.findByText(/断网独立模板（独立加载）/)).toBeInTheDocument();
    unmount();

    getSpy.mockClear();
    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <DeviceBatchConfigModal
                open
                selectedDeviceIDs={['DEV-1']}
                canReadStations={false}
                onClose={() => undefined}
              />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    await waitFor(() =>
      expect(getSpy).toHaveBeenCalledWith('/api/v1/admin/device-param-templates', { page: 1, page_size: 100 }, undefined),
    );
    expect(getSpy).not.toHaveBeenCalledWith('/api/v1/admin/stations', expect.anything(), expect.anything());
  });

  it('MobileDeviceConfig：支持跨 tab 校验跳转、pending 状态重新下发与 failed 提示区分', async () => {
    const user = userEvent.setup();
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) return makeConfigReply({ online: false, sync_status: 'pending' });
      return { items: [], total: 0, page: 1, page_size: 100 };
    });
    const postSpy = vi.spyOn(clientModule, 'apiPost').mockResolvedValue(
      makeConfigReply({ online: false, sync_status: 'pending' }),
    );
    const putSpy = vi.spyOn(clientModule, 'apiPut').mockResolvedValue(
      makeConfigReply({ online: true, sync_status: 'failed', last_error_msg: '设备应答错误' }),
    );

    render(
      <ConfigProvider>
        <AntApp>
          <MobileDeviceConfig deviceID="DEV-9001" canOperate onBack={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText('参数设置 · DEV-9001')).toBeInTheDocument();

    // pending 状态应显示重新下发按钮。
    const retryBtn = screen.getByRole('button', { name: /重新下发/ });
    await user.click(retryBtn);
    await waitFor(() => expect(postSpy).toHaveBeenCalledWith('/api/v1/admin/devices/DEV-9001/config/retry'));

    // 清空基础分组必填项后切换到心跳 tab 并提交，应自动跳回基础安全 tab 并提示错误。
    const floatSecInput = screen.getByLabelText('浮充持续时间（秒）');
    await user.clear(floatSecInput);
    await user.click(screen.getByRole('tab', { name: '心跳与控制' }));
    expect(await screen.findByText(/设备当前离线，仅在线设备可执行远程复位或升级/)).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    expect((await screen.findAllByText('请输入浮充时间')).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('tab', { name: '基础安全' })).toHaveAttribute('aria-selected', 'true');

    // 恢复输入并保存，设备返回 failed 时显示失败错误提示而非待同步提示。
    await user.type(floatSecInput, '1800');
    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    await waitFor(() => expect(putSpy).toHaveBeenCalled());
    expect(await screen.findAllByText('设备应答错误')).not.toHaveLength(0);
    expect(screen.queryByText(/待设备上线自动补发|已记为待同步/)).not.toBeInTheDocument();
  });

  it('DeviceConfigDrawer 与 MobileDeviceConfig：无期望配置时优先以实机快照预填，并定位跨字段校验失败分组', async () => {
    const user = userEvent.setup();
    const defaults = createDefaultDeviceConfigSpec();
    const reportedLocal = structuredClone(defaults.local);
    reportedLocal.password = 65432;
    reportedLocal.volume = 2;

    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) {
        return makeConfigReply({
          desired_version: 0,
          desired: null,
          reported_local: reportedLocal,
          reported_remove_power_deciwatts: 220,
          sync_status: 'unconfigured',
          local_sync_status: 'unconfigured',
          remove_power_sync_status: 'unconfigured',
          heartbeat_sync_status: 'unconfigured',
        });
      }
      return { items: [], total: 0, page: 1, page_size: 100 };
    });

    const { unmount } = render(
      <ConfigProvider>
        <AntApp>
          <DeviceConfigDrawer deviceID="DEV-9001" canOperate onClose={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText(/已优先按实机快照预填/)).toBeInTheDocument();
    expect(screen.getByLabelText('分体板密码')).toHaveValue('65432');

    // 设置充电中心跳 > 空闲心跳，收起心跳面板后点保存，应自动重新展开心跳面板并提示错误。
    const chargeHbInput = screen.getByLabelText('充电中心跳间隔（秒，0xA6）');
    await user.clear(chargeHbInput);
    await user.type(chargeHbInput, '60');
    const idleHbInput = screen.getByLabelText('空闲心跳间隔（秒，0xA6）');
    await user.clear(idleHbInput);
    await user.type(idleHbInput, '30');

    const hbHeader = screen.getByText('心跳周期（0xA6 空闲 / 充电双周期）');
    await user.click(hbHeader);
    await waitFor(() => expect(screen.getByLabelText('充电中心跳间隔（秒，0xA6）')).not.toBeVisible());
    await user.click(screen.getByRole('button', { name: /保存并下发/ }));

    expect(await screen.findByText('充电中心跳间隔不应大于空闲心跳间隔')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByLabelText('充电中心跳间隔（秒，0xA6）')).toBeVisible());
    unmount();

    // 移动端：同样优先以实机快照预填，跨字段心跳校验失败时从基础 tab 自动切到心跳与控制 tab。
    render(
      <ConfigProvider>
        <AntApp>
          <MobileDeviceConfig deviceID="DEV-9001" canOperate onBack={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText(/已按实机快照预填/)).toBeInTheDocument();
    expect(screen.getByLabelText('分体板密码')).toHaveValue('65432');
    await user.click(screen.getByRole('tab', { name: '心跳与控制' }));
    const mobChargeHb = await screen.findByLabelText('充电中心跳间隔（秒，0xA6）');
    const mobIdleHb = screen.getByLabelText('空闲心跳间隔（秒，0xA6）');
    await user.clear(mobChargeHb);
    await user.type(mobChargeHb, '60');
    await user.clear(mobIdleHb);
    await user.type(mobIdleHb, '30');

    await user.click(screen.getByRole('tab', { name: '基础安全' }));
    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    expect(await screen.findByText('充电中心跳间隔不应大于空闲心跳间隔')).toBeInTheDocument();
    expect(screen.getByRole('tab', { name: '心跳与控制' })).toHaveAttribute('aria-selected', 'true');
  });

  it('DeviceConfigDrawer 与 MobileDeviceConfig：无期望且无实机快照时保存需二次确认', async () => {
    const user = userEvent.setup();
    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url.endsWith('/config')) {
        return makeConfigReply({
          desired_version: 0,
          desired: null,
          reported_local: null,
          sync_status: 'unconfigured',
          local_sync_status: 'unconfigured',
          remove_power_sync_status: 'unconfigured',
          heartbeat_sync_status: 'unconfigured',
        });
      }
      return { items: [], total: 0, page: 1, page_size: 100 };
    });
    const putSpy = vi.spyOn(clientModule, 'apiPut').mockResolvedValue(makeConfigReply());

    const { unmount } = render(
      <ConfigProvider>
        <AntApp>
          <DeviceConfigDrawer deviceID="DEV-9001" canOperate onClose={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText(/表单为平台默认值，建议先从实机读取参数/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    expect((await screen.findAllByText('确认首次写入整表参数')).length).toBeGreaterThanOrEqual(1);
    expect(putSpy).not.toHaveBeenCalled();

    await user.click(screen.getByRole('button', { name: '确认下发' }));
    await waitFor(() => expect(putSpy).toHaveBeenCalledTimes(1));
    unmount();

    putSpy.mockClear();
    render(
      <ConfigProvider>
        <AntApp>
          <MobileDeviceConfig deviceID="DEV-9001" canOperate onBack={() => undefined} />
        </AntApp>
      </ConfigProvider>,
    );

    expect(await screen.findByText(/表单为平台默认值，建议先读取实机/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /保存并下发/ }));
    expect((await screen.findAllByText('确认首次写入整表参数')).length).toBeGreaterThanOrEqual(1);
    expect(putSpy).not.toHaveBeenCalled();

    await user.click(screen.getByRole('button', { name: '确认下发' }));
    await waitFor(() => expect(putSpy).toHaveBeenCalledTimes(1));
  });

  it('DeviceBatchConfigModal：存在 pending 异常或 failed 项时渲染告警标签', async () => {
    const user = userEvent.setup();
    seedSession('customer_ops', ['device.read', 'device.operate', 'station.read']);
    const defaults = createDefaultDeviceConfigSpec();

    vi.spyOn(clientModule, 'apiGet').mockImplementation(async (url: string) => {
      if (url === '/api/v1/admin/device-param-templates') {
        return {
          items: [
            {
              id: 9,
              name: '异常测试模板',
              protocol_adapter: 'dc589',
              description: null,
              config: defaults,
              created_by: 1,
              updated_by: 1,
              created_at: '2026-12-12T08:00:00Z',
              updated_at: '2026-12-12T08:00:00Z',
            },
          ],
          total: 1,
          page: 1,
          page_size: 100,
        };
      }
      return { items: [], total: 0 };
    });
    vi.spyOn(clientModule, 'apiPost').mockResolvedValue({
      total: 2,
      synced_count: 1,
      pending_count: 1,
      failed_count: 0,
      items: [
        { device_id: 'DEV-OK', online: true, sync_status: 'synced' },
        { device_id: 'DEV-ERR', online: true, sync_status: 'pending', error_msg: '设备网关暂不可达或响应超时，请稍后重试' },
      ],
    });

    render(
      <ConfigProvider>
        <AntApp>
          <MemoryRouter>
            <AdminSessionProvider>
              <DeviceBatchConfigModal open selectedDeviceIDs={['DEV-OK', 'DEV-ERR']} canReadStations={false} onClose={() => undefined} />
            </AdminSessionProvider>
          </MemoryRouter>
        </AntApp>
      </ConfigProvider>,
    );

    const tplSelect = await screen.findByRole('combobox', { name: '选择参数模板' });
    await user.click(tplSelect);
    await user.click(await screen.findByText('异常测试模板'));
    await user.click(screen.getByRole('button', { name: /确认快照下发/ }));

    expect(await screen.findByText('待同步（异常）')).toBeInTheDocument();
    expect(screen.getByText('设备网关暂不可达或响应超时，请稍后重试')).toBeInTheDocument();
  });
});
