// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// resumeFixture is a store that outlives the controller processes a test
// starts over it, as the database outlives a controller restart.
type resumeFixture struct {
	t    *testing.T
	st   store.Store
	sink store.EventSink
	db   *sql.DB
	pg   bool
	book *playbook.Playbook
	// next are the other playbooks of the next controller's configuration.
	next []*playbook.Playbook
	mode recoverymode.Mode
	plat platform.Platform
	// dryRun is the install's dry-run setting of the next controller.
	dryRun bool
	// paused is whether automation is paused for the next controller.
	paused bool
}

// onEachStore runs fn on SQLite and, with a DSN set, on PostgreSQL.
func onEachStore(t *testing.T, book *playbook.Playbook, mode recoverymode.Mode, fn func(t *testing.T, f *resumeFixture)) {
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		f := &resumeFixture{t: t, st: st, sink: st, db: st.SQL, book: book, mode: mode}
		f.seed()
		fn(t, f)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(context.Background(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		f := &resumeFixture{t: t, st: st, sink: st, db: st.SQL, pg: true, book: book, mode: mode}
		f.seed()
		fn(t, f)
	})
}

func (f *resumeFixture) seed() {
	ctx := context.Background()
	if err := f.st.UpsertNode(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.CreateIncident(ctx, rigIncident()); err != nil {
		f.t.Fatal(err)
	}
}

// controller is a controller process started over the fixture's store.
func (f *resumeFixture) controller() (*Controller, *recordingNotifier) {
	f.t.Helper()
	books := map[string]*playbook.Playbook{f.book.Name: f.book}
	for _, b := range f.next {
		books[b.Name] = b
	}
	engine, err := playbook.NewEngine(books, []playbook.Policy{
		{Name: "rig", Class: types.ClassFellOffBus, Playbook: f.book.Name, Mode: f.mode},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	notifier := &recordingNotifier{}
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1, DryRun: f.dryRun})
	if f.paused {
		gate.Pause()
	}
	c := New(f.st, f.sink, engine, gate,
		nil, f.plat, agentrpc.New(f.st, 0), notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := c.RebuildGateOccupancy(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	return c, notifier
}

// startThenDie starts the incident's step on c and, once ready returns,
// ends c as a controller process that dies mid-step.
func (f *resumeFixture) startThenDie(c *Controller, approve bool, ready func(inc *types.Incident)) *types.Incident {
	f.t.Helper()
	stepCtx, kill := context.WithCancel(context.Background())
	defer kill()
	c.reconcile(stepCtx)
	if approve {
		f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if err := c.DecideApproval(stepCtx, "inc-rig", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			f.t.Fatal(err)
		}
		c.reconcile(stepCtx)
	}
	ready(f.wait(func(i *types.Incident) bool { return i.State == types.StateExecuting }))
	kill()
	f.dead(c)
	return f.get()
}

// dead waits until c runs no step of the incident.
func (f *resumeFixture) dead(c *Controller) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.isInFlight("inc-rig") {
		if time.Now().After(deadline) {
			f.t.Fatal("the step goroutine never exited")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// queued waits until the incident's step has queued its action.
func (f *resumeFixture) queued(inc *types.Incident) *types.QueuedAction {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if a, err := f.st.GetAction(context.Background(), actionID(inc)); err == nil {
			return a
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the step never queued its action")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *resumeFixture) get() *types.Incident {
	f.t.Helper()
	inc, err := f.st.GetIncident(context.Background(), "inc-rig")
	if err != nil {
		f.t.Fatal(err)
	}
	return inc
}

func (f *resumeFixture) wait(ok func(*types.Incident) bool) *types.Incident {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		inc := f.get()
		if ok(inc) {
			return inc
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timeout waiting for the incident; state=%s step=%d", inc.State, inc.StepIndex)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *resumeFixture) action(id string) *types.QueuedAction {
	f.t.Helper()
	a, err := f.st.GetAction(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// entries are the incident's audit entries with the given action.
func (f *resumeFixture) entries(action string) []*types.AuditEntry {
	f.t.Helper()
	trail, err := f.st.AuditTrail(context.Background(), "inc-rig")
	if err != nil {
		f.t.Fatal(err)
	}
	var out []*types.AuditEntry
	for _, e := range trail {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// handedOver is the result of the incident's move to NEEDS_HUMAN.
func (f *resumeFixture) handedOver() string {
	f.t.Helper()
	trail, err := f.st.AuditTrail(context.Background(), "inc-rig")
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range trail {
		if e.ToState == types.StateNeedsHuman && e.FromState != types.StateNeedsHuman {
			return e.Result
		}
	}
	f.t.Fatal("the incident was not handed over")
	return ""
}

// backdate moves the step's start back by d.
func (f *resumeFixture) backdate(d time.Duration) {
	f.t.Helper()
	inc := f.get()
	inc.StateChangedAt = inc.StateChangedAt.Add(-d)
	if err := f.st.UpdateIncident(context.Background(), inc); err != nil {
		f.t.Fatal(err)
	}
}

// endLease ends the lease of an action, as time does for an agent that
// took it and went silent.
func (f *resumeFixture) endLease(id string) {
	f.t.Helper()
	q := `UPDATE actions SET lease_expires_at_ns=? WHERE id=?`
	if f.pg {
		q = `UPDATE actions SET lease_expires_at_ns=$1 WHERE id=$2`
	}
	if _, err := f.db.ExecContext(context.Background(), q, time.Now().Add(-time.Second).UnixNano(), id); err != nil {
		f.t.Fatal(err)
	}
}

// claim is one poll of an agent on node n1 with boot through c's backend.
func claim(t *testing.T, c *Controller, boot string) *types.QueuedAction {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/agents/actions", nil)
	req.Header.Set(types.AgentBootIDHeader, boot)
	queued, err := c.NextAction(req, "n1")
	if err != nil {
		t.Fatal(err)
	}
	return queued
}

func answer(t *testing.T, c *Controller, boot string, queued *types.QueuedAction, ok bool) {
	t.Helper()
	post := httptest.NewRequest("POST", "/api/v1/agents/actions/result", nil)
	post.Header.Set(types.AgentBootIDHeader, boot)
	res := types.ActionResult{ActionID: queued.Action.ID, OK: ok, Output: "rig output", Error: "rig error"}
	if err := c.CompleteAction(post, "n1", queued.Action.ID, queued.LeaseToken, res); err != nil {
		t.Fatal(err)
	}
}

var diagBook = &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
	{Name: "diag", Action: "agent.run_diag"},
}}

// A controller that restarts while an agent step's action waits in the
// queue resumes the step: it asks for no approval again, the agent runs the
// action once, and the step ends with its result.
func TestRestartResumesAQueuedAgentStep(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c1, n1 := f.controller()
		started := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
		asked := len(n1.approvals)

		c2, n2 := f.controller()
		agent := &rigAgent{c: c2, node: "n1", bootID: "boot-1"}
		agent.serve(t)
		c2.reconcile(context.Background())
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })

		agent.mu.Lock()
		defer agent.mu.Unlock()
		if len(agent.executed) != 1 || agent.executed[0].ID != actionID(started) {
			t.Fatalf("agent ran %+v, want the queued action once", agent.executed)
		}
		if len(n2.approvals) != 0 {
			t.Fatalf("the restarted controller asked for approval %d times, want none (first controller asked %d)", len(n2.approvals), asked)
		}
		if got := f.entries("resume"); len(got) != 1 || got[0].Params["action_id"] != actionID(started) {
			t.Fatalf("resume entries = %+v, want one naming the action", got)
		}
		if got := f.entries("recover"); len(got) != 0 {
			t.Fatalf("the step was walked back: %+v", got)
		}
	})
}

// An Automatic policy runs no agent step (ValidatePolicyActions), so a
// restart during an Automatic step is a restart during a platform step:
// the step is walked back and run again, as before.
func TestARestartDuringAnAutomaticStepWalksItBack(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "drain", Action: "platform.drain"},
	}}
	onEachStore(t, book, recoverymode.Automatic, func(t *testing.T, f *resumeFixture) {
		blocking := &hangingDrain{}
		f.plat = blocking
		c1, _ := f.controller()
		f.startThenDie(c1, false, func(*types.Incident) { f.called(&blocking.basePlatform, "drain n1") })

		after := &basePlatform{}
		f.plat = after
		c2, _ := f.controller()
		ctx := context.Background()
		c2.reconcile(ctx)
		c2.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if !slices.Contains(after.Calls(), "drain n1") {
			t.Fatalf("the restarted controller did not run the drain again: %v", after.Calls())
		}
		if len(f.entries("recover")) != 1 || len(f.entries("resume")) != 0 {
			t.Fatalf("recover entries %d, resume entries %d; want one and none", len(f.entries("recover")), len(f.entries("resume")))
		}
	})
}

// hangingDrain is a platform whose drain hangs until its step ends.
type hangingDrain struct{ basePlatform }

func (p *hangingDrain) Drain(ctx context.Context, node string, _ platform.DrainOptions) error {
	p.record(ctx, "drain "+node)
	<-ctx.Done()
	return ctx.Err()
}

// called waits until the platform has seen call.
func (f *resumeFixture) called(p *basePlatform, call string) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(p.Calls(), call) {
		if time.Now().After(deadline) {
			f.t.Fatalf("the platform never saw %q", call)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A second restart during a resumed step resumes it again, from the same
// start, and the agent still runs the action once.
func TestASecondRestartResumesTheStepAgain(t *testing.T) {
	onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		c1, _ := f.controller()
		started := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })

		c2, _ := f.controller()
		ctx2, kill2 := context.WithCancel(context.Background())
		c2.reconcile(ctx2)
		if !c2.isInFlight("inc-rig") {
			t.Fatal("the first restart did not resume the step")
		}
		kill2()
		f.dead(c2)
		if got := f.get(); got.State != types.StateExecuting || !got.StateChangedAt.Equal(started.StateChangedAt) {
			t.Fatalf("after the second restart the incident is %s since %v, want EXECUTING since the step's start %v", got.State, got.StateChangedAt, started.StateChangedAt)
		}

		c3, n3 := f.controller()
		agent := &rigAgent{c: c3, node: "n1", bootID: "boot-1"}
		agent.serve(t)
		c3.reconcile(context.Background())
		f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
		agent.mu.Lock()
		defer agent.mu.Unlock()
		if len(agent.executed) != 1 {
			t.Fatalf("agent ran %d actions, want one", len(agent.executed))
		}
		if len(n3.approvals) != 0 || len(f.entries("resume")) != 2 {
			t.Fatalf("approvals %d, resume entries %d; want none and two", len(n3.approvals), len(f.entries("resume")))
		}
	})
}

