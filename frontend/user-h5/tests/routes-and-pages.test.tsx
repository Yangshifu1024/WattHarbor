import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Link, MemoryRouter, useLocation } from 'react-router-dom';
import { describe, expect, it, vi } from 'vitest';
import { AppRoutes } from '../src/App';
import { SessionProvider } from '../src/api/SessionContext';
import { session } from '../src/api/session';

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

describe('H5 路由与核心页面交互', () => {
  it('扫码输入可完整粘贴长 HTTPS 二维码', async () => {
    const user = userEvent.setup();
    renderAt('/scan');
    const input = screen.getByLabelText('设备编号或端口码');
    const url = 'https://example.com/' + 'station/'.repeat(8) + '?code=DEV001';
    await user.click(input);
    await user.paste(url);
    expect(input).toHaveValue(url);
  });

  it('首页加载公开站点与公告，并在已登录时展示进行中订单横幅', async () => {
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.includes('/user/announcement/list')) {
          return jsonResponse(200, { code: 0, data: { items: [{ id: 1, title: '系统维护通知' }] } });
        }
        if (url.includes('/user/charge/ongoing')) {
          return jsonResponse(200, {
            code: 0,
            data: { order_no: 'ORD-100', business_status: 'charging', device_id: 'DEV001', port_no: 2 },
          });
        }
        if (url.includes('/user/station/nearby')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  id_text: '9223372036854775807',
                  name: '东区车棚',
                  address: '1 号楼西侧',
                  available_port_count: 6,
                },
              ],
            },
          });
        }
        return jsonResponse(404, { code: 404, message: 'not found' });
      }),
    );

    renderAt('/');
    expect(await screen.findByText('东区车棚')).toBeInTheDocument();
    expect(await screen.findByText('正在充电')).toBeInTheDocument();
    expect(await screen.findByText('公告 · 系统维护通知')).toBeInTheDocument();
  });

  it('入口 ?q= 参数与旧 /pages/... 路径均自动重定向到新路由', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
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
              items: [{ id: 7, name: '60 分钟', mode: 'duration', price_cents: 600, duration_minutes: 60 }],
            },
          });
        }
        return jsonResponse(200, { code: 0, data: { items: [] } });
      }),
    );

    renderAt('/?q=DEV00001%3A1');
    expect(await screen.findByText('充电设备')).toBeInTheDocument();
    expect(await screen.findByRole('button', { name: '按时长' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '按金额' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '按电量' })).not.toBeInTheDocument();
  });

  it('离开报修扫码页后忽略迟到的识别结果', async () => {
    let finish!: (value: Response) => void;
    vi.stubGlobal('fetch', vi.fn((url: string) => url.includes('/scan/resolve')
      ? new Promise<Response>((resolve) => { finish = resolve; })
      : Promise.resolve(jsonResponse(200, { code: 0, data: {} }))));
    function CurrentPath() { return <output data-testid="path">{useLocation().pathname}</output>; }
    const user = userEvent.setup();
    render(<SessionProvider><MemoryRouter initialEntries={['/scan?report_fault=1']}>
      <CurrentPath /><Link to="/phone">离开报修</Link><AppRoutes />
    </MemoryRouter></SessionProvider>);
    await user.type(screen.getByLabelText('设备编号或端口码'), 'DEMO');
    await user.click(screen.getByText('查询'));
    // 使用不同页面，确保扫码组件确实卸载。
    await user.click(screen.getByText('离开报修'));
    const destination = screen.getByTestId('path').textContent;
    expect(destination).not.toBe('/scan');
    await act(async () => finish(jsonResponse(200, { code: 0, data: { device_id: 'DEMO' } })));
    expect(screen.getByTestId('path').textContent).toBe(destination);
  });

  it('扫码结果页模式栏仅展示已配置套餐的模式并支持切换', async () => {
    const user = userEvent.setup();
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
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
              items: [
                { id: 1, name: '2 元充电', mode: 'amount', price_cents: 200, max_minutes: 480 },
                { id: 3, name: '1 度电量', mode: 'energy', price_cents: 150, energy_wh: 1000 },
              ],
            },
          });
        }
        return jsonResponse(200, { code: 0, data: { items: [] } });
      }),
    );

    renderAt('/scan-result?code=DEV00001%3A1');
    expect(await screen.findByRole('button', { name: '按金额' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '按电量' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '按时长' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /2 元充电/ })).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '按电量' }));
    expect(await screen.findByRole('button', { name: /1 度电量/ })).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: /1 度电量/ }));
    expect(screen.getByRole('button', { name: '预付 ¥1.50 并充电' })).toBeEnabled();
  });

  it('旧 /pages/announcement/list 路径重定向到公告页', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(200, {
          code: 0,
          data: { items: [{ id: '1', title: '春节服务公告', content: '正常运行', start_at: '2026-10-01T00:00:00Z' }], total: 1 },
        }),
      ),
    );
    renderAt('/pages/announcement/list');
    expect(await screen.findByText('春节服务公告')).toBeInTheDocument();
  });

  it('扫码结果页：选套餐、优惠券报价、确认并完成模拟支付后跳转充电页', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.spyOn(window, 'confirm').mockReturnValue(true);

    const calls: { url: string; body?: any }[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        const body = init?.body ? JSON.parse(String(init.body)) : undefined;
        calls.push({ url, body });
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
              items: [{ id: 7, name: '60 分钟套餐', mode: 'duration', price_cents: 600, duration_minutes: 60 }],
            },
          });
        }
        if (url.endsWith('/user/scan/coupon-quote')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              total_cents: 600,
              discount_cents: body?.coupon_grant_id === 5 ? 100 : 0,
              payable_cents: body?.coupon_grant_id === 5 ? 500 : 600,
              coupon_grant_id: body?.coupon_grant_id || 0,
              selection_reason: '',
              items: [
                {
                  grant_id: 5,
                  name: '立减 1 元',
                  discount_type: 'amount',
                  discount_cents: 100,
                  payable_cents: 500,
                  usable: true,
                  reason: '',
                },
              ],
            },
          });
        }
        if (url.endsWith('/user/scan/start')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              merchant_order_no: 'P12345',
              payable_cents: 500,
              expires_at: new Date(Date.now() + 60000).toISOString(),
              payment_params: { provider: 'simulation', prepay_id: 'SIMP12345' },
            },
          });
        }
        if (url.endsWith('/user/development/payments/confirm')) {
          return jsonResponse(200, { code: 0, data: { confirmed: true } });
        }
        if (url.includes('/user/charge/ongoing/snapshot')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'ORD-NEW',
              business_status: 'charging',
              device_id: 'DEV00001',
              port_no: 1,
              poll_continue: false,
              display: { show_power: true, show_energy: true },
            },
          });
        }
        if (url.includes('/user/charge/ongoing')) {
          return jsonResponse(200, { code: 0, data: { order_no: 'ORD-NEW', device_id: 'DEV00001', port_no: 1 } });
        }
        if (url.includes('/user/charge/history')) {
          return jsonResponse(200, { code: 0, data: { items: [] } });
        }
        if (url.includes('/user/charge/ORD-NEW')) {
          return jsonResponse(200, {
            code: 0,
            data: { order_no: 'ORD-NEW', payment: { order_no: 'P12345' } },
          });
        }
        return jsonResponse(200, { code: 0, data: { series: [] } });
      }),
    );

    renderAt('/scan-result?code=DEV00001%3A1');
    const offerBtn = await screen.findByRole('button', { name: /60 分钟套餐/ });
    await user.click(offerBtn);

    const couponBtn = await screen.findByRole('button', { name: /立减 1 元/ });
    await user.click(couponBtn);

    const payBtn = await screen.findByRole('button', { name: '预付 ¥5.00 并充电' });
    await user.click(payBtn);

    await waitFor(() => {
      expect(calls.some((c) => c.url.endsWith('/user/development/payments/confirm'))).toBe(true);
    });
    const startCall = calls.find((c) => c.url.endsWith('/user/scan/start'));
    expect(startCall?.body.offer_id).toBe(7);
    expect(startCall?.body.coupon_grant_id).toBe(5);
    expect(await screen.findByText('充电状态')).toBeInTheDocument();
  });

  it('扫码结果页支持选择钱包余额支付并直接进入充电，余额不足展示去充值入口', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.spyOn(window, 'confirm').mockReturnValue(true);

    let walletAvailable = 300;
    const calls: { url: string; body?: any }[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        const body = init?.body ? JSON.parse(String(init.body)) : undefined;
        calls.push({ url, body });
        if (url.endsWith('/user/wallet/balance')) {
          return jsonResponse(200, {
            code: 0,
            data: { balance_cents: walletAvailable, frozen_cents: 0, available_cents: walletAvailable, status: 'active' },
          });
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
            data: { port_id: 'DEV00001:1', items: [{ id: 7, mode: 'duration', name: '60 分钟套餐', price_cents: 600, duration_minutes: 60 }] },
          });
        }
        if (url.endsWith('/user/scan/coupon-quote')) {
          return jsonResponse(200, {
            code: 0,
            data: { total_cents: 600, discount_cents: 100, payable_cents: 500, coupon_grant_id: 5, items: [] },
          });
        }
        if (url.endsWith('/user/scan/start')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              merchant_order_no: 'P9001',
              pay_method: 'balance',
              paid: true,
              charge_order_no: 'ORD-BAL-1',
              payable_cents: 500,
              expires_at: new Date(Date.now() + 60000).toISOString(),
            },
          });
        }
        if (url.includes('/user/charge/ongoing/snapshot')) {
          return jsonResponse(200, {
            code: 0,
            data: { order_no: 'ORD-BAL-1', business_status: 'charging', device_id: 'DEV00001', port_no: 1, poll_continue: false },
          });
        }
        if (url.includes('/user/charge/ORD-BAL-1')) {
          return jsonResponse(200, { code: 0, data: { order_no: 'ORD-BAL-1' } });
        }
        return jsonResponse(200, { code: 0, data: { series: [] } });
      }),
    );

    const view = renderAt('/scan-result?code=DEV00001%3A1');
    await user.click(await screen.findByRole('button', { name: /60 分钟套餐/ }));
    expect(await screen.findByRole('button', { name: /去充值/ })).toBeInTheDocument();

    const balanceOpt = screen.getByRole('radio', { name: /钱包余额/ });
    await user.click(balanceOpt);
    expect(screen.getByRole('button', { name: '余额不足，请充值' })).toBeDisabled();

    walletAvailable = 1000;
    view.unmount();
    renderAt('/scan-result?code=DEV00001%3A1');
    await user.click(await screen.findByRole('button', { name: /60 分钟套餐/ }));
    await user.click(screen.getByRole('radio', { name: /钱包余额/ }));
    const submitBtn = await screen.findByRole('button', { name: '余额支付 ¥5.00 并充电' });
    expect(submitBtn).toBeEnabled();
    await user.click(submitBtn);

    await waitFor(() => {
      expect(calls.some((c) => c.url.endsWith('/user/scan/start'))).toBe(true);
    });
    const startCall = calls.find((c) => c.url.endsWith('/user/scan/start'));
    expect(startCall?.body.pay_method).toBe('balance');
    expect(calls.some((c) => c.url.endsWith('/user/development/payments/confirm'))).toBe(false);
    expect(await screen.findByText('充电状态')).toBeInTheDocument();
  });

  it('发票申请页显示订单计费金额，不提交客户端总额', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.spyOn(window, 'alert').mockImplementation(() => {});

    const posts: any[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (init?.method === 'POST') {
          const body = JSON.parse(String(init.body));
          posts.push({ url, body });
          return jsonResponse(200, { code: 0, data: { invoice_no: 'INV-1' } });
        }
        if (url.includes('/user/charge/history')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  order_id: 19,
                  order_no: 'ORD-19',
                  device_id: 'D-1',
                  business_status: 'completed',
                  total_fee_cents: 700,
                },
              ],
              total: 1,
            },
          });
        }
        if (url.includes('/user/charge/ORD-19')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'ORD-19',
              business_status: 'completed',
              total_cents: 650,
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    renderAt('/invoice/apply');
    const select = await screen.findByLabelText('选择已完成的充电订单');
    await waitFor(() => {
      expect(select.querySelectorAll('option').length).toBeGreaterThan(1);
    });
    await user.selectOptions(select, '0');
    expect(await screen.findByText('订单计费金额：¥6.50')).toBeInTheDocument();

    await user.type(screen.getByPlaceholderText('发票抬头'), '张三');
    await user.click(screen.getByRole('button', { name: '提交申请' }));

    await waitFor(() => {
      expect(posts.length).toBe(1);
    });
    expect(posts[0].body.order_no).toBe('ORD-19');
    expect(posts[0].body.total_cents).toBeUndefined();
    expect(posts[0].body.request_id).toMatch(/^[a-f0-9-]{36}$/);
  });

  it('设备报修页识别设备、提交报修并展开处理记录', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith('/user/scan/resolve')) {
          return jsonResponse(200, { code: 0, data: { kind: 'device', device_id: 'DEV-88' } });
        }
        if (url.endsWith('/user/device/report-fault') && init?.method === 'POST') {
          return jsonResponse(200, { code: 0, data: { id: '101', status: 'open' } });
        }
        if (url.includes('/user/device/fault-reports/101/history')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  event_id: 1,
                  event_type: 'reported',
                  from_status: '',
                  to_status: 'open',
                  created_at: '2026-10-01T08:00:00Z',
                  note: '用户提交',
                },
              ],
            },
          });
        }
        if (url.includes('/user/device/fault-reports')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  id: '101',
                  device_id: 'DEV-88',
                  status: 'open',
                  description: '插座松动',
                  created_at: '2026-10-01T08:00:00Z',
                },
              ],
              total: 1,
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    renderAt('/fault');
    await user.type(screen.getByLabelText('报修设备编号或端口码'), 'DEV-88');
    await user.click(screen.getByRole('button', { name: '识别报修设备' }));
    expect(await screen.findByText('设备编号 · DEV-88')).toBeInTheDocument();

    await user.type(screen.getByPlaceholderText('描述故障现象、发生时间和已尝试的处理方式'), '插座松动');
    await user.click(screen.getByRole('button', { name: '提交报修' }));
    expect(await screen.findByText(/报修已收到（101）/)).toBeInTheDocument();

    await user.click(await screen.findByRole('button', { name: '查看处理记录' }));
    expect(await screen.findByText(/已提交报修/)).toBeInTheDocument();
  });

  it('已完成订单详情页展示评价表单与订单服务操作网格，并可提交反馈', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });

    const feedbackPosts: any[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith('/user/charge/C202612090001/feedback') && init?.method === 'POST') {
          feedbackPosts.push(JSON.parse(String(init.body)));
          return jsonResponse(200, { code: 0, data: { submitted: true } });
        }
        if (url.endsWith('/user/charge/C202612090001')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'C202612090001',
              device_id: '5348240514082652',
              port_no: 1,
              station_name: '测试电站',
              business_status: 'completed',
              billing_status: 'done',
              refund_status: 'none',
              total_cents: 200,
              paid_cents: 200,
              refunded_cents: 0,
              feedback_submitted: false,
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    renderAt('/charge/detail?order_id=C202612090001');
    expect(await screen.findByText('订单评价与反馈')).toBeInTheDocument();
    expect(screen.getByLabelText('评分')).toBeInTheDocument();
    expect(screen.getByLabelText('类型')).toBeInTheDocument();
    expect(screen.getByText('订单服务')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '申请发票' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '账单列表' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '设备报修' })).toBeInTheDocument();

    await user.selectOptions(screen.getByLabelText('评分'), '3');
    await user.selectOptions(screen.getByLabelText('类型'), '2');
    await user.type(screen.getByPlaceholderText('说说充电体验或需要跟进的问题（选填）'), '充电速度稳定');
    await user.click(screen.getByRole('button', { name: '提交反馈' }));

    await waitFor(() => {
      expect(feedbackPosts.length).toBe(1);
    });
    expect(feedbackPosts[0]).toEqual({ rating: 4, category: 'suggestion', content: '充电速度稳定' });
    expect(await screen.findByText('我的评价与反馈')).toBeInTheDocument();
    expect(screen.getByText('待处理')).toBeInTheDocument();
    expect(screen.getByText('充电速度稳定')).toBeInTheDocument();
    expect(screen.getByText('已收到本订单反馈，运营方回复后会展示在这里。')).toBeInTheDocument();
  });

  it('已完成订单详情页展示管理员回复内容与状态', async () => {
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.endsWith('/user/charge/C202612090002')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'C202612090002',
              device_id: '5348240514082652',
              port_no: 1,
              station_name: '测试电站',
              business_status: 'completed',
              billing_status: 'done',
              refund_status: 'none',
              total_cents: 200,
              paid_cents: 200,
              refunded_cents: 0,
              feedback_submitted: true,
              feedback: {
                id: '12',
                rating: 5,
                category: 'suggestion',
                content: '车棚灯光可以更亮些',
                status: 'processed',
                reply_content: '感谢建议，已安排站点夜间补光巡检。',
                replied_at: '2026-12-09T12:00:00Z',
                created_at: '2026-12-09T10:00:00Z',
              },
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    renderAt('/charge/detail?order_id=C202612090002');
    expect(await screen.findByText('我的评价与反馈')).toBeInTheDocument();
    expect(screen.getByText('已回复')).toBeInTheDocument();
    expect(screen.getByText('车棚灯光可以更亮些')).toBeInTheDocument();
    expect(screen.getByText('官方回复')).toBeInTheDocument();
    expect(screen.getByText('感谢建议，已安排站点夜间补光巡检。')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '提交反馈' })).not.toBeInTheDocument();
  });

  it('我的反馈页支持旧路径重定向、状态筛选、展示官方回复及跳转订单详情', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    const queries: string[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        if (url.includes('/user/feedback')) {
          queries.push(url);
          if (url.includes('status=processed')) {
            return jsonResponse(200, {
              code: 0,
              data: {
                items: [
                  {
                    id: '2',
                    order_no: 'C202612090042',
                    device_id: 'DEV-1',
                    rating: 5,
                    category: 'suggestion',
                    content: '增加防雨棚',
                    status: 'processed',
                    reply_content: '已列入本月改造计划。',
                    replied_at: '2026-12-09T12:00:00Z',
                    created_at: '2026-12-09T09:00:00Z',
                  },
                ],
                total: 1,
                page: 1,
                page_size: 20,
              },
            });
          }
          return jsonResponse(200, {
            code: 0,
            data: {
              items: [
                {
                  id: '3',
                  order_no: 'C202612090043',
                  device_id: 'DEV-2',
                  rating: 4,
                  category: 'rating',
                  content: '整体不错',
                  status: 'pending',
                  reply_content: null,
                  replied_at: null,
                  created_at: '2026-12-09T11:00:00Z',
                },
                {
                  id: '2',
                  order_no: 'C202612090042',
                  device_id: 'DEV-1',
                  rating: 5,
                  category: 'suggestion',
                  content: '增加防雨棚',
                  status: 'processed',
                  reply_content: '已列入本月改造计划。',
                  replied_at: '2026-12-09T12:00:00Z',
                  created_at: '2026-12-09T09:00:00Z',
                },
              ],
              total: 2,
              page: 1,
              page_size: 20,
            },
          });
        }
        if (url.endsWith('/user/charge/C202612090042')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              order_no: 'C202612090042',
              device_id: 'DEV-1',
              port_no: 1,
              business_status: 'completed',
              billing_status: 'done',
              refund_status: 'none',
              feedback_submitted: true,
              feedback: {
                id: '2',
                rating: 5,
                category: 'suggestion',
                content: '增加防雨棚',
                status: 'processed',
                reply_content: '已列入本月改造计划。',
                replied_at: '2026-12-09T12:00:00Z',
                created_at: '2026-12-09T09:00:00Z',
              },
            },
          });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    renderAt('/pages/feedback/my');
    expect(await screen.findByText('增加防雨棚')).toBeInTheDocument();
    expect(screen.getByText('已列入本月改造计划。')).toBeInTheDocument();
    expect(screen.getByText('运营方处理中，回复后会展示在这里。')).toBeInTheDocument();

    await user.click(screen.getByRole('tab', { name: '已回复' }));
    await waitFor(() => {
      expect(queries.some((u) => u.includes('status=processed'))).toBe(true);
    });
    expect(screen.queryByText('整体不错')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '查看订单详情' }));
    expect(await screen.findByText('订单详情')).toBeInTheDocument();
    expect(await screen.findByText('已列入本月改造计划。')).toBeInTheDocument();
  });

  it('我的页面点击昵称展开编辑表单并可保存更新', async () => {
    const user = userEvent.setup();
    session.saveSession({ token: 'tok', refresh_token: 'ref' });
    let currentNickname = '电港用户';
    const nicknamePosts: any[] = [];

    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.endsWith('/user/profile/nickname') && init?.method === 'POST') {
          const body = JSON.parse(String(init.body));
          nicknamePosts.push(body);
          currentNickname = body.nickname;
          return jsonResponse(200, { code: 0, data: { updated: true } });
        }
        if (url.endsWith('/user/profile')) {
          return jsonResponse(200, {
            code: 0,
            data: {
              user_id: '1001',
              nickname: currentNickname,
              avatar_url: '',
              phone_bound: false,
              phone: '',
              registered_at: '2026-12-09T00:00:00Z',
              wallet: { status: 'active', available_cents: 500, frozen_cents: 0 },
              coupon_unused_count: 0,
            },
          });
        }
        if (url.includes('/user/charge/history')) {
          return jsonResponse(200, { code: 0, data: { items: [], total: 0 } });
        }
        return jsonResponse(200, { code: 0, data: {} });
      }),
    );

    const { container } = renderAt('/profile');
    const nameBtn = await screen.findByRole('button', { name: '电港用户' });
    await user.click(nameBtn);

    const form = container.querySelector('form.nickname-form');
    expect(form).not.toBeNull();
    const input = screen.getByLabelText('微信昵称');
    expect(screen.getByRole('button', { name: '保存' })).toHaveAttribute('data-variant', 'primary');
    expect(screen.getByRole('button', { name: '取消' })).toBeInTheDocument();

    await user.clear(input);
    await user.type(input, '新昵称');
    await user.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => {
      expect(nicknamePosts.length).toBe(1);
    });
    expect(nicknamePosts[0]).toEqual({ nickname: '新昵称' });
    expect(await screen.findByRole('button', { name: '新昵称' })).toBeInTheDocument();
  });
});
