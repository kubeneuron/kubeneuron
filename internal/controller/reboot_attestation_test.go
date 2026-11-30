// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// What a reboot needs on a node whose agent attests no DCGM runtime: its
// NVIDIA report is degraded, with no DCGM client and no reset. An approved
// reboot is sent to the agent all the same; only the agent's arming holds it,
// and that is the agent's check. A GPU reset on the same report is refused
// before anything is sent.
func TestRebootIsSentWithoutDCGMAttestation(t *testing.T) {
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	})
	ctx := context.Background()
	now := time.Now()
	profile := testNVIDIAResetProfile()
	if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{profile}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertNode(ctx, &types.Node{Name: "n1", UID: "node-uid-n1", Labels: profile.NodeSelector, AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	report := resetlessReport(now.UTC(), now.Add(-10*time.Second))
	withoutDCGMClient(report)
	report.ProfileDigest = profile.ProfileDigest
	report.Node, report.NodeUID = "n1", "node-uid-n1"
	if err := st.UpsertAcceleratorReport(ctx, report); err != nil {
		t.Fatal(err)
	}
	inc := rigIncident()
	inc.Target.GPUUUID = "GPU-a"
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	err := c.allowAcceleratorStep(ctx, inc, &playbook.Step{Name: "reset", Action: "agent.gpu_reset"})
	if err == nil || !strings.Contains(err.Error(), `attested runtime version ""`) {
		t.Fatalf("reset on a report without DCGM attestation: %v, want refused for the attestation", err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)

	c.reconcile(ctx)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
	approveRigStep(t, ctx, c, inc.ID)
	waitForIncident(t, st, inc.ID, func(i *types.Incident) bool { return i.State == types.StateVerifying })
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.executed) != 1 || agent.executed[0].Type != types.ActionReboot {
		t.Fatalf("agent executed %+v, want the approved reboot", agent.executed)
	}
}
