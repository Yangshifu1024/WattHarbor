const stationApp = getApp();

Page({
  data: { items: [], latitude: null, longitude: null, loading: false, error: '', radiusIndex: 1, radii: [1, 5, 10, 20, 50], needsLogin: false, locationNotice: '' },
  onLoad() { this._generation = 0; this._gone = false; },
  onShow() { this._gone = false; return this.locate(); },
  onHide() { this._gone = true; this._generation++; this.setData({ loading: false }); },
  onUnload() { this._gone = true; this._generation++; },
  locate() {
    const generation = ++this._generation;
    this.setData({ error: '', locationNotice: '', loading: true });
    return new Promise((resolve) =>
      wx.getLocation({
        type: 'gcj02',
        success: (location) => {
          if (this._gone || generation !== this._generation) { resolve(); return; }
          this.setData({ latitude: location.latitude, longitude: location.longitude, loading: false });
          this.load().finally(resolve);
        },
        fail: () => {
          if (this._gone || generation !== this._generation) { resolve(); return; }
          this.setData({ latitude: null, longitude: null, loading: false, locationNotice: '未开启定位，以下按最新电站展示。' });
          this.load().finally(resolve);
        },
      }),
    );
  },
  onRadius(event) {
    this.setData({ radiusIndex: Number(event.detail.value) });
    this.load();
  },
  async load() {
    const generation = ++this._generation;
    this.setData({ loading: true, error: '', items: [] });
    try {
      const query = this.data.latitude == null ? {} : { latitude: this.data.latitude, longitude: this.data.longitude, radius_km: this.data.radii[this.data.radiusIndex] };
      const result = await stationApp.request('GET', '/user/station/nearby', query, false);
      if (this._gone || generation !== this._generation) return;
      this.setData({
        items: result.items.map((s) => ({
          ...s,
          id: s.id_text ?? s.id,
          distanceText: typeof s.distance_km === 'number' ? s.distance_km.toFixed(2) + ' 公里' : '距离未知',
        })),
      });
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
