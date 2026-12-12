import { Alert, Button } from 'antd';
import type { ReactNode } from 'react';
import { BottomSheet } from './BottomSheet';

export interface MobileConfirmSheetProps {
  open: boolean;
  onClose: () => void;
  onConfirm: () => void;
  title: ReactNode;
  summary?: ReactNode;
  warning?: ReactNode;
  error?: string;
  danger?: boolean;
  confirmText?: string;
  cancelText?: string;
  loading?: boolean;
  confirmDisabled?: boolean;
  children?: ReactNode;
}

/**
 * 高危操作与审批吸底防误触确认抽屉。
 * 固定展示操作对象摘要、警示说明、补充输入表单与全宽取消/确认按钮（间距 >= 12px）。
 */
export function MobileConfirmSheet({
  open,
  onClose,
  onConfirm,
  title,
  summary,
  warning,
  error,
  danger = false,
  confirmText = '确认执行',
  cancelText = '取消',
  loading = false,
  confirmDisabled = false,
  children,
}: MobileConfirmSheetProps) {
  return (
    <BottomSheet
      open={open}
      onClose={onClose}
      title={title}
      saving={loading}
      footer={
        <>
          <Button disabled={loading} onClick={onClose}>
            {cancelText}
          </Button>
          <Button
            type="primary"
            danger={danger}
            loading={loading}
            disabled={confirmDisabled}
            onClick={onConfirm}
          >
            {confirmText}
          </Button>
        </>
      }
    >
      <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        {summary && (
          <div
            style={{
              padding: '10px 12px',
              borderRadius: 10,
              background: 'var(--admin-surface-subtle)',
              border: '1px solid var(--admin-border-subtle)',
              fontSize: 13,
            }}
            className="wh-mob-tabular"
          >
            {summary}
          </div>
        )}
        {warning && <Alert type={danger ? 'warning' : 'info'} showIcon message={warning} />}
        {children}
        {error && <Alert role="alert" type="error" showIcon message={error} />}
      </div>
    </BottomSheet>
  );
}
