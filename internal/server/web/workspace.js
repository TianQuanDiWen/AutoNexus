// Workspace interactions. Native browser APIs only; bundled into the executable.
let latestStatus = { state: 'IDLE', tasks: [] };
let cachedTasks = [];
let currentTaskID = '';
let autoScroll = true;
let taskFilter = 'all';
let logEntries = [];
let logScope = '';
let pendingActions = new Set();
let drawerSnapshot = '';
let maaSnapshot = '';
let draggedTaskID = '';
let lastRenderedState = '';
let statusAvailable = false;
let logConnected = false;
let logLoadVersion = 0;
let confirmResolver = null;
let latestMCPConfig = null;
let latestRevealedMCPToken = '';
let mcpDirsDraft = [];
let mcpAuditEntries = [];
const stateLabels = { IDLE: '待命', PREPARE: '准备中', RUNNING: '运行中', COOLING: '冷却中', STOPPING: '正在停止', WAITING_SCHEDULE: '等待执行时间' };

function escapeHtml(str) {
  if (!str) return '';
  return String(str)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

// ---- 本地启动会话仅保存在当前浏览器窗口的 sessionStorage ----
const TOKEN_KEY = 'autonexus_token';
const SESSION_KEY = 'autonexus_local_session';
function getSessionToken() {
  try { return sessionStorage.getItem(SESSION_KEY) || ''; } catch { return ''; }
}
function isDesktopSession() { return !!getSessionToken(); }
function clearDesktopSession() {
  try { sessionStorage.removeItem(SESSION_KEY); } catch {}
}
function getAuthToken() {
  if (isDesktopSession()) return getSessionToken();
  try { return localStorage.getItem(TOKEN_KEY) || ''; } catch { return ''; }
}

async function initConsoleSession() {
  const ticket = new URLSearchParams(location.hash.slice(1)).get('ticket');
  if (!ticket) return false;
  // 先清除地址栏中的一次性票据，再兑换会话；刷新时复用 sessionStorage。
  history.replaceState(null, '', location.pathname + location.search);
  clearDesktopSession();
  try {
    const res = await fetch('/api/v1/auth/exchange', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({ticket})
    });
    if (!res.ok) throw new Error('登录票据无效');
    const data = await res.json();
    sessionStorage.setItem(SESSION_KEY, data.session_token);
  } catch {
    notifyUser('本地登录失败，请从托盘重新打开或输入访问密码', true);
  }
  return true;
}

