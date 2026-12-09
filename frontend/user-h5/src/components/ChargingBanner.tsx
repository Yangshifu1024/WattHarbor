import banner from '../assets/charging-banner.jpg';

/** 三个公开浏览页共用本地品牌头图，详情页压低高度以留出设备与端口空间。 */
export function ChargingBanner({ compact = false, onScan }: { compact?: boolean; onScan?: () => void }) {
  return (
    <div className={compact ? 'charging-banner compact' : 'charging-banner'}>
      <img className="banner-image" src={banner} alt="电港两轮车充电服务" />
      <div className="banner-copy">
        <span className="banner-badge">安全快充 · 充满自停</span>
        <div className="banner-bottom">
          <div className="banner-text">
            <span className="banner-title">为城市骑行充电</span>
            <span className="banner-sub">电港两轮车充电服务</span>
          </div>
          {!compact && onScan && (
            <button type="button" className="banner-cta" onClick={onScan}>
              立即扫码
            </button>
          )}
        </div>
      </div>
    </div>
  );
}
