// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// lateActuator is a step that still works for a while after its context
// ended, as the record of a delete the cloud accepted does.
type lateActuator struct {
	started, finished chan struct{}
	late              time.Duration
}

func (*lateActuator) Name() string                              { return "late" }
func (*lateActuator) Capabilities() []types.ActionType          { return nil }
func (*lateActuator) Healthy(context.Context, types.Node) error { return nil }

func (a *lateActuator) Execute(ctx context.Context, _ types.Node, _ types.Action) (*types.ActionResult, error) {
	close(a.started)
	<-ctx.Done()
	time.Sleep(a.late)
	close(a.finished)
	return nil, ctx.Err()
}

// stopDuringStep starts a step, ends the context of Run and returns how long
// Run then took, and whether the step had finished by then.
func stopDuringStep(t *testing.T, late time.Duration) (took time.Duration, finished bool) {
	t.Helper()
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"collect": {
		Name: "collect", Target: "node",
		Steps: []playbook.Step{{Name: "bundle", Action: "agent.collect_bundle"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	act := &lateActuator{started: make(chan struct{}), finished: make(chan struct{}), late: late}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, act, &recordingNotifier{}, slog.New(slog.DiscardHandler))
	c.SetReconcileInterval(time.Second)
	now := time.Now()
	if err := st.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-stop", Target: types.Target{Node: "node-a"}, Class: types.ClassECCDBE,
		State: types.StateEvaluating, Playbook: "collect",
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertNode(t.Context(), &types.Node{Name: "node-a", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t.Context())
	if err := c.DecideApproval(t.Context(), "inc-stop", "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	return stopInStep(t, c, act)
}

// stopInStep runs c until act has started, ends the context of Run and
// returns how long Run then took, and whether act had finished by then.
func stopInStep(t *testing.T, c *Controller, act *lateActuator) (took time.Duration, finished bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = c.Run(ctx)
	}()
	select {
	case <-act.started:
	case <-time.After(time.Minute):
		t.Fatal("the step did not start")
	}
	cancel()
	stopped := time.Now()
	<-ran
	took = time.Since(stopped)
	select {
	case <-act.finished:
		finished = true
	default:
	}
	<-act.finished
	c.background.Wait()
	return took, finished
}

// main closes the store and exits when Run returns, so a step that still
// records what it did must have ended by then.
func TestRunWaitsForTheStepInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if _, finished := stopDuringStep(t, time.Second); !finished {
			t.Fatal("Run returned while a step was still at work")
		}
	})
}

// A step resumed after a restart is started apart from the others, and Run
// waits for it as well.
func TestRunWaitsForAResumedStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		f := &resumeFixture{t: t, st: st, sink: st, db: st.SQL, book: diagBook, mode: recoverymode.Approval}
		f.seed()
		c, _ := f.controller()
		f.startThenDie(c, true, func(inc *types.Incident) { f.queued(inc) })

		c, _ = f.controller()
		act := &lateActuator{started: make(chan struct{}), finished: make(chan struct{}), late: time.Second}
		c.actuator = act
		_, finished := stopInStep(t, c, act)
		if len(f.entries("resume")) != 1 {
			t.Fatal("the step was not resumed")
		}
		if !finished {
			t.Fatal("Run returned while the resumed step was still at work")
		}
	})
}

// A step that does not end does not hold the exit up for longer than the Pod
// gets to stop.
func TestRunStopsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		took, finished := stopDuringStep(t, time.Minute)
		if finished || took != 8*time.Second {
			t.Fatalf("Run returned after %v, step finished %v; want 8s and false", took, finished)
		}
	})
}

// lateCall is a call to the platform that ends a second after its context.
type lateCall struct{ entered, ended chan struct{} }

func (l *lateCall) wait(ctx context.Context) {
	close(l.entered)
	<-ctx.Done()
	time.Sleep(time.Second)
	close(l.ended)
}

// lateHolds makes the call from the janitors.
type lateHolds struct {
	*interruptionPlatform
	*lateCall
}

