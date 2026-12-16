// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A snapshot that names a node and carries no UID for it, which the builder
// captures for a node of the cluster from which no agent registered since it
// joined, is Unknown with SnapshotIncomplete and no next step for every
// request, and says that KubeNeuron has no current record of the node and
// how to find its agent Pod. A request that does not observe the node, on a
// node whose agent refuses to start, says that first. A node whose agent
// registered without a UID is not named so.
func TestANodeWithNoCurrentRecordIsNamed(t *testing.T) {
	const want = "KubeNeuron has no current record of node gpu-a: the cluster lists it, but no KubeNeuron agent has registered from it since it joined the cluster. " +
		"Until one does, KubeNeuron assesses nothing on this node. Check the agent Pod on the node: " +
		"kubectl -n <namespace> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName=gpu-a (<namespace> is the namespace the KubeNeuron agents run in)"
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	reset := Request{
		Class: ActionRemediate, AcceleratorAction: types.AcceleratorActionResetDevice,
		Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
	}
	simulate := reset
	simulate.Class = ActionSimulate
	for _, tc := range []struct {
		name    string
		request Request
		refusal string
		want    string
	}{
		{"readiness", Request{Class: ActionObserve}, "", want},
		{"readiness, agent refuses to start", Request{Class: ActionObserve}, "SMIMissing", want},
		{"Quick health check", Request{Class: ActionDiagnostic}, "", want},
		{"Quick health check, agent refuses to start", Request{Class: ActionDiagnostic}, "SMIMissing", smiMissing + ". " + want},
		{"diagnostic request with an accelerator action", collectDiagnostics, "", want},
		{"simulation", simulate, "", want},
		{"reset", reset, "", want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Snapshot{Version: EvaluatorVersion, EvaluatedAt: now, Node: types.Node{Name: "gpu-a"}, Request: tc.request, AgentStartRefusal: tc.refusal}
			got := Evaluate(s)
			if got.State != StateUnknown || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonSnapshotIncomplete}) ||
				len(got.RequiredActions) != 0 || got.Permitted() || got.Explanation != tc.want {
				t.Fatalf("%s %v %v permitted %v\n got %q\nwant %q", got.State, got.ReasonCodes, got.RequiredActions, got.Permitted(), got.Explanation, tc.want)
			}
		})
	}
	for name, s := range map[string]Snapshot{
		"no node name":  {Version: EvaluatorVersion, EvaluatedAt: now, Node: types.Node{UID: "uid-a"}, Request: Request{Class: ActionObserve}},
		"no clock time": {Version: EvaluatorVersion, Node: types.Node{Name: "gpu-a"}, Request: Request{Class: ActionObserve}},
		"agent registered without a UID": {Version: EvaluatorVersion, EvaluatedAt: now,
			Node: types.Node{Name: "gpu-a", AgentLastSeen: now.Add(-time.Minute)}, Request: Request{Class: ActionObserve}},
	} {
		if got := Evaluate(s); got.Explanation != "" {
			t.Errorf("%s: %s %v explanation %q, want none", name, got.State, got.ReasonCodes, got.Explanation)
		}
	}
}
