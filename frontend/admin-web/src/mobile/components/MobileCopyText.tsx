import { CopyOutlined } from '@ant-design/icons';
import { App } from 'antd';
import type { CSSProperties } from 'react';

export interface MobileCopyTextProps {
  text: string | null | undefined;
  label?: string;
  emptyText?: string;
  style?: CSSProperties;
}

async function copyToClipboard(text: string): Promise<void> {
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text);
    return;
  }
  if (typeof document !== 'undefined') {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', 'true');
    el.style.position = 'fixed';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    document.execCommand('copy');
    document.body.removeChild(el);
  }
}

/**
 * 面向订单号、设备编号、大整数用户 ID（保留十进制字符串精度）的一键复制组件。
 */
export function MobileCopyText({
  text,
  label = '内容',
  emptyText = '—',
  style,
}: MobileCopyTextProps) {
  const { message } = App.useApp();
  if (!text) return <span>{emptyText}</span>;

  return (
    <button
      type="button"
      className="wh-mob-copy-btn wh-mob-tabular"
      style={style}
      aria-label={`复制${label} ${text}`}
      onClick={(e) => {
        e.stopPropagation();
        void copyToClipboard(text)
          .then(() => message.success(`已复制${label}`))
          .catch(() => message.error('复制失败，请长按文本复制'));
      }}
    >
      <span>{text}</span>
      <CopyOutlined style={{ fontSize: 12, color: 'var(--admin-primary)' }} />
    </button>
  );
}
