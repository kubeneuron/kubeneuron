// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A time a person reads is RFC 3339 in UTC, to the second, whatever zone and
// precision the controller sent.
func TestHumanTimeIsUTCToTheSecond(t *testing.T) {
	kyiv := time.FixedZone("EET", 2*60*60)
	for _, tc := range []struct {
		in   time.Time
		want string
	}{
		{time.Date(2026, 11, 29, 5, 21, 48, 0, time.UTC), "2026-11-29T05:21:48Z"},
		{time.Date(2026, 11, 29, 5, 21, 48, 999999999, time.UTC), "2026-11-29T05:21:48Z"},
		{time.Date(2026, 11, 29, 7, 21, 48, 123456789, kyiv), "2026-11-29T05:21:48Z"},
		{time.Date(2026, 11, 29, 1, 0, 0, 0, kyiv), "2026-11-28T23:00:00Z"},
	} {
		if got := humanTime(tc.in); got != tc.want {
			t.Errorf("humanTime(%s) = %q, want %q", tc.in.Format(time.RFC3339Nano), got, tc.want)
		}
	}
}

func TestHumanTimeTextReformatsTimestampsOnly(t *testing.T) {
	for in, want := range map[string]string{
		"2026-11-29T05:21:48Z":                "2026-11-29T05:21:48Z",
		"2026-11-29T05:21:48.123456789Z":      "2026-11-29T05:21:48Z",
		"2026-11-29T07:21:48.5+02:00":         "2026-11-29T05:21:48Z",
		"—":                                   "—",
		"<nil>":                               "<nil>",
		"":                                    "",
		"2026-11-29 05:21:48":                 "2026-11-29 05:21:48",
		"2026-11-29T05:21:48.123456789 +0000": "2026-11-29T05:21:48.123456789 +0000",
	} {
		if got := humanTimeText(in); got != want {
			t.Errorf("humanTimeText(%q) = %q, want %q", in, got, want)
		}
	}
}

// incidents show gives every time in UTC to the second, whatever zone and
// precision the controller sent.
func TestIncidentShowGivesTimesInUTCToTheSecond(t *testing.T) {
	kyiv := time.FixedZone("EET", 2*60*60)
	at := func(second int) *time.Time {
		v := time.Date(2026, 11, 29, 7, 0, second, 123456789, kyiv)
		return &v
	}
	s := &types.SuccessorRecord{Node: "gpu-7", Outcome: types.SuccessorReplaced, ReadyAt: at(6), EndedAt: at(36), NoticeState: types.SuccessorNoticeSent, NoticeAt: at(7)}
	s.Operation, s.Pool = "inc-a0", "train"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"incident":              types.Incident{ID: "inc", State: types.StateResolved, OpenedAt: *at(1), Successor: s},
			"recovery_availability": types.RecoveryAvailability{Source: "policy", Status: "available", Reason: "ok", ObservedAt: *at(2)},
			"node_conditions":       types.NodeConditionSnapshot{ObservedAt: *at(3), Conditions: []types.NodeConditionObservation{{Type: "Ready", Status: "True"}}},
			"affected_jobs": []types.AffectedJob{{Namespace: "ml", Recovery: types.TrainingRecoverySnapshot{
				InfrastructureReadyAt: at(4), ProgressConfirmedAt: at(5)}}},
			"audit": []types.AuditEntry{{Time: *at(8), FromState: types.StateOpen, ToState: types.StateResolved, Actor: "controller", Action: "resolve"}},
		})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "inc")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"opened:    2026-11-29T05:00:01Z\n",
		"(assessed 2026-11-29T05:00:02Z)\n",
		"Node conditions observed 2026-11-29T05:00:03Z\n",
		"Infrastructure ready: 2026-11-29T05:00:04Z\n",
		"Training progress: confirmed at 2026-11-29T05:00:05Z\n",
		"two nodes ran for 30s from 2026-11-29T05:00:06Z\n",
		"notice:    sent 2026-11-29T05:00:07Z\n",
		"\n2026-11-29T05:00:08Z  ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("incidents show lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "+02:00") || strings.Contains(out, ".123") {
		t.Errorf("incidents show keeps the zone or the fraction of a second:\n%s", out)
	}
}
