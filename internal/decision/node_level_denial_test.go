// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Where the operator reports a permission missing for node-level actions, the
// agent runs without the host tooling mounts and may send no newer report. A
// diagnostic on a node that a profile selects is refused at once with the
// permission text, also while the report the agent sent before is fresh and
// still names a DCGM client. Readiness says the permission text there too:
// after the reset text while that report is fresh, in place of the advice on
// the agent log once it is stale. Without a denial, both are as before.
func TestADeniedNodeLevelPermissionExplainsReadinessAndRefusesADiagnostic(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	snapshot := func(class ActionClass, age time.Duration, denial string) Snapshot {
		s := resetlessSnapshot(now, Request{Class: class})
		s.Report.ObservedAt = now.Add(-age)
		s.NodeLevelDenial, s.HostToolingDisabled, s.DCGMIPathSet = denial, denial != "", true
		return s
	}
	fresh, stale := time.Minute, 9*time.Minute
	for _, denial := range []string{"OperatorPermissionRequired", "InstallationOptInRequired"} {
		permission := inventory.DiagnosticMessage(denial)
		for _, tc := range []struct {
			class   ActionClass
			age     time.Duration
			state   State
			reasons []ReasonCode
			actions []string
			summary string
		}{
			{ActionDiagnostic, fresh, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}, []string{"allow_node_level_actions"}, "Blocked: RuntimeNotReady — " + permission},
			{ActionDiagnostic, stale, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}, []string{"allow_node_level_actions"}, "Blocked: RuntimeNotReady — " + permission},
			{ActionObserve, fresh, StateObservedOnly, []ReasonCode{ReasonResetUnavailable}, []string{"replace_node_to_repair"}, "ObservedOnly: ResetUnavailable — " + resetText + ". " + permission},
			{ActionObserve, stale, StateUnknown, []ReasonCode{ReasonEvidenceStale}, []string{"allow_node_level_actions"}, "Unknown: EvidenceStale — " + permission},
		} {
			got := Evaluate(snapshot(tc.class, tc.age, denial))
			if permission == "" || got.State != tc.state || !reflect.DeepEqual(got.ReasonCodes, tc.reasons) ||
				!reflect.DeepEqual(got.RequiredActions, tc.actions) || got.HumanSummary != tc.summary || got.Permitted() {
				t.Errorf("%s, %s, %s old: %s %v %v %q", denial, tc.class, tc.age, got.State, got.ReasonCodes, got.RequiredActions, got.HumanSummary)
			}
		}

		// A stop and a node that no profile selects come first.
		s := snapshot(ActionDiagnostic, fresh, denial)
		s.HealthCheckStopReason = HealthCheckDryRun
		if got := Evaluate(s); !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{HealthCheckDryRun}) {
			t.Errorf("%s in DryRun: %v", denial, got.ReasonCodes)
		}
		s = snapshot(ActionDiagnostic, stale, denial)
		s.Profile, s.ProfileSelection = nil, ProfileSelectionNone
		if got := Evaluate(s); got.State != StateObservedOnly || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonProfileMismatch}) {
			t.Errorf("%s without a profile: %s %v", denial, got.State, got.ReasonCodes)
		}

		// An agent that sees no GPUs is told why.
		s = snapshot(ActionObserve, fresh, denial)
		s.Report, s.AcceleratorPresence = nil, AcceleratorPresenceUnseen
		if got := Evaluate(s); !strings.HasSuffix(got.Explanation, strings.TrimSuffix(permission, ".")) ||
			!reflect.DeepEqual(got.RequiredActions, []string{"check_agent_gpu_access"}) {
			t.Errorf("%s, GPUs unseen: %q %v", denial, got.Explanation, got.RequiredActions)
		}
	}

	// Without a denial: a diagnostic is eligible on the fresh report, and the
	// stale one asks for the agent log.
	if got := Evaluate(snapshot(ActionDiagnostic, fresh, "")); got.State != StateEligible {
		t.Errorf("no denial, diagnostic: %s %v", got.State, got.ReasonCodes)
	}
	got := Evaluate(snapshot(ActionObserve, stale, ""))
	if !strings.HasSuffix(got.Explanation, "Check the agent log on this node") || !reflect.DeepEqual(got.RequiredActions, []string{"refresh_evidence"}) {
		t.Errorf("no denial, stale: %q %v", got.Explanation, got.RequiredActions)
	}
	if got := Evaluate(snapshot(ActionObserve, fresh, "")); got.HumanSummary != "ObservedOnly: ResetUnavailable — "+resetText {
		t.Errorf("no denial, fresh: %q", got.HumanSummary)
	}
}

// Under a denied node-level permission, a fresh report that gives causes
// beyond the missing DCGM client still says them, after the permission, with
// both required actions; a report that lacks only the client says the
// permission alone. A diagnostic is refused for the permission alone.
func TestADeniedPermissionKeepsTheOtherCausesOfAReport(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, denial := range []string{"OperatorPermissionRequired", "InstallationOptInRequired"} {
		permission := inventory.DiagnosticMessage(denial)
		silent := resetlessSnapshot(now, Request{Class: ActionObserve})
		silent.Report.RuntimeVersion = ""
		silent.Report.ReadinessReasons = append(silent.Report.ReadinessReasons,
			types.ReasonPrefixDCGMVersionProbe+"no host engine", types.ReasonDCGMAttestationUnavailable)
		silent.NodeLevelDenial = denial
		got := Evaluate(silent)
		causes := runtimeCausesExplanation(silent)
		if !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonRuntimeNotReady}) || got.Explanation != permission+". "+causes ||
			!reflect.DeepEqual(got.RequiredActions, []string{"allow_node_level_actions", "check_node_runtime"}) {
			t.Errorf("%s, other causes: %v %q %v", denial, got.ReasonCodes, got.Explanation, got.RequiredActions)
		}

		diagnostic := silent
		diagnostic.Request = Request{Class: ActionDiagnostic}
		if got := Evaluate(diagnostic); got.Explanation != permission || !reflect.DeepEqual(got.RequiredActions, []string{"allow_node_level_actions"}) {
			t.Errorf("%s, diagnostic: %q %v", denial, got.Explanation, got.RequiredActions)
		}

		onlyClient := resetlessSnapshot(now, Request{Class: ActionObserve})
		noClient(&onlyClient)
		onlyClient.NodeLevelDenial = denial
		reasons := []ReasonCode{ReasonRuntimeNotReady}
		if got := explanation(StateBlocked, reasons, onlyClient); got != permission {
			t.Errorf("%s, only the client: %q", denial, got)
		}
		if got := requiredActions(reasons, onlyClient); !reflect.DeepEqual(got, []string{"allow_node_level_actions"}) {
			t.Errorf("%s, only the client: %v", denial, got)
		}
	}
}
