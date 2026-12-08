import { defineController, getApp, wx } from "../../runtime";
import { newRequestId } from '../../utils/payment';
import { beginOperation, operationVisible, finishOperation, syncOperations } from '../../utils/page-operation';
const invoiceApp = getApp();
// 与发票申请准入一致：仅业务履约已完成（completed）的订单可开票，不受部分退款影响。
const INVOICEABLE_BUSINESS_STATUS = 'completed';
// 与充电订单历史相同。接口 page_size 上限为 100，是否还有更早订单以响应 total 为准。
const ORDER_PAGE_SIZE = 20;

// payableCents 读取结算金额（分）。缺失、非整数或非正数返回 null，不把缺失当成零元。
function payableCents(order) {
  const paid = Number(order?.total_cents ?? order?.total_fee_cents);
  return Number.isSafeInteger(paid) && paid > 0 ? paid : null;
}

// invoiceOrder 判断历史行能否出现在选择器中。订单号须为非空字符串，业务状态须已完成且金额为正整数分。
function invoiceOrder(order) {
  return !!order && typeof order.order_no === 'string' && order.order_no.length > 0
    && order.business_status === INVOICEABLE_BUSINESS_STATUS && payableCents(order) != null;
}

// orderLabel 组成选择器文案：订单号、设备号、金额（元，两位小数）。金额缺失时显示破折号。
function orderLabel(order) {
  const paid = Number(order.total_cents ?? order.total_fee_cents);
  const amount = Number.isSafeInteger(paid) ? (paid / 100).toFixed(2) : '—';
  return `${order.order_no} · ${order.device_id ?? ''} · ¥${amount}`;
}

