// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// loggingActuator writes the actions the agent gets into the platform's call
// list, so that one list has the order of all that was done to the node.
type loggingActuator struct{ p *basePlatform }

func (loggingActuator) Name() string { return "logging" }
func (loggingActuator) Capabilities() []types.ActionType {
	return []types.ActionType{types.ActionGPUReset, types.ActionReboot, types.ActionCollectBundle}
}
func (loggingActuator) Healthy(context.Context, types.Node) error { return nil }
func (a loggingActuator) Execute(ctx context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	a.p.record(ctx, string(act.Type)+" "+node.Name)
	return &types.ActionResult{OK: true, Output: "ran"}, nil
}

// uncordonPlatform records the uncordons beside the cordons and drains.
type uncordonPlatform struct{ *resetlessPlatform }

func (p uncordonPlatform) ReleaseCordonOwners(ctx context.Context, node string, _ []string) (bool, int, error) {
	p.record(ctx, "uncordon "+node)
	return true, 0, nil
}

// switchedMode is one incident of node-a in a store that outlives the
// controllers of a test, while the installation's mode changes.
type switchedMode struct {
	t        *testing.T
	st       switchedStore
	books    map[string]*playbook.Playbook
	policies []playbook.Policy
	plat     uncordonPlatform
	profile  config.AcceleratorRuntimeProfile
	dryRun   bool
	c        *Controller
	notifier *recordingNotifier
}

// switchedStore is failoverStore with the reports of the agents.
type switchedStore interface {
	failoverStore
	store.AcceleratorReportStore
}

const switchedIncident = "inc-switched"

// onStores runs fn on SQLite and, with a DSN set, on PostgreSQL.
func onStores(t *testing.T, fn func(t *testing.T, st switchedStore)) {
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		fn(t, st)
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
		fn(t, st)
	})
}

// newSwitchedMode opens an incident that the named playbook repairs, with the
// installation in Enabled mode. No policy chooses the playbook: its own steps
// say which of them need an approval.
func newSwitchedMode(t *testing.T, st switchedStore, books map[string]*playbook.Playbook, book string) *switchedMode {
	t.Helper()
	f := &switchedMode{t: t, st: st, books: books, profile: testNVIDIAResetProfile(),
		plat: uncordonPlatform{&resetlessPlatform{topoObservingPlatform: wholeDeviceTopologyPlatform()}}}
	ctx := context.Background()
	if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", AgentLastSeen: time.Now(),
		Labels: map[string]string{"accelerator": "nvidia-h100"}}); err != nil {
		t.Fatal(err)
	}
	report := readyNVIDIAResetReport(time.Now().UTC(), f.profile.ProfileDigest)
	if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.CreateIncident(ctx, &types.Incident{
		ID: switchedIncident, Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Class: types.ClassECCDBE,
		Vendor: types.AcceleratorVendorNVIDIA, State: types.StateEvaluating, Playbook: book,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	return f
}

func (f *switchedMode) limits() safety.Limits {
	return safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1, DryRun: f.dryRun}
}

