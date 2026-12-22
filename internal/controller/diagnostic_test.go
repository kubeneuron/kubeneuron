// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// asAgentRPC hands back an agent's result the way agentrpc does: a failed
// step comes with its result AND an error, never as a failed result alone.
func asAgentRPC(node types.Node, act types.Action, res *types.ActionResult) (*types.ActionResult, error) {
	if res.OK {
		return res, nil
	}
	return res, fmt.Errorf("agentrpc: %s on %s failed: %s", act.Type, node.Name, res.Error)
}

// diagActuator answers every action with result and counts the calls.
type diagActuator struct {
	result types.ActionResult
	calls  *atomic.Int32
}

func (a diagActuator) Name() string                              { return "diag" }
func (a diagActuator) Capabilities() []types.ActionType          { return nil }
func (a diagActuator) Healthy(context.Context, types.Node) error { return nil }
func (a diagActuator) Execute(_ context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	a.calls.Add(1)
	result := a.result
	return asAgentRPC(node, act, &result)
}

// diagFixture wires a RunDiag playbook that HAS somewhere to escalate to, so
// a test can tell a handover from an escalation.
func diagFixture(t *testing.T, result types.ActionResult) (*Controller, *sqlite.Store, *types.Incident, *playbook.Playbook, *atomic.Int32) {
	t.Helper()
	diag := &playbook.Playbook{
		Name: "diagnose", Target: "gpu",
		Steps:     []playbook.Step{{Name: "diag", Action: "agent.run_diag"}},
		OnFailure: playbook.OnFailure{EscalateTo: "hammer"},
	}
	hammer := &playbook.Playbook{Name: "hammer", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}}
	calls := new(atomic.Int32)
	c, st, inc := protectionFixtureBooks(t, diag, map[string]*playbook.Playbook{
		diag.Name: diag, hammer.Name: hammer,
	}, nil, nil, diagActuator{result: result, calls: calls})
	return c, st, inc, diag, calls
}

func putNVIDIAReport(t *testing.T, st *sqlite.Store, observedAt time.Time, reasons ...string) {
	t.Helper()
	report := readyNVIDIAResetReport(observedAt, "")
	report.Node, report.NodeUID = "n1", "n1-uid"
	if len(reasons) != 0 {
		report.Readiness = types.AcceleratorReadinessDegraded
		report.ReadinessReasons = reasons
	}
	if err := st.UpsertAcceleratorReport(context.Background(), &report); err != nil {
		t.Fatal(err)
	}
}

// needsHumanMessage returns the one NEEDS_HUMAN notice the controller sent.
func needsHumanMessage(t *testing.T, c *Controller) string {
	t.Helper()
	notifier := c.notifier.(*recordingNotifier)
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	var messages []string
	for _, ev := range notifier.events {
		if ev.Kind == notify.EventNeedsHuman {
			messages = append(messages, ev.Message)
		}
	}
	if len(messages) != 1 {
		t.Fatalf("NEEDS_HUMAN notices = %q, want one", messages)
	}
	return messages[0]
}

// checkOperatorText holds the handover to what happened, what to check, and
// the field and command last, without the agent's internal paths or raw
// process errors.
func checkOperatorText(t *testing.T, message, incidentID string) {
	t.Helper()
	if !strings.Contains(message, "spec.agent.hostTooling.dcgmiPath") || !strings.HasSuffix(message, "kubeneuronctl resolve "+incidentID) {
		t.Fatalf("handover = %q", message)
	}
	for _, leak := range []string{"/usr/bin", "fork/exec", "no such file"} {
		if strings.Contains(message, leak) {
			t.Fatalf("handover %q names %q", message, leak)
		}
	}
}

