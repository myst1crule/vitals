// A small Markdown renderer that builds DOM nodes (never HTML strings), so
// model output cannot inject markup. Covers what the assistant writes:
// headings, paragraphs, lists (nested), code blocks, tables, quotes, rules,
// bold, italic, inline code, strikethrough and links.

import { h } from './util.js';

const SAFE_LINK = /^(https?:\/\/|#\/|mailto:)/i;

function inline(text) {
  const out = [];
  let buf = '';
  const flush = () => { if (buf) { out.push(document.createTextNode(buf)); buf = ''; } };
  let i = 0;
  while (i < text.length) {
    const c = text[i];
    if (c === '\\' && i + 1 < text.length && /[\\`*_{}\[\]()#+\-.!|~>]/.test(text[i + 1])) { buf += text[i + 1]; i += 2; continue; }
    if (c === '`') {
      let n = 1;
      while (text[i + n] === '`') n++;
      const fence = '`'.repeat(n);
      const end = text.indexOf(fence, i + n);
      if (end > 0) {
        flush();
        out.push(h('code', null, text.slice(i + n, end).replace(/^ (.*) $/, '$1')));
        i = end + n;
        continue;
      }
    }
    if ((c === '*' || c === '_') && text[i + 1] === c) {
      const end = text.indexOf(c + c, i + 2);
      if (end > i + 2) { flush(); out.push(h('strong', null, inline(text.slice(i + 2, end)))); i = end + 2; continue; }
    }
    if ((c === '*' || c === '_') && text[i + 1] && text[i + 1] !== ' ' && (c === '*' || i === 0 || /[\s(\[]/.test(text[i - 1]))) {
      let end = text.indexOf(c, i + 1);
      while (end > 0 && text[end + 1] === c) end = text.indexOf(c, end + 2);
      if (end > i + 1 && text[end - 1] !== ' ' && (c === '*' || end + 1 >= text.length || /[\s.,;:!?)\]]/.test(text[end + 1]))) {
        flush(); out.push(h('em', null, inline(text.slice(i + 1, end)))); i = end + 1; continue;
      }
    }
    if (c === '~' && text[i + 1] === '~') {
      const end = text.indexOf('~~', i + 2);
      if (end > i + 2) { flush(); out.push(h('del', null, inline(text.slice(i + 2, end)))); i = end + 2; continue; }
    }
    if (c === '[') {
      const m = /^\[([^\]]+)\]\(([^)\s]+)(?:\s+"[^"]*")?\)/.exec(text.slice(i));
      if (m) {
        flush();
        if (SAFE_LINK.test(m[2])) out.push(h('a', { href: m[2], target: m[2].startsWith('#') ? null : '_blank', rel: 'noopener noreferrer' }, inline(m[1])));
        else out.push(document.createTextNode(m[1]));
        i += m[0].length;
        continue;
      }
    }
    if (c === 'h' && /^https?:\/\//.test(text.slice(i, i + 8)) && (i === 0 || /[\s(]/.test(text[i - 1]))) {
      const m = /^https?:\/\/[^\s<>()]+[^\s<>().,;:!?'"]/.exec(text.slice(i));
      if (m) { flush(); out.push(h('a', { href: m[0], target: '_blank', rel: 'noopener noreferrer' }, m[0])); i += m[0].length; continue; }
    }
    buf += c;
    i++;
  }
  flush();
  return out;
}

function splitRow(line) {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  const cells = [];
  let cur = '', code = false;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (c === '\\' && s[i + 1] === '|') { cur += '|'; i++; continue; }
    if (c === '`') code = !code;
    if (c === '|' && !code) { cells.push(cur.trim()); cur = ''; continue; }
    cur += c;
  }
  cells.push(cur.trim());
  return cells;
}

const isRule = l => /^\s{0,3}([-*_])(\s*\1){2,}\s*$/.test(l);
const listItem = l => /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/.exec(l);
const isTableSep = l => /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/.test(l) && l.includes('-');

function blocks(lines) {
  const out = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) { i++; continue; }
    // fenced code
    const fence = /^\s*(```+|~~~+)\s*([\w+-]*)/.exec(line);
    if (fence) {
      const body = [];
      i++;
      while (i < lines.length && !lines[i].trim().startsWith(fence[1])) body.push(lines[i++]);
      i++;
      const pre = h('pre', { class: 'md-code' }, h('code', fence[2] ? { 'data-lang': fence[2] } : null, body.join('\n')));
      const copy = h('button', { class: 'btn sm ghost md-copy', title: 'Copy', onclick: () => { navigator.clipboard?.writeText(body.join('\n')); copy.textContent = 'Copied'; setTimeout(() => { copy.textContent = 'Copy'; }, 1200); } }, 'Copy');
      out.push(h('div', { class: 'md-codewrap' }, copy, pre));
      continue;
    }
    const hd = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/.exec(line);
    if (hd) { out.push(h('h' + Math.min(6, hd[1].length + 1), null, inline(hd[2]))); i++; continue; }
    if (isRule(line)) { out.push(h('hr')); i++; continue; }
    // table
    if (line.includes('|') && i + 1 < lines.length && isTableSep(lines[i + 1])) {
      const head = splitRow(line);
      const aligns = splitRow(lines[i + 1]).map(c => c.startsWith(':') && c.endsWith(':') ? 'center' : c.endsWith(':') ? 'right' : null);
      i += 2;
      const rows = [];
      while (i < lines.length && lines[i].trim() && lines[i].includes('|')) rows.push(splitRow(lines[i++]));
      out.push(h('div', { class: 'table-wrap' }, h('table', { class: 't md-table' },
        h('thead', null, h('tr', null, head.map((c, j) => h('th', { style: aligns[j] ? { textAlign: aligns[j] } : null }, inline(c))))),
        h('tbody', null, rows.map(r => h('tr', null, head.map((_, j) => h('td', { style: aligns[j] ? { textAlign: aligns[j] } : null }, inline(r[j] || '')))))))));
      continue;
    }
    if (/^\s{0,3}>/.test(line)) {
      const body = [];
      while (i < lines.length && /^\s{0,3}>/.test(lines[i])) body.push(lines[i++].replace(/^\s{0,3}>\s?/, ''));
      out.push(h('blockquote', null, blocks(body)));
      continue;
    }
    const li = listItem(line);
    if (li) {
      const [list, next] = parseList(lines, i, li[1].length);
      out.push(list);
      i = next;
      continue;
    }
    // paragraph
    const para = [];
    while (i < lines.length && lines[i].trim() && !listItem(lines[i]) && !/^\s*(```|~~~)/.test(lines[i]) && !/^\s{0,3}#{1,6}\s/.test(lines[i]) &&
      !/^\s{0,3}>/.test(lines[i]) && !isRule(lines[i]) && !(lines[i].includes('|') && i + 1 < lines.length && isTableSep(lines[i + 1]))) {
      para.push(lines[i++]);
    }
    const kids = [];
    para.forEach((raw, j) => {
      const hard = / {2,}$|\\$/.test(raw);
      kids.push(...inline(raw.trim().replace(/\\$/, '')));
      if (j < para.length - 1) kids.push(hard ? h('br') : ' ');
    });
    out.push(h('p', null, kids));
  }
  return out;
}

