// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const impactDoc = `{"version":"impact-preview/v1","incident":"inc-1","round":2,"computed_at":"2026-11-05T10:00:00.123456789Z","digest":"sha256:cur",` +
	`"node":{"name":"gpu-a","topology":{"topology":"whole-device","device_actions":"eligible"}},"pending_step":"reboot",` +
	`"downstream_disruptions":["platform.drain"],"workloads":{"total":5,"gpu_holders":2,"namespaces":3,"eligible_for_checkpoint":2,` +
	`"ineligible":{"not-opted-in":2,"drain-excluded":1},"groups":[],"items":[]},"devices":{"attribution":"per-pod"},` +
	`"limits":{"items_truncated":false,"max_items":200},"warnings":["DeviceActionsRefused"],"unavailable":null}`

type impactRequest struct {
	method, path string
	body         map[string]any
}

func impactServer(t *testing.T, seen *[]impactRequest, servePreview bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := impactRequest{method: r.Method, path: r.URL.RequestURI()}
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &req.body)
			}
		}
		*seen = append(*seen, req)
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/incidents/inc-1/impact-preview"):
			if !servePreview {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(impactDoc))
		case r.URL.Path == "/api/v1/incidents/inc-1/approve", r.URL.Path == "/api/v1/incidents/inc-1/reject":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
}

func TestIncidentsImpactRendersTheSummaryAndJSON(t *testing.T) {
	var seen []impactRequest
	server := impactServer(t, &seen, true)
	defer server.Close()

	out, err := runCommand(t, server.URL, "incidents", "impact", "inc-1")
	if err != nil {
		t.Fatalf("incidents impact: %v", err)
	}
	if len(seen) != 1 || seen[0].method != http.MethodGet || seen[0].path != "/api/v1/incidents/inc-1/impact-preview" {
		t.Fatalf("requests = %+v, want one GET on the current round", seen)
	}
	if !regexp.MustCompile(`(?m)^COMPUTED AT +2026-11-05T10:00:00Z$`).MatchString(out) {
		t.Errorf("table does not give the computation time in UTC to the second:\n%s", out)
	}
	for _, want := range []string{"DIGEST", "sha256:cur", "TOPOLOGY", "whole-device / device actions eligible", "WORKLOADS", "5 total, 2 GPU holders, 3 namespaces", "CHECKPOINT", "2 eligible", "WARNINGS", "DeviceActionsRefused", "DOWNSTREAM", "platform.drain"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	seen = nil
	out, err = runCommand(t, server.URL, "incidents", "impact", "inc-1", "--round", "2", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if seen[0].path != "/api/v1/incidents/inc-1/impact-preview?round=2" {
		t.Fatalf("path = %q, want the round forwarded", seen[0].path)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["digest"] != "sha256:cur" {
		t.Fatalf("--json output is not the document: %v\n%s", err, out)
	}
	// The table gives the time to the second; --json keeps the controller's value.
	if doc["computed_at"] != "2026-11-05T10:00:00.123456789Z" {
		t.Fatalf("--json computed_at = %v, want the controller's value", doc["computed_at"])
	}
}

// A preview read that finds nothing says why and what to run next. The
// controller answers 404 for an incident it does not know and for a round
// without a preview alike, so the CLI reads the incident to tell them apart.
func TestIncidentsImpactSaysWhyThereIsNoPreview(t *testing.T) {
	parked := &types.Incident{ID: "inc-1", State: types.StateAwaitingApproval, ApprovalEpoch: 2}
	for _, tc := range []struct {
		name     string
		incident *types.Incident // nil: the controller has no such incident
		args     []string
		want     string
	}{
		{"no incident", nil, nil,
			"No incident inc-1. To list incidents, run: kubeneuronctl incidents"},
		{"never waited for approval", &types.Incident{ID: "inc-1", State: types.StateExecuting}, nil,
			"Incident inc-1 has not waited for approval, so it has no impact preview. A preview is computed when a step waits for approval. To see the incident, run: kubeneuronctl incidents show inc-1"},
		{"current round", parked, nil,
			"No impact preview is recorded for round 2 of incident inc-1: either the preview is turned off or the incident has no such round. To see its rounds, run: kubeneuronctl incidents show inc-1"},
		{"given round", parked, []string{"--round", "5"},
			"No impact preview is recorded for round 5 of incident inc-1: either the preview is turned off or the incident has no such round. To see its rounds, run: kubeneuronctl incidents show inc-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, r.URL.RequestURI())
				switch {
				case strings.HasSuffix(r.URL.Path, "/impact-preview"):
					http.Error(w, "no impact preview for this round", http.StatusNotFound)
				case r.URL.Path == "/api/v1/incidents/inc-1" && tc.incident != nil:
					_ = json.NewEncoder(w).Encode(map[string]any{"incident": tc.incident})
				default:
					http.Error(w, "incident not found", http.StatusNotFound)
				}
			}))
			defer server.Close()

			_, err := runCommand(t, server.URL, append([]string{"incidents", "impact", "inc-1"}, tc.args...)...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v\nwant    %s", err, tc.want)
			}
			if len(seen) != 2 || seen[1] != "/api/v1/incidents/inc-1" {
				t.Fatalf("requests = %q, want the preview, then the incident", seen)
			}

			// The commands reach the controller this invocation reached.
			_, err = runCommand(t, "http://localhost:8080", append([]string{"--server", server.URL, "incidents", "impact", "inc-1"}, tc.args...)...)
			want := strings.Replace(tc.want, "run: kubeneuronctl ", "run: kubeneuronctl --server "+server.URL+" ", 1)
			if err == nil || err.Error() != want {
				t.Fatalf("with --server: error = %v\nwant    %s", err, want)
			}
		})
	}
}

