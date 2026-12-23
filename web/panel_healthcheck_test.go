// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The texts of the Health check form.
const (
	healthMissingBoth   = "health check needs a node and a reason"
	healthMissingNode   = "health check needs a node"
	healthMissingReason = "health check needs a reason"
	healthDryRunHint    = "This installation is in DryRun: no diagnostic runs, and an accepted Quick or Extended request is recorded as blocked. Passive is not blocked by DryRun."
)

// healthCheckForm runs script under node after the panel functions named,
// with a page of stub elements, and decodes what it writes.
func healthCheckForm(t *testing.T, script string, out any, names ...string) {
	t.Helper()
	node := lookNode(t, "the Health check form is not exercised")
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	var src strings.Builder
	src.WriteString(`
const els = {};
const el = id => els[id] || (els[id] = {id, value: "", attrs: {}, classes: new Set(["hide"]), focused: false, innerHTML: "",
  setAttribute(k, v){ this.attrs[k] = v; }, removeAttribute(k){ delete this.attrs[k]; }, focus(){ this.focused = true; },
  classList: {toggle(c, on){ const s = els[id].classes; if(on) s.add(c); else s.delete(c); }}});
const $ = el;
const toasts = [], calls = [];
const toast = (msg, kind) => toasts.push([msg, kind]);
let answers = {};
let api = async (path, method) => { calls.push((method || "GET") + " " + path.split("?")[0]); const a = answers[path.split("?")[0]]; if(a instanceof Error) throw a; return a; };
const actor = () => "web-panel", operationKey = () => "k", renderOperations = () => {}, latestLine = () => "";
const cache = {executionMode: ""};
`)
	src.WriteString(panelReadState(t, page))
	for _, name := range names {
		src.WriteString(panelFunction(t, page, name) + "\n")
	}
	src.WriteString("(async () => {\n" + script + "\n})().catch(e => { process.stdout.write(JSON.stringify({error: String(e)})); });\n")
	got, err := exec.Command(node, "-e", src.String()).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, got)
	}
	var fail struct{ Error string }
	if json.Unmarshal(got, &fail) == nil && fail.Error != "" {
		t.Fatalf("script: %s", fail.Error)
	}
	if err := json.Unmarshal(got, out); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
}

// Node and reason are marked required, the DryRun hint sits beside the
// profile selector with its text, hidden until the panel knows the mode.
func TestPanelHealthCheckFormMarksRequiredFieldsAndHoldsTheHint(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, id := range []string{"healthNode", "healthReason"} {
		tag := regexp.MustCompile(`<input id="` + id + `"[^>]*>`).FindString(page)
		if !strings.Contains(tag, " required") || !strings.Contains(tag, `aria-required="true"`) {
			t.Errorf("%s is not marked required: %s", id, tag)
		}
	}
	if regexp.MustCompile(`<input id="healthDevice"[^>]*required`).MatchString(page) {
		t.Error("the device ID is marked required")
	}
	row := regexp.MustCompile(`<select id="healthProfile">.*?</div><p id="healthDryRun" class="([^"]*)">([^<]*)</p>`).FindStringSubmatch(page)
	if row == nil {
		t.Fatal("no DryRun hint beside the profile selector")
	}
	if !strings.Contains(" "+row[1]+" ", " hide ") {
		t.Errorf("the hint is shown before the mode is read: class %q", row[1])
	}
	if row[2] != healthDryRunHint {
		t.Errorf("hint %q, want %q", row[2], healthDryRunHint)
	}
}

