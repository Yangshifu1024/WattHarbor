const { controllerPath, controllerSource, sessionSource } = require('./source.cjs');
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function loadPage(relativePath, app, wx = {}) {
  let page;
  vm.runInNewContext(controllerSource(controllerPath(relativePath)), {
    require: require('node:module').createRequire(controllerPath(relativePath)),
    getApp: () => app,
    Page: value => { page = value; },
    wx: { showToast() {}, showModal({ success }) { success?.({ confirm: true }); }, navigateBack() {}, setClipboardData({ success }) { success?.(); }, ...wx },
    Date, Promise, setImmediate,
  });
  page.setData = (value, callback) => { Object.assign(page.data, value); callback?.(); };
  page._generation = 0;
  page._gone = false;
  return page;
}

// 从 miniprogram/app.json 读取页面清单。
function registeredPages(root) {
  const filename = path.join(root, 'miniprogram', 'app.json');
  const config = JSON.parse(fs.readFileSync(filename, 'utf8'));
  assert.ok(Array.isArray(config?.pages) && config.pages.length > 0, 'app.json 未声明任何页面');
  return config.pages;
}

test('every registered native page has JS, WXML, and JSON files', () => {
  const root = path.join(__dirname, '..');
  for (const name of registeredPages(root)) {
    const base = path.join(root, 'miniprogram', name);
    assert.ok(fs.existsSync(`${base}.wxml`), `${name} WXML missing`);
    assert.ok(fs.existsSync(`${base}.json`), `${name} JSON missing`);
    assert.ok(fs.existsSync(`${base}.js`), `${name} JS missing`);
  }
});

test('the page list has no second copy that can drift from app.json', () => {
  const root = path.join(__dirname, '..');
  assert.ok(!fs.existsSync(path.join(root, 'miniprogram', 'app-manifest.json')), 'app-manifest.json 不应存在，页面清单只以 app.json 为准');
});

test('coupon list requests the selected status and paginates without dropping prior rows', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, request: async (_method, _url, query) => { calls.push(query); return { items: [{ grant_id: query.page, name: '券', discount_type: 'amount', discount_value_cents: 500, min_charge_cents: 0, expired_at: '2026-10-01T00:00:00Z', status: 'unused' }], total: 2 }; } };
  const page = loadPage('pages/coupons/my.js', app);
  await page.load(true);
  await page.load(false);
  assert.deepEqual(calls.map(call => [call.status, call.page, call.page_size]), [['unused', 1, 20], ['unused', 2, 20]]);
  assert.equal(page.data.items.length, 2);
});

test('慢定位返回后使用等待期间选择的半径', async () => {
  let locate;
  const calls = [];
  const page = loadPage('pages/stations/nearby.js', {
    request: async (_method, _url, query) => { calls.push(query); return { items: [] }; },
  }, { getLocation: options => { locate = options; } });
  page.onLoad();
  const ready = page.locate();
  page.pickRadius({ currentTarget: { dataset: { idx: 2 } } });
  locate.success({ latitude: 31, longitude: 121 });
  await ready;
  assert.equal(calls.length, 1);
  assert.equal(calls[0].radius_km, 10);
  assert.equal(page.data.latitude, 31);
});

test('phone binding sends only the one-time WeChat authorization code', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, _generation: 3, request: async (...args) => { calls.push(args); return { bound: true }; } };
  const page = loadPage('pages/profile/phone.js', app);
  await page.onGetPhoneNumber({ detail: { code: 'wx-one-time-code' } });
  assert.equal(JSON.stringify(calls[0]), JSON.stringify(['POST', '/user/phone/bind', { code: 'wx-one-time-code' }]));
  assert.equal(page.data.bound, true);
  assert.equal(page.data.notice, '手机号已通过微信验证并绑定。');
});

