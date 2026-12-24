// SPDX-License-Identifier: Apache-2.0
//
// A small document for the panel's tests: it reads the panel's markup, keeps
// it as a tree and lets a test press keys and click. It covers what the panel
// uses and no more. It knows no styles beyond display:none and the hide class: whether a control
// is in view at a given width is for a real browser.
"use strict";

const VOID = new Set(["br", "hr", "img", "input", "link", "meta"]);
const ENTITIES = {amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'"};
const decode = s => s.replace(/&(amp|lt|gt|quot|#39);/g, (_, name) => ENTITIES[name]);

class Text {
  constructor(data) { this.data = data; this.parentElement = null; }
  get textContent() { return this.data; }
}

// matcher reads the selectors the panel uses: a list of compound selectors,
// each with an optional ancestor before it.
function matcher(selector) {
  const compound = text => {
    const tests = [];
    const rest = text.replace(/^[a-z][a-z0-9]*/i, tag => { tests.push(el => el.tagName === tag.toUpperCase()); return ""; })
      .replace(/#([\w-]+)|\.([\w-]+)|\[([\w-]+)(?:="?([^"\]]*)"?)?\]/g, (_, id, cls, name, value) => {
        if (id) tests.push(el => el.id === id);
        else if (cls) tests.push(el => el.classList.contains(cls));
        else tests.push(el => value === undefined ? el.hasAttribute(name) : el.getAttribute(name) === value);
        return "";
      });
    if (rest || !tests.length) throw new Error("the test document cannot read the selector " + selector);
    return el => tests.every(test => test(el));
  };
  const parts = selector.split(",").map(part => part.trim().split(/\s+/).map(compound));
  return el => parts.some(chain => {
    if (!chain[chain.length - 1](el)) return false;
    let above = el.parentElement;
    for (let i = chain.length - 2; i >= 0; i--) {
      while (above && !chain[i](above)) above = above.parentElement;
      if (!above) return false;
      above = above.parentElement;
    }
    return true;
  });
}

class Element {
  constructor(tag, doc) {
    this.tagName = tag.toUpperCase();
    this.ownerDocument = doc;
    this.attrs = new Map();
    this.childNodes = [];
    this.parentElement = null;
    this.style = {};
    this.listeners = {};
    this.files = [];
    this.dataset = new Proxy({}, {
      get: (_, key) => typeof key === "string" ? this.getAttribute(dataName(key)) ?? undefined : undefined,
      set: (_, key, value) => { this.setAttribute(dataName(key), value); return true; },
      has: (_, key) => this.hasAttribute(dataName(key)),
      ownKeys: () => [...this.attrs.keys()].filter(k => k.startsWith("data-")).map(k => k.slice(5).replace(/-(.)/g, (_, c) => c.toUpperCase())),
      getOwnPropertyDescriptor: (_, key) => ({configurable: true, enumerable: true, value: this.getAttribute(dataName(key))}),
    });
  }
  get children() { return this.childNodes.filter(n => n instanceof Element); }
  getAttribute(name) { return this.attrs.has(name) ? this.attrs.get(name) : null; }
  hasAttribute(name) { return this.attrs.has(name); }
  setAttribute(name, value) { this.attrs.set(name, String(value)); }
  removeAttribute(name) { this.attrs.delete(name); }
  get id() { return this.getAttribute("id") || ""; }
  get className() { return this.getAttribute("class") || ""; }
  set className(value) { this.setAttribute("class", value); }
  get classList() {
    const names = () => new Set(this.className.split(/\s+/).filter(Boolean));
    const toggle = (name, on = !names().has(name)) => {
      const all = names();
      if (on) all.add(name); else all.delete(name);
      this.className = [...all].join(" ");
      return on;
    };
    return {contains: name => names().has(name), add: name => toggle(name, true), remove: name => toggle(name, false), toggle};
  }
  get value() {
    if (this.typed !== undefined) return this.typed;
    if (this.tagName !== "SELECT") return this.getAttribute("value") || "";
    const options = this.querySelectorAll("option");
    const option = options.find(o => o.hasAttribute("selected")) || options[0];
    return option ? option.getAttribute("value") ?? option.textContent : "";
  }
  set value(value) { this.typed = String(value); }
  get textContent() { return this.childNodes.map(n => n.textContent).join(""); }
  set textContent(value) { this.replace([new Text(String(value))]); }
  // The markup of the content as it is now. As in a browser, what was typed or
  // chosen is not part of it.
  get innerHTML() {
    const encode = s => s.replace(/[&<>"]/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;"}[c]));
    return this.childNodes.map(n => {
      if (n instanceof Text) return encode(n.data);
      const tag = n.tagName.toLowerCase();
      return `<${[tag, ...[...n.attrs].map(([name, value]) => `${name}="${encode(value)}"`)].join(" ")}>` +
        (VOID.has(tag) ? "" : `${n.innerHTML}</${tag}>`);
    }).join("");
  }
  set innerHTML(html) { this.replace(parse(String(html), this.ownerDocument)); }
  replace(nodes) {
    const doc = this.ownerDocument;
    const lost = this.childNodes.some(n => n instanceof Element && n.contains(doc.activeElement));
    for (const n of this.childNodes) n.parentElement = null;
    this.childNodes = nodes;
    for (const n of nodes) n.parentElement = this;
    // A browser tells no one when the focused element is removed.
    if (lost) doc.activeElement = doc.body;
    if (this.isConnected) doc.changed();
  }
  appendChild(child) { this.replace([...this.childNodes, child]); return child; }
  remove() { if (this.parentElement) this.parentElement.replace(this.parentElement.childNodes.filter(n => n !== this)); }
  contains(other) { for (let el = other; el; el = el.parentElement) if (el === this) return true; return false; }
  get nextElementSibling() { const all = this.parentElement?.children || []; return all[all.indexOf(this) + 1] || null; }
  get isConnected() { return this.ownerDocument.body.contains(this); }
  closest(selector) {
    const match = matcher(selector);
    for (let el = this; el; el = el.parentElement) if (match(el)) return el;
    return null;
  }
  matches(selector) { return matcher(selector)(this); }
  *descendants() { for (const el of this.children) { yield el; yield* el.descendants(); } }
  querySelectorAll(selector) { return [...this.descendants()].filter(matcher(selector)); }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  get rendered() {
    for (let el = this; el; el = el.parentElement) if (el.style.display ? el.style.display === "none" : el.classList.contains("hide")) return false;
    return this.isConnected;
  }
  getClientRects() { return this.rendered ? [{}] : []; }
  // Nothing is laid out here: a test that needs a place gives it.
  getBoundingClientRect() {
    const place = this.ownerDocument.placeOf?.(this) || this.place;
    return place ? place() : {top: 0, bottom: 0, left: 0, right: 0, height: 0};
  }
  // focusable says whether the element can take the focus at all; tabbable
  // whether Tab stops at it.
  get focusable() {
    if (!this.rendered || this.disabled) return false;
    for (let el = this; el; el = el.parentElement) if (el.inert) return false;
    return ["BUTTON", "INPUT", "SELECT", "TEXTAREA", "SUMMARY"].includes(this.tagName)
      || (this.tagName === "A" && this.hasAttribute("href")) || this.hasAttribute("tabindex");
  }
  get tabbable() { return this.focusable && this.getAttribute("tabindex") !== "-1"; }
  focus(how) {
    const doc = this.ownerDocument;
    if (!this.focusable || doc.activeElement === this) return;
    doc.scrolledTo = how?.preventScroll ? null : this; // the browser would bring it in sight
    doc.activeElement = this;
    if (doc.inFront !== false) this.dispatch("focusin");
  }
  addEventListener(name, fn) { (this.listeners[name] ||= []).push(fn); }
  dispatch(name, init = {}) {
    const event = {type: name, target: this, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, ...init};
    for (let el = this; el; el = el.parentElement) for (const fn of el.listeners[name] || []) fn(event);
    for (const fn of this.ownerDocument.listeners[name] || []) fn(event);
    return event;
  }
}
const dataName = key => "data-" + key.replace(/[A-Z]/g, c => "-" + c.toLowerCase());
for (const name of ["inert", "disabled", "checked", "open"]) {
  Object.defineProperty(Element.prototype, name, {
    get() { return this.hasAttribute(name); },
    set(on) { if (on) this.setAttribute(name, ""); else this.removeAttribute(name); },
  });
}

function parse(html, doc) {
  const top = [];
  const open = [];
  const add = node => {
    const parent = open[open.length - 1];
    node.parentElement = parent || null;
    (parent ? parent.childNodes : top).push(node);
  };
  const token = /<!--[\s\S]*?-->|<!doctype[^>]*>|<\/([a-z0-9]+)\s*>|<([a-z][a-z0-9]*)((?:\s+[^\s=>\/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*\/?>|[^<]+|</gi;
  for (const [text, end, tag, attrs] of html.matchAll(token)) {
    if (end) {
      while (open.length && open.pop().tagName !== end.toUpperCase());
    } else if (tag) {
      const el = new Element(tag, doc);
      for (const [, name, a, b, c] of attrs.matchAll(/([^\s=]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"']+)))?/g)) el.setAttribute(name.toLowerCase(), decode(a ?? b ?? c ?? ""));
      add(el);
      if (!VOID.has(tag.toLowerCase())) open.push(el);
    } else if (!text.startsWith("<!")) add(new Text(decode(text)));
  }
  return top;
}

function createDocument(markup) {
  const doc = {listeners: {}, observers: [], pending: false};
  doc.body = new Element("body", doc);
  doc.activeElement = doc.body;
  doc.changed = () => {
    if (doc.pending) return;
    doc.pending = true;
    queueMicrotask(() => { doc.pending = false; for (const fn of doc.observers) fn([]); });
  };
  for (const node of parse(markup, doc)) { node.parentElement = doc.body; doc.body.childNodes.push(node); }
  Object.assign(doc, {
    documentElement: {scrollTop: 0},
    getElementById: id => [...doc.body.descendants()].find(el => el.id === id) || null,
    querySelector: s => doc.body.querySelector(s),
    querySelectorAll: s => doc.body.querySelectorAll(s),
    createElement: tag => new Element(tag, doc),
    addEventListener(name, fn) { (doc.listeners[name] ||= []).push(fn); },
    MutationObserver: class { constructor(fn) { this.fn = fn; } observe() { doc.observers.push(this.fn); } },
    // press gives a key to the focused element, as a browser does: Tab moves
    // on unless the page took it, and Enter clicks a button or a link.
    press(key, shiftKey = false) {
      const el = doc.activeElement;
      if (el.dispatch("keydown", {key, shiftKey}).defaultPrevented) return;
      if (key === "Enter" && ["BUTTON", "A"].includes(el.tagName)) el.dispatch("click");
      if (key !== "Tab") return;
      const all = [...doc.body.descendants()];
      const at = all.indexOf(el);
      const next = shiftKey ? all.slice(0, Math.max(at, 0)).reverse().find(x => x.tabbable) : all.slice(at + 1).find(x => x.tabbable);
      if (next) next.focus(); else doc.activeElement = doc.body;
    },
    // click is a click of the mouse: the press takes the focus first.
    click(el) {
      el.dispatch("pointerdown");
      let to = el;
      while (to && !to.focusable) to = to.parentElement;
      if (to) to.focus(); else doc.activeElement = doc.body;
      el.dispatch("click");
    },
  });
  return doc;
}

module.exports = {createDocument};
