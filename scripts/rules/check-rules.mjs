// 规则层检查：判定「规则层是否完好」，失败时指明被违反的不变量与涉及的文件。
// 只读文档与迁移 schema，不连数据库、不连网络。
import { existsSync, readFileSync, readdirSync, realpathSync, statSync } from 'node:fs';
import { dirname, isAbsolute, join, normalize, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

// ROOT 定位仓库根，使脚本可从任意目录执行。
const ROOT = fileURLToPath(new URL('../../', import.meta.url));

export const RULES_ENTRY = 'AGENTS.md';

// FROZEN_DOCUMENTS 登记仍可查阅但不再更新规则的文档。清单必须与实际冻结的文件同步。
export const FROZEN_DOCUMENTS = [
  'docs/architecture-boundaries.md',
  'docs/business-contracts.md',

];

// 冻结声明必须紧跟在标题之后：跳过标题行与空行，第一行非空内容就得是引用块。
// 锚在结构上而非行号上，重排版不会误报，往导语后面塞声明则会被判不合格。
function freezeDeclaration(source) {
  const afterTitle = source.split('\n').slice(source.startsWith('# ') ? 1 : 0);
  const first = afterTitle.find(line => line.trim().length > 0) ?? '';
  return first.startsWith('> ') ? first : null;
}

// 取出声明里的站内链接，锚点与外链不参与解析。
function localTargets(declaration) {
  return [...declaration.matchAll(/\[[^\]]*\]\(([^)\s]+)\)/g)]
    .map(match => match[1].split('#')[0])
    .filter(target => target.length > 0 && !/^[a-z]+:/i.test(target));
}

function assertFrozenDeclarations(root) {
  const violations = [];
  for (const doc of FROZEN_DOCUMENTS) {
    if (!existsSync(join(root, doc))) {
      violations.push({ file: doc, message: '登记在冻结清单里但文件已不存在：迁移完成后请从 FROZEN_DOCUMENTS 移除该条目' });
      continue;
    }
    const declaration = freezeDeclaration(readFileSync(join(root, doc), 'utf8'));
    if (!declaration) {
      violations.push({ file: doc, message: '顶部缺少冻结声明：标题后须有包含「已冻结」「只读」并链接维护入口的声明' });
      continue;
    }
    if (!declaration.includes('已冻结') || !declaration.includes('只读')) {
      violations.push({ file: doc, message: '冻结声明须含「已冻结」与「只读」字样，让人与 agent 一眼看出它已过期' });
      continue;
    }
    const targets = localTargets(declaration);
    if (targets.length === 0) {
      violations.push({ file: doc, message: '冻结声明须有指向维护入口的链接' });
      continue;
    }
    for (const target of targets) {
      if (!existsSync(join(root, dirname(doc), target))) {
        violations.push({ file: doc, message: `冻结声明的链接指向不存在的文件：${target}` });
      }
    }
    if (!targets.some(target => normalize(join(dirname(doc), target)) === RULES_ENTRY)) {
      violations.push({ file: doc, message: `冻结声明的链接没有指向维护入口 ${RULES_ENTRY}` });
    }
  }
  return violations;
}

// ADR_DIRECTORY 是架构决策目录；目录里的 .md 全部是决策记录，目录说明本身除外。
const ADR_DIRECTORY = 'docs/adr';

// ADR_FILE 约定文件名即编号：四位编号 + 短横线 + 小写短横线 slug。
// 编号写在文件名里，目录本身就是索引，不需要另建一份编号对照表。
const ADR_FILE = /^(\d{4})-[a-z0-9]+(?:-[a-z0-9]+)*\.md$/;

// ADR_STATUSES 是状态取值的固定集合，不是自由文本；docs/adr/README.md 写给人看，
// 这里才是机器认的那一份，改集合要同时改说明。
const ADR_STATUSES = ['proposed', 'accepted', 'rejected', 'deprecated', 'superseded'];

// ADR_STATUS 取文件头 YAML front matter 里的 status 值；位置固定在第一块 front matter。
// 取不到返回 null，与「写了但取值非法」区分开，两者的提示不同。
function adrStatus(source) {
  const frontMatter = source.split(/^---$/m);
  if (frontMatter.length < 3) return null;
  const line = frontMatter[1].split('\n').find(content => content.startsWith('status:'));
  return line ? line.slice('status:'.length).trim() : null;
}

