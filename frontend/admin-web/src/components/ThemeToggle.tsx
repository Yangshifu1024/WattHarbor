import { Button, Dropdown, type MenuProps } from 'antd';
import { CheckOutlined, DesktopOutlined, MoonOutlined, SunOutlined } from '@ant-design/icons';
import type { ReactNode } from 'react';
import { type ThemeMode, useAdminTheme } from '../context/AdminThemeContext';

const MODE_OPTIONS: { key: ThemeMode; label: string; icon: ReactNode }[] = [
  { key: 'system', label: '跟随系统', icon: <DesktopOutlined /> },
  { key: 'light', label: '浅色主题', icon: <SunOutlined /> },
  { key: 'dark', label: '深色主题', icon: <MoonOutlined /> },
];

/** 顶栏与登录页共用的三态主题切换下拉控件（跟随系统 / 浅色 / 深色）。 */
export function ThemeToggle({ variant = 'header' }: { variant?: 'header' | 'floating' }) {
  const { mode, resolved, setMode } = useAdminTheme();

  const triggerIcon =
    mode === 'system' ? (
      <DesktopOutlined />
    ) : mode === 'dark' ? (
      <MoonOutlined />
    ) : (
      <SunOutlined />
    );

  const currentLabel = MODE_OPTIONS.find((item) => item.key === mode)?.label ?? '跟随系统';
  const resolvedLabel = resolved === 'dark' ? '深色' : '浅色';

  const items: MenuProps['items'] = MODE_OPTIONS.map((option) => ({
    key: option.key,
    icon: option.icon,
    label: (
      <span className="theme-toggle-option">
        <span>{option.label}</span>
        {mode === option.key && <CheckOutlined className="theme-toggle-check" />}
      </span>
    ),
  }));

  return (
    <Dropdown
      trigger={['click']}
      placement="bottomRight"
      menu={{
        items,
        selectedKeys: [mode],
        onClick: ({ key }) => {
          if (key === 'system' || key === 'light' || key === 'dark') {
            setMode(key);
          }
        },
      }}
    >
      <Button
        type="text"
        aria-label="切换主题"
        title={`主题：${currentLabel}（当前${resolvedLabel}）`}
        className={variant === 'floating' ? 'theme-toggle-btn theme-toggle-btn-floating' : 'theme-toggle-btn'}
        icon={triggerIcon}
      />
    </Dropdown>
  );
}
