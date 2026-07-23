const $ = (selector) => document.querySelector(selector);
let rules = [];
let nodeAddress = '';
let peersLoaded = false;
let peerCandidates = [];
let measuringPeers = false;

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

function formatLatency(value) {
  if (value === undefined || value === null || Number.isNaN(Number(value))) return '未测速';
  const latency = Number(value);
  if (latency < 1) return `${latency.toFixed(2)} ms`;
  if (latency < 10) return `${latency.toFixed(1)} ms`;
  return `${Math.round(latency)} ms`;
}

async function load() {
  try {
    const [status, list, activeLatency] = await Promise.all([request('/api/status'), request('/api/rules'), request('/api/peers/active-latency')]);
    nodeAddress = status.address || '';
    $('#node-address').textContent = nodeAddress || '等待 Yggdrasil 建网';
    $('#network-state').classList.toggle('ready', status.ready);
    $('#network-status-text').textContent = status.network_status || (status.ready ? '节点已就绪' : '正在启动 Yggdrasil');
    $('#peer-delay').textContent = activeLatency.count ? `Peer 平均 ${formatLatency(activeLatency.avg_latency_ms)}` : '';
    rules = list;
    renderRules();
    if (!peersLoaded) await loadPeerState();
  } catch (error) {
    $('#network-status-text').textContent = `状态读取失败：${error.message}`;
  }
}

async function loadPeerState() {
  try {
    const [candidates, settings] = await Promise.all([request('/api/peer-candidates'), request('/api/peers')]);
    peerCandidates = candidates || [];
    setPeers(settings.peers || []);
    peersLoaded = true;
    peerFeedback(settings.config_available ? '已读取当前中继配置' : '配置生成后可编辑中继', true);
  } catch (error) {
    peerFeedback(`中继配置读取失败：${error.message}`);
  }
}

function renderRules() {
  const body = $('#rule-list'); body.replaceChildren();
  $('#empty-state').hidden = rules.length > 0;
  for (const rule of rules) {
    const row = document.createElement('tr');
    row.innerHTML = `<td><strong>${escapeHTML(rule.name)}</strong>${rule.last_error ? `<span class="error-text">${escapeHTML(rule.last_error)}</span>` : ''}</td>
      <td><span class="endpoint">[${escapeHTML(nodeAddress || '等待地址')}]:${rule.listen_port}</span></td>
      <td><span class="endpoint">${escapeHTML(rule.target_host)}:${rule.target_port}</span></td>
      <td><span class="badge ${rule.running ? 'running' : ''}">${rule.running ? '运行中' : '已停止'}</span></td>
      <td>${formatBytes(rule.bytes_in + rule.bytes_out)}</td>
      <td><div class="row-actions"><button title="${rule.running ? '停止' : '启动'}" data-action="toggle">${rule.running ? '■' : '▶'}</button><button title="编辑" data-action="edit">✎</button><button title="删除" data-action="delete">×</button></div></td>`;
    row.querySelector('[data-action="toggle"]').onclick = () => toggleRule(rule);
    row.querySelector('[data-action="edit"]').onclick = () => openDialog(rule);
    row.querySelector('[data-action="delete"]').onclick = () => deleteRule(rule);
    body.appendChild(row);
  }
  $('#running-count').textContent = rules.filter(rule => rule.running).length;
  $('#connection-count').textContent = rules.reduce((sum, rule) => sum + rule.connections, 0);
  $('#traffic-count').textContent = formatBytes(rules.reduce((sum, rule) => sum + rule.bytes_in + rule.bytes_out, 0));
}

function escapeHTML(value) { const node = document.createElement('span'); node.textContent = value; return node.innerHTML; }
function currentPeers() { return peerCandidates.filter(peer => peer.enabled).map(peer => peer.address); }
function setPeers(peers) {
  for (const peer of peers || []) upsertPeer({ address: peer, source: '配置', enabled: true });
  for (const candidate of peerCandidates) candidate.enabled = (peers || []).includes(candidate.address);
  renderPeerCandidates();
}

async function persistPeerCandidates() {
  peerCandidates = await request('/api/peer-candidates', { method:'PUT', body:JSON.stringify(peerCandidates) });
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
    const result = await request('/api/peers/measure', { method:'POST', body:JSON.stringify({ peers:batch, timeout_ms:1500 }) });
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

function showPage(page) {
  document.querySelectorAll('.page-view').forEach(view => view.classList.toggle('active', view.id === `${page}-page`));
  document.querySelectorAll('.nav-tab').forEach(tab => tab.classList.toggle('active', tab.dataset.page === page));
}

$('#rule-form').onsubmit = async (event) => {
  event.preventDefault(); const id = $('#rule-id').value;
  try {
    await request(id ? `/api/rules/${id}` : '/api/rules', { method: id ? 'PUT' : 'POST', body: JSON.stringify(formRule()) });
    $('#rule-dialog').close(); await load();
  } catch (error) { feedback(error.message); }
};
$('#test-target').onclick = async () => { try { const result = await request('/api/test-target', { method:'POST', body:JSON.stringify(formRule()) }); feedback(`连接成功，耗时 ${formatLatency(result.latency_ms)}`, true); } catch (error) { feedback(error.message); } };
$('#new-rule').onclick = () => openDialog();
$('#close-dialog').onclick = () => $('#rule-dialog').close();
$('#copy-address').onclick = async () => { if (nodeAddress) await navigator.clipboard.writeText(nodeAddress); };
document.querySelectorAll('.nav-tab').forEach(tab => { tab.onclick = () => showPage(tab.dataset.page); });
$('#reload-peers').onclick = async () => { peersLoaded = false; await loadPeerState(); };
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
    const result = await request('/api/peers', { method:'PUT', body:JSON.stringify({ peers }) });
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
async function toggleRule(rule) { try { await request(`/api/rules/${rule.id}/${rule.running ? 'stop' : 'start'}`, { method:'POST' }); await load(); } catch (error) { alert(error.message); } }
async function deleteRule(rule) { if (!confirm(`删除规则“${rule.name}”？`)) return; try { await request(`/api/rules/${rule.id}`, { method:'DELETE' }); await load(); } catch (error) { alert(error.message); } }
load(); setInterval(load, 3000);
