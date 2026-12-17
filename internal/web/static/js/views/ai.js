// AI assistant: troubleshooting chat, reports and report schedules.

import { h, api, icon, fmtTime, fmtAgo, fmtNum, fmtSpan, toast, confirmDialog, modal, downloadText } from '../util.js';
import { S, can, MANAGER, ADMIN, nodeName } from '../state.js';
import { renderMarkdown } from '../md.js';

// ---------------- entry points from other views ----------------

// askAI opens the assistant and sends a question with dashboard context:
// { message, node, alert, chart, after, before }.
export function askAI(req) {
  S.aiPending = req;
  if (location.hash === '#/ai/new') window.dispatchEvent(new HashChangeEvent('hashchange'));
  else location.hash = '#/ai/new';
}

// askButton is the "Ask AI" button other views add.
export function askButton(make, label = 'Ask AI', cls = 'btn sm') {
  return h('button', { class: cls, title: 'Ask the AI assistant', onclick: e => { e.stopPropagation(); askAI(make()); } }, icon('ai'), label);
}

// ---------------- streaming ----------------

const SHARED = '@scheduled';

// The answer being streamed, kept outside the view so it survives navigation.
const live = { id: null, events: [], ctrl: null, subs: new Set(), done: true };

function publish(ev) {
  live.events.push(ev);
  for (const fn of live.subs) fn(ev);
}

async function stream(path, body, onStart) {
  live.id = null;
  live.events = [];
  live.done = false;
  live.ctrl = new AbortController();
  let res;
  try {
    res = await fetch('api/v1/' + path, { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal: live.ctrl.signal });
  } catch (e) {
    live.done = true;
    publish({ type: 'error', text: e.name === 'AbortError' ? 'Stopped.' : 'Cannot reach the agent: ' + e.message });
    return;
  }
  if (!res.ok || !(res.headers.get('Content-Type') || '').startsWith('text/event-stream')) {
    let msg = res.statusText;
    try { msg = (await res.json()).error || msg; } catch (e) { }
    live.done = true;
    publish({ type: 'error', text: msg });
    return;
  }
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let buf = '';
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let i;
      while ((i = buf.indexOf('\n\n')) >= 0) {
        const chunk = buf.slice(0, i);
        buf = buf.slice(i + 2);
        for (const line of chunk.split('\n')) {
          if (!line.startsWith('data:')) continue;
          let ev;
          try { ev = JSON.parse(line.slice(5)); } catch (e) { continue; }
          if (ev.type === 'start' && ev.conversation) { live.id = ev.conversation.id; onStart && onStart(ev.conversation); }
          if (ev.type === 'done' || ev.type === 'error') live.done = true;
          publish(ev);
        }
      }
    }
  } catch (e) {
    if (!live.done) { live.done = true; publish({ type: 'error', text: e.name === 'AbortError' ? 'Stopped.' : 'The connection was lost: ' + e.message }); }
  }
  if (!live.done) { live.done = true; publish({ type: 'error', text: 'The answer ended unexpectedly.' }); }
}

function stop() { if (live.ctrl) live.ctrl.abort(); }

// One answer at a time per browser tab.
function idle() {
  if (live.done) return true;
  toast('Another answer is still being written — wait for it to finish or stop it first.', true);
  return false;
}

// ---------------- turn rendering ----------------

const TOOL_LABEL = {
  list_nodes: 'Listed nodes', search_metrics: 'Searched metrics', query_metric: 'Read metric', get_alerts: 'Checked alerts',
  get_alert_history: 'Read alert history', get_alert_definition: 'Read alert definition', find_anomalies: 'Ranked anomalies',
  correlate_metrics: 'Correlated metrics', list_functions: 'Listed functions', run_function: 'Ran function',
};

function relTime(v) {
  if (typeof v !== 'number') return String(v);
  if (v <= 0) return v === 0 ? 'now' : '-' + fmtSpan(-v);
  return fmtTime(v, true);
}

function argSummary(input) {
  if (!input || typeof input !== 'object') return '';
  const parts = [];
  for (const [k, v] of Object.entries(input)) {
    if (v == null || v === '') continue;
    let s;
    if (k === 'after' || k === 'before' || k.startsWith('baseline')) s = k + ' ' + relTime(v);
    else if (Array.isArray(v)) s = v.join(', ');
    else if (typeof v === 'object') s = Object.entries(v).map(([a, b]) => a + '=' + b).join(' ');
    else s = String(v);
    parts.push(s);
  }
  const out = parts.join(' · ');
  return out.length > 140 ? out.slice(0, 137) + '…' : out;
}

