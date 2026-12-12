const $ = (selector) => document.querySelector(selector);
let rules = [];
let nodeAddress = '';
let node = {};
let peersLoaded = false;
let peerCandidates = [];
let measuringPeers = false;
let monitorRange = 'day';
let monitorTimer = null;
let jumperState = null;
let jumperTimer = null;
let netdev = null;
let netdevShowAll = false;
let discoveryState = null;
let discoveryTimer = null;
let lastMonitorAt = 0;
let ruleDetails = new Map();
let autoSettings = null;

async function request(url, options = {}) {
  const response = await fetch(url, { headers: { 'Content-Type': 'application/json' }, ...options });
  if (response.status === 204) return null;
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || response.statusText);
  return data;
}

function formatBytes(value) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB']; let index = 0; let size = value || 0;
  while (size >= 1024 && index < units.length - 1) { size /= 1024; index++; }
  return `${size < 10 && index ? size.toFixed(1) : Math.round(size)} ${units[index]}`;
}

function formatRate(value) { return `${formatBytes(value)}/s`; }

function formatLatency(value) {
  if (value === undefined || value === null || Number.isNaN(Number(value))) return '未测速';
  const latency = Number(value);
  if (latency < 1) return `${latency.toFixed(2)} ms`;
  if (latency < 10) return `${latency.toFixed(1)} ms`;
  return `${Math.round(latency)} ms`;
}