// ---- 界面主题：auto 经 matchMedia 跟随系统 ----
function applyTheme() {
  const mode = (latestStatus && latestStatus.theme) || 'auto';
  let dark = mode === 'dark';
  if (mode !== 'dark' && mode !== 'light' && window.matchMedia) {
    dark = window.matchMedia('(prefers-color-scheme: dark)').matches;
  }
  const resolved = dark ? 'dark' : 'light';
  try { document.documentElement.dataset.theme = resolved; } catch (e) {}
  return resolved;
}
if (window.matchMedia) {
  try { window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', applyTheme); } catch (e) { /* 旧浏览器无 addEventListener */ }
}
function showAuthGate() {
  try {
    if (document.getElementById('authGate')) return;
    const overlay = document.createElement('div');
    overlay.id = 'authGate';
    overlay.style.cssText = 'position:fixed;inset:0;z-index:9999;background:rgba(10,12,20,.97);display:flex;align-items:center;justify-content:center;padding:24px;';
    overlay.innerHTML = '<div style="width:min(92vw,380px);background:#161a26;border:1px solid #2a3042;border-radius:14px;padding:28px;color:#e5e7eb;text-align:center;">'
      + '<div style="font-size:18px;font-weight:600;margin-bottom:6px;">访问验证</div>'
      + '<div style="font-size:13px;color:#9aa3b5;margin-bottom:18px;line-height:1.7;">输入访问密码，或从 AutoNexus 托盘重新打开</div>'
      + '<input id="authGateInput" type="password" placeholder="访问密码" autocomplete="current-password" style="width:100%;box-sizing:border-box;padding:10px 12px;border-radius:8px;border:1px solid #2a3042;background:#0d101a;color:#e5e7eb;font-size:14px;outline:none;">'
      + '<div id="authGateError" style="min-height:18px;font-size:12px;color:#f87171;margin:8px 0;"></div>'
      + '<button id="authGateSubmit" style="width:100%;padding:10px;border:none;border-radius:8px;background:#3b82f6;color:#fff;font-size:14px;cursor:pointer;">进入控制台</button>'
      + '</div>';
    (document.body || document.documentElement).appendChild(overlay);
    const input = document.getElementById('authGateInput');
    const btn = document.getElementById('authGateSubmit');
    const showError = msg => { const el = document.getElementById('authGateError'); if (el) el.textContent = msg; };
    async function submit() {
      const candidate = (input.value || '').trim();
      if (!candidate) return;
      btn.disabled = true;
      btn.textContent = '验证中...';
      try {
        // 用候选密码直接请求状态接口完成验证，通过后缓存到本地等效于配对
        const res = await fetch('/api/v1/status', { headers: { 'Authorization': 'Bearer ' + candidate } });
        if (res.ok) {
          try { localStorage.setItem(TOKEN_KEY, candidate); } catch (e) {}
          location.reload();
          return;
        }
        showError(res.status === 401 ? '密码不正确，请重试' : `验证失败 (${res.status})`);
      } catch (e) {
        showError('网络错误，请重试');
      }
      btn.disabled = false;
      btn.textContent = '进入控制台';
    }
    btn.addEventListener('click', submit);
    input.addEventListener('keydown', e => { if (e.key === 'Enter') submit(); });
    if (input.focus) input.focus();
  } catch (e) { /* 测试环境无完整 DOM */ }
}

function formatCommandLine(args) {
  if (!args || !args.length) return '';
  return args.map(arg => {
    if (arg === '') return '""';
    if (/[\s"]/.test(arg)) {
      let escaped = arg.replace(/"/g, '\\"');
      const trailing = escaped.match(/\\+$/);
      if (trailing) {
        escaped += trailing[0];
      }
      return `"${escaped}"`;
    }
    return arg;
  }).join(' ');
}

function stripWrappingQuotes(str) {
  if (!str) return '';
  str = str.trim();
  if ((str.startsWith('"') && str.endsWith('"')) || (str.startsWith("'") && str.endsWith("'"))) {
    return str.slice(1, -1).trim();
  }
  return str;
}

function parseCommandLine(cmdStr) {
  if (!cmdStr || !cmdStr.trim()) return [];
  const args = [];
  let current = '';
  let inQuote = false;
  let quoteChar = '';
  let hasToken = false;
  let i = 0;

  while (i < cmdStr.length) {
    const c = cmdStr[i];
    if (!inQuote && /\s/.test(c)) {
      if (hasToken) {
        args.push(current);
        current = '';
        hasToken = false;
      }
      i++;
      continue;
    }

    if (c === '\\') {
      let slashes = 0;
      while (i < cmdStr.length && cmdStr[i] === '\\') {
        slashes++;
        i++;
      }
      if (i < cmdStr.length && (cmdStr[i] === '"' || cmdStr[i] === "'") && (inQuote ? cmdStr[i] === quoteChar : true)) {
        current += '\\'.repeat(Math.floor(slashes / 2));
        if (slashes % 2 === 1) {
          current += cmdStr[i];
          hasToken = true;
          i++;
        }
      } else {
        current += '\\'.repeat(slashes);
        hasToken = true;
      }
      continue;
    }

    if (!inQuote && (c === '"' || c === "'")) {
      inQuote = true;
      quoteChar = c;
      hasToken = true;
      i++;
    } else if (inQuote && c === quoteChar) {
      inQuote = false;
      quoteChar = '';
      i++;
    } else {
      current += c;
      hasToken = true;
      i++;
    }
  }

  if (hasToken) {
    args.push(current);
  }
  return args;
}

function notifyUser(message, error = false) {
  const item = document.createElement('div');
  item.className = 'toast' + (error ? ' error' : '');
  item.setAttribute('role', error ? 'alert' : 'status');
  item.textContent = message;
  document.getElementById('toastRegion').appendChild(item);
  setTimeout(() => item.remove(), error ? 8000 : 3500);
}

function confirmAction(message) {
  if (confirmResolver) return Promise.resolve(false);
  document.getElementById('confirmMessage').textContent = message;
  document.getElementById('confirmModal').style.display = 'flex';
  return new Promise(resolve => { confirmResolver = resolve; });
}
function finishConfirmation(accepted) {
  document.getElementById('confirmModal').style.display = 'none';
  const resolve = confirmResolver;
  confirmResolver = null;
  resolve?.(accepted);
}

async function requestAPI(url, options = {}) {
  const token = getAuthToken();
  if (token) {
    options = Object.assign({}, options);
    options.headers = Object.assign({}, options.headers, { 'Authorization': 'Bearer ' + token });
  }
  const response = await fetch(url, options);
  let data;
  try { data = await response.json(); } catch { data = {}; }
  if (response.status === 401) {
    clearDesktopSession();
    showAuthGate();
  }
  if (!response.ok) throw new Error(data.error || `请求失败 (${response.status})`);
  return data;
}

async function performAction(key, url, options, message) {
  if (pendingActions.has(key)) return;
  pendingActions.add(key);
  updateControls();
  try {
    await requestAPI(url, options);
    if (message) notifyUser(message);
    return await fetchStatus();
  } catch (error) {
    notifyUser(error.message || '连接失败，请重试', true);
    return false;
  } finally {
    pendingActions.delete(key);
    updateControls();
  }
}

function updateControls() {
  renderQueueSchedule();
  const busy = latestStatus.state !== 'IDLE';
  const tasks = latestStatus.tasks || [];
  const force = document.getElementById('chkForceRun').checked;
  const count = tasks.filter(t => t.enabled && (force || !t.is_completed_today)).length;
  const start = document.getElementById('btnStart');
  start.disabled = !statusAvailable || busy || !count || pendingActions.has('start');
  start.textContent = pendingActions.has('start') ? '正在启动…' : busy ? '队列执行中' : `启动队列 · ${count} 项`;
  start.title = busy ? '请等待当前调度结束' : count ? '按队列顺序执行' : '没有待执行的已启用任务';
  const stop = document.getElementById('btnStop');
  stop.disabled = !statusAvailable || !busy || latestStatus.state === 'STOPPING' || pendingActions.has('stop');
  stop.textContent = latestStatus.state === 'STOPPING' || pendingActions.has('stop') ? '正在停止…' : '停止队列';
  document.getElementById('runControl').dataset.state = latestStatus.state;
  document.getElementById('queueSummary').textContent = busy ? '' : `待执行 ${count} 项`;
  document.getElementById('runtimeDetails').hidden = !busy;
  const counts = {
    pending: tasks.filter(t => t.enabled && !t.is_completed_today).length,
    done: tasks.filter(t => t.is_completed_today).length,
    error: tasks.filter(t => t.last_success === false && !t.is_completed_today).length,
  };
  for (const [filter, label] of [['pending','待执行'],['done','已完成'],['error','异常']]) {
    const button = document.querySelector(`[data-filter="${filter}"]`);
    if (button) button.textContent = `${label} ${counts[filter]}`;
  }
  document.querySelectorAll('[data-idle-only]').forEach(button => {
    const id = button.closest('.task-card')?.dataset.taskId;
    const edge = button.dataset.action === 'up' && id === tasks[0]?.id || button.dataset.action === 'down' && id === tasks[tasks.length - 1]?.id;
    button.disabled = !statusAvailable || busy || pendingActions.size > 0 || edge;
  });
}

function updateConnectionIndicator() {
  const text = !statusAvailable ? '状态连接中断' : !logConnected ? '日志重连中' : '已连接';
  const limited = statusAvailable && isDesktopSession() && latestStatus.auth_required === false;
  document.getElementById('wsText').textContent = limited ? text + ' · 普通权限，部分任务可能受限' : text;
  document.getElementById('wsDot').className = statusAvailable && logConnected ? 'dot connected' : 'dot';
  const refresh = document.getElementById('btnRefreshLogs');
  if (refresh) refresh.hidden = !logScope && logConnected;
}

function formatElapsed(seconds) {
  seconds = Math.max(0, Number(seconds) || 0);
  const h = Math.floor(seconds / 3600), m = Math.floor((seconds % 3600) / 60), s = seconds % 60;
  if (h) return `${h}小时${m}分${s}秒`;
  if (m) return `${m}分${s}秒`;
  return `${s}秒`;
}

function compactStartTime(value) {
  if (!value) return '未运行';
  const match = String(value).match(/^(\d{4})-(\d{2})-(\d{2}) (\d{2}:\d{2}:\d{2})$/);
  return match ? `${match[2]}-${match[3]} ${match[4]}` : value;
}

function taskSummaryLine(task) {
  const kind = task.is_maa ? `MAA · ${task.maa_config_name || '默认预设'}` : '外部程序';
  return task.last_duration ? `${kind} · 上次耗时 ${task.last_duration}` : kind;
}

function taskStartLabel(value) {
  return value ? `上次启动 ${compactStartTime(value)}` : '未运行';
}

function updateElapsedLabels(singleSeconds, totalSeconds) {
  const elapsedEl = document.getElementById('elapsedTime');
  if (elapsedEl) elapsedEl.textContent = `单项 ${formatElapsed(singleSeconds)}`;
  const totalElapsedEl = document.getElementById('totalElapsedTime');
  if (totalElapsedEl) totalElapsedEl.textContent = `总计 ${formatElapsed(totalSeconds)}`;
}

function renderStatus(data) {
  const previousStart = latestStatus.tasks?.find(task => task.id === logScope)?.last_start_time;
  latestStatus = data;
  statusAvailable = true;
  currentTaskID = data.current_task_id || '';

  const stateBadge = document.getElementById('stateBadge');
  if (stateBadge) {
    stateBadge.textContent = stateLabels[data.state] || data.state;
    stateBadge.className = `badge badge-${data.state}`;
  }

  const nameEl = document.getElementById('currentTaskName');
  if (nameEl) nameEl.textContent = data.current_task_name || '无运行中任务';

  const seconds = data.elapsed_seconds || 0;
  updateElapsedLabels(seconds, data.total_elapsed_seconds);

  const progEl = document.getElementById('progressText');
  if (progEl) {
    const idx = (data.tasks || []).findIndex(t => t.id === data.current_task_id);
    progEl.textContent = data.current_task_id && idx >= 0 ? `第 ${idx + 1} 项` : '—';
  }

  const cdBox = document.getElementById('cooldownBox');
  if (cdBox) {
    if (data.state === 'COOLING' && data.cooldown_remaining > 0) {
      cdBox.style.display = 'block';
      const cdSec = document.getElementById('cooldownSec');
      if (cdSec) cdSec.textContent = `${data.cooldown_remaining}s`;
    } else {
      cdBox.style.display = 'none';
    }
  }

  const waitBox = document.getElementById('waitScheduleBox');
  if (waitBox) {
    if (data.state === 'WAITING_SCHEDULE' && data.schedule_wait_remaining > 0) {
      waitBox.style.display = 'block';
      const targetEl = document.getElementById('waitTargetTime');
      if (targetEl) targetEl.textContent = data.schedule_wait_target || '04:00';
      const remSec = data.schedule_wait_remaining;
      const h = Math.floor(remSec / 3600);
      const m = Math.floor((remSec % 3600) / 60);
      const s = remSec % 60;
      let timeText = `${remSec}s`;
      if (h > 0) timeText = `${h}h ${m}m ${s}s`;
      else if (m > 0) timeText = `${m}m ${s}s`;
      const waitSec = document.getElementById('waitScheduleSec');
      if (waitSec) waitSec.textContent = timeText;
    } else {
      waitBox.style.display = 'none';
    }
  }

  const tasksStr = JSON.stringify(data.tasks);
  if (tasksStr !== JSON.stringify(cachedTasks)) {
    cachedTasks = data.tasks || [];
    renderTaskList(cachedTasks);
  } else if (lastRenderedState !== `${data.state}:${data.current_task_id}`) {
    renderTaskList(cachedTasks);
  }
  lastRenderedState = `${data.state}:${data.current_task_id}`;

  updateControls();
  const nextStart = data.tasks?.find(task => task.id === logScope)?.last_start_time;
  if (logScope && previousStart !== nextStart) selectTaskLogs(logScope);
}

async function fetchStatus() {
  try {
    const status = await requestAPI('/api/v1/status');
    if (status.local_session === false) clearDesktopSession();
    renderStatus(status);
    updateSecurityHint();
    applyTheme();
    updateConnectionIndicator();
    return true;
  } catch {
    statusAvailable = false;
    updateConnectionIndicator();
    updateControls();
    return false;
  }
};

function setTaskFilter(filter) {
  taskFilter = filter;
  document.querySelectorAll('[data-filter]').forEach(button => {
    button.classList.toggle('selected', button.dataset.filter === filter);
    button.setAttribute('aria-pressed', button.dataset.filter === filter);
  });
  renderTaskList(cachedTasks);
  document.getElementById('taskList').scrollTop = 0;
}

function renderTaskList(tasks) {
  const container = document.getElementById('taskList');
  const previousScroll = container.scrollTop;
  const openMenuID = container.querySelector('.task-more[open]')?.closest('.task-card')?.dataset.taskId;
  container.replaceChildren();
  document.getElementById('taskCount').textContent = `${tasks.length} 项任务`;
  const visible = tasks.map((task, index) => ({ task, index })).filter(({task}) => taskFilter === 'all' || (taskFilter === 'pending' && task.enabled && !task.is_completed_today) || (taskFilter === 'done' && task.is_completed_today) || (taskFilter === 'error' && task.last_success === false && !task.is_completed_today));
  if (!visible.length) {
    const empty = document.createElement('div');
    empty.className = 'empty-hint';
    empty.textContent = tasks.length ? '当前筛选下没有任务' : '还没有任务，点击「添加任务」选择一个程序开始。';
    container.appendChild(empty);
  }
  visible.forEach(({task: t, index}) => {
    const active = t.id === currentTaskID;
    const failed = t.last_success === false && !t.is_completed_today;
    const label = active ? stateLabels[latestStatus.state] || '执行中' : !t.enabled ? '未启用' : t.is_completed_today ? '今日已完成' : failed ? '执行失败' : '待执行';
    const card = document.createElement('article');
    card.className = `task-card${active ? ' active' : ''}${!t.enabled ? ' disabled' : ''}${logScope === t.id ? ' selected-log' : ''}`;
    card.dataset.taskId = t.id;
    card.innerHTML = `<div class="task-top">
      <span class="task-index" title="拖动调整队列顺序">${String(index + 1).padStart(2, '0')}</span>
      <div class="task-info"><div class="task-name" title="${escapeHtml(t.name || t.id)}">${escapeHtml(t.name || t.id)}</div><div class="task-sub">${escapeHtml(taskSummaryLine(t))}</div><div class="task-start" title="${escapeHtml(t.last_start_time || '未运行')}">${escapeHtml(taskStartLabel(t.last_start_time))}</div></div>
      <span class="task-state ${active ? 'running' : failed ? 'error' : t.is_completed_today ? 'done' : ''}">${label}</span>
      <label class="switch"><input type="checkbox" aria-label="参与队列：${escapeHtml(t.name || t.id)}" ${t.enabled ? 'checked' : ''}><span class="slider"></span></label>
    </div>
    ${failed ? `<details class="task-error"><summary>${escapeHtml(t.last_error || '执行异常，请查看任务日志')}</summary><p>${escapeHtml(t.last_error || '执行异常，请查看任务日志')}</p></details>` : ''}
    <div class="task-footer">
      <div class="task-actions"><button class="btn btn-secondary btn-sm" data-action="run" data-idle-only>运行</button><button class="btn btn-secondary btn-sm" data-action="config">配置</button><button class="btn btn-secondary btn-sm" data-action="logs">日志</button>
      <details class="task-more"><summary class="btn btn-secondary btn-sm" aria-label="更多任务操作">•••</summary><div class="more-menu"><button data-action="edit">启动设置</button><button data-action="up" data-idle-only ${index === 0 ? 'disabled' : ''}>上移一位</button><button data-action="down" data-idle-only ${index === tasks.length - 1 ? 'disabled' : ''}>下移一位</button><button data-action="delete" style="color:var(--pill-err-text)">删除任务</button></div></details></div></div>`;
    card.querySelector('input').onchange = async event => {
      const checkbox = event.target;
      checkbox.disabled = true;
      await performAction(`toggle:${t.id}`, `/api/v1/tasks/${encodeURIComponent(t.id)}/toggle`, { method:'POST' }, '队列参与状态已更新');
      checkbox.checked = !!cachedTasks.find(task => task.id === t.id)?.enabled;
      checkbox.disabled = false;
    };
    const actions = { run: () => runSingleTask(t.id), config: () => t.is_maa ? openMAAConfigModal(t.id) : openTaskModal(t), logs: () => selectTaskLogs(t.id), edit: () => openTaskModal(t), up: () => moveTask(index,-1), down: () => moveTask(index,1), delete: () => deleteTaskByIndex(index) };
    const menu = card.querySelector('.task-more');
    menu.open = openMenuID === t.id;
    menu.addEventListener('toggle', () => positionMoreMenu(menu));
    card.querySelectorAll('[data-action]').forEach(button => { button.onclick = () => { menu.open = false; actions[button.dataset.action](); }; });
    // Dragging starts on the handle only, preserving text selection and controls.
    const handle = card.querySelector('.task-index');
    handle.draggable = latestStatus.state === 'IDLE' && taskFilter === 'all';
    handle.ondragstart = event => { draggedTaskID = t.id; event.dataTransfer.setData('text/plain', t.id); event.dataTransfer.effectAllowed = 'move'; card.classList.add('dragging'); };
    handle.ondragend = () => { draggedTaskID = ''; card.classList.remove('dragging'); };
    card.ondragover = event => { if (draggedTaskID && latestStatus.state === 'IDLE' && taskFilter === 'all') event.preventDefault(); };
    card.ondrop = event => {
      event.preventDefault();
      const from = cachedTasks.findIndex(task => task.id === draggedTaskID);
      const to = cachedTasks.findIndex(task => task.id === t.id);
      if (from >= 0 && to >= 0 && from !== to && latestStatus.state === 'IDLE') moveTask(from,to-from);
    };
    container.appendChild(card);
  });
  updateControls();
  container.scrollTop = previousScroll;
  container.querySelectorAll('[data-action=up]').forEach(button => { if (button.closest('.task-card').dataset.taskId === tasks[0]?.id) button.disabled = true; });
  container.querySelectorAll('[data-action=down]').forEach(button => { if (button.closest('.task-card').dataset.taskId === tasks[tasks.length-1]?.id) button.disabled = true; });
};

// Fixed menus stay clear of the independently scrolling task list's edges.
function positionMoreMenu(details) {
  if (!details.open) return;
  const menu = details.querySelector('.more-menu');
  const anchor = details.querySelector('summary').getBoundingClientRect();
  menu.style.position = 'fixed';
  menu.style.left = `${Math.max(8, Math.min(anchor.right - menu.offsetWidth, window.innerWidth - menu.offsetWidth - 8))}px`;
  const below = window.innerHeight - anchor.bottom - 8;
  menu.style.top = `${Math.max(8, below >= menu.offsetHeight ? anchor.bottom + 4 : anchor.top - menu.offsetHeight - 4)}px`;
}

function switchMobileView(view) {
  document.getElementById('workspace').dataset.view = view;
  document.querySelectorAll('[data-mobile-view]').forEach(button => { button.classList.toggle('selected',button.dataset.mobileView === view); button.setAttribute('aria-pressed',button.dataset.mobileView === view); });
  if (window.innerWidth <= 760) {
    if (view === 'logs') renderWorkspaceLogs();
    else document.querySelector('main').scrollTop = 0;
  }
}

function entryMatches(entry) {
  const query = document.getElementById('logSearch').value.toLowerCase();
  const stream = document.getElementById('logStream').value;
  return (!stream || entry.stream === stream) && (!query || `${entry.message || ''} ${entry.task_id || ''}`.toLowerCase().includes(query));
}

function createLogRow(entry) {
  const row = document.createElement('div');
  row.className = `log-line stream-${['stdout','stderr','system'].includes(entry.stream) ? entry.stream : 'stdout'}`;
  const time = document.createElement('span');
  time.className = 'log-time'; time.textContent = entry.timestamp || '';
  row.append(time,document.createTextNode((entry.task_id ? `[${entry.task_id}] ` : '') + (entry.message || '')));
  return row;
}

let renderedLogEntries = [];
function renderWorkspaceLogs() {
  const body = document.getElementById('terminalBody');
  const mobile = window.innerWidth <= 760;
  const scroller = mobile ? document.querySelector('main') : body;
  const oldScroll = scroller.scrollTop;
  const entries = logScope ? scopedLogEntries : logEntries;
  const filtered = entries.filter(entryMatches);
  const fragment = document.createDocumentFragment();
  const offset = filtered.length ? renderedLogEntries.indexOf(filtered[0]) : -1;
  let reused = offset < 0 ? 0 : Math.min(renderedLogEntries.length - offset, filtered.length);
  if (offset < 0 || !filtered.slice(0, reused).every((entry, i) => entry === renderedLogEntries[offset + i])) {
    body.replaceChildren();
    reused = 0;
  } else {
    for (let i = 0; i < offset; i++) body.firstChild.remove();
    while (body.childNodes.length > reused) body.lastChild.remove();
  }
  filtered.slice(reused).forEach(entry => fragment.appendChild(createLogRow(entry)));
  body.appendChild(fragment);
  renderedLogEntries = filtered;
  if (!filtered.length) {
    const hint = document.createElement('div'); hint.className = 'empty-hint';
    hint.textContent = entries.length ? '没有匹配的日志' : '暂无日志，运行任务后将在这里显示。'; body.appendChild(hint);
  }
  document.getElementById('logCount').textContent = `${filtered.length} / ${entries.length} 行${logScope ? ' · 最近一次运行 · 最多 1200 行' : ' · 最多保留 1200 行'}`;
  if (!mobile || document.getElementById('workspace').dataset.view === 'logs') {
    scroller.scrollTop = autoScroll ? scroller.scrollHeight : oldScroll;
  }
}
let scopedLogEntries = [];
function appendLog(entry) {
  logEntries.push(entry);
  if (logEntries.length > 1200) logEntries.shift();
  if (logScope && entry.task_id === logScope) {
    // A new run replaces the previous run's history in the task log endpoint.
    scopedLogEntries.push(entry);
    if (scopedLogEntries.length > 1200) scopedLogEntries.shift();
  }
  if (!logScope || entry.task_id === logScope) scheduleLogRender();
};
let logRenderPending = false;
function scheduleLogRender() {
  if (logRenderPending) return;
  logRenderPending = true;
  setTimeout(() => { logRenderPending = false; renderWorkspaceLogs(); }, 200);
}

async function selectTaskLogs(id = '') {
  const version = ++logLoadVersion;
  logScope = id;
  document.querySelectorAll('.task-card').forEach(card => {
    card.classList.toggle('selected-log', !!id && card.dataset.taskId === id);
  });
  updateConnectionIndicator();
  document.getElementById('logTaskSelect').value = id;
  const task = cachedTasks.find(t => t.id === id);
  document.getElementById('logTitle').textContent = task ? task.name || task.id : '实时日志';
  switchMobileView('logs');
  scopedLogEntries = [];
  renderWorkspaceLogs();
  if (!id) return;
  try {
    const data = await requestAPI(`/api/v1/tasks/${encodeURIComponent(id)}/logs`);
    if (version !== logLoadVersion) return;
    scopedLogEntries = (data.logs || []).slice(-1200);
    renderWorkspaceLogs();
  } catch (error) { if (version === logLoadVersion) notifyUser(error.message,true); }
}
const openTaskLogModal = selectTaskLogs;
function clearLogs() { if(logScope) scopedLogEntries=[]; else logEntries=[]; renderWorkspaceLogs(); };
function updateLogFollowControls() {
  const button = document.getElementById('btnAutoScroll');
  button.textContent = autoScroll ? '跟随最新' : '已暂停';
  button.setAttribute('aria-pressed', String(autoScroll));
  document.getElementById('btnResumeLogs').hidden = autoScroll;
}
function resumeLogFollow() { autoScroll = true; updateLogFollowControls(); renderWorkspaceLogs(); }
function toggleAutoScroll() { autoScroll = !autoScroll; updateLogFollowControls(); if(autoScroll) renderWorkspaceLogs(); }
async function copyWorkspaceLogs() {
  const entries = (logScope ? scopedLogEntries : logEntries).filter(entryMatches);
  try { await navigator.clipboard.writeText(entries.map(entry => `[${entry.timestamp || ''}] ${entry.message || ''}`).join('\n')); notifyUser('已复制当前筛选日志'); }
  catch { notifyUser('复制失败，请选中文本后手动复制',true); }
}

const startQueue = () => performAction('start',`/api/v1/queue/start?force=${document.getElementById('chkForceRun').checked}`,{method:'POST'},'已提交队列启动请求');
const stopQueue = () => performAction('stop','/api/v1/queue/stop',{method:'POST'},'已提交停止请求');
const skipWait = () => performAction('skip','/api/v1/queue/skip-wait',{method:'POST'},'已跳过等待');
const runSingleTask = id => performAction('run',`/api/v1/tasks/${encodeURIComponent(id)}/run`,{method:'POST'},'已提交任务启动请求');
async function moveTask(index, offset) {
  const target=index+offset;
  if(target<0 || target>=cachedTasks.length || latestStatus.state!=='IDLE') return;
  const tasks=[...cachedTasks]; tasks.splice(target,0,tasks.splice(index,1)[0]);
  await performAction('reorder','/api/v1/tasks/reorder',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_ids:tasks.map(t=>t.id)})},'队列顺序已更新');
};
function renderQueueSchedule(restoreTime = false) {
  const toggle = document.getElementById('chkAutoSchedule');
  const time = document.getElementById('inpScheduleTime');
  const tip = document.getElementById('nextScheduleTip');
  const pending = pendingActions.has('schedule');
  toggle.disabled = time.disabled = !statusAvailable || pending;
  document.getElementById('btnConfirmTodaySchedule').disabled = !statusAvailable || pending;
  document.getElementById('btnCancelTodaySchedule').disabled = !statusAvailable || pending;
  if (!statusAvailable) {
    tip.textContent = '调度状态暂不可用';
    dismissTodaySchedule();
  } else if (!pending) {
    toggle.checked = !!latestStatus.schedule_enabled;
    if (restoreTime || document.activeElement !== time) time.value = latestStatus.schedule_time || '04:05';
    tip.textContent = latestStatus.schedule_enabled
      ? `下次启动 ${latestStatus.schedule_next_run || ''}`.trim()
      : '未启用';
    const plan = latestStatus.today_schedule;
    document.getElementById('todayScheduleRow').hidden = !plan;
    document.getElementById('todayScheduleTip').textContent = plan ? `今日调度：${plan.slice(11)}` : '';
    const suggestion = latestStatus.today_schedule_suggestion;
    const popover = document.getElementById('todaySchedulePopover');
    if (!suggestion || popover.dataset.date !== suggestion.slice(0,10)) {
      dismissTodaySchedule();
    } else if (!popover.hidden) {
      renderTodaySchedulePrompt();
    }
  }
}