// assertAdrNumbering 判定编号连续：读者靠编号发现「中间缺了一篇」，
// 不会因为编号跳号而误以为某条决策不存在。
function assertAdrNumbering(root) {
  const directory = join(root, ADR_DIRECTORY);
  if (!existsSync(directory)) return [];
  const entries = readdirSync(directory)
    .filter(name => name.endsWith('.md') && name !== 'README.md')
    .map(name => ({ name, match: ADR_FILE.exec(name) }));
  const violations = [];
  const seen = new Map();
  for (const entry of entries) {
    const file = `${ADR_DIRECTORY}/${entry.name}`;
    if (!entry.match) {
      violations.push({ file, message: '文件名不符合 NNNN-<slug>.md 的约定，编号是目录索引的一部分' });
      continue;
    }
    const number = entry.match[1];
    if (seen.has(number)) {
      violations.push({ file, message: `编号 ${number} 重号：与 ${ADR_DIRECTORY}/${seen.get(number)} 重复` });
      continue;
    }
    seen.set(number, entry.name);
    const status = adrStatus(readFileSync(join(directory, entry.name), 'utf8'));
    if (status === null) {
      violations.push({ file, message: '文件头的 front matter 缺少 status 状态标注' });
    } else if (!ADR_STATUSES.includes(status)) {
      violations.push({ file, message: `状态取值「${status}」不在约定集合内：${ADR_STATUSES.join('、')}` });
    }
  }
  for (let index = 1; index <= seen.size; index++) {
    const expected = String(index).padStart(4, '0');
    if (!seen.has(expected)) {
      violations.push({ file: ADR_DIRECTORY, message: `编号断号：缺少 ${expected}，现有编号 ${[...seen.keys()].sort().join('、')}` });
    }
  }
  return violations;
}

// AGENT_LAYER_MAX_LINES 是执行层行数上限，含标题和空行。按换行计，与 wc -l 一致：
// 文件末尾的换行不额外多算一行。超过上限即违反，正好等于上限通过。
const AGENT_LAYER_MAX_LINES = 100;

// CHECK_ENTRIES 是规则标记可指向的检查入口，也是与 Makefile 的 TASKS 对照的唯一登记处。
// 增删门禁任务时两处一起改；只改一边会被 rule-marker 报出。
export const CHECK_ENTRIES = [
  'fmt', 'lint', 'test', 'test-contract', 'test-integration', 'build', 'build-all',
  'check-rules', 'check', 'clean', 'dev-up', 'dev-down',
];

// MARKER_DOC 是标记语法的人读说明。执行层只放标记，两种写法的解释只放这一处。
const MARKER_DOC = 'docs/adr/README.md';

// ENUM_ORDER_DOC 是顺序敏感枚举清单的人读落点。机器读其中唯一的 enum-order 代码块。
const ENUM_ORDER_DOC = 'docs/adr/README.md';

// EXTERNAL_DOC_PREFIX 是外部技能资料。其中的英文短词会与数据库短枚举撞车，
// 而且不描述本仓库的表，枚举列表和跨文档链接都不扫描它。
const EXTERNAL_DOC_PREFIX = '.agents/skills';

const SKIP_DIRS = new Set(['node_modules', 'target', '.git', 'bin', '.tmp', 'dist', 'coverage']);

function readUtf8(abs) {
  return readFileSync(abs, 'utf8').replace(/\r\n/g, '\n').replace(/\r/g, '\n');
}

// lineCount 按换行计。空文件是 0 行；末尾有换行时不把最后一个空段再算一行。
function lineCount(text) {
  if (text.length === 0) return 0;
  const parts = text.split('\n');
  return text.endsWith('\n') ? parts.length - 1 : parts.length;
}

function assertAgentLayerSize(root) {
  const abs = join(root, RULES_ENTRY);
  if (!existsSync(abs)) {
    return [{ file: RULES_ENTRY, message: 'agent 执行层不存在' }];
  }
  const lines = lineCount(readUtf8(abs));
  if (lines > AGENT_LAYER_MAX_LINES) {
    return [{ file: RULES_ENTRY, message: `执行层共 ${lines} 行，超过 ${AGENT_LAYER_MAX_LINES} 行上限` }];
  }
  return [];
}

