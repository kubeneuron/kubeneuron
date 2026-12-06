// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// verifyHealth and resetDevice are what the NVIDIA agent reports on a GPU it
// can reset.
var (
	verifyHealth = types.AgentAcceleratorCapability{
		Action: types.AcceleratorActionVerifyHealth,
		Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode, types.AcceleratorScopePhysicalDevice},
	}
	resetDevice = types.AgentAcceleratorCapability{
		Action: types.AcceleratorActionResetDevice,
		Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice},
	}
)

// observationProfileSnapshot is a node whose ready report matches its
// profile, from an agent that reports that it can reset the node's GPU, under
// a profile with no allowed action, and a request that observes the node.
func observationProfileSnapshot(now time.Time) Snapshot {
	s := testSnapshot(now)
	s.Profile.AllowedActions = nil
	s.Report.Capabilities = []types.AgentAcceleratorCapability{verifyHealth, resetDevice}
	s.Request = Request{Class: ActionObserve}
	return s
}

const (
	noGPUActionAllowed = "the runtime profile nvidia-a100 allows none of the GPU actions that the agent reports on this node, " +
		"so KubeNeuron runs no GPU reset here"
	allowTheReset = `. To allow a GPU reset, add an entry with action reset-device to spec.allowedActions of the profile; ` +
		`see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`
	noActionReported = "the agent on this node reports no GPU action, so KubeNeuron runs no GPU reset here"
)

// checkedAtStart is the clause that names a profile's node-level entries.
func checkedAtStart(names string) string {
	return ". Its node-level entries (" + names + ") are not part of this check: they are checked when a playbook starts"
}

// A node observed only because its profile allows none of the GPU actions its
// agent reports says so with a code of its own, and, where the agent reports
// that it can reset the node's GPU and the profile lists no reset, how to
// allow one, and where the profile has node-level entries, that they are
// checked when a playbook starts.
func TestObservedOnlySaysThatTheProfileAllowsNoAction(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		change func(*Snapshot)
		want   string
	}{
		{"no allowed action", func(*Snapshot) {}, noGPUActionAllowed + allowTheReset},
		{"an empty list of allowed actions", func(s *Snapshot) { s.Profile.AllowedActions = []config.AcceleratorActionPolicy{} }, noGPUActionAllowed + allowTheReset},
		{"only an action the agent does not report", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
				Action: types.AcceleratorActionReplaceNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode},
			}}
		}, noGPUActionAllowed + checkedAtStart("replace-node") + allowTheReset},
		{"node-level entries", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{
				{Action: types.AcceleratorActionQuarantineNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
				{Action: types.AcceleratorActionEvacuateWorkloads, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
				{Action: types.AcceleratorActionRestartRuntime, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
				{Action: types.AcceleratorActionRebootNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}},
			}
		}, noGPUActionAllowed + checkedAtStart("quarantine-node, evacuate-workloads, restart-runtime, reboot-node") + allowTheReset},
		{"a node-level entry without a reset reported", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
				Action: types.AcceleratorActionQuarantineNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode},
			}}
			s.Report.Capabilities = []types.AgentAcceleratorCapability{verifyHealth}
		}, noGPUActionAllowed + checkedAtStart("quarantine-node")},
		{"a node step action at another scope", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
				Action: types.AcceleratorActionRebootNode, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePartition},
			}}
		}, noGPUActionAllowed + allowTheReset},
		{"an entry no step needs, at scope node", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
				Action: types.AcceleratorActionCollectDiagnostics, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode},
			}}
		}, noGPUActionAllowed + allowTheReset},
		{"a reported action at another scope", func(s *Snapshot) {
			s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
				Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePartition},
			}}
		}, noGPUActionAllowed + allowTheReset},
		{"no reset reported", func(s *Snapshot) {
			s.Report.Capabilities = []types.AgentAcceleratorCapability{verifyHealth}
		}, noGPUActionAllowed},
		{"a reset the agent does not report", func(s *Snapshot) {
			s.Profile = testSnapshot(now).Profile
			s.Report.Capabilities = []types.AgentAcceleratorCapability{verifyHealth}
		}, noGPUActionAllowed},
		{"a reset reported for a partition only", func(s *Snapshot) {
			s.Report.Capabilities = []types.AgentAcceleratorCapability{verifyHealth, {
				Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePartition},
			}}
		}, noGPUActionAllowed},
		{"no action reported", func(s *Snapshot) { s.Report.Capabilities = nil }, noActionReported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := observationProfileSnapshot(now)
			tc.change(&s)
			got := Evaluate(s)
			if got.State != StateObservedOnly || got.Permitted() ||
				!reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonNoGPUActionAllowed}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"review_runtime_profile"}) || len(got.AllowedActions) != 0 {
				t.Fatalf("decision = %s %v %v, allowed %v", got.State, got.ReasonCodes, got.RequiredActions, got.AllowedActions)
			}
			if got.Explanation != tc.want {
				t.Errorf("explanation = %q\nwant          %q", got.Explanation, tc.want)
			}
			if want := "ObservedOnly: NoGPUActionAllowed — " + tc.want; got.HumanSummary != want {
				t.Errorf("summary = %q, want %q", got.HumanSummary, want)
			}
		})
	}
}