function formatDuration(seconds) {
  if (seconds === null || seconds === undefined || seconds < 0) return '0s';
  if (seconds < 60) return `${Math.round(seconds)}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${Math.round(seconds % 60)}s`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`;
  return `${Math.floor(seconds / 86400)}d ${Math.floor((seconds % 86400) / 3600)}h`;
}

function formatUptime(seconds) {
  if (!seconds && seconds !== 0) return '—';
  return formatDuration(seconds);
}

function formatClock(unixSeconds) {
  if (!unixSeconds) return '—';
  const d = new Date(unixSeconds * 1000);
  const pad = (n) => String(n).padStart(2, '0');
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const cssId = (id) => String(id).replace(/[^a-zA-Z0-9_-]/g, '_');
const cssVar = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim();

async function load() {
  try {
    const overview = await request('/api/overview');
    nodeAddress = overview.status.address || '';
    $('#node-address').textContent = nodeAddress || '等待 Yggdrasil 建网';
    $('#network-state').classList.toggle('ready', overview.status.ready);
    $('#network-status-text').textContent = overview.status.network_status || (overview.status.ready ? '节点已就绪' : '正在启动 Yggdrasil');
    node = overview.node || {};
    rules = overview.rules || [];
    renderRules();
    renderNodeBand();
    if ($('#monitor-page').classList.contains('active')) refreshMonitor();
    if (!peersLoaded) await loadPeerState();
  } catch (error) {
    $('#network-status-text').textContent = `状态读取失败：${error.message}`;
  }
}

function renderNodeBand() {
  $('#node-uptime').textContent = node.available ? formatUptime(node.uptime) : '—';
  const peers = node.peers || [];
  const latencies = peers.map(p => p.latency_ms).filter(v => v != null && Number.isFinite(v));
  if (latencies.length) {
    $('#peer-delay').textContent = `Peer 平均 ${formatLatency(latencies.reduce((a, b) => a + b, 0) / latencies.length)}`;
  } else {
    $('#peer-delay').textContent = '';
  }
  $('#node-subline').textContent = node.available
    ? `Peers ${peers.length} · 会话 ${node.session_count ?? 0} · 入 ${formatRate(node.in_rate_bps || 0)} / 出 ${formatRate(node.out_rate_bps || 0)}`
    : (node.error || '');
}

function formatDateTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime()) || d.getFullYear() < 1970) return '—';
  const pad = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

async function loadPeerState() {
  try {
    const [candidates, settings, auto] = await Promise.all([
      request('/api/peer-candidates'),
      request('/api/peers'),
      request('/api/peers/auto-settings'),
    ]);
    peerCandidates = candidates || [];
    setPeers(settings.peers || []);
    peersLoaded = true;
    applyPeerMode(auto);
    peerFeedback(settings.config_available ? '已读取当前中继配置' : '配置生成后可编辑中继', true);
  } catch (error) {
    peerFeedback(`中继配置读取失败：${error.message}`);
  }
}

function applyPeerMode(settings) {
  autoSettings = settings || { enabled: false };
  document.querySelectorAll('input[name="peer-mode"]').forEach((radio) => {
    radio.checked = radio.value === (autoSettings.enabled ? 'auto' : 'manual');
  });
  renderPeerMode(autoSettings.enabled ? 'auto' : 'manual');
  if (autoSettings.enabled) populateAutoForm(autoSettings);
}

function renderPeerMode(mode) {
  $('#auto-panel').hidden = mode !== 'auto';
  $('#manual-panel').hidden = mode !== 'manual';
  if (mode === 'auto') renderAutoStatus();
}

function populateAutoForm(settings) {
  $('#auto-limit').value = settings.limit || 2;
  $('#auto-interval').value = settings.interval_minutes || 360;
  $('#auto-timeout').value = settings.timeout_ms || 1500;
  $('#auto-countries').value = (settings.countries || []).join(', ');
}

function formAutoSettings() {
  const countries = ($('#auto-countries').value || '')
    .split(/[,，\n\r]/)
    .map((value) => value.trim())
    .filter(Boolean);
  return {
    enabled: true,
    countries,
    limit: Number($('#auto-limit').value) || 2,
    interval_minutes: Number($('#auto-interval').value) || 360,
    timeout_ms: Number($('#auto-timeout').value) || 1500,
  };
}

function renderAutoStatus() {
  const box = $('#auto-status');
  if (!box) return;
  const settings = autoSettings || {};
  const measured = settings.last_measured || [];
  const selected = settings.last_selected || [];
  let html = `<div class="auto-status-grid">
    <div class="kv"><span class="kv-label">状态</span><span>${settings.enabled ? '自动管理中' : '已暂停'}</span></div>
    <div class="kv"><span class="kv-label">上次运行</span><span>${settings.last_run_at ? formatDateTime(settings.last_run_at) : '尚未运行'}</span></div>
    <div class="kv"><span class="kv-label">当前已选节点</span><span class="endpoint">${selected.length ? selected.map(escapeHTML).join('<br>') : '—'}</span></div>
  </div>`;
  if (settings.last_error) html += `<div class="error-text">${escapeHTML(settings.last_error)}</div>`;
  if (measured.length) {
    html += `<div class="auto-measured"><div class="conn-head"><span>Peer</span><span>国家</span><span>延迟</span></div>`;
    html += measured.slice(0, 8).map((peer) => `<div class="conn-row"><code class="endpoint">${escapeHTML(peer.address)}</code><span>${escapeHTML(peer.country || '')}</span><span>${peer.latency_error ? escapeHTML(peer.latency_error) : formatLatency(peer.latency_ms)}</span></div>`).join('');
    html += '</div>';
  }
  box.innerHTML = html;
}

function renderRules() {
  const body = $('#rule-list'); body.replaceChildren();
  $('#empty-state').hidden = rules.length > 0;
  for (const rule of rules) {
    const entry = ruleDetails.get(rule.id) || { expanded: false, loaded: false };
    const row = document.createElement('tr');
    row.className = 'rule-row';
    row.innerHTML = `<td class="expand-cell"><button type="button" class="expand-btn" data-action="expand" aria-label="详情">${entry.expanded ? '▾' : '▸'}</button></td>
      <td><strong>${escapeHTML(rule.name)}</strong>${rule.last_error ? `<span class="error-text">${escapeHTML(rule.last_error)}</span>` : ''}</td>
      <td><span class="endpoint">[${escapeHTML(nodeAddress || '等待地址')}]:${rule.listen_port}</span></td>
      <td><span class="endpoint">${escapeHTML(rule.target_host)}:${rule.target_port}</span></td>
      <td><span class="badge ${rule.running ? 'running' : ''}">${rule.running ? '运行中' : '已停止'}</span>${rule.active ? `<span class="active-count">${rule.active} 活跃</span>` : ''}</td>
      <td>${formatBytes(rule.bytes_in + rule.bytes_out)}</td>
      <td><div class="row-actions"><button title="${rule.running ? '停止' : '启动'}" data-action="toggle">${rule.running ? '■' : '▶'}</button><button title="编辑" data-action="edit">✎</button><button title="删除" data-action="delete">×</button></div></td>`;
    row.querySelector('[data-action="expand"]').onclick = () => toggleRuleDetail(rule);
    row.querySelector('[data-action="toggle"]').onclick = () => toggleRule(rule);
    row.querySelector('[data-action="edit"]').onclick = () => openDialog(rule);
    row.querySelector('[data-action="delete"]').onclick = () => deleteRule(rule);
    body.appendChild(row);

    const detailRow = document.createElement('tr');
    detailRow.className = 'rule-detail-row';
    detailRow.hidden = !entry.expanded;
    const id = cssId(rule.id);
    detailRow.innerHTML = `<td colspan="7"><div class="rule-detail-body" id="rule-detail-${id}">
      <div class="detail-stats">
        <div><span class="kv-label">在线时长</span><span id="detail-uptime-${id}">${rule.running ? formatUptime(rule.started_at ? Math.max(0, Date.now() / 1000 - new Date(rule.started_at).getTime() / 1000) : 0) : '—'}</span></div>
        <div><span class="kv-label">活跃连接</span><span>${rule.active}</span></div>
        <div><span class="kv-label">累计连接</span><span>${rule.connections}</span></div>
        <div><span class="kv-label">入 / 出</span><span>${formatBytes(rule.bytes_in)} / ${formatBytes(rule.bytes_out)}</span></div>
        <div><span class="kv-label">最近活动</span><span>${rule.last_activity ? formatClock(Math.floor(new Date(rule.last_activity).getTime() / 1000)) : '—'}</span></div>
      </div>
      <div class="detail-charts">
        <div class="mini-chart">
          <div class="mini-chart-head"><h4>流量趋势（近 24h）</h4><span class="hint" id="detail-traffic-label-${id}"></span></div>
          <div id="detail-traffic-${id}" class="chart"></div>
        </div>
        <div class="mini-chart">
          <div class="mini-chart-head"><h4>最近连接</h4></div>
          <div id="detail-conns-${id}" class="conn-table"></div>
        </div>
      </div>
    </div></td>`;
    body.appendChild(detailRow);
    if (entry.expanded) loadRuleDetail(rule);
  }
  renderTotals();
}

// 顶部汇总统计所有发布规则的转发流量。
function renderTotals() {
  $('#running-count').textContent = rules.filter(rule => rule.running).length;
  $('#connection-count').textContent = rules.reduce((sum, rule) => sum + rule.connections, 0);
  $('#traffic-count').textContent = formatBytes(
    rules.reduce((sum, rule) => sum + rule.bytes_in + rule.bytes_out, 0),
  );
}

function toggleRuleDetail(rule) {
  const entry = ruleDetails.get(rule.id) || {};
  entry.expanded = !entry.expanded;
  ruleDetails.set(rule.id, entry);
  renderRules();
}

async function loadRuleDetail(rule) {
  const entry = ruleDetails.get(rule.id) || {};
  try {
    if (!entry.loaded) {
      const [seriesResp, connsResp] = await Promise.all([
        request(`/api/metrics/series?window=day&rules=${encodeURIComponent(rule.id)}`),
        request(`/api/rules/${rule.id}/connections`),
      ]);
      entry.series = seriesResp.series[rule.id] || [];
      entry.interval = seriesResp.interval_s;
      entry.conns = connsResp.connections || [];
      entry.loaded = true;
      ruleDetails.set(rule.id, entry);
    }
    const id = cssId(rule.id);
    const traffic = $(`#detail-traffic-${id}`);
    if (traffic) {
      drawChart(traffic, {
        series: [
          { points: rates(entry.series, entry.interval, 'in'), color: cssVar('--color-in'), fill: true, label: '入' },
          { points: rates(entry.series, entry.interval, 'out'), color: cssVar('--color-out'), fill: false, label: '出' },
        ],
        formatY: (v) => formatRate(v),
      });
      const label = $(`#detail-traffic-label-${id}`);
      if (label) {
        const current = currentRates(entry.series, entry.interval);
        label.textContent = entry.series.length ? `当前入 ${formatRate(current.in)} / 出 ${formatRate(current.out)}` : '';
      }
    }
    const conns = $(`#detail-conns-${id}`);
    if (conns) renderRecentConns(conns, entry.conns);
  } catch (error) {
    const box = $(`#rule-detail-${cssId(rule.id)}`);
    if (box) box.insertAdjacentHTML('beforeend', `<div class="error-text">详情加载失败：${escapeHTML(error.message)}</div>`);
  }
}

