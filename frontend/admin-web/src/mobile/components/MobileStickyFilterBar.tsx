import { FilterOutlined, SearchOutlined } from '@ant-design/icons';
import { Button, Input } from 'antd';
import type { ReactNode } from 'react';

export interface FilterPillOption {
  value: string;
  label: ReactNode;
}

export interface MobileStickyFilterBarProps {
  searchValue?: string;
  searchPlaceholder?: string;
  onSearchChange?: (value: string) => void;
  onSearchSubmit?: (value: string) => void;
  searchAriaLabel?: string;
  showSearch?: boolean;
  /** 高级筛选角标计数（仅统计收入 Sheet 中的进阶条件数量） */
  filterCount?: number;
  onOpenFilter?: () => void;
  pills?: readonly FilterPillOption[];
  activePill?: string;
  onPillChange?: (value: string) => void;
  extraRight?: ReactNode;
}

/**
 * 吸顶双层过滤栏：首行固定搜索框 + 高级筛选触发器，次行提供横向可滚动快筛胶囊。
 */
export function MobileStickyFilterBar({
  searchValue = '',
  searchPlaceholder = '搜索关键词',
  onSearchChange,
  onSearchSubmit,
  searchAriaLabel = '搜索',
  showSearch = true,
  filterCount = 0,
  onOpenFilter,
  pills,
  activePill = '',
  onPillChange,
  extraRight,
}: MobileStickyFilterBarProps) {
  return (
    <div className="wh-mob-filter-bar">
      {(showSearch || onOpenFilter || extraRight) && (
        <div className="wh-mob-filter-row">
          {showSearch && (
            <div className="wh-mob-filter-search">
              <Input
                allowClear
                aria-label={searchAriaLabel}
                placeholder={searchPlaceholder}
                value={searchValue}
                prefix={<SearchOutlined style={{ color: 'var(--admin-text-tertiary)' }} />}
                onChange={(e) => {
                  const val = e.target.value;
                  onSearchChange?.(val);
                  if (!val) onSearchSubmit?.('');
                }}
                onPressEnter={() => onSearchSubmit?.(searchValue.trim())}
              />
            </div>
          )}
          {onOpenFilter && (
            <Button
              className="wh-mob-filter-trigger"
              icon={<FilterOutlined />}
              type={filterCount > 0 ? 'primary' : 'default'}
              ghost={filterCount > 0}
              onClick={onOpenFilter}
            >
              筛选{filterCount > 0 ? `(${filterCount})` : ''}
            </Button>
          )}
          {extraRight}
        </div>
      )}
      {pills && pills.length > 0 && (
        <div className="wh-mob-pill-scroll" role="tablist" aria-label="快捷筛选">
          {pills.map((pill) => {
            const active = activePill === pill.value;
            return (
              <button
                key={pill.value}
                type="button"
                role="tab"
                aria-selected={active}
                className={`wh-mob-pill${active ? ' is-active' : ''}`}
                onClick={() => onPillChange?.(pill.value)}
              >
                {pill.label}
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}