// A controller without the preview route answers 404 too; that is explained
// as an older controller, and no incident is read to guess at a reason.
func TestIncidentsImpactAgainstAControllerWithoutPreviews(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()

	_, err := runCommand(t, server.URL, "incidents", "impact", "inc-1")
	if err == nil || !strings.Contains(err.Error(), "it is from an older release") {
		t.Fatalf("error = %v, want the older-controller explanation", err)
	}
	if len(seen) != 1 {
		t.Fatalf("requests = %q, want only the preview read", seen)
	}
}

// withoutHoldRead drops the read of the incident's hold that comes right
// before every approve, and fails when it is not there.
func withoutHoldRead(t *testing.T, seen []impactRequest) []impactRequest {
	t.Helper()
	n := len(seen)
	if n < 2 || seen[n-2].method != http.MethodGet || seen[n-2].path != "/api/v1/incidents/inc-1" || seen[n-1].method != http.MethodPost {
		t.Fatalf("requests = %+v, want the read of the incident right before the approve", seen)
	}
	return append(append([]impactRequest(nil), seen[:n-2]...), seen[n-1])
}

// An approve pinned to a round never binds itself to whatever preview is
// current: without the digest the human read it prints the preview, names
// the exact bound command and stops, so a preview recomputed between the
// read and the click cannot be approved by a command that never saw it.
func TestApproveWithRoundNeverBindsToAPreviewItDidNotRead(t *testing.T) {
	var seen []impactRequest
	server := impactServer(t, &seen, true)
	defer server.Close()

	out, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
	if err == nil {
		t.Fatalf("approve without the digest must stop:\n%s", out)
	}
	if len(seen) != 1 || seen[0].method != http.MethodGet {
		t.Fatalf("requests = %+v, want the preview read and NO approve", seen)
	}
	if !strings.Contains(out, "sha256:cur") || !strings.Contains(err.Error(), "--impact-digest sha256:cur") {
		t.Fatalf("output should show the preview and the error the bound command:\n%s\n%v", out, err)
	}

	// An explicit digest is sent as given, without a read of the preview.
	seen = nil
	if _, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2", "--impact-digest", "sha256:mine"); err != nil {
		t.Fatal(err)
	}
	seen = withoutHoldRead(t, seen)
	if len(seen) != 1 || seen[0].body["impact_digest"] != "sha256:mine" {
		t.Fatalf("requests = %+v, want one approve carrying the given digest", seen)
	}

	// Without --round no preview is fetched and no digest is sent.
	seen = nil
	if _, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice"); err != nil {
		t.Fatal(err)
	}
	seen = withoutHoldRead(t, seen)
	if len(seen) != 1 {
		t.Fatalf("requests = %+v, want one unbound approve", seen)
	}
	if _, has := seen[0].body["impact_digest"]; has {
		t.Fatalf("approve body = %v, want no digest", seen[0].body)
	}

	// A reject never reads the preview.
	seen = nil
	if _, err := runCommand(t, server.URL, "reject", "inc-1", "--actor", "alice", "--round", "2"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].path != "/api/v1/incidents/inc-1/reject" {
		t.Fatalf("requests = %+v, want one reject", seen)
	}
}

