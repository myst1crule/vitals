// Settings: notification channels, users, API tokens, audit log, agent status, account.

import { h, api, icon, fmtTime, fmtAgo, fmtBytes, fmtDuration, fmtNum, modal, toast, confirmDialog, statusPill } from '../util.js';
import { S, can, VIEWER, MANAGER, ADMIN, nodeName } from '../state.js';

const TABS = [
  ['notifications', 'Notifications', MANAGER],
  ['users', 'Users', ADMIN],
  ['tokens', 'API tokens', ADMIN],
  ['audit', 'Audit log', ADMIN],
  ['agent', 'Agent', 1],
  ['account', 'Account', VIEWER],
];

export default function settingsView(root, params) {
  const avail = TABS.filter(t => can(t[2]));
  let tab = avail.find(t => t[0] === params[0]) ? params[0] : avail[0][0];
  const tabs = h('div', { class: 'tabs' });
  const body = h('div');
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'Settings')), tabs, body);
  const show = () => {
    tabs.replaceChildren(...avail.map(([k, l]) => h('button', { class: k === tab ? 'on' : '', onclick: () => { location.hash = '#/settings/' + k; } }, l)));
    body.replaceChildren();
    ({ notifications, users, tokens, audit, agent, account })[tab](body);
  };
  show();
  return { update(p) { const t = avail.find(x => x[0] === p[0]) ? p[0] : avail[0][0]; if (t !== tab) { tab = t; show(); } return true; } };
}

const table = (heads, rows, empty) => rows.length
  ? h('div', { class: 'table-wrap' }, h('table', { class: 't' }, h('thead', null, h('tr', null, heads.map(x => h('th', null, x)))), h('tbody', null, rows)))
  : h('div', { class: 'empty' }, empty || 'Nothing here yet.');

// ---------------- notifications ----------------