// 项目 Markdown：仓库内的 .md，跳过依赖、构建产物和外部技能目录。
// 用 realpath 挡住指向已访问目录的符号链接，避免走不出来。
function projectMarkdown(root) {
  const docs = [];
  const seen = new Set();
  function walk(dir, rel) {
    let real;
    try {
      real = realpathSync(dir);
    } catch {
      return;
    }
    if (seen.has(real)) return;
    seen.add(real);
    let names;
    try {
      names = readdirSync(dir);
    } catch {
      return;
    }
    for (const name of names) {
      if (SKIP_DIRS.has(name)) continue;
      const childRel = rel ? `${rel}/${name}` : name;
      if (childRel === EXTERNAL_DOC_PREFIX || childRel.startsWith(`${EXTERNAL_DOC_PREFIX}/`)) continue;
      const abs = join(dir, name);
      let st;
      try {
        st = statSync(abs);
      } catch {
        continue;
      }
      if (st.isDirectory()) walk(abs, childRel);
      else if (name.endsWith('.md')) docs.push({ file: childRel, abs });
    }
  }
  walk(root, '');
  docs.sort((left, right) => left.file.localeCompare(right.file, 'en'));
  return docs;
}

function taskNames(source) {
  const match = source.match(/^TASKS\s*:=\s*(.+)$/m);
  if (!match) return null;
  return match[1].trim().split(/\s+/).filter(Boolean);
}

function difference(left, right) {
  return left.filter(name => !right.includes(name));
}

// 列表项行尾只能是两种标记之一。标记必须贴在行尾；正文里再出现标记词，算语法非法。
function classifyMarker(content) {
  const trimmed = content.trimEnd();
  const none = '（本条无对应检查）';
  const check = /（检查：([a-z0-9-]+)）$/.exec(trimmed);
  const noneAtEnd = trimmed.endsWith(none);
  if (noneAtEnd && check) return { kind: 'illegal' };
  if (noneAtEnd) {
    const body = trimmed.slice(0, -none.length);
    if (body.trim().length === 0 || body.includes('本条无对应检查') || body.includes('检查：')) return { kind: 'illegal' };
    return { kind: 'none' };
  }
  if (check) {
    const body = trimmed.slice(0, -check[0].length);
    if (body.trim().length === 0 || body.includes('本条无对应检查') || body.includes('检查：')) return { kind: 'illegal' };
    return { kind: 'check', task: check[1] };
  }
  if (trimmed.includes('本条无对应检查') || trimmed.includes('检查：')) return { kind: 'illegal' };
  return { kind: 'missing' };
}

