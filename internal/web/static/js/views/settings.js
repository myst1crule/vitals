// Settings: notification channels, push notifications, users, API tokens, audit log, plugins and collector jobs, agent status, account.

import { h, api, icon, fmtTime, fmtAgo, fmtBytes, fmtDuration, fmtNum, modal, toast, confirmDialog, statusPill, debounce, clear, setTabs } from '../util.js';
import { S, can, VIEWER, MANAGER, ADMIN, nodeName } from '../state.js';
import { jsonForm } from '../jsonform.js';

const TABS = [
  ['notifications', 'Notifications', MANAGER],
  ['push', 'Push notifications', VIEWER],
  ['users', 'Users', ADMIN],
  ['tokens', 'API tokens', ADMIN],
  ['audit', 'Audit log', ADMIN],
  ['plugins', 'Plugins', MANAGER],
  ['ai', 'AI', ADMIN],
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
    setTabs(tabs, avail.map(([k, l]) => h('button', { class: k === tab ? 'on' : '', onclick: () => { location.hash = '#/settings/' + k; } }, l)));
    body.replaceChildren();
    ({ notifications, push: pushSettings, users, tokens, audit, plugins, ai: aiSettings, agent, account })[tab](body);
  };
  show();
  return { update(p) { const t = avail.find(x => x[0] === p[0]) ? p[0] : avail[0][0]; if (t !== tab) { tab = t; show(); } return true; } };
}

const table = (heads, rows, empty) => rows.length
  ? h('div', { class: 'table-wrap' }, h('table', { class: 't' }, h('thead', null, h('tr', null, heads.map(x => h('th', null, x)))), h('tbody', null, rows)))
  : h('div', { class: 'empty' }, empty || 'Nothing here yet.');

// ---------------- AI ----------------

const CLAUDE_MODELS = ['claude-opus-5-5', 'claude-sonnet-5-5', 'claude-haiku-5-5', 'claude-fable-5-2'];

