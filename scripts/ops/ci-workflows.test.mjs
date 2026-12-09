import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';

// 读取工作流原文。触发条件写在 YAML 里，用断言固定「非标签只做 CI、标签才发布」。
function workflow(name) {
  return readFileSync(new URL(`../../.github/workflows/${name}`, import.meta.url), 'utf8');
}

test('版本标签才构建并推送容器镜像', () => {
  const text = workflow('publish-images.yml');
  assert.match(text, /tags: \['v\*'\]/);
  assert.equal(text.includes('branches:'), false);
  assert.equal(text.includes('queue:'), false);
  assert.match(text, /group: ghcr-publish/);
  assert.match(text, /cancel-in-progress: false/);
  assert.match(text, /docker buildx bake/);
});

test('拉取请求和 main 按目录运行对应项目的测试与编译', () => {
  const backend = workflow('ci-backend.yml');
  assert.match(backend, /pull_request:/);
  assert.match(backend, /branches: \[main\]/);
  assert.equal(backend.includes('tags:'), false);
  assert.match(backend, /- 'backend\/\*\*'/);
  assert.match(backend, /- 'Makefile'/);
  assert.match(backend, /- 'scripts\/\*\*'/);
  assert.match(backend, /make check/);
  assert.match(backend, /make test-contract/);
  assert.match(backend, /make build-all/);
  assert.equal(backend.includes('docker buildx bake'), false);
  assert.equal(backend.includes('frontend/'), false);

  const admin = workflow('ci-admin-web.yml');
  assert.match(admin, /branches: \[main\]/);
  assert.equal(admin.includes('tags:'), false);
  assert.match(admin, /- 'frontend\/admin-web\/\*\*'/);
  assert.match(admin, /npm test/);
  assert.match(admin, /npm run lint/);
  assert.match(admin, /npm run build/);
  assert.equal(admin.includes('frontend/user-h5'), false);
  assert.equal(admin.includes('frontend/miniprogram'), false);
  assert.equal(admin.includes('docker buildx bake'), false);

  const userH5 = workflow('ci-user-h5.yml');
  assert.match(userH5, /branches: \[main\]/);
  assert.equal(userH5.includes('tags:'), false);
  assert.match(userH5, /- 'frontend\/user-h5\/\*\*'/);
  assert.match(userH5, /npm test/);
  assert.match(userH5, /npm run lint/);
  assert.match(userH5, /npm run build/);
  assert.equal(userH5.includes('frontend/admin-web'), false);
  assert.equal(userH5.includes('frontend/miniprogram'), false);
  assert.equal(userH5.includes('docker buildx bake'), false);

  const mini = workflow('ci-miniprogram.yml');
  assert.match(mini, /branches: \[main\]/);
  assert.equal(mini.includes('tags:'), false);
  assert.match(mini, /- 'frontend\/miniprogram\/\*\*'/);
  assert.match(mini, /npm test/);
  assert.match(mini, /npm run check/);
  assert.equal(mini.includes('frontend/admin-web'), false);
  assert.equal(mini.includes('frontend/user-h5'), false);
  assert.equal(mini.includes('docker buildx bake'), false);
});

test('Windows 模拟器验收只覆盖模拟器相关路径，且不发布镜像', () => {
  const text = workflow('simulator-windows.yml');
  assert.match(text, /backend\/cmd\/simulator\/\*\*/);
  assert.match(text, /backend\/internal\/protocol\/dc589\/\*\*/);
  assert.match(text, /backend\/internal\/simulator\/\*\*/);
  assert.match(text, /branches: \[main\]/);
  assert.equal(text.includes('- "backend/**"'), false);
  assert.equal(text.includes('tags:'), false);
  assert.equal(text.includes('docker buildx bake'), false);
});
