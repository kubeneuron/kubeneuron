// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	smiMissing = "the agent on this node does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling. " +
		"KubeNeuron runs no step on this node that needs the agent. Check that nvidia-smi is at that place on this node. " +
		"If this node's image differs from the others, keep the agent off this node with spec.agent.nodeSelector; otherwise correct spec.agent.hostTooling"
	driverUnavailable = "the agent on this node does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it. " +
		"KubeNeuron runs no step on this node that needs the agent. " +
		"The kubelet restarts the agent, and it starts once nvidia-smi can read the GPUs. If the message stays, check the NVIDIA driver on this node"
)

// refusedSnapshot is a node whose agent does not start for refusal, observed:
// otherwise the node of testSnapshot, whose last report is fresh and ready.
func refusedSnapshot(now time.Time, refusal string) Snapshot {
	s := testSnapshot(now)
	s.Request = Request{Class: ActionObserve}
	s.AgentStartRefusal = refusal
	return s
}

// Readiness of a node whose agent does not start names why, and what to do,
// for each exit code the agent refuses with.
func TestAgentStartRefusedNamesTheCause(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		refusal, action, want string
	}{
		{"SMIMissing", "fix_host_tooling", smiMissing},
		{"DriverUnavailable", "check_nvidia_driver", driverUnavailable},
	} {
		t.Run(tc.refusal, func(t *testing.T) {
			got := Evaluate(refusedSnapshot(now, tc.refusal))
			if got.State != StateBlocked || got.Permitted() ||
				!reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonAgentStartRefused}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{tc.action}) {
				t.Fatalf("decision = %s %v %v", got.State, got.ReasonCodes, got.RequiredActions)
			}
			if got.Explanation != tc.want {
				t.Errorf("explanation = %q\nwant          %q", got.Explanation, tc.want)
			}
			if want := "Blocked: AgentStartRefused — " + tc.want; got.HumanSummary != want {
				t.Errorf("summary = %q, want %q", got.HumanSummary, want)
			}
		})
	}
}

// While the agent does not start, nothing else the node shows or its last
// report says is the answer: not a fresh report, not an agent that never
// registered, not a node with no accelerator detected, nor one that no
// profile selects. A global stop, a paused node and an active maintenance
// window still come first.
func TestAgentStartRefusedComesBeforeWhatTheNodeShows(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		change  func(*Snapshot)
		without []ReasonCode
	}{
		{"a fresh ready report", func(*Snapshot) {}, nil},
		{"an agent that never registered", func(s *Snapshot) {
			s.Node.AgentLastSeen, s.Report = time.Time{}, nil
		}, []ReasonCode{ReasonNoHealthyAgent}},
		{"an agent that stopped reporting", func(s *Snapshot) {
			s.Node.AgentLastSeen = now.Add(-time.Hour)
		}, []ReasonCode{ReasonNoHealthyAgent}},
		{"no accelerator detected", func(s *Snapshot) {
			s.Report, s.AcceleratorPresence = nil, AcceleratorPresenceNone
		}, []ReasonCode{ReasonNoAccelerators}},
		{"no profile", func(s *Snapshot) {
			s.Report, s.Profile, s.ProfileSelection = nil, nil, ProfileSelectionNone
		}, []ReasonCode{ReasonProfileMismatch}},
		{"GPUs the agent does not see", func(s *Snapshot) {
			s.Report, s.AcceleratorPresence, s.GPUVisibilityReason = nil, AcceleratorPresenceUnseen, "HostToolingNotConfigured"
		}, []ReasonCode{ReasonEvidenceStale}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := refusedSnapshot(now, "SMIMissing")
			tc.change(&s)
			if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonAgentStartRefused}) {
				t.Errorf("decision = %s %v, want Blocked [AgentStartRefused]", got.State, got.ReasonCodes)
			}
			s.AgentStartRefusal = ""
			if got := Evaluate(s); tc.without != nil && !reflect.DeepEqual(got.ReasonCodes, tc.without) {
				t.Errorf("without the refusal = %s %v, want %v", got.State, got.ReasonCodes, tc.without)
			}
		})
	}
	for want, stop := range map[ReasonCode]func(*Snapshot){
		ReasonEmergencyStopActive:     func(s *Snapshot) { s.EmergencyStop = true },
		ReasonMaintenanceWindowClosed: func(s *Snapshot) { s.ChangeFreeze = true },
	} {
		stopped := refusedSnapshot(now, "SMIMissing")
		stop(&stopped)
		if got := Evaluate(stopped); !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{want}) {
			t.Errorf("%s = %s %v", want, got.State, got.ReasonCodes)
		}
	}
	maintenance := refusedSnapshot(now, "SMIMissing")
	maintenance.MaintenanceActive = true
	if got := Evaluate(maintenance); !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonMaintenanceWindowClosed}) {
		t.Errorf("an active maintenance window = %s %v", got.State, got.ReasonCodes)
	}
}

