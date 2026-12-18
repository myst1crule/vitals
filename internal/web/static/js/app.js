// Vitals dashboard shell: login, top bar, navigation, routing, refresh loop.

import { h, icon, api, LOGO, modal, toast, popupMenu, fmtSpan, localInput, setUnauthorizedHandler, clear, closeMenu } from './util.js';
import { S, emit, on, setTime, setScope, resetLive, absTime, can, MANAGER, VIEWER, ADMIN } from './state.js';
import { refreshVisible } from './chart.js';

import nodesView from './views/nodes.js';
import overviewView from './views/overview.js';
import anomaliesView from './views/anomalies.js';
import alertsView from './views/alerts.js';
import correlationsView from './views/correlations.js';
import dashboardsView, { pinToDashboard } from './views/dashboards.js';
import functionsView from './views/functions.js';
import logsView from './views/logs.js';
import settingsView from './views/settings.js';
import aiView, { askAI } from './views/ai.js';

const ROUTES = [
  { path: 'nodes', label: 'Nodes', icon: 'nodes', view: nodesView },
  { path: 'metrics', label: 'Metrics', icon: 'metrics', view: overviewView },
  { path: 'anomalies', label: 'Anomalies', icon: 'anomaly', view: anomaliesView },
  { path: 'alerts', label: 'Alerts', icon: 'alerts', view: alertsView },
  { path: 'correlations', label: 'Correlations', icon: 'correlate', view: correlationsView },
  { path: 'ai', label: 'AI assistant', icon: 'ai', view: aiView, level: VIEWER },
  { path: 'dashboards', label: 'Dashboards', icon: 'dashboards', view: dashboardsView },
  { path: 'logs', label: 'Logs', icon: 'logs', view: logsView, level: VIEWER },
  { path: 'functions', label: 'Functions', icon: 'functions', view: functionsView, level: VIEWER },
  { path: 'settings', label: 'Settings', icon: 'settings', view: settingsView },
];

const RANGES = [
  [300, 'Last 5 minutes'], [900, 'Last 15 minutes'], [1800, 'Last 30 minutes'], [3600, 'Last hour'],
  [3 * 3600, 'Last 3 hours'], [6 * 3600, 'Last 6 hours'], [12 * 3600, 'Last 12 hours'], [86400, 'Last 24 hours'],
  [2 * 86400, 'Last 2 days'], [7 * 86400, 'Last 7 days'], [30 * 86400, 'Last 30 days'], [90 * 86400, 'Last 90 days'], [365 * 86400, 'Last year'],
];

const root = document.getElementById('app');
let current = null; // {route, cleanup}
let shell = null;

// ---------------- boot & auth ----------------

// The service worker shows pushed alert notifications; a tapped one opens
// its alert here.
function registerServiceWorker() {
  if (!('serviceWorker' in navigator) || !window.isSecureContext) return;
  navigator.serviceWorker.register('sw.js').catch(e => console.warn('service worker:', e));
  navigator.serviceWorker.addEventListener('message', e => {
    if (e.data && e.data.type === 'open' && typeof e.data.url === 'string' && e.data.url.startsWith(location.origin)) location.href = e.data.url;
  });
}

async function boot() {
  registerServiceWorker();
  setUnauthorizedHandler(() => { if (S.me.level < 1) showLogin(); else loginModal(); });
  try {
    S.me = await api('auth/me', { noAuthPrompt: true });
  } catch (e) {
    root.replaceChildren(h('div', { class: 'boot' }, 'Cannot reach the Vitals agent: ' + e.message));
    return;
  }
  if (S.me.level < 1) return showLogin();
  await start();
}

