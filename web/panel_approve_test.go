// SPDX-License-Identifier: Apache-2.0

package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type approveRequest struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Body   map[string]any `json:"body"`
}

type approveStep struct {
	Step   string `json:"step"`
	Open   bool   `json:"open"`
	Impact string `json:"impact"`
	Notice string `json:"notice"`
	// Decisions counts the approves and rejects sent up to this step.
	Decisions int `json:"decisions"`
}

type approveRun struct {
	Fatal    string           `json:"fatal"`
	Requests []approveRequest `json:"requests"`
	Toasts   []string         `json:"toasts"`
	Steps    []approveStep    `json:"steps"`
}

// decisions are the approve and reject requests of a run.
func (r approveRun) decisions(t *testing.T) []approveRequest {
	t.Helper()
	var out []approveRequest
	for _, q := range r.Requests {
		if q.Method == "POST" && (strings.HasSuffix(q.Path, "/approve") || strings.HasSuffix(q.Path, "/reject")) {
			if q.Body["actor"] != "alice" {
				t.Fatalf("%s sent as %v, want the signed-in alice", q.Path, q.Body["actor"])
			}
			out = append(out, q)
		}
	}
	return out
}

// previewReads counts the reads of the impact preview.
func (r approveRun) previewReads() int {
	n := 0
	for _, q := range r.Requests {
		if q.Method == "GET" && strings.Contains(q.Path, "/impact-preview") {
			n++
		}
	}
	return n
}

type previewAnswer struct {
	Status  int    `json:"status,omitempty"`
	Body    string `json:"body,omitempty"`
	Network bool   `json:"network,omitempty"`
}

const currentPreview = `{"schema":"impact-preview/v1","digest":"sha256:cur","node":{"name":"node-a"},"workloads":{"total":1},"unavailable":null}`

