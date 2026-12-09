import test from 'node:test';
import assert from 'node:assert/strict';
import { clockToMinute, minuteToClock, validatePeriodEndMinute } from '../src/pages/schemes/periodTime.ts';

const period = end_minute => ({ end_minute });

test('parses only complete HH:mm times, including the distinct end of day', () => {
  for (const [clock, minute] of [['00:00', 0], ['00:01', 1], ['08:00', 480], ['18:37', 1117], ['23:59', 1439], ['24:00', 1440]]) {
    assert.equal(clockToMinute(clock), minute);
    assert.equal(minuteToClock(minute), clock);
  }
  for (const invalid of ['', '8:00', '08:0', '08', ' 08:00 ', '24:01', '25:00', '12:60', '-1:00', '12:1.5', '08:00:00', 'NaN:00', null, undefined, 480]) {
    assert.equal(clockToMinute(invalid), undefined, String(invalid));
  }
});

test('validates boundaries against both neighbors and keeps the last period at 24:00', () => {
  const periods = [period(480), period(1080), period(1440)];
  assert.equal(validatePeriodEndMinute(periods, 0, 540), undefined);
  assert.equal(validatePeriodEndMinute(periods, 1, 1117), undefined);
  assert.equal(validatePeriodEndMinute(periods, 2, 1440), undefined);
  assert.equal(validatePeriodEndMinute([period(1440)], 0, 1440), undefined);
  for (const invalid of [480, 1440, 0, -1, 1500, 600.5, undefined, NaN]) {
    assert.ok(validatePeriodEndMinute(periods, 1, invalid));
  }
  assert.match(validatePeriodEndMinute(periods, 1, 480), /08:00.*24:00/);
  assert.match(validatePeriodEndMinute(periods, 2, 1200), /固定为 24:00/);
  assert.ok(validatePeriodEndMinute([period(1440), period(1440)], 1, 1440));
  for (const index of [-1, 0.5, 3]) assert.ok(validatePeriodEndMinute(periods, index, 600));
});
