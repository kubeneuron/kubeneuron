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
    setAttribute() {}, removeAttribute() {},
    dataset: {}, children: [], getBoundingClientRect: () => ({}), getClientRects: () => [], focus() {}, closest: () => null, querySelector: () => element(), querySelectorAll: () => [],
    appendChild(child) { this.innerHTML += child.innerHTML; },
  };
}

function incident(id) {
  return {id, state: "EXECUTING", class: "gpu-xid", target: {node: "worker-1"}, signals_seen: 1,
    updated_at: "2026-12-22T13:58:00Z"};
}

// Each route can return data, an HTTP status, a broken response or a
// promise. Even marked controller errors must stay out of the read status.
async function panel(view, replies = {}, errorBody = privateText) {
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
    const body = status !== 200 || data === "broken" ? errorBody : JSON.stringify(data);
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
    MutationObserver: class { observe() {} },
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
      // A button outside the drawer, still in its place.
      const el = {dataset: {action, ...data}, getClientRects: () => [{}],
        closest: where => where === "#drawer" ? null : {querySelectorAll: () => [el]}};
      events.click({target: {closest: () => el}});
      await settle();
    },
    async change(id) { events.change({target: {id}}); await settle(); },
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
  const next = {...row, state: "NEEDS_HUMAN", resource_version: 1};
  const path = "incidents/held";
  for (const status of [200, 403, 503, "timeout", "wrong ID"]) {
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
    assert.equal(badge.className, "");
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
    assert.equal(p.text("dLoadError"), "");
    p.routes[path] = new Promise(() => {});
    await p.poll();
    await p.poll();
    assert.equal(count(), before + 1);
    assert.equal(badge.className, "");
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
    if (status === "timeout") {
      await p.advance(5000);
      finish({incident: row, audit: []});
    } else if (status === "wrong ID") {
      finish({incident: {...next, id: "other"}, audit: []});
    } else {
      finish(status === 200 ? {incident: next, audit: []} : status);
    }
    await settle();
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
    assert.equal(badge.className, status === 200 ? "pill NEEDS_HUMAN" : "");
    assert.equal(p.text("dId"), row.id);
    assert.equal(p.text("dLoadError"), status === 200 || status === "wrong ID" ? "" : status === 403 ?
      "Access denied" : "Could not load the details of this incident.");
    p.routes[path] = {incident: next, audit: []};
    await p.poll();
    assert.equal(badge.className, "pill NEEDS_HUMAN");
    assert.doesNotMatch(actions.innerHTML, /data-decision=/);
  }
}

