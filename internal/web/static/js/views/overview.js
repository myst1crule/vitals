// Metrics overview: KPI tiles, then every chart grouped by section and family, with a TOC.

import { h, api, qs, fmtNum, fmtUnits, debounce, icon } from '../util.js';
import { S, on, scopeHosts, absTime, nodeName } from '../state.js';
import { VChart, fetchData } from '../chart.js';

const SECTION_INFO = {
  'System Overview': 'Key system-wide metrics: CPU, load, memory, disk and network totals, processes and pressure stall information.',
  'CPUs': 'Per-core utilization, interrupts and frequency.',
  'Memory': 'RAM and swap usage, page faults, kernel memory and OOM kills.',
  'Disks': 'Per-device bandwidth, operations, utilization, latency and backlog.',
  'Mount Points': 'Space and inode usage of mounted filesystems.',
  'Networking': 'Protocol statistics for IPv4/IPv6, TCP, UDP and sockets.',
  'Network Interfaces': 'Per-interface traffic, packets, errors, drops and link state.',
  'Applications': 'Resource usage per application group, aggregated across all processes of each group.',
  'Users': 'Resource usage per system user.',
  'Containers & VMs': 'Resource usage of containers and virtual machines (cgroups).',
  'systemd Services': 'Resource usage of systemd services (cgroups).',
  'Sensors': 'Hardware temperatures, fans, voltages and power.',
  'GPUs': 'Graphics processors: how busy each GPU is, its clock, how busy each of its engines is (render for 3D and compute, video for hardware decode and encode), and which containers use it. Per-process GPU use is in the Processes table.',
  'Anomaly Detection': 'Machine-learning anomaly detection: every metric is scored every second by an unsupervised model trained on its own history.',
  'Vitals Agent': 'Resource usage of the Vitals agent itself.',
};

const slug = s => s.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');