async function notifications(el) {
  const listBox = h('div', { class: 'card mb' });
  const histBox = h('div', { class: 'card' });
  let types = [];
  el.append(
    h('div', { class: 'row mb' }, h('span', { class: 'muted' }, 'Route alert transitions to any number of channels. Every integration is available — no tiers.'), h('span', { class: 'grow' }),
      h('button', { class: 'btn primary', onclick: () => edit(null) }, icon('plus'), 'Add channel')),
    listBox, h('h3', null, 'Recent deliveries'), histBox);
  try { types = await api('notifications/types') || []; } catch (e) { listBox.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
  const typeName = t => (types.find(x => x.type === t) || {}).name || t;

  async function load() {
    let chans = [];
    try { chans = await api('notifications/channels') || []; } catch (e) { listBox.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
    listBox.replaceChildren(table(['Channel', 'Type', 'Sends', 'Filters', 'Source', ''], chans.map(c => h('tr', null,
      h('td', null, h('b', null, c.name), c.enabled ? null : h('span', { class: 'pill', style: { marginLeft: '6px' } }, 'disabled')),
      h('td', null, typeName(c.type)),
      h('td', null, (c.severities && c.severities.length ? c.severities : ['critical', 'warning', 'clear']).join(', ')),
      h('td', { class: 'mono' }, [c.alerts && 'alerts: ' + c.alerts, c.hosts && 'hosts: ' + c.hosts, c.classes && 'classes: ' + c.classes, c.to && 'to: ' + c.to].filter(Boolean).join(' · ') || 'all alerts'),
      h('td', null, h('span', { class: 'pill' }, c.source || 'ui')),
      h('td', { class: 'nowrap' },
        h('button', { class: 'btn sm ghost', onclick: async () => { try { await api(`notifications/channels/${c.id}/test`, { method: 'POST', body: {} }); toast('Test notification sent to ' + c.name); } catch (e) { toast(e.message, true); } loadHist(); } }, 'Send test'),
        c.source === 'config' ? h('span', { class: 'faint', title: 'Defined in vitals.yaml' }, ' read-only') : [
          h('button', { class: 'btn sm ghost', onclick: () => edit(c) }, icon('edit')),
          h('button', { class: 'btn sm ghost danger', onclick: async () => { if (await confirmDialog('Delete ' + c.name + '?', 'Alerts stop being sent to this channel.')) { try { await api('notifications/channels/' + c.id, { method: 'DELETE' }); load(); } catch (e) { toast(e.message, true); } } } }, icon('trash'))]))),
      h('div', null, h('b', null, 'No channels yet'), h('div', null, 'Add Slack, PagerDuty, email, webhooks and more. Alerts still show up here and in the log without one.'))));
  }

  async function loadHist() {
    let hist = [];
    try { hist = await api('notifications/history') || []; } catch (e) { return; }
    hist.sort((a, b) => b.when - a.when);
    histBox.replaceChildren(table(['Time', 'Channel', 'Alert', 'Node', 'Status', 'Result'], hist.slice(0, 200).map(x => h('tr', null,
      h('td', { class: 'nowrap' }, fmtTime(x.when, true)), h('td', null, x.channel + ' (' + typeName(x.type) + ')'), h('td', null, x.test ? h('i', null, 'test') : x.alert),
      h('td', null, x.host), h('td', null, x.status ? statusPill(x.status) : ''),
      h('td', null, x.error ? h('span', { style: { color: 'var(--critical-text)' } }, x.error) : 'delivered'))), 'No notifications sent yet.'));
  }

  async function edit(c) {
    const isNew = !c;
    c = c ? JSON.parse(JSON.stringify(c)) : { type: types[0].type, name: '', enabled: true, severities: ['critical', 'warning', 'clear'], settings: {} };
    const typeSel = h('select', { disabled: !isNew }, types.map(t => h('option', { value: t.type, selected: t.type === c.type }, t.name)));
    const name = h('input', { type: 'text', value: c.name, placeholder: 'e.g. #ops-alerts' });
    const enabled = h('input', { type: 'checkbox', checked: c.enabled });
    const sev = {};
    const sevEl = h('div', { class: 'row' }, ['critical', 'warning', 'clear'].map(s => h('label', { class: 'check' }, (sev[s] = h('input', { type: 'checkbox', checked: !c.severities || !c.severities.length || c.severities.includes(s) })), s)));
    const flt = {};
    for (const k of ['alerts', 'hosts', 'classes', 'to']) flt[k] = h('input', { type: 'text', value: c[k] || '', placeholder: '*' });
    const fieldsBox = h('div', { class: 'form-grid' });
    const err = h('div');
    const fieldInputs = {};
    const drawFields = () => {
      const t = types.find(x => x.type === typeSel.value);
      fieldsBox.replaceChildren();
      for (const k of Object.keys(fieldInputs)) delete fieldInputs[k];
      for (const f of t.fields) {
        const inp = h('input', { type: f.secret ? 'password' : 'text', autocomplete: 'off', value: (c.type === t.type && c.settings[f.key]) || '' });
        fieldInputs[f.key] = inp;
        fieldsBox.append(h('label', { class: 'field' }, f.label + (f.required ? ' *' : ''), inp, f.hint ? h('span', { class: 'hint' }, f.hint) : null));
      }
    };
    typeSel.onchange = drawFields;
    drawFields();
    const body = h('div', null,
      h('div', { class: 'form-grid' }, h('label', { class: 'field' }, 'Type', typeSel), h('label', { class: 'field' }, 'Name', name)),
      h('h3', null, 'Connection'), fieldsBox,
      h('h3', null, 'What to send'),
      h('div', { class: 'form-grid' },
        h('div', { class: 'field' }, 'Severities', sevEl),
        h('label', { class: 'field' }, 'Alert names', flt.alerts, h('span', { class: 'hint' }, 'patterns, e.g. disk_* !disk_inode_usage')),
        h('label', { class: 'field' }, 'Node hostnames', flt.hosts),
        h('label', { class: 'field' }, 'Alert classes', flt.classes),
        h('label', { class: 'field' }, 'Recipient tag', flt.to, h('span', { class: 'hint' }, 'only alerts whose "to" matches'))),
      h('label', { class: 'check mt' }, enabled, 'Enabled'), err);
    const save = async () => {
      const out = { ...c, type: typeSel.value, name: name.value.trim(), enabled: enabled.checked, severities: Object.keys(sev).filter(s => sev[s].checked), settings: {} };
      for (const k of Object.keys(flt)) out[k] = flt[k].value.trim();
      for (const [k, inp] of Object.entries(fieldInputs)) if (inp.value !== '') out.settings[k] = inp.value;
      try { await api('notifications/channels', { method: 'POST', body: out }); toast('Channel saved'); load(); return true; }
      catch (e) { err.replaceChildren(h('div', { class: 'notice err mt' }, e.message)); return false; }
    };
    modal(isNew ? 'Add notification channel' : 'Edit ' + c.name, body, [{ label: 'Cancel', value: null }, { label: 'Save', cls: 'primary', action: save }], { wide: true, sticky: true });
  }

  load();
  loadHist();
}

// ---------------- users ----------------

async function users(el) {
  const box = h('div', { class: 'card' });
  el.append(h('div', { class: 'row mb' }, h('span', { class: 'muted' }, 'Roles: viewer (metrics, functions) · manager (+ alerts, silences, notifications, dashboards) · admin (+ users, tokens, nodes).'), h('span', { class: 'grow' }),
    h('button', { class: 'btn primary', onclick: () => edit(null) }, icon('plus'), 'Add user')), box);
  async function load() {
    let list = [];
    try { list = await api('users') || []; } catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
    box.replaceChildren(table(['User', 'Role', 'Created', 'State', ''], list.map(u => h('tr', null,
      h('td', null, h('b', null, u.username), u.username === S.me.user ? h('span', { class: 'faint' }, ' (you)') : null),
      h('td', null, u.role), h('td', null, fmtTime(u.created, true)), h('td', null, u.disabled ? h('span', { class: 'pill' }, 'disabled') : 'active'),
      h('td', { class: 'nowrap' }, h('button', { class: 'btn sm ghost', onclick: () => edit(u) }, icon('edit')),
        u.username !== S.me.user ? h('button', { class: 'btn sm ghost danger', onclick: async () => { if (await confirmDialog('Delete ' + u.username + '?', 'Their sessions end immediately.')) { try { await api('users/' + encodeURIComponent(u.username), { method: 'DELETE' }); load(); } catch (e) { toast(e.message, true); } } } }, icon('trash')) : null)))));
  }
  async function edit(u) {
    const isNew = !u;
    const name = h('input', { type: 'text', value: u ? u.username : '', readOnly: !isNew });
    const role = h('select', null, ['viewer', 'manager', 'admin'].map(r => h('option', { value: r, selected: (u ? u.role : 'viewer') === r }, r)));
    const pw = h('input', { type: 'password', autocomplete: 'new-password', placeholder: isNew ? 'at least 8 characters' : 'leave empty to keep' });
    const dis = h('input', { type: 'checkbox', checked: u && u.disabled });
    const err = h('div');
    await modal(isNew ? 'Add user' : 'Edit ' + u.username, h('div', null, h('div', { class: 'form-grid' }, h('label', { class: 'field' }, 'Username', name), h('label', { class: 'field' }, 'Role', role), h('label', { class: 'field' }, 'Password', pw)),
      isNew ? null : h('label', { class: 'check mt' }, dis, 'Disabled'), err),
      [{ label: 'Cancel', value: null }, { label: 'Save', cls: 'primary', action: async () => {
        try { await api('users', { method: 'POST', body: { username: name.value.trim(), role: role.value, password: pw.value, disabled: dis.checked } }); load(); return true; }
        catch (e) { err.replaceChildren(h('div', { class: 'notice err mt' }, e.message)); return false; }
      } }]);
  }
  load();
}

// ---------------- tokens ----------------

async function tokens(el) {
  const box = h('div', { class: 'card' });
  el.append(h('div', { class: 'row mb' }, h('span', { class: 'muted' }, 'Tokens authenticate scripts and integrations: send ', h('code', null, 'Authorization: Bearer <token>'), '.'), h('span', { class: 'grow' }),
    h('button', { class: 'btn primary', onclick: create }, icon('plus'), 'Create token')), box);
  async function load() {
    let list = [];
    try { list = await api('tokens') || []; } catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
    box.replaceChildren(table(['Name', 'Role', 'Owner', 'Created', 'Last used', ''], list.map(t => h('tr', null,
      h('td', null, h('b', null, t.name)), h('td', null, t.role), h('td', null, t.owner), h('td', null, fmtTime(t.created, true)), h('td', null, t.last_used ? fmtAgo(t.last_used) : 'never'),
      h('td', null, h('button', { class: 'btn sm ghost danger', onclick: async () => { if (await confirmDialog('Revoke ' + t.name + '?', 'Anything using it loses access immediately.', 'Revoke')) { try { await api('tokens/' + t.id, { method: 'DELETE' }); load(); } catch (e) { toast(e.message, true); } } } }, icon('trash'))))), 'No API tokens.'));
  }
  async function create() {
    const name = h('input', { type: 'text', placeholder: 'grafana' });
    const role = h('select', null, ['viewer', 'manager', 'admin'].map(r => h('option', { value: r }, r)));
    const err = h('div');
    let res = null;
    await modal('Create API token', h('div', null, h('div', { class: 'form-grid' }, h('label', { class: 'field' }, 'Name', name), h('label', { class: 'field' }, 'Role', role)), err),
      [{ label: 'Cancel', value: null }, { label: 'Create', cls: 'primary', action: async () => {
        try { res = await api('tokens', { method: 'POST', body: { name: name.value.trim(), role: role.value } }); return true; }
        catch (e) { err.replaceChildren(h('div', { class: 'notice err mt' }, e.message)); return false; }
      } }]);
    if (!res) return;
    load();
    const secret = h('input', { type: 'text', value: res.secret, readOnly: true, style: { width: '100%', fontFamily: 'var(--mono)' }, onfocus: e => e.target.select() });
    modal('Token created', h('div', null, h('p', { class: 'muted', style: { marginTop: 0 } }, 'Copy it now: it is shown only once.'), secret,
      h('button', { class: 'btn sm mt', onclick: () => { navigator.clipboard?.writeText(res.secret).then(() => toast('Copied')); } }, 'Copy')));
  }
  load();
}

// ---------------- audit ----------------

async function audit(el) {
  const box = h('div', { class: 'card' });
  el.append(h('p', { class: 'muted', style: { marginTop: 0 } }, 'Every sign-in and every change to alerts, silences, channels, dashboards, users, tokens and nodes.'), box);
  let list = [];
  try { list = await api('audit') || []; } catch (e) { box.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
  list.sort((a, b) => b.when - a.when);
  box.replaceChildren(table(['Time', 'User', 'IP', 'Action', 'Target', 'Detail'], list.map(a => h('tr', null,
    h('td', { class: 'nowrap' }, fmtTime(a.when, true)), h('td', null, a.user || '–'), h('td', { class: 'mono' }, a.ip || ''),
    h('td', null, h('span', { class: 'pill' + (a.action.endsWith('failed') ? ' st-critical' : '') }, a.action)), h('td', null, a.target || ''),
    h('td', { class: 'wide mono', title: a.detail }, a.detail || '')))));
}

// ---------------- agent ----------------

async function agent(el) {
  let info;
  try { info = await api('info'); } catch (e) { el.append(h('div', { class: 'card empty' }, e.message)); return; }
  const l = info.local || {};
  const kv = pairs => h('div', { class: 'kv' }, pairs.flatMap(([k, v]) => [h('div', { class: 'k' }, k), h('div', { class: 'v' }, v ?? '–')]));
  const now = info.now || Date.now() / 1000;
  const ml = info.ml || {};
  const stream = info.stream;
  el.append(h('div', { class: 'split' },
    h('div', { class: 'card panel' }, h('h2', null, 'This agent'), kv([
      ['Hostname', l.hostname], ['Version', 'Vitals ' + info.version], ['Running for', fmtDuration(now - info.started)],
      ['OS', [l.os, l.os_version].filter(Boolean).join(' ')], ['Kernel', l.kernel], ['CPU', `${l.cores || '?'} cores${l.cpu_model ? ' · ' + l.cpu_model : ''}`],
      ['Memory', l.ram_bytes ? fmtBytes(l.ram_bytes) : '–'], ['Virtualization', [l.virtualization, l.container].filter(x => x && x !== 'none').join(' / ') || 'none'],
      ['Machine GUID', h('code', null, l.guid)], ['Labels', Object.entries(l.labels || {}).map(([k, v]) => k + '=' + v).join(', ') || '–'],
      ['Streaming', stream ? h('span', null, statusPill(stream.status === 'connected' ? 'CLEAR' : 'WARNING'), ' ', stream.status + ' → ' + stream.destination + (stream.error ? ' · ' + stream.error : '')) : 'not streaming to a parent'],
      ['Accepts children', info.parent ? 'yes' : 'no'],
      ['Prometheus', h('a', { href: 'api/v1/allmetrics?format=prometheus', target: '_blank' }, '/api/v1/allmetrics?format=prometheus')],
    ])),
    h('div', { class: 'card panel' }, h('h2', null, 'Storage & machine learning'),
      table(['Tier', 'Resolution', 'Retention', 'Disk', 'Files'], (info.retention || []).map(r => h('tr', null,
        h('td', null, 'tier ' + r.tier), h('td', null, r.every > 0 ? 'per ' + fmtDuration(r.every) : 'per collection'), h('td', null, !r.oldest ? '–' : now - r.oldest > Math.max(1, r.every) ? fmtDuration(now - r.oldest) : 'filling first ' + (r.every > 0 ? fmtDuration(r.every) : 'page')),
        h('td', null, h('div', { class: 'cellbar', style: { justifyContent: 'flex-start' } }, `${fmtBytes(r.disk_bytes)} / ${fmtBytes(r.disk_max_bytes)}`,
          h('div', { class: 'b' }, h('div', { style: { width: Math.min(100, r.disk_bytes / Math.max(1, r.disk_max_bytes) * 100) + '%' } })))),
        h('td', null, r.files)))),
      h('div', { class: 'mt' }, kv([['ML', info.ml_enabled ? 'enabled' : 'disabled'], ['Models', `${ml.trained || 0} trained of ${ml.detectors || 0}`], ['Anomalous now', ml.anomalous || 0], ['Training runs', ml.training_runs || 0]])))),
    h('div', { class: 'card panel mt' }, h('h2', null, 'Data collection'),
      table(['Collector', 'State', 'Every', 'Runs', 'Failures', 'Last duration', 'Last error'], (info.collectors || []).sort((a, b) => a.name.localeCompare(b.name)).map(c => h('tr', null,
        h('td', null, h('b', null, c.name)), h('td', null, c.enabled ? h('span', { class: 'pill st-clear' }, 'running') : h('span', { class: 'pill' }, 'disabled')),
        h('td', null, c.update_every + 's'), h('td', { class: 'num' }, fmtNum(c.runs)), h('td', { class: 'num' }, fmtNum(c.failures)),
        h('td', { class: 'num' }, fmtNum(c.last_duration_ms, 1) + ' ms'), h('td', { class: 'wide muted', title: c.last_error }, c.last_error || '')))),
      Object.keys(info.plugins || {}).length ? h('div', { class: 'mt' }, h('h3', null, 'External plugins'),
        table(['Plugin', 'Status'], Object.entries(info.plugins).map(([k, v]) => h('tr', null, h('td', { class: 'mono' }, k), h('td', null, v))))) : null,
      (info.exporters || []).length ? h('div', { class: 'mt' }, h('h3', null, 'Exporters'),
        table(['Name', 'Type', 'Destination', 'Samples sent', 'Last sent', 'Last error'], info.exporters.map(x => h('tr', null,
          h('td', null, x.name), h('td', null, x.type), h('td', { class: 'mono' }, x.destination), h('td', { class: 'num' }, fmtNum(x.samples_sent)),
          h('td', null, x.last_sent ? fmtAgo(x.last_sent) : 'never'), h('td', { class: 'muted' }, x.last_error || ''))))) : null));
}

// ---------------- account ----------------

function account(el) {
  if (!S.me.auth_enabled) { el.append(h('div', { class: 'card empty' }, 'Authentication is disabled on this agent, so there is no account to manage.')); return; }
  const old = h('input', { type: 'password', autocomplete: 'current-password' });
  const nw = h('input', { type: 'password', autocomplete: 'new-password' });
  const nw2 = h('input', { type: 'password', autocomplete: 'new-password' });
  const msg = h('div');
  el.append(h('div', { class: 'card panel', style: { maxWidth: '520px' } },
    h('h2', null, 'Signed in as ' + S.me.user), h('div', { class: 'muted mb' }, 'Role: ' + S.me.role),
    h('h3', null, 'Change password'),
    h('div', { style: { display: 'grid', gap: '10px' } }, h('label', { class: 'field' }, 'Current password', old), h('label', { class: 'field' }, 'New password', nw), h('label', { class: 'field' }, 'Repeat new password', nw2), msg,
      h('div', null, h('button', { class: 'btn primary', onclick: async () => {
        if (nw.value !== nw2.value) { msg.replaceChildren(h('div', { class: 'notice err' }, 'The new passwords differ.')); return; }
        try { await api('auth/password', { method: 'POST', body: { old: old.value, new: nw.value } }); msg.replaceChildren(h('div', { class: 'notice' }, 'Password changed.')); old.value = nw.value = nw2.value = ''; }
        catch (e) { msg.replaceChildren(h('div', { class: 'notice err' }, e.message)); }
      } }, 'Change password')))));
}
