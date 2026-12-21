// Small DOM, formatting and API helpers shared by all views.

export function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'style' && typeof v === 'object') Object.assign(el.style, v);
      else if (k.startsWith('on')) el.addEventListener(k.slice(2).toLowerCase(), v);
      else if (k === 'html') el.innerHTML = v;
      else if (k in el && typeof v !== 'string') el[k] = v;
      else el.setAttribute(k, v === true ? '' : v);
    }
  }
  add(el, kids);
  return el;
}

function add(el, kids) {
  for (const k of kids) {
    if (k == null || k === false) continue;
    if (Array.isArray(k)) add(el, k);
    else el.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
}

export function clear(el) { while (el.firstChild) el.firstChild.remove(); return el; }

const ICONS = {
  nodes: '<rect x="3" y="4" width="18" height="6" rx="1.5"/><rect x="3" y="14" width="18" height="6" rx="1.5"/><path d="M7 7h.01M7 17h.01"/>',
  metrics: '<path d="M3 3v18h18"/><path d="M7 15l4-5 3 3 5-7"/>',
  anomaly: '<circle cx="12" cy="12" r="9"/><path d="M12 7v6M12 16.5h.01"/>',
  alerts: '<path d="M6 16V11a6 6 0 1 1 12 0v5l2 2H4z"/><path d="M10 21h4"/>',
  correlate: '<path d="M4 20 10 9l4 6 6-11"/><circle cx="10" cy="9" r="1.6"/><circle cx="14" cy="15" r="1.6"/>',
  dashboards: '<rect x="3" y="3" width="8" height="10" rx="1.5"/><rect x="13" y="3" width="8" height="6" rx="1.5"/><rect x="13" y="11" width="8" height="10" rx="1.5"/><rect x="3" y="15" width="8" height="6" rx="1.5"/>',
  functions: '<path d="M4 6h16M4 12h16M4 18h10"/>',
  logs: '<path d="M6 3h9l4 4v14H6z"/><path d="M9 11h7M9 15h7M9 7h4"/>',
  settings: '<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/>',
  play: '<path d="M7 4v16l13-8z"/>',
  pause: '<path d="M7 4h4v16H7zM14 4h4v16h-4z"/>',
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/>',
  moon: '<path d="M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8z"/>',
  user: '<circle cx="12" cy="8" r="4"/><path d="M4 21a8 8 0 0 1 16 0"/>',
  down: '<path d="M6 9l6 6 6-6"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  csv: '<path d="M12 3v12M7 10l5 5 5-5M5 21h14"/>',
  pin: '<path d="M12 17v5M8 3h8l-1 6 3 3v2H6v-2l3-3z"/>',
  expand: '<path d="M15 3h6v6M9 21H3v-6M21 3l-7 7M3 21l7-7"/>',
  edit: '<path d="M4 20h4L19 9l-4-4L4 16z"/>',
  trash: '<path d="M4 7h16M9 7V4h6v3M6 7l1 14h10l1-14"/>',
  up: '<path d="M18 15l-6-6-6 6"/>',
  bell_off: '<path d="M6 16V11a6 6 0 0 1 9.5-4.9M18 11v5l2 2H8"/><path d="M10 21h4M3 3l18 18"/>',
  check: '<path d="M5 12l5 5 9-10"/>',
  warn: '<path d="M12 3 2 20h20z"/><path d="M12 10v4M12 17h.01"/>',
  crit: '<circle cx="12" cy="12" r="9"/><path d="M15 9l-6 6M9 9l6 6"/>',
  ok: '<circle cx="12" cy="12" r="9"/><path d="M8 12l3 3 5-6"/>',
  table: '<rect x="3" y="4" width="18" height="16" rx="1.5"/><path d="M3 10h18M9 10v10"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7"/>',
  search: '<circle cx="11" cy="11" r="7"/><path d="M21 21l-4.3-4.3"/>',
  ai: '<path d="M11 3l1.9 5.1L18 10l-5.1 1.9L11 17l-1.9-5.1L4 10l5.1-1.9z"/><path d="M18.5 14.5l.8 2.2 2.2.8-2.2.8-.8 2.2-.8-2.2-2.2-.8 2.2-.8z"/>',
};

export function icon(name, cls) {
  const s = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  s.setAttribute('viewBox', '0 0 24 24');
  s.setAttribute('fill', 'none');
  s.setAttribute('stroke', 'currentColor');
  s.setAttribute('stroke-width', '1.8');
  s.setAttribute('stroke-linecap', 'round');
  s.setAttribute('stroke-linejoin', 'round');
  s.setAttribute('aria-hidden', 'true');
  if (cls) s.setAttribute('class', cls);
  s.innerHTML = ICONS[name] || '';
  return s;
}

export const LOGO = '<svg viewBox="0 0 32 32"><rect width="32" height="32" rx="7" fill="var(--accent)"/><path d="M5 17h5l3-8 5 15 3-7h6" fill="none" stroke="white" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"/></svg>';

// ---------- API ----------

export class ApiError extends Error {
  constructor(status, msg) { super(msg); this.status = status; }
}

let onUnauthorized = null;
export function setUnauthorizedHandler(fn) { onUnauthorized = fn; }

export async function api(path, opts = {}) {
  const init = { method: opts.method || 'GET', headers: {}, credentials: 'same-origin' };
  if (opts.body !== undefined) init.body = JSON.stringify(opts.body);
  // The server requires this on every write, with or without a body.
  if (opts.body !== undefined || init.method !== 'GET') init.headers['Content-Type'] = 'application/json';
  if (opts.signal) init.signal = opts.signal;
  const res = await fetch('api/v1/' + path, init);
  let data = null;
  const text = await res.text();
  try { data = text ? JSON.parse(text) : null; } catch (e) { data = text; }
  if (!res.ok) {
    const msg = (data && data.error) || res.statusText;
    if (res.status === 401 && onUnauthorized && !opts.noAuthPrompt) onUnauthorized();
    throw new ApiError(res.status, msg);
  }
  return data;
}

export function qs(params) {
  const p = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v == null || v === '') continue;
    p.set(k, Array.isArray(v) ? v.join(',') : v);
  }
  return p.toString();
}