test('phone binding does not post when the user declines authorization', async () => {
  let called = false;
  const app = { globalData: { token: 'token' }, _generation: 0, request: async () => { called = true; } };
  const page = loadPage('pages/profile/phone.js', app);
  await page.onGetPhoneNumber({ detail: { errMsg: 'getPhoneNumber:fail user deny' } });
  assert.equal(called, false);
  assert.match(page.data.error, /取消|未取得/);
});

test('开票确定失败后允许更正，网络结果未知时保留原申请', async () => {
  const posts = [];
  const app = { globalData: { token: 'test' }, _generation: 1, request: async (_m, _u, body) => {
    posts.push(body);
    throw Object.assign(new Error('请求失败'), { status: posts.length === 1 ? 422 : 503 });
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  page.data.selected = { order_no: 'A' };
  page.onTitle({ detail: { value: '甲' } });
  await page.submit();
  assert.equal(page.data.frozen, false);
  page.onTitle({ detail: { value: '乙' } });
  await page.submit();
  assert.equal(page.data.frozen, true);
  await page.submit();
  assert.equal(posts[1].title, '乙');
  assert.notEqual(posts[0].request_id, posts[1].request_id);
  assert.deepEqual(posts[1], posts[2]);
});

test('invoice application derives the payable amount from the server order detail', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url, body) => {
    calls.push({ method, url, body });
    if (method === 'POST') return { invoice_no: 'INV-1' };
    if (url === '/user/charge/history') return { items: [{ order_id: 19, order_no: 'ORD-19', device_id: 'D-1', business_status: 'completed', payment_status: 'paid', total_fee_cents: 700 }] };
    return { order_no: 'ORD-19', business_status: 'completed', payment_status: 'partial_refunded', total_cents: 650, payment: {paid_cents:700,refunded_cents:50} };
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.loadOrders();
  await page.loadOrderDetail(page.data.orders[0]);
  assert.equal(page.data.selected.amount_cents, 650);
  page.onTitle({ detail: { value: '张三' } });
  await page.submit();
  const post = calls.find(call => call.method === 'POST');
  assert.equal(post.body.order_no, 'ORD-19');
  assert.match(post.body.request_id, /^[a-f0-9-]{36}$/);
  assert.equal(post.body.total_cents, undefined);
  assert.equal(page.data.notice, '发票申请已提交，编号 INV-1');
});

test('invoice apply pages completed orders and preselects the route order', async () => {
  const calls = [];
  const completed = (id, cents = 100) => ({ order_id: id, order_no: 'ORD-' + id, device_id: 'D-' + id, business_status: 'completed', payment_status: 'paid', total_cents: cents });
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url, query) => {
    calls.push({ method, url, query });
    if (url === '/user/charge/history') {
      if (query.page === 1) {
        return {
          items: [completed(1), { order_no: 'SKIP', business_status: 'charging', total_cents: 10, device_id: 'D' }, { order_no: 'ZERO', business_status: 'completed', total_cents: 0, device_id: 'D' }, completed('TARGET', 650)],
          total: 2, page: 1, page_size: query.page_size,
        };
      }
      return { items: [completed(3)], total: 2, page: 2, page_size: query.page_size };
    }
    return { order_no: 'ORD-TARGET', business_status: 'completed', payment_status: 'paid', total_cents: 650, device_id: 'D-TARGET' };
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.onLoad({ order_no: 'ORD-TARGET' });
  assert.equal(calls[0].query.business_status, 'completed');
  assert.equal(calls[0].query.page, 1);
  assert.equal(calls[0].query.page_size, 20);
  assert.equal(page.data.orders.map(order => order.order_no).join(','), 'ORD-1,ORD-TARGET');
  assert.equal(page.data.orderIndex, 1);
  assert.equal(page.data.selected.order_no, 'ORD-TARGET');
  assert.equal(page.data.selected.amount_cents, 650);
  assert.equal(page.data.selected.amountText, '6.50');
  assert.equal(calls.filter(call => call.url === '/user/charge/ORD-TARGET').length, 1);
});

test('invoice apply pins an order that is not on the loaded page', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url, query) => {
    calls.push({ method, url, query });
    if (url === '/user/charge/history') {
      const page = query.page;
      const items = Array.from({ length: page === 1 ? 20 : 5 }, (_, index) => {
        const id = (page - 1) * 20 + index + 1;
        return { order_id: id, order_no: 'OLD-' + id, device_id: 'D', business_status: 'completed', payment_status: 'paid', total_fee_cents: 80 };
      });
      if (page === 2) items.push({ order_id: 99, order_no: 'ORD/EARLY', device_id: 'D-9', business_status: 'completed', payment_status: 'partial_refunded', total_cents: 80 });
      return { items, total: 25, page, page_size: query.page_size };
    }
    if (url === '/user/charge/ORD%2FEARLY' || url === '/user/charge/ORD/EARLY') {
      return { order_no: 'ORD/EARLY', device_id: 'D-9', business_status: 'completed', payment_status: 'paid', refund_status: 'processing', total_cents: 80 };
    }
    throw new Error('unexpected ' + url);
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.onLoad({ order_no: 'ORD/EARLY' });
  assert.equal(page.data.orders[0].order_no, 'ORD/EARLY');
  assert.equal(page.data.orders.length, 21);
  assert.equal(page.data.hasMore, true);
  assert.equal(page.data.orderIndex, 0);
  assert.equal(page.data.selected.order_no, 'ORD/EARLY');
  assert.equal(page.data.selected.amount_cents, 80);
  assert.equal(calls.filter(call => String(call.url).includes('ORD')).length, 1);
  await page.loadMore();
  assert.equal(calls.at(-1).query.page, 2);
  assert.equal(calls.at(-1).query.business_status, 'completed');
  assert.equal(page.data.orders[0].order_no, 'ORD/EARLY');
  assert.equal(page.data.orders.filter(order => order.order_no === 'ORD/EARLY').length, 1);
  assert.equal(page.data.orders.length, 26);
  assert.equal(page.data.hasMore, false);
  assert.equal(page.data.selected.order_no, 'ORD/EARLY');
});

