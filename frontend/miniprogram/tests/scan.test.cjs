const { controllerPath, controllerSource, sessionSource } = require('./source.cjs');
const test=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const path=require('node:path');
const vm=require('node:vm');
const {createRequire}=require('node:module');

function page(name,app,wx={}){
 const filename=controllerPath(`pages/${name}/${name}.js`);let definition;
 vm.runInNewContext(controllerSource(filename),{getApp:()=>app,Page:value=>definition=value,require:createRequire(filename),wx:{stopPullDownRefresh(){},...wx}},{filename});
 const p={...definition,data:structuredClone(definition.data)};p.setData=value=>Object.assign(p.data,value);p.onLoad({code:'DEV00001%3A1'});return p;
}
const port=(n,status='idle')=>({port_id:`DEV00001:${n}`,port_code:`DEV00001:${n}`,device_id:'DEV00001',port_no:n,port_status:status,device_status:'enabled',online:true,available:status==='idle'});
const offer={id:7,station_id:1,code:'P60',name:'60 分钟套餐',mode:'duration',price_cents:600,duration_minutes:60};
const checkout=()=>({merchant_order_no:'PAY_TEST',payable_cents:600,expires_at:new Date(Date.now()+60000).toISOString(),payment_params:{timeStamp:'1234567890',nonceStr:'nonce',package:'prepay_id=test',signType:'RSA',paySign:'signed'}});
function app(token='t'){
 const calls=[];const result={globalData:{token},_generation:0,calls,login:async()=>{result.globalData.token='t';result._generation++;},request:async(method,url,body,auth)=>{
  calls.push({method,url,body,auth});
  if(url.endsWith('/resolve'))return {kind:'port',device_id:'DEV00001',device_status:'enabled',port:port(1)};
  if(url.endsWith('/offers'))return {port_id:'DEV00001:1',items:[offer]};
  if(url.endsWith('/port'))return port(1);
  if(url.endsWith('/coupon-quote'))return {total_cents:600,discount_cents:0,payable_cents:600,coupon_grant_id:0,electric_cents:0,service_cents:0,selection_reason:'',items:[]};
  return checkout();
 }};return result;
}
async function selectedPage(application,wx={}){const p=page('scan-result',application,wx);await p.onShow();await p.selectOffer({currentTarget:{dataset:{id:7}}});return p;}

