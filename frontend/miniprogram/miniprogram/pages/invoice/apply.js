const invoiceApp = getApp();
const { newRequestId } = require('../../utils/payment');
const { beginOperation, operationVisible, finishOperation, syncOperations } = require('../../utils/page-operation');

const INVOICEABLE_BUSINESS_STATUS = 'completed';
const ORDER_PAGE_SIZE = 20;

function payableCents(order) {
  const base = Number(order?.total_cents ?? order?.total_fee_cents);
  if (!Number.isSafeInteger(base) || base < 0) return null;
  const discount = Number.isSafeInteger(order?.discount_cents) && order.discount_cents > 0 ? order.discount_cents : 0;
  const insFee = Number.isSafeInteger(order?.insurance_fee_cents) && order.insurance_fee_cents > 0 ? order.insurance_fee_cents : 0;
  const net = Math.max(base - discount, 0) + (order?.insurance_refund_status === 'refunded' ? 0 : insFee);
  return net > 0 ? net : null;
}
function invoiceOrder(order) {
  return !!order && typeof order.order_no === 'string' && order.order_no.length > 0
    && order.business_status === INVOICEABLE_BUSINESS_STATUS && order.payment_status !== 'refunded'
    && order.insurance_refund_status !== 'processing' && payableCents(order) != null;
}
function invoiceUnavailableText(order) {
  return order?.insurance_refund_status === 'processing'
    ? '该订单保费退还处理中，暂不能申请发票'
    : '该订单尚未完成计费、费用为零或已全额退款，暂不能申请发票';
}
function orderAmountText(order) {
  const paid = payableCents(order);
  return paid != null ? (paid / 100).toFixed(2) : '—';
}
function orderLabel(order) {
  return `${order.order_no} · ${order.device_id ?? ''} · ¥${orderAmountText(order)}`;
}
function buildOrderCards(orders) {
  return orders.map((order) => ({
    order_no: order.order_no,
    title: (order.station_name || order.device_id || '已完成订单') + (order.port_no != null ? ` · ${order.port_no} 号端口` : ''),
    amountText: orderAmountText(order),
  }));
}