function renderRecentConns(container, conns) {
  if (!container) return;
  if (!conns.length) {
    container.innerHTML = '<div class="conn-empty">暂无连接记录</div>';
    return;
  }
  const rows = conns.slice(0, 8).map((conn) => {
    const duration = Math.max(0, (conn.ended_at || conn.started_at) - conn.started_at);
    return `<div class="conn-row"><code class="endpoint">${escapeHTML(conn.remote)}</code><span>${formatDuration(duration)}</span><span>${formatBytes((conn.bytes_in || 0) + (conn.bytes_out || 0))}</span><span class="muted">${formatClock(conn.started_at)}</span></div>`;
  }).join('');
  container.innerHTML = `<div class="conn-head"><span>来源</span><span>时长</span><span>流量</span><span>开始时间</span></div>${rows}`;
}

function rates(series, interval, which) {
  const out = [];
  for (let i = 0; i < series.length; i++) {
    const prev = series[i - 1];
    if (!prev) { out.push(null); continue; }
    const dt = series[i].t - prev.t;
    if (dt <= 0 || dt > interval * 8) { out.push(null); continue; }
    const delta = which === 'in' ? series[i].bytes_in - prev.bytes_in : series[i].bytes_out - prev.bytes_out;
    out.push({ t: series[i].t, v: Math.max(0, delta / dt) });
  }
  return out;
}

function currentRates(samples, interval) {
  if (!samples || samples.length < 2) return { in: 0, out: 0 };
  const last = samples[samples.length - 1];
  const prev = samples[samples.length - 2];
  const dt = last.t - prev.t;
  if (dt <= 0 || dt > interval * 8) return { in: 0, out: 0 };
  return {
    in: Math.max(0, (last.bytes_in - prev.bytes_in) / dt),
    out: Math.max(0, (last.bytes_out - prev.bytes_out) / dt),
  };
}

function linePath(coords) {
  const parts = [];
  let pen = false;
  for (const point of coords) {
    if (!point) { pen = false; continue; }
    parts.push(pen ? `L ${point[0]} ${point[1]}` : `M ${point[0]} ${point[1]}`);
    pen = true;
  }
  return parts.join(' ');
}

function areaPath(coords, baselineY) {
  const parts = [];
  let pen = false;
  let lastX = null;
  for (const point of coords) {
    if (!point) {
      if (pen && lastX != null) parts.push(`L ${lastX} ${baselineY} Z`);
      pen = false;
      continue;
    }
    if (!pen) parts.push(`M ${point[0]} ${baselineY} L ${point[0]} ${point[1]}`);
    else parts.push(`L ${point[0]} ${point[1]}`);
    pen = true;
    lastX = point[0];
  }
  if (pen && lastX != null) parts.push(`L ${lastX} ${baselineY} Z`);
  return parts.join(' ');
}

function drawChart(container, opts) {
  const W = 640;
  const H = 140;
  const pad = 6;
  const { series, formatY = (v) => v } = opts;
  const points = [];
  for (const s of series) for (const p of s.points) if (p) points.push(p);
  if (!points.length) {
    container.innerHTML = '<div class="chart-empty">暂无数据</div>';
    return;
  }
  const t0 = Math.min(...points.map((p) => p.t));
  const t1 = Math.max(...points.map((p) => p.t));
  let maxV = 0;
  for (const p of points) if (p.v > maxV) maxV = p.v;
  maxV = maxV * 1.08;
  if (maxV <= 0) maxV = 1;
  const spanT = Math.max(1, t1 - t0);
  const x = (t) => pad + (W - 2 * pad) * (t - t0) / spanT;
  const y = (v) => H - pad - (H - 2 * pad) * v / maxV;
  const baseline = (H - pad).toFixed(1);

  let svg = `<svg class="chart-svg" viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" aria-hidden="true">`;
  for (let i = 0; i <= 3; i++) {
    const gy = y(maxV * i / 3).toFixed(1);
    svg += `<line class="grid" x1="${pad}" y1="${gy}" x2="${W - pad}" y2="${gy}"/>`;
  }
  for (const s of series) {
    const coords = s.points.map((p) => p ? [x(p.t).toFixed(1), y(p.v).toFixed(1)] : null);
    if (s.fill) svg += `<path class="area" d="${areaPath(coords, baseline)}" fill="${s.color}" opacity="0.16"/>`;
    const path = linePath(coords);
    if (path) svg += `<path class="line" d="${path}" stroke="${s.color}" vector-effect="non-scaling-stroke"/>`;
  }
  svg += '</svg>';
  container.innerHTML = svg;
  const meta = document.createElement('div');
  meta.className = 'chart-meta';
  meta.textContent = `峰值 ${formatY(maxV)}`;
  container.appendChild(meta);
}

// copyText 优先用剪贴板 API，非安全上下文回退到临时 textarea。
async function copyText(text, button, label = '已复制') {
  const original = button ? button.textContent : '';
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
    } else {
      const area = document.createElement('textarea');
      area.value = text;
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      document.execCommand('copy');
      area.remove();
    }
    if (button) {
      button.textContent = label;
      setTimeout(() => { button.textContent = original; }, 1600);
    }
  } catch (error) {
    alert(`复制失败：${error.message}`);
  }
}

// ── 直连加速（内置 yggdrasil-jumper）──────────────────────────
async function loadJumper(fillForm = false) {
  try {
    jumperState = await request('/api/jumper');
    renderJumper(fillForm);
  } catch (error) {
    const state = $('#jumper-state');
    if (state) state.textContent = `读取失败：${error.message}`;
  }
}

function jumperStateText(status, settings) {
  if (!status.available) return { text: '不可用', cls: 'missing' };
  if (status.running) return { text: status.direct_peers > 0 ? `运行中 · ${status.direct_peers} 条直连` : '运行中', cls: 'running' };
  if (status.suspended) return { text: '已暂停重试', cls: 'missing' };
  return { text: (settings && settings.enabled) ? '已启用，未运行' : '未启用', cls: '' };
}

