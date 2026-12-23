// SPDX-License-Identifier: Apache-2.0

// node testdata/panel_read.js < dist/index.html
// Run the panel unchanged. One turn drains the requests and renders that
// have answers, leaving any deliberately delayed response in flight.
"use strict";
const assert = require("node:assert/strict");
const vm = require("node:vm");
const html = require("node:fs").readFileSync(0, "utf8");
const [markup, inline] = html.split("<script>");
const script = new vm.Script(inline.split("</script>")[0], {filename: "dist/index.html"});
const settle = () => new Promise(resolve => setImmediate(resolve));
const start = Date.parse("2026-12-23T18:49:10Z");
const privateText = "https://private.example/hidden-token";

function element(className = "", text = "") {
  return {
    className, style: {}, value: "", innerHTML: text,
    set textContent(value) { this.innerHTML = String(value); },
    get textContent() { return this.innerHTML.replace(/<[^>]*>/g, " ").replace(/\s+/g, " ").trim(); },
    get classList() {
      const classes = new Set(this.className.split(/\s+/));
      const toggle = (name, set = !classes.has(name)) => {
        if (set) classes.add(name); else classes.delete(name);
        this.className = [...classes].join(" ");
        return set;
      };
      return {toggle, contains: name => classes.has(name), add: name => toggle(name, true), remove: name => toggle(name, false)};
    },
    addEventListener(name, fn) { this[name] = fn; },
    appendChild(child) { this.innerHTML += child.innerHTML; },
  };
}

function incident(id) {
  return {id, state: "EXECUTING", class: "gpu-xid", target: {node: "worker-1"}, signals_seen: 1,
    updated_at: "2026-12-22T13:58:00Z"};
}

