// 规则层检查的外部行为：判定结果只落在退出码与输出文本上，不绑定脚本内部结构。
// 本文件不连数据库、不连网络、不启动服务。
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { CHECK_ENTRIES, INVARIANTS, RULES_ENTRY, assertEnumValueStrings, main } from './check-rules.mjs';

// 记录 main 的全部输出，便于断言报告内容；成功与失败走同一个收集器。
function capture() {
  const lines = [];
  return { lines, options: { log: line => lines.push(String(line)), error: line => lines.push(String(line)) } };
}

test('尚未实现的断言标为尚未实现，不计入已验证', () => {
  const pending = { id: 'pending-rule', title: '占位断言', assert: null };
  const { lines, options } = capture();
  const status = main([], { ...options, invariants: [pending] });
  const output = lines.join('\n');
  assert.equal(status, 0);
  assert.match(output, /尚未实现：占位断言/);
  assert.doesNotMatch(output, /通过：占位断言/);
  assert.match(output, /0 条失败，1 条尚未实现/);
});

function escapeRegExp(text) {
  return text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

test('当前仓库四条断言均已实现且全部通过', () => {
  const { lines, options } = capture();
  const status = main([], options);
  const output = lines.join('\n');
  assert.equal(status, 0, output);
  for (const invariant of INVARIANTS) {
    assert.match(output, new RegExp(`通过：${escapeRegExp(invariant.title)}`));
  }
  assert.equal(lines.filter(line => line.startsWith('尚未实现：')).length, 0);
  assert.match(output, /0 条失败，0 条尚未实现/);
  assert.doesNotMatch(output, /尚未实现：/);
});

test('某条不变量被违反时报红，并点名不变量与涉及文件', () => {
  const { lines, options } = capture();
  const violated = [{
    id: 'enum-value-strings',
    title: '数据库枚举的取值串不得出现在任何文档中，只能是指向迁移 schema 的指针',
    assert: () => [{ file: 'README.md', message: '文档重述了 payment_status 的取值' }],
  }];
  const status = main([], { ...options, invariants: violated });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /数据库枚举的取值串不得出现在任何文档中/);
  assert.match(output, /enum-value-strings/);
  assert.match(output, /README\.md/);
});

// —— 执行层行数、规则标记、枚举列表、跨文档链接 ——

function only(id) {
  return INVARIANTS.filter(item => item.id === id);
}

function runAt(root, id) {
  const { lines, options } = capture();
  const status = main([], { ...options, root, invariants: only(id) });
  return { status, output: lines.join('\n') };
}

function runEnumWithPolicy(root, policy) {
  const { lines, options } = capture();
  const status = main([], {
    ...options,
    root,
    invariants: [{
      id: 'enum-value-strings',
      title: '数据库枚举的取值串不得出现在任何文档中，只能是指向迁移 schema 的指针',
      assert: targetRoot => assertEnumValueStrings(targetRoot, policy),
    }],
  });
  return { status, output: lines.join('\n') };
}

async function tempRoot(t, prefix) {
  const root = await mkdtemp(join(tmpdir(), prefix));
  t.after(() => rm(root, { recursive: true, force: true }));
  return root;
}

async function put(root, rel, content) {
  await mkdir(dirname(join(root, rel)), { recursive: true });
  await writeFile(join(root, rel), content);
}

function tasksSource(names = CHECK_ENTRIES) {
  return `TASKS := ${names.join(' ')}\n`;
}

const MARKED_AGENTS = [
  '# 约定',
  '',
  '- 规则条目必须带检查入口。（检查：check-rules）',
  '- 依赖方向靠评审。（本条无对应检查）',
  '',
].join('\n');

const ENUM_SQL = [
  '-- +goose Up',
  'CREATE TABLE `charge_order` (',
  "  `payment_status` enum('pending','paid','refunded') NOT NULL",
  ');',
  'CREATE TABLE `card_operation` (',
  "  `kind` enum('start','extend') NOT NULL",
  ');',
  '',
].join('\n');