// runApprove runs the panel under node through the steps while the preview
// route answers with previews in turn.
func runApprove(t *testing.T, previews []previewAnswer, steps ...string) approveRun {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the panel is not run")
	}
	raw, err := os.ReadFile("dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	script := regexp.MustCompile(`(?s)<script>\n(.*?)</script>`).FindStringSubmatch(string(raw))
	if script == nil {
		t.Fatal("panel has no inline script")
	}
	scenario, err := json.Marshal(map[string]any{"previews": previews, "steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "scenario.json")
	if err := os.WriteFile(file, scenario, 0o600); err != nil {
		t.Fatal(err)
	}
	harness, err := filepath.Abs("testdata/panel_approve.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, harness, script[1], file).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got approveRun
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %.400s", err, out)
	}
	if got.Fatal != "" {
		t.Fatalf("harness: %s", got.Fatal)
	}
	return got
}

// An approve whose impact preview cannot be read is not sent, from the list
// row or from the drawer: the drawer says the preview could not be read and
// offers a retry, and the approve that follows a good read binds its digest.
func TestPanelApprovalIsNotSentWhenThePreviewCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer previewAnswer
	}{
		{"controller unreachable", previewAnswer{Network: true}},
		{"403", previewAnswer{Status: 403, Body: "forbidden"}},
		{"429", previewAnswer{Status: 429, Body: "too many requests"}},
		{"500", previewAnswer{Status: 500, Body: "internal error"}},
		{"502", previewAnswer{Status: 502, Body: "bad gateway"}},
		{"503", previewAnswer{Status: 503, Body: "impact previews are unavailable"}},
		{"504", previewAnswer{Status: 504, Body: "gateway timeout"}},
		{"not JSON", previewAnswer{Status: 200, Body: "<html>proxy</html>"}},
		{"truncated JSON", previewAnswer{Status: 200, Body: `{"digest":"sha256:cur"`}},
		{"array", previewAnswer{Status: 200, Body: `[]`}},
		{"null", previewAnswer{Status: 200, Body: `null`}},
		{"no digest and no reason", previewAnswer{Status: 200, Body: `{"schema":"impact-preview/v1","unavailable":null}`}},
		{"digest not a string", previewAnswer{Status: 200, Body: `{"digest":7,"unavailable":null}`}},
		{"unavailable not an object", previewAnswer{Status: 200, Body: `{"digest":"sha256:cur","unavailable":"yes"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, from := range [][]string{{"approve"}, {"open", "approve"}} {
				steps := append(append([]string{}, from...), "retry", "approve")
				// One failed read per step before the retry, then a good one.
				previews := []previewAnswer{}
				for range from {
					previews = append(previews, tc.answer)
				}
				got := runApprove(t, append(previews, previewAnswer{Status: 200, Body: currentPreview}), steps...)
				failed := got.Steps[len(from)-1]
				if failed.Decisions != 0 {
					t.Fatalf("%v: a decision went out after the failed read: %+v", from, got.decisions(t))
				}
				if !failed.Open || !strings.Contains(failed.Impact, "could not be read") || !strings.Contains(failed.Impact, `data-action="retry-impact"`) {
					t.Fatalf("%v: drawer after the failed read = %+v", from, failed)
				}
				if !strings.Contains(failed.Notice, "approve not sent") || !strings.Contains(failed.Notice, "could not be read") {
					t.Fatalf("%v: notice after the failed read = %q", from, failed.Notice)
				}
				decisions := got.decisions(t)
				if len(decisions) != 1 {
					t.Fatalf("%v: decisions sent = %+v, want only the one after the retry", from, decisions)
				}
				if d := decisions[0]; !strings.HasSuffix(d.Path, "/approve") || d.Body["impact_digest"] != "sha256:cur" || d.Body["park_epoch"] != 2.0 {
					t.Fatalf("%v: approve after the retry = %+v, want bound to sha256:cur in round 2", from, d)
				}
				read := got.Steps[len(steps)-2]
				if !strings.Contains(read.Impact, "sha256:cur") {
					t.Fatalf("%v: drawer after the retry does not show the preview: %q", from, read.Impact)
				}
				if strings.Contains(read.Notice, "could not be read") || !strings.Contains(read.Notice, "Read the impact preview of round 2") {
					t.Fatalf("%v: notice after the good retry = %q", from, read.Notice)
				}
			}
		})
	}
}

// The drawer's notice follows the retry: a retry that fails again keeps the
// failed form, a good one asks to read the preview, and one that finds no
// preview for the round clears the notice.
func TestPanelRetryUpdatesTheNotice(t *testing.T) {
	failed := previewAnswer{Status: 500, Body: "internal error"}
	got := runApprove(t, []previewAnswer{failed, failed, {Status: 200, Body: currentPreview}}, "approve", "retry", "retry")
	if again := got.Steps[1]; !strings.Contains(again.Notice, "could not be read") || !strings.Contains(again.Impact, `data-action="retry-impact"`) {
		t.Fatalf("after a failed retry = %+v, want the failed notice and Retry", again)
	}
	if read := got.Steps[2]; strings.Contains(read.Notice, "could not be read") || !strings.Contains(read.Notice, "Read the impact preview of round 2") {
		t.Fatalf("notice after the good retry = %q", read.Notice)
	}
	if d := got.decisions(t); len(d) != 0 {
		t.Fatalf("decisions = %+v, want none", d)
	}

	none := previewAnswer{Status: 200, Body: `{"schema":"impact-preview/v1","digest":"","unavailable":{"reason":"WorkloadListingTimeout","detail":"x"}}`}
	got = runApprove(t, []previewAnswer{failed, none}, "approve", "retry")
	if read := got.Steps[1]; read.Notice != "" {
		t.Fatalf("notice after a retry that found no preview = %q, want none", read.Notice)
	}
}

// An approve from the list row for a round whose preview the drawer has not
// shown sends nothing: the drawer opens on the preview, and the approve that
// follows binds its digest.
func TestPanelApprovalFromTheListShowsThePreviewFirst(t *testing.T) {
	got := runApprove(t, []previewAnswer{{Status: 200, Body: currentPreview}}, "approve", "approve")
	first := got.Steps[0]
	if first.Decisions != 0 {
		t.Fatalf("the row's Approve went out before the preview was shown: %+v", got.decisions(t))
	}
	if !first.Open || !strings.Contains(first.Impact, "sha256:cur") || !strings.Contains(first.Notice, "approve not sent") || !strings.Contains(first.Notice, "Read the impact preview of round 2") {
		t.Fatalf("after the row's Approve = %+v, want the drawer on the preview with a notice", first)
	}
	decisions := got.decisions(t)
	if len(decisions) != 1 || decisions[0].Body["impact_digest"] != "sha256:cur" {
		t.Fatalf("decisions = %+v, want one approve bound to sha256:cur", decisions)
	}
	if got.previewReads() != 1 {
		t.Fatalf("preview read %d times, want once", got.previewReads())
	}
	if last := got.Steps[1]; strings.Contains(last.Notice, "not sent") {
		t.Fatalf("notice after the approve went out = %q", last.Notice)
	}

	// A preview the drawer showed binds the approve from the row too.
	got = runApprove(t, []previewAnswer{{Status: 200, Body: currentPreview}}, "open", "close", "approve")
	if decisions := got.decisions(t); len(decisions) != 1 || decisions[0].Body["impact_digest"] != "sha256:cur" {
		t.Fatalf("decisions = %+v, want one approve bound to sha256:cur", decisions)
	}
}

// An approve goes out without a digest only when the round has no preview,
// and the panel says so.
func TestPanelApprovalGoesOutUnboundOnlyWhenThereIsNoPreview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer previewAnswer
		toast  string
	}{
		{"404", previewAnswer{Status: 404, Body: "no impact preview for this round"}, "without an impact digest: the controller has no impact preview for round 2"},
		{"unavailable", previewAnswer{Status: 200, Body: `{"schema":"impact-preview/v1","digest":"","unavailable":{"reason":"WorkloadListingTimeout","detail":"x"}}`},
			"without an impact digest: round 2 has no computed impact preview (WorkloadListingTimeout)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, from := range [][]string{{"approve"}, {"open", "approve"}} {
				got := runApprove(t, []previewAnswer{tc.answer}, from...)
				decisions := got.decisions(t)
				if len(decisions) != 1 || !strings.HasSuffix(decisions[0].Path, "/approve") {
					t.Fatalf("%v: decisions = %+v, want one approve", from, decisions)
				}
				if _, bound := decisions[0].Body["impact_digest"]; bound || decisions[0].Body["park_epoch"] != 2.0 {
					t.Fatalf("%v: approve = %+v, want round 2 and no digest", from, decisions[0])
				}
				if !strings.Contains(strings.Join(got.Toasts, "\n"), tc.toast) {
					t.Fatalf("%v: toasts = %q, want %q", from, got.Toasts, tc.toast)
				}
			}
		})
	}
}

// A reject never waits for the preview: it is sent at once and reads nothing.
func TestPanelRejectIsNotHeldBackByThePreview(t *testing.T) {
	got := runApprove(t, []previewAnswer{{Status: 503, Body: "impact previews are unavailable"}}, "reject")
	if decisions := got.decisions(t); len(decisions) != 1 || !strings.HasSuffix(decisions[0].Path, "/reject") || decisions[0].Body["park_epoch"] != 2.0 {
		t.Fatalf("decisions = %+v, want one reject for round 2", decisions)
	}
	if got.previewReads() != 0 {
		t.Fatalf("a reject read the preview %d times", got.previewReads())
	}
}
