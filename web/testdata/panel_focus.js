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
      if (Object.hasOwn(routes, route)) data = routes[route];
      else data = found ? {incident: found, audit: [], impact_preview_digest: routes.digest} : 404;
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
    resize() { events.resize(); },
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

// What the page says when it drops a decision, and when it does so because
// another one of the round is on its way or an earlier press still waits.
const notSent = verb => `The panel did not send your ${verb} decision for inc-1. Review the incident again before deciding.`;
const onItsWay = verb => `The panel did not send your ${verb} decision for inc-1: an earlier decision for it is already on its way.`;
const stillWorking = verb => `The panel did not send your ${verb} decision for inc-1: it is still working on your earlier press for it.`;

// A decision the controller refused with a reason the drawer explains, and
// one that failed in any other way.
const refused = (verb, id = "inc-1", why = "refused inc-1") => `The controller refused this ${verb} request for ${id} (${why}). Check the incident before trying again.`;
const unconfirmed = (verb, id = "inc-1", why = "refused inc-1") => `The panel could not confirm your ${verb} decision for ${id} (${why}). Check the incident before trying again.`;

// The lines with the results of decisions, by the box a button was pressed
// in: the newest press, and the earlier ones that were answered after it.
const resultBox = {incRows: "inc", dActions: "d", view: "view"};
const told = (p, from) => p.$(resultBox[from] + "NewestResult").textContent;
const toldLate = (p, from) => p.$(resultBox[from] + "EarlierResult").textContent;

const rowButton = (p, id, verb) => p.$("incRows").querySelectorAll("button").find(b => b.dataset.id === id && b.dataset.decision === verb);
const filterButton = (p, name) => p.$("chips").querySelectorAll("button").find(b => b.dataset.filter === name);
// resultsOver answers two presses while a control at the given place has the
// focus. top is where the results are in the page.
async function resultsOver(p, name, place, first, second, top) {
  const lines = p.$("incDecisionResult"), inPage = () => lines.classList.contains("inflow");
  const tall = () => 49 * ["incNewestResult", "incEarlierResult"].filter(id => p.$(id).textContent).length;
  lines.place = () => {
    const height = tall();
    const at = inPage() ? top : Math.max(0, top);
    return {top: at, bottom: at + height, left: 100, right: 600, height};
  };
  const finish = {};
  for (const id of ["inc-1", "inc-2"]) {
    p.routes[`incidents/${id}/reject`] = new Promise(resolve => { finish[id] = resolve; });
    await p.click(rowButton(p, id, "reject"));
  }
  const focused = p.button("incRows", "acknowledge", "inc-3");
  focused.focus();
  // The browser brings the page back to its place only after the results
  // made it longer: until then the control is lower.
  let settled = 0;
  focused.place = () => {
    const lower = tall() - settled;
    return {left: 200, right: 300, height: 30, top: place.top + lower, bottom: place.bottom + lower, ...(place.right && {left: place.left, right: place.right})};
  };
  finish["inc-2"](503);
  await settle(); await settle();
  assert.equal(inPage(), first, name + ", one result");
  settled = tall();
  p.at(focused, name);
  finish["inc-1"](503);
  await settle(); await settle();
  assert.equal(inPage(), second, name + ", two results");
  p.at(focused, name);
  // With the control out of the way the next result stays in sight again.
  focused.place = () => ({left: 200, right: 300, height: 30, top: 400, bottom: 430});
  p.routes["incidents/inc-1/reject"] = 503;
  p.document.click(rowButton(p, "inc-1", "reject"));
  focused.focus();
  await settle(); await settle();
  assert.equal(inPage(), false, name + ", the next result");
}