// restart ends the controller process and starts another over the same store.
func (f *switchedMode) restart() {
	f.t.Helper()
	engine, err := playbook.NewEngine(f.books, f.policies)
	if err != nil {
		f.t.Fatal(err)
	}
	f.notifier = &recordingNotifier{}
	f.c = New(f.st, f.st, engine, safety.NewGate(f.limits()), nil, f.plat, loggingActuator{&f.plat.basePlatform},
		f.notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{f.profile}); err != nil {
		f.t.Fatal(err)
	}
	f.c.SetTimings(time.Hour, 0)
	if err := f.c.RebuildGateOccupancy(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// setDryRun switches the running installation to dry run or back.
func (f *switchedMode) setDryRun(on bool) {
	f.t.Helper()
	f.dryRun = on
	limits := f.limits()
	rc := *f.c.runtimeConfig(context.Background())
	rc.SafetyLimits = &limits
	if err := f.c.InstallRuntimeConfig(rc); err != nil {
		f.t.Fatal(err)
	}
}

func (f *switchedMode) inc() *types.Incident {
	f.t.Helper()
	return mustIncident(f.t, f.st, switchedIncident)
}

func (f *switchedMode) approve() {
	f.t.Helper()
	if err := f.c.DecideApproval(context.Background(), switchedIncident, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		f.t.Fatal(err)
	}
}

// pass runs one pass for the incident and waits for a step it started.
func (f *switchedMode) pass() *types.Incident {
	f.t.Helper()
	if err := f.c.advance(context.Background(), f.inc()); err != nil {
		f.t.Fatal(err)
	}
	waitStepDone(f.t, f.c, switchedIncident)
	return f.inc()
}

// walk runs passes until ok, and approves every round that asks when told to.
func (f *switchedMode) walk(approve bool, ok func(*types.Incident) bool) *types.Incident {
	f.t.Helper()
	for range 60 {
		inc := f.inc()
		if ok(inc) {
			return inc
		}
		if approve && inc.State == types.StateAwaitingApproval && f.undecided(inc) {
			f.approve()
		}
		f.pass()
	}
	f.t.Fatalf("the incident did not get there: %s\n%s", f.where(), dump(trail(f.t, f.st, switchedIncident)))
	return nil
}

func (f *switchedMode) undecided(inc *types.Incident) bool {
	decided, err := f.c.readApprovalRound(context.Background(), inc)
	if err != nil {
		f.t.Fatal(err)
	}
	return decided.decision == nil
}

func (f *switchedMode) where() string {
	inc := f.inc()
	return string(inc.State) + " " + inc.Playbook + " step " + string(rune('0'+inc.StepIndex))
}

func atStep(n int) func(*types.Incident) bool {
	return func(inc *types.Incident) bool { return inc.StepIndex == n }
}

// done is what was done to the node for real, in order.
func (f *switchedMode) done() []string {
	var out []string
	for _, call := range f.plat.Calls() {
		verb, _, _ := strings.Cut(call, " ")
		switch verb {
		case "cordon", "drain", "uncordon", string(types.ActionReboot), string(types.ActionGPUReset):
			out = append(out, verb)
		}
	}
	return out
}

func (f *switchedMode) requireDone(want ...string) {
	f.t.Helper()
	if got := f.done(); !slices.Equal(got, want) {
		f.t.Fatalf("done to the node: %q, want %q\n%s", got, want, dump(trail(f.t, f.st, switchedIncident)))
	}
}

// startedAgain are the rows that took the incident back to its first step.
func (f *switchedMode) startedAgain() []*types.AuditEntry {
	var out []*types.AuditEntry
	for _, e := range trail(f.t, f.st, switchedIncident) {
		if e.Action == startAgainAction {
			out = append(out, e)
		}
	}
	return out
}

func shippedPlaybooks(t *testing.T) map[string]*playbook.Playbook {
	t.Helper()
	books, err := playbook.LoadDir("../../configs/playbooks")
	if err != nil {
		t.Fatal(err)
	}
	return books
}

// withoutApproval drops the approvals the playbooks ask for. The actions that
// run on the node ask for one all the same.
func withoutApproval(books map[string]*playbook.Playbook) map[string]*playbook.Playbook {
	out := map[string]*playbook.Playbook{}
	for name, book := range books {
		b := *book
		b.Steps = slices.Clone(book.Steps)
		for i := range b.Steps {
			b.Steps[i].Approval = ""
		}
		out[name] = &b
	}
	return out
}

// A playbook whose cordon and drain were only simulated does not reach its
// reboot or reset for real: it cordons and drains the node first. Neither who
// approves the steps nor a restart of the controller between the two switches
// changes that.
func TestARepairAfterDryRunFirstCordonsAndDrains(t *testing.T) {
	for _, book := range []struct {
		name, repair string
	}{{"reboot", string(types.ActionReboot)}, {"drain-and-reset", string(types.ActionGPUReset)}} {
		for _, asks := range []bool{true, false} {
			for _, restart := range []bool{false, true} {
				name := book.name + map[bool]string{true: "", false: ", drain without approval"}[asks] +
					map[bool]string{true: ", controller restarted", false: ""}[restart]
				t.Run(name, func(t *testing.T) {
					onStores(t, func(t *testing.T, st switchedStore) {
						books := shippedPlaybooks(t)
						if !asks {
							books = withoutApproval(books)
						}
						f := newSwitchedMode(t, st, books, book.name)
						f.setDryRun(true)
						f.walk(true, atStep(2))
						f.requireDone()
						f.setDryRun(false)
						if restart {
							f.restart()
						}
						f.walk(true, func(*types.Incident) bool { return slices.Contains(f.done(), book.repair) })
						f.requireDone("cordon", "drain", book.repair)

						rows := f.startedAgain()
						if len(rows) != 1 || !strings.HasPrefix(rows[0].Result, startAgainResult) || rows[0].DryRun {
							t.Fatalf("rows of the return to the first step: %s", dump(rows))
						}
						if got := f.inc().Attempt; got != 1 {
							t.Errorf("attempt %d, want 1", got)
						}
					})
				})
			}
		}
	}
}

// The mode is what it is when a step starts. A step that ran for real, a
// simulated one after it, and the mode back at Enabled: all steps run again,
// the real ones too, and every approval is asked for again.
func TestARepairThatRanBeforeDryRunRunsAgainAfterIt(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		f := newSwitchedMode(t, st, shippedPlaybooks(t), "reboot")
		f.walk(true, atStep(4))
		f.requireDone("cordon", "drain", string(types.ActionReboot))
		rounds := f.inc().ApprovalEpoch

		f.setDryRun(true)
		f.walk(true, atStep(5)) // verify
		f.setDryRun(false)
		inc := f.walk(false, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
		if inc.StepIndex != 1 || inc.ApprovalEpoch != rounds+1 {
			t.Fatalf("%s in round %d, want the drain in round %d", f.where(), inc.ApprovalEpoch, rounds+1)
		}
		f.requireDone("cordon", "drain", string(types.ActionReboot), "cordon")
		f.walk(true, atStep(4))
		f.requireDone("cordon", "drain", string(types.ActionReboot), "cordon", "drain", string(types.ActionReboot))
		if got := f.inc().ApprovalEpoch; got != 2*rounds {
			t.Errorf("round %d, want each of the %d approvals asked for again", got, rounds)
		}
	})
}

// An incident that waits for the approval of its reboot when the mode goes back
// to Enabled is asked about the first step instead. A decision about the reboot
// does not count for it.
func TestAnApprovalAskedForInDryRunIsAskedAgain(t *testing.T) {
	for _, decided := range []bool{false, true} {
		t.Run(map[bool]string{true: "the round has its approval", false: "the round waits"}[decided], func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				f := newSwitchedMode(t, st, shippedPlaybooks(t), "reboot")
				f.setDryRun(true)
				f.walk(true, atStep(3))
				old := f.walk(false, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
				if decided {
					f.approve()
				}
				f.setDryRun(false)
				inc := f.walk(false, func(i *types.Incident) bool { return i.ApprovalEpoch > old.ApprovalEpoch })
				if inc.State != types.StateAwaitingApproval || inc.StepIndex != 0 || inc.ApprovalEpoch != old.ApprovalEpoch+1 {
					t.Fatalf("%s, round %d", f.where(), inc.ApprovalEpoch)
				}
				request, err := f.st.GetApprovalRequest(t.Context(), inc.ID, inc.ApprovalEpoch)
				if err != nil {
					t.Fatal(err)
				}
				if request.StepName != "cordon" {
					t.Fatalf("the new round asks about %q", request.StepName)
				}
				if err := f.c.DecideApproval(t.Context(), inc.ID, "bob", "cli", types.ApprovalApproved, old.ApprovalEpoch, "", ""); err == nil {
					t.Fatal("a decision about the old round was accepted")
				}
				for range 3 {
					f.pass()
				}
				f.requireDone()
				if got := f.inc(); got.ApprovalEpoch != inc.ApprovalEpoch || got.StepIndex != 0 {
					t.Fatalf("%s, round %d", f.where(), got.ApprovalEpoch)
				}
				f.walk(true, func(*types.Incident) bool { return slices.Contains(f.done(), string(types.ActionReboot)) })
				f.requireDone("cordon", "drain", string(types.ActionReboot))
				if n := len(f.startedAgain()); n != 1 {
					t.Errorf("%d returns to the first step, want 1", n)
				}
			})
		})
	}
}