test('scanner forwards raw QR and anonymous device discovery does not log in',async()=>{
 const routes=[];const application=app('');let logins=0;application.login=async()=>{logins++;};
 const p=page('scan',application,{scanCode:options=>options.success({result:'DEV00001:1'}),navigateTo:options=>{routes.push(options.url);options.success();}});
 await p.scan();assert.equal(logins,0);assert.equal(routes[0],'/pages/scan-result/scan-result?code=DEV00001%3A1');
});
test('device and port responses use the current nested gateway contract',async()=>{
 const application=app('');application.request=async(_method,url)=>url.endsWith('/resolve')?{kind:'device',device_id:'DEV00001',device_status:'enabled',ports:[port(1),port(2,'fault')]}:url.endsWith('/port')?port(1):{port_id:'DEV00001:1',items:[offer]};
 const p=page('scan-result',application);await p.onShow();assert.equal(p.data.ports[0].statusLabel,'空闲');assert.equal(p.data.ports[1].selectable,false);
 await p.selectPort({currentTarget:{dataset:{id:'DEV00001:1'}}});assert.equal(p.data.selected.port_no,1);assert.equal(p.data.offers[0].priceText,'¥6.00');
});
test('anonymous port browsing requests offers without login',async()=>{
 const application=app('');const p=page('scan-result',application);await p.onShow();assert.equal(p.data.selected.port_no,1);assert.equal(p.data.offers.length,1);assert.equal(application.calls.length,2);assert.ok(application.calls.every(call=>call.auth===false));
});
test('payment checks login after offer selection and submits only the configured offer ID',async()=>{
 const application=app('');let paid=0;const routes=[];
 const p=await selectedPage(application,{showModal:options=>options.success({confirm:true}),requestPayment:options=>{paid++;options.success({});},navigateTo:options=>routes.push(options.url),reLaunch:options=>routes.push(options.url)});
 await p.pay();assert.equal(paid,1);assert.equal(application._generation,1);
 const start=application.calls.find(call=>call.url.endsWith('/start'));
 assert.equal(start.body.offer_id,7);assert.equal(start.body.port_id,'DEV00001:1');assert.match(start.body.client_request_id,/^[0-9a-f-]{36}$/);
 assert.equal(start.body.estimated_kwh,undefined);assert.equal(start.body.estimated_minutes,undefined);
 assert.equal(routes[0],'/pages/charge/charging?payment_no=PAY_TEST&device_id=DEV00001&port_no=1');assert.equal(p.data.paymentNo,'PAY_TEST');
});
test('cancelled WeChat UI retries the same payment intent without a second start',async()=>{
 const application=app();let payments=0;
 const p=await selectedPage(application,{showModal:options=>options.success({confirm:true}),requestPayment:options=>{payments++;if(payments===1)options.fail({errMsg:'requestPayment:fail cancel'});else options.success({});},navigateTo:()=>{}});
 await p.pay();assert.match(p.data.paymentNotice,/取消/);await p.pay();
 assert.equal(application.calls.filter(call=>call.url.endsWith('/start')).length,1);assert.equal(payments,2);
});
test('uncertain start reuses its request ID and cannot silently change the offer',async()=>{
 const application=app();const ids=[];application.request=async(method,url,body,auth)=>{
  if(url.endsWith('/resolve'))return {kind:'port',device_id:'DEV00001',device_status:'enabled',port:port(1)};
  if(url.endsWith('/offers'))return {port_id:'DEV00001:1',items:[offer]};
  if(url.endsWith('/coupon-quote'))return {total_cents:600,discount_cents:0,payable_cents:600,coupon_grant_id:0,selection_reason:'',items:[]};
  ids.push(body.client_request_id);throw new Error('network timeout');
 };
 const p=await selectedPage(application,{showModal:options=>options.success({confirm:true})});await p.pay();await p.pay();
 assert.equal(ids.length,2);assert.equal(ids[0],ids[1]);assert.equal(p.data.startAttempted,true);assert.match(p.data.paymentNotice,/timeout/);
 p.selectOffer({currentTarget:{dataset:{id:7}}});assert.equal(p._requestID,ids[0]);
});
test('disabled device is visible after scanning and never loads offers or starts payment',async()=>{
 const application=app('');application.request=async(_method,url)=>{application.calls.push(url);return {kind:'port',device_id:'DEV00001',device_status:'disabled',port:{...port(1),device_status:'disabled',available:true}};};
 const p=page('scan-result',application);await p.onShow();
 assert.equal(p.data.deviceStatusLabel,'已禁用');assert.match(p.data.deviceNotice,/暂停服务/);
 assert.equal(p.data.selected.selectable,false);assert.equal(p.data.selected.statusLabel,'已禁用');assert.equal(p.data.offers.length,0);
 await p.pay();assert.equal(application.calls.length,1);
});
test('operation change when selecting a port disables all device ports',async()=>{
 const application=app('');application.request=async(_method,url)=>url.endsWith('/resolve')?{kind:'device',device_id:'DEV00001',device_status:'enabled',ports:[port(1),port(2)]}:{...port(1),device_status:'disabled',available:true};
 const p=page('scan-result',application);await p.onShow();await p.selectPort({currentTarget:{dataset:{id:'DEV00001:1'}}});
 assert.equal(p.data.deviceStatusLabel,'已禁用');assert.ok(p.data.ports.every(p=>!p.selectable));assert.equal(p.data.offers.length,0);
});
test('offline ports show offline even if physical status is idle',()=>{
 const {portView}=require('../miniprogram/utils/scan');const p=portView({...port(1),device_status:'enabled',online:false,available:true});
 assert.equal(p.statusLabel,'离线');assert.equal(p.selectable,false);
});
test('missing or inconsistent operating status cannot default to enabled',async()=>{
 for(const result of [{kind:'port',device_id:'DEV00001',port:port(1)},{kind:'port',device_id:'DEV00001',device_status:'enabled',port:{...port(1),device_status:'disabled'}}]){
  const application=app('');application.request=async()=>result;const p=page('scan-result',application);await p.onShow();
  assert.equal(p.data.selected,null);assert.equal(p.data.offers.length,0);assert.ok(p.data.error);
 }
});

test('selected coupon submits the server grant and shows the server payable',async()=>{
 const quote={total_cents:600,electric_cents:0,service_cents:0,discount_cents:100,payable_cents:500,coupon_grant_id:5,selection_reason:'',items:[{grant_id:5,name:'立减',discount_type:'amount',discount_cents:100,payable_cents:500,usable:true,reason:''}]};
 const application=app();let modal='';
 application.request=async(_method,url,body)=>{
  application.calls.push({url,body});
  if(url.endsWith('/resolve'))return {kind:'port',device_id:'DEV00001',device_status:'enabled',port:port(1)};
  if(url.endsWith('/offers'))return {port_id:'DEV00001:1',items:[offer]};
  if(url.endsWith('/coupon-quote'))return body.coupon_grant_id===5?quote:{...quote,discount_cents:0,payable_cents:600,coupon_grant_id:0};
  return checkout();
 };
 const p=await selectedPage(application,{showModal:options=>{modal=options.content;options.success({confirm:true});},requestPayment:options=>options.success({}),reLaunch(){}});
 await p.selectCoupon({currentTarget:{dataset:{id:'5'}}});
 assert.equal(p.data.quote.payable_cents,500);
 assert.equal(p.data.quote.discount_cents,100);
 assert.equal(p.data.coupons[0].payableText,'¥5.00');
 await p.pay();
 assert.match(modal,/支付 ¥5\.00/);
 const start=application.calls.find(call=>call.url.endsWith('/start'));
 assert.equal(start.body.coupon_grant_id,5);
 assert.equal(start.body.discount_cents,undefined);
});

