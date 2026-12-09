'use strict';

// ==================== 零依赖标准 ISO/IEC 18004 QR Code (V1..V10, EC-M, Byte) SVG 生成器 ====================
const QR = (() => {
  const VER_M = [
    null,
    [26, 10, 1, 16, 0, 0],
    [44, 16, 1, 28, 0, 0],
    [70, 26, 1, 44, 0, 0],
    [100, 18, 2, 32, 0, 0],
    [134, 24, 2, 43, 0, 0],
    [172, 16, 4, 27, 0, 0],
    [196, 18, 4, 31, 0, 0],
    [242, 22, 2, 38, 2, 39],
    [292, 22, 3, 36, 2, 37],
    [346, 26, 4, 43, 1, 44],
  ];
  const ALIGN = [
    null, [], [6, 18], [6, 22], [6, 26], [6, 30], [6, 34],
    [6, 22, 38], [6, 24, 42], [6, 26, 46], [6, 28, 50],
  ];
  const EXP = new Uint8Array(512);
  const LOG = new Uint8Array(256);
  {
    let x = 1;
    for (let i = 0; i < 255; i++) {
      EXP[i] = x;
      EXP[i + 255] = x;
      LOG[x] = i;
      x = x & 128 ? ((x << 1) ^ 0x11d) : (x << 1);
    }
  }
  function gfMul(a, b) {
    return a === 0 || b === 0 ? 0 : EXP[LOG[a] + LOG[b]];
  }
  function rsGen(ecLen) {
    let poly = [1];
    for (let i = 0; i < ecLen; i++) {
      const next = new Array(poly.length + 1).fill(0);
      const factor = EXP[i];
      for (let j = 0; j < poly.length; j++) {
        next[j] ^= poly[j];
        next[j + 1] ^= gfMul(poly[j], factor);
      }
      poly = next;
    }
    return poly;
  }
  function rsEncode(data, ecLen) {
    const gen = rsGen(ecLen);
    const res = new Uint8Array(data.length + ecLen);
    res.set(data);
    for (let i = 0; i < data.length; i++) {
      const coef = res[i];
      if (coef !== 0) {
        for (let j = 0; j < gen.length; j++) {
          res[i + j] ^= gfMul(gen[j], coef);
        }
      }
    }
    return res.slice(data.length);
  }
  function bchFormat(mask) {
    const data = mask; // EC Level M = 00
    let d = data << 10;
    for (let i = 4; i >= 0; i--) {
      if ((d >> (i + 10)) & 1) d ^= 0x537 << i;
    }
    return ((data << 10) | d) ^ 0x5412;
  }
  function bchVersion(v) {
    let d = v << 12;
    for (let i = 5; i >= 0; i--) {
      if ((d >> (i + 12)) & 1) d ^= 0x1f25 << i;
    }
    return (v << 12) | d;
  }
  function encodeBytes(text) {
    const bytes = new TextEncoder().encode(text);
    let ver = 0;
    for (let v = 1; v <= 10; v++) {
      const [, , g1b, g1d, g2b, g2d] = VER_M[v];
      const capBits = (g1b * g1d + g2b * g2d) * 8;
      const headerBits = 4 + (v >= 10 ? 16 : 8);
      if (headerBits + bytes.length * 8 <= capBits) {
        ver = v;
        break;
      }
    }
    if (!ver) return null;
    const [, ecLen, g1b, g1d, g2b, g2d] = VER_M[ver];
    const totalDataBytes = g1b * g1d + g2b * g2d;

    const bits = [];
    const pushBits = (val, n) => {
      for (let i = n - 1; i >= 0; i--) bits.push((val >> i) & 1);
    };
    pushBits(0b0100, 4);
    pushBits(bytes.length, ver >= 10 ? 16 : 8);
    for (const b of bytes) pushBits(b, 8);
    const rem = totalDataBytes * 8 - bits.length;
    for (let i = 0; i < Math.min(4, rem); i++) bits.push(0);
    while (bits.length % 8 !== 0) bits.push(0);
    const codewords = [];
    for (let i = 0; i < bits.length; i += 8) {
      let byte = 0;
      for (let j = 0; j < 8; j++) byte = (byte << 1) | bits[i + j];
      codewords.push(byte);
    }
    const pad = [0xec, 0x11];
    for (let i = 0; codewords.length < totalDataBytes; i++) {
      codewords.push(pad[i & 1]);
    }

    const blocks = [];
    const ecs = [];
    let offset = 0;
    for (let i = 0; i < g1b; i++) {
      const blk = codewords.slice(offset, offset + g1d);
      blocks.push(blk);
      ecs.push(rsEncode(blk, ecLen));
      offset += g1d;
    }
    for (let i = 0; i < g2b; i++) {
      const blk = codewords.slice(offset, offset + g2d);
      blocks.push(blk);
      ecs.push(rsEncode(blk, ecLen));
      offset += g2d;
    }

    const finalBytes = [];
    const maxD = Math.max(g1d, g2d);
    for (let i = 0; i < maxD; i++) {
      for (const b of blocks) if (i < b.length) finalBytes.push(b[i]);
    }
    for (let i = 0; i < ecLen; i++) {
      for (const e of ecs) finalBytes.push(e[i]);
    }
    return { ver, finalBytes };
  }

  function buildMatrix(ver, finalBytes) {
    const size = 17 + 4 * ver;
    const mod = Array.from({ length: size }, () => new Int8Array(size).fill(-1));
    const func = Array.from({ length: size }, () => new Uint8Array(size));

    const setFunc = (r, c, v) => {
      if (r >= 0 && r < size && c >= 0 && c < size) {
        mod[r][c] = v ? 1 : 0;
        func[r][c] = 1;
      }
    };
    const drawFinder = (r0, c0) => {
      for (let dr = -1; dr <= 7; dr++) {
        for (let dc = -1; dc <= 7; dc++) {
          const r = r0 + dr, c = c0 + dc;
          if (r < 0 || r >= size || c < 0 || c >= size) continue;
          const in7 = dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6;
          const dark = in7 && (dr === 0 || dr === 6 || dc === 0 || dc === 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4));
          setFunc(r, c, dark);
        }
      }
    };
    drawFinder(0, 0);
    drawFinder(0, size - 7);
    drawFinder(size - 7, 0);

    const centers = ALIGN[ver];
    for (const cr of centers) {
      for (const cc of centers) {
        if ((cr === 6 && cc === 6) || (cr === 6 && cc === size - 7) || (cr === size - 7 && cc === 6)) continue;
        for (let dr = -2; dr <= 2; dr++) {
          for (let dc = -2; dc <= 2; dc++) {
            setFunc(cr + dr, cc + dc, Math.max(Math.abs(dr), Math.abs(dc)) !== 1);
          }
        }
      }
    }

    for (let i = 8; i < size - 8; i++) {
      setFunc(6, i, i % 2 === 0);
      setFunc(i, 6, i % 2 === 0);
    }
    setFunc(size - 8, 8, true);

    for (let i = 0; i < 9; i++) {
      if (i !== 6) {
        setFunc(8, i, false);
        setFunc(i, 8, false);
      }
    }
    for (let i = 0; i < 8; i++) {
      setFunc(8, size - 1 - i, false);
      if (i < 7) setFunc(size - 1 - i, 8, false);
    }

    if (ver >= 7) {
      const vb = bchVersion(ver);
      for (let i = 0; i < 18; i++) {
        const bit = (vb >> i) & 1;
        const a = Math.floor(i / 3), b = i % 3;
        setFunc(size - 11 + b, a, bit);
        setFunc(a, size - 11 + b, bit);
      }
    }

    let bitIdx = 0;
    const totalBits = finalBytes.length * 8;
    let dir = -1;
    for (let right = size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      for (let step = 0; step < size; step++) {
        const r = dir === -1 ? (size - 1 - step) : step;
        for (const c of [right, right - 1]) {
          if (!func[r][c]) {
            let bit = 0;
            if (bitIdx < totalBits) {
              bit = (finalBytes[bitIdx >> 3] >> (7 - (bitIdx & 7))) & 1;
              bitIdx++;
            }
            mod[r][c] = bit;
          }
        }
      }
      dir = -dir;
    }

    const maskPred = [
      (r, c) => (r + c) % 2 === 0,
      (r, c) => r % 2 === 0,
      (r, c) => c % 3 === 0,
      (r, c) => (r + c) % 3 === 0,
      (r, c) => (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0,
      (r, c) => ((r * c) % 2 + (r * c) % 3) === 0,
      (r, c) => (((r * c) % 2 + (r * c) % 3) % 2) === 0,
      (r, c) => (((r + c) % 2 + (r * c) % 3) % 2) === 0,
    ];

    const applyMaskAndFormat = (mIdx) => {
      const grid = mod.map(row => Int8Array.from(row));
      const pred = maskPred[mIdx];
      for (let r = 0; r < size; r++) {
        for (let c = 0; c < size; c++) {
          if (!func[r][c] && pred(r, c)) grid[r][c] ^= 1;
        }
      }
      const fmt = bchFormat(mIdx);
      for (let i = 0; i <= 5; i++) grid[i][8] = (fmt >> i) & 1;
      grid[7][8] = (fmt >> 6) & 1;
      grid[8][8] = (fmt >> 7) & 1;
      grid[8][7] = (fmt >> 8) & 1;
      for (let i = 9; i <= 14; i++) grid[8][14 - i] = (fmt >> i) & 1;
      for (let i = 0; i <= 7; i++) grid[8][size - 1 - i] = (fmt >> i) & 1;
      for (let i = 8; i <= 14; i++) grid[size - 15 + i][8] = (fmt >> i) & 1;
      return grid;
    };

    const penalty = (g) => {
      let score = 0;
      for (let r = 0; r < size; r++) {
        let run = 1;
        for (let c = 1; c < size; c++) {
          if (g[r][c] === g[r][c - 1]) run++;
          else { if (run >= 5) score += 3 + (run - 5); run = 1; }
        }
        if (run >= 5) score += 3 + (run - 5);
      }
      for (let c = 0; c < size; c++) {
        let run = 1;
        for (let r = 1; r < size; r++) {
          if (g[r][c] === g[r - 1][c]) run++;
          else { if (run >= 5) score += 3 + (run - 5); run = 1; }
        }
        if (run >= 5) score += 3 + (run - 5);
      }
      for (let r = 0; r < size - 1; r++) {
        for (let c = 0; c < size - 1; c++) {
          const s = g[r][c] + g[r][c + 1] + g[r + 1][c] + g[r + 1][c + 1];
          if (s === 0 || s === 4) score += 3;
        }
      }
      let dark = 0;
      for (let r = 0; r < size; r++) for (let c = 0; c < size; c++) if (g[r][c]) dark++;
      const pct = Math.abs((dark * 100) / (size * size) - 50);
      score += Math.floor(pct / 5) * 10;
      return score;
    };

    let bestGrid = null;
    let bestScore = Infinity;
    for (let m = 0; m < 8; m++) {
      const g = applyMaskAndFormat(m);
      const sc = penalty(g);
      if (sc < bestScore) { bestScore = sc; bestGrid = g; }
    }
    return bestGrid;
  }

  function toSVG(text) {
    const enc = encodeBytes(text);
    if (!enc) return '<svg viewBox="0 0 21 21" xmlns="http://www.w3.org/2000/svg"><rect width="21" height="21" fill="#fff"/></svg>';
    const grid = buildMatrix(enc.ver, enc.finalBytes);
    const n = grid.length;
    const q = 4;
    const dim = n + q * 2;
    let d = '';
    for (let r = 0; r < n; r++) {
      for (let c = 0; c < n; c++) {
        if (grid[r][c]) d += `M${c + q},${r + q}h1v1h-1z`;
      }
    }
    return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${dim} ${dim}" role="img" aria-label="QR Code"><rect width="${dim}" height="${dim}" fill="#ffffff"/><path d="${d}" fill="#000000"/></svg>`;
  }

  return { toSVG };
})();