// The mode can go back to Enabled after a pass has looked at the step and before
// the step starts. The start itself looks once more.
func TestAStepDoesNotStartOnSimulatedSteps(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateEvaluating, types.StateAwaitingApproval} {
		t.Run(string(state), func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				f := newSwitchedMode(t, st, shippedPlaybooks(t), "drain-and-reset")
				f.setDryRun(true)
				inc := f.walk(true, func(i *types.Incident) bool { return i.StepIndex == 2 && i.State == state })
				f.setDryRun(false)
				step, since := &f.books[inc.Playbook].Steps[inc.StepIndex], inc.StateChangedAt
				if err := f.c.startStep(t.Context(), inc, step, "alice"); err != nil {
					t.Fatal(err)
				}
				waitStepDone(t, f.c, inc.ID)
				f.requireDone()
				got := f.inc()
				if got.StepIndex != 0 || len(f.startedAgain()) != 1 {
					t.Fatalf("%s, %d returns to the first step", f.where(), len(f.startedAgain()))
				}
				if !got.StateChangedAt.After(since) {
					t.Error("the return to the first step kept the time of the last change")
				}
			})
		})
	}
}

// A replacement that was handed to an operator goes to them. Another attempt
// would leave it behind, so the incident does not start again.
func TestAHandedOverReplacementDoesNotStartAgain(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		f := newSwitchedMode(t, st, shippedPlaybooks(t), "drain-and-reset")
		f.setDryRun(true)
		inc := f.walk(true, atStep(2))
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Pool: "gpu-pool"},
			Outcome: types.SuccessorHandedOver, OwnReason: true, Reason: "the size of the pool cannot be read"}
		if err := st.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		f.setDryRun(false)
		inc = f.inc()
		if err := f.c.startStep(t.Context(), inc, &f.books[inc.Playbook].Steps[2], "alice"); err != nil {
			t.Fatal(err)
		}
		waitStepDone(t, f.c, inc.ID)
		if got := f.inc(); got.StepIndex != 2 || got.Attempt != 0 || len(f.startedAgain()) != 0 {
			t.Fatalf("%s, attempt %d, %d returns to the first step", f.where(), got.Attempt, len(f.startedAgain()))
		}
		f.pass()
		f.requireDone()
		if got := f.inc(); got.State != types.StateNeedsHuman || got.Attempt != 0 {
			t.Fatalf("%s, attempt %d, want the handover", f.where(), got.Attempt)
		}
	})
}

// The steps of the attempt before the return do not count as steps of the new
// one: a playbook that cannot run may still be skipped.
func TestAPlaybookThatStartsAgainHasNotStarted(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		f := newSwitchedMode(t, st, shippedPlaybooks(t), "reboot")
		started := func() bool {
			t.Helper()
			started, err := f.c.rungStarted(t.Context(), f.inc(), f.books["reboot"])
			if err != nil {
				t.Fatal(err)
			}
			return started
		}
		f.setDryRun(true)
		f.walk(true, atStep(2))
		if !started() {
			t.Fatal("the simulated steps do not count in their own attempt")
		}
		f.setDryRun(false)
		f.walk(false, func(*types.Incident) bool { return len(f.startedAgain()) == 1 })
		f.requireDone()
		if started() {
			t.Error("the playbook counts as started before a step of the new attempt")
		}
		f.walk(true, atStep(1))
		if !started() {
			t.Error("the first step of the new attempt does not count")
		}
	})
}

