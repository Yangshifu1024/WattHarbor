const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { createRequire } = require('node:module');
const { controllerPath, controllerSource, miniprogramRoot } = require('./source.cjs');

const themeUtil = require(path.join(miniprogramRoot, 'utils/theme.js'));

function loadComponent(relative, wxMock) {
  const filename = controllerPath(relative);
  let definition;
  vm.runInNewContext(
    controllerSource(filename),
    {
      Component: (def) => { definition = def; },
      require: createRequire(filename),
      wx: wxMock,
    },
    { filename },
  );
  const instance = {
    data: Object.fromEntries(
      Object.entries(definition.properties || {}).map(([k, v]) => [k, v.value]),
    ),
    ...Object.fromEntries(
      Object.entries(definition.methods || {}).map(([k, fn]) => [k, fn]),
    ),
  };
  Object.assign(instance.data, structuredClone(definition.data || {}));
  instance.setData = (patch) => Object.assign(instance.data, patch);
  return { definition, instance };
}

test('app.json 启用原生 darkmode 且 theme.json 声明完整亮暗色板', () => {
  const appJson = JSON.parse(fs.readFileSync(path.join(miniprogramRoot, 'app.json'), 'utf8'));
  const themeJson = JSON.parse(fs.readFileSync(path.join(miniprogramRoot, 'theme.json'), 'utf8'));

  assert.equal(appJson.darkmode, true);
  assert.equal(appJson.themeLocation, 'theme.json');
  assert.equal(appJson.window.navigationBarBackgroundColor, '@navBgColor');
  assert.equal(appJson.window.navigationBarTextStyle, '@navTxtStyle');
  assert.equal(appJson.window.backgroundColor, '@bgColor');
  assert.equal(appJson.window.backgroundTextStyle, '@bgTxtStyle');

  for (const mode of ['light', 'dark']) {
    for (const key of ['navBgColor', 'navTxtStyle', 'bgColor', 'bgColorTop', 'bgColorBottom', 'bgTxtStyle']) {
      assert.ok(themeJson[mode] && typeof themeJson[mode][key] === 'string' && themeJson[mode][key].length > 0, `缺少 theme.json.${mode}.${key}`);
    }
  }
  assert.equal(themeJson.dark.bgColor, '#0b1014');
  assert.equal(themeJson.dark.navBgColor, '#141b21');
});

test('utils/theme 正确读取当前主题、映射暗色图标与功率曲线色板', () => {
  assert.equal(themeUtil.readCurrentTheme(null), 'light');
  assert.equal(themeUtil.readCurrentTheme({ getAppBaseInfo: () => ({ theme: 'dark' }) }), 'dark');
  assert.equal(themeUtil.readCurrentTheme({ getSystemInfoSync: () => ({ theme: 'dark' }) }), 'dark');

  assert.equal(themeUtil.resolveIconColor('#11181C', 'light'), '#11181C');
  assert.equal(themeUtil.resolveIconColor('#11181C', 'dark'), '#eef3f6');
  assert.equal(themeUtil.resolveIconColor('#526068', 'dark'), '#94a3b0');
  assert.equal(themeUtil.resolveIconColor('#008761', 'dark'), '#34d399');
  assert.equal(themeUtil.resolveIconColor('#ffffff', 'dark'), '#ffffff');

  assert.equal(themeUtil.powerCurvePalette('light').gridStroke, '#E6ECEF');
  assert.equal(themeUtil.powerCurvePalette('dark').gridStroke, '#26323d');
  assert.equal(themeUtil.powerCurvePalette('dark').lineStroke, '#34d399');
});

test('ui-icon 随 wx.onThemeChange 实时切换 SVG 描边色并在卸载时取消订阅', () => {
  let theme = 'light';
  const listeners = new Set();
  const wxMock = {
    getAppBaseInfo: () => ({ theme }),
    onThemeChange: (cb) => listeners.add(cb),
    offThemeChange: (cb) => listeners.delete(cb),
  };

  const { definition, instance } = loadComponent('components/ui-icon/ui-icon.js', wxMock);
  instance.data.name = 'lock';
  instance.data.color = '#11181C';

  definition.lifetimes.attached.call(instance);
  assert.match(decodeURIComponent(instance.data.src), /stroke="#11181C"/);
  assert.equal(listeners.size, 1);

  theme = 'dark';
  for (const cb of [...listeners]) cb({ theme: 'dark' });
  assert.match(decodeURIComponent(instance.data.src), /stroke="#eef3f6"/);

  definition.lifetimes.detached.call(instance);
  assert.equal(listeners.size, 0);
});

test('power-curve 在系统主题变更时使用对应暗色色板重绘 Canvas', () => {
  let theme = 'light';
  const listeners = new Set();
  const strokeColors = [];
  const ctxMock = {
    scale: () => {},
    clearRect: () => {},
    beginPath: () => {},
    moveTo: () => {},
    lineTo: () => {},
    closePath: () => {},
    stroke: () => { strokeColors.push(ctxMock.strokeStyle); },
    arc: () => {},
    fill: () => {},
    fillText: () => {},
    createLinearGradient: () => ({ addColorStop: () => {} }),
    font: '',
    strokeStyle: '',
    fillStyle: '',
    lineWidth: 1,
  };
  const wxMock = {
    getAppBaseInfo: () => ({ theme }),
    getWindowInfo: () => ({ windowWidth: 375, pixelRatio: 2 }),
    onThemeChange: (cb) => listeners.add(cb),
    offThemeChange: (cb) => listeners.delete(cb),
    nextTick: (cb) => cb(),
  };

  const { definition, instance } = loadComponent('components/power-curve/power-curve.js', wxMock);
  instance.data.series = [
    { ts: '2026-12-12T05:00:00Z', power_w: 120 },
    { ts: '2026-12-12T05:01:00Z', power_w: 180 },
  ];
  instance.createSelectorQuery = () => ({
    select: () => ({
      fields: () => ({
        exec: (cb) => cb([{ node: { getContext: () => ctxMock, width: 0, height: 0 } }]),
      }),
    }),
  });

  definition.lifetimes.attached.call(instance);
  assert.ok(strokeColors.includes('#E6ECEF'));
  assert.ok(strokeColors.includes('#00B884'));

  strokeColors.length = 0;
  theme = 'dark';
  for (const cb of [...listeners]) cb({ theme: 'dark' });
  assert.ok(strokeColors.includes('#26323d'));
  assert.ok(strokeColors.includes('#34d399'));

  definition.lifetimes.detached.call(instance);
  assert.equal(listeners.size, 0);
});