test('invoice apply leaves a non-invoiceable routed order unselected', async () => {
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url) => {
    if (url === '/user/charge/history') return { items: [{ order_id: 1, order_no: 'ORD-1', device_id: 'D', business_status: 'completed', payment_status: 'paid', total_cents: 100 }], total: 1 };
    return { order_no: 'ORD-OPEN', business_status: 'charging', payment_status: 'paid', total_cents: 100, device_id: 'D' };
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.onLoad({ order_no: 'ORD-OPEN' });
  assert.equal(page.data.selected, null);
  assert.equal(page.data.orderIndex, -1);
  assert.equal(page.data.orders.map(order => order.order_no).join(','), 'ORD-1');
  assert.match(page.data.error, /费用为零|尚未完成/);
});

test('invoice apply clears preferred route order when the signed-in session changes', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url, query) => {
    calls.push({ method, url, query });
    if (url === '/user/charge/history') return { items: [], total: 0, page: 1, page_size: query.page_size };
    if (url === '/user/charge/ORD-A') return { order_no: 'ORD-A', business_status: 'completed', payment_status: 'paid', total_cents: 200, device_id: 'D-A' };
    throw new Error('unexpected ' + url);
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.onLoad({ order_no: 'ORD-A' });
  assert.equal(page.data.selected.order_no, 'ORD-A');
  calls.length = 0;
  page.onHide();
  app._generation = 2;
  page.onShow();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(page._preferredOrderNo, '');
  assert.equal(page.data.selected, null);
  assert.equal(page.data.error, '');
  assert.equal(calls.some(call => call.url === '/user/charge/history'), true);
  assert.equal(calls.some(call => call.url.includes('ORD-A')), false);
});

