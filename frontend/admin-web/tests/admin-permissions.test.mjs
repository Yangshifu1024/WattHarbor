import { test } from 'node:test';
import assert from 'node:assert/strict';
import { canReviewInvoice, canReviewMeter, holdsPermission, readAdminPermissions } from '../src/utils/adminPermissions.ts';
import { ADMIN_PROFILE_KEY } from '../src/api/session.ts';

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
  installStorage({ [ADMIN_PROFILE_KEY]: JSON.stringify({ permissions: ['finance.read', '', 1, null, 'fault.read'] }) });
  const granted = readAdminPermissions();
  assert.deepEqual([...granted], ['finance.read', 'fault.read']);
  assert.equal(holdsPermission(granted, 'finance.read'), true);
  assert.equal(holdsPermission(granted, ['coupon.read', 'fault.read']), true);
  assert.equal(holdsPermission(granted, ['coupon.read', 'coupon.activity.read']), false);
});

test('权限缓存损坏时按空集合处理', () => {
  installStorage({ [ADMIN_PROFILE_KEY]: '{not-json' });
  assert.equal(readAdminPermissions().size, 0);
  installStorage({});
  assert.equal(holdsPermission(readAdminPermissions(), 'finance.read'), false);
});

test('复合财务权限要求角色与权限码同时满足', () => {
  assert.equal(canReviewInvoice({ role: 'customer_finance', permissions: ['invoice.review'] }), true);
  assert.equal(canReviewInvoice({ role: 'customer_finance', permissions: ['finance.read'] }), false);
  assert.equal(canReviewInvoice({ role: 'customer_admin', permissions: ['invoice.review'] }), false);
  assert.equal(canReviewMeter({ role: 'customer_finance', permissions: ['billing.meter.review'] }), true);
  assert.equal(canReviewMeter({ role: 'customer_ops', permissions: ['billing.meter.review'] }), false);
});
