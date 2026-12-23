// SPDX-License-Identifier: Apache-2.0

// node testdata/panel_sections.js < dist/index.html
"use strict";
const assert = require("node:assert/strict");
const {panel, settle, incident} = require("./panel_read.js");

const lists = [
  ["readiness", "readiness", "readinessRows", "readinessWarning", "readyCluster"],
  ["operations", "candidates", "candidateRows", "candidatesWarning", "opsTenant"],
  ["operations", "health-checks", "healthRows", "healthWarning", "opsCluster"],
  ["operations", "simulations", "simulationRows", "simulationsWarning", "opsTenant"],
  ["autonomy", "autonomy/plans", "autonomyRows", "autonomyWarning"],
  ["audit", "audit-events", "auditRows", "auditWarning", "auditTenant"],
];
const operations = lists.filter(([view]) => view === "operations");
const failures = [403, 503, "network", "broken"];

function sample(route, name) {
  const item = {
    readiness: {node: name, decision: {state: "Eligible"}},
    candidates: {id: name, state: "uploaded"},
    "health-checks": {id: name, state: "queued"},
    simulations: {id: name, decision: {state: "Eligible"}},
    "autonomy/plans": {id: name, state: "Draft"},
    "audit-events": {resource_id: name, kind: "incident"},
  }[route];
  if (route === "readiness") return {items: [item, {node: "no-gpu-worker", decision: {state: "NotApplicable"}}]};
  // The other lists include a command under the table. A refusal must
  // also clear that line, which can contain the prior query and cursor.
  return {items: [item], next_cursor: "older"};
}

function signedOut(p, route) {
  assert.equal(p.$("shell").style.display, "none", route);
  assert.equal(p.$("login").style.display, "flex", route);
  p.checkPrivate();
}

async function checkList([view, route, rows, warning, filter]) {
  const status = p => view === "readiness" ? p.text("readinessStatus", warning) : p.text(warning);
  const latest = warning.replace(/Warning$/, "Latest");
  function noResult(p, error) {
    assert.match(status(p), error === 403 ? /Access denied/ : /Read failed/, route);
    assert.doesNotMatch(status(p), /Stale|Last read|\blive\b/i, route);
    assert.doesNotMatch(p.text(rows), /saved-row|new-row|no (candidate|health|simulation|autonomy|audit|managed|node)/i, route);
    if (view === "readiness") {
      assert.doesNotMatch(p.text("readinessStats"), /\d/);
      assert.equal(p.text("readinessNoGPUs"), "");
    } else assert.equal(p.text(latest), "", route);
    p.checkPrivate();
  }
  function recovered(p, row = /saved-row/) {
    assert.match(p.text(rows), row, route);
    assert.doesNotMatch(status(p), /failed|denied|stale|last read/i, route);
    if (view === "readiness") {
      assert.match(p.text("readinessStatus"), /\blive\b/i);
      assert.match(p.text("readinessNoGPUs"), /no-gpu-worker/);
    } else assert.match(p.text(latest), /kubeneuronctl/, route);
    p.checkPrivate();
  }
  function stale(p) {
    assert.match(p.text(rows), /saved-row/, route);
    assert.match(status(p), /Stale/, route);
    assert.match(status(p), /Refresh failed\. Last read at 2026-12-23T18:49:15Z\./, route);
    assert.doesNotMatch(status(p), /\blive\b/i, route);
    p.checkPrivate();
  }
  // A successful HTTP status is insufficient when the reply lacks a list.
  for (const failure of [...failures, {error: "missing list"}, {items: null}, {items: "malformed"}]) {
    const p = await panel(view, {[route]: failure});
    noResult(p, failure);
    p.routes[route] = sample(route, "saved-row");
    await p.poll();
    recovered(p);
    p.routes[route] = failure;
    await p.poll();
    if (failure === 403) {
      noResult(p, failure);
      // A later outage must not restore data removed by the refusal.
      p.routes[route] = 503;
      await p.poll();
      noResult(p, 503);
    } else {
      stale(p);
      // A second failed refresh must keep the original time.
      await p.poll();
      stale(p);
      if (failure === 503) {
        p.routes[route] = 403;
        await p.poll();
        noResult(p, 403);
      }
    }
    p.routes[route] = sample(route, "new-row");
    await p.poll();
    recovered(p, /new-row/);
    assert.doesNotMatch(p.text(rows), /saved-row/, route);
    if (filter) {
      p.$(filter).value = "different";
      p.routes[route] = 503;
      await p.poll();
      noResult(p, 503);
    }
  }
  const empty = await panel(view, {[route]: {items: []}});
  assert.match(empty.text(rows), /\bno /i, route);
  assert.doesNotMatch(status(empty), /failed|denied|stale|loading/i, route);
  empty.routes[route] = 503;
  await empty.poll();
  assert.match(status(empty), /Stale/, route);
  assert.doesNotMatch(empty.text(rows), /\bno /i, route);
  signedOut(await panel(view, {[route]: 401}), route);
  const p = await panel(view, {[route]: sample(route, "saved-row")});
  recovered(p);
  p.routes[route] = 401;
  await p.poll();
  signedOut(p, route);
}