// A request with node or reason empty names what is missing, marks it and
// sends nothing; with both filled it goes out.
func TestPanelHealthCheckNamesTheMissingField(t *testing.T) {
	var got []struct {
		Toasts        [][2]string
		Calls         []string
		NodeInvalid   string
		ReasonInvalid string
		Focused       string
	}
	healthCheckForm(t, `
const out = [];
for (const [node, reason] of [["", ""], ["", "r"], ["n", ""], [" n ", " r "]]) {
  for (const k of Object.keys(els)) delete els[k];
  toasts.length = 0; calls.length = 0;
  $("healthNode").value = node; $("healthReason").value = reason; $("healthProfile").value = "Quick";
  answers = {"/api/v1/health-checks": {id: "hc-1", state: "queued"}};
  await requestHealthCheck();
  out.push({Toasts: toasts.slice(), Calls: calls.slice(), NodeInvalid: $("healthNode").attrs["aria-invalid"], ReasonInvalid: $("healthReason").attrs["aria-invalid"],
    Focused: ["healthNode", "healthReason"].filter(id => els[id].focused).join(",")});
}
process.stdout.write(JSON.stringify(out));
`, &got, "healthCheckMissing", "requestHealthCheck", "loadOperations", "renderHealthDryRun")
	want := []struct{ toast, node, reason, focused string }{
		{healthMissingBoth, "true", "true", "healthNode"},
		{healthMissingNode, "true", "false", "healthNode"},
		{healthMissingReason, "false", "true", "healthReason"},
	}
	for i, w := range want {
		g := got[i]
		if len(g.Calls) != 0 || len(g.Toasts) != 1 || g.Toasts[0] != [2]string{w.toast, "bad"} || g.NodeInvalid != w.node || g.ReasonInvalid != w.reason || g.Focused != w.focused {
			t.Errorf("case %d: %+v, want toast %q, invalid node %s reason %s, focus %s and no request", i, g, w.toast, w.node, w.reason, w.focused)
		}
	}
	if g := got[3]; len(g.Calls) == 0 || g.Calls[0] != "POST /api/v1/health-checks" || g.NodeInvalid != "false" || g.ReasonInvalid != "false" {
		t.Errorf("filled form: %+v, want the request sent", g)
	}
}

// The hint shows and describes the profile selector only while the controller
// reports DryRun; a runtime configuration that cannot be read takes it away
// and does not stop the view.
func TestPanelHealthCheckShowsTheDryRunHintOnlyInDryRun(t *testing.T) {
	var got []struct {
		Hidden    bool
		Described string
		Toasts    [][2]string
		Calls     []string
	}
	healthCheckForm(t, `
const out = [];
for (const mode of ["dry-run", "enabled", "paused", "unknown", "", "error"]) {
  toasts.length = 0; calls.length = 0;
  answers = {"/api/v1/candidates": {items: []}, "/api/v1/health-checks": {items: []}, "/api/v1/simulations": {items: []},
    "/api/v1/runtime-config": mode === "error" ? Object.assign(new Error("runtime configuration identity not published yet"), {status: 503}) : (mode ? {execution_mode: mode} : {})};
  await loadOperations();
  out.push({Hidden: $("healthDryRun").classes.has("hide"), Described: $("healthProfile").attrs["aria-describedby"] || "", Toasts: toasts.slice(), Calls: calls.slice()});
}
process.stdout.write(JSON.stringify(out));
`, &got, "healthCheckMissing", "renderHealthDryRun", "loadOperations")
	for i, hidden := range []bool{false, true, true, true, true, true} {
		g := got[i]
		if g.Hidden != hidden || (g.Described == "healthDryRun") == hidden || len(g.Toasts) != 0 || !strings.Contains(strings.Join(g.Calls, " "), "GET /api/v1/runtime-config") {
			t.Errorf("case %d: %+v, want hidden %v, no toast, the runtime configuration read", i, g, hidden)
		}
	}
}