// A filter cannot contradict the drawer, but a full list can. A change of round
// matters even when the state is unchanged, in either response order.
async function drawerList() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  let newer = {...row, approval_epoch: 8, resource_version: 47};
  const path = "incidents/held";
  const preview = path + "/impact-preview";
  const detail = incident => ({incident, audit: []});
  const p = await panel("incidents", {incidents: [row], [path]: detail(row), [preview]: 404});
  function check(round) {
    assert.equal(p.text("dId"), row.id);
    assert.equal(p.$("dState").className, round ? "pill AWAITING_APPROVAL" : "");
    const actions = p.$("dActions").innerHTML;
    if (round) {
      for (const verb of ["approve", "reject"]) {
        assert(actions.includes('data-decision="' + verb + '" data-round="' + round + '"'));
      }
    } else {
      assert.doesNotMatch(actions, /data-decision=/);
      assert.equal(p.text("dImpact"), "");
    }
  }
  await p.click("open-incident", {id: row.id});
  check(7);
  await p.click("filter", {filter: "closed"});
  let finish;
  p.routes[path] = new Promise(resolve => { finish = resolve; });
  await p.poll();
  assert.equal(p.text("incRows"), "No incidents match this filter.");
  check(7);

  // The row confirmation for round 8 arrives before the old drawer GET.
  p.routes.incidents = [newer];
  p.routes[path] = detail(newer);
  await p.poll();
  check(null);
  await p.click("filter", {filter: "all"});
  assert.match(p.$("incRows").innerHTML, /data-decision="approve" data-round="8"/);
  finish(detail(row));
  await settle();
  check(null);
  await p.poll();
  check(8);

  // A list started before the last matching detail can return an older
  // version. Don't roll the drawer back or offer decisions for that row.
  p.routes.incidents = new Promise(resolve => { finish = resolve; });
  p.routes[path] = detail({...newer, resource_version: 48});
  await p.poll();
  assert.match(p.$("dActions").innerHTML, /data-version="48"/);
  finish([row]);
  await settle();
  check(8);
  assert.equal(p.text("incidentsStatus"), "Stale");
  assert.equal(p.text("incCount"), "—");
  assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
  p.routes.incidents = [{...newer, resource_version: 48}];
  await p.poll();
  checkRead(p, "incidents", "live");
  check(8);

  // A missing row invalidates the drawer even if the detail succeeds.
  p.routes.incidents = [];
  p.routes[path] = new Promise(resolve => { finish = resolve; });
  await p.poll();
  check(null);
  finish(detail(newer));
  await settle();
  check(null);
  p.routes.incidents = [newer];
  p.routes[path] = detail(newer);
  await p.poll();
  check(null); // Reappearance at v47 cannot undo v48.
  newer = {...newer, resource_version: 48};
  p.routes.incidents = [newer];
  p.routes[path] = detail(newer);
  await p.poll();
  check(8);

  // If the list flips back, wait for matching detail. Keep the original
  // request through both polls, even when the row is no longer visible.
  await p.click("filter", {filter: "closed"});
  p.routes[path] = new Promise(resolve => { finish = resolve; });
  p.routes.incidents = [{...newer, state: "NEEDS_HUMAN", resource_version: 49}];
  await p.poll();
  check(null);
  newer = {...newer, resource_version: 50};
  p.routes.incidents = [newer];
  p.routes[path] = 503;
  await p.poll();
  check(null);
  finish(detail(newer));
  await settle();
  check(8);

  // A preview that outlives the details that requested it cannot repaint.
  const current = {...newer, resource_version: 51, approval_epoch: 9};
  p.routes.incidents = [current];
  p.routes[path] = detail(current);
  p.routes[preview] = new Promise(resolve => { finish = resolve; });
  await p.poll();
  check(9);
  const replacement = {...current, resource_version: 52};
  p.routes.incidents = [replacement];
  await p.poll();
  check(null);
  finish({unavailable: {reason: "old preview"}});
  await settle();
  check(null);
  assert.equal(p.text("dLadder"), "");
  // The late preview must not have seeded the cache for this round.
  p.routes[path] = detail(replacement);
  p.routes[preview] = {unavailable: {reason: "current preview"}};
  await p.poll();
  check(9);
  assert.match(p.text("dImpact"), /current preview/);
}

