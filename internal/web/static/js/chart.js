// VChart: a chart card backed by uPlot, fed from /api/v1/data or /api/v1/composite.

import { h, icon, api, qs, unitScale, fmtNum, fmtTime, seriesStyle, cssVar, popupMenu, downloadText, modal, floatTip } from './util.js';
import { heatColors, heatMax, heatLevel, drawHeat, rowLabels } from './heatmap.js';
import { S, on, emit, setTime, setHighlight, isLive, resetLive, nodeName, absTime } from './state.js';

const all = new Set();
const visible = new Set();
const tip = floatTip();

const io = new IntersectionObserver(entries => {
  for (const e of entries) {
    const c = e.target.__vchart;
    if (!c) continue;
    if (e.isIntersecting) { visible.add(c); c.visible = true; c.update(); }
    else { visible.delete(c); c.visible = false; }
  }
}, { rootMargin: '300px 0px' });

// ---- request queue: bounded concurrency so a page of charts doesn't stampede ----
const queue = [];
let active = 0;
const MAX_ACTIVE = 6;
function enqueue(fn) {
  return new Promise((resolve, reject) => { queue.push({ fn, resolve, reject }); pump(); });
}
function pump() {
  while (active < MAX_ACTIVE && queue.length) {
    const j = queue.shift();
    active++;
    j.fn().then(j.resolve, j.reject).finally(() => { active--; pump(); });
  }
}

// fetchData runs one data query for a chart spec.
export function fetchData(spec, points, t = S.time) {
  const common = { after: t.after, before: t.before, points: Math.max(2, Math.round(points)), group: spec.group, dims: spec.dims };
  if (spec.kind === 'composite') {
    return api('composite?' + qs({ ...common, context: spec.context, hosts: spec.hosts, instances: spec.instances, agg: spec.agg, group_by: spec.groupBy }));
  }
  return api('data?' + qs({ ...common, host: spec.host, chart: spec.chart }));
}

export function refreshVisible(force) {
  for (const c of visible) c.update(force);
}

on('time', () => { for (const c of visible) c.update(true); for (const c of all) if (!c.visible) c.stale = true; });
on('highlight', () => { for (const c of all) c.u && c.u.redraw(false); });
on('theme', () => { for (const c of all) c.rebuild(); });

// On a touch screen a tap leaves the cursor, its values and any cell tip on
// the chart, because no mouseleave follows. A tap anywhere outside the plots
// clears them, as moving the mouse away does.
document.addEventListener('pointerdown', e => {
  if (e.pointerType === 'mouse' || (e.target.closest && e.target.closest('.u-over'))) return;
  tip.hide();
  for (const c of all) {
    c.hovering = false;
    if (c.u && c.u.cursor.left >= 0) c.u.setCursor({ left: -10, top: -10 });
  }
}, true);

function alpha(hex, a) {
  const m = /^#?([0-9a-f]{6})$/i.exec(hex);
  if (!m) return hex;
  const n = parseInt(m[1], 16);
  return `rgba(${n >> 16},${(n >> 8) & 255},${n & 255},${a})`;
}

function unitLabel(units, scaleLabel) {
  if (units === 'percentage') return '%';
  return scaleLabel || units || '';
}

export class VChart {
  // spec: {kind:'chart', host, chart} | {kind:'composite', context, hosts, groupBy, agg, dims, instances}
  // opts: {height, title, compact, onTitle}
  constructor(spec, opts = {}) {
    this.spec = { ...spec };
    this.opts = opts;
    this.hidden = new Set(spec.hiddenDims || []);
    this.visible = false;
    this.lastFetch = 0;
    this.build();
    all.add(this);
  }