function assertRuleMarkers(root) {
  const violations = [];
  const markerAbs = join(root, MARKER_DOC);
  if (!existsSync(markerAbs)) {
    violations.push({ file: MARKER_DOC, message: '缺少执行层标记的人读说明' });
  } else {
    const text = readUtf8(markerAbs);
    if (!/^## 执行层标记\s*$/m.test(text)) {
      violations.push({ file: MARKER_DOC, message: '人读说明缺少「执行层标记」一节' });
    }
    if (!text.includes('（本条无对应检查）') || !text.includes('（检查：')) {
      violations.push({ file: MARKER_DOC, message: '人读说明须给出「（检查：<任务>）」和「（本条无对应检查）」两种标记' });
    }
  }
  const tasksAbs = join(root, 'Makefile');
  if (!existsSync(tasksAbs)) {
    violations.push({ file: 'Makefile', message: '找不到门禁任务清单' });
  } else {
    const tasks = taskNames(readUtf8(tasksAbs));
    if (!tasks) {
      violations.push({ file: 'Makefile', message: '找不到 TASKS := ... 形式的任务清单' });
    } else {
      if (new Set(tasks).size !== tasks.length) {
        violations.push({ file: 'Makefile', message: '任务清单有重复项' });
      }
      if (new Set(CHECK_ENTRIES).size !== CHECK_ENTRIES.length) {
        violations.push({ file: 'scripts/rules/check-rules.mjs', message: 'CHECK_ENTRIES 有重复项' });
      }
      const unregistered = difference([...new Set(tasks)], CHECK_ENTRIES);
      const stale = difference(CHECK_ENTRIES, [...new Set(tasks)]);
      if (unregistered.length > 0 || stale.length > 0) {
        const parts = [];
        if (unregistered.length > 0) parts.push(`未登记 ${unregistered.join('、')}`);
        if (stale.length > 0) parts.push(`登记已不存在 ${stale.join('、')}`);
        violations.push({ file: 'Makefile', message: `任务清单与 CHECK_ENTRIES 不一致：${parts.join('；')}` });
      }
    }
  }
  const agentAbs = join(root, RULES_ENTRY);
  if (!existsSync(agentAbs)) {
    violations.push({ file: RULES_ENTRY, message: 'agent 执行层不存在，无法核对规则标记' });
    return violations;
  }
  const lines = readUtf8(agentAbs).split('\n');
  if (lines.at(-1) === '') lines.pop();
  lines.forEach((line, index) => {
    const number = index + 1;
    if (line.trim().length === 0) return;
    if (/^ {0,3}#{1,6}\s+\S/.test(line)) return;
    const item = /^ {0,3}[-*]\s+(.*)$/.exec(line);
    if (!item) {
      violations.push({ file: RULES_ENTRY, message: `第 ${number} 行出现未标记的语句` });
      return;
    }
    const marker = classifyMarker(item[1]);
    if (marker.kind === 'missing') {
      violations.push({ file: RULES_ENTRY, message: `第 ${number} 行的规则条目缺少标记` });
    } else if (marker.kind === 'illegal') {
      violations.push({ file: RULES_ENTRY, message: `第 ${number} 行的标记语法非法` });
    } else if (marker.kind === 'check' && !CHECK_ENTRIES.includes(marker.task)) {
      violations.push({ file: RULES_ENTRY, message: `第 ${number} 行的标记引用了不存在的检查入口：${marker.task}` });
    }
  });
  return violations;
}

// 从迁移 SQL 的 Up 段读出 ENUM 的库、表、列和声明顺序，不硬编码取值。
// Down 段是回滚快照，不能覆盖现行定义。后续迁移里的 MODIFY 替换同列的旧取值。
function schemaEnums(root) {
  const directory = join(root, 'backend/migrations');
  const enums = [];
  const violations = [];
  if (!existsSync(directory)) return { enums, violations };
  const files = [];
  function walk(dir, rel) {
    for (const name of readdirSync(dir)) {
      const abs = join(dir, name);
      const childRel = rel ? `${rel}/${name}` : name;
      const st = statSync(abs);
      if (st.isDirectory()) walk(abs, childRel);
      else if (name.endsWith('.sql')) files.push({ file: `backend/migrations/${childRel}`, abs, rel: childRel });
    }
  }
  walk(directory, '');
  files.sort((left, right) => left.rel.localeCompare(right.rel, 'en'));
  const seen = new Map();
  for (const sql of files) {
    const schema = sql.rel.includes('/') ? sql.rel.slice(0, sql.rel.indexOf('/')) : '';
    let table = null;
    let inDown = false;
    readUtf8(sql.abs).split('\n').forEach((line, index) => {
      const trimmed = line.trim();
      if (/^--\s*\+goose\s+Down\b/i.test(trimmed)) {
        inDown = true;
        table = null;
        return;
      }
      if (/^--\s*\+goose\s+Up\b/i.test(trimmed)) {
        inDown = false;
        table = null;
        return;
      }
      if (inDown) return;
      const tableName = /(?:CREATE|ALTER)\s+TABLE(?:\s+IF\s+(?:NOT\s+)?EXISTS)?\s+`([^`]+)`/i.exec(line);
      if (tableName) table = tableName[1];
      const decl = /`([A-Za-z0-9_]+)`\s+enum\s*\(([^)]*)\)/i.exec(line);
      if (!decl) return;
      const values = [...decl[2].matchAll(/'([^']*)'/g)].map(found => found[1]);
      if (!table) {
        violations.push({ file: sql.file, message: `第 ${index + 1} 行的 ENUM 没有所属表` });
        return;
      }
      const key = `${table}.${decl[1]}`;
      const id = schema ? `${schema}.${key}` : key;
      const previous = seen.get(id);
      if (previous) {
        previous.values = values;
        previous.file = sql.file;
        return;
      }
      const entry = { id, key, schema, table, column: decl[1], values, file: sql.file };
      seen.set(id, entry);
      enums.push(entry);
    });
  }
  return { enums, violations };
}

function resolveEnumColumns(token, enums) {
  const parts = token.split('.');
  if (parts.length === 2) return enums.filter(entry => entry.table === parts[0] && entry.column === parts[1]);
  if (parts.length === 3) {
    return enums.filter(entry => entry.schema === parts[0] && entry.table === parts[1] && entry.column === parts[2]);
  }
  return [];
}

function enumOrderBlocks(text) {
  const lines = text.split('\n');
  const blocks = [];
  for (let index = 0; index < lines.length; index++) {
    if (!/^```enum-order\s*$/.test(lines[index].trim())) continue;
    const opening = index + 1;
    const body = [];
    index++;
    while (index < lines.length && !/^```\s*$/.test(lines[index].trim())) {
      body.push(lines[index]);
      index++;
    }
    blocks.push({ line: opening, body: body.join('\n'), unclosed: index >= lines.length });
  }
  return blocks;
}

// 清单只有两种合法内容：单独一行 all，或每行一个已存在的表.列。
function parseEnumOrder(body, enums) {
  const lines = body.split('\n').map(line => line.trim()).filter(line => line.length > 0);
  if (lines.length === 0) return { error: '顺序敏感枚举清单是空的' };
  if (lines.includes('all') && lines.length !== 1) return { error: 'all 必须单独占一块，不能和列名混写' };
  if (lines.length === 1 && lines[0] === 'all') return { all: true, columns: new Set() };
  const columns = [];
  for (const line of lines) {
    if (!/^[A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+){1,2}$/.test(line)) return { error: `无法识别的清单行：${line}` };
    const matched = resolveEnumColumns(line, enums);
    if (matched.length === 0) return { error: `清单中的 ${line} 不是迁移 schema 里的 ENUM 列` };
    if (matched.length > 1) return { error: `清单中的 ${line} 对应多个库，请写成 库.表.列` };
    columns.push(matched[0].id);
  }
  return { all: false, columns: new Set(columns) };
}

function valueLists(line) {
  const plain = line.replace(/[`*]/g, '');
  const found = plain.matchAll(/[A-Za-z][A-Za-z0-9_]*(?:\s*[/、,，|／]\s*[A-Za-z][A-Za-z0-9_]*)+/g);
  return [...found].map(match => match[0].split(/[/、,，|／]/).map(token => token.trim()).filter(Boolean));
}