// Only an incident that started again may wait with the approval of a later
// step. For any other the trail is not read, so a failed read holds nothing.
func TestAFirstAttemptIsNotAskedAgain(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		unread := &unreadTrailStore{switchedStore: st}
		f := newSwitchedMode(t, unread, shippedPlaybooks(t), "drain-and-reset")
		unread.limited.Store(true)
		if held, err := f.c.askForFirstStep(t.Context(), f.inc()); held || err != nil {
			t.Fatalf("the first attempt was held: %t, %v", held, err)
		}
	})
}

// requireNotAskedAgain fails unless the attempt began with a row of the given
// action, the incident is at the first step with no approval asked for since,
// and it is not asked again as one whose playbook started again.
func (f *switchedMode) requireNotAskedAgain(began string) {
	f.t.Helper()
	inc, rows := f.inc(), trail(f.t, f.st, switchedIncident)
	last := rows[len(rows)-1]
	if inc.StepIndex != 0 || inc.Attempt != 1 || last.Action != began || !beginsAttempt(last) {
		f.t.Fatalf("%s, attempt %d, want the first step right after %s\n%s", f.where(), inc.Attempt, began, dump(rows))
	}
	if asked, err := f.c.askForFirstStep(f.t.Context(), inc); asked || err != nil {
		f.t.Errorf("asked again for the first step: %t, %v", asked, err)
	}
	if after := trail(f.t, f.st, switchedIncident); len(after) != len(rows) {
		f.t.Errorf("%d new audit rows, want none\n%s", len(after)-len(rows), dump(after))
	}
}

// The next playbook begins an attempt too, but no playbook started again.
func TestTheNextPlaybookIsNotAskedForAsOneThatStartedAgain(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		cordon := []playbook.Step{{Name: "cordon", Action: "platform.cordon"}}
		f := newSwitchedMode(t, st, map[string]*playbook.Playbook{
			"rig":  {Name: "rig", Target: "node", Steps: cordon, OnFailure: playbook.OnFailure{EscalateTo: "next"}},
			"next": {Name: "next", Target: "node", Steps: cordon},
		}, "rig")
		f.walk(true, verifying)
		f.requireDone("cordon")
		f.signalAgain()
		if inc := f.pass(); inc.Playbook != "next" {
			t.Fatalf("%s, want the next playbook", f.where())
		}
		f.requireNotAskedAgain(escalateAction)
	})
}

// The return to the quiesce step moves an incident that waits for an approval
// back to its first step when that is the quiesce step. No playbook started
// again.
func TestAReturnToTheQuiesceStepIsNotAskedForAsAPlaybookThatStartedAgain(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		f := newSwitchedMode(t, st, map[string]*playbook.Playbook{"rig": {Name: "rig", Target: "node", Steps: []playbook.Step{
			{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"},
			{Name: "reboot", Action: "agent.reboot"},
		}}}, "rig")
		inc := f.inc()
		inc.StepIndex = 1 // the quiesce step is done
		if err := st.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		if inc := f.pass(); inc.State != types.StateAwaitingApproval {
			t.Fatalf("%s, want the reboot to wait for an approval", f.where())
		}
		if !f.c.rewindIncidentsToQuiesce(t.Context(), "node-a") {
			t.Fatal("the incident did not return to its quiesce step")
		}
		if got := f.inc().State; got != types.StateAwaitingApproval {
			t.Fatalf("state %s, want the round to wait still", got)
		}
		f.requireNotAskedAgain(quiesceAgainAction)
	})
}

// unreadTrailStore cannot read an audit trail once the reads it is given are
// used up.
type unreadTrailStore struct {
	switchedStore
	limited atomic.Bool
	left    atomic.Int32
}

func (s *unreadTrailStore) read() error {
	if s.limited.Load() && s.left.Add(-1) < 0 {
		return errors.New("the database is away")
	}
	return nil
}

func (s *unreadTrailStore) AuditTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if err := s.read(); err != nil {
		return nil, err
	}
	return s.switchedStore.AuditTrail(ctx, id)
}

func (s *unreadTrailStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if err := s.read(); err != nil {
		return nil, err
	}
	return s.switchedStore.AuditMatches(ctx, id, f)
}

func (s *unreadTrailStore) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if err := s.read(); err != nil {
		return nil, err
	}
	return s.switchedStore.DecisionTrail(ctx, id)
}

