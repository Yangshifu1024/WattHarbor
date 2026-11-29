// 提交前通过统一入口检查规则、Rust 格式、静态分析和测试。
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { join, resolve } from 'node:path';

const root = fileURLToPath(new URL('../../', import.meta.url)).replace(/[\\/]$/, '');
const check = { command: process.execPath, args: [join(root, 'tasks.mjs'), 'check'], cwd: root };

function spawn({ command, args, cwd }) {
  return spawnSync(command, args, { cwd, stdio: 'inherit' });
}

export function main(args = [], { run = spawn, log = console.log, error = console.error } = {}) {
  if (args.length !== 0) {
    error('用法：node scripts/git/pre-commit.mjs（不接受参数）');
    return 2;
  }
  const result = run(check);
  if (result.status !== 0) {
    error('pre-commit aborted: 仓库检查失败');
    return result.status ?? 1;
  }
  log('pre-commit ok: 仓库检查');
  return 0;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) process.exitCode = main(process.argv.slice(2));
