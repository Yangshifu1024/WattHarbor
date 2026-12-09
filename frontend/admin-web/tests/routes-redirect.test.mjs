import { test } from 'node:test';
import assert from 'node:assert/strict';
import { findRoutePermission, resolveDefaultPath } from '../src/routes/navConfig.ts';
import { resolveLoginRedirect } from '../src/utils/loginRedirect.ts';

test('resolveDefaultPath 在缺少 dashboard.read 时落入第一个有权限菜单或 /security', () => {
  assert.equal(resolveDefaultPath(new Set(['dashboard.read', 'order.read'])), '/');
  assert.equal(resolveDefaultPath(new Set(['finance.refund.read'])), '/billing');
  assert.equal(resolveDefaultPath(new Set(['coupon.activity.read'])), '/coupons');
  assert.equal(resolveDefaultPath(new Set()), '/security');
});

test('findRoutePermission 精确匹配路由权限要求', () => {
  assert.equal(findRoutePermission('/'), 'dashboard.read');
  assert.equal(findRoutePermission('/orders'), 'order.read');
  assert.deepEqual(findRoutePermission('/billing'), ['finance.read', 'finance.wallet_risk.review', 'finance.refund.read']);
  assert.equal(findRoutePermission('/security'), null);
});

test('resolveLoginRedirect 仅允许站内非登录相对路径', () => {
  assert.equal(
    resolveLoginRedirect({ pathname: '/orders', search: '?order_no=1001', hash: '#timeline' }, '/'),
    '/orders?order_no=1001#timeline',
  );
  assert.equal(resolveLoginRedirect('/billing', '/'), '/billing');
  assert.equal(resolveLoginRedirect({ pathname: '/login', search: '?x=1' }, '/orders'), '/orders');
  assert.equal(resolveLoginRedirect('//evil.example/admin', '/'), '/');
  assert.equal(resolveLoginRedirect('https://evil.example', '/'), '/');
  assert.equal(resolveLoginRedirect(null, '/billing'), '/billing');
});
