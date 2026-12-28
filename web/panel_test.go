// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// panelFunction returns the source of a top-level function of the panel.
func panelFunction(t *testing.T, page, name string) string {
	t.Helper()
	start := strings.Index(page, "\nfunction "+name+"(")
	if start < 0 {
		start = strings.Index(page, "\nasync function "+name+"(")
	}
	if start < 0 {
		t.Fatalf("panel has no function %s", name)
	}
	end := strings.Index(page[start+1:], "\n}\n")
	if end < 0 {
		t.Fatalf("function %s has no end", name)
	}
	return page[start+1 : start+1+end+2]
}

// The incident drawer shows the successor and the settlement the API sends,
// escaped, and nothing when the API sends neither.
func TestPanelShowsSuccessorAndSettlement(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !regexp.MustCompile(`\.concat\(successorRows\(d\), removeFirstNoticeRows\(d\), cloudSettlementRows\(d\), replacementRows\(d\)\)`).MatchString(page) {
		t.Fatal("renderDrawer does not add the successor and settlement rows")
	}
	node := lookNode(t, "the rows are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	if escLine == "" {
		t.Fatal("panel has no esc")
	}
	detail := map[string]any{
		"successor_facts": []map[string]string{
			{"label": "successor", "text": "gpu-new in pool training, phase created, handed-over (operation op-1)"},
			{"label": "why", "text": `cloud said <img src=x onerror="alert(1)">`},
		},
		"cloud_settlement": map[string]string{
			"blocked": "Repair of node worker is still blocked: <b>x</b>",
			"check":   "Check in Azure which machines are in pool training, its size and its tags. Once you have verified that the operation completed or was canceled, run:",
			"command": `kubeneuronctl resolve inc-1 --cloud-operation-settled --reason "<what you found>"`,
		},
	}
	input, err := json.Marshal([]any{detail, map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	script := escLine + "\n" + panelFunction(t, page, "successorRows") + "\n" + panelFunction(t, page, "cloudSettlementRows") + `
const [full, empty] = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify({full: successorRows(full).concat(cloudSettlementRows(full)), empty: successorRows(empty).concat(cloudSettlementRows(empty))}));
`
	out, err := nodeCommand(t, node, "-e", script, string(input)).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct{ Full, Empty [][2]string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(got.Empty) != 0 {
		t.Fatalf("rows without a successor or settlement: %v", got.Empty)
	}
	if len(got.Full) != 2 || got.Full[0][0] != "Add-first successor" || got.Full[1][0] != "Waits for you" {
		t.Fatalf("rows: %v", got.Full)
	}
	html := got.Full[0][1] + got.Full[1][1]
	for _, raw := range []string{"<img", "<b>x"} {
		if strings.Contains(html, raw) {
			t.Fatalf("unescaped %q in %s", raw, html)
		}
	}
	for _, want := range []string{"&lt;img src=x onerror=&quot;alert(1)&quot;&gt;", "handed-over (operation op-1)",
		`kubeneuronctl resolve inc-1 --cloud-operation-settled --reason &quot;&lt;what you found&gt;&quot;</span>`} {
		if !strings.Contains(html, want) {
			t.Fatalf("rows lack %q: %s", want, html)
		}
	}
	if !strings.HasSuffix(got.Full[1][1], "</span>") {
		t.Fatalf("the command is not the settlement's last line: %s", got.Full[1][1])
	}
}

// A fault named only by vendor and PCI address is a device, as incidents
// show prints it, not the whole node; values are escaped.
func TestPanelNamesTheDeviceWithoutAUUID(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, ".concat(evidenceRows(d), trainingJobRows(d), targetRows(inc))") {
		t.Fatal("renderDrawer does not add the target rows")
	}
	node := lookNode(t, "the rows are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	incidents := []map[string]any{
		{"target": map[string]string{"node": "w", "gpu_uuid": "GPU-1"}},
		{"target": map[string]string{"node": "w"}},
		{"vendor": "amd", "target": map[string]string{"node": "w", "pci_addr": "0000:<b>c1:00.0"}},
	}
	input, err := json.Marshal(incidents)
	if err != nil {
		t.Fatal(err)
	}
	script := escLine + "\n" + panelFunction(t, page, "targetRows") + `
process.stdout.write(JSON.stringify(JSON.parse(process.argv[1]).map(targetRows)));
`
	out, err := nodeCommand(t, node, "-e", script, string(input)).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got [][][2]string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	labels := func(rows [][2]string) string {
		var l []string
		for _, r := range rows {
			l = append(l, r[0])
		}
		return strings.Join(l, ",")
	}
	if labels(got[0]) != "GPU" || !strings.Contains(got[0][0][1], "GPU-1") {
		t.Fatalf("with a UUID: %v", got[0])
	}
	if labels(got[1]) != "GPU" || !strings.Contains(got[1][0][1], "node-level") {
		t.Fatalf("node-level: %v", got[1])
	}
	if labels(got[2]) != "GPU,Vendor,PCI" || strings.Contains(got[2][0][1], "node-level") || got[2][1][1] != "amd" ||
		!strings.Contains(got[2][2][1], "c1:00.0") || strings.Contains(got[2][2][1], "<b>") {
		t.Fatalf("by PCI address: %v", got[2])
	}
}

// The incident list and the drawer name the playbook with its step and
// attempt, escaped, and say none for an incident without a playbook, with no
// step or attempt, as incidents show does.
func TestPanelSaysNoneForAnIncidentWithoutAPlaybook(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, use := range []string{"<td>${playbookCell(inc, false)}</td>", `["Playbook", playbookCell(inc, true)],`} {
		if strings.Count(page, use) != 1 {
			t.Fatalf("panel does not show the playbook with %s", use)
		}
	}
	if strings.Count(page, "inc.playbook") != 2 {
		t.Fatal("panel reads the playbook of an incident outside playbookCell")
	}
	incidents := []types.Incident{
		{ID: "inc-none", Class: types.ClassECCDBEHistory, State: types.StateObserving},
		{ID: "inc-book", Class: types.ClassECCDBE, State: types.StateExecuting, Playbook: "drain-<b>reset", StepIndex: 2, Attempt: 1},
	}
	var got [][2]string
	panelScript(t, []string{"playbookCell"}, `
process.stdout.write(JSON.stringify(JSON.parse(process.argv[1]).map(inc => [playbookCell(inc, false), playbookCell(inc, true)])));
`, incidents, &got)
	want := [][2]string{
		{"none", "none"},
		{`drain-&lt;b&gt;reset <span class="dimmer">#2/1</span>`, `drain-&lt;b&gt;reset <span class="dimmer">step 2, attempt 1</span>`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("playbook cells %q, want %q", got, want)
	}
}

// While automation is paused the panel offers only Resume, in the chip; the
// pause button comes back once automation runs.
func TestPanelOffersOnlyTheApplicablePauseAction(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, want := range []string{
		`id="pauseButton"`,
		`$("pauseChip").style.display = value.paused ? "block" : "none";`,
		`$("pauseButton").style.display = value.paused ? "none" : "block";`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("panel has no %s", want)
		}
	}
}

// When the controller paused automation because the workflow store is not the
// one it last used, the pause chip says so with the text kubeneuronctl status
// prints, and only while automation is paused for that reason. Both reasons
// can stand at once, and then the chip shows both.
func TestPanelSaysTheStoreIsOther(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	const block = `<div id="storeOther" class="hide mt-4 c-fg">` +
		`<p>Automation was paused by the controller: this is not the workflow store this controller last used (the store's ID differs from the one recorded on the controller's Lease). This store may not hold the incidents, approval decisions, pause and cooldowns of the store used before. Check which database or file the controller is configured to use. Then check the incidents waiting for approval and the cordons on your nodes: <span class="mono">kubeneuronctl incidents --state AWAITING_APPROVAL</span></p>` +
		`<p>When you have checked them, resume automation: <span class="mono">kubeneuronctl resume</span></p></div>`
	if !strings.Contains(string(raw), `<div id="pauseChip">`) || !strings.Contains(string(raw), block) {
		t.Fatalf("panel has no pause chip block %s", block)
	}
	pauses := []map[string]bool{
		{"paused": true, "store_other": true},
		{"paused": true, "store_older": true, "store_other": true},
		{"paused": true, "store_older": true},
		{"paused": true},
		{"paused": false, "store_other": true},
	}
	var got [][2]string
	panelScript(t, []string{"tick"}, `
const els = {};
const $ = id => (els[id] ??= {style: {}});
let cache = {}, openIncident = null;
const statCard = () => "";
const pendingRows = new Map();
const location = {hash: "#/fleet"};
const renderOverview = () => {}, renderIncidents = () => {}, renderFleet = () => {};
const loadView = async () => {};
(async () => {
  const out = [];
  for (const pause of JSON.parse(process.argv[1])) {
    globalThis.api = async path => path === "/api/v1/pause" ? pause : [];
    for (const id of Object.keys(els)) delete els[id];
    await tick();
    out.push([els.storeOther?.style.display ?? "unset", els.storeOlder?.style.display ?? "unset"]);
  }
  process.stdout.write(JSON.stringify(out));
})();
`, pauses, &got)
	want := [][2]string{{"block", "none"}, {"block", "block"}, {"none", "block"}, {"none", "none"}, {"none", "none"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("storeOther, storeOlder display %q, want %q", got, want)
	}
}

// The drawer names the node that replaced the target with the API's text,
// escaped, and says a missing node was not found, as incidents show does.
func TestPanelShowsTheReplacementAndAMissingNode(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the rows are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "replacementRows") + "\n" + panelFunction(t, page, "removeFirstNoticeRows") + "\n" + panelFunction(t, page, "nodeConditionsSummary") + `
process.stdout.write(JSON.stringify({
  replaced: replacementRows({replacement: "node <b>n9 (uid uid-n9), named by the cloud operation"}),
  none: replacementRows({}),
  notice: removeFirstNoticeRows({remove_first_notice: "remove-first hand-over, <b>pending"}),
  noNotice: removeFirstNoticeRows({}),
  missing: nodeConditionsSummary({node_conditions_unavailable: "NodeNotFound"}),
}));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Replaced, None, Notice, NoNotice [][2]string
		Missing                          string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(got.Replaced) != 1 || got.Replaced[0][0] != "Replaced" || got.Replaced[0][1] != "node &lt;b&gt;n9 (uid uid-n9), named by the cloud operation" {
		t.Fatalf("replaced rows: %v", got.Replaced)
	}
	if len(got.None) != 0 {
		t.Fatalf("rows without a replacement: %v", got.None)
	}
	if len(got.Notice) != 1 || got.Notice[0] != [2]string{"Notice", "remove-first hand-over, &lt;b&gt;pending"} || len(got.NoNotice) != 0 {
		t.Fatalf("notice rows: %v, without one: %v", got.Notice, got.NoNotice)
	}
	if got.Missing != "node not found in the cluster" {
		t.Fatalf("missing node: %q", got.Missing)
	}
}

// A round the controller holds no preview for reads as kubeneuronctl says it:
// previews are off. Any other failure to read the preview says it could not
// be read, with the error escaped and a retry.
func TestPanelSaysTheImpactPreviewIsOff(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, `e.status === 404 ? {digest: "", unavailable: true, doc: null, off: true}`) {
		t.Fatal("the drawer does not treat a 404 from the preview route as previews off")
	}
	node := lookNode(t, "the preview text is not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "renderImpact") + `
const inc = {approval_epoch: 2};
process.stdout.write(JSON.stringify({off: renderImpact(null, inc, true), none: renderImpact(null, inc, false),
  failed: renderImpact(null, inc, false, "<b>bad gateway</b>")}));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct{ Off, None, Failed string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(got.Off, ">"+types.ImpactPreviewOff+"<") {
		t.Fatalf("previews off: %s", got.Off)
	}
	if strings.Contains(got.None, types.ImpactPreviewOff) || !strings.Contains(got.None, "no impact preview for round 2") {
		t.Fatalf("preview not read: %s", got.None)
	}
	if strings.Contains(got.Failed, types.ImpactPreviewOff) || !strings.Contains(got.Failed, "could not be read") ||
		!strings.Contains(got.Failed, "&lt;b&gt;bad gateway&lt;/b&gt;") || !strings.Contains(got.Failed, `data-action="retry-impact"`) ||
		!strings.Contains(got.Failed, "Approve is not sent until the impact preview of round 2 is read") {
		t.Fatalf("preview read failed: %s", got.Failed)
	}
}

// The isolated render and fetch tests share the panel's real read state.
// The complete page (including the session, routes and timer) runs in
// TestPanelReadStates.
func panelReadState(t *testing.T, page string) string {
	t.Helper()
	_, rest, start := strings.Cut(page, "/* ---------- read state ---------- */")
	state, _, end := strings.Cut(rest, "/* ---------- api ---------- */")
	if !start || !end {
		t.Fatal("panel read state section not found")
	}
	return panelFunction(t, page, "utcTime") + "\n" + state
}

// panelScript runs script with node after the panel's esc and ACTIVE, what
// tells the current hold of an incident, and the named top-level functions, passes input as JSON in process.argv[1], and
// decodes what the script writes into out.
func panelScript(t *testing.T, functions []string, script string, input, out any) {
	t.Helper()
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the panel functions are not run")
	source := []string{panelReadState(t, page), panelFunction(t, page, "currentHold"), panelFunction(t, page, "sameStateStep")}
	for _, decl := range []string{`(?m)^const esc = .*$`, `(?m)^const ACTIVE = .*$`, `(?s)\nconst HOLD_SUPERSEDING_ACTIONS = .*?\]\);\n`,
		`(?m)^const AGENT_REPORT_WAIT_ENDS = .*$`, `(?m)^const holdsSeen = .*$`, `(?m)^const holdMark = .*$`} {
		line := regexp.MustCompile(decl).FindString(page)
		if line == "" {
			t.Fatalf("panel has no %s", decl)
		}
		source = append(source, line)
	}
	for _, name := range functions {
		if name == "utcTime" {
			continue // already included with the read state
		}
		source = append(source, panelFunction(t, page, name))
	}
	arg, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := nodeCommand(t, node, "-e", strings.Join(source, "\n")+"\n"+script, string(arg)).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, result)
	}
	if err := json.Unmarshal(result, out); err != nil {
		t.Fatalf("%v: %s", err, result)
	}
}

// No inline handler of the panel is built from a value. A row or button that
// acts on a value carries it in data attributes, and the panel's one click
// listener passes it to the action as it is, whatever characters it holds:
// a quote, markup or an entity in an ID neither leaves its attribute nor
// becomes code, and the action still gets the ID, so an incident stored with
// such an ID can still be opened and decided.
func TestPanelPassesValuesToActionsAsData(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, handler := range regexp.MustCompile(`\bon[a-z]+=("[^"]*"|'[^']*')`).FindAllString(page, -1) {
		if strings.Contains(handler, "${") {
			t.Errorf("inline handler built from a value: %s", handler)
		}
	}
	tags := regexp.MustCompile(`<[a-z]+ [^<>]*data-action="[^"]*"[^<>]*>`).FindAllString(page, -1)
	if n := strings.Count(page, `data-action="`); len(tags) != n || n < 20 {
		t.Fatalf("found %d elements with data-action of %d", len(tags), n)
	}
	actions := regexp.MustCompile(`(?ms)^const ACTIONS = \{.*?^\};$`).FindString(page)
	if actions == "" {
		t.Fatal("panel has no ACTIONS")
	}
	id := "gpu-a'\"</tr><b>x</b>&amp;&#39;\\`${x}-1"
	script := `
const {id, tags} = JSON.parse(process.argv[1]);
var filter = "";
const calls = [];
for (const name of ["openDrawer", "decide", "acknowledgeIncident", "resolveIncident", "renderIncidents", "showPreview", "createPreview", "revokeCandidate",
  "cancelHealthCheck", "createIncidentFromSimulation", "showAutonomy", "attachAutonomySimulation", "approveAutonomy", "mutateAutonomy", "recomputeImpact", "retryImpact", "toggleImpactItems", "openHealthCheck",
  "saveToken", "setPause", "logout", "loadReadiness", "uploadCandidate", "requestHealthCheck", "createSimulation", "createAutonomyPlan", "loadAudit",
  "closeDrawer", "refreshDecidedIncident"]) {
  globalThis[name] = (...args) => calls.push([name, ...args]);
}
globalThis.sessionStorage = {setItem: (...args) => calls.push(["sessionStorage.setItem", ...args])};
` + actions + `
const scope = {inc: {id, resource_version: 7, target: {node: id}}, e: {id}, candidate: {id, resource_version: 7}, run: {id, resource_version: 7},
  sim: {id, resource_version: 7}, plan: {id}, key: id, round: 3};
const decode = v => v.replace(/&#39;/g, "'").replace(/&quot;/g, '"').replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&amp;/g, "&");
const out = {actions: Object.keys(ACTIONS), tags: []};
for (const tag of tags) {
  const data = {}, raw = {};
  for (const [, name, value] of tag.matchAll(/data-([a-z-]+)="([^"]*)"/g)) {
    const key = name.replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    raw[key] = new Function(...Object.keys(scope), "esc", "return ` + "`" + `" + value + "` + "`" + `;")(...Object.values(scope), esc);
    data[key] = decode(raw[key]);
  }
  calls.length = 0;
  ACTIONS[data.action](data);
  out.tags.push({data, raw, calls: calls.slice()});
}
process.stdout.write(JSON.stringify(out));
`
	var got struct {
		Actions []string
		Tags    []struct {
			Data, Raw map[string]string
			Calls     [][]any
		}
	}
	panelScript(t, nil, script, map[string]any{"id": id, "tags": tags}, &got)
	used := map[string]bool{}
	for _, tag := range got.Tags {
		action := tag.Data["action"]
		used[action] = true
		for name, value := range tag.Raw {
			if strings.ContainsAny(value, `<>"`) {
				t.Errorf("%s: data-%s %q leaves its attribute", action, name, value)
			}
		}
		if len(tag.Calls) == 0 {
			t.Errorf("%s: no action ran", action)
			continue
		}
		if len(tag.Data) == 1 { // a control whose action takes no value
			continue
		}
		args := tag.Calls[0][1:]
		if !slices.Contains(args, any(id)) {
			t.Errorf("%s: %v does not pass the ID as it is", action, tag.Calls)
		}
		if _, ok := tag.Data["round"]; ok && !slices.Contains(args, any(3.0)) {
			t.Errorf("%s: %v does not pass the round", action, tag.Calls)
		}
		if _, ok := tag.Data["version"]; ok && !slices.Contains(args, any(7.0)) {
			t.Errorf("%s: %v does not pass the resource version", action, tag.Calls)
		}
	}
	for _, action := range got.Actions {
		if !used[action] {
			t.Errorf("no element runs action %s", action)
		}
	}
}

// Every time the panel shows is RFC 3339 in UTC, to the second, whatever
// precision and offset the API sent.
func TestPanelShowsTimesInUTCToTheSecond(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{`.replace("T"," ")`, `slice(11,19)`, `} UTC`} {
		if strings.Contains(string(raw), old) {
			t.Errorf("panel still formats a time with %s", old)
		}
	}
	cases := map[string]string{
		"2026-11-29T05:21:48Z":           "2026-11-29T05:21:48Z",
		"2026-11-29T05:21:48.123456789Z": "2026-11-29T05:21:48Z",
		"2026-11-29T07:21:48.5+02:00":    "2026-11-29T05:21:48Z",
		"2026-11-28T23:30:00-01:00":      "2026-11-29T00:30:00Z",
		"":                               "",
		"—":                              "—",
		"unknown":                        "unknown",
	}
	var got map[string]string
	panelScript(t, []string{"utcTime"}, `
const cases = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify(Object.fromEntries(Object.keys(cases).map(k => [k, utcTime(k)]).concat([["null", utcTime(null)], ["undefined", utcTime(undefined)]]))));
`, cases, &got)
	cases["null"], cases["undefined"] = "", ""
	for in, want := range cases {
		if got[in] != want {
			t.Errorf("utcTime(%q) = %q, want %q", in, got[in], want)
		}
	}
}

// Playbook progress lists the steps of the playbook that started, marks the
// one executing or waiting for approval now, and gives why a closed incident
// closed below the steps, from the audit entry that closed it, not as a step
// with a check mark. A step that waited for approval and did not run is not
// listed once the incident moved on.
func TestPanelPlaybookProgressListsOnlyTheSteps(t *testing.T) {
	type entry struct {
		From   string `json:"from_state"`
		To     string `json:"to_state"`
		Action string `json:"action"`
		Result string `json:"result,omitempty"`
	}
	type incident struct {
		State string  `json:"state"`
		Audit []entry `json:"audit"`
	}
	const unknown = "node quickstart-demo is not in the cluster, and KubeNeuron had no record of it when the incident opened; the incident cannot be remediated and is closed"
	cases := map[string]incident{
		"node-unknown": {"RESOLVED", []entry{{"", "OPEN", "open", ""}, {"OPEN", "OBSERVING", "observe", "observing"}, {"OBSERVING", "RESOLVED", "node-unknown", unknown}}},
		"executing":    {"EXECUTING", []entry{{"OPEN", "EVALUATING", "evaluate", ""}, {"EVALUATING", "EXECUTING", "drain", ""}, {"EXECUTING", "EVALUATING", "drain", types.StepCompleteNote}, {"EVALUATING", "EXECUTING", "reboot", ""}}},
		"retried":      {"EXECUTING", []entry{{"EVALUATING", "EXECUTING", "drain", ""}, {"EXECUTING", "EVALUATING", "drain", types.StepCompleteNote}, {"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "EVALUATING", "reboot", types.StepCompleteNote}, {"EVALUATING", "EXECUTING", "drain", ""}}},
		"verifying":    {"VERIFYING", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "VERIFYING", "reboot", types.PlaybookCompleteNote}}},
		"resolved":     {"RESOLVED", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "VERIFYING", "reboot", types.PlaybookCompleteNote}, {"VERIFYING", "RESOLVED", "verify", "GPU healthy again"}}},
		"manual":       {"RESOLVED", []entry{{"OPEN", "NEEDS_HUMAN", "escalate", "no playbook"}, {"NEEDS_HUMAN", "RESOLVED", "manual-resolve", ""}}},
		"open":         {"OPEN", []entry{{"", "OPEN", "open", ""}}},
		"escaped":      {"EXECUTING", []entry{{"EVALUATING", "EXECUTING", "<b>x</b>", ""}}},
		"approval":     {"AWAITING_APPROVAL", []entry{{"EVALUATING", "EXECUTING", "cordon", ""}, {"EXECUTING", "EVALUATING", "cordon", types.StepCompleteNote}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", "step requires human approval"}}},
		"approved":     {"EXECUTING", []entry{{"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "EXECUTING", "reboot", ""}}},
		"rejected":     {"NEEDS_HUMAN", []entry{{"EVALUATING", "EXECUTING", "cordon", ""}, {"EXECUTING", "EVALUATING", "cordon", types.StepCompleteNote}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "NEEDS_HUMAN", "reject", "rejected"}}},
		"again":        {"AWAITING_APPROVAL", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "EVALUATING", "reboot", types.StepCompleteNote}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}}},
		"expired":      {"EXPIRED", []entry{{"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "EXPIRED", "approval-ttl", "no decision in time"}}},
	}
	var got map[string]struct{ HTML, Closed string }
	panelScript(t, []string{"recoveryActionLabel", "confirmedStep", "stepProgress", "playbookLadder"}, `
const cases = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify(Object.fromEntries(Object.entries(cases).map(([k, c]) => [k, playbookLadder({state: c.state}, c.audit.map(e => ({actor: "system", ...e})))]))));
`, cases, &got)
	for name, want := range map[string]struct {
		steps  []string
		closed string
	}{
		"node-unknown": {nil, "Closed: " + unknown + " (node-unknown)"},
		"executing":    {[]string{"✓ drain", "◌ reboot"}, ""},
		"retried":      {[]string{"◌ drain", "✓ reboot"}, ""},
		"verifying":    {[]string{"✓ reboot"}, ""},
		"resolved":     {[]string{"✓ reboot"}, "Closed: GPU healthy again (verify)"},
		"manual":       {nil, "Closed: manual-resolve"},
		"open":         {nil, ""},
		"escaped":      {[]string{"◌ &lt;b&gt;x&lt;/b&gt;"}, ""},
		"approval":     {[]string{"✓ cordon", "◌ reboot"}, ""},
		"approved":     {[]string{"◌ reboot"}, ""},
		"rejected":     {[]string{"✓ cordon"}, ""},
		"again":        {[]string{"◌ reboot"}, ""},
		"expired":      {nil, "Closed: no decision in time (approval-ttl)"},
	} {
		html := got[name].HTML
		steps := regexp.MustCompile(`<span class="step (?:done|now)">([^<]*)</span>`).FindAllStringSubmatch(html, -1)
		var names []string
		for _, s := range steps {
			names = append(names, s[1])
		}
		if strings.Join(names, ",") != strings.Join(want.steps, ",") {
			t.Errorf("%s: steps = %q, want %q (%s)", name, names, want.steps, html)
		}
		if got[name].Closed != want.closed {
			t.Errorf("%s: closed = %q, want %q", name, got[name].Closed, want.closed)
		}
		empty := ""
		if len(want.steps) == 0 {
			empty = "no steps executed yet"
			if cases[name].State == "RESOLVED" || cases[name].State == "EXPIRED" {
				empty = "no steps executed"
			}
			if !strings.Contains(html, ">"+empty+"</span>") {
				t.Errorf("%s: empty ladder = %s, want %q", name, html, empty)
			}
		}
	}
}

// The recovery writers use private literals. Feed their actual action names
// and result formats to the panel so a change on either side breaks this test.
func recoveryCompletions(t *testing.T) map[string]string {
	t.Helper()
	read := func(file string) string {
		t.Helper()
		b, err := os.ReadFile("../internal/controller/" + file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !regexp.MustCompile(`auditStepStartPrefix\s*=\s*"step-start: "`).MatchString(read("report.go")) {
		t.Fatal("check the panel's step start marker")
	}
	writer := regexp.MustCompile(`"system", "(recover-(?:confirmed|restored)-[a-z-]+)",\s*(?:fmt.Sprintf\()?"([^"]+)"`)
	results := map[string]string{}
	for _, m := range writer.FindAllStringSubmatch(read("reconcile.go"), -1) {
		results[m[1]] = strings.ReplaceAll(m[2], "%s", "swap")
	}
	if len(results) != 5 {
		t.Fatalf("check the panel's recovery confirmations: %v", results)
	}
	return results
}

// The detail API sends the audit in insertion order. Only a recorded success
// of the latest start under a name earns a tick, even after a change of leader.
func TestPanelPlaybookCompletion(t *testing.T) {
	type row = types.AuditEntry
	const evaluating, executing, verifying = types.StateEvaluating, types.StateExecuting, types.StateVerifying
	replace, ok := action.ByPlaybookAction(v1alpha1.ActionReplaceNode)
	if !ok {
		t.Fatal("no replacement action")
	}
	recycle, ok := action.ByPlaybookAction(v1alpha1.ActionRecycleNode)
	if !ok {
		t.Fatal("no recycle action")
	}
	start := row{FromState: evaluating, ToState: executing, Actor: "policy:auto", Action: "swap", Result: "step-start: " + replace.Wire}
	restart := row{FromState: executing, ToState: evaluating, Actor: "system", Action: "recover", Result: "controller restarted mid-step; re-evaluating (idempotent action IDs)"}
	outcome := row{FromState: executing, ToState: executing, Actor: "system", Action: "swap", Result: "step-outcome: executing platform.replace_node"}
	end := func(result string) row {
		return row{FromState: executing, ToState: evaluating, Actor: "system", Action: "swap", Result: result}
	}
	complete := end(types.StepCompleteNote)
	otherActor, otherStep := complete, complete
	otherActor.Actor, otherStep.Action = "operator", "other"
	cases := map[string][]row{
		"restart":        {start, restart},
		"outcome only":   {start, outcome, restart},
		"failed":         {start, outcome, end("cloud recovery unavailable")},
		"withheld":       {start, end(types.AuditDetailsWithheld)},
		"bundle skipped": {start, end(types.NoBundleScriptMessage)},
		"wrong state":    {start, end(types.PlaybookCompleteNote)},
		"wrong actor":    {start, otherActor},
		"wrong name":     {start, otherStep},
		"new attempt":    {start, complete, start, restart},
		"superseded":     {start, {FromState: executing, ToState: types.StateSuperseded, Actor: "system", Action: "swap", Result: types.StepCompleteNote}},
		"dry run":        {start, end(types.DryRunPrefix + " would replace")},
		"completed":      {start, restart, start, complete},
	}
	// Both release candidates wrote firstNonBlank(output, note). An
	// ordinary read withholds the older output but keeps today's note.
	old := end("instance removed")
	oldHold := end("cloud recovery unavailable")
	oldFinal := old
	oldFinal.ToState = verifying
	markedHold := oldHold
	markedHold.Params = map[string]string{types.AuditDetailParam: "hold detail"}
	marked := complete
	marked.Params = map[string]string{types.AuditDetailParam: old.Result}
	ordinary := types.WithholdDetails([]*row{&old, &marked, &oldHold, &oldFinal, &markedHold})
	cases["old output"] = []row{start, *ordinary[0]}
	cases["marked output"] = []row{start, *ordinary[1]}
	cases["old hold"] = []row{start, *ordinary[2]}
	cases["old final"] = []row{start, *ordinary[3]}
	cases["marked hold"] = []row{start, *ordinary[4]}
	cases["retry after old output"] = []row{start, *ordinary[0], start, restart}
	hiddenRestart := *types.WithholdDetails([]*row{&restart})[0]
	cases["withheld restart"] = []row{start, hiddenRestart}
	recoverStep := start
	recoverStep.Action = "recover"
	cases["withheld restart of recover"] = []row{recoverStep, hiddenRestart}
	for _, name := range []string{"recover-confirmed-delete", "step-outcome"} {
		first, same := start, outcome
		first.Action, same.Action = name, name
		cases[name+" as a step"] = []row{first, same, restart}
	}
	done := map[string]bool{"completed": true, "marked output": true}
	for action, result := range recoveryCompletions(t) {
		first := start
		if action == "recover-confirmed-recycle" {
			first.Result = "step-start: " + recycle.Wire
		}
		confirmation := row{FromState: evaluating, ToState: evaluating, Actor: "system", Action: action, Result: result}
		cases[action] = []row{first, restart, confirmation}
		done[action] = true
		if action == "recover-confirmed-delete" {
			cases["confirmed after old hold"] = []row{first, *ordinary[2], confirmation}
			done["confirmed after old hold"] = true
		}
		confirmation.ToState = verifying
		cases[action+" final"] = []row{first, restart, confirmation}
		done[action+" final"] = true
		wrong := confirmation
		wrong.FromState = types.StateAwaitingApproval
		cases[action+" wrong source state"] = []row{first, restart, wrong}
		if action == "recover-confirmed-recycle" || action == "recover-confirmed-replace" {
			wrong = confirmation
			wrong.Result = strings.Replace(result, "step swap ", "step other ", 1)
			cases[action+" names another step"] = []row{first, restart, wrong}
		}
		wrong = confirmation
		wrong.Actor = "operator"
		cases[action+" actor"] = []row{first, restart, wrong}
		wrong = confirmation
		wrong.Result = "pending"
		cases[action+" result"] = []row{first, restart, wrong}
		first.Result = "step-start: platform.drain"
		cases[action+" unrelated"] = []row{first, restart, confirmation}
	}
	var got map[string]string
	panelScript(t, []string{"recoveryActionLabel", "confirmedStep", "stepProgress", "playbookLadder"}, `
const cases = JSON.parse(process.argv[1]);
const result = Object.fromEntries(Object.entries(cases).map(([k, audit]) =>
  [k, playbookLadder({state: audit.at(-1).to_state}, audit).html]));
result.stale = playbookLadder({state:"EXECUTING"}, cases.restart).html;
process.stdout.write(JSON.stringify(result));
`, cases, &got)
	cases["stale"] = cases["restart"]
	for name, audit := range cases {
		label := audit[0].Action
		want := `<span class="step">` + label + ` · no completion recorded</span>`
		if done[name] {
			want = `<span class="step done">✓ ` + label + `</span>`
		} else if name == "old output" || name == "old hold" || name == "old final" || name == "withheld restart of recover" {
			want = `<span class="step">` + label + ` · completion not shown</span>`
		} else if name == "dry run" {
			want = `<span class="step">swap · dry run</span>`
		}
		if got[name] != want {
			t.Errorf("%s: got %s, want %s", name, got[name], want)
		}
	}
}

// The drawer lets long text wrap anywhere. Keep the Impact label in
// one piece on narrow screens, leaving its explanation free to wrap.
func TestPanelImpactHeading(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `<span class="nowrap">Impact</span>`) {
		t.Error("the Impact label needs its own non-wrapping span")
	}
}

// The drawer of an incident that waits for approval says what Approve and
// Reject do next to the buttons; the incidents table leaves it out of its rows
// and says it once above them.
func TestPanelApprovalHelpIsInTheDrawerAndOnceAboveTheTable(t *testing.T) {
	const help = "Approve or Reject can send your decision immediately. Check the result before trying again. Reject stops this repair; the incident then waits for the operator."
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, `$("dActions").innerHTML = rowActions(inc, true, d.decision) + healthCheckControl(inc);`) {
		t.Error("the drawer does not ask rowActions for the help")
	}
	if !strings.Contains(page, `<td class="ta-r ws-nw">${rowActions(inc, false, !rowPending(inc))}</td>`) {
		t.Error("the table rows do not build their actions without the help")
	}
	if !regexp.MustCompile(`<p id="incHelp"[^>]*>` + regexp.QuoteMeta(help) + `</p>`).MatchString(page) {
		t.Error("the incidents page has no help line above the table")
	}
	var got map[string]string
	panelScript(t, []string{"rowActions"}, `
const inc = {id: "i-1", state: "AWAITING_APPROVAL", approval_epoch: 2, resource_version: 7};
const busy = {id: "i-2", state: "EXECUTING", resource_version: 3};
process.stdout.write(JSON.stringify({drawer: rowActions(inc, true), row: rowActions(inc), executing: rowActions(busy, true)}));
`, nil, &got)
	if strings.Count(got["drawer"], help) != 1 || !strings.Contains(got["drawer"], ">Reject</button>") {
		t.Errorf("drawer of an incident awaiting approval = %s", got["drawer"])
	}
	if strings.Contains(got["row"], "can send your decision") || !strings.Contains(got["row"], ">Approve</button>") {
		t.Errorf("table row = %s", got["row"])
	}
	if strings.Contains(got["executing"], "can send your decision") {
		t.Errorf("drawer of an executing incident = %s", got["executing"])
	}
}

// A decided round asks no one: the drawer names the decision, who made it and
// how, and has neither the request with its deadline nor Approve and Reject,
// which stay for a round no one has decided.
func TestPanelDrawerOfADecidedRound(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if page := string(raw); !strings.Contains(page, `undecided = inc.state === "AWAITING_APPROVAL" && !d.decision;`) ||
		!strings.Contains(page, `const approval = undecided && d.approval_step && d.approval_deadline`) {
		t.Error("the drawer shows the approval request of a decided round")
	}
	var got map[string]map[string]string
	panelScript(t, []string{"utcTime", "rowActions", "decisionBinding", "decidedRound", "approvalVote", "settledRow", "sameStateStep"}, `
const inc = {id: "i-1", state: "AWAITING_APPROVAL", approval_epoch: 2, resource_version: 7, state_changed_at:"2026-12-09T10:00:00Z"};
const audit = decision => [{time: inc.state_changed_at, from_state:"EVALUATING", to_state:inc.state, actor: "system", action: "reboot"},
  {time: "2026-12-09T10:01:00.5Z", from_state:inc.state, to_state:inc.state, actor: "human", action: "approval-" + decision}];
const cases = {
  approved: {incident: inc, decision: "approved", decision_channel: "web", audit: audit("approved")},
  rejected: {incident: inc, decision: "rejected", audit: audit("rejected")},
  withdrawn: {incident: inc, decision: "withdrawn", decision_channel: "provider-unavailable", audit: []},
  undecided: {incident: inc, audit: []},
  executing: {incident: {...inc, state: "EXECUTING"}, decision: "approved", decision_channel: "cli", audit: audit("approved")},
};
const out = {};
for(const [name, d] of Object.entries(cases))
  out[name] = {actions: rowActions(d.incident, true, d.decision), decision: d.decision ? decisionBinding(d) : ""};
process.stdout.write(JSON.stringify(out));
`, nil, &got)
	for name, want := range map[string]string{
		"approved": "Round 2 approved by human via web at 2026-12-09T10:01:00Z; the step has not started yet. Another approve or reject is refused. To end the repair instead of waiting, run kubeneuronctl resolve i-1.",
		"rejected": "Round 2 rejected by human at 2026-12-09T10:01:00Z; the controller has not acted on the rejection yet. Another approve or reject is refused. To end the repair instead of waiting, run kubeneuronctl resolve i-1.",
	} {
		if !strings.Contains(got[name]["decision"], want) {
			t.Errorf("%s: decision = %s", name, got[name]["decision"])
		}
	}
	for name, c := range got {
		buttons := strings.Contains(c["actions"], ">Approve</button>") || strings.Contains(c["actions"], ">Reject</button>")
		if buttons != (name == "undecided") {
			t.Errorf("%s: actions = %s", name, c["actions"])
		}
		if !strings.Contains(c["actions"], ">Resolve</button>") {
			t.Errorf("%s: no Resolve in %s", name, c["actions"])
		}
		if name != "approved" && name != "rejected" && strings.Contains(c["decision"], "Another approve or reject is refused.") {
			t.Errorf("%s: decision = %s", name, c["decision"])
		}
	}
}

func TestPanelDecidedRoundAttribution(t *testing.T) {
	var got map[string]string
	panelScript(t, []string{"decidedRound", "approvalVote", "settledRow", "sameStateStep", "renderTimeline", "recoveryActionLabel"}, `
const wait = "AWAITING_APPROVAL";
const out = {};
for(const decision of ["approved","rejected"]){
  const action = "approval-" + decision;
  const request = {time:"2026-12-09T10:00:00Z", from_state:"EVALUATING", to_state:wait,
    actor:"system", action, result:"step requires human approval"};
  const prior = {time:"2026-12-09T10:00:01Z", from_state:wait, to_state:wait, actor:"Pat", action:"approval-approved"};
  const again = {...request, time:"2026-12-09T10:01:00Z", from_state:wait, result:"not executing approved step: the step changed"};
  const ordinary = {...again, action:"drain"};
  const hidden = {...again, action:"escalate", details_withheld:true, result:"details withheld"};
  const mismatch = {...again, params:{approval_round:"3"}};
  const vote = {...prior, time:"2026-12-09T09:59:59Z", actor:"Sam", action, result:"step requires human approval"};
  const draw = (round,audit) => decidedRound({decision,decision_channel:"cli",audit,
    incident:{id:"held",state:wait,approval_epoch:round,state_changed_at:round===1 ? request.time : again.time}});
  out[decision+" request only"] = draw(1,[request]);
  out[decision+" repeated request"] = draw(2,[request,prior,again]);
  out[decision+" previous vote"] = draw(2,[request,prior,ordinary]);
  out[decision+" current vote"] = draw(2,[request,prior,again,vote]);
  // A person can be called like the controller.
  out[decision+" namesake vote"] = draw(2,[request,prior,again,{...vote, actor:"system", params:{node_conditions:"{}"}}]);
  out[decision+" marked namesake vote"] = draw(2,[request,prior,again,{...vote, actor:"system", params:{approval_decision:decision}}]);
  out[decision+" unmarked vote of a namesake"] = draw(2,[request,prior,again,{...vote, actor:"system"}]);
  out[decision+" later round"] = draw(1,[request,ordinary,vote]);
  out[decision+" hidden request"] = draw(2,[request,prior,hidden]);
  out[decision+" hidden request current vote"] = draw(2,[request,prior,hidden,vote]);
  out[decision+" different round number"] = draw(2,[mismatch,vote]);
  out[decision+" ambiguous stamp"] = draw(2,[again,vote,ordinary]);
  out[decision+" missing request"] = draw(2,[vote]);
  out[decision+" missing stamp"] = decidedRound({decision,decision_channel:"cli",audit:[again,vote],
    incident:{id:"held",state:wait,approval_epoch:2}});
  for(const state of ["EXECUTING", "RESOLVED"]){
    const incident = {id:"held", state, approval_epoch:2, state_changed_at:"2026-12-09T10:02:00Z"};
    const audit = [again,vote];
    if(decidedRound({decision,incident,audit})) throw Error("still waiting in "+state);
    const timeline = renderTimeline(incident.id,audit);
    if(!timeline.includes(">Sam</span>") || !timeline.includes(">2026-12-09T09:59:59Z</span>")) throw Error("lost vote in "+state);
  }
}
process.stdout.write(JSON.stringify(out));
`, nil, &got)
	for name, line := range got {
		want := " via cli;"
		if strings.HasSuffix(name, " current vote") {
			want = " by Sam via cli at 2026-12-09T09:59:59Z;"
		} else if strings.HasSuffix(name, " namesake vote") {
			want = " by system via cli at 2026-12-09T09:59:59Z;"
		}
		decision, _, _ := strings.Cut(name, " ")
		if !strings.Contains(line, decision+want) {
			t.Errorf("%s: %s", name, line)
		}
	}
}

// The overview lists the remove-first lines the controller sends, escaped,
// and nothing when no replacement waits.
func TestPanelOverviewListsRemoveFirstHeld(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, `const held = removeFirstHeld(incs);`) || !strings.Contains(page, `id="removeFirstHeld"`) {
		t.Fatal("renderOverview does not show the remove-first lines")
	}
	node := lookNode(t, "the lines are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "removeFirstHeld") + `
process.stdout.write(JSON.stringify([
  removeFirstHeld([{id: "a"}, {id: "b", remove_first_held: "pool <b>gpu: 3 of 4 nodes — replacement of n1 is waiting for x (incident b)"}]),
  removeFirstHeld([{id: "a"}]),
]));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got[0] != "<div>pool &lt;b&gt;gpu: 3 of 4 nodes — replacement of n1 is waiting for x (incident b)</div>" {
		t.Fatalf("held lines: %q", got[0])
	}
	if got[1] != "" {
		t.Fatalf("lines without a held replacement: %q", got[1])
	}
}

// An observed incident that only records a GPU's lifetime count is not an
// active incident on the overview and leaves its GPU's square green; a line
// under the cards, dim, says how many GPUs have one, in the words of
// kubeneuronctl status. Such an incident in another state counts as any
// other, and a fault on the same GPU colours the square as before.
func TestPanelOverviewCountsLifetimeCountsOnALineOfTheirOwn(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `<div id="lifetimeCounts" class="hide m-lifetime dimmer small"></div>`) {
		t.Fatal("the overview has no dim line for the lifetime counts")
	}
	incident := func(id string, class types.ProblemClass, state types.IncidentState, gpu string) map[string]any {
		inc := map[string]any{"id": id, "class": class, "state": state, "updated_at": "2026-11-30T10:00:00Z",
			"target": map[string]string{"node": "n1", "gpu_uuid": gpu}}
		if detect.ObservedLifetimeCount(&types.Incident{Class: class, State: state}) {
			inc["observed_lifetime_count"] = true
		}
		return inc
	}
	history, fault := types.ClassECCDBEHistory, types.ClassECCDBE
	views := [][]map[string]any{
		{
			incident("h1", history, types.StateObserving, "GPU-1"),
			incident("h2", history, types.StateObserving, "GPU-2"),
			incident("fault", fault, types.StateExecuting, "GPU-2"),
			incident("h3", history, types.StateNeedsHuman, "GPU-3"),
		},
		{incident("h1", history, types.StateObserving, "GPU-1")},
		{incident("fault", fault, types.StateObserving, "GPU-1")},
	}
	type overview struct{ Stats, Display, Line, Grid string }
	var got []overview
	panelScript(t, []string{"statCard", "agentReporting", "agentLive", "gpuCounts", "lastKnownCaption", "agentStartRefusalText", "agentStartRefusalLink", "removeFirstHeld", "lifetimeCountLine", "gpuClassFor", "gpuState", "utcTime", "renderOverview"}, `
const views = JSON.parse(process.argv[1]);
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
const topoSeen = {};
let cache;
const out = [];
for(const incidents of views){
  cache = {incidents, nodes: [{name: "n1", agent_last_seen: new Date().toISOString(), agent_reporting: true,
    gpus: ["GPU-1", "GPU-2", "GPU-3"].map((uuid, index) => ({index, uuid, model: "m"}))}]};
  renderOverview();
  out.push({Stats: $("stats").innerHTML, Display: $("lifetimeCounts").style.display,
    Line: $("lifetimeCounts").textContent, Grid: $("fleetGrid").innerHTML});
}
process.stdout.write(JSON.stringify(out));
`, views, &got)
	active := regexp.MustCompile(`<div class="stat card ([a-z]*)"><div class="n">(\d+)</div><div class="l">active incidents</div>`)
	squares := regexp.MustCompile(`<div class="gpu ([a-z]+)" title="#\d+ m\n(GPU-\d)"`)
	for i, want := range []struct {
		active, line string
		squares      map[string]string
	}{
		{"attn 2", detect.LifetimeCountLine(2), map[string]string{"GPU-1": "okk", "GPU-2": "hot", "GPU-3": "crit"}},
		{" 0", detect.LifetimeCountLine(1), map[string]string{"GPU-1": "okk", "GPU-2": "okk", "GPU-3": "okk"}},
		{"attn 1", "", map[string]string{"GPU-1": "hot", "GPU-2": "okk", "GPU-3": "okk"}},
	} {
		view := got[i]
		m := active.FindStringSubmatch(view.Stats)
		if m == nil || m[1]+" "+m[2] != want.active {
			t.Errorf("view %d: active incidents card %q, want %q", i, view.Stats, want.active)
		}
		if display := map[bool]string{true: "block", false: "none"}[want.line != ""]; view.Line != want.line || view.Display != display {
			t.Errorf("view %d: line %q (%s), want %q (%s)", i, view.Line, view.Display, want.line, display)
		}
		colours := map[string]string{}
		for _, sq := range squares.FindAllStringSubmatch(view.Grid, -1) {
			colours[sq[2]] = sq[1]
		}
		if !reflect.DeepEqual(colours, want.squares) {
			t.Errorf("view %d: squares %v, want %v", i, colours, want.squares)
		}
	}
}

// The overview shows the lines kubeneuronctl status prints for the
// notifications the controller lost since it started, escaped: the pointer to
// the incidents waiting for approval only when approval requests are among
// the losses. Nothing lost, or a controller that does not count, shows no
// block; one that fails to answer says so.
func TestPanelOverviewSaysWhatTheNotificationChannelsLost(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if page := string(raw); !strings.Contains(page, `if(view==="overview") return Promise.all([loadRecoveryReport(), loadNotificationDrops(), loadGPUVisibility(), loadProviderHolds()]);`) ||
		!strings.Contains(page, `id="notificationDrops"`) {
		t.Fatal("the overview does not show the lost notifications")
	}
	since := "2026-11-29T08:00:00Z"
	answers := []map[string]any{
		{"since": since, "queue_full": map[string]any{"count": 3, "approval_requests": 1, "last_at": "2026-11-29T09:15:00.123456Z", "last_channel": "slack"},
			"dead_letter": map[string]any{"count": 2, "approval_requests": 2, "last_at": "2026-11-29T10:20:00+01:00", "last_channel": "webhook"}},
		{"since": since, "queue_full": map[string]any{"count": 0, "approval_requests": 0},
			"dead_letter": map[string]any{"count": 1, "approval_requests": 0, "last_at": "2026-11-29T09:20:00Z", "last_channel": "pager<duty>"}},
		{"since": since, "queue_full": map[string]any{"count": 0, "approval_requests": 0}, "dead_letter": map[string]any{"count": 0, "approval_requests": 0}},
	}
	type block struct{ Display, HTML string }
	var got struct {
		Lines []string
		Loads []block
	}
	panelScript(t, []string{"utcTime", "notificationDrops", "loadNotificationDrops"}, `
const answers = JSON.parse(process.argv[1]);
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
let answer;
async function api(){
  if(answer.status){ const err = new Error(answer.text); err.status = answer.status; throw err; }
  return answer.body;
}
(async () => {
  const Loads = [];
  for(const a of [{body: answers[0]}, {status: 404, text: "404 page not found"}, {status: 403, text: "private"}, {status: 503, text: "notification drops <unavailable>"}, {body: answers[2]}]){
    answer = a;
    await loadNotificationDrops();
    Loads.push({Display: $("notificationDrops").style.display, HTML: $("notificationDrops").innerHTML});
  }
  process.stdout.write(JSON.stringify({Lines: answers.map(notificationDrops), Loads}));
})();
`, answers, &got)
	header := "<div>notifications lost since the controller started (2026-11-29T08:00:00Z):</div>"
	approvals := header +
		"<div>no room in queue: 3, 1 of them an approval request; last at 2026-11-29T09:15:00Z on slack</div>" +
		"<div>delivery failed after retries: 2, 2 of them approval requests; last at 2026-11-29T09:20:00Z on webhook</div>" +
		"<div>An incident can wait for an approval nobody was asked for. Check the channels, then the incidents waiting for approval: kubeneuronctl incidents --state AWAITING_APPROVAL</div>"
	noApprovals := header +
		"<div>delivery failed after retries: 1; last at 2026-11-29T09:20:00Z on pager&lt;duty&gt;</div>" +
		"<div>Check the notification channels</div>"
	if want := []string{approvals, noApprovals, ""}; !reflect.DeepEqual(got.Lines, want) {
		t.Fatalf("lines:\n%q\nwant:\n%q", got.Lines, want)
	}
	want := []block{
		{"block", approvals},
		{"none", ""},
		{"block", "<div>lost notifications unknown: Access denied</div>"},
		{"block", "<div>lost notifications unknown: Read failed</div>"},
		{"none", ""},
	}
	if !reflect.DeepEqual(got.Loads, want) {
		t.Fatalf("blocks:\n%q\nwant:\n%q", got.Loads, want)
	}
}

// When the agents see no GPUs that the nodes show, the overview says so in
// the words the controller sends, escaped, which are those of kubeneuronctl
// status, and so it says the nodes with GPUs outside the agent selector. It
// reads them at most once a minute. An absent endpoint gives no notice,
// and other failures say what happened without showing the response.
func TestPanelOverviewSaysTheAgentsSeeNoGPUs(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `<div id="gpuVisibility" class="hide notice"></div>`) {
		t.Fatal("the overview does not show what the agents see")
	}
	type block struct{ Display, HTML string }
	var got struct {
		Loads []block
		Calls int
	}
	panelScript(t, []string{"gpuVisibilityLines", "loadGPUVisibility"}, `
const {said, unselected} = JSON.parse(process.argv[1]);
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
const gpuVisibility = {at: 0, lines: ""};
let answer, calls = 0;
async function api(path){
  calls++;
  if(path !== "/api/v1/inventory-summary") throw new Error(path);
  if(answer.status){ const err = new Error(answer.text); err.status = answer.status; throw err; }
  return answer.body;
}
(async () => {
  const Loads = [];
  const load = async () => { await loadGPUVisibility(); Loads.push({Display: $("gpuVisibility").style.display, HTML: $("gpuVisibility").innerHTML}); };
  answer = {body: {diagnostic: "RuntimeDidNotExposeGPUs", diagnosticText: said}};
  await load();
  answer = {body: {gpuCount: "8"}};
  await load();
  for(const a of [{body: {gpuCount: "8"}}, {body: {diagnostic: "RuntimeDidNotExposeGPUs"}}, {status: 404, text: "missing"},
    {status: 403, text: "private"}, {status: 503, text: "inventory unavailable"},
    {body: {gpuCount: "8", unselectedNodes: "2", unselectedText: unselected}},
    {body: {diagnostic: "RuntimeDidNotExposeGPUs", diagnosticText: said, unselectedNodes: "2", unselectedText: unselected}}]){
    answer = a;
    gpuVisibility.at = 0;
    await load();
  }
  process.stdout.write(JSON.stringify({Loads, Calls: calls}));
})();
`, map[string]string{
		"said":       "Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none. <x>",
		"unselected": "2 nodes with GPUs are outside spec.agent.nodeSelector: no agent runs on them and KubeNeuron does not watch them <y>",
	}, &got)
	text := "<div>GPU inventory: Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none. &lt;x&gt;</div>"
	unselected := "<div>2 nodes with GPUs are outside spec.agent.nodeSelector: no agent runs on them and KubeNeuron does not watch them &lt;y&gt;</div>"
	want := []block{{"block", text}, {"block", text}, {"none", ""}, {"none", ""}, {"none", ""},
		{"block", "<div>GPU inventory: Access denied</div>"}, {"block", "<div>GPU inventory: Read failed</div>"},
		{"block", unselected}, {"block", text + unselected}}
	if !reflect.DeepEqual(got.Loads, want) || got.Calls != 8 {
		t.Fatalf("blocks after %d reads:\n%q\nwant:\n%q", got.Calls, got.Loads, want)
	}
}

// Fleet and the overview's node cards do not show the node's platform field:
// it names which component recorded the node first, not where the node runs.
func TestPanelShowsNoPlatformOfANode(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if page := string(raw); strings.Contains(page, "<th>Platform</th>") || strings.Contains(page, "n.platform") {
		t.Fatal("the panel shows the platform field of a node")
	}
	var got struct{ Fleet, Cards string }
	panelScript(t, []string{"agentReporting", "agentLive", "gpuCounts", "lastKnownCaption", "agentStartRefusalText", "agentStartRefusalLink", "utcTime", "topologyCell", "renderFleet", "renderOverview", "removeFirstHeld"}, `
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
const topoSeen = {};
const currentView = () => "overview";
const statCard = () => "";
const gpuClassFor = () => "";
const gpuState = () => "";
const node = {name: "gpu-a", platform: "agent-<x>", gpus: [{index: 0, uuid: "GPU-a", model: "A100"}], agent_last_seen: new Date().toISOString(), agent_reporting: true};
const cache = {incidents: [], nodes: [node]};
renderFleet();
renderOverview();
process.stdout.write(JSON.stringify({Fleet: elements.nodeRows.innerHTML, Cards: elements.fleetGrid.innerHTML}));
`, nil, &got)
	for name, html := range map[string]string{"fleet": got.Fleet, "cards": got.Cards} {
		if !strings.Contains(html, "gpu-a") || strings.Contains(html, "agent-") {
			t.Errorf("%s: %s", name, html)
		}
	}
	if strings.Count(got.Fleet, "<td") != 6 {
		t.Errorf("fleet row has %d cells, want 6: %s", strings.Count(got.Fleet, "<td"), got.Fleet)
	}
}

// Fleet shows a node with no accelerator as "no GPUs" in grey, not as a
// refused layout; every other classification keeps its layout and verdict.
func TestPanelFleetShowsANodeWithNoAcceleratorAsNoGPUs(t *testing.T) {
	var got []string
	panelScript(t, []string{"topologyCell"}, `
const topoSeen = {
  cpu: {doc: {topology: "none", device_actions: "not-applicable", reasons: ["NoAccelerators"], summary: "topology=none <x>"}},
  gpu: {doc: {topology: "unknown", device_actions: "refused", reasons: ["ReportMissing", "TopologyUnknown"]}},
};
process.stdout.write(JSON.stringify([topologyCell("cpu"), topologyCell("gpu")]));
`, nil, &got)
	if got[0] != `<span class="dimmer small" title="topology=none &lt;x&gt;">no GPUs</span>` {
		t.Errorf("a node with no accelerator: %s", got[0])
	}
	if !strings.Contains(got[1], ">unknown</span>") || !strings.Contains(got[1], "/ refused") || !strings.Contains(got[1], "ReportMissing") {
		t.Errorf("a refused node: %s", got[1])
	}
}

// Fleet shows a GPU node that no runtime profile selects, and whose layout is
// therefore refused, in grey with "no runtime profile" and its reasons in the
// title; a node that a profile selects keeps the warning colour of a refusal.
// The value is the API's: unknown / refused.
func TestPanelFleetShowsAGPUNodeWithoutAProfileInGrey(t *testing.T) {
	var got []string
	panelScript(t, []string{"topologyCell"}, `
const refused = {topology: "unknown", device_actions: "refused", reasons: ["ReportMissing", "TopologyUnknown"], summary: "topology=unknown <x>"};
const topoSeen = {
  none: {doc: refused, unprofiled: true},
  profiled: {doc: refused, unprofiled: false},
  eligible: {doc: {topology: "whole-device", device_actions: "eligible", reasons: []}, unprofiled: true},
};
process.stdout.write(JSON.stringify([topologyCell("none"), topologyCell("profiled"), topologyCell("eligible")]));
`, nil, &got)
	want := `<span class="topo dimmer small" title="topology=unknown &lt;x&gt; · ReportMissing · TopologyUnknown"><span class="mono">unknown</span> / refused<div>no runtime profile</div></span>`
	if got[0] != want {
		t.Errorf("a GPU node no profile selects:\n got %s\nwant %s", got[0], want)
	}
	if !strings.Contains(got[1], `class="small c-warn"`) || strings.Contains(got[1], "no runtime profile") {
		t.Errorf("a refused node a profile selects: %s", got[1])
	}
	if !strings.Contains(got[2], `class="small c-ok"`) || strings.Contains(got[2], "no runtime profile") {
		t.Errorf("an eligible node: %s", got[2])
	}
}

// Fleet reads a node's topology from its readiness, which says whether a
// runtime profile selects the node, and shows an answer without a
// classification as unclassified.
func TestPanelFleetReadsTheTopologyFromTheNodeReadiness(t *testing.T) {
	var got struct {
		Paths []string
		Seen  map[string]struct {
			Doc        map[string]any
			Unprofiled bool
		}
	}
	panelScript(t, []string{"ensureTopology"}, `
const topoSeen = {}, paths = [];
const TOPO_TTL = 60000;
const currentView = () => "other";
const answers = {
  "/api/v1/nodes/gpu-a/readiness": {node: "gpu-a", snapshot: {profile_selection: "none"}, topology: {topology: "unknown", device_actions: "refused"}},
  "/api/v1/nodes/gpu-b/readiness": {node: "gpu-b", snapshot: {}, topology: {topology: "whole-device", device_actions: "eligible"}},
  "/api/v1/nodes/gpu-c/readiness": {node: "gpu-c", snapshot: {profile_selection: "none"}},
};
const api = path => { paths.push(path); return Promise.resolve(answers[path]); };
["gpu-a", "gpu-b", "gpu-c"].forEach(ensureTopology);
setTimeout(() => process.stdout.write(JSON.stringify({Paths: paths, Seen: Object.fromEntries(Object.entries(topoSeen).map(([node, t]) => [node, {Doc: t.doc, Unprofiled: t.unprofiled}]))})));
`, nil, &got)
	if want := []string{"/api/v1/nodes/gpu-a/readiness", "/api/v1/nodes/gpu-b/readiness", "/api/v1/nodes/gpu-c/readiness"}; !reflect.DeepEqual(got.Paths, want) {
		t.Errorf("paths %v", got.Paths)
	}
	if a := got.Seen["gpu-a"]; a.Doc["device_actions"] != "refused" || !a.Unprofiled {
		t.Errorf("gpu-a: %+v", a)
	}
	if b := got.Seen["gpu-b"]; b.Doc["device_actions"] != "eligible" || b.Unprofiled {
		t.Errorf("gpu-b: %+v", b)
	}
	if c := got.Seen["gpu-c"]; c.Doc != nil {
		t.Errorf("gpu-c: %+v", c)
	}
}

// The overview shows the lines kubeneuronctl status prints for the incidents
// that wait for their cloud provider, escaped, one block for all of them.
// None waiting, or a controller that does not report them, shows no block;
// one that fails to answer says so.
func TestPanelOverviewSaysWhichIncidentsWaitForTheCloudProvider(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if page := string(raw); !strings.Contains(page, `loadProviderHolds()]);`) || !strings.Contains(page, `id="providerHolds"`) {
		t.Fatal("the overview does not show the incidents waiting for the cloud provider")
	}
	holds := map[string]any{"holds": []map[string]any{
		{"codes": []string{"repair-unconfirmed"}, "incidents": []string{"a"}, "line": "1 incident waits: the cloud provider cannot confirm the node's <group>."},
		{"incidents": []string{"b", "c"}, "line": "2 incidents wait: the node pool is being updated."},
	}}
	type block struct{ Display, HTML string }
	var got []block
	panelScript(t, []string{"loadProviderHolds"}, `
const holds = JSON.parse(process.argv[1]);
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
let answer;
async function api(path){
  if(path !== "/api/v1/provider-holds") throw new Error("unexpected " + path);
  if(answer.status){ const err = new Error(answer.text); err.status = answer.status; throw err; }
  return answer.body;
}
(async () => {
  const loads = [];
  for(const a of [{body: holds}, {body: {holds: []}}, {status: 404, text: "404 page not found"}, {status: 403, text: "private"}, {status: 503, text: "provider holds <unavailable>"}, {body: {}}]){
    answer = a;
    await loadProviderHolds();
    loads.push({Display: $("providerHolds").style.display, HTML: $("providerHolds").innerHTML});
  }
  process.stdout.write(JSON.stringify(loads));
})();
`, holds, &got)
	want := []block{
		{"block", "<div>1 incident waits: the cloud provider cannot confirm the node&#39;s &lt;group&gt;.</div><div>2 incidents wait: the node pool is being updated.</div>"},
		{"none", ""},
		{"none", ""},
		{"block", "<div>incidents waiting for the cloud provider unknown: Access denied</div>"},
		{"block", "<div>incidents waiting for the cloud provider unknown: Read failed</div>"},
		{"none", ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("blocks:\n%q\nwant:\n%q", got, want)
	}
}

// Readiness shows a node observed only because its GPUs cannot be reset in
// grey, as repaired by replacement, and the explanation of every decision,
// escaped. Other decisions keep their colour and get no such label.
func TestPanelReadinessShowsAResetlessNodeAsReplaced(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	pill := regexp.MustCompile(`(?m)^function statePill\(.*$`).FindString(string(raw))
	if pill == "" {
		t.Fatal("panel has no function statePill")
	}
	cases := map[string]map[string]any{
		"replaced": {"state": "ObservedOnly", "reason_codes": []string{"ResetUnavailable"}, "required_actions": []string{"replace_node_to_repair"},
			"human_summary": "ObservedOnly: ResetUnavailable — the GPUs on this node cannot be reset: <x>"},
		"observed": {"state": "ObservedOnly", "reason_codes": []string{"ProfileMismatch"}, "human_summary": "ObservedOnly: ProfileMismatch"},
		"blocked":  {"state": "Blocked", "reason_codes": []string{"ResetUnavailable"}, "human_summary": "Blocked: ResetUnavailable — the GPUs cannot be reset"},
	}
	var got map[string]map[string]string
	panelScript(t, []string{"explanation", "reasons", "hintNotes", "quietObservation", "agentStartRefusalText", "startRefusalNote", "decisionCell"}, pill+`
const cases = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify(Object.fromEntries(Object.entries(cases).map(([k, v]) => [k, {cell: decisionCell(v), reasons: reasons(v)}]))));
`, cases, &got)
	if cell := got["replaced"]["cell"]; !strings.Contains(cell, `class="state ObservedOnly replaced"`) || !strings.Contains(cell, "repaired by replacement") {
		t.Errorf("reset-less node: %s", cell)
	}
	if r := got["replaced"]["reasons"]; !strings.Contains(r, ">the GPUs on this node cannot be reset: &lt;x&gt;</div>") || strings.Contains(r, "<x>") {
		t.Errorf("reset-less node reasons: %s", r)
	}
	for _, k := range []string{"observed", "blocked"} {
		if cell := got[k]["cell"]; strings.Contains(cell, "replaced") || strings.Contains(cell, "repaired by replacement") {
			t.Errorf("%s: %s", k, cell)
		}
	}
	if r := got["observed"]["reasons"]; strings.Contains(r, "<div") {
		t.Errorf("a summary that says no more than the code is shown: %s", r)
	}
	if r := got["blocked"]["reasons"]; !strings.Contains(r, ">the GPUs cannot be reset</div>") {
		t.Errorf("blocked reasons: %s", r)
	}
}

// The panel shows a decision's explanation. From an earlier controller,
// which sends it only in the summary, it shows what the summary says after
// " — ", and from neither, nothing.
func TestPanelShowsTheExplanationOfADecision(t *testing.T) {
	cases := map[string]map[string]any{
		"alone":   {"human_summary": "Blocked: RuntimeNotReady", "explanation": "check DCGM"},
		"beside":  {"human_summary": "Blocked: RuntimeNotReady — check DCGM", "explanation": "check DCGM"},
		"earlier": {"human_summary": "Blocked: RuntimeNotReady — check DCGM"},
		"silent":  {"human_summary": "Unknown: EvidenceStale"},
		"empty":   {"human_summary": "Unknown: EvidenceStale", "explanation": ""},
	}
	var got map[string]string
	panelScript(t, []string{"explanation"}, `
const cases = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify(Object.fromEntries(Object.entries(cases).map(([k, v]) => [k, explanation(v)]))));
`, cases, &got)
	want := map[string]string{"alone": "check DCGM", "beside": "check DCGM", "earlier": "check DCGM", "silent": "", "empty": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("explanations = %q, want %q", got, want)
	}
}

// readinessView is the panel's Readiness view: its rows, its stat cards as
// label=count, and what it says under the table.
type readinessView struct {
	Rows   []string `json:"rows"`
	Stats  string   `json:"stats"`
	NoGPUs string   `json:"no_gpus"`
}

// renderReadiness renders the panel's Readiness view from items as the API
// serializes them, with its state filter set to state.
func renderReadiness(t *testing.T, state string, items []operations.Readiness) readinessView {
	t.Helper()
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	pill := regexp.MustCompile(`(?m)^function statePill\(.*$`).FindString(string(raw))
	if pill == "" {
		t.Fatal("panel has no function statePill")
	}
	var view readinessView
	panelScript(t, []string{"explanation", "reasons", "hintNotes", "quietObservation", "agentStartRefusalText", "startRefusalNote", "decisionCell", "evidenceAge", "noGPUsLine", "renderReadiness"}, pill+`
const [items, state] = JSON.parse(process.argv[1]);
const elements = {readyState: {value: state}};
const $ = id => elements[id] || (elements[id] = {});
const statCard = (n, label, cls) => label + "=" + n + (cls ? ":" + cls : "") + ";";
const cache = {readiness: items};
renderReadiness();
process.stdout.write(JSON.stringify({rows: elements.readinessRows.innerHTML.split("</tr>").filter(row => row !== ""),
  stats: elements.readinessStats.innerHTML, no_gpus: elements.readinessNoGPUs.innerHTML}));
`, []any{items, state}, &view)
	return view
}

// readinessRows renders the panel's Readiness rows from items, a row each.
func readinessRows(t *testing.T, items []operations.Readiness) []string {
	t.Helper()
	rows := renderReadiness(t, "", items).Rows
	if len(rows) != len(items) {
		t.Fatalf("%d rows for %d items: %v", len(rows), len(items), rows)
	}
	return rows
}

// Readiness shows a node that no AcceleratorRuntimeProfile selects in grey,
// with "no runtime profile", because the snapshot the API sends says so, not
// because of what its decision says. A node that more than one selects stays
// yellow, with its explanation; so do a decision that is not observed only
// and a snapshot that does not say.
func TestPanelReadinessShowsANodeWithoutAProfileInGrey(t *testing.T) {
	observed := decision.Result{State: decision.StateObservedOnly, ReasonCodes: []decision.ReasonCode{decision.ReasonProfileMismatch}, HumanSummary: "ObservedOnly: ProfileMismatch"}
	said, two := observed, observed
	said.HumanSummary += " — no AcceleratorRuntimeProfile selects this node, <x>"
	two.HumanSummary += " — more than one AcceleratorRuntimeProfile selects this node, <y>"
	blocked := decision.Result{State: decision.StateBlocked, ReasonCodes: []decision.ReasonCode{decision.ReasonProfileMismatch}, HumanSummary: "Blocked: ProfileMismatch"}
	none := decision.Snapshot{ProfileSelection: decision.ProfileSelectionNone}
	rows := readinessRows(t, []operations.Readiness{
		{Node: "gpu-none", Snapshot: none, Decision: said},
		{Node: "gpu-two", Snapshot: decision.Snapshot{ProfileSelection: decision.ProfileSelectionAmbiguous}, Decision: two},
		{Node: "gpu-old", Decision: observed},
		{Node: "gpu-said", Decision: said},
		{Node: "gpu-blocked", Snapshot: none, Decision: blocked},
	})
	if !strings.Contains(rows[0], `class="state ObservedOnly unprofiled"`) || !strings.Contains(rows[0], ">no runtime profile</div>") ||
		!strings.Contains(rows[0], ">no AcceleratorRuntimeProfile selects this node, &lt;x&gt;</div>") {
		t.Errorf("a node no profile selects: %s", rows[0])
	}
	if !strings.Contains(rows[1], `class="state ObservedOnly">`) ||
		!strings.Contains(rows[1], ">more than one AcceleratorRuntimeProfile selects this node, &lt;y&gt;</div>") {
		t.Errorf("a node two profiles select: %s", rows[1])
	}
	for _, row := range rows[1:] {
		if strings.Contains(row, "unprofiled") || strings.Contains(row, "no runtime profile") {
			t.Errorf("%s", row)
		}
	}
}

// Readiness shows a node whose runtime profile allows no GPU action on it in
// grey, with "no GPU action allowed", its code and the explanation that the
// evaluator gives for it, and keeps the observed-only card grey. The node is
// one whose agent reports a ready runtime and a GPU it can reset, under a
// profile with no allowed action, as the T4 node seen on AKS.
func TestPanelReadinessShowsANodeWhoseProfileAllowsNoActionInGrey(t *testing.T) {
	now := time.Now().UTC()
	profile := &config.AcceleratorRuntimeProfile{
		Name: "nvidia-t4", NodeSelector: map[string]string{"pool": "t4"}, Vendor: types.AcceleratorVendorNVIDIA,
		ProfileDigest: "sha256:" + strings.Repeat("a", 64), DriverVersion: "550.54.15", RuntimeVersion: "dcgm-4.5",
		ProfileUID: "profile-uid", ProfileGeneration: 1, MaxReportAge: config.Duration(5 * time.Minute),
	}
	snapshot := decision.Snapshot{
		Version: decision.EvaluatorVersion, EvaluatedAt: now, Profile: profile,
		Node: types.Node{Name: "gpu-t4", UID: "uid-t4", Labels: profile.NodeSelector, AgentLastSeen: now.Add(-time.Minute)},
		Report: &types.AgentAcceleratorReport{
			Node: "gpu-t4", NodeUID: "uid-t4", Vendor: types.AcceleratorVendorNVIDIA, ObservedAt: now.Add(-time.Minute),
			ProfileDigest: profile.ProfileDigest, ProfileUID: profile.ProfileUID, ProfileGeneration: profile.ProfileGeneration,
			DriverVersion: profile.DriverVersion, RuntimeVersion: profile.RuntimeVersion,
			TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned, Readiness: types.AcceleratorReadinessReady,
			Devices: []types.AgentAcceleratorDevice{{ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
			Capabilities: []types.AgentAcceleratorCapability{
				{Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode, types.AcceleratorScopePhysicalDevice}},
				{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice}},
			},
		},
		Request: decision.Request{Class: decision.ActionObserve},
	}
	result := decision.Evaluate(snapshot)
	if result.State != decision.StateObservedOnly || !reflect.DeepEqual(result.ReasonCodes, []decision.ReasonCode{decision.ReasonNoGPUActionAllowed}) {
		t.Fatalf("decision = %s %v", result.State, result.ReasonCodes)
	}
	view := renderReadiness(t, "", []operations.Readiness{{Node: "gpu-t4", Snapshot: snapshot, Decision: result}})
	if len(view.Rows) != 1 {
		t.Fatalf("rows = %v", view.Rows)
	}
	row := view.Rows[0]
	for _, want := range []string{
		`class="state ObservedOnly noaction"`, ">no GPU action allowed</div>", `<span class="reason">NoGPUActionAllowed</span>`,
		">review_runtime_profile</div>",
		">the runtime profile nvidia-t4 allows none of the GPU actions that the agent reports on this node, " +
			"so KubeNeuron runs no GPU reset here. To allow a GPU reset, add an entry with action reset-device to spec.allowedActions of the profile; " +
			"see &quot;Allow actions on a GPU node&quot; in docs/accelerator-runtime-profiles.md</div>",
	} {
		if !strings.Contains(row, want) {
			t.Errorf("row has no %s: %s", want, row)
		}
	}
	if view.Stats != "eligible=0;observed only=1;blocked=0;unknown=0;" {
		t.Errorf("stats: %s", view.Stats)
	}
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, quiet := range []string{"replaced", "unprofiled", "noaction"} {
		if !regexp.MustCompile(`\.state\.ObservedOnly\.` + quiet + `(,[^{]*)?\{color:var\(--dim\)\}`).Match(raw) {
			t.Errorf("the panel does not show the state of a %s row in grey", quiet)
		}
	}
}

// Readiness names the AcceleratorRuntimeProfile that selects the node, from
// the profile as the API serializes it, and shows a dash where none does.
func TestPanelReadinessNamesTheProfile(t *testing.T) {
	rows := readinessRows(t, []operations.Readiness{
		{Node: "gpu-a", Snapshot: decision.Snapshot{Profile: &config.AcceleratorRuntimeProfile{Name: "nvidia-<a100>", Vendor: types.AcceleratorVendorNVIDIA}}},
		{Node: "gpu-none", Snapshot: decision.Snapshot{ProfileSelection: decision.ProfileSelectionNone}},
	})
	if !strings.Contains(rows[0], "<td>nvidia-&lt;a100&gt;</td>") {
		t.Errorf("a node a profile selects: %s", rows[0])
	}
	if !strings.Contains(rows[1], "<td>—</td>") {
		t.Errorf("a node no profile selects: %s", rows[1])
	}
}

// Readiness colours a stat card only when its count is not zero, as the
// overview does.
func TestPanelReadinessColoursOnlyTheCardsThatCount(t *testing.T) {
	item := func(node string, state decision.State) operations.Readiness {
		return operations.Readiness{Node: node, Decision: decision.Result{State: state, HumanSummary: string(state)}}
	}
	if view := renderReadiness(t, "", nil); view.Stats != "eligible=0;observed only=0;blocked=0;unknown=0;" {
		t.Errorf("no node: %s", view.Stats)
	}
	view := renderReadiness(t, "", []operations.Readiness{item("a", decision.StateEligible), item("b", decision.StateObservedOnly),
		item("c", decision.StateBlocked), item("d", decision.StateUnknown), item("e", decision.StateUnknown)})
	if view.Stats != "eligible=1:ok;observed only=1:attn;blocked=1:bad;unknown=2:bad;" {
		t.Errorf("a node in every state: %s", view.Stats)
	}
}

// Readiness keeps the observed-only card grey while every node observed only
// is one its row shows in grey, as a node that no runtime profile selects on
// a default install, and colours it once a node is observed only for another
// reason.
func TestPanelReadinessColoursTheObservedOnlyCardOnlyForANodeThatNeedsAttention(t *testing.T) {
	observed := func(node string, selection decision.ProfileSelection, code decision.ReasonCode) operations.Readiness {
		return operations.Readiness{Node: node, Snapshot: decision.Snapshot{ProfileSelection: selection},
			Decision: decision.Result{State: decision.StateObservedOnly, ReasonCodes: []decision.ReasonCode{code}, HumanSummary: "ObservedOnly: " + string(code)}}
	}
	unprofiled := observed("gpu-a", decision.ProfileSelectionNone, decision.ReasonProfileMismatch)
	replaced := observed("gpu-b", "", decision.ReasonResetUnavailable)
	unallowed := observed("gpu-d", "", decision.ReasonNoGPUActionAllowed)
	if view := renderReadiness(t, "", []operations.Readiness{unprofiled, replaced, unallowed}); view.Stats != "eligible=0;observed only=3;blocked=0;unknown=0;" {
		t.Errorf("nodes observed only as configured: %s", view.Stats)
	}
	for name, other := range map[string]operations.Readiness{
		"two profiles":   observed("gpu-c", decision.ProfileSelectionAmbiguous, decision.ReasonProfileMismatch),
		"no selection":   observed("gpu-c", "", decision.ReasonProfileMismatch),
		"another reason": observed("gpu-c", decision.ProfileSelectionNone, decision.ReasonEvidenceStale),
	} {
		if view := renderReadiness(t, "", []operations.Readiness{unprofiled, other}); view.Stats != "eligible=0;observed only=2:attn;blocked=0;unknown=0;" {
			t.Errorf("%s: %s", name, view.Stats)
		}
	}
}

// Readiness names the nodes with no GPUs detected under the table, the first
// ten, and every one with the explanation once when opened; it shows them
// neither as rows nor in the stat cards. It opens when the filter asks for
// them.
func TestPanelReadinessNamesTheNodesWithNoGPUsUnderTheTable(t *testing.T) {
	const said = "no GPUs detected on this node: <x>"
	noGPUs := func(nodes ...string) []operations.Readiness {
		var items []operations.Readiness
		for _, node := range nodes {
			items = append(items, operations.Readiness{Node: node, Decision: decision.Result{State: decision.StateNotApplicable,
				ReasonCodes: []decision.ReasonCode{decision.ReasonNoAccelerators}, HumanSummary: "NotApplicable: NoAccelerators — " + said, Explanation: said}})
		}
		return items
	}
	var twelve []string
	for i := 1; i <= 12; i++ {
		twelve = append(twelve, fmt.Sprintf("cpu-%02d", i))
	}
	gpu := operations.Readiness{Node: "gpu-a", Decision: decision.Result{State: decision.StateUnknown,
		ReasonCodes: []decision.ReasonCode{decision.ReasonEvidenceStale}, HumanSummary: "Unknown: EvidenceStale"}}

	view := renderReadiness(t, "", append([]operations.Readiness{gpu}, noGPUs(twelve...)...))
	if len(view.Rows) != 1 || !strings.Contains(view.Rows[0], "gpu-a") {
		t.Fatalf("rows: %v", view.Rows)
	}
	if view.Stats != "eligible=0;observed only=0;blocked=0;unknown=1:bad;" {
		t.Errorf("stat cards: %s", view.Stats)
	}
	summary := "<summary>12 nodes with no GPUs detected — nothing to assess: " + strings.Join(twelve[:10], ", ") + " and 2 more</summary>"
	if !strings.HasPrefix(view.NoGPUs, `<details class="card panel small">`+summary) ||
		!strings.Contains(view.NoGPUs, ">"+strings.Join(twelve, ", ")+"</div>") ||
		strings.Count(view.NoGPUs, "no GPUs detected on this node: &lt;x&gt;") != 1 || strings.Contains(view.NoGPUs, "<x>") {
		t.Errorf("twelve nodes with no GPUs: %s", view.NoGPUs)
	}

	view = renderReadiness(t, "NotApplicable", noGPUs("cpu-01"))
	if len(view.Rows) != 1 || !strings.Contains(view.Rows[0], ">no node to assess matches these filters</td>") {
		t.Errorf("rows: %v", view.Rows)
	}
	if want := `<details class="card panel small" open><summary>1 node with no GPUs detected — nothing to assess: cpu-01</summary>` +
		`<div class="mt-4 dim">no GPUs detected on this node: &lt;x&gt;</div></details>`; view.NoGPUs != want {
		t.Errorf("one node with no GPUs:\n%s\nwant\n%s", view.NoGPUs, want)
	}

	if view := renderReadiness(t, "", noGPUs(twelve[:10]...)); !strings.Contains(view.NoGPUs, strings.Join(twelve[:10], ", ")+"</summary>") ||
		strings.Contains(view.NoGPUs, "more") || strings.Contains(view.NoGPUs, `class="mono"`) {
		t.Errorf("ten nodes with no GPUs: %s", view.NoGPUs)
	}
	if view := renderReadiness(t, "", []operations.Readiness{gpu}); view.NoGPUs != "" {
		t.Errorf("no node with no GPUs: %s", view.NoGPUs)
	}
	if view := renderReadiness(t, "", nil); len(view.Rows) != 1 || !strings.Contains(view.Rows[0], ">no managed nodes match these filters</td>") {
		t.Errorf("no node: %v", view.Rows)
	}
}

// The line under the Readiness table ends with how many of the nodes with no
// GPUs detected have no agent that reports. Opened, it says a text that
// several nodes share once, and any other, as the one of a node whose agent
// no longer reports, after its node's name.
func TestPanelReadinessCountsTheNodesWithNoGPUsWithoutAReportingAgent(t *testing.T) {
	const said = "no GPUs detected on this node: its agent reports none"
	item := func(node string, silent bool) operations.Readiness {
		text := said
		snapshot := decision.Snapshot{AcceleratorPresence: decision.AcceleratorPresenceNone}
		if silent {
			text = "no GPUs detected on this node: when its agent last reported, at 2026-11-29T11:00:00Z, it found none <" + node + ">"
			snapshot.AgentSilentSince = time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC)
		}
		return operations.Readiness{Node: node, Snapshot: snapshot, Decision: decision.Result{State: decision.StateNotApplicable,
			ReasonCodes: []decision.ReasonCode{decision.ReasonNoAccelerators}, HumanSummary: "NotApplicable: NoAccelerators — " + text, Explanation: text}}
	}

	view := renderReadiness(t, "NotApplicable", []operations.Readiness{item("cpu-a", false), item("cpu-b", false), item("cpu-c", true), item("cpu-d", true)})
	want := `<details class="card panel small" open><summary>4 nodes with no GPUs detected — nothing to assess: cpu-a, cpu-b, cpu-c, cpu-d (2 without a reporting agent)</summary>` +
		`<div class="mt-4 dim">` + said + `</div>` +
		`<div class="mt-4 dim">cpu-c: no GPUs detected on this node: when its agent last reported, at 2026-11-29T11:00:00Z, it found none &lt;cpu-c&gt;</div>` +
		`<div class="mt-4 dim">cpu-d: no GPUs detected on this node: when its agent last reported, at 2026-11-29T11:00:00Z, it found none &lt;cpu-d&gt;</div></details>`
	if view.NoGPUs != want {
		t.Errorf("nodes with no GPUs, two without a reporting agent:\n%s\nwant\n%s", view.NoGPUs, want)
	}

	view = renderReadiness(t, "NotApplicable", []operations.Readiness{item("cpu-c", true)})
	want = `<details class="card panel small" open><summary>1 node with no GPUs detected — nothing to assess: cpu-c (1 without a reporting agent)</summary>` +
		`<div class="mt-4 dim">no GPUs detected on this node: when its agent last reported, at 2026-11-29T11:00:00Z, it found none &lt;cpu-c&gt;</div></details>`
	if view.NoGPUs != want {
		t.Errorf("one node with no GPUs without a reporting agent:\n%s\nwant\n%s", view.NoGPUs, want)
	}

	if view := renderReadiness(t, "", []operations.Readiness{item("cpu-a", false), item("cpu-b", false)}); strings.Contains(view.NoGPUs, "without a reporting agent") ||
		strings.Count(view.NoGPUs, said) != 1 || strings.Contains(view.NoGPUs, "cpu-a: ") {
		t.Errorf("nodes with no GPUs whose agents report: %s", view.NoGPUs)
	}
}

// panelLine returns the line of the panel's script that matches decl.
func panelLine(t *testing.T, decl string) string {
	t.Helper()
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(decl).FindString(string(raw))
	if line == "" {
		t.Fatalf("panel has no %s", decl)
	}
	return line
}

type readinessLoad struct {
	Status   string   `json:"status"`
	Warning  string   `json:"warning"`
	Requests []string `json:"requests"`
	Nodes    int      `json:"nodes"`
	Ceiling  string   `json:"ceiling"`
	Stats    string   `json:"stats"`
	Toasts   []string `json:"toasts"`
}

// loadReadinessWith runs the panel's loadReadiness against an API whose
// readiness has the given number of nodes, served in pages; the page
// numbered fail, if any, fails. script runs the loads and ends with done().
func loadReadinessWith(t *testing.T, nodes, fail int, script string) readinessLoad {
	t.Helper()
	var out readinessLoad
	panelScript(t, []string{"explanation", "reasons", "hintNotes", "quietObservation", "agentStartRefusalText", "startRefusalNote", "decisionCell", "evidenceAge", "noGPUsLine", "renderReadiness", "loadReadiness", "readReadiness"},
		panelLine(t, `(?m)^function statePill\(.*$`)+"\n"+panelLine(t, `(?m)^const readinessCeiling = .*$`)+"\n"+panelLine(t, `(?m)^let readinessLoading = .*$`)+`
const [nodes, fail] = JSON.parse(process.argv[1]);
const elements = {readyState: {value: ""}, readyVendor: {value: ""}, readyTenant: {value: ""}, readyCluster: {value: ""}, readyStale: {checked: false}};
const $ = id => elements[id] || (elements[id] = {});
const statCard = (n, label) => label + "=" + n + ";";
const cache = {readiness: []};
const requests = [], toasts = [];
const toast = text => toasts.push(text);
async function api(path){
  requests.push(path);
  await new Promise(resolve => setTimeout(resolve, 1));
  const query = new URLSearchParams(path.split("?")[1]);
  const page = requests.length, from = Number(query.get("cursor") || 0), limit = Number(query.get("limit"));
  if(page === fail) throw new Error("page " + page + " did not come");
  const items = [];
  for(let i = from; i < Math.min(nodes, from + limit); i++) items.push({node: "n" + i, decision: {state: "Unknown"}});
  return from + limit < nodes ? {items, next_cursor: String(from + limit)} : {items};
}
function done(){
  process.stdout.write(JSON.stringify({requests, nodes: cache.readiness.length,
    status: elements.readinessStatus.textContent, warning: elements.readinessWarning.textContent,
    ceiling: elements.readinessCeiling ? elements.readinessCeiling.innerHTML : "",
    stats: elements.readinessStats ? elements.readinessStats.innerHTML : "", toasts}));
}
`+script, []any{nodes, fail}, &out)
	return out
}

// The Readiness page reads the fleet to its end, one page after another,
// and counts every node it read.
func TestPanelReadinessReadsEveryPage(t *testing.T) {
	got := loadReadinessWith(t, 1234, 0, `loadReadiness().then(done);`)
	want := []string{"/api/v1/readiness?limit=500", "/api/v1/readiness?limit=500&cursor=500", "/api/v1/readiness?limit=500&cursor=1000"}
	if !reflect.DeepEqual(got.Requests, want) || got.Nodes != 1234 || got.Ceiling != "" || got.Stats != "eligible=0;observed only=0;blocked=0;unknown=1234;" {
		t.Fatalf("%+v", got)
	}
}

// At the ceiling it says, above the table, that more nodes remain.
func TestPanelReadinessSaysWhenItStopsAtTheCeiling(t *testing.T) {
	got := loadReadinessWith(t, 12000, 0, `loadReadiness().then(done);`)
	if len(got.Requests) != 20 || got.Nodes != 10000 ||
		got.Ceiling != `<div class="card panel small">Showing the first 10000 nodes; more remain. Use the filters above to narrow the list</div>` {
		t.Fatalf("%d requests, %d nodes, ceiling %q", len(got.Requests), got.Nodes, got.Ceiling)
	}
	if got := loadReadinessWith(t, 10000, 0, `loadReadiness().then(done);`); got.Nodes != 10000 || got.Ceiling != "" {
		t.Fatalf("a fleet of exactly the ceiling: %d nodes, ceiling %q", got.Nodes, got.Ceiling)
	}
}

// A partial read cannot fill the table. On refresh, the last complete
// read stays visible with a warning. Neither case shows the API error.
func TestPanelReadinessKeepsTheTableWhenAPageFails(t *testing.T) {
	got := loadReadinessWith(t, 1234, 2, `loadReadiness().then(done);`)
	if got.Nodes != 0 || got.Status != "Read failed" || len(got.Toasts) != 0 || strings.Contains(got.Warning, "page 2") {
		t.Fatalf("first read: %+v", got)
	}
	// The first read needs three pages. Fail the second page of the refresh.
	got = loadReadinessWith(t, 1234, 5, `loadReadiness().then(() => loadReadiness()).then(done);`)
	if len(got.Requests) != 5 || got.Nodes != 1234 || got.Stats != "eligible=0;observed only=0;blocked=0;unknown=1234;" ||
		got.Status != "Stale" || !strings.HasPrefix(got.Warning, "Refresh failed. Last read at ") ||
		strings.Contains(got.Warning, "page 5") || len(got.Toasts) != 0 {
		t.Fatalf("refresh: %+v", got)
	}
}

// A refresh of the view while a read runs starts no other read; Refresh
// reads once more after it.
func TestPanelReadinessReadsOneAtATime(t *testing.T) {
	got := loadReadinessWith(t, 700, 0, `Promise.all([loadReadiness(), loadReadiness(), loadReadiness()]).then(done);`)
	if len(got.Requests) != 2 {
		t.Fatalf("three refreshes during one read: %q", got.Requests)
	}
	got = loadReadinessWith(t, 700, 0, `const first = loadReadiness(); loadReadiness(true); loadReadiness(true); first.then(done);`)
	if len(got.Requests) != 4 {
		t.Fatalf("Refresh during a read: %q", got.Requests)
	}
}

// A list that shows the latest 100 entries of more says so under it, and
// names last the command that lists the rest.
func TestPanelSaysAListShowsOnlyTheLatest(t *testing.T) {
	var got struct {
		None, Candidates, Audit string
	}
	panelScript(t, []string{"shellWord", "latestLine", "auditCommand"}, `
const query = new URLSearchParams({limit: "100", kind: "candidate", actor: "o'neil <x>"});
process.stdout.write(JSON.stringify({None: latestLine({items: []}, "kubeneuronctl candidates list"),
  Candidates: latestLine({items: [], next_cursor: "c1"}, "kubeneuronctl candidates list"),
  Audit: auditCommand(query, "c2")}));
`, nil, &got)
	if got.None != "" {
		t.Errorf("a list with no more entries: %q", got.None)
	}
	if want := `<div class="mt-4 dim small">Showing the latest 100; older entries are not shown here. To list them, run: <span class="mono">kubeneuronctl candidates list</span></div>`; got.Candidates != want {
		t.Errorf("candidates:\n%s\nwant\n%s", got.Candidates, want)
	}
	if want := `kubeneuronctl audit-events --kind candidate --actor 'o'\''neil <x>' --cursor c2`; got.Audit != want {
		t.Errorf("audit command: %s, want %s", got.Audit, want)
	}
}

// The audit explorer shows a kind the panel does not know, such as the
// automation pause, as it shows any other: a row, escaped.
func TestPanelShowsAnAuditKindItDoesNotKnow(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the rows are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "utcTime") + "\n" + panelFunction(t, page, "renderAudit") + `
const rows = {innerHTML: ""};
const $ = () => rows;
const cache = {audit: [
  {kind: "automation-pause", resource_id: "global", time: "2026-11-30T10:00:00Z", actor: "alice", action: "pause", params: {reason: "operator"}},
  {kind: "<b>later", resource_id: "r", time: "2026-11-30T10:01:00Z", actor: "controller", action: "x"},
]};
renderAudit();
process.stdout.write(rows.innerHTML);
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	got := string(out)
	if strings.Count(got, "<tr>") != 2 || !strings.Contains(got, ">automation-pause<") || !strings.Contains(got, ">alice<") ||
		!strings.Contains(got, ">pause<") || !strings.Contains(got, "&lt;b&gt;later") {
		t.Fatalf("rows: %s", got)
	}
}

// A round the controller withdrew because the reset cannot succeed says so,
// a round withdrawn while the cloud provider holds its step says that, and a
// round withdrawn because the fault was confirmed keeps its text.
func TestPanelNamesTheWithdrawalOfAResetThatCannotSucceed(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the rows are not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "decisionBinding") + `
process.stdout.write(JSON.stringify({
  reset: decisionBinding({decision: "withdrawn", decision_channel: "reset-unavailable"}),
  provider: decisionBinding({decision: "withdrawn", decision_channel: "provider-unavailable"}),
  confirmed: decisionBinding({decision: "withdrawn", decision_channel: "system", audit: []}),
}));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct{ Reset, Provider, Confirmed string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(got.Reset, "a GPU reset is not possible on this node; the incident went to a person") || strings.Contains(got.Reset, "confirmed") {
		t.Fatalf("reset withdrawal: %s", got.Reset)
	}
	if !strings.Contains(got.Provider, "the step cannot run while the incident waits for its cloud provider") ||
		!strings.Contains(got.Provider, "no decision is needed, and a new request follows when the step can run") ||
		strings.Contains(got.Provider, "GPU reset") || strings.Contains(got.Provider, "confirmed") {
		t.Fatalf("provider withdrawal: %s", got.Provider)
	}
	if !strings.Contains(got.Confirmed, "the fault was confirmed on the node") {
		t.Fatalf("confirmed withdrawal: %s", got.Confirmed)
	}
	// A decision the API refused with 409 because the provider withdrew the
	// round says so above the preview.
	if !strings.Contains(page, `d.decision === "withdrawn" && d.channel === "provider-unavailable"`) ||
		!strings.Contains(page, "This approval round was withdrawn: the step cannot run while the incident waits for its cloud provider. No decision is needed;") {
		t.Fatal("the notice after a refused decision does not name a round the provider withdrew")
	}
}

func TestOverviewCountsOnlyExpectedAgents(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	node := lookNode(t, "")
	script := panelFunction(t, string(raw), "agentStartRefusalText") + panelFunction(t, string(raw), "agentStartRefusalLink") +
		panelFunction(t, string(raw), "agentLive") + panelFunction(t, string(raw), "gpuCounts") + panelFunction(t, string(raw), "lastKnownCaption") +
		panelFunction(t, string(raw), "renderOverview") + `
const elements = {}, $ = id => elements[id] ||= {style:{}};
const cache = {incidents:[],nodes:[]}, topoSeen = {};
const agentReporting = n => n.agent_reporting === true, esc = String, removeFirstHeld = () => "";
const statCard = (value,label,color) => label === "agents healthy" ? value + " " + color : "";
const excluded = {name:"out",outside_agent_selector:true};
cache.nodes = [excluded, {name:"silent"}, {name:"reporting",agent_reporting:true}, {...excluded, name:"transition", agent_reporting:true}];
renderOverview();
const assert = require("node:assert/strict");
assert.equal($("stats").innerHTML, "2/3 bad");
const cards = $("fleetGrid").innerHTML.split('class="nodecard card"').slice(1);
assert.match(cards[0], /hb unselected/);
assert.match(cards[0], />no agent: outside spec.agent.nodeSelector</);
assert.match(cards[1], /hb stale/);
assert.match(cards[2], /hb fresh/);
assert.match(cards[3], /hb fresh/);
assert.doesNotMatch(cards[3], /no agent:/);
cache.nodes = [excluded];
renderOverview();
assert.equal($("stats").innerHTML.trim(), "0/0");
`
	if output, err := nodeCommand(t, node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
}

// The incident timeline says where the API left text out and how to read it,
// and says nothing when nothing was left out.
func TestPanelSaysWhereDetailsWereWithheld(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the timeline is not rendered")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "utcTime") + "\n" + panelFunction(t, page, "recoveryActionLabel") + "\n" +
		panelFunction(t, page, "renderTimeline") + `
const withheld = [
  {time: "2026-11-30T10:00:00Z", actor: "system", from_state: "EXECUTING", to_state: "EVALUATING", action: "escalate",
   result: "step replace failed; escalating a -> b (attempt 1)", details_withheld: true},
];
const plain = [{time: "2026-11-30T10:00:00Z", actor: "system", from_state: "EXECUTING", to_state: "EVALUATING", action: "evaluate", result: "ok"}];
process.stdout.write(renderTimeline("inc<1>", withheld) + "\n---\n" + renderTimeline("inc", plain));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	got, rest, _ := strings.Cut(string(out), "\n---\n")
	if !strings.Contains(got, "step replace failed; escalating a -&gt; b") ||
		!strings.Contains(got, "kubeneuronctl incidents show inc&lt;1&gt; --details") || !strings.Contains(got, "kubeneurons/diagnostics") {
		t.Fatalf("withheld: %s", got)
	}
	if strings.Contains(rest, "--details") || !strings.Contains(rest, ">ok<") {
		t.Fatalf("plain: %s", rest)
	}
}

// The overview's node card and the Fleet table say why a node's agent does
// not start, from the cause in the node list, with a link to the Readiness
// page, which says what to do. The card says so instead of "heartbeat stale",
// also while the agent's last report is fresh, and the agent does not count
// as healthy; Fleet keeps the time of the agent's last report. A node from an
// earlier controller, which names no cause, and a cause this panel does not
// know show what they showed before.
func TestPanelSaysWhyAnAgentDoesNotStart(t *testing.T) {
	var got struct {
		Fleet []string
		Cards []string
		Stats string
	}
	panelScript(t, []string{"agentReporting", "agentLive", "gpuCounts", "lastKnownCaption", "agentStartRefusalText", "agentStartRefusalLink", "utcTime", "topologyCell", "renderFleet", "renderOverview", "removeFirstHeld"}, `
const elements = {};
const $ = id => elements[id] || (elements[id] = {style: {}});
const topoSeen = {};
const currentView = () => "overview";
const statCard = (value, label) => label === "agents healthy" ? value : "";
const gpuClassFor = () => "";
const gpuState = () => "";
const cache = {incidents: [], nodes: [
  {name: "smi", agent_start_refusal: "SMIMissing", agent_last_seen: "2026-12-02T10:00:00.5Z"},
  {name: "driver", agent_start_refusal: "DriverUnavailable", agent_last_seen: new Date().toISOString(), agent_reporting: true},
  {name: "never", agent_start_refusal: "SMIMissing"},
  {name: "earlier", agent_last_seen: "2026-12-02T10:00:00Z"},
  {name: "unknown", agent_start_refusal: "SomethingNew", agent_last_seen: "2026-12-02T10:00:00Z"},
]};
renderFleet();
renderOverview();
process.stdout.write(JSON.stringify({
  Fleet: elements.nodeRows.innerHTML.split("</tr>").filter(row => row.trim() !== ""),
  Cards: elements.fleetGrid.innerHTML.split('class="nodecard card"').slice(1),
  Stats: elements.stats.innerHTML}));
`, nil, &got)
	if len(got.Fleet) != 5 || len(got.Cards) != 5 {
		t.Fatalf("fleet rows %d, cards %d", len(got.Fleet), len(got.Cards))
	}
	smi := "agent does not start: no nvidia-smi in host tooling"
	driver := "agent does not start: nvidia-smi could not read the GPUs"
	link := func(text string) string {
		return `<a class="why" href="#/readiness" title="The Readiness page says what to do">` + text + `</a>`
	}
	for i, tc := range []struct{ node, text, seen string }{
		{"smi", smi, "2026-12-02T10:00:00Z"},
		{"driver", driver, ""},
		{"never", smi, "never"},
		{"earlier", "", "2026-12-02T10:00:00Z"},
		{"unknown", "", "2026-12-02T10:00:00Z"},
	} {
		row, card := got.Fleet[i], got.Cards[i]
		if !strings.Contains(row, ">"+tc.node+"</td>") || !strings.Contains(card, ">"+tc.node+"</b>") {
			t.Fatalf("%s: row %s, card %s", tc.node, row, card)
		}
		if strings.Count(row, "<td") != 6 || tc.seen != "" && !strings.Contains(row, ">"+tc.seen+"</span>") {
			t.Errorf("%s: the row does not keep the agent's last report: %s", tc.node, row)
		}
		if tc.text == "" {
			if strings.Contains(row+card, "does not start") || strings.Contains(card, "hb refused") || !strings.Contains(card, `title="heartbeat stale"`) {
				t.Errorf("%s: row %s, card %s", tc.node, row, card)
			}
			continue
		}
		if !strings.Contains(row, `<div class="small">`+link(tc.text)+`</div>`) {
			t.Errorf("%s: row %s", tc.node, row)
		}
		if !strings.Contains(card, `<span class="hb refused" title="`+tc.text+`">`) || !strings.Contains(card, `<div class="meta">`+link(tc.text)+`</div>`) || strings.Contains(card, "heartbeat") {
			t.Errorf("%s: card %s", tc.node, card)
		}
	}
	if got.Stats != "0/5" {
		t.Errorf("agents healthy: %s", got.Stats)
	}
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), ".hb.refused{background:var(--bad)") {
		t.Error("the dot of an agent that does not start is not red")
	}
}

// Readiness says, under the state of a node whose agent does not start, why,
// from the cause in its snapshot; the reasons of the row say it in full, with
// what to do. A decision of an earlier controller, which names no cause, and
// a cause this panel does not know get no such line.
func TestPanelReadinessSaysWhyAnAgentDoesNotStart(t *testing.T) {
	now := time.Now().UTC()
	snapshot := func(node, cause string) decision.Snapshot {
		return decision.Snapshot{
			Version: decision.EvaluatorVersion, EvaluatedAt: now, Node: types.Node{Name: node, UID: "uid-" + node},
			Request: decision.Request{Class: decision.ActionObserve}, AgentStartRefusal: cause,
		}
	}
	// "stopped" is stopped by the global stop, which goes first: its decision
	// does not say that its agent does not start.
	var items []operations.Readiness
	for _, node := range []struct{ name, cause string }{{"smi", "SMIMissing"}, {"driver", "DriverUnavailable"}, {"earlier", ""}, {"stopped", "SMIMissing"}} {
		s := snapshot(node.name, node.cause)
		s.GlobalPaused, s.EmergencyStop = node.name == "stopped", node.name == "stopped"
		items = append(items, operations.Readiness{Node: node.name, Snapshot: s, Decision: decision.Evaluate(s)})
	}
	for _, item := range items[:2] {
		if item.Decision.State != decision.StateBlocked || !reflect.DeepEqual(item.Decision.ReasonCodes, []decision.ReasonCode{decision.ReasonAgentStartRefused}) {
			t.Fatalf("%s: decision = %s %v", item.Node, item.Decision.State, item.Decision.ReasonCodes)
		}
	}
	for _, item := range items[2:] {
		if slices.Contains(item.Decision.ReasonCodes, decision.ReasonAgentStartRefused) {
			t.Fatalf("%s: %v", item.Node, item.Decision.ReasonCodes)
		}
	}
	// A cause that a later controller may name, with its own explanation.
	newer := items[0]
	newer.Node, newer.Snapshot.AgentStartRefusal = "unknown", "SomethingNew"
	newer.Decision.Explanation = "the agent on this node does not start: a cause that a later controller names"
	newer.Decision.HumanSummary = "Blocked: AgentStartRefused — " + newer.Decision.Explanation
	items = append(items, newer)
	rows := readinessRows(t, items)
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	for i, tc := range []struct{ text, action string }{
		{"agent does not start: no nvidia-smi in host tooling", "fix_host_tooling"},
		{"agent does not start: nvidia-smi could not read the GPUs", "check_nvidia_driver"},
	} {
		row := rows[i]
		for _, want := range []string{
			`<td class="state Blocked">`, `<div class="mt-2 small dim">` + tc.text + `</div></td>`,
			`<span class="reason">AgentStartRefused</span>`, ">" + tc.action + "</div>",
			">" + esc.Replace(items[i].Decision.Explanation) + "</div>",
		} {
			if !strings.Contains(row, want) {
				t.Errorf("%s: row has no %s: %s", items[i].Node, want, row)
			}
		}
	}
	for i, row := range rows[2:] {
		state := fmt.Sprintf(`<td class="state %[1]s"><span class="pill %[1]s">%[1]s</span></td>`, items[2+i].Decision.State)
		if strings.Contains(row, ">agent does not start") || !strings.Contains(row, state) {
			t.Errorf("a row with no cause this panel knows has a line under its state: %s", row)
		}
	}
	if !strings.Contains(rows[4], ">the agent on this node does not start: a cause that a later controller names</div>") {
		t.Errorf("a cause this panel does not know: %s", rows[4])
	}
}

// A node whose agent has not reported within three inventory intervals, or
// whose agent the controller says does not start, shows its GPUs as the last
// inventory: grey, not counted as watched, with a caption. Whether the agent
// reports is the controller's agent_reporting in the node list, given by the
// bound kubeneuronctl status counts reporting nodes by; the panel does not
// compare the last report with the browser's clock.
func TestPanelShowsTheGPUsOfANodeWithoutALiveAgentAsLastKnown(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node := lookNode(t, "the rows are not rendered")
	script := "const ACTIVE = s => s !== \"RESOLVED\";\nconst cache = {incidents: [{state: \"NEEDS_HUMAN\", target: {node: \"stale\", gpu_uuid: \"GPU-s1\"}}]};\n" +
		panelFunction(t, page, "utcTime") + "\n" + panelFunction(t, page, "agentStartRefusalText") + "\n" +
		panelFunction(t, page, "agentReporting") + "\n" + panelFunction(t, page, "agentLive") + "\n" +
		panelFunction(t, page, "gpuCounts") + "\n" + panelFunction(t, page, "lastKnownCaption") + "\n" +
		panelFunction(t, page, "gpuClassFor") + `
const ago = s => new Date(Date.now() - s*1000).toISOString();
const two = [{uuid: "a"}, {uuid: "b"}];
const nodes = [
  {name: "live", agent_last_seen: ago(170), agent_reporting: true, gpus: two},
  {name: "stale", agent_last_seen: "2026-12-02T10:00:00Z", gpus: [{uuid: "GPU-s1"}, {uuid: "GPU-s2"}]},
  {name: "refused", agent_last_seen: ago(10), agent_reporting: true, agent_start_refusal: "SMIMissing", gpus: two},
  {name: "never", gpus: two},
  {name: "cpu", agent_last_seen: ago(200)},
  {name: "behind", agent_last_seen: ago(5), agent_reporting: false, gpus: two},
];
console.log(JSON.stringify({
  counts: gpuCounts(nodes),
  live: nodes.map(agentLive),
  captions: nodes.map(lastKnownCaption),
  classes: [gpuClassFor("live", "a", true), gpuClassFor("stale", "GPU-s1", false), gpuClassFor("stale", "GPU-s2", false)],
}));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Counts   struct{ All, Watched, LastKnown int }
		Live     []bool
		Captions []string
		Classes  []string
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Counts.All != 10 || got.Counts.Watched != 2 || got.Counts.LastKnown != 8 {
		t.Errorf("counts = %+v, want 10 GPUs, 2 watched, 8 last known", got.Counts)
	}
	if want := []bool{true, false, false, false, false, false}; !slices.Equal(got.Live, want) {
		t.Errorf("live = %v, want %v", got.Live, want)
	}
	stale := got.Captions[1]
	if !strings.HasPrefix(stale, "last known: the agent has not reported since ") || !strings.Contains(stale, "10:00") {
		t.Errorf("stale caption = %q", stale)
	}
	if !strings.HasPrefix(got.Captions[2], "last known: the agent has not reported since ") {
		t.Errorf("refused caption = %q", got.Captions[2])
	}
	if got.Captions[0] != "" || got.Captions[3] != "last known: the agent does not report" || got.Captions[4] != "" {
		t.Errorf("captions = %q", got.Captions)
	}
	// An active incident keeps its colour; the other GPUs of the node are grey.
	if want := []string{"okk", "crit", "last"}; !slices.Equal(got.Classes, want) {
		t.Errorf("classes = %v, want %v", got.Classes, want)
	}
}

// Readiness shows the hints on a node under its reasons, small, grey and
// escaped, and leaves its state as its decision says. An earlier controller
// sends no hints, and the row is as it was.
func TestPanelReadinessShowsTheHintsUnderTheReasons(t *testing.T) {
	eligible := decision.Result{State: decision.StateEligible, HumanSummary: "Eligible"}
	rows := readinessRows(t, []operations.Readiness{
		{Node: "gpu-a", Decision: eligible, Hints: []decision.Hint{{Code: decision.HintPersistenceModeOff, Text: "persistence mode is off on <GPU 0>."}}},
		{Node: "gpu-b", Decision: eligible},
	})
	hint := `<div class="mt-2 small dim hint">persistence mode is off on &lt;GPU 0&gt;.</div></td>`
	if !strings.Contains(rows[0], `<span class="dimmer">none</span>`+hint) {
		t.Errorf("a node with a hint: %s", rows[0])
	}
	if strings.Contains(rows[0], "c-bad") || !strings.Contains(rows[0], `<td class="state Eligible">`) {
		t.Errorf("a hint changed the node's state: %s", rows[0])
	}
	if strings.Contains(rows[1], "hint") || strings.Contains(rows[1], "persistence") {
		t.Errorf("a node without a hint: %s", rows[1])
	}
}

// The drawer names the hold recorded for the step the incident waits at, as
// incidents show does: in OPEN, in EVALUATING and in a round that was not rejected,
// from rows written since the last state change or decision, once, escaped,
// with the time it was recorded. A same-state row that says the incident
// waits for something else, or moved to another step, ends the hold before
// it, with the same list of actions as incidents show.
func TestPanelNamesTheCurrentHold(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, "const held = currentHold(d),") ||
		!strings.Contains(page, "[[\"Waits\", `${esc(held.result || \"\")} <span class=\"dimmer\">(recorded ${esc(utcTime(held.time))})</span>`]]") {
		t.Fatal("renderDrawer does not add the Waits row from currentHold, escaped")
	}
	node := lookNode(t, "the hold is not computed")
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	listed := regexp.MustCompile(`(?s)\nconst HOLD_SUPERSEDING_ACTIONS = .*?\]\);\n`).FindString(page)
	if listed == "" {
		t.Fatal("panel has no HOLD_SUPERSEDING_ACTIONS")
	}
	waitEnds := regexp.MustCompile(`(?m)^const AGENT_REPORT_WAIT_ENDS = .*$`).FindString(page)
	script := escLine + listed + waitEnds + panelFunction(t, page, "decisionBinding") + panelFunction(t, page, "approvalVote") + panelFunction(t, page, "settledRow") + panelFunction(t, page, "sameStateStep") + panelFunction(t, page, "currentHold") + `
const row = (m, from, to, action, result) => ({time: "2026-12-09T10:0" + m + ":00Z", from_state: from, to_state: to, action, result});
const E = "EVALUATING", A = "AWAITING_APPROVAL";
const round = decision => [row(0, E, E, "recovery-held", "old"), row(1, E, A, "reboot", ""), row(2, A, A, "recovery-held", "before"),
  row(3, A, A, "approval-" + decision, "")];
const X = "EXECUTING", repeat = {...row(1,X,X,"recovery-held","wait"), params:{held_for:"repeat-readiness"}};
const hold = (state, decision, audit) => { const h = currentHold({incident: {state, approval_epoch: 2}, decision, audit}); return h ? h.result : null; };
const other = {...repeat, params:{held_for:"replacement-repeat"}, result:"other check"};
if(hold(X, "", [repeat, other]) !== "other check" || hold(X, "", [other, repeat]) !== "wait" ||
   hold(E, "", [other,row(2,X,E,"recover","controller restarted mid-step; re-evaluating (idempotent action IDs)")]) !== "other check")
  throw new Error("missing changed repeat reason");
for(const action of ["add-first-delete-intent","remove-first-delete-repeated","remove-first-resizing","remove-first-done"])
  if(hold(X, "", [repeat,other,row(3,X,X,action,"sent")]) !== null) throw new Error("wait after " + action);
const preview = {...row(4, A, A, "recovery-held", "preview"), params:{held_for:"impact-preview"}};
const repark = {...row(5, A, A, "approval-approved", "re-parking: wait"), actor:"system"};
if(currentHold({incident:{state:A}, audit:[preview]}) !== preview ||
   currentHold({incident:{state:A}, audit:[row(0,A,A,"recovery-held","old")]}) ||
   hold(A, "approved", [preview]) !== "preview" || hold(A, "", [preview]) ||
   !hold(A, "approved", [{...preview, result:"automatic policy test held: waiting"}]) || hold(A, "approved", [preview,repark])) throw Error("preview hold");
process.stdout.write(JSON.stringify({
  open: hold("OPEN", "", [row(0, "OPEN", "OPEN", "open", ""), row(1, "OPEN", "OPEN", "recovery-held", "a")]),
  outcome: hold(E, "", [row(0, E, E, "recovery-held", "step-outcome: executing platform.drain")]),
  cleared: hold(E, "", [row(0, E, E, "recovery-held", "a"), row(1, E, E, "recovery-unavailable", "step-outcome: executing platform.drain")]),
  parked: hold(A, "approved", [row(0, A, A, "recovery-held", "re-parking: try again")]),
  evaluating: hold(E, "", [row(0, "OBSERVING", E, "evaluate", ""), row(1, E, E, "recovery-held", "a"), null, row(2, E, E, "recovery-held", "b")]),
  moved: hold(E, "", [row(1, E, E, "recovery-held", "a"), row(2, E, "EXECUTING", "cordon", ""), row(3, "VERIFYING", E, "verify", "")]),
  approved: hold(A, "approved", round("approved").concat([row(4, A, A, "recovery-held", "after")])),
  approvedNone: hold(A, "approved", round("approved")),
  // A reason can start like the text of a request; the vote still ends the hold.
  reason: hold(A, "approved", round("approved").slice(0, 3).concat([{...row(3, A, A, "approval-approved", "re-parking: wait"), actor: "Pat"}])),
  repeat: hold(X, "", [repeat]),
  unrelated: hold(X, "", [row(1,X,X,"recovery-held","other")]),
  resumed: hold(E, "", [repeat,row(2,X,E,"recover","controller restarted mid-step; re-evaluating (idempotent action IDs)")]),
  sent: hold(X, "", [repeat,row(2,X,X,"remove-first-resizing","sent")]),
  reasonOfSystem: hold(A, "approved", round("approved").slice(0, 3).concat([{...row(3, A, A, "approval-approved", "re-parking: wait"), actor: "system", params: {node_conditions: "{}"}}])),
  // The request of a step named like a vote ends nothing.
  request: hold(A, "approved", round("approved").slice(0, 3).concat([{...row(3, A, A, "approval-approved", "re-parking: wait"), actor: "system"}])),
  withdrawn: hold(A, "withdrawn", round("withdrawn").concat([row(4, A, A, "recovery-held", "after")])),
  undecided: hold(A, "", round("approved").slice(0, 3)),
  rejected: hold(A, "rejected", round("rejected").concat([row(4, A, A, "recovery-held", "after")])),
  listed: [...HOLD_SUPERSEDING_ACTIONS].sort(),
  superseded: [...HOLD_SUPERSEDING_ACTIONS].map(a => hold(E, "", [row(1, E, E, "recovery-held", "a"), row(2, E, E, a, "")])),
  heldAgain: [...HOLD_SUPERSEDING_ACTIONS].map(a => hold(E, "", [row(1, E, E, "recovery-held", "a"), row(2, E, E, a, ""), row(3, E, E, "recovery-held", "b")])),
  reportEnded: ["alert-matched", "node-confirmed"].map(a => hold(E, "", [{...row(1, E, E, "recovery-held", "report"), params: {held_for: "alert-node-report"}}, row(2, E, E, a, "")])),
  kept: ["alert-matched", "node-confirmed", "provider-recovery-available", "recovery-available-again", "remove-first-deleting"].map(a =>
    hold(E, "", [row(1, E, E, "recovery-held", "a"), row(2, E, E, a, "")])),
  // A trail written by an earlier release: a policy hold, then a wait for
  // the repair of another incident on the same node.
  rc: hold(E, "", [row(0, "OBSERVING", E, "evaluate", ""), row(1, E, E, "recovery-held", "cordon held by policy p: limit"),
    row(2, E, E, "wait-for-node-repair", "")]),
  binding: decisionBinding({decision: "withdrawn", decision_channel: "system", audit: [row(4, A, A, "recovery-held", "after")]}),
}));
`
	out, err := nodeCommand(t, node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := map[string]any{"open": "a", "outcome": nil, "cleared": "a", "parked": nil, "evaluating": "b", "moved": nil, "approved": "after", "approvedNone": nil,
		"reason": nil, "reasonOfSystem": nil, "repeat": "wait", "unrelated": nil, "resumed": "wait", "sent": nil, "request": "before",
		"withdrawn": "after", "undecided": "before", "rejected": nil, "rc": nil}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: hold %v, want %v", k, got[k], v)
		}
	}
	actions := types.HoldSupersedingActions()
	if fmt.Sprint(got["listed"]) != fmt.Sprint(actions) {
		t.Fatalf("panel HOLD_SUPERSEDING_ACTIONS = %v, want types.HoldSupersedingActions %v", got["listed"], actions)
	}
	for k, v := range map[string]any{"superseded": nil, "heldAgain": "b", "kept": "a", "reportEnded": nil} {
		list, _ := got[k].([]any)
		n := len(actions)
		switch k {
		case "kept":
			n = 5
		case "reportEnded":
			n = 2
		}
		if len(list) != n {
			t.Fatalf("%s: %d results: %v", k, len(list), got[k])
		}
		for i, h := range list {
			if h != v {
				t.Fatalf("%s: case %d: hold %v, want %v", k, i, h, v)
			}
		}
	}
	if b, _ := got["binding"].(string); strings.Contains(b, "Waits") || strings.Contains(b, "after") {
		t.Fatalf("the withdrawn decision repeats the hold: %s", b)
	}
}

// The table reads the visible approval rounds. A recorded decision cannot
// change in that round, but the same incident may ask again in another.
func TestPanelTableOffersOnlyPendingRounds(t *testing.T) {
	var got struct {
		Rows  map[string]string
		Reads []string
		Next  string
	}
	panelScript(t, []string{"rowPending", "rememberDecision", "loadRowApprovals", "rowActions"}, `
const decidedRounds = new Map(), pendingRows = new Map(), renderIncidents = () => {};
const reads = [], rows = {}, cache = {incidents:[]}, openIncident = null;
let epoch = 2;
const make = id => ({id, state: id === "executing" ? "EXECUTING" : "AWAITING_APPROVAL", approval_epoch: 2});
const api = async path => {
  const id = path.split("/").pop();
  reads.push(id);
  if(id === "unavailable") throw new Error();
  const incident = make(id);
  incident.approval_epoch = id === "changed" ? 3 : epoch;
  if(incident.approval_epoch === 3) incident.resource_version = 1;
  return {incident, decision: ["approved","rejected","withdrawn"].includes(id) && incident.approval_epoch === 2 ? id : ""};
};
const actions = inc => rowActions(inc, false, !rowPending(inc));
(async () => {
  const cases = ["approved", "rejected", "withdrawn", "pending", "changed", "unavailable", "executing"].map(make);
  for(const inc of cases) observeIncident(Object.freeze(inc), true);
  await loadRowApprovals(cases);
  for(const inc of cases) rows[inc.id] = actions(inc);
  await loadRowApprovals([make("approved"), make("pending")]);
  epoch = 3;
  const next = {...make("approved"), approval_epoch: epoch, resource_version: 1};
  observeIncident(next, true);
  await loadRowApprovals([next]);
  rows["previous-round"] = actions(cases[0]);
  process.stdout.write(JSON.stringify({rows, reads, next:actions(next)}));
})();
`, nil, &got)
	for id, actions := range got.Rows {
		for _, verb := range []string{"Approve", "Reject"} {
			if strings.Contains(actions, ">"+verb+"</button>") != (id == "pending") {
				t.Errorf("%s: %s", id, actions)
			}
		}
		if !strings.Contains(actions, ">Resolve</button>") {
			t.Errorf("%s: missing Resolve in %s", id, actions)
		}
	}
	if !reflect.DeepEqual(got.Reads, []string{"approved", "rejected", "withdrawn", "pending", "changed", "unavailable", "pending", "approved"}) || !strings.Contains(got.Next, `data-round="3"`) {
		t.Fatalf("reads %v, next round %s", got.Reads, got.Next)
	}
}

func TestPanelDrawerDropsStaleApprovalActions(t *testing.T) {
	var got []string
	panelScript(t, []string{"clearDrawerDetails", "renderDrawer", "drawIncident", "rowPending", "rememberDecision", "loadRowApprovals"}, `
let openIncident = "fixture", drawerRequest = 0, drawerIncident = null;
const calls = [];
const api = () => new Promise((resolve, reject) => calls.push({resolve,reject}));
const elements = {};
const $ = key => elements[key] ??= {style:{}, innerHTML:"", set textContent(text){this.innerHTML=text}};
const actions = $("dActions");
actions.innerHTML = "Approve Reject";
$("dTl").innerHTML = "old timeline";
const row = {id:"fixture",state:"AWAITING_APPROVAL",approval_epoch:2};
const cache = {incidents:[row]}, decidedRounds = new Map(), pendingRows = new Map(), renderIncidents = () => {};
(async () => {
  const old = renderDrawer();
  const latest = renderDrawer();
  calls[1].reject(new Error("failed"));
  await latest;
  const results = [actions.innerHTML, $("dLoadError").innerHTML, $("dTl").innerHTML];
  calls[0].resolve({incident:{id:"fixture",state:"AWAITING_APPROVAL",approval_epoch:2}});
  await old;
  results.push(actions.innerHTML, $("dLoadError").innerHTML);
  actions.innerHTML = "Approve Reject";
  const pending = renderDrawer();
  decidedRounds.set("fixture", 2);
  calls[2].resolve({incident:{id:"fixture",state:"AWAITING_APPROVAL",approval_epoch:2}});
  await pending;
  results.push(actions.innerHTML);
  const closed = renderDrawer();
  openIncident = null;
  actions.innerHTML = "other";
  calls[3].reject(new Error("closed"));
  await closed;
  results.push(actions.innerHTML);
  openIncident = row.id;
  decidedRounds.clear();
  const table = loadRowApprovals([row]);
  const failed = renderDrawer();
  calls[5].reject(new Error("failed"));
  await failed;
  calls[4].resolve({incident:row});
  await table;
  results.push(String(rowPending(row)));
  pendingRows.set(row.id, {row, pending:true});
  const refresh = renderDrawer();
  calls[6].reject(new Error("offline"));
  await refresh;
  results.push(String(rowPending(row)));
  process.stdout.write(JSON.stringify(results));
})();
`, nil, &got)
	const message = "Could not load the details of this incident."
	if !reflect.DeepEqual(got, []string{"", message, "", "", message, "", "other", "false", "false"}) {
		t.Fatalf("stale actions after failed read, obsolete answer or close: %v", got)
	}
}

func TestPanelLateTableDecisionDisablesBothViews(t *testing.T) {
	var got []string
	panelScript(t, []string{"rowPending", "rememberDecision", "loadRowApprovals", "rowActions", "healthCheckControl"}, `
const earlier = {id:"fixture",state:"AWAITING_APPROVAL",approval_epoch:2};
const visible = {...earlier};
const cache = {incidents:[visible]}, decidedRounds = new Map(), pendingRows = new Map();
const openIncident = earlier.id, drawerIncident = visible, renderIncidents = () => {};
observeIncident(visible, true);
const actions = {innerHTML:rowActions(visible, true),querySelector:() => ({dataset:{round:"2"}})};
const $ = id => actions;
let finish;
const api = () => new Promise(resolve => {finish=resolve});
(async () => {
  const response = loadRowApprovals([earlier]);
  // Both a newer list object and the open drawer already showed the pending round.
  pendingRows.set(visible.id, {row:visible, pending:true});
  finish({incident:earlier, decision:"approved"});
  await response;
  process.stdout.write(JSON.stringify([actions.innerHTML, rowActions(visible, false, !rowPending(visible))]));
})();
`, nil, &got)
	if len(got) != 2 {
		t.Fatalf("actions %v", got)
	}
	for _, actions := range got {
		if strings.Contains(actions, "Approve") || strings.Contains(actions, "Reject") || !strings.Contains(actions, ">Resolve</button>") {
			t.Errorf("stale or missing actions after the decision arrived: %s", actions)
		}
	}
}

// The POST itself may be the last response the panel can read. Neither a
// failed refresh nor an earlier detail read may offer that round again.
func TestPanelRemembersVoteBeforeRefresh(t *testing.T) {
	var got []struct {
		Verb, Table, Drawer string
		Remembered, Stale   bool
		Posts, Refreshes    int
	}
	panelScript(t, []string{"decide", "tick", "rowActions", "rowPending", "rememberDecision", "healthCheckControl", "loadRowApprovals"}, `
const openIncident = "fixture", drawerIncident = null, actor = () => "tester", toast = () => {}, showDecision = () => {}, clearViewResults = () => {}, readingPlace = () => () => {};
let decisionPresses = 0;
const cache = {incidents:[]}, decidedRounds = new Map(), pendingRows = new Map(), decisionsOnTheWay = new Map();
let attention = {};
const impactSeen = {"fixture#2": {digest:"read",shown:true}};
const actions = {querySelector:() => ({dataset:{round:"2"}})};
const els = {dActions: actions}, $ = id => els[id] ??= {style:{}};
const location = {hash:"#/incidents"};
const statCard = () => "", renderOverview = () => {}, renderFleet = () => {};
let impactNotice = null, drawerTurn = 0, result, table, finish;
function renderIncidents(){
  const row = cache.incidents[0];
  table = row ? rowActions(row, false, !rowPending(row)) : "";
}
function refresh(){
  if(!result.refreshes++){
    result.drawer = actions.innerHTML;
    result.table = table;
  }
}
const renderDrawer = async () => refresh();
async function api(path, method){
  if(method === "POST"){
    result.posts++;
    if(result.verb === "already-decided") throw {status:409, approvalConflict:result.verb};
    return;
  }
  if(path.endsWith("/fixture")) return new Promise(resolve => {finish=resolve});
  refresh();
  throw new Error("offline");
}
(async () => {
  const results = [];
  for(const verb of ["approve", "reject", "already-decided"]){
    result = {verb,posts:0,refreshes:0};
    decidedRounds.clear();
    const row = {id:openIncident,state:"AWAITING_APPROVAL",approval_epoch:2,target:{node:"worker"}};
    const earlier = {...row};
    observeIncident(row, true);
    const read = loadRowApprovals([earlier]);
    cache.incidents = [row];
    pendingRows.set(row.id, {row, pending:true});
    actions.innerHTML = rowActions(row,true) + healthCheckControl(row);
    renderIncidents();
    const decision = verb === "approve" ? "approve" : "reject";
    const button = {dataset:{action:"decide",id:row.id,decision,round:"2"},getClientRects:() => [{}],closest:() => ({querySelectorAll:() => [button]})};
    await decide(row.id,decision,2,button);
    finish({incident:earlier});
    await read;
    result.remembered = decidedRounds.get(row.id) === 2;
    result.stale = rowPending(earlier) || rowPending(row);
    results.push(result);
  }
  process.stdout.write(JSON.stringify(results));
})();
`, nil, &got)
	if len(got) != 3 {
		t.Fatalf("vote cases %v", got)
	}
	for _, r := range got {
		if r.Posts != 1 || r.Refreshes == 0 || !r.Remembered || r.Stale {
			t.Errorf("decision before refresh: %+v", r)
		}
		for _, view := range []string{r.Table, r.Drawer} {
			if strings.Contains(view, "Approve") || strings.Contains(view, "Reject") || !strings.Contains(view, ">Resolve</button>") {
				t.Errorf("%s: wrong actions when the refresh started: %s", r.Verb, view)
			}
		}
		if !strings.Contains(r.Drawer, "Health check for this node") {
			t.Errorf("%s: lost the drawer's health check", r.Verb)
		}
	}
}

func TestPanelVoteRequiresPositiveRound(t *testing.T) {
	var got []string
	panelScript(t, []string{"rowActions", "decide"}, `
const row = {id:"fixture",state:"AWAITING_APPROVAL"};
const toast = () => {}, actor = () => "tester";
let posts = 0;
const api = async () => {posts++};
(async () => {
  await decide(row.id,"reject",0);
  process.stdout.write(JSON.stringify([String(posts),rowActions(row,true),rowActions({...row,approval_epoch:0},true)]));
})();
`, nil, &got)
	if len(got) != 3 || got[0] != "0" {
		t.Fatalf("unbound decision: %v", got)
	}
	for _, actions := range got[1:] {
		if strings.Contains(actions, "Approve") || strings.Contains(actions, "Reject") || !strings.Contains(actions, ">Resolve</button>") {
			t.Errorf("actions without a positive round: %s", actions)
		}
	}
}

// Each list refresh has fresh objects. The last confirmation belongs to the
// incident and round, and is usable during the next read of that same round.
func TestPanelPendingAcrossListRefreshes(t *testing.T) {
	var got map[string][]bool
	panelScript(t, []string{"tick", "renderIncidents", "incidentModeRows", "rowPending", "rememberDecision", "loadRowApprovals", "rowActions"}, `
const pendingRows = new Map(), decidedRounds = new Map();
let cache = {incidents:[]}, openIncident = null, next, help;
const FILTERS = [["all","All",()=>true]], filter = "all", location = {hash:"#/incidents"};
const renderOverview = () => {}, renderFleet = () => {}, playbookCell = () => "", statCard = () => "", rowPlace = () => () => {};
const els = {}, $ = id => els[id] ??= {style:{},classList:{
  toggle(_, hide){ if(id === "incHelp") help = !hide; },
  add(){ if(id === "incHelp") help = false; }
}};
const calls = [];
const api = path => {
  if(path.endsWith("/incidents")) return next ? [{...next}] : [];
  if(path.endsWith("/pause")) return {paused:false};
  if(path.endsWith("/nodes")) return [];
  return new Promise((resolve,reject) => calls.push({resolve,reject}));
};
const buttons = () => {
  const html = $("incRows").innerHTML;
  const approve = html.includes(">Approve<"), reject = html.includes(">Reject<");
  if(approve !== reject || approve !== help) throw new Error("buttons and help disagree");
  return approve;
};
const flush = () => new Promise(resolve => setImmediate(resolve));
(async () => {
  const results = {};
  for(const which of ["decision","failure","different","round","state","gone"]){
    const first = {id:which,state:"AWAITING_APPROVAL",approval_epoch:2,target:{node:"n"}};
    next = first;
    await tick();
    const out = results[which] = [buttons()];
    calls.shift().resolve({incident:first});
    await flush();
    out.push(buttons());
    await tick();
    out.push(buttons());
    await tick();
    out.push(buttons(),calls.length === 1);
    const read = calls.shift();
    if(which === "decision") read.resolve({incident:first,decision:"approved"});
    if(which === "failure") read.reject(new Error("offline"));
    if(which === "different") read.resolve({incident:{...first,approval_epoch:3}});
    if(["round","state","gone"].includes(which)){
      next = which === "gone" ? null : which === "round" ? {...first,resource_version:1,approval_epoch:3} : {...first,resource_version:1,state:"EXECUTING"};
      await tick();
      out.push(buttons());
      read.resolve({incident:first});
    }
    await flush();
    out.push(buttons());
    if(which === "round") {
      calls.pop().resolve({incident:next});
      await flush();
      out.push(buttons());
    }
    if(which === "state" || which === "gone"){
      next = first;
      await tick();
      out.push(buttons());
    }
    calls.length = 0;
  }
  process.stdout.write(JSON.stringify(results));
})();
`, nil, &got)
	for _, name := range []string{"decision", "failure", "different", "round", "state", "gone"} {
		want := []bool{false, true, true, true, true, false}
		switch name {
		case "round":
			want = append(want, false, true)
		case "state", "gone":
			want = append(want, false, false)
		}
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s: got %v, want %v", name, got[name], want)
		}
	}
}

func TestWithheldAssessmentInPanel(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(raw), "[\"Recovery eligibility\",")
	expr, _, end := strings.Cut(rest, "],\n    [\"Signals\"")
	if !found || !end {
		t.Fatal("cannot find the recovery eligibility value")
	}
	node := lookNode(t, "recovery eligibility is not rendered")
	script := "const show=d=>(" + expr + ");process.stdout.write(show({audit:[{details_withheld:true}]})+'\\n'+show({audit:[]}));"
	out, err := nodeCommand(t, node, "-e", script).CombinedOutput()
	if err != nil || string(out) != "<span class=\"dimmer\">unknown</span>\n<span class=\"dimmer\">unknown — no recorded assessment</span>" {
		t.Fatalf("recovery eligibility %q, err %v", out, err)
	}
}
