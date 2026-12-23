// SPDX-License-Identifier: Apache-2.0
//
// Runs the panel's own script under node with a stand-in DOM and API, and
// clicks Approve or Reject on an incident awaiting approval of round 2, from
// the list row or the drawer, while the impact preview route answers as the
// scenario says. Reports every request the panel sent, the toasts it showed
// and what the drawer showed after each step, with how many decisions had
// gone out by then. Used by the tests in panel_approve_test.go.
//
//   node panel_approve.js <page script> <scenario.json>
//
// A scenario is {previews: [answer…], steps: [step…]}. Each read of the
// preview takes the next answer, and the last one repeats. An answer is
// {status, body} with the body as raw text, or {network: true} for a fetch
// that fails. A step is open (the drawer), approve, reject, retry (the
// drawer's Retry) or close.
"use strict";
const fs = require("fs");
const vm = require("vm");

const [pageScript, scenarioFile] = process.argv.slice(2);
const scenario = JSON.parse(fs.readFileSync(scenarioFile, "utf8"));
const id = "inc-1";
const incident = {id, state: "AWAITING_APPROVAL", approval_epoch: 2, class: "gpu-xid", target: {node: "node-a"},
  signals_seen: 1, opened_at: "2026-12-01T00:00:00Z", resource_version: 3};

// ---------- the stand-in DOM ----------
const toasts = [];
const elements = new Map();
function stub(where) {
  const store = {
    id: where, style: {}, dataset: {}, value: "", checked: false, files: [], children: [],
    classList: {add() {}, remove() {}, toggle() {}, contains: () => false},
    className: "", innerHTML: "", textContent: "",
  };
  return new Proxy(store, {
    get(t, key) {
      if (key === Symbol.toPrimitive) return () => "";
      if (typeof key === "symbol" || key === "then") return undefined;
      if (key in t) return t[key];
      if (key === "querySelectorAll") return () => [];
      return () => stub(where + "." + String(key));
    },
    set(t, key, v) {
      if (key === "textContent" && t.isToast) toasts.push(String(v));
      t[key] = v;
      return true;
    },
  });
}
const document = {
  getElementById(name) {
    if (!elements.has(name)) elements.set(name, stub("#" + name));
    return elements.get(name);
  },
  querySelector: q => stub(q),
  querySelectorAll: () => [],
  createElement(tag) {
    const el = stub("<" + tag + ">");
    if (tag === "div") el.isToast = true; // toast() sets its text on a new div
    return el;
  },
  addEventListener() {},
  body: stub("body"),
};

// ---------- the stand-in API ----------
const requests = [];
let reads = 0;
function answer(status, body) {
  return {ok: status >= 200 && status < 300, status, headers: {get: () => null}, text: async () => body, json: async () => JSON.parse(body)};
}
async function fetch(path, opts) {
  const method = (opts && opts.method) || "GET";
  const bare = path.split("?")[0];
  if (bare === "/api/v1/session") return answer(200, JSON.stringify({authenticated: true, basic: true, actor: "alice", method: "session"}));
  requests.push({method, path, body: opts && opts.body ? JSON.parse(opts.body) : null});
  if (bare === `/api/v1/incidents/${id}/impact-preview`) {
    const list = scenario.previews;
    const a = list[Math.min(reads++, list.length - 1)];
    if (a.network) throw new TypeError("Failed to fetch");
    return answer(a.status, a.body);
  }
  if (bare === `/api/v1/incidents/${id}`) return answer(200, JSON.stringify({incident, audit: []}));
  if (bare === "/api/v1/incidents") return answer(200, JSON.stringify([incident]));
  if (bare === "/api/v1/pause") return answer(200, JSON.stringify({paused: false}));
  if (method === "GET") return answer(200, "[]");
  return answer(200, "{}");
}

// ---------- run ----------
const storage = () => { const m = new Map(); return {getItem: k => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: k => m.delete(k)}; };
const steps = [];
const context = {
  document, fetch, console,
  location: {hash: "#/incidents", reload() {}, origin: "https://panel.example"},
  sessionStorage: storage(), localStorage: storage(),
  AbortController, setTimeout: () => 0, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
  prompt: () => "", confirm: () => true, alert() {},
  crypto: {randomUUID: () => "00000000-0000-4000-8000-000000000000"},
  URLSearchParams, URL, TextEncoder, TextDecoder, Promise, JSON, Math, Date, Intl, Object, Array, String, Number, Boolean, RegExp, Map, Set, Error, TypeError,
  encodeURIComponent, decodeURIComponent, isFinite, isNaN, parseInt, parseFloat,
  MutationObserver: class { observe() {} },
  FileReader: class { readAsArrayBuffer() {} readAsText() {} },
  __scenario: {id, steps: scenario.steps, html: name => String(document.getElementById(name).innerHTML || ""),
    record: s => steps.push(Object.assign(s, {decisions: requests.filter(q => q.method === "POST" && /\/(approve|reject)$/.test(q.path)).length}))},
};
context.window = context;
context.addEventListener = () => {};
context.globalThis = context;
vm.createContext(context);

// The steps run as the panel's click listener runs them: through ACTIONS
// with the data attributes as strings.
const driver = `
__scenario.done = (async () => {
  const S = __scenario;
  // boot() signs in with the stand-in session first.
  for (let i = 0; i < 1000 && !me.authenticated; i++) await Promise.resolve();
  if (!me.authenticated) throw new Error("the panel did not sign in");
  // A decision can only be pressed on an incident the list has shown.
  for (let i = 0; i < 1000 && !latestIncidents.has(S.id); i++) await Promise.resolve();
  if (!latestIncidents.has(S.id)) throw new Error("the panel did not read the list");
  // The button pressed, still in its place.
  const press = decision => {
    const el = {dataset: {action: "decide", id: S.id, decision, round: "2"}, disabled: false, getClientRects: () => [{}],
      closest: () => ({querySelectorAll: () => [el]})};
    return ACTIONS.decide(el.dataset, el);
  };
  const click = {
    open: () => ACTIONS["open-incident"]({id: S.id}),
    approve: () => press("approve"),
    reject: () => press("reject"),
    retry: () => (ACTIONS["retry-impact"] || (() => {}))({id: S.id, round: "2"}),
    close: () => ACTIONS["close-drawer"]({}),
  };
  for (const step of S.steps) {
    await click[step]();
    S.record({step, open: openIncident === S.id, impact: S.html("dImpact"), notice: S.html("dImpactNotice")});
  }
})();
`;
try {
  vm.runInContext(pageScript + "\n;\n" + driver, context, {filename: "panel"});
} catch (e) {
  process.stdout.write(JSON.stringify({fatal: String(e && e.stack || e)}));
  process.exit(0);
}
context.__scenario.done.then(
  () => process.stdout.write(JSON.stringify({requests, toasts, steps})),
  e => process.stdout.write(JSON.stringify({fatal: String(e && e.stack || e)})),
);
