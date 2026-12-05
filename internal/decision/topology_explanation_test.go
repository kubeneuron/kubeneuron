// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A decision the device topology refuses says why in KubeNeuron's words and
// ends with the command that shows the layout.
func TestTopologyUnqualifiedIsExplained(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	partitioned := resetlessSnapshot(now, Request{Class: ActionObserve})
	partitioned.Report.TopologySafety = types.AcceleratorTopologyPartitioned
	partitioned.Report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + `partition topology "mig" is not explicitly unpartitioned`}
	reset := Request{
		Class: ActionSimulate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	shared := testSnapshot(now)
	shared.Request, shared.Topology = reset, refusedTopology()
	unknown := testSnapshot(now)
	unknown.Request = reset
	unknown.Topology = &topology.Classification{
		Topology: topology.TopologyUnknown, DeviceActions: topology.DeviceActionsRefused,
		Reasons: []topology.ReasonCode{topology.ReasonTopologyUnknown},
	}
	counted := testSnapshot(now)
	counted.Request = reset
	counted.Topology = &topology.Classification{
		Topology: topology.TopologyUnknown, DeviceActions: topology.DeviceActionsRefused,
		Reasons: []topology.ReasonCode{topology.ReasonWholeDeviceCountMismatch, topology.ReasonTopologyUnknown},
	}
	for name, tc := range map[string]struct {
		s    Snapshot
		want string
	}{
		"report not ready, GPUs partitioned": {partitioned, "the GPUs on this node are partitioned or shared, or the agent could not tell how they are divided, " +
			"so KubeNeuron runs no GPU reset and no diagnostic here. To see what the agent found, run kubeneuronctl nodes topology gpu-a"},
		"report ready, GPU time-sliced": {shared, "KubeNeuron does not reset this GPU as a whole device: it is partitioned or shared (time-slicing), " +
			"and such a reset would hit every workload on it. To see how the GPU is divided, run kubeneuronctl nodes topology gpu-a"},
		"report ready, layout unknown": {unknown, "KubeNeuron does not reset this GPU as a whole device: it could not tell how the GPU is divided. " +
			"To see what it found, run kubeneuronctl nodes topology gpu-a"},
		"report ready, GPU count disagrees": {counted, "KubeNeuron does not reset this GPU as a whole device: it could not tell how the GPU is divided " +
			"(the agent's report and the node's nvidia.com/gpu resource disagree on the number of GPUs). To see what it found, run kubeneuronctl nodes topology gpu-a"},
	} {
		got := Evaluate(tc.s)
		if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonTopologyUnqualified}) ||
			got.HumanSummary != "Blocked: TopologyUnqualified — "+tc.want {
			t.Errorf("%s: %s %v %q", name, got.State, got.ReasonCodes, got.HumanSummary)
		}
	}
}

// Every reason the classifier gives has KubeNeuron's words, so an explanation
// never shows a reason code.
func TestEveryTopologyReasonHasWords(t *testing.T) {
	for _, code := range topology.ReasonCodes() {
		if code == topology.ReasonTopologyUnknown {
			continue
		}
		if words := topologyWords[code]; words == "" || strings.Contains(words, string(code)) {
			t.Errorf("%s: %q", code, words)
		}
	}
}