// A resumed step's timeout counts from the step's start. Past it, the step
// ends as one that timed out and its unclaimed action is withdrawn; a result
// already queued still ends the step, with no second request.
func TestAResumedStepPastItsTimeout(t *testing.T) {
	t.Run("unclaimed", func(t *testing.T) {
		onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
			c1, _ := f.controller()
			started := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
			f.backdate(24 * time.Hour)

			c2, _ := f.controller()
			c2.reconcile(context.Background())
			f.wait(func(i *types.Incident) bool { return i.State.Halted() })
			f.dead(c2)
			if q := claim(t, c2, "boot-1"); q != nil {
				t.Fatalf("an agent was given %s after the step timed out", q.Action.ID)
			}
			if a := f.action(actionID(started)); !a.Cancelled || a.Attempts != 0 {
				t.Fatalf("action = %+v, want withdrawn untaken", a)
			}
			withdrawn := f.entries("withdraw-action")
			if len(withdrawn) != 1 || withdrawn[0].Result != "Action "+actionID(started)+" (run_diag) of step diag was withdrawn before any agent took it." {
				t.Fatalf("withdraw entries = %+v", withdrawn)
			}
		})
	})
	t.Run("answered", func(t *testing.T) {
		onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
			c1, _ := f.controller()
			f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
			c2, _ := f.controller()
			taken := claim(t, c2, "boot-1")
			if taken == nil {
				t.Fatal("the queued action was not given to the agent")
			}
			answer(t, c2, "boot-1", taken, true)
			if len(f.entries("late-result")) != 0 {
				t.Fatal("a result the step still waits for was recorded as late")
			}
			f.backdate(24 * time.Hour)

			c2.reconcile(context.Background())
			f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
			if a := f.action(taken.Action.ID); a.Attempts != 1 {
				t.Fatalf("action attempts = %d, want the one run", a.Attempts)
			}
		})
	})
}