function renderJumper(fillForm = false) {
  if (!jumperState) return;
  const settings = jumperState.settings || {};
  const status = jumperState.status || {};

  const stateEl = $('#jumper-state');
  if (stateEl) {
    const state = jumperStateText(status, settings);
    stateEl.innerHTML = `<span class="badge ${state.cls}">${state.text}</span>`;
  }

  const kv = $('#jumper-status-kv');
  if (kv) {
    const binary = status.available
      ? `${escapeHTML(status.version || '已就绪')} · <code class="endpoint">${escapeHTML(status.binary || '')}</code>`
      : `<span class="error-text">${escapeHTML(status.binary || '')} 不可用</span>`;
    const rows = [
      ['二进制', binary],
      ['进程', status.running ? `PID ${status.pid} · 已运行 ${formatDuration(status.uptime_seconds || 0)}` : '未运行'],
      ['Yggdrasil 网内端口', String(settings.listen_port ?? '—')],
      ['已建立直连', `${status.bridges || 0} 次`],
      ['打洞失败', `${status.bridge_failures || 0} 次`],
      ['当前直连 Peering', `${status.direct_peers || 0} 条`],
      ['重启次数', String(status.restarts || 0)],
      ['最近退出', status.last_exit ? escapeHTML(status.last_exit) : '—'],
      ['配置文件', `<code class="endpoint">${escapeHTML(status.config_path || '')}</code>`],
    ];
    if (status.last_error) rows.push(['最近错误', `<span class="error-text">${escapeHTML(status.last_error)}</span>`]);
    kv.innerHTML = rows
      .map(([label, value]) => `<div class="kv"><span class="kv-label">${label}</span><span>${value}</span></div>`)
      .join('');
  }

  const config = $('#jumper-config');
  if (config) config.textContent = jumperState.config || '（空）';

  const log = $('#jumper-log');
  if (log) {
    const lines = status.logs || [];
    log.textContent = lines.length ? lines.join('\n') : '（暂无日志）';
    log.scrollTop = log.scrollHeight;
  }

  if (fillForm) fillJumperForm(settings);

  const start = $('#jumper-start');
  const stop = $('#jumper-stop');
  const toggle = $('#jumper-enabled');
  const save = $('#jumper-save');
  if (start) start.disabled = !status.available;
  if (stop) stop.disabled = !status.running;
  if (toggle) toggle.disabled = !status.available;
  if (save) save.disabled = !status.available;
}

function fillJumperForm(settings) {
  const setValue = (selector, value) => { const node = $(selector); if (node) node.value = value; };
  const setChecked = (selector, value) => { const node = $(selector); if (node) node.checked = !!value; };

  setChecked('#jumper-enabled', settings.enabled);
  setValue('#jumper-port', settings.listen_port || 4701);
  setValue('#jumper-loglevel', settings.log_level || 'info');
  setValue('#jumper-stun', (settings.stun_servers || []).join('\n'));
  const protocols = settings.protocols || [];
  document.querySelectorAll('#jumper-protocols input[type="checkbox"][value]').forEach((box) => {
    box.checked = protocols.includes(box.value);
  });
  setChecked('#jumper-ipv4', settings.allow_ipv4);
  setChecked('#jumper-ipv6', settings.allow_ipv6);
  setChecked('#jumper-autorestart', settings.auto_restart);
  setValue('#jumper-admin', settings.admin_listen || '');
  setValue('#jumper-advanced', settings.advanced_toml || '');
}

function formJumper() {
  return {
    enabled: $('#jumper-enabled').checked,
    listen_port: Number($('#jumper-port').value) || 4701,
    log_level: $('#jumper-loglevel').value,
    stun_servers: $('#jumper-stun').value.split('\n').map(line => line.trim()).filter(Boolean),
    protocols: Array.from(document.querySelectorAll('#jumper-protocols input[type="checkbox"][value]'))
      .filter(box => box.checked).map(box => box.value),
    allow_ipv4: $('#jumper-ipv4').checked,
    allow_ipv6: $('#jumper-ipv6').checked,
    auto_restart: $('#jumper-autorestart').checked,
    admin_listen: $('#jumper-admin').value.trim(),
    advanced_toml: $('#jumper-advanced').value,
  };
}

function jumperFeedback(message, ok = false) { setFeedback('#jumper-feedback', message, ok); }

// ── 同类实例发现 ──────────────────────────────────────────────
async function loadDiscovery(fillForm = false) {
  try {
    discoveryState = await request('/api/discovery');
  } catch (error) {
    discoveryState = null;
    const summary = $('#discovery-summary');
    if (summary) summary.textContent = `读取失败：${error.message}`;
    return;
  }
  renderDiscovery(fillForm);
}

function renderDiscovery(fillForm = false) {
  if (!discoveryState) return;
  const settings = discoveryState.settings || {};
  const list = discoveryState.instances || [];

  const summary = $('#discovery-summary');
  if (summary) {
    const parts = [];
    if (discoveryState.self_address) parts.push(`本节点 ${discoveryState.self_address}`);
    if (discoveryState.tree_size) parts.push(`网络节点 ${discoveryState.tree_size}`);
    parts.push(`已发现 ${list.length}`);
    if (discoveryState.last_run) parts.push(`上次扫描 ${formatDateTime(discoveryState.last_run)}`);
    if (discoveryState.last_error) parts.push(`错误：${discoveryState.last_error}`);
    summary.textContent = parts.join(' · ');
  }

  if (fillForm) {
    const setValue = (sel, v) => { const n = $(sel); if (n) n.value = v; };
    const setChecked = (sel, v) => { const n = $(sel); if (n) n.checked = !!v; };
    setChecked('#discovery-enabled', settings.enabled);
    setChecked('#discovery-autoconnect', settings.auto_connect);
    setValue('#discovery-interval', settings.interval_minutes || 5);
    setValue('#discovery-maxnodes', settings.max_nodes_per_run || 25);
    setValue('#discovery-lobbyport', settings.lobby_port || 38080);
    setValue('#discovery-seeds', (settings.seeds || []).join('\n'));
  }

  const body = $('#discovery-body');
  const empty = $('#discovery-empty');
  if (empty) empty.hidden = list.length > 0;
  if (body) {
    body.innerHTML = list.map((item) => `<tr>`
      + `<td><strong>${escapeHTML(item.name || '（未命名）')}</strong></td>`
      + `<td><span class="endpoint">${escapeHTML(item.address)}</span></td>`
      + `<td><span class="endpoint">${escapeHTML(item.peer_uri || '—')}</span></td>`
      + `<td>${item.jumper ? '直连加速' : '—'}</td>`
      + `<td><span class="badge ${item.connected ? 'running' : ''}">${item.connected ? '已直连' : '已发现'}</span></td>`
      + `</tr>`).join('');
  }
}

