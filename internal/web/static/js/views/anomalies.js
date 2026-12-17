// Anomalies: node-level anomaly rates plus the anomaly advisor (metrics ranked by anomaly rate).

import { h, api, fmtNum, fmtTime, fmtSpan, debounce, icon } from '../util.js';
import { S, on, scopeHosts, absTime, nodeName, setHighlight, can, VIEWER } from '../state.js';
import { VChart } from '../chart.js';
import { askButton } from './ai.js';

export default function anomaliesView(root) {
  const ml = S.info.ml || {};
  const charts = [];
  const head = h('div', { class: 'page-head' }, h('h1', null, 'Anomalies'),
    h('span', { class: 'sub' }, S.info.ml_enabled ? `Every metric scored every second by its own model · ${ml.trained || 0} of ${ml.detectors || 0} models trained` : 'Machine learning is disabled on this agent'));
  const top = h('div', { class: 'split mb' });
  const advisor = h('div', { class: 'card panel' });
  root.append(head, top, advisor);

  const mk = (spec, title) => { const c = new VChart(spec, { title, height: 190 }); charts.push(c); top.append(c.el); return c; };
  let rateChart, dimChart;
  const buildTop = () => {
    for (const c of charts.splice(0)) c.destroy();
    rateChart = mk({ kind: 'composite', context: 'anomaly_detection.anomaly_rate', hosts: scopeHosts(), groupBy: 'node', agg: 'average' }, 'Node anomaly rate');
    dimChart = mk({ kind: 'composite', context: 'anomaly_detection.dimensions', hosts: scopeHosts(), dims: ['anomalous'], groupBy: 'node', agg: 'sum' }, 'Metrics flagged anomalous');
  };
  buildTop();

  const results = h('div');
  const status = h('span', { class: 'faint' });
  advisor.append(
    h('div', { class: 'row mb' }, h('h2', { style: { margin: 0 } }, 'Anomaly advisor'), h('span', { class: 'grow' }), status,
      can(VIEWER) ? askButton(() => {
        const win = S.highlight || absTime();
        return { message: 'Explain the anomalies in this time window: which metrics and nodes were affected, how they relate, the likely cause, and whether I need to act.',
          node: S.scope !== 'all' ? S.scope : undefined, after: win.after, before: win.before };
      }, 'Explain with AI') : null,
      h('button', { class: 'btn sm', onclick: () => run() }, icon('refresh'), 'Re-run')),
    h('p', { class: 'muted', style: { marginTop: 0 } }, 'Metrics ranked by how much of the window their model flagged as anomalous. Shift+drag on any chart to analyze just that interval. Click a row to see its chart.'),
    results);

  let gen = 0;
  const openRows = [];
  async function run() {
    const my = ++gen;
    const win = S.highlight || absTime();
    status.textContent = 'Analyzing ' + fmtTime(win.after, true) + ' → ' + fmtTime(win.before, true) + ` (${fmtSpan(win.before - win.after)})…`;
    let r;
    try { r = await api('anomalies?' + new URLSearchParams({ hosts: scopeHosts().join(','), after: win.after, before: win.before })); }
    catch (e) { if (my === gen) results.replaceChildren(h('div', { class: 'notice err' }, e.message)); return; }
    if (my !== gen) return;
    status.textContent = (S.highlight ? 'Highlighted interval ' : 'Visible window ') + fmtTime(r.after, true) + ' → ' + fmtTime(r.before, true);
    for (const c of openRows.splice(0)) c.destroy();
    // group dimensions by chart
    const by = new Map();
    for (const s of r.results || []) {
      if (!(s.score > 0)) continue;
      if (s.context && s.context.startsWith('anomaly_detection.')) continue;
      const k = s.host + '|' + s.chart;
      if (!by.has(k)) by.set(k, { host: s.host, chart: s.chart, context: s.context, score: 0, dims: [] });
      const g = by.get(k);
      g.score = Math.max(g.score, s.score);
      g.dims.push(s);
    }
    const list = [...by.values()].sort((a, b) => b.score - a.score).slice(0, 60);
    if (!list.length) {
      results.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'No anomalies in this window'), S.info.ml_enabled ? 'Models need at least a few minutes of history before they start flagging.' : 'Enable ml in vitals.yaml to use the advisor.'));
      return;
    }
    const multi = S.nodes.length > 1;
    results.replaceChildren(...list.map(g => {
      const slot = h('div');
      let c = null;
      const row = h('div', { class: 'anomaly-row', style: { padding: '7px 4px', borderTop: '1px solid var(--border)', cursor: 'pointer' }, onclick: () => {
        if (c) { c.destroy(); openRows.splice(openRows.indexOf(c), 1); c = null; return; }
        c = new VChart({ kind: 'chart', host: g.host, chart: g.chart }, { height: 200 });
        openRows.push(c);
        slot.append(c.el);
        setTimeout(() => c.update(true), 10);
      } },
        h('div', { style: { minWidth: 0 } },
          h('div', null, h('b', { class: 'mono' }, g.chart), multi ? h('span', { class: 'faint' }, ' · ' + nodeName(g.host)) : null),
          h('div', { class: 'faint', style: { fontSize: '11.5px', whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis' } },
            g.dims.sort((a, b) => b.score - a.score).slice(0, 6).map(d => `${d.dimension} ${fmtNum(d.score, 1)}%`).join(' · '))),
        h('div', null, h('div', { class: 'row', style: { justifyContent: 'flex-end', fontWeight: 600, fontSize: '12px' } }, fmtNum(g.score, 1) + '%'),
          h('div', { class: 'ar-bar' }, h('div', { style: { width: Math.min(100, g.score) + '%' } }))));
      return h('div', null, row, slot);
    }));
  }

  const rerun = debounce(run, 400);
  run();
  const unsubs = [on('highlight', rerun), on('scope', () => { buildTop(); rerun(); }), on('time', rerun)];
  return {
    destroy() {
      gen++;
      unsubs.forEach(u => u());
      for (const c of charts) c.destroy();
      for (const c of openRows) c.destroy();
    },
  };
}
