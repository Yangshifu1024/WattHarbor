const feedbackApp = getApp();
const { formatFeedback } = require('../../utils/feedback');

const statusLabels = ['全部', '待处理', '已回复', '已关闭'];
const statusValues = ['', 'pending', 'processed', 'closed'];

Page({
  data: {
    statusNames: statusLabels,
    statusIndex: 0,
    items: [],
    total: 0,
    page: 0,
    pageSize: 20,
    loading: false,
    error: '',
    needsLogin: false,
  },
  _generation: 0,
  _gone: false,
  onShow() {
    this._gone = false;
    this._generation = (this._generation || 0) + 1;
    this.load(true);
  },
  onHide() {
    this._gone = true;
    this._generation++;
  },
  onUnload() {
    this.onHide();
  },
  onPullDownRefresh() {
    this.load(true).finally(() => wx.stopPullDownRefresh());
  },
  onReachBottom() {
    if (!this.data.loading && this.data.items.length < this.data.total) {
      this.load(false);
    }
  },
  async login() {
    try {
      await feedbackApp.login();
      if (!this._gone) await this.load(true);
    } catch (error) {
      if (!this._gone) this.setData({ error: error.message || '登录失败' });
    }
  },
  onStatus(event) {
    const nextIndex = Number(event.detail.value);
    if (nextIndex === this.data.statusIndex) return;
    this.setData({ statusIndex: nextIndex });
    this.load(true);
  },
  async load(reset = true) {
    const generation = ++this._generation;
    if (!feedbackApp.globalData.token) {
      this.setData({ items: [], total: 0, page: 0, needsLogin: true, loading: false, error: '' });
      return;
    }
    const page = reset ? 1 : this.data.page + 1;
    this.setData({
      loading: true,
      error: '',
      needsLogin: false,
      ...(reset ? { items: [], total: 0, page: 0 } : {}),
    });
    try {
      const status = statusValues[this.data.statusIndex] || '';
      const query = { page, page_size: this.data.pageSize };
      if (status) query.status = status;
      const result = await feedbackApp.request('GET', '/user/feedback', query);
      if (this._gone || generation !== this._generation) return;
      if (!result || !Array.isArray(result.items)) throw new Error('反馈列表响应异常');
      const rows = result.items.map(formatFeedback).filter(Boolean);
      const totalCount = Number(result.total != null ? result.total : rows.length);
      this.setData({
        items: (reset ? [] : this.data.items).concat(rows),
        total: Number.isFinite(totalCount) ? totalCount : rows.length,
        page,
      });
    } catch (error) {
      if (!this._gone && generation === this._generation) {
        this.setData({
          error: error.message || '反馈列表读取失败',
          needsLogin: !feedbackApp.globalData.token,
        });
      }
    } finally {
      if (!this._gone && generation === this._generation) {
        this.setData({ loading: false });
      }
    }
  },
  loadMore() {
    if (!this.data.loading && this.data.items.length < this.data.total) {
      return this.load(false);
    }
  },
  openOrder(event) {
    const orderNo = event.currentTarget && event.currentTarget.dataset && event.currentTarget.dataset.orderNo;
    if (!orderNo) return;
    wx.navigateTo({ url: '/pages/charge/detail?order_id=' + encodeURIComponent(orderNo) });
  },
});
