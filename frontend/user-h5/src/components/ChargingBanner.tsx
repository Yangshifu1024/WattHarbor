import banner from '../assets/charging-banner.jpg';

/** 三个公开浏览页共用本地品牌广告，详情页压低高度以留出设备与端口空间。 */
export function ChargingBanner({ compact = false }: { compact?: boolean }) {
  return (
    <div className={compact ? 'charging-banner compact' : 'charging-banner'}>
      <img className="banner-image" src={banner} alt="电港两轮车充电服务" />
      <span className="ad-label">广告</span>
      <div className="banner-copy">
        <span className="banner-title">为城市骑行充电</span>
        <span>电港两轮车充电服务</span>
      </div>
    </div>
  );
}
