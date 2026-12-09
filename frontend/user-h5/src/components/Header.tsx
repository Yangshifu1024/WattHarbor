import type { ReactNode } from 'react';
import { useNavigate } from 'react-router-dom';
import { Icon } from './Icon';

function useGoBack() {
  const navigate = useNavigate();
  return () => {
    if (window.history.length > 1) navigate(-1);
    else navigate('/', { replace: true });
  };
}

export function MobileHeader({ parent, right }: { parent?: string; right?: ReactNode }) {
  const back = useGoBack();
  return (
    <div className="brand-bar">
      <div className="brand-left">
        {parent ? (
          <button type="button" className="plain-action parent-link" onClick={back}>
            ‹ {parent}
          </button>
        ) : (
          <>
            <div className="brand-mark">
              <div />
              <div />
              <div />
            </div>
            <span>电港充电</span>
            <span className="brand-en">WattHarbor</span>
          </>
        )}
      </div>
      {right && <div className="brand-right">{right}</div>}
    </div>
  );
}

export function PageHeader({
  title,
  subtitle,
  root = false,
  action,
}: {
  title: string;
  subtitle?: string;
  root?: boolean;
  action?: ReactNode;
}) {
  const back = useGoBack();
  return (
    <div className="page-header">
      <div className="page-header-main">
        {!root && (
          <button type="button" className="back-button" aria-label="返回" onClick={back}>
            <Icon name="chevron-left" size={20} />
          </button>
        )}
        <div className="page-header-titles">
          <span className="page-title">{title}</span>
          {subtitle && <span className="page-subtitle">{subtitle}</span>}
        </div>
      </div>
      {action && <div className="page-header-action">{action}</div>}
    </div>
  );
}

export function LoginGate({
  desc,
  actionLabel,
  onLogin,
  disabled = false,
}: {
  desc: string;
  actionLabel: string;
  onLogin: () => void;
  disabled?: boolean;
}) {
  return (
    <div className="card login-gate-card">
      <div className="login-gate-icon">
        <Icon name="lock" size={22} />
      </div>
      <div className="login-gate-title">需要登录后查看</div>
      <div className="login-gate-desc">{desc}</div>
      <button
        type="button"
        className="account-action"
        data-variant="primary"
        onClick={onLogin}
        disabled={disabled}
      >
        {actionLabel}
      </button>
    </div>
  );
}

export function Notice({
  children,
  retry,
  busy = false,
  tone = '',
}: {
  children: ReactNode;
  retry?: () => void;
  busy?: boolean;
  tone?: string;
}) {
  return (
    <div className={`card notice ${tone}`.trim()}>
      <div>{children}</div>
      {retry && (
        <button type="button" data-size="mini" onClick={retry} disabled={busy}>
          重试
        </button>
      )}
    </div>
  );
}
