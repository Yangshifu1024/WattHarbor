import { test } from 'node:test';
import assert from 'node:assert/strict';
import { holdsPermission, readAdminPermissions } from '../src/utils/adminPermissions.ts';

function installStorage(entries) {
  const store = new Map(Object.entries(entries));
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (key) => store.has(key) ? store.get(key) : null,
      setItem: (key, value) => { store.set(key, String(value)); },
      removeItem: (key) => { store.delete(key); },
    },
  });
}

test('权限缓存只保留非空字符串', () => {
  installStorage({ cp_admin: JSON.stringify({ permissions: ['finance.read', '', 1, null, 'fault.read'] }) });
  const granted = readAdminPermissions();
  assert.deepEqual([...granted], ['finance.read', 'fault.read']);
  assert.equal(holdsPermission(granted, 'finance.read'), true);
  assert.equal(holdsPermission(granted, ['coupon.read', 'fault.read']), true);
  assert.equal(holdsPermission(granted, ['coupon.read', 'coupon.activity.read']), false);
});

test('权限缓存损坏时按空集合处理', () => {
  installStorage({ cp_admin: '{not-json' });
  assert.equal(readAdminPermissions().size, 0);
  installStorage({});
  assert.equal(holdsPermission(readAdminPermissions(), 'finance.read'), false);
});