test('invoice apply distinguishes empty page with more pages from truly empty order list', async () => {
  const app = { globalData: { token: 'token' }, _generation: 1, request: async (method, url, query) => {
    if (url === '/user/charge/history') {
      if (query.page === 1) {
        return {
          items: Array.from({ length: 20 }, (_, index) => ({
            order_id: index + 1, order_no: 'ZERO-' + (index + 1), device_id: 'D', business_status: 'completed', payment_status: 'paid', total_cents: 0,
          })),
          total: 25, page: 1, page_size: query.page_size,
        };
      }
      return {
        items: [{ order_id: 21, order_no: 'ORD-21', device_id: 'D-21', business_status: 'completed', payment_status: 'paid', total_cents: 320 }],
        total: 25, page: 2, page_size: query.page_size,
      };
    }
    throw new Error('unexpected ' + url);
  } };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.onLoad({});
  assert.equal(page.data.orders.length, 0);
  assert.equal(page.data.hasMore, true);
  const view = fs.readFileSync(path.join(path.dirname(controllerPath('pages/invoice/apply.js')), 'apply.wxml'), 'utf8');
  assert.match(view, /!orders\.length\s*&&\s*!hasMore/);
  assert.match(view, /!orders\.length\s*&&\s*hasMore/);
  assert.match(view, /当前页暂无可申请开票的订单，可点击“加载更多”继续查找/);
  await page.loadMore();
  assert.equal(page.data.orders.map(order => order.order_no).join(','), 'ORD-21');
  assert.equal(page.data.hasMore, false);
});

test('invoice application blocks an order with zero settled fees', async () => {
  const app = { globalData: { token: 'token' }, _generation: 1, request: async () => ({ order_no: 'ORD-20', status: 'refunded', total_cents: 0, payment: {paid_cents:650,refunded_cents:650} }) };
  const page = loadPage('pages/invoice/apply.js', app);
  await page.loadOrderDetail({ order_id: 20 });
  assert.equal(page.data.selected, null);
  assert.match(page.data.error, /费用为零/);
});

test('fault report sends the selected device and a constrained category', async () => {
  const calls = [];
  const app = { globalData: { token: 'token' }, _generation: 2, request: async (method, url, value) => {
    calls.push({ method, url, value });
    if (method === 'POST') return { id: '8996759476100806145', status: 'open' };
    if (url.endsWith('/8996759476100806145/history')) return { items: [{ event_type: 'fixed', from_status: 'dispatched', to_status: 'fixed', note: '更换连接器后恢复', created_at: '2026-09-27T10:00:00Z' }], total: 1 };
    return { items: [{ id: '8996759476100806145', status: 'fixed' }], total: 1 };
  } };
  const page = loadPage('pages/dev/fault.js', app);
  page._deviceId = 'DEV_01';
  page.onDescription({ detail: { value: '接口没有响应' } });
  await page.submit();
  const submit = calls.find(call => call.method === 'POST');
  assert.equal(JSON.stringify(submit.value), JSON.stringify({ device_id: 'DEV_01', fault_type: 'mechanical', description: '接口没有响应' }));
  assert.ok(calls.some(call => call.method === 'GET' && call.url === '/user/device/fault-reports'));
  await page.toggleHistory({ currentTarget: { dataset: { reportId: '8996759476100806145' } } });
  assert.ok(calls.some(call => call.method === 'GET' && call.url === '/user/device/fault-reports/8996759476100806145/history'));
  assert.equal(page.data.reportHistory[0].eventText, '已标记修复');
  assert.equal(page.data.reportHistory[0].note, '更换连接器后恢复');
  assert.match(page.data.notice, /已收到（8996759476100806145）/);
  assert.equal(page.data.reports[0].report_id, '8996759476100806145');
});

test('announcement upstream failures remain visible and never become an empty success', async () => {
  const app = { globalData: { token: 'token' }, request: async () => { throw new Error('admin service unavailable'); } };
  const page = loadPage('pages/announcement/list.js', app);
  await page.load();
  assert.equal(page.data.items.length, 0);
  assert.equal(page.data.error, 'admin service unavailable');
});