async function start() {
  try {
    [S.info, S.nodes] = await Promise.all([api('info'), api('nodes')]);
    S.nodes = S.nodes || [];
  } catch (e) {
    if (e.status === 401) return showLogin();
    root.replaceChildren(h('div', { class: 'boot' }, 'Failed to load: ' + e.message));
    return;
  }
  if (S.scope !== 'all' && !S.nodes.find(n => n.guid === S.scope)) S.scope = 'all';
  if (S.nodes.length === 1) S.scope = S.nodes[0].guid;
  buildShell();
  window.addEventListener('hashchange', route);
  route();
  loop();
  setInterval(pollStatus, 5000);
  pollStatus();
}

function loginForm(onDone) {
  const user = h('input', { type: 'text', autocomplete: 'username', value: 'admin' });
  const pass = h('input', { type: 'password', autocomplete: 'current-password' });
  const err = h('div', { class: 'notice err hidden' });
  const submit = async e => {
    e && e.preventDefault();
    err.classList.add('hidden');
    try {
      await api('auth/login', { method: 'POST', body: { username: user.value.trim(), password: pass.value }, noAuthPrompt: true });
      S.me = await api('auth/me');
      onDone();
    } catch (x) {
      err.textContent = x.message;
      err.classList.remove('hidden');
    }
  };
  const form = h('form', { onsubmit: submit, style: { display: 'grid', gap: '12px' } },
    h('label', { class: 'field' }, 'Username', user),
    h('label', { class: 'field' }, 'Password', pass),
    err,
    h('button', { class: 'btn primary', type: 'submit', style: { justifyContent: 'center' } }, 'Sign in'),
    h('div', { class: 'faint', style: { fontSize: '12px' } }, 'First run? The admin password is in ', h('code', null, '<data_dir>/initial-admin-password'), '.'));
  setTimeout(() => pass.focus(), 30);
  return form;
}

function showLogin() {
  root.replaceChildren(h('div', { class: 'overlay', style: { background: 'var(--bg)' } },
    h('div', { class: 'card login' },
      h('div', { class: 'brand', html: LOGO + '<span>Vitals</span>', style: { marginBottom: '16px' } }),
      h('h2', null, 'Sign in'),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Real-time monitoring for every node — no tiers, no paywalls.'),
      loginForm(() => location.reload()))));
}

function loginModal() {
  if (document.querySelector('.login-modal')) return;
  const body = h('div', { class: 'login-modal' });
  const p = modal('Sign in', body, []);
  body.append(loginForm(() => { document.querySelector('.overlay')?.remove(); location.reload(); }));
  return p;
}

// ---------------- shell ----------------

function buildShell() {
  const nav = h('nav', { class: 'sidebar' });
  for (const r of ROUTES) {
    r.el = h('a', { class: 'navitem', href: '#/' + r.path }, icon(r.icon), h('span', null, r.label), r.path === 'alerts' ? (r.count = h('span', { class: 'count hidden' })) : null);
    nav.append(r.el);
  }
  nav.append(h('div', { class: 'navfoot' }, 'Vitals ' + (S.info.version || ''), h('br'), 'Free & open source. Every feature included.'));

  const scopeBtn = h('button', { class: 'btn scope-btn', onclick: e => scopeMenu(e.currentTarget) });
  const timeBtn = h('button', { class: 'btn', onclick: e => timeMenu(e.currentTarget) });
  const liveEl = h('button', { class: 'btn ghost', title: 'Play / pause', onclick: togglePause });
  const alertBadge = h('a', { class: 'badge-alerts', href: '#/alerts', title: 'Raised alerts' });
  const themeBtn = h('button', { class: 'btn icon ghost', title: 'Toggle theme', onclick: toggleTheme });
  const userBtn = h('button', { class: 'btn ghost', onclick: e => userMenu(e.currentTarget) });
  const main = h('main', { class: 'main' });

  const top = h('header', { class: 'topbar' },
    h('a', { class: 'brand', href: '#/metrics', style: { color: 'inherit', textDecoration: 'none' }, html: LOGO + '<span>Vitals</span>' }),
    scopeBtn, h('div', { class: 'grow' }), alertBadge, h('div', { class: 'timepick' }, liveEl, timeBtn), themeBtn, userBtn);
  root.replaceChildren(h('div', { class: 'shell' }, top, nav, main));
  shell = { nav, main, scopeBtn, timeBtn, liveEl, alertBadge, themeBtn, userBtn };
  renderTop();
  on('time', renderTop);
  on('scope', renderTop);
  on('pin', spec => pinToDashboard(spec));
  on('askai', req => askAI(req));
}

