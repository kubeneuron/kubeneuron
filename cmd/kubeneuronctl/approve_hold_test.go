// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An approval of a round the controller holds names the hold that was read
// before the approval was sent. A round without a hold, and a read that shows
// none, leave the output as it was, and no read stops the approval.
func TestApproveNamesTheHoldReadBeforeIt(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 9, 10, minute, 0, 0, time.UTC) }
	hold := &types.AuditEntry{Time: at(2), Action: "recovery-held", Result: "waiting for the agent",
		FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval}
	detail := func(change func(*httpapi.IncidentDetail)) string {
		d := &httpapi.IncidentDetail{
			Incident: &types.Incident{ID: "inc-1", State: types.StateAwaitingApproval, ApprovalEpoch: 2},
			Audit:    []*types.AuditEntry{hold},
		}
		if change != nil {
			change(d)
		}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	const recorded = "approve: inc-1\nApproval recorded. The controller will check the step again before it runs it.\n"
	const read, post = "GET /api/v1/incidents/inc-1", "POST /api/v1/incidents/inc-1/approve"
	for _, tc := range []struct {
		name, answer string
		code         int
		refused      bool
		out          string
	}{
		{name: "held round", answer: detail(nil),
			out: recorded + "waits:     waiting for the agent (recorded 2026-12-09T10:02:00Z, read before the approval was sent)\n"},
		{name: "no hold", answer: detail(func(d *httpapi.IncidentDetail) { d.Audit = nil }), out: recorded},
		{name: "decided round", answer: detail(func(d *httpapi.IncidentDetail) { d.Decision = string(types.ApprovalApproved) }), out: recorded},
		{name: "not in a round", answer: detail(func(d *httpapi.IncidentDetail) { d.Incident.State = types.StateEvaluating }), out: recorded},
		{name: "another incident", answer: detail(func(d *httpapi.IncidentDetail) { d.Incident.ID = "inc-2" }), out: recorded},
		{name: "read refused", code: http.StatusForbidden, answer: "no", out: recorded},
		{name: "read failed", code: http.StatusInternalServerError, answer: "lookup failed", out: recorded},
		{name: "read cut short", answer: "{", out: recorded},
		{name: "empty answer", answer: "{}", out: recorded},
		{name: "approval refused", answer: detail(nil), refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && tc.refused:
					http.Error(w, "the round has changed", http.StatusConflict)
				case r.Method == http.MethodPost:
					w.WriteHeader(http.StatusNoContent)
				default:
					if tc.code != 0 {
						w.WriteHeader(tc.code)
					}
					_, _ = w.Write([]byte(tc.answer))
				}
			})
			out, err := runRoot(t, "--server", server.URL, "--token", "test-token", "approve", "inc-1", "--actor", "alice")
			if (err != nil) != tc.refused || out != tc.out {
				t.Fatalf("output %q, error %v; want %q", out, err, tc.out)
			}
			if got := requests(); !slices.Equal(got, []string{read, post}) {
				t.Fatalf("requests %q", got)
			}
		})
	}
	t.Run("connection lost during the read", func(t *testing.T) {
		server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		out, err := runRoot(t, "--server", server.URL, "--token", "test-token", "approve", "inc-1", "--actor", "alice")
		if got := requests(); err != nil || out != recorded || len(got) == 0 || got[len(got)-1] != post {
			t.Fatalf("output %q, error %v, requests %q", out, err, requests())
		}
	})
	t.Run("reject reads nothing", func(t *testing.T) {
		server, requests := queryServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		out, err := runRoot(t, "--server", server.URL, "--token", "test-token", "reject", "inc-1", "--actor", "alice")
		if err != nil || strings.Contains(out, "waits:") || !slices.Equal(requests(), []string{"POST /api/v1/incidents/inc-1/reject"}) {
			t.Fatalf("output %q, error %v, requests %q", out, err, requests())
		}
	})
}
