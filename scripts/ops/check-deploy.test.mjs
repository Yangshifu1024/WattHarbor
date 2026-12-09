import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { main, validateDeployment } from './check-deploy.mjs';

const caddyText = readFileSync(new URL('../../deploy/caddy/Caddyfile', import.meta.url), 'utf8').replace(/\r\n/g, '\n');

function configuration() {
  const runtime = 'mysql://wattharbor_app:fixture-app-password@mysql:3306/wattharbor';
  const rootPassword = 'fixture-root-password';
  const socket = { type: 'volume', source: 'mysql-socket', target: '/var/run/mysqld' };
  const fixturePort = port => ({ target: port, published: String(port), protocol: 'tcp' });
  const healthy = { condition: 'service_healthy' };
  const runtimeEnv = {
    SERVICE_TOKEN: 'fixture-service-token',
    REDIS_STREAM_URL: 'redis://:fixture-stream-password@stream:6379/0',
    MYSQL_CA_PATH: '',
  };
  const completed = { condition: 'service_completed_successfully' };
  return {
    services: {
      mysql: {
        environment: {
          MYSQL_ROOT_PASSWORD: rootPassword, MYSQL_ROOT_HOST: 'localhost',
          MYSQL_DATABASE: 'wattharbor', MYSQL_USER: 'wattharbor', MYSQL_PASSWORD: 'fixture-migrate-password',
        },
        volumes: [socket],
      },
      migrate: {
        image: 'fixture-central',
        command: ['migrate'],
        environment: {
          DATABASE_URL: 'mysql://wattharbor:fixture-migrate-password@mysql:3306/wattharbor',
          MYSQL_CA_PATH: '',
        },
        depends_on: { mysql: healthy },
      },
      'provision-runtime': {
        network_mode: 'none',
        environment: { MYSQL_ROOT_PASSWORD: rootPassword, DB_APP_PASSWORD: 'fixture-app-password', MYSQL_SOCKET: '/var/run/mysqld/mysqld.sock' },
        volumes: [{ ...socket, read_only: true }],
        depends_on: { migrate: completed },
      },
      gateway: {
        image: 'fixture-gateway',
        environment: {
          ...runtimeEnv,
          DATABASE_URL: runtime,
          CENTRAL_INTERNAL_URL: 'http://central:8081',
          GATEWAY_INTERNAL_ADDR: '0.0.0.0:8082',
        },
        depends_on: { 'provision-runtime': completed, stream: healthy },
        healthcheck: { test: ['CMD', 'wget', '-qO', '/dev/null', 'http://127.0.0.1:8082/health/ready'] },
        ports: [fixturePort(9100)],
      },
      central: {
        image: 'fixture-central',
        environment: {
          ...runtimeEnv,
          DATABASE_URL: runtime,
          CENTRAL_INTERNAL_ADDR: '0.0.0.0:8081',
          GATEWAY_REMOTE_URL: 'http://gateway:8082',
          JWT_SECRET: 'fixture-session-secret-at-least-32-bytes',
          WECHAT_APPID: 'wx_fixture',
          WECHAT_SECRET: 'fixture-login-secret',
          REDIS_CACHE_URL: 'redis://:fixture-cache-password@cache:6379/0',
          ADMIN_TRUSTED_PROXIES: '172.30.82.2',
        },
        depends_on: { 'provision-runtime': completed, cache: healthy, stream: healthy, gateway: { condition: 'service_started' } },
        healthcheck: { test: ['CMD', 'wget', '-qO', '/dev/null', 'http://127.0.0.1:8080/health/ready'] },
        ports: [],
        networks: { default: null, edge: null },
      },
      cache: {
        environment: { REDISCLI_AUTH: 'fixture-cache-password' },
        command: ['redis-server', '--appendonly', 'no', '--maxmemory-policy', 'allkeys-lru', '--requirepass', 'fixture-cache-password'],
        healthcheck: { test: ['CMD', 'redis-cli', 'ping'] },
      },
      stream: {
        environment: { REDISCLI_AUTH: 'fixture-stream-password' },
        command: ['redis-server', '--appendonly', 'yes', '--appendfsync', 'everysec', '--maxmemory-policy', 'noeviction', '--requirepass', 'fixture-stream-password'],
        healthcheck: { test: ['CMD', 'redis-cli', 'ping'] },
        volumes: [{ type: 'volume', source: 'monolith-stream', target: '/data' }],
      },
      'admin-web': { image: 'fixture-admin-web', networks: { frontend: null } },
      'user-h5': { image: 'fixture-user-h5', networks: { frontend: null } },
      caddy: {
        environment: { PUBLIC_DOMAIN: 'fixture.example', NO_PROXY: 'central,admin-web,user-h5', no_proxy: 'central,admin-web,user-h5' },
        ports: [fixturePort(80), fixturePort(443)],
        networks: { edge: { ipv4_address: '172.30.82.2' }, public: {}, frontend: {} },
        depends_on: { central: healthy, 'admin-web': healthy, 'user-h5': healthy },
      },
    },
    networks: { edge: { internal: true, ipam: { config: [
      { subnet: '172.30.82.0/24', ip_range: '172.30.82.128/25' },
    ] } }, public: {}, frontend: { internal: true } },
  };
}

