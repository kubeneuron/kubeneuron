// SPDX-License-Identifier: Apache-2.0

//go:build agentskew

package controller

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The steps of this tree's controller with the agent of SKEW_AGENT, which
// may be of an earlier release. SKEW_AGENT_RELEASE says which: "current" for
// an agent of this tree, anything else for an earlier one. These tests are
// not built in the tree of an earlier release.

func skewCurrentAgent() bool { return os.Getenv("SKEW_AGENT_RELEASE") == "current" }

// skewStep runs step as the incident's step on node-a, in playbook book of
// the engine c has, and returns the incident.
func skewStep(t *testing.T, c *Controller, st *storesqlite.Store, book string, step *playbook.Step) *types.Incident {
	t.Helper()
	ctx := context.Background()
	inc := resetIncident()
	inc.ID = "skew-" + strings.ReplaceAll(t.Name(), "/", "-")
	inc.Target.GPUUUID = ""
	inc.State, inc.RepairNodeUID, inc.Playbook = types.StateEvaluating, "node-uid-a", book
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := c.transitionWithRepairStep(ctx, mustIncident(t, st, inc.ID), types.StateExecuting, "system", step.Name, auditStepStartResult(step.Action), nil, step.Action, false); err != nil {
		t.Fatal(err)
	}
	c.runStep(ctx, c.runtime.Load().Engine, mustIncident(t, st, inc.ID), step)
	got := mustIncident(t, st, inc.ID)
	entries := trail(t, st, inc.ID)
	t.Logf("state=%s playbook=%s last=%s: %s", got.State, got.Playbook, entries[len(entries)-1].Action, entries[len(entries)-1].Result)
	return got
}

func lastResult(t *testing.T, st *storesqlite.Store, id string) string {
	t.Helper()
	entries := trail(t, st, id)
	return entries[len(entries)-1].Result
}

// A reboot on a node that is not armed. The agent of this release says that
// it did not start the reboot; an earlier one fails it without a code, so
// the controller cannot tell, and holds the node as for a reboot whose
// outcome is unknown.
func TestAgentSkewRefusedReboot(t *testing.T) {
	setSkewBoot(t, "00000000-0000-4000-8000-0000000000c1")
	c, st, url := skewController(t)
	withRebootLadder(t, c, "agent.run_diag")
	startSkewAgent(t, "SKEW_AGENT", url, "--enable-node-level-actions")
	waitRegistered(t, st, "00000000-0000-4000-8000-0000000000c1")

	got := skewStep(t, c, st, "reboot", &playbook.Step{Name: "reboot", Action: "agent.reboot", Timeout: playbook.Duration(time.Second)})
	want := "cannot confirm whether the reboot ran"
	if skewCurrentAgent() {
		want = "the agent did not start the reboot because"
	}
	if got.State != types.StateNeedsHuman || got.Playbook != "reboot" || !strings.Contains(lastResult(t, st, got.ID), want) {
		t.Fatalf("state=%s playbook=%s, want NEEDS_HUMAN in reboot saying %q", got.State, got.Playbook, want)
	}
	if free := startDrain(t, c, st, "skew-drain"); free != skewCurrentAgent() {
		t.Fatalf("another incident's drain started=%v", free)
	}
}

// A reboot that runs. The reboot command of hack/agent-skew changes the
// boot ID and ends the agent, as a real reboot does; the agent then starts
// again on the new boot.
func TestAgentSkewReboot(t *testing.T) {
	setSkewBoot(t, "00000000-0000-4000-8000-0000000000d1")
	c, st, url := skewController(t)
	withRebootLadder(t, c, "agent.run_diag")
	agent := startSkewAgent(t, "SKEW_AGENT", url, "--enable-node-level-actions", "--enable-destructive-actions",
		"--reboot-command", skewEnv(t, "SKEW_REBOOT")+" 00000000-0000-4000-8000-0000000000d2")
	waitRegistered(t, st, "00000000-0000-4000-8000-0000000000d1")
	go func() {
		// The node comes back: its agent starts again.
		<-agent.exited
		agent.start()
	}()

	got := skewStep(t, c, st, "reboot", &playbook.Step{Name: "reboot", Action: "agent.reboot", Timeout: playbook.Duration(20 * time.Second)})
	if got.State != types.StateVerifying || got.Playbook != "reboot" {
		t.Fatalf("state=%s playbook=%s, want VERIFYING in reboot", got.State, got.Playbook)
	}
	if boot := skewNode(t, st).BootID; boot != "00000000-0000-4000-8000-0000000000d2" {
		t.Fatalf("boot ID %s", boot)
	}
}

