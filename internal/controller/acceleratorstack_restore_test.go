// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// quiescedNodesPlatform holds the quiesce record of several nodes.
type quiescedNodesPlatform struct {
	stackPlatform
	nodes []string
}

func (p *quiescedNodesPlatform) QuiescedNodes(context.Context) ([]string, error) {
	return slices.Clone(p.nodes), nil
}

func (p *quiescedNodesPlatform) RestoreAcceleratorStack(ctx context.Context, node string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.nodes = slices.DeleteFunc(p.nodes, func(n string) bool { return n == node })
	return []string{"dcgm"}, nil
}

// silentNodesActuator answers at once, except on the silent nodes, where it
// answers only when the caller stops waiting.
type silentNodesActuator struct {
	blockingActuator
	silent []string
}

func (a *silentNodesActuator) Execute(ctx context.Context, node types.Node, act types.Action) (*types.ActionResult, error) {
	if slices.Contains(a.silent, node.Name) {
		return a.blockingActuator.Execute(ctx, node, act)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &types.ActionResult{ActionID: act.ID, OK: true}, nil
}

// noticedNodes records the nodes that a notice names.
type noticedNodes struct {
	recordingNotifier
	mu    sync.Mutex
	nodes []string
}

func (n *noticedNodes) Notify(_ context.Context, ev notify.NotifyEvent) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nodes = append(n.nodes, ev.Incident.Target.Node)
	return nil
}

// A node whose agent does not answer uses its own wait, not that of the nodes
// after it: they are restored in the first pass, and only the silent nodes
// are reported.
func TestSilentNodesDoNotHoldTheRestoreOfTheNodesAfterThem(t *testing.T) {
	saved := acceleratorHostRestoreWait
	acceleratorHostRestoreWait = 200 * time.Millisecond
	t.Cleanup(func() { acceleratorHostRestoreWait = saved })

	silent := []string{"node-a", "node-b"}
	p := &quiescedNodesPlatform{nodes: []string{"node-a", "node-b", "node-c", "node-d"}}
	c, st := stackTestControllerWithActuator(t, p, &silentNodesActuator{silent: silent})
	notices := &noticedNodes{}
	c.notifier = notices
	for _, node := range p.nodes[1:] {
		if err := st.UpsertNode(context.Background(), &types.Node{Name: node, UID: "uid-" + node}); err != nil {
			t.Fatal(err)
		}
	}

	for pass := 1; pass <= 3; pass++ {
		c.restoreAbandonedAcceleratorStacks(context.Background())
		if !slices.Equal(p.nodes, silent) {
			t.Fatalf("after pass %d the quiesced nodes are %v, want only the silent ones %v", pass, p.nodes, silent)
		}
	}
	slices.Sort(notices.nodes)
	if !slices.Equal(notices.nodes, silent) {
		t.Fatalf("notices name %v, want one for each of %v", notices.nodes, silent)
	}
}

// restoreRig runs whole janitor passes for one quiesced node over the real
// queue, with the agent's side of a restore: the claim, the agent's own journal
// and the report.
type restoreRig struct {
	t       *testing.T
	p       *quiescedNodesPlatform
	st      *storesqlite.Store
	c       *Controller
	journal *actionjournal.Journal
}

func newRestoreRig(t *testing.T) *restoreRig {
	t.Helper()
	saved := acceleratorHostRestoreWait
	acceleratorHostRestoreWait = 50 * time.Millisecond
	t.Cleanup(func() { acceleratorHostRestoreWait = saved })
	journal, err := actionjournal.Open(filepath.Join(t.TempDir(), "journal"))
	if err != nil {
		t.Fatal(err)
	}
	r := &restoreRig{t: t, p: &quiescedNodesPlatform{}, journal: journal}
	_, r.st = stackTestControllerWithActuator(t, r.p, &blockingActuator{})
	r.c = r.controller()
	return r
}