// A node whose agent says DCGM does not answer it cannot start the
// diagnostic, so the step is not sent at all: its failure would count as a
// failed repair and move the incident to a more disruptive playbook.
func TestRunDiagIsNotSentWhenDCGMDoesNotAnswerTheAgent(t *testing.T) {
	for _, reason := range []string{
		types.ReasonDCGMNotAvailable,
		types.ReasonDCGMAttestationUnavailable,
		// What an agent of an earlier release reports with no client.
		types.ReasonPrefixDCGMVersionProbe + "dcgmi --version: fork/exec /usr/bin/dcgmi: no such file or directory",
		types.ReasonPrefixDCGMDiscoveryProbe + "dcgmi discovery -l: exit status 255",
	} {
		t.Run(reason, func(t *testing.T) {
			c, st, inc, book, calls := diagFixture(t, types.ActionResult{OK: true})
			putNVIDIAReport(t, st, time.Now().UTC(), reason)
			ctx := context.Background()
			if err := c.startStep(ctx, inc, &book.Steps[0], "test-approver"); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != types.StateNeedsHuman || got.Playbook != book.Name {
				t.Fatalf("incident = %s in %s, want NEEDS_HUMAN in %s", got.State, got.Playbook, book.Name)
			}
			if n := calls.Load(); n != 0 {
				t.Fatalf("actuator called %d times, want the step not sent", n)
			}
			checkOperatorText(t, needsHumanMessage(t, c), inc.ID)
		})
	}
}