  build() {
    const s = this.spec;
    this.titleEl = h('div', { class: 'title' }, this.opts.title || s.title || s.chart || s.context);
    this.metaEl = h('div', { class: 'meta' });
    this.actionsEl = h('div', { class: 'actions' });
    this.plotEl = h('div', { class: 'plot', style: { minHeight: (this.opts.height || 180) + 'px' } }, h('div', { class: 'msg' }, 'Loading…'));
    this.legendEl = h('div', { class: 'legend' });
    this.hoverEl = h('div', { class: 'hovertime' });
    this.el = h('div', { class: 'card vchart' + (this.opts.height > 220 ? ' tall' : '') },
      h('div', { class: 'head' }, h('div', { class: 'grow', style: { minWidth: 0 } }, this.titleEl, this.metaEl), this.actionsEl),
      this.hoverEl, this.plotEl, this.legendEl);
    this.el.__vchart = this;
    this.buildActions();
    io.observe(this.el);
    this.ro = new ResizeObserver(() => this.resize());
    this.ro.observe(this.plotEl);
  }

  buildActions() {
    const a = this.actionsEl;
    if (this.spec.kind === 'composite' && !this.opts.compact) {
      const sel = h('select', { title: 'Group by', onchange: () => { this.spec.groupBy = sel.value; this.sig = null; this.update(true); } },
        ['dimension', 'node', 'instance', 'node-dimension'].map(g => h('option', { value: g, selected: (this.spec.groupBy || 'dimension') === g }, 'by ' + g)));
      a.append(sel);
    }
    a.append(
      h('button', { class: 'btn', title: 'Expand', onclick: () => this.expand() }, icon('expand')),
      h('button', { class: 'btn', title: 'More', onclick: e => this.menu(e.currentTarget) }, icon('down')),
    );
  }

  menu(anchor) {
    const items = [];
    if (this.spec.kind === 'composite') {
      items.push({ header: 'Aggregate' });
      for (const ag of ['sum', 'average', 'min', 'max']) {
        items.push({ label: ag, on: (this.spec.agg || 'sum') === ag, action: () => { this.spec.agg = ag; this.update(true); } });
      }
      items.push('-');
    }
    if (this.resp && this.resp.series && this.resp.series.length) {
      const own = this.resp.chart_type, cur = this.type(this.resp);
      items.push({ header: 'Chart type' });
      for (const t of ['line', 'area', 'stacked', 'heatmap']) {
        if (t === 'heatmap' && this.resp.series.length < 2) continue;
        items.push({ label: t + (t === own ? ' (default)' : ''), on: cur === t, action: () => {
          if (t === own) delete this.spec.type; else this.spec.type = t;
          this.rebuild();
        } });
      }
      items.push('-');
    }
    items.push({ header: 'Time grouping' });
    for (const g of ['average', 'max', 'min', 'sum']) {
      items.push({ label: g, on: (this.spec.group || 'average') === g, action: () => { this.spec.group = g; this.update(true); } });
    }
    items.push('-');
    items.push({ label: 'Export CSV', icon: 'csv', action: () => this.csv() });
    items.push({ label: 'Show as table', icon: 'table', action: () => this.table() });
    items.push({ label: 'Add to dashboard', icon: 'pin', action: () => emit('pin', { ...this.spec, title: this.titleText() }) });
    if ((S.me.level || 0) >= 2) items.push({ label: 'Ask AI about this chart', icon: 'ai', action: () => {
      const w = S.highlight || absTime();
      const t = { after: w.after, before: S.highlight || S.time.before > 0 ? w.before : 0 };
      emit('askai', { message: `Explain what the chart "${this.titleText()}" shows in this window: is anything unusual, why, and should I act?`,
        chart: this.spec.chart || this.spec.context, node: this.spec.host || (this.spec.hosts && this.spec.hosts.length === 1 ? this.spec.hosts[0] : undefined), ...t });
    } });
    if (this.hidden.size) items.push({ label: 'Show all dimensions', action: () => { this.hidden.clear(); this.rebuild(); } });
    popupMenu(anchor, items, { alignRight: true });
  }

  titleText() { return this.titleEl.textContent; }

  // type is how the chart is drawn: the user's choice, else the chart's own.
  // A heatmap needs at least two rows.
  type(resp) {
    const t = this.spec.type || resp.chart_type || 'line';
    return t === 'heatmap' && (resp.series || []).length < 2 ? 'line' : t;
  }

  mount(parent) { parent.append(this.el); return this; }