function renderTodaySchedulePrompt() {
  const count = (latestStatus.tasks || []).filter(t => t.enabled && !t.is_completed_today).length;
  document.getElementById('todaySchedulePrompt').textContent = `今日还有 ${count} 项任务未完成`;
}

function dismissTodaySchedule() {
  document.getElementById('todaySchedulePopover').hidden = true;
}

async function updateScheduleConfig(fromToggle = false) {
  const toggle = document.getElementById('chkAutoSchedule');
  const time = document.getElementById('inpScheduleTime');
  const enabling = fromToggle && toggle.checked && !latestStatus.schedule_enabled;
  const saved = await performAction('schedule', '/api/v1/schedule', {
    method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({schedule_enabled: toggle.checked, schedule_time: time.value || latestStatus.schedule_time || '04:05'}),
  }, '每日调度已保存');
  renderQueueSchedule(true);
  const suggestion = latestStatus.today_schedule_suggestion;
  if (enabling && saved && statusAvailable && suggestion) {
    const popover = document.getElementById('todaySchedulePopover');
    popover.dataset.date = suggestion.slice(0,10);
    document.getElementById('inpTodayScheduleTime').value = suggestion.slice(11);
    renderTodaySchedulePrompt();
    popover.hidden = false;
  }
}

async function saveTodaySchedule(value) {
  const saved = await performAction('schedule', '/api/v1/schedule/today', {
    method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({today_schedule: value}),
  }, value ? '今日调度已安排' : '今日调度已取消');
  if (saved) dismissTodaySchedule();
}

