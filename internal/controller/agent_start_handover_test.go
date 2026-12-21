// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// handoverRow is the incident's one audit row into NEEDS_HUMAN, recorded as
// action.
func handoverRow(t *testing.T, st *storesqlite.Store, id, action string) *types.AuditEntry {
	t.Helper()
	trail, err := st.AuditTrail(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var found []*types.AuditEntry
	for _, e := range trail {
		if e.ToState == types.StateNeedsHuman {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].Action != action {
		t.Fatalf("entries of %s into NEEDS_HUMAN: %+v, want one %s", id, found, action)
	}
	return found[0]
}

// needsHuman is what the notifier was told when the incident went to a
// person.
func needsHuman(n *recordingNotifier) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var sent []string
	for _, ev := range n.events {
		if ev.Kind == notify.EventNeedsHuman {
			sent = append(sent, ev.Message)
		}
	}
	return sent
}

// A reset held past the deadline for device information that never came goes
// to a person and never runs. Where the node's agent does not start, the
// handover says that the step did not run and why, and what to check;
// otherwise it says what it said before.
func TestAResetHeldPastTheDeadlineSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			st, err := storesqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			actuator := &resetGateActuator{}
			notifier := &recordingNotifier{}
			c := New(st, nil, nil,
				safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1, MaxConcurrentReboots: 1}),
				nil, nil, actuator, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
			logs := &jsonLog{}
			c.log = logs.logger()
			c.agentStartRefusals = tc.on("node-a", nil)
			ctx := context.Background()
			inc := &types.Incident{
				ID: "incident-stranded", State: types.StateEvaluating,
				Target:   types.Target{Node: "node-a", GPUUUID: "GPU-a"},
				OpenedAt: time.Now().Add(-24 * time.Hour), UpdatedAt: time.Now(),
				StateChangedAt: time.Now().Add(-24 * time.Hour),
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := c.startStep(ctx, inc, &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}, "test-approver"); err != nil {
				t.Fatal(err)
			}
			if inc.State != types.StateNeedsHuman || actuator.calls != 0 {
				t.Fatalf("incident in %s after %d executor calls, want NEEDS_HUMAN after none", inc.State, actuator.calls)
			}

			logs.requireStepCause(t, inc.ID, "reset", "")
			want := "KubeNeuron did not start the reset in step reset: before the deadline it did not get the device information it needs from node node-a. " +
				"Check that the KubeNeuron agent on the node is running and reports the device, and whether earlier steps of this incident left the node cordoned or drained. "
			if tc.cause != "" {
				want = "KubeNeuron did not run step reset on node node-a: the agent there does not start because " + tc.cause + ". " + tc.advice +
					" Check whether earlier steps of this incident left the node cordoned or drained. "
			}
			want += "After you handle the device by hand, run kubeneuronctl resolve " + inc.ID
			row := handoverRow(t, st, inc.ID, "quarantine")
			if row.Result != want || !strings.HasPrefix(row.Params["cause"], "accelerator reset evidence still unavailable past the evidence deadline: ") {
				t.Errorf("handover %q %v, want %q with the evidence named as its cause", row.Result, row.Params, want)
			}
			if sent := needsHuman(notifier); len(sent) != 1 || sent[0] != want {
				t.Errorf("needs-human notifications %q, want one: %q", sent, want)
			}
		})
	}
}

