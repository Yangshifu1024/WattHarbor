// 隔离数据库已有迁移。只预置 START 与设备观测，后续由真实 Gateway/Central 进程通过内网 HTTP 和任务队列推进。
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { once } from 'node:events';
import { readFileSync } from 'node:fs';
import { createServer } from 'node:net';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';

async function addresses() {
  const listeners = [];
  try {
    for (let i = 0; i < 3; i++) {
      const listener = createServer().listen(0, '127.0.0.1');
      await once(listener, 'listening');
      listeners.push(listener);
    }
    return listeners.map(listener => '127.0.0.1:' + listener.address().port);
  } finally {
    await Promise.all(listeners.map(listener => new Promise(resolve => listener.close(resolve))));
  }
}

async function waitFor(description, check, processes) {
  const deadline = Date.now() + 60000;
  while (Date.now() < deadline) {
    if (processes.some(child => child.exitCode !== null || child.signalCode !== null)) {
      throw new Error(description + '期间服务提前退出');
    }
    if (await check()) return;
    await delay(400);
  }
  throw new Error(description + '超时');
}

async function call(url, body, token) {
  const response = await fetch(url, {
    method: 'POST', body: JSON.stringify(body), signal: AbortSignal.timeout(30000),
    headers: {'content-type': 'application/json', 'x-service-token': token},
  });
  const text = await response.text();
  assert.equal(response.status, 200, text.slice(0, 500));
  const reply = JSON.parse(text);
  assert.equal(reply.code, 0);
  return { data: reply.data, bytes: Buffer.byteLength(text) };
}