// ==================== 常量与前端状态 ====================
const SCENARIOS = [
  { value: 'by-energy', label: 'by-energy（按电量自然停）' },
  { value: 'by-time', label: 'by-time（按时长自然停）' },
  { value: 'stop-on-command', label: 'stop-on-command（仅平台停机）' },
  { value: 'reject-start', label: 'reject-start（拒绝远程启动）' },
  { value: 'fault', label: 'fault（起充后注入故障）' },
  { value: 'silent', label: 'silent（注册校时后静默）' },
  { value: 'reconnect', label: 'reconnect（周期主动重连）' },
];

const DEFAULT_CONFIG_TABLE = () => ({
  RunMode: 0,
  LocalCoinTime: 60,
  LocalCardTime: 60,
  CardAmountCents: 100,
  CardRefund: 0,
  TierWatts: [100, 200, 300, 400, 500],
  TierRatioPercent: [100, 100, 100, 100, 100],
  StopWhenFull: 0,
  FloatDeciWatts: 50,
  FloatSeconds: 1800,
  RemoveSeconds: 300,
  TemperatureGuard: 80,
});

function defaultGatewayAddr() {
  if (location.port === '9190') return '127.0.0.1:9100';
  return 'gateway:9100';
}

function defaultH5Base() {
  try {
    const saved = localStorage.getItem('wh_sim_h5_base');
    if (saved) return saved;
  } catch {}
  if (location.port === '9190') {
    return `${location.protocol}//${location.hostname}:5174`;
  }
  return `${location.origin}/h5`;
}

let h5BaseUrl = defaultH5Base();
let fleetList = { items: [], stats: { total: 0, running: 0, online: 0, charging_ports: 0 } };
let selectedId = null;
let selectedDetail = null;
let activeTab = 'ports';
let filterMode = 'all';
let showFrames = true;
let logKeyword = '';
let detailTimer = null;
let sseSource = null;

function buildScanUrl(boardId, portNo) {
  const base = (h5BaseUrl || defaultH5Base()).replace(/\/+$/, '');
  const code = portNo ? `${boardId}-${portNo}` : boardId;
  return `${base}/scan-result?code=${encodeURIComponent(code)}`;
}

async function api(path, options = {}) {
  const resp = await fetch('./api' + path, {
    headers: { 'Content-Type': 'application/json', ...(options.headers || {}) },
    ...options,
  });
  let body = null;
  try {
    body = await resp.json();
  } catch {
    body = null;
  }
  if (!resp.ok) {
    throw new Error((body && body.error) || `请求失败 (${resp.status})`);
  }
  return body;
}

function toast(msg, type = 'info') {
  const wrap = document.getElementById('toastWrap');
  const el = document.createElement('div');
  const cls = type === 'error' ? 'toast-error' : type === 'success' ? 'toast-success' : '';
  el.className = `toast ${cls}`;
  el.textContent = msg;
  wrap.appendChild(el);
  setTimeout(() => el.remove(), 2600);
}

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, m => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[m]));
}

function simStatusInfo(item) {
  if (!item.running) return { key: 'stopped', label: '已停止', dot: 'dot-muted', badge: '' };
  if (item.online) return { key: 'online', label: '在线', dot: 'dot-success pulse-dot', badge: 'badge-success' };
  return { key: 'reconnecting', label: '重连中', dot: 'dot-warning pulse-dot', badge: 'badge-warning' };
}

function isEditingDetailForm() {
  if (activeTab === 'config' || activeTab === 'settings') return true;
  const active = document.activeElement;
  if (!active) return false;
  const pane = document.getElementById('detailPane');
  if (!pane || !pane.contains(active)) return false;
  return active.tagName === 'INPUT' || active.tagName === 'SELECT' || active.tagName === 'TEXTAREA';
}

// ==================== SSE 与数据刷新 ====================
function connectSSE() {
  if (sseSource) sseSource.close();
  setSSEStatus('connecting');
  sseSource = new EventSource('./api/events');
  sseSource.addEventListener('update', (ev) => {
    setSSEStatus('connected');
    try {
      const nextList = JSON.parse(ev.data);
      applyFleetList(nextList);
    } catch {}
  });
  sseSource.onopen = () => setSSEStatus('connected');
  sseSource.onerror = () => setSSEStatus('reconnecting');
}

function setSSEStatus(state) {
  const dot = document.getElementById('sseDot');
  const text = document.getElementById('sseText');
  if (!dot || !text) return;
  if (state === 'connected') {
    dot.className = 'status-dot dot-success pulse-dot';
    text.textContent = 'SSE 实时同步';
  } else if (state === 'reconnecting') {
    dot.className = 'status-dot dot-warning pulse-dot';
    text.textContent = 'SSE 重连中...';
  } else {
    dot.className = 'status-dot dot-warning pulse-dot';
    text.textContent = '连接中...';
  }
}

function applyFleetList(nextList) {
  fleetList = nextList || { items: [], stats: { total: 0, running: 0, online: 0, charging_ports: 0 } };
  const items = fleetList.items || [];
  if (selectedId && !items.some(i => i.id === selectedId)) {
    selectedId = items[0]?.id || null;
    selectedDetail = null;
  } else if (!selectedId && items.length > 0) {
    selectedId = items[0].id;
  }
  renderSidebar();
  if (selectedId) {
    scheduleDetailRefresh(false);
  } else {
    renderDetail();
  }
}

function scheduleDetailRefresh(immediate = false) {
  if (!selectedId) return;
  if (immediate) {
    refreshSelectedDetail(true);
    return;
  }
  if (detailTimer) return;
  detailTimer = setTimeout(() => {
    detailTimer = null;
    refreshSelectedDetail(false);
  }, 80);
}

async function refreshSelectedDetail(forceRender = false) {
  if (!selectedId) {
    selectedDetail = null;
    renderDetail();
    return;
  }
  try {
    const detail = await api(`/simulators/${encodeURIComponent(selectedId)}?include_frames=${showFrames ? 1 : 0}`);
    if (detail.id !== selectedId) return;
    selectedDetail = detail;
    if (forceRender || !isEditingDetailForm()) {
      renderDetail();
    }
  } catch (err) {
    if (String(err.message).includes('不存在')) {
      selectedDetail = null;
      renderDetail();
    }
  }
}

async function reloadList() {
  const list = await api('/simulators');
  applyFleetList(list);
}