function formDiscovery() {
  return {
    enabled: $('#discovery-enabled').checked,
    auto_connect: $('#discovery-autoconnect').checked,
    interval_minutes: Number($('#discovery-interval').value) || 5,
    max_nodes_per_run: Number($('#discovery-maxnodes').value) || 25,
    lobby_port: Number($('#discovery-lobbyport').value) || 38080,
    seeds: $('#discovery-seeds').value.split('\n').map(line => line.trim()).filter(Boolean),
  };
}

async function saveJumper() {
  jumperFeedback('正在应用…');
  try {
    jumperState = await request('/api/jumper', { method: 'PUT', body: JSON.stringify(formJumper()) });
    renderJumper(true);
    jumperFeedback('配置已应用', true);
  } catch (error) {
    jumperFeedback(error.message);
  }
}

async function startJumper() {
  jumperFeedback('正在启动…');
  try {
    jumperState = await request('/api/jumper/start', { method: 'POST', body: JSON.stringify(formJumper()) });
    renderJumper(true);
    jumperFeedback('已启动直连加速', true);
  } catch (error) {
    jumperFeedback(error.message);
  }
}

async function stopJumper() {
  jumperFeedback('正在停止…');
  try {
    jumperState = await request('/api/jumper/stop', { method: 'POST' });
    renderJumper(true);
    jumperFeedback('已停止直连加速', true);
  } catch (error) {
    jumperFeedback(error.message);
  }
}

async function clearJumperLogs() {
  try {
    jumperState = await request('/api/jumper/logs/clear', { method: 'POST' });
    renderJumper();
  } catch (error) {
    jumperFeedback(error.message);
  }
}

function showPage(page) {
  document.querySelectorAll('.page-view').forEach(view => view.classList.toggle('active', view.id === `${page}-page`));
  document.querySelectorAll('.nav-tab').forEach(tab => tab.classList.toggle('active', tab.dataset.page === page));

  if (page === 'monitor') {
    refreshMonitor(true);
    if (monitorTimer) clearInterval(monitorTimer);
    monitorTimer = setInterval(refreshMonitor, 10000);
  } else if (monitorTimer) {
    clearInterval(monitorTimer);
    monitorTimer = null;
  }

  if (page === 'jumper') {
    loadJumper(true);
    loadDiscovery(true);
    if (jumperTimer) clearInterval(jumperTimer);
    jumperTimer = setInterval(() => loadJumper(false), 5000);
    if (discoveryTimer) clearInterval(discoveryTimer);
    discoveryTimer = setInterval(() => loadDiscovery(false), 15000);
  } else {
    if (jumperTimer) {
      clearInterval(jumperTimer);
      jumperTimer = null;
    }
    if (discoveryTimer) {
      clearInterval(discoveryTimer);
      discoveryTimer = null;
    }
  }
}

async function refreshMonitor(force = false) {
  const now = Date.now();
  if (!force && now - lastMonitorAt < 8000) return;
  lastMonitorAt = now;
  try {
    node = await request('/api/node');
    renderNodeBand();
    renderMonitorNode();
    renderMonitorPeers();
    await loadInterfaces();
    renderEvents();
    const keys = ['__all__', ...rules.map(r => r.id)].map(encodeURIComponent).join(',');
    const seriesResp = await request(`/api/metrics/series?window=${monitorRange}&rules=${keys}`);
    renderTrafficChart(seriesResp);
    renderConnChart(seriesResp);
  } catch (error) {
    const status = $('#network-status-text');
    if (status) status.textContent = `监控数据读取失败：${error.message}`;
  }
}

// ── 整机网卡流量 ──────────────────────────────────────────────
async function loadInterfaces(all = netdevShowAll) {
  try {
    netdev = await request(all ? '/api/interfaces?limit=0' : '/api/interfaces');
  } catch (error) {
    netdev = { available: false, error: error.message, interfaces: [] };
  }
  renderInterfaces();
}

function renderInterfaces() {
  if (!netdev) return;
  const all = netdev.interfaces || [];
  const shown = netdevShowAll ? all : all.slice(0, 20);
  const body = $('#netdev-body');
  const empty = $('#netdev-empty');
  const totalEl = $('#netdev-total');
  const toggle = $('#netdev-toggle');

  if (!netdev.available) {
    if (body) body.replaceChildren();
    if (totalEl) totalEl.innerHTML = '';
    if (toggle) toggle.hidden = true;
    if (empty) {
      empty.hidden = false;
      const span = empty.querySelector('span');
      if (span) span.textContent = netdev.error || '整机网卡统计依赖 Linux 的 /proc/net/dev。';
    }
    return;
  }
  if (empty) empty.hidden = true;

  if (totalEl) {
    const total = netdev.total || {};
    const rows = [
      ['总速率（入/出）', `${formatRate(total.rx_rate_bps || 0)} / ${formatRate(total.tx_rate_bps || 0)}`],
      ['累计（入/出）', `${formatBytes(total.rx_bytes || 0)} / ${formatBytes(total.tx_bytes || 0)}`],
      ['接口数', `${netdev.interface_count || 0}${shown.length < all.length ? `（列表显示前 ${shown.length}）` : ''}`],
      ['错误/丢包', String((total.rx_errors || 0) + (total.tx_errors || 0) + (total.rx_dropped || 0) + (total.tx_dropped || 0))],
      ['采样时间', formatDateTime(netdev.updated_at)],
    ];
    totalEl.innerHTML = rows
      .map(([label, value]) => `<div class="kv"><span class="kv-label">${label}</span><span>${value}</span></div>`)
      .join('');
  }

  if (body) {
    body.innerHTML = shown.map((iface) => {
      const flags = [iface.loopback ? 'loopback' : '', iface.overlay ? 'yggdrasil' : ''].filter(Boolean).join(' · ');
      const problems = (iface.rx_errors || 0) + (iface.tx_errors || 0) + (iface.rx_dropped || 0) + (iface.tx_dropped || 0);
      return `<tr>`
        + `<td><span class="endpoint">${escapeHTML(iface.name)}</span>${flags ? `<span class="hint">${flags}</span>` : ''}</td>`
        + `<td><span class="badge ${iface.up ? 'running' : ''}">${iface.up ? 'UP' : 'DOWN'}</span></td>`
        + `<td>${formatRate(iface.rx_rate_bps || 0)} / ${formatRate(iface.tx_rate_bps || 0)}</td>`
        + `<td>${formatBytes(iface.rx_bytes || 0)} / ${formatBytes(iface.tx_bytes || 0)}</td>`
        + `<td>${problems > 0 ? `<span class="error-text">${problems}</span>` : '0'}</td>`
        + `</tr>`;
    }).join('');
  }

  if (toggle) {
    const total = netdev.interface_count || all.length;
    toggle.hidden = total <= all.length && !netdevShowAll;
    toggle.textContent = netdevShowAll ? '只看流量最高的' : `显示全部（${total}）`;
  }
}