async function enumFixture(t, { doc = '取值见 charge_order.payment_status。', sql = ENUM_SQL } = {}) {
  const root = await tempRoot(t, 'check-rules-enum-');
  await put(root, 'backend/migrations/central_db/0001_init.sql', sql);
  await put(root, 'docs/note.md', doc.endsWith('\n') ? doc : `${doc}\n`);
  return root;
}

test('执行层超过 100 行时报红并给出行数', async (t) => {
  const root = await tempRoot(t, 'check-rules-size-');
  await put(root, RULES_ENTRY, `${Array.from({ length: 101 }, () => '# 标题').join('\n')}\n`);
  const { status, output } = runAt(root, 'agent-layer-size');
  assert.notEqual(status, 0);
  assert.match(output, /101/);
  assert.match(output, /超过 100 行/);
});

test('执行层正好 100 行时通过', async (t) => {
  const root = await tempRoot(t, 'check-rules-size-');
  await put(root, RULES_ENTRY, `${Array.from({ length: 100 }, () => '# 标题').join('\n')}\n`);
  const { status, output } = runAt(root, 'agent-layer-size');
  assert.equal(status, 0);
  assert.match(output, /通过：agent 执行层的行数上限/);
});

test('执行层文件缺失时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-size-');
  const { status, output } = runAt(root, 'agent-layer-size');
  assert.notEqual(status, 0);
  assert.match(output, /AGENTS\.md/);
  assert.match(output, /不存在/);
});

test('合法标记且任务清单一致时通过', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource());
  const { status, output } = runAt(root, 'rule-marker');
  assert.equal(status, 0);
  assert.match(output, /通过：执行层的规范性语句/);
});

test('规则条目缺少标记时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 这条没有标记。\n');
  await put(root, 'Makefile', tasksSource());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /缺少标记/);
});

test('标记语法非法时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 括号没闭。（检查：check-rules\n');
  await put(root, 'Makefile', tasksSource());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /标记语法非法/);
});

test('标记引用了不存在的检查入口时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 跑一个不存在的任务。（检查：nope）\n');
  await put(root, 'Makefile', tasksSource());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /不存在的检查入口：nope/);
});

test('执行层出现未标记的散文时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n这是解释，不是列表项。\n');
  await put(root, 'Makefile', tasksSource());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /未标记的语句/);
});

test('任务清单新增未登记的任务时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource([...CHECK_ENTRIES, 'extra']));
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /未登记 extra/);
});

test('登记的检查入口已不在任务清单时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource(CHECK_ENTRIES.filter(name => name !== 'fmt')));
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /登记已不存在 fmt/);
});

test('顺序敏感枚举的取值列表即使顺序一致也报红', async (t) => {
  const root = await enumFixture(t, { doc: '状态写成 pending/paid/refunded 就是重述。' });
  const { status, output } = runAt(root, 'enum-value-strings');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/note\.md/);
  assert.match(output, /charge_order\.payment_status/);
  assert.match(output, /顺序敏感/);
});

test('只指向列名、不重述取值列表时通过', async (t) => {
  const root = await enumFixture(t);
  const { status, output } = runAt(root, 'enum-value-strings');
  assert.equal(status, 0);
  assert.match(output, /通过：数据库枚举的取值串不得出现在任何文档中/);
});

test('未列入顺序敏感清单的枚举，顺序一致时通过、顺序相反时报红', async (t) => {
  const aligned = await enumFixture(t, { doc: 'kind 为 start/extend。' });
  const alignedResult = runEnumWithPolicy(aligned, 'charge_order.payment_status');
  assert.equal(alignedResult.status, 0);
  const reversed = await enumFixture(t, { doc: 'kind 为 extend/start。' });
  const reversedResult = runEnumWithPolicy(reversed, 'charge_order.payment_status');
  assert.notEqual(reversedResult.status, 0);
  assert.match(reversedResult.output, /card_operation\.kind/);
  assert.match(reversedResult.output, /取值顺序/);
});

