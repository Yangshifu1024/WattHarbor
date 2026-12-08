// 规则层检查的外部行为：判定结果只落在退出码与输出文本上，不绑定脚本内部结构。
// 本文件不连数据库、不连网络、不启动服务。
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, relative } from 'node:path';
import { CHECK_ENTRIES, FROZEN_DOCUMENTS, INVARIANTS, RULES_ENTRY, main } from './check-rules.mjs';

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

test('当前仓库六条断言均已实现且全部通过', () => {
  const { lines, options } = capture();
  const status = main([], options);
  const output = lines.join('\n');
  assert.equal(status, 0);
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
    assert: () => [{ file: 'docs/business-contracts.md', message: '文档重述了 payment_status 的取值' }],
  }];
  const status = main([], { ...options, invariants: violated });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /数据库枚举的取值串不得出现在任何文档中/);
  assert.match(output, /enum-value-strings/);
  assert.match(output, /docs\/business-contracts\.md/);
});

// 冻结清单直接取检查自身的登记处，避免测试里再抄一份、抄漏了也不会失败。
const FROZEN = FROZEN_DOCUMENTS;

// 声明样板：紧跟标题，含「已冻结」「只读」，并按相对路径链接到维护入口。
// flaw 用来制造检查应当抓到的各类声明缺陷：整体缺失、措辞不对、缺链接、链接落空、指错入口、位置不对。
function declaration(docPath, flaw) {
  const lead = flaw === 'wording' ? '**请注意。** ' : '**已冻结、只读。** ';
  const body = '不在本文新增或修改规则；维护要求';
  if (flaw === 'nolink') return `> ${lead}${body}见规则层入口。`;
  const target = { link: 'docs/not-there.md', wrongentry: 'docs/other.md' }[flaw] ?? RULES_ENTRY;
  return `> ${lead}${body}见 [规则层入口](${relative(dirname(docPath), target)})。`;
}

// 用一次性仓库验证受控的文档集合。
async function frozenRepo(t, { flaws = {}, absent = [] } = {}) {
  const root = await mkdtemp(join(tmpdir(), 'check-rules-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  await writeFile(join(root, RULES_ENTRY), '# 仓库开发约定\n');
  await mkdir(join(root, 'docs'), { recursive: true });
  // 指错入口这一缺陷需要一个确实存在、只是不是入口的目标，检查才不会靠「文件不存在」蒙混过关。
  await writeFile(join(root, 'docs/other.md'), '# 别的文档\n');
  for (const doc of FROZEN) {
    if (absent.includes(doc)) continue;
    await mkdir(dirname(join(root, doc)), { recursive: true });
    const flaw = flaws[doc];
    const lines = ['# 旧规则文档', ''];
    if (flaw !== 'missing') {
      if (flaw === 'buried') lines.push('这是导语。', '');
      lines.push(declaration(doc, flaw), '');
    }
    lines.push('## 正文', '', '内容。', '');
    await writeFile(join(root, doc), lines.join('\n'));
  }
  return root;
}

test('冻结文档顶部缺少声明时报红，并点名该文档', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[1]]: 'missing' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /冻结文档顶部带冻结声明并指向维护入口/);
  assert.match(output, /docs\/business-contracts\.md/);
});

test('冻结声明缺「已冻结」「只读」字样时报红', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[0]]: 'wording' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/architecture-boundaries\.md/);
  assert.match(output, /已冻结.*只读/);
});

test('冻结声明没有带链接时报红', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[1]]: 'nolink' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/business-contracts\.md/);
  assert.match(output, /链接/);
});

test('冻结声明的维护入口链接落空时报红', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[0]]: 'link' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/architecture-boundaries\.md/);
  assert.match(output, /not-there\.md/);
});

test('冻结声明指向存在但不是维护入口的文件时报红', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[1]]: 'wrongentry' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/business-contracts\.md/);
  assert.match(output, /维护入口 AGENTS\.md/);
});

test('冻结声明被导语挤到标题之下时报红', async (t) => {
  const root = await frozenRepo(t, { flaws: { [FROZEN[0]]: 'buried' } });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/architecture-boundaries\.md/);
  assert.match(output, /标题/);
});