function renderMonitorNode() {
  $('#m-node-address').textContent = node.address || '—';
  $('#m-node-subnet').textContent = node.subnet || '—';
  $('#m-node-uptime').textContent = node.available ? formatUptime(node.uptime) : (node.error || '不可用');
  $('#m-node-rate').textContent = `${formatRate(node.in_rate_bps || 0)} / ${formatRate(node.out_rate_bps || 0)}`;
  $('#m-node-bytes').textContent = `${formatBytes(node.bytes_in || 0)} / ${formatBytes(node.bytes_out || 0)}`;
  $('#m-node-peers').textContent = (node.peers || []).length;
  $('#m-node-sessions').textContent = node.session_count ?? '—';
  $('#m-node-routes').textContent = node.route_count ?? '—';
}

function renderMonitorPeers() {
  const body = $('#monitor-peer-body');
  if (!body) return;
  body.replaceChildren();
  const peers = node.peers || [];
  $('#monitor-peer-empty').hidden = peers.length > 0;
  for (const peer of peers) {
    const row = document.createElement('tr');
    const latency = peer.latency_ms != null
      ? `<span class="peer-latency">${formatLatency(peer.latency_ms)}</span>`
      : '<span class="peer-latency muted">未测速</span>';
    row.innerHTML = `<td><code class="endpoint">${escapeHTML(peer.ip || '—')}</code></td><td><span class="endpoint">${escapeHTML(peer.source || '—')}</span></td><td>${formatUptime(peer.uptime)}</td><td>${latency}</td>`;
    body.appendChild(row);
  }
}

async function renderEvents() {
  try {
    const events = await request('/api/events?limit=40');
    const list = $('#event-list');
    if (!list) return;
    $('#event-empty').hidden = events.length > 0;
    list.replaceChildren();
    for (const event of events) {
      const li = document.createElement('li');
      li.className = `event event-${event.level || 'info'}`;
      li.innerHTML = `<span class="event-time">${formatClock(event.t)}</span><span class="event-cat">${escapeHTML(event.category || '')}</span><span class="event-msg">${escapeHTML(event.message)}</span>`;
      list.appendChild(li);
    }
  } catch (error) {
    // silent: events are best-effort
  }
}

function renderTrafficChart(seriesResp) {
  const sel = $('#monitor-rule-select');
  if (!sel) return;
  const currentKey = sel.value || '__all__';
  const options = [
    ['__all__', '总流量'],
    ...rules.map(r => [r.id, r.name]),
  ];
  const html = options.map(([key, label]) => `<option value="${escapeHTML(key)}">${escapeHTML(label)}</option>`).join('');
  if (sel.innerHTML !== html) {
    sel.innerHTML = html;
    sel.value = options.some(([key]) => key === currentKey) ? currentKey : '__all__';
  }
  const samples = seriesResp.series[sel.value] || [];
  const interval = seriesResp.interval_s;
  const current = currentRates(samples, interval);
  const legend = $('#traffic-legend');
  if (legend) legend.innerHTML = `<span class="legend in">入 ${formatRate(current.in)}</span><span class="legend out">出 ${formatRate(current.out)}</span>`;
  drawChart($('#traffic-chart'), {
    series: [
      { points: rates(samples, interval, 'in'), color: cssVar('--color-in'), fill: true, label: '入' },
      { points: rates(samples, interval, 'out'), color: cssVar('--color-out'), fill: false, label: '出' },
    ],
    formatY: (v) => formatRate(v),
  });
}

function renderConnChart(seriesResp) {
  const samples = seriesResp.series.__all__ || [];
  const active = samples.map((s) => ({ t: s.t, v: s.active }));
  const current = samples.length ? samples[samples.length - 1].active : 0;
  const el = $('#conn-current');
  if (el) el.textContent = `当前 ${current}`;
  const legend = $('#conn-legend');
  if (legend) legend.innerHTML = '<span class="legend active">活跃连接</span>';
  drawChart($('#conn-chart'), {
    series: [{ points: active, color: cssVar('--color-active'), fill: true, label: '活跃' }],
    formatY: (v) => `${Math.round(v)}`,
  });
}

function escapeHTML(value) { const node = document.createElement('span'); node.textContent = value; return node.innerHTML; }
function currentPeers() { return peerCandidates.filter(peer => peer.enabled).map(peer => peer.address); }
function setPeers(peers) {
  for (const peer of peers || []) upsertPeer({ address: peer, source: '配置', enabled: true });
  for (const candidate of peerCandidates) candidate.enabled = (peers || []).includes(candidate.address);
  renderPeerCandidates();
}

async function persistPeerCandidates() {
  peerCandidates = await request('/api/peer-candidates', { method: 'PUT', body: JSON.stringify(peerCandidates) });
  renderPeerCandidates();
}

function upsertPeer(peer) {
  peer.address = (peer.address || '').trim();
  if (!peer.address) return false;
  const existing = peerCandidates.find(candidate => candidate.address === peer.address);
  if (existing) {
    Object.assign(existing, { ...peer, enabled: peer.enabled ?? existing.enabled });
  } else {
    peerCandidates.push({ source: '自定义', country: '', status: '', reliability: 0, latency: '未测速', enabled: false, ...peer });
  }
  return true;
}

function addPeer(address) {
  const peer = address.trim();
  if (!peer) return false;
  if (/\s/.test(peer)) {
    peerFeedback('Peer 地址不能包含空格或换行');
    return false;
  }
  upsertPeer({ address: peer, source: '自定义', enabled: true });
  renderPeerCandidates();
  persistPeerCandidates().catch(error => peerFeedback(error.message));
  return true;
}

