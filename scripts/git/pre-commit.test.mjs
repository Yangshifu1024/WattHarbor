import { spawnSync } from 'node:child_process';
import test from 'node:test';
import assert from 'node:assert/strict';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { main } from './pre-commit.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url)).replace(/[\\/]$/, '');

function recorder(status = 0) {
  const commands = [];
  const messages = [];
  const run = command => {
    commands.push(command);
    return { status };
  };
  const log = value => messages.push(value);
  return { commands, messages, options: { run, log, error: log } };
}

test('钩子调用仓库统一检查', () => {
  const { commands, messages, options } = recorder();
  assert.equal(main([], options), 0);
  assert.deepEqual(commands, [{ command: process.execPath, args: [join(root, 'tasks.mjs'), 'check'], cwd: root }]);
  assert.deepEqual(messages, ['pre-commit ok: 仓库检查']);
});

test('钩子保留检查退出码', () => {
  const { commands, messages, options } = recorder(7);
  assert.equal(main([], options), 7);
  assert.equal(commands.length, 1);
  assert.deepEqual(messages, ['pre-commit aborted: 仓库检查失败']);
});

test('钩子拒绝多余参数', () => {
  const { commands, messages, options } = recorder();
  assert.equal(main(['--force'], options), 2);
  assert.equal(commands.length, 0);
  assert.match(messages[0], /用法/);
});

test('真实脚本入口将多余参数作为用法错误返回', () => {
  const result = spawnSync(process.execPath, [join(root, 'scripts/git/pre-commit.mjs'), '--force'], { encoding: 'utf8' });
  assert.equal(result.status, 2);
  assert.match(result.stderr, /不接受参数/);
  assert.equal(result.stdout, '');
});
