// SPDX-License-Identifier: Apache-2.0
//
// Runs the panel's own script under node with a stand-in DOM and an API whose
// every string is a hostile marker, then reports where each marker ended up in
// the markup the panel built. Used by TestPanelEscapesEveryServerValue.
//
//   node panel_escape.js <fixtures.json> <pass> < <page script>
//
// A fixture answers a route with the structure the panel needs (arrays,
// nested objects, the values its branches compare); any field the panel reads
// that the fixture does not hold answers with a marker of its own, so a field
// added to the API later is tested without a change here. A marker is
// kn<n><i>'"& : where it appears as written, the panel put server text into
// markup unescaped.
"use strict";
const fs = require("fs");
const vm = require("vm");

const [fixturesFile, pass] = process.argv.slice(2);
const pageScript = fs.readFileSync(0, "utf8");
const fixtures = JSON.parse(fs.readFileSync(fixturesFile, "utf8"));
// "hostile": every string is a marker; "variant:<k>": fields named in
// fixtures.variants take their k-th value, every other string is a marker.
const variant = pass.startsWith("variant:") ? Number(pass.slice(8)) : null;

// ---------- markers ----------
const markerPaths = [];
const markerIndex = new Map();
function marker(path) {
  if (!markerIndex.has(path)) {
    markerIndex.set(path, markerPaths.length);
    markerPaths.push(path);
  }
  return `kn${markerIndex.get(path)}<i>'"&`;
}
const reads = new Set();
// absent says whether an odd variant pass leaves out a field the panel renders
// in place of the rest of the answer when present (fixtures.absent).
const absent = k => variant !== null && variant % 2 === 1 && (fixtures.absent || []).includes(k);
// hostile wraps a fixture value: strings become markers (unless listed as kept
// in the fixture's "keep" map), and a field the fixture lacks answers with a
// marker for its path.
function hostile(value, path, keep) {
  if (typeof value === "string") {
    if (keep.has(path)) return value;
    // A variant pass gives the fields the panel compares with fixed values one
    // of those values, so the branches behind them render too.
    const name = path.slice(path.lastIndexOf(".") + 1);
    if (variant !== null && Object.hasOwn(fixtures.variants || {}, name)) {
      const values = fixtures.variants[name];
      return values[variant % values.length];
    }
    return marker(path);
  }
  if (value === null || typeof value !== "object") return value;
  if (Array.isArray(value)) {
    return value.map(v => hostile(v, path + "[]", keep));
  }
  const target = {};
  for (const [k, v] of Object.entries(value)) {
    if (absent(k)) continue;
    // A key of a Go map is server text too.
    const key = k === fixtures.mapKey ? marker(path + ".{key}") : k;
    target[key] = hostile(v, path + "." + (k === fixtures.mapKey ? "{key}" : k), keep);
  }
  return new Proxy(target, {
    get(t, key, receiver) {
      if (typeof key === "symbol" || key in t) return Reflect.get(t, key, receiver);
      if (absent(key)) return undefined;
      if (key === "then" || key === "toJSON" || key === "constructor") return undefined;
      const p = path + "." + key;
      reads.add(p);
      return marker(p);
    },
  });
}

// ---------- the stand-in DOM ----------
const sinks = []; // {sink, where, html}
const attributes = []; // {sink, where, name, value}
const toasts = [];
const elements = new Map();
function stub(where) {
  const store = {
    id: where, style: {}, dataset: {}, value: "", checked: false, files: [], children: [], nextElementSibling: null,
    classList: {add() {}, remove() {}, toggle() {}, contains: () => false},
    className: "",
  };
  return new Proxy(store, {
    get(t, key) {
      if (key === Symbol.toPrimitive) return () => "";
      if (typeof key === "symbol") return undefined;
      if (key in t) return t[key];
      if (key === "querySelectorAll") return () => [];
      if (key === "textContent" || key === "innerHTML" || key === "innerText") return "";
      if (key === "then") return undefined;
      return (...args) => {
        if (key === "insertAdjacentHTML") sinks.push({sink: "insertAdjacentHTML", where, html: String(args[1])});
        if (key === "setAttribute") attributes.push({sink: "setAttribute", where, name: String(args[0]), value: String(args[1])});
        return stub(where + "." + key);
      };
    },
    set(t, key, v) {
      if (key === "innerHTML" || key === "outerHTML") sinks.push({sink: key, where, html: String(v)});
      if (["href", "src", "action", "formAction", "srcdoc"].includes(key)) attributes.push({sink: "property", where, name: key, value: String(v)});
      if (key === "textContent" && t.isToast) toasts.push(String(v));
      t[key] = v;
      return true;
    },
  });
}
const document = {
  getElementById(id) {
    if (!elements.has(id)) elements.set(id, stub("#" + id));
    return elements.get(id);
  },
  querySelector: q => stub(q),
  querySelectorAll: () => [],
  createElement(tag) {
    const el = stub("<" + tag + ">");
    return el;
  },
  addEventListener() {},
  body: stub("body"),
};
// toast() builds its element with createElement("div") and sets textContent:
// record those texts so an error the panel caught and showed is reported.
const createElement = document.createElement;
document.createElement = tag => {
  const el = createElement(tag);
  if (tag === "div") el.isToast = true;
  return el;
};