function renderPeerCandidates() {
  const body = $('#peer-candidate-body'); body.replaceChildren();
  $('#peer-empty-state').hidden = peerCandidates.length > 0;
  for (const peer of peerCandidates) {
    const row = document.createElement('tr');
    const reliability = Number(peer.reliability) || 0;
    row.innerHTML = `<td><input type="checkbox" ${peer.enabled ? 'checked' : ''} aria-label="启用"></td><td>${escapeHTML(peer.source || '')}</td><td>${escapeHTML(peer.country || '')}</td><td><span class="endpoint">${escapeHTML(peer.address)}</span></td><td>${escapeHTML(peer.status || '')}${reliability > 0 ? ` · ${reliability}%` : ''}</td><td><span class="peer-latency">${escapeHTML(peer.latency || '未测速')}</span></td><td><button type="button" class="secondary">删除</button></td>`;
    row.querySelector('input').onchange = (event) => {
      peer.enabled = event.target.checked;
      persistPeerCandidates().catch(error => peerFeedback(error.message));
    };
    row.querySelector('button').onclick = () => {
      peerCandidates = peerCandidates.filter(candidate => candidate.address !== peer.address);
      renderPeerCandidates();
      persistPeerCandidates().then(() => peerFeedback('已删除候选节点', true)).catch(error => peerFeedback(error.message));
    };
    body.appendChild(row);
  }
}

async function measurePeerQueue(peers, onProgress, onMeasured) {
  const batchSize = 1;
  const measured = [];
  for (let index = 0; index < peers.length; index += batchSize) {
    const batch = peers.slice(index, index + batchSize);
    onProgress?.(index + 1, peers.length, batch[0]);
    const result = await request('/api/peers/measure', { method: 'POST', body: JSON.stringify({ peers: batch, timeout_ms: 1500 }) });
    measured.push(...result);
    onMeasured?.(result[0], index + 1, peers.length);
  }
  measured.sort((a, b) => {
    if (!a.latency_error && b.latency_error) return -1;
    if (a.latency_error && !b.latency_error) return 1;
    return (a.latency_ms || 0) - (b.latency_ms || 0);
  });
  return measured;
}

function addPublicPeers(peers) {
  for (const peer of peers || []) {
    upsertPeer({ address: peer.address, source: 'publicpeers', country: peer.country, status: peer.status, reliability: peer.reliability, enabled: false });
  }
  renderPeerCandidates();
}

function updatePeerMeasurement(result) {
  const peer = peerCandidates.find(candidate => candidate.address === result.address);
  if (!peer) return;
  peer.measured = true;
  peer.latency = result.latency_error ? result.latency_error : formatLatency(result.latency_ms);
  peer.latency_ms = result.latency_ms || 0;
  peer.latency_error = result.latency_error || '';
}

function sortPeerCandidatesByMeasurement() {
  peerCandidates.sort((a, b) => {
    if (a.measured && !b.measured) return -1;
    if (!a.measured && b.measured) return 1;
    if (!a.measured && !b.measured) return 0;
    if (!a.latency_error && b.latency_error) return -1;
    if (a.latency_error && !b.latency_error) return 1;
    return (a.latency_ms || 0) - (b.latency_ms || 0);
  });
}

function openDialog(rule = null) {
  $('#dialog-title').textContent = rule ? '编辑发布规则' : '新建发布规则';
  $('#rule-id').value = rule?.id || '';
  $('#rule-name').value = rule?.name || '';
  $('#listen-port').value = rule?.listen_port || '';
  $('#target-host').value = rule?.target_host || '';
  $('#target-port').value = rule?.target_port || '';
  $('#rule-enabled').checked = rule?.enabled ?? true;
  feedback(''); $('#rule-dialog').showModal();
}

function formRule() { return { name: $('#rule-name').value, listen_port: Number($('#listen-port').value), target_host: $('#target-host').value, target_port: Number($('#target-port').value), enabled: $('#rule-enabled').checked }; }
function setFeedback(selector, message, ok = false) {
  const node = $(selector);
  if (!node) return;
  node.textContent = message;
  node.classList.toggle('ok', ok);
}
function feedback(message, ok = false) { setFeedback('#form-feedback', message, ok); }
function peerFeedback(message, ok = false) { setFeedback('#peer-feedback', message, ok); }

$('#rule-form').onsubmit = async (event) => {
  event.preventDefault(); const id = $('#rule-id').value;
  try {
    await request(id ? `/api/rules/${id}` : '/api/rules', { method: id ? 'PUT' : 'POST', body: JSON.stringify(formRule()) });
    $('#rule-dialog').close(); await load();
  } catch (error) { feedback(error.message); }
};
$('#test-target').onclick = async () => { try { const result = await request('/api/test-target', { method: 'POST', body: JSON.stringify(formRule()) }); feedback(`连接成功，耗时 ${formatLatency(result.latency_ms)}`, true); } catch (error) { feedback(error.message); } };
$('#new-rule').onclick = () => openDialog();
$('#close-dialog').onclick = () => $('#rule-dialog').close();
$('#copy-address').onclick = async () => { if (nodeAddress) await navigator.clipboard.writeText(nodeAddress); };
document.querySelectorAll('.nav-tab').forEach(tab => { tab.onclick = () => showPage(tab.dataset.page); });
$('#reload-peers').onclick = async () => { peersLoaded = false; await loadPeerState(); };
$('#jumper-refresh').onclick = () => loadJumper(true);
$('#jumper-save').onclick = saveJumper;
$('#jumper-start').onclick = startJumper;
$('#jumper-stop').onclick = stopJumper;
$('#jumper-clear-logs').onclick = clearJumperLogs;
$('#netdev-toggle').onclick = () => { netdevShowAll = !netdevShowAll; loadInterfaces(netdevShowAll); };
$('#discovery-save').onclick = async () => {
  try {
    discoveryState = await request('/api/discovery', { method: 'PUT', body: JSON.stringify(formDiscovery()) });
    renderDiscovery(true);
    setFeedback('#discovery-feedback', '发现设置已保存', true);
  } catch (error) {
    setFeedback('#discovery-feedback', error.message);
  }
};
$('#discovery-scan').onclick = async () => {
  setFeedback('#discovery-feedback', '正在扫描，最多 90 秒…');
  try {
    discoveryState = await request('/api/discovery/scan', { method: 'POST' });
    renderDiscovery(true);
    setFeedback('#discovery-feedback', `扫描完成，已发现 ${(discoveryState.instances || []).length} 个实例`, true);
  } catch (error) {
    setFeedback('#discovery-feedback', error.message);
  }
};
$('#jumper-stun-default').onclick = () => {
  const servers = (jumperState && jumperState.default_stun_servers) || [];
  if (!servers.length) { jumperFeedback('默认列表不可用'); return; }
  $('#jumper-stun').value = servers.join('\n');
  jumperFeedback(`已填入 ${servers.length} 个实测可用的 STUN 服务器，记得点「保存并应用」`, true);
};