// ==================== 左侧栏与统计渲染 ====================
function renderFleetStats() {
  const s = fleetList.stats || { total: 0, running: 0, online: 0, charging_ports: 0 };
  document.getElementById('fleetStats').innerHTML = `
    <span>设备 <strong style="color:var(--fg)">${s.total}</strong></span>
    <span>运行中 <strong style="color:var(--fg)">${s.running}</strong></span>
    <span>在线 <strong style="color:var(--success)">${s.online}</strong></span>
    <span>充电中端口 <strong style="color:var(--primary)">${s.charging_ports}</strong></span>
  `;
}

function renderFilterPills() {
  const items = fleetList.items || [];
  const counts = {
    all: items.length,
    online: items.filter(s => s.running && s.online).length,
    reconnecting: items.filter(s => s.running && !s.online).length,
    stopped: items.filter(s => !s.running).length,
  };
  const defs = [
    { k: 'all', label: `全部 ${counts.all}` },
    { k: 'online', label: `在线 ${counts.online}` },
    { k: 'reconnecting', label: `离线 ${counts.reconnecting}` },
    { k: 'stopped', label: `已停止 ${counts.stopped}` },
  ];
  document.getElementById('filterPills').innerHTML = defs.map(d =>
    `<button type="button" class="filter-pill ${filterMode === d.k ? 'active' : ''}" onclick="setFilter('${d.k}')">${d.label}</button>`
  ).join('');
}

function setFilter(mode) {
  filterMode = mode;
  renderSidebar();
}

function renderSidebar() {
  renderFleetStats();
  renderFilterPills();
  const items = fleetList.items || [];
  const q = (document.getElementById('searchInput').value || '').trim().toLowerCase();
  const filtered = items.filter(sim => {
    const st = simStatusInfo(sim).key;
    if (filterMode !== 'all' && st !== filterMode) return false;
    if (!q) return true;
    return sim.name.toLowerCase().includes(q) ||
      sim.board_id.includes(q) ||
      sim.gateway.toLowerCase().includes(q);
  });

  const container = document.getElementById('deviceList');
  if (items.length === 0) {
    container.innerHTML = `
      <div class="empty-guide">
        <div style="font-size:12px;font-weight:600;">暂无模拟器实例</div>
        <div style="font-size:12px;color:var(--muted);">
          进程启动默认不预置设备。可一键导入双设备联调预设，或按需创建单台 / 批量模拟器。
        </div>
        <button type="button" class="btn btn-primary" onclick="openPresetModal()">一键导入双设备预设</button>
        <button type="button" class="btn btn-secondary" onclick="openCreateModal()">+ 新建单台模拟器</button>
        <button type="button" class="btn btn-ghost" onclick="openBatchModal()">批量创建 N 台</button>
      </div>
    `;
    return;
  }

  if (filtered.length === 0) {
    container.innerHTML = '<div style="padding:16px;text-align:center;font-size:12px;color:var(--muted);">无匹配模拟器</div>';
    return;
  }

  container.innerHTML = filtered.map(sim => {
    const st = simStatusInfo(sim);
    const isSel = sim.id === selectedId;
    return `
      <div class="sim-card ${isSel ? 'selected' : ''}" onclick="selectSim('${esc(sim.id)}')">
        <div class="sim-card-top">
          <div style="min-width:0;">
            <div class="sim-card-name-row">
              <span class="status-dot ${st.dot}"></span>
              <span class="sim-card-name">${esc(sim.name)}</span>
            </div>
            <div class="sim-card-board mono tabular">${esc(sim.board_id)}</div>
          </div>
          <span class="badge ${st.badge}">${st.label}</span>
        </div>

        <div class="sim-card-mid">
          <span class="mono" style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${esc(sim.gateway)}</span>
          <span class="tabular" style="flex-shrink:0;">
            ${sim.active_charging_count > 0 ? `<strong style="color:var(--primary);">${sim.active_charging_count}/${sim.ports} 充电</strong>` : `${sim.ports} 端口`}
            ${sim.fault_port_count > 0 ? ` · <span style="color:var(--error);">${sim.fault_port_count} 故障</span>` : ''}
          </span>
        </div>

        <div class="sim-card-foot" onclick="event.stopPropagation()">
          <span class="badge mono">${esc(sim.scenario)}</span>
          <div style="display:flex;gap:4px;">
            <button type="button" class="btn btn-xs btn-secondary" onclick="toggleRun('${esc(sim.id)}', ${sim.running})">${sim.running ? '停止' : '启动'}</button>
            <button type="button" class="btn btn-xs" onclick="cloneSim('${esc(sim.id)}')" title="复制模拟器">复制</button>
            <button type="button" class="btn btn-xs btn-danger-soft" onclick="deleteSim('${esc(sim.id)}')" title="删除模拟器">删</button>
          </div>
        </div>
      </div>
    `;
  }).join('');
}

function selectSim(id) {
  selectedId = id;
  selectedDetail = null;
  renderSidebar();
  refreshSelectedDetail(true);
}

function setTab(tab) {
  activeTab = tab;
  if (tab === 'logs') {
    refreshSelectedDetail(true);
    return;
  }
  renderDetail();
}

// ==================== 右侧主操作台渲染 ====================
function renderDetail() {
  const main = document.getElementById('detailPane');
  const sim = selectedDetail;

  if (!sim) {
    main.innerHTML = `
      <div style="min-height:100%;display:flex;align-items:center;justify-content:center;padding:24px;">
        <div class="panel" style="max-width:440px;text-align:center;display:flex;flex-direction:column;gap:12px;">
          <div style="font-size:28px;">🔌</div>
          <h2 style="margin:0;font-size:16px;font-weight:600;">选择一个模拟器或新建设备开始联调</h2>
          <p style="margin:0;font-size:12px;color:var(--muted);">
            单进程同时管理 N 台 DC589 模拟器：每台拥有独立 TCP 连接、端口计量、传感器、主板五档参数表、端口二维码与协议帧日志。
          </p>
          <div style="display:flex;flex-wrap:wrap;justify-content:center;gap:8px;padding-top:4px;">
            <button type="button" class="btn btn-primary" onclick="openPresetModal()">导入双设备预设</button>
            <button type="button" class="btn btn-secondary" onclick="openCreateModal()">+ 新建单台</button>
            <button type="button" class="btn btn-ghost" onclick="openBatchModal()">批量创建 N 台</button>
          </div>
        </div>
      </div>
    `;
    return;
  }

  const s = sim.state;
  const cfg = sim.config;
  const summaryLike = { running: sim.running, online: s.online };
  const st = simStatusInfo(summaryLike);

  const tabs = [
    { k: 'ports', label: `端口控制与二维码 (${cfg.ports})` },
    { k: 'cards', label: `刷卡与本地启动 (${Object.keys(s.cards || {}).length})` },
    { k: 'config', label: '主板参数表' },
    { k: 'settings', label: '模拟器设置' },
    { k: 'logs', label: `实时日志与协议帧 (${(sim.logs || []).length})` },
  ];

  main.innerHTML = `
    <div class="detail-wrap">
      <section class="panel">
        <div class="master-head">
          <div style="min-width:0;">
            <div class="master-title-row">
              <span class="status-dot dot-lg ${st.dot}"></span>
              <h2 class="master-title">${esc(sim.name)}</h2>
              <span class="badge mono">${esc(cfg.protocol.toUpperCase())}</span>
              <span class="badge badge-pill ${st.badge}">${st.label}</span>
              ${s.registered ? '<span class="badge badge-success">已注册 A1</span>' : ''}
              ${s.time_synced ? '<span class="badge badge-success">已校时 A9</span>' : ''}
              ${s.heartbeat_confirmed ? '<span class="badge badge-success">心跳确认 A5</span>' : ''}
            </div>
            <div class="master-meta mono tabular">
              <span>板号: <strong style="color:var(--fg)">${esc(cfg.board_id)}</strong></span>
              <span>网关: <strong style="color:var(--fg)">${esc(cfg.gateway)}</strong></span>
              <span>场景: <strong style="color:var(--fg)">${esc(s.scenario || cfg.scenario)}</strong></span>
              <span>心跳: <strong style="color:var(--fg)">${s.heartbeat_seconds}s</strong></span>
              ${s.last_error ? `<span style="color:var(--warning);font-family:inherit;">提示: ${esc(s.last_error)}</span>` : ''}
            </div>
          </div>

          <div style="display:flex;flex-wrap:wrap;gap:6px;">
            <button type="button" class="btn btn-secondary" onclick="openQrModal(0)">整机二维码</button>
            <button type="button" class="btn ${sim.running ? 'btn-danger-soft' : 'btn-primary'}" onclick="toggleRun('${esc(sim.id)}', ${sim.running})">
              ${sim.running ? '停止设备' : '启动设备'}
            </button>
            <button type="button" class="btn btn-secondary" onclick="sendProtoCmd('heartbeat')">发送心跳</button>
            <button type="button" class="btn btn-secondary" onclick="sendProtoCmd('request-time')">请求校时</button>
            <button type="button" class="btn btn-secondary" onclick="sendProtoCmd('request-config')">同步参数 C7</button>
            <button type="button" class="btn btn-ghost" onclick="sendProtoCmd('disconnect')">断线重连</button>
            <button type="button" class="btn btn-warn-soft" onclick="sendProtoCmd('restart')">复位设备</button>
          </div>
        </div>

        <div class="sensor-bar">
          <div class="sensor-controls">
            <label class="sensor-field">
              <span class="field-label">电压(V)</span>
              <input id="sensorVolt" type="number" min="0" max="65535" value="${s.voltage_v}" class="input input-inline mono tabular" />
              <button type="button" class="btn btn-sm btn-secondary" onclick="applySensor('voltage')">设</button>
            </label>
            <label class="sensor-field">
              <span class="field-label">温度(°C)</span>
              <input id="sensorTemp" type="number" min="-50" max="205" value="${s.temperature_c}" class="input input-short mono tabular" />
              <button type="button" class="btn btn-sm btn-secondary" onclick="applySensor('temperature')">设</button>
              <span class="field-label">保护 ${s.temperature_guard === 255 ? '关闭' : s.temperature_guard + '°C'}</span>
            </label>
            <div class="sensor-field">
              <span class="field-label">烟感</span>
              <button type="button" class="btn btn-sm ${s.smoke ? 'btn-danger-soft' : ''}" onclick="toggleSmoke()">
                ${s.smoke ? '🔥 报警中（点击解除）' : '正常（点击触发）'}
              </button>
            </div>
          </div>

          <div class="pending-pills tabular">
            <span class="field-label">待确认报告:</span>
            <span class="badge mono">B4 ${s.pending_starts}</span>
            <span class="badge mono">BB ${s.pending_ends}</span>
            <span class="badge mono ${s.pending_faults > 0 ? 'badge-warning' : ''}">C0 ${s.pending_faults}</span>
          </div>
        </div>
      </section>

      <nav class="tab-nav thin-scroll">
        ${tabs.map(t => `
          <button type="button" class="tab-btn ${activeTab === t.k ? 'active' : ''}" onclick="setTab('${t.k}')">${t.label}</button>
        `).join('')}
      </nav>

      <div id="tabBody">${renderTabContent(sim)}</div>
    </div>
  `;
}