// A step that would not start now is not resumed: where the node was
// paused, the install or the policy was set to dry-run, or the playbook
// changed the step during the restart, the step is walked back, and an
// action no agent has taken is withdrawn with it.
func TestARestartWithdrawsAnUntakenActionTheStepWouldNotQueueNow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *resumeFixture)
	}{
		{"node paused", func(f *resumeFixture) { f.pauseNode() }},
		{"automation paused", func(f *resumeFixture) { f.paused = true }},
		{"install dry-run", func(f *resumeFixture) { f.dryRun = true }},
		{"policy dry-run", func(f *resumeFixture) { f.mode = recoverymode.DryRun }},
		{"step changed", func(f *resumeFixture) {
			f.book = &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
				{Name: "diag", Action: "agent.run_diag", Params: map[string]string{"diag_level": "3"}},
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				c1, _ := f.controller()
				started := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })
				id := actionID(started)
				tc.change(f)

				c2, _ := f.controller()
				c2.reconcile(context.Background())
				f.wait(func(i *types.Incident) bool { return i.State != types.StateExecuting })
				f.dead(c2)
				if a := f.action(id); !a.Cancelled || a.Attempts != 0 {
					t.Fatalf("action = %+v, want withdrawn untaken", a)
				}
				if w := f.entries("withdraw-action"); len(w) != 1 || w[0].Params["action_id"] != id {
					t.Fatalf("withdraw entries = %+v", w)
				}
				if len(f.entries("recover")) != 1 || len(f.entries("resume")) != 0 {
					t.Fatalf("recover entries %d, resume entries %d; want one and none", len(f.entries("recover")), len(f.entries("resume")))
				}
				if q := claim(t, c2, "boot-1"); q != nil && q.Action.ID == id {
					t.Fatalf("an agent was given the withdrawn action %s", id)
				}
			})
		})
	}
}