const cases = {
  async "Step mode in the list and drawer"(html) {
    for (const [mode, label, unchecked] of [
      ["dry_run", "dry run", true], ["mixed", "partly dry run", false],
      ["live", "live", false], ["not_recorded", "not recorded", false],
      [undefined, "not recorded", false], ["unreadable", "could not be read", false],
      ["future <b>mode</b>", "future <b>mode</b>", "true"],
    ]) {
      const inc = incident("inc-1", {step_mode: mode, dry_run: mode !== "dry_run", recovery_not_checked: unchecked});
      const p = await panel(html, "incidents", {incidents: [inc], "incidents/inc-1": {incident: inc, audit: []}});
      const rows = p.$("incRows").textContent;
      assert.ok(rows.includes("Step mode so far · " + label), rows);
      assert.equal(rows.includes("Mode at open · dry run"), label === "not recorded");
      assert.equal(rows.includes("Recovery not checked"), unchecked === true);
      const summary = p.$("incRows").innerHTML;
      assert.equal(summary.includes('class="stepMode caution">Recovery not checked'), unchecked === true);
      assert.equal(summary.includes('class="stepMode caution">Step mode so far · partly dry run'), mode === "mixed");
      await openByKey(p);
      const meta = p.$("dMeta").textContent;
      assert.ok(meta.includes("Step mode so far" + label), meta);
      assert.equal(p.$("dMeta").innerHTML.includes('class="stepMode caution">partly dry run'), mode === "mixed");
      assert.equal(meta.includes("Mode at open"), mode !== "unreadable");
      if (mode !== "unreadable") assert.ok(meta.includes("Mode at open" + (inc.dry_run ? "dry run" : "live")));
      assert.equal(p.$("dUnchecked").textContent, unchecked === true ? "Recovery not checked" : "");
      if (unchecked === true) {
        p.routes["incidents/inc-1"] = 503;
        await p.poll();
        assert.ok(p.$("dLoadError").textContent);
        assert.equal(p.$("dUnchecked").textContent, "");
        p.routes["incidents/inc-1"] = {incident: inc, audit: []};
        await p.poll();
        assert.equal(p.$("dUnchecked").textContent, "Recovery not checked");
      }
      p.routes["incidents/inc-1"] = {incident: {...inc, recovery_not_checked: undefined}, audit: []};
      await p.poll();
      assert.equal(p.$("dUnchecked").textContent, "");
      await p.press("Escape");
    }
  },
  // A switch to DryRun after the incident opens leaves both the incident
  // and its audit rows marked live. Each step has its own result.
  async "Playbook progress after a switch to dry run"(html) {
    const inc = incident("inc-1", {state: "RESOLVED", dry_run: false, playbook: "repair"});
    const steps = ["cordon", "drain", "replace"];
    const audit = steps.flatMap((action, i) => {
      const wire = action === "replace" ? "platform.replace_node" : "platform." + action;
      return [
        {action, dry_run: false, actor: "policy:auto", from_state: "EVALUATING", to_state: "EXECUTING", result: "step-start: " + wire},
        {action, dry_run: false, actor: "system", from_state: "EXECUTING", to_state: i === 2 ? "VERIFYING" : "EVALUATING",
          result: "DRY-RUN: would execute " + wire + " on n1"},
      ];
    });
    audit.push({actor: "system", from_state: "VERIFYING", to_state: "RESOLVED", action: "resolve", result: "healthy"});
    const p = await panel(html, "incidents", {incidents: [inc], "incidents/inc-1": {incident: inc, audit}});
    await p.click(filterButton(p, "all"));
    await openByKey(p);
    assert.equal(p.$("dLadder").textContent, "cordon · dry rundrain · dry runreplace · dry run");
  },
  async "Playbook progress across a restart"(html) {
    for (const order of ["add", "remove"]) {
      const row = (from_state, to_state, action, result) => ({from_state, to_state, action, result, actor: "system"});
      const start = row("EVALUATING", "EXECUTING", "replace", "step-start: platform.replace_node");
      const audit = [
        row("EVALUATING", "EXECUTING", "cordon", "step-start: platform.cordon"),
        row("EXECUTING", "EVALUATING", "cordon", "step complete; evaluating next step"),
        row("EVALUATING", "EXECUTING", "drain", "step-start: platform.drain"),
        row("EXECUTING", "EVALUATING", "drain", "step complete; evaluating next step"),
        start,
        row("EXECUTING", "EVALUATING", "recover", "controller restarted mid-step; re-evaluating (idempotent action IDs)"),
      ];
      const inc = incident("inc-1", {state: "EVALUATING", playbook: "repair", step_index: 2, attempt: 1,
        [order === "add" ? "successor" : "remove_first"]: {operation: "op-1"}});
      const route = "incidents/inc-1";
      const detail = {incident: inc, audit: [...audit]};
      const p = await panel(html, "incidents", {incidents: [inc], [route]: detail});
      await openByKey(p);
      const progress = () => p.$("dLadder").textContent;
      const before = progress();
      assert.equal(before, "✓ cordon✓ drainreplace · no completion recorded");
      await p.poll();
      assert.equal(progress(), before);
      await p.press("Escape");
      await openByKey(p);
      assert.equal(progress(), before);
      const advance = async (state, entry) => {
        audit.push(entry);
        const next = {...inc, state, resource_version: p.routes.incidents[0].resource_version + 1};
        p.routes.incidents = [next];
        p.routes[route] = {incident: next, audit};
        await p.poll();
      };
      if (order === "add") {
        await advance("EXECUTING", start);
        assert.equal(progress(), "✓ cordon✓ drain◌ replace");
        await advance("VERIFYING", row("EXECUTING", "VERIFYING", "replace", "playbook complete; verifying quiet window"));
        assert.equal(progress(), "✓ cordon✓ drain✓ replace");
      } else {
        await advance("NEEDS_HUMAN", row("EVALUATING", "NEEDS_HUMAN", "escalate", "check the pool"));
        assert.equal(progress(), before);
      }
      const late = p.routes[route];
      let answer;
      p.routes[route] = new Promise(resolve => { answer = resolve; });
      await p.poll();
      await p.press("Escape");
      const focus = p.focus;
      answer(late);
      await settle();
      assert(!p.isOpen());
      p.at(focus, "late playbook progress");
      assert.deepEqual(p.sent, []);
    }
  },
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
      assert.equal(p.document.scrolledTo, null, "the refresh scrolls to " + name);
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
  // While another window is in front a browser may focus the control again
  // without an event for it. The refreshes after that keep it as well.
  async "keeps the focus while another window is in front"(html) {
    const p = await panel(html);
    p.button("incRows", "resolve", "inc-2").focus();
    p.document.inFront = false;
    for (let i = 0; i < 3; i++) {
      const old = p.button("incRows", "resolve", "inc-2");
      p.routes.incidents = p.routes.incidents.map(i => ({...i, resource_version: i.resource_version + 1})).reverse();
      await p.poll();
      assert(!old.isConnected, "the refresh did not replace the button");
      p.at(p.button("incRows", "resolve", "inc-2"), "refresh " + i);
    }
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
  // Whatever waited when the session ended goes no further, neither over the
  // sign-in form nor in the session of the next person to sign in.
  async "nothing goes on after the session ended"(html) {
    const deferred = () => { let ok, fail; const promise = new Promise((a, b) => { ok = a; fail = b; }); return {promise, ok, fail}; };
    const offline = d => d.fail(new TypeError("synthetic"));
    const work = {
      write: {ends: [d => d.ok({}), d => d.ok(409), offline], async start(p, d) {
        p.context.prompt = () => "";
        p.routes["incidents/inc-1/acknowledge"] = d.promise;
        await openByKey(p);
        await p.click(p.button("dActions", "acknowledge"));
      }},
      "row approve": {ends: [d => d.ok(404), d => d.ok({digest: "sha256:cur", unavailable: null}), offline], async start(p, d) {
        p.routes.impact = d.promise;
        await p.click(p.button("incRows", "decide", "inc-1"));
      }},
      "drawer retry": {ends: [d => d.ok({digest: "sha256:cur", unavailable: null}), offline], async start(p, d) {
        p.routes.impact = 503;
        await openByKey(p);
        p.routes.impact = d.promise;
        await p.click(p.button("dImpact", "retry-impact"));
      }},
      "plan approve": {view: "autonomy", ends: [d => d.ok({id: "p1", resource_version: 1}), d => d.ok(403), offline], async start(p, d) {
        p.context.prompt = () => "reviewer";
        p.routes["autonomy/plans/p1"] = d.promise;
        vm.runInContext('approveAutonomy("p1")', p.context);
      }},
      upload: {view: "operations", ends: [d => d.ok(new ArrayBuffer(2)), offline], async start(p, d) {
        p.$("candidateFile").files = [{name: "plan.json", arrayBuffer: () => d.promise}];
        vm.runInContext("uploadCandidate()", p.context);
      }},
    };
    for (const [name, {view, ends, start}] of Object.entries(work)) for (const end of ends) for (const how of ["poll", "sign-in"]) {
      const at = `${name}, outcome ${ends.indexOf(end)}, ${how}`;
      const p = await panel(html, view || "incidents", {"autonomy/plans": {items: []}});
      const d = deferred();
      await start(p, d);
      await settle();
      p.routes.incidents = 401;
      await p.poll();
      assert.equal(p.$("shell").style.display, "none", at);
      if (how === "sign-in") {
        p.routes.incidents = [waiting("inc-1")];
        p.routes.session = {authenticated: true, basic: true, method: "basic", actor: "user:bob"};
        await p.context.doLogin({preventDefault() {}});
        await settle(); await settle();
        assert.equal(p.$("shell").style.display, "grid", at);
      }
      p.routes.list = new Promise(() => {}); // a new read would clear a message again
      const sent = p.sent.length, asked = [], fetch = p.context.fetch;
      p.context.fetch = (...args) => { asked.push(args[0]); return fetch(...args); };
      end(d);
      for (let i = 0; i < 4; i++) await settle();
      assert.equal(p.sent.length, sent, at + " sent " + JSON.stringify(p.sent));
      assert.deepEqual(asked, [], at);
      assert.equal(p.$("toasts").textContent, "", at);
      assert(!p.isOpen() && p.$("drawer").inert, at + ": the drawer is open");
      assert.equal(p.$("shell").style.display, how === "sign-in" ? "grid" : "none", at);
      if (how === "poll") assert.equal(p.$("loginErr").textContent, "Your session ended. Sign in again.", at);
    }
  },
  // Read the actor and scope before waiting for the file. No name goes in
  // the request URL, even after a controller refuses a missing actor.
  async "upload keeps its scope"(html) {
    for (const refused of [false, true]) {
      const p = await panel(html, "operations");
      let finish;
      const bytes = new ArrayBuffer(2);
      p.$("candidateFile").files = [{name: "plan.json", arrayBuffer: () => new Promise(resolve => { finish = resolve; })}];
      p.$("opsTenant").value = "first";
      p.$("opsCluster").value = refused ? "east" : "";
      const actor = refused ? "Éva + ops/%" : "";
      p.$("candidateActor").value = " " + actor + " ";
      const asked = [], fetch = p.context.fetch;
      p.context.fetch = async (url, opts = {}) => {
        if (opts.method !== "POST") return fetch(url, opts);
        asked.push({url, opts});
        if (refused && asked.length === 1) return {ok: false, status: 400, headers: new Map(),
          text: async () => "actor is required with the static operator token\n"};
        return {ok: true, status: 200, headers: new Map(), json: async () => ({id: "upload-1"})};
      };
      vm.runInContext("uploadCandidate()", p.context);
      p.$("candidateActor").value = "another";
      p.$("opsTenant").value = "second";
      p.$("opsCluster").value = "second";
      finish(bytes);
      await settle();
      assert.equal(asked.length, 1);
      const {url, opts} = asked[0];
      const target = new URL(url, "http://panel.invalid");
      assert.equal(target.pathname, "/api/v1/candidates");
      assert.deepEqual([...target.searchParams].sort(), refused
        ? [["cluster", "east"], ["tenant", "first"]] : [["tenant", "first"]]);
      assert.equal(opts.headers["X-KubeNeuron-Actor"], encodeURIComponent(actor || "user:alice"));
      assert(opts.headers["Idempotency-Key"]);
      assert.equal(opts.headers["Content-Type"], "application/json");
      assert.equal(opts.body, bytes);
    }
  },
  // The actor is part of the selection even though the URL does not
  // change. Do not offer a page or a cursor from an unconfirmed search.
  async "audit requires confirmation of the selected actor"(html) {
    const p = await panel(html, "audit", {"audit-events": {items: []}});
    p.$("auditKind").value = "candidate";
    p.$("auditTenant").value = "training";
    p.$("auditCluster").value = "east";
    p.$("auditAction").value = "upload";
    const asked = [], fetch = p.context.fetch;
    let reply;
    p.context.fetch = async (url, opts = {}) => {
      if (!url.startsWith("/api/v1/audit-events")) return fetch(url, opts);
      asked.push({url, opts});
      return reply;
    };
    const page = (id, marker) => ({ok: true, status: 200,
      headers: new Map(marker ? [["X-KubeNeuron-Actor-Filter", marker]] : []),
      json: async () => ({items: [{kind: "candidate", resource_id: "row-" + id}], next_cursor: "cursor-" + id})});
    const read = async (actor, response) => {
      p.$("auditActor").value = " " + actor + " ";
      reply = response;
      await p.poll();
      assert.equal(asked.length, 1, "one audit GET per search");
      const {url, opts} = asked.pop();
      const target = new URL(url, "http://panel.invalid");
      assert.equal(opts.method, "GET");
      assert.equal(target.pathname, "/api/v1/audit-events");
      assert.deepEqual([...target.searchParams].sort(), [
        ["action", "upload"], ["cluster", "east"], ["kind", "candidate"], ["limit", "100"], ["tenant", "training"]]);
      assert.equal(opts.headers["X-KubeNeuron-Audit-Actor"], actor ? encodeURIComponent(actor) : undefined);
      assert.equal(opts.headers["X-KubeNeuron-Actor"], undefined);
    };
    const text = id => p.$("audit" + id).textContent;
    const actor = "Éva + ops/%";
    const current = () => {
      assert.match(text("Rows"), /row-current/);
      assert.match(text("Latest"), /--cursor cursor-current/);
      assert(text("Latest").includes("--actor '" + actor + "'"));
      assert.doesNotMatch(text("Rows") + text("Latest"), /previous|unconfirmed/);
    };
    let finish;
    await read("previous", new Promise(resolve => { finish = resolve; }));
    await read(actor, page("current", "applied"));
    current();
    finish(page("previous", "applied"));
    await settle();
    current();
    assert.equal(text("Warning"), "");
    for (const marker of [null, "ignored"]) {
      await read(actor, page("unconfirmed", marker));
      assert.match(text("Warning"), /Stale/);
      current();
    }
    await read("another", page("unconfirmed", null));
    assert.match(text("Warning"), /Read failed/);
    assert.doesNotMatch(text("Rows"), /row-/);
    assert.equal(text("Latest"), "");
    await read("", page("all", null));
    assert.equal(text("Warning"), "");
    assert.match(text("Rows"), /row-all/);
    assert.match(text("Latest"), /--cursor cursor-all/);
    assert.doesNotMatch(text("Latest"), /--actor/);
  },
  // Its own 401 ends the session of a read an action waits for.
  async "a refused read ends the action"(html) {
    for (const [view, route, start] of [
      ["incidents", "impact", p => p.click(p.button("incRows", "decide", "inc-1"))],
      ["autonomy", "autonomy/plans/p1", async p => { vm.runInContext('approveAutonomy("p1")', p.context); }],
    ]) {
      const p = await panel(html, view, {"autonomy/plans": {items: []}});
      p.context.prompt = () => "reviewer";
      p.routes[route] = 401;
      await start(p);
      for (let i = 0; i < 4; i++) await settle();
      assert.equal(p.$("shell").style.display, "none", view);
      assert.equal(p.$("toasts").textContent, "", view);
      assert(!p.isOpen() && p.$("drawer").inert, view + ": the drawer is open");
      assert.equal(p.sent.length, 0);
    }
  },
  // Approve waits for the preview. It is sent only for the request it was
  // pressed on, from the drawer or the list it was pressed in.
  async "approve of a request that moved on"(html) {
    const next = {unchanged: {}, "higher round": {resource_version: 4, approval_epoch: 3},
      "other state": {resource_version: 4, state: "NEEDS_HUMAN"}, "newer version": {resource_version: 4}, gone: null,
      reopened: {}, "other incident": {}};
    for (const from of ["incRows", "dActions"]) for (const [name, change] of Object.entries(next)) {
      if (name === "reopened" && from === "incRows") continue;
      const p = await panel(html, "incidents", {impact: 503});
      if (from === "dActions") await openByKey(p);
      let finish;
      p.routes.impact = new Promise(resolve => { finish = resolve; });
      await p.click(p.button(from, "decide", "inc-1"));
      p.routes.impact = 503;
      if (name === "reopened") { await p.press("Escape"); await openByKey(p); }
      else if (name === "other incident") { if (p.isOpen()) await p.press("Escape"); await openByKey(p, "inc-2"); }
      else {
        const rest = p.routes.incidents.slice(1);
        p.routes.incidents = change ? [{...p.routes.incidents[0], ...change}, ...rest] : rest;
        await p.poll();
      }
      const shown = p.$("dId").textContent;
      finish(404);
      await settle(); await settle();
      assert.deepEqual(p.sent.map(s => s.body.park_epoch), name === "unchanged" ? [2] : [], from + ", " + name);
      // The drawer of another incident is over the list and tells it too.
      const at = name === "other incident" ? ["incRows", "dActions"] : [from];
      if (name !== "unchanged") for (const box of at) assert.equal(told(p, box), notSent("approve"), from + ", " + name);
      assert.equal(p.$("toasts").textContent, "", from + ", " + name);
      if (name === "other incident") assert(p.isOpen() && p.$("dId").textContent === shown, "the drawer turned to " + p.$("dId").textContent);
      else if (from === "incRows") assert(!p.isOpen(), name + " opened the drawer");
    }
  },
  // At the moment of sending, the button that was pressed is still offered
  // where it was pressed, for a request the panel knows no decision of.
  async "a decision needs its button"(html) {
    const run = (p, script) => vm.runInContext(script, p.context);
    const other = (p, from) => p.$(from).querySelectorAll("button").find(b => b.dataset.decision === "reject");
    const both = ["incRows", "dActions"];
    // What happens while Approve waits, where Approve is dropped then, and
    // what else was sent. The last ones leave the button in its place.
    const meanwhile = {
      nothing: [[], []],
      "a refresh": [[], [], p => p.poll()],
      "Reject went through": [both, ["reject"], (p, from) => p.click(other(p, from))],
      "Reject on its way": [both, ["reject"], (p, from) => { p.routes["incidents/inc-1/reject"] = new Promise(() => {}); return p.click(other(p, from)); }],
      "Reject refused": [[], ["reject"], (p, from) => { p.routes["incidents/inc-1/reject"] = 403; return p.click(other(p, from)); }],
      "list not read": [["incRows"], [], p => { p.routes.incidents = Object.assign([...p.routes.incidents], {refuse: 503}); return p.poll(); }],
      "row filtered out": [["incRows"], [], p => p.click(p.$("chips").querySelectorAll("button").find(b => b.dataset.filter === "human"))],
      "other view": [["incRows"], [], async p => { p.context.location.hash = "#/audit"; await settle(); await settle(); }],
      "button disabled": [both, [], (p, from) => { p.button(from, "decide", "inc-1").disabled = true; }],
      "only Reject left": [both, [], (p, from) => p.button(from, "decide", "inc-1").remove()],
      "button of another round": [both, [], (p, from) => { p.button(from, "decide", "inc-1").dataset.round = "3"; }],
      "button of another incident": [both, [], (p, from) => { p.button(from, "decide", "inc-1").dataset.id = "inc-2"; }],
      "button of another action": [both, [], (p, from) => { p.button(from, "decide", "inc-1").dataset.action = "resolve"; }],
      "decision known": [both, [], p => run(p, 'decidedRounds.set("inc-1", 2)')],
      "earlier decision known": [[], [], p => run(p, 'decidedRounds.set("inc-1", 1)')],
      "incident missing": [both, [], p => run(p, 'latestIncidents.get("inc-1").missing = true')],
      "answers conflict": [both, [], p => run(p, 'latestIncidents.get("inc-1").conflict = true')],
      "newer version": [both, [], p => run(p, 'latestIncidents.set("inc-1", {...latestIncidents.get("inc-1"), resource_version: 4})')],
      "no longer waiting": [both, [], p => run(p, 'latestIncidents.get("inc-1").state = "EXECUTING"')],
      "another round": [both, [], p => run(p, 'latestIncidents.get("inc-1").approval_epoch = 3')],
    };
    for (const from of both) for (const [name, [dropped, others, change]] of Object.entries(meanwhile)) {
      const at = from + ", " + name;
      const p = await panel(html, "incidents", {impact: 503});
      if (from === "dActions") await openByKey(p);
      const fetch = p.context.fetch;
      p.context.fetch = (url, ...more) => p.routes.incidents.refuse && url === "/api/v1/incidents"
        ? Promise.resolve({ok: false, status: 503, headers: {get: () => null}}) : fetch(url, ...more);
      let finish;
      p.routes.impact = new Promise(resolve => { finish = resolve; });
      await p.click(p.button(from, "decide", "inc-1"));
      p.routes.impact = 503;
      if (change) await change(p, from);
      finish(404);
      await settle(); await settle();
      const drop = dropped.includes(from);
      assert.deepEqual(p.sent.map(s => s.route.split("/")[2]), drop ? others : [...others, "approve"], at);
      // A Reject pressed meanwhile that has its result keeps the first line.
      const message = toldLate(p, from).replace(/^Earlier press: /, "") || told(p, from);
      assert.equal(!!toldLate(p, from), ["Reject went through", "Reject refused"].includes(name), at);
      if (drop) assert.equal(message, notSent("approve"), at); else assert.match(message, /^approve recorded for inc-1 /, at);
    }
    // Reject and an Approve whose preview was read wait for nothing: the same
    // check holds at the press.
    for (const from of both) for (const verb of ["approve", "reject"]) for (const known of [false, true]) {
      const p = await panel(html);
      await openByKey(p);
      if (from === "incRows") await p.press("Escape");
      if (known) run(p, 'decidedRounds.set("inc-1", 2)');
      await p.click(p.$(from).querySelectorAll("button").find(b => b.dataset.decision === verb));
      assert.equal(p.sent.length, known ? 0 : 1, [from, verb, known].join());
      const message = told(p, from);
      if (known) assert.equal(message, notSent(verb)); else assert(message.startsWith(verb + " recorded for inc-1"), message);
    }
    // A decision on its way when the session ended does not hold up the next.
    const p = await panel(html);
    p.routes["incidents/inc-1/reject"] = new Promise(() => {});
    await p.click(other(p, "incRows"));
    const list = p.routes.incidents;
    p.routes.incidents = 401;
    await p.poll();
    p.routes.incidents = list;
    await p.context.doLogin({preventDefault() {}});
    await settle(); await settle();
    await p.click(other(p, "incRows"));
    assert.equal(p.sent.filter(s => s.route.endsWith("/reject")).length, 2, "the next session could not decide");
  },
  // Two reads of one preview may overlap. Only the newest one is kept, and a
  // decision that waited for an earlier one is not sent.
  async "only the newest preview read counts"(html) {
    const preview = (digest, reason) => ({schema: "impact-preview/v1", round: 2, digest, unavailable: reason ? {reason} : null});
    const late = {"404": 404, "503": 503, "another digest": preview("sha256:old"), unavailable: preview("", "earlier")};
    const retry = p => p.click(p.button("dImpact", "retry-impact"));
    const recompute = async p => { await p.context.recomputeImpact("inc-1"); await settle(); };
    const approve = from => p => p.click(p.button(from, "decide", "inc-1"));
    const approved = p => p.sent.filter(s => s.route.endsWith("/approve"));
    const cached = p => vm.runInContext('impactSeen["inc-1#2"]?.digest', p.context);
    const hold = p => { let finish; p.routes.impact = new Promise(resolve => { finish = resolve; }); return finish; };
    const overlaps = [["Approve, Retry", approve("dActions"), retry], ["Approve, recompute", approve("dActions"), recompute],
      ["Approve in the list, recompute", approve("incRows"), recompute], ["Retry, Retry", retry, retry], ["Retry, recompute", retry, recompute],
      ["opened, recompute", p => openByKey(p), recompute]];
    for (const [name, first, second] of overlaps) for (const [answer, data] of Object.entries(late)) {
      const at = name + ", then the first read answers " + answer;
      const p = await panel(html, "incidents", {impact: 503});
      const listed = name.includes("list");
      if (!listed && !name.startsWith("opened")) await openByKey(p);
      const finish = hold(p);
      await first(p);
      p.routes.impact = preview("sha256:new");
      await second(p);
      if (!listed) assert.match(p.$("dImpact").textContent, /sha256:new/, at);
      finish(data);
      await settle(); await settle();
      assert.equal(approved(p).length, 0, at + ": Approve was sent");
      assert.equal(told(p, listed ? "incRows" : "dActions"), name.startsWith("Approve") ? notSent("approve") : "", at);
      if (listed) { assert.equal(cached(p), undefined, at); assert(!p.isOpen(), at); continue; }
      assert.equal(cached(p), "sha256:new", at);
      assert.match(p.$("dImpact").textContent, /sha256:new/, at);
      await approve("dActions")(p);
      assert.deepEqual(approved(p).map(s => s.body.impact_digest), ["sha256:new"], at);
    }
    // A refresh of the drawer leaves a read that is still waited for alone.
    for (const waits of [retry, approve("dActions")]) {
      const p = await panel(html, "incidents", {impact: 503});
      await openByKey(p);
      const finish = hold(p);
      vm.runInContext("delete impactSeen['inc-1#2']", p.context);
      await waits(p);
      p.routes.impact = 503;
      await p.poll();
      finish(preview("sha256:new"));
      await settle(); await settle();
      assert.equal(cached(p), "sha256:new", "a refresh replaced the read");
      assert.match(p.$("dImpact").textContent, /sha256:new/);
      assert.equal(approved(p).length, 0, "a preview nobody saw was approved");
    }
    // A read nobody waits for any more does not hold up the next drawer.
    let p = await panel(html);
    hold(p);
    await openByKey(p);
    await p.press("Escape");
    p.routes.impact = preview("sha256:new");
    await openByKey(p);
    assert.match(p.$("dImpact").textContent, /sha256:new/);
    // Approve pressed twice: the first press goes on, the second one is told.
    for (const from of ["incRows", "dActions"]) {
      p = await panel(html, "incidents", {impact: 503});
      if (from === "dActions") await openByKey(p);
      const finish = hold(p);
      await approve(from)(p);
      await approve(from)(p);
      assert.equal(told(p, from), stillWorking("approve"), from);
      finish(404);
      await settle(); await settle();
      assert.equal(approved(p).length, 1, from);
      assert.match(told(p, from), /^approve recorded for inc-1 /, from);
      assert.equal(toldLate(p, from), "", from);
    }
    // Nor does a press that ended, or one for a version that is gone, hold up
    // the next one, and what the latter reads late is not kept.
    p = await panel(html, "incidents", {impact: 503});
    await openByKey(p);
    await approve("dActions")(p);
    p.routes.impact = 404;
    await approve("dActions")(p);
    assert.equal(approved(p).length, 1, "a failed read holds up the next press");
    for (const again of ["while it reads", "after it"]) {
      p = await panel(html, "incidents", {impact: 503});
      const finish = hold(p);
      await approve("incRows")(p);
      p.routes.incidents = [{...p.routes.incidents[0], resource_version: 4}, ...p.routes.incidents.slice(1)];
      await p.poll();
      if (again === "after it") { finish(404); await settle(); await settle(); }
      p.routes.impact = preview("sha256:new");
      await approve("incRows")(p);
      assert.equal(approved(p).length, 0, again);
      assert(p.isOpen(), "the preview was not shown, " + again);
      assert.match(p.$("dImpact").textContent, /sha256:new/, again);
    }
    // The first read may also end while the newest one is still on its way.
    p = await panel(html, "incidents", {impact: 503});
    await openByKey(p);
    const older = hold(p);
    await retry(p);
    const newest = hold(p);
    await retry(p);
    older(404);
    await settle(); await settle();
    assert.equal(cached(p), undefined);
    newest(preview("sha256:new"));
    await settle(); await settle();
    assert.match(p.$("dImpact").textContent, /sha256:new/);
    // After Retry has ended, a refresh reads a preview that changed.
    p.routes.digest = "sha256:next";
    p.routes.impact = preview("sha256:next");
    await p.poll();
    assert.match(p.$("dImpact").textContent, /sha256:next/, "the changed preview was not read");
    // After Retry, Approve is no second press.
    p = await panel(html, "incidents", {impact: 503});
    await openByKey(p);
    hold(p);
    await retry(p);
    p.routes.impact = 404;
    await approve("dActions")(p);
    assert.equal(approved(p).length, 1);
    // Nor is it after an Approve of the session before.
    p = await panel(html, "incidents", {impact: 503});
    hold(p);
    await approve("incRows")(p);
    const list = p.routes.incidents;
    p.routes.incidents = 401;
    await p.poll();
    assert.equal(vm.runInContext("impactReads.size", p.context), 0, "a read outlived its session");
    p.routes.incidents = list;
    p.routes.impact = 404;
    await p.context.doLogin({preventDefault() {}});
    await settle(); await settle();
    await approve("incRows")(p);
    assert.equal(approved(p).length, 1, "the next session could not approve");
  },
  // The result of a decision stays in a line of the list or the drawer, and
  // moves no focus. Only a later press or the end of the session changes it.
  async "the result of a decision stays"(html) {
    const long = "inc-ecc-dbe-training-west-accelerated-reserved-capacity-pool-001-122abcde";
    const marked = {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"};
    const start = async (more = {}) => {
      const p = await panel(html, "incidents", {marked, incidents: [waiting("inc-1"), waiting("inc-2"), waiting(long)], impact: 404, ...more});
      p.lines = () => {
        assert.equal(p.$("toasts").textContent, "", "a message covers the page");
        return ["incRows", "dActions"].map(from => told(p, from));
      };
      p.decide = (from, verb, id = "inc-1") => p.click(p.$(from).querySelectorAll("button").find(b => b.dataset.decision === verb && b.dataset.id === id));
      p.hold = (id, verb) => { let finish; p.routes[`incidents/${id}/${verb}`] = new Promise(resolve => { finish = resolve; });
        return async data => { finish(data); await settle(); await settle(); }; };
      return p;
    };
    let p = await start();
    for (const id of ["inc", "d", "view"].flatMap(box => [box + "NewestResult", box + "EarlierResult"])) {
      assert.equal(p.$(id).getAttribute("role"), "status");
      assert.equal(p.$(id).getAttribute("aria-atomic"), "true");
    }
    // In the list: it stays through a refresh, and when the last row that waits is gone.
    await p.decide("incRows", "reject", long);
    const recorded = "reject recorded for " + long;
    assert.deepEqual(p.lines(), [recorded, ""]);
    // The color says whether it was recorded, not what was decided.
    for (const [from, box] of [["incRows", "inc"], ["dActions", "d"]]) for (const verb of ["approve", "reject"]) {
      for (const [answer, says, color] of [[{}, /recorded for/, "good"], [409, /refused/, "bad"], [500, /could not confirm/, "bad"], [null, /did not send/, "bad"]]) {
        const at = [from, verb, answer].join();
        p = await start();
        p.routes.marked = {...marked, "X-Approval-Conflict": "request-changed"};
        p.routes["incidents/inc-1/" + verb] = answer;
        if (from === "dActions") await openByKey(p);
        if (!answer) vm.runInContext('decidedRounds.set("inc-1", 2)', p.context);
        await p.decide(from, verb);
        assert.match(told(p, from), says, at);
        assert.equal(p.$(box + "NewestResult").className, "decisionResult " + color, at);
        assert.equal(p.$(box + "EarlierResult").className, "decisionResult", at);
      }
    }
    p = await start();
    await p.decide("incRows", "reject", long);
    p.routes.incidents = [incident("inc-3")];
    await p.poll();
    assert.deepEqual(p.lines(), [recorded, ""]);
    assert(p.$("incHelp").classList.contains("hide"));
    // In the drawer: the same, and the result takes no focus.
    p = await start();
    await openByKey(p);
    const finish = p.hold("inc-1", "approve");
    await p.decide("dActions", "approve");
    assert.deepEqual(p.lines(), ["", ""], "a decision on its way has no result");
    p.$("dId").focus();
    await finish({});
    const unbound = "approve recorded for inc-1 without an impact digest: the controller has no impact preview for round 2";
    assert.deepEqual(p.lines(), [unbound, unbound]);
    p.at(p.$("dId"), "after the result");
    await p.poll();
    assert.deepEqual(p.lines(), [unbound, unbound]);
    // A dropped press and a refused one say so.
    p = await start();
    vm.runInContext('decidedRounds.set("inc-1", 2)', p.context);
    await p.decide("incRows", "approve");
    assert.deepEqual(p.lines(), [notSent("approve"), ""]);
    p.routes["incidents/inc-2/reject"] = 403;
    await p.decide("incRows", "reject", "inc-2");
    assert.deepEqual(p.lines(), [unconfirmed("reject", "inc-2"), ""]);
    p.routes.marked = {};
    await p.decide("incRows", "reject", "inc-2");
    assert.deepEqual(p.lines(), [unconfirmed("reject", "inc-2", "HTTP 403"), ""]);
    // "Already on its way" goes with the result of the earlier decision, also
    // when the presses were made in different places.
    for (const [first, second] of [["incRows", "dActions"], ["dActions", "incRows"], ["incRows", "incRows"], ["dActions", "dActions"]]) {
      for (const [answer, says] of [[{}, "reject recorded for inc-1"], [500, unconfirmed("reject")]]) {
        const at = [first, second, answer].join();
        p = await start();
        if (first === "dActions") await openByKey(p);
        const end = p.hold("inc-1", "reject");
        await p.decide(first, "reject");
        if (first !== second) { if (p.isOpen()) await p.press("Escape"); else await openByKey(p); }
        await p.decide(second, "approve");
        const inDrawer = second === "dActions";
        assert.deepEqual(p.lines(), [onItsWay("approve"), inDrawer ? onItsWay("approve") : ""], at);
        await end(answer);
        const told = inDrawer || first === "dActions" ? says : "";
        assert.deepEqual(p.lines(), [says, told], at);
        if (!p.isOpen()) await openByKey(p);
        assert.deepEqual(p.lines(), [says, told], at);
        assert.equal(toldLate(p, "dActions"), "", at);
      }
    }
    // The result of an earlier press goes below that of a later one, until a
    // press made after both has a result.
    p = await start();
    const older = p.hold("inc-1", "reject");
    await p.decide("incRows", "reject");
    await p.decide("incRows", "reject");
    await p.decide("incRows", "reject", "inc-2");
    assert.deepEqual(p.lines(), ["reject recorded for inc-2", ""]);
    await older({});
    assert.deepEqual(p.lines(), ["reject recorded for inc-2", ""]);
    assert.equal(toldLate(p, "incRows"), "Earlier press: reject recorded for inc-1");
    // It can hold results of either kind: the block takes the color of none.
    assert.equal(p.$("incEarlierResult").className, "decisionResult");
    assert.equal(p.$("incNewestResult").className, "decisionResult good");
    await p.decide("incRows", "reject", long);
    assert.deepEqual(p.lines(), [recorded, ""]);
    assert.equal(toldLate(p, "incRows"), "");
    // Nor does it replace what an earlier decision for another one says.
    p = await start();
    const other = p.hold("inc-1", "reject");
    p.hold("inc-2", "reject");
    await p.decide("incRows", "reject");
    for (const _ of [1, 2]) await p.decide("incRows", "reject", "inc-2");
    await other({});
    assert.deepEqual(p.lines(), [onItsWay("reject").replace("inc-1", "inc-2"), ""]);
    assert.equal(toldLate(p, "incRows"), "Earlier press: reject recorded for inc-1");
    // A request that changed, answered after the reader left the drawer.
    p = await start();
    await openByKey(p);
    const late = p.hold("inc-1", "approve");
    await p.decide("dActions", "approve");
    await p.press("Escape");
    p.routes.marked = {...marked, "X-Approval-Conflict": "request-changed"};
    await late(409);
    assert(!p.isOpen());
    assert.deepEqual(p.lines(), [refused("approve"), refused("approve")]);
    // A press whose place left the screen is told on the screen too.
    for (const from of ["incRows", "dActions"]) {
      p = await start({impact: 503});
      if (from === "dActions") await openByKey(p);
      let answer;
      p.routes.impact = new Promise(resolve => { answer = resolve; });
      await p.decide(from, "approve");
      p.routes.impact = 503;
      if (from === "dActions") await p.press("Escape"); else await openByKey(p, "inc-2");
      answer(404);
      await settle(); await settle();
      assert.deepEqual(p.lines(), [notSent("approve"), notSent("approve")], from);
    }
    // A preview to be read first and a request that changed or was decided
    // are explained by a notice in the drawer. The lines tell the result
    // also while its details are awaited, and when they do not come.
    for (const refuse of [false, "request-changed", "already-decided"]) for (const details of ["shown", "awaited", 404, 403, 503]) {
      const at = [refuse, details].join();
      p = await start();
      vm.runInContext('decidedRounds.set("inc-2", 2)', p.context);
      await openByKey(p);
      await p.press("Escape");
      await p.decide("incRows", "approve", "inc-2");
      assert.deepEqual(p.lines(), [notSent("approve").replace("inc-1", "inc-2"), ""]);
      const text = refuse ? refused("approve") : notSent("approve");
      if (refuse) { p.routes.marked = {...marked, "X-Approval-Conflict": refuse}; p.routes["incidents/inc-1/approve"] = 409; }
      else { p.routes.impact = 503; vm.runInContext('delete impactSeen["inc-1#2"]', p.context); }
      if (details === "awaited") p.routes["incidents/inc-1"] = new Promise(() => {});
      if (typeof details === "number") p.routes["incidents/inc-1"] = details;
      await p.decide("incRows", "approve");
      assert(p.isOpen(), at);
      p.at(p.$("dId"), at);
      assert.deepEqual(p.lines(), [text, text], at);
      if (details === "shown" && refuse !== "already-decided") assert.match(p.$("dImpactNotice").textContent, refuse ? /^approve not recorded/ : /^approve not sent/);
    }
    // A refresh that breaks after the decision was recorded does not turn it
    // into one that was not confirmed.
    p = await start();
    vm.runInContext('tick = async () => { throw new Error("broken"); }', p.context);
    const recordedOnly = vm.runInContext('decide("inc-1", "reject", 2, $("incRows").querySelectorAll("button").find(b => b.dataset.decision === "reject"))', p.context);
    await assert.rejects(recordedOnly, /broken/);
    assert.deepEqual(p.lines(), ["reject recorded for inc-1", ""]);
    // The next session starts with empty lines.
    p = await start();
    await openByKey(p);
    await p.decide("dActions", "reject");
    await p.press("Escape");
    await p.decide("incRows", "reject", "inc-2");
    assert.deepEqual(p.lines(), ["reject recorded for inc-2", "reject recorded for inc-1"]);
    for (const box of ["inc", "d", "view"]) p.$(box + "EarlierResult").textContent = "alice";
    p.routes.incidents = 401;
    await p.poll();
    assert.deepEqual(p.lines(), ["", ""]);
    for (const box of ["inc", "d", "view"]) assert.equal(p.$(box + "EarlierResult").textContent, "");
  },
  // Retry reads the preview again; the reader may leave the drawer meanwhile.
  async "retry from a drawer that was left"(html) {
    for (const left of [false, "Escape", "inc-2"]) {
      const p = await panel(html, "incidents", {impact: 503});
      await openByKey(p);
      let finish;
      p.routes.impact = new Promise(resolve => { finish = resolve; });
      await p.click(p.button("dImpact", "retry-impact"));
      if (left) await p.press("Escape");
      if (left === "inc-2") await openByKey(p, "inc-2");
      const focus = p.focus;
      finish({schema: "impact-preview/v1", digest: "sha256:cur", unavailable: null});
      await settle(); await settle();
      assert.equal(p.isOpen(), left !== "Escape", "left by " + left);
      if (left) p.at(focus, "left by " + left);
      if (left !== "Escape") assert.equal(p.$("dId").textContent, left || "inc-1");
      if (!left) assert(!p.button("dImpact", "retry-impact"), "the preview is not shown");
    }
  },
  // A 409 opens the drawer to say why, but not over what the reader went to.
  // Back in the list, or in the drawer again, no older result for the incident
  // is the one that shows. No drawer opens with one for another incident.
  async "a later result replaces the older one everywhere"(html) {
    const unsent = notSent("approve"), rejected = "reject recorded for inc-1";
    for (const [answer, says] of [[{}, rejected], [500, unconfirmed("reject")]]) for (const moved of [false, true]) {
      const at = [answer, moved].join();
      const p = await panel(html, "incidents", {marked: {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"}, incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
      const lines = () => ["incRows", "dActions"].map(from => told(p, from));
      p.routes["incidents/inc-1/reject"] = answer;
      // The first press opens the drawer, the second one is made there.
      await p.click(rowButton(p, "inc-1", "approve"));
      assert(p.isOpen(), at);
      assert.deepEqual(lines(), [unsent, unsent], at);
      await p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "reject"));
      assert.deepEqual(lines(), [says, says], at);
      if (moved) p.routes.incidents = [{...incident("inc-1"), resource_version: 9}, waiting("inc-2")];
      for (const then of [() => p.press("Escape"), p.poll]) {
        await then();
        assert(!p.isOpen(), at);
        assert.deepEqual(lines(), [says, says], at);
        for (const from of ["incRows", "dActions"]) assert.equal(toldLate(p, from), "", at);
      }
    }
    // The other way round: a press in the drawer, then one in the list.
    for (const [id, inDrawer] of [["inc-1", rejected], ["inc-2", unsent]]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
      await openByKey(p);
      await p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "approve"));
      assert.equal(told(p, "dActions"), unsent, id);
      await p.press("Escape");
      await p.click(rowButton(p, id, "reject"));
      assert.equal(told(p, "incRows"), "reject recorded for " + id);
      await openByKey(p);
      assert.equal(told(p, "dActions"), inDrawer, id);
    }
  },
  async "a refused decision after leaving the drawer"(html) {
    for (const conflict of ["already-decided", "request-changed"]) for (const left of [false, "Escape", "inc-2"]) {
      const p = await panel(html);
      p.routes.marked = {"KubeNeuron-Error": "v1", "Content-Type": "text/plain", "X-Approval-Conflict": conflict};
      await openByKey(p);
      let finish;
      p.routes["incidents/inc-1/approve"] = new Promise(resolve => { finish = resolve; });
      await p.click(p.button("dActions", "decide"));
      assert.equal(p.sent.length, 1);
      if (left) await p.press("Escape");
      if (left === "inc-2") await openByKey(p, "inc-2");
      finish(409);
      await settle(); await settle();
      const at = conflict + ", left by " + left;
      assert.equal(p.isOpen(), left !== "Escape", at);
      if (p.isOpen()) assert.equal(p.$("dId").textContent, left || "inc-1", at);
      assert.equal(told(p, "dActions"), refused("approve"), at);
      assert.equal(told(p, "incRows"), refused("approve"), at);
      for (const id of ["inc-1", "inc-2", "inc-1"]) {
        if (p.isOpen()) await p.press("Escape");
        await openByKey(p, id);
        assert.equal(told(p, "dActions"), id === "inc-1" ? refused("approve") : "", at + ", then " + id);
      }
    }
  },
  // A drawer that had no result for its incident gets none from a press in the
  // list, one that had shows the newest, and what the drawer of another one
  // showed does not matter. Nothing opens it and nothing moves the focus.
  async "a drawer shows the results of its incident"(html) {
    for (const from of ["incRows", "dActions"]) for (const view of ["incidents", "overview"]) {
      const at = from + ", " + view;
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2"), waiting("inc-3")], impact: 503});
      const press = (id, verb) => p.click(p.$(from).querySelectorAll("button").find(b => b.dataset.id === id && b.dataset.decision === verb));
      const finish = {};
      for (const id of ["inc-1", "inc-2"]) p.routes[`incidents/${id}/reject`] = new Promise(resolve => { finish[id] = resolve; });
      // Only looked at, which changes nothing.
      await openByKey(p, "inc-1");
      await p.press("Escape");
      for (const id of ["inc-1", "inc-2"]) {
        if (from === "dActions") await openByKey(p, id);
        await press(id, "reject");
        if (p.isOpen()) await p.press("Escape");
      }
      p.context.location.hash = "#/" + view;
      await settle(); await settle();
      const focus = p.focus;
      for (const id of ["inc-2", "inc-1"]) {
        finish[id]({});
        await settle(); await settle();
        assert(!p.isOpen(), at);
        if (focus.isConnected) p.at(focus, at);
      }
      const boxes = view === "overview" ? ["incRows", "view"] : ["incRows"];
      for (const box of boxes) {
        assert.equal(told(p, box), "reject recorded for inc-2", at);
        assert.equal(toldLate(p, box), "Earlier press: reject recorded for inc-1", at);
      }
      for (const id of ["inc-1", "inc-2", "inc-3"]) {
        vm.runInContext(`openDrawer("${id}")`, p.context);
        await settle(); await settle();
        const none = id === "inc-3" || from === "incRows";
        assert.equal(told(p, "dActions"), none ? "" : "reject recorded for " + id, at);
        assert.equal(p.$("dNewestResult").className, none ? "decisionResult" : "decisionResult good", at);
        assert.equal(toldLate(p, "dActions"), "", at);
        if (id === "inc-2") await p.press("Escape"); // the next one opens, the one before turned
      }
    }
    // The answer for one incident comes while the drawer of another is open:
    // it hides the list, so it tells the answer below its own result, and only
    // until it closes or turns.
    for (const view of ["incidents", "fleet"]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
      const reject = () => p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "reject"));
      let finish;
      p.routes["incidents/inc-2/reject"] = new Promise(resolve => { finish = resolve; });
      await openByKey(p, "inc-2");
      await reject();
      await p.press("Escape");
      p.routes["incidents/inc-1/reject"] = 503;
      await openByKey(p, "inc-1");
      await reject();
      p.context.location.hash = "#/" + view;
      await settle(); await settle();
      const focus = p.focus;
      finish({});
      await settle(); await settle();
      assert.equal(p.$("dId").textContent, "inc-1", view);
      if (focus.isConnected) p.at(focus, view);
      assert.equal(told(p, "dActions"), unconfirmed("reject", "inc-1", "HTTP 503"), view);
      for (const box of ["incRows", "dActions"]) assert.equal(toldLate(p, box), "Earlier press: reject recorded for inc-2", view);
      assert.equal(told(p, "view"), "", view);
      vm.runInContext('openDrawer("inc-2")', p.context); // it turns
      await settle(); await settle();
      assert.equal(told(p, "dActions"), "reject recorded for inc-2", view);
      assert.equal(toldLate(p, "dActions"), "", view);
      if (view === "fleet") await p.press("Escape");
      vm.runInContext('openDrawer("inc-1")', p.context);
      await settle(); await settle();
      assert.equal(told(p, "dActions"), unconfirmed("reject", "inc-1", "HTTP 503"), view);
      assert.equal(toldLate(p, "dActions"), "", view);
      assert.equal(toldLate(p, "incRows"), "Earlier press: reject recorded for inc-2", view);
    }
    // The same for a press in the list: the drawer of its own incident, which
    // had no result for it, stays without one.
    for (const next of ["inc-1", "inc-2"]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
      let finish;
      p.routes["incidents/inc-2/reject"] = new Promise(resolve => { finish = resolve; });
      await p.click(rowButton(p, "inc-2", "reject"));
      await openByKey(p, "inc-1");
      finish({});
      await settle(); await settle();
      for (const box of ["incRows", "dActions"]) assert.equal(told(p, box), "reject recorded for inc-2", next);
      await p.poll();
      assert.equal(told(p, "dActions"), "reject recorded for inc-2", next);
      await p.press("Escape");
      await openByKey(p, next);
      assert.equal(told(p, "dActions"), "", next);
      assert.equal(told(p, "incRows"), "reject recorded for inc-2", next);
    }
    // A result told in the drawer of another incident does not count as told
    // in its own: that opens without it and without a later one from the list.
    for (const [open, inDrawer] of [["inc-1", ""], ["inc-2", "reject recorded for inc-2"]]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
      let finish;
      p.routes["incidents/inc-2/reject"] = new Promise(resolve => { finish = resolve; });
      await p.click(rowButton(p, "inc-2", "reject"));
      await openByKey(p, open);
      finish(503);
      await settle(); await settle();
      assert.equal(told(p, "dActions"), unconfirmed("reject", "inc-2", "HTTP 503"), open);
      await p.press("Escape");
      await openByKey(p, "inc-2");
      assert.equal(told(p, "dActions"), inDrawer && unconfirmed("reject", "inc-2", "HTTP 503"), open);
      await p.press("Escape");
      p.routes["incidents/inc-2/reject"] = {};
      await p.click(rowButton(p, "inc-2", "reject"));
      await openByKey(p, "inc-2");
      assert.equal(told(p, "dActions"), inDrawer, open);
    }
    // A notice that was answered does not bring back what it had replaced.
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2"), waiting("inc-3")], impact: 503});
    let finish;
    p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
    await p.click(rowButton(p, "inc-1", "reject"));
    await p.click(rowButton(p, "inc-2", "reject"));
    await p.click(rowButton(p, "inc-1", "reject"));
    assert.equal(told(p, "incRows"), onItsWay("reject"));
    assert.equal(toldLate(p, "incRows"), "");
    finish({});
    await settle(); await settle();
    assert.equal(told(p, "incRows"), "reject recorded for inc-1");
    assert.equal(toldLate(p, "incRows"), "");
    // What no place can show again is not kept.
    p.routes["incidents/inc-3/reject"] = 503;
    for (const _ of [1, 2, 3]) await p.click(rowButton(p, "inc-3", "reject"));
    assert.equal(vm.runInContext('[...decisionResults].filter(r => r.press.id === "inc-3").length', p.context), 1);
  },
  // An answer that comes after the person did something else is told in its
  // line only: it opens no drawer, moves no focus and leaves the result of a
  // later press where it is.
  async "a late answer stays in its line"(html) {
    const marked = {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"};
    const pick = (p, id, verb, from = "incRows") => p.$(from).querySelectorAll("button").find(b => b.dataset.id === id && b.dataset.decision === verb);
    const answers = {request: 409, decided: 409, failed: 503, recorded: {}, unread: 503};
    const text = {request: refused("reject"), decided: refused("reject"), failed: unconfirmed("reject"), recorded: "reject recorded for inc-1", unread: notSent("approve")};
    // What is done while the answer is awaited, and whether it may still open
    // the drawer: only when nothing else was done.
    const meanwhile = {
      nothing: [true, () => {}],
      "a refresh": [true, p => p.poll()],
      "a press for the same incident": [true, p => p.click(pick(p, "inc-1", "reject"))],
      "a newer decision": [false, p => p.click(pick(p, "inc-2", "reject"))],
      "a filter": [false, p => p.click(filterButton(p, "active"))],
      "another view and back": [false, async p => { for (const view of ["audit", "incidents"]) { p.context.location.hash = "#/" + view; await settle(); await settle(); } }],
      // The keys move the focus of the stand-in page by hand, as a browser does.
      "Tab to another control": [false, async p => { await p.press("Tab"); pick(p, "inc-2", "approve").focus(); }],
      "Shift+Tab to another control": [false, async p => { await p.press("Tab", true); p.button("incRows", "open-incident", "inc-1").focus(); }],
      "the link of the open view": [false, p => p.click(p.document.querySelectorAll("a").find(a => a.dataset.view === "incidents"))],
      "a key on the button": [true, p => p.press("ArrowDown")],
      "Shift on its own": [true, async p => { filterButton(p, "all").focus(); await p.press("Shift"); }],
      "a key elsewhere": [false, async p => { filterButton(p, "all").focus(); await p.press("a"); }],
      "a key on another button of the incident": [false, async p => { p.button("incRows", "open-incident", "inc-1").focus(); await p.press("a"); }],
      "Escape": [false, p => p.press("Escape")],
      "a click without the mouse": [false, async p => { p.$("incidentsStatus").dispatch("click"); await settle(); }],
      "a blank place": [false, p => p.click(p.$("incidentsStatus"))],
      "a drawer opened and closed": [false, async p => { await openByKey(p, "inc-2"); await p.press("Escape"); }],
    };
    for (const [answer, data] of Object.entries(answers)) for (const [name, [opens, act]] of Object.entries(meanwhile)) {
      const at = answer + ", " + name, unread = answer === "unread";
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404,
        marked: {...marked, ...(data === 409 && {"X-Approval-Conflict": answer === "request" ? "request-changed" : "already-decided"})}});
      let finish;
      p.routes[unread ? "impact" : "incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
      await p.click(pick(p, "inc-1", unread ? "approve" : "reject"));
      await act(p);
      const focus = p.focus, opened = p.isOpen();
      finish(data);
      await settle(); await settle();
      const drawer = opens && (unread ? name !== "a press for the same incident" : data === 409);
      if (unread && name === "a press for the same incident") continue; // the Reject went through
      assert.equal(p.isOpen(), drawer, at);
      assert(!opened, at);
      if (drawer) p.at(p.$("dId"), at);
      else if (focus.isConnected) p.at(focus, at);
      const newer = name === "a newer decision";
      assert.equal(told(p, "incRows"), newer ? "reject recorded for inc-2" : text[answer], at);
      assert.equal(toldLate(p, "incRows"), newer ? "Earlier press: " + text[answer] : "", at);
      assert.equal(p.$("toasts").textContent, "", at);
    }
    // The notice in the open drawer stays that of the newer press too.
    const p = await panel(html, "incidents", {impact: 404, marked: {...marked, "X-Approval-Conflict": "request-changed"}});
    await openByKey(p);
    vm.runInContext('delete impactSeen["inc-1#2"]', p.context);
    let finish;
    p.routes.impact = new Promise(resolve => { finish = resolve; });
    await p.click(pick(p, "inc-1", "approve", "dActions"));
    p.routes["incidents/inc-1/reject"] = 409;
    await p.click(pick(p, "inc-1", "reject", "dActions"));
    assert.match(p.$("dImpactNotice").textContent, /^reject not recorded/);
    finish(503);
    await settle(); await settle();
    assert.match(p.$("dImpactNotice").textContent, /^reject not recorded/);
    assert.equal(told(p, "dActions"), refused("reject"));
    assert.equal(toldLate(p, "dActions"), "Earlier press: " + notSent("approve"));
  },
  // Two decisions for one incident are refused, each for its own round. The
  // open drawer explains the newer one, in either order of the answers, also
  // when the person has gone on in the drawer.
  async "two refusals in the open drawer"(html) {
    for (const order of [["approve", "reject"], ["reject", "approve"]]) {
      const at = order.join();
      const p = await panel(html, "incidents", {impact: 404, marked: {"KubeNeuron-Error": "v1", "Content-Type": "text/plain", "X-Approval-Conflict": "request-changed"}});
      await openByKey(p);
      const finish = {};
      for (const verb of ["approve", "reject"]) {
        p.routes["incidents/inc-1/" + verb] = new Promise(resolve => { finish[verb] = resolve; });
        await p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === verb));
        if (verb === "reject") break;
        const [inc, ...rest] = p.routes.incidents;
        p.routes.incidents = [{...inc, resource_version: inc.resource_version + 1, approval_epoch: 3}, ...rest];
        await p.poll();
      }
      assert.deepEqual(p.sent.map(s => s.body.park_epoch), [2, 3], at);
      await p.press("Tab");
      const focus = p.focus;
      finish[order[0]](409);
      await settle(); await settle();
      assert.match(p.$("dImpactNotice").textContent, new RegExp(`^${order[0]} not recorded`), at);
      assert.equal(p.$("dImpactNotice").style.display, "block", at);
      if (focus.isConnected) p.at(focus, at);
      finish[order[1]](409);
      await settle(); await settle();
      assert.match(p.$("dImpactNotice").textContent, /^reject not recorded/, at);
      assert.equal(told(p, "dActions"), refused("reject"), at);
      assert.equal(toldLate(p, "dActions"), "Earlier press: " + refused("approve"), at);
    }
  },
  // An Approve that waits for its preview can be overtaken by a Reject. That
  // one is no earlier decision, and its result leaves the line of the Approve.
  async "a later press sends first"(html) {
    for (const first of ["preview", "reject"]) {
      const p = await panel(html, "incidents", {impact: 404});
      const pick = verb => p.click(p.$("incRows").querySelectorAll("button").find(b => b.dataset.decision === verb));
      const finish = {};
      p.routes.impact = new Promise(resolve => { finish.preview = () => resolve(404); });
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish.reject = () => resolve({}); });
      await pick("approve");
      await pick("reject");
      assert.equal(p.sent.length, 1, first);
      finish[first]();
      await settle(); await settle();
      assert.equal(told(p, "incRows"), first === "preview" ? notSent("approve") : "reject recorded for inc-1", first);
      finish[first === "preview" ? "reject" : "preview"]();
      await settle(); await settle();
      assert.equal(p.sent.length, 1, first);
      assert.equal(told(p, "incRows"), "reject recorded for inc-1", first);
      assert.equal(toldLate(p, "incRows"), "Earlier press: " + notSent("approve"), first);
    }
  },
  // A view without the lines of the list shows the result at its top. It goes
  // when the person leaves the view, and the list keeps its own.
  // The presses give the order, not the answers. In another view too both
  // results are shown.
  async "two answers in either order"(html) {
    for (const view of ["", "fleet"]) for (const order of [[1, 2], [2, 1]]) {
      const at = [view, ...order].join();
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      const finish = {};
      for (const n of [1, 2]) {
        p.routes[`incidents/inc-${n}/reject`] = new Promise(resolve => { finish[n] = resolve; });
        await p.click(rowButton(p, "inc-" + n, "reject"));
      }
      if (view) { p.context.location.hash = "#/" + view; await settle(); await settle(); }
      const boxes = view ? ["incRows", "view"] : ["incRows"];
      finish[order[0]]({});
      await settle(); await settle();
      for (const box of boxes) {
        assert.equal(told(p, box), "reject recorded for inc-" + order[0], at);
        assert.equal(toldLate(p, box), "", at);
      }
      finish[order[1]]({});
      await settle(); await settle();
      for (const box of boxes) {
        assert.equal(told(p, box), "reject recorded for inc-2", at);
        assert.equal(toldLate(p, box), "Earlier press: reject recorded for inc-1", at);
      }
    }
  },
  // The line that an earlier press has no result yet goes with the result of
  // that press, not with that of another press for the round.
  async "a line waits for its own press"(html) {
    const p = await panel(html, "incidents", {impact: 404});
    let preview, finish;
    p.routes.impact = new Promise(resolve => { preview = resolve; });
    p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
    for (const verb of ["approve", "reject", "reject"]) await p.click(rowButton(p, "inc-1", verb));
    assert.equal(told(p, "incRows"), onItsWay("reject"));
    preview(404);
    await settle(); await settle();
    assert.equal(told(p, "incRows"), onItsWay("reject"));
    assert.equal(toldLate(p, "incRows"), "Earlier press: " + notSent("approve"));
    finish({});
    await settle(); await settle();
    assert.equal(p.sent.length, 1);
    assert.equal(told(p, "incRows"), "reject recorded for inc-1");
    assert.equal(toldLate(p, "incRows"), "Earlier press: " + notSent("approve"));
  },
  // The answer to a press in a drawer that was left goes in the list too when
  // the drawer is open again for the same incident.
  async "a late answer for a drawer opened again"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
    let finish;
    p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
    p.routes["incidents/inc-2/reject"] = 503;
    await openByKey(p);
    await p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "reject"));
    await p.press("Escape");
    await p.click(rowButton(p, "inc-2", "reject"));
    assert.equal(told(p, "incRows"), unconfirmed("reject", "inc-2", "HTTP 503"));
    await openByKey(p);
    finish(503);
    await settle(); await settle();
    assert.match(p.$("dDecisionResult").textContent, /inc-1/);
    await p.press("Escape");
    assert.equal(told(p, "incRows"), unconfirmed("reject", "inc-2", "HTTP 503"));
    assert.equal(toldLate(p, "incRows"), "Earlier press: " + unconfirmed("reject", "inc-1", "HTTP 503"));
  },
  // A press elsewhere begins when the button goes down: an answer between
  // that and the click opens no drawer. A press on a button for the same
  // incident is no such press, one for another incident is.
  async "an answer while the button is down"(html) {
    for (const verb of ["approve", "reject"]) for (const to of ["link", "blank", "same", "other"]) {
      const at = [verb, to].join();
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404,
        marked: {"KubeNeuron-Error": "v1", "Content-Type": "text/plain", "X-Approval-Conflict": "request-changed"}});
      let answer;
      p.routes[verb === "approve" ? "impact" : "incidents/inc-1/reject"] = new Promise(resolve => { answer = resolve; });
      await p.click(rowButton(p, "inc-1", verb));
      const el = {link: p.document.querySelectorAll("a").find(a => a.dataset.view === "incidents"), blank: p.document.body,
        same: rowButton(p, "inc-1", verb), other: rowButton(p, "inc-2", verb)}[to];
      el.dispatch("pointerdown");
      el.focus();
      answer(verb === "approve" ? {schema: "impact-preview/v1", round: 2, digest: "sha256:unseen", unavailable: null} : 409);
      await settle(); await settle();
      assert.equal(p.isOpen(), to === "same", at);
      if (to === "same") p.at(p.$("dId"), at);
      else if (to !== "blank") p.at(el, at);
      assert.match(told(p, "incRows"), /inc-1/, at);
    }
  },
  // The results in the list stay in sight, unless they would cover the
  // control that has the focus. Each one looks at that again, the second one
  // with the height of both. The places here are given, not laid out.
  async "results never cover the focused control"(html) {
    // The place of the control, and whether the results are in the
    // page after the first answer and after the second.
    for (const [name, place, first, second] of [
      ["at the top", {top: 16, bottom: 46}, true, true],
      ["partly above", {top: -20, bottom: 10}, true, true],
      ["below one result", {top: 68, bottom: 98}, false, true],
      ["just below one result", {top: 52, bottom: 82}, false, true],
      ["just under the end of one result", {top: 48, bottom: 78}, true, true],
      ["below both", {top: 190, bottom: 220}, false, false],
      ["above the window", {top: -60, bottom: -30}, false, false],
      ["beside the results", {top: 16, bottom: 46, left: 0, right: 90}, false, false],
      ["the list is not scrolled", {top: 16, bottom: 46}, false, false],
    ]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2"), waiting("inc-3")], impact: 404});
      await resultsOver(p, name, place, first, second, name === "the list is not scrolled" ? 300 : -500);
    }
  },
  // A list drawn again takes its focused button with it: the one that comes
  // back is looked at. A place where nothing can be pressed does not count,
  // nor does the drawer above the list.
  async "results and what has the focus"(html) {
    for (const [name, focus, want] of [
      ["a button drawn again", p => p.button("incRows", "acknowledge", "inc-2").focus(), true],
      ["nothing", p => p.click(p.$("incidentsStatus")), false],
      ["a heading", p => { const h = p.$("incidentsStatus"); h.setAttribute("tabindex", "-1"); h.focus(); }, false],
      ["a button in the drawer", async p => { await openByKey(p, "inc-2"); p.button("drawer", "close-drawer").focus(); }, false],
    ]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      const lines = p.$("incDecisionResult");
      p.document.placeOf = el => () => el === lines ? {top: lines.classList.contains("inflow") ? -500 : 0, left: 100, right: 600, height: 49}
        : {top: 16, bottom: 46, left: 200, right: 300, height: 30};
      let finish;
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
      await p.click(rowButton(p, "inc-1", "reject"));
      await focus(p);
      finish({});
      await settle(); await settle();
      assert(p.$("incNewestResult").textContent, name);
      assert.equal(lines.classList.contains("inflow"), want, name);
    }
  },
  // What a person reads below the results stays where it is in the window when
  // they change, whether the browser sees to that or not.
  async "results keep the page in its place"(html) {
    for (const browser of ["moves the page itself", "leaves it"]) for (const view of ["incidents", "fleet"]) for (const [scroll, keeps] of [[500, true], [30, true], [0, false]]) {
      const name = `${browser}, ${view}, scrolled ${scroll}`, list = view === "incidents";
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      const box = p.$(list ? "incDecisionResult" : "viewDecisionResult"), page = p.document.documentElement;
      const lines = list ? ["incNewestResult", "incEarlierResult"] : ["viewNewestResult", "viewEarlierResult"];
      const tall = () => 49 * lines.filter(id => p.$(id).textContent).length;
      // The results begin 100 down the page; a hidden element has no place.
      let seen = 0;
      p.document.placeOf = el => () => {
        const more = tall() - seen;
        seen = tall();
        if (browser === "moves the page itself" && page.scrollTop > 100) page.scrollTop += more;
        if (!el.rendered) return {top: 0, bottom: 0, left: 0, right: 0, height: 0};
        const top = 100 - page.scrollTop + (el.contains(box) ? 0 : tall());
        return {top, bottom: top + 49, left: 100, right: 600, height: el === box ? tall() : 49};
      };
      const finish = {};
      for (const id of ["inc-1", "inc-2"]) {
        p.routes[`incidents/${id}/reject`] = new Promise(resolve => { finish[id] = resolve; });
        await p.click(rowButton(p, id, "reject"));
      }
      if (!list) { p.context.location.hash = "#/fleet"; await settle(); await settle(); }
      page.scrollTop = scroll;
      for (const id of ["inc-2", "inc-1"]) {
        const before = page.scrollTop, height = tall();
        finish[id](503);
        await settle(); await settle();
        assert.equal(tall() - height, 49, name);
        // At the top the results push the page down, else it is scrolled by
        // as much as they grew.
        assert.equal(page.scrollTop - before, keeps ? 49 : 0, name);
      }
    }
  },
  // Some browsers scroll by whole pixels only and drop the fraction.
  async "corrections do not add up to a shift"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
    const page = p.document.documentElement, box = p.$("incDecisionResult"), high = 48.78125;
    let scroll = 500;
    Object.defineProperty(page, "scrollTop", {get: () => scroll, set(to) { scroll = Math.trunc(to); }});
    const tall = () => high * ["incNewestResult", "incEarlierResult"].filter(id => p.$(id).textContent).length;
    p.document.placeOf = el => () => ({top: 100 - scroll + (el.contains(box) ? 0 : tall()), bottom: 0, left: 0, right: 0, height: 0});
    const finish = {};
    for (const id of ["inc-1", "inc-2"]) {
      p.routes[`incidents/${id}/reject`] = new Promise(resolve => { finish[id] = resolve; });
      await p.click(rowButton(p, id, "reject"));
    }
    for (const id of ["inc-2", "inc-1"]) {
      finish[id](503);
      await settle(); await settle();
    }
    assert.equal(tall(), 2 * high);
    assert(Math.abs(scroll - 500 - tall()) < 1, `scrolled by ${scroll - 500} for ${tall()}`);
  },
  async "a list refresh keeps the row in its place"(html) {
    // The list begins 200 down the page, a row that asks for a decision is
    // 100 high and any other 71. Scrolled by 480, row 2 is half above the
    // window, row 3 begins at 20 and row 6 is below the window.
    const decided = id => p => { p.routes.incidents = p.routes.incidents.map(i => i.id === id ? incident(id, {resource_version: 4}) : i); };
    const added = p => { p.routes.incidents = [waiting("inc-new"), ...p.routes.incidents]; };
    const gone = p => { p.routes.incidents = p.routes.incidents.filter(i => i.id !== "inc-r3"); };
    for (const [name, {scroll = 480, focus, results = 0, change, choose}, want] of [
      ["the focused row", {focus: "inc-r5", change: decided("inc-r4")}, -29],
      ["no focus, a row further down", {change: decided("inc-r4")}, 0],
      ["no focus, a row above", {change: decided("inc-r0")}, -29],
      ["no focus, the row half in sight", {change: decided("inc-r2")}, -29],
      ["the focus is above the window", {focus: "inc-r0", change: decided("inc-r1")}, -29],
      ["the focus is below the window", {focus: "inc-r7", change: decided("inc-r4")}, 0],
      ["a row under the results", {results: 49, change: decided("inc-r3")}, -29],
      ["the results are above the window", {results: -90, change: decided("inc-r2")}, -29],
      ["a new row", {change: added}, 100],
      ["a new row over the focused one", {focus: "inc-r5", change: added}, 100],
      ["the row is gone", {change: gone}, 0],
      ["at the top", {scroll: 0, focus: "inc-r1", change: decided("inc-r0")}, 0],
      ["another filter", {focus: "inc-r5", choose: "approval"}, 0],
    ]) {
      const p = await panel(html, "incidents", {incidents: [0, 1, 2, 3, 4, 5, 6, 7].map(n => (choose && !n ? incident : waiting)("inc-r" + n)), impact: 404});
      const page = p.document.documentElement;
      p.context.innerHeight = 300;
      p.document.placeOf = el => () => {
        if (el === p.$("incDecisionResult")) return {top: results - 49, bottom: results, left: 100, right: 600, height: 49};
        let top = 200 - page.scrollTop;
        for (const row of p.$("incRows").children) {
          const height = row.querySelectorAll("button").some(b => b.dataset.decision) ? 100 : 71;
          if (row.contains(el)) return {top, bottom: top + height, left: 100, right: 600, height};
          top += height;
        }
        return {top: 0, bottom: 0, left: 0, right: 0, height: 0};
      };
      if (focus) p.button("incRows", "open-incident", focus).focus();
      page.scrollTop = scroll;
      if (choose) await p.click(filterButton(p, choose));
      else { change(p); await p.poll(); }
      assert.equal(page.scrollTop - scroll, want, name);
      assert.notEqual(p.$("incRows").textContent, "Read failed", name);
      if (focus && !choose) p.at(p.button("incRows", "open-incident", focus), name);
    }
  },
  // The button of the press is gone with the next drawing of the list. The
  // focus goes to the incident's link, or to the heading without its row, and
  // the page does not scroll there.
  async "the focus moves without a scroll"(html) {
    for (const [name, leaves, want] of [
      ["the buttons go", false, p => p.button("incRows", "open-incident", "inc-1")],
      ["the row goes", true, p => p.$("view-incidents").querySelector("h1")],
    ]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      let finish;
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
      const reject = rowButton(p, "inc-1", "reject");
      reject.focus();
      await p.press("Enter");
      p.at(reject, name + ", pressed");
      p.document.scrolledTo = null;
      if (leaves) p.routes.incidents = [waiting("inc-2")];
      finish({});
      for (const then of [settle, settle, p.poll]) {
        await then();
        assert(!p.document.scrolledTo, name + ", the page scrolls");
      }
      assert(!reject.isConnected, name);
      p.at(want(p), name);
    }
    // An answer that opens the drawer.
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 503});
    rowButton(p, "inc-1", "approve").focus();
    await p.press("Enter");
    for (const then of [settle, settle, p.poll]) {
      await then();
      assert(!p.document.scrolledTo, "the drawer opens, the page scrolls");
    }
    assert.equal(p.sent.length, 0);
    p.at(p.$("dId"), "the drawer opens");
  },
  async "a result in another view"(html) {
    for (const view of ["overview", "fleet", "audit"]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      let finish;
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
      await p.click(p.$("incRows").querySelectorAll("button").find(b => b.dataset.decision === "reject"));
      p.context.location.hash = "#/" + view;
      await settle(); await settle();
      finish({});
      await settle(); await settle();
      const line = () => p.$("viewNewestResult").textContent;
      assert.equal(line(), "reject recorded for inc-1", view);
      assert(p.$("viewDecisionResult").rendered && !p.$("incDecisionResult").rendered, view);
      assert.equal(p.$("toasts").textContent, "", view);
      p.context.location.hash = "#/incidents";
      await settle(); await settle();
      assert.equal(line(), "", view);
      assert.equal(told(p, "incRows"), "reject recorded for inc-1", view);
      // In the list itself there is one line, not two.
      await p.click(p.button("incRows", "decide", "inc-2"));
      assert.match(told(p, "incRows"), /^approve recorded for inc-2 /, view);
      assert.equal(line(), "", view);
    }
  },
  // The copy in the view goes with the next press, here one in the drawer.
  async "a result in another view until the next press"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
    let finish, refuse;
    p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
    p.routes["incidents/inc-2/reject"] = new Promise(resolve => { refuse = resolve; });
    const reject = (box, id) => p.click(p.$(box).querySelectorAll("button").find(b => b.dataset.decision === "reject" && b.dataset.id === id));
    await reject("incRows", "inc-1");
    p.context.location.hash = "#/overview";
    await settle(); await settle();
    finish({});
    await settle(); await settle();
    assert.equal(told(p, "view"), "reject recorded for inc-1");
    p.context.openDrawer("inc-2");
    await settle(); await settle();
    assert.equal(told(p, "view"), "reject recorded for inc-1", "a drawer that opens is no press");
    // Scrolled down, the page follows when the line goes.
    const page = p.document.documentElement, box = p.$("viewDecisionResult");
    p.document.placeOf = el => () => ({top: 100 - page.scrollTop + (told(p, "view") && !el.contains(box) ? 49 : 0), bottom: 0, left: 0, right: 0, height: 0});
    page.scrollTop = 500;
    await reject("dActions", "inc-2");
    assert.equal(told(p, "view"), "", "the press");
    assert.equal(page.scrollTop, 451, "the press");
    refuse({});
    await settle(); await settle();
    assert.equal(told(p, "view"), "");
    assert.equal(told(p, "dActions"), "reject recorded for inc-2");
  },
  // Two requests of one incident, the second answered behind a drawer: the
  // view does not go on showing the first as the newest.
  async "a later result in another view"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
    const finish = [];
    for (const round of [2, 3]) {
      if (round === 3) {
        p.routes.incidents = [{...waiting("inc-1"), approval_epoch: 3, resource_version: 9}, waiting("inc-2")];
        await p.poll();
      }
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish.push(resolve); });
      await p.click(rowButton(p, "inc-1", "reject"));
    }
    assert.equal(p.sent.length, 2);
    p.context.location.hash = "#/overview";
    await settle(); await settle();
    finish[0](503);
    await settle(); await settle();
    assert.equal(told(p, "view"), unconfirmed("reject", "inc-1", "HTTP 503"));
    p.context.openDrawer("inc-2");
    await settle(); await settle();
    finish[1]({});
    await settle(); await settle();
    for (const box of ["view", "incRows"]) {
      assert.equal(told(p, box), "reject recorded for inc-1", box);
      assert.equal(toldLate(p, box), "Earlier press: " + unconfirmed("reject", "inc-1", "HTTP 503"), box);
    }
  },
  // An older answer goes below the newest result, which stays as it was
  // scrolled.
  async "an older answer does not scroll the results"(html) {
    const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
    let finish;
    p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
    for (const id of ["inc-1", "inc-2"]) await p.click(rowButton(p, id, "reject"));
    assert.equal(told(p, "incRows"), "reject recorded for inc-2");
    p.$("incDecisionResult").scrollTop = 40;
    finish({});
    await settle(); await settle();
    assert.equal(toldLate(p, "incRows"), "Earlier press: reject recorded for inc-1");
    assert.equal(p.$("incDecisionResult").scrollTop, 40);
  },
  // Results that do not fit their box can be reached with the Tab key, and
  // only those. A new result is shown from its start.
  async "long results can be scrolled"(html) {
    for (const [box, from, view] of [["inc", "incRows"], ["d", "dActions"], ["view", "incRows", "audit"]]) {
      const p = await panel(html, "incidents", {incidents: [waiting("inc-1"), waiting("inc-2")], impact: 404});
      const group = p.$(box + "DecisionResult"), reached = () => group.getAttribute("tabindex");
      assert.equal(group.getAttribute("role"), "group");
      assert.equal(group.getAttribute("aria-label"), "Results of your decisions");
      const fits = yes => { group.clientHeight = 200; group.scrollHeight = yes ? 200 : 300; };
      const reject = id => p.click(p.$(from).querySelectorAll("button").find(b => b.dataset.decision === "reject" && b.dataset.id === id));
      if (box === "d") await openByKey(p);
      let finish;
      p.routes["incidents/inc-1/reject"] = new Promise(resolve => { finish = resolve; });
      await reject("inc-1");
      if (view) { p.context.location.hash = "#/" + view; await settle(); await settle(); }
      assert.equal(reached(), null, box);
      fits(false);
      group.scrollTop = 40;
      finish({});
      await settle(); await settle();
      assert.equal(told(p, view ? "view" : from), "reject recorded for inc-1", box);
      assert.equal(reached(), "0", box);
      assert.equal(group.scrollTop, 0, box);
      // It keeps the focus while it has it, though the results fit again.
      group.focus();
      fits(true);
      p.resize();
      assert.equal(reached(), "0", box);
      p.at(group, box);
      (box === "d" ? p.$("dId") : p.button("shell", "logout")).focus();
      p.resize();
      assert.equal(reached(), null, box);
      fits(false);
      p.resize();
      assert.equal(reached(), "0", box);
      // A drawer that opens or turns has other results.
      if (box === "d") for (const id of ["inc-2", "inc-1"]) {
        fits(id === "inc-2");
        p.context.openDrawer(id);
        assert.equal(reached(), id === "inc-2" ? null : "0", id);
      }
      // The list got its result out of sight, where nothing has a height.
      if (view) {
        const list = p.$("incDecisionResult"), seen = () => p.$("view-incidents").style.display !== "none";
        for (const [name, height] of [["clientHeight", 200], ["scrollHeight", 300]])
          Object.defineProperty(list, name, {configurable: true, get: () => seen() ? height : 0});
        assert(!seen() && list.getAttribute("tabindex") === null);
        p.context.location.hash = "#/incidents";
        await settle(); await settle();
        assert(seen() && list.getAttribute("tabindex") === "0", "the results of the list are not reached");
      }
    }
  },
  // A second press on the focused button leaves the focus where it was, also
  // when the refresh replaces the button.
  async "a repeated press keeps the focus"(html) {
    const p = await panel(html);
    p.routes["incidents/inc-1/reject"] = new Promise(() => {});
    const button = () => p.$("incRows").querySelectorAll("button").find(b => b.dataset.decision === "reject");
    const old = button();
    await p.click(old);
    await p.click(old);
    await p.poll();
    assert(!old.isConnected, "the refresh did not replace the button");
    p.at(button(), "after the second press");
    p.document.click(p.$("incHelp"));
    await p.poll();
    p.at(p.document.body, "after a press on the page");
  },
  // The end of a session leaves the page as it was loaded: whatever alice saw,
  // typed or chose in any view is gone before anybody signs in.
  async "a session leaves nothing behind"(html) {
    const views = ["overview", "incidents", "fleet", "readiness", "operations", "autonomy", "audit"];
    const fresh = createDocument(html.slice(html.indexOf("<body>") + 6, html.indexOf("<script>")));
    const all = p => [...p.document.body.descendants()];
    const look = p => ["shell", "drawer", "toasts"].map(id => p.$(id).innerHTML).join("\n");
    const more = {
      "runtime-config": {execution_mode: "dry-run"},
      "nodes/worker-1/readiness": {topology: {topology: "alice-topology", device_actions: "eligible"}},
      "autonomy/plans": {items: [{id: "alice-plan", state: "Draft"}]}, candidates: {items: [{id: "alice-candidate", state: "Valid"}]},
      "health-checks": {items: []}, simulations: {items: []},
      "provider-holds": {holds: [{line: "alice-hold"}]}, "inventory-summary": {unselectedText: "alice-inventory"},
      session: {authenticated: true, basic: true, method: "basic", actor: "user:alice"},
    };
    const bob = {authenticated: true, basic: true, method: "basic", actor: "user:bob"};
    // What the page holds out of sight.
    const held = p => vm.runInContext(`JSON.stringify({cache, filter, panelReads: [...panelReads.keys()],
      latestIncidents: [...latestIncidents.keys()], decidedRounds: [...decidedRounds], pendingRows: [...pendingRows.keys()],
      topoSeen, impactSeen, impactShowAll, impactNotice, openIncident, drawerIncident, readinessLoading, readinessAgain,
      reportPeriod, reportFetchedAt, decisionResults: [...decisionResults], drawnResults: [...drawnResults], gpuVisibilityAt: gpuVisibility.at, focusWhenShown, focusMark: !!focusMark})`, p.context);
    // What bob is shown in each view while the first answers are on their way.
    const hang = {...more, session: bob, list: new Promise(() => {}), nodes: new Promise(() => {})};
    for (const name of ["runtime-config", "autonomy/plans", "candidates", "provider-holds", "inventory-summary"]) hang[name] = hang.list;
    async function walk(p) {
      const seen = {};
      for (const view of views) {
        p.context.location.hash = "#/" + view;
        for (let i = 0; i < 4; i++) await settle();
        seen[view] = look(p);
      }
      return seen;
    }
    const p = await panel(html, "overview", more);
    const stored = {};
    Object.assign(p.context.sessionStorage, {setItem: (k, v) => { stored[k] = v; }, removeItem: k => { delete stored[k]; }, getItem: k => stored[k] ?? null});
    const seen = Object.values(await walk(p)).join("\n");
    for (const value of ["alice-topology", "alice-plan", "alice-candidate", "alice-hold", "alice-inventory", "inc-1", "worker-1"]) {
      assert(seen.includes(value), "the page never showed " + value);
    }
    p.context.location.hash = "#/incidents";
    await settle();
    await p.click(p.$("chips").querySelectorAll("button").find(b => b.dataset.filter === "all"));
    assert.equal(stored["kn-filter"], "all");
    p.context.prompt = () => "";
    await openByKey(p);
    await p.click(p.button("dActions", "acknowledge"));
    vm.runInContext('impactNotice = {id: "inc-2", verb: "approve", text: "alice"}; impactShowAll["inc-1#2"] = true; decidedRounds.set("inc-1", 2); decisionResults.add({text: "alice"}); drawnResults.set("inc", {text: "alice"}); focusWhenShown = "healthNode"', p.context);
    let typed = 0;
    for (const el of all(p)) {
      if (["INPUT", "SELECT", "TEXTAREA"].includes(el.tagName)) { el.value = "alice"; el.checked = true; typed++; }
      else if (el.id && !el.children.length && el.id !== "loginErr" && (p.$("shell").contains(el) || p.$("drawer").contains(el))) el.textContent = "alice";
      if (el.id && el.tagName !== "BODY" && !["login", "shell", "drawer", "scrim"].includes(el.id)) el.setAttribute("aria-invalid", "true");
    }
    assert(typed > 25, "only " + typed + " controls");
    p.$("candidateFile").files = [{name: "alice.json"}];
    const unused = JSON.parse(held(await panel(html, "overview", {session: {authenticated: false, basic: true}})));
    const used = JSON.parse(held(p));
    for (const name of ["cache", "filter", "panelReads", "latestIncidents", "decidedRounds", "pendingRows", "topoSeen", "impactSeen",
      "impactShowAll", "impactNotice", "decisionResults", "drawnResults", "openIncident", "drawerIncident", "reportPeriod", "reportFetchedAt", "gpuVisibilityAt", "focusWhenShown"]) {
      assert.notDeepEqual(used[name], unused[name], name + " was not in use");
    }
    p.routes.incidents = 401;
    await p.poll();
    assert.deepEqual(JSON.parse(held(p)), unused);
    assert.equal(p.$("shell").style.display, "none");
    assert.deepEqual(stored, {});
    assert(fresh.getElementById("drawer").inert, "the drawer takes the focus before the first sign-in");
    for (const id of ["shell", "drawer", "toasts"]) assert.equal(p.$(id).innerHTML, fresh.getElementById(id).innerHTML, id);
    const loaded = [...fresh.body.descendants()];
    assert.equal(all(p).length, loaded.length);
    all(p).forEach((el, i) => {
      if (["INPUT", "SELECT", "TEXTAREA"].includes(el.tagName)) {
        assert.deepEqual([el.id, el.value, el.files.length], [loaded[i].id, loaded[i].value, 0]);
        if (p.$("shell").contains(el)) assert.equal(el.checked, loaded[i].checked, el.id);
      }
    });
    // Bob is shown what a page loaded afresh shows, before any answer is there.
    p.context.location.hash = "#/overview";
    await settle();
    Object.assign(p.routes, hang, {incidents: []});
    p.$("lp").value = "bob's password";
    await p.context.doLogin({preventDefault() {}});
    await settle();
    assert.equal(p.$("shell").style.display, "grid");
    assert.equal(p.$("lp").value, "", "the password stays in the sign-in form");
    const other = await panel(html, "overview", {...hang, incidents: []});
    assert.deepEqual(await walk(p), await walk(other));
    // The selector of the report still works on the rebuilt page.
    const asked = [], fetch = p.context.fetch;
    p.context.fetch = (...args) => { asked.push(args[0]); return fetch(...args); };
    p.$("reportWindow").value = "7d";
    p.$("reportWindow").dispatch("change");
    assert(asked.some(url => url.includes("report/recovery?window=7d")), "the selector of the report does nothing");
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
        const message = p.$(action === "decide" ? "dNewestResult" : "toasts").textContent;
        assert(message.includes(id), `after ${action} the message does not name ${id}: ${message}`);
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
  // Details or a preview that the drawer cannot draw do not turn an approve
  // that was not sent into one that may have been, and a preview that was not
  // drawn is not approved. Nothing is left for the browser to report.
  async "an answer that cannot be drawn"(html) {
    const unhandled = [], note = e => unhandled.push(e.message);
    process.on("unhandledRejection", note);
    const digest = "sha256:cur", preview = {schema: "impact-preview/v1", digest, unavailable: null};
    for (const [name, impact, detail, sends] of [
      ["preview not read, bad details", 503, {audit: 5}, 0],
      ["preview not shown, bad details", preview, {audit: 5}, 1],
      ["bad preview", {...preview, warnings: 5}, {audit: []}, 0],
      ["control", preview, {audit: []}, 1],
    ]) {
      const p = await panel(html), drawing = [];
      p.context.console = {error: e => drawing.push(e.message)};
      p.routes.impact = impact;
      p.routes["incidents/inc-1"] = {incident: waiting("inc-1"), impact_preview_digest: digest, ...detail};
      const approve = box => p.$(box).querySelectorAll("button").find(b => b.dataset.decision === "approve");
      await p.click(approve("incRows"));
      await settle(); await settle();
      assert(p.isOpen(), name);
      assert.equal(p.sent.length, 0, name);
      for (const box of ["inc", "d"]) {
        assert.equal(p.$(box + "NewestResult").textContent, notSent("approve"), name);
        assert.equal(p.$(box + "EarlierResult").textContent, "", name);
      }
      assert.equal(drawing.length > 0, name !== "control", name);
      await p.poll();
      await p.click(approve("dActions"));
      await settle(); await settle();
      assert.equal(p.$("dImpact").textContent.includes(digest), sends === 1, name);
      assert.deepEqual(p.sent.map(s => s.body.impact_digest), sends ? [digest] : [], name);
      assert.equal(p.$("dNewestResult").textContent, sends ? "approve recorded for inc-1" : notSent("approve"), name);
    }
    // A preview that cannot be drawn is a failed read, with its Retry.
    const p = await panel(html), text = id => p.$(id).textContent;
    p.context.console = {error() {}};
    const approve = () => p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "approve");
    const retry = () => p.$("dImpact").querySelectorAll("button").find(b => b.dataset.action === "retry-impact");
    const failed = when => {
      assert.match(text("dImpactNotice"), /not sent.*round 2 could not be read.*Retry/, when);
      assert.match(text("dImpact"), /could not be read/, when);
      assert(retry(), when);
      assert.equal(p.sent.length, 0, when);
    };
    p.routes.impact = {...preview, warnings: 5};
    p.routes.digest = digest;
    await p.click(p.$("incRows").querySelectorAll("button").find(b => b.dataset.decision === "approve"));
    await settle(); await settle();
    failed("first press");
    await p.click(approve());
    await settle(); await settle();
    failed("second press");
    await p.poll();
    failed("poll");
    await p.click(retry());
    await settle(); await settle();
    failed("Retry, still bad");
    p.routes.impact = preview;
    await p.click(retry());
    await settle(); await settle();
    assert(text("dImpact").includes(digest));
    assert.match(text("dImpactNotice"), /not sent.*Read the impact preview of round 2/);
    assert.equal(p.sent.length, 0);
    await p.click(approve());
    await settle(); await settle();
    assert.deepEqual(p.sent.map(s => s.body.impact_digest), [digest]);
    // The rest of a long list, asked for with its button.
    const items = Array.from({length: 13}, (_, i) => ({namespace: "a", name: "w" + i}));
    items[12] = null;
    const q = await panel(html);
    q.context.console = {error() {}};
    q.routes.impact = {...preview, workloads: {items}};
    q.routes.digest = digest;
    await q.click(q.button("incRows", "open-incident", "inc-1"));
    await settle(); await settle();
    assert(q.$("dImpact").textContent.includes(digest));
    await q.click(q.$("dImpact").querySelectorAll("button").find(b => b.dataset.action === "toggle-impact-items"));
    assert.match(q.$("dImpact").textContent, /could not be read/);
    await q.click(q.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "approve"));
    await settle(); await settle();
    assert.equal(q.sent.length, 0);
    // The same with a notice above the list that asks to read it.
    const r = await panel(html);
    r.context.console = {error() {}};
    r.routes.impact = q.routes.impact;
    await r.click(r.$("incRows").querySelectorAll("button").find(b => b.dataset.decision === "approve"));
    await settle(); await settle();
    assert.match(r.$("dImpactNotice").textContent, /not sent.*Read the impact preview of round 2/);
    await r.click(r.$("dImpact").querySelectorAll("button").find(b => b.dataset.action === "toggle-impact-items"));
    assert(r.$("dImpact").querySelectorAll("button").some(b => b.dataset.action === "retry-impact"));
    assert.match(r.$("dImpactNotice").textContent, /not sent.*round 2 could not be read.*Retry/);
    q.routes.impact = preview;
    await q.poll(); // reads it again
    assert(q.$("dImpact").textContent.includes(digest));
    process.off("unhandledRejection", note);
    assert.deepEqual(unhandled, []);
  },
  // Approve pressed while the drawer still reads the preview: whichever read
  // is answered first, only the next press has seen it.
  async "a preview drawn while a press waits"(html) {
    const preview = n => ({schema: "impact-preview/v1", digest: "sha256:round" + n, unavailable: null});
    for (const from of ["open", "poll"]) for (const first of ["drawer", "press"]) for (const apart of [false, true]) {
      const name = [from, first, apart].join(" "), p = await panel(html);
      const approve = () => p.click(p.$("dActions").querySelectorAll("button").find(b => b.dataset.decision === "approve"));
      const open = () => p.click(p.button("incRows", "open-incident", "inc-1"));
      p.routes.impact = preview(2);
      p.routes.digest = "sha256:round2";
      if (from === "poll") await open();
      p.routes.incidents[0] = {...waiting("inc-1"), approval_epoch: 3, resource_version: 4};
      p.routes.digest = "sha256:round3";
      const answer = {};
      p.routes.impact = new Promise(resolve => answer.drawer = resolve);
      await (from === "poll" ? p.poll() : open());
      p.routes.impact = new Promise(resolve => answer.press = resolve);
      await approve();
      assert(!p.$("dImpact").textContent.includes("round3"), name);
      answer[first](preview(3));
      if (apart) await settle();
      answer[first === "press" ? "drawer" : "press"](preview(3));
      await settle(); await settle();
      assert.equal(p.sent.length, 0, name);
      assert.equal(p.$("dNewestResult").textContent, notSent("approve"), name);
      assert.match(p.$("dImpactNotice").textContent, /not sent.*Read the impact preview of round 3/, name);
      assert(p.$("dImpact").textContent.includes("sha256:round3"), name);
      await approve();
      await settle(); await settle();
      assert.deepEqual(p.sent.map(s => [s.body.park_epoch, s.body.impact_digest]), [[3, "sha256:round3"]], name);
    }
    // Read by the first press and never drawn: its person did something else.
    const p = await panel(html);
    let answer;
    p.routes.impact = new Promise(resolve => answer = resolve);
    await p.click(rowButton(p, "inc-1", "approve"));
    await p.press("Escape");
    answer(preview(2));
    await settle(); await settle();
    assert(!p.isOpen());
    await p.click(rowButton(p, "inc-1", "approve"));
    await settle(); await settle();
    assert.equal(p.sent.length, 0);
    assert(p.$("dImpact").textContent.includes("sha256:round2"));
  },
  // The notice in the drawer follows the incident: it asks to read a preview
  // again only while that read failed, and to decide only while the round it
  // tells of can be decided.
  async "the notice follows the round"(html) {
    const preview = n => ({schema: "impact-preview/v1", digest: "sha256:round" + n, unavailable: null});
    const notice = p => p.$("dImpactNotice").style.display === "block" ? p.$("dImpactNotice").textContent : "";
    const approve = (p, box) => p.$(box).querySelectorAll("button").find(b => b.dataset.decision === "approve");
    const marked = {"KubeNeuron-Error": "v1", "Content-Type": "text/plain"};
    const start = async kind => {
      const p = await panel(html);
      if (kind === "failed") p.routes.impact = 503;
      else if (kind === "unshown") p.routes.impact = preview(2);
      else {
        p.routes.impact = 404;
        p.routes.marked = {...marked, "X-Approval-Conflict": kind, "X-Approval-Decision": "approved"};
        p.routes["incidents/inc-1/approve"] = 409;
      }
      // Someone else's decision: the list and the details still show the round.
      if (kind === "already-decided") p.routes["incidents/inc-1"] = {incident: waiting("inc-1"), audit: [], decision: "approved"};
      await p.click(approve(p, "incRows"));
      await settle(); await settle();
      assert.match(notice(p), {failed: /not sent.*round 2 could not be read.*Retry/, unshown: /not sent.*Read the impact preview of round 2/,
        "request-changed": /not recorded.*click Approve or Reject again/, "already-decided": /not recorded.*was already decided/}[kind], kind);
      return p;
    };
    const next = async (p, round, more = {}) => {
      delete p.routes["incidents/inc-1"];
      p.routes.incidents[0] = {...waiting("inc-1"), approval_epoch: round, resource_version: 4, ...more};
      p.routes.impact = p.routes.impact === 404 ? 404 : preview(round);
      p.routes.digest = p.routes.impact.digest;
      await p.poll();
    };
    for (const kind of ["failed", "unshown", "request-changed", "already-decided"]) {
      // Another round is up for a decision.
      let p = await start(kind);
      await next(p, 3);
      if (kind === "request-changed") assert.match(notice(p), /click Approve or Reject again/);
      else assert.equal(notice(p), "", kind + ", round 3");
      delete p.routes["incidents/inc-1/approve"];
      await p.click(approve(p, "dActions"));
      assert.equal(p.sent.at(-1).body.park_epoch, 3);
      assert.match(told(p, "dActions"), /^approve recorded for inc-1/);
      assert.equal(notice(p), "", kind + ", round 3 approved");
      // Nothing is up for a decision any more.
      p = await start(kind);
      await next(p, 2, {state: "EXECUTING"});
      if (kind === "already-decided") assert.match(notice(p), /was already decided/);
      else assert.equal(notice(p), "", kind + ", no round");
      p = await start(kind);
      p.routes["incidents/inc-1"] = {incident: waiting("inc-1"), audit: [], decision: "approved"};
      await p.poll();
      if (kind === "already-decided") assert.match(notice(p), /was already decided/);
      else assert.equal(notice(p), "", kind + ", decided elsewhere");
    }
    // The same round, read by a refresh.
    let p = await start("failed");
    await p.poll();
    assert.match(notice(p), /Retry/, "not read yet");
    await next(p, 2);
    assert.match(notice(p), /^approve not sent\. Read the impact preview of round 2 below/);
    assert(!p.button("dImpact", "retry-impact"));
    // A newer preview of the round that cannot be read.
    p.routes.digest = "sha256:newer";
    p.routes.impact = 503;
    await p.poll();
    assert.match(notice(p), /could not be read.*Retry/);
    assert(p.button("dImpact", "retry-impact"));
    // Retry finds that the round has no preview.
    p.routes.digest = undefined;
    p.routes.impact = 404;
    await p.click(p.button("dImpact", "retry-impact"));
    await settle(); await settle();
    assert.equal(notice(p), "", "no preview");
  },
  // A person must not approve inside a wait they cannot see: with a hold
  // recorded for a round that waits for its decision, the first Approve in
  // the list opens the drawer, which names the wait, and sends nothing. The
  // same with a preview, with previews off and with none for the round.
  async "an approve in the list shows the wait first"(html) {
    const at = m => `2026-12-22T13:0${m}:00Z`, A = "AWAITING_APPROVAL";
    const asked = {time: at(1), from_state: "EVALUATING", to_state: A, actor: "system", action: "cordon", result: ""};
    const holds = (m, result) => ({time: at(m), from_state: A, to_state: A, actor: "system", action: "recovery-held", result});
    // Every answer is a new object, as from the controller.
    const shows = (p, audit, more = {}) => {
      p.routes.incidents = p.routes.incidents.map(i => ({...i}));
      p.routes["incidents/inc-1"] = {incident: p.routes.incidents[0], audit, impact_preview_digest: p.routes.digest,
      approval_step: "cordon", approval_deadline: at(9), ...more};
    };
    const start = async (impact, audit, more) => {
      const p = await panel(html, "incidents", {impact, digest: impact.digest});
      shows(p, audit, more);
      await p.poll();
      return p;
    };
    const press = async (p, box, verb = "approve") => {
      await p.click(p.$(box).querySelectorAll("button").find(b => b.dataset.decision === verb && b.dataset.id === "inc-1"));
      await settle(); await settle();
    };
    const notice = p => p.$("dImpactNotice").style.display === "block" ? p.$("dImpactNotice").textContent : "";
    const names = p => p.$("dMeta").querySelectorAll(".k").map(k => k.textContent);
    const off = {"previews off": 404, "none for the round": {schema: "impact-preview/v1", digest: "", unavailable: {reason: "earlier"}}};
    const preview = {schema: "impact-preview/v1", digest: "sha256:cur", unavailable: null};
    for (const [name, impact] of [...Object.entries(off), ["a preview", preview]]) for (const again of ["incRows", "dActions"]) {
      const when = name + ", then " + again, p = await start(impact, [asked, holds(2, "wait <a>")]);
      await press(p, "incRows");
      assert.equal(p.sent.length, 0, when);
      assert(p.isOpen(), when);
      assert.equal(told(p, "incRows"), notSent("approve"), when);
      assert.deepEqual(names(p).slice(0, 3), ["Approval request", "Waits", "Class"], when);
      assert.equal(names(p).filter(k => k === "Waits" || k === "Approval request").length, 2, when);
      assert.match(p.$("dMeta").textContent, /wait <a> \(recorded /, when);
      assert.match(notice(p), name === "a preview" ? /not sent.*Read the impact preview of round 2/ : /not sent.*hold.*“Waits” at the top.*click Approve again/, when);
      await press(p, again);
      assert.deepEqual(p.sent.map(s => [s.route, s.body.park_epoch]), [["incidents/inc-1/approve", 2]], when);
      assert.equal(notice(p), "", when);
    }
    // Seen in the drawer before: the list sends at once. A later hold is
    // another wait, and is shown again, also after the preview was read.
    for (const [name, impact] of [...Object.entries(off), ["a preview", preview]]) {
      const p = await start(impact, [asked, holds(2, "first")]);
      await openByKey(p);
      await settle(); await settle();
      await p.press("Escape");
      shows(p, [asked, holds(2, "first"), holds(3, "second")]);
      await p.poll();
      await press(p, "incRows");
      assert.equal(p.sent.length, 0, name);
      assert.match(p.$("dMeta").textContent, /second \(recorded /, name);
      assert.match(notice(p), /not sent.*hold.*Waits/, name);
      await p.press("Escape");
      await p.poll();
      await press(p, "incRows");
      assert.equal(p.sent.length, 1, name);
    }
    // Reject, a round without a hold, and one whose hold ended before the
    // press go out on the first click.
    for (const [name, verb, audit] of [["reject", "reject", [asked, holds(2, "a")]], ["no hold", "approve", [asked]],
      ["hold of the step before", "approve", [{...holds(0, "a"), from_state: "EVALUATING", to_state: "EVALUATING"}, asked]],
      ["ended", "approve", [asked, {...holds(2, "a"), params: {held_for: "alert-node-report"}}, {...holds(3, ""), action: "alert-matched"}]]]) {
      const p = await start(404, audit);
      await press(p, "incRows", verb);
      assert.deepEqual(p.sent.map(s => s.route), ["incidents/inc-1/" + verb], name);
      assert(!p.isOpen(), name);
    }
    // So does a round whose hold the drawer showed and that has ended since.
    {
      const p = await start(404, [asked, holds(2, "a")]);
      await openByKey(p);
      await p.press("Escape");
      shows(p, [asked, holds(2, "a"), {...holds(3, ""), action: "wait-for-node-repair"}]);
      await p.poll();
      await press(p, "incRows");
      assert.equal(p.sent.length, 1);
    }
    // The details cannot be read: the wait was not shown, so nothing is sent,
    // now or after a refresh, until the drawer has shown it.
    let p = await start(404, [asked, holds(2, "a")]);
    p.routes["incidents/inc-1"] = 503;
    await press(p, "incRows");
    assert.equal(p.sent.length, 0);
    assert.equal(notice(p), "");
    await p.press("Escape");
    shows(p, [asked, holds(2, "a")]);
    await p.poll();
    await press(p, "incRows");
    assert.equal(p.sent.length, 0);
    assert.match(notice(p), /hold/);
    await press(p, "incRows");
    assert.equal(p.sent.length, 1);
    // The notice goes with the hold and with the round.
    for (const [name, audit, more] of [["ended", [asked, {...holds(3, ""), action: "wait-for-node-repair"}], {}], ["decided", [asked, holds(2, "a")], {decision: "approved"}]]) {
      p = await start(404, [asked, holds(2, "a")]);
      await press(p, "incRows");
      assert.match(notice(p), /hold/, name);
      shows(p, audit, more);
      await p.poll();
      assert.equal(notice(p), "", name);
    }
    p = await start(404, [asked, holds(2, "a")]);
    await press(p, "incRows");
    p.routes.incidents = [{...p.routes.incidents[0], approval_epoch: 3, resource_version: 4}, ...p.routes.incidents.slice(1)];
    shows(p, [asked, holds(2, "a"), asked, holds(3, "b")]);
    await p.poll();
    assert.match(p.$("dMeta").textContent, /b \(recorded /);
    assert.equal(notice(p), "", "another round");
    // What the next person signs in to was not shown to them.
    p = await start(404, [asked, holds(2, "a")]);
    await openByKey(p);
    p.context.resetPage();
    assert.equal(vm.runInContext("Object.keys(holdsSeen).length", p.context), 0);
    // A hold that the panel reads only after the press stops nothing: the
    // controller holds an approved round too. The approval goes out once, a
    // later read opens no drawer and takes no focus from the list, and the
    // details name the wait.
    for (const [name, impact] of [...Object.entries(off), ["a preview", preview]]) for (const box of ["incRows", "dActions"]) {
      const when = name + ", " + box;
      p = await start(impact, [asked]);
      await openByKey(p);
      await settle(); await settle();
      if (box === "incRows") await p.press("Escape");
      shows(p, [asked, holds(2, "late")]);
      const late = p.routes["incidents/inc-1"];
      let answer;
      p.routes["incidents/inc-1"] = new Promise(resolve => { answer = resolve; });
      await p.poll();
      await press(p, box);
      assert.deepEqual(p.sent.map(s => s.route), ["incidents/inc-1/approve"], when);
      await p.press("Tab");
      const focus = p.focus;
      assert.equal(focus.tagName, "BUTTON", when);
      answer(late);
      p.routes["incidents/inc-1"] = late;
      await settle(); await settle();
      const quiet = text => {
        assert.equal(p.sent.length, 1, when + text);
        assert.equal(p.isOpen(), box === "dActions", when + text);
        if (box === "incRows") assert.equal(describe(p.focus), describe(focus), when + text);
        assert.equal(notice(p), "", when + text);
      };
      quiet(", the late read");
      shows(p, [asked, holds(2, "late"), {...holds(3, ""), action: "approval-approved"}, holds(4, "after it")], {decision: "approved"});
      await p.poll();
      await settle(); await settle();
      quiet(", the next read");
      if (box === "incRows") await openByKey(p);
      assert.match(p.$("dMeta").textContent, /after it \(recorded /, when);
    }
    // Without a hold, with a decision and in OPEN the order stays.
    for (const [audit, decision] of [[[asked], ""], [[asked, holds(2, "a")], "approved"]]) {
      p = await start(404, audit, {decision});
      await openByKey(p);
      assert.equal(names(p)[0], "Class", decision);
      assert(names(p).includes(decision ? "Waits" : "Approval request"), decision);
    }
    p = await start(404, []);
    p.routes.incidents = [incident("inc-1", {state: "OPEN", resource_version: 4}), ...p.routes.incidents.slice(1)];
    shows(p, [{...holds(2, "a"), from_state: "OPEN", to_state: "OPEN"}], {approval_step: "", approval_deadline: ""});
    await p.poll();
    await openByKey(p);
    assert.equal(names(p)[0], "Class");
    assert.equal(names(p).at(-1), "Waits");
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