// While the trail cannot be read, nobody knows whether the earlier steps ran.
// The step is held, also with its approval, and goes on once the trail says how
// they ran.
func TestAnUnreadTrailHoldsTheStepAfterDryRun(t *testing.T) {
	for _, tc := range []struct {
		name                string
		simulated, approved bool
	}{
		{"simulated, before the approval", true, false},
		{"simulated, approved", true, true},
		{"run for real, before the approval", false, false},
		{"run for real, approved", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				unread := &unreadTrailStore{switchedStore: st}
				f := newSwitchedMode(t, unread, shippedPlaybooks(t), "reboot")
				f.setDryRun(tc.simulated)
				held := f.walk(true, atStep(3))
				if tc.approved {
					held = f.walk(false, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
					f.approve()
				}
				before := f.done()
				f.setDryRun(false)
				unread.limited.Store(true)
				for reads := range int32(2) {
					unread.left.Store(reads)
					err := f.c.advance(context.Background(), f.inc())
					waitStepDone(t, f.c, switchedIncident)
					if reads == 0 && err == nil {
						t.Error("a pass that read no trail reported no failure")
					}
				}
				unread.limited.Store(false)
				f.requireDone(before...)
				if got := f.inc(); got.StepIndex != 3 || got.State != held.State || got.ApprovalEpoch != held.ApprovalEpoch {
					t.Fatalf("%s, round %d, want the reboot held in %s", f.where(), got.ApprovalEpoch, held.State)
				}
				if !slices.ContainsFunc(trail(t, f.st, switchedIncident), func(e *types.AuditEntry) bool {
					return strings.Contains(e.Result, "whether the earlier steps ran for real")
				}) {
					t.Errorf("no row names the hold:\n%s", dump(trail(t, f.st, switchedIncident)))
				}
				f.walk(true, func(*types.Incident) bool { return slices.Contains(f.done(), string(types.ActionReboot)) })
				f.requireDone("cordon", "drain", string(types.ActionReboot))
				want := 0
				if tc.simulated {
					want = 1
				}
				if n := len(f.startedAgain()); n != want {
					t.Errorf("%d returns to the first step, want %d", n, want)
				}
			})
		})
	}
}

// An installation that never was in dry run, and one that stays in it, walk a
// playbook once.
func TestAPlaybookInOneModeRunsOnce(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{true: "dry run", false: "enabled"}[dryRun], func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				f := newSwitchedMode(t, st, shippedPlaybooks(t), "reboot")
				f.setDryRun(dryRun)
				f.walk(true, atStep(4))
				if rows := f.startedAgain(); len(rows) != 0 || f.inc().Attempt != 0 {
					t.Fatalf("the playbook started again:\n%s", dump(rows))
				}
			})
		})
	}
}

// orderedPlatform has the order of what successorPlatform was asked to do.
type orderedPlatform struct {
	*successorPlatform
	log *basePlatform
}

func (p orderedPlatform) CordonForOwner(ctx context.Context, node, owner, reason string) error {
	p.log.record(ctx, "cordon")
	return p.successorPlatform.CordonForOwner(ctx, node, owner, reason)
}

func (p orderedPlatform) Drain(ctx context.Context, node string, o platform.DrainOptions) error {
	p.log.record(ctx, "drain")
	return p.successorPlatform.Drain(ctx, node, o)
}

// An automatic policy asks nobody: a machine whose cordon and drain were only
// simulated is cordoned and drained before it is replaced.
func TestAnAutomaticReplacementAfterDryRunFirstCordonsAndDrains(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		p := orderedPlatform{newSuccessorPlatform(), &basePlatform{}}
		c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
		c.platform = p
		id := openOn(t, c, "n1")
		dryRun := func(on bool) {
			limits := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8, DryRun: on}
			rc := *c.runtimeConfig(t.Context())
			rc.SafetyLimits = &limits
			if err := c.InstallRuntimeConfig(rc); err != nil {
				t.Fatal(err)
			}
		}
		pass := func(ok func(*types.Incident) bool) {
			t.Helper()
			for range 60 {
				if ok(mustIncident(t, st, id)) {
					return
				}
				c.reconcile(t.Context())
				waitStepDone(t, c, id)
			}
			t.Fatalf("the incident did not get there:\n%s", dump(trail(t, st, id)))
		}
		replaced := func() int {
			_, _, _, plain, _ := p.counts()
			return plain
		}
		dryRun(true)
		pass(atStep(2))
		if calls := p.log.Calls(); len(calls) != 0 || replaced() != 0 {
			t.Fatalf("done in dry run: %q and %d replacements", calls, replaced())
		}
		dryRun(false)
		pass(func(*types.Incident) bool { return replaced() > 0 })
		if calls := p.log.Calls(); !slices.Equal(calls, []string{"cordon", "drain"}) {
			t.Fatalf("done before the replacement: %q\n%s", calls, dump(trail(t, st, id)))
		}
	})
}

