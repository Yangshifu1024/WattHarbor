const faultApp = getApp();
const { resolveFaultDevice } = require('../../utils/scan');
const { beginOperation, operationVisible, finishOperation, syncOperations } = require('../../utils/page-operation');

const types = ['机械损坏', '电气异常', '通讯异常', '显示异常', '其他'];
const values = ['mechanical', 'electrical', 'communication', 'display', 'other'];
const statuses = { open: '待派单', dispatched: '处理中', fixed: '已修复', closed: '已关闭' };
const eventLabels = { reported: '已提交报修', dispatched: '已派单', reassigned: '已重新指派', fixed: '已标记修复', closed: '已关闭' };

function discardReports(page) {
  page._reportsGeneration = (page._reportsGeneration || 0) + 1;
  page._historyGeneration = (page._historyGeneration || 0) + 1;
  page.setData({
    reports: [], reportsPage: 1, reportsHasMore: false, historyError: '', notice: '',
    expandedReport: '', reportHistory: [], reportHistoryLoading: false, reportHistoryError: '', loadingReports: false,
  });
}

Page({
  changeDevice() {
    if (!this.data.canChangeDevice || this.data.submitting) return;
    this._deviceId = '';
    this.setData({ deviceId: '', manualCode: '', deviceError: '', error: '', notice: '' });
  },
  inputCode(event) { this.setData({ manualCode: event.detail.value, deviceError: '' }); },
  scanDevice() { return this.identifyDevice(true); },
  manualDevice() { return this.identifyDevice(false); },
  async identifyDevice(useCamera) {
    if (this._gone || this.data.resolving || this.data.submitting) return;
    this.setData({ resolving: true, deviceError: '' });
    try {
      const code = useCamera
        ? (await wx.scanCode({ onlyFromCamera: true, scanType: ['qrCode'] })).result
        : this.data.manualCode.trim();
      const deviceId = await resolveFaultDevice(faultApp, code);
      if (this._gone) return;
      this._deviceId = deviceId;
      this.setData({ deviceId, manualCode: '', error: '' });
    } catch (error) {
      if (!this._gone && !/cancel/i.test(error.errMsg || '')) {
        this.setData({ deviceError: error.message || '无法识别设备，请输入设备编号或端口码' });
      }
    } finally {
      this.setData({ resolving: false });
    }
  },
  data: {
    deviceId: '', canChangeDevice: false, manualCode: '', deviceError: '', resolving: false,
    faultTypeIndex: 0, faultTypes: types, description: '', submitting: false, needsLogin: false,
    error: '', historyError: '', notice: '', reports: [], reportsPage: 1, reportsHasMore: false,
    loadingReports: false, expandedReport: '', reportHistory: [], reportHistoryLoading: false, reportHistoryError: '',
  },
  onLoad(options) {
    this._gone = false;
    this._unloaded = false;
    this._session = faultApp._generation;
    this._deviceId = ((options && options.device_id) || '').trim();
    this.setData({ deviceId: this._deviceId, canChangeDevice: !this._deviceId });
  },
  onShow() {
    this._gone = false;
    syncOperations(this, faultApp, ['submitting']);
    const loggedIn = !!faultApp.globalData.token;
    const sessionChanged = this._session !== faultApp._generation;
    this._session = faultApp._generation;
    if (!loggedIn || sessionChanged) discardReports(this);
    this.setData({ needsLogin: !loggedIn });
    if (loggedIn) return this.loadReports(true);
  },
  onHide() {
    this._gone = true;
    this._reportsGeneration = (this._reportsGeneration || 0) + 1;
    this._historyGeneration = (this._historyGeneration || 0) + 1;
    this.setData({ loadingReports: false, reportHistoryLoading: false });
  },
  onUnload() { this._unloaded = true; this.onHide(); },
  async login() {
    try {
      await faultApp.login();
      if (this._gone) return;
      if (this._session !== faultApp._generation) { this._session = faultApp._generation; discardReports(this); }
      this.setData({ needsLogin: false });
      await this.loadReports(true);
    } catch (error) {
      if (!this._gone) this.setData({ error: error.message || '登录失败' });
    }
  },
  onType(event) { this.setData({ faultTypeIndex: Number(event.detail.value) }); },
  pickType(event) { this.setData({ faultTypeIndex: Number(event.currentTarget.dataset.idx) }); },
  onDescription(event) { this.setData({ description: event.detail.value }); },
  retryReports() { return this.loadReports(true); },
  loadMoreReports() { return this.loadReports(false); },
  async toggleHistory(event) {
    const reportId = String(event.currentTarget.dataset.reportId || '');
    if (!reportId || this._gone) return;
    if (this.data.expandedReport === reportId) {
      this._historyGeneration = (this._historyGeneration || 0) + 1;
      this.setData({ expandedReport: '', reportHistory: [], reportHistoryLoading: false, reportHistoryError: '' });
      return;
    }
    const generation = (this._historyGeneration || 0) + 1;
    this._historyGeneration = generation;
    const session = faultApp._generation;
    this.setData({ expandedReport: reportId, reportHistory: [], reportHistoryLoading: true, reportHistoryError: '' });
    try {
      const result = await faultApp.request('GET', `/user/device/fault-reports/${encodeURIComponent(reportId)}/history`, { page: 1, page_size: 100 });
      if (this._gone || generation !== this._historyGeneration || session !== faultApp._generation) return;
      const items = Array.isArray(result?.items)
        ? result.items.map((item) => ({
            ...item,
            eventText: eventLabels[item.event_type] || item.event_type,
            fromStatusText: statuses[item.from_status] || item.from_status || '',
            toStatusText: statuses[item.to_status] || item.to_status || '',
            createdText: String(item.created_at || '').replace('T', ' ').slice(0, 16),
          }))
        : [];
      this.setData({ reportHistory: items });
    } catch (error) {
      if (!this._gone && generation === this._historyGeneration && session === faultApp._generation) {
        this.setData({ reportHistoryError: error.message || '处理记录读取失败' });
      }
    } finally {
      if (!this._gone && generation === this._historyGeneration && session === faultApp._generation) {
        this.setData({ reportHistoryLoading: false });
      }
    }
  },
  retryReportHistory(event) {
    const reportId = String(event.currentTarget.dataset.reportId || this.data.expandedReport);
    this.setData({ expandedReport: '', reportHistory: [], reportHistoryError: '' }, () =>
      this.toggleHistory({ currentTarget: { dataset: { reportId } } }),
    );
  },
  async loadReports(reset = false) {
    if (!faultApp.globalData.token || this.data.loadingReports || this._gone) return;
    const page = reset ? 1 : this.data.reportsPage + 1;
    if (!reset && !this.data.reportsHasMore) return;
    const generation = (this._reportsGeneration || 0) + 1;
    this._reportsGeneration = generation;
    const session = faultApp._generation;
    this.setData({ loadingReports: true, historyError: '' });
    try {
      const result = await faultApp.request('GET', '/user/device/fault-reports', { page, page_size: 20 });
      if (this._gone || generation !== this._reportsGeneration || session !== faultApp._generation) return;
      const items = Array.isArray(result?.items)
        ? result.items.map((item) => ({
            ...item,
            report_id: String(item.id),
            statusText: statuses[item.status] || item.status,
            createdText: String(item.created_at || '').replace('T', ' ').slice(0, 16),
          }))
        : [];
      this.setData({
        reports: reset ? items : this.data.reports.concat(items),
        reportsPage: page,
        reportsHasMore: reset ? items.length < (result?.total || 0) : page * 20 < (result?.total || 0),
      });
    } catch (error) {
      if (!this._gone && generation === this._reportsGeneration && session === faultApp._generation) {
        this.setData({ historyError: error.message || '报修进度读取失败' });
      }
    } finally {
      if (!this._gone && generation === this._reportsGeneration && session === faultApp._generation) {
        this.setData({ loadingReports: false });
      }
    }
  },
  async submit() {
    if (this.data.submitting || this._gone) return;
    if (!faultApp.globalData.token) { this.setData({ needsLogin: true, error: '请先登录后提交报修' }); return; }
    if (!this._deviceId || !/^[A-Za-z0-9_-]{1,64}$/.test(this._deviceId)) { this.setData({ error: '请先识别需要报修的设备' }); return; }
    if (this.data.description.length > 2000) { this.setData({ error: '故障说明最多 2000 字' }); return; }
    const operation = beginOperation(this, faultApp, 'submitting');
    if (!operation) return;
    this.setData({ error: '', notice: '' });
    try {
      const result = await faultApp.request('POST', '/user/device/report-fault', {
        device_id: this._deviceId,
        fault_type: values[this.data.faultTypeIndex],
        description: this.data.description.trim() || null,
      });
      if (!operationVisible(this, faultApp, operation)) return;
      if (!result || typeof result.id !== 'string' || !/^[1-9]\d{0,19}$/.test(result.id) || result.status !== 'open') {
        throw new Error('报修结果未确认，请重试');
      }
      this.setData({ notice: `报修已收到（${result.id}），可在下方查看处理进度。`, description: '' });
      await this.loadReports(true);
    } catch (error) {
      if (operationVisible(this, faultApp, operation)) {
        this.setData({ error: error.message || '提交失败，请重试', needsLogin: !faultApp.globalData.token });
      }
    } finally {
      finishOperation(this, operation);
    }
  },
});
