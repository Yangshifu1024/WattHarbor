const { resolveConfig } = require('./config');

const initialConfig = resolveConfig();

App({
  globalData: {
    apiBase: initialConfig.apiBase,
    developmentLogin: initialConfig.developmentLogin,
    envVersion: initialConfig.envVersion,
    userInfo: null,
    token: '',
    refreshToken: '',
  },
  _refreshPromise: null,
  _generation: 0,
  _loggingOut: false,

  onLaunch() {
    const cfg = resolveConfig();
    this.globalData.apiBase = cfg.apiBase;
    this.globalData.developmentLogin = cfg.developmentLogin;
    this.globalData.envVersion = cfg.envVersion;
    this.globalData.token = wx.getStorageSync('cp_token') || '';
    this.globalData.refreshToken = wx.getStorageSync('cp_refresh_token') || '';
    this.globalData.userInfo = wx.getStorageSync('cp_user') || null;
  },

  onShow(options) {
    const raw = options && options.query ? (options.query.q || options.query.scene) : '';
    if (typeof raw !== 'string' || !raw) return;
    wx.navigateTo({ url: '/pages/scan-result/scan-result?code=' + encodeURIComponent(raw) });
  },

  saveSession(session) {
    this.globalData.token = session.token;
    this.globalData.refreshToken = session.refresh_token;
    wx.setStorageSync('cp_token', session.token);
    wx.setStorageSync('cp_refresh_token', session.refresh_token);
  },

  clearSession() {
    this.globalData.token = '';
    this.globalData.refreshToken = '';
    this.globalData.userInfo = null;
    ['cp_token', 'cp_refresh_token', 'cp_user'].forEach((key) => wx.removeStorageSync(key));
  },

  async login() {
    const generation = ++this._generation;
    const code = this.globalData.developmentLogin
      ? 'dev:' + (wx.getStorageSync('cp_development_account') || 'tester-1')
      : await new Promise((resolve, reject) => wx.login({ success: (r) => resolve(r.code), fail: reject }));
    const session = await this.rawRequest('POST', '/user/auth/login', { code });
    if (generation !== this._generation || this._loggingOut) {
      await this.rawRequest('POST', '/user/auth/logout', undefined, session.refresh_token).catch(() => {});
      throw new Error('登录已取消');
    }
    if (!session || typeof session.user_id !== 'string' || !/^[1-9]\d{0,19}$/.test(session.user_id)) {
      throw new Error('用户编号响应格式不正确，请重新登录');
    }
    this.saveSession(session);
    return session;
  },

  async refreshSession() {
    if (this._refreshPromise) return this._refreshPromise;
    if (!this.globalData.refreshToken) throw new Error('请重新登录');
    const generation = this._generation;
    this._refreshPromise = (async () => {
      const session = await this.rawRequest('POST', '/user/auth/refresh', undefined, this.globalData.refreshToken);
      if (generation !== this._generation) {
        await this.rawRequest('POST', '/user/auth/logout', undefined, session.refresh_token).catch(() => {});
        throw new Error('登录状态已改变');
      }
      this.saveSession(session);
    })();
    try {
      await this._refreshPromise;
    } catch (e) {
      if (generation === this._generation && (e.status === 401 || e.status === 403)) this.clearSession();
      throw e;
    } finally {
      this._refreshPromise = null;
    }
  },

  async logout() {
    this._loggingOut = true;
    try {
      if (this._refreshPromise) await this._refreshPromise.catch(() => {});
      try {
        if (this.globalData.refreshToken) {
          await this.rawRequest('POST', '/user/auth/logout', undefined, this.globalData.refreshToken).catch(() => {});
        }
      } finally {
        this._generation++;
        this.clearSession();
      }
    } finally {
      this._loggingOut = false;
    }
  },

  async request(method, path, data, auth = true) {
    if (auth && this._loggingOut) throw new Error('正在退出登录');
    const generation = this._generation;
    const token = auth ? this.globalData.token : '';
    try {
      return await this.rawRequest(method, path, data, token);
    } catch (e) {
      if (!auth || e.status !== 401 || generation !== this._generation || this._loggingOut) throw e;
      if (this.globalData.token === token) await this.refreshSession();
      if (generation !== this._generation || this._loggingOut) throw new Error('登录状态已改变');
      return this.rawRequest(method, path, data, this.globalData.token);
    }
  },

  rawRequest(method, path, data, token = '') {
    return new Promise((resolve, reject) =>
      wx.request({
        url: this.globalData.apiBase + path,
        method,
        data,
        header: { 'Content-Type': 'application/json', ...(token ? { Authorization: 'Bearer ' + token } : {}) },
        success: (response) => {
          const body = response.data;
          if (response.statusCode >= 200 && response.statusCode < 300 && body && body.code === 0) {
            resolve(body.data);
            return;
          }
          const error = new Error((body && body.message) || '请求失败');
          error.status = response.statusCode;
          error.code = body && body.code;
          error.data = body && body.data;
          reject(error);
        },
        fail: (e) => reject(new Error((e && e.errMsg) || '网络连接失败')),
      }),
    );
  },

  async requestPayment(options) {
    if (!options || options.provider !== 'simulation') {
      return new Promise((resolve, reject) =>
        wx.requestPayment({
          ...options,
          success: (res) => {
            options && options.success && options.success(res);
            resolve(res);
          },
          fail: (err) => {
            options && options.fail && options.fail(err);
            reject(err);
          },
          complete: (res) => {
            options && options.complete && options.complete(res);
          },
        }),
      );
    }
    if (!this.globalData.developmentLogin) {
      const error = { errMsg: 'requestPayment:fail 正式环境不支持开发模拟支付' };
      options.fail && options.fail(error);
      options.complete && options.complete(error);
      throw error;
    }
    try {
      const accepted = await new Promise((resolve, reject) =>
        wx.showModal({
          title: '开发模拟支付',
          content: '确认后由服务端处理真实业务回调，不会扣取真实资金。',
          success: resolve,
          fail: reject,
        }),
      );
      if (!accepted || !accepted.confirm) throw { errMsg: 'requestPayment:fail cancel' };
      await this.request('POST', '/user/development/payments/confirm', {
        merchant_order_no: options.merchantOrderNo,
      });
      const ok = { errMsg: 'requestPayment:ok' };
      options.success && options.success(ok);
      options.complete && options.complete({});
      return ok;
    } catch (error) {
      const wrapped = { errMsg: (error && (error.errMsg || error.message)) || 'requestPayment:fail' };
      options.fail && options.fail(wrapped);
      options.complete && options.complete(error);
      throw wrapped;
    }
  },
});
