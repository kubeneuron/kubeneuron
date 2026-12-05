// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// What the controller does with a standing fault the agent sends again, as it
// does after a reboot: the repeat has a new event ID, so it is not a replay.
// While the incident is open it joins it; once the incident is resolved it
// opens a new one. Resending the original event ID is a replay and does
// nothing. This is why the agent keeps, for the boot, which standing faults
// it delivered, and does not send them again after a restart.
func TestAFaultSentAgainWithANewEventID(t *testing.T) {
	amd := func(id string) types.AgentEvent {
		return types.AgentEvent{EventID: id, Node: "mi-1", GPUIndex: 0, GPUUUID: "amd-gpu-0",
			PCIAddr: "0000:c1:00.0", Timestamp: time.Now(),
			Fault: &types.FaultSignal{Vendor: "amd", Source: "amd-smi", Code: "thermal-throttle"}}
	}
	neuron := func(id string) types.AgentEvent {
		return neuronEvent(id, "unhealthy-component", map[string]string{"device": "neuron1", "component": "hbm"})
	}
	for _, tc := range []struct {
		name  string
		event func(string) types.AgentEvent
	}{{"amd thermal", amd}, {"neuron component", neuron}} {
		t.Run(tc.name, func(t *testing.T) {
			c, st := neuronFixture(t, true)
			ctx := context.Background()
			sendAgentEvent(t, c, tc.event("before-restart"))
			got := incidentsOf(t, st)
			if len(got) != 1 {
				t.Fatalf("incidents %+v, want one", got)
			}
			first := got[0]

			sendAgentEvent(t, c, tc.event("after-restart-1"))
			got = incidentsOf(t, st)
			if len(got) != 1 || got[0].SignalSeen != 2 {
				t.Fatalf("incidents %+v, want the repeat joined to the open incident", got)
			}

			if err := c.ResolveIncident(ctx, first.ID, "operator", "closed by hand"); err != nil {
				t.Fatal(err)
			}
			sendAgentEvent(t, c, tc.event("before-restart"))
			if got = incidentsOf(t, st); len(got) != 1 {
				t.Fatalf("incidents %+v, want a replay of the first event ID ignored", got)
			}

			sendAgentEvent(t, c, tc.event("after-restart-2"))
			got = incidentsOf(t, st)
			if len(got) != 2 {
				t.Fatalf("incidents %+v, want a second incident for the repeat after the first was resolved", got)
			}
			for _, inc := range got {
				if inc.ID != first.ID && inc.State.Terminal() {
					t.Fatalf("second incident %+v, want it open", inc)
				}
			}
		})
	}
}