function confirmTodaySchedule() {
  const time = document.getElementById('inpTodayScheduleTime').value;
  if (!time) { notifyUser('请选择今日执行时间', true); return; }
  return saveTodaySchedule(`${document.getElementById('todaySchedulePopover').dataset.date} ${time}`);
}

async function updateAuthToken() {
  const input = document.getElementById('inpAuthToken');
  const token = (input.value || '').trim();
  if (token && token.length < 6) { notifyUser('访问密码至少需要 6 位', true); return; }
  if (!token) { notifyUser('请输入新密码；如需取消密码请点「清除」', true); return; }
  input.disabled = true;
  try {
    await requestAPI('/api/v1/auth/token', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token }) });
    // 桌面端始终使用内存会话令牌，改密后不写入 localStorage；普通浏览器即时切换到新密码以避免 401
    try {
      if (isDesktopSession()) localStorage.removeItem(TOKEN_KEY);
      else localStorage.setItem(TOKEN_KEY, token);
    } catch (e) {}
    input.value = '';
    notifyUser('访问密码已更新，其他设备需重新验证');
    await fetchStatus();
  } catch (error) {
    notifyUser(error.message || '保存失败，请重试', true);
  } finally {
    input.disabled = false;
    updateSecurityHint();
  }
};

async function clearAuthToken() {
  const message = latestStatus.auth_required
    ? '确定清除访问密码？清除后仅本机桌面可访问控制台。'
    : '确定清除访问密码？清除后局域网内所有设备都可直接访问本控制台。';
  if (!(await confirmAction(message))) return;
  try {
    await requestAPI('/api/v1/auth/token', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token: '' }) });
    try { localStorage.removeItem(TOKEN_KEY); } catch (e) {}
    notifyUser('访问密码已清除');
    await fetchStatus();
  } catch (error) {
    notifyUser(error.message || '操作失败，请重试', true);
  }
  updateSecurityHint();
};

function openSettingsModal() {
  const chkLAN = document.getElementById('chkLANAccess');
  if (chkLAN) chkLAN.checked = !!latestStatus.lan_enabled;
  const selTheme = document.getElementById('selTheme');
  if (selTheme) selTheme.value = (latestStatus && latestStatus.theme) || 'auto';
  updateSecurityHint();
  document.getElementById('settingsModal').style.display = 'flex';
  return updateLogonStartup();
};
function closeSettingsModal() {
  document.getElementById('settingsModal').style.display = 'none';
};

async function updateLogonStartup(enabled = null) {
  if (!isDesktopSession()) return;
  const row = document.getElementById('logonStartupSetting');
  if (row.dataset.pending) return;
  const toggle = document.getElementById('chkLogonStartup');
  const hint = document.getElementById('logonStartupHint');
  row.hidden = false;
  row.dataset.pending = 'true';
  toggle.disabled = true;
  const previousHint = hint.textContent.split('\n')[0];
  hint.textContent = enabled === null ? '正在读取开机自启状态…' : '正在更新开机自启…';
  try {
    // 自启只使用本地启动会话，不能回退到普通访问密码。
    const headers = { Authorization: 'Bearer ' + getSessionToken() };
    const options = { headers };
    if (enabled !== null) {
      options.method = 'POST';
      headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify({enabled});
    }
    const response = await fetch('/api/v1/system/logon-startup', options);
    const result = await response.json();
    if (!response.ok) throw result;
    toggle.checked = result.status === 'on';
    toggle.disabled = false;
    hint.textContent = (result.binding ? '当前账号登录任务 · ' + result.binding + '。' : '当前账号未启用适用的登录任务。') + '登录 Windows 后收至托盘，MCP 继承宿主权限。';
  } catch (error) {
    // 查询失败保持未知状态；修改失败优先采用服务返回的实际注册状态。
    if (enabled !== null) {
      toggle.checked = error.status ? error.status === 'on' : !enabled;
      toggle.disabled = false;
    }
    const message = typeof error === 'string' ? error : (error.error || error.message || '无法更新开机自启状态');
    hint.textContent = error.binding ? '当前账号登录任务 · ' + error.binding + '。' + message : enabled === null ? message : previousHint + '\n' + message;
  } finally {
    delete row.dataset.pending;
  }
}

async function openMCPModal() {
  document.getElementById('mcpModal').style.display = 'flex';
  await Promise.all([loadMCPConfig(), loadMCPAudit()]);
}
function closeMCPModal() {
  document.getElementById('mcpModal').style.display = 'none';
}

async function loadMCPConfig() {
  try {
    const data = await requestAPI('/api/v1/mcp/config');
    latestMCPConfig = data;
    mcpDirsDraft = Array.isArray(data.directories) ? data.directories.map(d => ({ path: d.path, mode: d.mode || 'ro' })) : [];
    renderMCPConfig();
  } catch (error) {
    notifyUser(error.message || '加载 MCP 配置失败', true);
  }
}

function renderMCPConfig() {
  const data = latestMCPConfig;
  if (!data) return;
  document.getElementById('chkMCPEnabled').checked = !!data.enabled;
  document.getElementById('selMCPAccessScope').value = data.access_scope || 'lan';
  renderMCPAccessScope();
  document.getElementById('selMCPPermissionLevel').value = data.permission_level || 'L0';
  document.getElementById('inpMCPDeviceName').value = data.device_name || '';

  const tokStatus = document.getElementById('mcpTokenStatus');
  if (tokStatus) {
    tokStatus.textContent = data.token_set
      ? `已配置令牌 · 设备标识: ${data.effective_device || data.device_name || '本机'}`
      : '尚未生成令牌（首次开启 MCP 时将自动生成）';
  }
  const btnRevoke = document.getElementById('btnRevokeMCPToken');
  if (btnRevoke) btnRevoke.disabled = !data.token_set;
  document.getElementById('btnCopyMCPToken').disabled = !latestRevealedMCPToken;

  const revealBox = document.getElementById('mcpTokenRevealBox');
  const plainEl = document.getElementById('mcpTokenPlain');
  if (revealBox && plainEl) {
    if (latestRevealedMCPToken) {
      revealBox.style.display = 'block';
      plainEl.textContent = latestRevealedMCPToken;
    } else {
      revealBox.style.display = 'none';
      plainEl.textContent = '';
    }
  }
  renderMCPDirs();
}

function renderMCPAccessScope() {
  const scope = document.getElementById('selMCPAccessScope').value;
  const descriptions = {
    local: '仅允许本机程序访问',
    lan: '允许局域网设备及路由器反向代理访问',
    remote: '允许持有效令牌的客户端访问。请通过 HTTPS 反代或加密网络接入。',
  };
  document.getElementById('mcpAccessScopeHelp').textContent = descriptions[scope];
}

function renderMCPDirs() {
  const list = document.getElementById('mcpDirsList');
  if (!list) return;
  list.replaceChildren();
  if (!mcpDirsDraft.length) {
    const empty = document.createElement('div');
    empty.className = 'mcp-sub';
    empty.textContent = '尚未添加授权目录；未授权目录下不允许 AI 读取或执行文件。';
    list.appendChild(empty);
    return;
  }
  mcpDirsDraft.forEach((item, idx) => {
    const row = document.createElement('div');
    row.className = 'mcp-dir-row';

    const pathSpan = document.createElement('span');
    pathSpan.className = 'mcp-dir-path';
    pathSpan.textContent = item.path;

    const sel = document.createElement('select');
    sel.className = 'form-input';
    sel.style.width = '88px';
    sel.style.padding = '3px 6px';
    sel.append(new Option('只读 ro', 'ro'), new Option('读写 rw', 'rw'));
    sel.value = item.mode === 'rw' ? 'rw' : 'ro';
    sel.onchange = () => { mcpDirsDraft[idx].mode = sel.value; };

    const del = document.createElement('button');
    del.type = 'button';
    del.className = 'btn btn-secondary btn-sm';
    del.textContent = '移除';
    del.onclick = () => removeMCPDirectory(idx);

    row.append(pathSpan, sel, del);
    list.appendChild(row);
  });
}

