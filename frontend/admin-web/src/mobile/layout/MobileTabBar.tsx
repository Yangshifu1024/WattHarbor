import { AppstoreOutlined } from '@ant-design/icons';
import { linkIcons } from '../../routes/navIcons';
import type { MobileTabItem } from './mobileNavConfig';
import type { MobileBadgeCounts } from './useMobileBadges';

export interface MobileTabBarProps {
  tabs: readonly MobileTabItem[];
  activePath: string;
  badges: MobileBadgeCounts;
  onSelect: (path: string) => void;
}

/**
 * 方案 A 移动端动态底部 TabBar（最多 5 席，含角色高频入口与待办红点角标）。
 */
export function MobileTabBar({ tabs, activePath, badges, onSelect }: MobileTabBarProps) {
  return (
    <nav className="wh-mob-tabbar" aria-label="移动端主导航">
      {tabs.map((tab) => {
        const active = tab.key === '/' ? activePath === '/' : activePath === tab.key || activePath.startsWith(`${tab.key}/`);
        const count = tab.badgeKey ? badges[tab.badgeKey] : 0;
        const icon = tab.key === '/more' ? <AppstoreOutlined /> : linkIcons[tab.key];

        return (
          <button
            key={tab.key}
            type="button"
            className={`wh-mob-tabbar-item${active ? ' is-active' : ''}`}
            aria-current={active ? 'page' : undefined}
            aria-label={tab.label}
            onClick={() => onSelect(tab.key)}
          >
            <span className="wh-mob-tabbar-icon-wrap">
              <span aria-hidden="true">{icon}</span>
              {count > 0 && (
                <span className="wh-mob-badge-count" aria-label={`待办 ${count} 项`}>
                  {count > 99 ? '99+' : count}
                </span>
              )}
            </span>
            <span className="wh-mob-tabbar-label">{tab.label}</span>
          </button>
        );
      })}
    </nav>
  );
}