// The advice to add a reset is not given where the profile lists one. A
// profile can list a reset only for a physical device, where an agent that
// reports one matches it, so such a node is not observed only for this
// reason; the explanation does not rely on that.
func TestNoGPUActionAllowedGivesNoResetAdviceWhereTheProfileListsAReset(t *testing.T) {
	s := observationProfileSnapshot(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
	s.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
		Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePartition},
		RequireVerifiedUnpartitionedTopology: true,
	}}
	if got := Evaluate(s); got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonProfileMismatch}) {
		t.Errorf("a profile that lists a reset for a partition = %s %v", got.State, got.ReasonCodes)
	}
	if got := noGPUActionAllowedExplanation(s); got != noGPUActionAllowed {
		t.Errorf("explanation = %q, want %q", got, noGPUActionAllowed)
	}
}

// The explanation sends the reader to a section that exists.
func TestNoGPUActionAllowedNamesASectionThatExists(t *testing.T) {
	raw, err := os.ReadFile("../../docs/accelerator-runtime-profiles.md")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Split(string(raw), "\n"), "## Allow actions on a GPU node") {
		t.Error(`docs/accelerator-runtime-profiles.md has no section "Allow actions on a GPU node"`)
	}
}

// The code is the observed-only decision's alone: a node whose profile
// allows an action its agent reports is eligible to observe, as before, and
// every other request on a node whose profile allows none is decided as
// before.
func TestOnlyObservingANodeWhoseProfileAllowsNoActionChanged(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	allowed := observationProfileSnapshot(now)
	allowed.Profile.AllowedActions = []config.AcceleratorActionPolicy{{
		Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode},
	}}
	if got := Evaluate(allowed); got.State != StateEligible || len(got.ReasonCodes) != 0 ||
		!reflect.DeepEqual(got.AllowedActions, []types.AcceleratorAction{types.AcceleratorActionVerifyHealth}) {
		t.Errorf("observing a node whose profile allows verify-health = %s %v, allowed %v", got.State, got.ReasonCodes, got.AllowedActions)
	}
	for _, tc := range []struct {
		name    string
		request Request
		state   State
		reasons []ReasonCode
	}{
		{"a diagnostic", Request{Class: ActionDiagnostic}, StateEligible, nil},
		{"a reset", Request{
			Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		}, StateBlocked, []ReasonCode{ReasonCapabilityMissing}},
		{"a remediation with no action", Request{Class: ActionRemediate}, StateBlocked, []ReasonCode{ReasonCapabilityMissing}},
	} {
		s := observationProfileSnapshot(now)
		s.Request = tc.request
		got := Evaluate(s)
		if got.State != tc.state || !reflect.DeepEqual(got.ReasonCodes, canonicalReasons(tc.reasons)) {
			t.Errorf("%s = %s %v, want %s %v", tc.name, got.State, got.ReasonCodes, tc.state, tc.reasons)
		}
	}
}

// The API sends the code and the explanation as fields of their own.
func TestNoGPUActionAllowedOnTheWire(t *testing.T) {
	got := Evaluate(observationProfileSnapshot(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)))
	blob, err := json.Marshal(got)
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
	if wire.State != "ObservedOnly" || !reflect.DeepEqual(wire.ReasonCodes, []string{"NoGPUActionAllowed"}) ||
		!reflect.DeepEqual(wire.RequiredActions, []string{"review_runtime_profile"}) || wire.Explanation != noGPUActionAllowed+allowTheReset {
		t.Errorf("wire = %s", blob)
	}
}
