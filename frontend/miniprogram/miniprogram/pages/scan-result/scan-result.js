const app = getApp();
const { offerView } = require('../../utils/scheme');
const { normalizeCode, portView, deviceView } = require('../../utils/scan');
const { paymentParams, newRequestId } = require('../../utils/payment');

const centsText = (cents) => '¥' + (Math.trunc(cents) / 100).toFixed(2);
const ALL_MODES = [
  { key: 'amount', label: '按金额' },
  { key: 'duration', label: '按时长' },
  { key: 'energy', label: '按电量' },
];

function derivedView(data) {
  const freePortCount = (data.ports || []).filter((p) => p.selectable).length;
  const availableModes = ALL_MODES.filter((mode) => (data.offers || []).some((o) => o.mode === mode.key));
  const hasVisibleOffers = (data.offers || []).some((o) => o.mode === data.offerMode);
  const canChoose = !!(data.selected && data.selected.selectable);
  const payableCents = data.quote && Number.isSafeInteger(data.quote.payable_cents)
    ? data.quote.payable_cents
    : (data.selectedOffer ? data.selectedOffer.price_cents : null);
  const payableText = (data.quote && data.quote.payableText) || (data.selectedOffer && data.selectedOffer.priceText) || '';
  const walletFrozen = !!(data.walletBalance && data.walletBalance.status !== 'active');
  const balanceInsufficient = !!(data.walletBalance && payableCents != null && data.walletBalance.available_cents < payableCents);
  const balanceBlocked = data.payMethod === 'balance' && (walletFrozen || balanceInsufficient);
  const walletSubtitle = !app.globalData.token
    ? '登录后可使用钱包余额扣款'
    : !data.walletBalance
      ? '优先使用账户可用余额直接扣除'
      : walletFrozen
        ? '钱包已冻结，暂不可用'
        : balanceInsufficient
          ? `可用 ${centsText(data.walletBalance.available_cents)}（余额不足）`
          : `可用 ${centsText(data.walletBalance.available_cents)}`;
  const submitLabel = data.canRetryPayment
    ? '继续原支付单'
    : data.startAttempted
      ? '核实原操作'
      : !canChoose
        ? '请选择端口'
        : !data.selectedOffer
          ? '请选择套餐'
          : data.payMethod === 'balance' && walletFrozen
            ? '钱包已冻结'
            : data.payMethod === 'balance' && balanceInsufficient
              ? '余额不足，请充值'
              : data.payMethod === 'balance'
                ? '余额支付 ' + payableText + ' 并充电'
                : '预付 ' + payableText + ' 并充电';
  return {
    freePortCount, availableModes, hasVisibleOffers, submitLabel,
    walletFrozen, balanceInsufficient, balanceBlocked, walletSubtitle, payableText,
  };
}

