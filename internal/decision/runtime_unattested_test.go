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

// withoutDCGMClient adds what an agent with no dcgmi in its container says:
// DCGM is not available to it.
func withoutDCGMClient(s *Snapshot) {
	s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMNotAvailable)
}

// noClient is the whole report of such an agent: it attests no runtime
// version either.
func noClient(s *Snapshot) {
	withoutDCGMClient(s)
	s.Report.RuntimeVersion = ""
}

type decided struct {
	state   State
	reasons []ReasonCode
}

var (
	observedForTheReset = decided{StateObservedOnly, []ReasonCode{ReasonResetUnavailable}}
	blockedForTheReset  = decided{StateBlocked, []ReasonCode{ReasonResetUnavailable}}
	runtimeNotReady     = decided{StateBlocked, []ReasonCode{ReasonRuntimeNotReady}}
	topologyRefused     = decided{StateBlocked, []ReasonCode{ReasonTopologyUnqualified}}
	driverUnsupported   = decided{StateBlocked, []ReasonCode{ReasonDriverUnsupported}}
)

// An agent with no DCGM client attests no runtime version and says that DCGM
// is not available to it. The runtime is then not ready rather than
// unsupported by the profile. Where the GPUs cannot be reset, observing the
// node needs nothing it lacks, so it is observed only for the reset; a
// diagnostic is refused for the client and any other request for the reset.
// A DCGM that the agent's client asked and got no answer from, a version the
// agent attested and the profile does not pin, and any other reason the report
// gives keep the node Blocked.
func TestAnUnattestedRuntimeIsNotReadyRatherThanUnsupported(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	requests := map[string]Request{
		"observe":    {Class: ActionObserve},
		"diagnostic": {Class: ActionDiagnostic},
		"reset": {
			Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		},
	}
	for _, tc := range []struct {
		name   string
		change func(*Snapshot)
		want   map[string]decided
	}{
		{"no DCGM client on a node whose GPUs cannot be reset", noClient,
			map[string]decided{"observe": observedForTheReset, "diagnostic": runtimeNotReady, "reset": blockedForTheReset}},
		{"the same with a runtime version given to the agent", withoutDCGMClient,
			map[string]decided{"observe": observedForTheReset, "diagnostic": runtimeNotReady, "reset": blockedForTheReset}},
		{"no DCGM client on a partitioned GPU", func(s *Snapshot) {
			s.Report.TopologySafety = types.AcceleratorTopologyPartitioned
			s.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`}
			noClient(s)
		}, map[string]decided{"observe": topologyRefused, "diagnostic": runtimeNotReady, "reset": topologyRefused}},
		{"no DCGM client, and the classifier refuses the topology", func(s *Snapshot) {
			noClient(s)
			s.Topology = refusedTopology()
		}, map[string]decided{"observe": topologyRefused, "diagnostic": runtimeNotReady, "reset": topologyRefused}},
		{"no DCGM prober on a node whose GPUs cannot be reset", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMAttestationUnavailable)
		}, nil},
		{"no DCGM client on a node whose GPUs can be reset", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = []string{
				types.ReasonDCGMNotAvailable, types.ReasonRuntimeNotAttested, types.ReasonDCGMAttestationUnavailable,
			}
		}, nil},
		// An agent older than v1.0.0-rc.2 says so when it has no client.
		{"the DCGM version probe failed", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons,
				types.ReasonPrefixDCGMVersionProbe+"dcgmi --version: fork/exec /usr/bin/dcgmi: no such file or directory")
		}, nil},
		{"the DCGM discovery probe failed", func(s *Snapshot) {
			s.Report.RuntimeVersion = ""
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonPrefixDCGMDiscoveryProbe+"timed out")
		}, nil},
		{"no DCGM client, and another reason", func(s *Snapshot) {
			noClient(s)
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, "something else")
		}, nil},
		{"no DCGM client, and a report that is not ready", func(s *Snapshot) {
			noClient(s)
			s.Report.Readiness = types.AcceleratorReadinessNotReady
		}, nil},
		{"an attested version the profile does not pin", func(s *Snapshot) {
			s.Report.RuntimeVersion = "dcgm-3.1.0"
			s.Report.ReadinessReasons = append(s.Report.ReadinessReasons,
				`locally attested NVIDIA runtime version "dcgm-3.1.0" from /usr/bin/dcgmi does not match the controller profile "dcgm-3.3.5"`)
		}, map[string]decided{"observe": driverUnsupported, "diagnostic": driverUnsupported, "reset": driverUnsupported}},
		{"no runtime version, and DCGM not named", func(s *Snapshot) { s.Report.RuntimeVersion = "" },
			map[string]decided{"observe": driverUnsupported, "diagnostic": driverUnsupported, "reset": driverUnsupported}},
		{"no DCGM client, and another driver version", func(s *Snapshot) {
			noClient(s)
			s.Report.DriverVersion = "535.104.05"
		}, map[string]decided{"observe": driverUnsupported, "diagnostic": driverUnsupported, "reset": driverUnsupported}},
		// The runtime version is checked last: the report's age still counts.
		{"no DCGM client, and older than the profile allows", func(s *Snapshot) {
			noClient(s)
			s.EvidenceMaxAge = time.Hour
			s.Report.ObservedAt = now.Add(-10 * time.Minute)
		}, map[string]decided{
			"observe":    {StateBlocked, []ReasonCode{ReasonEvidenceStale}},
			"diagnostic": {StateBlocked, []ReasonCode{ReasonEvidenceStale}},
			"reset":      {StateBlocked, []ReasonCode{ReasonEvidenceStale}},
		}},
	} {
		for name, request := range requests {
			want, ok := tc.want[name]
			if !ok {
				want = runtimeNotReady
			}
			s := resetlessSnapshot(now, request)
			tc.change(&s)
			got := Evaluate(s)
			if got.State != want.state || !reflect.DeepEqual(got.ReasonCodes, want.reasons) {
				t.Errorf("%s, %s: %s %v, want %s %v", tc.name, name, got.State, got.ReasonCodes, want.state, want.reasons)
			}
		}
	}
}

// What the decision says on such a node: the reset text and how to set DCGM
// diagnostics up when the node is observed, the client when a diagnostic is
// asked for, and, where the GPUs can be reset, that the runtime is not
// confirmed. A client that DCGM does not answer is told apart.
func TestAnAgentWithoutADCGMClientIsExplained(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const (
		reset = "the GPUs on this node cannot be reset: no device reset is available for them. " +
			"KubeNeuron does not run a GPU reset here; a health check is not refused for this reason. To repair such a node, use a playbook that replaces it. " +
			"DCGM diagnostics are not set up on this node: the agent has no DCGM client. " +
			"To run them, install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
		diagnostic = "the DCGM diagnostic cannot run on this node: the agent has no DCGM client. " +
			"Install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
		resettable = "KubeNeuron runs no GPU reset on this node: the agent has no DCGM client, so the runtime is not confirmed. " +
			"Install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
	)
	bareMetal := func(s *Snapshot) {
		s.Report.RuntimeVersion = ""
		s.Report.ReadinessReasons = []string{types.ReasonDCGMNotAvailable, types.ReasonRuntimeNotAttested, types.ReasonDCGMAttestationUnavailable}
	}
	for _, tc := range []struct {
		name    string
		request Request
		change  func(*Snapshot)
		summary string
		actions []string
	}{
		{"observe", Request{Class: ActionObserve}, noClient, "ObservedOnly: ResetUnavailable — " + reset, []string{"replace_node_to_repair"}},
		{"reset", Request{
			Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		}, noClient, "Blocked: ResetUnavailable — " + blockedResetText + strings.TrimPrefix(reset, resetText), []string{"replace_node_to_repair"}},
		{"diagnostic", Request{Class: ActionDiagnostic}, noClient, "Blocked: RuntimeNotReady — " + diagnostic, []string{"check_node_runtime"}},
		{"diagnostic, GPUs that can be reset", Request{Class: ActionDiagnostic}, bareMetal,
			"Blocked: RuntimeNotReady — " + diagnostic, []string{"check_node_runtime"}},
		{"observe, GPUs that can be reset", Request{Class: ActionObserve}, bareMetal,
			"Blocked: RuntimeNotReady — " + resettable, []string{"check_node_runtime"}},
	} {
		s := resetlessSnapshot(now, tc.request)
		tc.change(&s)
		got := Evaluate(s)
		if got.HumanSummary != tc.summary || !reflect.DeepEqual(got.RequiredActions, tc.actions) {
			t.Errorf("%s explains %q / %v, want %q / %v", tc.name, got.HumanSummary, got.RequiredActions, tc.summary, tc.actions)
		}
	}

	// A client that DCGM does not answer, and no prober at all, are not read
	// as no client.
	for _, silent := range [][]string{
		{types.ReasonPrefixDCGMVersionProbe + "no host engine", types.ReasonDCGMAttestationUnavailable},
		{types.ReasonPrefixDCGMDiscoveryProbe + "timed out", types.ReasonDCGMAttestationUnavailable},
		{types.ReasonDCGMAttestationUnavailable},
	} {
		s := resetlessSnapshot(now, Request{Class: ActionDiagnostic})
		s.Report.RuntimeVersion = ""
		s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, silent...)
		got := Evaluate(s)
		if !strings.Contains(got.HumanSummary, "the GPUs cannot be reset; DCGM does not answer the agent. Check that the driver and DCGM") ||
			strings.Contains(got.HumanSummary, "no DCGM client") {
			t.Errorf("a diagnostic where %q explains %q", silent, got.HumanSummary)
		}
	}
}

// An agent whose DCGM client did not start never asked DCGM: the decision
// says so and points at the client and its libraries, not at the node's
// DCGM, and leaves the client's error in the agent log. Its reason still reads
// as a failed version probe, so nothing it gates changes.
func TestADCGMClientThatDidNotStartIsExplained(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const reason = types.ReasonDCGMVersionClientNotStarted
	const want = "Blocked: RuntimeNotReady — the agent could not confirm the GPU runtime on this node: " +
		"the GPUs cannot be reset; the agent's DCGM client did not start. " +
		"Check that spec.agent.hostTooling.dcgmiPath names a dcgmi client that runs on this node, " +
		"and that every library it loads is in a directory listed in spec.agent.hostTooling.libDirs. " +
		"Check the agent log for the probe error."
	if !types.DCGMNotAvailable(reason) || types.NoDCGMClient([]string{reason}) {
		t.Fatalf("%q must keep the failed-probe classification", reason)
	}
	for _, class := range []ActionClass{ActionObserve, ActionDiagnostic} {
		s := resetlessSnapshot(now, Request{Class: class})
		s.Report.RuntimeVersion = ""
		s.Report.ReadinessReasons = append(s.Report.ReadinessReasons, types.ReasonDCGMAttestationUnavailable, reason, types.ReasonRuntimeNotAttested)
		got := Evaluate(s)
		if got.HumanSummary != want || !reflect.DeepEqual(got.RequiredActions, []string{"check_node_runtime"}) {
			t.Errorf("%s explains %q / %v, want %q", class, got.HumanSummary, got.RequiredActions, want)
		}
	}
}

// resetText is what a decision says for ResetUnavailable before it says what
// keeps DCGM diagnostics from the node.
const resetText = "the GPUs on this node cannot be reset: no device reset is available for them. " +
	"KubeNeuron does not run a GPU reset here; a health check is not refused for this reason. To repair such a node, use a playbook that replaces it"

// Where the operator reports a permission missing for node-level actions,
// readiness and the health check say it in the words of status, in place of
// what they say on DCGM: after the reset text where the node is observed,
// alone where a diagnostic is refused for the client.
func TestMissingDCGMClientExplainsInstallationPermission(t *testing.T) {
	for _, class := range []ActionClass{ActionObserve, ActionDiagnostic} {
		for _, reason := range []string{"OperatorPermissionRequired", "InstallationOptInRequired"} {
			s := resetlessSnapshot(time.Now(), Request{Class: class})
			noClient(&s)
			s.NodeLevelDenial = reason
			status := inventory.DiagnosticText(inventory.Summary{Diagnostic: reason})
			want := "Blocked: RuntimeNotReady — " + status
			if class == ActionObserve {
				want = "ObservedOnly: ResetUnavailable — " + resetText + ". " + status
			}
			if got := Evaluate(s).HumanSummary; status == "" || got != want {
				t.Errorf("%s/%s: %q, want %q with the status explanation", class, reason, got, want)
			}
		}
		for _, tc := range []struct {
			disabled, path bool
			want           string
		}{
			{true, false, defaultDCGMExplanation}, {false, false, "set spec.agent.hostTooling.dcgmiPath"}, {false, true, "Check that the dcgmi client exists on the node at the path set in spec.agent.hostTooling.dcgmiPath"},
		} {
			s := resetlessSnapshot(time.Now(), Request{Class: class})
			noClient(&s)
			s.HostToolingDisabled, s.DCGMIPathSet = tc.disabled, tc.path
			if got := Evaluate(s).HumanSummary; !strings.Contains(got, tc.want) {
				t.Errorf("%s: %q, want %q", class, got, tc.want)
			}
		}
	}
}

func TestDefaultDCGMExplanationJoinsTwoReasons(t *testing.T) {
	s := resetlessSnapshot(time.Now(), Request{Class: ActionObserve})
	noClient(&s)
	s.HostToolingDisabled = true
	reasons := []ReasonCode{ReasonResetUnavailable, ReasonTopologyUnqualified}
	got := explanation(StateObservedOnly, reasons, s)
	if !strings.Contains(got, defaultDCGMExplanation+". "+topologyExplanation(s)) || strings.Contains(got, "..") {
		t.Fatalf("joined explanation: %q", got)
	}
}

// The permission text takes the place of the text on DCGM only: what the
// decision says for the reset and for another reason stays, in its order,
// with one full stop between them.
func TestPermissionTextKeepsTheOtherReasons(t *testing.T) {
	for _, reason := range []string{"OperatorPermissionRequired", "InstallationOptInRequired"} {
		s := resetlessSnapshot(time.Now(), Request{Class: ActionObserve})
		noClient(&s)
		s.NodeLevelDenial = reason
		permission := inventory.DiagnosticMessage(reason)
		topology := topologyExplanation(s)
		for _, tc := range []struct {
			reasons []ReasonCode
			want    string
		}{
			{[]ReasonCode{ReasonResetUnavailable}, resetText + ". " + permission},
			{[]ReasonCode{ReasonTopologyUnqualified, ReasonResetUnavailable}, topology + ". " + resetText + ". " + permission},
			{[]ReasonCode{ReasonResetUnavailable, ReasonTopologyUnqualified}, resetText + ". " + permission + ". " + topology},
			{[]ReasonCode{ReasonTopologyUnqualified, ReasonRuntimeNotReady}, topology + ". " + permission},
		} {
			if got := explanation(StateObservedOnly, tc.reasons, s); permission == "" || got != tc.want || strings.Contains(got, "..") {
				t.Errorf("%s, %v: %q, want %q", reason, tc.reasons, got, tc.want)
			}
		}
	}
}
