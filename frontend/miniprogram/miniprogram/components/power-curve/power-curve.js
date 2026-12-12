const { curveMaxGapMs, powerSegments } = require('../../utils/curve');
const { readCurrentTheme, subscribeThemeChange, powerCurvePalette } = require('../../utils/theme');

Component({
  properties: {
    series: { type: Array, value: [] },
    hideUnit: { type: Boolean, value: false },
    samplingIntervalSeconds: { type: Number, value: 0 },
  },
  data: {
    hasPoints: false,
    drawError: false,
    width: 300,
    height: 150,
  },
  observers: {
    'series,samplingIntervalSeconds'() {
      this.scheduleDraw();
    },
  },
  lifetimes: {
    attached() {
      let winWidth = 360;
      try {
        const info = wx.getWindowInfo ? wx.getWindowInfo() : wx.getSystemInfoSync();
        if (info && info.windowWidth) winWidth = info.windowWidth;
      } catch (_) {
        // 使用默认宽度。
      }
      const wxApi = typeof wx !== 'undefined' ? wx : null;
      this._wxApi = wxApi;
      this._theme = readCurrentTheme(wxApi);
      this._unsubTheme = subscribeThemeChange((nextTheme) => {
        if (this._theme === nextTheme) return;
        this._theme = nextTheme;
        this.scheduleDraw();
      }, wxApi);
      this.setData({ width: Math.max(160, Math.min(640, winWidth - 64)) });
      this.scheduleDraw();
    },
    detached() {
      this._detached = true;
      if (typeof this._unsubTheme === 'function') {
        this._unsubTheme();
        this._unsubTheme = null;
      }
    },
  },
  methods: {
    scheduleDraw() {
      const maxGapMs = curveMaxGapMs(this.data.samplingIntervalSeconds || undefined);
      const groups = powerSegments(this.data.series, maxGapMs);
      const points = groups.flat();
      this.setData({ hasPoints: points.length > 0, drawError: false });
      if (!points.length) return;
      wx.nextTick(() => {
        if (this._detached) return;
        this.draw2d(groups, points);
      });
    },
    draw2d(groups, points) {
      const width = this.data.width;
      const height = this.data.height;
      const query = this.createSelectorQuery();
      query
        .select('#power-canvas')
        .fields({ node: true, size: true })
        .exec((res) => {
          if (this._detached) return;
          try {
            const target = res && res[0];
            if (!target || !target.node) {
              this.setData({ drawError: true });
              return;
            }
            const canvas = target.node;
            const ctx = canvas.getContext('2d');
            let dpr = 1;
            try {
              const info = wx.getWindowInfo ? wx.getWindowInfo() : wx.getSystemInfoSync();
              dpr = (info && info.pixelRatio) || 1;
            } catch (_) {
              dpr = 1;
            }
            canvas.width = width * dpr;
            canvas.height = height * dpr;
            ctx.scale(dpr, dpr);

            const left = 34;
            const right = width - 12;
            const top = 16;
            const bottom = height - 24;
            const first = Math.min(...points.map((p) => p.at));
            const last = Math.max(...points.map((p) => p.at));
            const max = Math.max(1, ...points.map((p) => p.value)) * 1.15;
            const x = (at) => left + (last === first ? 0.5 : (at - first) / (last - first)) * (right - left);
            const y = (value) => bottom - (value / max) * (bottom - top);

            const palette = powerCurvePalette(this._theme || readCurrentTheme(this._wxApi));

            ctx.clearRect(0, 0, width, height);
            ctx.font = '10px sans-serif';
            for (let i = 0; i < 3; i++) {
              const v = (max * i) / 2;
              ctx.strokeStyle = palette.gridStroke;
              ctx.lineWidth = 1;
              ctx.beginPath();
              ctx.moveTo(left, y(v));
              ctx.lineTo(right, y(v));
              ctx.stroke();
              ctx.fillStyle = palette.labelFill;
              ctx.fillText(String(Math.round(v)), 0, y(v) + 3);
            }
            ctx.strokeStyle = palette.lineStroke;
            ctx.lineWidth = 2.5;
            for (const group of groups) {
              if (group.length > 1) {
                const grad = ctx.createLinearGradient(0, top, 0, bottom);
                grad.addColorStop(0, palette.areaStart);
                grad.addColorStop(1, palette.areaEnd);
                ctx.beginPath();
                group.forEach((p, i) => (i ? ctx.lineTo(x(p.at), y(p.value)) : ctx.moveTo(x(p.at), y(p.value))));
                ctx.lineTo(x(group[group.length - 1].at), bottom);
                ctx.lineTo(x(group[0].at), bottom);
                ctx.closePath();
                ctx.fillStyle = grad;
                ctx.fill();
              }
              ctx.beginPath();
              group.forEach((p, i) => (i ? ctx.lineTo(x(p.at), y(p.value)) : ctx.moveTo(x(p.at), y(p.value))));
              ctx.stroke();
              for (const p of group) {
                ctx.beginPath();
                ctx.fillStyle = palette.lineStroke;
                ctx.arc(x(p.at), y(p.value), 2.5, 0, Math.PI * 2);
                ctx.fill();
              }
            }
            ctx.fillStyle = palette.labelFill;
            const crossDay = last - first >= 86400000;
            const time = (at) =>
              crossDay
                ? new Date(at).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
                : new Date(at).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
            ctx.fillText(time(first), left, height - 6);
            if (last !== first) {
              const endOffset = crossDay ? 72 : 34;
              ctx.fillText(time(last), Math.max(left + 56, right - endOffset), height - 6);
            }
          } catch (_) {
            this.setData({ drawError: true });
          }
        });
    },
  },
});
