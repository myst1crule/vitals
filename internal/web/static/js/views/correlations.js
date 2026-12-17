// Metric correlations: find the metrics that changed most in a highlighted interval vs. a baseline before it.

import { h, api, fmtNum, fmtTime, fmtSpan, icon, toast } from '../util.js';
import { S, on, scopeHosts, absTime, setHighlight, nodeName, can, VIEWER } from '../state.js';
import { VChart } from '../chart.js';
import { askButton } from './ai.js';

export default function correlationsView(root) {
  let method = 'ks2', source = 'values';
  let charts = [];
  const refCharts = [];
  const winEl = h('div');
  const runBtn = h('button', { class: 'btn primary', onclick: () => run() }, icon('correlate'), 'Find correlated metrics');
  const seg = (opts, get, set) => {
    const el = h('div', { class: 'seg' });
    const draw = () => el.replaceChildren(...opts.map(([v, l, t]) => h('button', { class: get() === v ? 'on' : '', title: t, onclick: () => { set(v); draw(); } }, l)));
    draw();
    return el;
  };
  const results = h('div');
  const ref = h('div', { class: 'split mb' });
  root.append(
    h('div', { class: 'page-head' }, h('h1', null, 'Metric correlations'), h('span', { class: 'sub' }, 'What else changed when this happened?')),
    h('div', { class: 'card panel mb' },
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Hold ', h('span', { class: 'kbd' }, 'Shift'), ' and drag across any chart to highlight the interval of interest. Every metric on the selected nodes is compared against a baseline of 4× that length immediately before it, and the ones whose behavior changed most are ranked first.'),
      h('div', { class: 'row wrap' },
        h('span', { class: 'faint' }, 'Method'), seg([['ks2', 'Distribution (KS2)', 'Two-sample Kolmogorov–Smirnov test: catches shape changes'], ['volume', 'Volume', 'Relative change of the mean: fast, catches level shifts']], () => method, v => method = v),
        h('span', { class: 'faint', style: { marginLeft: '10px' } }, 'Data'), seg([['values', 'Metric values'], ['anomaly', 'Anomaly rates']], () => source, v => source = v),
        h('span', { class: 'grow' }), runBtn),
      h('div', { class: 'mt' }, winEl)),
    ref, results);

  const buildRef = () => {
    for (const c of refCharts.splice(0)) c.destroy();
    for (const [ctx, title] of [['system.cpu', 'Total CPU utilization'], ['anomaly_detection.anomaly_rate', 'Node anomaly rate']]) {
      const c = new VChart({ kind: 'composite', context: ctx, hosts: scopeHosts(), groupBy: ctx === 'system.cpu' ? 'dimension' : 'node', agg: 'average' }, { title, height: 170 });
      refCharts.push(c);
      ref.append(c.el);
    }
  };
  buildRef();

  function drawWindow() {
    const hl = S.highlight;
    if (!hl) {
      const t = absTime();
      winEl.replaceChildren(h('div', { class: 'notice warn row wrap' }, 'No interval highlighted.', h('span', { class: 'grow' }),
        h('button', { class: 'btn sm', onclick: () => { const span = Math.max(30, Math.round((t.before - t.after) / 5)); setHighlight({ after: t.before - span, before: t.before }); } }, 'Use the last fifth of the visible window')));
      runBtn.disabled = true;
      return;
    }
    const span = hl.before - hl.after;
    runBtn.disabled = false;
    winEl.replaceChildren(h('div', { class: 'notice row wrap' },
      h('span', null, h('b', null, 'Highlight: '), fmtTime(hl.after, true), ' → ', fmtTime(hl.before, true), ` (${fmtSpan(span)})`),
      h('span', { class: 'faint' }, ` · baseline ${fmtTime(hl.after - 4 * span, true)} → ${fmtTime(hl.after, true)}`),
      h('span', { class: 'grow' }),
      h('button', { class: 'btn sm ghost', onclick: () => setHighlight(null) }, icon('x'), 'Clear')));
  }
  drawWindow();

  let gen = 0;
  async function run() {
    const hl = S.highlight;
    if (!hl) return;
    const my = ++gen;
    for (const c of charts) c.destroy();
    charts = [];
    results.replaceChildren(h('div', { class: 'card empty' }, 'Comparing every metric…'));
    let r;
    try {
      r = await api('correlate', { method: 'POST', body: { hosts: scopeHosts(), after: hl.after, before: hl.before, method, source, limit: 400 } });
    } catch (e) { results.replaceChildren(h('div', { class: 'notice err' }, e.message)); return; }
    if (my !== gen) return;
    const by = new Map();
    for (const s of r.results || []) {
      if (!(s.score > 0)) continue;
      const k = s.host + '|' + s.chart;
      if (!by.has(k)) by.set(k, { host: s.host, chart: s.chart, context: s.context, score: 0, dims: [] });
      const g = by.get(k);
      g.score = Math.max(g.score, s.score);
      g.dims.push(s);
    }
    const list = [...by.values()].sort((a, b) => b.score - a.score);
    const grid = h('div', { class: 'chart-grid' });
    const more = h('div', { class: 'row mt', style: { justifyContent: 'center' } });
    results.replaceChildren(
      h('div', { class: 'row mb' }, h('h2', { style: { margin: 0, fontSize: '15px' } }, `${list.length} charts changed`),
        h('span', { class: 'faint' }, `${(r.results || []).length} of ${r.total} metrics ranked in ${r.duration_ms} ms`), h('span', { class: 'grow' }),
        can(VIEWER) ? askButton(() => ({
          message: 'Something changed in this time window. Find which metrics changed together compared with the period before, explain the most likely cause and what to do.\n\nThe top changes found: ' +
            list.slice(0, 8).map(g => g.chart + (S.nodes.length > 1 ? ' on ' + nodeName(g.host) : '')).join(', '),
          node: S.scope !== 'all' ? S.scope : undefined, after: hl.after, before: hl.before })) : null),
      grid, more);
    let shown = 0;
    const page = () => {
      for (const g of list.slice(shown, shown + 24)) {
        const c = new VChart({ kind: 'chart', host: g.host, chart: g.chart }, {});
        const top = g.dims.sort((a, b) => b.score - a.score).slice(0, 4).map(d => d.dimension).join(', ');
        c.metaEl.after(h('div', { class: 'score' }, `score ${fmtNum(g.score, 3)} · ${top}` + (S.nodes.length > 1 ? ' · ' + nodeName(g.host) : '')));
        charts.push(c);
        grid.append(c.el);
      }
      shown += 24;
      more.replaceChildren(shown < list.length ? h('button', { class: 'btn', onclick: page }, `Show more (${list.length - shown} left)`) : '');
    };
    page();
    if (!list.length) results.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'Nothing changed significantly'), 'Try a longer interval, or the other method.'));
  }

  const unsubs = [on('highlight', drawWindow), on('scope', buildRef)];
  return {
    destroy() {
      gen++;
      unsubs.forEach(u => u());
      for (const c of charts) c.destroy();
      for (const c of refCharts) c.destroy();
    },
  };
}
