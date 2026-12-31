// The few DOM parts the modules under test use, so the unit tests need no packages or browser.
// The browser tests in e2e/webui.mjs cover the rest.
class Node {
  constructor() { this.childNodes = []; this.parentNode = null; }

  append(...nodes) {
    for (const n of nodes) {
      const node = typeof n === 'string' ? new Text(n) : n;
      if (node instanceof Fragment) {
        this.append(...node.childNodes.splice(0));
        continue;
      }
      node.parentNode = this;
      this.childNodes.push(node);
    }
  }

  replaceChildren(...nodes) {
    this.childNodes = [];
    this.append(...nodes);
  }

  contains(other) { return other === this || this.childNodes.some((c) => c.contains(other)); }

  get textContent() { return this.childNodes.map((c) => c.textContent).join(''); }

  set textContent(text) { this.replaceChildren(String(text)); }

  // Supports a comma-separated list of [attr] selectors and tag names.
  querySelectorAll(selector) {
    const parts = selector.split(',').map((s) => s.trim());
    const hit = (n) => parts.some((p) => (p.startsWith('[') ? n.getAttribute(p.slice(1, -1)) !== null : n.tagName === p.toUpperCase()));
    return this.childNodes.flatMap((c) => (c instanceof Element ? [...(hit(c) ? [c] : []), ...c.querySelectorAll(selector)] : []));
  }

  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
}

class Text extends Node {
  constructor(text) { super(); this.data = text; }

  get textContent() { return this.data; }
}

class Fragment extends Node {}

const attrOf = (key) => `data-${key.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`)}`;

class Element extends Node {
  constructor(tag) {
    super();
    this.tagName = tag.toUpperCase();
    this.attrs = {};
    this.style = {};
    this.classList = {
      toggle: (cls, force) => {
        const set = new Set((this.attrs.class || '').split(/\s+/).filter(Boolean));
        const add = force === undefined ? !set.has(cls) : Boolean(force);
        if (add) set.add(cls); else set.delete(cls);
        this.attrs.class = [...set].join(' ');
        return add;
      },
      contains: (cls) => (this.attrs.class || '').split(/\s+/).includes(cls),
    };
    this.dataset = new Proxy({}, {
      get: (_, k) => this.attrs[attrOf(k)],
      set: (_, k, v) => { this.attrs[attrOf(k)] = String(v); return true; },
      has: (_, k) => attrOf(k) in this.attrs,
      deleteProperty: (_, k) => delete this.attrs[attrOf(k)],
    });
    this.listeners = {};
  }

  setAttribute(k, v) { this.attrs[k] = String(v); }

  getAttribute(k) { return this.attrs[k] ?? null; }

  set className(v) { this.attrs.class = v; }

  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }

  focus() { document.activeElement = this; }

  // Form fields: the value attribute (or a textarea's text) is the saved value.
  get type() { return this.attrs.type || (this.tagName === 'INPUT' ? 'text' : this.tagName.toLowerCase()); }

  get defaultValue() { return this.tagName === 'TEXTAREA' ? this.textContent : this.attrs.value ?? ''; }

  set defaultValue(v) { if (this.tagName === 'TEXTAREA') this.textContent = v; else this.attrs.value = v; }

  get options() { return this.querySelectorAll('option'); }

  get defaultSelected() { return 'selected' in this.attrs; }

  get value() {
    if (this.typed !== undefined) return this.typed;
    if (this.tagName === 'SELECT') return (this.options.find((o) => o.defaultSelected) || this.options[0])?.value ?? '';
    return this.defaultValue;
  }

  set value(v) { this.typed = v; }

  get defaultChecked() { return 'checked' in this.attrs; }

  get checked() { return this.ticked ?? this.defaultChecked; }

  set checked(v) { this.ticked = v; }
}

globalThis.document = Object.assign(new Fragment(), {
  activeElement: null,
  createElement: (tag) => new Element(tag),
  createTextNode: (text) => new Text(text),
  createDocumentFragment: () => new Fragment(),
});

// A compact picture of a tree: p("text", code("x")).
export function outline(node) {
  if (node instanceof Text) return JSON.stringify(node.textContent);
  const inner = node.childNodes.map(outline).join(', ');
  return node instanceof Element ? `${node.tagName.toLowerCase()}(${inner})` : inner;
}