function validate(value, options = {}) {
  return validateDeployment(value, { caddyText, ...options });
}

test('canonical deployment topology passes', () => {
  assert.doesNotThrow(() => validate(configuration()));
});

for (const [label, change, message] of [
  ['missing Central', value => { delete value.services.central; }, 'Missing service: central.'],
  ['extra legacy process', value => { value.services['wattharbor-worker'] = {}; }, 'Production contains an unexpected service.'],
  ['frontend joins data network', value => { value.services['admin-web'].networks.default = {}; }, 'admin-web must join only the frontend network.'],
  ['Central HTTP exposure', value => { value.services.central.ports.push({ target: 8080, published: '8080' }); }, 'Unexpected published ports on central.'],
  ['storage exposed', value => { value.services.mysql.ports = [{ target: 3306, published: '3306' }]; }, 'Unexpected published ports on mysql.'],
  ['extra migration schema arg', value => { value.services.migrate.command = ['migrate', '--schema', 'all']; }, 'migrate must run unified migrations.'],
  ['migration skipped', value => { delete value.services['provision-runtime'].depends_on.migrate; }, 'Provisioning must finish after migrations and before the backend starts.'],
  ['provisioning skipped', value => { delete value.services.central.depends_on['provision-runtime']; }, 'Provisioning must finish after migrations and before the backend starts.'],
  ['provisioning with network access', value => { delete value.services['provision-runtime'].network_mode; }, 'provision-runtime must run without network access or extra arguments.'],
  ['provisioning with invalid socket', value => { value.services['provision-runtime'].volumes[0].read_only = false; }, 'provision-runtime must use the shared MySQL socket mounted read-only.'],
  ['Caddy starts before readiness', value => { value.services.caddy.depends_on.central = { condition: 'service_started' }; }, 'Caddy must wait for Central readiness.'],
  ['root credentials in app', value => { value.services.central.environment.MYSQL_ROOT_PASSWORD = 'fixture-sensitive-root'; }, 'central must not receive MySQL root credentials.'],
  ['migration credentials in app', value => { value.services.central.environment.DATABASE_URL = value.services.migrate.environment.DATABASE_URL; }, 'central must use the runtime account for mysql/wattharbor.'],
  ['one role with a different schema', value => { value.services.gateway.environment.DATABASE_URL += '_other'; }, 'gateway.DATABASE_URL must match the Central database URL.'],
  ['cache redirected to stream', value => { value.services.central.environment.REDIS_CACHE_URL = value.services.central.environment.REDIS_STREAM_URL; }, 'REDIS_CACHE_URL must use the cache service.'],
  ['Caddy upstream with proxy enabled', value => { delete value.services.caddy.environment.NO_PROXY; }, 'Caddy must connect directly to its upstreams.'],
  ['evictable event stream', value => { value.services.stream.command[6] = 'allkeys-lru'; }, 'stream must use noeviction and appendonly=yes.'],
  ['ephemeral event stream', value => { delete value.services.stream.volumes; }, 'stream must fsync every second and store its AOF on a named volume.'],
  ['public proxy network', value => { value.networks.edge.internal = false; }, 'Caddy requires the internal edge network and a fixed IPv4 address.'],
  ['dynamic allocation of the fixed proxy address', value => { value.networks.edge.ipam.config[0].ip_range = '172.30.82.0/25'; }, 'The edge dynamic allocation range must exclude the fixed Caddy address.'],
  ['entire subnet trust', value => { value.services.central.environment.ADMIN_TRUSTED_PROXIES = '172.30.82.0/24'; }, 'Central must trust only the fixed Caddy proxy address.'],
  ['invalid Gateway internal address', value => { value.services.gateway.environment.CENTRAL_INTERNAL_URL = 'http://127.0.0.1:8081'; }, 'The two internal listeners and the shared service token must be configured.'],
  ['mismatched CA path across services', value => { value.services.gateway.environment.MYSQL_CA_PATH = '/run/wattharbor/mysql-ca.pem'; }, 'migrate, central and gateway must share the same MYSQL_CA_PATH.'],
  ['missing shared CA mount when MYSQL_CA_PATH set', value => {
    for (const name of ['migrate', 'central', 'gateway']) value.services[name].environment.MYSQL_CA_PATH = '/run/wattharbor/mysql-ca.pem';
  }, 'migrate must mount the same MySQL CA read-only.'],
  ['mismatched stream', value => { value.services.gateway.environment.REDIS_STREAM_URL = 'redis://other:6379'; }, 'Gateway and Central must use the same Redis stream.'],
  ['unexpected edge member', value => { value.services.stream.networks = { edge: {} }; }, 'Only Central and Caddy may join the edge network.'],
  ['Caddy connected to data network', value => { value.services.caddy.networks.default = {}; }, 'Caddy needs separate edge, frontend and public networks; Central must join edge.'],
]) {
  test(`deployment rejects ${label}`, () => {
    const value = configuration();
    change(value);
    assert.throws(() => validate(value, { configOnly: true }), { message });
  });
}

