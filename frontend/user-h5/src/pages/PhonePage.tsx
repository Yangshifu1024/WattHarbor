import { useCallback, useEffect, useRef, useState } from 'react';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { Icon } from '../components/Icon';
import { useAsyncOperation } from '../utils/useAsyncOperation';

export function PhonePage() {
  const { token, generation: sessionGen, developmentLogin } = useSession();

  const [loading, setLoading] = useState(false);
  const [bound, setBound] = useState(false);
  const [needsLogin, setNeedsLogin] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [phone, setPhone] = useState('');

  const op = useAsyncOperation(sessionGen);
  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  useEffect(() => {
    setPhone('');
    setBound(false);
    setError('');
    setNotice('');
  }, [sessionGen]);

  const load = useCallback(async () => {
    const generation = ++generationRef.current;
    if (!session.token) {
      setBound(false);
      setNeedsLogin(true);
      setLoading(false);
      setError('');
      setNotice('');
      return;
    }
    setLoading(true);
    setNeedsLogin(false);
    setError('');
    try {
      const profile = await session.request('GET', '/user/profile');
      if (mountedRef.current && generation === generationRef.current) {
        setBound(!!profile.phone_bound);
        setError('');
      }
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '账号状态读取失败');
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

  async function bindDevelopment() {
    if (op.busy) return;
    if (!/^1[3-9]\d{9}$/.test(phone)) {
      setError('请输入有效的测试手机号');
      return;
    }
    const operation = op.begin();
    if (!operation) return;
    setError('');
    setNotice('');
    try {
      const result = await session.request('POST', '/user/phone/bind', { phone });
      if (op.isVisible(operation)) {
        if (result.bound !== true) throw new Error('绑定结果未确认');
        setBound(true);
        setNotice('测试手机号已绑定。');
      }
    } catch (e) {
      if (op.isVisible(operation)) setError((e as Error).message || '绑定失败');
    } finally {
      op.finish(operation);
    }
  }

  async function unbind() {
    if (!bound || op.busy) return;
    const operation = op.begin();
    if (!operation) return;
    try {
      const confirmed = window.confirm('解除手机号绑定：解除后，部分账号服务可能无法使用。');
      if (!confirmed || !op.isVisible(operation)) return;
      setError('');
      setNotice('');
      const response = await session.request('POST', '/user/phone/unbind');
      if (!op.isVisible(operation)) return;
      if (!response || response.unbound !== true) throw new Error('解除结果未确认，请刷新账号状态');
      setBound(false);
      setNotice('手机号已解除绑定。');
    } catch (e) {
      if (op.isVisible(operation)) setError((e as Error).message || '解除失败，请重试');
    } finally {
      op.finish(operation);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="手机号" />
      {needsLogin && (
        <LoginGate
          desc="登录后可管理手机号绑定状态"
          actionLabel={developmentLogin ? '开发账号登录' : '微信登录'}
          onLogin={handleLogin}
        />
      )}
      {!needsLogin && loading && <div className="card">正在读取绑定状态…</div>}
      {!needsLogin && !loading && (
        <div className="card phone-hero-card">
          <div className={`phone-icon-badge ${bound ? 'bound' : 'unbound'}`}>
            <Icon name="phone" size={24} />
          </div>
          <div className="heading">手机号绑定</div>
          <div className="text-secondary">
            {developmentLogin ? '开发环境可填写测试手机号。' : '通过微信授权绑定手机号。'}
          </div>
          <div className="phone-status" style={{ fontWeight: 700 }}>
            {bound ? '当前账号已绑定手机号' : '当前账号尚未绑定手机号'}
          </div>
          {!bound && developmentLogin && (
            <>
              <input
                placeholder="测试手机号"
                type="tel"
                maxLength={11}
                value={phone}
                onChange={(e) => setPhone(e.target.value)}
              />
              <button
                type="button"
                className="account-action"
                data-variant="primary"
                onClick={bindDevelopment}
                disabled={op.busy}
              >
                {op.busy ? '绑定中…' : '绑定测试手机号'}
              </button>
            </>
          )}
          {!bound && !developmentLogin && <div>请在微信小程序内授权绑定手机号。</div>}
          {bound && (
            <button type="button" className="account-action" onClick={unbind} disabled={op.busy}>
              {op.busy ? '解除中…' : '解除绑定'}
            </button>
          )}
        </div>
      )}
      {notice && <div className="card success">{notice}</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          {!needsLogin && (
            <button type="button" className="account-action" onClick={load} disabled={op.busy}>
              刷新状态
            </button>
          )}
        </div>
      )}
    </div>
  );
}