function renderTabContent(sim) {
  if (activeTab === 'ports') return renderPortsTab(sim);
  if (activeTab === 'cards') return renderCardsTab(sim);
  if (activeTab === 'config') return renderConfigTab(sim);
  if (activeTab === 'settings') return renderSettingsTab(sim);
  return renderLogsTab(sim);
}

function setH5Base(val) {
  h5BaseUrl = (val || '').trim() || defaultH5Base();
  try { localStorage.setItem('wh_sim_h5_base', h5BaseUrl); } catch {}
  renderDetail();
  toast('已更新扫码落地 H5 基址', 'success');
}

function renderPortsTab(sim) {
  const s = sim.state;
  const ports = s.ports || {};
  const portNums = Object.keys(ports).map(Number).sort((a, b) => a - b);
  const chargingList = s.charging || [];

  return `
    <div style="display:flex;flex-direction:column;gap:12px;">
      <div class="h5-bar">
        <div class="h5-bar-left">
          <span style="font-weight:600;">扫码落地页 H5 基址:</span>
          <input id="h5BaseInput" type="text" value="${esc(h5BaseUrl)}" onchange="setH5Base(this.value)" class="input h5-input mono" />
          <button type="button" class="btn btn-sm btn-secondary" onclick="setH5Base(document.getElementById('h5BaseInput').value)">应用</button>
        </div>
        <div style="display:flex;flex-wrap:wrap;align-items:center;gap:6px;">
          <span class="field-label">预设:</span>
          <button type="button" class="btn btn-sm" onclick="setH5Base(location.origin + '/h5')">同域 /h5</button>
          <button type="button" class="btn btn-sm" onclick="setH5Base(location.protocol + '//' + location.hostname + ':5174')">本地开发 :5174</button>
        </div>
      </div>

      <div class="ports-grid">
        ${portNums.map(pNum => {
          const p = ports[pNum];
          const active = chargingList.find(c => c.port === pNum);
          const effW = (p.connected && p.fault === 0 ? p.power_deciwatts : 0) / 10;
          const portCode = `${sim.config.board_id}-${pNum}`;
          const scanUrl = buildScanUrl(sim.config.board_id, pNum);
          const qrSvg = QR.toSVG(scanUrl);

          const statusTag = p.fault !== 0
            ? `<span class="badge badge-error">故障 ${p.fault}</span>`
            : active
              ? `<span class="badge badge-primary">⚡ 充电中 · ${effW.toFixed(1)} W</span>`
              : '<span class="badge">空闲</span>';

          let orderHtml = '';
          if (active) {
            const totalWh = (active.charged_wh || 0) + (active.remaining_wh || 0);
            const totalSec = (active.charged_seconds || 0) + (active.remaining_seconds || 0);
            const pct = totalWh > 0
              ? Math.min(100, Math.round((active.charged_wh / totalWh) * 100))
              : (totalSec > 0 ? Math.min(100, Math.round((active.charged_seconds / totalSec) * 100)) : 0);
            orderHtml = `
              <div class="order-card tabular">
                <div class="order-head">
                  <div style="display:flex;align-items:center;gap:6px;min-width:0;">
                    <span class="field-label" style="flex-shrink:0;">订单号</span>
                    <span class="mono" style="font-weight:600;user-select:all;word-break:break-all;">${esc(active.order_no)}</span>
                  </div>
                  <span class="badge mono">${active.band} 档 · M${active.mode}</span>
                </div>
                <div class="order-metrics">
                  <div>
                    <div class="field-label" style="white-space:nowrap;">已充 / 剩余时长</div>
                    <div class="mono" style="font-weight:600;margin-top:2px;">${Math.floor(active.charged_seconds / 60)}m${active.charged_seconds % 60}s / ${Math.floor(active.remaining_seconds / 60)}m</div>
                  </div>
                  <div>
                    <div class="field-label" style="white-space:nowrap;">已充 / 剩余电量</div>
                    <div class="mono" style="font-weight:600;margin-top:2px;">${active.charged_wh} / ${active.remaining_wh} Wh</div>
                  </div>
                </div>
                ${(totalWh > 0 || totalSec > 0) ? `
                  <div class="progress-track" title="充电进度 ${pct}%">
                    <div class="progress-fill" style="width:${pct}%"></div>
                  </div>
                ` : ''}
              </div>
            `;
          }

          return `
            <div class="port-card">
              <div class="port-card-head">
                <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap;">
                  <strong style="font-size:14px;">端口 #${pNum}</strong>
                  ${statusTag}
                  <span class="badge ${p.connected ? 'badge-success' : 'badge-warning'}" style="background:transparent;">
                    ${p.connected ? '已插枪' : '已拔出'}
                  </span>
                </div>
                <div style="display:flex;gap:6px;">
                  <button type="button" class="btn btn-sm btn-secondary" onclick="dispatchPortPlug(${pNum}, ${!p.connected})">
                    ${p.connected ? '拔出' : '插入'}
                  </button>
                  ${active
                    ? ''
                    : `<button type="button" class="btn btn-sm btn-primary-soft" onclick="quickLocalStart(${pNum})">本地启动</button>`
                  }
                </div>
              </div>

              <!-- 端口二维码与直达链接卡 -->
              <div class="qr-card">
                <button type="button" class="qr-thumb-btn qr-box" onclick="openQrModal(${pNum})" title="点击放大端口二维码">
                  ${qrSvg}
                </button>
                <div class="qr-info">
                  <div>
                    <span class="field-label">端口码: </span>
                    <code class="mono" style="font-weight:600;">${esc(portCode)}</code>
                  </div>
                  <div class="qr-url mono" title="${esc(scanUrl)}">${esc(scanUrl)}</div>
                  <div class="qr-actions">
                    <button type="button" class="btn btn-xs btn-secondary" onclick="openQrModal(${pNum})">放大扫码</button>
                    <button type="button" class="btn btn-xs" onclick="copyText('${esc(scanUrl)}')">复制链接</button>
                    <a href="${esc(scanUrl)}" target="_blank" rel="noopener" class="btn btn-xs btn-primary-soft">打开页面 ↗</a>
                  </div>
                </div>
              </div>

              ${orderHtml}

              <!-- 功率调节（单行） -->
              <div style="display:flex;flex-direction:column;gap:6px;font-size:12px;">
                <div class="field-label">设定功率（0.1W 单位，当前 ${(p.power_deciwatts / 10).toFixed(1)} W）</div>
                <div class="power-row">
                  ${[0, 500, 1500, 3500, 10000].map(dw => `
                    <button type="button" class="chip-btn mono ${p.power_deciwatts === dw ? 'active-primary' : ''}" onclick="setPortPower(${pNum}, ${dw})">${dw / 10}W</button>
                  `).join('')}
                  <div class="power-custom">
                    <input id="pwr_${pNum}" type="number" min="0" max="65535" value="${p.power_deciwatts}" class="input input-inline mono" />
                    <button type="button" class="btn btn-sm btn-secondary" onclick="setPortPower(${pNum}, Number(document.getElementById('pwr_${pNum}').value))">应用</button>
                  </div>
                </div>
              </div>

              <!-- 端口状态（独立一行按钮组） -->
              <div style="display:flex;flex-wrap:wrap;align-items:center;gap:6px;font-size:12px;padding-top:2px;">
                <span class="field-label">端口状态:</span>
                ${[
                  { code: 0, label: '正常 (0)' },
                  { code: 3, label: '故障 (3)' },
                  { code: 4, label: '故障 (4)' },
                ].map(opt => {
                  const activeCls = p.fault === opt.code ? (opt.code === 0 ? 'active-success' : 'active-error') : '';
                  return `<button type="button" class="chip-btn ${activeCls}" onclick="setPortFault(${pNum}, ${opt.code})">${opt.label}</button>`;
                }).join('')}
              </div>

              <!-- 贴卡与刷卡 -->
              <div class="port-card-foot">
                <span class="field-label">贴卡:</span>
                ${p.present_card
                  ? `<span class="badge mono">#${p.present_card}</span>
                     <button type="button" class="btn btn-sm" onclick="removeCard(${pNum})">移卡</button>`
                  : `<input id="card_${pNum}" type="number" min="1" value="17564161" class="input mono" style="width:116px;padding:4px 8px;" placeholder="卡号" />
                     <button type="button" class="btn btn-sm btn-secondary" onclick="swipeCard(${pNum})">刷卡 B6</button>`
                }
              </div>
            </div>
          `;
        }).join('')}
      </div>
    </div>
  `;
}