// Every other request than one that observes the node is decided as it is
// without the refusal: the same state, reasons and required actions. Where
// it is not eligible, its explanation names the cause first and then says
// what it says without it; an eligible one says nothing more. Where the
// agent no longer reports, or never registered, such a request is Unknown
// with NoHealthyAgent, as for any node whose agent does not report. A value
// the evaluator does not know is ignored.
func TestARequestToActOnANodeWhoseAgentDoesNotStartNamesTheCause(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	eligible := 0
	for _, request := range []Request{
		{Class: ActionDiagnostic},
		{Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionReplaceNode, Scope: types.AcceleratorScopeNode},
		{Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a"},
		{Class: ActionAutonomous},
	} {
		for _, lastSeen := range []time.Time{now, now.Add(-time.Hour), {}} {
			refused := refusedSnapshot(now, "DriverUnavailable")
			refused.Request = request
			refused.Node.AgentLastSeen = lastSeen
			plain := refused
			plain.AgentStartRefusal = ""
			got, want := Evaluate(refused), Evaluate(plain)
			if got.State != want.State || !reflect.DeepEqual(got.ReasonCodes, want.ReasonCodes) || !reflect.DeepEqual(got.RequiredActions, want.RequiredActions) {
				t.Errorf("%s request, agent last seen %s = %s %v %v, want %s %v %v", request.Class, lastSeen,
					got.State, got.ReasonCodes, got.RequiredActions, want.State, want.ReasonCodes, want.RequiredActions)
			}
			explanation := want.Explanation
			if want.State == StateEligible {
				eligible++
			} else {
				explanation = strings.TrimSuffix(driverUnavailable+". "+want.Explanation, ". ")
			}
			if got.Explanation != explanation {
				t.Errorf("%s request, agent last seen %s: explanation = %q\nwant %q", request.Class, lastSeen, got.Explanation, explanation)
			}
			if !lastSeen.Equal(now) && (got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoHealthyAgent})) {
				t.Errorf("%s request, agent last seen %s = %s %v, want Unknown [NoHealthyAgent]", request.Class, lastSeen, got.State, got.ReasonCodes)
			}
		}
	}
	if eligible == 0 {
		t.Error("no request was eligible: the case that says nothing more is not tested")
	}
	for _, refusal := range []string{"SomethingElse", "SMIMissing"} {
		unknown := refusedSnapshot(now, refusal)
		unknown.Request, unknown.Node.AgentLastSeen = Request{Class: ActionDiagnostic}, time.Time{}
		got, want := Evaluate(unknown), "Unknown: NoHealthyAgent — "
		if refusal == "SMIMissing" {
			want += smiMissing + ". "
		}
		want += healthCheckAgentNeverText("gpu-a")
		if got.HumanSummary != want {
			t.Errorf("%s: summary = %q, want %q", refusal, got.HumanSummary, want)
		}
	}
}

// Where the request is not eligible for another reason that has its own
// explanation, that explanation follows the cause.
func TestTheCauseComesBeforeTheReasonsOwnExplanation(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	s := refusedSnapshot(now, "SMIMissing")
	s.Request, s.HealthCheckStopReason = Request{Class: ActionDiagnostic}, HealthCheckPaused
	got := Evaluate(s)
	want := smiMissing + ". " + HealthCheckExplanation(HealthCheckPaused, s.Node.Name)
	if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{HealthCheckPaused}) || got.Explanation != want {
		t.Fatalf("decision = %s %v %q\nwant explanation %q", got.State, got.ReasonCodes, got.Explanation, want)
	}
	if got.HumanSummary != "Blocked: HealthCheckPaused — "+want {
		t.Errorf("summary = %q", got.HumanSummary)
	}
}

// The API sends the code, the action and the explanation as fields of their
// own, and the snapshot names the refusal only where there is one.
func TestAgentStartRefusedOnTheWire(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	blob, err := json.Marshal(Evaluate(refusedSnapshot(now, "SMIMissing")))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		State           string   `json:"state"`
		ReasonCodes     []string `json:"reason_codes"`
		RequiredActions []string `json:"required_actions"`
		Explanation     string   `json:"explanation"`
	}
	if err := json.Unmarshal(blob, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.State != "Blocked" || !reflect.DeepEqual(wire.ReasonCodes, []string{"AgentStartRefused"}) ||
		!reflect.DeepEqual(wire.RequiredActions, []string{"fix_host_tooling"}) || wire.Explanation != smiMissing {
		t.Errorf("wire = %s", blob)
	}
	for refusal, want := range map[string]string{"SMIMissing": `"agent_start_refusal":"SMIMissing"`, "": ""} {
		snapshot, err := json.Marshal(refusedSnapshot(now, refusal))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(snapshot, &fields); err != nil {
			t.Fatal(err)
		}
		raw, ok := fields["agent_start_refusal"]
		switch {
		case want == "" && ok:
			t.Errorf("snapshot without a refusal carries %s", raw)
		case want != "" && `"agent_start_refusal":`+string(raw) != want:
			t.Errorf("snapshot carries %q, want %s", raw, want)
		}
	}
}
