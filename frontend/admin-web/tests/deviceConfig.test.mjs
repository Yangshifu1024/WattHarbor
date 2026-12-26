import assert from 'node:assert/strict';
import test from 'node:test';
import {
  computeDeviceConfigDiffs,
  createDefaultDeviceConfigSpec,
  formValuesToSpec,
  specToFormValues,
  validateDeviceConfigSpec,
  validateUpgradeID,
} from '../src/utils/deviceConfig.ts';
import { findRoutePermission, NAV_LINKS } from '../src/routes/navConfig.ts';

test('deviceConfig 表单模型转换无精度丢失且协议边界校验精确', () => {
  const def = createDefaultDeviceConfigSpec();
  assert.equal(validateDeviceConfigSpec(def), null);

  const formVals = specToFormValues(def);
  formVals.float_watts = 12.5;
  formVals.card_deduct_yuan = 1.6;
  formVals.tier_watts = [125.5, 250, 350, 450, 550];
  formVals.remove_power_watts = 18.5;
  formVals.temp_guard_enabled = true;
  formVals.temp_guard_celsius = 72;

  const spec = formValuesToSpec(formVals);
  assert.equal(spec.local.float_deci_watts, 125);
  assert.equal(spec.local.card_deduct_deci_yuan, 16);
  assert.equal(spec.local.tier_deci_watts[0], 1255);
  assert.equal(spec.remove_power_deciwatts, 185);
  assert.equal(spec.local.temperature_guard, 72);
  assert.equal(validateDeviceConfigSpec(spec), null);

  // 非递增档位功率被拒绝
  const badTier = structuredClone(spec);
  badTier.local.tier_deci_watts[1] = 1200;
  assert.ok(validateDeviceConfigSpec(badTier)?.includes('第 2 档'));

  // 0xFFF1 保留失败值拒绝
  const badRemove = structuredClone(spec);
  badRemove.remove_power_deciwatts = 0xfff1;
  assert.ok(validateDeviceConfigSpec(badRemove));

  // 心跳边界检验
  const badHB = structuredClone(spec);
  badHB.idle_heartbeat_seconds = 20;
  badHB.charging_heartbeat_seconds = 30;
  assert.ok(validateDeviceConfigSpec(badHB)?.includes('心跳'));
});

test('validateUpgradeID 与差异对比及路由权限注册检查', () => {
  assert.equal(validateUpgradeID('', false, 'reset'), null);
  assert.ok(validateUpgradeID('ABC', true, 'reset'));
  assert.equal(validateUpgradeID('SH10SP09', true, 'upgrade_mode_1'), null);
  assert.ok(validateUpgradeID('BAD ID', true, 'upgrade_mode_1'));
  assert.ok(validateUpgradeID('TOO_LONG_ID', true, 'upgrade_mode_2'));

  const desired = createDefaultDeviceConfigSpec();
  const reported = structuredClone(desired.local);
  reported.volume = 8;
  const diffs = computeDeviceConfigDiffs(desired, reported, 150);
  assert.equal(diffs.some((d) => d.key === 'volume'), true);
  assert.equal(diffs.some((d) => d.key === 'remove_power_deciwatts'), true);

  assert.equal(NAV_LINKS.some((item) => item.key === '/device-param-templates'), true);
  assert.equal(findRoutePermission('/device-param-templates'), 'device.read');
});