// A 403 from the runtime configuration route still permits the other
// Operations reads. A 401 ends the session and cancels outstanding reads.
// Neither case shows the hint or an error toast.
func TestPanelHealthCheckHintRefusedSignIn(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	realAPI := panelFunction(t, string(raw), "panelRequest") + "\n" + panelFunction(t, string(raw), "inSession") + "\n" + strings.Replace(panelFunction(t, string(raw), "api"), "async function api(", "async function realApi(", 1)
	var got []struct {
		Hidden, Loaded bool
		Toasts         [][2]string
		Ended          int
	}
	healthCheckForm(t, fmt.Sprintf(`
%s
api = realApi;
let ended = 0;
globalThis.sessionEnded = () => {
  ended++;
  sessionEnded.epoch = ended;
  panelReads.clear();
};
globalThis.decidedHeaders = () => ({});
const out = [];
for (const status of [403, 401]) {
  toasts.length = 0; ended = 0; cache.candidates = undefined;
  globalThis.fetch = async path => {
    const p = path.split("?")[0];
    const refused = p === "/api/v1/runtime-config";
    return {status: refused ? status : 200, ok: !refused, headers: {get: () => null},
      text: async () => "refused", json: async () => ({items: [{id: p}]})};
  };
  // The reads of an ended session never settle.
  await Promise.race([loadOperations(), new Promise(done => setTimeout(done, 20))]);
  out.push({Hidden: $("healthDryRun").classes.has("hide"), Loaded: Array.isArray(cache.candidates) && cache.candidates.length === 1, Toasts: toasts.slice(), Ended: ended});
}
process.stdout.write(JSON.stringify(out));
`, realAPI), &got, "healthCheckMissing", "renderHealthDryRun", "loadOperations")
	for i, status := range []int{403, 401} {
		g := got[i]
		if !g.Hidden || g.Loaded != (status == 403) || len(g.Toasts) != 0 {
			t.Errorf("runtime configuration refused with %d: %+v, want loaded=%t, no hint, no toast", status, g, status == 403)
		}
	}
	if got[0].Ended != 0 || got[1].Ended != 1 {
		t.Errorf("sessions ended %d on 403 and %d on 401, want 0 and 1", got[0].Ended, got[1].Ended)
	}
}

// The incident drawer offers the Health check form for the incident's node,
// in every state, and nothing for an incident that names no node.
func TestPanelDrawerOffersTheHealthCheckOnlyForANode(t *testing.T) {
	const label = ">Health check for this node</button>"
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `$("dActions").innerHTML = rowActions(inc, true, d.decision) + healthCheckControl(inc);`) {
		t.Fatal("the drawer does not add the Health check control")
	}
	node := "gpu-a'\"</button><b>x</b>&amp;"
	var got map[string]string
	panelScript(t, []string{"healthCheckControl"}, `
const node = JSON.parse(process.argv[1]);
const out = {};
for (const state of ["AWAITING_APPROVAL", "EXECUTING", "RESOLVED", "CLOSED"]) out[state] = healthCheckControl({id: "i-1", state, target: {node}});
out.empty = healthCheckControl({id: "i-2", state: "RESOLVED", target: {node: ""}});
out.noTarget = healthCheckControl({id: "i-3", state: "RESOLVED"});
process.stdout.write(JSON.stringify(out));
`, node, &got)
	want := `data-action="health-check-node" data-node="gpu-a&#39;&quot;&lt;/button&gt;&lt;b&gt;x&lt;/b&gt;&amp;amp;"`
	for _, state := range []string{"AWAITING_APPROVAL", "EXECUTING", "RESOLVED", "CLOSED"} {
		if c := got[state]; strings.Count(c, "<button") != 1 || !strings.Contains(c, want) || !strings.HasSuffix(c, label) {
			t.Errorf("%s: %q, want one button with the node escaped", state, c)
		}
	}
	if got["empty"] != "" || got["noTarget"] != "" {
		t.Errorf("an incident without a node got %q and %q, want no control", got["empty"], got["noTarget"])
	}
}