// ---------- formatting ----------

export function fmtNum(v, digits) {
  if (v == null || Number.isNaN(v)) return '–';
  const a = Math.abs(v);
  if (digits == null) digits = a >= 1000 ? 0 : a >= 100 ? 1 : a >= 10 ? 1 : a >= 1 ? 2 : a === 0 ? 0 : a >= 0.01 ? 2 : 3;
  let s = v.toLocaleString(undefined, { minimumFractionDigits: 0, maximumFractionDigits: digits });
  return s === '-0' ? '0' : s;
}

const SCALES = {
  'KiB/s': [['KiB/s', 1], ['MiB/s', 1024], ['GiB/s', 1024 ** 2]],
  'KiB': [['KiB', 1], ['MiB', 1024], ['GiB', 1024 ** 2]],
  'MiB': [['MiB', 1], ['GiB', 1024], ['TiB', 1024 ** 2]],
  'GiB': [['GiB', 1], ['TiB', 1024]],
  'bytes': [['B', 1], ['KiB', 1024], ['MiB', 1024 ** 2], ['GiB', 1024 ** 3], ['TiB', 1024 ** 4]],
  'bytes/s': [['B/s', 1], ['KiB/s', 1024], ['MiB/s', 1024 ** 2], ['GiB/s', 1024 ** 3]],
  'kilobits/s': [['kbit/s', 1], ['Mbit/s', 1000], ['Gbit/s', 1e6]],
  'ms': [['ms', 1], ['s', 1000]],
  'milliseconds': [['ms', 1], ['s', 1000]],
  'MHz': [['MHz', 1], ['GHz', 1000]],
  'percentage': [['%', 1]],
  'Celsius': [['°C', 1]],
};

// unitScale picks a display unit for values up to maxAbs.
export function unitScale(units, maxAbs) {
  const sc = SCALES[units];
  if (!sc) return { label: units || '', div: 1 };
  let best = sc[0];
  for (const s of sc) if (maxAbs >= s[1] * 0.95) best = s;
  return { label: best[0], div: best[1] };
}

export function fmtUnits(v, units) {
  if (v == null || Number.isNaN(v)) return '–';
  const s = unitScale(units, Math.abs(v));
  if (units === 'seconds') return fmtDuration(v);
  return fmtNum(v / s.div) + (s.label === '%' ? '%' : ' ' + s.label);
}

export function fmtDuration(sec) {
  if (sec == null || Number.isNaN(sec)) return '–';
  sec = Math.round(sec);
  const neg = sec < 0; sec = Math.abs(sec);
  const d = Math.floor(sec / 86400), hh = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  let out = d ? `${d}d ${hh}h` : hh ? `${hh}h ${m}m` : m ? `${m}m ${s}s` : `${s}s`;
  return (neg ? '-' : '') + out;
}

export function fmtTime(ts, withDate) {
  if (!ts) return '–';
  const d = new Date(ts * 1000);
  const t = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
  if (!withDate) return t;
  return d.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ' ' + t;
}

export function fmtAgo(ts) {
  if (!ts) return 'never';
  const s = Math.max(0, Date.now() / 1000 - ts);
  if (s < 60) return Math.round(s) + 's ago';
  if (s < 3600) return Math.round(s / 60) + 'm ago';
  if (s < 86400) return Math.round(s / 3600) + 'h ago';
  return Math.round(s / 86400) + 'd ago';
}

export function fmtBytes(b) { return fmtUnits(b, 'bytes'); }

