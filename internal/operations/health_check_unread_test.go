// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A failed diagnostic whose result the agent could not read ends with P only
// when the node's report is fresh and says persistence mode is off; a stale
// report or one without the mode off gives U1 or U2 by the agent's reason.
// The completion's audit event carries the reading as a fixed token.
func TestUnreadHealthCheckOutcomeComesFromAFreshReport(t *testing.T) {
	for _, tt := range []struct {
		name    string
		reason  string
		mode    string
		age     time.Duration
		want    string
		reading string
	}{
		{"fresh report, mode off", "no-json", types.PersistenceModeDisabled, time.Minute, diagUnreadPersistenceOutcome([]int{0}), diagReadingPersistenceOff},
		{"fresh report, mode on", "no-json", types.PersistenceModeEnabled, time.Minute, diagUnreadNoJSONOutcome, "no-json"},
		{"stale report, mode off, no json", "no-json", types.PersistenceModeDisabled, time.Hour, diagUnreadNoJSONOutcome, "no-json"},
		{"stale report, mode off, empty", "empty", types.PersistenceModeDisabled, time.Hour, diagUnreadOutcome, "empty"},
		{"fresh report, mode off, a later reason", "later-reason", types.PersistenceModeDisabled, time.Minute, diagUnreadPersistenceOutcome([]int{0}), diagReadingPersistenceOff},
		{"stale report, a later reason", "later-reason", types.PersistenceModeDisabled, time.Hour, diagUnreadOutcome, "unreadable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mgr, st, now := newOperationManager(t)
			defer func() { _ = st.Close() }()
			ctx := context.Background()
			run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
				Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
			})
			if err != nil || run.State != "queued" {
				t.Fatalf("health run = %#v err=%v", run, err)
			}
			mgr.buildSnapshot = func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
				snapshot := operationSnapshot(now, request)
				snapshot.Report.ObservedAt = now.Add(-tt.age)
				snapshot.Report.Devices[0].Attributes = map[string]string{
					types.DeviceAttributeNVIDIAGPUIndex:        "0",
					types.DeviceAttributeNVIDIAPersistenceMode: tt.mode,
				}
				return snapshot, nil
			}
			claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
			if err != nil || claimed.Action.ID != run.ActionID {
				t.Fatalf("claim = %+v err=%v", claimed, err)
			}
			if err := st.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "", types.ActionResult{
				ActionID: claimed.Action.ID, Error: "dcgmi diag -r 1: exit status 226", Output: "Error: This feature is not supported",
				Diag: "v1;result=unread;reason=" + tt.reason,
			}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.ReconcileHealthChecks(ctx); err != nil {
				t.Fatal(err)
			}
			ended, err := mgr.GetHealthCheck(ctx, run.ID)
			if err != nil || ended.State != "failed" || ended.Outcome != tt.want {
				t.Fatalf("run = %q %q err=%v; want failed %q", ended.State, ended.Outcome, err, tt.want)
			}
			events := healthCheckAudit(t, st, run.ID, "complete")
			if len(events) != 1 || events[0].Params["diag_reading"] != tt.reading || len(events[0].Params) != 1 {
				t.Fatalf("complete audit = %+v; want diag_reading %q", events, tt.reading)
			}
		})
	}
}

