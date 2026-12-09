import assert from 'node:assert/strict';
import test from 'node:test';
import { buildProvisionSQL, main } from './provision-runtime.mjs';

const env = { MYSQL_ROOT_PASSWORD: 'fixture-root', DB_APP_PASSWORD: 'fixture-app' };

test('password quoting preserves quotes, slashes and newlines inside SQL literal', () => {
  const sql = buildProvisionSQL({ ...env, DB_APP_PASSWORD: "x'\\\ny; GRANT ALL ON *.* TO 'evil'@'%';" });
  assert.ok(sql.startsWith("SET SESSION sql_mode='NO_BACKSLASH_ESCAPES';\n"));
  assert.ok(sql.includes("IDENTIFIED BY 'x''\\\ny; GRANT ALL ON *.* TO ''evil''@''%'';';"));
});

test('missing and NUL credentials fail before client execution without leaking values', () => {
  assert.throws(() => buildProvisionSQL({ ...env, DB_APP_PASSWORD: '' }), /DB_APP_PASSWORD is required/);
  assert.throws(() => buildProvisionSQL({ ...env, DB_APP_PASSWORD: 'secret\0value' }), { message: 'DB_APP_PASSWORD is required and must not contain NUL' });
});

test('grants only schema-local DML on wattharbor to the single runtime account', () => {
  const grants = buildProvisionSQL(env).split('\n').filter(row => row.startsWith('GRANT '));
  assert.deepEqual(grants, [
    "GRANT SELECT, INSERT, UPDATE, DELETE ON `wattharbor`.* TO 'wattharbor_app'@'%';",
  ]);
});

test('unknown arguments return usage without executing MySQL', () => {
  const previous = console.error;
  const messages = [];
  console.error = message => messages.push(message);
  try {
    assert.equal(main(['--unexpected'], env), 2);
    assert.deepEqual(messages, ['Usage: node scripts/db/provision-runtime.mjs']);
  } finally { console.error = previous; }
});