// An action an agent has already taken is waited for though the node or
// automation was paused during the restart: withdrawing it would not stop
// the agent, and its result ends the step.
func TestARestartWaitsForATakenActionUnderAPause(t *testing.T) {
	for name, pause := range map[string]func(f *resumeFixture){
		"node paused":       func(f *resumeFixture) { f.pauseNode() },
		"automation paused": func(f *resumeFixture) { f.paused = true },
	} {
		t.Run(name, func(t *testing.T) {
			onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				c1, _ := f.controller()
				var taken *types.QueuedAction
				f.startThenDie(c1, true, func(inc *types.Incident) {
					f.queued(inc)
					if taken = claim(t, c1, "boot-1"); taken == nil {
						t.Fatal("the agent was not given the action")
					}
				})
				pause(f)

				c2, _ := f.controller()
				c2.reconcile(context.Background())
				if len(f.entries("resume")) != 1 {
					t.Fatal("the step with a taken action was not resumed")
				}
				answer(t, c2, "boot-1", taken, true)
				f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
				if len(f.entries("withdraw-action")) != 0 || len(f.entries("late-result")) != 0 {
					t.Fatal("the taken action was withdrawn or its result recorded as late")
				}
			})
		})
	}
}

// An action an agent has taken is not simulated after a restart that set
// the install to dry-run: the agent ran it or may have, so the step waits for
// its result and records it as run, whether the result came before the
// restart or after. A policy set to dry-run then reaches no open incident;
// its case guards that the step still records the action as run.
func TestARestartUnderDryRunRecordsATakenActionAsRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *resumeFixture)
	}{
		{"install dry-run", func(f *resumeFixture) { f.dryRun = true }},
		{"policy dry-run", func(f *resumeFixture) { f.mode = recoverymode.DryRun }},
	} {
		for _, answered := range []bool{true, false} {
			name := tc.name + "/answered after the restart"
			if answered {
				name = tc.name + "/answered before the restart"
			}
			t.Run(name, func(t *testing.T) {
				onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
					c1, _ := f.controller()
					var taken *types.QueuedAction
					f.startThenDie(c1, true, func(inc *types.Incident) {
						f.queued(inc)
						if taken = claim(t, c1, "boot-1"); taken == nil {
							t.Fatal("the agent was not given the action")
						}
					})
					if answered {
						answer(t, c1, "boot-1", taken, true)
					}
					tc.change(f)

					c2, _ := f.controller()
					c2.reconcile(context.Background())
					if len(f.entries("resume")) != 1 {
						t.Fatal("the step with a taken action was not resumed")
					}
					if !answered {
						answer(t, c2, "boot-1", taken, true)
					}
					f.wait(func(i *types.Incident) bool { return i.State == types.StateVerifying })
					f.dead(c2)
					want := auditStepOutcomeResult("agent.run_diag", false, true)
					var outcome *types.AuditEntry
					for _, e := range f.entries("diag") {
						if strings.HasPrefix(e.Result, auditSimulatingPrefix) || strings.HasPrefix(e.Result, types.DryRunPrefix) {
							t.Fatalf("step entry %q says the action was simulated", e.Result)
						}
						if e.Result == want {
							outcome = e
						}
					}
					if outcome == nil || outcome.DryRun {
						t.Fatalf("outcome entry = %+v, want %q not dry-run", outcome, want)
					}
					if len(f.entries("withdraw-action")) != 0 || len(f.entries("recover")) != 0 {
						t.Fatal("the taken action was withdrawn or its step walked back")
					}
				})
			})
		}
	}
}

