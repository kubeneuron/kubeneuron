// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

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