test('登记的冻结文档已被删除时报红，提示更新清单', async (t) => {
  const root = await frozenRepo(t, { absent: [FROZEN[0]] });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/architecture-boundaries\.md/);
  assert.match(output, /FROZEN_DOCUMENTS/);
});

test('冻结文档补上声明后判定为绿，并点名该条不变量已实现', () => {
  const { lines, options } = capture();
  const status = main([], options);
  const output = lines.join('\n');
  assert.equal(status, 0);
  assert.match(output, /通过：冻结文档顶部带冻结声明并指向维护入口/);
  assert.match(output, /0 条失败，0 条尚未实现/);
  assert.doesNotMatch(output, /失败：\[frozen-documents\]/);
});

// —— 架构决策目录（ADR）的编号与状态约定 ——

// ADR 样板：文件头是 YAML front matter，status 位置固定在首块。
function adr(number, slug, status) {
  return `---\nstatus: ${status}\n---\n\n# ADR-${number} ${slug}\n\n背景、取舍与代价。\n`;
}

// 搭一个只含架构决策目录的假仓库；files 的键是文件名，值是文件内容。
async function adrRepo(t, files) {
  const root = await mkdtemp(join(tmpdir(), 'check-rules-adr-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  await mkdir(join(root, 'docs/adr'), { recursive: true });
  // 目录说明不是决策记录，检查必须跳过它，否则每次都被当成不合约定的文件名。
  await writeFile(join(root, 'docs/adr/README.md'), '# 架构决策记录\n');
  for (const [name, source] of Object.entries(files)) {
    await writeFile(join(root, 'docs/adr', name), source);
  }
  return root;
}

test('架构决策编号断号时报红，并指出缺哪个编号', async (t) => {
  const root = await adrRepo(t, {
    '0001-first.md': adr('0001', 'first', 'accepted'),
    '0003-third.md': adr('0003', 'third', 'accepted'),
  });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /架构决策目录编号连续/);
  assert.match(output, /0002/);
});

test('架构决策文件名不符合 NNNN-<slug>.md 时报红并点名该文件', async (t) => {
  const root = await adrRepo(t, {
    '0001-first.md': adr('0001', 'first', 'accepted'),
    '002-second.md': adr('0002', 'second', 'accepted'),
  });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/adr\/002-second\.md/);
  assert.match(output, /文件名/);
});

test('架构决策缺少状态标注时报红并点名该文件', async (t) => {
  const root = await adrRepo(t, {
    '0001-first.md': adr('0001', 'first', 'accepted'),
    '0002-second.md': '# ADR-0002 second\n\n没有状态标注。\n',
  });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/adr\/0002-second\.md/);
  assert.match(output, /状态标注/);
});

test('架构决策的状态取值不在约定集合内时报红', async (t) => {
  const root = await adrRepo(t, {
    '0001-first.md': adr('0001', 'first', 'accepted'),
    '0002-second.md': adr('0002', 'second', '写完了'),
  });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/adr\/0002-second\.md/);
  assert.match(output, /写完了/);
});

test('架构决策编号重号时报红，并指出互相重复的两个文件', async (t) => {
  const root = await adrRepo(t, {
    '0001-first.md': adr('0001', 'first', 'accepted'),
    '0001-second.md': adr('0001', 'second', 'accepted'),
  });
  const { lines, options } = capture();
  const status = main([], { ...options, root });
  const output = lines.join('\n');
  assert.notEqual(status, 0);
  assert.match(output, /docs\/adr\/0001-first\.md/);
  assert.match(output, /docs\/adr\/0001-second\.md/);
  assert.match(output, /重号/);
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

function markerReadme() {
  return [
    '# 架构决策',
    '',
    '## 执行层标记',
    '',
    '行尾使用（检查：<任务>）或（本条无对应检查）。',
    '',
  ].join('\n');
}

const MARKED_AGENTS = [
  '# 约定',
  '',
  '- 冻结文档只读。（检查：check-rules）',
  '- 依赖方向靠评审。（本条无对应检查）',
  '',
].join('\n');

function enumReadme(policy) {
  return [
    '# 架构决策',
    '',
    '## 顺序敏感的数据库枚举',
    '',
    '说明。',
    '',
    '```enum-order',
    policy,
    '```',
    '',
  ].join('\n');
}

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

async function enumFixture(t, { policy = 'all', doc = '取值见 charge_order.payment_status。', sql = ENUM_SQL } = {}) {
  const root = await tempRoot(t, 'check-rules-enum-');
  await put(root, 'backend/migrations/central_db/0001_init.sql', sql);
  await put(root, 'docs/adr/README.md', enumReadme(policy));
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
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.equal(status, 0);
  assert.match(output, /通过：执行层的规范性语句/);
});

test('规则条目缺少标记时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 这条没有标记。\n');
  await put(root, 'Makefile', tasksSource());
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /缺少标记/);
});