  destroy() {
    io.unobserve(this.el);
    this.ro.disconnect();
    visible.delete(this);
    all.delete(this);
    if (this.u) { this.u.destroy(); this.u = null; }
    this.el.remove();
  }

  key() { return JSON.stringify([this.spec, S.time]); }

  async update(force) {
    if (!this.visible && !force) return;
    if (!this.el.isConnected) return;
    if (this.loading) { this.again = this.again || force; return; }
    const now = Date.now() / 1000;
    const live = isLive();
    if (!force && !this.stale) {
      if (!live && this.loadedKey === this.key()) return;
      if (live && this.resp && now - this.lastFetch < Math.max(1, this.resp.step) * 0.9) return;
    }
    this.stale = false;
    this.loading = true;
    const k = this.key();
    try {
      const w = this.plotEl.clientWidth || 500;
      const resp = await enqueue(() => fetchData(this.spec, w / 2));
      this.lastFetch = Date.now() / 1000;
      this.loadedKey = k;
      this.render(resp);
    } catch (e) {
      this.message(e.message || String(e));
    } finally {
      this.loading = false;
      if (this.again) { this.again = false; this.update(true); }
    }
  }

  message(text) {
    if (this.u) { this.u.destroy(); this.u = null; this.sig = null; }
    this.plotEl.replaceChildren(h('div', { class: 'msg' }, text));
  }

  meta(resp) {
    const m = [];
    const s = this.spec;
    if (s.kind === 'composite') {
      m.push(h('span', { class: 'id' }, resp.context || s.context));
      if (resp.instances) m.push(h('span', null, `${resp.instances} instance${resp.instances > 1 ? 's' : ''}` + (resp.nodes > 1 ? ` on ${resp.nodes} nodes` : '')));
    } else {
      m.push(h('span', { class: 'id' }, resp.chart || s.chart));
      if (S.nodes.length > 1 && s.host) m.push(h('span', null, nodeName(s.host)));
    }
    m.push(h('span', null, unitLabel(resp.units, this.scale && this.scale.label)));
    if (resp.step > 1) m.push(h('span', { title: 'Each point aggregates this many seconds' }, `${resp.step}s/pt`));
    this.metaEl.replaceChildren(...m);
    if (!this.opts.title && !this.spec.title && resp.title) this.titleEl.textContent = resp.title;
  }

  render(resp) {
    this.resp = resp;
    const series = resp.series || [];
    if (!resp.times || !resp.times.length || !series.length) {
      this.meta(resp);
      this.message('No data in this time range');
      this.renderLegend();
      return;
    }
    let maxAbs = 0;
    for (const se of series) {
      if (this.hidden.has(se.id)) continue;
      for (const v of se.values) if (v != null && Math.abs(v) > maxAbs) maxAbs = Math.abs(v);
    }
    const type = this.type(resp);
    if (type === 'heatmap') {
      maxAbs = heatMax(resp);
    } else if (type === 'stacked') {
      // the stack's top, not a single series, sets the scale
      let top = 0;
      for (let i = 0; i < resp.times.length; i++) {
        let sum = 0;
        for (const se of series) if (!this.hidden.has(se.id) && se.values[i] != null) sum += Math.abs(se.values[i]);
        top = Math.max(top, sum);
      }
      maxAbs = top;
    }
    this.scale = resp.units === 'seconds' ? { label: 'seconds', div: 1 } : unitScale(resp.units, maxAbs);
    this.meta(resp);

    const sig = series.map(s => s.id).join('\u0001') + '|' + type + '|' + [...this.hidden].join(',');
    if (sig !== this.sig || !this.u) {
      // Initial hidden state comes from the dimension definition.
      if (!this.sig) for (const se of series) if (se.hidden) this.hidden.add(se.id);
      this.create(resp);
    } else {
      this.u.setData(this.data(resp));
    }
    this.renderLegend();
  }