function renderTop() {
  if (!shell) return;
  const { scopeBtn, timeBtn, liveEl, themeBtn, userBtn } = shell;
  const n = S.scope === 'all' ? null : S.nodes.find(x => x.guid === S.scope);
  const online = n ? n.online : S.nodes.every(x => x.online);
  scopeBtn.replaceChildren(
    h('span', { class: 'row' }, h('span', { class: 'status-dot ' + (online ? 'on' : 'off') }),
      n ? n.hostname : `All nodes (${S.nodes.length})`), icon('down'));
  const t = S.time;
  let label;
  if (t.before <= 0) {
    const r = RANGES.find(r => r[0] === -t.after);
    label = r ? r[1] : 'Last ' + fmtSpan(-t.after);
  } else {
    const fmt = ts => new Date(ts * 1000).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
    label = fmt(t.after) + ' → ' + fmt(t.before);
  }
  timeBtn.replaceChildren(icon('clock'), h('span', { class: 'top-label' }, label), icon('down'));
  timeBtn.title = label;
  liveEl.replaceChildren(h('span', { class: 'live' + (S.paused ? ' paused' : '') }, S.paused ? 'Paused' : 'Live'), icon(S.paused ? 'play' : 'pause'));
  themeBtn.replaceChildren(icon(document.documentElement.dataset.theme === 'dark' ? 'sun' : 'moon'));
  userBtn.replaceChildren(icon('user'), h('span', { class: 'top-label' }, S.me.user || (S.me.auth_enabled ? 'Sign in' : 'admin')));
}

function scopeMenu(anchor) {
  const items = [{ header: 'Scope' }, { label: `All nodes (${S.nodes.length})`, on: S.scope === 'all', action: () => setScope('all') }, '-'];
  for (const n of [...S.nodes].sort((a, b) => (b.local - a.local) || a.hostname.localeCompare(b.hostname))) {
    items.push({ el: h('div', { class: 'mi' + (S.scope === n.guid ? ' on' : ''), onclick: () => { closeMenu(); setScope(n.guid); } },
      h('span', { class: 'status-dot ' + (n.online ? 'on' : 'off') }), n.hostname,
      h('span', { class: 'faint', style: { marginLeft: 'auto', fontSize: '11px' } }, n.local ? 'this agent' : n.online ? '' : 'offline')) });
  }
  popupMenu(anchor, items);
}

function timeMenu(anchor) {
  const items = [{ header: 'Relative' }];
  for (const [sec, label] of RANGES) items.push({ label, on: S.time.before <= 0 && -S.time.after === sec, action: () => setTime(-sec, 0) });
  items.push('-');
  items.push({ label: 'Custom range…', icon: 'clock', action: customRange });
  popupMenu(anchor, items, { alignRight: true });
}

async function customRange() {
  const cur = absTime();
  const a = h('input', { type: 'datetime-local', value: localInput(cur.after) });
  const b = h('input', { type: 'datetime-local', value: localInput(cur.before) });
  const r = await modal('Custom time range', h('div', { class: 'form-grid' }, h('label', { class: 'field' }, 'From', a), h('label', { class: 'field' }, 'To', b)),
    [{ label: 'Cancel', value: null }, { label: 'Apply', value: true, cls: 'primary' }]);
  if (!r) return;
  const after = Math.floor(new Date(a.value).getTime() / 1000), before = Math.floor(new Date(b.value).getTime() / 1000);
  if (!(after < before)) return toast('"From" must be before "To"', true);
  setTime(after, before);
}

function togglePause() {
  if (S.paused) resetLive();
  else { const t = absTime(); setTime(t.after, t.before); }
}