class TurnView {
  constructor(opts = {}) {
    this.text = '';
    this.thinking = '';
    this.steps = new Map();
    this.thinkBody = h('div', { class: 'ai-think-body' });
    this.thinkEl = h('details', { class: 'ai-think hidden' }, h('summary', null, icon('ai'), h('span', null, 'Thinking')), this.thinkBody);
    this.stepList = h('div', { class: 'ai-steps-list' });
    this.stepSum = h('span');
    this.stepsEl = h('details', { class: 'ai-steps hidden' }, h('summary', null, icon('search'), this.stepSum), this.stepList);
    this.textEl = h('div', { class: 'md ai-answer' });
    this.noticeEl = h('div', { class: 'notice warn hidden' });
    this.errEl = h('div', { class: 'notice err hidden' });
    this.footEl = h('div', { class: 'ai-foot' });
    this.busyEl = h('div', { class: 'ai-busy hidden' }, h('span', { class: 'ai-dots' }, h('i'), h('i'), h('i')), h('span', null, 'Working…'));
    this.el = h('div', { class: 'ai-msg assistant' }, h('div', { class: 'ai-avatar' }, icon('ai')),
      h('div', { class: 'ai-body' }, this.thinkEl, this.stepsEl, this.textEl, this.busyEl, this.noticeEl, this.errEl, this.footEl));
    this.raf = 0;
    this.report = !!opts.report;
  }
  busy(on, label) {
    this.busyEl.classList.toggle('hidden', !on);
    if (label) this.busyEl.lastChild.textContent = label;
  }
  renderText() {
    this.raf = 0;
    let t = this.text;
    if (this.report) {
      // a report starts at its heading; narration between tool calls goes before it
      const j = t.indexOf('\n# ');
      if (j >= 0 && !t.startsWith('# ')) t = t.slice(j + 1);
    }
    this.textEl.replaceChildren(renderMarkdown(t));
  }
  scheduleText() { if (!this.raf) this.raf = requestAnimationFrame(() => this.renderText()); }
  stepRow(id, tool, input) {
    let st = this.steps.get(id);
    if (!st) {
      st = { state: h('span', { class: 'ai-step-st run' }), label: h('b'), args: h('span', { class: 'faint mono' }), result: h('span', { class: 'ai-step-res' }) };
      st.el = h('div', { class: 'ai-step' }, st.state, st.label, st.args, st.result);
      this.steps.set(id, st);
      this.stepList.append(st.el);
      this.stepsEl.classList.remove('hidden');
    }
    if (tool) st.label.textContent = TOOL_LABEL[tool] || tool;
    if (input !== undefined) {
      st.args.textContent = argSummary(input);
      st.args.title = JSON.stringify(input, null, 1);
    }
    this.updateStepSum();
    return st;
  }
  updateStepSum() {
    const n = this.steps.size;
    const running = [...this.steps.values()].filter(s => s.state.classList.contains('run')).length;
    this.stepSum.textContent = running ? `Investigating — ${n} step${n === 1 ? '' : 's'}` : `Investigated with ${n} tool call${n === 1 ? '' : 's'}`;
  }
  apply(ev) {
    switch (ev.type) {
      case 'thinking':
        this.thinking += ev.text;
        this.thinkEl.classList.remove('hidden');
        this.thinkBody.textContent = this.thinking;
        break;
      case 'text':
        this.text += ev.text;
        if (this.text.trim()) this.busy(false);
        this.scheduleText();
        break;
      case 'tool_pending':
        this.stepRow(ev.id, ev.tool);
        this.busy(true, 'Preparing ' + (TOOL_LABEL[ev.tool] || ev.tool).toLowerCase() + '…');
        break;
      case 'tool_start':
        this.stepRow(ev.id, ev.tool, ev.input);
        this.busy(true, 'Running ' + ev.tool + '…');
        break;
      case 'tool_end': {
        const st = this.stepRow(ev.id, ev.tool);
        st.state.className = 'ai-step-st ' + (ev.is_error ? 'err' : 'ok');
        st.result.textContent = ev.result || '';
        st.result.classList.toggle('err', !!ev.is_error);
        this.updateStepSum();
        this.busy(true, 'Thinking…');
        break;
      }
      case 'notice':
        this.noticeEl.textContent = ev.text;
        this.noticeEl.classList.remove('hidden');
        break;
      case 'error':
        this.errEl.textContent = ev.text;
        this.errEl.classList.remove('hidden');
        this.busy(false);
        break;
      case 'done':
        this.busy(false);
        break;
    }
  }
  finish(turn) {
    if (this.raf) { cancelAnimationFrame(this.raf); this.renderText(); }
    for (const st of this.steps.values()) if (st.state.classList.contains('run')) st.state.className = 'ai-step-st err';
    this.updateStepSum();
    this.busy(false);
    this.stepsEl.open = false;
    const parts = [];
    if (turn) {
      if (turn.model) parts.push(turn.model);
      if (turn.usage && (turn.usage.input || turn.usage.output)) parts.push(`${fmtNum(turn.usage.input)} in · ${fmtNum(turn.usage.output)} out tokens`);
      if (turn.time) parts.push(fmtTime(turn.time, true));
    }
    const copy = h('button', { class: 'btn sm ghost', title: 'Copy the answer as Markdown', onclick: () => { navigator.clipboard?.writeText(this.text.trim()); toast('Copied'); } }, 'Copy');
    this.footEl.replaceChildren(h('span', { class: 'faint' }, parts.join(' · ')), this.text.trim() ? copy : null);
  }
  static fromSaved(t, opts) {
    const v = new TurnView(opts);
    if (t.thinking) v.apply({ type: 'thinking', text: t.thinking });
    for (const s of t.steps || []) {
      v.apply({ type: 'tool_start', id: s.id, tool: s.tool, input: s.input });
      v.apply({ type: 'tool_end', id: s.id, tool: s.tool, result: s.summary, is_error: s.is_error });
    }
    v.text = t.text || '';
    if (t.notice) v.apply({ type: 'notice', text: t.notice });
    if (t.error) v.apply({ type: 'error', text: t.error });
    v.renderText();
    v.finish(t);
    return v;
  }
}