// A changed detail can arrive before the list from the same poll.
// Paint the new detail immediately, without carrying it into another drawer.
async function detailFirst() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const newer = {...row, approval_epoch: 8, resource_version: 47};
  const other = incident("other");
  for (const switchDrawer of [false, true]) {
    const p = await panel("incidents", {incidents: [row, other],
      "incidents/held": {incident: row, audit: []}, "incidents/held/impact-preview": 404,
      "incidents/other": {incident: other, audit: []}});
    await p.click("open-incident", {id: row.id});
    assert.match(p.$("dActions").innerHTML, /data-round="7"/);
    let finish;
    p.routes.incidents = new Promise(resolve => { finish = resolve; });
    p.routes["incidents/held"] = {incident: newer, audit: []};
    await p.poll();
    assert.equal(p.$("dState").className, "pill AWAITING_APPROVAL");
    assert.match(p.$("dActions").innerHTML, /data-decision="approve" data-round="8"/);
    assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
    if (switchDrawer) {
      await p.click("close-drawer");
      await p.click("open-incident", {id: other.id});
    }
    finish([newer, other]);
    await settle();
    if (switchDrawer) {
      assert.equal(p.text("dId"), other.id);
      assert.equal(p.$("dState").className, "pill EXECUTING");
      assert.doesNotMatch(p.$("dActions").innerHTML, /data-decision=/);
    } else {
      assert.match(p.$("dActions").innerHTML, /data-decision="approve" data-round="8"/);
    }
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
  const next = {...row, approval_epoch: 8, resource_version: 1};
  fresh({incident: next});
  await settle();
  check(false);
  p.routes[path] = {incident: row};
  await p.poll();
  check(false);
  p.routes.incidents = [next];
  p.routes[path] = {incident: next};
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

async function sessionGuards() {
  async function expire(p) {
    p.routes.nodes = 401;
    await p.poll();
    assert.equal(p.$("shell").style.display, "none");
    p.routes.nodes = [];
    p.routes.session.actor = "user:bob";
  }

  // The old session already received headers. Delay its JSON body until
  // the next session has confirmed the same row and round for itself.
  let detail;
  const row = {...incident("pending"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  const list = await panel("incidents", {
    incidents: [{...row, resource_version: 47}], "incidents/pending": () => new Promise(resolve => { detail = resolve; }),
  });
  assert.doesNotMatch(list.$("incRows").innerHTML, /data-decision=/);
  await expire(list);
  list.routes.incidents = [row];
  list.routes["incidents/pending"] = {incident: row};
  await list.login();
  assert.equal(list.text("whoName"), "bob");
  assert.match(list.$("incRows").innerHTML, /data-decision="approve"/);
  detail({incident: {...row, resource_version: 47}, decision: {decision: "approve"}});
  await settle();
  assert.match(list.$("incRows").innerHTML, /data-decision="approve"/);

  // A closed drawer can still learn that the visible row has moved on.
  // A response for a previous user must not update the current user's row.
  for (const changeUser of [true, false]) {
    let finish;
    const path = "incidents/pending";
    const drawer = await panel("incidents", {incidents: [row], [path]: {incident: row}});
    drawer.routes[path] = () => new Promise(resolve => { finish = resolve; });
    await drawer.click("open-incident", {id: row.id});
    await drawer.click("close-drawer");
    drawer.routes[path] = {incident: row};
    if (changeUser) {
      await expire(drawer);
      await drawer.login();
    }
    assert.match(drawer.$("incRows").innerHTML, /data-round="7"/);
    finish({incident: {...row, resource_version: 47, approval_epoch: 8}});
    await settle();
    assert.equal(drawer.$("incRows").innerHTML.includes('data-round="7"'), changeUser);
    assert.equal(drawer.text("dActions"), "");
  }

  // A cursor from the old session must never be used in the new one.
  let page;
  const ready = await panel("readiness", {
    readiness: () => new Promise(resolve => { page = resolve; }),
  });
  await expire(ready);
  ready.routes.readiness = {items: [{node: "bob-node", decision: {state: "Eligible"}}]};
  await ready.login();
  assert.match(ready.text("readinessRows"), /bob-node/);
  const reads = () => ready.calls.filter(([route]) => route === "readiness").length;
  const before = reads();
  page({items: [], next_cursor: "alice-cursor"});
  await settle();
  assert.equal(reads(), before);
  assert.match(ready.text("readinessRows"), /bob-node/);

  // Two submissions can overlap. The second sign-in has no intervening
  // session expiry or logout to retire the first user's pending reads.
  const p = await panel("incidents", {session: {authenticated: false, basic: true}});
  let previous, second;
  p.routes.session = {authenticated: true, basic: true, actor: "user:alice"};
  p.routes.incidents = new Promise(resolve => { previous = resolve; });
  const alice = p.login();
  p.routes.login = new Promise(resolve => { second = resolve; });
  const bob = p.login();
  await alice;
  assert.equal(p.text("whoName"), "alice");
  p.routes.session = {authenticated: true, basic: true, actor: "user:bob"};
  p.routes.incidents = [incident("bob-only")];
  second({});
  await bob;
  assert.equal(p.text("whoName"), "bob");
  assert.match(p.text("incRows"), /bob-only/);
  previous([incident("alice-only")]);
  await settle();
  assert.match(p.text("incRows"), /bob-only/);
  assert.doesNotMatch(p.text("incRows"), /alice-only/);
}

async function delayedParts() {
  // Even a marked 403 with a stalled body must clear the list at once.
  const denied = await panel("incidents", {}, new Promise(() => {}));
  checkValues(denied, "incidents", true);
  denied.routes.incidents = 403;
  await denied.poll();
  checkRead(denied, "incidents", "Access denied");
  checkValues(denied, "incidents", false);
  assert.equal(denied.text("incCount"), "—");

  // An optional read can also take longer than a poll interval.
  let finish;
  const path = "provider-holds";
  const overview = await panel("overview", {[path]: new Promise(resolve => { finish = resolve; })});
  overview.routes[path] = {holds: []};
  await overview.poll();
  await overview.poll();
  assert.equal(overview.calls.filter(([key]) => key === path).length, 1);
  finish({holds: [{line: "waiting for provider"}]});
  await settle();
  assert.equal(overview.text("providerHolds"), "waiting for provider");
  await overview.poll();
  assert.equal(overview.text("providerHolds"), "");

  // Closing the drawer retires a pending preview, including a late 404.
  // It must not seed the cache when the same round is opened again.
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  const preview = "incidents/held/impact-preview";
  for (const reply of [{digest: "previous"}, 404]) {
    let late;
    const p = await panel("incidents", {incidents: [row], "incidents/held": {incident: row, audit: []},
      [preview]: new Promise(resolve => { late = resolve; })});
    await p.click("open-incident", {id: row.id});
    await p.click("close-drawer");
    late(reply);
    await settle();
    p.routes[preview] = {unavailable: {reason: "current preview"}};
    await p.click("open-incident", {id: row.id});
    assert.equal(p.calls.filter(([key]) => key === preview).length, 2);
    assert.match(p.text("dImpact"), /current preview/);
  }
}

// The drawer GET starts first, but the following list triggers a separate
// confirmation GET. Either can discover that the displayed row is obsolete.
async function rowConfirmationFirst() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const path = "incidents/held";
  const detail = incident => ({incident, audit: []});
  for (const change of [{approval_epoch: 8}, {state: "NEEDS_HUMAN"}, {}]) {
    const newer = {...row, resource_version: 47, ...change};
    const p = await panel("incidents", {incidents: [row], [path]: detail(row), [path + "/impact-preview"]: 404});
    await p.click("open-incident", {id: row.id});
    for (const id of ["incRows", "dActions"]) assert.match(p.$(id).innerHTML, /data-round="7"/);
    let list, drawer;
    p.routes.incidents = new Promise(resolve => { list = resolve; });
    p.routes[path] = new Promise(resolve => { drawer = resolve; });
    await p.poll();
    p.routes[path] = detail(newer);
    list([row]);
    await settle();
    function cleared() {
      assert.equal(p.text("dId"), row.id);
      assert.equal(p.$("dState").className, "");
      for (const id of ["dImpact", "dMeta", "dActions", "dTl"]) assert.equal(p.$(id).innerHTML, "");
      assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
      assert.match(p.$("incRows").innerHTML, /data-action="resolve" data-id="held" data-version="46"/);
    }
    cleared();
    drawer(detail(row));
    await settle();
    cleared();
    p.routes.incidents = [newer];
    await p.poll();
    assert.equal(p.$("dState").className, "pill " + newer.state);
    for (const id of ["incRows", "dActions"]) {
      if (newer.state === "NEEDS_HUMAN") assert.doesNotMatch(p.$(id).innerHTML, /data-decision=/);
      else assert(p.$(id).innerHTML.includes('data-round="' + newer.approval_epoch + '"'));
    }
  }
}

// Once a full list omits the open incident, even a newer detail must
// wait for the ID to reappear. A failed list cannot establish that.
async function drawerAfterDisappearance() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const newer = {...row, approval_epoch: 8, resource_version: 47};
  const path = "incidents/held";
  const detail = incident => ({incident, audit: []});
  for (const next of [row, newer, {...newer, state: "NEEDS_HUMAN"}]) {
    const p = await panel("incidents", {incidents: [row], [path]: detail(row), [path + "/impact-preview"]: 404});
    await p.click("open-incident", {id: row.id});
    assert.match(p.$("dActions").innerHTML, /data-round="7"/);
    function cleared() {
      assert.equal(p.text("dId"), row.id);
      assert.equal(p.$("dState").className, "");
      for (const id of ["dMeta", "dImpact", "dActions", "dTl"]) assert.equal(p.$(id).innerHTML, "");
    }
    let finish;
    p.routes[path] = new Promise(resolve => { finish = resolve; });
    p.routes.incidents = [];
    await p.poll();
    assert.equal(p.text("incidentsStatus"), "live");
    cleared();
    finish(detail(next));
    await settle();
    cleared();

    p.routes[path] = detail(next);
    p.routes.incidents = 503;
    await p.poll();
    assert.equal(p.text("incidentsStatus"), "Stale");
    cleared();

    p.routes.incidents = [next];
    await p.poll();
    assert.equal(p.text("incidentsStatus"), "live");
    assert.equal(p.$("dState").className, "pill " + next.state);
    assert.match(p.text("dMeta"), /worker-1/);
    for (const id of ["incRows", "dActions"]) {
      const actions = p.$(id).innerHTML;
      if (next.state === "NEEDS_HUMAN") assert.doesNotMatch(actions, /data-decision=/);
      else for (const verb of ["approve", "reject"]) {
        assert(actions.includes('data-decision="' + verb + '" data-round="' + next.approval_epoch + '"'));
      }
    }
    assert(p.calls.every(([, method]) => method === "GET"));
  }
}

// A temporary list failure gives no new information about the drawer.
// It must still show an independently confirmed detail, even on a phone
// where the list and its warning are behind the drawer.
async function drawerDuringListFailure() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const path = "incidents/held";
  const p = await panel("incidents", {incidents: [row], [path]: {incident: row, audit: []},
    [path + "/impact-preview"]: 404});
  await p.click("open-incident", {id: row.id});
  p.routes.incidents = 503;
  for (const state of ["AWAITING_APPROVAL", "NEEDS_HUMAN", "NEEDS_HUMAN"]) {
    const pending = state === "AWAITING_APPROVAL";
    p.routes[path] = {incident: {...row, state, resource_version: pending ? 46 : 47}, audit: []};
    await p.poll();
    assert.equal(p.text("incidentsStatus"), "Stale");
    assert.equal(p.text("incCount"), "—");
    assert.doesNotMatch(p.$("incRows").innerHTML, /data-decision=/);
    assert.equal(p.$("dState").className, "pill " + state);
    assert.match(p.text("dMeta"), /worker-1/);
    assert.equal(p.$("dActions").innerHTML.includes('data-round="7"'), pending);
    if (!pending) assert.equal(p.text("dImpact"), "no pending approval round");
  }
}