test('announcement page paginates with deduplication, retains existing rows on loadMore errors, and drops stale page results on refresh', async () => {
  const queries = [];
  let failSecondPage = false;
  const app = {
    globalData: { token: '' },
    request: async (_method, url, query, auth) => {
      queries.push({ url, query, auth });
      if (query.page === 1) {
        return {
          items: [
            { id: 3, title: '公告三', content: 'C3', start_at: '2026-10-03T00:00:00Z' },
            { id: 2, title: '公告二', content: 'C2', start_at: '2026-10-02T00:00:00Z' },
          ],
          total: 3,
        };
      }
      if (failSecondPage) throw new Error('翻页超时');
      return {
        items: [
          { id: 2, title: '公告二（重叠）', content: 'C2', start_at: '2026-10-02T00:00:00Z' },
          { id: 1, title: '公告一', content: 'C1', start_at: '2026-10-01T00:00:00Z' },
        ],
        total: 3,
      };
    },
  };
  const page = loadPage('pages/announcement/list.js', app);
  await page.load(true);
  assert.deepEqual(JSON.parse(JSON.stringify(queries[0])), { url: '/user/announcement/list', query: { page: 1, page_size: 20 }, auth: false });
  assert.equal(page.data.items.length, 2);
  assert.equal(page.data.page, 1);
  assert.equal(page.data.hasMore, true);

  failSecondPage = true;
  await page.onReachBottom();
  assert.equal(page.data.items.length, 2);
  assert.equal(page.data.page, 1);
  assert.equal(page.data.loadMoreError, '翻页超时');
  assert.equal(page.data.error, '');
  assert.equal(page.onReachBottom(), undefined);

  failSecondPage = false;
  await page.loadMore();
  assert.equal(page.data.loadMoreError, '');
  assert.deepEqual(Array.from(page.data.items, i => i.id), [3, 2, 1]);
  assert.equal(page.data.page, 2);
  assert.equal(page.data.hasMore, false);

  const pending = [];
  const raceApp = {
    globalData: { token: '' },
    request: (_m, _u, query) => new Promise((resolve) => pending.push({ page: query.page, resolve })),
  };
  const racePage = loadPage('pages/announcement/list.js', raceApp);
  const firstLoad = racePage.load(true);
  pending.shift().resolve({ items: [{ id: 10, title: '十', content: 'x', start_at: '2026-10-03T00:00:00Z' }], total: 2 });
  await firstLoad;

  const stalePage2 = racePage.loadMore();
  const refresh = racePage.load(true);
  pending[1].resolve({ items: [{ id: 20, title: '最新', content: 'new', start_at: '2026-10-04T00:00:00Z' }], total: 1 });
  await refresh;
  pending[0].resolve({ items: [{ id: 9, title: '过期第二页', content: 'old', start_at: '2026-10-01T00:00:00Z' }], total: 2 });
  await stalePage2;
  assert.deepEqual(Array.from(racePage.data.items, i => i.id), [20]);
  assert.equal(racePage.data.hasMore, false);
});

test('announcement onShow after hide restarts an in-flight load instead of sticking', async () => {
  const pending = [];
  const app = {
    globalData: { token: '' },
    request: () => new Promise((resolve) => pending.push(resolve)),
  };
  const page = loadPage('pages/announcement/list.js', app);
  const first = page.onShow();
  assert.equal(page.data.loading, true);
  assert.equal(pending.length, 1);

  page.onHide();
  const second = page.onShow();
  assert.equal(pending.length, 2);
  assert.equal(page.data.loading, true);

  pending[0]({ items: [{ id: 1, title: '过期', content: 'old', start_at: '2026-10-01T00:00:00Z' }], total: 1 });
  await first;
  assert.equal(page.data.loading, true);
  assert.equal(page.data.items.length, 0);

  pending[1]({ items: [{ id: 2, title: '新公告', content: 'new', start_at: '2026-10-02T00:00:00Z' }], total: 1 });
  await second;
  assert.equal(page.data.loading, false);
  assert.equal(page.data.error, '');
  assert.deepEqual(Array.from(page.data.items, (item) => item.id), [2]);
  assert.equal(page.data.hasMore, false);
});