test('标记语法非法时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 括号没闭。（检查：check-rules\n');
  await put(root, 'Makefile', tasksSource());
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /标记语法非法/);
});

test('标记引用了不存在的检查入口时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n- 跑一个不存在的任务。（检查：nope）\n');
  await put(root, 'Makefile', tasksSource());
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /不存在的检查入口：nope/);
});

test('执行层出现未标记的散文时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, '# 约定\n\n这是解释，不是列表项。\n');
  await put(root, 'Makefile', tasksSource());
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /未标记的语句/);
});

test('任务清单新增未登记的任务时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource([...CHECK_ENTRIES, 'extra']));
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /未登记 extra/);
});

test('登记的检查入口已不在任务清单时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource(CHECK_ENTRIES.filter(name => name !== 'fmt')));
  await put(root, 'docs/adr/README.md', markerReadme());
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /登记已不存在 fmt/);
});

test('执行层标记的人读说明缺失时报红', async (t) => {
  const root = await tempRoot(t, 'check-rules-marker-');
  await put(root, RULES_ENTRY, MARKED_AGENTS);
  await put(root, 'Makefile', tasksSource());
  await put(root, 'docs/adr/README.md', '# 架构决策\n');
  const { status, output } = runAt(root, 'rule-marker');
  assert.notEqual(status, 0);
  assert.match(output, /执行层标记/);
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
  const aligned = await enumFixture(t, { policy: 'charge_order.payment_status', doc: 'kind 为 start/extend。' });
  const alignedResult = runAt(aligned, 'enum-value-strings');
  assert.equal(alignedResult.status, 0);
  const reversed = await enumFixture(t, { policy: 'charge_order.payment_status', doc: 'kind 为 extend/start。' });
  const reversedResult = runAt(reversed, 'enum-value-strings');
  assert.notEqual(reversedResult.status, 0);
  assert.match(reversedResult.output, /card_operation\.kind/);
  assert.match(reversedResult.output, /取值顺序/);
});

test('顺序敏感清单缺失或格式错误时报红', async (t) => {
  const missing = await tempRoot(t, 'check-rules-enum-');
  await put(missing, 'backend/migrations/central_db/0001_init.sql', ENUM_SQL);
  await put(missing, 'docs/adr/README.md', '# 架构决策\n\n## 顺序敏感的数据库枚举\n');
  await put(missing, 'docs/note.md', '没有列表。\n');
  const missingResult = runAt(missing, 'enum-value-strings');
  assert.notEqual(missingResult.status, 0);
  assert.match(missingResult.output, /enum-order/);
  const mixed = await enumFixture(t, { policy: 'all\ncharge_order.payment_status' });
  const mixedResult = runAt(mixed, 'enum-value-strings');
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

test('冻结文档正文和历史 Rust 归档目录跳过跨文档断链扫描，仍拦阻活跃文档断链', async (t) => {
  const root = await frozenRepo(t);
  await put(root, FROZEN[1], [
    '# 业务契约',
    '',
    declaration(FROZEN[1]),
    '',
    '历史引用 [旧实现](../backend/apps/central/src/missing.rs)。',
    '',
  ].join('\n'));
  await put(root, 'docs/feats/rust-backend-refactor/spec.md', '历史引用 [旧实现](../../../backend/Cargo.toml)。\n');
  const clean = runAt(root, 'cross-doc-links');
  assert.equal(clean.status, 0, clean.output);

  await put(root, 'README.md', '# 主页\n\n活跃引用 [断链](missing.md)。\n');
  const activeBroken = runAt(root, 'cross-doc-links');
  assert.notEqual(activeBroken.status, 0);
  assert.match(activeBroken.output, /README\.md/);
});