// Contradictory facts about one version cannot be ordered. Replaying
// either description must not restore controls. A new version can.
async function conflictingVersion() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const path = "incidents/held";
  for (const change of [{state: "NEEDS_HUMAN"}, {approval_epoch: 8}]) {
    const p = await panel("incidents", {incidents: [row], [path]: {incident: row, audit: []},
      [path + "/impact-preview"]: 404});
    await p.click("open-incident", {id: row.id});
    for (const update of [change, {}, {resource_version: 47}]) {
      const next = {...row, ...update};
      p.routes.incidents = [next];
      p.routes[path] = {incident: next, audit: []};
      await p.poll();
      for (const id of ["incRows", "dActions"]) {
        assert.equal(p.$(id).innerHTML.includes("data-decision="), next.resource_version === 47);
      }
    }
  }
}

// A response for the wrong ID confirms neither the requested incident
// nor the one named by that response.
async function wrongConfirmation() {
  const held = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const other = {...held, id: "other"};
  const p = await panel("incidents", {incidents: [held, other], "incidents/held": {incident: held, audit: []},
    "incidents/other": {incident: other, audit: []}, "incidents/held/impact-preview": 404});
  await p.click("open-incident", {id: held.id});
  p.routes["incidents/other"] = {incident: {...held, approval_epoch: 8, resource_version: 47}, audit: []};
  await p.poll();
  assert.match(p.$("dActions").innerHTML, /data-round="7"/);
  assert.match(p.$("incRows").innerHTML, /data-id="held" data-decision="approve"/);
  assert.doesNotMatch(p.$("incRows").innerHTML, /data-id="other" data-decision=/);
  await p.poll();
  assert.equal(p.text("incidentsStatus"), "live");
}

