// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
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
	if !regexp.MustCompile(`\.concat\(successorRows\(d\), cloudSettlementRows\(d\)\)`).MatchString(page) {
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