export default function overview(root, params) {
  let charts = [];
  let gen = 0;
  let pendingSection = params[0] || null;
  let shownKey = '';
  const sub = h('span', { class: 'sub' });
  const tiles = h('div', { class: 'tiles' });
  const content = h('div', { style: { minWidth: 0 } });
  const search = h('input', { type: 'search', placeholder: 'Filter charts…', oninput: debounce(() => applyFilter(), 150) });
  const tocList = h('div');
  const toc = h('aside', { class: 'toc' }, search, tocList);
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Metrics'), sub), tiles, h('div', { class: 'overview' }, content, toc));

  const tileState = buildTiles(tiles);
  const unsubs = [
    on('scope', () => { load(); tileState.refresh(); }),
    on('time', () => relayoutIfNeeded()),
    on('nodes', () => { if (S.scope === 'all') relayoutIfNeeded(); }),
    on('tick', n => { if (Math.floor(n / 1000) % 2 === 0) tileState.refresh(); }),
  ];
  const main = root.closest('.main');
  const onScroll = () => spy();
  main.addEventListener('scroll', onScroll, { passive: true });

  load();
  tileState.refresh();

  async function fetchDefs() {
    if (S.scope === 'all') {
      const ctxs = await api('contexts?' + qs({ hosts: scopeHosts() }));
      return (ctxs || []).map(c => ({
        key: c.context, title: c.title, section: c.section || 'Other', family: c.family || familyOf(c.context),
        priority: c.priority, last_t: c.last_t, first_t: c.first_t, units: c.units,
        spec: { kind: 'composite', context: c.context, hosts: scopeHosts(), groupBy: 'dimension', agg: defaultAgg(c) },
        search: (c.context + ' ' + c.title + ' ' + c.section + ' ' + c.family).toLowerCase(),
      }));
    }
    const r = await api('charts?' + qs({ host: S.scope }));
    return (r.charts || []).map(c => ({
      key: c.id, title: c.title, section: c.section || 'Other', family: c.family || '', priority: c.priority,
      last_t: c.last_t, first_t: c.first_t, units: c.units,
      spec: { kind: 'chart', host: S.scope, chart: c.id },
      search: (c.id + ' ' + c.title + ' ' + c.context + ' ' + c.section + ' ' + c.family + ' ' + Object.values(c.labels || {}).join(' ')).toLowerCase(),
    }));
  }

  let allDefs = [];
  async function load() {
    const my = ++gen;
    content.replaceChildren(h('div', { class: 'card empty' }, 'Loading charts…'));
    try {
      allDefs = await fetchDefs();
    } catch (e) {
      content.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'Failed to load charts'), e.message));
      return;
    }
    if (my !== gen) return;
    shownKey = '';
    layout();
  }

  function inWindow(d) {
    const t = absTime();
    return d.last_t >= t.after - 120 && (!d.first_t || d.first_t <= t.before);
  }

  function relayoutIfNeeded() {
    const key = allDefs.filter(inWindow).map(d => d.key).join(',');
    if (key !== shownKey) layout();
  }

  function layout() {
    for (const c of charts) c.destroy();
    charts = [];
    const defs = allDefs.filter(inWindow);
    shownKey = defs.map(d => d.key).join(',');
    const scopeLabel = S.scope === 'all' ? `${S.nodes.length} node${S.nodes.length > 1 ? 's' : ''}` : nodeName(S.scope);
    sub.textContent = `${defs.length} charts · ${scopeLabel}`;
    if (!defs.length) {
      content.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'No metrics in this time range'), 'Pick a more recent window, or check that the node is collecting.'));
      tocList.replaceChildren();
      return;
    }
    // section -> family -> defs
    const sections = new Map();
    for (const d of defs) {
      if (!sections.has(d.section)) sections.set(d.section, { name: d.section, prio: d.priority, fams: new Map() });
      const s = sections.get(d.section);
      s.prio = Math.min(s.prio, d.priority);
      if (!s.fams.has(d.family)) s.fams.set(d.family, { name: d.family, prio: d.priority, defs: [] });
      const f = s.fams.get(d.family);
      f.prio = Math.min(f.prio, d.priority);
      f.defs.push(d);
    }
    const ordered = [...sections.values()].sort((a, b) => a.prio - b.prio || a.name.localeCompare(b.name));
    const frag = document.createDocumentFragment();
    const tocFrag = document.createDocumentFragment();
    for (const s of ordered) {
      const fams = [...s.fams.values()].sort((a, b) => a.prio - b.prio || a.name.localeCompare(b.name, undefined, { numeric: true }));
      const secId = 'sec-' + slug(s.name);
      const sec = h('section', { class: 'section', id: secId }, h('h2', null, s.name), SECTION_INFO[s.name] ? h('div', { class: 'desc' }, SECTION_INFO[s.name]) : null);
      s.el = sec;
      const count = fams.reduce((n, f) => n + f.defs.length, 0);
      const tocSec = h('div', { class: 'sec', onclick: () => sec.scrollIntoView({ behavior: 'smooth' }) }, s.name, h('span', { class: 'n' }, count));
      tocFrag.append(tocSec);
      s.tocEl = tocSec;
      for (const f of fams) {
        const grid = h('div', { class: 'chart-grid' });
        let famEl = null;
        if (fams.length > 1 && f.name) {
          famEl = h('div', { class: 'family', id: secId + '--' + slug(f.name) }, f.name);
          sec.append(famEl);
          const tf = h('div', { class: 'fam', onclick: () => famEl.scrollIntoView({ behavior: 'smooth' }) }, f.name);
          tocFrag.append(tf);
          f.tocEl = tf;
        }
        f.famEl = famEl;
        sec.append(grid);
        f.defs.sort((a, b) => a.priority - b.priority || a.key.localeCompare(b.key, undefined, { numeric: true }));
        for (const d of f.defs) {
          const c = new VChart(d.spec, { title: d.title });
          c.def = d;
          c.mount(grid);
          charts.push(c);
        }
      }
      frag.append(sec);
    }
    content.replaceChildren(frag);
    tocList.replaceChildren(tocFrag);
    layoutSections = ordered;
    applyFilter();
    if (pendingSection) {
      const el = document.getElementById('sec-' + pendingSection);
      if (el) setTimeout(() => el.scrollIntoView(), 50);
      pendingSection = null;
    }
    spy();
  }

  let layoutSections = [];
  function applyFilter() {
    const q = search.value.trim().toLowerCase();
    for (const c of charts) c.el.classList.toggle('hidden', !!q && !c.def.search.includes(q));
    for (const s of layoutSections) {
      let any = false;
      for (const f of s.fams.values()) {
        const vis = f.defs.some(d => !q || d.search.includes(q));
        any = any || vis;
        if (f.famEl) f.famEl.classList.toggle('hidden', !vis);
        if (f.tocEl) f.tocEl.classList.toggle('hidden', !vis);
      }
      s.el.classList.toggle('hidden', !any);
      s.tocEl.classList.toggle('hidden', !any);
    }
  }

  function spy() {
    const top = main.getBoundingClientRect().top + 80;
    let cur = null;
    for (const s of layoutSections) {
      if (s.el.classList.contains('hidden')) continue;
      if (s.el.getBoundingClientRect().top <= top) cur = s;
    }
    for (const s of layoutSections) s.tocEl.classList.toggle('on', s === (cur || layoutSections[0]));
  }

  return {
    update(p) {
      const el = p[0] && document.getElementById('sec-' + p[0]);
      if (el) el.scrollIntoView({ behavior: 'smooth' });
      return true;
    },
    destroy() {
      gen++;
      unsubs.forEach(u => u());
      main.removeEventListener('scroll', onScroll);
      for (const c of charts) c.destroy();
      charts = [];
    },
  };
}

function familyOf(context) {
  const i = context.indexOf('.');
  return i > 0 ? context.slice(i + 1).split('_')[0] : context;
}

// Percent-like contexts read better averaged across instances; everything else sums.
function defaultAgg(c) {
  const u = (c.units || '').toLowerCase();
  if (u === 'percentage' || u === '%' || u === 'load' || u === 'celsius' || u === 'mhz' || u.includes('ms') || u === 'seconds') return 'average';
  return 'sum';
}

