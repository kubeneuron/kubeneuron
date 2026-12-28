// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestCloudStartEvidence(t *testing.T) {
	const replace = "platform.replace_node"
	for _, wire := range []string{replace, "platform.recycle_node"} {
		start := stepRow(&types.AuditEntry{Action: "swap", Result: auditStepStartResult(wire)})
		outcome := stepRow(&types.AuditEntry{Action: "swap", Result: auditStepOutcomeResult(wire, true, true)})
		dry := *start
		dry.DryRun = true
		live := *outcome
		live.Result = auditStepOutcomeResult(wire, false, true)
		if wire == replace {
			wrongFlag := live
			wrongFlag.DryRun = true
			if !successfulReplacement(&wrongFlag) || successfulReplacement(outcome) {
				t.Fatal("replacement evidence must follow the outcome, even when the opening flag disagrees")
			}
		}
		unknown := *outcome
		unknown.Result = auditStepOutcomeResult(wire, false, false)
		withID, mismatched := *start, *outcome
		withID.Params = map[string]string{"action_id": "one"}
		mismatched.Params = map[string]string{"action_id": "two"}
		other := *outcome
		other.Action = "other"
		different := *outcome
		different.Result = auditStepOutcomeResult("platform.cordon", true, true)
		left := &types.AuditEntry{FromState: types.StateExecuting, ToState: types.StateEvaluating}
		for _, tc := range []struct {
			name string
			rows []*types.AuditEntry
			want bool
		}{
			{"simulated", []*types.AuditEntry{start, outcome}, false},
			{"interrupted rehearsal", []*types.AuditEntry{&dry}, false},
			{"live despite flag", []*types.AuditEntry{&dry, &live}, true},
			{"unknown despite flag", []*types.AuditEntry{&dry, &unknown}, true},
			{"unmatched", []*types.AuditEntry{start}, true},
			{"live", []*types.AuditEntry{start, &live}, true},
			{"unknown", []*types.AuditEntry{start, &unknown}, true},
			{"other attempt", []*types.AuditEntry{&withID, &mismatched}, true},
			{"other name", []*types.AuditEntry{start, &other}, true},
			{"other action", []*types.AuditEntry{start, &different}, true},
			{"after restart", []*types.AuditEntry{start, left, start, outcome}, true},
			{"after exit", []*types.AuditEntry{start, left, outcome}, true},
			{"person", []*types.AuditEntry{start, reasonRow("swap", outcome.Result)}, true},
		} {
			if cloudStepStarted(tc.rows) != tc.want || startedReplacement(tc.rows) != (wire == replace && tc.want) {
				t.Errorf("%s %s: unexpected cloud owner", wire, tc.name)
			}
		}
		prev := stepRow(&types.AuditEntry{Action: "first", Time: time.Unix(100, 0), Result: auditStepOutcomeResult(replace, false, true)})
		got := cloudReplacementFromTrail(&types.Incident{}, []*types.AuditEntry{prev, left, start, outcome})
		if got == nil || !got.since.Equal(prev.Time) {
			t.Errorf("simulated %s cleared the earlier replacement", wire)
		}
	}
}

func TestCloudStartAfterReload(t *testing.T) {
	c, st, _ := verifyingOn(t, time.Hour, nil)
	ctx := t.Context()
	inc := mustIncident(t, st, "verify")
	inc.Playbook = ""
	check := func(want bool) {
		t.Helper()
		hold, err := c.cloudRecoveryNeedsConfirmation(ctx, inc)
		if hold != want || err != nil || c.replaceStartedUnrecorded(ctx, inc) != want {
			t.Errorf("want both guards %t, got confirmation %t (%v), delete %t", want, hold, err, c.replaceStartedUnrecorded(ctx, inc))
		}
	}
	for i, result := range []string{auditStepStartResult("platform.replace_node"), auditStepOutcomeResult("platform.replace_node", true, true)} {
		if err := st.AppendAudit(ctx, stepRow(&types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), Action: "swap", Result: result})); err != nil {
			t.Fatal(err)
		}
		check(i == 0)
	}
	c.store = &trailCounter{Store: st, err: errors.New("unavailable")}
	if hold, err := c.cloudRecoveryNeedsConfirmation(ctx, inc); !hold || err == nil || !c.replaceStartedUnrecorded(ctx, inc) {
		t.Error("unread history cleared a guard")
	}
}

// The platform records instance, pool, device and boot evidence only on the
// live dispatch path. A simulation inside an incident opened live writes none.
func TestSimulatedCloudStepWritesNoMetadata(t *testing.T) {
	for _, wire := range []string{"platform.replace_node", "platform.recycle_node"} {
		t.Run(wire, func(t *testing.T) {
			p := &recyclePlatform{configured: true, nodeReady: true}
			c := recycleController(t, p)
			inc := storedRecycleIncident(t, c, &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()})
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.SafetyLimits = &safety.Limits{DryRun: true} })
			ctx := t.Context()
			result, err := c.executeStep(ctx, inc, &playbook.Step{Name: "swap", Action: wire})
			if err != nil || result == nil || !strings.HasPrefix(result.Output, types.DryRunPrefix) {
				t.Fatalf("expected simulated cloud step, got %+v, %v", result, err)
			}
			rows, err := c.store.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 || p.replaced != "" || p.recycled != "" {
				t.Fatalf("replaced %q, recycled %q, trail %s", p.replaced, p.recycled, dump(rows))
			}
		})
	}
}