func TestApproveAgainstAControllerWithoutPreviewsStaysUnbound(t *testing.T) {
	var seen []impactRequest
	server := impactServer(t, &seen, false)
	defer server.Close()
	if _, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2"); err != nil {
		t.Fatalf("approve must survive a 404 on the preview route: %v", err)
	}
	seen = withoutHoldRead(t, seen)
	if len(seen) != 2 || seen[1].body["park_epoch"] != float64(2) {
		t.Fatalf("requests = %+v", seen)
	}
	if _, has := seen[1].body["impact_digest"]; has {
		t.Fatalf("approve body = %v, want no digest", seen[1].body)
	}
}

// previewAnswerServer answers the preview read with answer and records
// every request, so a test can show that no approve followed. seen returns
// the requests so far; it locks, because a handler that closes the
// connection gives the client its error without a happens-before edge.
func previewAnswerServer(t *testing.T, answer http.HandlerFunc) (server *httptest.Server, seen func() []impactRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []impactRequest
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, impactRequest{method: r.Method, path: r.URL.RequestURI()})
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/v1/incidents/inc-1/impact-preview") {
			answer(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	return server, func() []impactRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]impactRequest(nil), requests...)
	}
}

func previewBody(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// An approve with --round and no digest that cannot read the round's preview
// is not sent: the command fails and says the preview could not be read.
func TestApproveStopsWhenThePreviewCannotBeRead(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"connection closed": func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		},
		"401":                    previewBody(http.StatusUnauthorized, "unauthorized"),
		"403":                    previewBody(http.StatusForbidden, "forbidden"),
		"429":                    previewBody(http.StatusTooManyRequests, "slow down"),
		"500":                    previewBody(http.StatusInternalServerError, "boom"),
		"502":                    previewBody(http.StatusBadGateway, "bad gateway"),
		"503 previews off":       previewBody(http.StatusServiceUnavailable, "impact previews are unavailable"),
		"504":                    previewBody(http.StatusGatewayTimeout, "upstream timed out"),
		"not JSON":               previewBody(http.StatusOK, "<html>proxy login</html>"),
		"truncated JSON":         previewBody(http.StatusOK, impactDoc[:40]),
		"JSON array":             previewBody(http.StatusOK, "[]"),
		"JSON null":              previewBody(http.StatusOK, "null"),
		"no digest, no reason":   previewBody(http.StatusOK, `{"version":"impact-preview/v1","unavailable":null}`),
		"unavailable not object": previewBody(http.StatusOK, `{"digest":"sha256:cur","unavailable":"yes"}`),
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			server, seen := previewAnswerServer(t, answer)
			out, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
			if err == nil || !strings.Contains(err.Error(), "could not read the impact preview of round 2 of inc-1, so the approval was not sent") {
				t.Fatalf("error = %v, want the preview-not-read refusal\noutput: %s", err, out)
			}
			if !strings.Contains(err.Error(), "kubeneuronctl incidents impact inc-1 --round 2") {
				t.Fatalf("error = %v, want the command that reads the preview", err)
			}
			for _, req := range seen() {
				if req.method != http.MethodGet {
					t.Fatalf("requests = %+v, want no approve sent", seen())
				}
			}
			if strings.Contains(out, "Approv") {
				t.Fatalf("output = %q, want nothing about an approval", out)
			}
		})
	}

	t.Run("controller unreachable", func(t *testing.T) {
		server, _ := previewAnswerServer(t, previewBody(http.StatusOK, impactDoc))
		server.Close()
		_, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
		if err == nil || !strings.Contains(err.Error(), "so the approval was not sent") {
			t.Fatalf("error = %v, want the preview-not-read refusal", err)
		}
	})
}