document.querySelectorAll('input[name="peer-mode"]').forEach((radio) => {
  radio.onchange = async () => {
    const mode = radio.value;
    try {
      if (mode === 'auto') {
        autoSettings = await request('/api/peers/auto-select', { method: 'POST', body: JSON.stringify(formAutoSettings()) });
        renderPeerMode('auto');
        const count = (autoSettings.last_selected || []).length;
        peerFeedback(`已切换到自动管理，已应用 ${count} 个节点`, true);
      } else {
        autoSettings = await request('/api/peers/auto-settings', { method: 'PUT', body: JSON.stringify({ enabled: false }) });
        renderPeerMode('manual');
        peerFeedback('已切换到手动管理', true);
      }
      await load();
    } catch (error) {
      renderPeerMode(mode);
      try {
        autoSettings = await request('/api/peers/auto-settings');
        renderAutoStatus();
      } catch (ignored) {
        // status refresh is best-effort
      }
      peerFeedback(error.message);
    }
  };
});

$('#auto-save').onclick = async () => {
  try {
    autoSettings = await request('/api/peers/auto-settings', { method: 'PUT', body: JSON.stringify(formAutoSettings()) });
    renderAutoStatus();
    peerFeedback('已保存自动中继设置', true);
  } catch (error) {
    peerFeedback(error.message);
  }
};

$('#auto-run-now').onclick = async () => {
  try {
    peerFeedback('正在测速并选择最佳节点...');
    autoSettings = await request('/api/peers/auto-select', { method: 'POST', body: JSON.stringify(formAutoSettings()) });
    renderAutoStatus();
    const count = (autoSettings.last_selected || []).length;
    peerFeedback(`已自动应用 ${count} 个节点`, true);
    await load();
  } catch (error) {
    peerFeedback(error.message);
  }
};
$('#refresh-peers').onclick = () => refreshMonitor(true);
$('#monitor-rule-select').onchange = () => refreshMonitor(true);
document.querySelectorAll('#monitor-range button').forEach(btn => {
  btn.onclick = () => {
    document.querySelectorAll('#monitor-range button').forEach(b => b.classList.toggle('active', b === btn));
    monitorRange = btn.dataset.range;
    refreshMonitor(true);
  };
});
$('#open-peer-dialog').onclick = () => {
  $('#peer-input').value = '';
  setFeedback('#peer-add-feedback', '');
  $('#peer-dialog').showModal();
};
$('#close-peer-dialog').onclick = () => $('#peer-dialog').close();
$('#cancel-peer-add').onclick = () => $('#peer-dialog').close();
$('#peer-add-form').onsubmit = (event) => {
  event.preventDefault();
  if (addPeer($('#peer-input').value)) {
    $('#peer-dialog').close();
    $('#peer-input').value = '';
    peerFeedback('已添加到中继列表，保存后生效', true);
  } else {
    setFeedback('#peer-add-feedback', '请输入有效 Peer 地址');
  }
};
$('#peer-input').onkeydown = (event) => {
  if (event.key === 'Enter') {
    event.stopPropagation();
  }
};
$('#peer-form').onsubmit = async (event) => {
  event.preventDefault();
  const peers = currentPeers();
  try {
    const result = await request('/api/peers', { method: 'PUT', body: JSON.stringify({ peers }) });
    setPeers(result.peers);
    await persistPeerCandidates();
    if (result.hot_reloaded) {
      peerFeedback('已保存并热加载到当前节点', true);
    } else {
      peerFeedback(`已保存，热加载失败：${result.hot_reload_error || '需要重启应用生效'}`);
    }
  } catch (error) {
    peerFeedback(error.message);
  }
};
$('#measure-peers').onclick = async () => {
  if (measuringPeers) return;
  if (peerCandidates.length === 0) {
    peerFeedback('请先添加或拉取 Peer');
    return;
  }
  const addresses = peerCandidates.map(peer => peer.address);
  peerFeedback(`正在排队测速 ${addresses.length} 个节点...`);
  measuringPeers = true;
  try {
    const measured = await measurePeerQueue(
      addresses,
      (done, total, address) => peerFeedback(`正在测速第 ${done}/${total} 个：${address}`),
      (result, done, total) => {
        updatePeerMeasurement(result);
        sortPeerCandidatesByMeasurement();
        renderPeerCandidates();
        peerFeedback(`已完成 ${done}/${total} 个，已测节点按延迟排序`, true);
      }
    );
    await persistPeerCandidates();
    const reachable = measured.filter(peer => !peer.latency_error).length;
    peerFeedback(`测速完成，${reachable}/${measured.length} 个节点可达，已按延迟排序`, true);
  } catch (error) {
    peerFeedback(error.message);
  } finally {
    measuringPeers = false;
  }
};
$('#load-public-peers').onclick = async () => {
  peerFeedback('正在拉取动态列表...');
  try {
    const peers = await request('/api/public-peers');
    addPublicPeers(peers);
    await persistPeerCandidates();
    peerFeedback(`已拉取 ${peers.length} 个在线节点，已加入候选列表`, true);
  } catch (error) {
    peerFeedback(error.message);
  }
};
async function toggleRule(rule) { try { await request(`/api/rules/${rule.id}/${rule.running ? 'stop' : 'start'}`, { method: 'POST' }); await load(); } catch (error) { alert(error.message); } }
async function deleteRule(rule) { if (!confirm(`删除规则“${rule.name}”？`)) return; try { await request(`/api/rules/${rule.id}`, { method: 'DELETE' }); await load(); } catch (error) { alert(error.message); } }
load(); setInterval(load, 3000);
