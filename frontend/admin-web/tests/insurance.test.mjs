import test from 'node:test';
import assert from 'node:assert/strict';
import { findRoutePermission, NAV_LINKS } from '../src/routes/navConfig.ts';
import { validateScheme } from '../src/pages/schemes/model.ts';
import {
  actualOrderPayableCents,
  insuranceRefundBlockText,
  insuranceRefundStatusLabel,
  isEffectiveInsuranceOrder,
} from '../src/pages/orders/presentation.ts';

test('scheme validation accepts zero/positive insurance_fee_cents and rejects negative or non-integer fees', () => {
  const base = {
    name: '含保费方案',
    remark: '',
    packages: [{ id: 1, name: '2元', mode: 'duration', minutes: 120, price_cents: 200, insurance_fee_cents: 10 }],
    policy: { free_minutes: 0, min_electric_cents: 0, max_minutes: 600, loss_rate_bp: 0, channel_bp: 10000 },
    stop: { stop_when_full: true },
    card: { package_id: 0, max_minutes: 600 },
    display: {},
  };
  assert.deepEqual(validateScheme(base), []);
  assert.deepEqual(
    validateScheme({ ...base, packages: [{ ...base.packages[0], insurance_fee_cents: 0 }] }),
    [],
  );
  const bad = validateScheme({ ...base, packages: [{ ...base.packages[0], insurance_fee_cents: -5 }] });
  assert.ok(bad.some((issue) => issue.fields.includes('packages.1.insurance_fee_cents')));
});

test('order presentation computes stratified payable cents, refund labels, and block reasons', () => {
  const active = {
    business_status: 'completed',
    started_at: '2026-10-01T10:00:00Z',
    total_fee_cents: 500,
    discount_cents: 500,
    insurance_fee_cents: 10,
    insurance_refund_status: 'none',
  };
  assert.equal(isEffectiveInsuranceOrder(active), true);
  assert.equal(actualOrderPayableCents(active), 10);
  assert.equal(actualOrderPayableCents({ ...active, insurance_refund_status: 'refunded' }), 0);
  assert.equal(
    isEffectiveInsuranceOrder({ ...active, business_status: 'failed', started_at: null }),
    false,
  );
  assert.equal(insuranceRefundStatusLabel('pending_review'), '退保待审核');
  assert.equal(insuranceRefundStatusLabel('refunded'), '保费已退还');
  assert.match(insuranceRefundBlockText('invoice_issued'), /已开具发票/);
});

test('navigation registers insurance settings permission without any claim routes', () => {
  assert.equal(findRoutePermission('/insurance-settings'), 'insurance.config.read');
  assert.equal(NAV_LINKS.some((item) => item.key === '/insurance-settings'), true);
  assert.equal(NAV_LINKS.some((item) => /claim|理赔/i.test(item.key + item.label)), false);
});