// controller returns a new controller on the same store and platform.
func (r *restoreRig) controller() *Controller {
	return New(r.st, nil, nil, nil, nil, r.p, agentrpc.New(r.st, 0), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// pass runs one janitor pass with node-a quiesced.
func (r *restoreRig) pass() {
	r.p.nodes = []string{"node-a"}
	r.c.restoreAbandonedAcceleratorStacks(context.Background())
}

// queued returns the IDs of the node's restores that no incident owns, oldest
// first.
func (r *restoreRig) queued() []string {
	r.t.Helper()
	rows, err := r.st.SQL.QueryContext(context.Background(),
		`SELECT id FROM actions WHERE node='node-a' AND incident_id='' ORDER BY created_at, id`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			r.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return ids
}

func (r *restoreRig) enqueue(a types.Action) {
	r.t.Helper()
	a.Type, a.Timeout = types.ActionRestoreAcceleratorHost, acceleratorHostRestoreTimeout
	a.Params = map[string]string{"host_state_key": "node-a"}
	if err := r.st.EnqueueAction(context.Background(), "node-a", a); err != nil {
		r.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // the order is by the time of creation
}

// claim hands the agent its next action, which must be id.
func (r *restoreRig) claim(id string) *types.QueuedAction {
	r.t.Helper()
	claimed, err := r.st.ClaimNextAction(context.Background(), "node-a", "boot-1", time.Minute)
	if err != nil {
		r.t.Fatalf("claiming %s: %v", id, err)
	}
	if claimed.Action.ID != id {
		r.t.Fatalf("the agent gets %s, want %s", claimed.Action.ID, id)
	}
	return claimed
}

// finish runs a claimed action through the agent's journal and reports it.
func (r *restoreRig) finish(claimed *types.QueuedAction, ok bool) {
	r.t.Helper()
	id := claimed.Action.ID
	if _, err := r.journal.RecordReceived(claimed.Action); err != nil {
		r.t.Fatalf("the agent refuses the restore: %v", err)
	}
	if _, err := r.journal.SetClaim(id, claimed.LeaseToken, claimed.LeaseExpiresAt); err != nil {
		r.t.Fatalf("the agent refuses the restore: %v", err)
	}
	if _, err := r.journal.MarkRunning(id); err != nil {
		r.t.Fatal(err)
	}
	result := types.ActionResult{ActionID: id, OK: ok, StartedAt: time.Now(), FinishedAt: time.Now()}
	if _, err := r.journal.RecordOutcome(id, result); err != nil {
		r.t.Fatal(err)
	}
	if err := r.st.CompleteClaimedAction(context.Background(), id, claimed.LeaseToken, "boot-1", result); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.journal.MarkReported(id); err != nil {
		r.t.Fatal(err)
	}
}

// Every restore attempt after a finished one has an ID the agent has not
// reported yet: after failures, after a success and a later quiesce, after a
// controller restart, and after retention removed the finished rows. The
// finished attempt leaves the queue.
func TestRestoreAttemptsNeverRepeatAnID(t *testing.T) {
	r := newRestoreRig(t)
	seen := map[string]int{}
	for i, attempt := range []struct {
		ok             bool
		restart, prune bool
	}{
		{ok: false}, {ok: false}, {ok: false}, {ok: true}, {ok: true},
		{ok: true, restart: true}, {ok: false, restart: true}, {ok: true, prune: true}, {ok: true},
	} {
		if attempt.restart {
			r.c = r.controller()
		}
		if attempt.prune {
			if _, err := r.st.SQL.ExecContext(context.Background(), `DELETE FROM actions`); err != nil {
				t.Fatal(err)
			}
		}
		r.pass()
		ids := r.queued()
		if len(ids) != 0 {
			if before, ok := seen[ids[len(ids)-1]]; ok {
				t.Fatalf("attempt %d has the ID of the finished attempt %d", i, before)
			}
		}
		if len(ids) != 1 {
			t.Fatalf("attempt %d: the queue holds %v, want the new attempt", i, ids)
		}
		seen[ids[0]] = i
		r.finish(r.claim(ids[0]), attempt.ok)
	}
	if len(seen) != 9 {
		t.Fatalf("%d IDs, want 9", len(seen))
	}
}

// A restore that an earlier version left in the queue is taken over while it
// is in flight; one that belongs to an incident's step is not, and the attempt
// after them is a new action.
func TestRestoreAttemptTakesOverAnEarlierVersionsAction(t *testing.T) {
	r := newRestoreRig(t)
	// The first two IDs that earlier versions gave the restores of node-a.
	const earlier, second = "a697492fb25d7387", "b4239ebb06603549"
	r.enqueue(types.Action{ID: "of-a-step", IncidentID: "inc-1"})
	r.enqueue(types.Action{ID: earlier})
	r.pass()
	if got := r.queued(); !slices.Equal(got, []string{earlier}) {
		t.Fatalf("the queue holds %v, want only the restore in flight, %s", got, earlier)
	}
	if err := r.st.CompleteAction(context.Background(), earlier, types.ActionResult{ActionID: earlier}); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if got := r.queued(); len(got) != 1 || got[0] == earlier || got[0] == second {
		t.Fatalf("after the finished attempt the queue holds %v, want one new action", got)
	}
	if _, err := r.st.GetAction(context.Background(), "of-a-step"); err != nil {
		t.Fatalf("the action of an incident's step: %v", err)
	}
}

// A janitor pass takes over the attempt that is in flight, also after a
// controller restart, and queues no other one beside it. When an earlier
// controller left two in flight, the passes follow the older one and then the
// other, and the next attempt is queued only once both have ended.
func TestRestartedControllerQueuesNoRestoreBesideOneInFlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		left []string
	}{
		{"one from the pass before", nil},
		{"two from an earlier controller", []string{"older", "a-younger"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRestoreRig(t)
			restartAndPass := func() {
				r.c = r.controller()
				r.pass()
				r.pass()
			}
			for _, id := range tc.left {
				r.enqueue(types.Action{ID: id})
			}

			restartAndPass()
			inFlight := r.queued()
			if len(inFlight) != max(1, len(tc.left)) || (tc.left != nil && !slices.Equal(inFlight, tc.left)) {
				t.Fatalf("the queue holds %v, want %v or one new attempt", inFlight, tc.left)
			}
			ended := slices.Clone(inFlight)
			for len(inFlight) > 0 {
				claimed := r.claim(inFlight[0])
				restartAndPass()
				if got := r.queued(); !slices.Equal(got, inFlight) {
					t.Fatalf("during the agent's work the queue holds %v, want %v", got, inFlight)
				}
				r.finish(claimed, false)
				if inFlight = inFlight[1:]; len(inFlight) == 0 {
					break
				}
				restartAndPass()
				if got := r.queued(); !slices.Equal(got, inFlight) {
					t.Fatalf("after a restart the queue holds %v, want %v", got, inFlight)
				}
			}
			restartAndPass()
			if got := r.queued(); len(got) != 1 || slices.Contains(ended, got[0]) {
				t.Fatalf("after every attempt ended the queue holds %v, want one new attempt, none of %v", got, ended)
			}
		})
	}
}

// Two controllers whose passes overlap follow one restore: the node's queue
// never holds a second one.
func TestOverlappingControllersFollowOneRestore(t *testing.T) {
	r := newRestoreRig(t)
	platforms := [2]*quiescedNodesPlatform{{}, {}}
	for round := range 5 {
		var wg sync.WaitGroup
		for _, p := range platforms {
			p.nodes = []string{"node-a"}
			c := New(r.st, nil, nil, nil, nil, p, agentrpc.New(r.st, 0), nil,
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			wg.Go(func() { c.restoreAbandonedAcceleratorStacks(context.Background()) })
		}
		wg.Wait()
		ids := r.queued()
		if len(ids) != 1 {
			t.Fatalf("round %d: the queue holds %v, want one restore", round, ids)
		}
		r.finish(r.claim(ids[0]), false)
	}
}