// heldAtRestart are the holds under which a restarted controller would not
// start a step, each set or lifted for the next controller.
var heldAtRestart = []struct {
	name string
	set  func(f *resumeFixture, on bool)
}{
	{"install dry-run", func(f *resumeFixture, on bool) { f.dryRun = on }},
	{"node paused", func(f *resumeFixture, on bool) { f.setNodePaused(on) }},
	{"automation paused", func(f *resumeFixture, on bool) { f.paused = on }},
	{"policy dry-run", func(f *resumeFixture, on bool) {
		f.mode = recoverymode.Approval
		if on {
			f.mode = recoverymode.DryRun
		}
	}},
}

// restartHeldAfterLeaseEnded starts the incident's step, lets the agent
// take its action, and ends the controller and then the action's lease; the
// next controller, under the hold, recovers the incident until it leaves
// EXECUTING. It returns the action's ID and the incident.
func (f *resumeFixture) restartHeldAfterLeaseEnded(set func(f *resumeFixture, on bool)) (string, *types.Incident, *recordingNotifier) {
	f.t.Helper()
	c1, _ := f.controller()
	started := f.startThenDie(c1, true, func(inc *types.Incident) {
		f.queued(inc)
		if claim(f.t, c1, "boot-1") == nil {
			f.t.Fatal("the agent was not given the action")
		}
	})
	id := actionID(started)
	f.endLease(id)
	set(f, true)

	c2, n2 := f.controller()
	c2.reconcile(context.Background())
	inc := f.wait(func(i *types.Incident) bool { return i.State != types.StateExecuting })
	f.dead(c2)
	if len(f.entries("resume")) != 0 || len(f.entries("recover")) != 0 {
		f.t.Fatalf("resume entries %d, recover entries %d; want none", len(f.entries("resume")), len(f.entries("recover")))
	}
	if a := f.action(id); !a.Cancelled || a.Attempts != 1 {
		f.t.Fatalf("action = %+v, want withdrawn after one hand-out", a)
	}
	if q := claim(f.t, c2, "boot-1"); q != nil {
		f.t.Fatalf("an agent was given %s under the hold", q.Action.ID)
	}
	return id, inc, n2
}

// Where the step would not start after a restart, a step whose action an
// agent took and did not answer before its lease ended fails, once, with a
// sentence true of every hold: its action may have run, so it is withdrawn,
// not given out again and not recorded as simulated, and no approval is
// asked for the step, under the hold or once it is lifted.
func TestARestartFailsATakenStepWhoseLeaseEndedWhereTheStepWouldNotStart(t *testing.T) {
	for _, tc := range heldAtRestart {
		t.Run(tc.name, func(t *testing.T) {
			onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				_, inc, n2 := f.restartHeldAfterLeaseEnded(tc.set)
				if inc.State != types.StateNeedsHuman {
					t.Fatalf("state = %s, want NEEDS_HUMAN", inc.State)
				}
				f.failedOnce("diag", "agent.run_diag", errRestartHeldLeaseEnded)
				for _, e := range f.entries("diag") {
					if strings.HasPrefix(e.Result, auditSimulatingPrefix) || strings.HasPrefix(e.Result, types.DryRunPrefix) || e.DryRun {
						t.Fatalf("step entry %+v says the action was simulated", e)
					}
				}

				tc.set(f, false)
				c3, n3 := f.controller()
				ctx := context.Background()
				c3.reconcile(ctx)
				c3.reconcile(ctx)
				f.dead(c3)
				if s := f.get().State; s != types.StateNeedsHuman {
					t.Fatalf("state after the hold was lifted = %s, want NEEDS_HUMAN", s)
				}
				if got := approvalsAsked(n2) + approvalsAsked(n3); got != 0 {
					t.Fatalf("approvals asked after the restart = %d, want none", got)
				}
				if q := claim(t, c3, "boot-1"); q != nil {
					t.Fatalf("an agent was given %s after the hold was lifted", q.Action.ID)
				}
			})
		})
	}
}

