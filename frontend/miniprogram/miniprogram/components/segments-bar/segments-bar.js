Component({
  properties: {
    labels: { type: Array, value: [] },
    selected: { type: Number, value: 0 },
  },
  data: {
    expanded: false,
    primaryLabels: [],
    extraLabels: [],
    hasExtra: false,
  },
  observers: {
    labels(list) {
      const arr = Array.isArray(list) ? list : [];
      this.setData({
        primaryLabels: arr.slice(0, 3),
        extraLabels: arr.slice(3),
        hasExtra: arr.length > 3,
      });
    },
  },
  methods: {
    toggleMore() {
      this.setData({ expanded: !this.data.expanded });
    },
    onPick(e) {
      const index = Number(e.currentTarget.dataset.index);
      this.setData({ expanded: false });
      this.triggerEvent('select', { value: index });
    },
  },
});