export function fmtSpan(sec) {
  const units = [[31536000, 'y'], [86400, 'd'], [3600, 'h'], [60, 'm'], [1, 's']];
  for (const [n, u] of units) if (sec >= n && sec % n === 0) return sec / n + u;
  for (const [n, u] of units) if (sec >= n) return Math.round(sec / n) + u;
  return sec + 's';
}

// ---------- overlays ----------

export function toast(msg, isErr) {
  const t = h('div', { class: 'toast' + (isErr ? ' err' : '') }, msg);
  // stack on top of the toasts still showing
  const below = [...document.querySelectorAll('.toast')].reduce((y, x) => Math.max(y, window.innerHeight - x.getBoundingClientRect().top), 0);
  if (below) t.style.bottom = (below + 8) + 'px';
  document.body.append(t);
  setTimeout(() => t.remove(), isErr || msg instanceof Node ? 5000 : 2500);
}

export function modal(title, body, buttons, opts = {}) {
  return new Promise(resolve => {
    const close = v => { ov.remove(); document.removeEventListener('keydown', onKey); resolve(v); };
    if (opts.ref) opts.ref.close = close;
    const onKey = e => { if (e.key === 'Escape') close(null); };
    const foot = h('div', { class: 'foot' });
    for (const b of buttons || [{ label: 'Close', value: null }]) {
      foot.append(h('button', { class: 'btn ' + (b.cls || ''), onclick: async () => {
        if (b.action) { const r = await b.action(); if (r === false) return; close(r === undefined ? b.value : r); }
        else close(b.value);
      } }, b.label));
    }
    const box = h('div', { class: 'card modal' + (opts.wide ? ' wide' : '') }, h('h2', null, title), body, foot);
    const ov = h('div', { class: 'overlay', onmousedown: e => { if (e.target === ov && !opts.sticky) close(null); } }, box);
    document.body.append(ov);
    document.addEventListener('keydown', onKey);
    const f = box.querySelector('input,select,textarea');
    if (f) setTimeout(() => f.focus(), 30);
  });
}

export async function confirmDialog(title, text, okLabel = 'Delete') {
  const r = await modal(title, h('p', { class: 'muted' }, text), [{ label: 'Cancel', value: false }, { label: okLabel, value: true, cls: 'primary' }]);
  return r === true;
}

let openMenu = null;
export function popupMenu(anchor, items, opts = {}) {
  closeMenu();
  const m = h('div', { class: 'menu' });
  for (const it of items) {
    if (it === '-') { m.append(h('div', { class: 'sep' })); continue; }
    if (it.header) { m.append(h('div', { class: 'mh' }, it.header)); continue; }
    if (it.el) { m.append(it.el); continue; }
    m.append(h('div', { class: 'mi' + (it.on ? ' on' : ''), onclick: () => { closeMenu(); it.action && it.action(); } }, it.icon ? icon(it.icon) : null, it.label));
  }
  document.body.append(m);
  const r = anchor.getBoundingClientRect();
  const below = window.innerHeight - r.bottom - 12, above = r.top - 12;
  if (m.offsetHeight > below && above > below) {
    // open upward when there is more room above the anchor
    m.style.maxHeight = Math.min(m.offsetHeight, above) + 'px';
    m.style.top = (r.top - 4 - Math.min(m.offsetHeight, above)) + 'px';
  } else {
    m.style.maxHeight = Math.max(120, below) + 'px';
    m.style.top = (r.bottom + 4) + 'px';
  }
  let left = opts.alignRight ? r.right - m.offsetWidth : r.left;
  left = Math.max(8, Math.min(left, window.innerWidth - m.offsetWidth - 8));
  m.style.left = left + 'px';
  openMenu = m;
  // pointerdown, not mousedown: iOS sends no mouse events for a tap on
  // plain text or the page background, so the menu would stay open.
  setTimeout(() => document.addEventListener('pointerdown', outside, true), 0);
  return m;
}

function outside(e) { if (openMenu && !openMenu.contains(e.target)) closeMenu(); }
export function closeMenu() {
  if (openMenu) { openMenu.remove(); openMenu = null; }
  document.removeEventListener('pointerdown', outside, true);
}

export function statusPill(status) {
  const s = (status || '').toUpperCase();
  const cls = s === 'CRITICAL' ? 'st-critical' : s === 'WARNING' ? 'st-warning' : s === 'CLEAR' ? 'st-clear' : 'st-other';
  const ic = s === 'CRITICAL' ? 'crit' : s === 'WARNING' ? 'warn' : s === 'CLEAR' ? 'ok' : null;
  return h('span', { class: 'pill ' + cls }, ic ? icon(ic, 'ico') : null, s.charAt(0) + s.slice(1).toLowerCase());
}

export function debounce(fn, ms) {
  let t;
  return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); };
}