test('simulation payment parameters preserve new P Snowflake numbers and historical PAY numbers',()=>{
 const {paymentParams}=require('../miniprogram/utils/payment');
 for(const merchantOrderNo of ['P9223372036854775807','P12345','PAYabcdef0123456789','PAYWABCDEF0123456789']){
  const parsed=paymentParams({provider:'simulation',prepay_id:'SIM'+merchantOrderNo});
  assert.deepEqual(parsed,{provider:'simulation',merchantOrderNo});
 }
});

test('non-finite payment expiry is treated as expired and does not call WeChat pay', async () => {
 const application = app();
 application.request = async (method, url, body, auth) => {
  application.calls.push({ method, url, body, auth });
  if (url.endsWith('/resolve')) return { kind: 'port', device_id: 'DEV00001', device_status: 'enabled', port: port(1) };
  if (url.endsWith('/offers')) return { port_id: 'DEV00001:1', items: [offer] };
  return { ...checkout(), expires_at: 'not-a-date' };
 };
 let paid = 0;
 const p = await selectedPage(application, {
  showModal: options => options.success({ confirm: true }),
  requestPayment: () => { paid++; },
 });
 await p.pay();
 assert.equal(paid, 0);
 assert.equal(p.data.canRetryPayment, false);
 assert.match(p.data.paymentNotice, /过期/);
});

test('simulation payment parameters reject malformed P numbers rather than returning a different order',()=>{
 const {paymentParams}=require('../miniprogram/utils/payment');
 for(const prepay_id of ['SIMP0','SIMP1234','SIMP012345','SIMP12345suffix','SIMP12345678901234567890','SIMP1e19']){
  assert.throws(()=>paymentParams({provider:'simulation',prepay_id}),/支付参数异常/);
 }
});

test('balance payment submits pay_method=balance and launches charging by charge_order_no without wx.requestPayment', async () => {
 let wxPaid = 0;
 const routes = [];
 const application = app();
 application.request = async (method, url, body, auth) => {
  application.calls.push({ method, url, body, auth });
  if (url.endsWith('/wallet/balance')) return { balance_cents: 1200, frozen_cents: 0, available_cents: 1200, status: 'active' };
  if (url.endsWith('/resolve')) return { kind: 'port', device_id: 'DEV00001', device_status: 'enabled', port: port(1) };
  if (url.endsWith('/offers')) return { port_id: 'DEV00001:1', items: [offer] };
  if (url.endsWith('/coupon-quote')) return { total_cents: 600, discount_cents: 100, payable_cents: 500, coupon_grant_id: 5, items: [] };
  return { merchant_order_no: 'P9001', pay_method: 'balance', paid: true, charge_order_no: 'ORD-BAL-1', payable_cents: 500, expires_at: new Date(Date.now() + 60000).toISOString() };
 };
 const p = await selectedPage(application, {
  showModal: options => options.success({ confirm: true }),
  requestPayment: () => { wxPaid++; },
  reLaunch: options => routes.push(options.url),
 });
 await p.selectCoupon({ currentTarget: { dataset: { id: '5' } } });
 assert.equal(p.data.balanceInsufficient, false);
 p.selectPayMethod({ currentTarget: { dataset: { method: 'balance' } } });
 assert.equal(p.data.submitLabel, '余额支付 ¥5.00 并充电');
 await p.pay();
 assert.equal(wxPaid, 0);
 const start = application.calls.find(c => c.url.endsWith('/scan/start'));
 assert.equal(start.body.pay_method, 'balance');
 assert.equal(routes[0], '/pages/charge/charging?order_id=ORD-BAL-1&device_id=DEV00001&port_no=1');
});

test('balance payment blocks submission when available balance is below payable cents', async () => {
 const application = app();
 application.request = async (method, url, body, auth) => {
  application.calls.push({ method, url, body, auth });
  if (url.endsWith('/wallet/balance')) return { balance_cents: 300, frozen_cents: 0, available_cents: 300, status: 'active' };
  if (url.endsWith('/resolve')) return { kind: 'port', device_id: 'DEV00001', device_status: 'enabled', port: port(1) };
  if (url.endsWith('/offers')) return { port_id: 'DEV00001:1', items: [offer] };
  if (url.endsWith('/coupon-quote')) return { total_cents: 600, discount_cents: 0, payable_cents: 600, coupon_grant_id: 0, items: [] };
  throw new Error('should not invoke scan/start when balance is insufficient');
 };
 const p = await selectedPage(application, {
  showModal: options => options.success({ confirm: true }),
 });
 p.selectPayMethod({ currentTarget: { dataset: { method: 'balance' } } });
 assert.equal(p.data.balanceInsufficient, true);
 assert.equal(p.data.balanceBlocked, true);
 assert.equal(p.data.submitLabel, '余额不足，请充值');
 await p.pay();
 assert.equal(application.calls.some(c => c.url.endsWith('/scan/start')), false);
 assert.match(p.data.paymentNotice, /余额不足/);
});
