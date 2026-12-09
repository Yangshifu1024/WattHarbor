const app = getApp();

const ONGOING_LABELS = {
  pending_start: '已支付，设备启动确认中',
  charging: '正在充电',
};

function decorateStation(station) {
  const id = station.id_text ?? station.id;
  const avail = station.available_port_count;
  const total = station.total_port_count;
  const hasMeter = typeof avail === 'number' && typeof total === 'number' && total > 0;
  let availPct = 0;
  let statusTone = 'tone-good';
  let statusText = '充裕';
  if (hasMeter) {
    availPct = Math.max(0, Math.min(100, Math.round((avail / total) * 100)));
    if (avail === 0) {
      statusTone = 'tone-full';
      statusText = '已满';
    } else if (avail / total <= 0.2) {
      statusTone = 'tone-warn';
      statusText = '紧张';
    }
  }
  return {
    ...station,
    id,
    coverIndex: Number(String(id).slice(-1)) % 3,
    hasMeter,
    availPct,
    statusTone,
    statusText,
    distanceText: typeof station.distance_km === 'number' ? station.distance_km.toFixed(2) + ' km' : '',
  };
}

Page({
  _listGeneration: 0,
  data: {
    ongoing: null,
    announcements: [],
    stations: [],
    page: 0,
    stationLoading: false,
    moreStations: false,
    stationError: '',
  },

  onShow() {
    this.refresh();
    if (!this.data.stations.length) this.loadStations();
  },

  onPullDownRefresh() {
    return this.loadStations().finally(() => wx.stopPullDownRefresh());
  },

  async refresh() {
    try {
      const ann = await app.request('GET', '/user/announcement/list', undefined, false);
      this.setData({
        announcements: (ann.items || []).slice(0, 3).map((item) => ({
          id: item.id,
          title: item.title || '未命名公告',
        })),
      });
    } catch (_) {
      this.setData({ announcements: [] });
    }
    if (!app.globalData.token) {
      this.setData({ ongoing: null });
      return;
    }
    try {
      const ong = await app.request('GET', '/user/charge/ongoing');
      this.setData({
        ongoing: ong?.order_no
          ? { ...ong, statusLabel: ONGOING_LABELS[ong.business_status] || '处理中' }
          : null,
      });
    } catch (_) {
      this.setData({ ongoing: null });
    }
  },

  onReachBottom() {
    if (this.data.moreStations && !this.data.stationLoading && !this.data.stationError) {
      return this.loadStations(true);
    }
  },

  retryStations() {
    return this.loadStations(this.data.page > 0);
  },

  async loadStations(append = false) {
    const generation = ++this._listGeneration;
    const page = append ? this.data.page + 1 : 1;
    const query = { page, page_size: 20 };
    this.setData({
      stationLoading: true,
      stationError: '',
      ...(append ? {} : { stations: [], page: 0, moreStations: false }),
    });
    try {
      const result = await app.request('GET', '/user/station/nearby', query, false);
      if (generation !== this._listGeneration) return;
      const rows = result.items.map(decorateStation);
      const seen = new Set(this.data.stations.map((station) => station.id));
      this.setData({
        stations: this.data.stations.concat(rows.filter((station) => !seen.has(station.id))),
        page,
        moreStations: rows.length === query.page_size,
      });
    } catch (error) {
      if (generation === this._listGeneration) {
        this.setData({ stationError: error.message || '站点读取失败' });
      }
    } finally {
      if (generation === this._listGeneration) this.setData({ stationLoading: false });
    }
  },

  goAnnouncements() { wx.navigateTo({ url: '/pages/announcement/list' }); },
  goNearby() { wx.navigateTo({ url: '/pages/stations/nearby' }); },
  goOrders() { wx.navigateTo({ url: '/pages/charge/history' }); },
  goWallet() { wx.navigateTo({ url: '/pages/wallet/wallet' }); },
  goCards() { wx.navigateTo({ url: '/pages/wallet/cards' }); },
  goCoupons() { wx.navigateTo({ url: '/pages/coupons/my' }); },
  goScan() { wx.navigateTo({ url: '/pages/scan/scan' }); },
  goProfile() { wx.reLaunch({ url: '/pages/profile/profile' }); },
  goOngoing() {
    if (this.data.ongoing) {
      wx.navigateTo({
        url: `/pages/charge/charging?order_no=${encodeURIComponent(this.data.ongoing.order_no)}`,
      });
    }
  },
  goStation(event) {
    const id = event.currentTarget.dataset.id;
    wx.navigateTo({ url: '/pages/stations/detail?id=' + encodeURIComponent(id) });
  },
});
