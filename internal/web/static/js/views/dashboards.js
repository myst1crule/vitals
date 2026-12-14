// Custom dashboards: unlimited, shareable boards of chart, number and text tiles.

import { h, api, qs, icon, modal, toast, confirmDialog, fmtAgo, fmtNum, fmtUnits, debounce } from '../util.js';
import { S, on, can, MANAGER, scopeHosts, nodeName } from '../state.js';
import { VChart, fetchData } from '../chart.js';

const parseSpec = d => { const s = typeof d.spec === 'string' ? JSON.parse(d.spec || '{}') : (d.spec || {}); s.tiles = s.tiles || []; return s; };

export default function dashboardsView(root, params) {
  let inst = null;
  const show = p => {
    if (inst) inst.destroy();
    root.replaceChildren();
    inst = p[0] ? boardView(root, p[0]) : listView(root);
  };
  show(params);
  return {
    update(p) { show(p); return true; },
    destroy() { if (inst) inst.destroy(); },
  };
}

// ---------------- list ----------------

function listView(root) {
  const grid = h('div', { class: 'dash-list' });
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Dashboards'), h('span', { class: 'sub' }, 'Build as many as you like and share them with your team.'),
    h('span', { class: 'grow' }), can(MANAGER) ? h('button', { class: 'btn primary', onclick: () => createDashboard() }, icon('plus'), 'New dashboard') : null), grid);
  (async () => {
    let list = [];
    try { list = await api('dashboards') || []; } catch (e) { grid.replaceChildren(h('div', { class: 'card empty' }, e.message)); return; }
    if (!list.length) {
      grid.replaceChildren(h('div', { class: 'card empty', style: { gridColumn: '1/-1' } }, h('b', null, 'No dashboards yet'),
        'Create one here, or use "Add to dashboard" in the menu of any chart.'));
      return;
    }
    list.sort((a, b) => b.updated - a.updated);
    grid.replaceChildren(...list.map(d => {
      const n = parseSpec(d).tiles.length;
      return h('a', { class: 'card panel', href: '#/dashboards/' + d.id, style: { color: 'inherit', textDecoration: 'none' } },
        h('div', { class: 'row' }, icon('dashboards'), h('b', { style: { fontSize: '14px' } }, d.name)),
        h('div', { class: 'muted', style: { margin: '6px 0', minHeight: '18px' } }, d.description || ''),
        h('div', { class: 'faint', style: { fontSize: '12px' } }, `${n} tile${n !== 1 ? 's' : ''} · ${d.owner || 'unknown'} · updated ${fmtAgo(d.updated)}`));
    }));
  })();
  return { destroy() { } };
}

async function createDashboard(tiles) {
  const name = h('input', { type: 'text', placeholder: 'Production overview' });
  const desc = h('input', { type: 'text', placeholder: 'optional' });
  const err = h('div');
  let created = null;
  await modal('New dashboard', h('div', { class: 'form-grid' }, h('label', { class: 'field full' }, 'Name', name), h('label', { class: 'field full' }, 'Description', desc), h('div', { class: 'full' }, err)),
    [{ label: 'Cancel', value: null }, { label: 'Create', cls: 'primary', action: async () => {
      try { created = await api('dashboards', { method: 'POST', body: { name: name.value.trim(), description: desc.value.trim(), spec: { tiles: tiles || [] } } }); return true; }
      catch (e) { err.replaceChildren(h('div', { class: 'notice err' }, e.message)); return false; }
    } }]);
  if (created && !tiles) location.hash = '#/dashboards/' + created.id;
  return created;
}

// pinToDashboard adds a chart spec (from any chart's menu) to a dashboard.
export async function pinToDashboard(spec) {
  if (!can(MANAGER)) return toast('Your role cannot edit dashboards', true);
  const chart = { ...spec };
  delete chart.hiddenDims;
  if (chart.kind === 'composite' && S.scope === 'all') chart.hosts = []; // follow all nodes, including future ones
  const tile = { type: 'chart', w: 2, title: spec.title, chart };
  let list = [];
  try { list = await api('dashboards') || []; } catch (e) { return toast(e.message, true); }
  const body = h('div', { class: 'picker-list' });
  let chosen = null;
  const p = modal('Add "' + (spec.title || spec.chart || spec.context) + '" to…', h('div', null, body, h('div', { class: 'faint mt' }, 'Charts follow the global time window and node selection of the dashboard.')),
    [{ label: 'Cancel', value: null }, { label: 'New dashboard…', value: 'new' }]);
  // Picking a row closes the dialog (via its first button) with `chosen` set.
  for (const d of list) body.append(h('div', { class: 'pi', onclick: () => { chosen = d; body.closest('.modal').querySelector('.foot .btn').click(); } }, h('b', null, d.name), h('span', { class: 'faint' }, parseSpec(d).tiles.length + ' tiles')));
  if (!list.length) body.append(h('div', { class: 'pi faint' }, 'No dashboards yet'));
  const r = await p;
  try {
    if (r === 'new') {
      const d = await createDashboard([tile]);
      if (d) toastLink('Created ' + d.name, d.id);
    } else if (chosen) {
      const s = parseSpec(chosen);
      s.tiles.push(tile);
      await api('dashboards', { method: 'POST', body: { ...chosen, spec: s } });
      toastLink('Added to ' + chosen.name, chosen.id);
    }
  } catch (e) { toast(e.message, true); }
}

