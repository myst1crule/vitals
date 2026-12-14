// Functions: live tables executed on a node (processes, connections, logs, services, mounts),
// plus the functions external plugins register (go.d, apps, systemd-journal, ...).

import { h, api, qs, icon, fmtNum, fmtTime, fmtDuration, fmtUnits, debounce } from '../util.js';
import { S, on, nodeName } from '../state.js';

const AUTO = { processes: 5, 'network-connections': 5, 'systemd-services': 15, 'mount-points': 15 };

export default function functionsView(root, params) {
  let host = S.scope !== 'all' ? S.scope : (S.nodes.find(n => n.local) || S.nodes[0] || {}).guid;
  let fname = params[0] || 'processes';
  let list = [];
  let table = null;
  let sortKey = null, desc = true;
  let timer = null;
  let gen = 0;
  const facetSel = {};
  const selArgs = {}; // function -> { selector id: value }
  const selEl = h('div', { class: 'row wrap mb' });

  const nodeSel = h('select', { onchange: () => { host = nodeSel.value; loadList(); } });
  const tabs = h('div', { class: 'tabs' });
  const paramsEl = h('div', { class: 'row wrap mb' });
  const filter = h('input', { type: 'search', placeholder: 'Filter rows…', style: { width: '260px' } });
  const facetsEl = h('div', { class: 'facets' });
  const info = h('span', { class: 'faint' });
  const autoChk = h('input', { type: 'checkbox', checked: true, onchange: () => schedule() });
  const box = h('div', { class: 'card' });
  root.append(
    h('div', { class: 'page-head' }, h('h1', null, 'Functions'), h('span', { class: 'sub' }, 'Live data pulled from the node on demand, for any node, through streaming parents.'),
      h('span', { class: 'grow' }), h('label', { class: 'field', style: { flexDirection: 'row', alignItems: 'center', gap: '8px' } }, 'Node', nodeSel)),
    tabs, paramsEl, selEl,
    h('div', { class: 'row mb' }, filter, h('span', { class: 'grow' }), info, h('label', { class: 'check' }, autoChk, 'Auto-refresh'),
      h('button', { class: 'btn sm', onclick: () => run() }, icon('refresh'), 'Refresh')),
    facetsEl, box);

  function renderNodes() {
    nodeSel.replaceChildren(...S.nodes.filter(n => n.functions || n.local).map(n => h('option', { value: n.guid, selected: n.guid === host }, n.hostname + (n.online ? '' : ' (offline)'))));
  }

  async function loadList() {
    renderNodes();
    try { list = await api('functions?' + qs({ host })) || []; }
    catch (e) { list = []; box.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'Functions unavailable on ' + nodeName(host)), e.message)); }
    if (!list.find(f => f.name === fname) && list.length) fname = list[0].name;
    renderTabs();
    renderParams();
    if (list.length) run();
  }

  function renderTabs() {
    tabs.replaceChildren(...list.map(f => h('button', {
      class: f.name === fname ? 'on' : '',
      title: [f.description, f.source && f.source !== 'built-in' ? 'From ' + f.source : ''].filter(Boolean).join('\n'),
      onclick: () => { location.hash = '#/functions/' + f.name; },
    }, f.title)));
  }

  const P = {};
  function renderParams() {
    const f = list.find(x => x.name === fname);
    paramsEl.replaceChildren();
    for (const k of Object.keys(P)) delete P[k];
    if (!f || !f.params) return;
    for (const p of f.params) {
      let el;
      if (p === 'since') el = h('select', null, [['900', 'last 15 min'], ['3600', 'last hour'], ['21600', 'last 6 hours'], ['86400', 'last 24 hours'], ['604800', 'last 7 days'], ['', 'any time']].map(([v, l]) => h('option', { value: v, selected: v === '3600' }, l)));
      else if (p === 'priority') el = h('select', null, [['', 'any priority'], ['0..3', 'errors and worse'], ['0..4', 'warnings and worse'], ['0..5', 'notice and worse'], ['0..6', 'info and worse']].map(([v, l]) => h('option', { value: v }, l)));
      else if (p === 'limit') el = h('select', null, ['200', '500', '1000', '5000'].map(v => h('option', { value: v, selected: v === '500' }, v + ' rows')));
      else el = h('input', { type: 'text', placeholder: p === 'unit' ? 'systemd unit, e.g. nginx.service' : p === 'query' ? 'search text' : p, onkeydown: e => { if (e.key === 'Enter') run(); } });
      P[p] = el;
      paramsEl.append(h('label', { class: 'field' }, p, el));
    }
    paramsEl.append(h('button', { class: 'btn primary', style: { alignSelf: 'flex-end' }, onclick: () => run() }, icon('search'), 'Run'));
    autoChk.checked = !!refreshOf(fname);
  }

  function refreshOf(name) {
    const f = list.find(x => x.name === name);
    return (f && f.refresh) || AUTO[name] || 0;
  }

  // Selectors are parameters a plugin function asks for (e.g. which job or database).
  function renderSelectors(t) {
    const sels = t.selectors || [];
    selEl.replaceChildren(...sels.map(sv => {
      const sel = h('select', { onchange: () => { (selArgs[fname] = selArgs[fname] || {})[sv.id] = sel.value; run(); } },
        sv.options.map(o => h('option', { value: o.id, selected: o.id === sv.selected }, o.name)));
      return h('label', { class: 'field', title: sv.help || '' }, sv.name, sel);
    }));
  }

  async function run() {
    const my = ++gen;
    const args = { host, name: fname };
    for (const [k, el] of Object.entries(P)) if (el.value) args[k] = el.value;
    Object.assign(args, selArgs[fname] || {});
    info.textContent = 'Running…';
    try {
      const t = await api('function?' + qs(args));
      if (my !== gen) return;
      if (!table || table.name !== t.name) { sortKey = t.sort; desc = t.desc; for (const k of Object.keys(facetSel)) delete facetSel[k]; }
      table = t;
      renderSelectors(t);
      info.textContent = `${t.rows.length} rows · ${fmtTime(t.updated || Date.now() / 1000)}`;
      draw();
    } catch (e) {
      if (my !== gen) return;
      info.textContent = '';
      box.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'Function failed'), e.message));
    }
    schedule();
  }

  function schedule() {
    clearTimeout(timer);
    const every = refreshOf(fname);
    if (autoChk.checked && every && root.isConnected) timer = setTimeout(() => { if (!document.hidden) run(); else schedule(); }, every * 1000);
  }

  function cell(col, v) {
    if (v == null || v === '') return h('td', { class: col.type === 'number' || col.type === 'percent' || col.type === 'duration' ? 'num' : '' }, '');
    switch (col.type) {
      case 'number': return h('td', { class: 'num' }, col.unit ? fmtUnits(v, col.unit) : fmtNum(v));
      case 'percent': return h('td', { class: 'num' }, h('div', { class: 'cellbar' }, fmtNum(v, 1) + '%', h('div', { class: 'b' }, h('div', { style: { width: Math.min(100, Math.max(0, v)) + '%' } }))));
      case 'time': return h('td', { class: 'nowrap' }, fmtTime(v, true));
      case 'duration': return h('td', { class: 'num nowrap' }, fmtDuration(v));
      case 'status': return h('td', null, statusCell(v));
      default: return h('td', { class: col.wide ? (fname === 'logs' ? 'wrap' : 'wide') : '', title: col.wide ? String(v) : null }, String(v));
    }
  }

  function draw() {
    const t = table;
    if (!t) return;
    const cols = t.columns;
    const idx = Object.fromEntries(cols.map((c, i) => [c.key, i]));
    // facets
    facetsEl.replaceChildren(...(t.facets || []).filter(f => idx[f] != null).map(f => {
      const counts = new Map();
      for (const r of t.rows) { const v = r[idx[f]] == null ? '' : String(r[idx[f]]); counts.set(v, (counts.get(v) || 0) + 1); }
      const vals = [...counts.entries()].sort((a, b) => b[1] - a[1]).slice(0, 200);
      const sel = h('select', { onchange: () => { facetSel[f] = sel.value; draw(); } },
        h('option', { value: '' }, `${cols[idx[f]].label}: all`), vals.map(([v, n]) => h('option', { value: v, selected: facetSel[f] === v }, `${v || '(empty)'} (${n})`)));
      return sel;
    }));
    const q = filter.value.trim().toLowerCase();
    let rows = t.rows.filter(r => {
      for (const [f, v] of Object.entries(facetSel)) if (v && String(r[idx[f]] ?? '') !== v) return false;
      return !q || r.some(x => x != null && String(x).toLowerCase().includes(q));
    });
    if (sortKey != null && idx[sortKey] != null) {
      const i = idx[sortKey];
      rows = rows.slice().sort((a, b) => {
        const x = a[i], y = b[i];
        const c = typeof x === 'number' && typeof y === 'number' ? x - y : String(x ?? '').localeCompare(String(y ?? ''), undefined, { numeric: true });
        return desc ? -c : c;
      });
    }
    const shown = rows.slice(0, 2000);
    box.replaceChildren(
      t.info ? h('div', { class: 'faint', style: { padding: '8px 10px' } }, t.info) : '',
      h('div', { class: 'table-wrap', style: { maxHeight: 'calc(100vh - 290px)', overflowY: 'auto' } }, h('table', { class: 't' },
        h('thead', null, h('tr', null, cols.map(c => h('th', {
          class: 'sortable ' + (['number', 'percent', 'duration'].includes(c.type) ? 'num' : ''),
          onclick: () => { if (sortKey === c.key) desc = !desc; else { sortKey = c.key; desc = c.type !== 'string'; } draw(); },
        }, c.label, c.unit && c.type !== 'number' ? ` (${c.unit})` : '', sortKey === c.key ? (desc ? ' ↓' : ' ↑') : '')))),
        h('tbody', null, shown.map(r => h('tr', null, cols.map((c, i) => cell(c, r[i]))))))),
      rows.length > shown.length ? h('div', { class: 'faint', style: { padding: '8px 10px' } }, `Showing ${shown.length} of ${rows.length} rows; refine the filter to see more.`) : '');
  }

  filter.oninput = debounce(draw, 120);
  loadList();
  const unsubs = [on('nodes', renderNodes)];
  return {
    update(p) {
      const n = p[0] || 'processes';
      if (n !== fname) { fname = n; table = null; selEl.replaceChildren(); renderTabs(); renderParams(); run(); }
      return true;
    },
    destroy() { gen++; clearTimeout(timer); unsubs.forEach(u => u()); },
  };
}

function statusCell(v) {
  const s = String(v).toLowerCase();
  if (['emerg', 'alert', 'crit', 'err', 'failed', 'error'].includes(s)) return h('span', { class: 'pill st-critical' }, v);
  if (['warning', 'activating', 'deactivating', 'reloading'].includes(s)) return h('span', { class: 'pill st-warning' }, v);
  if (['active', 'running', 'listen', 'established', 'ok'].includes(s)) return h('span', { class: 'pill st-clear' }, v);
  return h('span', { class: 'pill' }, v);
}

