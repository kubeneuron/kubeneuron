// SPDX-License-Identifier: Apache-2.0

// node testdata/panel_parts.js < dist/index.html
"use strict";
const assert = require("node:assert/strict");
const {panel, settle} = require("./panel_read.js");

const failures = [403, 503, "network", "broken"];
const message = error => error === 403 ? "Access denied" : "Read failed";
const report = "report/recovery";
const result = id => ({incidents: 1, incident_details: [{id, node: "worker-1"}]});

// The optional lines and recovery report are separate from the two lists
// behind the Overview counts. Some are read only once a minute.
const optional = [
  ["notification-drops", "notificationDrops", {queue_full: {count: 7}}, "no room in queue: 7"],
  ["inventory-summary", "gpuVisibility", {diagnosticText: "check-driver"}, "check-driver"],
  ["provider-holds", "providerHolds", {holds: [{line: "waiting-for-cloud"}]}, "waiting-for-cloud"],
];
const overview = Object.fromEntries(optional.map(([route, , value]) => [route, value]));
overview[report] = result("report-row");

async function minute(p) {
  for (let i = 0; i < 12; ++i) await p.poll();
}

function unaffected(p, except) {
  assert.equal(p.text("overviewStatus"), "live");
  assert.equal(p.text("incCount", "nodeCount"), "3 1");
  if (except !== report) assert.match(p.text("recoveryReport"), /report-row/);
  for (const [route, id, , token] of optional) {
    if (route !== except) assert(p.text(id).includes(token), route);
  }
  p.checkPrivate();
}

async function checkOptional([route, id, value, token], error) {
  const p = await panel("overview", {...overview, [route]: error});
  function failed() {
    assert(p.text(id).includes(message(error)), route);
    assert(!p.text(id).includes(token), route);
    unaffected(p, route);
  }
  failed();
  for (const reply of [value, error, value, 404]) {
    p.routes[route] = reply;
    await minute(p);
    if (reply === value) unaffected(p);
    else if (reply === 404) {
      // An older controller may lack this endpoint.
      assert.equal(p.text(id), "", route);
      assert.equal(p.$(id).style.display, "none", route);
      unaffected(p, route);
    } else failed();
  }
}

async function checkReport(error) {
  const p = await panel("overview", {...overview, [report]: error});
  function cleared() {
    assert.equal(p.text("recoveryReport"), message(error));
    assert.doesNotMatch(p.text("reportWarning"), /Stale|Last read/);
    unaffected(p, report);
  }
  cleared();
  p.routes[report] = overview[report];
  await minute(p);
  unaffected(p);
  assert.equal(p.text("reportWarning"), "");
  p.routes[report] = error;
  await minute(p);
  if (error === 403) cleared();
  else {
    assert.match(p.text("reportWarning"), /Stale.*Refresh failed\. Last read at 2026-12-23T18:50:10Z\./);
    unaffected(p);
  }
  // A different window must never inherit the first window's result.
  p.$("reportWindow").value = "24h";
  await p.change("reportWindow");
  cleared();
  p.routes[report] = result("new-window");
  await minute(p);
  assert.match(p.text("recoveryReport"), /new-window/);
  assert.doesNotMatch(p.text("recoveryReport"), /report-row/);
  assert.equal(p.text("reportWarning"), "");
  unaffected(p, report);
}

// Keep non-empty report rows under Stale. Empty claims can only be made
// on a successful read, for both actual and simulated incidents.
async function emptyReport() {
  const empty = {incidents: 0};
  const actual = result("actual-row"), simulated = result("simulated-row");
  for (const data of [empty, {...actual, simulated: empty}, {...empty, simulated}]) {
    const p = await panel("overview", {...overview, [report]: data});
    assert.match(p.text("recoveryReport"), /No incidents in this window/);
    p.routes[report] = 503;
    await minute(p);
    assert.match(p.text("reportWarning"), /Stale/);
    const text = p.text("recoveryReport");
    assert.doesNotMatch(text, /No incidents in this window/);
    assert.equal(text.includes("actual-row"), !!data.incidents);
    assert.equal(text.includes("simulated-row"), !!data.simulated?.incidents);
    unaffected(p, report);
  }
}