function assertEnumValueStrings(root) {
  const { enums, violations } = schemaEnums(root);
  const bySignature = new Map();
  for (const entry of enums) {
    const signature = [...entry.values].sort().join('\0');
    if (!bySignature.has(signature)) bySignature.set(signature, []);
    bySignature.get(signature).push(entry);
  }
  const docs = projectMarkdown(root);
  const blocks = [];
  for (const doc of docs) {
    for (const block of enumOrderBlocks(readUtf8(doc.abs))) blocks.push({ ...block, file: doc.file });
  }
  if (blocks.length === 0) {
    violations.push({ file: ENUM_ORDER_DOC, message: '缺少 enum-order 清单，应写在「顺序敏感的数据库枚举」一节' });
    return violations;
  }
  if (blocks.length > 1) {
    for (const block of blocks) {
      violations.push({ file: block.file, message: `第 ${block.line} 行的 enum-order 清单不唯一` });
    }
    return violations;
  }
  const block = blocks[0];
  if (block.file !== ENUM_ORDER_DOC) {
    violations.push({ file: block.file, message: `顺序敏感枚举清单必须写在 ${ENUM_ORDER_DOC}` });
    return violations;
  }
  if (block.unclosed) {
    violations.push({ file: block.file, message: `第 ${block.line} 行的 enum-order 清单没有闭合` });
    return violations;
  }
  const orderDoc = docs.find(doc => doc.file === ENUM_ORDER_DOC);
  const orderText = orderDoc ? readUtf8(orderDoc.abs) : '';
  if (!/^## 顺序敏感的数据库枚举\s*$/m.test(orderText)) {
    violations.push({ file: ENUM_ORDER_DOC, message: '人读说明缺少「顺序敏感的数据库枚举」一节' });
  }
  const policy = parseEnumOrder(block.body, enums);
  if (policy.error) {
    violations.push({ file: block.file, message: `第 ${block.line} 行的顺序敏感枚举清单格式错误：${policy.error}` });
    return violations;
  }
  for (const doc of docs) {
    readUtf8(doc.abs).split('\n').forEach((line, index) => {
      for (const tokens of valueLists(line)) {
        const signature = [...tokens].sort().join('\0');
        const matched = (bySignature.get(signature) ?? []).filter(entry => entry.values.length === tokens.length);
        for (const entry of matched) {
          const sameOrder = entry.values.every((value, tokenIndex) => value === tokens[tokenIndex]);
          const sensitive = policy.all || policy.columns.has(entry.id);
          if (!sensitive && sameOrder) continue;
          const reason = sensitive
            ? '该列顺序敏感，文档只能指向迁移 schema，不能重述取值列表'
            : '取值顺序与迁移 schema 不一致';
          violations.push({
            file: doc.file,
            message: `第 ${index + 1} 行重述了 ${entry.key} 的取值列表（文档 ${tokens.join('/')}，schema ${entry.values.join('/')}，${entry.file}）。${reason}`,
          });
        }
      }
    });
  }
  return violations;
}