// A late list can be behind for one ID but ahead for another.
async function mixedList() {
  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const other = {...incident("other"), resource_version: 13};
  const path = "incidents/held";
  const p = await panel("incidents", {incidents: [other, row], [path]: {incident: row, audit: []},
    [path + "/impact-preview"]: 404});
  await p.click("open-incident", {id: row.id});
  assert.match(p.$("dActions").innerHTML, /data-round="7"/);
  p.routes.incidents = [{...other, resource_version: 12}, {...row, resource_version: 47, approval_epoch: 8}];
  await p.poll();
  assert.equal(p.text("incidentsStatus"), "Stale");
  assert.equal(p.$("dState").className, "");
  assert.doesNotMatch(p.$("dActions").innerHTML, /data-decision=/);
  p.routes.incidents = [other, row];
  await p.poll();
  assert.equal(p.text("incidentsStatus"), "Stale");
  assert.doesNotMatch(p.$("dActions").innerHTML, /data-decision=/);
}

// Whichever read discovers a new round, no old reply may restore its
// predecessor's buttons. Exercise the same source on successive polls too.
async function approvalOrder() {
  const old = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7, resource_version: 46};
  const newer = {...old, approval_epoch: 8, resource_version: 47};
  const path = "incidents/held";
  const detail = incident => ({incident, audit: []});
  const sources = ["list", "row", "drawer"];
  for (const first of sources) for (const second of sources) {
    for (const [a, b] of [[old, newer], [newer, old]]) {
      const order = first + a.approval_epoch + " then " + second + b.approval_epoch;
      const p = await panel("incidents", {incidents: [old], [path]: detail(old), [path + "/impact-preview"]: 404});
      await p.click("open-incident", {id: old.id});
      function check(round) {
        for (const id of ["incRows", "dActions"]) {
          const html = p.$(id).innerHTML;
          if (round !== 7) assert.doesNotMatch(html, /data-round="7"/, order + " " + id);
          if (round) for (const verb of ["approve", "reject"]) {
            assert(html.includes('data-decision="' + verb + '" data-round="' + round + '"'), order + " " + id);
          }
        }
      }
      check(7);

      const pending = {};
      const hold = source => () => new Promise(resolve => { pending[source] = resolve; });
      let seen = false;
      async function deliver(source, value) {
        assert(pending[source], order + " missing " + source);
        pending[source](source === "list" ? [value] : detail(value));
        delete pending[source];
        await settle();
        if (value === newer) seen = true;
        if (seen) check();
      }

      // The drawer and row share a URL. Wait for the drawer GET to
      // start before letting the list trigger a separate confirmation.
      p.routes.incidents = hold("list");
      p.routes[path] = hold("drawer");
      await p.poll();
      p.routes[path] = hold("row");
      await deliver("list", old);
      p.routes[path] = detail(old);
      if (first === "list" || second === "list") {
        p.routes.incidents = hold("list");
        await p.poll();
      }
      await deliver(first, a);
      if (first === second) {
        // Another row GET needs a list that has caught up to the first.
        p.routes.incidents = first === "row" ? [a] : hold("list");
        if (first !== "list") p.routes[path] = hold(first);
        await p.poll();
        p.routes[path] = detail(old);
        if (seen) check();
      }
      await deliver(second, b);
      for (const source of Object.keys(pending)) await deliver(source, old);

      // A later poll may still see only old data.
      p.routes.incidents = [old];
      await p.poll();
      check();
      p.routes.incidents = [newer];
      p.routes[path] = detail(newer);
      await p.poll();
      check(8);
    }
  }
}