// An action that an agent took before the controller restarted is recorded as
// the agent ran it, also when the next controller is in dry run: the steps
// after it do not start again for it.
func TestAResumedActionIsRecordedAsTheAgentRanIt(t *testing.T) {
	onEachStore(t, cordonThenDiag(), recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.plat = &basePlatform{}
		c1, _ := f.controller()
		f.drive(c1, func(i *types.Incident) bool { return i.StepIndex == 1 })
		f.dead(c1)
		var taken *types.QueuedAction
		f.startThenDie(c1, true, func(inc *types.Incident) {
			f.queued(inc)
			taken = claim(t, c1, "boot-1")
		})
		if taken == nil {
			t.Fatal("the agent got no action")
		}

		f.dryRun = true
		c2, _ := f.controller()
		c2.reconcile(context.Background())
		answer(t, c2, "boot-1", taken, true)
		f.wait(func(i *types.Incident) bool { return i.StepIndex == 2 })
		f.dead(c2)

		entries, err := f.st.AuditTrail(context.Background(), "inc-rig")
		if err != nil {
			t.Fatal(err)
		}
		runs := attemptRuns(entries)
		if len(runs.Simulated) != 0 || !slices.Contains(runs.Real, "diag") {
			t.Fatalf("simulated %q, for real %q, want the diagnostic recorded as run%s", runs.Simulated, runs.Real, dump(entries))
		}

		f.dryRun = false
		c3, _ := f.controller()
		f.drive(c3, func(i *types.Incident) bool { return i.State == types.StateVerifying })
		if got := f.entries(startAgainAction); len(got) != 0 {
			t.Fatalf("the playbook started again after steps that ran:%s", dump(got))
		}
	})
}

// A simulated step whose end was not stored is run again from where it is. The
// steps before it ran for real, so the playbook does not start again.
func TestASimulatedStepThatRunsAgainDoesNotRestartThePlaybook(t *testing.T) {
	onEachStore(t, cordonThenDiag(), recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		f.plat = &basePlatform{}
		c1, _ := f.controller()
		f.drive(c1, func(i *types.Incident) bool { return i.StepIndex == 1 })
		f.dead(c1)
		if err := f.st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: "inc-rig", Time: time.Now(),
			FromState: types.StateExecuting, ToState: types.StateExecuting, Actor: "system", Action: "diag",
			Result: auditStepOutcomeResult("agent.run_diag", true, true)}); err != nil {
			t.Fatal(err)
		}

		c2, _ := f.controller()
		inc := f.drive(c2, func(i *types.Incident) bool { return i.State == types.StateExecuting || i.Attempt > 0 })
		if got := f.entries(startAgainAction); len(got) != 0 || inc.Attempt != 0 || inc.StepIndex != 1 {
			t.Fatalf("attempt %d, step %d, want the diagnostic of the first attempt%s", inc.Attempt, inc.StepIndex, dump(got))
		}
		answer(t, c2, "boot-1", claim(t, c2, "boot-1"), true)
		f.wait(func(i *types.Incident) bool { return i.StepIndex == 2 })
		f.dead(c2)
	})
}

// An action that no agent took is withdrawn at a restart when an earlier step
// was only simulated, and the playbook starts again. One that an agent took is
// not: only the steps after it wait for the earlier ones.
func TestARestartDoesNotResumeAStepAfterASimulatedOne(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(map[bool]string{false: "no agent took it", true: "an agent took it"}[taken], func(t *testing.T) {
			book := cordonThenDiag()
			book.Steps = append(book.Steps, playbook.Step{Name: "uncordon", Action: "platform.uncordon"})
			onEachStore(t, book, recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
				f.plat = &basePlatform{}
				c1, _ := f.controller()
				f.drive(c1, func(i *types.Incident) bool { return i.StepIndex == 1 })
				f.dead(c1)
				var queued *types.QueuedAction
				first := f.startThenDie(c1, true, func(inc *types.Incident) {
					queued = f.queued(inc)
					if taken {
						queued = claim(t, c1, "boot-1")
					}
				})
				// An earlier release went on for real after a simulated step.
				if err := f.st.AppendAudit(context.Background(), &types.AuditEntry{IncidentID: "inc-rig", Time: time.Now(),
					FromState: types.StateExecuting, ToState: types.StateExecuting, Actor: "system", Action: "cordon", DryRun: true,
					Result: auditStepOutcomeResult("platform.cordon", true, true)}); err != nil {
					t.Fatal(err)
				}

				c2, _ := f.controller()
				c2.reconcile(context.Background())
				if taken {
					answer(t, c2, "boot-1", queued, true)
				}
				f.drive(c2, func(i *types.Incident) bool { return i.Attempt == 1 && i.StepIndex == 1 })
				f.dead(c2)

				if got := f.entries(startAgainAction); len(got) != 1 {
					t.Fatalf("%d returns to the first step, want one%s", len(got), dump(got))
				}
				if a := f.action(actionID(first)); a.Cancelled == taken || a.Done != taken {
					t.Fatalf("cancelled %v, done %v, taken %v", a.Cancelled, a.Done, taken)
				}
				cordons := 0
				for _, e := range f.entries("cordon") {
					if auditRow(e).StartsStep() && !e.DryRun {
						cordons++
					}
				}
				if cordons != 2 {
					t.Fatalf("the cordon started %d times, want again after the restart%s", cordons, dump(f.entries("cordon")))
				}
			})
		})
	}
}

// A restart that cannot read how the earlier steps ran does not go on with the
// action it finds in the queue.
func TestARestartDoesNotResumeAStepOnAnUnreadTrail(t *testing.T) {
	onEachStore(t, cordonThenDiag(), recoverymode.Approval, func(t *testing.T, f *resumeFixture) {
		unread := &unreadTrailStore{switchedStore: f.st.(switchedStore)}
		f.st, f.plat = unread, &basePlatform{}
		c1, _ := f.controller()
		f.drive(c1, func(i *types.Incident) bool { return i.StepIndex == 1 })
		f.dead(c1)
		first := f.startThenDie(c1, true, func(inc *types.Incident) { f.queued(inc) })

		c2, _ := f.controller()
		unread.limited.Store(true)
		c2.reconcile(context.Background())
		unread.limited.Store(false)
		f.dead(c2)
		if got := f.entries("resume"); len(got) != 0 {
			t.Fatalf("the step was resumed%s", dump(got))
		}
		if a := f.action(actionID(first)); a.Done {
			t.Fatal("the action has a result")
		}
	})
}