  data(resp) {
    const div = this.scale.div || 1;
    const out = [resp.times];
    if (this.type(resp) === 'heatmap') {
      // cells are drawn by drawHeat; uPlot keeps the axes, cursor and zoom
      this.heatMax = heatMax(resp);
      out.push(resp.times.map(() => null));
      return out;
    }
    const stacked = this.type(resp) === 'stacked';
    const acc = stacked ? new Array(resp.times.length).fill(0) : null;
    for (const se of resp.series) {
      const vals = se.values.map(v => v == null ? null : v / div);
      if (stacked && !this.hidden.has(se.id)) {
        out.push(vals.map((v, i) => v == null ? null : (acc[i] += v)));
      } else out.push(vals);
    }
    return out;
  }

  rebuild() {
    this.sig = null;
    if (this.resp) this.render(this.resp);
  }

  create(resp) {
    if (this.u) { this.u.destroy(); this.u = null; }
    this.plotEl.replaceChildren();
    const type = this.type(resp);
    if (type === 'heatmap') return this.createHeatmap(resp);
    const stacked = type === 'stacked';
    const grid = cssVar('--grid'), axis = cssVar('--text-tertiary');
    const font = '11px ' + cssVar('--font');
    const series = [{}];
    const bands = [];
    const visIdx = [];
    resp.series.forEach((se, i) => {
      const st = seriesStyle(i);
      const show = !this.hidden.has(se.id);
      series.push({
        label: se.name,
        stroke: st.color,
        width: type === 'line' ? 2 : stacked ? 1 : 1.5,
        dash: st.dash && !stacked ? [5, 3] : undefined,
        fill: stacked ? alpha(st.color, 0.7) : type === 'area' ? alpha(st.color, 0.12) : undefined,
        points: { show: false },
        spanGaps: false,
        show,
      });
      if (show) visIdx.push(i + 1);
    });
    if (stacked) for (let k = 1; k < visIdx.length; k++) bands.push({ series: [visIdx[k], visIdx[k - 1]] });

    const self = this;
    const height = this.opts.height || 180;
    const opts = {
      width: Math.max(100, this.plotEl.clientWidth),
      height,
      padding: [12, 6, 0, 0],
      legend: { show: false },
      cursor: {
        sync: { key: 'vitals', setSeries: false },
        drag: { x: true, y: false, setScale: false },
        points: { size: 7, width: 2 },
      },
      scales: {
        x: { time: true, range: () => [self.resp.after, self.resp.before] },
        y: {
          range: (u, min, max) => {
            if (min == null || max == null) return [0, 1];
            let lo = Math.min(0, min), hi = Math.max(0, max);
            if (resp.units === 'percentage' && hi <= 100 && hi > 50 && lo >= 0) hi = 100;
            if (hi === lo) hi = lo + 1;
            const pad = (hi - lo) * 0.06;
            return [lo < 0 ? lo - pad : lo, hi === 100 && resp.units === 'percentage' ? 100 : hi + pad];
          },
        },
      },
      axes: [
        { stroke: axis, font, grid: { stroke: grid, width: 1 }, ticks: { show: false }, space: 70, gap: 4 },
        { stroke: axis, font, grid: { stroke: grid, width: 1 }, ticks: { show: false }, size: 48, gap: 4,
          values: (u, splits) => splits.map(v => fmtNum(v)) },
      ],
      series,
      bands,
      hooks: {
        setCursor: [u => self.onCursor(u)],
        setSelect: [u => self.onSelect(u)],
        drawAxes: [u => self.drawHighlight(u)],
        draw: [u => self.drawAnomalies(u)],
      },
    };
    this.u = new uPlot(opts, this.data(resp), this.plotEl);
    this.afterCreate(resp);
  }

