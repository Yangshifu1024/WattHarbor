const app = getApp();

const PRESETS = ['tester-1', 'tester-2'];
const ACCOUNT_KEY = 'cp_development_account';

Component({
  properties: {
    disabled: { type: Boolean, value: false },
  },
  data: {
    open: false,
    current: 'tester-1',
    accounts: PRESETS,
    choice: 'tester-1',
    custom: '',
    notice: '',
    busy: false,
    signedIn: false,
  },
  lifetimes: {
    attached() {
      this.syncState();
    },
  },
  pageLifetimes: {
    show() {
      this.syncState();
    },
  },
  methods: {
    syncState() {
      const current = wx.getStorageSync(ACCOUNT_KEY) || PRESETS[0];
      const accounts = PRESETS.includes(current) ? PRESETS : [...PRESETS, current];
      this.setData({
        current,
        accounts,
        choice: current,
        signedIn: Boolean(app.globalData.token),
      });
    },
    toggle() {
      const current = wx.getStorageSync(ACCOUNT_KEY) || PRESETS[0];
      const accounts = PRESETS.includes(current) ? PRESETS : [...PRESETS, current];
      this.setData({
        current,
        accounts,
        choice: current,
        custom: '',
        notice: '',
        signedIn: Boolean(app.globalData.token),
        open: !this.data.open,
      });
    },
    pickChoice(e) {
      const value = e.currentTarget.dataset.value;
      this.setData({ choice: value, notice: '' });
    },
    onCustomInput(e) {
      this.setData({ custom: e.detail.value || '' });
    },
    async select() {
      if (this._submitting || this.data.disabled) return;
      const current = this.data.current;
      const account = this.data.choice || this.data.custom.trim();
      if (!/^[a-zA-Z0-9_-]{1,64}$/.test(account)) {
        this.setData({ notice: '请输入 1 至 64 位字母、数字、下划线或短横线' });
        return;
      }
      this._submitting = true;
      this.setData({ busy: true, notice: '' });
      try {
        if (app.globalData.refreshToken) await app.logout();
        wx.setStorageSync(ACCOUNT_KEY, account);
        await app.login();
        this.setData({ open: false });
      } catch (error) {
        wx.setStorageSync(ACCOUNT_KEY, current);
        this.setData({ notice: (error && error.message) || '切换失败，请重试' });
      } finally {
        this.triggerEvent('refresh');
        this.syncState();
        this._submitting = false;
        this.setData({ busy: false });
      }
    },
  },
});