// A DCGM diagnostic on a node without a DCGM client. The agent of this
// release says the diagnostic did not start, and the incident goes to an
// operator; an earlier agent's failure counts as a failed repair.
func TestAgentSkewDiagnosticWithoutDCGM(t *testing.T) {
	setSkewBoot(t, "00000000-0000-4000-8000-0000000000e1")
	c, st, url := skewController(t)
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"diag": {Name: "diag", Target: "node", Steps: []playbook.Step{{Name: "diag", Action: "agent.run_diag"}},
			OnFailure: playbook.OnFailure{EscalateTo: "hammer"}},
		"hammer": {Name: "hammer", Target: "node", Steps: []playbook.Step{{Name: "drain", Action: "platform.drain"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := *c.runtime.Load()
	rc.Engine = engine
	c.runtime.Store(&rc)
	startSkewAgent(t, "SKEW_AGENT", url, "--enable-node-level-actions")
	waitRegistered(t, st, "00000000-0000-4000-8000-0000000000e1")

	got := skewStep(t, c, st, "diag", &playbook.Step{Name: "diag", Action: "agent.run_diag", Timeout: playbook.Duration(20 * time.Second)})
	if skewCurrentAgent() {
		if got.State != types.StateNeedsHuman || !strings.Contains(lastResult(t, st, got.ID), "the agent has no DCGM client") {
			t.Fatalf("state=%s playbook=%s, want NEEDS_HUMAN for a diagnostic that did not start", got.State, got.Playbook)
		}
		return
	}
	if got.Playbook != "hammer" {
		t.Fatalf("state=%s playbook=%s, want the escalation of rc.2", got.State, got.Playbook)
	}
}

// eventCount counts the events of the kernel log that the controller took
// as new, by the PCI address in their line.
type eventCount struct {
	store.EventSink
	mu    sync.Mutex
	fresh map[string]int
}

func (e *eventCount) WriteEvent(ctx context.Context, ev *types.AgentEvent) (bool, error) {
	fresh, err := e.EventSink.WriteEvent(ctx, ev)
	if fresh && err == nil {
		e.mu.Lock()
		e.fresh[ev.Raw]++
		e.mu.Unlock()
	}
	return fresh, err
}

func (e *eventCount) of(pci string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for raw, count := range e.fresh {
		if strings.Contains(raw, pci) {
			n += count
		}
	}
	return n
}

func writeKernelXID(t *testing.T) string {
	t.Helper()
	pci := fmt.Sprintf("%04x:3b:00", 0x1000+rand.IntN(0x8000))
	line := fmt.Sprintf("NVRM: Xid (PCI:%s): 79, pid=1, GPU has fallen off the bus.\n", pci)
	if err := os.WriteFile("/dev/kmsg", []byte(line), 0); err != nil {
		t.Fatal(err)
	}
	return pci
}

// An agent of this release that replaces an earlier one in the same boot
// starts at the earlier agent's kernel log cursor: it does not send again
// the faults that the earlier agent sent. Without that cursor it reads the
// kernel log of the last ten minutes, and sends them again: so the test
// can see a fault sent twice.
func TestAgentSkewKernelLogAfterUpgrade(t *testing.T) {
	if !skewCurrentAgent() {
		t.Skip("the upgrade is to an agent of this release")
	}
	for _, tc := range []struct {
		name   string
		cursor bool
		times  int
	}{
		{"with the earlier agent's cursor", true, 1},
		{"without a cursor", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.RemoveAll("/var/lib/kube-neuron"); err != nil {
				t.Fatal(err)
			}
			setSkewBoot(t, "00000000-0000-4000-8000-0000000000f1")
			c, st, url := skewController(t)
			events := &eventCount{EventSink: st, fresh: map[string]int{}}
			c.sink = events
			old := startSkewAgent(t, "SKEW_AGENT_EARLIER", url)
			waitRegistered(t, st, "00000000-0000-4000-8000-0000000000f1")
			before := writeKernelXID(t)
			skewWait(t, "the earlier agent's event", 30*time.Second, func() bool { return events.of(before) == 1 })
			old.stop()
			if !tc.cursor {
				if err := os.Remove("/var/lib/kube-neuron/kmsg-cursor.json"); err != nil {
					t.Fatal(err)
				}
			}

			startSkewAgent(t, "SKEW_AGENT", url)
			after := writeKernelXID(t)
			skewWait(t, "the new agent's event", 30*time.Second, func() bool { return events.of(after) == 1 })
			// A catch-up reads the kernel log before the fault written after
			// the agent started.
			if n := events.of(before); n != tc.times {
				t.Fatalf("the fault the earlier agent sent was taken %d times, want %d", n, tc.times)
			}
		})
	}
}
