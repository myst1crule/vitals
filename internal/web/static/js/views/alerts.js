// Alerts: raised alerts, all instances, transition log, definitions editor and silencing rules.

import { h, api, qs, icon, fmtNum, fmtDuration, fmtTime, fmtAgo, statusPill, modal, toast, confirmDialog, debounce, localInput, keepScroll, whenIdle, setTabs } from '../util.js';
import { S, on, emit, can, VIEWER, MANAGER, scopeHosts } from '../state.js';
import { VChart } from '../chart.js';
import { askButton } from './ai.js';

const TABS = [['active', 'Raised'], ['all', 'All instances'], ['log', 'Log'], ['config', 'Configuration'], ['silences', 'Silencing rules']];
const STATUS_ORDER = { CRITICAL: 0, WARNING: 1, CLEAR: 2, UNDEFINED: 3, UNINITIALIZED: 4, REMOVED: 5 };

export default function alertsView(root, params) {
  let tab = TABS.find(t => t[0] === params[0]) ? params[0] : 'active';
  const tabsEl = h('div', { class: 'tabs' });
  const body = h('div');
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Alerts'),
    h('span', { class: 'sub' }, 'Health checks evaluated on every node, with notifications, silencing and full history.')), tabsEl, body);
  let cleanup = null;
  let drawer = null;

  function renderTabs() {
    setTabs(tabsEl, TABS.map(([k, label]) => h('button', { class: tab === k ? 'on' : '', onclick: () => { location.hash = '#/alerts/' + k; } }, label,
      k === 'active' && (S.alertCounts.critical + S.alertCounts.warning) ? h('span', { class: 'count' }, S.alertCounts.critical + S.alertCounts.warning) : null)));
  }

  function show() {
    if (cleanup) cleanup();
    cleanup = null;
    closeDrawer();
    renderTabs();
    body.replaceChildren();
    const fn = { active: instances, all: instances, log: alertLog, config: configTab, silences: silencesTab }[tab];
    cleanup = fn(body, tab) || null;
  }

  // ---------- instances (raised / all) ----------
  function instances(el, which) {
    const filter = h('input', { type: 'search', placeholder: 'Filter by alert, node, chart…', style: { width: '320px' } });
    const statusSel = h('select', null, ['any status', 'CRITICAL', 'WARNING', 'CLEAR', 'UNDEFINED', 'UNINITIALIZED'].map(s => h('option', { value: s }, s)));
    const box = h('div', { class: 'card' });
    el.append(h('div', { class: 'row mb' }, filter, which === 'all' ? statusSel : null, h('span', { class: 'grow' })), box);
    let data = [];
    const draw = () => keepScroll(box, render);
    const render = () => {
      const q = filter.value.trim().toLowerCase();
      const st = statusSel.value;
      const hosts = new Set(scopeHosts());
      const rows = data.filter(a => hosts.has(a.host) && (!q || (a.name + ' ' + a.hostname + ' ' + a.chart + ' ' + a.context + ' ' + (a.summary || '')).toLowerCase().includes(q)) && (st === 'any status' || a.status === st));
      rows.sort((a, b) => (STATUS_ORDER[a.status] ?? 9) - (STATUS_ORDER[b.status] ?? 9) || b.last_status_change - a.last_status_change);
      if (!rows.length) {
        box.replaceChildren(h('div', { class: 'empty' }, which === 'active' ? h('b', null, 'All clear') : h('b', null, 'No alerts match'),
          which === 'active' ? 'No raised alerts in this scope. ' + data.length + ' checks are being evaluated.' : ''));
        return;
      }
      box.replaceChildren(h('div', { class: 'table-wrap' }, h('table', { class: 't' },
        h('thead', null, h('tr', null, ['Status', 'Alert', 'Node', 'Chart', 'Value', 'In status for', 'Summary'].map((c, i) => h('th', { class: i === 4 || i === 5 ? 'num' : '' }, c)))),
        h('tbody', null, rows.map(a => h('tr', { class: 'click', onclick: () => openDrawer(a) },
          h('td', null, statusPill(a.status), a.silenced ? h('span', { class: 'pill', title: 'Silenced', style: { marginLeft: '4px' } }, icon('bell_off', 'ico')) : null),
          h('td', null, h('b', null, a.name)),
          h('td', null, h('span', { class: 'row' }, h('span', { class: 'status-dot ' + (a.host_online ? 'on' : 'off') }), a.hostname)),
          h('td', { class: 'mono' }, a.chart),
          h('td', { class: 'num nowrap' }, a.value == null ? '–' : fmtNum(a.value) + ' ' + unitsShort(a.units)),
          h('td', { class: 'num nowrap' }, a.last_status_change ? fmtDuration(Date.now() / 1000 - a.last_status_change) : '–'),
          h('td', { class: 'wide muted', title: a.summary }, a.error ? h('span', { style: { color: 'var(--critical-text)' } }, a.error) : a.summary)))))));
    };
    const load = async () => {
      try { data = (await api('alerts?' + qs({ all: which === 'all' ? '1' : '' }))).alerts || []; whenIdle(draw); }
      catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); }
    };
    filter.oninput = debounce(draw, 120);
    statusSel.onchange = draw;
    load();
    const t = setInterval(load, 5000);
    const u = on('scope', draw);
    return () => { clearInterval(t); u(); };
  }

  // ---------- drawer ----------
  function closeDrawer() { if (drawer) { drawer.chart && drawer.chart.destroy(); drawer.el.remove(); drawer = null; } }
  function openDrawer(a) {
    closeDrawer();
    const chart = new VChart({ kind: 'chart', host: a.host, chart: a.chart }, { height: 220 });
    const kv = [['Status', statusPill(a.status)], ['Node', a.hostname], ['Chart', h('code', null, a.chart)], ['Context', h('code', null, a.context)],
      ['Value', a.value == null ? '–' : fmtNum(a.value) + ' ' + (a.units || '')], ['Last change', a.last_status_change ? fmtTime(a.last_status_change, true) + ' (' + fmtAgo(a.last_status_change) + ')' : '–'],
      ['Evaluated', 'every ' + fmtDuration(a.every) + ', last ' + fmtAgo(a.last_updated)],
      ['Lookup', a.lookup ? h('code', null, a.lookup) : '–'], ['Calc', a.calc ? h('code', null, a.calc) : '–'],
      ['Warning when', a.warn ? h('code', null, a.warn) : '–'], ['Critical when', a.crit ? h('code', null, a.crit) : '–'],
      ['Class / type', [a.class, a.type, a.component].filter(Boolean).join(' · ') || '–'], ['Source', sourceLabel(a.source)], ['Silenced', a.silenced ? 'yes' : 'no']];
    if (a.error) kv.push(['Error', a.error]);
    const el = h('div', { class: 'drawer' },
      h('div', { class: 'row mb' }, h('h2', { style: { margin: 0, fontSize: '16px' } }, a.name), h('span', { class: 'grow' }),
        can(VIEWER) ? askButton(() => {
          closeDrawer();
          const since = a.last_status_change || Math.floor(Date.now() / 1000) - 3600;
          return { message: a.status === 'CLEAR' ? `Explain the alert ${a.name} on ${a.hostname}: what does it watch, and what happened recently?`
            : `Why is the alert ${a.name} ${a.status} on ${a.hostname}? Find the root cause and tell me what to do.`,
            alert: a.id, alertName: a.name, node: a.host, after: since - 1800, before: 0 };
        }, 'Ask AI', 'btn sm primary') : null,
        can(MANAGER) ? h('button', { class: 'btn sm', onclick: () => silenceForm({ name: 'Silence ' + a.name + ' on ' + a.hostname, alerts: a.name, hosts: a.hostname, enabled: true }) }, icon('bell_off'), 'Silence') : null,
        can(MANAGER) ? h('button', { class: 'btn sm', onclick: () => editByName(a.name) }, icon('edit'), 'Edit definition') : null,
        h('button', { class: 'btn sm icon ghost', onclick: closeDrawer }, icon('x'))),
      a.summary ? h('p', { style: { marginTop: 0, fontWeight: 550 } }, a.summary) : null,
      a.info ? h('p', { class: 'muted' }, a.info) : null,
      chart.el,
      h('div', { class: 'kv mt' }, kv.flatMap(([k, v]) => [h('div', { class: 'k' }, k), h('div', { class: 'v' }, v)])));
    document.body.append(el);
    drawer = { el, chart };
    setTimeout(() => chart.update(true), 20);
  }

  // ---------- log ----------
  function alertLog(el) {
    const filter = h('input', { type: 'search', placeholder: 'Filter transitions…', style: { width: '320px' } });
    const box = h('div', { class: 'card' });
    el.append(h('div', { class: 'row mb' }, filter), box);
    let data = [];
    const draw = () => keepScroll(box, render);
    const render = () => {
      const q = filter.value.trim().toLowerCase();
      const hosts = new Set(scopeHosts());
      const rows = data.filter(e => hosts.has(e.host) && (!q || (e.alert + ' ' + e.hostname + ' ' + e.chart + ' ' + e.status + ' ' + e.summary).toLowerCase().includes(q))).slice(0, 500);
      if (!rows.length) { box.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'No transitions yet'), 'Every status change of every alert is recorded here.')); return; }
      box.replaceChildren(h('div', { class: 'table-wrap' }, h('table', { class: 't' },
        h('thead', null, h('tr', null, ['Time', 'Alert', 'Node', 'Transition', 'Value', 'Previous lasted', 'Notified'].map((c, i) => h('th', { class: i === 4 || i === 5 ? 'num' : '' }, c)))),
        h('tbody', null, rows.map(e => h('tr', null,
          h('td', { class: 'nowrap' }, fmtTime(e.when, true)),
          h('td', null, h('b', null, e.alert), h('div', { class: 'faint mono' }, e.chart)),
          h('td', null, e.hostname),
          h('td', { class: 'nowrap' }, statusPill(e.old_status), ' → ', statusPill(e.status)),
          h('td', { class: 'num nowrap' }, (e.value || '–') + ' ' + unitsShort(e.units)),
          h('td', { class: 'num nowrap' }, e.duration ? fmtDuration(e.duration) : '–'),
          h('td', null, e.silenced ? h('span', { class: 'faint' }, 'silenced') : e.notify ? 'yes' :
            e.delay_until && e.delay_until > Date.now() / 1000 ? h('span', { class: 'faint', title: 'Waiting for the alert delay' }, 'delayed') : h('span', { class: 'faint' }, 'no'))))))));
    };
    const load = async () => {
      try { data = (await api('alerts/log?limit=2000')) || []; data.sort((a, b) => b.when - a.when || b.id - a.id); whenIdle(draw); }
      catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); }
    };
    filter.oninput = debounce(draw, 120);
    load();
    const t = setInterval(load, 10000);
    const u = on('scope', draw);
    return () => { clearInterval(t); u(); };
  }

  // label filters in Netdata's text form: "key=pattern [pattern…] key2=pattern"
  function parseLabels(s) {
    const out = {}; let last = null;
    for (const w of (s || '').trim().split(/\s+/).filter(Boolean)) {
      const neg = w.startsWith('!'), body = neg ? w.slice(1) : w, i = body.indexOf('=');
      if (i > 0) { last = body.slice(0, i); const v = (neg ? '!' : '') + body.slice(i + 1); out[last] = out[last] ? out[last] + ' ' + v : v; }
      else if (last) out[last] += ' ' + w;
    }
    return out;
  }
  function labelsText(m) { return Object.keys(m || {}).sort().map(k => k + '=' + m[k]).join(' '); }

  // ---------- configuration ----------
  let defsCache = null;
  async function loadDefs() { defsCache = await api('alerts/config'); return defsCache; }

  async function editByName(name) {
    const r = defsCache || await loadDefs();
    const d = (r.alerts || []).find(x => x.name === name && x.instances > 0) || (r.alerts || []).find(x => x.name === name);
    if (d) editor(d);
  }

  // source groups: "netdata: /path/health.d/x.conf" -> "Netdata", "file:x.yaml" -> "Files"
  function sourceGroup(s) { return !s ? '?' : s.startsWith('netdata') ? 'Netdata' : s.startsWith('file:') ? 'Files' : s === 'stock' ? 'Vitals stock' : s === 'custom' ? 'Custom' : s === 'config' ? 'Config' : s; }
  function sourceLabel(s) { return s && s.startsWith('netdata: ') ? 'netdata: ' + s.split('/').pop() : (s || '?'); }

  function configTab(el) {
    const filter = h('input', { type: 'search', placeholder: 'Filter definitions…', style: { width: '320px' } });
    const srcSel = h('select', null, h('option', { value: '' }, 'All sources'));
    const inUse = h('input', { type: 'checkbox', checked: true });
    const box = h('div', { class: 'card' });
    const count = h('span', { class: 'faint' });
    el.append(h('div', { class: 'row mb' }, filter, srcSel, h('label', { class: 'check' }, inUse, 'Only in use'), count, h('span', { class: 'grow' }),
      can(MANAGER) ? h('button', { class: 'btn primary', onclick: () => editor(null) }, icon('plus'), 'New alert') : null), box);
    let data = { alerts: [], errors: {} };
    const draw = () => {
      const q = filter.value.trim().toLowerCase();
      const all = data.alerts || [];
      const groups = [...new Set(all.map(d => sourceGroup(d.source)))].sort();
      if (srcSel.options.length !== groups.length + 1) {
        const cur = srcSel.value;
        srcSel.replaceChildren(h('option', { value: '' }, 'All sources'), ...groups.map(g => h('option', { value: g }, g)));
        srcSel.value = groups.includes(cur) ? cur : '';
      }
      const rows = all.filter(d => (!q || JSON.stringify(d).toLowerCase().includes(q)) && (!srcSel.value || sourceGroup(d.source) === srcSel.value) &&
        (!inUse.checked || d.instances > 0 || d.source === 'custom'));
      count.textContent = `${rows.length} of ${all.length} definitions`;
      const errs = Object.entries(data.errors || {});
      const shown = rows.slice(0, 500);
      box.replaceChildren(
        errs.length ? h('div', { class: 'notice err', style: { margin: '10px' } }, errs.map(([k, v]) => h('div', null, h('b', null, k), ': ', v))) : '',
        h('div', { class: 'table-wrap' }, h('table', { class: 't' },
          h('thead', null, h('tr', null, ['Alert', 'On', 'Charts', 'Warning', 'Critical', 'Every', 'Source', 'Enabled', ''].map(c => h('th', null, c)))),
          h('tbody', null, shown.map(d => h('tr', null,
            h('td', null, h('b', null, d.name), d.summary ? h('div', { class: 'faint' }, d.summary) : null,
              d.os || d.host_labels ? h('div', { class: 'faint mono' }, [d.os ? 'os: ' + d.os : '', d.host_labels ? labelsText(d.host_labels) : ''].filter(Boolean).join(' · ')) : null),
            h('td', { class: 'mono' }, d.on),
            h('td', { class: 'num' }, d.instances || h('span', { class: 'faint' }, '0')),
            h('td', { class: 'mono expr' }, d.warn || '–'),
            h('td', { class: 'mono expr' }, d.crit || '–'),
            h('td', null, d.every || '–'),
            h('td', null, h('span', { class: 'pill', title: d.source || '' }, sourceLabel(d.source))),
            h('td', null, d.enabled ? 'yes' : h('span', { class: 'faint' }, 'no')),
            h('td', { class: 'nowrap' }, can(MANAGER) ? [
              h('button', { class: 'btn sm ghost', onclick: () => editor(d) }, icon('edit'), 'Edit'),
              h('button', { class: 'btn sm ghost', onclick: () => toggleDef(d) }, d.enabled ? 'Disable' : 'Enable'),
              d.source === 'custom' ? h('button', { class: 'btn sm ghost danger', title: 'Delete custom definition', onclick: () => delDef(d) }, icon('trash')) : null] : null))))),
          rows.length > shown.length ? h('div', { class: 'faint', style: { padding: '10px' } }, `Showing the first ${shown.length}; filter to narrow down.`) : null));
    };
    srcSel.onchange = draw;
    inUse.onchange = draw;
    const load = async () => { try { data = await loadDefs(); draw(); } catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); } };
    filter.oninput = debounce(draw, 120);
    load();
    const u = on('alerts-config', load);
    return () => u();
  }

  async function toggleDef(d) {
    const copy = { ...d, enabled: !d.enabled };
    delete copy.source; delete copy.key; delete copy.instances;
    try { await api('alerts/config', { method: 'POST', body: copy }); toast(copy.enabled ? 'Enabled' : 'Disabled — saved as a custom override'); emitReload(); }
    catch (e) { toast(e.message, true); }
  }
  async function delDef(d) {
    if (!await confirmDialog('Delete ' + d.name + '?', 'The custom definition is removed. If it overrode a stock or config-file alert, that one becomes active again.')) return;
    try { await api('alerts/config/' + encodeURIComponent(d.name), { method: 'DELETE' }); toast('Deleted'); emitReload(); }
    catch (e) { toast(e.message, true); }
  }
  function emitReload() { defsCache = null; emit('alerts-config'); }

  async function editor(d) {
    const isNew = !d;
    if (d) d = { ...d, chart_labels_text: labelsText(d.chart_labels), host_labels_text: labelsText(d.host_labels) };
    d = d ? d : { name: '', on: '', lookup: 'average -1m unaligned of *', every: '10s', warn: '$this > 80', crit: '$this > 95', delay: 'down 5m', units: '', summary: '', info: '', enabled: true };
    let contexts = [];
    try { contexts = (await api('contexts')).map(c => c.context); } catch (e) { }
    const dl = h('datalist', { id: 'ctx-list' }, contexts.map(c => h('option', { value: c })));
    const F = {};
    const field = (key, label, hint, opts = {}) => {
      const inp = opts.area ? h('textarea', { rows: 2 }) : h('input', { type: 'text', list: opts.list });
      inp.value = d[key] == null ? '' : d[key];
      if (opts.readonly) inp.readOnly = true;
      F[key] = inp;
      return h('label', { class: 'field ' + (opts.cls || '') }, label, inp, hint ? h('span', { class: 'hint' }, hint) : null);
    };
    const enabled = h('input', { type: 'checkbox', checked: d.enabled !== false });
    const result = h('div', { class: 'mt' });
    const form = h('div', null,
      d.source && d.source !== 'custom' ? h('div', { class: 'notice mb' }, `This alert comes from "${d.source}". Saving creates a custom override with the same name; deleting the override restores the original.`) : null,
      h('div', { class: 'form-grid' },
        field('name', 'Name', isNew ? 'letters, digits, _ - .' : 'renaming creates a new alert', {}),
        field('on', 'On context', 'e.g. system.cpu, disk.space', { list: 'ctx-list' }),
        field('charts', 'Charts (pattern)', 'optional, e.g. disk_space.* !disk_space._dev'),
        field('hosts', 'Hosts (pattern)', 'optional, e.g. web* !web-test'),
        field('chart_labels_text', 'Chart labels', 'optional, e.g. mount_point=!/boot* * device=sd*'),
        field('host_labels_text', 'Host labels', 'optional, e.g. _os=linux role=db*'),
        field('lookup', 'Lookup', 'METHOD -<dur> [at -<dur>] [unaligned] [percentage] [absolute] [anomaly-bit] [of|foreach dims]; methods: average min max sum median stddev cv percentileN trimmed-meanN incremental-sum countif(>N)…', { cls: 'span2' }),
        field('calc', 'Calc', 'optional expression using $this and dimension names'),
        field('every', 'Evaluate every', 'e.g. 10s, 1m'),
        field('green', 'Green threshold', 'optional number, available as $green'),
        field('red', 'Red threshold', 'optional number, available as $red'),
        field('warn', 'Warning when', 'expression, e.g. $this > (($status >= $WARNING) ? 75 : 85)', { cls: 'span2' }),
        field('crit', 'Critical when', 'expression', { cls: 'span2' }),
        field('delay', 'Delay', 'e.g. down 15m multiplier 1.5 max 1h'),
        field('repeat', 'Repeat notifications', 'e.g. warning 1h critical 10m'),
        field('units', 'Units', 'shown with the value'),
        field('to', 'Recipients', 'role or channel tag routed by notification channels; "silent" sends nothing'),
        field('options', 'Options', 'no-clear-notification'),
        field('class', 'Class', 'Utilization, Latency, Errors…'),
        field('type', 'Type', 'System, Web Server…'),
        field('component', 'Component', 'CPU, Disk…'),
        field('summary', 'Summary', 'one line, supports ${label:...}', { cls: 'full' }),
        field('info', 'Description', 'what it means and what to do', { cls: 'full', area: true })),
      h('label', { class: 'check mt' }, enabled, 'Enabled'),
      dl, result);
    const collect = () => {
      // fields without an input (kind, os, plugin, module, families, exec) are kept as they were
      const out = {};
      for (const k of ['kind', 'os', 'plugin', 'module', 'families', 'exec']) if (d[k]) out[k] = d[k];
      for (const [k, inp] of Object.entries(F)) if (inp.value.trim() !== '') out[k] = inp.value.trim();
      out.enabled = enabled.checked;
      for (const k of ['chart_labels', 'host_labels']) {
        delete out[k + '_text'];
        const m = parseLabels(F[k + '_text'].value);
        if (Object.keys(m).length) out[k] = m;
      }
      return out;
    };
    const test = async () => {
      result.replaceChildren(h('div', { class: 'faint' }, 'Evaluating…'));
      try {
        const res = await api('alerts/test', { method: 'POST', body: collect() }) || [];
        if (!res.length) { result.replaceChildren(h('div', { class: 'notice warn' }, 'No chart matches this definition.')); return false; }
        result.replaceChildren(h('div', { class: 'faint mb' }, `Matches ${res.length} chart${res.length > 1 ? 's' : ''}. Current evaluation:`),
          h('div', { class: 'table-wrap', style: { maxHeight: '240px' } }, h('table', { class: 't' },
            h('thead', null, h('tr', null, h('th', null, 'Node'), h('th', null, 'Chart'), h('th', { class: 'num' }, 'Value'), h('th', null, 'Status'))),
            h('tbody', null, res.map(r => h('tr', null, h('td', null, r.host), h('td', { class: 'mono' }, r.chart),
              h('td', { class: 'num' }, r.value == null ? '–' : fmtNum(r.value)), h('td', null, r.error ? h('span', { style: { color: 'var(--critical-text)' } }, r.error) : statusPill(r.status))))))));
      } catch (e) { result.replaceChildren(h('div', { class: 'notice err' }, e.message)); }
      return false;
    };
    const save = async () => {
      try { await api('alerts/config', { method: 'POST', body: collect() }); toast('Alert saved and active'); emitReload(); return true; }
      catch (e) { result.replaceChildren(h('div', { class: 'notice err' }, e.message)); return false; }
    };
    modal(isNew ? 'New alert' : 'Edit ' + d.name, form, [{ label: 'Cancel', value: null }, { label: 'Test', action: test }, { label: 'Save', cls: 'primary', action: save }], { wide: true, sticky: true });
  }

  // ---------- silences ----------
  function silencesTab(el) {
    const box = h('div', { class: 'card' });
    el.append(h('div', { class: 'row mb' },
      h('span', { class: 'muted' }, 'Silenced alerts keep being evaluated and logged, but send no notifications.'), h('span', { class: 'grow' }),
      can(MANAGER) ? h('button', { class: 'btn primary', onclick: () => silenceForm(null) }, icon('plus'), 'New rule') : null), box);
    const load = async () => {
      let list = [];
      try { list = await api('alerts/silences') || []; } catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
      if (!list.length) { box.replaceChildren(h('div', { class: 'empty' }, h('b', null, 'No silencing rules'), 'Create one to mute notifications during maintenance windows or for noisy checks.')); return; }
      const now = Date.now() / 1000;
      box.replaceChildren(h('div', { class: 'table-wrap' }, h('table', { class: 't' },
        h('thead', null, h('tr', null, ['Rule', 'Alerts', 'Nodes', 'Contexts', 'Severity', 'Window', 'State', ''].map(c => h('th', null, c)))),
        h('tbody', null, list.map(s => {
          const active = s.enabled && (!s.starts || s.starts <= now) && (!s.ends || s.ends > now);
          return h('tr', null,
            h('td', null, h('b', null, s.name), s.comment ? h('div', { class: 'faint' }, s.comment) : null, s.created_by ? h('div', { class: 'faint' }, 'by ' + s.created_by) : null),
            h('td', { class: 'mono' }, s.alerts || '*'), h('td', { class: 'mono' }, s.hosts || '*'), h('td', { class: 'mono' }, s.contexts || '*'),
            h('td', null, s.severity || 'any'),
            h('td', { class: 'nowrap' }, (s.starts ? fmtTime(s.starts, true) : 'now') + ' → ' + (s.ends ? fmtTime(s.ends, true) : 'forever')),
            h('td', null, active ? h('span', { class: 'pill st-warning' }, icon('bell_off', 'ico'), 'active') : h('span', { class: 'pill' }, s.enabled ? (s.ends && s.ends <= now ? 'expired' : 'scheduled') : 'disabled')),
            h('td', { class: 'nowrap' }, can(MANAGER) ? [
              h('button', { class: 'btn sm ghost', onclick: () => silenceForm(s) }, icon('edit')),
              h('button', { class: 'btn sm ghost danger', onclick: async () => {
                if (!await confirmDialog('Delete rule "' + s.name + '"?', 'Notifications for matching alerts resume immediately.')) return;
                try { await api('alerts/silences/' + s.id, { method: 'DELETE' }); load(); } catch (e) { toast(e.message, true); }
              } }, icon('trash'))] : null));
        })))));
    };
    load();
    const u = on('silences', load);
    return () => u();
  }

  async function silenceForm(s) {
    s = s ? { ...s } : { name: '', alerts: '', hosts: '', contexts: '', severity: '', enabled: true };
    const inp = (k, ph) => { const i = h('input', { type: 'text', placeholder: ph || '' }); i.value = s[k] || ''; return i; };
    const F = { name: inp('name', 'Maintenance window for db cluster'), alerts: inp('alerts', '* or e.g. disk_* !disk_inode_usage'), hosts: inp('hosts', '* or e.g. db-*'), contexts: inp('contexts', '* or e.g. disk.space'), comment: inp('comment') };
    const sev = h('select', null, [['', 'any severity'], ['warning', 'warning only'], ['critical', 'critical only']].map(([v, l]) => h('option', { value: v, selected: (s.severity || '') === v }, l)));
    const starts = h('input', { type: 'datetime-local', value: s.starts ? localInput(s.starts) : '' });
    const ends = h('input', { type: 'datetime-local', value: s.ends ? localInput(s.ends) : '' });
    const quick = h('div', { class: 'row wrap' }, h('span', { class: 'faint' }, 'Quick:'), [['1h', 3600], ['4h', 14400], ['1d', 86400], ['1w', 604800]].map(([l, sec]) =>
      h('button', { class: 'btn sm', onclick: () => { starts.value = localInput(Date.now() / 1000); ends.value = localInput(Date.now() / 1000 + sec); } }, 'next ' + l)));
    const enabled = h('input', { type: 'checkbox', checked: s.enabled !== false });
    const err = h('div');
    const body = h('div', null, h('div', { class: 'form-grid' },
      h('label', { class: 'field full' }, 'Name', F.name),
      h('label', { class: 'field' }, 'Alert names', F.alerts, h('span', { class: 'hint' }, 'space-separated patterns, ! negates')),
      h('label', { class: 'field' }, 'Node hostnames', F.hosts),
      h('label', { class: 'field' }, 'Contexts', F.contexts),
      h('label', { class: 'field' }, 'Severity', sev),
      h('label', { class: 'field' }, 'Starts', starts, h('span', { class: 'hint' }, 'empty = now')),
      h('label', { class: 'field' }, 'Ends', ends, h('span', { class: 'hint' }, 'empty = until removed')),
      h('div', { class: 'full' }, quick),
      h('label', { class: 'field full' }, 'Comment', F.comment)),
      h('label', { class: 'check mt' }, enabled, 'Enabled'), err);
    const save = async () => {
      const out = { ...s };
      for (const [k, i] of Object.entries(F)) out[k] = i.value.trim();
      out.severity = sev.value;
      out.starts = starts.value ? Math.floor(new Date(starts.value).getTime() / 1000) : 0;
      out.ends = ends.value ? Math.floor(new Date(ends.value).getTime() / 1000) : 0;
      out.enabled = enabled.checked;
      try { await api('alerts/silences', { method: 'POST', body: out }); toast('Silencing rule saved'); emit('silences'); return true; }
      catch (e) { err.replaceChildren(h('div', { class: 'notice err mt' }, e.message)); return false; }
    };
    modal(s.id ? 'Edit silencing rule' : 'New silencing rule', body, [{ label: 'Cancel', value: null }, { label: 'Save', cls: 'primary', action: save }]);
  }

  show();
  const unsubAlerts = on('alerts', renderTabs);
  return {
    update(p) { const t = TABS.find(x => x[0] === p[0]) ? p[0] : 'active'; if (t !== tab) { tab = t; show(); } return true; },
    destroy() { if (cleanup) cleanup(); closeDrawer(); unsubAlerts(); },
  };
}

function unitsShort(u) { return u === 'percentage' ? '%' : (u || ''); }