function headingPlain(text) {
  return text
    .replace(/\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/`([^`]*)`/g, '$1')
    .replace(/<[^>]+>/g, '')
    .replace(/\*\*([^*]+)\*\*/g, '$1')
    .replace(/\*([^*]+)\*/g, '$1')
    .trim();
}

// slug 对齐常见文档锚点：去标点、小写、空白改连字符。重复标题从第二个起加 -1、-2。
function slug(text) {
  return headingPlain(text)
    .toLowerCase()
    .replace(/[^\p{L}\p{N}\s-]/gu, '')
    .trim()
    .replace(/\s+/g, '-');
}

function headingIndex(text) {
  const anchors = new Set();
  const raws = new Set();
  const counts = new Map();
  let fence = false;
  for (const line of text.split('\n')) {
    if (/^ {0,3}```/.test(line)) {
      fence = !fence;
      continue;
    }
    if (fence) continue;
    const heading = /^(#{1,6})\s+(.+?)\s*#*\s*$/.exec(line.trim());
    if (!heading) continue;
    raws.add(heading[2].trim());
    const base = slug(heading[2]);
    if (base.length === 0) continue;
    const seen = counts.get(base) ?? 0;
    counts.set(base, seen + 1);
    anchors.add(seen === 0 ? base : `${base}-${seen}`);
  }
  return { anchors, raws };
}

function anchorMatches(index, hash) {
  let decoded;
  try {
    decoded = decodeURIComponent(hash);
  } catch {
    return false;
  }
  if (index.raws.has(decoded) || index.anchors.has(decoded)) return true;
  const normalized = slug(decoded);
  return normalized.length > 0 && index.anchors.has(normalized);
}

function withinRoot(root, abs) {
  const rel = relative(root, abs);
  return rel === '' || (!rel.startsWith('..') && !isAbsolute(rel));
}

function linkTargetViolations(root, file, line, dest, headingCache) {
  const cleaned = dest.startsWith('<') && dest.endsWith('>') ? dest.slice(1, -1) : dest;
  if (cleaned.length === 0) return [{ file, message: `第 ${line} 行的链接目标是空的` }];
  const hashAt = cleaned.indexOf('#');
  const pathPart = hashAt === -1 ? cleaned : cleaned.slice(0, hashAt);
  const hash = hashAt === -1 ? '' : cleaned.slice(hashAt + 1);
  if (pathPart.startsWith('//') || /^[a-z][a-z0-9+.-]*:/i.test(pathPart)) return [];
  let decodedPath = pathPart;
  if (pathPart.length > 0) {
    try {
      decodedPath = decodeURIComponent(pathPart);
    } catch {
      return [{ file, message: `第 ${line} 行的链接无法解码：${pathPart}` }];
    }
  }
  const fromAbs = join(root, file);
  const abs = pathPart.length === 0 ? fromAbs : resolve(dirname(fromAbs), decodedPath);
  if (!withinRoot(root, abs)) return [{ file, message: `第 ${line} 行的链接越出仓库：${cleaned}` }];
  if (!existsSync(abs)) return [{ file, message: `第 ${line} 行的链接指向不存在的文件：${cleaned}` }];
  if (hash.length === 0) return [];
  const st = statSync(abs);
  if (st.isDirectory()) return [{ file, message: `第 ${line} 行的目录链接不能带锚点：${cleaned}` }];
  if (!abs.endsWith('.md')) return [];
  let index = headingCache.get(abs);
  if (!index) {
    index = headingIndex(readUtf8(abs));
    headingCache.set(abs, index);
  }
  if (!anchorMatches(index, hash)) return [{ file, message: `第 ${line} 行的锚点无法解析：${cleaned}` }];
  return [];
}