function addMCPDirectory(dirPath, mode = 'ro') {
  const clean = String(dirPath || '').trim();
  if (!clean) return;
  const exists = mcpDirsDraft.findIndex(d => d.path === clean);
  if (exists >= 0) {
    mcpDirsDraft[exists].mode = mode === 'rw' ? 'rw' : mcpDirsDraft[exists].mode;
  } else {
    mcpDirsDraft.push({ path: clean, mode: mode === 'rw' ? 'rw' : 'ro' });
  }
  renderMCPDirs();
}

function removeMCPDirectory(index) {
  mcpDirsDraft.splice(index, 1);
  renderMCPDirs();
}

function browseAddMCPDir() {
  if (typeof openFileBrowser === 'function') {
    openFileBrowser('dir', dir => addMCPDirectory(dir, 'ro'));
  }
}

async function saveMCPConfig() {
  const btn = document.getElementById('btnSaveMCPConfig');
  if (btn) btn.disabled = true;
  try {
    const payload = {
      enabled: !!document.getElementById('chkMCPEnabled').checked,
      access_scope: document.getElementById('selMCPAccessScope').value,
      permission_level: document.getElementById('selMCPPermissionLevel').value || 'L0',
      device_name: (document.getElementById('inpMCPDeviceName').value || '').trim(),
      directories: mcpDirsDraft.map(d => ({ path: d.path, mode: d.mode === 'rw' ? 'rw' : 'ro' })),
    };
    const res = await requestAPI('/api/v1/mcp/config', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    latestMCPConfig = res;
    if (res.generated_token) latestRevealedMCPToken = res.generated_token;
    mcpDirsDraft = Array.isArray(res.directories) ? res.directories.map(d => ({ path: d.path, mode: d.mode || 'ro' })) : [];
    renderMCPConfig();
    notifyUser(res.generated_token ? 'MCP 已开启并生成访问令牌' : 'MCP 配置已保存');
  } catch (error) {
    notifyUser(error.message || '保存 MCP 配置失败', true);
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function rotateMCPToken() {
  if (latestMCPConfig && latestMCPConfig.token_set) {
    if (!(await confirmAction('轮换 MCP 令牌后，旧令牌会立即失效，确定继续？'))) return;
  }
  try {
    const res = await requestAPI('/api/v1/mcp/token/rotate', { method: 'POST' });
    latestMCPConfig = res;
    latestRevealedMCPToken = res.generated_token || '';
    renderMCPConfig();
    notifyUser('已生成新的 MCP 访问令牌');
  } catch (error) {
    notifyUser(error.message || '生成令牌失败', true);
  }
}

async function revokeMCPToken() {
  if (!(await confirmAction('吊销令牌会立即关闭 MCP 服务，确定吊销？'))) return;
  try {
    const res = await requestAPI('/api/v1/mcp/token/revoke', { method: 'POST' });
    latestMCPConfig = res;
    latestRevealedMCPToken = '';
    renderMCPConfig();
    notifyUser('已吊销 MCP 令牌并关闭 MCP 服务');
  } catch (error) {
    notifyUser(error.message || '吊销失败', true);
  }
}

async function copyMCPToken() {
  if (!latestRevealedMCPToken) return;
  try {
    if (typeof navigator !== 'undefined' && navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(latestRevealedMCPToken);
      notifyUser('已复制 MCP 令牌');
      return;
    }
  } catch (e) {}
  notifyUser('无法自动复制，请手动复制显示的令牌', true);
}

async function loadMCPAudit() {
  const decision = (document.getElementById('selMCPAuditDecision')?.value) || '';
  const query = (document.getElementById('inpMCPAuditQuery')?.value || '').trim();
  const params = new URLSearchParams({ limit: '100' });
  if (decision) params.set('decision', decision);
  if (query) params.set('q', query);
  try {
    const res = await requestAPI('/api/v1/mcp/audit?' + params.toString());
    mcpAuditEntries = Array.isArray(res.entries) ? res.entries : [];
    renderMCPAudit();
  } catch (error) {
    notifyUser(error.message || '加载审计日志失败', true);
  }
}

function renderMCPAudit() {
  const list = document.getElementById('mcpAuditList');
  if (!list) return;
  list.replaceChildren();
  if (!mcpAuditEntries.length) {
    const empty = document.createElement('div');
    empty.className = 'mcp-sub';
    empty.textContent = '暂无匹配的 MCP 调用审计记录';
    list.appendChild(empty);
    return;
  }
  const decisionLabels = { allowed: '允许', denied: '拒绝', auth_failed: '鉴权失败' };
  mcpAuditEntries.forEach(entry => {
    const row = document.createElement('div');
    row.className = `mcp-item${entry.decision !== 'allowed' || !entry.success ? ' fail' : ''}`;

    const head = document.createElement('div');
    head.style.cssText = 'display:flex;justify-content:space-between;gap:8px;font-weight:600;';
    const left = document.createElement('span');
    left.textContent = `${entry.tool || '-'}${entry.action ? ` (${entry.action})` : ''} · ${entry.permission_level || '-'}`;
    const right = document.createElement('span');
    right.className = 'meta-tag';
    right.textContent = `${decisionLabels[entry.decision] || entry.decision}${entry.duration_ms ? ` · ${entry.duration_ms}ms` : ''}`;
    head.append(left, right);

    const metaLine = document.createElement('div');
    metaLine.className = 'mcp-sub';
    metaLine.textContent = `${entry.timestamp || ''} · ${entry.remote_addr || '-'}`;

    const summary = document.createElement('div');
    summary.className = 'mcp-sub';
    summary.textContent = entry.deny_reason || entry.error || entry.target || '';

    const details = document.createElement('details');
    const sum = document.createElement('summary');
    sum.textContent = '元数据';
    sum.style.cursor = 'pointer';
    const pre = document.createElement('pre');
    pre.className = 'mcp-audit-detail';
    pre.textContent = JSON.stringify({
      action: entry.action || undefined,
      target: entry.target || undefined,
      bytes: entry.bytes || undefined,
      task_id: entry.task_id || undefined,
      exit_code: entry.exit_code,
      error: entry.error || undefined,
    }, null, 2);
    details.append(sum, pre);

    row.append(head, metaLine);
    if (summary.textContent) row.appendChild(summary);
    row.appendChild(details);
    list.appendChild(row);
  });
}

async function updateLANAccess() {
  const chk = document.getElementById('chkLANAccess');
  chk.disabled = true;
  try {
    await requestAPI('/api/v1/settings', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ lan_enabled: chk.checked }) });
    notifyUser('局域网访问配置已保存');
    await fetchStatus();
  } catch (error) {
    // 保存失败把开关还原为服务端当前值，避免界面与服务端状态不一致
    chk.checked = !!(latestStatus && latestStatus.lan_enabled);
    notifyUser(error.message || '保存失败，已还原开关状态', true);
  } finally {
    chk.disabled = false;
    updateSecurityHint();
  }
};

async function updateThemeSetting() {
  const sel = document.getElementById('selTheme');
  sel.disabled = true;
  try {
    await requestAPI('/api/v1/settings', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ theme: sel.value }) });
    notifyUser('界面主题已保存');
    await fetchStatus();
  } catch (error) {
    // onchange 触发时选择值已变，失败时还原为服务端当前生效的主题
    sel.value = (latestStatus && latestStatus.theme) || 'auto';
    notifyUser(error.message || '保存失败，已还原主题选择', true);
  } finally {
    sel.disabled = false;
  }
};

// 局域网开启但未设密码时在设置中显示红字风险提醒
function updateSecurityHint() {
  const warn = document.getElementById('authWarnLine');
  if (!warn) return;
  const lanOn = !!(latestStatus && latestStatus.lan_enabled);
  const hasPassword = !!(latestStatus && latestStatus.auth_token_set);
  warn.style.display = lanOn && !hasPassword ? 'block' : 'none';
  warn.textContent = latestStatus.auth_required ? '管理员模式下，局域网访问必须设置密码。' : '⚠ 已开启局域网访问但未设置访问密码：同一网络下的任何设备都能打开并操作本控制台';
  const hint = document.getElementById('authSetHint');
  if (hint) hint.textContent = hasPassword ? '已设置访问密码' : (latestStatus.auth_required ? '仅本机桌面可访问，浏览器需设置访问密码' : '未设置访问密码');
  const clearBtn = document.getElementById('btnClearToken');
  if (clearBtn) clearBtn.style.display = hasPassword ? '' : 'none';
}

function formSnapshot(id) {
  return JSON.stringify([...document.querySelectorAll(`#${id} input, #${id} select`)].map(input=>[input.id,input.type==='checkbox'?input.checked:input.value]));
}

function openTaskModal(task = null) {
  const modal = document.getElementById('taskModal');
  const title = document.getElementById('modalTitle');
  const mode = document.getElementById('taskEditMode');
  const idInput = document.getElementById('taskIdInput');

  if (task) {
    title.innerText = '编辑任务配置';
    mode.value = 'edit';
    idInput.value = task.id;
    idInput.disabled = true;
    document.getElementById('taskNameInput').value = task.name || '';
    document.getElementById('taskExeInput').value = task.executable || '';
    document.getElementById('taskArgsInput').value = formatCommandLine(task.args);
    document.getElementById('taskDirInput').value = task.working_dir || '';
    document.getElementById('taskTimeoutInput').value = task.timeout_seconds ?? 1800;
    document.getElementById('taskNoLogInput').value = task.no_log_timeout_seconds ?? 0;
    document.getElementById('taskCooldownInput').value = task.cooldown_seconds ?? 5;
    document.getElementById('taskRefreshInput').value = task.refresh_time || '04:00';
  } else {
    title.innerText = '添加任务';
    mode.value = 'create';
    idInput.value = 'task_' + Date.now().toString(36);
    idInput.disabled = false;
    document.getElementById('taskNameInput').value = '';
    document.getElementById('taskExeInput').value = '';
    document.getElementById('taskArgsInput').value = '';
    document.getElementById('taskDirInput').value = '';
    document.getElementById('taskTimeoutInput').value = 1800;
    document.getElementById('taskNoLogInput').value = 0;
    document.getElementById('taskCooldownInput').value = 5;
    document.getElementById('taskRefreshInput').value = '04:00';
  }

  const agentAccess = document.getElementById('taskAllowAgent');
  agentAccess.checked = agentAccess.defaultChecked = !!task && (latestStatus.agent_allowed_task_ids || []).includes(task.id);
  document.getElementById('advancedSettings').open = false;
  modal.style.display = 'flex';
  drawerSnapshot = formSnapshot('taskModal');
  document.getElementById('taskNameInput').focus();
}