  // createHeatmap draws one row per dimension, bottom to top in dimension
  // order (the first bucket at the bottom), with uPlot handling time, the
  // cursor and zooming as for any chart.
  createHeatmap(resp) {
    const self = this;
    const rows = resp.series.length;
    const grid = cssVar('--grid'), axis = cssVar('--text-tertiary');
    const font = '11px ' + cssVar('--font');
    this.heatColors = heatColors(document.documentElement.dataset.theme === 'dark');
    const names = resp.series.map(se => se.name);
    const longest = names.reduce((m, n) => Math.max(m, String(n).length), 0);
    const opts = {
      width: Math.max(100, this.plotEl.clientWidth),
      height: this.opts.height || 180,
      padding: [12, 6, 0, 0],
      legend: { show: false },
      cursor: {
        sync: { key: 'vitals', setSeries: false },
        drag: { x: true, y: false, setScale: false },
        points: { show: false },
      },
      scales: {
        x: { time: true, range: () => [self.resp.after, self.resp.before] },
        y: { auto: false, range: [0, rows] },
      },
      axes: [
        { stroke: axis, font, grid: { stroke: grid, width: 1 }, ticks: { show: false }, space: 70, gap: 4 },
        { stroke: axis, font, grid: { show: false }, ticks: { show: false }, gap: 4,
          size: Math.min(110, Math.max(40, longest * 6.5 + 10)),
          splits: u => rowLabels(u, rows),
          values: (u, splits) => splits.map(v => names[Math.floor(v)] ?? '') },
      ],
      series: [{}, { label: 'cells', stroke: 'transparent', points: { show: false } }],
      hooks: {
        setCursor: [u => self.onCursor(u)],
        setSelect: [u => self.onSelect(u)],
        drawAxes: [u => drawHeat(u, self.resp, self.heatColors, self.heatMax), u => self.drawHighlight(u)],
        draw: [u => self.drawAnomalies(u)],
      },
    };
    this.u = new uPlot(opts, this.data(resp), this.plotEl);
    this.afterCreate(resp);
    const over = this.u.over;
    over.removeAttribute('title'); // the cell tooltip takes its place
    over.addEventListener('mouseenter', () => { this.hovering = true; });
    over.addEventListener('mouseleave', () => { this.hovering = false; tip.hide(); });
  }

  afterCreate(resp) {
    this.sig = resp.series.map(s => s.id).join('\u0001') + '|' + this.type(resp) + '|' + [...this.hidden].join(',');
    const over = this.u.over;
    over.addEventListener('mousedown', e => { this.dragging = true; this.shift = e.shiftKey; });
    over.addEventListener('dblclick', () => { setHighlight(null); resetLive(); });
    over.title = 'Drag to zoom · Shift+drag to highlight for correlation · Double-click to reset';
  }

  resize() {
    if (!this.u) return;
    const w = this.plotEl.clientWidth;
    if (w > 0 && Math.abs(w - this.u.width) > 1) this.u.setSize({ width: w, height: this.opts.height || 180 });
  }

  onSelect(u) {
    if (!this.dragging) return; // synced selection from another chart
    this.dragging = false;
    const sel = u.select;
    if (sel.width < 3) return;
    const a = u.posToVal(sel.left, 'x'), b = u.posToVal(sel.left + sel.width, 'x');
    u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
    if (this.shift) setHighlight({ after: Math.floor(a), before: Math.ceil(b) });
    else setTime(Math.floor(a), Math.ceil(b));
  }

  drawHighlight(u) {
    const hl = S.highlight;
    if (!hl) return;
    const x0 = u.valToPos(hl.after, 'x', true), x1 = u.valToPos(hl.before, 'x', true);
    const { top, height, left, width } = u.bbox;
    const a = Math.max(left, Math.min(x0, x1)), b = Math.min(left + width, Math.max(x0, x1));
    if (b <= a) return;
    u.ctx.save();
    u.ctx.fillStyle = cssVar('--highlight');
    u.ctx.fillRect(a, top, b - a, height);
    u.ctx.restore();
  }

  drawAnomalies(u) {
    const r = this.resp;
    if (!r || !r.anomaly_rate) return;
    const ctx = u.ctx, pr = uPlot.pxRatio;
    const { top, left, width } = u.bbox;
    const y = top - 8 * pr, hgt = 4 * pr;
    ctx.save();
    ctx.fillStyle = cssVar('--surface-3');
    ctx.fillRect(left, y, width, hgt);
    const col = cssVar('--anomaly');
    const step = r.step || 1;
    for (let i = 0; i < r.times.length; i++) {
      const v = r.anomaly_rate[i];
      if (v == null || v <= 0) continue;
      const x0 = u.valToPos(r.times[i] - step, 'x', true), x1 = u.valToPos(r.times[i], 'x', true);
      ctx.globalAlpha = Math.min(1, 0.25 + v / 100 * 0.75);
      ctx.fillStyle = col;
      ctx.fillRect(Math.max(left, x0), y, Math.max(1, x1 - x0), hgt);
    }
    ctx.restore();
  }