function userMsg(text, opts = {}) {
  if (opts.report) {
    return h('div', { class: 'ai-msg user' }, h('details', { class: 'ai-request' }, h('summary', null, 'Report request'), h('div', { class: 'ai-user-text' }, text)));
  }
  return h('div', { class: 'ai-msg user' }, h('div', { class: 'ai-user-text' }, text));
}

// ---------------- the view ----------------

const SUGGESTIONS = [
  'What needs my attention right now?',
  'Is anything behaving unusually in the last hour?',
  'Summarize the alerts of the last 24 hours and what caused them.',
  'Which processes use the most CPU and memory?',
  'Are any disks or filesystems running out of space?',
  'Check network errors, drops and TCP retransmits across all nodes.',
];

const WINDOWS = [[3600, 'Last hour'], [6 * 3600, 'Last 6 hours'], [86400, 'Last 24 hours'], [3 * 86400, 'Last 3 days'], [7 * 86400, 'Last 7 days'], [30 * 86400, 'Last 30 days']];
const MESSAGE_TYPES = new Set(['webhook', 'slack', 'mattermost', 'rocketchat', 'discord', 'teams', 'googlechat', 'telegram', 'ntfy', 'gotify', 'pushover', 'matrix', 'email', 'exec']);

export default function aiView(root, params) {
  let status = null;
  let convs = [];
  let mode = 'chat'; // chat | reports
  let cur = null; // open conversation
  let ctx = null; // context for the next question
  let unsub = null;
  let liveView = null;
  let destroyed = false;

  const tabs = h('div', { class: 'seg' });
  const sub = h('span', { class: 'sub' });
  const side = h('div', { class: 'ai-side card' });
  const mainEl = h('div', { class: 'ai-main' });
  root.append(h('div', { class: 'page-head' }, h('h1', null, 'AI assistant'), sub, h('span', { class: 'grow' }), tabs), h('div', { class: 'ai-layout' }, side, mainEl));

  const drawTabs = () => tabs.replaceChildren(
    h('button', { class: mode === 'chat' ? 'on' : '', onclick: () => { location.hash = '#/ai'; } }, 'Troubleshoot'),
    h('button', { class: mode === 'reports' ? 'on' : '', onclick: () => { location.hash = '#/ai/reports'; } }, 'Reports'));

  async function loadStatus() {
    try { status = await api('ai/status'); } catch (e) { status = { available: false, reason: e.message }; }
    sub.textContent = status.ready ? `${status.provider === 'anthropic' ? 'Claude' : 'OpenAI-compatible'} · ${status.model}` : '';
  }

  async function loadList() {
    try { convs = await api('ai/conversations') || []; } catch (e) { convs = []; }
    drawSide();
  }

  function drawSide() {
    const kind = mode === 'reports' ? 'report' : 'chat';
    const list = convs.filter(c => c.kind === kind);
    const newBtn = mode === 'reports'
      ? h('button', { class: 'btn primary', onclick: () => { location.hash = '#/ai/reports'; } }, icon('plus'), 'New report')
      : h('button', { class: 'btn primary', onclick: () => { location.hash = '#/ai/new'; } }, icon('plus'), 'New conversation');
    side.replaceChildren(h('div', { class: 'ai-side-head' }, newBtn),
      h('div', { class: 'ai-list' }, list.length ? list.map(c => h('a', { class: 'ai-item' + (cur && cur.id === c.id ? ' on' : ''), href: '#/ai/' + c.id },
        h('div', { class: 'ai-item-title' }, c.title || 'Untitled'),
        h('div', { class: 'ai-item-meta' }, c.user === SHARED ? h('span', { class: 'pill' }, 'scheduled') : null, fmtAgo(c.updated || c.created),
          live.id === c.id && !live.done ? h('span', { class: 'ai-dots sm' }, h('i'), h('i'), h('i')) : null)))
        : h('div', { class: 'empty' }, mode === 'reports' ? 'No reports yet.' : 'No conversations yet.')));
  }

  function notReady() {
    if (!status) return null;
    if (!status.available) return h('div', { class: 'notice err' }, status.reason || 'The AI assistant is not available.');
    if (!status.can_use) return h('div', { class: 'notice warn' }, `Your role cannot use the AI assistant (it requires ${status.min_role || 'viewer'} or higher).`);
    if (!status.ready) {
      return h('div', { class: 'notice warn' }, status.reason,
        can(ADMIN) ? h('div', { class: 'mt' }, h('a', { class: 'btn sm', href: '#/settings/ai' }, icon('settings'), 'Open AI settings')) : null);
    }
    return null;
  }

  function privacy() {
    if (!status || !status.ready) return '';
    const dest = status.provider === 'anthropic' ? "Anthropic's API" : 'your OpenAI-compatible model server';
    return `Questions and the monitoring data the assistant reads are sent to ${dest}. Its tools are read-only${status.functions ? '; it can run read-only functions (processes, connections, logs) with your permissions' : ''}.`;
  }

  // ---------- chat ----------

  function chatPanel(conv) {
    const isReport = conv && conv.kind === 'report';
    const thread = h('div', { class: 'ai-thread' });
    const input = h('textarea', { rows: 3, placeholder: isReport ? 'Ask a follow-up about this report…' : 'Ask about your infrastructure — e.g. "why is the database slow since 10:00?"' });
    const sendBtn = h('button', { class: 'btn primary', onclick: () => send() }, 'Send');
    const stopBtn = h('button', { class: 'btn hidden', onclick: stop }, icon('x'), 'Stop');
    const chips = h('div', { class: 'ai-chips' });
    const blocked = notReady();
    input.addEventListener('keydown', e => { if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(); } });
    const composer = h('div', { class: 'ai-composer no-print' }, chips, input,
      h('div', { class: 'row' }, h('span', { class: 'faint ai-privacy' }, privacy()), h('span', { class: 'grow' }), stopBtn, sendBtn));
    if (blocked) { input.disabled = true; sendBtn.disabled = true; }
    const drawChips = () => {
      const items = [];
      if (ctx) {
        if (ctx.node) items.push(['Node: ' + nodeName(ctx.node), 'node']);
        if (ctx.chart) items.push(['Chart: ' + ctx.chart, 'chart']);
        if (ctx.alert) items.push(['Alert: ' + (ctx.alertName || 'selected alert'), 'alert']);
        if (ctx.after) items.push(['Window: ' + fmtTime(ctx.after, true) + ' → ' + (ctx.before ? fmtTime(ctx.before, true) : 'now'), 'after']);
      }
      chips.replaceChildren(...items.map(([label, k]) => h('span', { class: 'pill ai-chip' }, label,
        h('button', { class: 'btn ghost', title: 'Remove', onclick: () => { delete ctx[k]; if (k === 'after') delete ctx.before; drawChips(); } }, icon('x')))));
    };
    drawChips();
    const setBusy = on => { stopBtn.classList.toggle('hidden', !on); sendBtn.disabled = on || !!blocked; };

    function empty() {
      return h('div', { class: 'ai-empty' },
        h('div', { class: 'ai-hero' }, icon('ai')),
        h('h2', null, 'What do you want to find out?'),
        h('p', { class: 'muted' }, 'The assistant investigates with the live data of every node — metrics, alerts, anomalies, correlations and functions — and explains what it finds.'),
        blocked || h('div', { class: 'ai-suggest' }, SUGGESTIONS.map(s => h('button', { class: 'btn', onclick: () => { input.value = s; send(); } }, s))));
    }

    if (conv) {
      let first = true;
      for (const t of conv.turns || []) {
        if (t.role === 'user') thread.append(userMsg(t.text, { report: isReport && first }));
        else thread.append(TurnView.fromSaved(t, { report: isReport && first }).el);
        if (t.role === 'assistant') first = false;
      }
    } else thread.append(empty());

    function attach(view) {
      liveView = view;
      if (unsub) unsub();
      const fn = ev => {
        view.apply(ev);
        if (ev.type === 'done' || ev.type === 'error') {
          view.finish(null);
          setBusy(false);
          if (unsub) { unsub(); unsub = null; }
          liveView = null;
          if (ev.conversation && !destroyed) {
            loadList();
            if (location.hash === '#/ai/new' || location.hash === '#/ai/' + ev.conversation.id) openConv(ev.conversation.id, true);
          }
        }
        if (nearBottom) thread.scrollTop = thread.scrollHeight;
      };
      live.subs.add(fn);
      unsub = () => live.subs.delete(fn);
      setBusy(true);
    }
    let nearBottom = true;
    thread.addEventListener('scroll', () => { nearBottom = thread.scrollHeight - thread.scrollTop - thread.clientHeight < 80; });

    // reattach to an answer still streaming for this conversation
    if (conv && live.id === conv.id && !live.done) {
      const v = new TurnView({ report: isReport && !(conv.turns || []).some(t => t.role === 'assistant') });
      v.busy(true);
      for (const ev of live.events) v.apply(ev);
      thread.append(v.el);
      attach(v);
    } else if (conv && conv.busy) {
      const v = new TurnView();
      v.busy(true, 'Still answering…');
      thread.append(v.el);
      setTimeout(() => { if (!destroyed && cur && cur.id === conv.id) openConv(conv.id, true); }, 3000);
    }

    async function send(text) {
      const msg = (text || input.value).trim();
      if (!msg || blocked || !idle()) return;
      input.value = '';
      thread.querySelector('.ai-empty')?.remove();
      thread.append(userMsg(msg));
      const v = new TurnView({ report: false });
      v.busy(true, 'Thinking…');
      thread.append(v.el);
      thread.scrollTop = thread.scrollHeight;
      nearBottom = true;
      const body = { message: msg };
      if (conv) body.conversation = conv.id;
      if (ctx) {
        for (const k of ['node', 'chart', 'alert', 'after', 'before']) if (ctx[k]) body[k] = ctx[k];
        ctx = null;
        drawChips();
      }
      const startedFrom = location.hash;
      stream('ai/chat', body, c => {
        // a new conversation (or a private copy of a shared report): give it
        // its own address without re-rendering
        if ((!conv || c.id !== conv.id) && !destroyed && location.hash === startedFrom) {
          cur = c;
          history.replaceState(null, '', '#/ai/' + c.id);
          convs.unshift(c);
          drawSide();
        }
      });
      attach(v);
    }

    return { el: h('div', { class: 'card ai-chat' + (isReport ? ' ai-chat-report' : '') }, thread, composer), send, input, thread };
  }

  async function openConv(id, refresh) {
    let conv;
    try { conv = await api('ai/conversations/' + encodeURIComponent(id)); } catch (e) {
      mainEl.replaceChildren(h('div', { class: 'card empty' }, h('b', null, 'Conversation not found'), e.message));
      return;
    }
    if (destroyed) return;
    cur = conv;
    ctx = null; // context chips are for starting a conversation
    const wantMode = conv.kind === 'report' ? 'reports' : 'chat';
    if (mode !== wantMode) { mode = wantMode; drawTabs(); }
    drawSide();
    if (conv.kind === 'report') return showReport(conv);
    const head = h('div', { class: 'ai-conv-head' }, h('b', { class: 'grow' }, conv.title),
      h('span', { class: 'faint' }, conv.usage && conv.usage.input ? `${fmtNum(conv.usage.input + conv.usage.output)} tokens` : ''),
      h('button', { class: 'btn sm ghost', title: 'Download as Markdown', onclick: () => downloadText(slug(conv.title) + '.md', transcript(conv), 'text/markdown') }, icon('csv')),
      h('button', { class: 'btn sm ghost danger', title: 'Delete', onclick: () => del(conv) }, icon('trash')));
    const p = chatPanel(conv);
    mainEl.replaceChildren(head, p.el);
    p.thread.scrollTop = p.thread.scrollHeight;
    if (!refresh) p.input.focus();
  }

  async function del(conv) {
    if (!(await confirmDialog('Delete "' + conv.title + '"?', 'The conversation is removed for good.'))) return;
    try { await api('ai/conversations/' + conv.id, { method: 'DELETE' }); } catch (e) { return toast(e.message, true); }
    cur = null;
    await loadList();
    location.hash = conv.kind === 'report' ? '#/ai/reports' : '#/ai';
  }

  function newChat() {
    cur = null;
    if (S.aiPending) {
      const p = S.aiPending;
      S.aiPending = null;
      ctx = { node: p.node, chart: p.chart, alert: p.alert, alertName: p.alertName, after: p.after, before: p.before };
      const panel = chatPanel(null);
      mainEl.replaceChildren(panel.el);
      drawSide();
      if (p.message) {
        if (p.send === false) panel.input.value = p.message;
        else panel.send(p.message);
      }
      return;
    }
    ctx = {};
    if (S.scope !== 'all') ctx.node = S.scope;
    if (S.time.before > 0) { ctx.after = S.time.after; ctx.before = S.time.before; }
    const panel = chatPanel(null);
    mainEl.replaceChildren(panel.el);
    drawSide();
    panel.input.focus();
  }

  // ---------- reports ----------

  function showReport(conv) {
    const shared = conv.user === SHARED;
    const reportTurn = (conv.turns || []).find(t => t.role === 'assistant');
    const text = () => {
      let t = (reportTurn && reportTurn.text || '').trim();
      const j = t.indexOf('\n# ');
      if (j >= 0 && !t.startsWith('# ')) t = t.slice(j + 1);
      return t;
    };
    const head = h('div', { class: 'ai-conv-head no-print' },
      h('div', { class: 'grow' }, h('b', null, conv.title), h('div', { class: 'faint' },
        [shared ? 'Scheduled report' : 'Report', fmtTime(conv.created, true), conv.model, conv.usage && conv.usage.input ? fmtNum(conv.usage.input + conv.usage.output) + ' tokens' : null].filter(Boolean).join(' · '))),
      h('button', { class: 'btn sm', onclick: () => { navigator.clipboard?.writeText(text()); toast('Copied'); } }, 'Copy'),
      h('button', { class: 'btn sm', onclick: () => downloadText(slug(conv.title) + '.md', text(), 'text/markdown') }, icon('csv'), 'Markdown'),
      h('button', { class: 'btn sm', onclick: () => window.print() }, 'Print'),
      !shared || can(MANAGER) ? h('button', { class: 'btn sm ghost danger', title: 'Delete', onclick: () => del(conv) }, icon('trash')) : null);
    const p = chatPanel(conv);
    if (shared) p.input.placeholder = 'Ask a follow-up — it continues in your own copy of this report…';
    mainEl.replaceChildren(head, p.el);
    p.thread.scrollTop = 0;
  }

  async function reportsHome() {
    cur = null;
    drawSide();
    const types = (status && status.report_types) || [];
    let type = types[0] ? types[0].id : 'summary';
    const cards = h('div', { class: 'ai-types' });
    const win = h('select', null, WINDOWS.map(([s, l]) => h('option', { value: s }, l)));
    const nodes = h('input', { type: 'text', placeholder: 'All nodes — or hostnames / patterns, e.g. db-* web1' });
    const instr = h('textarea', { rows: 2, placeholder: 'Optional focus, e.g. "pay attention to the PostgreSQL nodes"' });
    const drawCards = () => cards.replaceChildren(...types.map(t => h('button', { class: 'ai-type' + (t.id === type ? ' on' : ''), onclick: () => { type = t.id; win.value = t.window; drawCards(); } },
      h('b', null, t.name), h('span', { class: 'muted' }, t.description))));
    drawCards();
    if (types[0]) win.value = types[0].window;
    const blocked = notReady();
    const gen = h('button', { class: 'btn primary', disabled: !!blocked, onclick: generate }, icon('ai'), 'Generate report');
    const form = h('div', { class: 'card panel mb' }, h('h2', null, 'Generate a report'), blocked, cards,
      h('div', { class: 'form-grid mt' }, h('label', { class: 'field' }, 'Period', win), h('label', { class: 'field' }, 'Nodes', nodes),
        h('label', { class: 'field full' }, 'Instructions', instr)),
      h('div', { class: 'row mt' }, h('span', { class: 'faint' }, privacy()), h('span', { class: 'grow' }), gen));
    const sched = h('div');
    mainEl.replaceChildren(form, sched);
    if (status && status.can_manage_reports) schedules(sched);

    function generate() {
      if (!idle()) return;
      const body = { type, window: +win.value, nodes: nodes.value.trim(), instructions: instr.value.trim() };
      gen.disabled = true;
      stream('ai/reports', body, c => {
        if (destroyed) return;
        convs.unshift(c);
        location.hash = '#/ai/' + c.id;
      });
      const fn = ev => {
        if (ev.type === 'error' && !live.id) { toast(ev.text, true); gen.disabled = false; live.subs.delete(fn); }
        if (ev.type === 'start') live.subs.delete(fn);
      };
      live.subs.add(fn);
    }
  }

  async function schedules(el) {
    let list = [], chans = [];
    try { [list, chans] = await Promise.all([api('ai/schedules'), api('notifications/channels')]); } catch (e) { el.replaceChildren(h('div', { class: 'notice err' }, e.message)); return; }
    list = list || [];
    chans = (chans || []).filter(c => MESSAGE_TYPES.has(c.type));
    const typeName = id => ((status.report_types || []).find(t => t.id === id) || {}).name || id;
    const when = s => s.every === 'weekly' ? `Weekly on ${cap(s.weekday)} at ${s.at}` : s.every === 'monthly' ? `Monthly on day ${s.day} at ${s.at}` : `Daily at ${s.at}`;
    const chanName = ref => (chans.find(c => c.id === ref || c.name === ref) || {}).name || ref;
    const rows = list.map(s => h('tr', null,
      h('td', null, h('b', null, s.name || typeName(s.type)), s.name ? h('div', { class: 'faint' }, typeName(s.type)) : null, s.enabled ? null : h('span', { class: 'pill' }, 'disabled')),
      h('td', null, when(s), h('div', { class: 'faint' }, 'covers ' + fmtSpan(s.window || (s.every === 'weekly' ? 7 * 86400 : s.every === 'monthly' ? 30 * 86400 : 86400)))),
      h('td', null, s.nodes || 'all nodes'),
      h('td', null, (s.channels || []).map(chanName).join(', ') || h('span', { class: 'faint' }, 'saved only')),
      h('td', { class: 'nowrap' }, s.next ? fmtTime(s.next, true) : '–'),
      h('td', null, s.last_run ? [s.last_run.conversation ? h('a', { href: '#/ai/' + s.last_run.conversation }, fmtTime(s.last_run.when, true)) : fmtTime(s.last_run.when, true),
        s.last_run.error ? h('div', { style: { color: 'var(--critical-text)' } }, s.last_run.error) : s.last_run.delivered || s.last_run.failed ? h('div', { class: 'faint' }, `sent to ${s.last_run.delivered}` + (s.last_run.failed ? `, ${s.last_run.failed} failed` : '')) : null] : h('span', { class: 'faint' }, 'never')),
      h('td', { class: 'nowrap' },
        h('button', { class: 'btn sm ghost', title: 'Run now', onclick: async () => { try { await api('ai/schedules/' + encodeURIComponent(s.id) + '/run', { method: 'POST', body: {} }); toast('Report started; it appears in the list when done'); setTimeout(() => { loadList(); schedules(el); }, 4000); } catch (e) { toast(e.message, true); } } }, icon('play')),
        s.source === 'config' ? h('span', { class: 'faint', title: 'Defined in vitals.yaml' }, ' read-only') : [
          h('button', { class: 'btn sm ghost', onclick: () => editSchedule(s) }, icon('edit')),
          h('button', { class: 'btn sm ghost danger', onclick: async () => { if (await confirmDialog('Delete this schedule?', 'Reports already written are kept.')) { try { await api('ai/schedules/' + encodeURIComponent(s.id), { method: 'DELETE' }); schedules(el); } catch (e) { toast(e.message, true); } } } }, icon('trash'))])));
    el.replaceChildren(h('div', { class: 'card panel' },
      h('div', { class: 'row mb' }, h('h2', { style: { margin: 0 } }, 'Scheduled reports'), h('span', { class: 'grow' }),
        h('button', { class: 'btn', onclick: () => editSchedule(null) }, icon('plus'), 'Add schedule')),
      h('p', { class: 'muted', style: { marginTop: 0 } }, 'Reports written on a schedule are shared with everyone who can use the assistant, and can be sent to notification channels (email, Slack, Teams, Telegram, webhooks…).'),
      rows.length ? h('div', { class: 'table-wrap' }, h('table', { class: 't' }, h('thead', null, h('tr', null, ['Report', 'When', 'Nodes', 'Send to', 'Next run', 'Last run', ''].map(x => h('th', null, x)))), h('tbody', null, rows)))
        : h('div', { class: 'empty' }, 'No scheduled reports.')));

    async function editSchedule(s) {
      s = s ? { ...s } : { type: (status.report_types[0] || {}).id, every: 'daily', at: '07:00', weekday: 'monday', day: 1, enabled: true, channels: [] };
      const type = h('select', null, (status.report_types || []).map(t => h('option', { value: t.id, selected: t.id === s.type }, t.name)));
      const name = h('input', { type: 'text', value: s.name || '', placeholder: 'Optional' });
      const every = h('select', null, [['daily', 'Daily'], ['weekly', 'Weekly'], ['monthly', 'Monthly']].map(([v, l]) => h('option', { value: v, selected: v === s.every }, l)));
      const at = h('input', { type: 'time', value: s.at || '07:00' });
      const wd = h('select', null, ['monday', 'tuesday', 'wednesday', 'thursday', 'friday', 'saturday', 'sunday'].map(d => h('option', { value: d, selected: d === s.weekday }, cap(d))));
      const day = h('input', { type: 'number', min: 1, max: 28, value: s.day || 1 });
      const wdF = h('label', { class: 'field' }, 'Weekday', wd), dayF = h('label', { class: 'field' }, 'Day of month', day);
      const win = h('select', null, h('option', { value: 0 }, 'Since the previous report'), WINDOWS.map(([v, l]) => h('option', { value: v, selected: v === s.window }, l)));
      const nodes = h('input', { type: 'text', value: s.nodes || '', placeholder: 'All nodes' });
      const instr = h('textarea', { rows: 2 }, s.instructions || '');
      const enabled = h('input', { type: 'checkbox', checked: s.enabled });
      const boxes = chans.map(c => { const cb = h('input', { type: 'checkbox', checked: (s.channels || []).includes(c.id) || (s.channels || []).includes(c.name) }); cb.dataset.id = c.id; return h('label', { class: 'check' }, cb, c.name, h('span', { class: 'faint' }, ' (' + c.type + ')')); });
      const sync = () => { wdF.classList.toggle('hidden', every.value !== 'weekly'); dayF.classList.toggle('hidden', every.value !== 'monthly'); };
      every.onchange = sync;
      sync();
      const body = h('div', null,
        h('div', { class: 'form-grid' }, h('label', { class: 'field' }, 'Report', type), h('label', { class: 'field' }, 'Name', name),
          h('label', { class: 'field' }, 'Every', every), h('label', { class: 'field' }, 'At (agent local time)', at), wdF, dayF,
          h('label', { class: 'field' }, 'Period covered', win), h('label', { class: 'field' }, 'Nodes', nodes),
          h('label', { class: 'field full' }, 'Instructions', instr)),
        h('h3', null, 'Send to'),
        boxes.length ? h('div', { class: 'row wrap' }, boxes) : h('div', { class: 'faint' }, 'No notification channel can carry reports yet — add email, Slack, Teams, a webhook… in Settings → Notifications.'),
        h('div', { class: 'mt' }, h('label', { class: 'check' }, enabled, 'Enabled')));
      await modal(s.id ? 'Edit schedule' : 'Add schedule', body, [{ label: 'Cancel', value: null }, { label: 'Save', cls: 'primary', action: async () => {
        const out = { ...s, type: type.value, name: name.value.trim(), every: every.value, at: at.value, weekday: wd.value, day: +day.value, window: +win.value,
          nodes: nodes.value.trim(), instructions: instr.value.trim(), enabled: enabled.checked,
          channels: boxes.map(b => b.querySelector('input')).filter(cb => cb.checked).map(cb => cb.dataset.id) };
        delete out.next; delete out.last_run; delete out.source;
        try { await api('ai/schedules', { method: 'POST', body: out }); } catch (e) { toast(e.message, true); return false; }
        schedules(el);
      } }]);
    }
  }

  // ---------- routing ----------

  async function show(p) {
    if (unsub) { unsub(); unsub = null; }
    const what = p[0] || '';
    if (what === 'reports') { mode = 'reports'; drawTabs(); return reportsHome(); }
    if (what && what !== 'new') return openConv(what);
    mode = 'chat';
    drawTabs();
    newChat();
  }

  drawTabs();
  (async () => {
    await loadStatus();
    await loadList();
    if (!destroyed) show(params);
  })();

  return {
    update(p) {
      // a new conversation got its address from the stream: nothing to reload
      if (cur && p[0] === cur.id && mainEl.querySelector('.ai-chat')) return true;
      show(p);
      return true;
    },
    destroy() { destroyed = true; if (unsub) unsub(); },
  };
}

function cap(s) { return s ? s[0].toUpperCase() + s.slice(1) : ''; }
function slug(s) { return (s || 'conversation').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 60) || 'conversation'; }
function transcript(c) {
  const out = ['# ' + c.title, ''];
  for (const t of c.turns || []) {
    out.push(t.role === 'user' ? '## Question' : '## Answer', '', (t.text || '').trim(), '');
  }
  return out.join('\n');
}