async function closeTaskModal(force = false) {
  if (!force && drawerSnapshot !== formSnapshot('taskModal') && !await confirmAction('有尚未保存的修改，确定放弃吗？')) return;
  document.getElementById('taskModal').style.display = 'none';
}

async function saveTaskFromModal() {
  if (pendingActions.has('saveTask')) return;
  const name = document.getElementById('taskNameInput');
  const exe = document.getElementById('taskExeInput');
  if (!name.value.trim() || !exe.value.trim()) {
    notifyUser('请填写任务名称并选择执行程序', true);
    (!name.value.trim() ? name : exe).focus();
    return;
  }
  for (const id of ['taskTimeoutInput', 'taskNoLogInput', 'taskCooldownInput']) {
    const input = document.getElementById(id);
    if (input.value !== '' && (!Number.isInteger(Number(input.value)) || Number(input.value) < 0)) {
      notifyUser('时间参数请填写大于等于 0 的整数', true);
      input.focus();
      return;
    }
  }

  const mode = document.getElementById('taskEditMode').value;
  const id = document.getElementById('taskIdInput').value.trim();
  const dir = document.getElementById('taskDirInput').value.trim();
  const timeout = parseInt(document.getElementById('taskTimeoutInput').value, 10);
  const noLog = parseInt(document.getElementById('taskNoLogInput').value, 10);
  const cooldown = parseInt(document.getElementById('taskCooldownInput').value, 10);
  const refreshTime = document.getElementById('taskRefreshInput').value.trim();
  const argsRaw = document.getElementById('taskArgsInput').value.trim();
  const args = parseCommandLine(argsRaw);

  let isEnabled = true;
  let lastStartTime = '';
  let lastDuration = '';
  let lastSuccess = null;
  let lastError = '';
  let maaConfigId = '';
  let maaConfigName = '';

  if (mode === 'edit') {
    const existing = cachedTasks.find(t => t.id === id);
    if (existing) {
      if (typeof existing.enabled === 'boolean') {
        isEnabled = existing.enabled;
      }
      lastStartTime = existing.last_start_time;
      lastDuration = existing.last_duration;
      lastSuccess = existing.last_success;
      lastError = existing.last_error;
      const pathChanged = (existing.executable !== exe.value.trim() || (existing.working_dir || '') !== dir);
      if (!pathChanged) {
        maaConfigId = existing.maa_config_id || '';
        maaConfigName = existing.maa_config_name || '';
      }
    }
  }

  const payload = {
    id: id,
    name: name.value.trim() || id || '未命名任务',
    enabled: isEnabled,
    executable: exe.value.trim(),
    args: args,
    working_dir: dir,
    timeout_seconds: isNaN(timeout) ? 1800 : timeout,
    no_log_timeout_seconds: isNaN(noLog) ? 0 : noLog,
    cooldown_seconds: isNaN(cooldown) ? 5 : cooldown,
    refresh_time: refreshTime || '04:00',
    last_start_time: lastStartTime,
    last_duration: lastDuration,
    last_success: lastSuccess,
    last_error: lastError,
    maa_config_id: maaConfigId,
    maa_config_name: maaConfigName,
  };
  const agentAccess = document.getElementById('taskAllowAgent');
  if (agentAccess.checked !== agentAccess.defaultChecked) payload.allow_agent = agentAccess.checked;

  pendingActions.add('saveTask');
  const button = document.getElementById('btnSaveTask');
  button.disabled = true;
  button.textContent = '正在保存…';

  try {
    const url = mode === 'edit' ? `/api/v1/tasks/${encodeURIComponent(id)}` : '/api/v1/tasks';
    const method = mode === 'edit' ? 'PUT' : 'POST';
    await requestAPI(url, {
      method: method,
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    notifyUser('任务已成功保存');
    await closeTaskModal(true);
    await fetchStatus();
  } catch (e) {
    notifyUser(e.message || '保存失败', true);
  } finally {
    pendingActions.delete('saveTask');
    button.disabled = false;
    button.textContent = '保存任务';
  }
}

async function deleteTaskByIndex(index) {
  const task = cachedTasks[index];
  if (!task) return;
  if (await confirmAction(`确定要删除任务 [${task.name || task.id}] 吗？`)) {
    await performAction(`delete:${task.id}`, `/api/v1/tasks/${encodeURIComponent(task.id)}`, { method: 'DELETE' }, '任务已删除');
  }
}

let currentMAATaskID = '';
let currentMAAData = null;
let currentSelectedProfileID = '';
let maaLoadVersion = 0;

async function openMAAConfigModal(taskID, configID = '') {
  currentMAATaskID = taskID;
  const modal = document.getElementById('maaConfigModal');
  const container = document.getElementById('maaTaskListContainer');
  container.innerHTML = '<div style="color:var(--text-muted); padding:30px; text-align:center;">正在检测并加载自动化配置...</div>';
  updateMAABindingWarning(null);
  modal.style.display = 'flex';
  await loadMAAConfig(taskID, configID);
}

async function closeMAAConfigModal(force = false) {
  if (!force && maaSnapshot && maaSnapshot !== formSnapshot('maaConfigModal') && !await confirmAction('有尚未保存的自动化配置，确定放弃吗？')) return;
  currentMAATaskID = '';
  currentMAAData = null;
  currentSelectedProfileID = '';
  maaSnapshot = '';
  document.getElementById('maaConfigModal').style.display = 'none';
}

async function loadMAAConfig(taskID, configID = '') {
  const version = ++maaLoadVersion;
  currentMAAData = null; // Bug 5: 切换或加载新预设期间立即清空旧数据
  const btnSave = document.getElementById('btnSaveMAA');
  if (btnSave) {
    btnSave.disabled = true; // Bug 5: 加载期间严禁保存
    btnSave.textContent = '正在载入预设…';
  }
  const select = document.getElementById('maaProfileSelect');
  if (select) select.disabled = true;

  const container = document.getElementById('maaTaskListContainer');
  container.innerHTML = '<div style="color:var(--text-muted); padding:30px; text-align:center;">正在载入预设任务状态...</div>';

  try {
    let url = `/api/v1/tasks/${encodeURIComponent(taskID)}/maa`;
    if (configID) {
      url += `?config_id=${encodeURIComponent(configID)}`;
    }
    const data = await requestAPI(url);
    if (version !== maaLoadVersion) return; // 丢弃过期请求，防并发时序颠倒

    currentMAAData = data;
    currentSelectedProfileID = data.active_config_id || '';
    updateMAABindingWarning(data);

    if (!data.is_maa) {
      container.innerHTML = '<div style="color:#f87171; padding:30px; text-align:center;">未检测到 MAA 框架 interface.json 声明文件</div>';
      return;
    }

    document.getElementById('maaModalTitle').innerText = `${data.project_name || 'MAA 自动化'} - 任务配置`;
    document.getElementById('maaModalBadge').innerText = data.version ? `${data.version}` : 'MAA/MXU';

    const profileBar = document.getElementById('maaProfileBar');
    const profileSelect = document.getElementById('maaProfileSelect');
    profileSelect.innerHTML = '';

    if (data.profiles && data.profiles.length > 0) {
      profileBar.style.display = 'flex';
      data.profiles.forEach(p => {
        const opt = document.createElement('option');
        opt.value = p.id;
        opt.innerText = p.name + (p.is_active ? ' (当前磁盘生效)' : '');
        if (p.id === data.active_config_id) {
          opt.selected = true;
        }
        profileSelect.appendChild(opt);
      });
    } else {
      profileBar.style.display = 'none';
    }

    document.getElementById('maaModalSubTitle').innerText = `已识别 ${data.tasks ? data.tasks.length : 0} 个子任务模块 · 本地配置文件: ${data.config_type === 'mxu' ? 'MXU (config/mxu-*.json)' : data.config_type}`;

    renderMAATasks(data.tasks || []);
    maaSnapshot = formSnapshot('maaConfigModal');
    if (btnSave) {
      btnSave.disabled = false;
      btnSave.textContent = '保存，下次运行生效';
    }
  } catch (e) {
    if (version !== maaLoadVersion) return;
    updateMAABindingWarning(null);
    container.innerHTML = `<div style="color:#f87171; padding:30px; text-align:center;">加载失败: ${escapeHtml(e.message || String(e))}</div>`;
    if (btnSave) {
      btnSave.disabled = true;
      btnSave.textContent = '加载失败';
    }
  } finally {
    if (version === maaLoadVersion && select) select.disabled = false;
  }
}

async function onMAAProfileChange(id) {
  const select = document.getElementById('maaProfileSelect');
  if (maaSnapshot && maaSnapshot !== formSnapshot('maaConfigModal') && !await confirmAction('切换预设将放弃未保存的修改，继续吗？')) {
    if (select) select.value = currentSelectedProfileID;
    return;
  }
  if (select) select.value = id;
  currentSelectedProfileID = id;
  await loadMAAConfig(currentMAATaskID, id);
}

function renderMAATasks(tasks) {
  const container = document.getElementById('maaTaskListContainer');
  container.innerHTML = '';

  if (tasks.length === 0) {
    container.innerHTML = '<div style="color:var(--text-muted); padding:30px; text-align:center;">未找到可配置的子任务项</div>';
    return;
  }

  tasks.forEach((t, idx) => {
    const item = document.createElement('div');
    item.id = `maa_task_item_${idx}`;
    item.dataset.entryId = t.entry_id || '';
    item.style.background = '#0f172a';
    item.style.border = '1px solid #334155';
    item.style.borderRadius = '8px';
    item.style.padding = '10px 14px';
    item.style.display = 'flex';
    item.style.flexDirection = 'column';
    item.style.gap = '8px';

    const entryLabel = t.display_name || t.label || t.name;
    const safeLabel = escapeHtml(entryLabel);
    const safeDesc = escapeHtml(t.description || '无任务说明');
    const safeName = escapeHtml(t.name);
    // 仅 mxu 条目型任务（entry_id 非空）提供条目级操作；pi/mfaa 维持原样
    const entryActions = t.entry_id ? `
          <button type="button" class="btn btn-secondary btn-sm" data-entry-action="rename" data-entry-id="${escapeHtml(t.entry_id)}" style="padding:2px 8px; font-size:0.75rem; white-space:nowrap;">重命名</button>
          <button type="button" class="btn btn-secondary btn-sm" data-entry-action="duplicate" data-entry-id="${escapeHtml(t.entry_id)}" style="padding:2px 8px; font-size:0.75rem; white-space:nowrap;">复制此任务</button>` : '';

    let html = `
      <div style="display:flex; justify-content:space-between; align-items:center; gap:12px;">
        <div style="flex:1;">
          <div style="display:flex; align-items:center; gap:8px;">
            <span style="font-weight:700; color:#f1f5f9; font-size:0.95rem;" title="${safeLabel}">${safeLabel}</span>
            <span style="font-size:0.75rem; color:#64748b; font-family:monospace;">(${safeName})</span>
          </div>
          <div style="font-size:0.8rem; color:#94a3b8; margin-top:4px; line-height:1.4;">${safeDesc}</div>
        </div>
        <div style="display:flex; align-items:center; gap:6px;">
          ${entryActions}
          <label class="switch">
            <input type="checkbox" id="chk_maa_task_${idx}" ${t.enabled ? 'checked' : ''}>
            <span class="slider"></span>
          </label>
        </div>
      </div>
    `;

    // 渲染子选项 (Sub-options: switch, select, input)
    if (t.sub_options && t.sub_options.length > 0) {
      html += `<div style="margin-top:6px; background:#070d19; border:1px solid #1e293b; border-radius:6px; padding:6px 12px; display:flex; flex-direction:column; gap:6px;">`;
      t.sub_options.forEach((sub, sIdx) => {
        const subLabel = escapeHtml(sub.label || sub.name);
        const subDesc = escapeHtml(sub.description || '');
        const visible = isSubOptionVisible(sub, t.sub_options);
        let controlHtml = '';
        if (sub.type === 'select') {
          const cases = sub.cases || [];
          controlHtml = `<select id="sel_maa_sub_${idx}_${sIdx}" style="background:#1e293b; color:#f1f5f9; border:1px solid #334155; border-radius:4px; padding:3px 8px; font-size:0.8rem; max-width:200px; outline:none;">` +
            cases.map(c => `<option value="${escapeHtml(c.name)}" ${c.name === String(sub.value) ? 'selected' : ''}>${escapeHtml(c.label || c.name)}</option>`).join('') +
            `</select>`;
        } else if (sub.type === 'input') {
          controlHtml = `<input type="text" id="ipt_maa_sub_${idx}_${sIdx}" value="${escapeHtml(sub.value || '')}" placeholder="请输入..." style="background:#1e293b; color:#f1f5f9; border:1px solid #334155; border-radius:4px; padding:3px 8px; font-size:0.8rem; max-width:200px; outline:none;">`;
        } else {
          controlHtml = `
            <label class="switch" style="transform: scale(0.85); transform-origin: right center;">
              <input type="checkbox" id="chk_maa_sub_${idx}_${sIdx}" ${sub.value ? 'checked' : ''}>
              <span class="slider"></span>
            </label>
          `;
        }
        html += `
          <div id="maa_sub_row_${idx}_${sIdx}"${sub.depends_on ? ` data-depends-on="${escapeHtml(sub.depends_on)}"` : ''} style="display:${visible ? 'flex' : 'none'}; justify-content:space-between; align-items:center; gap:10px; padding:4px 0; border-bottom:${sIdx === t.sub_options.length - 1 ? 'none' : '1px solid rgba(255,255,255,0.04)'};">
            <div style="flex:1;">
              <span style="font-size:0.82rem; color:#e2e8f0; font-weight:600;">${subLabel}</span>
              ${subDesc ? `<div style="font-size:0.74rem; color:#64748b; margin-top:2px;">${subDesc}</div>` : ''}
            </div>
            <div>
              ${controlHtml}
            </div>
          </div>
        `;
      });
      html += `</div>`;
    }

    item.innerHTML = html;
    container.appendChild(item);
  });

  // 事件委托：子选项父值变化时实时刷新依赖选项显隐；条目按钮走条目级接口
  container.onchange = event => {
    const parts = maaControlIdParts(event && event.target ? event.target.id : '');
    if (parts) refreshMAADependents(parts.taskIdx);
  };
  container.onclick = event => {
    const target = event && event.target;
    if (!target || typeof target.closest !== 'function') return;
    const button = target.closest('[data-entry-action]');
    if (!button || !button.dataset || !button.dataset.entryId) return;
    if (button.dataset.entryAction === 'rename') renameMAAEntry(button.dataset.entryId);
    else if (button.dataset.entryAction === 'duplicate') duplicateMAAEntry(button.dataset.entryId);
  };
}

// ---- MAA 条目级与依赖选项辅助 ----

// binding_stale=true 时在预设选择区域显示红字警告（内联样式对齐设置页 #authWarnLine 的写法）
const MAA_BINDING_WARN_TEXT = '⚠ 绑定的预设已失效（MXU 配置可能被重建，ID 已变更），请重新选择并保存';
function updateMAABindingWarning(data) {
  const warn = document.getElementById('maaBindingWarn');
  if (!warn) return;
  const stale = !!(data && data.binding_stale);
  warn.style.display = stale ? 'block' : 'none';
  if (stale) warn.textContent = MAA_BINDING_WARN_TEXT;
}

// 依赖选项显隐判定（纯函数，便于单测）：
// - 无 depends_on，或同一 TaskItem 内找不到父选项时兜底显示；
// - switch 父选项：show_when 的 case 名按与后端 maa.isCaseTrue 一致的真假值规则解析，
//   当前布尔值命中任一即显示（Yes/No、On/Off、开启/关闭等 case 名均可识别，未知名视为假）；
// - select/input 父选项：当前 case 名（字符串）命中 show_when 任一项即显示；
// - 多级依赖递归判定祖先链：任一祖先被隐藏，后代一并隐藏；ancestorChain 集合防循环引用。
function isCaseNameTrue(name) {
  const v = String(name == null ? '' : name).trim().toLowerCase();
  return v === 'yes' || v === 'true' || v === 'on' || v === '开启' || v === '1';
}

function isSubOptionVisible(sub, subOptions, ancestorChain) {
  if (!sub || !sub.depends_on) return true;
  const options = Array.isArray(subOptions) ? subOptions : [];
  const parent = options.find(o => o && o.name === sub.depends_on);
  if (!parent) return true;
  const chain = ancestorChain instanceof Set ? ancestorChain : new Set();
  const parentName = String(sub.depends_on);
  if (chain.has(parentName)) return true; // 循环引用：停止回溯，按直接条件判定
  chain.add(parentName);
  if (!isSubOptionVisible(parent, options, chain)) return false;
  const when = (Array.isArray(sub.show_when) ? sub.show_when : []).map(v => String(v));
  if (!when.length) return true;
  if (parent.type === 'switch') {
    return when.some(name => isCaseNameTrue(name) === !!parent.value);
  }
  return when.includes(String(parent.value == null ? '' : parent.value));
}

function maaControlIdParts(id) {
  const m = /^(?:chk|sel|ipt)_maa_sub_(\d+)_(\d+)$/.exec(id || '');
  return m ? { taskIdx: Number(m[1]), subIdx: Number(m[2]) } : null;
}

// 读取某任务全部子选项的实时值（隐藏的依赖选项控件仍在 DOM 中，值不丢失）
function maaLiveSubOptions(taskIdx, task) {
  return (task.sub_options || []).map((sub, sIdx) => {
    let value = sub.value;
    if (sub.type === 'select') {
      const el = document.getElementById(`sel_maa_sub_${taskIdx}_${sIdx}`);
      if (el) value = el.value;
    } else if (sub.type === 'input') {
      const el = document.getElementById(`ipt_maa_sub_${taskIdx}_${sIdx}`);
      if (el) value = el.value;
    } else {
      const el = document.getElementById(`chk_maa_sub_${taskIdx}_${sIdx}`);
      if (el) value = el.checked;
    }
    // Keep dependency metadata (and any other option fields) intact so the same
    // ancestor-chain rules apply during live refresh as during initial render.
    return { ...sub, value };
  });
}

// 父选项值变化后刷新该任务内依赖选项的实时显隐
function refreshMAADependents(taskIdx) {
  const task = currentMAAData && currentMAAData.tasks ? currentMAAData.tasks[taskIdx] : null;
  if (!task || !task.sub_options) return;
  const live = maaLiveSubOptions(taskIdx, task);
  task.sub_options.forEach((sub, sIdx) => {
    if (!sub.depends_on) return;
    const row = document.getElementById(`maa_sub_row_${taskIdx}_${sIdx}`);
    if (row) row.style.display = isSubOptionVisible(sub, live) ? 'flex' : 'none';
  });
}

// 条目操作防并发：复制/重命名请求在途时忽略重复点击并禁用入口按钮
let maaEntryOpBusy = false;
function setMAAEntryOpsDisabled(disabled) {
  document.querySelectorAll('#maaTaskListContainer [data-entry-action]').forEach(btn => {
    try { btn.disabled = disabled; } catch (e) {}
  });
}

// 条目操作前的未保存修改守卫：复制/重命名成功后面板会从服务端重载，
// 若面板上有未保存的编辑（与 maaSnapshot 不一致），必须先经用户确认，避免静默丢弃
async function confirmDiscardUnsavedMAAEdits(actionLabel) {
  if (!maaSnapshot || maaSnapshot === formSnapshot('maaConfigModal')) return true;
  return await confirmAction(`${actionLabel}会先重载面板，未保存的修改将被放弃，继续吗？`);
}

// 条目重命名（合约 5）：空串表示清除别名
async function renameMAAEntry(entryId) {
  if (maaEntryOpBusy) return; // 处理中忽略重复点击
  if (!currentMAATaskID || !entryId) return;
  maaEntryOpBusy = true;
  setMAAEntryOpsDisabled(true);
  try {
    if (!await confirmDiscardUnsavedMAAEdits('重命名')) return;
    const task = ((currentMAAData && currentMAAData.tasks) || []).find(t => t.entry_id === entryId);
    const current = task ? (task.display_name || '') : '';
    const answer = typeof globalThis.prompt === 'function'
      ? globalThis.prompt('输入该条目的显示名（留空清除别名）：', current)
      : null;
    if (answer === null) return; // 用户取消
    await requestAPI(`/api/v1/tasks/${encodeURIComponent(currentMAATaskID)}/maa/task-entries/${encodeURIComponent(entryId)}/alias`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ display_name: String(answer).trim(), config_id: currentSelectedProfileID })
    });
    notifyUser('显示名已更新');
    await loadMAAConfig(currentMAATaskID, currentSelectedProfileID);
  } catch (e) {
    notifyUser('重命名失败: ' + (e.message || String(e)), true);
  } finally {
    maaEntryOpBusy = false;
    setMAAEntryOpsDisabled(false);
  }
}