const details = [
  ["operations", "show-preview", "previewDetail", "candidates/item/preview"],
  ["autonomy", "show-autonomy", "autonomyDetail", "autonomy/plans/item"],
  ["autonomy", "show-autonomy", "autonomyDetail", "autonomy/plans/item/rollout"],
];
const detailRoutes = Object.fromEntries(details.map(([, , , route]) => [route, {id: "saved-detail"}]));
detailRoutes.candidates = detailRoutes["autonomy/plans"] = {items: [{id: "item"}]};

async function checkDetail([view, action, id, route], error) {
  const p = await panel(view, {...detailRoutes, [route]: error});
  for (const reply of [error, {id: "received-detail"}, error, {id: "received-detail"}]) {
    p.routes[route] = reply;
    await p.click(action, {id: "item"});
    if (reply === error) assert.equal(p.text(id), message(error), route);
    else {
      assert.match(p.text(id), /received-detail/, route);
      assert.doesNotMatch(p.text(id), /Access denied|Read failed/, route);
    }
    p.checkPrivate();
  }
  if (route.endsWith("/rollout")) {
    p.routes[route] = 404;
    await p.click(action, {id: "item"});
    assert.match(p.text(id), /saved-detail/);
    assert.doesNotMatch(p.text(id), /received-detail/);
    p.checkPrivate();
  }
}

// Losing permission to read the list clears the displayed detail and
// invalidates a detail request already in flight, even after list recovery.
async function refusedList([view, action, id, route]) {
  const list = view === "operations" ? "candidates" : "autonomy/plans";
  const p = await panel(view, {...detailRoutes});
  await p.click(action, {id: "item"});
  assert.match(p.text(id), /saved-detail/);
  let finish;
  p.routes[route] = new Promise(resolve => { finish = resolve; });
  await p.click(action, {id: "item"});
  p.routes[list] = 403;
  await p.poll();
  assert.doesNotMatch(p.text(id), /saved-detail/, route);
  p.routes[list] = detailRoutes[list];
  await p.poll();
  finish({id: "late-detail"});
  await settle();
  assert.doesNotMatch(p.text(id), /saved-detail|late-detail/, route);
  p.routes[route] = {id: "fresh-detail"};
  await p.click(action, {id: "item"});
  assert.match(p.text(id), /fresh-detail/);
  p.checkPrivate();
}

async function expired([view, action, , route]) {
  const p = await panel(view, {...overview, ...detailRoutes, [route]: 401});
  if (action) await p.click(action, {id: "item"});
  assert.equal(p.$("shell").style.display, "none", route);
  assert.equal(p.$("login").style.display, "flex", route);
  p.checkPrivate();
}

// Neither an old reply nor a late 401 can change the new user's view.
async function changeSession([view, action, id, route], late) {
  let finish;
  const p = await panel(view, {...overview, ...detailRoutes,
    [route]: new Promise(resolve => { finish = resolve; })});
  if (action) await p.click(action, {id: "item"});
  p.routes.pause = 401;
  await p.poll();
  assert.equal(p.$("shell").style.display, "none");
  p.routes.session.actor = "user:bob";
  p.routes.pause = {paused: false};
  p.routes[route] = action ? {id: "new-session"} : overview[route];
  await p.login();
  if (action) {
    assert.equal(p.text(id), "");
    await p.click(action, {id: "item"});
    assert.match(p.text(id), /new-session/);
  } else unaffected(p);
  const before = p.text(id);
  finish(late);
  await settle();
  assert.equal(p.$("login").style.display, "none");
  assert.equal(p.text("whoName"), "bob");
  assert.equal(p.text(id), before, route);
  if (!action) unaffected(p);
  p.checkPrivate();
}

(async () => {
  for (const error of failures) {
    for (const part of optional) await checkOptional(part, error);
    await checkReport(error);
    for (const part of details) await checkDetail(part, error);
  }
  await emptyReport();
  // A missing count must never be rendered as an empty window.
  for (const data of [{}, {incidents: 1, simulated: {}}, {incidents: -1}, {incidents: "0"}]) {
    await checkReport(data);
  }
  for (const part of details) {
    await refusedList(part);
    await expired(part);
    await changeSession(part, {id: "old-session"});
  }
  for (const [route, id] of [...optional, [report, "recoveryReport"]]) {
    const part = ["overview", "", id, route];
    await expired(part);
    await changeSession(part, route === report ? result("old-session") : 401);
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
