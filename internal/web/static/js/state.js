// Global UI state shared by the shell, views and charts.

export const S = {
  info: null,
  me: { user: '', role: 'anonymous', level: 1 },
  nodes: [],
  scope: localStorage.getItem('vitals.scope') || 'all', // 'all' or a node guid
  time: { after: -900, before: 0 },                       // relative (<=0) or absolute unix seconds
  paused: false,
  lastRelative: -900,
  highlight: null,                                       // {after, before} absolute, for correlations
  alertCounts: { warning: 0, critical: 0 },
};

export const bus = new EventTarget();
export function emit(name, detail) { bus.dispatchEvent(new CustomEvent(name, { detail })); }
export function on(name, fn) { const f = e => fn(e.detail); bus.addEventListener(name, f); return () => bus.removeEventListener(name, f); }

export function isLive() { return S.time.before <= 0 && !S.paused; }

export function setTime(after, before) {
  S.time = { after: Math.round(after), before: Math.round(before) };
  if (before > 0) S.paused = true;
  else { S.paused = false; S.lastRelative = S.time.after; }
  emit('time', S.time);
}

// resetLive returns to the last relative window, following "now".
export function resetLive() { setTime(S.lastRelative || -900, 0); }

// absTime resolves the global window to absolute [after, before].
export function absTime(t = S.time) {
  const now = Math.floor(Date.now() / 1000);
  let before = t.before <= 0 ? now + t.before : t.before;
  let after = t.after <= 0 ? before + t.after : t.after;
  return { after, before };
}

export function setHighlight(h) { S.highlight = h; emit('highlight', h); }

export function setScope(scope) {
  S.scope = scope;
  try { localStorage.setItem('vitals.scope', scope); } catch (e) { }
  emit('scope', scope);
}

export function scopeHosts() {
  if (S.scope === 'all') return S.nodes.map(n => n.guid);
  return [S.scope];
}

export function nodeName(guid) {
  const n = S.nodes.find(n => n.guid === guid);
  return n ? n.hostname : guid.slice(0, 8);
}

export function can(level) { return (S.me.level || 0) >= level; }
export const VIEWER = 2, MANAGER = 3, ADMIN = 4;
