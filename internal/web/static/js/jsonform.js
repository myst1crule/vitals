// A form renderer for JSON Schema with a uiSchema, as Netdata's dynamic
// configuration uses them (collector jobs, secret stores, virtual nodes):
// objects, arrays, enums, oneOf/anyOf variants, dependencies, if/then,
// $ref/$defs, defaults, and the uiSchema's ui:widget (password, textarea,
// radio, hidden), ui:help, ui:placeholder, ui:order and the "tabs" flavour.

import { h } from './util.js';

export function jsonForm(rootSchema, uiSchema = {}, value = undefined) {
  const root = rootSchema || {};

  function deref(s, seen = 0) {
    if (!s || typeof s !== 'object') return s || {};
    if (s.$ref && seen < 20) {
      const path = s.$ref.replace(/^#\//, '').split('/').map(p => p.replace(/~1/g, '/').replace(/~0/g, '~'));
      let t = root;
      for (const p of path) t = t && t[p];
      const { $ref, ...rest } = s;
      return deref({ ...(t || {}), ...rest }, seen + 1);
    }
    if (Array.isArray(s.allOf)) {
      // merge the parts (their if/then rules are handled by the object)
      let out = { ...s };
      delete out.allOf;
      for (const part of s.allOf.map(p => deref(p, seen + 1))) {
        if (part.if) { out.$conds = (out.$conds || []).concat([part]); continue; }
        out = { ...part, ...out, properties: { ...(part.properties || {}), ...(out.properties || {}) }, required: [...new Set([...(part.required || []), ...(out.required || [])])] };
      }
      return out;
    }
    return s;
  }

  function typeOf(s) {
    let t = s.type;
    if (Array.isArray(t)) t = t.find(x => x !== 'null') || t[0];
    if (!t) {
      if (s.properties || s.additionalProperties || s.dependencies) t = 'object';
      else if (s.items) t = 'array';
      else if (s.enum) t = typeof s.enum[0] === 'number' ? 'number' : 'string';
      else if (s.const !== undefined) t = typeof s.const;
    }
    return t;
  }

  const isConstBranch = b => { b = deref(b); return b.const !== undefined || (Array.isArray(b.enum) && b.enum.length === 1); };
  const constOf = b => { b = deref(b); return b.const !== undefined ? b.const : b.enum[0]; };

  // matches tells whether a value fits a schema closely enough to pick a variant
  function matches(s, v) {
    s = deref(s);
    if (v === undefined) return false;
    if (s.const !== undefined) return v === s.const;
    const t = typeOf(s);
    if (t === 'object') {
      if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
      for (const [k, p] of Object.entries(s.properties || {})) {
        const pp = deref(p);
        if (pp.const !== undefined && v[k] !== pp.const) return false;
      }
      return (s.required || []).every(k => k in v);
    }
    if (t === 'array') return Array.isArray(v);
    if (t === 'integer' || t === 'number') return typeof v === 'number';
    if (t === 'boolean') return typeof v === 'boolean';
    if (t === 'string') return typeof v === 'string';
    return true;
  }

  const errors = [];

  // field builds a control for one schema; returns { el, get(), check(path) }
  function field(s, ui, v, opts = {}) {
    s = deref(s);
    ui = ui || {};
    if (v === undefined && s.default !== undefined) v = structuredClone(s.default);
    const widget = ui['ui:widget'];
    const variants = s.oneOf || s.anyOf;
    if (variants && variants.length && variants.every(isConstBranch)) {
      return choice(variants.map(b => ({ value: constOf(b), label: deref(b).title || String(constOf(b)) })), widget, v, s, ui);
    }
    if (variants && variants.length) return variantField(s, variants, ui, v);
    if (widget === 'hidden') return { el: null, get: () => v, check() {} };
    if (Array.isArray(s.enum)) return choice(s.enum.map(x => ({ value: x, label: String(x) })), widget, v, s, ui);
    const t = typeOf(s);
    if (!t && v !== null && typeof v === 'object') {
      // a value of any type: edit it as JSON
      const ta = h('textarea', { rows: 6, class: 'mono' }, JSON.stringify(v, null, 2));
      return {
        el: ta,
        get: () => { try { return ta.value.trim() ? JSON.parse(ta.value) : undefined; } catch (e) { return undefined; } },
        check(path) { try { if (ta.value.trim()) JSON.parse(ta.value); } catch (e) { fail(ta, path, 'is not valid JSON'); } },
      };
    }
    switch (t) {
      case 'object': return objectField(s, ui, v, opts);
      case 'array': return arrayField(s, ui, v);
      case 'boolean': {
        const cb = h('input', { type: 'checkbox', checked: v === undefined ? false : !!v });
        return { el: h('label', { class: 'check' }, cb, opts.inlineLabel || ''), get: () => cb.checked, check() {}, bool: true };
      }
      case 'integer': case 'number': {
        const inp = h('input', { type: 'number', value: v ?? '', step: typeOf(s) === 'integer' ? '1' : 'any', min: s.minimum ?? s.exclusiveMinimum, max: s.maximum ?? s.exclusiveMaximum, placeholder: ui['ui:placeholder'] || '' });
        return {
          el: inp,
          get: () => inp.value === '' ? undefined : (typeOf(s) === 'integer' ? parseInt(inp.value, 10) : parseFloat(inp.value)),
          check(path, required) {
            const x = this.get();
            if (x === undefined) { if (required) fail(inp, path, 'is required'); return; }
            if (Number.isNaN(x)) return fail(inp, path, 'must be a number');
            if (s.minimum !== undefined && x < s.minimum) fail(inp, path, `must be at least ${s.minimum}`);
            if (s.exclusiveMinimum !== undefined && x <= s.exclusiveMinimum) fail(inp, path, `must be more than ${s.exclusiveMinimum}`);
            if (s.maximum !== undefined && x > s.maximum) fail(inp, path, `must be at most ${s.maximum}`);
          },
        };
      }
      default: {
        let inp;
        if (widget === 'textarea' || (s.maxLength || 0) > 500) inp = h('textarea', { rows: 4, placeholder: ui['ui:placeholder'] || '' }, v ?? '');
        else inp = h('input', { type: widget === 'password' ? 'password' : s.format === 'uri' ? 'url' : 'text', value: v ?? '', placeholder: ui['ui:placeholder'] || (s.format === 'uri' ? 'https://…' : ''), autocomplete: widget === 'password' ? 'new-password' : 'off' });
        let el = inp;
        if (widget === 'password') {
          const eye = h('button', { type: 'button', class: 'btn sm ghost', title: 'Show or hide', onclick: () => { inp.type = inp.type === 'password' ? 'text' : 'password'; } }, 'show');
          el = h('div', { class: 'row' }, inp, eye);
          inp.style.flex = '1';
        }
        return {
          el,
          get: () => inp.value === '' ? undefined : inp.value,
          check(path, required) {
            const x = inp.value;
            if (!x) { if (required) fail(inp, path, 'is required'); return; }
            if (s.minLength && x.length < s.minLength) fail(inp, path, `needs at least ${s.minLength} characters`);
            if (s.pattern) { try { if (!new RegExp(s.pattern, 'u').test(x)) fail(inp, path, 'has the wrong format'); } catch (e) { /* the browser lacks the regex feature */ } }
          },
        };
      }
    }
  }

  function fail(el, path, msg) {
    el.classList.add('invalid');
    errors.push({ path, msg, el });
  }

  function choice(opts, widget, v, s, ui) {
    if (v === undefined && s.default === undefined && opts.length && widget !== 'radio') v = undefined;
    if (widget === 'radio') {
      const name = 'r' + Math.random().toString(36).slice(2);
      const inputs = opts.map(o => h('input', { type: 'radio', name, checked: o.value === v }));
      const el = h('div', { class: 'jf-radios' + ((ui['ui:options'] || {}).inline ? ' inline' : '') }, opts.map((o, i) => h('label', { class: 'check' }, inputs[i], o.label)));
      return {
        el, get: () => { const i = inputs.findIndex(x => x.checked); return i < 0 ? undefined : opts[i].value; },
        check(path, required) { if (required && this.get() === undefined) fail(el, path, 'is required'); },
        onChange(fn) { inputs.forEach(x => x.addEventListener('change', fn)); },
      };
    }
    const sel = h('select', null, h('option', { value: '' }, '—'), opts.map((o, i) => h('option', { value: String(i), selected: o.value === v }, o.label)));
    return {
      el: sel, get: () => sel.value === '' ? undefined : opts[+sel.value].value,
      check(path, required) { if (required && this.get() === undefined) fail(sel, path, 'is required'); },
      onChange(fn) { sel.addEventListener('change', fn); },
    };
  }

  // variantField lets the user pick one of oneOf/anyOf's schemas
  function variantField(s, variants, ui, v) {
    const vs = variants.map(deref);
    let idx = Math.max(0, vs.findIndex(b => matches(b, v)));
    const box = h('div', { class: 'jf-variant' });
    const sel = h('select', { onchange: () => { idx = +sel.value; v = undefined; draw(); } },
      vs.map((b, i) => h('option', { value: i, selected: i === idx }, b.title || b.description || typeOf(b) || 'option ' + (i + 1))));
    let cur;
    function draw() {
      const b = { ...s, ...vs[idx] };
      delete b.oneOf; delete b.anyOf;
      cur = field(b, ui, v);
      box.replaceChildren(cur.el || '');
    }
    draw();
    return { el: h('div', null, sel, box), get: () => cur.get(), check(path, req) { cur.check(path, req); } };
  }

  function arrayField(s, ui, v) {
    const items = deref(Array.isArray(s.items) ? s.items[0] : s.items || {});
    const iui = ui.items || {};
    // a multiple choice of fixed values
    if (Array.isArray(items.enum) && s.uniqueItems) {
      const sel = new Set(v || []);
      const boxes = items.enum.map(x => h('input', { type: 'checkbox', checked: sel.has(x) }));
      return {
        el: h('div', { class: 'jf-radios inline' }, items.enum.map((x, i) => h('label', { class: 'check' }, boxes[i], String(x)))),
        get: () => items.enum.filter((_, i) => boxes[i].checked),
        check(path, req) { if (req && !this.get().length) errors.push({ path, msg: 'needs at least one value' }); },
      };
    }
    const list = h('div', { class: 'jf-list' });
    const rows = [];
    const add = val => {
      const f = field(items, iui, val, { inArray: true });
      const row = h('div', { class: 'jf-item' + (typeOf(items) === 'object' ? ' obj' : '') }, h('div', { class: 'grow' }, f.el),
        h('button', { type: 'button', class: 'btn sm ghost', title: 'Remove', onclick: () => { row.remove(); rows.splice(rows.indexOf(r), 1); } }, '✕'));
      const r = { f, row };
      rows.push(r);
      list.append(row);
    };
    (Array.isArray(v) ? v : []).forEach(add);
    const addBtn = h('button', { type: 'button', class: 'btn sm', onclick: () => add(undefined) }, '+ Add' + (items.title ? ' ' + items.title.toLowerCase() : ''));
    return {
      el: h('div', null, list, addBtn),
      get: () => { const out = rows.map(r => r.f.get()).filter(x => x !== undefined); return out.length ? out : (v !== undefined ? [] : undefined); },
      check(path, req) {
        rows.forEach((r, i) => r.f.check(`${path}[${i}]`, true));
        const n = rows.length;
        if (s.minItems && n < s.minItems) errors.push({ path, msg: s.minItems === 1 ? 'needs at least one item' : `needs at least ${s.minItems} items` });
        else if (req && !n) errors.push({ path, msg: 'needs at least one item' });
      },
    };
  }

  // objectField renders properties, dependencies and if/then rules
  function objectField(s, ui, v, opts = {}) {
    v = v && typeof v === 'object' && !Array.isArray(v) ? v : {};
    const props = s.properties || {};
    // a map with free keys (e.g. headers or labels)
    if (!Object.keys(props).length && s.additionalProperties && typeof s.additionalProperties === 'object') return mapField(s, v);
    const box = h('div', { class: 'jf-object' });
    const controls = {}; // key -> { f, wrap }
    const extra = h('div', { class: 'jf-extra' });
    let extraControls = {};

    const requiredOf = () => {
      const req = new Set(s.required || []);
      for (const c of s.$conds || (s.if ? [s] : [])) if (condHolds(c.if, current())) for (const k of (deref(c.then || {}).required || [])) req.add(k);
      return req;
    };
    const current = () => { const out = {}; for (const [k, c] of Object.entries(controls)) { const x = c.f.get(); if (x !== undefined) out[k] = x; } return out; };

    function row(key, ps, pui, val, required) {
      ps = deref(ps);
      pui = pui || {};
      if (pui['ui:widget'] === 'hidden') return { f: { get: () => val ?? ps.default, check() {} }, wrap: null };
      const f = field(ps, pui, val, { inlineLabel: typeOf(ps) === 'boolean' ? (ps.title || key) : '' });
      if (!f.el) return { f, wrap: null };
      const help = [ps.description, pui['ui:help']].filter(Boolean);
      const isObj = typeOf(ps) === 'object' && !(ps.oneOf || ps.anyOf);
      let wrap;
      if (isObj) {
        wrap = h('fieldset', { class: 'jf-fieldset' }, h('legend', null, ps.title || key), help.length ? h('div', { class: 'jf-help' }, help.join(' ')) : '', f.el);
      } else if (f.bool) {
        wrap = h('div', { class: 'jf-field' }, f.el, help.length ? h('div', { class: 'jf-help' }, help.join(' ')) : '');
      } else {
        wrap = h('div', { class: 'jf-field' }, h('label', { class: 'jf-label' }, ps.title || key, required ? h('span', { class: 'req', title: 'required' }, ' *') : ''),
          f.el, help.length ? h('div', { class: 'jf-help' }, help.join(' ')) : '');
      }
      wrap.dataset.key = key;
      return { f, wrap };
    }

    // order: ui:order (with "*" for the rest), else schema order
    let keys = Object.keys(props);
    const order = ui['ui:order'];
    if (Array.isArray(order)) {
      const star = order.indexOf('*');
      const listed = order.filter(k => k !== '*' && keys.includes(k));
      const rest = keys.filter(k => !listed.includes(k));
      keys = star >= 0 ? [...listed.slice(0, star), ...rest, ...listed.slice(star)] : [...listed, ...rest];
    }
    const req0 = new Set(s.required || []);
    for (const k of keys) controls[k] = row(k, props[k], ui[k], v[k], req0.has(k));

    // dependencies: properties that appear for some values of another one
    function drawExtra() {
      extraControls = {};
      extra.replaceChildren();
      for (const [dk, dep] of Object.entries(s.dependencies || {})) {
        if (!controls[dk]) continue;
        const branches = Array.isArray(dep) ? [] : (dep.oneOf || dep.anyOf || [dep]);
        const val = controls[dk].f.get();
        for (const b0 of branches) {
          const b = deref(b0);
          const own = deref((b.properties || {})[dk] || {});
          const fits = own.const !== undefined ? own.const === val : Array.isArray(own.enum) ? own.enum.includes(val) : val !== undefined;
          if (!fits) continue;
          const req = new Set(b.required || []);
          for (const [k, ps] of Object.entries(b.properties || {})) {
            if (k === dk || controls[k]) continue;
            const c = row(k, ps, ui[k], v[k], req.has(k));
            extraControls[k] = c;
            if (c.wrap) extra.append(c.wrap);
          }
        }
      }
    }
    for (const dk of Object.keys(s.dependencies || {})) {
      const c = controls[dk];
      if (c && c.f.onChange) c.f.onChange(() => drawExtra());
      else if (c && c.wrap) c.wrap.addEventListener('change', () => drawExtra());
    }
    drawExtra();

    // the tabs flavour groups fields
    const tabs = ui['ui:flavour'] === 'tabs' && (ui['ui:options'] || {}).tabs;
    if (Array.isArray(tabs) && tabs.length) {
      const used = new Set(tabs.flatMap(t => t.fields || []));
      const groups = tabs.map(t => ({ title: t.title, keys: (t.fields || []).filter(k => controls[k]) }));
      const rest = keys.filter(k => !used.has(k));
      if (rest.length) groups.push({ title: 'Other', keys: rest });
      const panes = groups.map(g => h('div', { class: 'jf-pane' }, g.keys.map(k => controls[k].wrap)));
      const bar = h('div', { class: 'tabs jf-tabs' }, groups.map((g, i) => h('button', { type: 'button', class: i === 0 ? 'on' : '', onclick: e => {
        bar.querySelectorAll('button').forEach(b => b.classList.remove('on'));
        e.currentTarget.classList.add('on');
        panes.forEach((p, j) => p.classList.toggle('hidden', j !== i));
      } }, g.title)));
      panes.forEach((p, j) => p.classList.toggle('hidden', j !== 0));
      box.append(bar, ...panes);
    } else {
      box.append(...keys.map(k => controls[k].wrap).filter(Boolean));
    }
    // fields that depend on another one appear right after it
    const depKey = Object.keys(s.dependencies || {}).find(k => controls[k] && controls[k].wrap && controls[k].wrap.isConnected !== undefined);
    if (depKey && controls[depKey].wrap.parentElement) controls[depKey].wrap.after(extra);
    else (box.querySelector('.jf-pane') || box).append(extra);

    return {
      el: box,
      get() {
        // keep keys the form does not know, so nothing is lost on save
        const out = {};
        for (const [k, x] of Object.entries(v)) if (!(k in props) && !extraControls[k] && !s.dependencies?.[k]) out[k] = x;
        for (const [k, c] of Object.entries({ ...controls, ...extraControls })) {
          const x = c.f.get();
          if (x !== undefined) out[k] = x; else delete out[k];
        }
        // properties of dependency branches that no longer apply are dropped
        return Object.keys(out).length || opts.inArray || Object.keys(v).length ? out : undefined;
      },
      check(path) {
        const req = requiredOf();
        for (const [k, c] of Object.entries(controls)) c.f.check(path ? path + '.' + k : k, req.has(k));
        for (const [k, c] of Object.entries(extraControls)) c.f.check(path ? path + '.' + k : k, (c.wrap && c.wrap.querySelector('.req')) ? true : false);
      },
    };
  }

  function condHolds(cond, val) {
    if (!cond) return false;
    cond = deref(cond);
    if (cond.not) return !condHolds(cond.not, val);
    if (cond.required && !cond.required.every(k => val[k] !== undefined)) return false;
    for (const [k, ps] of Object.entries(cond.properties || {})) {
      const p = deref(ps);
      if (p.const !== undefined && val[k] !== p.const) return false;
      if (Array.isArray(p.enum) && !p.enum.includes(val[k])) return false;
    }
    return true;
  }

  function mapField(s, v) {
    const vs = deref(s.additionalProperties);
    const list = h('div', { class: 'jf-list' });
    const rows = [];
    const add = (k, val) => {
      const key = h('input', { type: 'text', value: k || '', placeholder: 'name' });
      const f = field(vs, {}, val);
      const row = h('div', { class: 'jf-item' }, key, h('div', { class: 'grow' }, f.el), h('button', { type: 'button', class: 'btn sm ghost', onclick: () => { row.remove(); rows.splice(rows.indexOf(r), 1); } }, '✕'));
      const r = { key, f };
      rows.push(r);
      list.append(row);
    };
    for (const [k, x] of Object.entries(v)) add(k, x);
    return {
      el: h('div', null, list, h('button', { type: 'button', class: 'btn sm', onclick: () => add('', undefined) }, '+ Add')),
      get() { const out = {}; for (const r of rows) { const k = r.key.value.trim(); const x = r.f.get(); if (k && x !== undefined) out[k] = x; } return Object.keys(out).length ? out : undefined; },
      check(path) { rows.forEach(r => { if (!r.key.value.trim() && r.f.get() !== undefined) fail(r.key, path, 'every value needs a name'); }); },
    };
  }

  const top = field(root, uiSchema, value === undefined ? {} : value);
  const el = h('div', { class: 'jform' }, top.el);
  el.addEventListener('input', e => {
    e.target.classList.remove('invalid');
    const err = e.target.closest('.jf-field')?.querySelector(':scope > .jf-err');
    if (err) err.remove();
  });
  return {
    el,
    value: () => top.get() || {},
    validate() {
      errors.length = 0;
      el.querySelectorAll('.invalid').forEach(x => x.classList.remove('invalid'));
      el.querySelectorAll('.jf-err').forEach(x => x.remove());
      top.check('', true);
      for (const e of errors) {
        const anchor = e.el && (e.el.closest('.jf-field') || e.el.parentElement);
        if (anchor && !anchor.querySelector(':scope > .jf-err')) anchor.append(h('div', { class: 'jf-err' }, e.msg));
      }
      if (errors.length && errors[0].el) {
        // show the tab that holds the first error
        const pane = errors[0].el.closest('.jf-pane');
        if (pane && pane.classList.contains('hidden')) {
          const panes = [...pane.parentElement.querySelectorAll(':scope > .jf-pane')];
          pane.parentElement.querySelectorAll(':scope > .jf-tabs button')[panes.indexOf(pane)]?.click();
        }
        errors[0].el.focus?.();
      }
      return errors.map(e => (e.path ? e.path + ' ' : '') + e.msg);
    },
  };
}
