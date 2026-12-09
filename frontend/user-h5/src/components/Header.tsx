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

export function MobileHeader({ parent }: { parent?: string }) {
  const back = useGoBack();
  return (
    <div className="brand-bar">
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
  );
}

export function PageHeader({ title, subtitle, root = false }: { title: string; subtitle?: string; root?: boolean }) {
  const back = useGoBack();
  return (
    <div className="page-header">
      {!root && (
        <button type="button" className="back-button" aria-label="返回" onClick={back}>
          <Icon name="chevron-left" size={22} />
        </button>
      )}
      <div>
        <span className="page-title">{title}</span>
        {subtitle && <span className="page-subtitle">{subtitle}</span>}
      </div>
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