// Discard a partial readiness listing when a subsequent page fails.
async function interruptedList() {
  const p = await panel("readiness", {readiness: sample("readiness", "saved-row")});
  const first = {...sample("readiness", "partial-row"), next_cursor: "next"};
  for (const failure of [503, 403]) {
    const pages = [first, failure];
    Object.defineProperty(p.routes, "readiness", {configurable: true, get: () => pages.shift()});
    await p.poll();
    assert.equal(pages.length, 0);
    assert.doesNotMatch(p.text("readinessRows"), /partial-row/);
    if (failure === 403) {
      assert.equal(p.text("readinessStatus"), "Access denied");
      assert.doesNotMatch(p.text("readinessRows"), /saved-row/);
    } else {
      assert.equal(p.text("readinessStatus"), "Stale");
      assert.match(p.text("readinessRows"), /saved-row/);
    }
    p.checkPrivate();
  }
}

async function slowList([view, route, rows, warning, filter]) {
  let finish;
  const p = await panel(view, {[route]: new Promise(resolve => { finish = resolve; })});
  await p.poll();
  await p.poll();
  assert.equal(p.calls.filter(([path]) => path === route).length, 1, route);
  finish(sample(route, "delayed-result"));
  await settle();
  assert.match(p.text(rows), /delayed-result/, route);

  p.routes[route] = new Promise(resolve => { finish = resolve; });
  await p.poll();
  if (filter && view !== "readiness") {
    p.$(filter).value = "new-scope";
    p.routes[route] = sample(route, "new-result");
    await p.poll();
    assert.match(p.text(rows), /new-result/);
    finish(sample(route, "old-filter"));
    await settle();
    assert.doesNotMatch(p.text(rows), /old-filter/);
  } else {
    await p.advance(15000);
    assert.match(p.text(warning), /Refresh failed/);
    p.routes[route] = sample(route, "recovered");
    await p.poll();
    assert.match(p.text(rows), /recovered/);
  }
}

async function changeDuringRead() {
  const p = await panel("readiness", {readiness: sample("readiness", "saved-row")});
  assert.match(p.text("readinessRows"), /saved-row/);
  let finish;
  p.routes.readiness = new Promise(resolve => { finish = resolve; });
  await p.poll();
  p.$("readyCluster").value = "different";
  p.routes.readiness = 503;
  await p.click("refresh-readiness");
  assert.doesNotMatch(p.text("readinessRows"), /saved-row/);
  assert.doesNotMatch(p.text("readinessStats"), /\d/);
  assert.equal(p.text("readinessNoGPUs"), "");
  assert.doesNotMatch(p.text("readinessStatus"), /live/i);
  finish(sample("readiness", "previous-filter"));
  await settle();
  assert.equal(p.text("readinessStatus"), "Read failed");
  assert.doesNotMatch(p.text("readinessRows"), /saved-row|previous-filter/);
  assert.doesNotMatch(p.text("readinessStats"), /\d/);
  p.checkPrivate();
}