Page({
  data: {
    orders: [], orderCards: [], orderLabels: [], orderIndex: -1, selected: null, invoiceTypeIndex: 0,
    invoiceTypes: ['普通发票', '增值税专用发票'], title: '', taxNo: '', email: '',
    loading: false, loadingMore: false, loadingDetail: false, submitting: false,
    frozen: false, needsLogin: false, error: '', notice: '', page: 0, hasMore: false,
  },
  onLoad(query) {
    this._gone = false;
    this._generation = 0;
    this._session = invoiceApp._generation;
    this._preferredOrderNo = query && typeof query.order_no === 'string' ? query.order_no : '';
    return this.loadOrders();
  },
  onShow() {
    this._gone = false;
    const changed = this._session !== invoiceApp._generation;
    this._session = invoiceApp._generation;
    syncOperations(this, invoiceApp, ['submitting']);
    if (changed) {
      this._preferredOrderNo = '';
      this._invoiceRequest = null;
      this._invoiceRequestId = null;
      this._generation++;
      this.setData({ frozen: false, orders: [], orderCards: [], orderLabels: [], orderIndex: -1, selected: null, title: '', taxNo: '', email: '', error: '', notice: '', loadingDetail: false, page: 0, hasMore: false });
    }
    if (changed || this._wasHidden) {
      this.setData({ loadingDetail: false });
      if (!changed && this._invoiceRequest) this.setData({ notice: '申请结果请到发票记录核实；未确认时可重试同一申请。' });
      this.loadOrders();
    }
    this._wasHidden = false;
  },
  onHide() { this._gone = true; this._wasHidden = true; this._generation++; },
  onUnload() { this._unloaded = true; this.onHide(); },
  async login() {
    try { await invoiceApp.login(); if (!this._gone) await this.loadOrders(); }
    catch (error) { if (!this._gone) this.setData({ error: error.message || '登录失败' }); }
  },
  loadMore() {
    if (this._gone || this.data.loading || this.data.loadingMore || this.data.loadingDetail || !this.data.hasMore) return;
    return this.loadOrders(false);
  },
  async loadOrders(reset = true) {
    const refresh = reset !== false;
    const generation = ++this._generation;
    if (!invoiceApp.globalData.token) {
      this.setData({ needsLogin: true, loading: false, loadingMore: false, orders: [], orderCards: [], orderLabels: [], orderIndex: -1, selected: null, page: 0, hasMore: false });
      return;
    }
    const page = refresh ? 1 : this.data.page + 1;
    this.setData({ loading: refresh, loadingMore: !refresh, loadingDetail: false, needsLogin: false, error: '' });
    try {
      const result = await invoiceApp.request('GET', '/user/charge/history', {
        page, page_size: ORDER_PAGE_SIZE, business_status: INVOICEABLE_BUSINESS_STATUS,
      });
      if (this._gone || generation !== this._generation) return;
      const items = Array.isArray(result?.items) ? result.items : [];
      const previous = this.data.orders;
      const base = refresh ? [] : previous;
      const seen = new Set(base.map((order) => order.order_no));
      const orders = base.concat(items.filter((order) => invoiceOrder(order) && !seen.has(order.order_no)));
      const selectedNo = this.data.selected?.order_no;
      if (refresh && selectedNo && !orders.some((order) => order.order_no === selectedNo)) {
        const current = previous.find((order) => order.order_no === selectedNo);
        if (current) orders.unshift(current);
      }
      const total = Number(result?.total);
      const hasMore = Number.isInteger(total) ? page * ORDER_PAGE_SIZE < total : items.length === ORDER_PAGE_SIZE;
      const orderIndex = refresh && selectedNo ? orders.findIndex((order) => order.order_no === selectedNo) : this.data.orderIndex;
      this.setData({ orders, orderCards: buildOrderCards(orders), orderLabels: orders.map(orderLabel), page, hasMore, loading: false, loadingMore: false, ...(refresh ? { orderIndex } : {}) });
      if (refresh && this._preferredOrderNo && !this.data.selected) await this.preselect(generation);
    } catch (error) {
      if (!this._gone && generation === this._generation) {
        this.setData({ error: error.message || '订单读取失败', needsLogin: !invoiceApp.globalData.token });
      }
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ loading: false, loadingMore: false });
    }
  },
  async preselect(generation) {
    const orderNo = this._preferredOrderNo;
    if (!orderNo || this._gone || generation !== this._generation) return;
    const found = this.data.orders.findIndex((order) => order.order_no === orderNo);
    if (found >= 0) {
      this.setData({ orderIndex: found, selected: null, error: '', notice: '' });
      await this.loadOrderDetail(this.data.orders[found]);
      return;
    }
    this.setData({ loadingDetail: true, error: '', notice: '' });
    let detail;
    try {
      detail = await invoiceApp.request('GET', `/user/charge/${encodeURIComponent(orderNo)}`);
    } catch (error) {
      if (!this._gone && generation === this._generation) this.setData({ loadingDetail: false, error: error.message || '订单详情读取失败' });
      return;
    }
    if (this._gone || generation !== this._generation) return;
    const paid = payableCents(detail);
    if (!detail || detail.order_no !== orderNo) {
      this.setData({ loadingDetail: false, error: '未找到要开票的订单' });
      return;
    }
    if (!invoiceOrder(detail)) {
      this.setData({ loadingDetail: false, error: invoiceUnavailableText(detail) });
      return;
    }
    const pinned = { order_id: detail.order_id, order_no: detail.order_no, station_name: detail.station_name, device_id: detail.device_id, port_no: detail.port_no, business_status: detail.business_status, total_cents: paid };
    const orders = [pinned, ...this.data.orders.filter((order) => order.order_no !== orderNo)];
    this.setData({ orders, orderCards: buildOrderCards(orders), orderLabels: orders.map(orderLabel), orderIndex: 0, selected: null, error: '', notice: '' });
    await this.loadOrderDetail(pinned, detail);
  },
  pickOrder(event) {
    const index = Number(event.currentTarget.dataset.idx);
    const order = this.data.orders[index];
    this.setData({ orderIndex: index, selected: null, error: '', notice: '' });
    if (!order) return;
    this.loadOrderDetail(order);
  },
  onOrderSelect(event) {
    const index = Number(event.detail.value);
    const order = this.data.orders[index];
    this.setData({ orderIndex: index, selected: null, error: '', notice: '' });
    if (!order) return;
    this.loadOrderDetail(order);
  },
  async loadOrderDetail(order, prefetched) {
    const generation = ++this._generation;
    this.setData({ loadingDetail: true, selected: null, error: '' });
    try {
      const detail = prefetched || await invoiceApp.request('GET', `/user/charge/${encodeURIComponent(order.order_no)}`);
      if (this._gone || generation !== this._generation) return;
      const paid = payableCents(detail);
      if (!detail || detail.order_no !== order.order_no || !invoiceOrder(detail) || paid == null) {
        throw new Error(invoiceUnavailableText(detail));
      }
      this._invoiceRequestId = newRequestId();
      this._invoiceRequest = null;
      const insFee = Number(detail.insurance_fee_cents) || 0;
      this.setData({
        selected: {
          order_id: order.order_id == null ? '' : String(order.order_id),
          order_no: order.order_no,
          amount_cents: paid,
          amountText: (paid / 100).toFixed(2),
          hasActiveInsurance: insFee > 0 && detail.insurance_refund_status !== 'refunded',
        },
      });
    } catch (error) {
      if (!this._gone && generation === this._generation) this.setData({ error: error.message || '订单详情读取失败' });
    } finally {
      if (!this._gone && generation === this._generation) this.setData({ loadingDetail: false });
    }
  },
  onType(event) { this.setData({ invoiceTypeIndex: Number(event.detail.value) }); },
  pickType(event) { this.setData({ invoiceTypeIndex: Number(event.currentTarget.dataset.idx) }); },
  onTitle(event) { this.setData({ title: event.detail.value }); },
  onTaxNo(event) { this.setData({ taxNo: event.detail.value }); },
  onEmail(event) { this.setData({ email: event.detail.value }); },
  async submit() {
    if (this.data.submitting || this._gone || !this.data.selected) return;
    const title = this.data.title.trim();
    const taxNo = this.data.taxNo.trim();
    const email = this.data.email.trim();
    const invoiceType = this.data.invoiceTypeIndex === 1 ? 'vat_special' : 'normal';
    if (!title || title.length > 128) { this.setData({ error: '请填写有效的发票抬头（最多 128 字）' }); return; }
    if (taxNo.length > 32) { this.setData({ error: '税号最多 32 字符' }); return; }
    if (invoiceType === 'vat_special' && !taxNo) { this.setData({ error: '增值税专用发票必须填写税号' }); return; }
    if (email && (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email) || email.length > 128)) { this.setData({ error: '邮箱格式无效' }); return; }
    const operation = beginOperation(this, invoiceApp, 'submitting');
    if (!operation) return;
    this.setData({ error: '', notice: '' });
    try {
      if (!this._invoiceRequest || this._invoiceRequest.session !== invoiceApp._generation) {
        this._invoiceRequest = {
          session: invoiceApp._generation,
          body: {
            request_id: this._invoiceRequestId || (this._invoiceRequestId = newRequestId()),
            order_no: this.data.selected.order_no,
            invoice_type: invoiceType,
            title,
            tax_no: taxNo,
            email,
          },
        };
      }
      this.setData({ frozen: true });
      const response = await invoiceApp.request('POST', '/user/invoice/apply', this._invoiceRequest.body);
      if (!operationVisible(this, invoiceApp, operation)) return;
      if (!response || !response.invoice_no) throw new Error('申请结果未确认，请到发票记录核实');
      this.setData({ notice: `发票申请已提交，编号 ${response.invoice_no}` });
      wx.showModal({
        title: '申请已提交',
        content: `申请编号：${response.invoice_no}`,
        showCancel: false,
        success: () => { if (!this._gone && !this._unloaded && operation.session === invoiceApp._generation) wx.navigateBack(); },
      });
    } catch (error) {
      if (!operationVisible(this, invoiceApp, operation)) return;
      if ([400, 403, 404, 409, 422].includes(error.status)) {
        this._invoiceRequest = null;
        this._invoiceRequestId = null;
        this.setData({ frozen: false, error: error.message || '发票申请失败' });
      } else {
        this.setData({ error: '申请结果待确认，请查看发票记录或重试原申请。' });
      }
    } finally {
      finishOperation(this, operation);
    }
  },
});
