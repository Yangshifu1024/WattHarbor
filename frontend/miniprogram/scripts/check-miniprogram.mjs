import assert from 'node:assert/strict';
import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(fileURLToPath(new URL('..', import.meta.url)));
const MP_ROOT = path.join(ROOT, 'miniprogram');

function walk(dir) {
  const out = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) out.push(...walk(full));
    else out.push(full);
  }
  return out;
}

function readJson(filePath) {
  return JSON.parse(readFileSync(filePath, 'utf8'));
}

const projectConfig = readJson(path.join(ROOT, 'project.config.json'));
assert.equal(projectConfig.miniprogramRoot, 'miniprogram/', 'project.config.json 必须指定 miniprogramRoot 为 miniprogram/');
assert.equal(projectConfig.compileType, 'miniprogram');

const pkg = readJson(path.join(ROOT, 'package.json'));
assert.equal(pkg.dependencies, undefined, '原生小程序不得包含运行期 npm dependencies');
assert.equal(pkg.devDependencies, undefined, '原生小程序不得包含编译期 npm devDependencies');

const appJson = readJson(path.join(MP_ROOT, 'app.json'));
assert.ok(Array.isArray(appJson.pages) && appJson.pages.length === 24, 'app.json 必须声明全部 24 个原生页面');

for (const page of appJson.pages) {
  const base = path.join(MP_ROOT, page);
  for (const ext of ['.js', '.wxml', '.json']) {
    assert.ok(existsSync(`${base}${ext}`), `缺少页面文件: ${page}${ext}`);
  }
  readJson(`${base}.json`);
}

function verifyComponent(compPath) {
  const rel = compPath.replace(/^\//, '');
  const base = path.join(MP_ROOT, rel);
  for (const ext of ['.js', '.wxml', '.wxss', '.json']) {
    assert.ok(existsSync(`${base}${ext}`), `缺少自定义组件文件: ${rel}${ext}`);
  }
  const compJson = readJson(`${base}.json`);
  assert.equal(compJson.component, true, `组件 ${rel}.json 必须声明 component: true`);
}

for (const comp of Object.values(appJson.usingComponents || {})) {
  verifyComponent(comp);
}

for (const file of walk(MP_ROOT)) {
  if (file.endsWith('.json')) {
    const json = readJson(file);
    for (const comp of Object.values(json.usingComponents || {})) {
      verifyComponent(comp);
    }
  } else if (file.endsWith('.js')) {
    const code = readFileSync(file, 'utf8');
    new vm.Script(code, { filename: file });
    assert.equal(/@tarojs|taro-ui/.test(code), false, `发现残留 Taro 引用: ${file}`);
    assert.equal(/^\s*(import|export)\s+/m.test(code), false, `发现非 CommonJS 模块语法: ${file}`);
  } else if (file.endsWith('.wxml')) {
    const wxml = readFileSync(file, 'utf8');
    assert.equal(/\b(className|onClick|onInput|onChange)=/.test(wxml), false, `WXML 中残留 JSX 属性: ${file}`);
    assert.equal(/<\/?(View|Text|Button|Input|Picker|Textarea|Image|Canvas)\b/.test(wxml), false, `WXML 中残留 Taro 组件名: ${file}`);
  }
}

// 校验 release 环境下强行传入本地覆盖也无法开启开发登录。
const require = createRequire(import.meta.url);
const { resolveConfig } = require(path.join(MP_ROOT, 'config.js'));
const releaseCfg = resolveConfig({
  envVersion: 'release',
  local: { apiBase: 'https://api.wattharbor.cn/api/v1', developmentLogin: true },
});
assert.equal(releaseCfg.developmentLogin, false, 'release 环境必须强制禁用 developmentLogin');

console.log(`原生小程序完整性检查通过：${appJson.pages.length} 个页面、全部自定义组件与配置校验无误。`);
