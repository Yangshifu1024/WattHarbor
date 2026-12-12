const DARK_ICON_COLOR_MAP = {
  '#11181c': '#eef3f6',
  '#13191c': '#eef3f6',
  '#182823': '#eef3f6',
  '#37434a': '#d3dce2',
  '#526068': '#94a3b0',
  '#64737c': '#94a3b0',
  '#8c9aa3': '#94a3b0',
  '#008761': '#34d399',
  '#d97706': '#fbbf24',
  '#dc2626': '#f87171',
  '#d94747': '#f87171',
};

/** 规范化微信主题取值，仅显式 dark 返回 'dark'，其余回退为 'light'。 */
function normalizeTheme(raw) {
  return raw === 'dark' ? 'dark' : 'light';
}

/** 读取当前微信客户端或设备主题；在无对应 API 的沙盒环境中安全回退为浅色。 */
function readCurrentTheme(wxApi) {
  const api = wxApi || (typeof wx !== 'undefined' ? wx : null);
  if (!api) return 'light';
  try {
    if (typeof api.getAppBaseInfo === 'function') {
      const info = api.getAppBaseInfo();
      if (info && info.theme) return normalizeTheme(info.theme);
    }
    if (typeof api.getSystemInfoSync === 'function') {
      const sys = api.getSystemInfoSync();
      if (sys && sys.theme) return normalizeTheme(sys.theme);
    }
  } catch (_) {
    return 'light';
  }
  return 'light';
}

/** 订阅微信主题变更事件，并返回幂等的取消订阅函数。 */
function subscribeThemeChange(listener, wxApi) {
  const api = wxApi || (typeof wx !== 'undefined' ? wx : null);
  if (!api || typeof api.onThemeChange !== 'function' || typeof listener !== 'function') {
    return () => {};
  }
  const handler = (event) => {
    listener(normalizeTheme(event && event.theme));
  };
  api.onThemeChange(handler);
  return () => {
    if (typeof api.offThemeChange === 'function') {
      try {
        api.offThemeChange(handler);
      } catch (_) {
        // 忽略重复或已注销监听的异常。
      }
    }
  };
}

/** 根据当前主题映射图标颜色，避免浅色深灰图标在暗色卡片上丢失对比度。 */
function resolveIconColor(color, theme) {
  const raw = color || '#13191c';
  if (normalizeTheme(theme) !== 'dark') return raw;
  const mapped = DARK_ICON_COLOR_MAP[String(raw).trim().toLowerCase()];
  return mapped || raw;
}

/** 返回功率曲线 Canvas 在当前主题下的网格、文字与折线色板。 */
function powerCurvePalette(theme) {
  if (normalizeTheme(theme) === 'dark') {
    return {
      gridStroke: '#26323d',
      labelFill: '#94a3b0',
      lineStroke: '#34d399',
      areaStart: 'rgba(52, 211, 153, 0.28)',
      areaEnd: 'rgba(0, 184, 132, 0.02)',
    };
  }
  return {
    gridStroke: '#E6ECEF',
    labelFill: '#8C9AA3',
    lineStroke: '#00B884',
    areaStart: 'rgba(0, 184, 132, 0.24)',
    areaEnd: 'rgba(0, 184, 132, 0.02)',
  };
}

module.exports = {
  normalizeTheme,
  readCurrentTheme,
  subscribeThemeChange,
  resolveIconColor,
  powerCurvePalette,
};
