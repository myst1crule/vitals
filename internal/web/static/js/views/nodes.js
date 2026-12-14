// Nodes: every agent this one knows about (itself plus streaming children).

import { h, api, icon, fmtNum, fmtBytes, fmtAgo, fmtDuration, confirmDialog, toast, cssVar } from '../util.js';
import { S, on, setScope, can, ADMIN } from '../state.js';
import { fetchData, sparkline } from '../chart.js';

const CPU_DIMS = ['user', 'system', 'nice', 'iowait', 'irq', 'softirq', 'steal', 'guest', 'guest_nice'];

export default function nodesView(root) {
  const sub = h('span', { class: 'sub' });
  const grid = h('div', { class: 'node-grid' });
  const connect = h('div', { class: 'card panel mt' });
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Nodes'), sub), grid, connect);
  let cards = new Map();
  let kpi = null;

  function render() {
    const nodes = [...S.nodes].sort((a, b) => (b.local - a.local) || (b.online - a.online) || a.hostname.localeCompare(b.hostname));
    const on_ = nodes.filter(n => n.online).length;
    sub.textContent = `${nodes.length} node${nodes.length !== 1 ? 's' : ''} · ${on_} online`;
    grid.replaceChildren();
    cards = new Map();
    for (const n of nodes) {
      const els = { cpu: h('div', { class: 'v' }, '–'), ram: h('div', { class: 'v' }, '–'), load: h('div', { class: 'v' }, '–'), spark: h('div', { class: 'spark' }) };
      const os = [n.os + (n.os_version ? ' ' + n.os_version : ''), n.cores ? n.cores + ' cores' : '', n.ram_bytes ? fmtBytes(n.ram_bytes) + ' RAM' : '', n.arch].filter(Boolean).join(' · ');
      const alerts = [];
      if (n.alerts_critical) alerts.push(h('span', { class: 'pill st-critical' }, icon('crit', 'ico'), n.alerts_critical));
      if (n.alerts_warning) alerts.push(h('span', { class: 'pill st-warning' }, icon('warn', 'ico'), n.alerts_warning));
      const status = n.local ? 'this agent' : n.virtual ? (n.online ? 'virtual node · collected by ' + n.virtual + '.plugin' : 'virtual node · no data since ' + fmtAgo(n.last_seen))
        : n.online ? (n.via ? 'streaming via ' + n.via : 'streaming') : 'offline · last seen ' + fmtAgo(n.last_seen);
      const actions = [];
      if (!n.local && !n.online && can(ADMIN)) {
        actions.push(h('button', { class: 'btn sm ghost danger', title: 'Remove node', onclick: async e => {
          e.stopPropagation();
          if (!await confirmDialog('Remove ' + n.hostname + '?', 'The node and its metadata are forgotten. Its stored metrics age out with normal retention. If it reconnects it will reappear.', 'Remove')) return;
          try { await api('nodes/' + n.guid, { method: 'DELETE' }); S.nodes = S.nodes.filter(x => x.guid !== n.guid); render(); toast('Node removed'); }
          catch (x) { toast(x.message, true); }
        } }, icon('trash')));
      }
      const card = h('div', { class: 'card node', onclick: () => { setScope(n.guid); location.hash = '#/metrics'; } },
        h('div', { class: 'name' }, h('span', { class: 'status-dot ' + (n.online ? 'on' : 'off') }), n.hostname, h('span', { class: 'grow' }), alerts, actions),
        h('div', { class: 'os' }, os || ' '),
        h('div', { class: 'kpis' },
          h('div', { class: 'kpi' }, h('div', { class: 'k' }, 'CPU'), els.cpu),
          h('div', { class: 'kpi' }, h('div', { class: 'k' }, 'RAM used'), els.ram),
          h('div', { class: 'kpi' }, h('div', { class: 'k' }, 'Load 1m'), els.load)),
        els.spark,
        h('div', { class: 'faint row', style: { fontSize: '11.5px', marginTop: '8px' } },
          h('span', null, status), h('span', { class: 'grow' }), h('span', null, n.charts + (n.charts === 1 ? ' chart' : ' charts') + (n.virtual ? '' : ' · v' + (n.agent_version || '?')))));
      if (!n.online) card.style.opacity = 0.7;
      grid.append(card);
      cards.set(n.guid, { n, els });
    }
    refresh();
  }

  async function refresh() {
    if (!root.isConnected || kpi) return;
    const hosts = S.nodes.filter(n => n.online).map(n => n.guid);
    if (!hosts.length) return;
    const by = (context, dims, t, pts, agg) => fetchData({ kind: 'composite', context, hosts, dims, groupBy: 'node', agg: agg || 'sum' }, pts, t).catch(() => null);
    kpi = Promise.all([by('system.cpu', CPU_DIMS, { after: -900, before: 0 }, 90), by('system.ram', ['used'], { after: -10, before: 0 }, 1), by('system.load', ['load1'], { after: -10, before: 0 }, 1)]);
    try {
      const [cpu, ram, load] = await kpi;
      const last = s => { for (let i = s.values.length - 1; i >= 0; i--) if (s.values[i] != null) return s.values[i]; return null; };
      for (const [guid, { n, els }] of cards) {
        const f = r => r && (r.series || []).find(s => s.id === guid || s.host === guid);
        const c = f(cpu), m = f(ram), l = f(load);
        if (c) {
          els.cpu.textContent = fmtNum(last(c), 1) + '%';
          sparkline(els.spark, cpu.times, c.values, cssVar('--s1'));
        }
        if (m) {
          const used = last(m) * 1024 * 1024;
          els.ram.textContent = n.ram_bytes ? fmtNum(used / n.ram_bytes * 100, 1) + '%' : fmtBytes(used);
        }
        if (l) els.load.textContent = fmtNum(last(l), 2);
      }
    } finally { kpi = null; }
  }

  function renderConnect() {
    const host = location.hostname || 'this-host';
    const port = location.port || (location.protocol === 'https:' ? '443' : '80');
    const url = S.info.public_url || `${location.protocol}//${host}:${port}`;
    connect.replaceChildren(
      h('h2', null, 'Connect more nodes'),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Install Vitals on another machine and stream its metrics here. Children replicate any gap after a disconnect, ML anomaly bits included, and their alerts, functions and dashboards work through this agent. There is no node limit.'),
      h('div', { class: 'split' },
        h('div', null, h('div', { class: 'faint' }, 'On this agent (parent), ', h('code', null, '/etc/vitals/vitals.yaml'), ':'),
          h('pre', { class: 'snippet' }, `stream:\n  accept_api_keys:\n    - ${S.info.parent ? '<your existing key>' : 'CHANGE-ME-' + Math.random().toString(36).slice(2, 10)}`)),
        h('div', null, h('div', { class: 'faint' }, 'On each child:'),
          h('pre', { class: 'snippet' }, `stream:\n  destination: ${url}\n  api_key: <same key>`))),
      h('div', { class: 'faint' }, S.info.parent ? 'This agent accepts streaming connections.' : 'This agent does not accept streams yet: add a key on the parent and restart it.'));
  }

  render();
  renderConnect();
  const unsubs = [on('nodes', render), on('tick', t => { if (Math.floor(t / 1000) % 5 === 0) refresh(); })];
  return { destroy() { unsubs.forEach(u => u()); } };
}

export { CPU_DIMS };