// The control fills only the node, closes the drawer and shows Operations; it
// sends no request of its own and leaves the profile and the reason as they are.
func TestPanelDrawerHealthCheckFillsTheNodeOnly(t *testing.T) {
	var got []struct {
		Node, Invalid, Reason, Profile, Hash string
		Closed, Routed                       int
		Calls                                []string
	}
	healthCheckForm(t, `
const out = [];
for (const hash of ["#/incidents", "#/operations"]) {
  let closed = 0, routed = 0;
  globalThis.closeDrawer = () => { closed++; };
  globalThis.route = () => { routed++; };
  globalThis.location = {hash};
  $("healthNode").value = "older-node"; $("healthNode").setAttribute("aria-invalid", "true");
  $("healthReason").value = hash === "#/operations" ? "typed before" : "";
  $("healthProfile").value = hash === "#/operations" ? "Quick" : "Passive";
  calls.length = 0;
  openHealthCheck("gpu-node-7");
  out.push({Node: $("healthNode").value, Invalid: $("healthNode").attrs["aria-invalid"], Reason: $("healthReason").value,
    Profile: $("healthProfile").value, Hash: location.hash, Closed: closed, Routed: routed, Calls: calls.slice()});
}
process.stdout.write(JSON.stringify(out));
`, &got, "openHealthCheck")
	for i, want := range []struct{ reason, profile string }{{"", "Passive"}, {"typed before", "Quick"}} {
		g := got[i]
		if g.Node != "gpu-node-7" || g.Invalid != "false" || g.Reason != want.reason || g.Profile != want.profile ||
			g.Hash != "#/operations" || g.Closed != 1 || len(g.Calls) != 0 {
			t.Errorf("case %d: %+v", i, g)
		}
	}
	// From another view the hash change routes; on Operations it calls route.
	if got[0].Routed != 0 || got[1].Routed != 1 {
		t.Errorf("route calls %d and %d, want 0 and 1", got[0].Routed, got[1].Routed)
	}
}

// The control clears a device ID typed earlier when it fills a node other
// than the one in the field, and keeps it when the node is the same.
func TestPanelDrawerHealthCheckClearsTheDeviceOfAnotherNode(t *testing.T) {
	var got []struct{ Node, Device string }
	healthCheckForm(t, `
globalThis.closeDrawer = () => {};
globalThis.route = () => {};
globalThis.location = {hash: "#/operations"};
const out = [];
for (const typed of ["older-node", "", "gpu-node-7", " gpu-node-7 "]) {
  $("healthNode").value = typed;
  $("healthDevice").value = "GPU-1234";
  openHealthCheck("gpu-node-7");
  out.push({Node: $("healthNode").value, Device: $("healthDevice").value});
}
process.stdout.write(JSON.stringify(out));
`, &got, "openHealthCheck")
	for i, want := range []string{"", "", "GPU-1234", "GPU-1234"} {
		if g := got[i]; g.Node != "gpu-node-7" || g.Device != want {
			t.Errorf("case %d: %+v, want node gpu-node-7 and device %q", i, g, want)
		}
	}
}