// ---------- the stand-in API ----------
const fetches = [];
let failing = null; // null, or {status, conflict}
function route(path, want) {
  const bare = path.split("?")[0];
  let best = null;
  for (const key of Object.keys(fixtures.routes)) {
    const [method, pattern] = key.split(" ");
    const re = new RegExp("^" + pattern.replace(/\{[^}]+\}/g, "[^/]+") + "$");
    if (method === want && re.test(bare) && (!best || pattern.length > best.pattern.length)) best = {key, pattern, method};
  }
  return best;
}
async function fetch(path, opts) {
  const method = (opts && opts.method) || "GET";
  fetches.push(method + " " + path);
  if (failing && method !== "GET") {
    const text = marker("error." + failing.conflict + ".text");
    return {
      ok: false, status: failing.status,
      headers: {get: h => h === "KubeNeuron-Error" ? "v1" : h === "Content-Type" ? "text/plain" :
        h === "X-Approval-Conflict" ? failing.conflict : h === "X-Approval-Decision" ? "approved" : marker("error.header." + h)},
      text: async () => text, json: async () => ({}),
    };
  }
  const found = route(path, method);
  if (!found) {
    return {ok: true, status: 200, headers: {get: () => null}, text: async () => "", json: async () => hostile({}, "unknown:" + path.split("?")[0], new Set())};
  }
  const value = JSON.parse(JSON.stringify(fixtures.routes[found.key]));
  const keep = new Set(fixtures.keepAbsolute || []);
  // The drawer accepts only the incident it requested. Echo the hostile
  // list ID and state here so both routes represent the same incident.
  if (found.key === "GET /api/v1/incidents/{id}") {
    value.incident.id = decodeURIComponent(path.split("?")[0].split("/").pop());
    keep.add(found.pattern + ".incident.id");
    value.incident.state = hostile(value.incident.state, "/api/v1/incidents[].state", keep);
    keep.add(found.pattern + ".incident.state");
  }
  return {
    ok: true, status: 200, headers: {get: () => null}, text: async () => "",
    json: async () => hostile(value, found.key.split(" ")[1], keep),
  };
}

// ---------- run ----------
const storage = () => { const m = new Map(); return {getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k)}; };
const context = {
  document, fetch, console,
  location: {hash: "#/overview", reload() {}, origin: "https://panel.example"},
  sessionStorage: storage(), localStorage: storage(),
  AbortController, setTimeout: () => 0, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
  prompt: () => marker("prompt"), confirm: () => true, alert() {},
  crypto: {randomUUID: () => "00000000-0000-4000-8000-000000000000"},
  URLSearchParams, URL, TextEncoder, TextDecoder, Promise, JSON, Math, Date, Intl, Object, Array, String, Number, Boolean, RegExp, Map, Set, Error, encodeURIComponent, decodeURIComponent, isFinite, isNaN, parseInt, parseFloat,
  MutationObserver: class { observe() {} },
  FileReader: class { readAsArrayBuffer() {} readAsText() {} },
  __harness: {hostile, marker, setFailing: f => { failing = f; }, pass, fixtures},
};
context.window = context;
context.addEventListener = () => {};
context.globalThis = context;
vm.createContext(context);

const driver = fs.readFileSync(require("path").join(__dirname, "panel_escape_driver.js"), "utf8");
const errors = [];
context.__harness.errors = errors;
vm.runInContext(pageScript + "\n;\n" + driver, context, {filename: "panel"});

