const detailApp = getApp();
const { beginOperation, operationVisible, finishOperation, syncOperations } = require('../../utils/page-operation');
const { formatFeedback } = require('../../utils/feedback');
const { formatOrder } = require('../../utils/order');

Page({
  data: {
    order: null,
    loading: false,
    error: '',
    needsLogin: false,
    curve: null,
    curveTableOpen: false,
    curveLoading: false,
    curveError: '',
    feedbackRatingIndex: 4,
    feedbackCategoryIndex: 0,
    feedbackRatings: ['1 星', '2 星', '3 星', '4 星', '5 星'],
    feedbackCategories: ['评价', '投诉', '建议'],
    feedbackCategoryValues: ['rating', 'complaint', 'suggestion'],
    feedbackContent: '',
    feedbackBusy: false,
    feedbackError: '',
    feedbackNotice: '',
  },
  onLoad(query) {
    this._orderId = query.order_id || query.order_no;
    this._gone = false;
    this._generation = 0;
    this.load();
  },
  onShow() {
    this._gone = false;
    syncOperations(this, detailApp, ['feedbackBusy']);
    if (this._feedbackSession !== detailApp._generation) {
      this.setData({ feedbackContent: '', feedbackError: '', feedbackNotice: '' });
    }
    this._feedbackSession = detailApp._generation;
    if (this._wasHidden) this.load();
    this._wasHidden = false;
  },
  onHide() {
    this._gone = true;
    this._wasHidden = true;
    this._generation++;
  },
  onUnload() {
    this._unloaded = true;
    this.onHide();
  },
  onPullDownRefresh() {
    this.load().finally(() => wx.stopPullDownRefresh());
  },
  async login() {
    try { await detailApp.login(); await this.load(); }
    catch (e) { this.setData({ error: e.message || '登录失败' }); }
  },
  async load() {
    if (!this._orderId) { this.setData({ error: '缺少订单标识' }); return; }
    if (!detailApp.globalData.token) { this.setData({ needsLogin: true, order: null }); return; }
    const generation = ++this._generation;
    this.setData({ loading: true, error: '', order: null, curve: null, curveTableOpen: false, needsLogin: false });
    try {
      const order = await detailApp.request('GET', `/user/charge/${encodeURIComponent(this._orderId)}`);
      if (!this._gone && generation === this._generation) {
        const formatted = formatOrder(order);
        if (formatted.feedback) formatted.feedback = formatFeedback(formatted.feedback);
        this.setData({ order: formatted });
      }
    } catch (e) {
      if (!this._gone && generation === this._generation) {
        this.setData({ error: e.message || '订单详情加载失败', needsLogin: !detailApp.globalData.token });
      }
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ loading: false });
    }
  },
  goScan() { wx.navigateTo({ url: '/pages/scan/scan' }); },
  async loadCurve() {
    const order = this.data.order;
    if (this.data.curveLoading || !order || order.business_status !== 'completed') return;
    const generation = this._generation;
    this.setData({ curveLoading: true, curveError: '' });
    try {
      const result = await detailApp.request('GET', `/user/charge/${encodeURIComponent(order.order_no)}/curve`, { granularity: 'auto' });
      if (this._gone || generation !== this._generation) return;
      const series = Array.isArray(result.series) ? result.series : [];
      let maxPower = null;
      let maxTemp = null;
      const mapped = series.map((point) => {
        const power = point.power_w_avg ?? point.power_w;
        const temp = point.temperature_c_avg ?? point.temperature_c;
        if (typeof power === 'number' && Number.isFinite(power)) maxPower = maxPower == null ? power : Math.max(maxPower, power);
        if (typeof temp === 'number' && Number.isFinite(temp)) maxTemp = maxTemp == null ? temp : Math.max(maxTemp, temp);
        return {
          ...point,
          bucketText: point.bucket_start || point.ts ? new Date(point.bucket_start || point.ts).toLocaleString() : '—',
          power_w_avg: power,
          temperature_c_avg: temp,
          voltage_v_avg: point.voltage_v_avg ?? point.voltage_v,
          current_a_avg: point.current_a_avg ?? point.current_a,
        };
      });
      this.setData({
        curve: {
          ...result,
          maxPowerText: maxPower != null ? String(Math.round(maxPower)) : '—',
          maxTempText: maxTemp != null ? String(maxTemp) : '—',
          series: mapped,
        },
      });
    } catch (error) {
      if (!this._gone && generation === this._generation) {
        this.setData({ curveError: error.message || '历史曲线读取失败，请重试' });
      }
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ curveLoading: false });
    }
  },
  toggleCurveDetails() { this.setData({ curveTableOpen: !this.data.curveTableOpen }); },
  onFeedbackRating(event) { this.setData({ feedbackRatingIndex: Number(event.detail.value) }); },
  pickRating(event) { this.setData({ feedbackRatingIndex: Number(event.currentTarget.dataset.idx) }); },
  onFeedbackCategory(event) { this.setData({ feedbackCategoryIndex: Number(event.detail.value) }); },
  pickCategory(event) { this.setData({ feedbackCategoryIndex: Number(event.currentTarget.dataset.idx) }); },
  onFeedbackContent(event) { this.setData({ feedbackContent: event.detail.value }); },
  async submitFeedback() {
    const order = this.data.order;
    if (this.data.feedbackBusy || this._gone || !order || order.business_status !== 'completed' || order.feedback_submitted) return;
    const content = this.data.feedbackContent.trim();
    if (content.length > 2000) { this.setData({ feedbackError: '反馈内容最多 2000 字' }); return; }
    const operation = beginOperation(this, detailApp, 'feedbackBusy');
    if (!operation) return;
    this.setData({ feedbackError: '', feedbackNotice: '' });
    try {
      const result = await detailApp.request('POST', `/user/charge/${encodeURIComponent(order.order_no)}/feedback`, {
        rating: this.data.feedbackRatingIndex + 1,
        category: this.data.feedbackCategoryValues[this.data.feedbackCategoryIndex],
        content: content || null,
      });
      if (!operationVisible(this, detailApp, operation)) return;
      if (!result || result.submitted !== true) throw new Error('反馈结果未确认，请刷新订单详情');
      const localFeedback = formatFeedback({
        id: result.feedback_id != null ? String(result.feedback_id) : '',
        rating: this.data.feedbackRatingIndex + 1,
        category: this.data.feedbackCategoryValues[this.data.feedbackCategoryIndex],
        content: content || null,
        status: 'pending',
        reply_content: null,
        replied_at: null,
        created_at: new Date().toISOString(),
      });
      this.setData({
        order: { ...order, feedback_submitted: true, feedback: localFeedback },
        feedbackContent: '',
        feedbackNotice: '感谢反馈，运营方会按流程处理。',
      });
    } catch (error) {
      if (operationVisible(this, detailApp, operation)) {
        this.setData({ feedbackError: error.message || '反馈提交失败，请重试' });
      }
    } finally {
      finishOperation(this, operation);
    }
  },
  invoice() {
    const orderNo = this.data.order && this.data.order.order_no;
    if (!orderNo) return;
    wx.navigateTo({ url: '/pages/invoice/apply?order_no=' + encodeURIComponent(orderNo) });
  },
  reportFault() {
    const order = this.data.order;
    if (order?.device_id) wx.navigateTo({ url: '/pages/dev/fault?device_id=' + encodeURIComponent(order.device_id) });
  },
  goBill() { wx.navigateTo({ url: '/pages/bills/list' }); },
});
