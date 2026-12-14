// Minimal dev-only DOM shim for the frontend unit tests. The shipped UI has no
// runtime dependencies; this shim keeps the test harness dependency-free too
// (no npm install in CI). It supports exactly the surface the modules/tests use:
// element creation, class/attribute handling, child management, textContent and
// innerHTML as strings.
//
// Deliberate limits: innerHTML is NOT parsed into children; there is no
// parentElement; selectors are simple .class / #id / tag only (no comma,
// attribute or compound selectors). Tests must therefore never query inside
// innerHTML-set markup nor rely on parentElement/compound selectors; assert
// rendered Markdown as a string and query only el()-created nodes.

class ClassList {
  constructor(node) { this.node = node; }
  get _set() { return new Set((this.node.className || '').split(/\s+/).filter(Boolean)); }
  _write(set) { this.node.className = [...set].join(' '); }
  add(...c) { const s = this._set; c.forEach((x) => s.add(x)); this._write(s); }
  remove(...c) { const s = this._set; c.forEach((x) => s.delete(x)); this._write(s); }
  toggle(c, force) { const s = this._set; const want = force === undefined ? !s.has(c) : force; want ? s.add(c) : s.delete(c); this._write(s); return want; }
  contains(c) { return this._set.has(c); }
}

function escapeText(s) {
  return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

class Node {
  constructor(tag) {
    this.tagName = (tag || '').toUpperCase();
    this.nodeType = 1;
    this.children = [];
    this.parentNode = null;
    this.attributes = {};
    this.className = '';
    this._text = '';
    this._html = null;
    this.listeners = {};
    this.classList = new ClassList(this);
    this.style = {};
    this.disabled = false;
  }
  setAttribute(k, v) { this.attributes[k] = String(v); if (k === 'class') this.className = String(v); if (k === 'id') this.id = String(v); }
  getAttribute(k) { return this.attributes[k] ?? null; }
  removeAttribute(k) { delete this.attributes[k]; }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  dispatchEvent(e) { for (const fn of this.listeners[e.type] || []) fn(e); return true; }
  append(...nodes) { for (const n of nodes) { const node = typeof n === 'string' ? new Text(n) : n; node.parentNode = this; this.children.push(node); } }
  appendChild(n) { this.append(n); return n; }
  replaceChildren(...nodes) { this.children = []; this._html = null; this._text = ''; this.append(...nodes); }
  get textContent() {
    if (this._html !== null) return this._html.replace(/<[^>]*>/g, '');
    if (this.children.length) return this.children.map((c) => c.textContent).join('');
    return this._text;
  }
  set textContent(v) { this.children = []; this._html = null; this._text = String(v); }
  get innerHTML() {
    if (this._html !== null) return this._html;
    if (this.children.length) return this.children.map((c) => c.innerHTML ?? escapeText(c.textContent)).join('');
    return escapeText(this._text);
  }
  set innerHTML(v) { this.children = []; this._text = ''; this._html = String(v); }
  _matches(sel) {
    if (sel.startsWith('.')) return this.classList.contains(sel.slice(1));
    if (sel.startsWith('#')) return this.id === sel.slice(1);
    return this.tagName === sel.toUpperCase();
  }
  querySelector(sel) {
    for (const child of this.children) {
      if (child.nodeType !== 1) continue;
      if (child._matches(sel)) return child;
      const deep = child.querySelector(sel);
      if (deep) return deep;
    }
    return null;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => { for (const c of n.children) { if (c.nodeType !== 1) continue; if (c._matches(sel)) out.push(c); walk(c); } };
    walk(this);
    return out;
  }
  closest(sel) { let n = this; while (n) { if (n.nodeType === 1 && n._matches(sel)) return n; n = n.parentNode; } return null; }
  focus() {}
  remove() { if (this.parentNode) this.parentNode.children = this.parentNode.children.filter((c) => c !== this); }
}

class Text extends Node {
  constructor(text) { super('#text'); this.nodeType = 3; this._text = String(text); }
  get innerHTML() { return escapeText(this._text); }
}

class Document extends Node {
  constructor() { super('#document'); this.body = new Node('body'); this.append(this.body); }
  createElement(tag) { return new Node(tag); }
  createTextNode(t) { return new Text(t); }
  getElementById(id) { return this.querySelector('#' + id); }
}

export function installDOM() {
  const document = new Document();
  global.document = document;
  global.window = { document };
  return document;
}