export async function testLongOrder(root, env, sql) {
  const build = execFileSync('cargo', ['build', '--locked', '-p', 'central', '-p', 'gateway', '--bins', '--tests', '--message-format=json'], {
    cwd: join(root, 'backend'), encoding: 'utf8', env, maxBuffer: 32 << 20,
  });
  const binaries = build.trim().split('\n').map(line => JSON.parse(line)).filter(record => record.executable);
  const gatewayBin = binaries.find(record => record.target.name === 'gateway' && !record.profile.test).executable;
  const centralTestBin = binaries.find(record => record.target.name === 'central' && record.profile.test).executable;
  // 模拟装载耗时超过 30 秒的情形；Central 的预算时钟与心跳共用同一个锚点。
  const scanUnix = Math.floor(Date.now() / 1000) - 60;
  const [gateway, central, publicAddr] = await addresses();
  const token = 'private-loopback-test';
  const serviceEnv = {
    ...env, SERVICE_TOKEN: token, MYSQL_CA_PATH: env.TEST_MYSQL_CA, DATABASE_URL_GATEWAY: env.TEST_GATEWAY_MYSQL_URL,
    DATABASE_URL_CENTRAL: env.TEST_MYSQL_URL, REDIS_CACHE_URL: env.TEST_REDIS_URL, REDIS_STREAM_URL: env.TEST_REDIS_URL,
    APP_HTTP_ADDR: publicAddr, CENTRAL_INTERNAL_ADDR: central, GATEWAY_INTERNAL_ADDR: gateway, DC589_ADDR: '127.0.0.1:0',
    CENTRAL_INTERNAL_URL: 'http://' + central, GATEWAY_REMOTE_URL: 'http://' + gateway, LOGIN_MODE: 'development',
    PAYMENT_MODE: 'simulation', JWT_SECRET: 'fixture-session-secret-at-least-32-bytes', RUST_LOG: 'warn',
  };
  const processes = [];
  try {
    processes.push(spawn(gatewayBin, [], {env: serviceEnv, stdio: 'inherit'}));
    processes.push(spawn(centralTestBin, ['--ignored', '--exact', 'tests::serve_long_order_fixture', '--nocapture'], {
      env: {...serviceEnv, TEST_LONG_ORDER_SCAN_UNIX: String(scanUnix)}, stdio: 'inherit',
    }));
    for (const addr of [gateway, publicAddr]) {
      await waitFor('等待服务就绪', async () => {
        try { return (await fetch('http://' + addr + '/health/ready', {signal: AbortSignal.timeout(2000)})).ok; }
        catch { return false; }
      }, processes);
    }
    sql(`SET @scan_unix = ${scanUnix};\n` + readFileSync(new URL('./fixtures/long-order.sql', import.meta.url), 'utf8'));
    const latest = sql("SELECT TIMESTAMPDIFF(SECOND,'1970-01-01 00:00:00',MAX(received_at)) FROM gateway_db.device_event WHERE device_id='long-order-fixture'");
    assert.equal(Number(latest), scanUnix - 4);
    assert.ok(Date.now() / 1000 - Number(latest) > 30);
    await call('http://' + central + '/api/v1/internal/charge-orders/auto-stop', {}, token);
    assert.equal(sql(`SELECT CONCAT_WS(',',b.reason,b.electric_cents,b.service_cents,TIMESTAMPDIFF(SECOND,c.started_at,b.cutoff_at))
      FROM central_db.charge_billing_cutoff b JOIN central_db.charge_order c ON c.id=b.charge_order_id
      WHERE c.id=91751001`), 'budget_exhausted,5000,0,156060');
    assert.equal(sql('SELECT COUNT(*) FROM gateway_db.charge_stop_command WHERE charge_order_id=91751001'), '1');

    // 设备在截止点后三秒才结束。除增加设备 END 事件外，不改订单、任务或费用状态。
    sql(`INSERT INTO gateway_db.device_event (event_key,protocol_name,device_id,event_type,port_no,received_at,event_json)
      SELECT SHA2('long-order-end',256),'dc589',device_id,'charge_end',1,started_at + INTERVAL 156063 SECOND,
        JSON_OBJECT('Type','charge_end','DeviceID',device_id,'Port',1,'OrderNumber',CAST(id AS CHAR),'ConsumerType',2,
          'StartedAt',DATE_FORMAT(started_at,'%Y-%m-%dT%H:%i:%sZ'),'EnergyMilliKWh',10405,'ChargedSeconds',156063,
          'EndedAt',DATE_FORMAT(started_at + INTERVAL 156063 SECOND,'%Y-%m-%dT%H:%i:%sZ'),
          'ReceivedAt',DATE_FORMAT(started_at + INTERVAL 156063 SECOND,'%Y-%m-%dT%H:%i:%sZ'))
      FROM central_db.charge_order WHERE id=91751001`);
    await waitFor('等待费用入账及出账单', () => sql('SELECT COUNT(*) FROM central_db.charge_bill WHERE charge_order_id=91751001') === '1', processes);
    assert.equal(sql(`SELECT CONCAT_WS(',', c.business_status,c.total_cents,b.total_cents,b.prepaid_cents,b.refund_cents,j.status,d.delivered,
      f.result_json->>'$.total_cents',JSON_LENGTH(e.meter_json,'$.segments'),JSON_LENGTH(f.result_json,'$.source.meter.segments'))
      FROM central_db.charge_order c JOIN central_db.charge_bill b ON b.charge_order_id=c.id
      JOIN central_db.charge_end_receipt e ON e.charge_order_id=c.id JOIN central_db.charge_fee_receipt f ON f.charge_order_id=c.id
      JOIN central_db.charge_billing_job j ON j.charge_order_id=c.id JOIN central_db.fee_delivery d ON d.charge_order_id=c.id
      WHERE c.id=91751001`), 'completed,5000,5000,5000,0,done,1,5000,10405,10404');

    // 同一批三个端口各 8000 条。校验真实序列化响应在限额内且三个端口仍各有最新读数。
    const [from, until] = sql(`SELECT DATE_FORMAT(started_at + INTERVAL 36075 SECOND,'%Y-%m-%dT%H:%i:%sZ'),
      DATE_FORMAT(started_at + INTERVAL 156060 SECOND,'%Y-%m-%dT%H:%i:%sZ') FROM central_db.charge_order WHERE id=91751001`).split('\t');
    const {data, bytes} = await call('http://' + gateway + '/api/v1/internal/charging-evidence', {
      live_until: until, requests: [1,2,3].map(port => ({device_id:'long-order-fixture',port_no:port,started_at:from})),
    }, token);
    assert.ok(bytes < 4 << 20);
    assert.equal(data.evidence.length,3);
    assert.ok(data.evidence.some(page => page.latest_only));
    for (const [index, page] of data.evidence.entries()) {
      assert.equal(page.samples.length, page.complete ? 8000 : 1);
      const last = page.samples.at(-1);
      assert.equal(Date.parse(last.ReceivedAt), Date.parse(until));
      assert.equal(last.ChargingPorts[0].Port, index + 1);
      assert.equal(last.ChargingPorts[0].ChargedSeconds, 156060);
      assert.equal(last.ChargingPorts[0].ChargedMWh, 10404000);
    }
    console.log('通过：长订单预算停机、结束回执、费用入账、账单及多端口实时读数');
  } finally {
    await Promise.all(processes.map(async child => {
      if (child.exitCode !== null || child.signalCode !== null) return;
      const exit = once(child, 'exit');
      child.kill('SIGTERM');
      const timer = setTimeout(() => child.kill('SIGKILL'), 5000);
      try { await exit; } finally { clearTimeout(timer); }
    }));
  }
}