context.__harness.done.then(() => {
  // ---------- where did each marker land ----------
  const leaks = [];
  const reached = {};
  const unsafe = [];
  const markerRe = /kn(\d+)((?:<|&lt;)i(?:>|&gt;))/gi;
  for (const s of sinks) {
    const matches = [...s.html.matchAll(markerRe)];
    const contexts = contextsAt(s.html, matches.map(m => m.index));
    for (const [i, m] of matches.entries()) {
      const n = Number(m[1]);
      const path = markerPaths[n];
      const ctx = contexts[i];
      const escaped = m[2] !== "<i>" && m[2] !== "<I>";
      (reached[path] = reached[path] || new Set()).add(`${s.where} ${ctx.kind}${ctx.attr ? " " + ctx.attr : ""}${escaped ? "" : " UNESCAPED"}`);
      if (!escaped) {
        leaks.push({path, sink: s.sink, where: s.where, snippet: s.html.slice(Math.max(0, m.index - 80), m.index + 30)});
      } else if (ctx.unsafe) {
        unsafe.push({path, where: s.where, context: ctx, snippet: s.html.slice(Math.max(0, m.index - 80), m.index + 30)});
      }
    }
  }
  for (const a of attributes) {
    for (const m of a.value.matchAll(markerRe)) {
      unsafe.push({path: markerPaths[Number(m[1])], where: a.where, context: {kind: a.sink, attr: a.name}});
    }
  }
  const out = {
    pass, errors, leaks, unsafe,
    reached: Object.fromEntries(Object.entries(reached).map(([k, v]) => [k, [...v].sort()])),
    reads: [...reads].sort(),
    toasts: toasts.filter(t => /TypeError|is not a function|Cannot read|is not iterable|undefined/.test(t)),
    fetches: [...new Set(fetches)].sort(),
    sinks: sinks.length,
  };
  process.stdout.write(JSON.stringify(out));
}).catch(e => { process.stdout.write(JSON.stringify({fatal: String(e && e.stack || e)})); });

// contextsAt reads html once with a small tokenizer and says, for each index,
// whether it is in text, in the raw text of a script or style element, or in an
// attribute value, and whether that value is quoted.
function contextsAt(html, indices) {
  const out = [];
  let next = 0;
  let state = "text", tag = "", attr = "", quote = "", raw = "";
  const record = () => {
    if (state === "text" && raw) return {kind: "raw " + raw, unsafe: true};
    if (state === "text") return {kind: "text", unsafe: false};
    if (state === "value" || state === "beforevalue") {
      const a = attr.toLowerCase();
      const urlish = ["href", "src", "action", "formaction", "srcdoc", "style", "xlink:href", "background", "poster"].includes(a) || a.startsWith("on");
      // A marker right after "=" starts an unquoted value.
      const quoted = state === "value" && !!quote;
      return {kind: "attribute", attr: a, quoted, unsafe: !quoted || urlish};
    }
    return {kind: "tag " + state, unsafe: true};
  };
  for (let i = 0; i <= html.length && next < indices.length; i++) {
    while (next < indices.length && indices[next] === i) { out.push(record()); next++; }
    if (i === html.length) break;
    const c = html[i];
    if (state === "text") {
      if (raw) {
        if (html.slice(i, i + raw.length + 2).toLowerCase() === "</" + raw) { raw = ""; state = "tag"; tag = ""; i += 1; }
        continue;
      }
      if (c === "<" && /[a-zA-Z\/!]/.test(html[i + 1] || "")) { state = "tagname"; tag = ""; }
    } else if (state === "tagname") {
      if (/\s/.test(c)) state = "tag";
      else if (c === ">") { state = "text"; if (/^(script|style)$/i.test(tag)) raw = tag.toLowerCase(); }
      else tag += c;
    } else if (state === "tag") {
      if (c === ">") { state = "text"; if (/^(script|style)$/i.test(tag)) raw = tag.toLowerCase(); }
      else if (!/[\s\/]/.test(c)) { state = "attrname"; attr = c; }
    } else if (state === "attrname") {
      if (c === "=") state = "beforevalue";
      else if (c === ">") state = "text";
      else if (/\s/.test(c)) state = "tag";
      else attr += c;
    } else if (state === "beforevalue") {
      if (c === '"' || c === "'") { state = "value"; quote = c; }
      else if (!/\s/.test(c)) { state = "value"; quote = ""; }
    } else if (state === "value") {
      if (quote ? c === quote : /[\s>]/.test(c)) { state = c === ">" ? "text" : "tag"; }
    }
  }
  return out;
}