func cordonThenDiag() *playbook.Playbook {
	return &playbook.Playbook{Name: "rig", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "diag", Action: "agent.run_diag"},
	}}
}

// signalAgain records that the signal of the incident came back.
func (f *switchedMode) signalAgain() {
	f.t.Helper()
	inc := f.inc()
	inc.LastSignalAt = inc.StateChangedAt.Add(time.Second)
	if err := f.st.UpdateIncident(context.Background(), inc); err != nil {
		f.t.Fatal(err)
	}
}

func verifying(inc *types.Incident) bool { return inc.State == types.StateVerifying }

// The repair of a playbook was tried when all its steps ran for real. Steps that
// only read, check, tell somebody or take back an earlier step do not decide it,
// unless they are all that the playbook did. What cannot be placed counts as a
// step of the repair.
func TestARepairWasTriedWhenItsStepsRanForReal(t *testing.T) {
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"repair": {Name: "repair", Steps: []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
			{Name: "reset", Action: "agent.gpu_reset"},
			{Name: "check", Action: "verify.gpu_health"},
			{Name: "uncordon", Action: "platform.uncordon"},
			{Name: "unregistered", Action: "agent.new_action"},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, _, _ := miniController(t, engine)
	for _, tc := range []struct {
		name            string
		simulated, real []string
		book            string
		untried         bool
	}{
		{name: "nothing ran"},
		{name: "all steps for real", real: []string{"cordon", "reset", "check", "uncordon"}},
		{name: "platform step simulated", simulated: []string{"cordon"}, real: []string{"reset"}, untried: true},
		{name: "agent step simulated", simulated: []string{"reset"}, real: []string{"cordon"}, untried: true},
		{name: "check and uncordon simulated", simulated: []string{"check", "uncordon"}, real: []string{"cordon", "reset"}},
		{name: "only a check, simulated", simulated: []string{"check"}, untried: true},
		{name: "simulated once and once for real", simulated: []string{"reset"}, real: []string{"reset", "cordon"}},
		{name: "step no longer in the playbook", simulated: []string{"former"}, real: []string{"cordon"}, untried: true},
		{name: "playbook no longer loaded", simulated: []string{"check"}, real: []string{"cordon"}, book: "former", untried: true},
		{name: "action not registered", simulated: []string{"unregistered"}, real: []string{"cordon"}, untried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inc := &types.Incident{Playbook: "repair"}
			if tc.book != "" {
				inc.Playbook = tc.book
			}
			if got := c.untried(t.Context(), inc, auditrows.Runs{Simulated: tc.simulated, Real: tc.real}); got != tc.untried {
				t.Errorf("untried = %v, want %v", got, tc.untried)
			}
		})
	}
}

// The next playbook is for a repair that did not hold. When the signal comes
// back after a repair that was only simulated, the same playbook runs, now for
// real.
func TestASignalAfterASimulatedRepairRunsTheSamePlaybook(t *testing.T) {
	reboot := string(types.ActionReboot)
	for _, tc := range []struct {
		name string
		// real is the number of steps that run before dry run is on.
		real    int
		stays   bool // in dry run
		last    bool // no next playbook
		attempt int
		again   bool
		state   types.IncidentState
	}{
		{name: "every step simulated", again: true, state: types.StateEvaluating},
		{name: "every step simulated, no next playbook", last: true, again: true, state: types.StateEvaluating},
		{name: "every step simulated, last attempt", attempt: maxEscalationAttempts, state: types.StateNeedsHuman},
		{name: "drain and reboot simulated", real: 1, again: true, state: types.StateEvaluating},
		{name: "reboot simulated", real: 3, again: true, state: types.StateEvaluating},
		{name: "only the check and the uncordon simulated", real: 4, state: types.StateEvaluating},
		{name: "still in dry run", stays: true, state: types.StateEvaluating},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				books := shippedPlaybooks(t)
				next := books["reboot"].OnFailure.EscalateTo
				if tc.last {
					b := *books["reboot"]
					b.OnFailure.EscalateTo = ""
					books["reboot"] = &b
				}
				f := newSwitchedMode(t, st, books, "reboot")
				if tc.attempt > 0 {
					inc := f.inc()
					inc.Attempt = tc.attempt
					if err := st.UpdateIncident(context.Background(), inc); err != nil {
						t.Fatal(err)
					}
				}
				f.walk(true, atStep(tc.real))
				before := f.done()
				f.setDryRun(true)
				f.walk(true, verifying)
				f.requireDone(before...)
				if !tc.stays {
					f.setDryRun(false)
				}
				f.signalAgain()
				inc := f.pass()

				book, rows := next, 0
				if tc.again {
					book, rows = "reboot", 1
				}
				if tc.attempt > 0 {
					book = "reboot"
				}
				if inc.State != tc.state || inc.Playbook != book || len(f.startedAgain()) != rows {
					t.Fatalf("%s, %d returns to the first step, want %s %s, %d\n%s", f.where(), len(f.startedAgain()),
						tc.state, book, rows, dump(trail(t, st, switchedIncident)))
				}
				if !tc.again {
					return
				}
				if inc.StepIndex != 0 || inc.Attempt != 1 {
					t.Fatalf("%s, attempt %d, want the first step in attempt 1", f.where(), inc.Attempt)
				}
				f.walk(true, func(*types.Incident) bool { return len(f.done()) >= len(before)+3 })
				f.requireDone(append(before, "cordon", "drain", reboot)...)
				if n := len(f.startedAgain()); n != 1 {
					t.Errorf("%d returns to the first step, want 1", n)
				}
			})
		})
	}
}