// ---------------- KPI tiles ----------------

function buildTiles(el) {
  const T = {};
  const mk = (key, label, accent) => {
    const value = h('div', { class: 'value' }, '–');
    const bar = h('div', { style: { width: '0%', background: accent || '' } });
    const subEl = h('div', { class: 'sub' }, ' ');
    const card = h('a', { class: 'card tile', href: '#/metrics', style: { color: 'inherit', textDecoration: 'none' } },
      h('div', { class: 'label' }, label), value, h('div', { class: 'bar' }, bar), subEl);
    el.append(card);
    T[key] = { value, bar, sub: subEl, card };
  };
  mk('cpu', 'CPU utilization');
  mk('load', 'Load (1 min)');
  mk('ram', 'RAM used');
  mk('disk', 'Disk I/O');
  mk('net', 'Network traffic');
  mk('anom', 'Anomaly rate', 'var(--anomaly)');

  const set = (k, v, unit, pct, sub) => {
    const t = T[k];
    t.value.replaceChildren(v, unit ? h('small', null, unit) : '');
    t.bar.style.width = pct == null ? '0%' : Math.max(0, Math.min(100, pct)) + '%';
    t.bar.parentElement.style.visibility = pct == null ? 'hidden' : '';
    t.sub.textContent = sub || ' ';
  };
  const last = s => { if (!s) return null; for (let i = s.values.length - 1; i >= 0; i--) if (s.values[i] != null) return s.values[i]; return null; };
  const byName = (r, n) => (r.series || []).find(s => s.name === n);
  const win = { after: -10, before: 0 };

  let busy = false;
  async function refresh() {
    if (busy || !el.isConnected) return;
    busy = true;
    const hosts = scopeHosts();
    const q = (context, agg) => fetchData({ kind: 'composite', context, hosts, agg, groupBy: 'dimension' }, 1, win).catch(() => null);
    try {
      const [cpu, load, ram, io, net, an] = await Promise.all([
        q('system.cpu', 'average'), q('system.load', 'average'), q('system.ram', 'sum'), q('system.io', 'sum'), q('system.net', 'sum'), q('anomaly_detection.anomaly_rate', 'average')]);
      if (cpu && cpu.series) {
        let u = 0;
        for (const s of cpu.series) if (s.name !== 'idle') u += last(s) || 0;
        set('cpu', fmtNum(u, 1), '%', u, hosts.length > 1 ? `average of ${hosts.length} nodes` : coresText());
      } else set('cpu', '–');
      if (load && load.series) {
        const l1 = last(byName(load, 'load1'));
        const cores = coreCount() / Math.max(1, hosts.length);
        set('load', fmtNum(l1, 2), '', cores ? l1 / cores * 100 : null, `${fmtNum(last(byName(load, 'load5')), 2)} · ${fmtNum(last(byName(load, 'load15')), 2)} (5m · 15m)`);
      } else set('load', '–');
      if (ram && ram.series) {
        let tot = 0;
        for (const s of ram.series) tot += last(s) || 0;
        const used = last(byName(ram, 'used')) || 0;
        set('ram', fmtUnits(used, 'MiB').split(' ')[0], ' ' + fmtUnits(used, 'MiB').split(' ')[1], tot ? used / tot * 100 : null, tot ? `${fmtNum(used / tot * 100, 1)}% of ${fmtUnits(tot, 'MiB')}` : '');
      } else set('ram', '–');
      const pair = (r, a, b, units) => {
        const x = Math.abs(last(byName(r, a)) || 0), y = Math.abs(last(byName(r, b)) || 0);
        const [v, u] = fmtUnits(x + y, units).split(' ');
        return { v, u, sub: `${fmtUnits(x, units)} in · ${fmtUnits(y, units)} out` };
      };
      if (io && io.series) { const p = pair(io, 'in', 'out', 'KiB/s'); set('disk', p.v, ' ' + p.u, null, p.sub.replace(' in', ' read').replace(' out', ' written')); } else set('disk', '–');
      if (net && net.series) { const p = pair(net, 'received', 'sent', 'kilobits/s'); set('net', p.v, ' ' + p.u, null, p.sub.replace(' in', ' received').replace(' out', ' sent')); } else set('net', '–');
      if (an && an.series && an.series.length) {
        const v = last(an.series[0]) || 0;
        set('anom', fmtNum(v, 2), '%', v, 'of metrics flagged anomalous now');
        T.anom.card.href = '#/anomalies';
      } else set('anom', 'off', '', null, 'machine learning disabled');
    } finally { busy = false; }
  }
  return { refresh };
}

function coreCount() {
  const hosts = scopeHosts();
  return S.nodes.filter(n => hosts.includes(n.guid)).reduce((a, n) => a + (n.cores || 0), 0);
}
function coresText() { const c = coreCount(); return c ? `${c} core${c > 1 ? 's' : ''}` : ''; }
