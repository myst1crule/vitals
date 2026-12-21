// Logs: an explorer for the systemd journal and log files of any node, and
// for the log functions of plugins (Netdata's systemd-journal, ...):
// full-text search, facets with counts, a histogram that zooms, paging back
// through history and a live tail.

import { h, api, qs, icon, fmtNum, cssVar, seriesStyle, debounce, downloadText, floatTip } from '../util.js';
import { S, on, nodeName } from '../state.js';

const RANGES = [[300, '5 minutes'], [900, '15 minutes'], [3600, '1 hour'], [6 * 3600, '6 hours'], [86400, '24 hours'], [3 * 86400, '3 days'], [7 * 86400, '7 days'], [30 * 86400, '30 days']];
const PRIO = ['emerg', 'alert', 'crit', 'err', 'warning', 'notice', 'info', 'debug'];
const PAGE = 200;

// The Logs page.
export default function logsView(root, params) {
  let host = S.scope !== 'all' ? S.scope : (S.nodes.find(n => n.local) || S.nodes[0] || {}).guid;
  let fname = params[0] || '';
  let explorer = null;
  const nodeSel = h('select', { onchange: () => { host = nodeSel.value; load(); } });
  const fnSel = h('select', { onchange: () => { fname = fnSel.value; location.hash = '#/logs/' + fname; } });
  const fnLabel = h('label', { class: 'field inline hidden' }, 'Explorer', fnSel);
  const body = h('div');
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Logs'),
    h('span', { class: 'sub' }, 'Search, filter and follow the logs of any node.'), h('span', { class: 'grow' }),
    fnLabel, h('label', { class: 'field inline' }, 'Node', nodeSel)), body);

  function renderNodes() {
    nodeSel.replaceChildren(...S.nodes.filter(n => n.functions || n.local).map(n => h('option', { value: n.guid, selected: n.guid === host }, n.hostname + (n.online ? '' : ' (offline)'))));
  }

  async function load() {
    renderNodes();
    let list = [];
    try { list = (await api('functions?' + qs({ host })) || []).filter(f => f.name === 'logs' || (f.tags || '').includes('logs')); }
    catch (e) { body.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'Logs unavailable on ' + nodeName(host)), e.message)); return; }
    if (!list.length) { body.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'No logs on ' + nodeName(host)), 'Vitals found no systemd journal, text logs under /var/log, container logs or log function here. In Docker, mount the host\'s /var/log at /host/var/log and the Docker socket (see compose.yaml); logs kept elsewhere can be added with VITALS_LOG_PATHS.')); return; }
    if (!list.find(f => f.name === fname)) fname = list[0].name;
    fnSel.replaceChildren(...list.map(f => h('option', { value: f.name, selected: f.name === fname }, f.title + (f.source && f.source !== 'built-in' ? ' · ' + f.source : ''))));
    fnLabel.classList.toggle('hidden', list.length < 2);
    mount();
  }

  function mount() {
    explorer?.destroy();
    body.replaceChildren();
    explorer = logExplorer(body, { host, fname });
  }

  load();
  const unsubs = [on('nodes', renderNodes)];
  return {
    update(p) { if ((p[0] || '') !== fname && p[0]) { fname = p[0]; fnSel.value = fname; mount(); } return true; },
    destroy() { explorer?.destroy(); unsubs.forEach(u => u()); },
  };
}

