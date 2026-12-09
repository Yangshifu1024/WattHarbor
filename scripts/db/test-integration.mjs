// 在独立开发项目中初始化单库 wattharbor 与 Redis，再运行 Go 真库测试。
import { testLongOrder } from './long-order.mjs';
import { spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { fileURLToPath } from 'node:url';
import { join } from 'node:path';

const root = fileURLToPath(new URL('../..', import.meta.url));
const project = 'wattharbor-integration-' + randomBytes(8).toString('hex');
const work = mkdtempSync(join(tmpdir(), 'wattharbor-integration-'));
const override = join(work, 'compose.yaml');
const compose = ['compose', '-p', project, '-f', 'deploy/composer/compose.dev.yaml', '-f', override];

function execCompose(args, capture = false) {
  const child = spawnSync('docker', [...compose, ...args], {
    cwd: root, encoding: 'utf8', stdio: capture ? ['ignore', 'pipe', 'inherit'] : 'inherit',
  });
  if (child.error || child.status !== 0) throw new Error(`Docker Compose 执行失败：${args.join(' ')}`);
  return child.stdout?.trim();
}

function port(service, internalPort) {
  const address = execCompose(['port', service, String(internalPort)], true);
  if (!/^127\.0\.0\.1:\d+$/.test(address)) {
    throw new Error(`测试服务 ${service} 未分配回环端口`);
  }
  return address.split(':')[1];
}

function database(host, port, name) {
  return `mysql://wattharbor:wattharbor_dev@${host}:${port}/${name}`;
}

writeFileSync(override, `services:
  mysql:
    volumes: !override []
    tmpfs: [/var/lib/mysql, /var/run/mysqld]
    ports: !override
      - {target: 3306, host_ip: 127.0.0.1}
  redis-cache:
    ports: !override
      - {target: 6379, host_ip: 127.0.0.1}
`);

try {
  execCompose(['up', '-d', '--wait', 'mysql', 'redis-cache']);
  const mysqlPort = port('mysql', 3306);
  const redisPort = port('redis-cache', 6379);
  const env = {
    ...process.env,
    TEST_MYSQL_URL: database('127.0.0.1', mysqlPort, 'wattharbor'),
    TEST_REDIS_URL: `redis://127.0.0.1:${redisPort}/0`,
  };
  const migrated = spawnSync('go', ['run', './cmd/central', 'migrate'], {
    cwd: join(root, 'backend'),
    env: {
      ...env,
      DATABASE_URL: env.TEST_MYSQL_URL,
    },
    stdio: 'inherit',
  });
  if (migrated.error || migrated.status !== 0) throw new Error('测试数据库迁移失败');

  const tested = spawnSync('make', ['test-integration'], {
    cwd: root, env, stdio: 'inherit',
  });
  if (tested.error || tested.status !== 0) {
    throw new Error('Go 真库测试失败');
  }
  await testLongOrder(root, env, input => {
    const result = spawnSync('docker', [...compose, 'exec', '-T', 'mysql', 'sh', '-ec',
      'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --protocol=TCP --default-character-set=utf8mb4 -uwattharbor -N -B -r'],
      {cwd: root, input, encoding: 'utf8', stdio: ['pipe','pipe','inherit']});
    if (result.error || result.status !== 0) throw new Error('执行长订单测试 SQL 失败');
    return result.stdout.trim();
  });
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
} finally {
  try {
    execCompose(['down', '--volumes']);
  } catch (error) {
    console.error(`${error.message}，测试项目为 ${project}`);
    process.exitCode = 1;
  }
  rmSync(work, { recursive: true, force: true });
}
