// 前台启动 DC589 模拟器实例。模拟器是交互进程，不在后台重复拉起；
// Cargo 负责构建，.tmp 保存各实例运行状态。
// 用法：node scripts/dev/simulator.mjs [--number 1|2] [--ports 1-20] [--device-id 16位十进制]
import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';
import { join } from 'node:path';

const ROOT = fileURLToPath(new URL('../..', import.meta.url)).replace(/[\\/]$/, '');

const { values } = parseArgs({
  options: {
    number: { type: 'string', default: '1' },
    ports: { type: 'string', default: '2' },
    'device-id': { type: 'string', default: '' },
    rust: { type: 'boolean', default: false },
  },
});
const number = Number(values.number);
const ports = Number(values.ports);
if (number !== 1 && number !== 2) {
  console.error('DC589 simulator number must be 1 or 2.');
  process.exit(2);
}
if (!Number.isInteger(ports) || ports < 1 || ports > 20) {
  console.error('DC589 simulator ports must be an integer between 1 and 20.');
  process.exit(2);
}

let deviceId = values['device-id'];
if (!deviceId) {
  // 与 prepare.mjs 导入的两台设备保持一致，1 号机端口接第一台。
  deviceId = number === 1 ? '5348240514082652' : '5348240514082653';
}
if (!/^\d{16}$/.test(deviceId)) {
  console.error('DC589 device ID must be exactly 16 decimal digits.');
  process.exit(2);
}

mkdirSync(join(ROOT, '.tmp'), { recursive: true });

// 控制口按实例错开，首次启动可恢复旧模拟器的状态文件。
const control = `127.0.0.1:${9189 + number}`;
const state = join(ROOT, '.tmp', `simulator-rust-${number}-${deviceId}.json`);
const legacyState = join(ROOT, '.tmp', `simulator-${number}-${deviceId}.json`);
const flags = [
  '--board-id', deviceId, '--ports', String(ports), '--control', control, '--state-file', state,
];
if (!existsSync(state) && existsSync(legacyState)) {
  flags.push('--import-go-state', legacyState);
}
if (process.stdin.isTTY && process.stdout.isTTY) {
  flags.push('--tui');
}
const run = spawnSync('cargo', ['run', '--release', '--locked', '-p', 'simulator', '--', ...flags], {
  cwd: join(ROOT, 'backend', 'rust'),
  stdio: 'inherit',
});
if (run.error) {
  console.error(run.error.message);
}
process.exitCode = run.status ?? 1;
