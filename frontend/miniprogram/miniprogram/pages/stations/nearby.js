const stationApp = getApp();

function decorateNearby(s) {
  const id = s.id_text ?? s.id;
  const avail = s.available_port_count;
  const total = s.total_port_count;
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
    ...s,
    id,
    coverIndex: Number(String(id).slice(-1)) % 3,
    hasMeter,
    availPct,
    statusTone,
    statusText,
    distanceText: typeof s.distance_km === 'number' ? s.distance_km.toFixed(2) + ' 公里' : '距离未知',
  };
}

Page({
  data: {
    items: [],
    latitude: null,
    longitude: null,
    page: 1,
    hasMore: false,
    loading: false,
    error: '',
    radiusIndex: 1,
    radii: [1, 5, 10],
    needsLogin: false,
    locationNotice: '',
  },
  onLoad() { this._locationGeneration = 0; this._generation = 0; this._gone = false; },
  onShow() { this._gone = false; return this.locate(); },
  onHide() { this._gone = true; this._locationGeneration++; this._generation++; this.setData({ loading: false }); },
  onUnload() { this._gone = true; this._locationGeneration++; this._generation++; },
  locate() {
    this._generation++;
    const generation = ++this._locationGeneration;
    this.setData({ error: '', locationNotice: '', loading: true });
    return new Promise((resolve) =>
      wx.getLocation({
        type: 'gcj02',
        success: (location) => {
          if (this._gone || generation !== this._locationGeneration) { resolve(); return; }
          this.setData({ latitude: location.latitude, longitude: location.longitude, loading: false });
          this.load().finally(resolve);
        },
        fail: () => {
          if (this._gone || generation !== this._locationGeneration) { resolve(); return; }
          this.setData({ latitude: null, longitude: null, loading: false, locationNotice: '未开启定位，以下按最新电站展示。' });
          this.load().finally(resolve);
        },
      }),
    );
  },
  onRadius(event) {
    this.setData({ radiusIndex: Number(event.detail.value) });
    if (this.data.latitude != null) this.load();
  },
  pickRadius(event) {
    const idx = Number(event.currentTarget.dataset.idx);
    if (Number.isNaN(idx) || idx === this.data.radiusIndex) return;
    this.setData({ radiusIndex: idx });
    if (this.data.latitude != null) this.load();
  },
  loadMore() {
    if (!this.data.loading && this.data.hasMore) return this.load(this.data.page + 1);
  },
  async load(targetPage = 1) {
    // 直接由重试按钮调用时，微信会传入事件对象。
    if (!Number.isInteger(targetPage)) targetPage = 1;
    const generation = ++this._generation;
    this.setData({ loading: true, error: '', ...(targetPage === 1 ? { items: [], page: 1, hasMore: false } : {}) });
    try {
      const query = this.data.latitude == null ? {} : { latitude: this.data.latitude, longitude: this.data.longitude, radius_km: this.data.radii[this.data.radiusIndex] };
      const result = await stationApp.request('GET', '/user/station/nearby', targetPage === 1 ? query : { ...query, page: targetPage }, false);
      if (this._gone || generation !== this._generation) return;
      const next = (result.items || []).map(decorateNearby);
      this.setData({ items: targetPage === 1 ? next : this.data.items.concat(next), page: targetPage, hasMore: result.has_more === true });
    } catch (e) {
      if (!this._gone && generation === this._generation) this.setData({ error: e.message || '站点查询失败' });
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ loading: false });
    }
  },
  onPullDownRefresh() { this.load().finally(() => wx.stopPullDownRefresh()); },
  open(event) {
    const id = event.currentTarget.dataset.id || (event.detail && event.detail.markerId);
    wx.navigateTo({ url: '/pages/stations/detail?id=' + encodeURIComponent(id) });
  },
});