test('optional MYSQL_CA_PATH passes when shared CA is mounted read-only', () => {
  const value = configuration();
  const caMount = { type: 'bind', source: '/tmp/fixture/tls/ca.pem', target: '/run/wattharbor/mysql-ca.pem', read_only: true };
  for (const name of ['migrate', 'central', 'gateway']) {
    value.services[name].environment.MYSQL_CA_PATH = '/run/wattharbor/mysql-ca.pem';
    value.services[name].volumes = [caMount];
  }
  assert.doesNotThrow(() => validate(value));
});

test('runtime credential mismatch does not expose fixture secrets', () => {
  const value = configuration();
  value.services['provision-runtime'].environment.DB_APP_PASSWORD = 'fixture-sensitive-wrong-password';
  assert.throws(() => validate(value), { message: 'Runtime database password must match account provisioning.' });
  assert.doesNotThrow(() => validate(value, { configOnly: true }));
});

test('checker validates production JWT and template WeChat credentials', () => {
  const value = configuration();
  value.services.central.environment.JWT_SECRET = 'fixture-too-short';
  assert.throws(() => validate(value), { message: 'JWT_SECRET must contain at least 32 bytes.' });
  value.services.central.environment.JWT_SECRET = 'fixture-session-secret-at-least-32-bytes';
  value.services.central.environment.WECHAT_SECRET = 'your_app_secret';
  assert.throws(() => validate(value), { message: 'WECHAT_SECRET is missing or still uses a template value.' });
  assert.doesNotThrow(() => validate(value, { configOnly: true }));
});

test('development login still requires simulation', () => {
  const value = configuration();
  value.services.central.environment.LOGIN_MODE = 'development';
  assert.throws(() => validate(value, { configOnly: true }), { message: 'Development login requires PAYMENT_MODE=simulation.' });
  value.services.central.environment.PAYMENT_MODE = 'simulation';
  assert.doesNotThrow(() => validate(value));
});

test('real WeChat payment requires credentials and the API key byte count', () => {
  const value = configuration();
  const env = value.services.central.environment;
  Object.assign(env, {
    PAYMENT_MODE: 'wechat_direct', WECHAT_MCH_ID: 'fixture-merchant', WECHAT_CERT_SERIAL: 'fixture-cert',
    WECHAT_APIV3_KEY: '12345678901234567890123456789012', WECHAT_PRIVATE_KEY_PATH: '/run/secrets/fixture.pem',
    WECHAT_NOTIFY_URL: 'https://fixture.example/api/v1/public/payments/wechat/callback',
  });
  assert.doesNotThrow(() => validate(value));
  env.WECHAT_APIV3_KEY = '密'.repeat(32);
  assert.throws(() => validate(value), { message: 'WECHAT_APIV3_KEY must contain 32 bytes.' });
  delete env.WECHAT_PRIVATE_KEY_PATH;
  assert.throws(() => validate(value), { message: 'WECHAT_PRIVATE_KEY_PATH is missing or still uses a template value.' });
});

test('Caddy refuses internal APIs and metrics', () => {
  for (const suffix of ['/api/v1/internal/*', '/metrics*']) {
    const unsafe = caddyText.replace('/api/v1/public/*', `/api/v1/public/* ${suffix}`);
    assert.throws(() => validate(configuration(), { caddyText: unsafe }), { message: 'Caddy must expose only the public API paths.' });
  }
  const missingFallback = caddyText.replace('respond 404', 'respond 200');
  assert.throws(() => validate(configuration(), { caddyText: missingFallback }), { message: 'Caddy must reject internal APIs, metrics and other paths.' });
});

test('Caddy proxies the allowlist only to Central', () => {
  const changed = caddyText.replace('central:8080', 'wattharbor-user:8080');
  assert.throws(() => validate(configuration(), { caddyText: changed }), { message: 'Caddy must route the two frontends and public API to their own upstreams.' });
});

test('unknown CLI argument returns usage without executing Docker', () => {
  const errors = [];
  const previous = console.error;
  console.error = message => errors.push(message);
  try {
    assert.equal(main(['--invalid-fixture-option']), 2);
    assert.deepEqual(errors, ['Usage: node scripts/ops/check-deploy.mjs [--config-only]']);
  } finally {
    console.error = previous;
  }
});
