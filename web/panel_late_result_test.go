// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// panelConst is the line of the panel that declares the constant name. A
// test script runs in a function, so it sets it on globalThis instead.
func panelConst(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	start := strings.Index(page, "\nconst "+name+" = ")
	if start < 0 {
		t.Fatalf("panel has no const %s", name)
	}
	end := strings.Index(page[start+1:], "\n")
	return page[start+1 : start+1+end]
}

// A timed-out check whose agent reported after the deadline shows that
// result under its outcome, as the CLI prints it; the state stays timed_out
// and nothing else gets the line.
func TestPanelHealthCheckShowsALateResult(t *testing.T) {
	const tail = " (received 2026-09-05T12:00:01Z); the check itself stays timed_out</div>"
	late := func(state, outcome string) map[string]any {
		return map[string]any{"state": state, "outcome": outcome, "evidence_digest": "sha256:abc", "received_at": "2026-09-05T14:00:01.5+02:00"}
	}
	for _, tc := range []struct {
		name  string
		state string
		late  map[string]any
		want  string
	}{
		{"completed", "timed_out", late("completed", "diagnostic completed; the DCGM tests that ran passed"),
			`<div class="mt-2">Late result: completed — diagnostic completed; the DCGM tests that ran passed` + tail},
		{"failed", "timed_out", late("failed", "DCGM's memory test failed"),
			`<div class="mt-2">Late result: failed — DCGM&#39;s memory test failed` + tail},
		{"markup is escaped", "timed_out", late("failed", "<b>x</b> & y"),
			`<div class="mt-2">Late result: failed — &lt;b&gt;x&lt;/b&gt; &amp; y` + tail},
		{"outcome with a line break", "timed_out", late("failed", "a\nb"), `<div class="mt-2">Late result: failed` + tail},
		{"no outcome", "timed_out", late("failed", ""), `<div class="mt-2">Late result: failed` + tail},
		{"state with a line break", "timed_out", late("fail\ned", "x"), ""},
		{"no state", "timed_out", late(" ", "x"), ""},
		{"no late result", "timed_out", nil, ""},
		{"not timed out", "completed", late("completed", "x"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := map[string]any{"id": "hc-1", "state": tc.state}
			if tc.late != nil {
				run["late_result"] = tc.late
			}
			var got struct{ Line string }
			healthCheckForm(t, strings.Replace(panelConst(t, "esc"), "const esc", "globalThis.esc", 1)+"\nprocess.stdout.write(JSON.stringify({Line: healthLateResult("+mustJSON(t, run)+")}));",
				&got, "utcTime", "healthLateResult")
			if got.Line != tc.want {
				t.Errorf("got %q\nwant %q", got.Line, tc.want)
			}
			for _, banned := range []string{"healthy", "sha256:abc", "pill"} {
				if strings.Contains(got.Line, banned) {
					t.Errorf("line holds %q: %q", banned, got.Line)
				}
			}
		})
	}
}

// The Health checks table puts the line in the outcome cell, after the
// outcome.
func TestPanelHealthRowsCarryTheLateResult(t *testing.T) {
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `${esc(run.outcome||"queued")}${healthLateResult(run)}`) {
		t.Fatal("the Health checks row does not show healthLateResult after the outcome")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
