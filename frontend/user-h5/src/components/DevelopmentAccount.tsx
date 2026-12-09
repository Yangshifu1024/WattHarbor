import { useRef, useState } from 'react';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';

const presets = ['tester-1', 'tester-2'];

/** 仅在开发登录模式挂载。切换沿用原会话注销流程，失败时重新读取真实登录状态。 */
export function DevelopmentAccount({
  refresh,
  disabled,
}: {
  refresh: () => Promise<void>;
  disabled: boolean;
}) {
  const { token, developmentAccount: current } = useSession();
  const [open, setOpen] = useState(false);
  const [choice, setChoice] = useState(current);
  const [custom, setCustom] = useState('');
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);
  const submitting = useRef(false);

  const accounts = presets.includes(current) ? presets : [...presets, current];
  const account = choice || custom.trim();
  const signedIn = Boolean(token);

  function toggle() {
    setChoice(current);
    setCustom('');
    setNotice('');
    setOpen(!open);
  }

  async function select() {
    if (submitting.current || disabled) return;
    if (!/^[a-zA-Z0-9_-]{1,64}$/.test(account)) {
      setNotice('请输入 1 至 64 位字母、数字、下划线或短横线');
      return;
    }
    submitting.current = true;
    setBusy(true);
    setNotice('');
    try {
      if (session.refreshToken) await session.logout();
      session.setDevelopmentAccount(account);
      await session.login();
      setOpen(false);
    } catch (error) {
      session.setDevelopmentAccount(current);
      setNotice((error as Error).message || '切换失败，请重试');
    } finally {
      await refresh();
      submitting.current = false;
      setBusy(false);
    }
  }

  return (
    <>
      <button type="button" className="account-switch" disabled={disabled || busy} onClick={toggle}>
        {open ? '取消' : '切换账号'}
      </button>
      {open && (
        <div className="account-picker">
          <span className="picker-title">选择测试账号</span>
          <span className="muted">钱包与订单按账号独立，支付使用模拟环境。</span>
          <div className="account-choices">
            {[...accounts, ''].map((value) => (
              <button
                type="button"
                key={value}
                disabled={busy}
                className={choice === value ? 'picked' : ''}
                onClick={() => {
                  setChoice(value);
                  setNotice('');
                }}
              >
                {value || '其他账号'}
                {signedIn && value === current ? ' · 当前' : ''}
              </button>
            ))}
          </div>
          {!choice && (
            <input
              aria-label="测试账号名称"
              placeholder="输入测试账号名称"
              autoFocus
              maxLength={64}
              value={custom}
              disabled={busy}
              onChange={(e) => setCustom(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') select();
              }}
            />
          )}
          {notice && <span className="error">{notice}</span>}
          <button
            type="button"
            data-variant="primary"
            disabled={busy || !account || (signedIn && account === current)}
            onClick={select}
          >
            <span>{busy ? '正在切换…' : signedIn ? '确认切换' : '登录此账号'}</span>
          </button>
        </div>
      )}
    </>
  );
}