// A completion without an unread reading records no diag_reading, as before.
func TestReadHealthCheckOutcomeRecordsNoReading(t *testing.T) {
	mgr, st, _ := newOperationManager(t)
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{
		Node: "gpu-a", Profile: HealthCheckQuick, Reason: "verify recovery", IdempotencyKey: "health-request",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "", types.ActionResult{
		ActionID: claimed.Action.ID, Error: "exit status 226", Diag: "v1;result=fail;failed=software:29",
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	if events := healthCheckAudit(t, st, run.ID, "complete"); len(events) != 1 || events[0].Params["diag_reading"] != "" {
		t.Fatalf("complete audit = %+v; want no diag_reading", events)
	}
}

func TestQuickRecordsTheNumberOfRunsAndTheQualifiedOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, diag, state, outcome, reading string
		runs                                int
	}{
		{"agent without a result header, pass", "", "completed", "diagnostic ended without an error, but KubeNeuron has no passing reading of its result. This outcome does not say that any DCGM test passed. No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID", "", 0},
		{"agent without a result header, failure", "", "failed", "diagnostic action failed and KubeNeuron has no reading of its result. This outcome does not say that the GPU is faulty. To learn more, look for this health check's ID in the log of the agent Pod on the node and in the agent's action journal on the node, /var/lib/kube-neuron/actions.jsonl; no KubeNeuron command shows either", "", 0},
		{"earlier agent", "v1;result=pass", "completed", diagPassedOutcome, "", 0},
		{"earlier agent software failure", "v1;result=fail;failed=software:29", "failed", diagPersistenceOutcome, "", 0},
		{"stock pass", "v1;result=pass;runs=1", "completed", diagPassedOutcome, "", 1},
		{"excluded", "v1;result=pass;runs=2", "completed", diagPersistenceExcludedOutcome, "persistence-mode-excluded", 2},
		{"retry rejected", "v1;result=fail;failed=software:29;runs=2", "failed", diagPersistenceOutcome, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, st, _ := newOperationManager(t)
			defer func() { _ = st.Close() }()
			ctx := context.Background()
			run, _, err := mgr.CreateHealthCheck(ctx, "alice", HealthCheckRequest{Node: "gpu-a", Profile: HealthCheckQuick, Reason: "test", IdempotencyKey: "request"})
			if err != nil {
				t.Fatal(err)
			}
			act, err := st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
			if err != nil || act.Action.Params[types.QuickPersistenceRetryParam] != "true" {
				t.Fatalf("claim: %+v, %v", act, err)
			}
			if err := st.CompleteClaimedAction(ctx, act.Action.ID, act.LeaseToken, "", types.ActionResult{ActionID: act.Action.ID, OK: tc.state == "completed", Diag: tc.diag, Output: "private test evidence"}); err != nil {
				t.Fatal(err)
			}
			if err := mgr.ReconcileHealthChecks(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := mgr.GetHealthCheck(ctx, run.ID)
			if err != nil || got.State != tc.state || got.Outcome != tc.outcome || got.DiagReading != tc.reading || got.DiagRuns != tc.runs {
				t.Fatalf("run %+v, err %v", got, err)
			}
			if tc.runs == 0 {
				data, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"diag_runs", "diag_reading"} {
					if _, exists := fields[key]; exists {
						t.Errorf("unexpected %s in record from earlier agent", key)
					}
				}
			}
			ev := healthCheckAudit(t, st, run.ID, "complete")
			wantCount := ""
			if tc.runs != 0 {
				wantCount = strconv.Itoa(tc.runs)
			}
			if len(ev) != 1 || ev[0].Params["diag_reading"] != tc.reading || ev[0].Params["diag_runs"] != wantCount {
				t.Fatal(ev)
			}
		})
	}
}

func TestUnknownFailedTest(t *testing.T) {
	for _, reason := range []string{"empty", "no-json", "unreadable"} {
		for _, off := range [][]int{nil, {0}} {
			result := &types.ActionResult{Diag: "v1;result=unread;reason=" + reason, Output: "Warning: private"}
			state, outcome, _, _ := diagnosticActionResultSummary(result, func() []int { return off })
			if state != "failed" || !strings.Contains(outcome, "KubeNeuron could not identify the failed test.") || strings.Contains(outcome, "private") {
				t.Errorf("%s %v: %s", reason, off, outcome)
			}
		}
	}
	result := &types.ActionResult{Diag: "v1;result=fail;failed=software;runs=1", Output: "Warning: private"}
	state, outcome, _, reading := diagnosticActionResultSummary(result, func() []int { return nil })
	if state != "failed" || outcome != "DCGM's software test failed" || reading != "" {
		t.Errorf("unexpected attribution for a failure without a code: %s %s %s", state, outcome, reading)
	}
}

func TestSoftwareFailureKeepsFreshPersistenceHint(t *testing.T) {
	for _, tc := range []struct {
		reading  string
		wantHint bool
	}{
		{"software;runs=1", true},
		{"software", true},
		{"memory", false},
		{"memory,software", false},
		{"software:3", false},
		{"software;unnamed=1", false},
	} {
		result := &types.ActionResult{Diag: "v1;result=fail;failed=" + tc.reading}
		state, outcome, _, reading := diagnosticActionResultSummary(result, func() []int { return []int{0, 2} })
		if state != "failed" || reading != "" || strings.Contains(outcome, "persistence mode off on GPUs 0, 2") != tc.wantHint ||
			(tc.wantHint && (!strings.HasPrefix(outcome, "DCGM's software test failed.") || !strings.Contains(outcome, "This does not establish the cause of the failure."))) {
			t.Errorf("%s: %s %s %s", tc.reading, state, outcome, reading)
		}
	}
}