async function checkOperations() {
  // One failed list must not suppress updates in another, or the optional hint.
  for (const [, failed] of operations) {
    const p = await panel("operations", {[failed]: 503, "runtime-config": {execution_mode: "dry-run"}});
    for (const [, route] of operations) if (route !== failed) p.routes[route] = sample(route, "other-row");
    await p.poll();
    for (const [, route, rows, warning] of operations) {
      if (route === failed) continue;
      assert.match(p.text(rows), /other-row/, route);
      assert.doesNotMatch(p.text(warning), /failed|denied|stale/i, route);
    }
    assert(!p.$("healthDryRun").classList.contains("hide"));
    p.checkPrivate();
  }
  const replies = Object.fromEntries(operations.map(([, route]) => [route, sample(route, "saved-row")]));
  for (const failure of failures) {
    const p = await panel("operations", {...replies, "runtime-config": failure});
    assert(p.$("healthDryRun").classList.contains("hide"));
    p.routes["runtime-config"] = {execution_mode: "dry-run"};
    await p.poll();
    assert(!p.$("healthDryRun").classList.contains("hide"));
    p.routes["runtime-config"] = failure;
    await p.poll();
    assert(p.$("healthDryRun").classList.contains("hide"));
    for (const [, route, rows, warning] of operations) {
      assert.match(p.text(rows), /saved-row/, route);
      assert.doesNotMatch(p.text(warning), /failed|denied|stale/i, route);
    }
    p.checkPrivate();
  }
  signedOut(await panel("operations", {"runtime-config": 401}), "runtime-config");
  const p = await panel("operations", replies);
  p.routes["runtime-config"] = 401;
  await p.poll();
  signedOut(p, "runtime-config");

  // A late success must not re-enable the hint after a later refusal.
  let finish;
  const late = await panel("operations", {"runtime-config": new Promise(resolve => { finish = resolve; })});
  await late.advance(15000);
  late.routes["runtime-config"] = 403;
  await late.poll();
  finish({execution_mode: "dry-run"});
  await settle();
  assert(late.$("healthDryRun").classList.contains("hide"));
  late.checkPrivate();
}

// A write must start a fresh read even when the preceding poll has
// no answer. The late answer must not undo what the new read painted.
async function writeDuringPoll(view, before, after, action, data, path, check) {
  const p = await panel(view, before);
  let finish;
  const delayed = new Promise(resolve => { finish = resolve; });
  const paths = Object.keys(after);
  for (const route of paths) p.routes[route] = delayed.then(() => before[route]);
  const start = p.calls.length;
  await p.poll();
  for (const route of paths) assert(p.calls.slice(start).some(([path]) => path === route), route);
  Object.assign(p.routes, after);
  if (view === "autonomy") p.$("autonomyJSON").value = "{}";
  await p.click(action, data);
  assert.deepEqual(p.calls.filter(([, method]) => method === "POST"), [[path, "POST"]]);
  check(p);
  finish();
  await settle();
  check(p);
}

async function writes() {
  await writeDuringPoll("overview", {pause: {paused: false}}, {pause: {paused: true}},
    "pause", {}, "pause", p => {
      assert.equal(p.$("pauseChip").style.display, "block");
      assert.equal(p.$("pauseButton").style.display, "none");
    });

  const row = {...incident("held"), state: "AWAITING_APPROVAL", approval_epoch: 7};
  await writeDuringPoll("incidents", {incidents: [row], "incidents/held": {incident: row}},
    {incidents: [{...row, state: "NEEDS_HUMAN", resource_version: 1}]},
    "decide", {id: row.id, decision: "reject", round: "7"}, "incidents/held/reject",
    p => assert.match(p.text("incRows"), /NEEDS HUMAN/));

  const results = name => Object.fromEntries(operations.map(([, route]) => [route, sample(route, name)]));
  await writeDuringPoll("operations", results("before"), results("after"),
    "create-preview", {id: "before"}, "candidates/before/preview", p => {
      for (const [, route, rows] of operations) assert.match(p.text(rows), /after/, route);
    });

  const plans = "autonomy/plans";
  await writeDuringPoll("autonomy", {[plans]: sample(plans, "before")}, {[plans]: sample(plans, "after")},
    "create-autonomy-plan", {}, plans, p => assert.match(p.text("autonomyRows"), /after/));
}

(async () => {
  for (const list of lists) await checkList(list);
  for (const list of lists) await slowList(list);
  await interruptedList();
  await changeDuringRead();
  await checkOperations();
  await writes();
})().catch(error => { console.error(error); process.exitCode = 1; });
