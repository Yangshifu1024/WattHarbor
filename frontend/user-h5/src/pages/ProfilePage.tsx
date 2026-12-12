import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import type { ChargeUserProfile } from '../api/models';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { useTheme, type ThemeMode } from '../context/ThemeContext';
import { DevelopmentAccount } from '../components/DevelopmentAccount';
import { MobileHeader, Notice } from '../components/Header';
import { Icon, type IconName } from '../components/Icon';
import { ProfileIdentity } from '../components/ProfileIdentity';
import { TabBar } from '../components/TabBar';
import { formatOrder } from '../utils/order';

const services: [string, IconName, string][] = [
  ['在线卡', 'credit-card', '/wallet/cards'],
  ['我的账单', 'list', '/bills'],
  ['申请余额退款', 'reload', '/wallet/refund'],
  ['我的发票', 'file-generic', '/invoice/my'],
  ['优惠券', 'tags', '/coupons/my'],
  ['绑定手机号', 'phone', '/profile/phone'],
  ['我的反馈', 'message-square', '/feedback'],
  ['设备报修', 'settings', '/fault'],
  ['公告', 'volume-plus', '/announcements'],
];

type ProfileView = ChargeUserProfile & {
  balanceText: string;
  frozenText: string;
  registeredText: string;
};

const THEME_OPTIONS: { key: ThemeMode; label: string }[] = [
  { key: 'system', label: '跟随系统' },
  { key: 'light', label: '浅色' },
  { key: 'dark', label: '深色' },
];