// While the trail cannot be read, a signal that came back neither starts the
// playbook again nor goes on to the next one.
func TestAnUnreadTrailHoldsASignalAfterDryRun(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		unread := &unreadTrailStore{switchedStore: st}
		f := newSwitchedMode(t, unread, shippedPlaybooks(t), "reboot")
		f.setDryRun(true)
		f.walk(true, verifying)
		f.setDryRun(false)
		f.signalAgain()
		unread.limited.Store(true)
		for reads := range int32(2) {
			unread.left.Store(reads)
			err := f.c.advance(context.Background(), f.inc())
			if inc := f.inc(); err == nil && reads == 0 || err != nil && (inc.State != types.StateVerifying || inc.Attempt != 0) {
				t.Fatalf("after %d reads: %s, attempt %d, error %v", reads, f.where(), inc.Attempt, err)
			}
		}
	})
}

// After the last attempt no step of a simulated playbook runs for real: the
// incident goes to a person, also while it waits for an approval.
func TestTheLastAttemptDoesNotStartAgain(t *testing.T) {
	for _, waits := range []bool{false, true} {
		t.Run(map[bool]string{true: "waiting for an approval", false: "between two steps"}[waits], func(t *testing.T) {
			onStores(t, func(t *testing.T, st switchedStore) {
				f := newSwitchedMode(t, st, shippedPlaybooks(t), "reboot")
				inc := f.inc()
				inc.Attempt = maxEscalationAttempts
				if err := st.UpdateIncident(context.Background(), inc); err != nil {
					t.Fatal(err)
				}
				f.setDryRun(true)
				f.walk(true, atStep(3))
				if waits {
					f.walk(false, func(i *types.Incident) bool { return i.State == types.StateAwaitingApproval })
				}
				f.setDryRun(false)
				f.walk(true, func(i *types.Incident) bool { return i.State == types.StateNeedsHuman })
				f.requireDone()
				rows := trail(t, st, switchedIncident)
				if got := rows[len(rows)-1].Params["cause"]; got != "at least one earlier step of the playbook was a dry run" {
					t.Errorf("cause of the hand-over: %q", got)
				}
				if got := f.inc().Attempt; got != maxEscalationAttempts || len(f.startedAgain()) != 0 {
					t.Errorf("attempt %d, %d returns to the first step", got, len(f.startedAgain()))
				}
			})
		})
	}
}

// A stack that was stopped for real is started for real, whatever was simulated
// in between. Any other step waits for the return to the first step.
func TestARealQuiesceIsRestoredAfterASimulatedStep(t *testing.T) {
	p := &stackPlatform{}
	c, st := stackTestController(t, p)
	ctx := t.Context()
	now := time.Now()
	inc := resetIncident()
	inc.Class, inc.State, inc.StepIndex = types.ClassECCDBE, types.StateEvaluating, 2
	inc.OpenedAt, inc.UpdatedAt, inc.StateChangedAt = now, now, now
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if _, err := c.quiesceAcceleratorStack(ctx, inc, &playbook.Step{Name: "quiesce"}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct {
		name, wire string
		simulated  bool
	}{{"quiesce", "platform.quiesce_accelerator_stack", false}, {"reset", "agent.gpu_reset", true}} {
		if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, Actor: "system", Action: e.name,
			FromState: types.StateExecuting, ToState: types.StateExecuting,
			Result: auditStepOutcomeResult(e.wire, e.simulated, true)}); err != nil {
			t.Fatal(err)
		}
	}
	restore := &playbook.Step{Name: "restore", Action: "platform.restore_accelerator_stack"}
	verify := &playbook.Step{Name: "verify", Action: "verify.gpu_health"}
	if c.followsSimulation(ctx, inc, restore) || !c.followsSimulation(ctx, inc, verify) {
		t.Error("only the restore may run after the simulated reset")
	}
	if again, err := c.startAgainAfterSimulation(ctx, inc, restore); again || err != nil || inc.StepIndex != 2 {
		t.Fatalf("the restore was kept from running: %t, %v, step %d", again, err, inc.StepIndex)
	}
	p.quiescedNodes = nil
	if again, err := c.startAgainAfterSimulation(ctx, inc, restore); !again || err != nil || inc.StepIndex != 0 {
		t.Fatalf("with nothing to restore the playbook did not start again: %t, %v, step %d", again, err, inc.StepIndex)
	}
}
