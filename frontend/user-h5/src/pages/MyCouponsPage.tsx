import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { Segments } from '../components/Segments';

const statusValues = ['unused', 'used', 'expired'];
const statusLabels = ['可使用', '已使用', '已过期'];
const statusText: Record<string, string> = {
  unused: '可使用',
  used: '已使用',
  expired: '已过期',
  reserved: '支付占用',
};
const typeLabels: Record<string, string> = {
  amount: '立减券',
  percentage: '折扣券',
  time_free: '免费时长券',
};

function formatCoupon(item: any) {
  const discount =
    item.discount_type === 'percentage'
      ? `${item.discount_percent || 0}% 折扣`
      : item.discount_type === 'time_free'
        ? '充电费用抵扣'
        : `立减 ¥${((item.discount_value_cents || 0) / 100).toFixed(2)}`;
  return {
    ...item,
    statusText: statusText[item.status] || item.status,
    typeText: typeLabels[item.discount_type] || item.discount_type,
    discountText: discount,
    minimumText: (item.min_charge_cents / 100).toFixed(2),
    expiresText: item.expired_at ? new Date(item.expired_at).toLocaleString() : '—',
  };
}

export function MyCouponsPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(0);
  const [statusIndex, setStatusIndex] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const generationRef = useRef(0);
  const mountedRef = useRef(true);
  const pageSize = 20;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(
    async (reset = true, nextStatusIdx = statusIndex, currentPage = page) => {
      const generation = ++generationRef.current;
      if (!session.token) {
        setItems([]);
        setTotal(0);
        setPage(0);
        setNeedsLogin(true);
        setLoading(false);
        setError('');
        return;
      }
      const targetPage = reset ? 1 : currentPage + 1;
      setLoading(true);
      setError('');
      setNeedsLogin(false);
      if (reset) {
        setItems([]);
        setTotal(0);
        setPage(0);
      }
      try {
        const status = statusValues[nextStatusIdx];
        const result = await session.request('GET', '/user/coupon/my', {
          status,
          page: targetPage,
          page_size: pageSize,
        });
        if (!mountedRef.current || generation !== generationRef.current) return;
        if (!result || !Array.isArray(result.items)) throw new Error('优惠券列表响应异常');
        const rows = result.items.map(formatCoupon);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setTotal(result.total);
        setPage(targetPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '优惠券读取失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
        }
      }
    },
    [page, statusIndex],
  );

  useEffect(() => {
    load(true, statusIndex, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load(true, statusIndex, 0);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的优惠券" />
      {needsLogin && (
        <LoginGate desc="登录后查看账户内可用优惠券" actionLabel="微信登录" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <Segments
          labels={statusLabels}
          selected={statusIndex}
          onSelect={(index) => {
            setStatusIndex(index);
            load(true, index, 0);
          }}
        />
      )}
      {items.map((item, index) => {
        const active = item?.status === 'unused';
        return (
          <div
            className={`coupon-ticket${active ? '' : ' coupon-ticket-muted'}`}
            key={String(item?.grant_id ?? index)}
          >
            <div className="coupon-ticket-left">
              <div className="coupon-ticket-value">{item?.discountText}</div>
              <div className="coupon-ticket-cond">满 ¥{item?.minimumText} 可用</div>
            </div>
            <div className="coupon-ticket-right">
              <div className="row">
                <div style={{ fontWeight: 700 }}>{item?.name}</div>
                <span className={`tag ${active ? 'tag-green' : 'tag-grey'}`} style={{ marginRight: 0 }}>
                  {item?.statusText}
                </span>
              </div>
              <div className="text-secondary">{item?.typeText}</div>
              <div className="text-secondary" style={{ fontSize: 12 }}>有效期至 {item?.expiresText}</div>
            </div>
          </div>
        );
      })}
      {loading && <div className="card">正在读取优惠券…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(true, statusIndex, 0)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {!loading && !error && !items.length && !needsLogin && (
        <div className="card">当前没有{statusLabels[statusIndex]}的优惠券</div>
      )}
      {items.length < total && !loading && (
        <button type="button" className="account-action" onClick={() => load(false, statusIndex, page)}>
          加载更多
        </button>
      )}
      {!needsLogin && (
        <>
          <button
            type="button"
            data-variant="primary"
            className="account-action"
            onClick={() => navigate('/coupons/available')}
          >
            查询可用券
          </button>
          <button type="button" className="account-action" onClick={() => navigate('/scan')}>
            去扫码充电
          </button>
        </>
      )}
    </div>
  );
}
