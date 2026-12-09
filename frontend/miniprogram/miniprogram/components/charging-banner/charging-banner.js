Component({
  properties: {
    compact: { type: Boolean, value: false },
    showScan: { type: Boolean, value: false },
  },
  methods: {
    onScan() {
      this.triggerEvent('scan');
    },
  },
});
