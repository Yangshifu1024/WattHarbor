const app = getApp();

Component({
  properties: {
    profile: { type: Object, value: null },
  },
  data: {
    editing: false,
    draft: '',
    busy: false,
    notice: '',
  },
  observers: {
    profile(p) {
      if (p && !this.data.editing) {
        this.setData({ draft: p.nickname || '' });
      }
    },
  },
  methods: {
    startEdit() {
      const p = this.data.profile || {};
      this.setData({ draft: p.nickname || '', notice: '', editing: true });
    },
    cancelEdit() {
      this.setData({ editing: false });
    },
    onInput(e) {
      this.setData({ draft: e.detail.value || '' });
    },
    async onSubmit(e) {
      if (this._submitting) return;
      const raw = (e.detail && e.detail.value && e.detail.value.nickname) || this.data.draft || '';
      const nickname = String(raw).trim();
      if (!nickname) {
        this.setData({ notice: '请先填写昵称' });
        return;
      }
      this._submitting = true;
      this.setData({ busy: true, notice: '' });
      const generation = app._generation;
      try {
        await app.request('POST', '/user/profile/nickname', { nickname });
        if (app._generation === generation) {
          this.setData({ editing: false });
          this.triggerEvent('refresh');
        }
      } catch (error) {
        if (app._generation === generation) {
          this.setData({ notice: (error && error.message) || '昵称保存失败，请重试' });
        }
      } finally {
        this._submitting = false;
        this.setData({ busy: false });
      }
    },
    onBindPhone() {
      this.triggerEvent('bindphone');
    },
  },
});
