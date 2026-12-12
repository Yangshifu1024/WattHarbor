import { CloseOutlined } from '@ant-design/icons';
import { Button, Drawer } from 'antd';
import type { ReactNode } from 'react';

export interface BottomSheetProps {
  open: boolean;
  onClose: () => void;
  title?: ReactNode;
  footer?: ReactNode;
  saving?: boolean;
  children: ReactNode;
  extra?: ReactNode;
}

/**
 * 移动端底部半屏/自适应操作与筛选抽屉。
 * 统一提供顶部拖拽条、最大 85dvh 独立滚动内容区与安全区底部操作栏。
 */
export function BottomSheet({
  open,
  onClose,
  title,
  footer,
  saving = false,
  children,
  extra,
}: BottomSheetProps) {
  return (
    <Drawer
      placement="bottom"
      height="auto"
      open={open}
      onClose={() => {
        if (!saving) onClose();
      }}
      closable={false}
      maskClosable={!saving}
      keyboard={!saving}
      destroyOnHidden
      className="wh-mob-bottom-sheet"
    >
      <div className="wh-mob-sheet-handle" aria-hidden="true" />
      {title && (
        <div className="wh-mob-sheet-header">
          <div className="wh-mob-sheet-title">{title}</div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
            {extra}
            <Button
              type="text"
              size="small"
              aria-label="关闭抽屉"
              disabled={saving}
              icon={<CloseOutlined />}
              onClick={() => {
                if (!saving) onClose();
              }}
            />
          </div>
        </div>
      )}
      <div className="wh-mob-sheet-body">{children}</div>
      {footer && <div className="wh-mob-sheet-footer">{footer}</div>}
    </Drawer>
  );
}