function visibleLines(text) {
  const rows = [];
  let fence = false;
  text.split('\n').forEach((line, index) => {
    if (/^ {0,3}```/.test(line)) {
      fence = !fence;
      return;
    }
    if (!fence) rows.push({ line, number: index + 1 });
  });
  return rows;
}

function assertCrossDocLinks(root) {
  const violations = [];
  const headingCache = new Map();
  for (const doc of projectMarkdown(root)) {
    const text = readUtf8(doc.abs);
    headingCache.set(doc.abs, headingIndex(text));
    // 冻结文档顶部链接已由 assertFrozenDeclarations 单独校验；历史 Rust 归档规格不再跟随代码重构修改。
    if (FROZEN_DOCUMENTS.includes(doc.file) || doc.file.startsWith('docs/feats/rust-backend-refactor/')) {
      continue;
    }
    const rows = visibleLines(text);
    const definitions = new Map();
    for (const row of rows) {
      const defined = /^\[([^\]]+)\]:\s+(\S+)/.exec(row.line.trim());
      if (!defined) continue;
      definitions.set(defined[1].toLowerCase(), { dest: defined[2], line: row.number });
      violations.push(...linkTargetViolations(root, doc.file, row.number, defined[2], headingCache));
    }
    for (const row of rows) {
      for (const match of row.line.matchAll(/!?\[[^\]]*\]\(([^)\s]+)(?:\s+[^)]*)?\)/g)) {
        violations.push(...linkTargetViolations(root, doc.file, row.number, match[1], headingCache));
      }
      for (const match of row.line.matchAll(/!?\[([^\]]*)\]\[([^\]]*)\]/g)) {
        const id = (match[2] || match[1]).toLowerCase();
        if (!definitions.has(id)) {
          violations.push({ file: doc.file, message: `第 ${row.number} 行的引用式链接没有定义：${id}` });
        }
      }
    }
  }
  return violations;
}

// INVARIANTS 是六条文档层不变量的唯一登记处；assert 为 null 表示该断言尚未实现，
// 报告必须显式标注「尚未实现」，不得把它计入已验证而制造假绿。
// 已实现的断言签名是 assert(root)，返回被违反的清单 [{ file, message }]，空数组表示通过；
// file 用相对仓库根的路径，便于维护者直接定位。
// 这里只判定文档层不变量：依赖方向、表归属与接口契约机器判不了，仍由人工核对。
export const INVARIANTS = [
  { id: 'agent-layer-size', title: 'agent 执行层的行数上限（100 行以内）', assert: assertAgentLayerSize },
  { id: 'rule-marker', title: '执行层的规范性语句指向检查入口，或原地标注「本条无对应检查」', assert: assertRuleMarkers },
  { id: 'enum-value-strings', title: '数据库枚举的取值串不得出现在任何文档中，只能是指向迁移 schema 的指针', assert: assertEnumValueStrings },
  { id: 'cross-doc-links', title: '跨文档引用的文件与锚点均可解析', assert: assertCrossDocLinks },
  { id: 'frozen-documents', title: '冻结文档顶部带冻结声明并指向维护入口', assert: assertFrozenDeclarations },
  { id: 'adr-numbering', title: '架构决策目录编号连续、每份带状态标注', assert: assertAdrNumbering },
];

// main 逐条判定不变量并报告结果；有违反返回 1，用法错误返回 2，无违反返回 0。
// 尚未实现的断言既不算失败也不算通过，只在报告与摘要里显式列出。
export function main(args = [], {
  log = console.log, error = console.error, root = ROOT, invariants = INVARIANTS,
} = {}) {
  if (args.length > 0) {
    error('用法：make check-rules');
    return 2;
  }
  const failed = [];
  let unimplemented = 0;
  for (const invariant of invariants) {
    if (!invariant.assert) {
      unimplemented++;
      log(`尚未实现：${invariant.title}`);
      continue;
    }
    const violations = invariant.assert(root) ?? [];
    if (violations.length === 0) {
      log(`通过：${invariant.title}`);
      continue;
    }
    failed.push(invariant);
    error(`失败：[${invariant.id}] ${invariant.title}`);
    for (const violation of violations) error(`  ${violation.file}：${violation.message}`);
  }
  log(`规则层检查：${failed.length} 条失败，${unimplemented} 条尚未实现。`);
  return failed.length > 0 ? 1 : 0;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) process.exitCode = main(process.argv.slice(2));