// The quiet-install check looks for visible warnings, including ones
// with no text. Keep the empty regions hidden even before the first read.
async function warningVisibility() {
  for (const [tag, id] of markup.matchAll(/<div\b[^>]*\bid="(pauseRead|\w+Warning)"[^>]*>/g)) {
    assert.match(tag, /class="[^"]*\bhide\b/, "empty warning visible at startup: " + id);
  }
  const p = await panel("overview");
  const ids = ["overviewWarning", "reportWarning", "pauseRead"];
  function check(visible) {
    for (const id of ids) {
      const el = p.$(id);
      assert.equal(!!p.text(id), visible, id + " text");
      assert.equal(el.classList.contains("hide"), !visible, id + " visibility");
      assert(el.classList.contains("readWarning"), id + " warning style");
    }
  }
  check(false);
  const good = {...p.routes};
  p.routes.nodes = p.routes.pause = p.routes["report/recovery"] = 503;
  await p.advance(60000); // allow another recovery report
  await p.poll();
  check(true);
  Object.assign(p.routes, good);
  await p.advance(60000);
  await p.poll();
  check(false);
}

async function main() {
  await warningVisibility();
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
  await approvalOrder();
  await rowConfirmationFirst();
  await drawerAfterDisappearance();
  await drawerDuringListFailure();
  await conflictingVersion();
  await wrongConfirmation();
  await mixedList();
  await staleApproval();
  await drawerState();
  await slowDrawer();
  await drawerList();
  await detailFirst();
  await delayedParts();
  await sessionGuards();
  await slowReads();
  await readDeadline();
  await competingReads();
  await partialOverview();
  await filters();
  await sessionRead();
  await signOut();
}

if (require.main === module) main().catch(e => { console.error(e); process.exitCode = 1; });