function toastLink(msg, id) {
  toast(h('span', null, msg + ' · ', h('a', { href: '#/dashboards/' + id, style: { color: 'inherit', textDecoration: 'underline' } }, 'Open')));
}

// ---------------- board ----------------

function boardView(root, id) {
  let dash = null, spec = null, editing = false, dirty = false;
  let tiles = []; // {def, el, chart?, destroy}
  const title = h('h1');
  const desc = h('span', { class: 'sub' });
  const actions = h('div', { class: 'row' });
  const grid = h('div', { class: 'dash-grid' });
  root.append(h('div', { class: 'page-head' }, h('a', { href: '#/dashboards', class: 'btn ghost sm' }, '← All'), title, desc, h('span', { class: 'grow' }), actions), grid);

  (async () => {
    try {
      const list = await api('dashboards') || [];
      dash = list.find(d => d.id === id);
    } catch (e) { grid.replaceChildren(h('div', { class: 'card empty' }, e.message)); return; }
    if (!dash) { grid.replaceChildren(h('div', { class: 'card empty', style: { gridColumn: '1/-1' } }, h('b', null, 'Dashboard not found'), h('a', { href: '#/dashboards' }, 'Back to the list'))); return; }
    spec = parseSpec(dash);
    render();
  })();

  function renderHead() {
    title.textContent = dash.name;
    desc.textContent = dash.description || '';
    document.title = dash.name + ' · Vitals';
    actions.replaceChildren();
    if (!can(MANAGER)) return;
    if (editing) {
      actions.append(
        h('button', { class: 'btn', onclick: () => addChart() }, icon('plus'), 'Chart'),
        h('button', { class: 'btn', onclick: () => addNumber() }, icon('plus'), 'Number'),
        h('button', { class: 'btn', onclick: () => addText() }, icon('plus'), 'Text'),
        h('button', { class: 'btn', onclick: () => rename() }, icon('edit'), 'Rename'),
        h('button', { class: 'btn danger', onclick: () => del() }, icon('trash')),
        h('button', { class: 'btn', onclick: () => { editing = false; dirty = false; spec = parseSpec(dash); render(); } }, 'Cancel'),
        h('button', { class: 'btn primary', onclick: save }, 'Save'));
    } else actions.append(h('button', { class: 'btn', onclick: () => { editing = true; render(); } }, icon('edit'), 'Edit'));
  }

  function render() {
    for (const t of tiles) t.destroy();
    tiles = [];
    renderHead();
    grid.replaceChildren();
    if (!spec.tiles.length) {
      grid.append(h('div', { class: 'card empty', style: { gridColumn: '1/-1' } }, h('b', null, 'This dashboard is empty'),
        can(MANAGER) ? 'Click Edit, then add charts, numbers or notes. You can also pin any chart from the Metrics page.' : 'Ask a manager to add tiles.'));
      return;
    }
    spec.tiles.forEach((def, i) => {
      const t = makeTile(def);
      t.el.classList.add('dtile', 'tile-w' + Math.min(4, Math.max(1, def.w || 2)));
      if (editing) {
        t.el.classList.add('editing');
        t.el.draggable = true;
        t.el.addEventListener('dragstart', e => { e.dataTransfer.setData('text/plain', String(i)); e.dataTransfer.effectAllowed = 'move'; });
        t.el.addEventListener('dragover', e => { e.preventDefault(); t.el.classList.add('dragover'); });
        t.el.addEventListener('dragleave', () => t.el.classList.remove('dragover'));
        t.el.addEventListener('drop', e => {
          e.preventDefault();
          const from = +e.dataTransfer.getData('text/plain');
          if (from === i || Number.isNaN(from)) return;
          const [m] = spec.tiles.splice(from, 1);
          spec.tiles.splice(i, 0, m);
          dirty = true; render();
        });
        const move = d => { const j = i + d; if (j < 0 || j >= spec.tiles.length) return; [spec.tiles[i], spec.tiles[j]] = [spec.tiles[j], spec.tiles[i]]; dirty = true; render(); };
        t.el.append(h('div', { class: 'edit-bar' },
          h('button', { class: 'btn sm icon ghost', title: 'Move earlier', onclick: () => move(-1) }, icon('up')),
          h('button', { class: 'btn sm icon ghost', title: 'Move later', onclick: () => move(1) }, icon('down')),
          h('button', { class: 'btn sm ghost', title: 'Narrower', onclick: () => { def.w = Math.max(1, (def.w || 2) - 1); dirty = true; render(); } }, '−'),
          h('span', { class: 'faint', style: { alignSelf: 'center', fontSize: '11px' } }, (def.w || 2) + '/4'),
          h('button', { class: 'btn sm ghost', title: 'Wider', onclick: () => { def.w = Math.min(4, (def.w || 2) + 1); dirty = true; render(); } }, '+'),
          h('button', { class: 'btn sm icon ghost', title: 'Edit title', onclick: () => editTile(def) }, icon('edit')),
          h('button', { class: 'btn sm icon ghost danger', title: 'Remove', onclick: () => { spec.tiles.splice(i, 1); dirty = true; render(); } }, icon('trash'))));
      }
      grid.append(t.el);
      tiles.push(t);
    });
  }

  function makeTile(def) {
    if (def.type === 'text') {
      const el = h('div', { class: 'card textile' }, def.title ? h('h2', null, def.title) : null, def.text || '');
      return { el, destroy() { el.remove(); } };
    }
    const cs = resolve(def.chart);
    if (def.type === 'number') {
      const v = h('div', { class: 'value' }, '–');
      const u = h('div', { class: 'faint' });
      const el = h('div', { class: 'card numtile' }, h('div', { class: 'muted', style: { fontWeight: 550 } }, def.title || cs.context || cs.chart), v, u);
      let busy = false;
      const tick = async () => {
        if (busy) return;
        busy = true;
        try {
          const r = await fetchData(cs, 1, { after: -(def.window || 10), before: 0 });
          let sum = null;
          for (const s of r.series || []) {
            if (def.dim && s.name !== def.dim) continue;
            const x = s.values[s.values.length - 1];
            if (x != null) sum = (sum || 0) + x;
          }
          v.textContent = sum == null ? '–' : fmtUnits(sum, r.units);
          u.textContent = (def.dim ? def.dim + ' · ' : '') + `average of the last ${def.window || 10}s`;
        } catch (e) { u.textContent = e.message; } finally { busy = false; }
      };
      tick();
      const off = on('tick', n => { if (Math.floor(n / 1000) % 2 === 0) tick(); });
      return { el, destroy() { off(); el.remove(); } };
    }
    const c = new VChart(cs, { title: def.title, height: def.h || 200 });
    return { el: c.el, chart: c, destroy() { c.destroy(); } };
  }

  // Composite tiles with no hosts follow the global node scope.
  function resolve(cs) {
    const out = { ...cs };
    if (out.kind === 'composite' && (!out.hosts || !out.hosts.length)) out.hosts = scopeHosts();
    return out;
  }

  async function save() {
    try {
      dash = await api('dashboards', { method: 'POST', body: { ...dash, spec } });
      spec = parseSpec(dash);
      editing = false; dirty = false;
      toast('Dashboard saved');
      render();
    } catch (e) { toast(e.message, true); }
  }

  async function rename() {
    const n = h('input', { type: 'text', value: dash.name });
    const d = h('input', { type: 'text', value: dash.description || '' });
    const r = await modal('Rename dashboard', h('div', { class: 'form-grid' }, h('label', { class: 'field full' }, 'Name', n), h('label', { class: 'field full' }, 'Description', d)),
      [{ label: 'Cancel', value: null }, { label: 'OK', value: true, cls: 'primary' }]);
    if (r) { dash.name = n.value.trim() || dash.name; dash.description = d.value.trim(); dirty = true; renderHead(); }
  }

  async function del() {
    if (!await confirmDialog('Delete "' + dash.name + '"?', 'This removes the dashboard for everyone. Metrics are not affected.')) return;
    try { await api('dashboards/' + dash.id, { method: 'DELETE' }); location.hash = '#/dashboards'; }
    catch (e) { toast(e.message, true); }
  }

  async function editTile(def) {
    const t = h('input', { type: 'text', value: def.title || '' });
    const fields = [h('label', { class: 'field full' }, 'Title', t)];
    let txt = null;
    if (def.type === 'text') { txt = h('textarea', { rows: 6 }); txt.value = def.text || ''; fields.push(h('label', { class: 'field full' }, 'Text', txt)); }
    const r = await modal('Edit tile', h('div', { class: 'form-grid' }, fields), [{ label: 'Cancel', value: null }, { label: 'OK', value: true, cls: 'primary' }]);
    if (!r) return;
    def.title = t.value.trim();
    if (txt) def.text = txt.value;
    dirty = true; render();
  }

  async function addText() {
    const t = h('input', { type: 'text', placeholder: 'Runbook' });
    const x = h('textarea', { rows: 6, placeholder: 'Notes for whoever is on call…' });
    const r = await modal('Add text', h('div', { class: 'form-grid' }, h('label', { class: 'field full' }, 'Title', t), h('label', { class: 'field full' }, 'Text', x)),
      [{ label: 'Cancel', value: null }, { label: 'Add', value: true, cls: 'primary' }]);
    if (r) { spec.tiles.push({ type: 'text', w: 2, title: t.value.trim(), text: x.value }); dirty = true; render(); }
  }

  async function addChart() { const r = await pickMetric(false); if (r) { spec.tiles.push({ type: 'chart', w: 2, title: r.title, chart: r.chart }); dirty = true; render(); } }
  async function addNumber() { const r = await pickMetric(true); if (r) { spec.tiles.push({ type: 'number', w: 1, title: r.title, chart: r.chart, dim: r.dim }); dirty = true; render(); } }

  const offScope = on('scope', () => { if (spec) render(); });
  const beforeUnload = e => { if (dirty) { e.preventDefault(); e.returnValue = ''; } };
  window.addEventListener('beforeunload', beforeUnload);
  return {
    destroy() {
      offScope();
      window.removeEventListener('beforeunload', beforeUnload);
      for (const t of tiles) t.destroy();
    },
  };
}