function renderCardsTab(sim) {
  const s = sim.state;
  const cards = Object.entries(s.cards || {});
  const portNums = Object.keys(s.ports || {}).map(Number).sort((a, b) => a - b);

  return `
    <div class="grid-2">
      <div class="panel" style="display:flex;flex-direction:column;gap:12px;">
        <h3 style="margin:0;font-size:14px;font-weight:600;">本地启动（上报 B4）</h3>
        <div class="grid-2">
          <label class="field">
            <span class="field-label">端口号</span>
            <select id="lsPort" class="select">
              ${portNums.map(n => `<option value="${n}">端口 ${n}</option>`).join('')}
            </select>
          </label>
          <label class="field">
            <span class="field-label">消费类型 (consumer)</span>
            <select id="lsConsumer" class="select">
              <option value="0">0 · 投币</option>
              <option value="1">1 · 离线刷卡</option>
              <option value="4">4 · 免费按键</option>
            </select>
          </label>
          <label class="field">
            <span class="field-label">卡号（离线卡时必填）</span>
            <input id="lsCard" type="number" value="0" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">额度（0 = 用主板默认）</span>
            <input id="lsQty" type="number" value="0" class="input mono" />
          </label>
        </div>
        <div>
          <button type="button" class="btn btn-primary" onclick="submitLocalStart()">触发本地启动</button>
        </div>
      </div>

      <div class="panel" style="display:flex;flex-direction:column;gap:12px;">
        <h3 style="margin:0;font-size:14px;font-weight:600;">卡余额查询（D0）与平台应答缓存</h3>
        <div style="display:flex;gap:8px;">
          <input id="balCard" type="number" value="17564161" class="input mono" placeholder="输入 32 位卡号" />
          <button type="button" class="btn btn-secondary" onclick="queryBalance()">查询余额 D0</button>
        </div>
        <div class="table-wrap">
          <table class="table">
            <thead>
              <tr>
                <th>卡号</th>
                <th>有效</th>
                <th>余额 (元)</th>
                <th>刷卡状态</th>
              </tr>
            </thead>
            <tbody class="mono tabular">
              ${cards.length === 0
                ? '<tr><td colspan="4" style="text-align:center;color:var(--muted);padding:16px 0;font-family:inherit;">暂无平台 BD/D1 卡片应答缓存</td></tr>'
                : cards.map(([cid, info]) => `
                  <tr>
                    <td>${esc(cid)}</td>
                    <td>${info.valid ? '<span style="color:var(--success)">有效</span>' : '<span style="color:var(--error)">无效</span>'}</td>
                    <td>${(info.balance_tenths / 10).toFixed(1)}</td>
                    <td>${info.denied ? '<span style="color:var(--error)">已拒绝 BD</span>' : '正常'}</td>
                  </tr>
                `).join('')
              }
            </tbody>
          </table>
        </div>
      </div>
    </div>
  `;
}

function renderConfigTab(sim) {
  const c = sim.state.config || DEFAULT_CONFIG_TABLE();
  return `
    <div class="panel" style="display:flex;flex-direction:column;gap:16px;">
      <div class="master-head">
        <div>
          <h3 style="margin:0;font-size:14px;font-weight:600;">DC589 主板五档参数表 & E0 移除功率</h3>
          <div style="font-size:12px;color:var(--muted);margin-top:2px;">修改后立即应用到设备本地参数表与当前检测规则（在线热更新）。</div>
        </div>
        <div style="display:flex;flex-wrap:wrap;gap:8px;">
          <button type="button" class="btn btn-secondary" onclick="sendProtoCmd('request-config')">向平台请求同步 (C7)</button>
          <button type="button" class="btn btn-ghost" onclick="resetConfigTable()">恢复出厂默认</button>
          <button type="button" class="btn btn-primary" onclick="saveConfigTable()">保存到设备</button>
        </div>
      </div>

      <div class="grid-4">
        <label class="field">
          <span class="field-label">运行模式 (RunMode 0..4)</span>
          <input id="cfg_RunMode" type="number" min="0" max="4" value="${c.RunMode}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">投币本地时长 (分)</span>
          <input id="cfg_LocalCoinTime" type="number" min="0" max="999" value="${c.LocalCoinTime}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">刷卡本地时长 (分)</span>
          <input id="cfg_LocalCardTime" type="number" min="0" max="999" value="${c.LocalCardTime}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">刷卡扣费 (分，10 的倍数)</span>
          <input id="cfg_CardAmountCents" type="number" step="10" min="0" max="2500" value="${c.CardAmountCents}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">刷卡退费 (0关 / 1开)</span>
          <input id="cfg_CardRefund" type="number" min="0" max="1" value="${c.CardRefund}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">充满自停 (0关 / 1开)</span>
          <input id="cfg_StopWhenFull" type="number" min="0" max="1" value="${c.StopWhenFull}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">浮充功率阈值 (0.1W)</span>
          <input id="cfg_FloatDeciWatts" type="number" min="0" max="9999" value="${c.FloatDeciWatts}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">浮充保持时长 (秒)</span>
          <input id="cfg_FloatSeconds" type="number" min="0" max="65535" value="${c.FloatSeconds}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">移除保持时长 (秒)</span>
          <input id="cfg_RemoveSeconds" type="number" min="0" max="65535" value="${c.RemoveSeconds}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">高温保护 (50-100 / 255关)</span>
          <input id="cfg_TemperatureGuard" type="number" min="50" max="255" value="${c.TemperatureGuard}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">E0 移除检测功率 (0.1W)</span>
          <input id="cfg_RemovePower" type="number" min="0" max="65534" value="${sim.state.remove_power_deciwatts}" class="input mono" />
        </label>
      </div>

      <div style="padding-top:12px;border-top:1px solid var(--card-border);display:flex;flex-direction:column;gap:8px;">
        <div style="font-size:12px;font-weight:500;color:var(--muted);">五档功率阈值 (W) 与计费比例 (%)</div>
        <div class="grid-5">
          ${[0, 1, 2, 3, 4].map(i => `
            <div class="tier-box">
              <div style="font-size:12px;font-weight:600;">${i + 1} 档</div>
              <input id="cfg_tw_${i}" type="number" min="0" max="999" value="${c.TierWatts[i]}" class="input mono" style="text-align:center;" placeholder="W" />
              <input id="cfg_tr_${i}" type="number" min="1" max="255" value="${c.TierRatioPercent[i]}" ${i === 0 ? 'disabled' : ''} class="input mono" style="text-align:center;" placeholder="%" />
            </div>
          `).join('')}
        </div>
      </div>
    </div>
  `;
}