test('my feedback page loads replies, filters by status, paginates, and navigates to order detail', async () => {
  const calls = [];
  const navigated = [];
  const app = {
    globalData: { token: 'token' },
    request: async (method, url, query) => {
      calls.push({ method, url, query });
      if (query.status === 'processed') {
        return {
          items: [
            {
              id: '2',
              order_no: 'ORD-42',
              rating: 5,
              category: 'suggestion',
              content: '增加雨棚',
              status: 'processed',
              reply_content: '已安排站场评估改造',
              replied_at: '2026-12-09T12:00:00Z',
              created_at: '2026-12-09T09:00:00Z',
            },
          ],
          total: 1,
        };
      }
      return {
        items: [
          {
            id: String(query.page),
            order_no: 'ORD-' + query.page,
            rating: 4,
            category: 'rating',
            content: '不错',
            status: 'pending',
            reply_content: null,
            replied_at: null,
            created_at: '2026-12-09T08:00:00Z',
          },
        ],
        total: 2,
      };
    },
  };
  const page = loadPage('pages/feedback/my.js', app, { navigateTo: (opts) => navigated.push(opts.url) });
  await page.load(true);
  assert.equal(page.data.items.length, 1);
  assert.equal(page.data.items[0].statusText, '待处理');
  await page.loadMore();
  assert.equal(page.data.items.length, 2);

  await page.onStatus({ detail: { value: 2 } });
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls.at(-1).query.status, 'processed');
  assert.equal(page.data.items.length, 1);
  assert.equal(page.data.items[0].statusText, '已回复');
  assert.equal(page.data.items[0].reply_content, '已安排站场评估改造');

  page.openOrder({ currentTarget: { dataset: { orderNo: 'ORD-42' } } });
  assert.equal(navigated[0], '/pages/charge/detail?order_id=ORD-42');
});

test('charge detail formats order feedback and updates local feedback summary after submit', async () => {
  const app = {
    globalData: { token: 'token' },
    _generation: 1,
    request: async (method) => {
      if (method === 'GET') {
        return {
          order_no: 'ORD-90',
          business_status: 'completed',
          payment_status: 'paid',
          feedback_submitted: true,
          feedback: {
            id: '9',
            rating: 5,
            category: 'complaint',
            content: '枪头略紧',
            status: 'processed',
            reply_content: '已更换端口插头',
            replied_at: '2026-12-09T13:00:00Z',
            created_at: '2026-12-09T10:00:00Z',
          },
        };
      }
      return { submitted: true, feedback_id: 10 };
    },
  };
  const detailPage = loadPage('pages/charge/detail.js', app);
  detailPage._orderId = 'ORD-90';
  await detailPage.load();
  assert.equal(detailPage.data.order.feedback.statusText, '已回复');
  assert.equal(detailPage.data.order.feedback.categoryText, '投诉');
  assert.equal(detailPage.data.order.feedback.reply_content, '已更换端口插头');

  detailPage.setData({
    order: { order_no: 'ORD-91', business_status: 'completed', feedback_submitted: false },
    feedbackContent: '速度很快',
  });
  await detailPage.submitFeedback();
  assert.equal(detailPage.data.order.feedback_submitted, true);
  assert.equal(detailPage.data.order.feedback.statusText, '待处理');
  assert.equal(detailPage.data.order.feedback.content, '速度很快');
});


test('附近站点追加后续页，刷新重置为第一页', async () => {
  const page = loadPage('pages/stations/nearby.js', {
    request: async (_method, _url, query) => ({ items: [{ id: query.page ?? 1 }], has_more: !query.page }),
  });
  await page.load();
  await page.loadMore();
  assert.equal(page.data.items.map(item => item.id).join(','), '1,2');
  assert.equal(page.data.hasMore, false);
  await page.load();
  assert.equal(page.data.items.length, 1);
});
