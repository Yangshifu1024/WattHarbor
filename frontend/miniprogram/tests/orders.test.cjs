const { controllerPath, controllerSource, sessionSource } = require('./source.cjs');
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { createRequire } = require('node:module');

function page(name, app, wxOverride={}) {
  let definition;
  const filename = controllerPath('pages/charge/'+name+'.js');
  const context = { getApp: () => app, Page: value => { definition = value; }, require: createRequire(filename), wx: { stopPullDownRefresh() {}, navigateTo() {},...wxOverride } };
  vm.runInNewContext(controllerSource(filename), context, { filename });
  const instance = { ...definition, data: JSON.parse(JSON.stringify(definition.data)), _generation: 0, _gone: false };
  instance.setData = data => Object.assign(instance.data, data);
  return instance;
}
const item = id => ({ order_id: id, order_no: 'ORDER_'+id, status: 'completed', total_fee_cents: 55, refund_status: 'none' });
test('pending payment detail stays read-only and opens scan instead of prepay',()=>{
 const controller=fs.readFileSync(controllerPath('pages/charge/detail.js'),'utf8');
 const view=fs.readFileSync(path.join(path.dirname(controllerPath('pages/charge/detail.js')),'detail.tsx'),'utf8');
 assert.equal(controller.includes('/prepay'),false);
 assert.equal(typeof page('detail',{globalData:{token:'test'},request(){throw new Error('unexpected');}}).pay,'undefined');
 assert.equal(view.includes('/prepay'),false);
 assert.equal(view.includes('event("pay"'),false);
 assert.equal(view.includes('{"继续付款"}'),false);
 assert.match(view,/pending_payment/);
 assert.match(view,/返回扫码/);
 const urls=[];
 const p=page('detail',{globalData:{token:'test'},request(){throw new Error('unexpected');}},{navigateTo:o=>urls.push(o.url)});
 p.data.order={...item(1),status:'pending_payment'};
 p.goScan();
 assert.deepEqual(urls,['/pages/scan/scan']);
});

test('history paginates and retains previous page on a recoverable load error', async () => {
  let fail = false;
  const app = { globalData: { token: 'test' }, request: async (_,__,query) => {
    if (fail) throw new Error('连接失败');
    return { items: [item(query.page)], total: 2 };
  }};
  const p = page('history',app);
  await p.load(true); fail = true; await p.load(false);
  assert.equal(p.data.page,1); assert.equal(p.data.items.length,1); assert.equal(p.data.error,'连接失败');
  fail=false; await p.load(false);
  assert.equal(p.data.page,2); assert.equal(p.data.items.length,2); assert.equal(p.data.items[0].totalText,'¥0.55');
});
test('a stale response cannot replace a newer status filter', async () => {
  const pending=[];
  const p=page('history',{globalData:{token:'test'},request:()=>new Promise(resolve=>pending.push(resolve))});
  const first=p.load(true); p.data.statusIndex=2; const second=p.load(true);
  pending[1]({items:[item(2)],total:1}); await second;
  pending[0]({items:[item(1)],total:1}); await first;
  assert.equal(p.data.items[0].order_id,2);
});
test('detail invoice entry forwards the current order number', () => {
  const urls = [];
  const p = page('detail', { globalData: { token: 'test' }, request: async () => item(1) }, { navigateTo: options => urls.push(options.url) });
  p.invoice();
  assert.equal(urls.length, 0);
  p.data.order = { ...item(1), order_no: 'ORD/9' };
  p.invoice();
  assert.deepEqual(urls, ['/pages/invoice/apply?order_no=ORD%2F9']);
});
test('logged out history does not request protected orders', async () => {
  const p=page('history',{globalData:{token:''},request:()=>{throw new Error('unexpected request');}});
  await p.load(true); assert.equal(p.data.needsLogin,true); assert.equal(p.data.items.length,0);
});
test('detail clears old data on errors and ignores results after unload', async () => {
  const pending=[];
  const p=page('detail',{globalData:{token:'test'},request:()=>new Promise((resolve,reject)=>pending.push({resolve,reject}))});
  p._orderId='123'; const first=p.load(); pending[0].resolve(item(123)); await first;
  assert.equal(p.data.order.order_id,123);
  const second=p.load(); pending[1].reject(new Error('订单不存在')); await second;
  assert.equal(p.data.order,null); assert.equal(p.data.error,'订单不存在');
  const third=p.load(); p.onUnload(); pending[2].resolve(item(123)); await third;
  assert.equal(p.data.order,null);
});

test('detail loads historical curve series and renders PowerCurve component', async () => {
  const view = fs.readFileSync(path.join(path.dirname(controllerPath('pages/charge/detail.js')), 'detail.tsx'), 'utf8');
  assert.match(view, /import \{ PowerCurve \} from "\.\.\/\.\.\/runtime\/PowerCurve"/);
  assert.match(view, /<PowerCurve\b[^>]*samplingIntervalSeconds=\{curve\?\.sampling_interval_seconds\}/);

  const p = page('detail', {
    globalData: { token: 'test' },
    request: async (_method, url, query) => {
      assert.equal(url, '/user/charge/ORDER_9/curve');
      assert.deepEqual(JSON.parse(JSON.stringify(query)), { granularity: 'auto' });
      return {
        granularity: '15min',
        sampling_interval_seconds: 900,
        series: [
          { ts: '2026-10-08T00:00:00Z', power_w: 1500, temperature_c: 32, voltage_v: 221, current_a: 6.8 },
        ],
        summary: { total_kwh: 1.25 },
      };
    },
  });
  p.data.order = { ...item(9), order_no: 'ORDER_9', status: 'completed' };
  await p.loadCurve();
  assert.equal(p.data.curveError, '');
  assert.equal(p.data.curve.sampling_interval_seconds, 900);
  assert.equal(p.data.curve.series[0].power_w_avg, 1500);
  assert.equal(p.data.curve.summary.total_kwh, 1.25);
});