// 复制条目（合约 4）：成功后刷新面板并定位新条目
async function duplicateMAAEntry(entryId) {
  if (maaEntryOpBusy) return; // 处理中忽略重复点击
  if (!currentMAATaskID || !entryId) return;
  maaEntryOpBusy = true;
  setMAAEntryOpsDisabled(true);
  try {
    if (!await confirmDiscardUnsavedMAAEdits('复制任务')) return;
    const data = await requestAPI(`/api/v1/tasks/${encodeURIComponent(currentMAATaskID)}/maa/task-entries/duplicate`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ entry_id: entryId, config_id: currentSelectedProfileID })
    });
    notifyUser((data && data.message) || '已复制任务条目');
    await loadMAAConfig(currentMAATaskID, currentSelectedProfileID);
    if (data && data.entry_id) locateMAAEntry(data.entry_id);
  } catch (e) {
    notifyUser('复制失败: ' + (e.message || String(e)), true);
  } finally {
    maaEntryOpBusy = false;
    setMAAEntryOpsDisabled(false);
  }
}

// 滚动定位并短暂高亮指定条目（同名多条目场景下辨认新条目）
function locateMAAEntry(entryId) {
  const tasks = (currentMAAData && currentMAAData.tasks) || [];
  const idx = tasks.findIndex(t => t.entry_id === entryId);
  if (idx < 0) return;
  const row = document.getElementById(`maa_task_item_${idx}`);
  if (!row) return;
  if (typeof row.scrollIntoView === 'function') {
    try { row.scrollIntoView({ block: 'center', behavior: 'smooth' }); } catch (e) { try { row.scrollIntoView(); } catch (e2) {} }
  }
  try {
    row.style.outline = '2px solid #3b82f6';
    setTimeout(() => { row.style.outline = ''; }, 1600);
  } catch (e) {}
}

