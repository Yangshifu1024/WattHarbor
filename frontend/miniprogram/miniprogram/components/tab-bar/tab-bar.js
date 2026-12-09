const { normalizeCode } = require('../../utils/scan');

const TABS = [
  { key: 'home', label: '首页', icon: 'home', url: '/pages/index/index' },
  { key: 'scan', label: '扫码', icon: 'camera', url: '/pages/scan/scan' },
  { key: 'profile', label: '我的', icon: 'user', url: '/pages/profile/profile' },
];

Component({
  properties: {
    active: { type: String, value: 'home' },
    disabled: { type: Boolean, value: false },
  },
  data: {
    tabs: TABS,
    manual: false,
    code: '',
    error: '',
  },
  methods: {
    showInput(message = '') {
      this.setData({ code: '', error: message, manual: true });
    },
    onCodeInput(e) {
      this.setData({ code: e.detail.value || '' });
    },
    closeManual() {
      this.setData({ manual: false });
    },
    async submitCode() {
      if (this._opening) return;
      this._opening = true;
      try {
        const valid = normalizeCode((this.data.code || '').trim());
        await new Promise((resolve, reject) =>
          wx.navigateTo({
            url: '/pages/scan-result/scan-result?code=' + encodeURIComponent(valid),
            success: resolve,
            fail: reject,
          }),
        );
        this.setData({ manual: false });
      } catch (reason) {
        this.setData({ error: (reason && reason.message) || '无法打开设备，请检查编号后重试' });
      } finally {
        this._opening = false;
      }
    },
    async onSelect(e) {
      const key = e.currentTarget.dataset.key;
      const item = TABS.find((t) => t.key === key);
      if (!item || this._opening || this.data.disabled) return;
      this._opening = true;
      try {
        if (item.key !== 'scan') {
          await new Promise((resolve, reject) =>
            wx.reLaunch({ url: item.url, success: resolve, fail: reject }),
          );
          return;
        }
        let code = '';
        try {
          const result = await new Promise((resolve, reject) =>
            wx.scanCode({ onlyFromCamera: true, scanType: ['qrCode'], success: resolve, fail: reject }),
          );
          code = normalizeCode(result.result);
        } catch (error) {
          if (/cancel/i.test((error && error.errMsg) || '')) return;
          this.showInput('无法使用相机，请输入设备编号或插座码。');
          return;
        }
        await new Promise((resolve, reject) =>
          wx.navigateTo({
            url: '/pages/scan-result/scan-result?code=' + encodeURIComponent(code),
            success: resolve,
            fail: reject,
          }),
        );
      } catch (_) {
        wx.showToast({ title: '页面打开失败，请重试', icon: 'none' });
      } finally {
        this._opening = false;
      }
    },
  },
});