// pickMetric lets the user choose a context (composite across nodes) or one node's chart.
async function pickMetric(number) {
  let ctxs = [];
  try { ctxs = await api('contexts') || []; } catch (e) { toast(e.message, true); return null; }
  const search = h('input', { type: 'search', placeholder: 'Search metrics… (e.g. cpu, disk.space, nginx)' });
  const list = h('div', { class: 'picker-list' });
  const nodeSel = h('select', null, h('option', { value: '' }, 'All nodes (follow dashboard scope)'), S.nodes.map(n => h('option', { value: n.guid }, n.hostname)));
  const groupSel = h('select', null, ['dimension', 'node', 'instance', 'node-dimension'].map(g => h('option', { value: g }, 'group by ' + g)));
  const aggSel = h('select', null, ['sum', 'average', 'min', 'max'].map(a => h('option', { value: a }, a)));
  const dimSel = h('select', null, h('option', { value: '' }, 'sum of all dimensions'));
  const titleIn = h('input', { type: 'text' });
  let chosen = null;
  const draw = () => {
    const q = search.value.trim().toLowerCase();
    const rows = ctxs.filter(c => !q || (c.context + ' ' + c.title + ' ' + c.section).toLowerCase().includes(q)).slice(0, 300);
    list.replaceChildren(...rows.map(c => h('div', { class: 'pi' + (chosen === c ? ' on' : ''), onclick: () => {
      chosen = c; titleIn.value = c.title;
      dimSel.replaceChildren(h('option', { value: '' }, 'sum of all dimensions'), ...(c.dimensions || []).map(d => h('option', { value: d }, d)));
      draw();
    } }, h('span', null, h('b', { class: 'mono' }, c.context), ' ', h('span', { class: 'muted' }, c.title)), h('span', { class: 'faint nowrap' }, `${c.instances} inst · ${(c.nodes || []).length} node${(c.nodes || []).length > 1 ? 's' : ''}`))));
  };
  search.oninput = debounce(draw, 100);
  draw();
  const body = h('div', null, search, h('div', { class: 'mt' }, list),
    h('div', { class: 'form-grid mt' },
      h('label', { class: 'field' }, 'Nodes', nodeSel),
      number ? h('label', { class: 'field' }, 'Value', dimSel) : h('label', { class: 'field' }, 'Grouping', groupSel),
      h('label', { class: 'field' }, 'Aggregate instances', aggSel),
      h('label', { class: 'field' }, 'Title', titleIn)));
  const r = await modal(number ? 'Add number' : 'Add chart', body, [{ label: 'Cancel', value: null }, { label: 'Add', value: true, cls: 'primary', action: () => chosen ? true : (toast('Pick a metric first', true), false) }], { wide: true });
  if (!r || !chosen) return null;
  return {
    title: titleIn.value.trim() || chosen.title,
    dim: number ? dimSel.value : undefined,
    chart: { kind: 'composite', context: chosen.context, hosts: nodeSel.value ? [nodeSel.value] : [], groupBy: groupSel.value, agg: aggSel.value },
  };
}