function maaToggleAll(enabled) {
  if (!currentMAAData || !currentMAAData.tasks) return;
  currentMAAData.tasks.forEach((_, idx) => {
    const chk = document.getElementById(`chk_maa_task_${idx}`);
    if (chk) chk.checked = enabled;
  });
}

async function saveMAAConfig() {
  if (!currentMAATaskID || !currentMAAData || !currentMAAData.tasks) return;
  // Bug 5 校验：当前预设 ID 必须与加载的数据一致，防止未完成加载时将旧状态保存到新预设
  if (currentSelectedProfileID !== (currentMAAData.active_config_id || '')) return;

  const btn = document.getElementById('btnSaveMAA');
  const oldText = btn.innerText;
  btn.innerText = '正在保存…';
  btn.disabled = true;

  const updatedTasks = currentMAAData.tasks.map((t, idx) => {
    const chk = document.getElementById(`chk_maa_task_${idx}`);
    const subOptions = (t.sub_options || []).map((sub, sIdx) => {
      let val = sub.value;
      if (sub.type === 'select') {
        const sel = document.getElementById(`sel_maa_sub_${idx}_${sIdx}`);
        if (sel) val = sel.value;
      } else if (sub.type === 'input') {
        const ipt = document.getElementById(`ipt_maa_sub_${idx}_${sIdx}`);
        if (ipt) val = ipt.value;
      } else {
        const subChk = document.getElementById(`chk_maa_sub_${idx}_${sIdx}`);
        if (subChk) val = subChk.checked;
      }
      return {
        name: sub.name,
        type: sub.type,
        value: val,
        input_key: sub.input_key || '',
      };
    });
    return {
      entry_id: t.entry_id || '',
      name: t.name,
      enabled: chk ? chk.checked : t.enabled,
      sub_options: subOptions
    };
  });

  const payload = {
    config_id: currentSelectedProfileID,
    tasks: updatedTasks
  };

  try {
    await requestAPI(`/api/v1/tasks/${encodeURIComponent(currentMAATaskID)}/maa`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    btn.innerText = '✅ 保存并生效成功';
    maaSnapshot = '';
    setTimeout(async () => {
      await closeMAAConfigModal(true);
      btn.innerText = oldText;
      btn.disabled = false;
      await fetchStatus();
    }, 600);
  } catch (e) {
    notifyUser('保存失败: ' + (e.message || String(e)), true);
    btn.innerText = oldText;
    btn.disabled = false;
  }
}

window.addEventListener('DOMContentLoaded',()=>{
  document.getElementById('chkForceRun').addEventListener('change',updateControls);
  document.getElementById('terminalBody').addEventListener('scroll',event=>{
    const body=event.target;
    if(body.scrollHeight-body.scrollTop-body.clientHeight>40 && autoScroll) { autoScroll=false;updateLogFollowControls(); }
  });
  document.querySelector('main').addEventListener('scroll',event=>{
    if(window.innerWidth > 760 || document.getElementById('workspace').dataset.view !== 'logs') return;
    const body = event.target;
    if(body.scrollHeight-body.scrollTop-body.clientHeight>40 && autoScroll) { autoScroll=false;updateLogFollowControls(); }
  },{passive:true});
  document.querySelectorAll('.task-more').forEach(menu => menu.addEventListener('toggle',()=>positionMoreMenu(menu)));
  const closeMenus = () => document.querySelectorAll('.task-more[open]').forEach(menu => { menu.open = false; });
  document.getElementById('taskList').addEventListener('scroll', closeMenus, { passive: true });
  window.addEventListener('resize', () => { closeMenus(); scheduleLogRender(); });
  document.addEventListener('click', event => {
    document.querySelectorAll('.task-more[open]').forEach(menu => { if(!menu.contains(event.target)) menu.open=false; });
  });
  document.addEventListener('keydown',event=>{
    if(event.key!=='Escape') return;
    for(const [id,close] of [['confirmModal',()=>finishConfirmation(false)],['fileBrowserModal',closeFileBrowser],['settingsModal',closeSettingsModal],['mcpModal',closeMCPModal],['maaConfigModal',closeMAAConfigModal],['taskModal',closeTaskModal]]) {
      if(document.getElementById(id).style.display==='flex') { close();break; }
    }
  });
  document.querySelectorAll('.modal-title > span[onclick], .modal-title > div > span[onclick]').forEach(element=>{
    const button=document.createElement('button');button.className='close-button';button.textContent='×';button.setAttribute('aria-label','关闭面板');button.onclick=()=>element.click();element.replaceWith(button);
  });
  document.querySelectorAll('.form-group').forEach(group => {
    const label = group.querySelector('label.form-label');
    const input = group.querySelector('input');
    if (label && input) label.htmlFor = input.id;
  });
  // Keep keyboard focus in the top dialog, including the nested file browser.
  let priorFocus = null;
  const modalOrder = ['taskModal','maaConfigModal','mcpModal','fileBrowserModal','settingsModal','confirmModal'];
  function activeModal() { return modalOrder.map(id=>document.getElementById(id)).filter(modal=>modal.style.display==='flex').pop(); }
  modalOrder.forEach(id=>{
    const modal = document.getElementById(id);
    modal.setAttribute('role','dialog'); modal.setAttribute('aria-modal','true');
    modal.setAttribute('aria-label',id==='confirmModal'?'确认操作':id==='settingsModal'?'设置':id==='mcpModal'?'接入与权限':id==='fileBrowserModal'?'选择文件或目录':id==='maaConfigModal'?'自动化配置':'任务配置');
    new MutationObserver(()=>{
      const active = activeModal();
      document.querySelector('main').inert = !!active;
      document.querySelector('header').inert = !!active;
      document.body.style.overflow = active ? 'hidden' : '';
      if(active && !active.contains(document.activeElement)) {
        priorFocus = document.activeElement;
        active.querySelector('button,input:not([type=hidden]),select')?.focus();
      } else if(!active && priorFocus?.isConnected) { priorFocus.focus(); priorFocus=null; }
    }).observe(modal,{attributes:true,attributeFilter:['style']});
  });
  document.addEventListener('keydown',event=>{
    const modal=activeModal();
    if(event.key!=='Tab' || !modal) return;
    const focusable=[...modal.querySelectorAll('button:not(:disabled),input:not(:disabled):not([type=hidden]),select:not(:disabled),summary,[tabindex="0"]')].filter(element=>element.getClientRects().length);
    const first=focusable[0],last=focusable[focusable.length-1];
    if(event.shiftKey && document.activeElement===first) {event.preventDefault();last?.focus();}
    else if(!event.shiftKey && document.activeElement===last) {event.preventDefault();first?.focus();}
  });
  const observer=new MutationObserver(()=>{
    const select=document.getElementById('logTaskSelect');
    const value=logScope;
    select.replaceChildren(new Option('全部任务',''),...cachedTasks.map(t=>new Option(t.name || t.id,t.id)));
    select.value=value;
    if(value && !cachedTasks.some(t=>t.id===value)) selectTaskLogs('');
  });
  observer.observe(document.getElementById('taskList'),{childList:true});
  updateControls();
  renderWorkspaceLogs();
});