func (p *lateHolds) SnapshotDegradedOwners(ctx context.Context) map[string][]string {
	p.wait(ctx)
	return nil
}

// lateQueue makes the call from the receiver of the cloud's notices.
type lateQueue struct {
	*queuePlatform
	*lateCall
}

func (p *lateQueue) ReceiveCloudInterruptions(ctx context.Context) (bool, error) {
	p.wait(ctx)
	return false, ctx.Err()
}

// The janitors and the receiver of the cloud's notices read and write the
// store too, so Run waits for each of them as for a step.
func TestRunWaitsForItsBackgroundLoops(t *testing.T) {
	for name, on := range map[string]func(*lateCall) platform.Platform{
		"janitors": func(l *lateCall) platform.Platform { return &lateHolds{&interruptionPlatform{}, l} },
		"receiver of the cloud's notices": func(l *lateCall) platform.Platform {
			return &lateQueue{&queuePlatform{interruptionPlatform: &interruptionPlatform{}}, l}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st, err := sqlite.Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = st.Close() }()
				late := &lateCall{entered: make(chan struct{}), ended: make(chan struct{})}
				c := New(st, st, nil, safety.NewGate(safety.Limits{}), nil, on(late), nil, &recordingNotifier{}, slog.New(slog.DiscardHandler))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ran := make(chan struct{})
				go func() {
					defer close(ran)
					_ = c.Run(ctx)
				}()
				select {
				case <-late.entered:
				case <-time.After(time.Minute):
					t.Fatal("the loop did not make the call")
				}
				cancel()
				<-ran
				select {
				case <-late.ended:
				default:
					t.Error("Run returned while the loop was still at work")
					<-late.ended
				}
			})
		})
	}
}

// slowFinish answers the walk's request to remove a leftover tag only after
// 15 seconds, whether the controller stops or not. When lost, the request
// did not reach the pool.
type slowFinish struct {
	*successorPlatform
	entered chan struct{}
	lost    bool
}

func (p *slowFinish) FinishSuccessorReplacement(ctx context.Context, s cloud.Successor) (bool, error) {
	close(p.entered)
	time.Sleep(15 * time.Second)
	if p.lost {
		return false, errors.New("connection lost")
	}
	return p.successorPlatform.FinishSuccessorReplacement(ctx, s)
}

// The walk itself can be inside a cloud call when the controller stops. Run
// does not wait longer for it than for a step. The store is closed by the
// time the call ends, so its record fails and is logged, and is not taken
// for written. The next start goes on by itself: it removes a tag that is
// still there, with its row, and a tag that is gone holds nothing, but its
// row is missing.
func TestRunStopsWaitingForTheWalk(t *testing.T) {
	for name, lost := range map[string]bool{"tag removed": false, "tag still there": true} {
		t.Run(name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "kubeneuron.db")
			synctest.Test(t, func(t *testing.T) { stopDuringWalk(t, db, lost) })
		})
	}
}

