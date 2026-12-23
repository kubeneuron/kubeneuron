// SPDX-License-Identifier: Apache-2.0
//
// Appended to the panel's script by panel_escape.js, so it sees the panel's own
// top-level names. Signs in, renders every view, opens the drawer of each
// incident and runs the actions that render what the API answers, once as the
// API accepts them and once as it refuses them.
__harness.done = (async () => {
  const H = __harness;
  const run = async (name, f) => {
    try { await f(); } catch (e) { H.errors.push(name + ": " + String(e && e.stack ? e.stack.split("\n").slice(0, 4).join(" | ") : e)); }
  };
  const list = v => (Array.isArray(v) ? v : []);
  me = {authenticated: true, basic: true, sso: true, actor: H.marker("session.actor"), method: H.marker("session.method")};
  // The page signs in on its own when it loads; let that finish first, as a
  // new sign-in drops the answers that are still on the way.
  for (let i = 0; i < 20; i++) await Promise.resolve();
  await run("enterApp", () => enterApp());
  await run("load", async () => {
    cache.pause = await api("/api/v1/pause");
    cache.incidents = await api("/api/v1/incidents");
    cache.nodes = await api("/api/v1/nodes");
  });
  for (const f of [renderOverview, renderIncidents, renderFleet]) await run(f.name, () => f());
  for (const view of VIEWS) {
    location.hash = "#/" + view;
    await run("view " + view, () => loadView(view));
  }
  await run("loadReadiness(again)", () => loadReadiness(true));
  // The Fleet view fetches each node's topology in the background and renders
  // again when it arrives.
  location.hash = "#/fleet";
  await run("renderFleet(topology)", async () => {
    renderFleet();
    for (let i = 0; i < 20; i++) await Promise.resolve();
    renderFleet();
    renderOverview();
  });
  for (const inc of list(cache.incidents)) {
    await run("openDrawer", () => openDrawer(inc.id));
    await run("recomputeImpact", () => recomputeImpact(inc.id));
  }
  for (const c of list(cache.candidates)) {
    await run("showPreview", () => showPreview(c.id));
    await run("createPreview", () => createPreview(c.id));
  }
  for (const plan of list(cache.autonomy)) {
    await run("showAutonomy", () => showAutonomy(plan.id));
  }
  await run("tick", () => tick());

  // The API refuses: the panel shows what it answers.
  const inc = list(cache.incidents)[0];
  if (inc) {
    // An approve goes out only on a preview the drawer showed.
    impactSeen[inc.id + "#1"] = {digest: H.marker("seen.digest"), unavailable: false, doc: null, shown: true};
    for (const conflict of ["already-decided", "request-changed"]) {
      // The incident waits for round 1, and the button pressed is in its place.
      decidedRounds.delete(inc.id);
      latestIncidents.set(inc.id, {id: inc.id, resource_version: 1, state: "AWAITING_APPROVAL", approval_epoch: 1, missing: false});
      const button = {dataset: {action: "decide", id: inc.id, decision: "approve", round: "1"}, disabled: false,
        getClientRects: () => [{}], closest: () => ({querySelectorAll: () => [button]})};
      H.setFailing({status: 409, conflict});
      await run("decide " + conflict, () => decide(inc.id, "approve", 1, button));
      H.setFailing(null);
      await run("renderDrawer " + conflict, () => renderDrawer());
    }
  }
  H.setFailing({status: 403, conflict: "kubeneuronctl"});
  if (inc) {
    await run("acknowledge refused", () => acknowledgeIncident(inc.id, 1));
    await run("resolve refused", () => resolveIncident(inc.id, 1));
  }
  await run("health check refused", () => requestHealthCheck());
  await run("simulation refused", () => createSimulation());
  await run("autonomy plan refused", () => createAutonomyPlan());
  for (const plan of list(cache.autonomy)) {
    await run("approveAutonomy refused", () => approveAutonomy(plan.id));
  }
  H.setFailing(null);
})();