// The two answers that still let an approve go out without a digest, each
// said in one line: a controller without the preview route and a round
// without a computed preview.
func TestApproveGoesOutUnboundOnlyWhenThereIsNoPreview(t *testing.T) {
	unavailable := strings.Replace(impactDoc, `"unavailable":null`, `"unavailable":{"reason":"WorkloadListingTimeout","detail":"listing pods timed out"}`, 1)
	cases := []struct {
		name   string
		answer http.HandlerFunc
		line   string
	}{
		{"no preview route", http.NotFound, "Approving without an impact digest: this controller has no impact preview route.\n"},
		{"no preview for the round", previewBody(http.StatusNotFound, "no impact preview for this round"), "Approving without an impact digest: round 2 has no impact preview.\n"},
		{"preview not computed", previewBody(http.StatusOK, unavailable), "Approving without an impact digest: round 2 has no computed impact preview (WorkloadListingTimeout).\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, seen := previewAnswerServer(t, tc.answer)
			out, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
			if err != nil {
				t.Fatalf("approve: %v", err)
			}
			requests := withoutHoldRead(t, seen())
			if len(requests) != 2 || requests[1].method != http.MethodPost || requests[1].path != "/api/v1/incidents/inc-1/approve" {
				t.Fatalf("requests = %+v, want the preview read then the approve", requests)
			}
			if strings.Count(out, "without an impact digest") != 1 || !strings.HasPrefix(out, tc.line) {
				t.Fatalf("output = %q, want it to start with %q once", out, tc.line)
			}
		})
	}
}

// The command the stop prints is the one that approves: run as printed, it
// sends the digest of the preview that was shown.
func TestApproveAsPrintedBindsTheDigestThatWasShown(t *testing.T) {
	var seen []impactRequest
	server := impactServer(t, &seen, true)
	defer server.Close()

	_, err := runCommand(t, server.URL, "approve", "inc-1", "--actor", "alice", "--round", "2")
	if err == nil {
		t.Fatal("approve without the digest must stop")
	}
	_, printed, ok := strings.Cut(err.Error(), "\n  kubeneuronctl ")
	if !ok {
		t.Fatalf("error = %v, want the bound command", err)
	}
	seen = nil
	if _, err := runCommand(t, server.URL, append(strings.Fields(printed), "--actor", "alice")...); err != nil {
		t.Fatal(err)
	}
	seen = withoutHoldRead(t, seen)
	if len(seen) != 1 || seen[0].method != http.MethodPost || seen[0].body["impact_digest"] != "sha256:cur" || seen[0].body["park_epoch"] != float64(2) {
		t.Fatalf("requests = %+v, want one approve bound to round 2 and sha256:cur", seen)
	}
}

// The reject flag says what a digest does on a rejection, not the approve
// stop.
func TestRejectImpactDigestHelpDescribesReject(t *testing.T) {
	reject := cmdReject().Flags().Lookup("impact-digest")
	approve := cmdApprove().Flags().Lookup("impact-digest")
	if reject == nil || approve == nil {
		t.Fatal("approve and reject both take --impact-digest")
	}
	if strings.Contains(reject.Usage, "approve") || !strings.Contains(reject.Usage, "rejection") {
		t.Fatalf("reject --impact-digest help = %q, want it to describe a rejection", reject.Usage)
	}
	if !strings.Contains(approve.Usage, "cannot be read") {
		t.Fatalf("approve --impact-digest help = %q, want the stop on an unreadable preview", approve.Usage)
	}
}

