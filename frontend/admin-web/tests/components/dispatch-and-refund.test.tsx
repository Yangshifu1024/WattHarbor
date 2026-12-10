import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App, ConfigProvider } from 'antd';
import { beforeEach, expect, it, vi } from 'vitest';

import * as client from '../../src/api/client';
import { ADMIN_PROFILE_KEY, ADMIN_SESSION_EPOCH_KEY, ADMIN_SESSION_EVENT } from '../../src/api/session';
import { AdminSessionProvider } from '../../src/context/AdminSessionContext';
import Casework from '../../src/pages/Casework';
import ManualRefund from '../../src/pages/ManualRefund';

beforeEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
});

function renderPage(element: React.ReactElement) {
  return render(<ConfigProvider><App><AdminSessionProvider>{element}</AdminSessionProvider></App></ConfigProvider>);
}

it('有派单权限的客服通过工单候选接口指派，列表先显示指派人名称', async () => {
  localStorage.setItem(ADMIN_PROFILE_KEY, JSON.stringify({
    admin_user_id: 5, role: 'customer_cs', permissions: ['fault.read', 'fault.dispatch'],
  }));
  const get = vi.spyOn(client, 'apiGet').mockImplementation(async (path) => {
    if (path.endsWith('/19/assignees')) return { items: [{ id: '9007199254740993', name: '巡检乙' }] };
    if (path.endsWith('/device-fault-reports')) return {
      total: 1,
      items: [{ id: '19', device_id: 'D19', fault_type: 'other', status: 'dispatched', assigned_to: '8', assignee_name: '巡检甲', images: [] }],
    };
    throw new Error('意外读取账号管理接口');
  });
  const user = userEvent.setup();
  renderPage(<Casework />);

  expect(await screen.findByText('巡检甲')).toBeVisible();
  await user.click(screen.getByRole('button', { name: '改派' }));
  await waitFor(() => expect(get).toHaveBeenCalledWith('/api/v1/admin/device-fault-reports/19/assignees', undefined, expect.any(AbortSignal)));
  expect(get.mock.calls.some(([path]) => path.includes('/admin-users'))).toBe(false);
});

it('会话变化关闭在途退款弹窗，旧响应不会清掉重试中的申请', async () => {
  localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, '旧会话');
  const first = Promise.withResolvers<{ created: boolean; refund_no: string; request_id: string }>();
  const retry = Promise.withResolvers<{ created: boolean; refund_no: string; request_id: string }>();
  const post = vi.spyOn(client, 'apiPost').mockReturnValueOnce(first.promise).mockReturnValueOnce(retry.promise);
  const user = userEvent.setup();
  const created = vi.fn();
  renderPage(<ManualRefund orderId={23} orderNo="C23" actorId="5" onCreated={created} />);

  await user.click(screen.getByRole('button', { name: '发起人工退款' }));
  await user.type(screen.getByRole('textbox', { name: '退款金额（元）' }), '1.23');
  await user.type(screen.getByRole('textbox', { name: '退款依据' }), '测试退款');
  await user.click(screen.getByRole('button', { name: '提交退款申请' }));
  const saved = localStorage.getItem('cp_manual_refund_5_23');
  expect(saved).toBeTruthy();

  act(() => {
    localStorage.setItem(ADMIN_SESSION_EPOCH_KEY, '新会话');
    window.dispatchEvent(new Event(ADMIN_SESSION_EVENT));
  });
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  await user.click(screen.getByRole('button', { name: '发起人工退款' }));
  await user.click(screen.getByRole('button', { name: '重试同一申请' }));
  expect(post).toHaveBeenCalledTimes(2);
  expect(post.mock.calls[0][1]).toEqual(post.mock.calls[1][1]);

  const requestID = JSON.parse(saved ?? '{}').request_id;
  await act(async () => first.resolve({ created: true, refund_no: 'MR23', request_id: requestID }));
  expect(created).not.toHaveBeenCalled();
  expect(localStorage.getItem('cp_manual_refund_5_23')).toEqual(saved);
  expect(screen.getByRole('button', { name: /关\s*闭/ })).toBeDisabled();

  await act(async () => retry.resolve({ created: false, refund_no: 'MR23', request_id: requestID }));
  expect(created).toHaveBeenCalledTimes(1);
  expect(localStorage.getItem('cp_manual_refund_5_23')).toBeNull();
});