function toggleTheme() {
  const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
  document.documentElement.dataset.theme = next;
  try { localStorage.setItem('vitals.theme', next); } catch (e) { }
  renderTop();
  emit('theme', next);
}

function userMenu(anchor) {
  if (S.me.auth_enabled && !S.me.user) return loginModal();
  const items = [{ header: (S.me.user || 'admin') + ' · ' + S.me.role }];
  if (S.me.auth_enabled) {
    items.push({ label: 'Account settings', icon: 'settings', action: () => location.hash = '#/settings/account' });
    items.push({ label: 'Sign out', icon: 'x', action: async () => { await api('auth/logout', { method: 'POST', body: {} }); location.reload(); } });
  } else items.push({ el: h('div', { class: 'mi faint' }, 'Authentication is disabled') });
  popupMenu(anchor, items, { alignRight: true });
}

// ---------------- routing ----------------

function route() {
  const parts = (location.hash.replace(/^#\/?/, '') || 'metrics').split('/').map(decodeURIComponent);
  const r = ROUTES.find(r => r.path === parts[0]) || ROUTES[1];
  closeMenu();
  for (const x of ROUTES) x.el.classList.toggle('active', x === r);
  if (current && current.route === r && current.instance && current.instance.update) {
    if (current.instance.update(parts.slice(1)) !== false) return;
  }
  if (current && current.instance && current.instance.destroy) current.instance.destroy();
  const page = h('div', { class: 'page' });
  shell.main.replaceChildren(page);
  shell.main.scrollTop = 0;
  if (r.level && !can(r.level)) {
    page.append(h('div', { class: 'card empty' }, h('b', null, 'Sign in required'), 'Your role cannot open ' + r.label + '.'));
    current = { route: r };
    return;
  }
  document.title = r.label + ' · Vitals';
  current = { route: r, instance: r.view(page, parts.slice(1)) };
}

// ---------------- background refresh ----------------

function loop() {
  let last = 0;
  const tick = () => {
    const now = Date.now();
    if (!document.hidden && now - last >= 1000) {
      last = now;
      refreshVisible(false);
      emit('tick', now);
    }
    setTimeout(tick, 250);
  };
  tick();
}

async function pollStatus() {
  if (document.hidden) return;
  try {
    const [nodes, al] = await Promise.all([api('nodes'), api('alerts')]);
    const before = S.nodes.map(n => n.guid + n.online).join();
    S.nodes = nodes || [];
    if (S.nodes.map(n => n.guid + n.online).join() !== before) { renderTop(); emit('nodes', S.nodes); }
    let w = 0, c = 0;
    for (const a of al.alerts || []) {
      if (a.silenced) continue;
      if (a.status === 'WARNING') w++;
      else if (a.status === 'CRITICAL') c++;
    }
    S.alertCounts = { warning: w, critical: c };
    const b = shell.alertBadge;
    b.replaceChildren(...[
      c ? h('span', { class: 'pill st-critical' }, icon('crit', 'ico'), String(c), h('span', { class: 'top-label' }, ' critical')) : null,
      w ? h('span', { class: 'pill st-warning' }, icon('warn', 'ico'), String(w), h('span', { class: 'top-label' }, ' warning')) : null,
      !c && !w ? h('span', { class: 'pill st-clear' }, icon('ok', 'ico'), h('span', { class: 'top-label' }, 'No alerts')) : null].filter(Boolean));
    const cnt = ROUTES.find(r => r.path === 'alerts').count;
    cnt.textContent = c + w;
    cnt.className = 'count pill ' + (c ? 'st-critical' : 'st-warning') + (c + w ? '' : ' hidden');
    emit('alerts', al);
  } catch (e) { /* transient */ }
}

document.addEventListener('keydown', e => {
  if (e.target.matches('input,textarea,select')) return;
  if (e.key === ' ' && !e.ctrlKey && !e.metaKey) { e.preventDefault(); togglePause(); }
});

boot();