// Such a step that reboots the node goes to a person as any reboot whose
// outcome is unknown, without escalating to a playbook its agent runs.
func TestARestartSendsAHeldRebootWhoseLeaseEndedToAPerson(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
	}, OnFailure: playbook.OnFailure{EscalateTo: "rig-next"}}
	for _, tc := range heldAtRestart {
		t.Run(tc.name, func(t *testing.T) {
			onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				f.next = []*playbook.Playbook{{Name: "rig-next", Target: "node", Steps: diagBook.Steps}}
				_, inc, _ := f.restartHeldAfterLeaseEnded(tc.set)
				if inc.State != types.StateNeedsHuman || inc.Playbook != "rig" || len(f.entries("escalate")) != 0 {
					t.Fatalf("state %s, playbook %s, escalate entries %d; want NEEDS_HUMAN without escalation", inc.State, inc.Playbook, len(f.entries("escalate")))
				}
				f.failedOnce("reboot", "agent.reboot", errRestartHeldLeaseEnded)
				q := f.entries("quarantine")
				if len(q) != 1 || !strings.Contains(q[0].Result, "cannot confirm whether the reboot ran") {
					t.Fatalf("quarantine entries = %+v, want the unknown-outcome hand-over", q)
				}
			})
		})
	}
}

func (f *resumeFixture) pauseNode() {
	f.t.Helper()
	f.setNodePaused(true)
}

func (f *resumeFixture) setNodePaused(on bool) {
	f.t.Helper()
	ctx := context.Background()
	n, err := f.st.GetNode(ctx, "n1")
	if err != nil {
		f.t.Fatal(err)
	}
	n.Paused = on
	if err := f.st.UpsertNode(ctx, n); err != nil {
		f.t.Fatal(err)
	}
}

// What an earlier release did on a restart mid-step: walk the incident back
// to EVALUATING, from where the step asks for its approval again. The
// rejection or the expiry of that second round must not leave the queued
// action to an agent, and must not say the step did not run when an agent
// had taken it.
func TestAWalkBackAfterARestartWithdrawsTheStepsAction(t *testing.T) {
	for _, tc := range []struct {
		name     string
		claimed  bool
		rejected bool
	}{
		{"pending/rejected", false, true},
		{"pending/expired", false, false},
		{"claimed/rejected", true, true},
		{"claimed/expired", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onEachStore(t, diagBook, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				c1, _ := f.controller()
				var taken *types.QueuedAction
				started := f.startThenDie(c1, true, func(inc *types.Incident) {
					f.queued(inc)
					if tc.claimed {
						if taken = claim(t, c1, "boot-1"); taken == nil {
							t.Fatal("the agent was not given the action")
						}
					}
				})
				id := actionID(started)

				c2, n2 := f.controller()
				ctx := context.Background()
				if err := c2.transition(ctx, f.get(), types.StateEvaluating, "system", "recover",
					"controller restarted mid-step; re-evaluating (idempotent action IDs)", nil); err != nil {
					t.Fatal(err)
				}
				c2.reconcile(ctx)
				f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
				if tc.rejected {
					if err := c2.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalRejected, 0, "", ""); err != nil {
						t.Fatal(err)
					}
				} else {
					c2.SetTimings(0, time.Nanosecond)
				}
				c2.reconcile(ctx)
				f.wait(func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })

				said := f.handedOver()
				n2.mu.Lock()
				last := n2.events[len(n2.events)-1].Message
				n2.mu.Unlock()
				if last != said {
					t.Fatalf("notification %q, handover %q: want the same text", last, said)
				}
				mayHaveRun := "the agent on node n1 had taken its action " + id + " before the controller restarted and has not answered, so it may have run."
				if !tc.claimed {
					if a := f.action(id); !a.Cancelled {
						t.Fatalf("the walk-back left the pending action %+v", a)
					}
					if w := f.entries("withdraw-action"); len(w) != 1 || !strings.Contains(w[0].Result, "withdrawn before any agent took it") {
						t.Fatalf("withdraw entries = %+v", w)
					}
					if q := claim(t, c2, "boot-1"); q != nil {
						t.Fatalf("an agent was given %s after the walk-back", q.Action.ID)
					}
					if strings.Contains(said, "had taken") {
						t.Fatalf("handover %q says an agent took an action none took", said)
					}
					return
				}
				if !strings.Contains(said, "did not run it again, but "+mayHaveRun) && !strings.Contains(said, "did not run the step again, but "+mayHaveRun) {
					t.Fatalf("handover %q does not say the agent had taken the action", said)
				}
				if tc.rejected {
					// The lease of the silent agent ends: no other boot is
					// given the action of a step that is no longer running.
					f.endLease(id)
					if q := claim(t, c2, "boot-2"); q != nil {
						t.Fatalf("boot-2 was given %s of a handed-over incident", q.Action.ID)
					}
					return
				}
				// The agent answers after the step ended.
				answer(t, c2, "boot-1", taken, false)
				late := f.entries("late-result")
				if len(late) != 1 {
					t.Fatalf("late-result entries = %+v, want one", late)
				}
				want := map[string]string{"action_id": id, "outcome": "failed", "step": "diag"}
				if !mapsEqual(late[0].Params, want) || strings.Contains(late[0].Result, "rig error") {
					t.Fatalf("late-result entry = %+v", late[0])
				}
			})
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A platform step is still walked back after a restart. Its rejection then
// says that the step had started.
func TestARejectedPlatformStepSaysItHadStarted(t *testing.T) {
	book := &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "drain", Action: "platform.drain", Approval: "required"},
	}}
	onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		blocking := &hangingDrain{}
		f.plat = blocking
		c1, _ := f.controller()
		f.startThenDie(c1, true, func(*types.Incident) { f.called(&blocking.basePlatform, "drain n1") })

		f.plat = &basePlatform{}
		c2, n2 := f.controller()
		ctx := context.Background()
		c2.reconcile(ctx)
		c2.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if err := c2.DecideApproval(ctx, "inc-rig", "alice", "cli", types.ApprovalRejected, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		c2.reconcile(ctx)
		f.wait(func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })
		said := f.handedOver()
		if !strings.HasPrefix(said, "The operator rejected step drain. KubeNeuron did not run it again, but the controller had started it before the restart.") {
			t.Fatalf("handover = %q", said)
		}
		n2.mu.Lock()
		defer n2.mu.Unlock()
		if n2.events[len(n2.events)-1].Message != said {
			t.Fatal("the notification is not the handover text")
		}
	})
}

