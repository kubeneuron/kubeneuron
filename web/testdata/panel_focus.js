// SPDX-License-Identifier: Apache-2.0
//
// node testdata/panel_focus.js <case> < dist/index.html
//
// Runs the panel unchanged on the document of panel_dom.js and works it with
// the keyboard. The cases are listed at the end; without an argument the
// names are printed, one per line.
"use strict";
const assert = require("node:assert/strict");
const vm = require("node:vm");
const {createDocument} = require("./panel_dom.js");
const settle = () => new Promise(resolve => setImmediate(resolve));

const incident = (id, more = {}) => ({id, state: "EXECUTING", class: "gpu-xid", target: {node: "worker-1", gpu_uuid: "GPU-a"},
  signals_seen: 1, opened_at: "2026-12-22T13:00:00Z", updated_at: "2026-12-22T13:58:00Z", resource_version: 3, ...more});
const waiting = id => incident(id, {state: "AWAITING_APPROVAL", approval_epoch: 2});

async function panel(html, view = "incidents", more = {}) {
  const [markup, inline] = html.split("<script>");
  const document = createDocument(markup.slice(markup.indexOf("<body>") + 6));
  const routes = {
    session: {authenticated: true, basic: true, method: "basic", actor: "user:alice"},
    incidents: [waiting("inc-1"), incident("inc-2"), incident("inc-3")],
    nodes: [{name: "worker-1", gpus: [{uuid: "GPU-a", index: 0, model: "T4"}], agent_reporting: true}],
    pause: {paused: false}, "report/recovery": {incidents: 0}, impact: {schema: "impact-preview/v1", digest: "sha256:cur", unavailable: null}, ...more,
  };
  const sent = [];
  async function fetch(url, opts = {}) {
    const route = url.split("?")[0].replace(/^\/api\/v1\//, "");
    const one = route.match(/^incidents\/([^/]+)$/);
    if ((opts.method || "GET") !== "GET") sent.push({route, body: JSON.parse(opts.body)});
    let data = {};
    if (route === "incidents") await routes.list;
    if (route.endsWith("/impact-preview")) data = routes.impact;
    else if (one) {
      await routes.detail;
      const found = routes.incidents.find(i => i.id === one[1]);
      data = found ? {incident: found, audit: []} : 404;
    }
    else if (Object.hasOwn(routes, route)) data = routes[route];
    data = await data;
    const status = typeof data === "number" ? data : 200;
    return {ok: status === 200, status, headers: {get: name => status !== 200 && routes.marked?.[name] || null},
      json: async () => { await routes.body; return data; }, text: async () => { await routes.body; return "refused inc-1"; }};
  }
  const events = {};
  const storage = {getItem: () => null, setItem() {}, removeItem() {}};
  let hash = "#/" + view;
  const context = {
    document, sessionStorage: storage, localStorage: storage, fetch, URL, URLSearchParams, console,
    MutationObserver: document.MutationObserver, crypto: {randomUUID: () => "00000000-0000-4000-8000-000000000000"},
    location: {get hash() { return hash; }, set hash(h) { hash = h; setImmediate(() => events.hashchange()); }, reload() {}},
    AbortController, setInterval(fn) { events.poll = fn; }, setTimeout() {}, clearTimeout() {},
    addEventListener(name, fn) { events[name] = fn; }, prompt: () => { throw new Error("not asked for a reason"); },
  };
  context.window = context;
  vm.createContext(context);
  vm.runInContext(inline.split("</script>")[0], context, {filename: "dist/index.html"});
  await settle();
  const p = {
    document, routes, sent, context,
    $: id => document.getElementById(id),
    get focus() { return document.activeElement; },
    async press(key, shift) { document.press(key, shift); await settle(); await settle(); },
    async click(el) { document.click(el); await settle(); await settle(); },
    async poll() { events.poll(); await settle(); await settle(); },
    button: (box, action, id) => p.$(box).querySelectorAll("button")
      .find(b => b.dataset.action === action && (!id || b.dataset.id === id)),
    isOpen: () => p.$("drawer").classList.contains("open"),
    at(want, when) { assert(p.focus === want, `${when}: the focus is on ${describe(p.focus)}, want ${describe(want)}`); },
  };
  return p;
}
const describe = el => el ? `<${el.tagName.toLowerCase()} id="${el.id}" ${JSON.stringify({...el.dataset})}>` : "nothing";
// tabRound presses Tab until the focus is back where it started.
async function tabRound(p, shift) {
  const seen = [];
  const first = p.focus;
  do {
    seen.push(p.focus);
    await p.press("Tab", shift);
    assert(seen.length < 200, "Tab does not come round");
  } while (p.focus !== first && p.focus !== p.document.body);
  return seen;
}
async function openByKey(p, id = "inc-1", box = "incRows") {
  const link = p.button(box, "open-incident", id);
  assert(link, "no keyboard way to open " + id + " in " + box);
  link.focus();
  await p.press("Enter");
  assert(p.isOpen(), "Enter on the incident ID did not open the drawer");
  return link;
}

const cases = {
  // Enter on the ID opens the drawer on its heading, never on a decision.
  async "opens by key"(html) {
    for (const [view, box] of [["incidents", "incRows"], ["overview", "feed"]]) {
      const p = await panel(html, view);
      await openByKey(p, "inc-1", box);
      p.at(p.$("dId"), view);
      assert.equal(p.$("dId").textContent, "inc-1");
      const drawer = p.$("drawer");
      assert.equal(drawer.getAttribute("role"), "dialog");
      assert.equal(drawer.getAttribute("aria-modal"), "true");
      assert.equal(p.$(drawer.getAttribute("aria-labelledby")), p.$("dId"));
      assert.equal(p.sent.length, 0);
    }
  },
  // Tab and Shift+Tab go round the open drawer.
  async "keeps Tab inside"(html) {
    for (const shift of [false, true]) {
      const p = await panel(html);
      await openByKey(p);
      await p.press("Tab", shift);
      const stops = await tabRound(p, shift);
      assert(stops.every(el => p.$("drawer").contains(el)), "Tab left the drawer: " + stops.map(describe));
      for (const action of ["close-drawer", "decide", "resolve"]) {
        assert(stops.some(el => el.dataset.action === action), "Tab does not reach " + action);
      }
      assert(p.$("shell").inert, "the page behind the drawer takes the focus");
    }
  },
  // After Escape or Close nothing of the drawer takes the focus.
  async "closed drawer takes no focus"(html) {
    for (const how of ["Escape", "Close"]) {
      const p = await panel(html);
      const before = (await tabRound(p)).length;
      await openByKey(p);
      const inside = [...p.$("drawer").descendants()].filter(el => el.tabbable);
      assert(inside.length > 3);
      if (how === "Escape") await p.press("Escape"); else { p.button("drawer", "close-drawer").focus(); await p.press("Enter"); }
      assert(!p.isOpen());
      p.at(p.button("incRows", "open-incident", "inc-1"), how);
      p.document.activeElement = p.document.body;
      const stops = await tabRound(p);
      assert(stops.length === before && !stops.some(el => p.$("drawer").contains(el)), "Tab reaches the closed drawer after " + how);
      for (const el of inside) {
        el.focus();
        assert(p.focus !== el, `${describe(el)} of the closed drawer takes the focus`);
      }
    }
  },
  // The guard in the handler: a click that reaches a button of a drawer that
  // is closed, or shows another incident, sends nothing.
  async "closed drawer sends nothing"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")]});
    let asked = 0;
    p.context.prompt = () => { asked++; return ""; };
    await openByKey(p);
    const buttons = p.$("drawer").querySelectorAll("button").filter(b => b.dataset.id);
    assert(buttons.length >= 4);
    await p.press("Escape");
    for (const b of buttons) { b.dispatch("click"); await settle(); }
    assert.equal(p.sent.length + asked, 0, "a closed drawer sent " + JSON.stringify(p.sent));
    await openByKey(p, "inc-2");
    const old = p.button("dActions", "decide");
    old.dataset.id = "inc-1";
    old.dispatch("click");
    await settle();
    assert.equal(p.sent.length, 0, "a button of another incident sent " + JSON.stringify(p.sent));
    old.dataset.id = "inc-2";
    await p.click(old);
    assert.deepEqual(p.sent.map(s => s.route), ["incidents/inc-2/approve"]);
  },
  // Approve waits for a read of the preview; the drawer closed in between.
  async "close during the approve"(html) {
    for (const close of [true, false]) {
      const p = await panel(html, "incidents", {impact: 503});
      await openByKey(p);
      let finish;
      p.routes.impact = new Promise(resolve => { finish = resolve; });
      await p.click(p.button("dActions", "decide"));
      if (close) await p.press("Escape");
      finish(404);
      await settle(); await settle();
      assert.equal(p.sent.length, close ? 0 : 1, close ? "a closed drawer sent its decision" : "an open drawer did not send its decision");
      assert.equal(p.isOpen(), !close);
    }
  },
  // Closing goes back to the incident as the list shows it now.
  async "returns the focus after refreshes"(html) {
    for (const [view, box] of [["incidents", "incRows"], ["overview", "feed"]]) {
      const p = await panel(html, view);
      for (let round = 0; round < 2; round++) {
        const old = await openByKey(p, "inc-1", box);
        await p.poll();
        assert(!old.isConnected, "the refresh did not replace the list");
        await p.press("Escape");
        p.at(p.button(box, "open-incident", "inc-1"), view);
      }
      await openByKey(p, "inc-1", box);
      p.routes.incidents = [incident("inc-2")];
      await p.poll();
      await p.press("Escape");
      p.at(p.$("view-" + view).querySelector("h1"), view + ", the incident left the list");
    }
    // Opened with a decision's button of the row, it goes back to the ID.
    const p = await panel(html);
    p.button("incRows", "decide", "inc-1").focus();
    await p.press("Enter");
    assert(p.isOpen() && p.sent.length === 0);
    p.at(p.$("dId"), "opened by the row's Approve");
    await p.press("Escape");
    p.at(p.button("incRows", "open-incident", "inc-1"), "closed");
  },
  // A refresh keeps the focus on the same control.
  async "keeps the focus over a refresh"(html) {
    const p = await panel(html);
    const pick = {
      filter: () => p.$("chips").querySelectorAll("button").find(b => b.dataset.filter === "all"),
      ID: () => p.button("incRows", "open-incident", "inc-2"),
      Resolve: () => p.button("incRows", "resolve", "inc-2"),
    };
    for (const [name, find] of Object.entries(pick)) {
      const old = find();
      old.focus();
      p.routes.incidents = p.routes.incidents.map(i => ({...i, resource_version: i.resource_version + 1})).reverse();
      for (let i = 0; i < 2; i++) await p.poll();
      assert(!old.isConnected, "the refresh did not replace " + name);
      p.at(find(), name);
    }
    // Pressing a filter keeps it focused too.
    pick.filter().focus();
    await p.press("Enter");
    p.at(pick.filter(), "the pressed filter");
    // In the drawer.
    await openByKey(p);
    p.button("dActions", "resolve").focus();
    await p.poll();
    p.at(p.button("dActions", "resolve"), "Resolve in the drawer");
  },
  // When the focused control is gone, the focus goes to no other button that
  // acts: Approve of a new round is not the button the reader was on.
  async "a new round takes no focus"(html) {
    let p = await panel(html);
    const next = [incident("inc-1", {state: "AWAITING_APPROVAL", approval_epoch: 3, resource_version: 4}), incident("inc-2")];
    p.button("incRows", "decide", "inc-1").focus();
    p.routes.incidents = next;
    await p.poll();
    p.at(p.button("incRows", "open-incident", "inc-1"), "the row");
    p = await panel(html);
    await openByKey(p);
    p.button("dActions", "decide").focus();
    p.routes.incidents = next;
    // The list drops the old round's buttons before the details are back.
    let answer;
    p.routes.detail = new Promise(resolve => { answer = resolve; });
    await p.poll();
    assert.equal(p.button("dActions", "decide"), undefined);
    p.at(p.$("dId"), "the drawer without its buttons");
    answer();
    for (let i = 0; i < 4; i++) await settle();
    assert.equal(p.button("dActions", "decide").dataset.round, "3");
    p.at(p.$("dId"), "the drawer");
    await p.press("Enter");
    assert.equal(p.sent.length, 0);
    // The drawer's own read can also be first: it puts the new round's
    // buttons in the place of the old ones at once.
    p = await panel(html);
    await openByKey(p);
    p.button("dActions", "decide").focus();
    p.routes.list = new Promise(() => {});
    p.routes.incidents = next;
    await p.poll();
    assert.equal(p.button("dActions", "decide").dataset.round, "3");
    p.at(p.$("dId"), "the drawer after its own read");
    await p.press("Enter");
    assert.equal(p.sent.length, 0);
  },
  // The list does not pull the focus back after a click elsewhere.
  async "leaves the page alone after a click"(html) {
    const p = await panel(html);
    p.button("incRows", "resolve", "inc-2").focus();
    await p.click(p.$("incidentsStatus"));
    await p.poll();
    p.at(p.document.body, "after a click on the page");
  },
  async "health check gets the focus"(html) {
    const p = await panel(html);
    await openByKey(p);
    const check = p.$("dActions").querySelectorAll("button").find(b => /health/.test(b.dataset.action));
    assert(check, "no health check button");
    check.focus();
    await p.press("Enter");
    await settle();
    assert(!p.isOpen());
    p.at(p.$("healthNode"), "the health check form");
  },
  async "an ended session closes the drawer"(html) {
    const p = await panel(html);
    await openByKey(p);
    p.routes.incidents = 401;
    await p.poll();
    assert.equal(p.$("shell").style.display, "none");
    assert(!p.isOpen() && p.$("drawer").inert, "the drawer stays over the sign-in form");
    assert(!p.$("shell").inert);
  },
  // An answer whose body is still on the way when the session ends is not
  // shown: neither the message of an action nor the text of a refusal.
  async "a late body after the session ended"(html) {
    for (const refused of [false, true]) {
      const p = await panel(html);
      p.context.prompt = () => "";
      await openByKey(p);
      let arrive;
      p.routes.body = new Promise(resolve => { arrive = resolve; });
      if (refused) {
        p.routes.marked = {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"};
        p.routes["incidents/inc-1/acknowledge"] = 409;
      }
      await p.click(p.button("dActions", "acknowledge"));
      assert.equal(p.sent.length, 1);
      assert.equal(p.$("toasts").textContent, "", "the body has not arrived yet");
      p.routes.incidents = 401;
      await p.poll();
      assert.equal(p.$("shell").style.display, "none");
      p.routes.list = new Promise(() => {}); // a new read would clear the message again
      arrive();
      await settle(); await settle();
      assert.equal(p.$("toasts").textContent, "");
      assert(!p.isOpen() && p.$("drawer").inert);
    }
  },
  // The messages of the panel lie over the whole page. The end of the session
  // removes those on the screen, and an action that ends it adds none.
  async "no message over the sign-in form"(html) {
    for (const byAction of [false, true]) {
      const p = await panel(html);
      p.context.prompt = () => "";
      await openByKey(p);
      await p.click(p.button("dActions", "acknowledge"));
      assert.equal(p.$("toasts").textContent, "acknowledged inc-1");
      if (byAction) {
        p.routes["incidents/inc-1/resolve"] = 401;
        await p.click(p.button("dActions", "resolve"));
        assert.equal(p.sent.length, 2);
      } else {
        p.routes.incidents = 401;
        await p.poll();
      }
      assert.equal(p.$("shell").style.display, "none");
      assert.equal(p.$("toasts").textContent, "");
      assert.equal(p.$("loginErr").textContent, "Your session ended. Sign in again.");
    }
  },
  // Two GPUs of one node with a long name have IDs that differ only at the
  // end. The row's button and the message after an action give the whole ID.
  async "whole incident IDs"(html) {
    const ids = ["122abcde", "345bcdef"].map(end => "inc-ecc-dbe-training-west-accelerated-reserved-capacity-pool-001-" + end);
    const p = await panel(html, "incidents", {incidents: ids.map(waiting)});
    p.context.prompt = () => "";
    for (const id of ids) {
      assert.equal(p.button("incRows", "open-incident", id).textContent, id);
      for (const action of ["acknowledge", "resolve", "decide"]) {
        await openByKey(p, id);
        await p.click(p.button("dActions", action));
        assert(p.$("toasts").textContent.includes(id), `after ${action} the message does not name ${id}: ${p.$("toasts").textContent}`);
        p.$("toasts").innerHTML = "";
        await p.press("Escape");
      }
    }
    assert.equal(p.sent.length, 6);
  },
  // The DryRun hint describes the profile selector only while the last read of
  // the runtime configuration says dry-run, also when the mode changes.
  async "DryRun hint describes the selector"(html) {
    let finish;
    const p = await panel(html, "operations", {"runtime-config": new Promise(resolve => { finish = resolve; })});
    const described = () => p.$("healthProfile").getAttribute("aria-describedby");
    assert.equal(described(), null, "before the first read");
    finish({execution_mode: "dry-run"});
    await settle();
    assert.equal(described(), "healthDryRun", "after the first read");
    for (const [answer, want] of [["enabled", null], ["dry-run", "healthDryRun"], ["paused", null], ["dry-run", "healthDryRun"], [503, null], ["dry-run", "healthDryRun"], [403, null]]) {
      p.routes["runtime-config"] = typeof answer === "number" ? answer : {execution_mode: answer};
      await p.context.loadOperations();
      await settle();
      assert.equal(described(), want, "after " + answer);
      assert.equal(p.$("healthDryRun").classList.contains("hide"), !want, "the visible hint after " + answer);
    }
  },
  // Cancel in the box for the reason sends nothing; an empty answer does.
  async "Cancel on acknowledge"(html) { await cancel(html, "acknowledge"); },
  async "Cancel on resolve"(html) { await cancel(html, "resolve"); },
};
async function cancel(html, action) {
  for (const box of ["incRows", "dActions"]) {
    const p = await panel(html);
    if (box === "dActions") await openByKey(p);
    for (const [answer, want] of [[null, 0], ["", 1], ["seen", 2]]) {
      p.context.prompt = () => answer;
      await p.click(p.button(box, action, "inc-1"));
      assert.equal(p.sent.length, want, `${action} in ${box} answered ${JSON.stringify(answer)}: sent ${JSON.stringify(p.sent)}`);
      if (want) assert.equal(p.sent.at(-1).body.reason, answer);
      if (want) assert.equal(p.sent.at(-1).route, "incidents/inc-1/" + action);
    }
  }
}

const name = process.argv[2];
if (!name) process.stdout.write(Object.keys(cases).join("\n"));
else cases[name](require("node:fs").readFileSync(0, "utf8")).catch(e => { console.error(e.message); process.exitCode = 1; });
