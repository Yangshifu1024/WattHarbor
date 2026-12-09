import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { PageHeader } from '../components/Header';

const typeLabels: Record<string, string> = {
  amount: '立减券',
  percentage: '折扣券',
  time_free: '免费时长券',
};

function view(item: any) {
  return {
    ...item,
    typeText: typeLabels[item.discount_type] || item.discount_type,
    minimumText: ((item.min_charge_cents || 0) / 100).toFixed(2),
    expiresText: item.expires_at ? new Date(item.expires_at).toLocaleString('zh-CN', { hour12: false }) : '长期有效',
  };
}

export function AvailableCouponsPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(async () => {
    const generation = ++generationRef.current;
    if (!session.token) {
      setItems([]);
      setLoading(false);
      setNeedsLogin(true);
      setError('');
      return;
    }
    setLoading(true);
    setError('');
    setNeedsLogin(false);
    try {
      const result = await session.request('GET', '/user/coupons');
      if (!mountedRef.current || generation !== generationRef.current) return;
      if (!result || !Array.isArray(result.items)) throw new Error('可用券响应异常');
      setItems(result.items.map(view));
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '可用券读取失败');
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    load();
  }, [load, token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="可用券查询" />
      {needsLogin && (
        <div className="card">
          <span>登录后查询优惠券</span>
          <button
            type="button"
            className="account-action"
            data-variant="primary"
            onClick={handleLogin}
            disabled={loading}
          >
            微信登录
          </button>
        </div>
      )}
      {loading && !items.length && <div className="card">正在读取可用券…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={load} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {items.map((item, index) => (
        <div className="coupon card" key={String(item?.grant_id ?? index)}>
          <div className="row">
            <div className="name">{item?.name}</div>
            <span className="tag tag-green">可用</span>
          </div>
          <div>
            {item?.typeText} · 满 ¥{item?.minimumText} 可用
          </div>
          <div className="text-secondary">有效期至 {item?.expiresText}</div>
        </div>
      ))}
      {!loading && !error && !items.length && !needsLogin && (
        <div className="card">当前没有符合查询条件的优惠券</div>
      )}
      <div className="card">
        <button type="button" className="account-action" onClick={() => navigate('/coupons/my')}>
          查看我的全部优惠券
        </button>
        <button type="button" className="account-action" onClick={() => navigate('/scan')}>
          去扫码充电
        </button>
      </div>
    </div>
  );
}
