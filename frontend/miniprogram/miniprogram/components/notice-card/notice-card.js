Component({
  properties: {
    tone: { type: String, value: '' },
    showRetry: { type: Boolean, value: false },
    busy: { type: Boolean, value: false },
  },
  methods: {
    onRetry() {
      this.triggerEvent('retry');
    },
  },
});
