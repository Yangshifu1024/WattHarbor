// 仓库任务入口：Node.js 24，直接调用 Cargo、Docker 或开发启动脚本。
// 用法：node tasks.mjs <任务>；路径以本文件定位，调用方可位于任意目录。
import { spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, rmSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = dirname(fileURLToPath(import.meta.url));
const SERVICES = ['gateway', 'central', 'simulator'];
const TASKS = ['fmt', 'lint', 'test', 'test-contract', 'test-integration', 'build', 'build-all', 'check-rules', 'check', 'clean', 'dev-up', 'dev-down'];
const INTEGRATION_ENV = [
  'TEST_MYSQL_URL', 'TEST_GATEWAY_MYSQL_URL', 'TEST_WORKER_MYSQL_URL',
  'TEST_MYSQL_CA', 'TEST_MYSQL_WRONG_HOST_URL', 'TEST_MYSQL_WRONG_CA', 'TEST_REDIS_URL',
];
const HELP = `用法：node tasks.mjs <任务>
任务：${TASKS.join('、')}
单服务构建：node tasks.mjs build <服务>（也可设置 SERVICE 环境变量）
服务：${SERVICES.join('、')}
真库测试：设置 ${INTEGRATION_ENV.join("、")} 后执行 test-integration。
    自动准备隔离数据库并测试：node scripts/db/test-integration.mjs
    契约测试：node tasks.mjs test-contract（核对协议与独立 Central 用例，无需数据库）。
    规则层检查：node tasks.mjs check-rules（只读文档与迁移 schema，不连数据库）。
check 顺序执行 check-rules、格式检查、lint、test；构建产物位于 bin/。
clean 仅删除 bin/；dev-down 保留容器与数据卷。`;

// main 校验参数并执行任务；测试可通过 options 替换环境、平台和命令执行器。
// 子命令失败返回其退出码；启动、信号或文件错误返回 1，参数错误返回 2。
// 构建输出到 root/bin，clean 仅删除此目录；开发任务启动或停止 Compose 栈。
export function main(argv, {
  env = process.env, platform = process.platform, run = spawnSync,
  root = ROOT, log = console.log, error = console.error, copy = copyFileSync,
} = {}) {
  const [task, service, ...extra] = argv;
  if (argv.length === 0 || (argv.length === 1 && ['help', '--help', '-h'].includes(task))) {
    log(HELP);
    return 0;
  }
  if (!TASKS.includes(task) || extra.length || (task !== 'build' && service !== undefined)) {
    error(HELP);
    return 2;
  }
  const selected = service ?? env.SERVICE;
  if (task === 'build' && !SERVICES.includes(selected)) {
    error(`用法：node tasks.mjs build <服务>；服务：${SERVICES.join('、')}`);
    return 2;
  }
  if (task === 'test-integration' && !INTEGRATION_ENV.every(key => env[key]?.trim())) {
    error('缺少真库测试连接或证书配置。可执行 node scripts/db/test-integration.mjs 自动启动隔离环境。');
    return 2;
  }
  const backend = join(root, 'backend', 'rust');
  const bin = join(root, 'bin');
  const target = join(backend, 'target');
  const executable = platform === 'win32' ? 'cargo.exe' : 'cargo';
  const buildArgs = ['build', '--release', '--locked', '--bins', '--target-dir', target];
  const ignored = pkg => ['test', '--locked', '-p', pkg, '--', '--ignored'];
  const commands = {
    fmt: [[executable, ['fmt', '--all'], backend]],
    lint: [[executable, ['clippy', '--locked', '--workspace', '--all-targets', '--', '-D', 'warnings'], backend]],
    test: [[executable, ['test', '--locked', '--workspace'], backend]],
    'test-contract': [
      [executable, ['test', '--locked', '-p', 'central'], backend],
      [executable, ['test', '--locked', '-p', 'protocol-dc589', '--no-default-features'], backend],
    ],
    'test-integration': [
      [executable, ignored('backend-infra'), backend],
      [executable, ignored('gateway'), backend, { ...env, TEST_MYSQL_URL: env.TEST_GATEWAY_MYSQL_URL }],
      [executable, [...ignored('central'), '--skip', 'tests::serve_long_order_fixture'], backend, { ...env, MYSQL_CA_PATH: env.TEST_MYSQL_CA }],
    ],
    'check-rules': [[process.execPath, [join(root, 'scripts/rules/check-rules.mjs')], root]],
    build: [[executable, [...buildArgs, '-p', selected], backend]],
    'build-all': [[executable, [...buildArgs, '--workspace'], backend]],
    'dev-up': [[process.execPath, [join(root, 'scripts/dev/start.mjs')], root]],
    'dev-down': [[platform === 'win32' ? 'docker.exe' : 'docker', ['compose', '-f', join(root, 'deploy/compose.dev.yaml'), 'stop'], root]],
  };
  try {
    if (task === 'clean') {
      rmSync(bin, { recursive: true, force: true });
      return 0;
    }
    const sequence = task === 'check'
      ? [...commands['check-rules'], [executable, ['fmt', '--all', '--', '--check'], backend], ...commands.lint, ...commands.test]
      : commands[task];
    for (const [command, args, cwd, childEnv = env] of sequence) {
      const result = run(command, args, { cwd, env: childEnv, stdio: 'inherit', shell: false });
      if (result.error || result.signal) {
        error(`任务 ${task} 未完成：${result.error?.message ?? `子进程被 ${result.signal} 终止`}`);
        return 1;
      }
      if (result.status !== 0) return result.status ?? 1;
    }
    if (['build', 'build-all'].includes(task)) {
      mkdirSync(bin, { recursive: true });
      for (const service of task === 'build-all' ? SERVICES : [selected]) {
        const filename = service + (platform === 'win32' ? '.exe' : '');
        copy(join(target, 'release', filename), join(bin, filename));
      }
    }
    return 0;
  } catch (failure) {
    error(`任务 ${task} 未完成：${failure.message}`);
    return 1;
  }
}

// 直接运行时执行任务；测试导入模块时不自动执行。
if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exitCode = main(process.argv.slice(2));
}