function renderSettingsTab(sim) {
  const cfg = sim.config;
  return `
    <div class="panel" style="display:flex;flex-direction:column;gap:14px;">
      <div class="master-head">
        <div>
          <h3 style="margin:0;font-size:14px;font-weight:600;">单台模拟器参数设置</h3>
          <div style="font-size:12px;color:var(--muted);margin-top:2px;">
            运行期参数（场景、心跳、延迟、默认功率）<strong>在线热更新</strong>；连接/身份/端口数改动在运行中会<strong>自动重连生效</strong>。
          </div>
        </div>
        <button type="button" class="btn btn-primary" onclick="saveSimSettings()">保存参数</button>
      </div>

      <div class="grid-3">
        <label class="field">
          <span class="field-label">显示名称（热更新）</span>
          <input id="set_name" type="text" value="${esc(sim.name)}" class="input" />
        </label>
        <label class="field">
          <span class="field-label">设备协议</span>
          <select id="set_protocol" class="select">
            <option value="dc589" selected>dc589（二轮车直流/交流桩协议）</option>
          </select>
        </label>
        <div class="field">
          <div class="field-head">
            <span class="field-label">Gateway TCP 地址（改动自动重连）</span>
            <span style="display:flex;gap:8px;">
              <button type="button" class="link-btn" onclick="document.getElementById('set_gateway').value='gateway:9100'">容器内</button>
              <button type="button" class="link-btn" onclick="document.getElementById('set_gateway').value='127.0.0.1:9100'">本机</button>
            </span>
          </div>
          <input id="set_gateway" type="text" value="${esc(cfg.gateway)}" class="input mono" />
        </div>

        <label class="field">
          <span class="field-label">16 位设备板号（改动自动重连）</span>
          <input id="set_board_id" type="text" maxlength="16" value="${esc(cfg.board_id)}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">端口数量 1-20（改动自动重连）</span>
          <input id="set_ports" type="number" min="1" max="20" value="${cfg.ports}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">模拟场景（热更新）</span>
          <select id="set_scenario" class="select">
            ${SCENARIOS.map(sc => `<option value="${sc.value}" ${cfg.scenario === sc.value ? 'selected' : ''}>${sc.label}</option>`).join('')}
          </select>
        </label>

        <label class="field">
          <span class="field-label">默认充电功率 0.1W（热更新）</span>
          <input id="set_power" type="number" min="1" max="65535" value="${cfg.power_deciwatts}" class="input mono" />
        </label>
        <label class="field">
          <span class="field-label">初始心跳间隔秒数（热更新）</span>
          <input id="set_hb" type="number" min="1" max="65535" value="${cfg.heartbeat_seconds}" class="input mono" />
        </label>
        <div class="field">
          <span class="field-label">重连等待 / 故障触发秒数（热更新）</span>
          <div style="display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:8px;">
            <input id="set_reconn" type="number" min="1" max="65535" value="${cfg.reconnect_after_seconds}" class="input mono" title="重连等待秒数" />
            <input id="set_fault" type="number" min="1" max="65535" value="${cfg.fault_after_seconds}" class="input mono" title="故障延迟秒数" />
          </div>
        </div>
      </div>

      <label style="display:inline-flex;align-items:center;gap:8px;font-size:12px;color:var(--muted);cursor:pointer;">
        <input id="set_apply_ports" type="checkbox" style="accent-color:var(--primary);" />
        保存默认功率时，同步刷新该设备全部端口的当前功率
      </label>

      <details style="padding-top:12px;border-top:1px solid var(--card-border);">
        <summary style="font-size:12px;font-weight:500;color:var(--muted);cursor:pointer;user-select:none;">
          高级硬件身份参数（硬件版本 / 软件标识 / 模块号 / SIM / 信号，改动自动重连）
        </summary>
        <div class="grid-3" style="margin-top:12px;">
          <label class="field">
            <span class="field-label">硬件版本 (8 字节)</span>
            <input id="set_hw" type="text" value="${esc(cfg.hardware_version)}" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">软件标识 (8 字节)</span>
            <input id="set_swid" type="text" value="${esc(cfg.software_id)}" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">软件版本号 (0-65535)</span>
            <input id="set_swver" type="number" min="0" max="65535" value="${cfg.software_version}" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">通信模块号 (16 字符)</span>
            <input id="set_mod" type="text" value="${esc(cfg.module_id)}" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">SIM 卡号 (20 字符)</span>
            <input id="set_sim" type="text" value="${esc(cfg.sim)}" class="input mono" />
          </label>
          <label class="field">
            <span class="field-label">信号强度 (0-255)</span>
            <input id="set_sig" type="number" min="0" max="255" value="${cfg.signal}" class="input mono" />
          </label>
        </div>
      </details>
    </div>
  `;
}

function renderLogsTab(sim) {
  const kw = logKeyword.trim().toLowerCase();
  const filtered = (sim.logs || []).filter(l => {
    if (!showFrames && (l.kind === 'tx' || l.kind === 'rx')) return false;
    if (!kw) return true;
    return `${l.command || ''} ${l.summary || ''} ${l.hex || ''}`.toLowerCase().includes(kw);
  }).slice().reverse();

  return `
    <div class="panel" style="display:flex;flex-direction:column;gap:12px;">
      <div class="h5-bar" style="padding:0;border:none;background:transparent;">
        <div style="display:flex;flex-wrap:wrap;align-items:center;gap:12px;font-size:12px;">
          <label style="display:inline-flex;align-items:center;gap:6px;cursor:pointer;">
            <input type="checkbox" ${showFrames ? 'checked' : ''} onchange="toggleShowFrames(this.checked)" style="accent-color:var(--primary);" />
            <span>显示原始 DC589 收发帧（TX/RX HEX）</span>
          </label>
          <input type="text" value="${esc(logKeyword)}" oninput="logKeyword=this.value;renderDetail()" placeholder="过滤命令字 / 关键词..."
            class="input" style="width:200px;" />
        </div>
        <button type="button" class="btn btn-sm" onclick="clearLogs()">清空日志</button>
      </div>

      <div class="logs-list thin-scroll">
        ${filtered.length === 0
          ? '<div style="padding:28px 0;text-align:center;color:var(--muted);">暂无匹配日志</div>'
          : filtered.map(l => {
            const pillCls = l.kind === 'tx' ? 'badge-primary' : l.kind === 'rx' ? 'badge-success' : '';
            return `
              <div class="log-row">
                <div class="log-row-head">
                  <span class="mono tabular" style="color:var(--muted);">${esc(l.time)}</span>
                  <span class="badge mono ${pillCls}" style="text-transform:uppercase;">${esc(l.kind)}</span>
                  ${l.command ? `<strong>${esc(l.command)}</strong>` : ''}
                  <span>${esc(l.summary)}</span>
                </div>
                ${l.hex ? `<div class="log-hex">${esc(l.hex)}</div>` : ''}
              </div>
            `;
          }).join('')
        }
      </div>
    </div>
  `;
}

function toggleShowFrames(val) {
  showFrames = val;
  refreshSelectedDetail(true);
}

