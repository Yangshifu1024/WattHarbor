import { ArrowLeftOutlined } from '@ant-design/icons';
import { Button } from 'antd';
import type { ReactNode } from 'react';

export interface MobileDetailViewProps {
  open: boolean;
  onBack: () => void;
  title: ReactNode;
  backLabel?: string;
  extra?: ReactNode;
  footer?: ReactNode;
  /** 栈深层级（默认 0），用于订单 → 用户 → 订单等全屏栈内关联下钻，避免双层黑幕。 */
  depth?: number;
  children: ReactNode;
}

/**
 * 全屏栈式详情容器：吸顶返回栏 + 可滚动详情内容区 + 可选吸底主操作栏。
 */
export function MobileDetailView({
  open,
  onBack,
  title,
  backLabel = '返回',
  extra,
  footer,
  depth = 0,
  children,
}: MobileDetailViewProps) {
  if (!open) return null;
  const zIndex = 1000 + depth * 10;

  return (
    <div
      className="wh-mob-detail-layer"
      style={{ zIndex }}
      role="dialog"
      aria-modal="true"
      aria-label={typeof title === 'string' ? title : '详情'}
    >
      <div className="wh-mob-detail-header">
        <div className="wh-mob-header-left">
          <Button
            type="text"
            className="wh-mob-back-btn"
            aria-label={backLabel}
            icon={<ArrowLeftOutlined />}
            onClick={onBack}
          >
            <span>{backLabel}</span>
          </Button>
          <h2 className="wh-mob-header-title">{title}</h2>
        </div>
        {extra && <div className="wh-mob-header-actions">{extra}</div>}
      </div>
      <div className="wh-mob-detail-body">{children}</div>
      {footer && <div className="wh-mob-detail-footer">{footer}</div>}
    </div>
  );
}
