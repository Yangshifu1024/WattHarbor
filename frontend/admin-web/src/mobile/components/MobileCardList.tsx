import { ReloadOutlined } from '@ant-design/icons';
import { Button, Empty, Skeleton, Typography } from 'antd';
import type { ReactNode } from 'react';
import { LoadError } from '../../components/LoadError';

export interface MobileCardField {
  label: ReactNode;
  value: ReactNode;
  fullWidth?: boolean;
  tabular?: boolean;
}

export interface MobileCardProps {
  title: ReactNode;
  status?: ReactNode;
  fields?: readonly MobileCardField[];
  bodyExtra?: ReactNode;
  footerLeft?: ReactNode;
  actions?: ReactNode;
  accent?: 'fatal' | 'critical' | 'warning';
  onClick?: () => void;
}

/**
 * 标准三段式移动业务卡片：顶栏（标题+状态）→ 中部 2 列指标网格 → 底栏（时间+直达动作）。
 */
export function MobileCard({
  title,
  status,
  fields,
  bodyExtra,
  footerLeft,
  actions,
  accent,
  onClick,
}: MobileCardProps) {
  const accentClass = accent ? ` wh-mob-card-accent-${accent}` : '';
  const clickableClass = onClick ? ' is-clickable' : '';

  return (
    <article
      className={`wh-mob-card${accentClass}${clickableClass}`}
      onClick={onClick}
    >
      <div className="wh-mob-card-top">
        <div className="wh-mob-card-title">{title}</div>
        {status && <div style={{ flexShrink: 0 }}>{status}</div>}
      </div>
      {fields && fields.length > 0 && (
        <div className="wh-mob-card-grid">
          {fields.map((field, idx) => (
            <div
              key={idx}
              className={`wh-mob-card-field${field.fullWidth ? ' is-full' : ''}`}
            >
              <div className="wh-mob-card-field-label">{field.label}</div>
              <div className={`wh-mob-card-field-value${field.tabular ? ' wh-mob-tabular' : ''}`}>
                {field.value}
              </div>
            </div>
          ))}
        </div>
      )}
      {bodyExtra && <div style={{ marginTop: 10 }}>{bodyExtra}</div>}
      {(footerLeft || actions) && (
        <div
          className="wh-mob-card-bottom"
          onClick={(e) => {
            if (actions) e.stopPropagation();
          }}
        >
          {footerLeft && (
            <Typography.Text type="secondary" style={{ fontSize: 12 }} className="wh-mob-tabular">
              {footerLeft}
            </Typography.Text>
          )}
          {actions && <div className="wh-mob-card-actions">{actions}</div>}
        </div>
      )}
    </article>
  );
}

export interface MobileCardListProps<T> {
  items: readonly T[];
  total: number;
  loading: boolean;
  loadingMore?: boolean;
  refreshing?: boolean;
  error?: string;
  errorTitle?: string;
  emptyText?: string;
  unit?: string;
  hasMore?: boolean;
  getKey: (item: T) => string | number;
  renderCard: (item: T) => ReactNode;
  onRefresh?: () => void;
  onLoadMore?: () => void;
  topExtra?: ReactNode;
}

/**
 * 标准移动端卡片流容器：集成首屏骨架屏、失败重试、总数提示、手动刷新与点击加载更多。
 */
export function MobileCardList<T>({
  items,
  total,
  loading,
  loadingMore = false,
  refreshing = false,
  error,
  errorTitle = '数据读取失败',
  emptyText = '当前条件下暂无记录',
  unit = '条',
  hasMore = false,
  getKey,
  renderCard,
  onRefresh,
  onLoadMore,
  topExtra,
}: MobileCardListProps<T>) {
  return (
    <div>
      {topExtra}
      <div className="wh-mob-list-meta">
        <span className="wh-mob-tabular">
          {loading ? '正在加载...' : `已显示 ${items.length} / 共 ${total} ${unit}`}
        </span>
        {onRefresh && (
          <Button
            type="text"
            size="small"
            icon={<ReloadOutlined />}
            loading={refreshing || loading}
            onClick={onRefresh}
          >
            刷新
          </Button>
        )}
      </div>

      {error && (
        <div style={{ marginBottom: 10 }}>
          <LoadError title={errorTitle} detail={error} onRetry={onRefresh} />
        </div>
      )}

      {loading && items.length === 0 ? (
        <div className="wh-mob-card-stack">
          {[1, 2, 3].map((idx) => (
            <div key={idx} className="wh-mob-card">
              <Skeleton active paragraph={{ rows: 2 }} title={{ width: '60%' }} />
            </div>
          ))}
        </div>
      ) : items.length === 0 ? (
        <div className="wh-mob-card" style={{ padding: '28px 16px' }}>
          <Empty description={emptyText} image={Empty.PRESENTED_IMAGE_SIMPLE} />
        </div>
      ) : (
        <div className="wh-mob-card-stack">
          {items.map((item) => (
            <div key={getKey(item)}>{renderCard(item)}</div>
          ))}
        </div>
      )}

      {items.length > 0 && onLoadMore && (
        <div className="wh-mob-load-more-wrap">
          {hasMore ? (
            <Button
              className="wh-mob-load-more-btn"
              loading={loadingMore}
              onClick={onLoadMore}
            >
              {loadingMore ? '加载中...' : `点击加载更多（已显示 ${items.length} / 共 ${total} ${unit}）`}
            </Button>
          ) : (
            <Typography.Text type="secondary" style={{ fontSize: 12 }}>
              已显示全部 {total} {unit}
            </Typography.Text>
          )}
        </div>
      )}
    </div>
  );
}