// A reset whose answer was lost goes to a person, and the handover cannot
// say whether it ran. Where the node's agent does not start, it says that as
// why, and what to check first.
func TestALostResetAnswerSaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			act := &lostDeviceResponse{}
			c, st := stackTestControllerWithActuator(t, wholeDeviceTopologyPlatform(), act)
			c.agentStartRefusals = tc.on("node-a", nil)
			ctx := t.Context()
			inc := resetIncident()
			inc.State, inc.RepairNodeUID = types.StateEvaluating, "node-uid-a"
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			step := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
			if err := c.transitionWithRepairStep(ctx, mustIncident(t, st, inc.ID), types.StateExecuting, "system", step.Name, auditStepStartResult(step.Action), nil, step.Action, false); err != nil {
				t.Fatal(err)
			}
			c.runStep(ctx, nil, mustIncident(t, st, inc.ID), step)

			want := "KubeNeuron requested agent.gpu_reset on a device of node node-a but cannot confirm whether it ran. "
			if tc.cause != "" {
				want = "KubeNeuron requested agent.gpu_reset on a device of node node-a but cannot confirm whether it ran: the agent there does not start because " + tc.cause + ". " + tc.advice + " "
			}
			want += "Before anything is repeated, compare the action in the incident history with the actual state of the device on that node. Then run kubeneuronctl resolve " + inc.ID
			row := handoverRow(t, st, inc.ID, "quarantine")
			if len(act.actions) != 1 || row.Result != want || row.Params["cause"] != "step reset outcome unknown: the step did not finish in time" {
				t.Errorf("%d executor calls, handover %q %v; want one call and %q", len(act.actions), row.Result, row.Params, want)
			}
		})
	}
}

// A reboot whose outcome is unknown says the same, before what it says of the
// node it holds.
func TestAnUnknownRebootSaysWhyTheAgentDoesNotStart(t *testing.T) {
	inc := &types.Incident{ID: "inc-reboot", Target: types.Target{Node: "node-a"}}
	step := &playbook.Step{Name: "reboot", Action: "agent.reboot"}
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			h := outcomeUnknownHandover(inc, step, errDeviceOutcomeUnknown, tc.own)
			want := "KubeNeuron asked the agent to reboot node node-a in step reboot but cannot confirm whether the reboot ran. "
			if tc.cause != "" {
				want = "KubeNeuron asked the agent to reboot node node-a in step reboot but cannot confirm whether the reboot ran: the agent there does not start because " + tc.cause + ". "
			}
			want += "The next step was not run, and KubeNeuron starts no other repair on this node until you resolve this incident or the node comes back with a new boot ID. "
			if tc.cause != "" {
				want += tc.advice + " "
			}
			want += "Check whether the node rebooted and whether it is Ready. After you handle it, run kubeneuronctl resolve inc-reboot"
			if got := h.message(); got != want || h.validate(inc.ID) != nil {
				t.Errorf("handover %q, want %q", got, want)
			}
		})
	}
}

// An incident whose recovery its verification could not confirm before the
// deadline goes to a person. Where the node's agent does not start, the
// handover says that as why, and what to check first.
func TestAnUnconfirmedRecoverySaysWhyTheAgentDoesNotStart(t *testing.T) {
	for _, tc := range agentStartReadings {
		t.Run(tc.name, func(t *testing.T) {
			st, err := storesqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			notifier := &recordingNotifier{}
			c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
				nil, nil, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
			c.SetTimings(time.Millisecond, time.Hour)
			c.agentStartRefusals = tc.on("node-a", nil)
			ctx := context.Background()
			changed := time.Now().Add(-15 * time.Minute) // past the 10m evidence floor
			inc := &types.Incident{
				ID: "inc-verify", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"},
				Class: types.ClassECCDBE, State: types.StateVerifying,
				OpenedAt: changed, UpdatedAt: changed, StateChangedAt: changed,
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, inc); err != nil {
				t.Fatal(err)
			}

			want := "KubeNeuron could not confirm recovery before the verification deadline. Check the affected node's health yourself, and that the KubeNeuron agent on that node is running. "
			if tc.cause != "" {
				want = "KubeNeuron could not confirm recovery before the verification deadline: the agent on node node-a does not start because " + tc.cause + ". " + tc.advice +
					" Check the affected node's health yourself. "
			}
			want += "Then run kubeneuronctl resolve " + inc.ID
			if row := handoverRow(t, st, inc.ID, "verify-evidence"); row.Result != want || row.Params["cause"] == "" {
				t.Errorf("handover %q %v, want %q with the missing evidence named as its cause", row.Result, row.Params, want)
			}
			if sent := needsHuman(notifier); len(sent) != 1 || sent[0] != want {
				t.Errorf("needs-human notifications %q, want one: %q", sent, want)
			}
		})
	}
}