Page({
  data: {
    stationName: '', number: '', singlePort: false, deviceId: '', deviceStatus: '',
    deviceStatusLabel: '', deviceNotice: '', ports: [], selected: null, offers: [],
    selectedOffer: null, offerMode: 'amount', availableModes: [], loading: false, error: '', paying: false,
    paymentNotice: '', paymentNo: '', startAttempted: false, canRetryPayment: false,
    feeText: '', display: {}, stopWhenFull: false, coupons: [], couponGrantId: 0,
    quote: null, quoteError: '', freePortCount: 0, hasVisibleOffers: false, submitLabel: '请选择端口',
    payMethod: 'wechat', walletBalance: null, walletFrozen: false, balanceInsufficient: false,
    balanceBlocked: false, walletSubtitle: '优先使用账户可用余额直接扣除', payableText: '',
  },
  _patch(patch, cb) {
    const merged = { ...this.data, ...patch };
    this.setData({ ...patch, ...derivedView(merged) }, cb);
  },
  onLoad(query) {
    try { this._code = decodeURIComponent(query.code || ''); } catch { this._code = ''; }
    let stationName = '';
    try { stationName = decodeURIComponent(query.station || ''); } catch {}
    this._patch({ stationName, number: /^\d+$/.test(query.number) ? query.number : '' });
    this._generation = 0; this._gone = false; this._unloaded = false; this._quoteTicket = 0;
  },
  onShow() {
    this._gone = false;
    if (this._openChargingOnShow) { this._openChargingOnShow = false; this.charging(); return; }
    if (app.globalData.token) this.loadBalance();
    else this._patch({ walletBalance: null });
    if (this._paying || this.data.startAttempted) return;
    return this.load();
  },
  onHide() { this._gone = true; this._generation++; },
  onUnload() { this._unloaded = true; this.onHide(); },
  async loadBalance() {
    if (!app.globalData.token) {
      if (!this._gone) this._patch({ walletBalance: null });
      return null;
    }
    try {
      const res = await app.request('GET', '/user/wallet/balance');
      if (!this._gone && Number.isSafeInteger(res?.available_cents)) {
        const next = {
          available_cents: res.available_cents,
          status: typeof res.status === 'string' && res.status ? res.status : 'active',
        };
        this._patch({ walletBalance: next });
        return next;
      }
    } catch {}
    if (!this._gone) this._patch({ walletBalance: null });
    return null;
  },
  async load() {
    if (this._paying || this.data.startAttempted) return;
    const generation = ++this._generation;
    this._patch({
      deviceId: '', deviceStatus: '', deviceStatusLabel: '', deviceNotice: '',
      ports: [], selected: null, offers: [], selectedOffer: null, error: '',
      loading: true, coupons: [], couponGrantId: 0, quote: null, quoteError: '',
    });
    try {
      const code = normalizeCode(this._code);
      const result = await app.request('POST', '/user/scan/resolve', { code }, false);
      if (this._gone || generation !== this._generation) return;
      if (!result || !['port', 'device'].includes(result.kind) || typeof result.device_id !== 'string' || (result.kind === 'device' && !Array.isArray(result.ports))) {
        throw new Error('二维码解析结果异常，请重试');
      }
      const operation = deviceView(result.device_status);
      const ports = (result.kind === 'port' ? [result.port] : result.ports).map((p) => ({
        ...portView(p),
        portNoText: String(p.port_no).padStart(2, '0'),
      }));
      if (ports.some((p) => p.device_id !== result.device_id || p.device_status !== operation.deviceStatus) || new Set(ports.map((p) => p.port_id)).size !== ports.length) {
        throw new Error('端口信息异常，请重试');
      }
      this._patch({
        deviceId: result.device_id,
        singlePort: result.kind === 'port',
        ...operation,
        ports,
        selected: result.kind === 'port' ? ports[0] : null,
      });
      if (result.kind === 'port' && ports[0].selectable) await this.loadOffers(ports[0].port_id, generation);
    } catch (e) {
      if (!this._gone && generation === this._generation) this._patch({ error: e.message || '二维码解析失败' });
    } finally {
      if (!this._gone && generation === this._generation) this._patch({ loading: false });
    }
  },
  async selectPort(event) {
    const id = event.currentTarget.dataset.id;
    const chosen = this.data.ports.find((p) => p.port_id === id);
    if (!chosen || !chosen.selectable || this.data.loading || this._paying || this.data.startAttempted) return;
    const generation = ++this._generation;
    this._patch({
      loading: true, error: '', selected: null, offers: [], selectedOffer: null,
      coupons: [], couponGrantId: 0, quote: null, quoteError: '',
    });
    try {
      const port = portView(await app.request('POST', '/user/scan/port', { port_id: id }, false));
      if (this._gone || generation !== this._generation) return;
      if (port.port_id !== id || port.device_id !== this.data.deviceId) throw new Error('端口信息不匹配，请刷新重试');
      const operation = deviceView(port.device_status);
      this._patch({
        ...operation,
        selected: port,
        ports: this.data.ports.map((p) => ({
          ...portView({ ...p, ...(p.port_id === id ? port : {}), device_status: operation.deviceStatus }),
          portNoText: String(p.port_no).padStart(2, '0'),
        })),
      });
      if (port.selectable) await this.loadOffers(id, generation);
    } catch (e) {
      if (!this._gone && generation === this._generation) this._patch({ error: e.message || '端口读取失败' });
    } finally {
      if (!this._gone && generation === this._generation) this._patch({ loading: false });
    }
  },
  async loadOffers(portID, generation) {
    const result = await app.request('POST', '/user/scan/offers', { port_id: portID }, false);
    if (this._gone || generation !== this._generation) return;
    if (!result || result.port_id !== portID || !Array.isArray(result.items)) throw new Error('充电方案响应异常');
    const offers = result.items.map((item) => {
      const view = offerView(item);
      return {
        ...view,
        metaText: view.mode === 'duration' ? `${view.duration_minutes} 分钟` : view.mode === 'energy' ? `${view.energy_wh / 1000} 度` : '',
      };
    });
    const offerMode = ['amount', 'duration', 'energy'].find((mode) => offers.some((offer) => offer.mode === mode)) || 'amount';
    this._patch({
      offers, offerMode, selectedOffer: null, display: result.display || {},
      stopWhenFull: !!result.stop_when_full, coupons: [], couponGrantId: 0, quote: null, quoteError: '',
    });
  },
  selectMode(event) {
    const mode = event.currentTarget.dataset.mode;
    if (this.data.loading || this._paying || this.data.startAttempted || !['amount', 'duration', 'energy'].includes(mode) || mode === this.data.offerMode) return;
    this._requestID = null;
    this._patch({ offerMode: mode, selectedOffer: null, error: '', coupons: [], couponGrantId: 0, quote: null, quoteError: '' });
  },
  async selectOffer(event) {
    if (this.data.loading || this.data.startAttempted || this._paying) return;
    const id = Number(event.currentTarget.dataset.id);
    const selected = this.data.offers.find((item) => item.id === id && item.mode === this.data.offerMode);
    if (!selected) return;
    this._requestID = null;
    this._patch({ selectedOffer: selected, error: '', couponGrantId: 0, coupons: [], quote: null, quoteError: '' });
    if (!app.globalData.token) return;
    try {
      await this.loadQuote(this.data.selected.port_id, selected.id, 0);
    } catch (e) {
      if (!this._gone) this._patch({ quoteError: e.message || '优惠券报价失败', quote: null });
    }
  },
  async selectCoupon(event) {
    if (this.data.loading || this._paying || this.data.startAttempted || !this.data.selectedOffer) return;
    const id = Number(event.currentTarget.dataset.id);
    if (!Number.isSafeInteger(id) || id < 0) return;
    const item = id === 0 ? null : this.data.coupons.find((coupon) => coupon.grant_id === id);
    if (id !== 0 && (!item || !item.usable)) return;
    this._requestID = null;
    this._patch({ couponGrantId: id, error: '' });
    try {
      await this.loadQuote(this.data.selected.port_id, this.data.selectedOffer.id, id);
    } catch (e) {
      if (!this._gone) this._patch({ quoteError: e.message || '优惠券报价失败', quote: null, couponGrantId: 0 });
    }
  },
  async loadQuote(portID, offerID, grantID) {
    const ticket = ++this._quoteTicket;
    const result = await app.request('POST', '/user/scan/coupon-quote', { port_id: portID, offer_id: offerID, coupon_grant_id: grantID || 0 });
    if (this._gone || ticket !== this._quoteTicket) return;
    if (!result || !Array.isArray(result.items) || !Number.isSafeInteger(result.payable_cents) || !Number.isSafeInteger(result.discount_cents) || !Number.isSafeInteger(result.total_cents) || !Number.isSafeInteger(result.coupon_grant_id)) {
      throw new Error('优惠券报价响应异常');
    }
    const coupons = result.items.map((item) => ({
      ...item,
      discountText: centsText(item.discount_cents || 0),
      payableText: centsText(item.payable_cents || 0),
    }));
    const applied = result.coupon_grant_id;
    this._patch({
      coupons,
      couponGrantId: applied,
      quote: {
        total_cents: result.total_cents,
        discount_cents: result.discount_cents,
        payable_cents: result.payable_cents,
        coupon_grant_id: applied,
        payableText: centsText(result.payable_cents),
        discountText: centsText(result.discount_cents),
      },
      quoteError: grantID && applied !== grantID ? (result.selection_reason || '优惠券不可用') : '',
    });
  },
  selectPayMethod(event) {
    const method = event.currentTarget.dataset.method;
    if (this.data.loading || this._paying || this.data.startAttempted || !['wechat', 'balance'].includes(method) || method === this.data.payMethod) return;
    this._requestID = null;
    this._patch({ payMethod: method, error: '', paymentNotice: '' });
  },
  goRecharge() { wx.navigateTo({ url: '/pages/wallet/recharge' }); },
  onPullDownRefresh() {
    if (app.globalData.token) this.loadBalance();
    return this.load().finally(() => wx.stopPullDownRefresh());
  },
  async pay() {
    if (this._paying || this.data.loading || this._gone || this._unloaded) return;
    if (this.data.startAttempted && this._checkout && !this.data.canRetryPayment) return;
    const port = this.data.selected;
    if (!port?.selectable && !this._checkout) { this._patch({ error: '请先选择空闲端口' }); return; }
    const offer = this.data.selectedOffer;
    if (!offer && !this._checkout) { this._patch({ error: '请先选择充电方案' }); return; }
    this._paying = true;
    this._patch({ paying: true, paymentNotice: '', error: '' });
    let balanceRequestedInAttempt = false;
    try {
      if (!app.globalData.token) {
        const proceed = await new Promise((resolve) =>
          wx.showModal({
            title: '登录后继续支付',
            content: '查看设备无需登录，发起支付前需微信登录。',
            success: (r) => resolve(r.confirm),
            fail: () => resolve(false),
          }),
        );
        if (!proceed || this._gone || this._unloaded) return;
        await app.login();
      }
      if (this._gone || this._unloaded) return;
      const session = app._generation;
      let payableCentsVal = offer.price_cents;
      let payableText = offer.priceText;
      let discountNote = '';
      if (!this._checkout && app.globalData.token) {
        try {
          await this.loadQuote(port.port_id, offer.id, this.data.couponGrantId);
          if (this.data.quote && Number.isSafeInteger(this.data.quote.payable_cents)) {
            payableCentsVal = this.data.quote.payable_cents;
            payableText = this.data.quote.payableText;
            if (this.data.quote.discount_cents > 0) discountNote = '优惠 ' + this.data.quote.discountText + '，';
          }
        } catch (e) {
          if (this.data.couponGrantId) throw e;
          this._patch({ quoteError: e.message || '优惠券报价失败' });
        }
      }
      if (!this._checkout && this.data.payMethod === 'balance') {
        const latestBal = await this.loadBalance();
        if (this._gone || this._unloaded) return;
        if (latestBal) {
          if (latestBal.status !== 'active') throw new Error('钱包已冻结，暂不可使用余额支付');
          if (latestBal.available_cents < payableCentsVal) throw new Error('钱包可用余额不足，请先充值或改用在线支付');
        }
      }
      const methodNote = this.data.payMethod === 'balance' ? '（钱包余额支付）' : '';
      const confirmed = await new Promise((resolve) =>
        wx.showModal({
          title: '确认充电方案',
          content: (this.data.stationName ? this.data.stationName + '，' : '') + '设备 ' + port.device_id + '，端口 ' + port.port_no + '，' + offer.name + '，支付 ' + payableText + methodNote + '。' + discountNote + offer.ruleText,
          success: (r) => resolve(r.confirm),
          fail: () => resolve(false),
        }),
      );
      if (!confirmed || this._gone || this._unloaded) return;
      if (session !== app._generation || (this._checkout && this._checkoutGeneration !== session)) {
        throw new Error('登录账号已变化，请重新核实');
      }
      if (!this._checkout) {
        if (!this._requestID) this._requestID = newRequestId();
        balanceRequestedInAttempt = this.data.payMethod === 'balance';
        this._patch({ startAttempted: true });
        const startBody = {
          client_request_id: this._requestID,
          port_id: port.port_id,
          offer_id: offer.id,
          coupon_grant_id: this.data.couponGrantId || 0,
        };
        if (this.data.payMethod === 'balance') startBody.pay_method = 'balance';
        const checkout = await app.request('POST', '/user/scan/start', startBody);
        if (session !== app._generation) throw new Error('登录账号已变化，请重新核实');
        if (!checkout || !checkout.merchant_order_no || !Number.isSafeInteger(checkout.payable_cents) || (!checkout.paid && !checkout.payment_params)) {
          throw new Error('支付意图响应异常，请核实支付状态');
        }
        this._checkout = checkout;
        this._checkoutGeneration = session;
        if (!this._unloaded) this._patch({ paymentNo: checkout.merchant_order_no, feeText: centsText(checkout.payable_cents) });
      }
      if (this._checkout.paid) {
        this.loadBalance();
        if (this._unloaded) return;
        this._patch({ canRetryPayment: false, paymentNotice: '余额已扣除，正在启动充电设备。' });
        if (this._gone) this._openChargingOnShow = true;
        else this.charging();
        return;
      }
      const expiresAt = Date.parse(this._checkout.expires_at);
      if (!Number.isFinite(expiresAt) || expiresAt <= Date.now()) {
        this._patch({ canRetryPayment: false });
        throw new Error('支付意图已过期，请查看订单记录');
      }
      const params = paymentParams(this._checkout.payment_params);
      this._patch({ canRetryPayment: true });
      await (app.requestPayment
        ? app.requestPayment(params)
        : new Promise((resolve, reject) => wx.requestPayment({ ...params, success: resolve, fail: reject })));
      if (this._unloaded) return;
      if (session !== app._generation) {
        this._patch({ canRetryPayment: false, paymentNotice: '登录账号已变化，请登录原账号核实支付。' });
        return;
      }
      this._patch({ canRetryPayment: false, paymentNotice: '付款操作已完成，正在等待服务端确认支付和设备启动。' });
      if (this._gone) this._openChargingOnShow = true;
      else this.charging();
    } catch (e) {
      if (!this._unloaded) {
        if (balanceRequestedInAttempt && (e.status === 400 || e.status === 409)) {
          this._requestID = null;
          this._patch({ startAttempted: false });
          this.loadBalance();
        }
        this._patch({
          paymentNotice: !this.data.startAttempted && (!app.globalData.token || e.status === 401)
            ? '登录已失效，请重新登录后支付。'
            : /cancel/i.test(e.errMsg || '')
              ? '已取消付款，可继续支付同一支付单，或查看订单记录。'
              : (e.message || '支付结果暂不确定，请查看订单记录，避免重复付款。'),
        });
      }
    } finally {
      this._paying = false;
      if (!this._unloaded) this._patch({ paying: false });
    }
  },
  history() { wx.navigateTo({ url: '/pages/charge/history' }); },
  charging() {
    const orderNo = this._checkout && this._checkout.charge_order_no;
    if (orderNo) {
      wx.reLaunch({
        url: '/pages/charge/charging?order_id=' + encodeURIComponent(orderNo) + '&device_id=' + encodeURIComponent(this.data.deviceId) + '&port_no=' + this.data.selected.port_no,
      });
      return;
    }
    const paymentNo = this._checkout && this._checkout.merchant_order_no;
    if (!paymentNo) return this.history();
    wx.reLaunch({
      url: '/pages/charge/charging?payment_no=' + encodeURIComponent(paymentNo) + '&device_id=' + encodeURIComponent(this.data.deviceId) + '&port_no=' + this.data.selected.port_no,
    });
  },
  rescan() { wx.navigateTo({ url: '/pages/scan/scan' }); },
});