func impactItem(i int, eligible bool) map[string]any {
	cp := map[string]any{"opted_in": eligible, "eligible": eligible}
	if eligible {
		cp["effective_wait"], cp["group"] = "5m0s", "team/run-1"
	} else {
		cp["ineligibility"] = "no-disruption"
	}
	return map[string]any{"namespace": "ml", "name": fmt.Sprintf("train-%02d", i), "kind": "Pod", "uses_gpu": eligible, "checkpoint": cp}
}

func renderImpact(t *testing.T, mutate func(doc map[string]any)) string {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(impactDoc), &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	// Through JSON, so numbers arrive as the client decodes them.
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	doc = nil
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	printImpactPreview(&out, doc)
	return out.String()
}

// The reasons read as the panel shows them, in a stable order, not as a Go
// map, and the groups name their on-node and total counts.
func TestImpactSummaryRendersReasonsAndGroupsReadably(t *testing.T) {
	out := renderImpact(t, func(doc map[string]any) {
		doc["workloads"].(map[string]any)["groups"] = []any{
			map[string]any{"namespace": "team", "name": "run-1", "members_on_node": 2, "members_total": 2, "members_total_known": false, "cross_node_requested": true},
			map[string]any{"namespace": "team", "name": "run-2", "members_on_node": 1, "members_total": 4, "members_total_known": true},
		}
	})
	for _, want := range []string{
		"2 eligible; not eligible: drain-excluded 1, not-opted-in 2",
		"team/run-1 (2 on node, total unknown, cross-node requested), team/run-2 (1 on node, total 4)",
		"WORKLOADS ON THE NODE  not listed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "map[") {
		t.Errorf("output renders a Go map:\n%s", out)
	}
	empty := renderImpact(t, func(doc map[string]any) {
		doc["workloads"].(map[string]any)["total"] = 0
		doc["workloads"].(map[string]any)["groups"] = []any{map[string]any{"name": "g"}}
	})
	if !strings.Contains(empty, "WORKLOADS ON THE NODE  none") || !strings.Contains(empty, "—/g (— on node, total unknown)") {
		t.Errorf("no workloads, or a group with fields missing:\n%s", empty)
	}
	none := renderImpact(t, func(doc map[string]any) { doc["workloads"].(map[string]any)["ineligible"] = map[string]any{} })
	if !strings.Contains(none, "2 eligible; not eligible: —") {
		t.Errorf("no reasons:\n%s", none)
	}
}

// The workloads are listed by namespace/name, up to as many as the panel
// shows before "show all", and the rest are counted.
func TestImpactListsTheWorkloadsOnTheNode(t *testing.T) {
	out := renderImpact(t, func(doc map[string]any) {
		items := []any{impactItem(0, true)}
		for i := 1; i < 15; i++ {
			items = append(items, impactItem(i, false))
		}
		doc["workloads"].(map[string]any)["items"] = items
		doc["limits"] = map[string]any{"items_truncated": true, "max_items": 15}
	})
	for _, want := range []string{
		"WORKLOADS ON THE NODE\n",
		"ml/train-00  Pod  GPU  eligible for a checkpoint request 5m0s (group team/run-1)",
		"ml/train-01  Pod       no-disruption",
		"ml/train-11",
		"… and 3 more; --json lists them\n",
		"The controller listed the first 15 workloads only.",
		"DIGEST        sha256:cur",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ml/train-12") {
		t.Errorf("listed more than the panel shows:\n%s", out)
	}
}

func TestImpactListWithoutTruncationSaysJSONListsAll(t *testing.T) {
	out := renderImpact(t, func(doc map[string]any) {
		var items []any
		for i := range 13 {
			items = append(items, impactItem(i, false))
		}
		doc["workloads"].(map[string]any)["items"] = items
	})
	if !strings.Contains(out, "… and 1 more; --json lists them all") || strings.Contains(out, "listed the first") {
		t.Errorf("output:\n%s", out)
	}
}