export function ProfilePage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen, developmentLogin } = useSession();
  const { mode, setMode } = useTheme();

  const [profile, setProfile] = useState<ProfileView | null>(null);
  const [recentOrder, setRecentOrder] = useState<any>(null);
  const [orderError, setOrderError] = useState(false);
  const [orderLoading, setOrderLoading] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);
  const [loggingIn, setLoggingIn] = useState(false);

  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const loadRecentOrder = useCallback(async (generation: number) => {
    setOrderLoading(true);
    setOrderError(false);
    try {
      const result = await session.request('GET', '/user/charge/history', { page: 1, page_size: 1 });
      if (mountedRef.current && generation === generationRef.current) {
        setRecentOrder(result.items?.[0] || null);
      }
    } catch {
      if (mountedRef.current && generation === generationRef.current) setOrderError(true);
    } finally {
      if (mountedRef.current && generation === generationRef.current) setOrderLoading(false);
    }
  }, []);

  const refresh = useCallback(async () => {
    const generation = ++generationRef.current;
    setProfile(null);
    setRecentOrder(null);
    setOrderError(false);
    setOrderLoading(false);
    setError('');
    setNeedsLogin(!session.token);
    setLoading(false);
    if (!session.token) return;
    setLoading(true);
    try {
      const p = await session.request<ChargeUserProfile>('GET', '/user/profile');
      if (!p || typeof p.user_id !== 'string' || !/^[1-9]\d{0,19}$/.test(p.user_id)) {
        throw new Error('用户编号响应格式不正确，请重新读取');
      }
      if (!mountedRef.current || generation !== generationRef.current) return;
      setProfile({
        ...p,
        balanceText: (p.wallet.available_cents / 100).toFixed(2),
        frozenText: (p.wallet.frozen_cents / 100).toFixed(2),
        registeredText: p.registered_at.slice(0, 10),
      });
      loadRecentOrder(generation);
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '资料读取失败');
        setNeedsLogin(!session.token);
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) setLoading(false);
    }
  }, [loadRecentOrder]);

  useEffect(() => {
    setLoggingIn(false);
    refresh();
  }, [refresh, token, sessionGen]);

  async function handleLogin() {
    if (loggingIn) return;
    setLoggingIn(true);
    setError('');
    try {
      await session.login();
      if (mountedRef.current) await refresh();
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    } finally {
      if (mountedRef.current) setLoggingIn(false);
    }
  }

  async function handleLogout() {
    if (!window.confirm('退出登录?')) return;
    generationRef.current++;
    setLoading(false);
    try {
      await session.logout();
      if (mountedRef.current) {
        setProfile(null);
        setRecentOrder(null);
        setNeedsLogin(true);
        setError('');
        setLoading(false);
      }
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '退出失败，请重试');
    }
  }

  const order = recentOrder && formatOrder(recentOrder);

  return (
    <div className="mobile-shell">
      <div className="mobile-page">
        <MobileHeader />
        <div className="account-head-card">
          <div className="account-head">
            {profile?.avatar_url ? (
              <img className="avatar" src={profile.avatar_url} alt="" />
            ) : (
              <div className="avatar">
                <Icon name="user" size={23} />
              </div>
            )}
            {profile ? (
              <ProfileIdentity
                key={profile.user_id}
                profile={profile}
                refresh={refresh}
                onBindPhone={() => navigate('/profile/phone')}
              />
            ) : (
              <span className="section-title identity-copy">{needsLogin ? '未登录' : '我的账户'}</span>
            )}
            {developmentLogin && <DevelopmentAccount refresh={refresh} disabled={loggingIn || loading} />}
          </div>
        </div>
        {needsLogin && (
          <button
            type="button"
            className="btn-primary"
            data-variant="primary"
            disabled={loggingIn}
            onClick={handleLogin}
          >
            {loggingIn ? '登录中…' : developmentLogin ? '开发账号登录' : '微信登录'}
          </button>
        )}
        {loading && <Notice>正在读取个人资料…</Notice>}
        {error && (
          <Notice tone="error" retry={needsLogin ? handleLogin : refresh}>
            {error}
          </Notice>
        )}
        {profile && (
          <>
            <button type="button" className="wallet-panel" onClick={() => navigate('/wallet')}>
              <div className="section-line">
                <span>我的钱包</span>
                <span>查看钱包 ›</span>
              </div>
              <span>可用余额</span>
              <span className="wallet-amount">¥ {profile.balanceText}</span>
              {Number(profile.frozenText) > 0 && <span>冻结金额 ¥{profile.frozenText}</span>}
              {profile.wallet?.status === 'frozen' && <span>钱包已冻结，请联系客服</span>}
            </button>
            <div className="card" style={{ marginBottom: 12 }}>
              <div className="section-line" style={{ marginBottom: 8 }}>
                <span className="section-subtitle">最近充电订单</span>
                <button type="button" className="plain-action" onClick={() => navigate('/charge/history')}>
                  全部订单 ›
                </button>
              </div>
              {order ? (
                <button
                  type="button"
                  className="recent-order-box"
                  onClick={() => navigate('/charge/detail?order_id=' + encodeURIComponent(order.order_no))}
                >
                  <div className="entry-copy">
                    <span className="entry-title">
                      {order.station_name || order.device_id} · {order.port_no ?? '—'} 号端口
                    </span>
                    <span className="muted">
                      {order.statusLabel} · {order.totalText}
                    </span>
                  </div>
                  <span className="chevron">›</span>
                </button>
              ) : (
                <span className="muted">
                  {orderLoading
                    ? '正在读取订单…'
                    : orderError
                      ? '最近订单读取失败，可查看全部订单。'
                      : '暂无充电订单'}
                </span>
              )}
            </div>
          </>
        )}
        <div className="section-subtitle spaced">资产与账务</div>
        <div className="service-group-card">
          {services.slice(0, 5).map(([title, icon, path]) => (
            <button
              type="button"
              className="list-entry service-entry"
              key={path}
              onClick={() => navigate(path)}
            >
              <Icon name={icon} size={20} />
              <span className="entry-copy">{title}</span>
              <span className="chevron">›</span>
            </button>
          ))}
        </div>
        <div className="section-subtitle spaced">服务与支持</div>
        <div className="service-group-card">
          {services.slice(5).map(([title, icon, path]) => (
            <button
              type="button"
              className="list-entry service-entry"
              key={path}
              onClick={() => navigate(path)}
            >
              <Icon name={icon} size={20} />
              <span className="entry-copy">{title}</span>
              <span className="chevron">›</span>
            </button>
          ))}
        </div>
        <div className="section-subtitle spaced">外观设置</div>
        <div className="theme-setting-card">
          <div className="theme-setting-head">
            <span className="theme-setting-label">主题模式</span>
            <span className="muted">默认跟随设备</span>
          </div>
          <div className="theme-segment" role="radiogroup" aria-label="外观设置">
            {THEME_OPTIONS.map((option) => (
              <button
                key={option.key}
                type="button"
                role="radio"
                aria-checked={mode === option.key}
                className={`theme-segment-btn${mode === option.key ? ' active' : ''}`}
                onClick={() => setMode(option.key)}
              >
                {option.label}
              </button>
            ))}
          </div>
        </div>
        {profile && (
          <button type="button" className="account-logout" onClick={handleLogout}>
            退出登录
          </button>
        )}
      </div>
      <TabBar active="profile" />
    </div>
  );
}
