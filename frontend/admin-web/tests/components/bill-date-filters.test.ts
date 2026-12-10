import dayjs, { type Dayjs } from 'dayjs';
import { expect, it } from 'vitest';
import { billDateFilters } from '../../src/pages/BillSearch';

it('重复查询使用同一个北京时间半开区间并保留所选结束日', () => {
  const dates: [Dayjs, Dayjs] = [dayjs('2026-12-29'), dayjs('2026-12-31')];
  const expected = { issued_from: '2026-12-29T00:00:00+08:00', issued_to: '2027-01-01T00:00:00+08:00' };
  expect(billDateFilters(dates)).toEqual(expected);
  expect(billDateFilters(dates)).toEqual(expected);
  expect(dates[1].format('YYYY-MM-DD')).toBe('2026-12-31');
});