async function aiSettings(el) {
  let d;
  try { d = await api('ai/settings'); } catch (e) { el.replaceChildren(h('div', { class: 'card empty' }, e.message)); return; }
  const s = d.settings;
  const enabled = h('input', { type: 'checkbox', checked: s.enabled });
  const provider = h('select', null, [['anthropic', 'Anthropic Claude'], ['openai-compatible', 'OpenAI-compatible server (Ollama, vLLM, LM Studio, llama.cpp…)']].map(([v, l]) => h('option', { value: v, selected: v === s.provider }, l)));
  const key = h('input', { type: 'password', autocomplete: 'off', placeholder: d.api_key_set ? `Saved (${d.api_key_source}) — leave empty to keep` : 'sk-ant-…' });
  const clearKey = h('input', { type: 'checkbox' });
  const models = h('datalist', { id: 'ai-models' }, CLAUDE_MODELS.map(m => h('option', { value: m })));
  const model = h('input', { type: 'text', value: s.model || '', list: 'ai-models' });
  const base = h('input', { type: 'text', value: s.base_url || '' });
  const effort = h('select', null, d.efforts.map(x => h('option', { value: x, selected: x === (s.effort || 'high') }, x)));
  const maxTokens = h('input', { type: 'number', min: 1024, max: 128000, step: 1024, value: s.max_tokens || d.defaults.max_tokens });
  const maxSteps = h('input', { type: 'number', min: 1, max: 200, value: s.max_steps || d.defaults.max_steps });
  const daily = h('input', { type: 'number', min: 0, step: 100000, value: s.daily_tokens || 0 });
  const minRole = h('select', null, ['viewer', 'manager', 'admin'].map(r => h('option', { value: r, selected: r === (s.min_role || 'viewer') }, r)));
  const fns = h('input', { type: 'checkbox', checked: s.functions });
  const keyF = h('label', { class: 'field' }, 'API key', key, h('span', { class: 'hint' }, 'Create one in the Claude Console (console.anthropic.com → API keys). Or set ANTHROPIC_API_KEY for the agent.'));
  const baseHint = h('span', { class: 'hint' });
  const baseF = h('label', { class: 'field' }, 'Server URL', base, baseHint);
  const effortF = h('label', { class: 'field' }, 'Effort', effort, h('span', { class: 'hint' }, 'How thoroughly Claude investigates; higher uses more tokens.'));
  const sync = () => {
    const claude = provider.value === 'anthropic';
    effortF.classList.toggle('hidden', !claude);
    key.placeholder = d.api_key_set ? `Saved (${d.api_key_source}) — leave empty to keep` : claude ? 'sk-ant-…' : 'Optional';
    keyF.querySelector('.hint').textContent = claude ? 'Create one in the Claude Console (console.anthropic.com → API keys). Or set ANTHROPIC_API_KEY for the agent.' : 'Only if your server requires one.';
    base.placeholder = claude ? 'https://api.anthropic.com (default)' : 'http://127.0.0.1:11434/v1';
    baseHint.textContent = claude ? 'Leave empty unless you use an API gateway.' : 'The /v1 base URL of your server. The model must support tool calling.';
    model.placeholder = claude ? 'claude-opus-5-5' : 'e.g. qwen3:32b, llama3.3';
    if (claude && !model.value) model.value = 'claude-opus-5-5';
  };
  provider.onchange = () => { if (provider.value !== s.provider) model.value = provider.value === 'anthropic' ? 'claude-opus-5-5' : ''; sync(); };
  sync();
  const save = async () => {
    const body = { enabled: enabled.checked, provider: provider.value, model: model.value.trim(), api_key: key.value.trim(), clear_api_key: clearKey.checked,
      base_url: base.value.trim(), effort: effort.value, max_tokens: +maxTokens.value, max_steps: +maxSteps.value, daily_tokens: +daily.value, min_role: minRole.value, functions: fns.checked };
    try { await api('ai/settings', { method: 'POST', body }); toast('AI settings saved'); aiSettings(clear(el)); } catch (e) { toast(e.message, true); }
  };
  const mcpURL = location.origin + location.pathname.replace(/[^/]*$/, '') + 'mcp';
  el.replaceChildren(
    h('div', { class: 'card panel mb' },
      h('h2', null, 'AI assistant'),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Troubleshooting chat, alert investigations and reports, using Claude or a model you run yourself. The assistant reads monitoring data through read-only tools.'),
      h('div', { class: 'mb' }, h('label', { class: 'check' }, enabled, 'Enable the AI assistant')),
      h('div', { class: 'form-grid' },
        h('label', { class: 'field span2' }, 'Provider', provider),
        h('label', { class: 'field' }, 'Model', model, models),
        keyF, baseF, effortF,
        h('label', { class: 'field' }, 'Max output tokens per request', maxTokens),
        h('label', { class: 'field' }, 'Max tool rounds per answer', maxSteps),
        h('label', { class: 'field' }, 'Daily token budget', daily, h('span', { class: 'hint' }, '0 = unlimited. Counts input and output tokens of all users.')),
        h('label', { class: 'field' }, 'Who may use it', minRole)),
      h('div', { class: 'mt' }, h('label', { class: 'check' }, fns, 'Allow the assistant to run read-only functions (processes, network connections, logs, systemd units) with the asking user\'s permissions')),
      d.api_key_source === 'dashboard' ? h('div', { class: 'mt' }, h('label', { class: 'check' }, clearKey, 'Remove the API key saved in the dashboard')) : null,
      h('div', { class: 'row mt' },
        h('span', { class: 'faint' }, d.saved ? 'Saved in the dashboard; these override vitals.yaml.' : 'Showing the values from vitals.yaml (or defaults).'),
        h('span', { class: 'grow' }),
        d.saved ? h('button', { class: 'btn', onclick: async () => { if (await confirmDialog('Reset AI settings?', 'The dashboard settings are removed and vitals.yaml applies again.', 'Reset')) { try { await api('ai/settings', { method: 'DELETE' }); aiSettings(clear(el)); } catch (e) { toast(e.message, true); } } } }, 'Reset to config file') : null,
        h('button', { class: 'btn primary', onclick: save }, 'Save'))),
    h('div', { class: 'card panel' },
      h('h2', null, 'MCP server'),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Use this agent\'s data from Claude Code, Claude Desktop, IDEs and other AI clients over the Model Context Protocol. The same read-only tools as the built-in assistant; no model or API key is needed on the agent. Authenticate with an API token (Settings → API tokens).'),
      h('div', { class: 'kv' },
        h('div', { class: 'k' }, 'Endpoint'), h('div', { class: 'v mono' }, mcpURL),
        h('div', { class: 'k' }, 'Claude Code'), h('div', { class: 'v' }, h('pre', { class: 'snippet' }, `claude mcp add --transport http vitals ${mcpURL} \\\n  --header "Authorization: Bearer <api token>"`)),
        h('div', { class: 'k' }, 'stdio clients'), h('div', { class: 'v' }, h('pre', { class: 'snippet' }, `{\n  "mcpServers": {\n    "vitals": {\n      "command": "vitals",\n      "args": ["mcp", "-url", "${mcpURL}"],\n      "env": { "VITALS_TOKEN": "<api token>" }\n    }\n  }\n}`)))));
}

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

// ---------------- push notifications ----------------