// A request whose run ends blocked or failed at once shows the run's outcome
// in red; any other state is shown in green. A refusal for missing roles,
// marked by its header, is kept under the form as the server wrote it; any
// other refusal is shown as before.
func TestPanelHealthCheckShowsAStoppedRunAndARoleRefusal(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	realAPI := panelFunction(t, string(raw), "panelRequest") + "\n" + panelFunction(t, string(raw), "inSession") + "\n" + strings.Replace(panelFunction(t, string(raw), "api"), "async function api(", "async function realApi(", 1)
	const roles = "this request needs the KubeNeuron role <operator>; see docs"
	var got []struct {
		Toasts [][2]string
		Note   string
		Markup string
	}
	healthCheckForm(t, fmt.Sprintf(`
%s
api = realApi;
globalThis.sessionEnded = () => {};
globalThis.decidedHeaders = () => ({});
const out = [];
const answer = (status, body, refusal) => async () => ({status, ok: status < 300,
  headers: new Map([["KubeNeuron-Error", "v1"], ["Content-Type", "text/plain"], ["KubeNeuron-Refusal", refusal]]),
  text: async () => body, json: async () => JSON.parse(body)});
for (const reply of [
  answer(201, JSON.stringify({id: "hc-1", state: "failed", outcome: "diagnostic action could not be queued before dispatch"})),
  answer(201, JSON.stringify({id: "hc-2", state: "blocked", outcome: "Unknown: NoHealthyAgent — No agent has reported"})),
  answer(201, JSON.stringify({id: "hc-3", state: "queued"})),
  answer(201, JSON.stringify({id: "hc-4", state: "completed", outcome: "captured existing evidence without device work"})),
  answer(403, %q + "\n", "roles"),
  answer(403, "forbidden\n", null),
  answer(403, "forbidden\n", "other"),
]) {
  toasts.length = 0; delete els.healthNote;
  globalThis.fetch = async path => path === "/api/v1/health-checks" ? reply() : {status: 200, ok: true, headers: {get: () => null}, json: async () => ({items: []})};
  $("healthNode").value = "gpu-a"; $("healthReason").value = "verify"; $("healthProfile").value = "Quick";
  await requestHealthCheck();
  out.push({Toasts: toasts.slice(), Note: $("healthNote").textContent, Markup: $("healthNote").innerHTML});
}
process.stdout.write(JSON.stringify(out));
`, realAPI, roles), &got, "healthCheckMissing", "renderHealthDryRun", "actionRefused", "requestHealthCheck", "loadOperations")
	want := []struct {
		toast [2]string
		note  string
	}{
		{[2]string{"diagnostic action could not be queued before dispatch", "bad"}, ""},
		{[2]string{"Unknown: NoHealthyAgent — No agent has reported", "bad"}, ""},
		{[2]string{"health check hc-3: queued", "good"}, ""},
		{[2]string{"health check hc-4: completed", "good"}, ""},
		{[2]string{}, roles},
		{[2]string{"forbidden", "bad"}, ""},
		{[2]string{"forbidden", "bad"}, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d cases: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		toastOK := (w.toast == [2]string{} && len(g.Toasts) == 0) || (len(g.Toasts) == 1 && g.Toasts[0] == w.toast)
		if !toastOK || g.Note != w.note || g.Markup != "" {
			t.Errorf("case %d: %+v, want toast %q and note %q", i, g, w.toast, w.note)
		}
	}
}

// A note left by an earlier refusal goes when the next submit stops because a
// required field is empty, so the note cannot be read as that submit's answer.
func TestPanelHealthCheckClearsTheNoteOnAMissingField(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	realAPI := panelFunction(t, string(raw), "panelRequest") + "\n" + panelFunction(t, string(raw), "inSession") + "\n" + strings.Replace(panelFunction(t, string(raw), "api"), "async function api(", "async function realApi(", 1)
	const roles = "this request needs the KubeNeuron role <operator>; see docs"
	var got []struct {
		Toasts [][2]string
		Note   string
	}
	healthCheckForm(t, fmt.Sprintf(`
%s
api = realApi;
globalThis.sessionEnded = () => {};
globalThis.decidedHeaders = () => ({});
globalThis.fetch = async path => path === "/api/v1/health-checks"
  ? {status: 403, ok: false, headers: new Map([["KubeNeuron-Error", "v1"], ["Content-Type", "text/plain"], ["KubeNeuron-Refusal", "roles"]]), text: async () => %q + "\n"}
  : {status: 200, ok: true, headers: {get: () => null}, json: async () => ({items: []})};
const out = [];
for (const [node, reason] of [["gpu-a", "verify"], ["", "verify"], ["gpu-a", "verify"], ["gpu-a", ""]]) {
  toasts.length = 0;
  $("healthNode").value = node; $("healthReason").value = reason; $("healthProfile").value = "Quick";
  await requestHealthCheck();
  out.push({Toasts: toasts.slice(), Note: $("healthNote").textContent});
}
process.stdout.write(JSON.stringify(out));
`, realAPI, roles), &got, "healthCheckMissing", "renderHealthDryRun", "actionRefused", "requestHealthCheck", "loadOperations")
	want := []struct {
		toast [2]string
		note  string
	}{
		{[2]string{}, roles},
		{[2]string{"health check needs a node", "bad"}, ""},
		{[2]string{}, roles},
		{[2]string{"health check needs a reason", "bad"}, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d cases: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		toastOK := (w.toast == [2]string{} && len(g.Toasts) == 0) || (len(g.Toasts) == 1 && g.Toasts[0] == w.toast)
		if !toastOK || g.Note != w.note {
			t.Errorf("case %d: %+v, want toast %q and note %q", i, g, w.toast, w.note)
		}
	}
}