// ==================== 设备控制与批量动作 ====================
async function toggleRun(id, running) {
  try {
    const detail = await api(`/simulators/${encodeURIComponent(id)}/${running ? 'stop' : 'start'}`, { method: 'POST' });
    if (id === selectedId) selectedDetail = detail;
    toast(running ? `已停止 ${detail.name}` : `已启动 ${detail.name}`, running ? 'info' : 'success');
    await reloadList();
    renderDetail();
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function startAll() {
  try {
    const res = await api('/simulators/start-all', { method: 'POST' });
    toast(res.message, 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function stopAll() {
  try {
    const res = await api('/simulators/stop-all', { method: 'POST' });
    toast(res.message);
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function cloneSim(id) {
  try {
    const detail = await api(`/simulators/${encodeURIComponent(id)}/clone`, { method: 'POST' });
    selectedId = detail.id;
    selectedDetail = detail;
    toast(`已复制创建 ${detail.name}`, 'success');
    await reloadList();
    renderDetail();
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function deleteSim(id) {
  try {
    await api(`/simulators/${encodeURIComponent(id)}`, { method: 'DELETE' });
    if (selectedId === id) {
      selectedId = null;
      selectedDetail = null;
    }
    toast('已删除模拟器');
    await reloadList();
    if (selectedId) await refreshSelectedDetail(true);
    else renderDetail();
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function postEvent(payload, okMsg) {
  if (!selectedId) return;
  try {
    await api(`/simulators/${encodeURIComponent(selectedId)}/events`, {
      method: 'POST',
      body: JSON.stringify(payload),
    });
    if (okMsg) toast(okMsg, 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

function sendProtoCmd(type) {
  postEvent({ type }, `已执行指令：${type}`);
}

function applySensor(kind) {
  if (kind === 'voltage') {
    const v = Number(document.getElementById('sensorVolt').value);
    postEvent({ type: 'voltage', voltage_v: v }, `电压已设为 ${v} V`);
  } else {
    const t = Number(document.getElementById('sensorTemp').value);
    postEvent({ type: 'temperature', temperature_c: t }, `温度已设为 ${t} °C`);
  }
}

function toggleSmoke() {
  if (!selectedDetail) return;
  const next = selectedDetail.state.smoke ? 0 : 1;
  postEvent({ type: 'smoke', code: next }, next ? '已触发烟感报警' : '已解除烟感报警');
}

function dispatchPortPlug(port, connect) {
  postEvent({ type: connect ? 'plug' : 'unplug', port }, `端口 ${port} ${connect ? '已插入' : '已拔出'}`);
}

function setPortPower(port, dw) {
  postEvent({ type: 'power', port, power_deciwatts: dw }, `端口 ${port} 功率 ${(dw / 10).toFixed(1)} W`);
}

function setPortFault(port, code) {
  postEvent({ type: 'fault', port, code }, `端口 ${port} 状态已更新`);
}

function swipeCard(port) {
  const card = Number(document.getElementById('card_' + port).value);
  if (!card) { toast('卡号必须大于 0', 'error'); return; }
  postEvent({ type: 'card', port, card }, `端口 ${port} 已刷卡 #${card}`);
}

function removeCard(port) {
  postEvent({ type: 'remove-card', port }, `端口 ${port} 已移走卡片`);
}

function quickLocalStart(port) {
  postEvent({ type: 'local-start', port, consumer: 0, card: 0, quantity: 0 }, `端口 ${port} 本地启动成功`);
}

function submitLocalStart() {
  const port = Number(document.getElementById('lsPort').value);
  const consumer = Number(document.getElementById('lsConsumer').value);
  const card = Number(document.getElementById('lsCard').value);
  const quantity = Number(document.getElementById('lsQty').value);
  postEvent({ type: 'local-start', port, consumer, card, quantity }, `端口 ${port} 本地启动成功`);
}

function queryBalance() {
  const card = Number(document.getElementById('balCard').value);
  postEvent({ type: 'balance', card }, `已发送卡 #${card} 余额查询 D0`);
}

async function saveConfigTable() {
  if (!selectedId) return;
  const cfg = {
    RunMode: Number(document.getElementById('cfg_RunMode').value),
    LocalCoinTime: Number(document.getElementById('cfg_LocalCoinTime').value),
    LocalCardTime: Number(document.getElementById('cfg_LocalCardTime').value),
    CardAmountCents: Number(document.getElementById('cfg_CardAmountCents').value),
    CardRefund: Number(document.getElementById('cfg_CardRefund').value),
    TierWatts: [0, 1, 2, 3, 4].map(i => Number(document.getElementById('cfg_tw_' + i).value)),
    TierRatioPercent: [0, 1, 2, 3, 4].map(i => Number(document.getElementById('cfg_tr_' + i).value)),
    StopWhenFull: Number(document.getElementById('cfg_StopWhenFull').value),
    FloatDeciWatts: Number(document.getElementById('cfg_FloatDeciWatts').value),
    FloatSeconds: Number(document.getElementById('cfg_FloatSeconds').value),
    RemoveSeconds: Number(document.getElementById('cfg_RemoveSeconds').value),
    TemperatureGuard: Number(document.getElementById('cfg_TemperatureGuard').value),
  };
  const removePower = Number(document.getElementById('cfg_RemovePower').value);
  try {
    await api(`/simulators/${encodeURIComponent(selectedId)}/events`, {
      method: 'POST',
      body: JSON.stringify({ type: 'config', config: cfg }),
    });
    await api(`/simulators/${encodeURIComponent(selectedId)}/events`, {
      method: 'POST',
      body: JSON.stringify({ type: 'remove-power', remove_power_deciwatts: removePower }),
    });
    toast('主板参数表与移除功率已保存到设备', 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function resetConfigTable() {
  if (!selectedId) return;
  try {
    await api(`/simulators/${encodeURIComponent(selectedId)}/events`, {
      method: 'POST',
      body: JSON.stringify({ type: 'config', config: DEFAULT_CONFIG_TABLE() }),
    });
    await api(`/simulators/${encodeURIComponent(selectedId)}/events`, {
      method: 'POST',
      body: JSON.stringify({ type: 'remove-power', remove_power_deciwatts: 0 }),
    });
    toast('已恢复出厂默认参数', 'success');
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function saveSimSettings() {
  if (!selectedId) return;
  const payload = {
    name: document.getElementById('set_name').value.trim(),
    protocol: document.getElementById('set_protocol').value,
    gateway: document.getElementById('set_gateway').value.trim(),
    board_id: document.getElementById('set_board_id').value.trim(),
    ports: Number(document.getElementById('set_ports').value),
    scenario: document.getElementById('set_scenario').value,
    power_deciwatts: Number(document.getElementById('set_power').value),
    heartbeat_seconds: Number(document.getElementById('set_hb').value),
    reconnect_after_seconds: Number(document.getElementById('set_reconn').value),
    fault_after_seconds: Number(document.getElementById('set_fault').value),
    apply_power_to_ports: document.getElementById('set_apply_ports').checked,
    hardware_version: document.getElementById('set_hw').value,
    software_id: document.getElementById('set_swid').value,
    software_version: Number(document.getElementById('set_swver').value),
    module_id: document.getElementById('set_mod').value,
    sim: document.getElementById('set_sim').value,
    signal: Number(document.getElementById('set_sig').value),
  };
  try {
    const res = await api(`/simulators/${encodeURIComponent(selectedId)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    });
    selectedDetail = res;
    toast(res.reconnected ? '参数已保存，已自动重建连接生效' : '运行期参数已热更新（未中断连接）', 'success');
    await reloadList();
    renderDetail();
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function clearLogs() {
  if (!selectedId) return;
  try {
    await api(`/simulators/${encodeURIComponent(selectedId)}/logs`, { method: 'DELETE' });
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

// ==================== 弹窗交互 ====================
function openModal(html) {
  document.getElementById('modalBox').innerHTML = html;
  document.getElementById('modalBackdrop').classList.remove('hidden');
}

function closeModal() {
  document.getElementById('modalBackdrop').classList.add('hidden');
}

function nextSuggestedBoardId() {
  let max = 5348240514082651n;
  (fleetList.items || []).forEach(s => {
    try { const v = BigInt(s.board_id); if (v > max) max = v; } catch {}
  });
  return String(max + 1n).padStart(16, '0');
}

function openQrModal(portNo) {
  const sim = selectedDetail;
  if (!sim) return;
  const isPort = portNo > 0;
  const code = isPort ? `${sim.config.board_id}-${portNo}` : sim.config.board_id;
  const url = buildScanUrl(sim.config.board_id, isPort ? portNo : 0);
  const svg = QR.toSVG(url);

  openModal(`
    <div class="modal-head">
      <div>
        <h3 style="margin:0;font-size:14px;font-weight:600;">${esc(sim.name)} · ${isPort ? `端口 #${portNo} 二维码` : '整机设备二维码'}</h3>
        <div class="mono" style="font-size:12px;color:var(--muted);margin-top:2px;">${esc(code)}</div>
      </div>
      <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
    </div>

    <div class="qr-modal-stage">
      <div class="qr-modal-box qr-box">${svg}</div>
      <div style="width:100%;text-align:center;">
        <div style="font-size:12px;color:var(--muted);margin-bottom:4px;">使用手机相机或 H5 扫码页扫描直达</div>
        <a href="${esc(url)}" target="_blank" rel="noopener" class="mono" style="font-size:12px;color:var(--link);word-break:break-all;">${esc(url)}</a>
      </div>
    </div>

    <div class="modal-foot" style="justify-content:space-between;flex-wrap:wrap;">
      ${isPort
        ? '<button type="button" class="btn btn-sm" onclick="openQrModal(0)">切到整机二维码</button>'
        : '<button type="button" class="btn btn-sm" onclick="openQrModal(1)">切到端口 #1 二维码</button>'
      }
      <div style="display:flex;flex-wrap:wrap;gap:8px;">
        <button type="button" class="btn btn-secondary" onclick="downloadQrSvg('${esc(code)}', '${esc(url)}')">下载 SVG</button>
        <button type="button" class="btn btn-secondary" onclick="copyText('${esc(url)}')">复制链接</button>
        <a href="${esc(url)}" target="_blank" rel="noopener" class="btn btn-primary">打开页面 ↗</a>
      </div>
    </div>
  `);
}

function downloadQrSvg(code, url) {
  const svg = QR.toSVG(url);
  const blob = new Blob([svg], { type: 'image/svg+xml;charset=utf-8' });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = `qr-${code}.svg`;
  a.click();
  URL.revokeObjectURL(a.href);
}

function copyText(text) {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(text);
  }
  toast('已复制链接到剪贴板', 'success');
}

function openCreateModal() {
  const bid = nextSuggestedBoardId();
  const nextNo = (fleetList.items || []).length + 1;
  const gw = defaultGatewayAddr();
  openModal(`
    <div class="modal-head">
      <h3 style="margin:0;font-size:14px;font-weight:600;">新建单个模拟器</h3>
      <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
    </div>
    <div class="grid-2">
      <label class="field">
        <span class="field-label">名称</span>
        <input id="c_name" type="text" value="模拟器 #${nextNo}" class="input" />
      </label>
      <div class="field">
        <div class="field-head">
          <span class="field-label">Gateway 地址</span>
          <span style="display:flex;gap:6px;">
            <button type="button" class="link-btn" onclick="document.getElementById('c_gw').value='gateway:9100'">gateway:9100</button>
            <button type="button" class="link-btn" onclick="document.getElementById('c_gw').value='127.0.0.1:9100'">127.0.0.1:9100</button>
          </span>
        </div>
        <input id="c_gw" type="text" value="${gw}" class="input mono" />
      </div>
      <label class="field">
        <span class="field-label">16 位板号</span>
        <input id="c_bid" type="text" maxlength="16" value="${bid}" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">端口数量 (1-20)</span>
        <input id="c_ports" type="number" min="1" max="20" value="2" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">模拟场景</span>
        <select id="c_sc" class="select">
          ${SCENARIOS.map(sc => `<option value="${sc.value}">${sc.label}</option>`).join('')}
        </select>
      </label>
      <label class="field">
        <span class="field-label">默认功率 (0.1W)</span>
        <input id="c_pwr" type="number" min="1" max="65535" value="1500" class="input mono" />
      </label>
    </div>
    <label style="display:inline-flex;align-items:center;gap:8px;font-size:12px;cursor:pointer;">
      <input id="c_auto" type="checkbox" checked style="accent-color:var(--primary);" />
      <span>创建后立即启动并连接网关</span>
    </label>
    <div class="modal-foot">
      <button type="button" class="btn btn-ghost" onclick="closeModal()">取消</button>
      <button type="button" class="btn btn-primary" onclick="confirmCreate()">创建</button>
    </div>
  `);
}

async function confirmCreate() {
  try {
    const detail = await api('/simulators', {
      method: 'POST',
      body: JSON.stringify({
        name: document.getElementById('c_name').value.trim(),
        protocol: 'dc589',
        gateway: document.getElementById('c_gw').value.trim(),
        board_id: document.getElementById('c_bid').value.trim(),
        ports: Number(document.getElementById('c_ports').value),
        scenario: document.getElementById('c_sc').value,
        power_deciwatts: Number(document.getElementById('c_pwr').value),
        auto_start: document.getElementById('c_auto').checked,
      }),
    });
    selectedId = detail.id;
    selectedDetail = detail;
    closeModal();
    toast(`已创建 ${detail.name}`, 'success');
    await reloadList();
    renderDetail();
  } catch (err) {
    toast(err.message, 'error');
  }
}

function openBatchModal() {
  const bid = nextSuggestedBoardId();
  const gw = defaultGatewayAddr();
  openModal(`
    <div class="modal-head">
      <h3 style="margin:0;font-size:14px;font-weight:600;">批量创建 N 台模拟器</h3>
      <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
    </div>
    <div class="grid-2">
      <label class="field">
        <span class="field-label">数量 (1-100)</span>
        <input id="b_cnt" type="number" min="1" max="100" value="5" oninput="updateBatchPreview()" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">起始 16 位板号（自动递增）</span>
        <input id="b_bid" type="text" maxlength="16" value="${bid}" oninput="updateBatchPreview()" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">名称前缀</span>
        <input id="b_pre" type="text" value="压测桩" class="input" />
      </label>
      <label class="field">
        <span class="field-label">Gateway 地址</span>
        <input id="b_gw" type="text" value="${gw}" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">每台端口数</span>
        <input id="b_ports" type="number" min="1" max="20" value="2" class="input mono" />
      </label>
      <label class="field">
        <span class="field-label">模拟场景</span>
        <select id="b_sc" class="select">
          ${SCENARIOS.map(sc => `<option value="${sc.value}">${sc.label}</option>`).join('')}
        </select>
      </label>
    </div>
    <div id="batchPreview" class="mono" style="padding:10px;border-radius:8px;background:var(--content);border:1px solid var(--card-border);font-size:12px;color:var(--muted);"></div>
    <label style="display:inline-flex;align-items:center;gap:8px;font-size:12px;cursor:pointer;">
      <input id="b_auto" type="checkbox" style="accent-color:var(--primary);" />
      <span>创建后立即全部启动</span>
    </label>
    <div class="modal-foot">
      <button type="button" class="btn btn-ghost" onclick="closeModal()">取消</button>
      <button type="button" class="btn btn-primary" onclick="confirmBatch()">批量创建</button>
    </div>
  `);
  updateBatchPreview();
}

function updateBatchPreview() {
  const cnt = Math.max(1, Math.min(100, Number(document.getElementById('b_cnt')?.value || 1)));
  const start = (document.getElementById('b_bid')?.value || '').trim();
  const el = document.getElementById('batchPreview');
  if (!el) return;
  if (!/^\d{16}$/.test(start)) {
    el.textContent = '请输入有效的 16 位十进制起始板号';
    return;
  }
  const s = BigInt(start);
  const e = s + BigInt(cnt - 1);
  el.textContent = `板号范围预览：${String(s).padStart(16, '0')}  →  ${String(e).padStart(16, '0')}（共 ${cnt} 台）`;
}

async function confirmBatch() {
  try {
    const res = await api('/simulators/batch', {
      method: 'POST',
      body: JSON.stringify({
        count: Number(document.getElementById('b_cnt').value),
        start_board_id: document.getElementById('b_bid').value.trim(),
        name_prefix: document.getElementById('b_pre').value.trim(),
        gateway: document.getElementById('b_gw').value.trim(),
        ports: Number(document.getElementById('b_ports').value),
        scenario: document.getElementById('b_sc').value,
        power_deciwatts: 1500,
        auto_start: document.getElementById('b_auto').checked,
      }),
    });
    if (res.items && res.items.length > 0) selectedId = res.items[0].id;
    closeModal();
    toast(res.message, 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

function openPresetModal() {
  const gw = defaultGatewayAddr();
  openModal(`
    <div class="modal-head">
      <h3 style="margin:0;font-size:14px;font-weight:600;">一键导入本地联调双设备预设</h3>
      <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
    </div>
    <p style="margin:0;font-size:12px;color:var(--muted);">
      自动创建与 <code class="mono">central dev-prepare</code> 匹配的两台 2 端口设备：
      <strong class="mono" style="color:var(--fg);">5348240514082652</strong> 与
      <strong class="mono" style="color:var(--fg);">5348240514082653</strong>（已存在相同板号时自动跳过）。
    </p>
    <div class="field">
      <div class="field-head">
        <span class="field-label">目标 Gateway 地址</span>
        <span style="display:flex;gap:8px;">
          <button type="button" class="link-btn" onclick="document.getElementById('p_gw').value='gateway:9100'">容器栈 gateway:9100</button>
          <button type="button" class="link-btn" onclick="document.getElementById('p_gw').value='127.0.0.1:9100'">宿主机 127.0.0.1:9100</button>
        </span>
      </div>
      <input id="p_gw" type="text" value="${gw}" class="input mono" />
    </div>
    <label style="display:inline-flex;align-items:center;gap:8px;font-size:12px;cursor:pointer;">
      <input id="p_auto" type="checkbox" checked style="accent-color:var(--primary);" />
      <span>导入后立即启动连接</span>
    </label>
    <div class="modal-foot">
      <button type="button" class="btn btn-ghost" onclick="closeModal()">取消</button>
      <button type="button" class="btn btn-primary" onclick="confirmPreset()">导入预设</button>
    </div>
  `);
}

async function confirmPreset() {
  try {
    const res = await api('/simulators/preset/dev', {
      method: 'POST',
      body: JSON.stringify({
        gateway: document.getElementById('p_gw').value.trim(),
        auto_start: document.getElementById('p_auto').checked,
      }),
    });
    if (res.items && res.items.length > 0) selectedId = res.items[0].id;
    closeModal();
    toast(res.message, 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast(err.message, 'error');
  }
}

async function openExportModal() {
  try {
    const data = await api('/simulators/export');
    const jsonText = JSON.stringify(data, null, 2);
    openModal(`
      <div class="modal-head">
        <h3 style="margin:0;font-size:14px;font-weight:600;">导出模拟器配置 JSON（共 ${data.simulators.length} 台）</h3>
        <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
      </div>
      <textarea id="expJsonArea" readonly rows="12" class="textarea mono">${esc(jsonText)}</textarea>
      <div class="modal-foot">
        <button type="button" class="btn btn-ghost" onclick="closeModal()">关闭</button>
        <button type="button" class="btn btn-secondary" onclick="downloadExportJson()">下载 JSON</button>
        <button type="button" class="btn btn-primary" onclick="copyText(document.getElementById('expJsonArea').value)">复制 JSON</button>
      </div>
    `);
  } catch (err) {
    toast(err.message, 'error');
  }
}

function downloadExportJson() {
  const txt = document.getElementById('expJsonArea')?.value || '';
  const blob = new Blob([txt], { type: 'application/json;charset=utf-8' });
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = 'wattharbor-simulators.json';
  a.click();
  URL.revokeObjectURL(a.href);
}

function openImportModal() {
  openModal(`
    <div class="modal-head">
      <h3 style="margin:0;font-size:14px;font-weight:600;">导入模拟器配置 JSON</h3>
      <button type="button" class="btn btn-xs" onclick="closeModal()">✕</button>
    </div>
    <div style="display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:8px;font-size:12px;">
      <div style="display:flex;gap:14px;">
        <label style="display:inline-flex;align-items:center;gap:6px;cursor:pointer;"><input type="radio" name="impMode" value="append" checked style="accent-color:var(--primary);" /> 追加到现有列表</label>
        <label style="display:inline-flex;align-items:center;gap:6px;cursor:pointer;"><input type="radio" name="impMode" value="replace" style="accent-color:var(--primary);" /> 清空并替换全部</label>
      </div>
      <label class="btn btn-sm btn-secondary" style="cursor:pointer;">
        选择 JSON 文件
        <input type="file" accept=".json,application/json" style="display:none;" onchange="loadImportFile(this)" />
      </label>
    </div>
    <textarea id="impJson" rows="10" placeholder='粘贴之前导出的 JSON，例如 {"version":1,"simulators":[...]}' class="textarea mono"></textarea>
    <div class="modal-foot">
      <button type="button" class="btn btn-ghost" onclick="closeModal()">取消</button>
      <button type="button" class="btn btn-primary" onclick="confirmImport()">执行导入</button>
    </div>
  `);
}

function loadImportFile(input) {
  const file = input.files && input.files[0];
  if (!file) return;
  const reader = new FileReader();
  reader.onload = () => {
    const area = document.getElementById('impJson');
    if (area) area.value = String(reader.result || '');
  };
  reader.readAsText(file);
}

async function confirmImport() {
  try {
    const parsed = JSON.parse(document.getElementById('impJson').value);
    const list = Array.isArray(parsed) ? parsed : parsed.simulators;
    if (!Array.isArray(list)) throw new Error('缺少 simulators 数组');
    const mode = document.querySelector('input[name="impMode"]:checked').value;
    const res = await api('/simulators/import', {
      method: 'POST',
      body: JSON.stringify({ mode, simulators: list }),
    });
    if (res.items && res.items.length > 0) selectedId = res.items[0].id;
    closeModal();
    toast(res.message, 'success');
    await reloadList();
    await refreshSelectedDetail(true);
  } catch (err) {
    toast('导入失败：' + err.message, 'error');
  }
}

// 启动初始化
(async function init() {
  renderSidebar();
  renderDetail();
  try {
    await reloadList();
  } catch {}
  connectSSE();
})();
