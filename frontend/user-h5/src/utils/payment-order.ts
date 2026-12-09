import type { SessionStore } from '../api/session';

/** 通过原支付摘要定位充电订单，设备与插座只缩小候选，不能替代支付单号匹配。 */
export async function findPaymentOrder(
  app: Pick<SessionStore, 'request'>,
  paymentNo: string,
  deviceId: string | undefined,
  portNo: number,
  current: () => boolean,
): Promise<string | null> {
  const ongoing = await app.request('GET', '/user/charge/ongoing');
  if (!current()) return null;
  const candidates: string[] = [];
  const matches = (row: any) =>
    row && typeof row.order_no === 'string' && row.order_no && row.device_id === deviceId && Number(row.port_no) === portNo;
  if (matches(ongoing)) candidates.push(ongoing.order_no);
  const history = await app.request('GET', '/user/charge/history', { page: 1, page_size: 20 });
  if (!current()) return null;
  for (const row of history.items || []) {
    if (matches(row) && !candidates.includes(row.order_no)) candidates.push(row.order_no);
  }
  for (const no of candidates) {
    const detail = await app.request('GET', '/user/charge/' + encodeURIComponent(no));
    if (!current()) return null;
    if (detail.order_no === no && detail.payment?.order_no === paymentNo) return no;
  }
  return null;
}
