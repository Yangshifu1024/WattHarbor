const stationDetailApp = getApp();

function deviceView(device, index) {
  const online = device?.online === true;
  const known = device?.runtime_available !== false;
  const avail = device.available_port_count ?? null;
  const total = device.total_port_count ?? null;
  const hasMeter = typeof avail === 'number' && typeof total === 'number' && total > 0;
  return {
    device_id: device?.device_id || '',
    online,
    number: String(index + 1).padStart(2, '0'),
    available: avail,
    total,
    hasMeter,
    availPct: hasMeter ? Math.max(0, Math.min(100, Math.round((avail / total) * 100))) : 0,
    statusText: online ? '在线' : known ? '离线' : '状态未知',
    lastHeartbeatText: device?.last_heartbeat_at ? formatTime(device.last_heartbeat_at) : '从未上报',
    clickable: online && (!device.status || device.status === 'enabled'),
  };
}

function formatTime(value) {
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return '时间未知';
  const pad = (n) => String(n).padStart(2, '0');
  return `${at.getFullYear()}-${pad(at.getMonth() + 1)}-${pad(at.getDate())} ${pad(at.getHours())}:${pad(at.getMinutes())}`;
}

Page({
  data: { station: null, announcements: [], devices: [], loading: false, error: '', needsLogin: false },
  onLoad(query) { this._id = query.id; this._gone = false; this._generation = 0; this.load(); },
  onUnload() { this._gone = true; this._generation++; },
  async load() {
    if (!this._id) { this.setData({ error: '缺少站点标识' }); return; }
    const generation = ++this._generation;
    this.setData({ loading: true, error: '', station: null, needsLogin: false });
    try {
      const station = await stationDetailApp.request('GET', '/user/station/' + encodeURIComponent(this._id), undefined, false);
      if (this._gone || generation !== this._generation) return;
      this.setData({
        station,
        announcements: station?.announcements || [],
        devices: (station?.devices || []).map(deviceView),
      });
    } catch (e) {
      if (!this._gone && generation === this._generation) this.setData({ error: e.message || '站点查询失败' });
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ loading: false });
    }
  },
  onPullDownRefresh() { this.load().finally(() => wx.stopPullDownRefresh()); },
  openDevice(event) {
    const id = event.currentTarget.dataset.id;
    const device = this.data.devices.find((item) => item.device_id === id);
    if (!device || !device.clickable) return;
    wx.navigateTo({
      url: '/pages/scan-result/scan-result?code=' + encodeURIComponent(id) + '&station=' + encodeURIComponent(this.data.station.name || '') + '&number=' + device.number,
    });
  },
});