export function downloadText(name, text, type = 'text/csv') {
  const a = h('a', { href: URL.createObjectURL(new Blob([text], { type })), download: name });
  document.body.append(a); a.click(); a.remove();
}

export function cssVar(name) { return getComputedStyle(document.documentElement).getPropertyValue(name).trim(); }

// Categorical colors in fixed slot order (validated palette). Series 9-16 reuse
// the hues with a dashed stroke as secondary encoding; beyond 16 they share
// the hue but keep their own legend entry.
export function seriesStyle(i) {
  return { color: cssVar('--s' + ((i % 8) + 1)), dash: i >= 8 };
}

export function localInput(ts) {
  const d = new Date(ts * 1000);
  const p = n => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

// floatTip is a tooltip that follows the pointer (for SVG and bar charts).
// Mouse users lose it on mouseleave; on a phone, where a tap shows it and
// there is no mouseleave, a tap anywhere else or a scroll hides it.
const tips = new Set();
let selfScrollUntil = 0; // scrolls before this time are keepScroll's own
const userScroll = () => performance.now() > selfScrollUntil;
function hideTips(e) {
  for (const t of tips) if (!e || !t.owner || !t.owner.isConnected || !t.owner.contains(e.target)) t.hide();
}
document.addEventListener('pointerdown', hideTips, true);
document.addEventListener('scroll', () => { if (userScroll()) hideTips(); }, { capture: true, passive: true });

export function floatTip() {
  let el = null;
  const t = {
    owner: null,
    // show draws the tip at (x, y); owner is the element it describes, so a
    // tap inside it doesn't close the tip it is about to redraw.
    show(x, y, content, owner) {
      if (!el) { el = h('div', { class: 'vtip' }); document.body.append(el); }
      t.owner = owner || null;
      tips.add(t);
      el.replaceChildren(content);
      const r = el.getBoundingClientRect();
      const left = x + 14 + r.width > innerWidth ? x - 14 - r.width : x + 14;
      const top = Math.min(innerHeight - r.height - 6, Math.max(6, y - r.height / 2));
      el.style.left = Math.max(6, left) + 'px'; el.style.top = top + 'px';
    },
    hide() { el?.remove(); el = null; t.owner = null; tips.delete(t); t.onhide?.(); },
    onhide: null,
  };
  return t;
}

// ---- touch-friendly refreshes ----
// A view that redraws on a timer must not do it under the user's finger:
// rebuilding a table throws a sideways-scrolled table back to its left edge
// and stops a fling. userBusy says a finger is down or a scroll is under way.
let touching = 0, lastScroll = 0;
const setTouches = e => { touching = e.touches ? e.touches.length : 0; };
document.addEventListener('touchstart', setTouches, { capture: true, passive: true });
document.addEventListener('touchend', setTouches, { capture: true, passive: true });
document.addEventListener('touchcancel', setTouches, { capture: true, passive: true });
document.addEventListener('scroll', () => { if (userScroll()) lastScroll = Date.now(); }, { capture: true, passive: true });
export function userBusy() { return touching > 0 || Date.now() - lastScroll < 700; }

// whenIdle runs fn once the user is not touching or scrolling.
export function whenIdle(fn) {
  if (!userBusy()) { fn(); return; }
  setTimeout(() => whenIdle(fn), 250);
}

// keepScroll runs render, which rebuilds el's content, and puts the
// scrollable tables inside it (matched in order) back where they were, so a
// refresh doesn't snap a table back. keepTop false keeps only the sideways
// position, for redraws that change the rows (a new sort order starts at the
// top).
export function keepScroll(el, render, keepTop = true) {
  const pos = [...el.querySelectorAll('.table-wrap')].map(b => [b.scrollLeft, b.scrollTop]);
  render();
  el.querySelectorAll('.table-wrap').forEach((b, i) => {
    if (!pos[i]) return;
    selfScrollUntil = performance.now() + 150;
    b.scrollLeft = pos[i][0];
    if (keepTop) b.scrollTop = pos[i][1];
  });
}

// setTabs fills a tab strip with buttons (the selected one has class "on").
// It keeps the strip where the user scrolled it, and when the selection
// changes it scrolls the selected tab into view.
export function setTabs(el, buttons) {
  const x = el.scrollLeft;
  el.replaceChildren(...buttons);
  selfScrollUntil = performance.now() + 150;
  el.scrollLeft = x;
  const on = el.querySelector('.on');
  const key = on ? String([...el.children].indexOf(on)) : '';
  if (!on || el.dataset.on === key) return;
  el.dataset.on = key;
  requestAnimationFrame(() => {
    const a = on.getBoundingClientRect(), b = el.getBoundingClientRect();
    if (a.left < b.left || a.right > b.right) el.scrollLeft += a.left + a.width / 2 - (b.left + b.width / 2);
  });
}