function parseList(lines, i, indent) {
  const first = listItem(lines[i]);
  const ordered = /\d/.test(first[2]);
  const list = h(ordered ? 'ol' : 'ul', ordered && parseInt(first[2], 10) !== 1 ? { start: parseInt(first[2], 10) } : null);
  while (i < lines.length) {
    const m = listItem(lines[i]);
    if (!m || m[1].length < indent) {
      if (!lines[i].trim() && i + 1 < lines.length) {
        const n = listItem(lines[i + 1]);
        if (n && n[1].length >= indent) { i++; continue; }
      }
      break;
    }
    if (m[1].length > indent) {
      const [sub, next] = parseList(lines, i, m[1].length);
      (list.lastChild || list.appendChild(h('li'))).append(sub);
      i = next;
      continue;
    }
    // the item and its continuation lines
    const body = [m[3]];
    i++;
    while (i < lines.length && lines[i].trim() && !listItem(lines[i]) && /^\s+/.test(lines[i]) && !/^\s*(```|~~~)/.test(lines[i])) body.push(lines[i++].trim());
    let text = body.join('\n');
    const task = /^\[([ xX])\]\s+/.exec(text);
    const item = h('li');
    if (task) {
      item.append(h('input', { type: 'checkbox', disabled: true, checked: task[1] !== ' ' }), ' ');
      text = text.slice(task[0].length);
    }
    const inner = blocks(text.split('\n'));
    if (inner.length === 1 && inner[0].tagName === 'P') item.append(...inner[0].childNodes);
    else item.append(...inner);
    list.append(item);
  }
  return [list, i];
}

// render returns a fragment for Markdown text.
export function renderMarkdown(text) {
  const f = document.createDocumentFragment();
  f.append(...blocks(String(text || '').replace(/\r\n?/g, '\n').split('\n')));
  return f;
}