const b64Bytes = s => {
  s = s.replace(/-/g, '+').replace(/_/g, '/');
  return Uint8Array.from(atob(s + '='.repeat((4 - s.length % 4) % 4)), c => c.charCodeAt(0));
};
const sameKey = (a, b) => {
  if (!a || !b) return false;
  const x = new Uint8Array(a);
  return x.length === b.length && x.every((v, i) => v === b[i]);
};
const PUSH_ALERTS = [['all', 'All alerts'], ['critical', 'Critical only'], ['off', 'Paused']];
const withTimeout = (p, ms) => Promise.race([p, new Promise((_, rej) => setTimeout(() => rej(new Error('timed out')), ms))]);

async function pushSettings(el) {
  const here = h('div', { class: 'card panel mb' });
  const listBox = h('div', { class: 'card mb' });
  const allBox = h('label', { class: 'check' });
  el.append(
    h('div', { class: 'muted mb' }, 'Alerts on your phone and computer, sent by this agent through the browser\'s own push service. No app store app or cloud account is involved; each person chooses what reaches their devices.'),
    here, h('div', { class: 'row mb' }, h('h3', { style: { margin: 0 } }, 'Devices'), h('span', { class: 'grow' }), allBox), listBox);
  let st, showAll = false;
  const secure = window.isSecureContext;
  const supported = 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  const standalone = matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
  let reg = null, sub = null;

  async function load() {
    try { st = await api('push' + (showAll ? '?all=1' : '')); } catch (e) { here.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
    if (!st.available) { here.replaceChildren(h('div', { class: 'empty' }, 'Push notifications are not available on this agent.')); return; }
    if (supported && secure && !reg) {
      try {
        reg = (await navigator.serviceWorker.getRegistration()) || (await navigator.serviceWorker.register('sw.js'));
        reg = await withTimeout(navigator.serviceWorker.ready, 5000);
      } catch (e) { reg = null; }
    }
    sub = null;
    if (reg) { try { sub = await reg.pushManager.getSubscription(); } catch (e) {} }
    drawHere();
    drawList();
  }

  const thisDevice = () => sub && st.devices.find(d => d.endpoint === sub.endpoint && d.user === S.me.user);

  function drawHere() {
    const key = b64Bytes(st.public_key);
    const note = (text, cls) => h('div', { class: 'notice' + (cls ? ' ' + cls : '') }, text);
    let body;
    if (!secure) {
      body = note('Push notifications need HTTPS. Open the dashboard over https:// (set web.tls_cert and web.tls_key, or put it behind a reverse proxy with TLS). http://localhost also works, for trying it out.');
    } else if (!supported && ios && !standalone) {
      body = note('On iPhone and iPad (iOS 16.4 or later): tap Share, then "Add to Home Screen", open Vitals from the Home Screen and come back to this page.');
    } else if (!supported) {
      body = note('This browser does not support push notifications.');
    } else if (Notification.permission === 'denied') {
      body = note('Notifications are blocked for this site. Allow them in the browser\'s site settings, then reload this page.', 'err');
    } else if (!reg) {
      body = note('The service worker could not start, so push notifications cannot be received here.', 'err');
    } else {
      const dev = thisDevice();
      if (dev && sameKey(sub.options.applicationServerKey, key)) {
        body = h('div', { class: 'row push-row push-state' }, icon('check'), h('span', { class: 'push-text' }, 'Notifications are on for this device (', h('b', null, dev.name), ').'),
          h('button', { class: 'btn', onclick: () => test(dev) }, 'Send test'),
          h('button', { class: 'btn ghost danger', onclick: () => disable(dev) }, 'Turn off here'));
      } else {
        body = h('div', { class: 'row push-row' }, h('span', { class: 'push-text' }, 'Get alerts on this device, even when the dashboard is closed.'),
          h('button', { class: 'btn primary', onclick: enable }, icon('alerts'), 'Enable on this device'));
      }
    }
    here.replaceChildren(h('h2', null, 'This device'), body,
      h('div', { class: 'faint mt' }, ios ? 'Tip: keep Vitals on your Home Screen; iOS delivers notifications to Home Screen apps only.'
        : 'Tip: install the dashboard as an app (Install in the browser\'s menu, or Add to Home Screen on Android) to get its own icon and window.'));
  }

  async function enable() {
    try {
      const key = b64Bytes(st.public_key);
      if ((await Notification.requestPermission()) !== 'granted') { toast('Notifications were not allowed', true); drawHere(); return; }
      if (sub && !sameKey(sub.options.applicationServerKey, key)) { await sub.unsubscribe(); sub = null; }
      if (!sub) sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
      await api('push/devices', { method: 'POST', body: sub.toJSON() });
      toast('Push notifications are on for this device');
    } catch (e) { toast(e.message, true); }
    load();
  }

  async function disable(dev) {
    try {
      await api('push/devices/' + dev.id, { method: 'DELETE' });
      if (sub && sub.endpoint === dev.endpoint) { await sub.unsubscribe(); sub = null; }
      toast('Push notifications are off for this device');
    } catch (e) { toast(e.message, true); }
    load();
  }

  async function test(dev) {
    try { await api(`push/devices/${dev.id}/test`, { method: 'POST', body: {} }); toast('Test notification sent to ' + dev.name); }
    catch (e) { toast(e.message, true); }
    load();
  }

  async function save(dev, change) {
    try { await api('push/devices', { method: 'POST', body: { id: dev.id, ...change } }); } catch (e) { toast(e.message, true); }
    load();
  }

  function edit(dev) {
    const name = h('input', { type: 'text', value: dev.name });
    const alerts = h('select', null, PUSH_ALERTS.map(([v, l]) => h('option', { value: v, selected: v === dev.alerts }, l)));
    const hosts = h('input', { type: 'text', value: dev.hosts || '', placeholder: '*' });
    modal('Edit ' + dev.name, h('div', { class: 'form-grid' },
      h('label', { class: 'field' }, 'Name', name),
      h('label', { class: 'field' }, 'Send', alerts, h('span', { class: 'hint' }, 'Critical only: critical alerts and their recoveries')),
      h('label', { class: 'field' }, 'Nodes', hosts, h('span', { class: 'hint' }, 'hostname patterns, e.g. db* !db-test'))),
    [{ label: 'Cancel', value: null }, { label: 'Save', cls: 'primary', action: async () => { await save(dev, { name: name.value, alerts: alerts.value, hosts: hosts.value }); return true; } }]);
  }

  function drawList() {
    if (can(ADMIN)) {
      allBox.replaceChildren(h('input', { type: 'checkbox', checked: showAll, onchange: e => { showAll = e.target.checked; load(); } }), 'Everyone\'s devices');
    }
    const mine = thisDevice();
    listBox.replaceChildren(table(['Device', 'Send', 'Nodes', 'Last delivered', ''], st.devices.map(d => h('tr', null,
      h('td', null, h('b', null, d.name), mine && mine.id === d.id ? h('span', { class: 'pill', style: { marginLeft: '6px' } }, 'this device') : null,
        h('div', { class: 'faint' }, (showAll ? d.user + ' · ' : '') + d.service),
        d.last_error ? h('div', { style: { color: 'var(--critical-text)' } }, d.last_error) : null),
      h('td', null, h('select', { onchange: e => save(d, { alerts: e.target.value }) }, PUSH_ALERTS.map(([v, l]) => h('option', { value: v, selected: v === d.alerts }, l)))),
      h('td', { class: 'mono' }, d.hosts || 'all'),
      h('td', { class: 'nowrap' }, fmtAgo(d.last_sent)),
      h('td', { class: 'nowrap' },
        h('button', { class: 'btn sm ghost', onclick: () => test(d) }, 'Send test'),
        h('button', { class: 'btn sm ghost', title: 'Edit', onclick: () => edit(d) }, icon('edit')),
        h('button', { class: 'btn sm ghost danger', title: 'Remove', onclick: async () => { if (await confirmDialog('Remove ' + d.name + '?', 'This device stops receiving alerts.', 'Remove')) disable(d); } }, icon('trash'))))),
    h('div', null, h('b', null, 'No devices yet'), h('div', null, 'Enable notifications above on each phone or computer that should receive alerts.'))));
  }

  load();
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

// ---------------- plugins ----------------

const JOB_STATES = {
  running: ['st-clear', 'running'], failed: ['st-critical', 'failed'], accepted: ['st-warning', 'starting'],
  incomplete: ['st-warning', 'incomplete'], disabled: ['', 'disabled'], orphan: ['', 'plugin stopped'],
};

function jobPill(st) {
  const [cls, label] = JOB_STATES[st] || ['', st || 'unknown'];
  return h('span', { class: 'pill ' + cls }, label);
}

function pluginPill(p) {
  const cls = { running: 'st-clear', restarting: 'st-warning', starting: 'st-warning' }[p.state] || '';
  return h('span', { class: 'pill ' + cls, title: p.reason || '' }, p.state);
}

async function plugins(el) {
  const admin = can(ADMIN);
  const top = h('div', { class: 'card panel mb' });
  const jobsBox = h('div', { class: 'card panel' });
  el.append(top, jobsBox);
  let data;
  const filter = h('input', { type: 'search', placeholder: 'Filter jobs…', style: { width: '240px' } });
  const stateSel = h('select', null, [['', 'any status'], ['running', 'running'], ['failed', 'failed'], ['accepted', 'starting'], ['disabled', 'disabled'], ['incomplete', 'incomplete']]
    .map(([v, l]) => h('option', { value: v }, l)));
  const tplChk = h('input', { type: 'checkbox' });
  const jobsTable = h('div');

  async function load() {
    try { data = await api('plugins'); } catch (e) { top.replaceChildren(h('div', { class: 'empty' }, e.message)); return; }
    drawPlugins();
    drawJobs();
  }

  async function runCmd(id, cmd) {
    try {
      const r = await api('plugins/config?' + new URLSearchParams({ id, cmd }), { method: 'POST' });
      const msg = r.body && typeof r.body === 'object' ? (r.body.error_message || r.body.errorMessage || r.body.message) : '';
      if (r.status >= 300) toast(`${cmd} failed: ${msg || 'HTTP ' + r.status}`, true);
      else toast(`${cmd}: ${msg || (r.status === 202 ? 'accepted, starting' : 'done')}`);
      return r;
    } catch (e) { toast(e.message, true); return null; }
  }

  async function rawCmd(id, cmd, opts = {}) {
    const q = { id, cmd };
    if (opts.name) q.name = opts.name;
    return api('plugins/config?' + new URLSearchParams(q), { method: 'POST', body: opts.payload });
  }
  const bodyMsg = r => r && r.body && typeof r.body === 'object' ? (r.body.error_message || r.body.errorMessage || r.body.message || '') : (typeof r?.body === 'string' ? r.body.slice(0, 300) : '');

  // jobEditor adds a job to a module (template) or edits a job, with the
  // form the plugin's JSON schema describes.
  async function jobEditor(ent, mode) {
    const has = c => (ent.commands || []).includes(c);
    let schemaRes, current;
    try {
      [schemaRes, current] = await Promise.all([
        has('schema') ? rawCmd(ent.id, 'schema') : null,
        mode === 'edit' && has('get') ? rawCmd(ent.id, 'get') : null]);
    } catch (e) { toast(e.message, true); return; }
    const sb = schemaRes && schemaRes.status < 300 && typeof schemaRes.body === 'object' ? schemaRes.body : null;
    const js = sb && (sb.jsonSchema || (sb.type || sb.properties ? sb : null));
    const ui = (sb && sb.uiSchema) || {};
    const value = current && current.status < 300 && typeof current.body === 'object' ? current.body : undefined;
    let form, raw;
    if (js) form = jsonForm(js, ui, value);
    else raw = h('textarea', { rows: 16, class: 'mono', style: { width: '100%' } }, JSON.stringify(value || {}, null, 2));
    const nameIn = h('input', { type: 'text', placeholder: 'e.g. local, web1, db-primary', pattern: '[A-Za-z0-9._-]+', oninput: () => nameIn.classList.remove('invalid') });
    const out = h('div');
    const payload = () => {
      if (form) {
        const errs = form.validate();
        if (errs.length) { out.replaceChildren(); toast(`Please fix ${errs.length} field${errs.length > 1 ? 's' : ''}: ${errs[0]}`, true); return null; }
        return form.value();
      }
      try { return JSON.parse(raw.value || '{}'); } catch (e) { toast('The configuration is not valid JSON: ' + e.message, true); return null; }
    };
    const name = () => {
      const n = nameIn.value.trim();
      if (mode === 'add' && !/^[A-Za-z0-9._-]+$/.test(n)) { nameIn.classList.add('invalid'); toast('Give the job a name: letters, digits, ".", "-" and "_"', true); return null; }
      return n;
    };
    const module = ent.id.split(':').slice(mode === 'add' ? -1 : -2, mode === 'add' ? undefined : -1)[0];
    const title = mode === 'add' ? `Add a ${module} job` : `Edit ${ent.id.split(':').slice(-1)[0]} (${module})`;
    const body = h('div', null,
      mode === 'add' ? h('label', { class: 'field mb' }, 'Job name', nameIn, h('span', { class: 'hint' }, `The job's id will be ${ent.id}:<name>.`)) : '',
      ent.source_type && mode === 'edit' && ent.source_type !== 'dyncfg' ? h('p', { class: 'muted', style: { marginTop: 0 } },
        `This job comes from ${ent.source_type === 'stock' ? 'the plugin\'s stock configuration' : 'a configuration file'}${ent.source ? ' (' + ent.source.replace(/^.*?file=/, '') + ')' : ''}. `,
        'Saving here overrides it; Vitals keeps your version and gives it back to the plugin when it restarts.') : '',
      form ? form.el : h('div', null, h('p', { class: 'muted' }, 'The plugin offers no form for this configuration; edit it as JSON.'), raw),
      out);
    const buttons = [{ label: 'Cancel', value: null }];
    if (has('userconfig')) buttons.push({ label: 'Show as YAML', action: async () => {
      const p = payload(); if (!p) return false;
      try {
        const r = await rawCmd(ent.id, 'userconfig', { payload: p, name: mode === 'add' ? (nameIn.value.trim() || 'test') : '' });
        out.replaceChildren(r.status < 300 ? h('div', null, h('div', { class: 'faint mt' }, 'The same configuration in the plugin\'s file format:'), h('pre', { class: 'snippet' }, typeof r.body === 'string' ? r.body : JSON.stringify(r.body, null, 2)))
          : h('div', { class: 'jf-err' }, bodyMsg(r) || 'HTTP ' + r.status));
      } catch (e) { toast(e.message, true); }
      return false;
    } });
    if (has('test')) buttons.push({ label: 'Test', action: async () => {
      const p = payload(); if (!p) return false;
      out.replaceChildren(h('div', { class: 'faint mt' }, 'Testing…'));
      try {
        const r = await rawCmd(ent.id, 'test', { payload: p, name: mode === 'add' ? (nameIn.value.trim() || '') : '' });
        out.replaceChildren(h('div', { class: 'mt pill ' + (r.status < 300 ? 'st-clear' : 'st-critical') }, r.status < 300 ? 'Test passed: the collector can reach the source.' : 'Test failed: ' + (bodyMsg(r) || 'HTTP ' + r.status)));
      } catch (e) { out.replaceChildren(h('div', { class: 'mt pill st-critical' }, e.message)); }
      return false;
    } });
    buttons.push({ label: mode === 'add' ? 'Add job' : 'Save', cls: 'primary', action: async () => {
      const n = name(); if (n === null) return false;
      const p = payload(); if (!p) return false;
      try {
        const r = await rawCmd(ent.id, mode === 'add' ? 'add' : 'update', { payload: p, name: mode === 'add' ? n : '' });
        if (r.status >= 300) { out.replaceChildren(h('div', { class: 'mt pill st-critical' }, (bodyMsg(r) || 'HTTP ' + r.status))); return false; }
        toast(mode === 'add' ? `Added ${module} job ${n}` : 'Saved; the job restarts with the new configuration');
        setTimeout(load, 1200);
        return true;
      } catch (e) { toast(e.message, true); return false; }
    } });
    modal(title, body, buttons, { wide: true, sticky: true });
  }

  // pickModule asks which module (template) a new job is for.
  function pickModule() {
    const tpls = (data.jobs || []).filter(j => j.type === 'template' && (j.commands || []).includes('add'));
    if (!tpls.length) { toast('No plugin offers modules that jobs can be added to', true); return; }
    const q = h('input', { type: 'search', placeholder: 'Find a module: nginx, mysql, redis…', style: { width: '100%' } });
    const list = h('div', { class: 'jf-picker' });
    const ref = {};
    const close = () => ref.close && ref.close(null);
    const draw = () => {
      const f = q.value.trim().toLowerCase();
      list.replaceChildren(...tpls.filter(t => !f || t.id.toLowerCase().includes(f)).map(t => h('button', { class: 'jf-pick', onclick: () => { close(); jobEditor(t, 'add'); } },
        h('b', null, t.id.split(':').slice(-1)[0]), h('span', { class: 'faint' }, t.plugin + '.plugin'))));
    };
    q.oninput = draw;
    draw();
    return modal('Add a collector job', h('div', null, h('p', { class: 'muted', style: { marginTop: 0 } }, 'Choose what to monitor. The next step asks for its settings, with a test before saving.'), q, list), [{ label: 'Cancel', value: null }], { ref });
  }

  function showLog(p) {
    modal(`${p.name}.plugin · recent log`, h('div', null,
      h('div', { class: 'kv mb' }, ['Path', h('code', null, p.path), 'Config directory', h('code', null, p.config_dir), 'Command', h('code', null, `${p.path} ${p.update_every}${p.command_options ? ' ' + p.command_options : ''}`),
        'Functions', (p.functions || []).join(', ') || '–'].map((x, i) => h('div', { class: i % 2 ? 'v' : 'k' }, x))),
      (p.log || []).length ? h('pre', { class: 'snippet', style: { maxHeight: '50vh', whiteSpace: 'pre-wrap' } }, p.log.join('\n')) : h('div', { class: 'muted' }, 'The plugin has not logged anything.')),
      null, { wide: true });
  }

  function drawPlugins() {
    const list = data.plugins || [];
    const now = Date.now() / 1000;
    const head = h('div', { class: 'row mb' }, h('h2', { style: { margin: 0 } }, 'External plugins'), h('span', { class: 'grow' }),
      h('button', { class: 'btn sm', onclick: load }, icon('refresh'), 'Refresh'));
    const intro = h('p', { class: 'muted', style: { marginTop: 0 } },
      'Vitals runs collectors written for the Netdata plugin protocol (go.d, python.d, charts.d, ebpf and others) and any custom *.plugin program. ',
      'They read their usual configuration files, for example go.d jobs in ', h('code', null, (list.find(p => p.netdata) || {}).config_dir ? (list.find(p => p.netdata).config_dir + '/go.d/') : '/etc/netdata/go.d/'), '.');
    if (!data.enabled) { top.replaceChildren(head, h('div', { class: 'empty' }, 'External plugins are turned off in the configuration (plugins.enabled: false).')); return; }
    if (!list.length) {
      top.replaceChildren(head, intro, h('div', { class: 'empty' }, h('b', null, 'No plugins found'),
        h('span', null, 'Install Netdata’s plugins with ', h('code', null, 'sudo packaging/netdata-plugins.sh'),
          ' (all of them), or pick some, e.g. ', h('code', null, '--only go.d,python.d'), '; ', h('code', null, '--list'),
          ' shows what each collects. Or put an executable *.plugin program into /etc/vitals/plugins.d.')));
      return;
    }
    top.replaceChildren(head, intro, table(['Plugin', 'State', 'Charts', 'Jobs', 'Functions', 'Up', 'Every', ''], list.map(p => h('tr', null,
      h('td', null, h('b', null, p.name), h('div', { class: 'faint mono', style: { fontSize: '11px' } }, p.path)),
      h('td', null, pluginPill(p), p.state !== 'running' && p.reason ? h('div', { class: 'faint', style: { fontSize: '11.5px', maxWidth: '340px' } }, p.reason) : null),
      h('td', { class: 'num' }, p.state === 'running' ? fmtNum(p.charts) + (p.virtual_nodes ? ` · ${p.virtual_nodes} node${p.virtual_nodes > 1 ? 's' : ''}` : '') : '–'),
      h('td', { class: 'num' }, p.jobs ? h('span', null, `${p.jobs_running} of ${p.jobs} running`, p.jobs_failed ? h('span', { class: 'pill st-critical', style: { marginLeft: '6px' } }, p.jobs_failed + ' failed') : null) : '–'),
      h('td', { class: 'num', title: (p.functions || []).join(', ') }, (p.functions || []).length || '–'),
      h('td', null, p.state === 'running' && p.started ? fmtDuration(now - p.started) : '–'),
      h('td', null, p.update_every + 's'),
      h('td', { style: { whiteSpace: 'nowrap', textAlign: 'right' } },
        h('button', { class: 'btn sm', onclick: () => showLog(p) }, 'Details'), ' ',
        admin && p.enabled ? h('button', { class: 'btn sm', onclick: async () => {
          try { await api(`plugins/${encodeURIComponent(p.name)}/restart`, { method: 'POST' }); toast(`Restarting ${p.name}`); setTimeout(load, 2500); } catch (e) { toast(e.message, true); }
        } }, p.state === 'disabled' ? 'Start' : 'Restart') : null)))));
  }

  function drawJobs() {
    const all = data.jobs || [];
    const q = filter.value.trim().toLowerCase();
    const rows = all.filter(j => (tplChk.checked || j.type !== 'template') && (!stateSel.value || j.status === stateSel.value) &&
      (!q || (j.id + ' ' + j.source + ' ' + j.status).toLowerCase().includes(q)));
    const short = id => id.split(':').slice(-1)[0];
    const module = j => { const parts = j.id.split(':'); return j.type === 'template' ? parts[parts.length - 1] : parts[parts.length - 2] || j.plugin; };
    jobsBox.replaceChildren(
      h('div', { class: 'row mb' }, h('h2', { style: { margin: 0 } }, 'Collector jobs'), h('span', { class: 'faint' }, `${all.filter(j => j.type === 'job').length} jobs`),
        h('span', { class: 'grow' }), filter, stateSel, h('label', { class: 'check' }, tplChk, 'Show modules'),
        admin && all.some(j => j.type === 'template' && (j.commands || []).includes('add')) ? h('button', { class: 'btn primary sm', onclick: pickModule }, icon('plus'), 'Add job') : null),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Jobs that plugins announce through dynamic configuration (go.d, ipmi, scripts.d and others). ',
        'Every job is enabled when its plugin announces it, as Netdata does; disabling one here is remembered across restarts. Disabling a module disables all of its jobs.'),
      all.length ? (rows.length ? table(['Job', 'Module', 'Status', 'Source', ''], rows.map(j => h('tr', null,
        h('td', null, h('b', null, j.type === 'template' ? module(j) + ' (module)' : short(j.id)), h('div', { class: 'faint mono', style: { fontSize: '11px' } }, j.id)),
        h('td', null, module(j), h('div', { class: 'faint', style: { fontSize: '11.5px' } }, j.plugin + '.plugin')),
        h('td', null, jobPill(j.enabled === false && j.status !== 'orphan' ? 'disabled' : j.status), j.message ? h('div', { class: 'faint', style: { fontSize: '11.5px', maxWidth: '300px' } }, j.message) : null),
        h('td', { class: 'wide muted', title: j.source }, [j.source_type, j.source].filter(Boolean).join(' · ')),
        h('td', { style: { whiteSpace: 'nowrap', textAlign: 'right' } }, admin && j.status !== 'orphan' ? [
          j.type === 'template' && (j.commands || []).includes('add') ? h('button', { class: 'btn sm', onclick: () => jobEditor(j, 'add') }, icon('plus'), 'Add job') : null, ' ',
          j.type !== 'template' && (j.commands || []).includes('update') ? h('button', { class: 'btn sm', onclick: () => jobEditor(j, 'edit') }, icon('edit'), 'Edit') : null, ' ',
          j.type !== 'template' && !(j.commands || []).includes('update') && (j.commands || []).includes('get') ? h('button', { class: 'btn sm', onclick: async () => {
            const r = await runCmd(j.id, 'get');
            if (r && r.status < 300) modal('Configuration · ' + j.id, h('pre', { class: 'snippet', style: { maxHeight: '60vh' } }, typeof r.body === 'string' ? r.body : JSON.stringify(r.body, null, 2)), null, { wide: true });
          } }, 'Config') : null, ' ',
          (j.commands || []).includes('restart') && j.enabled !== false ? h('button', { class: 'btn sm', onclick: async () => { await runCmd(j.id, 'restart'); setTimeout(load, 1500); } }, 'Restart') : null, ' ',
          h('button', { class: 'btn sm', onclick: async () => { await runCmd(j.id, j.enabled === false ? 'enable' : 'disable'); setTimeout(load, 800); } }, j.enabled === false ? 'Enable' : 'Disable'), ' ',
          (j.commands || []).includes('remove') ? h('button', { class: 'btn sm ghost', title: 'Remove this job', onclick: async () => {
            if (!await confirmDialog('Remove job', `Remove ${j.id}? Its configuration is deleted.`, 'Remove')) return;
            await runCmd(j.id, 'remove'); setTimeout(load, 800);
          } }, icon('trash')) : null,
        ] : null)))) : h('div', { class: 'empty' }, 'No jobs match the filter.'))
        : h('div', { class: 'empty' }, 'No plugin has announced configurable jobs.'));
  }

  filter.oninput = debounce(drawJobs, 150);
  stateSel.onchange = drawJobs;
  tplChk.onchange = drawJobs;
  top.append(h('div', { class: 'empty' }, 'Loading…'));
  load();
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
      ...((stream && (stream.destinations || []).length > 1) ? [['Parents', h('div', null, stream.destinations.map((d, i) => h('div', null,
        h('span', { class: 'mono' }, `${i + 1}. ${d.url}`), ' ', h('span', { class: 'muted' }, i === stream.current ? d.state : (d.state === 'failed' ? 'failed' + (d.error ? ': ' + d.error : '') : 'standby')))))]] : []),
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
      (info.plugins || []).length ? h('div', { class: 'mt muted' }, `External plugins: ${info.plugins.filter(p => p.state === 'running').length} running of ${info.plugins.length} found. `,
        can(MANAGER) ? h('a', { href: '#/settings/plugins' }, 'Manage plugins') : null) : null,
      (info.exporters || []).length ? h('div', { class: 'mt' }, h('h3', null, 'Exporters'),
        table(['Name', 'Type', 'Destination', 'Samples sent', 'Buffered', 'Dropped', 'Last sent', 'Last error'], info.exporters.map(x => h('tr', null,
          h('td', null, x.name), h('td', null, x.type), h('td', { class: 'mono' }, x.destination), h('td', { class: 'num' }, fmtNum(x.samples_sent)),
          h('td', { class: 'num' }, fmtNum(x.samples_buffered || 0)), h('td', { class: 'num' }, fmtNum(x.samples_lost || 0)),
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
    h('div', { style: { display: 'grid', gridTemplateColumns: 'minmax(0, 1fr)', gap: '10px' } }, h('label', { class: 'field' }, 'Current password', old), h('label', { class: 'field' }, 'New password', nw), h('label', { class: 'field' }, 'Repeat new password', nw2), msg,
      h('div', null, h('button', { class: 'btn primary', onclick: async () => {
        if (nw.value !== nw2.value) { msg.replaceChildren(h('div', { class: 'notice err' }, 'The new passwords differ.')); return; }
        try { await api('auth/password', { method: 'POST', body: { old: old.value, new: nw.value } }); msg.replaceChildren(h('div', { class: 'notice' }, 'Password changed.')); old.value = nw.value = nw2.value = ''; }
        catch (e) { msg.replaceChildren(h('div', { class: 'notice err' }, e.message)); }
      } }, 'Change password')))));
}