  onCursor(u) {
    const idx = u.cursor.idx;
    this.renderValues(idx);
    if (idx == null || !this.resp) { this.hoverEl.textContent = ''; return; }
    const t = this.resp.times[idx];
    const ar = this.resp.anomaly_rate && this.resp.anomaly_rate[idx];
    this.hoverEl.textContent = fmtTime(t, S.time.after < -86400 || S.time.after > 0) + (ar > 0 ? ` · anomaly ${fmtNum(ar, 0)}%` : '');
    if (this.type(this.resp) === 'heatmap') this.heatTip(u, idx);
  }

  // heatTip names the cell under the pointer: bucket, value and its share of
  // that interval.
  heatTip(u, idx) {
    const r = this.resp;
    if (!this.hovering || u.cursor.top == null || u.cursor.top < 0) { tip.hide(); return; }
    const j = Math.floor(u.posToVal(u.cursor.top, 'y'));
    const se = r.series[j];
    if (!se) { tip.hide(); return; }
    const v = se.values[idx];
    let total = 0;
    for (const s2 of r.series) if (s2.values[idx] > 0) total += s2.values[idx];
    const div = (this.scale && this.scale.div) || 1;
    const unit = unitLabel(r.units, this.scale && this.scale.label);
    const lv = heatLevel(v, this.heatMax);
    const box = u.over.getBoundingClientRect();
    tip.show(box.left + u.cursor.left, box.top + u.cursor.top, h('div', null,
      h('div', { class: 'row', style: { gap: '6px', alignItems: 'center' } },
        h('span', { class: 'sw', style: { background: lv < 0 ? 'transparent' : this.heatColors[lv], border: '1px solid var(--border)', width: '10px', height: '10px', display: 'inline-block', borderRadius: '2px' } }),
        h('b', null, se.name)),
      h('div', null, v == null ? 'no data' : fmtNum(v / div) + ' ' + unit + (total > 0 && v != null ? ` · ${fmtNum(v / total * 100, 1)}% of this interval` : '')),
      h('div', { class: 'faint' }, fmtTime(r.times[idx], true))), u.over);
  }

  renderLegend() {
    const r = this.resp;
    this.legendItems = [];
    if (!r || !r.series) { this.legendEl.replaceChildren(); return; }
    if (this.type(r) === 'heatmap' && this.heatColors) {
      // a heatmap's key is its color scale, not a list of series
      const div = (this.scale && this.scale.div) || 1;
      const cols = this.heatColors;
      const stops = [0, 0.25, 0.5, 0.75, 1].map(p => cols[Math.round(p * (cols.length - 1))]);
      this.legendEl.replaceChildren(h('span', { class: 'heatkey', title: 'Color follows the square root of the value, so small counts stay visible' },
        h('span', null, '0'),
        h('span', { class: 'ramp', style: { background: `linear-gradient(90deg, ${stops.join(', ')})` } }),
        h('span', null, fmtNum((this.heatMax || 0) / div) + ' ' + unitLabel(r.units, this.scale && this.scale.label)),
        h('span', { class: 'faint' }, ` · ${r.series.length} rows, ${r.series[0].name} at the bottom`)));
      return;
    }
    const items = r.series.map((se, i) => {
      const st = seriesStyle(i);
      if (this.type(r) === 'stacked') st.dash = false; // fills carry identity in stacks
      const v = h('span', { class: 'v' });
      const li = h('span', {
        class: 'li' + (this.hidden.has(se.id) ? ' off' : ''),
        title: (se.name || se.id) + (se.host && S.nodes.length > 1 ? ' — ' + nodeName(se.host) : '') + '\nClick: toggle · Alt/Cmd+click: only this',
        onclick: e => this.toggle(se.id, e.altKey || e.metaKey || e.ctrlKey),
      }, h('span', { class: 'sw' + (st.dash ? ' dash' : ''), style: { background: st.color, color: st.color } }), se.name, v);
      this.legendItems.push(v);
      return li;
    });
    this.legendEl.replaceChildren(...items);
    this.renderValues(this.u ? this.u.cursor.idx : null);
  }