// The claim gives an action stamped with an incident only while the
// incident is in EXECUTING, which holds because only the agent step stamps
// one: a new site that queues an incident's action outside its step would
// need the claim reconsidered.
func TestOnlyTheAgentStepQueuesAnIncidentsAction(t *testing.T) {
	root := filepath.Join("..", "..")
	var sites []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "web", ".tools", "storetest":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isActionType(lit.Type, file.Name.Name) {
					return true
				}
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "IncidentID" {
							sites = append(sites, filepath.ToSlash(rel)+":"+fn.Name.Name)
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"internal/controller/execution.go:executeAgentStep"}
	if !slices.Equal(sites, want) {
		t.Fatalf("types.Action literals that set IncidentID: %v, want %v", sites, want)
	}
}

func isActionType(expr ast.Expr, pkg string) bool {
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		x, ok := t.X.(*ast.Ident)
		return ok && x.Name == "types" && t.Sel.Name == "Action"
	case *ast.Ident:
		return pkg == "types" && t.Name == "Action"
	}
	return false
}

// A step may have the name recover, and the row that ends it has the action of
// the row that sends a step back after a controller restart. Only the second
// says that the controller restarted.
func TestAFinishedStepNamedRecoverIsNoRestart(t *testing.T) {
	base := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ name, step, result, want string }{
		{"finished", stepRecoverAction, types.StepCompleteNote, ""},
		{"restarted", stepRecoverAction, stepRecoverResult, "the controller had started it before the restart"},
		{"restarted, another name", "drain", stepRecoverResult, "the controller had started it before the restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, inc, _ := checkpointFixture(t, nil, enabledPolicy())
			got, err := c.startedBeforeRestart(t.Context(), inc, tc.step, []*types.AuditEntry{
				moved(base, 0, types.StateEvaluating, types.StateExecuting, tc.step, auditStepStartResult("platform.drain"), ""),
				moved(base, time.Minute, types.StateExecuting, types.StateEvaluating, stepRecoverAction, tc.result, ""),
			})
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