export default defineController({
  data: { orders: [], orderLabels: [], orderIndex: -1, selected: null, invoiceTypeIndex: 0, invoiceTypes: ['普通发票', '增值税专用发票'], title: '', taxNo: '', email: '', loading: false, loadingMore: false, loadingDetail: false, submitting: false, needsLogin: false, error: '', notice: '', page: 0, hasMore: false },
  // onLoad 记录路由 order_no（空字符串表示未指定）并加载第一页。Taro 已解码查询参数。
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
      // 切换登录账号后丢弃前一个账号带来的路由 order_no，避免拿新账号查旧订单报错。
      this._preferredOrderNo = '';
      this._invoiceRequest = null;
      this._invoiceRequestId = null;
      this._generation++;
      this.setData({ orders: [], orderLabels: [], orderIndex: -1, selected: null, title: '', taxNo: '', email: '', error: '', notice: '', loadingDetail: false, page: 0, hasMore: false });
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
  async login() { try { await invoiceApp.login(); if (!this._gone) await this.loadOrders(); } catch (error) { if (!this._gone) this.setData({ error: error.message || '登录失败' }); } },
  // loadMore 在已有下一页且当前没有加载时追加一页。按钮事件不直接把事件对象传给 loadOrders。
  loadMore() {
    if (this._gone || this.data.loading || this.data.loadingMore || this.data.loadingDetail || !this.data.hasMore) return;
    return this.loadOrders(false);
  },
  // loadOrders 读取已完成订单。reset 为 false 时追加下一页；省略或传入事件对象时从第一页重载。
  // 离开页面或代次变化后丢弃结果。尚无选中订单时，才按路由 order_no 预选。
  async loadOrders(reset = true) {
    const refresh = reset !== false;
    const generation = ++this._generation;
    if (!invoiceApp.globalData.token) {
      this.setData({ needsLogin: true, loading: false, loadingMore: false, orders: [], orderLabels: [], orderIndex: -1, selected: null, page: 0, hasMore: false });
      return;
    }
    const page = refresh ? 1 : this.data.page + 1;
    // 重载不清除已选订单。隐藏后再进入会重新拉列表，未确认的申请仍要沿用原来的 selected 重试。
    // 会话切换由 onShow 先清空 selected。此处只作废尚未返回的详情核对，避免和预选补查交错改写。
    this.setData({ loading: refresh, loadingMore: !refresh, loadingDetail: false, needsLogin: false, error: '' });
    try {
      const result = await invoiceApp.request('GET', '/user/charge/history', { page, page_size: ORDER_PAGE_SIZE, business_status: INVOICEABLE_BUSINESS_STATUS });
      if (this._gone || generation !== this._generation) return;
      const items = Array.isArray(result?.items) ? result.items : [];
      const previous = this.data.orders;
      const base = refresh ? [] : previous;
      const seen = new Set(base.map(order => order.order_no));
      const orders = base.concat(items.filter(order => invoiceOrder(order) && !seen.has(order.order_no)));
      const selectedNo = this.data.selected?.order_no;
      // 已选订单可能是补查置顶的，不在本次 completed 页内。保留该行，且不重新核对，以免换掉未完成申请的请求号。
      if (refresh && selectedNo && !orders.some(order => order.order_no === selectedNo)) {
        const current = previous.find(order => order.order_no === selectedNo);
        if (current) orders.unshift(current);
      }
      const total = Number(result?.total);
      // total 缺失时仅当本页满页才继续，避免把短页误判成还有数据。
      const hasMore = Number.isInteger(total) ? page * ORDER_PAGE_SIZE < total : items.length === ORDER_PAGE_SIZE;
      const orderIndex = refresh && selectedNo ? orders.findIndex(order => order.order_no === selectedNo) : this.data.orderIndex;
      this.setData({ orders, orderLabels: orders.map(orderLabel), page, hasMore, loading: false, loadingMore: false, ...(refresh ? { orderIndex } : {}) });
      if (refresh && this._preferredOrderNo && !this.data.selected) await this.preselect(generation);
    } catch (error) { if (!this._gone && generation === this._generation) this.setData({ error: error.message || '订单读取失败', needsLogin: !invoiceApp.globalData.token }); }
    finally { if (!this._gone && generation === this._generation) this.setData({ loading: false, loadingMore: false }); }
  },
  // preselect 按路由 order_no 选中订单。已在当前列表中则直接核对金额；否则请求 /user/charge/{orderNo}，
  // 状态与金额可开票时插到列表顶部。generation 是 loadOrders 的代次，详情请求开始后代次会变，调用方不得再依赖它。
  async preselect(generation) {
    const orderNo = this._preferredOrderNo;
    if (!orderNo || this._gone || generation !== this._generation) return;
    const found = this.data.orders.findIndex(order => order.order_no === orderNo);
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
    if (detail.business_status !== INVOICEABLE_BUSINESS_STATUS || paid == null) {
      this.setData({ loadingDetail: false, error: '该订单尚未完成计费或费用为零，暂不能申请发票' });
      return;
    }
    const pinned = { order_id: detail.order_id, order_no: detail.order_no, device_id: detail.device_id, business_status: detail.business_status, total_cents: paid };
    const orders = [pinned, ...this.data.orders.filter(order => order.order_no !== orderNo)];
    this.setData({ orders, orderLabels: orders.map(orderLabel), orderIndex: 0, selected: null, error: '', notice: '' });
    await this.loadOrderDetail(pinned, detail);
  },
  onOrderSelect(event) {
    const index = Number(event.detail.value);
    const order = this.data.orders[index];
    this.setData({ orderIndex: index, selected: null, error: '', notice: '' });
    if (!order) return;
    this.loadOrderDetail(order);
  },
  // loadOrderDetail 用订单详情核对状态和实付金额（分）。prefetched 为同一次补查得到的详情时不再请求。
  // 订单号不一致、状态不可开票或金额不是正整数分时不选中，并写入 error。选中后更换幂等请求号，避免沿用上一笔订单的申请。
  async loadOrderDetail(order, prefetched) {
    const generation = ++this._generation;
    this.setData({ loadingDetail: true, selected: null, error: '' });
    try {
      const detail = prefetched || await invoiceApp.request('GET', `/user/charge/${encodeURIComponent(order.order_no)}`);
      if (this._gone || generation !== this._generation) return;
      const paid = Number(detail?.total_cents??detail?.total_fee_cents);
      if (!detail || detail.order_no !== order.order_no || detail.business_status !== INVOICEABLE_BUSINESS_STATUS || !Number.isSafeInteger(paid) || paid <= 0) {
        throw new Error('该订单尚未完成计费或费用为零，暂不能申请发票');
      }
      this._invoiceRequestId = newRequestId();
      this._invoiceRequest = null;
      this.setData({ selected: { order_id: order.order_id == null ? '' : String(order.order_id), order_no: order.order_no, amount_cents: paid, amountText: (paid / 100).toFixed(2) } });
    } catch (error) { if (!this._gone && generation === this._generation) this.setData({ error: error.message || '订单详情读取失败' }); }
    finally { if (!this._gone && generation === this._generation) this.setData({ loadingDetail: false }); }
  },
  onType(event) { this.setData({ invoiceTypeIndex: Number(event.detail.value) }); },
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
      if (!this._invoiceRequest || this._invoiceRequest.session !== invoiceApp._generation) this._invoiceRequest = { session: invoiceApp._generation, body: {
        request_id: this._invoiceRequestId || (this._invoiceRequestId=newRequestId()), order_no: this.data.selected.order_no,
        invoice_type: invoiceType, title, tax_no: taxNo, email,
      } };
      const response = await invoiceApp.request('POST', '/user/invoice/apply', this._invoiceRequest.body);
      if (!operationVisible(this, invoiceApp, operation)) return;
      if (!response || !response.invoice_no) throw new Error('申请结果未确认，请到发票记录核实');
      this.setData({ notice: `发票申请已提交，编号 ${response.invoice_no}` });
      wx.showModal({ title: '申请已提交', content: `申请编号：${response.invoice_no}`, showCancel: false, success: () => { if (!this._gone && !this._unloaded && operation.session === invoiceApp._generation) wx.navigateBack(); } });
    } catch (error) { if (operationVisible(this, invoiceApp, operation)) this.setData({ error: error.message || '发票申请失败' }); }
    finally { finishOperation(this, operation); }
  },
});
