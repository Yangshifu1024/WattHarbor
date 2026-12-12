import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react';
import { apiGet, adminSession } from '../../api/client';
import { holdsPermission } from '../../utils/adminPermissions';

export const MOBILE_BADGES_REFRESH_EVENT = 'wh-admin-mobile-badges-refresh';
const VISIBILITY_THROTTLE_MS = 60_000;

export interface MobileBadgeCounts {
  alerts: number;
  feedback: number;
  faults: number;
  casework: number;
  walletRisks: number;
  refunds: number;
  meterReviews: number;
  invoices: number;
  billing: number;
}

export const EMPTY_MOBILE_BADGES: MobileBadgeCounts = {
  alerts: 0,
  feedback: 0,
  faults: 0,
  casework: 0,
  walletRisks: 0,
  refunds: 0,
  meterReviews: 0,
  invoices: 0,
  billing: 0,
};

export interface MobileBadgesContextValue {
  badges: MobileBadgeCounts;
  refresh: (force?: boolean) => void;
}

export const MobileBadgesContext = createContext<MobileBadgesContextValue>({
  badges: EMPTY_MOBILE_BADGES,
  refresh: () => {},
});

/** 任意子页面完成审批/确认/派单动作后通知底栏与工作台刷新待办红点。 */
export function triggerMobileBadgesRefresh(): void {
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent(MOBILE_BADGES_REFRESH_EVENT));
  }
}

async function fetchCount(
  url: string,
  params: Record<string, unknown> | undefined,
  signal: AbortSignal,
): Promise<number> {
  try {
    const res = await apiGet<{ total?: number }>(url, params, signal);
    return typeof res?.total === 'number' && Number.isFinite(res.total) ? res.total : 0;
  } catch {
    return 0;
  }
}

/**
 * 零后端改动：严格按当前账号持有权限并发查询最小载荷（page=1&page_size=1）聚合待办计数。
 * 无权限项绝不发送请求，任意单接口失败静默降级为 0。
 */
export async function fetchAuthorizedMobileBadges(
  permissions: ReadonlySet<string>,
  signal: AbortSignal,
): Promise<MobileBadgeCounts> {
  const canAlert = holdsPermission(permissions, 'alert.read');
  const canFeedback = holdsPermission(permissions, 'feedback.read');
  const canFault = holdsPermission(permissions, 'fault.read');
  const canWalletRisk = holdsPermission(permissions, 'finance.wallet_risk.review');
  const canRefund = holdsPermission(permissions, 'finance.refund.read');
  const canFinance = holdsPermission(permissions, 'finance.read');

  // 直接按 status=active 拉取待确认告警数，避免与 dashboard.active_alerts（含已确认未恢复）口径不一致。
  const alertsPromise = canAlert
    ? fetchCount('/api/v1/admin/alerts', { page: 1, page_size: 1, status: 'active' }, signal)
    : Promise.resolve(0);

  const feedbackPromise = canFeedback
    ? fetchCount('/api/v1/admin/feedback', { page: 1, page_size: 1, status: 'pending' }, signal)
    : Promise.resolve(0);

  const faultsPromise = canFault
    ? fetchCount('/api/v1/admin/device-fault-reports', { page: 1, page_size: 1, status: 'open' }, signal)
    : Promise.resolve(0);

  const walletRisksPromise = canWalletRisk
    ? fetchCount('/api/v1/admin/billing/wallet-risks', { page: 1, page_size: 1, status: 'pending' }, signal)
    : Promise.resolve(0);

  const refundsPromise = canRefund
    ? fetchCount('/api/v1/admin/billing/refunds', { page: 1, page_size: 1, status: 'pending' }, signal)
    : Promise.resolve(0);

  const meterReviewsPromise = canFinance
    ? fetchCount('/api/v1/admin/billing/meter-reviews', { page: 1, page_size: 1, status: 'pending' }, signal)
    : Promise.resolve(0);

  const invoicePendingPromise = canFinance
    ? fetchCount('/api/v1/admin/billing/invoices', { page: 1, page_size: 1, review_status: 'pending' }, signal)
    : Promise.resolve(0);

  const invoiceSecondPromise = canFinance
    ? fetchCount('/api/v1/admin/billing/invoices', { page: 1, page_size: 1, review_status: 'awaiting_second' }, signal)
    : Promise.resolve(0);

  const [alerts, feedback, faults, walletRisks, refunds, meterReviews, invPending, invSecond] =
    await Promise.all([
      alertsPromise,
      feedbackPromise,
      faultsPromise,
      walletRisksPromise,
      refundsPromise,
      meterReviewsPromise,
      invoicePendingPromise,
      invoiceSecondPromise,
    ]);

  const invoices = invPending + invSecond;
  return {
    alerts,
    feedback,
    faults,
    casework: feedback + faults,
    walletRisks,
    refunds,
    meterReviews,
    invoices,
    billing: walletRisks + refunds + meterReviews + invoices,
  };
}

export function useMobileBadges(permissions: ReadonlySet<string>, enabled = true): MobileBadgesContextValue {
  const [badges, setBadges] = useState<MobileBadgeCounts>(EMPTY_MOBILE_BADGES);
  const lastFetchedRef = useRef<number>(0);
  const generationRef = useRef<number>(0);
  const controllerRef = useRef<AbortController | null>(null);
  const permissionsKey = useMemo(() => [...permissions].sort().join(','), [permissions]);

  const runFetch = useCallback(
    (force = false) => {
      if (!enabled || !permissionsKey) return;
      const now = Date.now();
      if (!force && now - lastFetchedRef.current < VISIBILITY_THROTTLE_MS) return;

      controllerRef.current?.abort();
      const controller = new AbortController();
      controllerRef.current = controller;
      const current = ++generationRef.current;
      const epoch = adminSession.epoch();
      lastFetchedRef.current = now;

      void fetchAuthorizedMobileBadges(permissions, controller.signal).then((next) => {
        if (
          controller.signal.aborted
          || current !== generationRef.current
          || epoch !== adminSession.epoch()
        ) {
          return;
        }
        setBadges(next);
      });
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [enabled, permissionsKey],
  );

  useEffect(() => {
    if (!enabled) return undefined;
    lastFetchedRef.current = 0;
    runFetch(true);
    return () => {
      generationRef.current += 1;
      controllerRef.current?.abort();
    };
  }, [enabled, runFetch]);

  useEffect(() => {
    if (!enabled || typeof document === 'undefined' || typeof window === 'undefined') return undefined;
    const onVisibilityChange = () => {
      if (document.visibilityState === 'visible') {
        runFetch(false);
      }
    };
    const onForceRefresh = () => runFetch(true);
    document.addEventListener('visibilitychange', onVisibilityChange);
    window.addEventListener(MOBILE_BADGES_REFRESH_EVENT, onForceRefresh);
    return () => {
      document.removeEventListener('visibilitychange', onVisibilityChange);
      window.removeEventListener(MOBILE_BADGES_REFRESH_EVENT, onForceRefresh);
    };
  }, [enabled, runFetch]);

  return useMemo(
    () => ({
      badges,
      refresh: (force = true) => runFetch(force),
    }),
    [badges, runFetch],
  );
}

export function useMobileBadgesContext(): MobileBadgesContextValue {
  return useContext(MobileBadgesContext);
}