// A node whose agent says its DCGM client did not start is handed over the
// same way, but the check names the client and its libraries, not the host
// engine, and the client's error stays in the agent log.
func TestRunDiagIsNotSentWhenTheAgentsDCGMClientDidNotStart(t *testing.T) {
	c, st, inc, book, calls := diagFixture(t, types.ActionResult{OK: true})
	putNVIDIAReport(t, st, time.Now().UTC(), types.ReasonDCGMVersionClientNotStarted)
	ctx := context.Background()
	if err := c.startStep(ctx, inc, &book.Steps[0], "test-approver"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateNeedsHuman || got.Playbook != book.Name {
		t.Fatalf("incident = %s in %s, want NEEDS_HUMAN in %s", got.State, got.Playbook, book.Name)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("actuator called %d times, want the step not sent", n)
	}
	message := needsHumanMessage(t, c)
	checkOperatorText(t, message, inc.ID)
	for _, want := range []string{"its DCGM client did not start", "spec.agent.hostTooling.libDirs", "Check the agent log for the probe error"} {
		if !strings.Contains(message, want) {
			t.Fatalf("handover = %q, want %q", message, want)
		}
	}
	for _, leak := range []string{"does not answer", "host engine", "exit status", "libgcc_s", "/host/nvidia"} {
		if strings.Contains(message, leak) {
			t.Fatalf("handover %q names %q", message, leak)
		}
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var causes []string
	for _, entry := range trail {
		if cause, ok := entry.Params["cause"]; ok {
			causes = append(causes, cause)
		}
	}
	if want := "a fresh NVIDIA report from the node says the agent's DCGM client did not start"; !slices.Contains(causes, want) {
		t.Fatalf("audit causes = %q, want %q", causes, want)
	}
}

// Without fresh evidence that DCGM does not answer, the step is sent as
// before; an agent that has no client then refuses it.
func TestRunDiagIsSentWithoutEvidenceThatDCGMDoesNotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report func(*testing.T, *sqlite.Store)
	}{
		{"no report", func(*testing.T, *sqlite.Store) {}},
		{"stale report", func(t *testing.T, st *sqlite.Store) {
			putNVIDIAReport(t, st, time.Now().UTC().Add(-2*verifyEvidenceMaxAge), types.ReasonDCGMNotAvailable)
		}},
		{"DCGM answered with a different GPU count", func(t *testing.T, st *sqlite.Store) {
			putNVIDIAReport(t, st, time.Now().UTC(), "DCGM discovery found 7 GPUs, nvidia-smi inventory found 8")
		}},
		{"attested", func(t *testing.T, st *sqlite.Store) { putNVIDIAReport(t, st, time.Now().UTC()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, inc, book, calls := diagFixture(t, types.ActionResult{OK: true})
			tc.report(t, st)
			ctx := context.Background()
			if err := c.startStep(ctx, inc, &book.Steps[0], "test-approver"); err != nil {
				t.Fatal(err)
			}
			got := waitForIncident(t, st, inc.ID, func(i *types.Incident) bool { return calls.Load() == 1 && !c.isInFlight(i.ID) })
			if got.State == types.StateNeedsHuman {
				t.Fatalf("incident went to NEEDS_HUMAN without evidence that DCGM does not answer")
			}
		})
	}
}

// A dry run sends nothing, so there is nothing to refuse.
func TestRunDiagDryRunIsNotHandedOver(t *testing.T) {
	c, st, inc, book, _ := diagFixture(t, types.ActionResult{OK: true})
	putNVIDIAReport(t, st, time.Now().UTC(), types.ReasonDCGMNotAvailable)
	ctx := context.Background()
	inc.DryRun = true
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if unavailable, _ := c.dcgmDiagnosticUnavailable(ctx, inc, &book.Steps[0]); unavailable {
		t.Fatal("a dry run must not be handed over for missing DCGM")
	}
}

// An agent that has no DCGM client refuses the step with its own code. That
// is not a failed repair: the incident stops for a person instead of moving
// to the next playbook. A diagnostic that ran and failed still escalates.
func TestRunDiagRefusalHandsOverAndAFailureEscalates(t *testing.T) {
	for _, tc := range []struct {
		name         string
		result       types.ActionResult
		wantState    types.IncidentState
		wantPlaybook string
	}{
		{"agent has no DCGM client",
			types.ActionResult{OK: false, Error: types.NoDCGMClientMessage, Refusal: types.RefusalNoDCGMClient},
			types.StateNeedsHuman, "diagnose"},
		{"diagnostic ran and failed",
			types.ActionResult{OK: false, Error: "dcgmi diag -r 1: exit status 226", Output: "Memory: Fail"},
			types.StateEvaluating, "hammer"},
		{"agent predates the refusal code",
			types.ActionResult{OK: false, Error: "dcgmi diag -r 1: fork/exec /usr/bin/dcgmi: no such file or directory"},
			types.StateEvaluating, "hammer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, inc, book, _ := diagFixture(t, tc.result)
			ctx := context.Background()
			inc.State = types.StateExecuting
			if err := st.UpdateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.runStep(ctx, c.currentEngine(), inc, &book.Steps[0])
			got, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.wantState || got.Playbook != tc.wantPlaybook {
				t.Fatalf("incident = %s in %s, want %s in %s", got.State, got.Playbook, tc.wantState, tc.wantPlaybook)
			}
			if tc.wantState == types.StateNeedsHuman {
				checkOperatorText(t, needsHumanMessage(t, c), inc.ID)
			}
		})
	}
}

func TestDiagnosticNeverStartedReadsOnlyTheCode(t *testing.T) {
	diag := &playbook.Step{Name: "diag", Action: "agent.run_diag"}
	reset := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	refused := &types.ActionResult{Refusal: types.RefusalNoDCGMClient}
	if !diagnosticNeverStarted(diag, refused) {
		t.Fatal("a run_diag refusal must read as a diagnostic that never started")
	}
	for name, ok := range map[string]bool{
		"other step":   diagnosticNeverStarted(reset, refused),
		"no result":    diagnosticNeverStarted(diag, nil),
		"prose only":   diagnosticNeverStarted(diag, &types.ActionResult{Error: types.NoDCGMClientMessage}),
		"another code": diagnosticNeverStarted(diag, &types.ActionResult{Refusal: types.RefusalNotIdle}),
	} {
		if ok {
			t.Fatalf("%s: read as a diagnostic that never started", name)
		}
	}
}