// Each route can return data, an HTTP status, a broken response or a
// promise. Even marked controller errors must stay out of the read status.
async function panel(view, replies = {}) {
  const routes = {
    session: {authenticated: true, basic: true, method: "basic", actor: "user:alice"},
    incidents: [incident("inc-1"), incident("inc-2"), incident("inc-3")],
    nodes: [{name: "worker-1", gpus: [{uuid: "GPU-0", index: 0, model: "T4"}], agent_reporting: true}],
    pause: {paused: false}, "report/recovery": {incidents: 0}, ...replies,
  };
  const calls = [], aborted = [];
  async function fetch(url, opts) {
    const route = url.split("?")[0].replace(/^\/api\/v1\//, "");
    calls.push([route, opts.method || "GET"]);
    opts.signal?.addEventListener("abort", () => aborted.push(route));
    const data = Object.hasOwn(routes, route) ? await routes[route] : {};
    if (data === "network") throw new Error(privateText);
    const status = typeof data === "number" ? data : 200;
    const body = status !== 200 || data === "broken" ? privateText : JSON.stringify(data);
    const headers = status === 200 ? {} : {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"};
    return {ok: status === 200, status, headers: {get: key => headers[key]},
      json: async () => typeof data === "function" ? data() : JSON.parse(body), text: async () => body};
  }
  const ids = new Map();
  for (const [tag, id, text] of markup.matchAll(/<[^<>]*\bid="([^"]+)"[^<>]*>([^<]*)/g)) {
    ids.set(id, element(tag.match(/class="([^"]+)"/)?.[1], text));
  }
  const $ = id => ids.get(id);
  $("reportWindow").value = "168h";
  const events = {};
  const document = {
    getElementById: $, querySelector: () => element(), querySelectorAll: () => [], createElement: () => element(),
    addEventListener(name, fn) { events[name] = fn; },
  };
  const storage = new Map();
  const sessionStorage = {
    getItem: key => storage.get(key) ?? null, setItem: (key, val) => storage.set(key, val), removeItem: key => storage.delete(key),
  };
  let now = start;
  const timers = new Map();
  async function advance(ms) {
    now += ms;
    for (const [timer, when] of timers) {
      if (when <= now) {
        timers.delete(timer);
        timer();
      }
    }
    await settle();
  }
  class Clock extends Date {
    constructor(...args) { super(...(args.length ? args : [now])); }
    static now() { return now; }
  }
  const location = {hash: "#/" + view, reload() {}};
  const context = {
    document, location, sessionStorage, fetch, Date: Clock, URL, URLSearchParams, console,
    AbortController,
    setInterval(fn) { events.poll = fn; },
    setTimeout(fn, ms) { timers.set(fn, now + ms); return fn; },
    clearTimeout(fn) { timers.delete(fn); },
    addEventListener(name, fn) { events[name] = fn; },
  };
  context.window = context;
  script.runInNewContext(context);
  await settle();
  return {
    $, calls, routes, advance, aborted,
    async poll() { await advance(5000); events.poll(); await settle(); },
    async visit(next) { location.hash = "#/" + next; events.hashchange(); await settle(); },
    async click(action, data = {}) {
      events.click({target: {closest: () => ({dataset: {action, ...data}})}});
      await settle();
    },
    async login() { await $("pwform").submit({preventDefault() {}}); await settle(); },
    text(...names) { return names.map(id => $(id).textContent).join(" "); },
    checkPrivate() {
      for (const [id, el] of ids) assert(!el.innerHTML.includes(privateText), "response text exposed in " + id);
    },
  };
}

module.exports = {panel, settle, incident};

const failures = [403, 503, "network", "broken"];
const emptyMessage = /fleet is healthy|no incidents|no nodes registered|no activity yet/i;

function checkRead(p, view, state) {
  const mark = p.$(view + "Status");
  assert.equal(mark.textContent, state);
  assert.equal(mark.classList.contains("live"), state === "live");
  assert.equal(p.text(view + "Warning"), state === "Stale" ? "Refresh failed. Last read at 2026-12-23T18:49:15Z." : "");
  p.checkPrivate();
}

function checkValues(p, view, haveData) {
  if (view === "incidents") {
    if (haveData) {
      assert.match(p.text("incRows"), /inc-1/);
      assert.match(p.text("chips"), /Active · 3/);
    } else {
      assert.doesNotMatch(p.text("incRows"), /inc-1/);
      assert.doesNotMatch(p.text("chips"), /\d/);
      assert.match(p.text("chips"), /Active · —/);
    }
    assert.doesNotMatch(p.text("incRows"), emptyMessage);
  } else if (view === "fleet") {
    assert.equal(p.text("nodeRows").includes("worker-1"), haveData);
    assert.doesNotMatch(p.text("nodeRows"), emptyMessage);
  } else {
    assert.equal(p.text("ovSub").includes("3 incidents total"), haveData);
    assert.equal(p.text("fleetGrid").includes("worker-1"), haveData);
    assert.equal(p.text("feed").includes("gpu-xid"), haveData);
    if (!haveData) assert.doesNotMatch(p.text("stats", "ovSub"), /\d/);
    assert.doesNotMatch(p.text("feed", "fleetGrid"), emptyMessage);
  }
}

// Each list has its own badge and view. Overview combines both lists.
async function listRead(view, route, error) {
  const p = await panel(view, {[route]: error});
  const failed = error === 403 ? "Access denied" : "Read failed";
  function check(state, haveData) {
    checkRead(p, view, state);
    checkValues(p, view, haveData);
    const missing = state !== "live";
    assert.equal(p.text("incCount"), missing && route === "incidents" ? "—" : "3");
    assert.equal(p.text("nodeCount"), missing && route === "nodes" ? "—" : "1");
  }
  check(failed, false);
  const independent = route === "incidents" ? "fleet" : "incidents";
  await p.visit(independent);
  checkRead(p, independent, "live");
  checkValues(p, independent, true);
  await p.visit(view);
  check(failed, false);
  const items = route === "nodes" ? [{name: "worker-1"}] : ["inc-1", "inc-2", "inc-3"].map(incident);
  p.routes[route] = items;
  await p.poll();
  check("live", true);
  p.routes[route] = error;
  for (let retry = 0; retry < 2; retry++) {
    await p.poll();
    check(error === 403 ? failed : "Stale", error !== 403);
  }
  if (error === 403) {
    // Once access was refused, the old values cannot return on a later failure.
    p.routes[route] = 503;
    await p.poll();
    check("Read failed", false);
  }
  p.routes[route] = items;
  await p.poll();
  check("live", true);
}

async function partialOverview() {
  const p = await panel("overview", {incidents: [], nodes: []});
  await p.poll();
  checkRead(p, "overview", "live");
  let finish;
  p.routes.nodes = new Promise(resolve => { finish = resolve; });
  p.routes.incidents = 503;
  await p.poll();
  checkRead(p, "overview", "Stale");
  assert.doesNotMatch(p.text("feed", "fleetGrid"), emptyMessage);
  finish(403);
  await settle();
  checkRead(p, "overview", "Access denied");
}

// Keep receiving answers after more than one tick. The pending list
// must neither block the other input nor keep its successful results
// from contributing to Overview when the slower list catches up.
async function slowReads() {
  for (const route of ["nodes", "incidents", "pause"]) {
    let finish;
    const p = await panel("overview", {[route]: new Promise(resolve => { finish = resolve; })});
    const count = name => p.calls.filter(([key]) => key === name).length;
    await p.poll();
    await p.poll();
    assert.equal(count(route), 1, route);
    assert.equal(count(route === "nodes" ? "incidents" : "nodes"), 3);
    if (route !== "pause") checkRead(p, "overview", "Loading…");
    await p.advance(4999);
    finish(route === "pause" ? {paused: true} : route === "nodes" ? [{name: "slow-node"}] : [incident("slow-row")]);
    await settle();
    checkRead(p, "overview", "live");
    if (route === "pause") assert.equal(p.$("pauseChip").style.display, "block");
    if (route === "nodes") assert.match(p.text("fleetGrid"), /slow-node/);
    if (route === "incidents") assert.match(p.text("incRows"), /slow-row/);
    await p.advance(1);
    assert.deepEqual(p.aborted, [], "finished read was cancelled");
  }
}

// The list can move on while the same drawer is open. The next poll
// must not discard a slow answer and leave old decision buttons behind.
async function slowDrawer() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  const next = {...row, state: "NEEDS_HUMAN"};
  const path = "incidents/held";
  for (const status of [200, 403, 503, "timeout"]) {
    const p = await panel("incidents", {incidents: [row], [path]: {incident: row, audit: []},
      "incidents/held/impact-preview": 404});
    await p.click("open-incident", {id: row.id});
    const actions = p.$("dActions"), badge = p.$("dState");
    assert.match(actions.innerHTML, /data-decision="approve"/);
    assert.match(actions.innerHTML, /data-decision="reject"/);
    const count = () => p.calls.filter(([key]) => key === path).length;
    const before = count();
    let finish;
    p.routes.incidents = [next];
    p.routes[path] = new Promise(resolve => { finish = resolve; });
    await p.poll();
    assert.match(p.text("incRows"), /NEEDS.HUMAN/);
    p.routes[path] = new Promise(() => {});
    await p.poll();
    await p.poll();
    assert.equal(count(), before + 1);
    if (status === "timeout") {
      await p.advance(5000);
      finish({incident: row, audit: []});
    } else {
      finish(status === 200 ? {incident: next, audit: []} : status);
    }
    await settle();
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
    assert.equal(badge.className, status === 200 ? "pill NEEDS_HUMAN" : "");
    assert.equal(p.text("dLoadError"), status === 200 ? "" : status === 403 ?
      "Access denied" : "Could not load the details of this incident.");
    p.routes[path] = {incident: next, audit: []};
    await p.poll();
    assert.equal(badge.className, "pill NEEDS_HUMAN");
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
  }
}

async function readDeadline() {
  const never = new Promise(() => {});
  const first = await panel("overview", {nodes: never, pause: never});
  await first.advance(15000);
  checkRead(first, "overview", "Read failed");
  checkRead(first, "fleet", "Read failed");
  assert.match(first.text("pauseRead"), /Read failed/);
  assert.equal(first.text("nodeCount"), "—");

  const row = {...incident("pending"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  const p = await panel("incidents", {incidents: [row], "incidents/pending": {incident: row}});
  await p.poll();
  let late;
  p.routes.incidents = new Promise(resolve => { late = resolve; });
  await p.poll();
  await p.poll();
  await p.poll();
  await p.advance(4999);
  checkRead(p, "incidents", "live");
  assert.match(p.$("incRows").innerHTML, /data-decision="approve"/);
  await p.advance(1);
  for (const view of ["incidents", "overview"]) checkRead(p, view, "Stale");
  assert.deepEqual(p.aborted, ["incidents"]);
  assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
  assert.equal(p.text("incCount"), "—");
  p.routes.incidents = [row];
  await p.poll();
  late(401); // This response belongs to the expired request.
  await settle();
  assert.notEqual(p.$("shell").style.display, "none");
  for (const view of ["incidents", "overview"]) checkRead(p, view, "live");
  assert.match(p.$("incRows").innerHTML, /data-decision="approve"/);

  // A successful status line alone does not finish a read.
  p.routes.incidents = () => never;
  await p.poll();
  await p.advance(15000);
  assert.equal(p.text("incidentsStatus"), "Stale");
  assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
}

async function competingReads() {
  const p = await panel("overview");
  checkRead(p, "overview", "live");
  // An older success must not undo a newer refusal. Overview needs both
  // lists, so a 403 on either wins even when the other fails first.
  let finish;
  p.routes.nodes = new Promise(resolve => { finish = resolve; });
  await p.poll();
  await p.advance(15000);
  p.routes.nodes = 403;
  p.routes.incidents = 503;
  await p.poll();
  function checkRefusal() {
    checkRead(p, "overview", "Access denied");
    checkValues(p, "overview", false);
    checkRead(p, "fleet", "Access denied");
    checkValues(p, "fleet", false);
    assert.equal(p.text("nodeCount", "incCount"), "— —");
  }
  checkRefusal();
  finish([{name: "worker-1"}]);
  await settle();
  checkRefusal();
}

async function pauseRead(error) {
  const p = await panel("overview", {pause: error});
  function checkFailed() {
    assert.equal(p.$("pauseButton").style.display, "none");
    assert.equal(p.$("pauseChip").style.display, "none");
    assert.match(p.text("pauseRead"), error === 403 ? /Access denied/ : /Read failed/);
    checkRead(p, "overview", "live");
    assert.equal(p.text("incCount", "nodeCount"), "3 1");
    p.checkPrivate();
  }
  checkFailed();
  p.routes.pause = {paused: true};
  await p.poll();
  assert.equal(p.$("pauseChip").style.display, "block");
  assert.equal(p.$("pauseButton").style.display, "none");
  p.routes.pause = error;
  await p.poll();
  checkFailed();
  p.routes.pause = {paused: false};
  await p.poll();
  assert.notEqual(p.$("pauseButton").style.display, "none");
  assert.equal(p.$("pauseChip").style.display, "none");
}

async function staleApproval() {
  const row = {...incident("pending"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  const path = "incidents/pending";
  const p = await panel("incidents", {incidents: [row], [path]: {incident: row}});
  const check = pending => {
    for (const verb of ["approve", "reject"]) {
      assert.equal(p.$("incRows").innerHTML.includes('data-decision="' + verb + '"'), pending, verb);
    }
  };
  check(true);
  let old, fresh;
  p.routes[path] = new Promise(resolve => { old = resolve; });
  await p.poll();
  p.routes.incidents = 503;
  await p.poll();
  await p.poll();
  assert.equal(p.text("incidentsStatus"), "Stale");
  check(false);
  assert.equal(p.calls.filter(([name]) => name === path).length, 2);
  p.routes.incidents = [row];
  p.routes[path] = new Promise(resolve => { fresh = resolve; });
  await p.poll();
  check(false);
  old({incident: row});
  await settle();
  check(false);
  fresh({incident: {...row, approval_epoch: 8}});
  await settle();
  check(false);
  p.routes[path] = {incident: row};
  await p.poll();
  check(true);
}

async function drawerState() {
  const previous = {...incident("previous"), state: "RESOLVED"};
  const next = {...incident("next"), state: "NEEDS_HUMAN"};
  const p = await panel("incidents", {incidents: [previous, next], "incidents/previous": {incident: previous, audit: []}});
  const badge = p.$("dState");
  function checkEmpty() {
    assert.equal(p.text("dId"), next.id);
    assert.equal(badge.textContent, "");
    assert.equal(badge.className, "", "an empty pill still draws a status dot");
    for (const key of ["dActions", "dMeta", "dImpactNotice", "dImpact", "dLadder", "dClosed", "dTl"]) {
      assert.equal(p.$(key).innerHTML, "", key);
    }
    assert.equal(p.$("dImpactNotice").style.display, "none");
  }
  await p.click("open-incident", {id: previous.id});
  assert.equal(badge.className, "pill RESOLVED");
  p.$("dImpactNotice").style.display = "block";
  p.$("dImpactNotice").textContent = "previous notice";
  let late, deny;
  p.routes["incidents/previous"] = new Promise(resolve => { late = resolve; });
  await p.poll();
  await p.click("close-drawer");
  p.routes["incidents/next"] = new Promise(resolve => { deny = resolve; });
  await p.click("open-incident", {id: next.id});
  checkEmpty();
  late({incident: previous, audit: []});
  await settle();
  checkEmpty();
  deny(403);
  await settle();
  checkEmpty();
  assert.equal(p.text("dLoadError"), "Access denied");

  p.routes["incidents/next"] = {incident: previous, audit: []};
  await p.poll();
  checkEmpty();
  p.routes["incidents/next"] = {incident: next, audit: []};
  await p.poll();
  assert.equal(badge.className, "pill NEEDS_HUMAN");
  assert.equal(badge.textContent, "NEEDS HUMAN");
  p.routes["incidents/next"] = 503;
  await p.poll();
  checkEmpty();
  p.checkPrivate();
}

async function storeWarning(key, id) {
  const warning = {paused: true, [key]: true};
  const p = await panel("overview", {pause: warning});
  await p.poll();
  assert.equal(p.$(id).style.display, "block");
  for (const failure of [503, "network"]) {
    p.routes.pause = failure;
    await p.poll();
    assert.equal(p.$("pauseChip").style.display, "block");
    assert.equal(p.$(id).style.display, "block");
    for (const name of ["pauseHeading", "pauseButton", "resumeButton"]) {
      assert.equal(p.$(name).style.display, "none", name);
    }
    assert.equal(p.text("pauseRead"), "Pause automation · Stale · Refresh failed. Last read at 2026-12-23T18:49:15Z.");
  }
  for (const failure of [403, 503]) {
    p.routes.pause = failure;
    await p.poll();
    assert.equal(p.$(id).style.display, "none");
    assert.equal(p.$("pauseChip").style.display, "none");
    assert.doesNotMatch(p.text("pauseRead"), /Stale|Last read/);
  }
  p.routes.pause = warning;
  await p.poll();
  assert.equal(p.text("pauseRead"), "");
  assert.notEqual(p.$("resumeButton").style.display, "none");
  assert.notEqual(p.$("pauseHeading").style.display, "none");
  p.routes.pause = 401;
  await p.poll();
  assert.equal(p.$("shell").style.display, "none");
  p.routes.pause = 503;
  await p.login();
  assert.equal(p.$(id).style.display, "none");
  assert.doesNotMatch(p.text("pauseRead"), /Stale|Last read/);
  p.routes.pause = warning;
  await p.poll();
  await p.click("logout");
  assert.equal(p.$("shell").style.display, "none");
}

// A request from the expired session must not fill in the next user's list,
// even if it completes after the new sign-in.
async function sessionRead() {
  for (const route of ["incidents", "nodes", "pause"]) {
    for (const first of [true, false]) {
      const p = await panel("incidents", first ? {[route]: 401} : {});
      if (!first) {
        checkRead(p, "incidents", "live");
        p.routes[route] = 401;
        await p.poll();
      }
      assert.equal(p.$("shell").style.display, "none");
      assert.equal(p.$("login").style.display, "flex");
      assert.match(p.text("loginErr"), /session ended/i);
      p.checkPrivate();
    }
  }

  let finish, rejectOldSession;
  const p = await panel("incidents", {
    incidents: new Promise(resolve => { finish = resolve; }),
    nodes: new Promise(resolve => { rejectOldSession = resolve; }),
  });
  checkRead(p, "incidents", "Loading…");
  assert.equal(p.text("incCount"), "—");
  assert.doesNotMatch(p.text("incRows"), emptyMessage);
  p.routes["report/recovery"] = 401;
  await p.visit("overview");
  assert.equal(p.$("shell").style.display, "none");
  p.routes.incidents = [incident("new-session")];
  p.routes.nodes = [];
  p.routes["report/recovery"] = {incidents: 0};
  p.routes.session.actor = "user:bob";
  await p.login();
  await p.visit("incidents");
  assert.equal(p.text("whoName"), "bob");
  checkRead(p, "incidents", "live");
  assert.match(p.text("incRows"), /new-session/);
  finish([incident("old-session"), incident("another-old")]);
  await settle();
  assert.match(p.text("incRows"), /new-session/);
  assert.doesNotMatch(p.text("incRows"), /old-session/);
  assert.equal(p.text("incCount"), "1");
  rejectOldSession(401);
  await settle();
  assert.notEqual(p.$("shell").style.display, "none");
  assert.equal(p.text("whoName"), "bob");
}

async function filters() {
  const p = await panel("incidents");
  await p.click("filter", {filter: "closed"});
  assert.equal(p.text("incCount"), "3");
  assert.equal(p.text("incRows"), "No incidents match this filter.");
  p.routes.incidents = 403;
  await p.poll();
  await p.click("filter", {filter: "active"});
  checkRead(p, "incidents", "Access denied");
  checkValues(p, "incidents", false);
  p.routes.incidents = [];
  await p.poll();
  assert.equal(p.text("incCount"), "0");
  assert.equal(p.text("incRows"), "No incidents match this filter.");
  await p.click("filter", {filter: "all"});
  assert.equal(p.text("incRows"), "No incidents to show.");
}

async function signOut() {
  // The old narrow layout hid the only container with the actor and button.
  assert(!/\.userbox\s*\{[^}]*display\s*:\s*none/i.test(markup), "narrow layout hides Sign out");
  assert(/<aside>[\s\S]*?id="whoName"[\s\S]*?data-action="logout"[\s\S]*?<\/aside>/.test(markup), "actor or Sign out missing");
  const p = await panel("fleet", {nodes: 403});
  assert.equal(p.text("whoName"), "alice");
  let finish;
  p.routes.nodes = new Promise(resolve => { finish = resolve; });
  await p.poll();
  await p.click("logout");
  assert.deepEqual(p.calls.at(-1), ["logout", "POST"]);
  finish([{name: "after-logout"}]);
  await settle();
  await p.advance(15000);
  assert.doesNotMatch(p.text("nodeRows"), /after-logout/);
}

async function main() {
  // The first paint precedes the first successful fetch.
  assert(!/class="live"[^>]*>live</.test(markup), "live before a read");
  assert(!/id="(?:node|inc)Count">0</.test(markup), "zero badge before a read");
  assert(!/the fleet is healthy/i.test(html), "empty list called healthy");
  for (const error of failures) {
    for (const [view, route] of [["overview", "incidents"], ["overview", "nodes"], ["incidents", "incidents"], ["fleet", "nodes"]]) {
      try { await listRead(view, route, error); }
      catch (e) { throw new Error(view + " /" + route + " " + error, {cause: e}); }
    }
    await pauseRead(error);
  }
  await storeWarning("store_older", "storeOlder");
  await storeWarning("store_other", "storeOther");
  await staleApproval();
  await drawerState();
  await slowDrawer();
  await slowReads();
  await readDeadline();
  await competingReads();
  await partialOverview();
  await filters();
  await sessionRead();
  await signOut();
}

if (require.main === module) main().catch(e => { console.error(e); process.exitCode = 1; });