  renderValues(idx) {
    const r = this.resp;
    if (!r || !this.legendItems || !this.legendItems.length) return;
    const div = (this.scale && this.scale.div) || 1;
    const unit = r.units === 'percentage' ? '%' : '';
    r.series.forEach((se, i) => {
      let v = null;
      if (idx != null) v = se.values[idx];
      else for (let j = se.values.length - 1; j >= 0; j--) if (se.values[j] != null) { v = se.values[j]; break; }
      const el = this.legendItems[i];
      if (el) el.textContent = v == null ? '–' : fmtNum(v / div) + unit;
    });
  }

  toggle(id, only) {
    const ids = this.resp.series.map(s => s.id);
    if (only) {
      const alreadyOnly = ids.every(x => x === id ? !this.hidden.has(x) : this.hidden.has(x));
      this.hidden = new Set(alreadyOnly ? [] : ids.filter(x => x !== id));
    } else if (this.hidden.has(id)) this.hidden.delete(id);
    else if (this.hidden.size < ids.length - 1) this.hidden.add(id);
    this.rebuild();
  }

  csv() {
    const r = this.resp;
    if (!r || !r.series) return;
    const esc = s => /[",\n]/.test(s) ? '"' + s.replace(/"/g, '""') + '"' : s;
    const lines = [['time', ...r.series.map(s => esc(s.name))].join(',')];
    r.times.forEach((t, i) => lines.push([new Date(t * 1000).toISOString(), ...r.series.map(s => s.values[i] == null ? '' : s.values[i])].join(',')));
    downloadText((r.chart || r.context || 'chart') + '.csv', lines.join('\n'));
  }

  table() {
    const r = this.resp;
    if (!r || !r.series) return;
    const rows = [];
    for (let i = r.times.length - 1; i >= 0 && rows.length < 500; i--) {
      rows.push(h('tr', null, h('td', { class: 'nowrap' }, fmtTime(r.times[i], true)), r.series.map(s => h('td', { class: 'num' }, s.values[i] == null ? '–' : fmtNum(s.values[i])))));
    }
    const tbl = h('div', { class: 'table-wrap', style: { maxHeight: '60vh' } }, h('table', { class: 't' },
      h('thead', null, h('tr', null, h('th', null, 'Time'), r.series.map(s => h('th', { class: 'num' }, s.name)))),
      h('tbody', null, rows)));
    modal(this.titleText() + ' (' + (r.units || '') + ')', tbl, null, { wide: true });
  }

  expand() {
    const c = new VChart(this.spec, { height: 420, title: this.titleText() });
    c.hidden = new Set(this.hidden);
    const body = h('div', null, c.el);
    modal(this.titleText(), body, null, { wide: true }).then(() => c.destroy());
    setTimeout(() => c.update(true), 30);
  }
}

// sparkline draws a tiny, axis-less trend line into el.
export function sparkline(el, times, values, color) {
  if (el.__u) { el.__u.destroy(); el.__u = null; }
  if (!times || !times.length) return;
  const w = el.clientWidth || 260, hgt = el.clientHeight || 36;
  el.__u = new uPlot({
    width: w, height: hgt, padding: [2, 0, 2, 0],
    legend: { show: false }, cursor: { show: false }, select: { show: false },
    scales: { x: { time: false }, y: { range: (u, min, max) => [0, Math.max(1, max * 1.1)] } },
    axes: [{ show: false }, { show: false }],
    series: [{}, { stroke: color, width: 1.5, fill: alpha(color, 0.12), points: { show: false } }],
  }, [times, values], el);
}