test('顺序敏感策略为空或格式错误时报红', async (t) => {
  const root = await enumFixture(t, { doc: '没有列表。' });
  const emptyResult = runEnumWithPolicy(root, '');
  assert.notEqual(emptyResult.status, 0);
  assert.match(emptyResult.output, /格式错误/);
  const mixedResult = runEnumWithPolicy(root, 'all\ncharge_order.payment_status');
  assert.notEqual(mixedResult.status, 0);
  assert.match(mixedResult.output, /格式错误/);
});

test('回滚段里的旧取值不算现行枚举', async (t) => {
  const sql = [
    '-- +goose Up',
    'CREATE TABLE `coupon_grant` (',
    "  `status` enum('unused','used','expired','reserved') NOT NULL",
    ');',
    '-- +goose Down',
    'ALTER TABLE `coupon_grant`',
    "  MODIFY COLUMN `status` enum('unused','used','expired') NOT NULL;",
    '',
  ].join('\n');
  const current = await enumFixture(t, { sql, doc: 'unused/used/expired/reserved' });
  const currentResult = runAt(current, 'enum-value-strings');
  assert.notEqual(currentResult.status, 0);
  assert.match(currentResult.output, /coupon_grant\.status/);
  const stale = await enumFixture(t, { sql, doc: '旧列表 unused/used/expired 已不是全集。' });
  const staleResult = runAt(stale, 'enum-value-strings');
  assert.equal(staleResult.status, 0);
});

test('外部技能资料里的取值列表和断链不计入', async (t) => {
  const root = await enumFixture(t);
  await put(root, '.agents/skills/demo/SKILL.md', 'pending/paid/refunded\n\n[坏](missing.md)\n');
  const enumResult = runAt(root, 'enum-value-strings');
  assert.equal(enumResult.status, 0);
  const linkResult = runAt(root, 'cross-doc-links');
  assert.equal(linkResult.status, 0);
});

test('跨文档链接缺文件、缺锚点或越出仓库时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-link-');
  await put(root, 'docs/b.md', '# 别的\n');
  await put(root, 'docs/a.md', [
    '# 甲',
    '',
    '见 [缺失](missing.md)、[坏锚点](b.md#没有) 和 [越界](../../outside.md)。',
    '',
  ].join('\n'));
  const { status, output } = runAt(root, 'cross-doc-links');
  assert.notEqual(status, 0);
  assert.match(output, /missing\.md/);
  assert.match(output, /锚点无法解析/);
  assert.match(output, /越出仓库/);
});

test('中文标题锚点、外链、围栏示例和引用式链接可解析', async (t) => {
  const root = await tempRoot(t, 'check-rules-link-');
  await put(root, 'docs/b.md', '## 支付、启动与结束\n');
  await put(root, 'neighbor.md', '# 邻居\n');
  await put(root, 'docs/a.md', [
    '# 甲',
    '',
    '## 重复',
    '',
    '## 重复',
    '',
    '见 [支付](b.md#支付启动与结束)、[外链](https://example.invalid/nope) 和 [第二处](#重复-1)。',
    '',
    '```',
    '[坏](missing.md)',
    '```',
    '',
    '见 [说明][入口]。',
    '',
    '[入口]: ../neighbor.md',
    '',
  ].join('\n'));
  const { status, output } = runAt(root, 'cross-doc-links');
  assert.equal(status, 0, output);
  assert.match(output, /通过：跨文档引用的文件与锚点均可解析/);
});

test('引用式链接没有定义时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-link-');
  await put(root, 'docs/a.md', '# 甲\n\n见 [说明][丢失]。\n');
  const { status, output } = runAt(root, 'cross-doc-links');
  assert.notEqual(status, 0);
  assert.match(output, /引用式链接没有定义：丢失/);
});
