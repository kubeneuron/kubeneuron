// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// panelFunction returns the source of a top-level function of the panel.
func panelFunction(t *testing.T, page, name string) string {
	t.Helper()
	start := strings.Index(page, "\nfunction "+name+"(")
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
	if !regexp.MustCompile(`\.concat\(successorRows\(d\), cloudSettlementRows\(d\), replacementRows\(d\)\)`).MatchString(page) {
		t.Fatal("renderDrawer does not add the successor and settlement rows")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the rows are not rendered")
	}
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
	out, err := exec.Command(node, "-e", script, string(input)).Output()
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
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the rows are not rendered")
	}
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
	out, err := exec.Command(node, "-e", script, string(input)).Output()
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

// The drawer names the node that replaced the target with the API's text,
// escaped, and says a missing node was not found, as incidents show does.
func TestPanelShowsTheReplacementAndAMissingNode(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the rows are not rendered")
	}
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "replacementRows") + "\n" + panelFunction(t, page, "nodeConditionsSummary") + `
process.stdout.write(JSON.stringify({
  replaced: replacementRows({replacement: "node <b>n9 (uid uid-n9), named by the cloud operation"}),
  none: replacementRows({}),
  missing: nodeConditionsSummary({node_conditions_unavailable: "NodeNotFound"}),
}));
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Replaced, None [][2]string
		Missing        string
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
	if got.Missing != "node not found in the cluster" {
		t.Fatalf("missing node: %q", got.Missing)
	}
}

// A round the controller holds no preview for reads as kubeneuronctl says it:
// previews are off. Any other failure to read the preview stays "none".
func TestPanelSaysTheImpactPreviewIsOff(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, `off: e.status === 404`) {
		t.Fatal("the drawer does not treat a 404 from the preview route as previews off")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the preview text is not rendered")
	}
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "renderImpact") + `
const inc = {approval_epoch: 2};
process.stdout.write(JSON.stringify({off: renderImpact(null, inc, true), none: renderImpact(null, inc, false)}));
`
	out, err := exec.Command(node, "-e", script).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct{ Off, None string }
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(got.Off, ">"+types.ImpactPreviewOff+"<") {
		t.Fatalf("previews off: %s", got.Off)
	}
	if strings.Contains(got.None, types.ImpactPreviewOff) || !strings.Contains(got.None, "no impact preview for round 2") {
		t.Fatalf("preview not read: %s", got.None)
	}
}

// panelScript runs script with node after the panel's esc and ACTIVE and the
// named top-level functions, passes input as JSON in process.argv[1], and
// decodes what the script writes into out.
func panelScript(t *testing.T, functions []string, script string, input, out any) {
	t.Helper()
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the panel functions are not run")
	}
	source := []string{}
	for _, decl := range []string{`(?m)^const esc = .*$`, `(?m)^const ACTIVE = .*$`} {
		line := regexp.MustCompile(decl).FindString(page)
		if line == "" {
			t.Fatalf("panel has no %s", decl)
		}
		source = append(source, line)
	}
	for _, name := range functions {
		source = append(source, panelFunction(t, page, name))
	}
	arg, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := exec.Command(node, "-e", strings.Join(source, "\n")+"\n"+script, string(arg)).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	if err := json.Unmarshal(result, out); err != nil {
		t.Fatalf("%v: %s", err, result)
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
		"executing":    {"EXECUTING", []entry{{"OPEN", "EVALUATING", "evaluate", ""}, {"EVALUATING", "EXECUTING", "drain", ""}, {"EXECUTING", "EVALUATING", "drain", "hold"}, {"EVALUATING", "EXECUTING", "reboot", ""}}},
		"retried":      {"EXECUTING", []entry{{"EVALUATING", "EXECUTING", "drain", ""}, {"EXECUTING", "EVALUATING", "drain", ""}, {"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "EVALUATING", "reboot", ""}, {"EVALUATING", "EXECUTING", "drain", ""}}},
		"verifying":    {"VERIFYING", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "VERIFYING", "reboot", ""}}},
		"resolved":     {"RESOLVED", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "VERIFYING", "reboot", ""}, {"VERIFYING", "RESOLVED", "verify", "GPU healthy again"}}},
		"manual":       {"RESOLVED", []entry{{"OPEN", "NEEDS_HUMAN", "escalate", "no playbook"}, {"NEEDS_HUMAN", "RESOLVED", "manual-resolve", ""}}},
		"open":         {"OPEN", []entry{{"", "OPEN", "open", ""}}},
		"escaped":      {"EXECUTING", []entry{{"EVALUATING", "EXECUTING", "<b>x</b>", ""}}},
		"approval":     {"AWAITING_APPROVAL", []entry{{"EVALUATING", "EXECUTING", "cordon", ""}, {"EXECUTING", "EVALUATING", "cordon", ""}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", "step requires human approval"}}},
		"approved":     {"EXECUTING", []entry{{"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "EXECUTING", "reboot", ""}}},
		"rejected":     {"NEEDS_HUMAN", []entry{{"EVALUATING", "EXECUTING", "cordon", ""}, {"EXECUTING", "EVALUATING", "cordon", ""}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "NEEDS_HUMAN", "reject", "rejected"}}},
		"again":        {"AWAITING_APPROVAL", []entry{{"EVALUATING", "EXECUTING", "reboot", ""}, {"EXECUTING", "EVALUATING", "reboot", ""}, {"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}}},
		"expired":      {"EXPIRED", []entry{{"EVALUATING", "AWAITING_APPROVAL", "reboot", ""}, {"AWAITING_APPROVAL", "EXPIRED", "approval-ttl", "no decision in time"}}},
	}
	var got map[string]struct{ HTML, Closed string }
	panelScript(t, []string{"recoveryActionLabel", "playbookLadder"}, `
const cases = JSON.parse(process.argv[1]);
process.stdout.write(JSON.stringify(Object.fromEntries(Object.entries(cases).map(([k, c]) => [k, playbookLadder({state: c.state}, c.audit)]))));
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
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the lines are not rendered")
	}
	escLine := regexp.MustCompile(`(?m)^const esc = .*$`).FindString(page)
	script := escLine + "\n" + panelFunction(t, page, "removeFirstHeld") + `
process.stdout.write(JSON.stringify([
  removeFirstHeld([{id: "a"}, {id: "b", remove_first_held: "pool <b>gpu: 3 of 4 nodes — replacement of n1 is waiting for x (incident b)"}]),
  removeFirstHeld([{id: "a"}]),
]));
`
	out, err := exec.Command(node, "-e", script).Output()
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
	panelScript(t, []string{"explanation", "reasons", "decisionCell"}, pill+`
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
	panelScript(t, []string{"explanation", "reasons", "decisionCell", "evidenceAge", "noGPUsLine", "renderReadiness"}, pill+`
const [items, state] = JSON.parse(process.argv[1]);
const elements = {readyState: {value: state}};
const $ = id => elements[id] || (elements[id] = {});
const statCard = (n, label) => label + "=" + n + ";";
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
	if view.Stats != "eligible=0;observed only=0;blocked=0;unknown=1;" {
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
		`<div class="dim" style="margin-top:.4rem">no GPUs detected on this node: &lt;x&gt;</div></details>`; view.NoGPUs != want {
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