// logExplorer mounts the explorer of one log function in el.
export function logExplorer(el, { host, fname }) {
  const st = {
    source: '', range: 3600, after: 0, before: 0, // absolute after/before when zoomed
    query: '', filters: {}, histogram: 'PRIORITY', live: false,
  };
  let info = null, rows = [], gen = 0, liveTimer = null, fullTimer = null, open = new Set(), facetQuery = '', expanded = new Set(['PRIORITY', 'SYSLOG_IDENTIFIER', '_SYSTEMD_UNIT', 'CONTAINER_NAME']);
  let more = true, busy = false;
  const tip = floatTip();

  const search = h('input', { type: 'search', class: 'grow', placeholder: 'Search all fields — words must all match; use * as a wildcard and ! to exclude', onkeydown: e => { if (e.key === 'Enter') { st.query = search.value.trim(); query(); } } });
  const rangeSel = h('select', { onchange: () => { st.range = +rangeSel.value; st.after = st.before = 0; query(); } },
    RANGES.map(([v, l]) => h('option', { value: v, selected: v === st.range }, 'Last ' + l)));
  const srcSel = h('select', { onchange: () => { st.source = srcSel.value; st.filters = {}; query(); } });
  const liveBtn = h('button', { class: 'btn', title: 'Follow new entries as they arrive', onclick: () => setLive(!st.live) });
  const zoomBtn = h('button', { class: 'btn hidden', onclick: () => { st.after = st.before = 0; query(); } }, icon('x'), 'Reset zoom');
  const status = h('div', { class: 'logx-status faint' });
  const histSel = h('select', { class: 'sm', onchange: () => { st.histogram = histSel.value; query(); } });
  const histBox = h('div', { class: 'logx-hist' });
  const legend = h('div', { class: 'logx-legend' });
  const facetsEl = h('div', { class: 'logx-facets' });
  const facetSearch = h('input', { type: 'search', placeholder: 'Find a field or value…', oninput: debounce(() => { facetQuery = facetSearch.value.trim().toLowerCase(); drawFacets(); }, 150) });
  const chipsEl = h('div', { class: 'logx-chips' });
  const tbody = h('tbody');
  const moreBtn = h('button', { class: 'btn', onclick: () => page() }, 'Load older entries');
  const foot = h('div', { class: 'logx-foot' }, moreBtn);
  const tableWrap = h('div', { class: 'logx-table' }, h('table', { class: 't logt' },
    h('thead', null, h('tr', null, h('th', null, 'Time'), h('th', null, 'Priority'), h('th', null, 'Source'), h('th', null, 'Unit'), h('th', null, 'Host'), h('th', null, 'Message'))), tbody), foot);
  tableWrap.addEventListener('scroll', () => { if (!st.live && more && !busy && tableWrap.scrollTop + tableWrap.clientHeight > tableWrap.scrollHeight - 300) page(); });

  el.append(h('div', { class: 'logx' },
    h('aside', { class: 'card logx-side' }, facetSearch, facetsEl),
    h('div', { class: 'logx-main' },
      h('div', { class: 'row wrap logx-bar' }, search, h('button', { class: 'btn primary', onclick: () => { st.query = search.value.trim(); query(); } }, icon('search'), 'Search'),
        srcSel, rangeSel, zoomBtn, liveBtn,
        h('button', { class: 'btn icon', title: 'Refresh', onclick: () => query() }, icon('refresh')),
        h('button', { class: 'btn icon', title: 'Download the loaded entries (JSON lines, every field)', onclick: exportRows }, icon('csv'))),
      chipsEl,
      h('div', { class: 'card logx-histcard' }, h('div', { class: 'row' }, h('b', null, 'Entries over time'), h('span', { class: 'faint' }, 'drag to zoom'), h('span', { class: 'grow' }), legend, h('label', { class: 'faint row' }, 'split by', histSel)), histBox),
      status,
      h('div', { class: 'card' }, tableWrap))));

  function setLive(on) {
    st.live = on;
    liveBtn.replaceChildren(icon(on ? 'pause' : 'play'), on ? 'Live' : 'Follow');
    liveBtn.classList.toggle('primary', on);
    clearInterval(liveTimer); clearInterval(fullTimer);
    if (on) {
      st.after = st.before = 0;
      query();
      liveTimer = setInterval(() => { if (!document.hidden) tail(); }, 2000);
      fullTimer = setInterval(() => { if (!document.hidden) query(true); }, 20000);
    }
  }
  setLive(false);

  function args(extra) {
    const a = { host, name: fname, source: st.source, query: st.query, histogram: st.histogram, last: PAGE };
    if (st.after) { a.after = st.after; a.before = st.before; } else { a.after = -st.range; }
    for (const [k, v] of Object.entries(st.filters)) if (v.size) a[k] = [...v].join(',');
    return Object.assign(a, extra);
  }

  async function call(a) { return api('function?' + qs(a)); }

  // query runs the whole query: facets, histogram and the newest page.
  async function query(keepScroll) {
    const my = ++gen;
    busy = true;
    if (!keepScroll) status.textContent = 'Searching…';
    try {
      const t = await call(args());
      if (my !== gen) return;
      if (!t.logs) throw new Error('this function did not answer as a log explorer');
      info = t.logs;
      rows = t.rows || [];
      more = rows.length >= PAGE;
      if (!st.source && info.source) st.source = info.source;
      drawAll(keepScroll);
    } catch (e) {
      if (my !== gen) return;
      status.textContent = '';
      tbody.replaceChildren(h('tr', null, h('td', { colspan: 6 }, h('div', { class: 'empty' }, h('b', null, 'The query failed'), e.message))));
      histBox.replaceChildren();
    } finally { if (my === gen) busy = false; }
  }

  // page loads the entries older than the oldest one shown.
  async function page() {
    if (!rows.length || busy || !more) return;
    busy = true;
    moreBtn.disabled = true;
    const my = gen;
    try {
      const anchor = Math.round(rows[rows.length - 1][0] * 1e6);
      const t = await call(args({ anchor, direction: 'backward', data_only: 'true' }));
      if (my !== gen) return;
      const got = t.rows || [];
      more = got.length >= PAGE;
      rows = rows.concat(got);
      drawRows(got, false);
      drawStatus();
    } catch (e) { status.textContent = e.message; }
    finally { busy = false; moreBtn.disabled = false; drawFoot(); }
  }

  // tail adds the entries newer than the newest one shown.
  async function tail() {
    if (busy) return;
    const newest = rows.length ? Math.round(rows[0][0] * 1e6) : (info && info.newest) || 0;
    const my = gen;
    try {
      const t = await call(args({ anchor: newest, tail: 'true', data_only: 'true', after: -st.range }));
      if (my !== gen || !(t.rows || []).length) return;
      const fresh = t.rows.filter(r => r[0] * 1e6 > newest);
      rows = fresh.concat(rows).slice(0, 5000);
      drawRows(fresh, true);
      drawStatus();
    } catch (e) { /* keep following */ }
  }

  function drawAll(keepScroll) {
    drawFacets();
    drawChips();
    drawHist();
    drawStatus();
    srcSel.replaceChildren(...(info.sources || []).map(o => h('option', { value: o.id, selected: o.id === st.source }, o.name)));
    srcSel.classList.toggle('hidden', (info.sources || []).length < 2);
    zoomBtn.classList.toggle('hidden', !st.after);
    open = keepScroll ? open : new Set();
    tbody.replaceChildren();
    drawRows(rows, false);
    if (!keepScroll) tableWrap.scrollTop = 0;
  }

  function drawStatus() {
    const it = info.items || {};
    status.replaceChildren(
      h('span', null, `${fmtNum(it.matched || 0)} matching of ${fmtNum(it.evaluated || 0)} entries read · showing ${fmtNum(rows.length)}`),
      info.partial ? h('span', { class: 'pill st-warning', title: 'The query read the most entries it may; older entries in the range were left out. Narrow the time range to see them.' }, 'partial') : '',
      st.live ? h('span', { class: 'pill st-clear' }, 'following') : '');
    drawFoot();
  }

  function drawFoot() {
    moreBtn.classList.toggle('hidden', !more || st.live);
    foot.querySelector('.faint')?.remove();
    if (!more && rows.length) foot.append(h('span', { class: 'faint' }, 'No older entries in this time range.'));
  }

  // ---- facets ----
  function toggleFilter(field, value) {
    const s = st.filters[field] || (st.filters[field] = new Set());
    if (s.has(value)) s.delete(value); else s.add(value);
    if (!s.size) delete st.filters[field];
    expanded.add(field);
    query();
  }

  function drawFacets() {
    const fs = (info.facets || []).slice().sort((a, b) => (st.filters[b.id] ? 1 : 0) - (st.filters[a.id] ? 1 : 0));
    facetsEl.replaceChildren(...fs.map(f => {
      let opts = f.options;
      const nameHit = !facetQuery || f.name.toLowerCase().includes(facetQuery) || f.id.toLowerCase().includes(facetQuery);
      if (!nameHit) opts = opts.filter(o => (o.name || '').toLowerCase().includes(facetQuery));
      if (!opts.length) return null;
      const sel = st.filters[f.id];
      const isOpen = expanded.has(f.id) || !!facetQuery || !!sel;
      const all = f._all;
      const shown = isOpen ? (all ? opts : opts.slice(0, 8)) : [];
      const head = h('button', { class: 'logx-fhead', onclick: () => { if (expanded.has(f.id)) expanded.delete(f.id); else expanded.add(f.id); drawFacets(); } },
        h('span', { class: 'caret' + (isOpen ? ' open' : '') }, '▸'), h('span', { class: 'grow', title: f.id }, f.name),
        sel ? h('span', { class: 'pill sm' }, sel.size + ' selected') : h('span', { class: 'faint' }, f.options.length));
      const list = shown.map(o => h('label', { class: 'logx-opt' + (sel && sel.has(o.id) ? ' on' : '') + (o.count ? '' : ' zero') },
        h('input', { type: 'checkbox', checked: !!(sel && sel.has(o.id)), onchange: () => toggleFilter(f.id, o.id) }),
        h('span', { class: 'grow', title: o.id }, o.name || o.id), h('span', { class: 'n' }, fmtNum(o.count))));
      const rest = isOpen && !all && opts.length > 8 ? h('button', { class: 'linkbtn', onclick: () => { f._all = true; drawFacets(); } }, `Show all ${opts.length}`) : null;
      return h('div', { class: 'logx-facet' }, head, list, rest);
    }));
    if (!fs.length) facetsEl.append(h('div', { class: 'faint', style: { padding: '8px' } }, 'No fields to filter by in this range.'));
    histSel.replaceChildren(...(info.histograms || []).map(o => h('option', { value: o.id, selected: o.id === st.histogram }, o.name)));
  }

  function drawChips() {
    const chips = [];
    for (const [f, vs] of Object.entries(st.filters)) {
      const facet = (info.facets || []).find(x => x.id === f);
      for (const v of vs) {
        const o = facet && facet.options.find(x => x.id === v);
        chips.push(h('span', { class: 'chip' }, h('span', { class: 'faint' }, (facet ? facet.name : f) + ':'), ' ', o ? o.name : v,
          h('button', { class: 'x', title: 'Remove this filter', onclick: () => toggleFilter(f, v) }, '×')));
      }
    }
    if (st.query) chips.push(h('span', { class: 'chip' }, h('span', { class: 'faint' }, 'text:'), ' ', st.query, h('button', { class: 'x', onclick: () => { st.query = ''; search.value = ''; query(); } }, '×')));
    if (chips.length > 1) chips.push(h('button', { class: 'linkbtn', onclick: () => { st.filters = {}; st.query = ''; search.value = ''; query(); } }, 'Clear all'));
    chipsEl.replaceChildren(...chips);
  }

  // ---- histogram ----
  function seriesColor(field, s, i) {
    if (s.id === '\u0000other') return cssVar('--text-tertiary');
    if (field === 'PRIORITY') {
      const p = /^\d$/.test(s.id) ? +s.id : PRIO.indexOf(s.name);
      if (p >= 0 && p <= 3) return cssVar('--critical');
      if (p === 4) return cssVar('--warning');
      if (p === 5) return cssVar('--s1');
      if (p === 6) return cssVar('--axis');
      if (p === 7) return cssVar('--border-strong');
    }
    return seriesStyle(i).color;
  }

  function drawHist() {
    const hg = info.histogram;
    histBox.replaceChildren();
    legend.replaceChildren();
    if (!hg || !hg.buckets || !hg.buckets.length || !(hg.series || []).length) { histBox.append(h('div', { class: 'faint', style: { padding: '20px', textAlign: 'center' } }, 'No entries in this range.')); return; }
    const colors = hg.series.map((s, i) => seriesColor(hg.field, s, i));
    if (hg.series.length > 1) legend.append(...hg.series.map((s, i) => h('span', { class: 'li' }, h('span', { class: 'sw', style: { background: colors[i] } }), s.name)));
    const W = Math.max(300, histBox.clientWidth || 800), H = 120, padL = 40, padB = 18, padT = 6;
    const n = hg.buckets.length;
    const totals = hg.buckets.map(b => b.slice(1).reduce((a, x) => a + x, 0));
    const maxV = Math.max(1, ...totals);
    const bw = (W - padL) / n;
    const gap = bw > 4 ? 1 : 0;
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('width', W); svg.setAttribute('height', H); svg.setAttribute('class', 'logx-svg');
    const mk = (tag, attrs) => { const e = document.createElementNS(ns, tag); for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v); return e; };
    const plotH = H - padB - padT;
    // gridlines and the y-axis maximum
    for (const f of [0.5, 1]) svg.append(mk('line', { x1: padL, x2: W, y1: padT + plotH * (1 - f), y2: padT + plotH * (1 - f), class: 'grid' }));
    svg.append(mk('line', { x1: padL, x2: W, y1: padT + plotH, y2: padT + plotH, class: 'base' }));
    const yl = mk('text', { x: padL - 6, y: padT + 9, 'text-anchor': 'end', class: 'ax' }); yl.textContent = fmtNum(maxV); svg.append(yl);
    hg.buckets.forEach((b, i) => {
      let y = padT + plotH;
      const x = padL + i * bw + gap / 2;
      const segs = b.slice(1).map((v, k) => [v, k]).filter(([v]) => v > 0);
      segs.forEach(([v, k], j) => {
        const hh = v / maxV * plotH;
        const top = j === segs.length - 1;
        const r = mk('rect', { x, y: y - hh, width: Math.max(1, bw - gap), height: Math.max(top ? 0.5 : 0, hh - (top ? 0 : 1)), fill: colors[k], rx: top && bw > 5 ? 1.5 : 0 });
        svg.append(r);
        y -= hh;
      });
    });
    // time labels
    const span = n * hg.step;
    const fmtT = t => { const d = new Date(t * 1000); return span > 2 * 86400 ? d.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ' ' + d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false }) : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: span < 600 ? '2-digit' : undefined, hour12: false }); };
    const nl = Math.max(2, Math.min(7, Math.floor((W - padL) / 120)));
    for (let k = 0; k < nl; k++) {
      const i = Math.round(k * (n - 1) / (nl - 1));
      const tx = mk('text', { x: padL + i * bw + bw / 2, y: H - 4, 'text-anchor': k === 0 ? 'start' : k === nl - 1 ? 'end' : 'middle', class: 'ax' });
      tx.textContent = fmtT(hg.buckets[i][0]);
      svg.append(tx);
    }
    // hover and drag-to-zoom
    const hover = mk('rect', { x: 0, y: padT, width: bw, height: plotH, class: 'hover', visibility: 'hidden' });
    const selR = mk('rect', { x: 0, y: padT, width: 0, height: plotH, class: 'sel', visibility: 'hidden' });
    svg.append(hover, selR);
    const idxAt = ev => { const r = svg.getBoundingClientRect(); return Math.max(0, Math.min(n - 1, Math.floor((ev.clientX - r.left - padL) / bw))); };
    let drag = null;
    svg.addEventListener('mousemove', ev => {
      const i = idxAt(ev);
      hover.setAttribute('x', padL + i * bw); hover.setAttribute('visibility', 'visible');
      if (drag != null) {
        const a = Math.min(drag, i), b = Math.max(drag, i);
        selR.setAttribute('x', padL + a * bw); selR.setAttribute('width', (b - a + 1) * bw); selR.setAttribute('visibility', 'visible');
      }
      const b = hg.buckets[i];
      const lines = hg.series.map((s, k) => [s, b[k + 1], colors[k]]).filter(x => x[1] > 0);
      tip.show(ev.clientX, ev.clientY, h('div', null,
        h('div', { class: 'tt-h' }, fmtT(b[0]), ' – ', fmtT(b[0] + hg.step)),
        lines.length ? lines.map(([s, v, c]) => h('div', { class: 'tt-r' }, h('span', { class: 'sw', style: { background: c } }), h('span', { class: 'grow' }, s.name), h('b', null, fmtNum(v))))
          : h('div', { class: 'faint' }, 'no entries'),
        lines.length > 1 ? h('div', { class: 'tt-r tt-t' }, h('span', { class: 'grow' }, 'Total'), h('b', null, fmtNum(totals[i]))) : ''), svg);
    });
    tip.onhide = () => hover.setAttribute('visibility', 'hidden');
    svg.addEventListener('mouseleave', () => { hover.setAttribute('visibility', 'hidden'); tip.hide(); });
    svg.addEventListener('mousedown', ev => { drag = idxAt(ev); ev.preventDefault(); });
    const up = ev => {
      if (drag == null) return;
      const i = idxAt(ev), a = Math.min(drag, i), b = Math.max(drag, i);
      drag = null; selR.setAttribute('visibility', 'hidden');
      if (b > a || n > 1) {
        st.after = hg.buckets[a][0]; st.before = hg.buckets[b][0] + hg.step;
        if (st.live) setLive(false);
        query();
      }
    };
    svg.addEventListener('mouseup', up);
    histBox.append(svg);
  }

  // ---- rows ----
  function prioClass(p) {
    const i = PRIO.indexOf(String(p).toLowerCase());
    return i >= 0 && i <= 3 ? 'p-crit' : i === 4 ? 'p-warn' : i === 5 ? 'p-notice' : i === 7 ? 'p-debug' : '';
  }

  function fmtStamp(ts) {
    const d = new Date(ts * 1000), p = (n, w = 2) => String(n).padStart(w, '0');
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}.${p(d.getMilliseconds(), 3)}`;
  }

  function rowEl(r, fresh) {
    const [ts, prio, src, unit, hostn, msg, fields] = r;
    const key = ts + '|' + (msg || '').slice(0, 40);
    const tr = h('tr', { class: 'click ' + prioClass(prio) + (fresh ? ' fresh' : '') },
      h('td', { class: 'nowrap mono' }, fmtStamp(ts)), h('td', null, h('span', { class: 'prio' }, prio)),
      h('td', { class: 'nowrap' }, src || ''), h('td', { class: 'nowrap faint' }, unit || ''), h('td', { class: 'nowrap faint' }, hostn || ''),
      h('td', { class: 'msg' }, msg || ''));
    tr.onclick = () => {
      if (tr.nextSibling && tr.nextSibling.classList.contains('detail')) { tr.nextSibling.remove(); open.delete(key); return; }
      open.add(key);
      tr.after(detailEl(fields || {}));
    };
    return tr;
  }

  function detailEl(fields) {
    const facetIds = new Set((info.facets || []).map(f => f.id));
    const keys = Object.keys(fields).sort((a, b) => (a === 'MESSAGE' ? -1 : b === 'MESSAGE' ? 1 : 0) || (a.startsWith('_') - b.startsWith('_')) || a.localeCompare(b));
    return h('tr', { class: 'detail' }, h('td', { colspan: 6 }, h('table', { class: 'fields' }, keys.map(k => h('tr', null,
      h('th', { class: 'mono' }, k),
      h('td', { class: 'mono' }, fields[k]),
      h('td', { class: 'nowrap' }, facetIds.has(k) || (fields[k] || '').length < 200 ? h('button', { class: 'btn sm ghost', title: 'Show only entries with this value', onclick: e => { e.stopPropagation(); toggleFilter(k, fields[k]); } }, icon('plus'), 'filter') : ''))))));
  }

  function drawRows(list, prepend) {
    if (!list.length && !rows.length) {
      const empty = (info.items || {}).evaluated === 0;
      const others = (info.sources || []).filter(o => o.id !== st.source);
      tbody.replaceChildren(h('tr', null, h('td', { colspan: 6 }, h('div', { class: 'empty' },
        h('b', null, empty ? 'This source has no entries in this time range' : 'No entries match'),
        empty ? 'Widen the time range' + (others.length ? ', or look at another source:' : '.') : 'Widen the time range or remove filters.',
        empty && others.length ? h('div', { class: 'row wrap', style: { justifyContent: 'center', marginTop: '10px' } },
          others.slice(0, 6).map(o => h('button', { class: 'btn sm', onclick: () => { st.source = o.id; st.filters = {}; query(); } }, o.name))) : ''))));
      return;
    }
    if (tbody.querySelector('.empty')) tbody.replaceChildren();
    const frag = document.createDocumentFragment();
    for (const r of list) frag.append(rowEl(r, prepend));
    if (prepend) tbody.prepend(frag); else tbody.append(frag);
    if (prepend) setTimeout(() => tbody.querySelectorAll('tr.fresh').forEach(x => x.classList.remove('fresh')), 1500);
    while (tbody.children.length > 6000) tbody.lastChild.remove();
  }

  function exportRows() {
    const text = rows.map(r => JSON.stringify(Object.assign({ __REALTIME_TIMESTAMP: Math.round(r[0] * 1e6) }, r[6] || { MESSAGE: r[5] }))).join('\n') + '\n';
    downloadText(`logs-${nodeName(host)}-${new Date().toISOString().slice(0, 19)}.jsonl`, text, 'application/x-ndjson');
  }

  const ro = new ResizeObserver(debounce(() => { if (info) drawHist(); }, 150));
  ro.observe(histBox);
  query();
  return {
    destroy() { gen++; clearInterval(liveTimer); clearInterval(fullTimer); ro.disconnect(); tip.hide(); },
  };
}