// stopInsideACall runs c until its walk is inside the call that closes
// entered, and ends the context of Run then. It closes the store once Run
// returned, as main does, and lets the call end after that.
func stopInsideACall(t *testing.T, c *Controller, st *sqlite.Store, entered <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = c.Run(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("the walk did not make the call")
	}
	cancel()
	stopped := time.Now()
	<-ran
	if took := time.Since(stopped); took != StopTimeout {
		t.Fatalf("Run returned after %v, want %v", took, StopTimeout)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	c.background.Wait()
}

func stopDuringWalk(t *testing.T, db string, lost bool) {
	open := func() *sqlite.Store {
		st, err := sqlite.Open(db)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	p := newSuccessorPlatform()
	p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	fixture, _, _ := successorFixture(t, recoverymode.Automatic, p, "")
	st := open()
	for i := 1; i <= 4; i++ {
		if err := st.UpsertNode(t.Context(), &types.Node{Name: nodeName(i), Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
	}
	p.markers = []poolmarker.Marker{leftTag(t, st, false, true)}
	recordDelete(t, st, nil)
	slow := &slowFinish{successorPlatform: p, entered: make(chan struct{}), lost: lost}
	c := restartWith(t, fixture, st, slow)
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.SetReconcileInterval(time.Second)
	id := openOn(t, c, "n1")

	stopInsideACall(t, c, st, slow.entered)
	if failed := strings.Contains(logs.String(), `level=ERROR msg="recording the successor tag check failed"`); failed == lost {
		t.Fatalf("the failed record is logged as an error: %t, want %t\n%s", failed, !lost, logs.String())
	}

	st = open()
	defer func() { _ = st.Close() }()
	if rows := tagRemovals(t, st); len(rows) != 0 {
		t.Fatalf("a removal is recorded although the store was closed%s", dump(rows))
	}
	c = restartWith(t, fixture, st, p)
	requested := func(*types.Incident) bool {
		requests, _, _, _, _ := p.counts()
		return requests == 1
	}
	crashWhen(t, c, st, id, requested) // Fails unless the replacement goes on.
	want := 0
	if lost {
		want = 1
	}
	if rows := tagRemovals(t, st); len(rows) != want || len(p.poolTags()) != 0 {
		t.Fatalf("after the next start: %d removals recorded, want %d; tags %+v", len(rows), want, p.poolTags())
	}
}

// slowHoldRow writes the first row "recovery-unavailable" only after 15
// seconds.
type slowHoldRow struct {
	store.Store
	entered chan struct{}
}

func (s *slowHoldRow) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if e.Action == "recovery-unavailable" {
		close(s.entered)
		time.Sleep(15 * time.Second)
	}
	return s.Store.AppendAudit(ctx, e)
}

// The row that says why a step is held is written without a limit of its
// own. When the stop cuts it off, it is missing until the next start, which
// holds the step again and writes the row once.
func TestRunStopsWaitingForTheRowOfAHold(t *testing.T) {
	db := filepath.Join(t.TempDir(), "kubeneuron.db")
	synctest.Test(t, func(t *testing.T) {
		start := func() (*Controller, *sqlite.Store) {
			st, err := sqlite.Open(db)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertNode(t.Context(), &types.Node{Name: "n1", Labels: map[string]string{"pool": "train"}}); err != nil {
				t.Fatal(err)
			}
			// Add-first, and a provider that does not offer it.
			engine := ladderEngine(t, recoverymode.Approval, "", false, cordonDrainThen("cloud-replace", "platform.replace_node", ""))
			c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8, DryRun: true}),
				safety.NewFlapDetector(100, time.Hour), &autoCloudPlatform{}, nil, &recordingNotifier{}, slog.New(slog.DiscardHandler))
			c.SetReconcileInterval(time.Second)
			return c, st
		}
		rows := func(st *sqlite.Store, id string) (n int) {
			for _, e := range trail(t, st, id) {
				if e.Action == "recovery-unavailable" {
					n++
				}
			}
			return n
		}

		c, st := start()
		id := openOn(t, c, "n1")
		slow := &slowHoldRow{Store: st, entered: make(chan struct{})}
		c.store = slow
		var logs bytes.Buffer
		c.log = slog.New(slog.NewTextHandler(&logs, nil))
		stopInsideACall(t, c, st, slow.entered)
		if !strings.Contains(logs.String(), `level=ERROR msg="recovery-unavailable audit append failed"`) {
			t.Fatalf("the failed row is not logged as an error\n%s", logs.String())
		}

		c, st = start()
		defer func() { _ = st.Close() }()
		if n := rows(st, id); n != 0 {
			t.Fatalf("%d rows although the store was closed", n)
		}
		inc := step(t, c, st, id, 30)
		if n := rows(st, id); n != 1 || inc.State != types.StateEvaluating || inc.StepIndex != 0 {
			t.Fatalf("after the next start: %d rows, state %s, step %d; want 1 row and the step held%s", n, inc.State, inc.StepIndex, dump(trail(t, st, id)))
		}
	})
}
