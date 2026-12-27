// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/notify/pagerduty"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	sizeCommand = "resize train --num-nodes 4 to record the size it has now, 4 nodes per zone"
	// sizeSecret stands for what a cloud error can carry; no notice may.
	sizeSecret = "projects/private-test"
)

// sizedPlatform is a cloud that keeps the node count of pool train it last
// set, as GKE does: asking for a successor raises it, and deleting a machine
// does not lower it. The pool has four nodes.
type sizedPlatform struct {
	*plannedPlatform
	smu sync.Mutex
	// recorded is the cloud's record; drift is what others changed in the
	// pool's current size.
	recorded, drift     int
	autoscaled, waiting bool
	observeErr, setErr  error
	// ignoreSet takes a write without an effect.
	ignoreSet bool
	// unclear is why the cloud cannot tell the size.
	unclear   string
	sets      int
	observed  int
	noCommand bool
	// atSet runs as a write arrives.
	atSet func()
	// atReread runs between the read before a write and the read of the write.
	atReread func()
	// atPlan runs once a remove-first plan is made, before it is recorded.
	atPlan func()
	// untold is a record that shows no size.
	untold bool
	// nowUntold leaves out the size the pool has now.
	nowUntold bool
	// gone is a pool that was deleted.
	gone bool
}

var _ platform.PoolSizeRecorder = (*sizedPlatform)(nil)

func newSizedPlatform() *sizedPlatform {
	p := &sizedPlatform{plannedPlatform: newPlannedPlatform(), recorded: 4}
	p.unmarked = true
	p.labels = map[string]string{"cloud.google.com/gke-nodepool": "train"}
	return p
}

func (p *sizedPlatform) change(f func()) {
	p.smu.Lock()
	defer p.smu.Unlock()
	f()
}

func (p *sizedPlatform) writes() int {
	p.smu.Lock()
	defer p.smu.Unlock()
	return p.sets
}

func (p *sizedPlatform) PrepareSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error) {
	next, err := p.successorPlatform.PrepareSuccessor(ctx, pin, s)
	if s.Phase == cloud.SuccessorPlanned {
		p.change(func() { p.recorded = 5 })
	}
	return next, err
}

func (p *sizedPlatform) PlanRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, op string) (cloud.RemoveFirstPlan, error) {
	if err := p.RemoveFirstAvailable(ctx, pin); err != nil {
		return cloud.RemoveFirstPlan{}, err
	}
	plan, err := p.plannedPlatform.PlanRemoveFirst(ctx, pin, op)
	plan.Pool = "train"
	if p.atPlan != nil {
		p.atPlan()
	}
	return plan, err
}

func (p *sizedPlatform) RemoveFirstAvailable(context.Context, cloud.NodeIdentity) error {
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.recorded > 4+p.drift {
		return &removefirst.PoolRestriction{Reason: "node pool train has fewer nodes than the cloud has on record"}
	}
	return nil
}

func (p *sizedPlatform) RecordsPoolSize() bool { return true }

func (p *sizedPlatform) ObserveRecordedSize(_ context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	p.smu.Lock()
	defer p.smu.Unlock()
	p.observed++
	out := addfirst.RecordedSize{Size: "4 nodes per zone", Command: sizeCommand, Now: fmt.Sprintf("%d nodes per zone", 4+p.drift)}
	if p.recorded > 0 {
		out.Recorded = fmt.Sprintf("%d nodes per zone", p.recorded)
	}
	if p.nowUntold {
		out.Now = ""
	}
	if p.noCommand {
		out.Command = ""
	}
	switch {
	case p.observeErr != nil:
		return out, p.observeErr
	case p.gone:
		out = addfirst.RecordedSize{State: addfirst.SizeGone, Size: out.Size}
	case p.autoscaled:
		out.State = addfirst.SizeAutoscaled
	case p.waiting:
		out.State = addfirst.SizeWaiting
	case p.unclear != "":
		out.State, out.Why = addfirst.SizeUnclear, p.unclear
	case p.untold:
		out.State = addfirst.SizeStale
	case p.recorded == 4+p.drift:
		out.State = addfirst.SizeRecorded
	case p.recorded < 4+p.drift:
		out.State = addfirst.SizeSmaller
	default:
		out.State = addfirst.SizeStale
	}
	return out, nil
}

func (p *sizedPlatform) SetRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	if p.atReread != nil {
		p.change(p.atReread)
	}
	out, err := p.ObserveRecordedSize(ctx, s)
	if err != nil || out.State != addfirst.SizeStale {
		return out, err
	}
	p.smu.Lock()
	defer p.smu.Unlock()
	if p.atSet != nil {
		p.atSet()
	}
	p.sets++
	if p.setErr != nil {
		return out, p.setErr
	}
	if !p.ignoreSet {
		p.recorded = 4
	}
	return out, nil
}

func sizedFixture(t *testing.T, p *sizedPlatform, strategy recoverymode.Strategy) (*Controller, *sqlite.Store, *recordingNotifier) {
	t.Helper()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p.successorPlatform, strategy)
	c.platform = p
	return c, st, notifier
}

// sizeOpen stores an incident on node whose add-first operation ended as
// replaced ago, with the pool's size still to record.
func sizeOpen(t *testing.T, st *sqlite.Store, p *sizedPlatform, id, node string, ago time.Duration) *types.Incident {
	t.Helper()
	inc := keptIncident(types.StateResolved, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
	ended := time.Now().UTC().Add(-ago)
	inc.ID, inc.Target.Node = id, node
	inc.CloudIdentity = &cloud.NodeIdentity{Node: node, NodeUID: "uid-" + node, InstanceID: "i-" + node, ProviderID: "aws:///zone/i-" + node}
	inc.Successor.Operation, inc.Successor.Instance = id+"-a0", "i-"+node
	inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorReplaced, &ended
	inc.Successor.PoolSize = &types.PoolSizeRecord{State: types.PoolSizePending}
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	p.change(func() { p.recorded = 5 })
	return inc
}

// changeRecord edits the stored record of id.
func changeRecord(t *testing.T, st *sqlite.Store, id string, f func(*types.SuccessorRecord)) {
	t.Helper()
	inc := mustIncident(t, st, id)
	f(inc.Successor)
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

// sweepSizes runs n passes of the follow-up and of the notices.
func sweepSizes(c *Controller, n int) {
	for range n {
		c.sweepPoolSizes(context.Background())
		c.sweepSuccessorNotices(context.Background())
	}
}

func sizeEntries(entries []*types.AuditEntry) []string {
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Action, "successor-size-") {
			out = append(out, e.Action)
		}
	}
	return out
}

func sizeNotices(r *recordingNotifier) []notify.NotifyEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.NotifyEvent
	for _, ev := range r.events {
		if ev.Kind == notify.EventPoolSizeNotRecorded {
			out = append(out, ev)
		}
	}
	return out
}

func sizeState(state string) func(*types.Incident) bool {
	return func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.PoolSize != nil && inc.Successor.PoolSize.State == state
	}
}

// Every way an operation that asked for a successor ends without an operator
// has the pool's size recorded once, written to the record before it is
// sent, and the operation keeps its outcome.
func TestPoolSizeIsRecordedAfterAnAddFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(*sizedPlatform)
		agent   bool
		outcome string
	}{
		"replaced": {agent: true, outcome: types.SuccessorReplaced},
		"no quota": {setup: func(p *sizedPlatform) {
			p.capacity = &capacityreason.Failure{Reason: capacityreason.Quota, Cause: errors.New("quota")}
		}, outcome: types.SuccessorCapacityDenied},
		"released": {setup: func(p *sizedPlatform) { p.nodeReady = false }, outcome: types.SuccessorReleased},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			if tc.setup != nil {
				tc.setup(p)
			}
			c, st, notifier := successorFixtureTimeout(t, recoverymode.Automatic, p.successorPlatform, "", 200*time.Millisecond)
			c.platform = p
			if tc.agent {
				registerSuccessorAgent(t, st, 8)
			}
			id := openOn(t, c, "n1")
			p.atSet = func() {
				rec := mustIncident(t, st, id).Successor
				if rec.PoolSize == nil || rec.PoolSize.State != types.PoolSizeSending || rec.PoolSize.Sends != 1 || rec.PoolSize.SentAt == nil {
					t.Errorf("the write was sent with the record at %+v", rec.PoolSize)
				}
			}
			inc := waitSettled(t, c, st, id, sizeState(types.PoolSizeSet))
			sweepSizes(c, 3)
			entries := trail(t, st, id)
			if s := inc.Successor; s.Outcome != tc.outcome || s.Notice != "" || s.FollowUp() || s.PoolSize.Size != "4 nodes per zone" || s.PoolSize.EndedAt == nil {
				t.Fatalf("successor = %+v, size %+v%s", s, s.PoolSize, dump(entries))
			}
			if got := sizeEntries(entries); !slices.Equal(got, []string{poolSizeIntentAction, poolSizeSetAction}) || p.writes() != 1 || len(sizeNotices(notifier)) != 0 {
				t.Fatalf("audit %q, %d writes%s", got, p.writes(), dump(entries))
			}
			if !auditHas(entries, poolSizeSetAction, "GKE has the size of node pool train on record: 4 nodes per zone") {
				t.Fatalf("the audit does not name the size%s", dump(entries))
			}
		})
	}
}

// An operation that never asked for a successor, one handed to an operator
// and a cloud that keeps no size leave nothing to record.
func TestPoolSizeAfterOutcome(t *testing.T) {
	c, _, _ := sizedFixture(t, newSizedPlatform(), "")
	plain, _, _ := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
	record := func(phase cloud.SuccessorPhase, at time.Time) *types.SuccessorRecord {
		return &types.SuccessorRecord{Successor: cloud.Successor{Phase: phase, RequestedAt: at}}
	}
	for name, tc := range map[string]struct {
		c       *Controller
		rec     *types.SuccessorRecord
		outcome string
		want    bool
	}{
		"replaced":           {c, record(cloud.SuccessorCreated, time.Now()), types.SuccessorReplaced, true},
		"released":           {c, record(cloud.SuccessorCreated, time.Now()), types.SuccessorReleased, true},
		"requesting, denied": {c, record(cloud.SuccessorPlanned, time.Now()), types.SuccessorCapacityDenied, true},
		"handed over":        {c, record(cloud.SuccessorCreated, time.Now()), types.SuccessorHandedOver, false},
		"never planned":      {c, record("", time.Time{}), types.SuccessorNotCreated, false},
		"never requested":    {c, record(cloud.SuccessorPlanned, time.Time{}), types.SuccessorNotCreated, false},
		"no size kept":       {plain, record(cloud.SuccessorCreated, time.Now()), types.SuccessorReplaced, false},
	} {
		if got := tc.c.poolSizeAfter(tc.rec, tc.outcome); (got != nil) != tc.want || got != nil && got.State != types.PoolSizePending {
			t.Errorf("%s: follow-up %+v, want one: %v", name, got, tc.want)
		}
	}
}

// A controller that stops between the delete of the old machine and the
// write leaves both on the record: the next one writes the size.
func TestPoolSizeRestartBeforeTheWrite(t *testing.T) {
	p := newSizedPlatform()
	p.waiting = true
	c, st, _ := sizedFixture(t, p, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, sizeState(types.PoolSizePending))
	if s := mustIncident(t, st, id).Successor; s.Outcome != types.SuccessorReplaced || p.writes() != 0 {
		t.Fatalf("before the restart: %+v, %d writes", s, p.writes())
	}
	p.change(func() { p.waiting = false })
	next := restartWith(t, c, st, p)
	waitSettled(t, next, st, id, sizeState(types.PoolSizeSet))
	if _, _, replaced, _, _ := p.counts(); replaced != 1 || p.writes() != 1 {
		t.Fatalf("%d replacements, %d writes, want one of each%s", replaced, p.writes(), dump(trail(t, st, id)))
	}
}

// rewindSize moves the last write of id's follow-up to by earlier.
func rewindSize(t *testing.T, st *sqlite.Store, id string, by time.Duration) {
	t.Helper()
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		at := s.PoolSize.SentAt.Add(-by)
		s.PoolSize.SentAt = &at
	})
}

// A write whose answer was lost with the controller is not sent again. The
// size it left is read: one that does not show within a minute is told once,
// as not confirmed, since the write may have arrived.
func TestPoolSizeRestartAfterTheWrite(t *testing.T) {
	for name, taken := range map[string]bool{"taken": true, "not taken": false} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
			p.change(func() { p.setErr, p.ignoreSet = context.Canceled, true })
			sweepSizes(c, 1)
			if got := mustIncident(t, st, inc.ID); !sizeState(types.PoolSizeSending)(got) || got.Successor.PoolSize.Sends != 1 {
				t.Fatalf("after the lost answer: %+v", got.Successor.PoolSize)
			}
			p.change(func() {
				p.setErr, p.ignoreSet = nil, false
				if taken {
					p.recorded = 4
				}
			})
			next := restartWith(t, c, st, p)
			next.notifier = notifier
			sweepSizes(next, 3)
			want, told := types.PoolSizeSending, 0
			if taken {
				want = types.PoolSizeSet
			}
			if got := mustIncident(t, st, inc.ID).Successor.PoolSize; got.State != want || p.writes() != 1 || len(sizeNotices(notifier)) != 0 {
				t.Fatalf("right after the restart: %+v, %d writes", got, p.writes())
			}
			audit := []string{poolSizeIntentAction, poolSizeSetAction}
			if !taken {
				rewindSize(t, st, inc.ID, poolSizeShows)
				sweepSizes(next, 3)
				want, told, audit[1] = types.PoolSizeNotSet, 1, poolSizeNotSetAction
			}
			got, sent := mustIncident(t, st, inc.ID).Successor.PoolSize, sizeNotices(notifier)
			if got.State != want || got.Sends != 1 || got.Unconfirmed == taken || p.writes() != 1 || len(sent) != told {
				t.Fatalf("a minute later: %+v, %d writes, notices %+v", got, p.writes(), sent)
			}
			if told > 0 && !strings.Contains(sent[0].Message, "could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and GKE has 5 nodes per zone on record. ") {
				t.Fatalf("notice %q", sent[0].Message)
			}
			if got := sizeEntries(trail(t, st, inc.ID)); !slices.Equal(got, audit) {
				t.Fatalf("audit %q", got)
			}
		})
	}
}

// A write the cloud refuses is not one it may have taken: it is sent again,
// three times in all, and leaves the replacement done. A person is then told
// once which pool, what it stops and the command, and the log they are sent
// to has the cloud's text of each refusal.
func TestPoolSizeWriteRefused(t *testing.T) {
	p := newSizedPlatform()
	p.setErr = fmt.Errorf("%w: %w", addfirst.ErrSizeRefused, &mutation.Failure{Reason: "recording failed", Cause: errors.New(sizeSecret + ": permission denied")})
	c, st, notifier := sizedFixture(t, p, "")
	logs := &jsonLog{}
	c.log = logs.logger()
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	for n := 1; n < poolSizeRefusals; n++ {
		waitSettled(t, c, st, id, func(inc *types.Incident) bool {
			return sizeState(types.PoolSizePending)(inc) && inc.Successor.PoolSize.Refusals == n && inc.Successor.PoolSize.Sends == 0 && inc.State == types.StateResolved
		})
		sweepSizes(c, 2)
		if p.writes() != n || len(sizeNotices(notifier)) != 0 {
			t.Fatalf("%d writes within a minute of refusal %d", p.writes(), n)
		}
		rewindSize(t, st, id, poolSizeRetry)
	}
	sweepSizes(c, 3)
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if s := inc.Successor; inc.State != types.StateResolved || s.Outcome != types.SuccessorReplaced || !s.PoolSize.NotSet() || s.PoolSize.Unconfirmed || s.PoolSize.Sends != 0 || s.PoolSize.Refusals != poolSizeRefusals || s.FollowUp() || p.writes() != poolSizeRefusals {
		t.Fatalf("state %s, successor %+v, size %+v, %d writes%s", inc.State, s, s.PoolSize, p.writes(), dump(entries))
	}
	if got := sizeEntries(entries); !slices.Equal(got, []string{poolSizeIntentAction, poolSizeNotSetAction}) {
		t.Fatalf("audit %q%s", got, dump(entries))
	}
	sent := sizeNotices(notifier)
	want := "Incident " + id + ": the node in node pool train was replaced, but the pool's size was not recorded with GKE: " +
		"GKE refused it 3 times. See the controller log for the full provider message." +
		" Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first. Run " + sizeCommand + "."
	if len(sent) != 1 || sent[0].Message != want {
		t.Fatalf("notices %+v, want one saying\n%s", sent, want)
	}
	if fact := sizeFact(inc); fact != "not recorded with GKE: GKE refused it 3 times. See the controller log for the full provider message." {
		t.Errorf("the replacement says %q", fact)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if got := strings.Count(logs.buf.String(), sizeSecret); got < poolSizeRefusals {
		t.Errorf("%d refusals in the log, want each", got)
	}
	data, err := json.Marshal([]any{inc, entries, sent})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), sizeSecret) {
		t.Fatalf("the record carries the cloud's error: %s", data)
	}
}

// Past the deadline a refused write is the last one, also when the
// controller stopped before the refusal was told.
func TestPoolSizeRefusedPastTheDeadline(t *testing.T) {
	for name, stopped := range map[string]bool{"in the same pass": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			p.setErr = addfirst.ErrSizeRefused
			c, st, notifier := sizedFixture(t, p, "")
			writes := 1
			id := sizeOpen(t, st, p, "inc-1", "n2", 2*poolSizeDeadline).ID
			if stopped {
				changeRecord(t, st, id, func(s *types.SuccessorRecord) {
					now := time.Now()
					s.PoolSize.Refusals, s.PoolSize.SentAt = 1, &now
				})
				c, writes = restartWith(t, c, st, p), 0
				c.notifier = notifier
			}
			sweepSizes(c, 1)
			s, sent := mustIncident(t, st, id).Successor.PoolSize, sizeNotices(notifier)
			if !s.NotSet() || s.Sends != 0 || p.writes() != writes || len(sent) != 1 || !strings.Contains(sent[0].Message, "was not recorded with GKE: GKE refused it. See the controller log") {
				t.Fatalf("size %+v, %d writes, notices %+v", s, p.writes(), sent)
			}
		})
	}
}

// sizeFact is what the CLI and the panel say of the pool's size.
func sizeFact(inc *types.Incident) string {
	for _, f := range inc.Successor.Facts(time.Now(), nil) {
		if f.Label == "pool size" {
			return f.Text
		}
	}
	return ""
}

// A write without an effect that shows is the only one. Every place says that
// the size is not confirmed, whether GKE still has the larger size on record,
// shows none, or gave no answer to the write, and sends nobody to a log that
// has nothing of it.
func TestPoolSizeWriteWithoutEffect(t *testing.T) {
	const after = ". Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first."
	for name, tc := range map[string]struct {
		recorded    int
		setErr      error
		ago         time.Duration
		shows, todo string
	}{
		"the old size":  {recorded: 5, ago: time.Minute, shows: "GKE has 5 nodes per zone on record", todo: " Run " + sizeCommand + "."},
		"no answer":     {recorded: 5, setErr: errors.New("unavailable"), ago: time.Minute, shows: "GKE has 5 nodes per zone on record", todo: " Run " + sizeCommand + "."},
		"past the hour": {recorded: 5, ago: 2 * poolSizeDeadline, shows: "GKE has 5 nodes per zone on record", todo: " Run " + sizeCommand + "."},
		"no size": {ago: time.Minute, shows: "GKE does not show the size on record",
			todo: " Check the size of pool train: if it has 4 nodes per zone, run " + sizeCommand + "."},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			p.ignoreSet, p.setErr = true, tc.setErr
			c, st, notifier := sizedFixture(t, p, "")
			id := sizeOpen(t, st, p, "inc-1", "n2", tc.ago).ID
			sweepSizes(c, 1)
			p.change(func() { p.recorded, p.untold = tc.recorded, tc.recorded == 0 })
			if tc.ago < poolSizeDeadline {
				sweepSizes(c, 2)
				if s := mustIncident(t, st, id).Successor.PoolSize; !s.Open() || p.writes() != 1 {
					t.Fatalf("right after the write: %+v, %d writes", s, p.writes())
				}
				rewindSize(t, st, id, poolSizeShows)
			}
			sweepSizes(c, 1)
			inc, sent := mustIncident(t, st, id), sizeNotices(notifier)
			told := "could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and " + tc.shows
			want := "Incident inc-1: the node in node pool train was replaced, but the pool's size " + told + after + tc.todo
			if len(sent) != 1 || sent[0].Message != want || p.writes() != 1 || inc.Successor.PoolSize.Open() {
				t.Fatalf("%d writes, notices %+v, want one saying\n%s", p.writes(), sent, want)
			}
			if fact := sizeFact(inc); fact != told {
				t.Errorf("the replacement says %q", fact)
			}
			if entries := trail(t, st, id); !auditHas(entries, poolSizeNotSetAction, "the size of node pool train "+told) {
				t.Errorf("no row of the outcome%s", dump(entries))
			}
		})
	}
}

// hangingRecorder is a cloud that answers neither read, or not the write.
type hangingRecorder struct {
	*sizedPlatform
	read, write bool
}

func (p *hangingRecorder) ObserveRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	if p.read {
		<-ctx.Done()
		return addfirst.RecordedSize{}, ctx.Err()
	}
	return p.sizedPlatform.ObserveRecordedSize(ctx, s)
}

func (p *hangingRecorder) SetRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	if p.write {
		<-ctx.Done()
		return addfirst.RecordedSize{}, ctx.Err()
	}
	return p.sizedPlatform.SetRecordedSize(ctx, s)
}

// A cloud that does not answer leaves the pass the time to save what it
// knows: past the deadline the follow-up ends, and a write that was never
// sent is not counted as one, before the deadline as well.
func TestPoolSizeCloudDoesNotAnswer(t *testing.T) {
	for name, hang := range map[string]*hangingRecorder{"the first read": {read: true}, "the read before the write": {write: true}} {
		for when, ago := range map[string]time.Duration{"in the hour": time.Minute, "past the hour": 2 * poolSizeDeadline} {
			t.Run(name+" "+when, func(t *testing.T) {
				p := newSizedPlatform()
				c, st, notifier := sizedFixture(t, p, "")
				id := sizeOpen(t, st, p, "inc-1", "n2", ago).ID
				// The hold is on the record alone: a new controller has it.
				c = restartWith(t, c, st, p)
				c.notifier = notifier
				c.platform = &hangingRecorder{p, hang.read, hang.write}
				ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
				defer cancel()
				if err := c.advancePoolSize(ctx, mustIncident(t, st, id)); err != nil && !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
					t.Fatalf("the pass ended with %v, its own time %v", err, ctx.Err())
				}
				c.sweepSuccessorNotices(t.Context())
				s, notices := mustIncident(t, st, id).Successor.PoolSize, 0
				if ago > poolSizeDeadline {
					notices = 1
				}
				if s.Open() != (notices == 0) || s.State == types.PoolSizeSending || s.Sends != 0 || p.writes() != 0 || len(sizeNotices(notifier)) != notices {
					t.Fatalf("size %+v, notices %+v", s, sizeNotices(notifier))
				}
			})
		}
	}
}

// A step about to run out of time leaves its own follow-up to the reconcile
// pass: what it could not read in that time says nothing of the pool.
func TestPoolSizeStepWithoutTime(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	inc := sizeOpen(t, st, p, "inc-1", "n2", 2*poolSizeDeadline)
	inc = mustIncident(t, st, inc.ID)
	ctx, cancel := context.WithTimeout(t.Context(), poolSizeStepTime/2)
	defer cancel()
	c.advanceOwnPoolSize(ctx, inc)
	if s := mustIncident(t, st, inc.ID).Successor.PoolSize; s.State != types.PoolSizePending || p.observed != 0 {
		t.Fatalf("size %+v after %d reads", s, p.observed)
	}
	sweepSizes(c, 2)
	if s := mustIncident(t, st, inc.ID).Successor.PoolSize; s.State != types.PoolSizeSet || len(sizeNotices(notifier)) != 0 {
		t.Fatalf("size %+v, notices %+v", s, sizeNotices(notifier))
	}
}

// A pool that came under the autoscaler after the replacement is not
// written: one audit row says so, also when the controller stops between
// the read and the row, and nobody is notified.
func TestPoolSizeAutoscaledSince(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	p.change(func() { p.autoscaled = true })
	// Stops after the read, before the row.
	ctx, crash := context.WithCancel(context.Background())
	crash()
	if err := c.advancePoolSize(ctx, mustIncident(t, st, inc.ID)); err == nil {
		t.Fatal("the row was written by a stopped controller")
	}
	if got := mustIncident(t, st, inc.ID); !got.Successor.PoolSize.Open() || len(sizeEntries(trail(t, st, inc.ID))) != 0 {
		t.Fatalf("after the stop: %+v", got.Successor.PoolSize)
	}
	next := restartWith(t, c, st, p)
	sweepSizes(next, 3)
	sweepSizes(restartWith(t, c, st, p), 3)
	got, entries := mustIncident(t, st, inc.ID), trail(t, st, inc.ID)
	if s := got.Successor; s.PoolSize.State != types.PoolSizeAutoscaled || s.Notice != "" || s.Outcome != types.SuccessorReplaced || p.writes() != 0 {
		t.Fatalf("successor %+v, size %+v, %d writes", s, s.PoolSize, p.writes())
	}
	if rows := sizeEntries(entries); !slices.Equal(rows, []string{poolSizeNotSetAction}) ||
		!auditHas(entries, poolSizeNotSetAction, "operation inc-1-a0: size not recorded: the pool is under the cluster autoscaler, which owns its size") {
		t.Fatalf("audit %q%s", rows, dump(entries))
	}
	if len(sizeNotices(notifier)) != 0 {
		t.Fatalf("notices %+v", sizeNotices(notifier))
	}
}

// A pool whose size cannot be told is not written. The notice says why, and
// which command when there is one.
func TestPoolSizeNotTold(t *testing.T) {
	const tail = " Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first."
	for name, tc := range map[string]struct {
		setup   func(*sizedPlatform)
		ago     time.Duration
		outcome string
		want    string
	}{
		"size changed": {setup: func(p *sizedPlatform) { p.unclear = "node pool train has 3 nodes per zone now" }, ago: time.Minute,
			want: "Incident inc-1: the node in node pool train was replaced, but the pool's size was not recorded with GKE: node pool train has 3 nodes per zone now." + tail + " Run " + sizeCommand + "."},
		"withdrawn": {setup: func(p *sizedPlatform) { p.unclear = "node pool train has 3 nodes per zone now" }, ago: time.Minute, outcome: types.SuccessorReleased,
			want: "Incident inc-1: the replacement in node pool train was withdrawn, but the pool's size was not recorded with GKE: node pool train has 3 nodes per zone now." + tail + " Run " + sizeCommand + "."},
		"zones changed": {setup: func(p *sizedPlatform) { p.unclear, p.noCommand = "the zones changed", true }, ago: time.Minute,
			want: "Incident inc-1: the node in node pool train was replaced, but the pool's size was not recorded with GKE: the zones changed." + tail + " Check the size of pool train."},
		"unread": {setup: func(p *sizedPlatform) { p.observeErr = errors.New(sizeSecret) }, ago: 2 * poolSizeDeadline,
			want: "Incident inc-1: the node in node pool train was replaced, but the pool's size was not recorded with GKE: the pool could not be read, more than an hour after the replacement ended" + cloudLogHint + tail +
				" Check the size of pool train: if it has 4 nodes per zone, run " + sizeCommand + "."},
		"still changing": {setup: func(p *sizedPlatform) { p.waiting = true }, ago: 2 * poolSizeDeadline,
			want: "Incident inc-1: the node in node pool train was replaced, but the pool's size was not recorded with GKE: the pool was still changing more than an hour after the replacement ended." + tail +
				" Check the size of pool train: if it has 4 nodes per zone, run " + sizeCommand + "."},
		"unread, in time":         {setup: func(p *sizedPlatform) { p.observeErr = errors.New(sizeSecret) }, ago: time.Minute},
		"still changing, in time": {setup: func(p *sizedPlatform) { p.waiting = true }, ago: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			inc := sizeOpen(t, st, p, "inc-1", "n2", tc.ago)
			if tc.outcome != "" {
				changeRecord(t, st, inc.ID, func(s *types.SuccessorRecord) { s.Outcome = tc.outcome })
			}
			p.change(func() { tc.setup(p) })
			sweepSizes(c, 3)
			sent, got := sizeNotices(notifier), mustIncident(t, st, inc.ID)
			if p.writes() != 0 {
				t.Fatalf("%d writes", p.writes())
			}
			if tc.want == "" {
				if len(sent) != 0 || !got.Successor.PoolSize.Open() {
					t.Fatalf("notices %+v, size %+v, want it still open", sent, got.Successor.PoolSize)
				}
				return
			}
			if len(sent) != 1 || sent[0].Message != tc.want {
				t.Fatalf("notices %+v, want one saying\n%s", sent, tc.want)
			}
			if strings.Contains(sent[0].Message, "i-n") || !got.Successor.PoolSize.NotSet() || got.State != types.StateResolved {
				t.Fatalf("state %s, size %+v, message %s", got.State, got.Successor.PoolSize, sent[0].Message)
			}
			if rows := sizeEntries(trail(t, st, inc.ID)); !slices.Equal(rows, []string{poolSizeNotSetAction}) {
				t.Fatalf("audit %q", rows)
			}
		})
	}
}

// A write would undo another replacement's change of the pool's size, so it
// waits while one is on record, and only for one of the same pool.
func TestPoolSizeWaitsForAnotherReplacement(t *testing.T) {
	now := time.Now().UTC()
	adding := func(pool string, phase cloud.SuccessorPhase, at time.Time) func(*types.Incident) {
		return func(inc *types.Incident) {
			inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "inc-2-a0", Pool: pool, Phase: phase, RequestedAt: at}}
		}
	}
	removing := func(pool string) func(*types.Incident) {
		return func(inc *types.Incident) {
			inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "inc-2-a0", Pool: pool, Phase: cloud.RemoveFirstDeleting, PlannedAt: now}}
		}
	}
	for name, tc := range map[string]struct {
		other func(*types.Incident)
		waits bool
	}{
		"add-first requested":          {adding("train", cloud.SuccessorRequested, now), true},
		"add-first requesting":         {adding("train", cloud.SuccessorPlanned, now), true},
		"add-first only planned":       {adding("train", cloud.SuccessorPlanned, time.Time{}), false},
		"add-first of another pool":    {adding("other", cloud.SuccessorRequested, now), false},
		"remove-first":                 {removing("train"), true},
		"remove-first of another pool": {removing("other"), false},
		"add-first in another cloud": {func(inc *types.Incident) {
			adding("train", cloud.SuccessorRequested, now)(inc)
			inc.CloudIdentity.ProviderID = "gce://p/z/i"
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, _ := sizedFixture(t, p, "")
			inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
			other := keptIncident(types.StateExecuting, "", "", "")
			other.ID, other.Target.Node = "inc-2", "n3"
			tc.other(other)
			if err := st.CreateIncident(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			// The check just before the write is the one that counts.
			err := c.sendPoolSize(t.Context(), mustIncident(t, st, inc.ID), p, addfirst.RecordedSize{State: addfirst.SizeStale, Size: "4 nodes per zone"})
			sweepSizes(c, 2)
			got := mustIncident(t, st, inc.ID).Successor.PoolSize
			if waits := got.State == types.PoolSizePending && p.writes() == 0; err != nil || waits != tc.waits {
				t.Fatalf("%v: size %+v, %d writes, want it to wait: %v", err, got, p.writes(), tc.waits)
			}
			if !tc.waits {
				return
			}
			if p.observed != 0 {
				t.Fatalf("the size was read %d times while the pool was changing", p.observed)
			}
			end := mustIncident(t, st, other.ID)
			end.Successor, end.RemoveFirst = nil, nil
			if err := st.UpdateIncident(t.Context(), end); err != nil {
				t.Fatal(err)
			}
			sweepSizes(c, 2)
			if got := mustIncident(t, st, inc.ID).Successor.PoolSize; got.State != types.PoolSizeSet || p.writes() != 1 {
				t.Fatalf("after the other replacement: %+v, %d writes", got, p.writes())
			}
		})
	}
}

// Two follow-ups on one pool: one that cannot tell the size waits for the
// other's write, which may settle both.
func TestPoolSizeUnclearWaitsForTheOther(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	first := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	second := sizeOpen(t, st, p, "inc-2", "n3", time.Minute)
	p.change(func() { p.unclear = "it changed" })
	sweepSizes(c, 2)
	for _, id := range []string{first.ID, second.ID} {
		if got := mustIncident(t, st, id).Successor.PoolSize; got.State != types.PoolSizePending {
			t.Fatalf("%s: %+v, want it to wait for the other", id, got)
		}
	}
	p.change(func() { p.unclear = "" })
	sweepSizes(c, 2)
	for _, id := range []string{first.ID, second.ID} {
		if got := mustIncident(t, st, id).Successor.PoolSize; got.Open() || got.NotSet() {
			t.Fatalf("%s: %+v, want it settled", id, got)
		}
	}
	if p.writes() != 1 || len(sizeNotices(notifier)) != 0 {
		t.Fatalf("%d writes, notices %+v", p.writes(), sizeNotices(notifier))
	}
}

// A remove-first replacement in the pool of an add-first one holds before
// the node is cordoned until the size is on record, then plans that size.
func TestRemoveFirstWaitsForThePoolSize(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, recoverymode.RemoveFirst)
	inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	p.change(func() { p.waiting = true })
	id := openOn(t, c, "n1")
	const hold = "node pool train waits for the check of the size GKE has on record after the replacement of incident inc-1"
	waitSettled(t, c, st, id, func(*types.Incident) bool {
		return slices.ContainsFunc(trail(t, st, id), func(e *types.AuditEntry) bool { return strings.Contains(e.Result, hold) })
	})
	if got := mustIncident(t, st, id); got.RemoveFirst != nil || p.cordonedNode("n1") {
		t.Fatalf("the replacement went on while the size is open%s", dump(trail(t, st, id)))
	}
	p.change(func() { p.waiting = false })
	waitSettled(t, c, st, id, checkedEachPass(c, planEnded))
	if got := mustIncident(t, st, inc.ID).Successor.PoolSize; got.State != types.PoolSizeSet || p.writes() != 1 {
		t.Fatalf("size %+v, %d writes", got, p.writes())
	}
	entries := trail(t, st, id)
	if !auditHas(entries, "remove-first-planned", "set node pool train back to 4 nodes per zone") {
		t.Fatalf("the plan does not name the size%s", dump(entries))
	}
}

// At the replacement step itself, after the cordon, the plan waits too: the
// reason of a wait that ends with the controller names the pool.
func TestRemoveFirstPlanRefusedWhileThePoolSizeIsOpen(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, recoverymode.RemoveFirst)
	sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	next := keptIncident(types.StateExecuting, "", "", "")
	next.ID, next.Successor = "inc-2", nil
	if err := st.CreateIncident(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	const why = "node pool train waits for the check of the size GKE has on record after the replacement of incident inc-1"
	if err := c.awaitPoolSize(ctx, next); !errors.Is(err, errPoolSizeOpen) || !strings.Contains(err.Error(), why) {
		t.Fatalf("awaitPoolSize = %v", err)
	}
	plan := cloud.RemoveFirstPlan{Operation: "inc-2-a0", Instance: "i-n1", Pool: "train", Phase: cloud.RemoveFirstPlanned, PlannedAt: time.Now()}
	if err := c.claimRemoveFirst(t.Context(), next, plan); !errors.Is(err, errPoolSizeOpen) || !strings.HasPrefix(stepFailureDetail(err), errPoolSizeOpen.Error()+": "+why) {
		t.Fatalf("claimRemoveFirst = %v, shown as %q", err, stepFailureDetail(err))
	}
	if got := mustIncident(t, st, next.ID); got.RemoveFirst != nil {
		t.Fatalf("the plan was recorded: %+v", got.RemoveFirst)
	}
	sweepSizes(c, 2)
	if err := c.awaitPoolSize(t.Context(), next); err != nil {
		t.Fatalf("awaitPoolSize after the write = %v", err)
	}
	if err := c.claimRemoveFirst(t.Context(), next, plan); err != nil {
		t.Fatalf("claimRemoveFirst after the write = %v", err)
	}
}

// The replacement step waits for a size that is open before it plans, since
// the cloud would refuse the pool as a short one, and plans again when one
// opened while it planned.
func TestReplacementStepWaitsForThePoolSize(t *testing.T) {
	for name, whilePlanning := range map[string]bool{"before the plan": false, "while planning": true} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, _ := sizedFixture(t, p, recoverymode.RemoveFirst)
			next := mustIncident(t, st, openOn(t, c, "n1"))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var swept sync.WaitGroup
			open := func() {
				sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
				swept.Go(func() {
					time.Sleep(50 * time.Millisecond)
					sweepSizes(c, 2)
				})
			}
			if whilePlanning {
				p.atPlan = sync.OnceFunc(open)
			} else {
				open()
			}
			result, handled, err := c.replaceRemoveFirst(ctx, next, p, *next.CloudIdentity)
			swept.Wait()
			if err != nil || !handled || result == nil || !result.OK || p.writes() != 1 {
				t.Fatalf("result=%+v handled=%v err=%v, %d writes", result, handled, err, p.writes())
			}
		})
	}
}

// Another add-first replacement in the pool asks for no node while the size
// is open, and goes on once it is recorded.
func TestAddFirstWaitsForThePoolSize(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	registerSuccessorAgent(t, st, 8)
	sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	p.change(func() { p.waiting = true })
	id := openOn(t, c, "n1")
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		c.reconcile(context.Background())
		time.Sleep(2 * time.Millisecond)
	}
	p.mu.Lock()
	plans := p.successorPlatform.plans
	p.mu.Unlock()
	if requests, _, _, _, _ := p.counts(); plans == 0 || requests != 0 || mustIncident(t, st, id).Successor != nil {
		t.Fatalf("%d plans, %d requests while the size is open%s", plans, requests, dump(trail(t, st, id)))
	}
	p.change(func() { p.waiting = false })
	waitSettled(t, c, st, id, checkedEachPass(c, sizeState(types.PoolSizeSet)))
	if requests, _, replaced, _, _ := p.counts(); requests != 1 || replaced != 1 || p.writes() != 2 {
		t.Fatalf("%d requests, %d replacements, %d writes%s", requests, replaced, p.writes(), dump(trail(t, st, id)))
	}
}

// A successor planned before the size of the pool was opened is not
// requested while it is.
func TestAddFirstRequestRefusedWhileThePoolSizeIsOpen(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	next := keptIncident(types.StateExecuting, cloud.SuccessorPlanned, "", "")
	next.ID, next.Successor.RequestedAt = "inc-2", time.Time{}
	if err := st.CreateIncident(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	rec := next.Successor.Clone()
	rec.RequestedAt = time.Now()
	for _, action := range []string{successorPlannedAction, successorRequestingAction} {
		if err := c.saveSuccessor(t.Context(), next, rec, action, "x"); !errors.Is(err, errPoolSizeOpen) {
			t.Fatalf("%s = %v, want it refused", action, err)
		}
	}
	if got := mustIncident(t, st, next.ID); !got.Successor.UnrequestedPlan() || len(trail(t, st, next.ID)) != 0 {
		t.Fatalf("the request was recorded: %+v", got.Successor)
	}
}

// The next attempt of the same incident records the size of the attempt
// before from inside its step: the reconcile pass leaves an incident whose
// step runs alone.
func TestPoolSizeOfTheAttemptBefore(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, recoverymode.RemoveFirst)
	inc := sizeOpen(t, st, p, "inc-1", "n1", time.Minute)
	c.inFlightMu.Lock()
	c.inFlight[inc.ID] = true
	c.inFlightMu.Unlock()
	sweepSizes(c, 2)
	if p.writes() != 0 {
		t.Fatal("the pass wrote under a running step")
	}
	inc = mustIncident(t, st, inc.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 2*poolSizeStepTime)
	defer cancel()
	if err := c.awaitPoolSize(ctx, inc); err != nil {
		t.Fatal(err)
	}
	stored := mustIncident(t, st, inc.ID)
	if inc.Successor.PoolSize.State != types.PoolSizeSet || inc.Version != stored.Version || p.writes() != 1 {
		t.Fatalf("size %+v at version %d, stored version %d, %d writes", inc.Successor.PoolSize, inc.Version, stored.Version, p.writes())
	}
}

// A new add-first attempt moves the open size of the attempt before on
// itself: the pass leaves an incident alone whose step is running.
func TestAddFirstOverTheSizeOfTheAttemptBefore(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	before := sizeOpen(t, st, p, "inc-before", "n2", time.Minute)
	inc := mustIncident(t, st, id)
	inc.Successor = before.Successor.Clone()
	inc.Successor.Outcome = types.SuccessorReleased
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	changeRecord(t, st, before.ID, func(s *types.SuccessorRecord) { s.PoolSize = nil })
	ctx, cancel := context.WithTimeout(t.Context(), 2*poolSizeStepTime)
	defer cancel()
	inc = mustIncident(t, st, id)
	if err := c.awaitSuccessor(ctx, inc, "platform.replace_node"); err != nil {
		t.Fatal(err)
	}
	if inc.Successor.Operation != successorOperation(inc) || p.writes() != 1 {
		t.Fatalf("operation %s, %d writes", inc.Successor.Operation, p.writes())
	}
}

// A stale copy of the record changes neither the follow-up nor its end.
func TestPoolSizeStaleCopy(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	old := mustIncident(t, st, sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID)
	sweepSizes(c, 2)
	if err := c.advancePoolSize(t.Context(), old); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("advance with a stale copy = %v", err)
	}
	fresh := mustIncident(t, st, old.ID)
	stale := old.Successor.Clone()
	if err := c.saveSuccessor(t.Context(), fresh, stale, "successor-checked", "x"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("saving the record from before the write = %v", err)
	}
	// Naming the cause of a withdrawal is the one write over an ended record.
	changeRecord(t, st, old.ID, func(s *types.SuccessorRecord) { s.Outcome = types.SuccessorReleased })
	stale.Outcome = types.SuccessorCapacityDenied
	if err := c.saveSuccessor(t.Context(), mustIncident(t, st, old.ID), stale, "successor-capacity-denied", "x"); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, st, old.ID).Successor; got.Outcome != types.SuccessorCapacityDenied || got.PoolSize.State != types.PoolSizeSet {
		t.Fatalf("outcome %s, size %+v, want the stored size kept", got.Outcome, got.PoolSize)
	}
	if hold, _ := c.removeFirstHold(t.Context(), fresh, &playbook.Step{Name: "s", Action: "platform.cordon"}, nil); hold != "" {
		t.Fatalf("hold %q after the size is recorded", hold)
	}
}

// A size the cloud already has on record is left as it is, with no write and
// no audit row.
func TestPoolSizeAlreadyOnRecord(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	p.change(func() { p.recorded = 4 })
	sweepSizes(c, 2)
	got := mustIncident(t, st, inc.ID).Successor.PoolSize
	entries := trail(t, st, inc.ID)
	if got.State != types.PoolSizeUnchanged || p.writes() != 0 || len(sizeEntries(entries)) != 0 || len(sizeNotices(notifier)) != 0 {
		t.Fatalf("size %+v, %d writes, entries %v, notices %+v", got, p.writes(), sizeEntries(entries), sizeNotices(notifier))
	}
}

// Two follow-ups on one pool that cannot tell its size do not wait for each
// other for ever: past the deadline both end with a notice.
func TestPoolSizeUnclearEndsAtTheDeadline(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	sizeOpen(t, st, p, "inc-1", "n2", 2*time.Hour)
	sizeOpen(t, st, p, "inc-2", "n3", 2*time.Hour)
	p.change(func() { p.unclear = "it changed" })
	c.sweepPoolSizes(t.Context())
	for _, id := range []string{"inc-1", "inc-2"} {
		if got := mustIncident(t, st, id).Successor.PoolSize; !got.NotSet() {
			t.Fatalf("%s: %+v, want it ended", id, got)
		}
	}
	sweepSizes(c, 1)
	if n := len(sizeNotices(notifier)); n != 2 || p.writes() != 0 {
		t.Fatalf("%d notices, %d writes", n, p.writes())
	}
}

// Only a follow-up on the same pool of the same cloud holds a plan.
func TestPoolSizeOpenHoldsOnlyItsPool(t *testing.T) {
	p := newSizedPlatform()
	_, st, _ := sizedFixture(t, p, "")
	sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
	for name, tc := range map[string]struct {
		pool, provider string
		held           bool
	}{
		"the pool":                  {"train", "aws:///zone/i-n3", true},
		"another pool":              {"other", "aws:///zone/i-n3", false},
		"its name in another cloud": {"train", "gce://p/z/i-n3", false},
		"a pool that is not known":  {"", "aws:///zone/i-n3", false},
	} {
		inc := keptIncident(types.StateExecuting, "", "", "")
		inc.CloudIdentity.ProviderID = tc.provider
		err := st.WithTx(t.Context(), func(tx store.Tx) error {
			return refusePoolSizeOpen(t.Context(), tx, inc, tc.pool)
		})
		if held := errors.Is(err, errPoolSizeOpen); held != tc.held || !held && err != nil {
			t.Errorf("%s: %v, want it held: %v", name, err, tc.held)
		}
	}
}

// The end of a follow-up is not written over a record that went on without
// it: another operation, an ended follow-up, or a write sent or refused since.
func TestPoolSizeEndOverANewerRecord(t *testing.T) {
	for name, edit := range map[string]func(*types.SuccessorRecord){
		"another operation": func(s *types.SuccessorRecord) { s.Operation = "inc-1-a1" },
		"ended since":       func(s *types.SuccessorRecord) { s.PoolSize.State = types.PoolSizeUnchanged },
		"written since":     func(s *types.SuccessorRecord) { s.PoolSize.State, s.PoolSize.Sends = types.PoolSizeSending, 1 },
		"refused since":     func(s *types.SuccessorRecord) { s.PoolSize.Refusals = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, _ := sizedFixture(t, p, "")
			old := mustIncident(t, st, sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID)
			changeRecord(t, st, old.ID, edit)
			want := *mustIncident(t, st, old.ID).Successor.PoolSize
			err := c.endPoolSize(t.Context(), old, types.PoolSizeRecord{State: types.PoolSizeSet}, "", "", "", nil)
			if got := *mustIncident(t, st, old.ID).Successor.PoolSize; !errors.Is(err, store.ErrConflict) || got.State != want.State || got.Sends != want.Sends {
				t.Fatalf("%v: %+v, want a conflict and %+v kept", err, got, want)
			}
		})
	}
}

// A pool that changed between the two reads before a write gets none, and
// nothing counts as sent: once it is quiet again its size is written, and
// all the writes are still left.
func TestPoolSizeChangedBeforeTheWrite(t *testing.T) {
	down := errors.New("unavailable")
	for name, tc := range map[string]struct{ change, back func(*sizedPlatform) }{
		"an operation runs":    {func(p *sizedPlatform) { p.waiting = true }, func(p *sizedPlatform) { p.waiting = false }},
		"cannot be read again": {func(p *sizedPlatform) { p.observeErr = down }, func(p *sizedPlatform) { p.observeErr = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
			p.atReread = func() { tc.change(p) }
			if err := c.advancePoolSize(t.Context(), mustIncident(t, st, inc.ID)); errors.Is(err, down) != (name == "cannot be read again") {
				t.Fatalf("the pass answered %v", err)
			}
			sweepSizes(c, 2)
			got := mustIncident(t, st, inc.ID).Successor
			if s := got.PoolSize; s.State != types.PoolSizePending || s.Sends != 0 || s.SentAt != nil || p.writes() != 0 {
				t.Fatalf("size %+v, %d writes, want none and nothing counted", s, p.writes())
			}
			if rows := sizeEntries(trail(t, st, inc.ID)); !slices.Equal(rows, []string{poolSizeIntentAction, poolSizeNotSentAction}) {
				t.Fatalf("audit %q", rows)
			}
			p.atReread = nil
			p.change(func() { tc.back(p) })
			sweepSizes(c, 3)
			if s := mustIncident(t, st, inc.ID).Successor.PoolSize; s.State != types.PoolSizeSet || s.Sends != 1 || p.writes() != 1 || len(sizeNotices(notifier)) != 0 {
				t.Fatalf("size %+v, %d writes, notices %+v", s, p.writes(), sizeNotices(notifier))
			}
		})
	}
}

const sizeUnread = ". Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first. Check the size of pool train: if it has 4 nodes per zone, run " + sizeCommand + "."

// The pool is read again after a write. One that is then not as it was
// written is told to a person, with what was sent and what the pool is now.
func TestPoolSizeChangedAfterTheWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*sizedPlatform)
		outcome string
		want    string
	}{
		"another size": {func(p *sizedPlatform) { p.drift = 2 }, types.SuccessorReplaced,
			"the node in node pool train was replaced. To record the pool's size, KubeNeuron sent GKE 4 nodes per zone, and the pool is set to 6 nodes per zone now; something else may have changed the pool at about the same time. Check that pool train has the size you want."},
		"the autoscaler on": {func(p *sizedPlatform) { p.autoscaled = true }, types.SuccessorReleased,
			"the replacement in node pool train was withdrawn. To record the pool's size, KubeNeuron sent GKE 4 nodes per zone, and GKE shows the pool under the cluster autoscaler now; something else may have changed the pool at about the same time. Check that pool train has the settings you want."},
		"a size not told": {func(p *sizedPlatform) {
			p.unclear = "node pool train has 2 nodes per zone now, not the 4 it had before the replacement"
		}, types.SuccessorReplaced,
			"the node in node pool train was replaced, but the pool's size was not recorded with GKE: KubeNeuron sent GKE 4 nodes per zone, and node pool train has 2 nodes per zone now, not the 4 it had before the replacement. Until GKE has it on record, KubeNeuron may refuse to replace a node of this pool by removing it first. Run " + sizeCommand + "."},
		"a smaller record": {func(p *sizedPlatform) { p.recorded = 3 }, types.SuccessorReplaced,
			"the node in node pool train was replaced. To record the pool's size, KubeNeuron sent GKE 4 nodes per zone, and GKE has 3 nodes per zone on record now; something else may have changed the pool at about the same time. Check that pool train has the size you want."},
		"the size now not shown": {func(p *sizedPlatform) { p.nowUntold = true }, types.SuccessorReplaced,
			"the node in node pool train was replaced, but the pool's size could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and GKE does not show the size now" + sizeUnread},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			logs := &jsonLog{}
			c.log = logs.logger()
			inc := sizeOpen(t, st, p, "inc-1", "n2", time.Minute)
			changeRecord(t, st, inc.ID, func(s *types.SuccessorRecord) { s.Outcome = tc.outcome })
			if err := c.advancePoolSize(t.Context(), mustIncident(t, st, inc.ID)); err != nil || p.writes() != 1 {
				t.Fatalf("%v, %d writes, want one", err, p.writes())
			}
			p.change(func() { tc.change(p) })
			sweepSizes(c, 3)
			sent := sizeNotices(notifier)
			if s := mustIncident(t, st, inc.ID).Successor.PoolSize; !s.NotSet() || p.writes() != 1 || len(sent) != 1 || sent[0].Message != "Incident inc-1: "+tc.want {
				t.Fatalf("size %+v, %d writes, notices %+v, want one saying\n%s", s, p.writes(), sent, tc.want)
			}
			// The command, with the project's ID, is in the notice and in the
			// record that keeps the notice, not in the audit or the log.
			if inc := mustIncident(t, st, inc.ID); recordHas(t, inc, sizeCommand) != strings.Contains(tc.want, sizeCommand) {
				t.Errorf("the record's notice: %q", inc.Successor.Notice)
			}
			for _, e := range trail(t, st, inc.ID) {
				if row := fmt.Sprint(e.Result, e.Params); strings.Contains(row, sizeCommand) {
					t.Fatalf("an audit row has the command: %s", row)
				}
			}
			if logs.mu.Lock(); strings.Contains(logs.buf.String(), sizeCommand) {
				t.Errorf("the log has the command: %s", logs.buf.String())
			}
			logs.mu.Unlock()
		})
	}
}

// A write that was sent and cannot be read back within the hour may have
// arrived: the notice says what was sent and that it is not confirmed. The
// provider's text is in the controller log, and nowhere else.
func TestPoolSizeUnreadAfterTheWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*sizedPlatform)
		why    string
	}{
		"cannot be read": {func(p *sizedPlatform) {
			p.observeErr = &mutation.Failure{Reason: "listing failed", Cause: errors.New(sizeSecret)}
		}, "the pool could not be read, more than an hour after the replacement ended" + strings.TrimSuffix(cloudLogHint, ".")},
		"still changing": {func(p *sizedPlatform) { p.waiting = true }, "the pool was still changing more than an hour after the replacement ended"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			var log strings.Builder
			c.log = slog.New(slog.NewTextHandler(&log, nil))
			id := sizeOpen(t, st, p, "inc-1", "n2", 2*poolSizeDeadline).ID
			if err := c.advancePoolSize(t.Context(), mustIncident(t, st, id)); err != nil || p.writes() != 1 {
				t.Fatalf("%v, %d writes, want one", err, p.writes())
			}
			p.change(func() { tc.change(p) })
			sweepSizes(c, 3)
			want := "Incident inc-1: the node in node pool train was replaced, but the pool's size could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and " + tc.why + sizeUnread
			if sent := sizeNotices(notifier); len(sent) != 1 || sent[0].Message != want {
				t.Fatalf("notices %+v, want one saying\n%s", sent, want)
			}
			entries := trail(t, st, id)
			if !auditHas(entries, poolSizeNotSetAction, "the size of node pool train could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and ") {
				t.Fatalf("no row of the outcome%s", dump(entries))
			}
			if fact := sizeFact(mustIncident(t, st, id)); !strings.HasPrefix(fact, "could not be confirmed with GKE: KubeNeuron sent GKE 4 nodes per zone, and ") {
				t.Errorf("the replacement says %q", fact)
			}
			if logged := strings.Contains(log.String(), sizeSecret); logged != (name == "cannot be read") {
				t.Errorf("the provider's text in the log: %t\n%s", logged, log.String())
			}
			for _, e := range entries {
				if row := fmt.Sprint(e.Result, e.Params); strings.Contains(row, sizeSecret) {
					t.Errorf("an audit row has the provider's text: %s", row)
				}
			}
		})
	}
}

// Past the deadline the read right before a write settles the follow-up as
// the first read does. Without that, a pool that is quiet at the first read
// and not at the second would keep it open for good.
func TestPoolSizeRereadPastTheDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		change       func(*sizedPlatform)
		state, why   string
		notices, log int
	}{
		"an operation runs": {func(p *sizedPlatform) { p.waiting = true }, types.PoolSizeNotSet, "the pool was still changing", 1, 0},
		"cannot be read again": {func(p *sizedPlatform) { p.observeErr = errors.New(sizeSecret) }, types.PoolSizeNotSet,
			"the pool could not be read, more than an hour", 1, 1},
		"recorded by someone": {func(p *sizedPlatform) { p.recorded = 4 }, types.PoolSizeUnchanged, "", 0, 0},
		"deleted":             {func(p *sizedPlatform) { p.gone = true }, types.PoolSizeUnchanged, "", 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			var log strings.Builder
			c.log = slog.New(slog.NewTextHandler(&log, nil))
			id := sizeOpen(t, st, p, "inc-1", "n2", 2*poolSizeDeadline).ID
			p.atReread = func() { tc.change(p) }
			if err := c.advancePoolSize(t.Context(), mustIncident(t, st, id)); err != nil {
				t.Fatal(err)
			}
			c.sweepSuccessorNotices(t.Context())
			s, sent := mustIncident(t, st, id).Successor.PoolSize, sizeNotices(notifier)
			if s.State != tc.state || s.Sends != 0 || p.writes() != 0 || len(sent) != tc.notices {
				t.Fatalf("size %+v, %d writes, notices %+v", s, p.writes(), sent)
			}
			if tc.notices > 0 && (!strings.Contains(sent[0].Message, "was not recorded with GKE: "+tc.why) || strings.Contains(sent[0].Message, sizeSecret)) {
				t.Errorf("the notice says %q", sent[0].Message)
			}
			if n := strings.Count(log.String(), sizeSecret); (n > 0) != (tc.log > 0) {
				t.Errorf("the provider's text is %d times in the log", n)
			}
		})
	}
}

// A pool deleted since has no size to record and nothing for a person to do.
// After a write the audit still says how it ended, and not as recorded.
func TestPoolSizeOfADeletedPool(t *testing.T) {
	for name, tc := range map[string]struct {
		sent  bool
		state string
		rows  []string
	}{
		"before a write": {false, types.PoolSizeUnchanged, nil},
		"after a write":  {true, types.PoolSizeNotSet, []string{poolSizeIntentAction, poolSizeNotSetAction}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			if tc.sent {
				sweepSizes(c, 1)
			}
			p.change(func() { p.gone = true })
			sweepSizes(c, 2)
			entries := trail(t, st, id)
			if s := mustIncident(t, st, id).Successor; s.PoolSize.State != tc.state || s.FollowUp() || len(sizeNotices(notifier)) != 0 ||
				!slices.Equal(sizeEntries(entries), tc.rows) {
				t.Fatalf("size %+v, notices %+v%s", s.PoolSize, sizeNotices(notifier), dump(entries))
			}
			if tc.sent && !auditHas(entries, poolSizeNotSetAction, "KubeNeuron sent GKE 4 nodes per zone, and the pool no longer exists") {
				t.Fatalf("audit%s", dump(entries))
			}
		})
	}
}

// A record smaller than the pool, with nothing sent, needs no write.
func TestPoolSizeSmallerRecord(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	p.change(func() { p.recorded = 3 })
	sweepSizes(c, 2)
	if s := mustIncident(t, st, id).Successor.PoolSize; s.State != types.PoolSizeUnchanged || s.Size != "3 nodes per zone" || p.writes() != 0 || len(sizeNotices(notifier)) != 0 {
		t.Fatalf("size %+v, %d writes, notices %+v", s, p.writes(), sizeNotices(notifier))
	}
}

// A refusal names the commands that set the size, with the project's ID. Before
// the cordon it is in the audit's hold and in the controller log. At the
// replacement step it is in the details of the audit's rows, which a reader
// needs the diagnostics permission for, and in the controller log; the rows'
// results say only that the pool cannot replace the node that way. No
// notification has it, and the incident's record does not.
func TestShortPoolRefusalPlaces(t *testing.T) {
	refusal := &removefirst.PoolRestriction{Reason: "node pool gpu has fewer nodes than the cloud has on record. Set the size first: run " + sizeCommand}
	for name, tc := range map[string]struct {
		refuse func(*plannedPlatform)
		rows   []string
	}{
		"before the cordon": {func(p *plannedPlatform) { p.removeFirstRefusal = refusal }, []string{"recovery-unavailable"}},
		"at the plan":       {func(p *plannedPlatform) { p.planErr = refusal }, []string{"quarantine", "replace"}},
		"at the delete":     {func(p *plannedPlatform) { p.recheckErr = refusal }, []string{"quarantine", "replace"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlannedPlatform()
			tc.refuse(p)
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst)
			c.platform = p
			logs := &jsonLog{}
			c.log = logs.logger()
			id := openOn(t, c, "n1")
			failed := haltedAfterFailedStep(t, st)
			inc := waitSettled(t, c, st, id, func(i *types.Incident) bool {
				return failed(i) || auditHas(trail(t, st, id), "recovery-unavailable", "")
			})
			var rows []string
			for _, e := range trail(t, st, id) {
				if strings.Contains(fmt.Sprint(e.Result, e.Params), sizeCommand) {
					rows = append(rows, e.Action)
				}
			}
			slices.Sort(rows)
			if !slices.Equal(rows, tc.rows) {
				t.Errorf("the command is in the audit rows %q, want %q%s", rows, tc.rows, dump(trail(t, st, id)))
			}
			if slices.Contains(tc.rows, "replace") && !auditHas(trail(t, st, id), "replace", "the node's pool cannot replace the node by removing it first") {
				t.Errorf("the failed step does not say why%s", dump(trail(t, st, id)))
			}
			logs.mu.Lock()
			if !strings.Contains(logs.buf.String(), sizeCommand) {
				t.Errorf("the log does not have the command")
			}
			logs.mu.Unlock()
			if recordHas(t, inc, sizeCommand) {
				t.Errorf("the incident's record has the command: %+v", inc)
			}
			notifier.mu.Lock()
			defer notifier.mu.Unlock()
			for _, ev := range notifier.events {
				if strings.Contains(ev.Message, sizeCommand) || recordHas(t, ev.Incident, sizeCommand) {
					t.Errorf("a notification has the command: %s", ev.Message)
				}
			}
		})
	}
}

// recordHas reports whether the incident's record, as the API and the generic
// webhook have it, contains text.
func recordHas(t *testing.T, inc *types.Incident, text string) bool {
	t.Helper()
	raw, err := json.Marshal(inc)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), text)
}

// The log of a failed pass has the provider's own text, which no notice has,
// without the credentials in it.
func TestPoolSizeLogHasTheProviderText(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	logs := &jsonLog{}
	c.log = logs.logger()
	inc := sizeOpen(t, st, p, "inc-7", "n2", time.Minute)
	c.logPoolSize(t.Context(), inc, &mutation.Failure{Reason: "recording failed", Cause: errors.New(sizeSecret + ": " + successorLogSecret)})
	requireSuccessorLog(t, logs, "recording the size of a node pool after a replacement failed; retrying", sizeSecret)
}

const againSentence = "KubeNeuron started another replacement for this incident after this message was written, so check the pool's size before you act on it. "

// nextAttempt saves a new operation on id's incident, ended with outcome and
// size.
func nextAttempt(t *testing.T, c *Controller, st *sqlite.Store, id, operation string, edit func(*types.SuccessorRecord)) {
	t.Helper()
	inc := mustIncident(t, st, id)
	rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: operation, Phase: cloud.SuccessorPlanned, Pool: "train"}}
	if err := c.saveSuccessor(t.Context(), inc, rec, successorPlannedAction, "planned"); err != nil {
		t.Fatal(err)
	}
	if edit == nil {
		return
	}
	// A step's own copy of the record does not know the earlier notices.
	now := time.Now().UTC()
	rec.EndedAt = &now
	edit(rec)
	if err := c.saveSuccessor(t.Context(), inc, rec, "successor-ended", "ended"); err != nil {
		t.Fatal(err)
	}
}

// A notice that no channel had accepted when the incident went on with
// another attempt is still delivered, word for word, whatever the attempts
// after it say or do not say, and once.
func TestPoolSizeNoticeOutlivesTheNextAttempt(t *testing.T) {
	p := newSizedPlatform()
	p.change(func() { p.unclear = "it is not known" })
	c, st, _ := sizedFixture(t, p, "")
	down := &refusingChannel{}
	c.notifier = down
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	sweepSizes(c, 2)
	first := mustIncident(t, st, id).Successor.Notice
	if !strings.Contains(first, "was not recorded with GKE") || !strings.Contains(first, sizeCommand) {
		t.Fatalf("the first notice says %q", first)
	}
	// The second attempt ends with a notice of its own, the third without.
	second := "Incident inc-1: the second notice."
	nextAttempt(t, c, st, id, "inc-1-a1", func(s *types.SuccessorRecord) {
		s.Outcome, s.Notice, s.NoticeState = types.SuccessorReleased, second, types.SuccessorNoticePending
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizeNotSet}
	})
	nextAttempt(t, c, st, id, "inc-1-a2", nil)
	c.successorNotices = successorNotices{}
	down.mu.Lock()
	down.ok, down.events = true, nil
	down.mu.Unlock()
	sweepSizes(c, 3)
	if sent := sizeNotices(&down.recordingNotifier); len(sent) != 0 {
		t.Fatalf("sent while the third attempt runs: %+v", sent)
	}
	stored := mustIncident(t, st, id)
	rec := stored.Successor.Clone()
	now := time.Now().UTC()
	rec.Outcome, rec.EndedAt = types.SuccessorNotCreated, &now
	if err := c.saveSuccessor(t.Context(), stored, rec, "successor-ended", "ended"); err != nil {
		t.Fatal(err)
	}
	if kept, err := st.ListIncidents(t.Context(), store.IncidentFilter{SuccessorNotice: true}); err != nil || len(kept) != 1 {
		t.Fatalf("%d incidents with a waiting notice, %v", len(kept), err)
	}
	c.inFlightMu.Lock()
	c.inFlight[id] = true
	c.inFlightMu.Unlock()
	sweepSizes(c, 1)
	c.inFlightMu.Lock()
	delete(c.inFlight, id)
	c.inFlightMu.Unlock()
	if sent := sizeNotices(&down.recordingNotifier); len(sent) != 0 {
		t.Fatalf("sent under a running step: %+v", sent)
	}
	next := restartWith(t, c, st, p)
	next.notifier = down
	sweepSizes(next, 4)
	sent := sizeNotices(&down.recordingNotifier)
	if len(sent) != 2 || sent[0].Message != againSentence+first || sent[1].Message != againSentence+second {
		t.Fatalf("sent %+v, want\n%s\n%s", sent, againSentence+first, againSentence+second)
	}
	if a, b := sent[0].Incident.Successor.Operation, sent[1].Incident.Successor.Operation; a != "inc-1-a0" || b != "inc-1-a1" {
		t.Fatalf("the events are about %s and %s", a, b)
	}
	got, entries := mustIncident(t, st, id), trail(t, st, id)
	if s := got.Successor; s.Operation != "inc-1-a2" || s.Outcome != types.SuccessorNotCreated || len(s.EarlierNotices) != 0 || s.FollowUp() {
		t.Fatalf("successor %+v", s)
	}
	n := 0
	for _, e := range entries {
		if e.Action == "successor-notice-sent" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d sent rows, want two%s", n, dump(entries))
	}
}

// A notice still in a channel's queue when the size is recorded after a
// later attempt is not sent any more: its command is for a size that was set
// since. Without that it goes out.
func TestQueuedNoticeOfARecordedSizeIsNotSent(t *testing.T) {
	for name, recorded := range map[string]bool{"recorded since": true, "still not recorded": false} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			p.unclear = "it is not known"
			c, st, taken := sizedFixture(t, p, "")
			queue := notify.NewAsync(taken, c.log)
			c.notifier = queue
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			sweepSizes(c, 1)
			if !mustIncident(t, st, id).Successor.NoticePending() {
				t.Fatal("the first notice does not wait")
			}
			if recorded {
				p.change(func() { p.unclear = "" })
			}
			nextAttempt(t, c, st, id, "inc-1-a1", func(s *types.SuccessorRecord) {
				s.Outcome = types.SuccessorReplaced
				s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizePending}
			})
			c.sweepPoolSizes(t.Context())
			c.sweepPoolSizes(t.Context())
			if got := auditHas(trail(t, st, id), successorNoticeDroppedAction, "the pool's size was recorded since"); got != recorded {
				t.Fatalf("notice dropped: %v%s", got, dump(trail(t, st, id)))
			}
			if other, err := c.noticeDropped(t.Context(), notify.EventPoolSizeNotRecorded, id, "inc-1-a1", "train"); err != nil || other {
				t.Fatalf("the notice of the next attempt counts as dropped: %v, %v", other, err)
			}
			drainQueue(t, queue, taken)
			if sent := sizeNotices(taken); (len(sent) == 0) != recorded {
				t.Fatalf("sent %+v", sent)
			}
		})
	}
}

// drainQueue starts queue's worker and waits until it looked at every notice
// queued so far. The worker takes them in order, so that is so once one more
// is out.
func drainQueue(t *testing.T, queue *notify.Async, taken *recordingNotifier) {
	t.Helper()
	if err := queue.Notify(t.Context(), notify.NotifyEvent{Kind: notify.EventResolved, Message: "the last one"}); err != nil {
		t.Fatal(err)
	}
	queue.Start(t.Context())
	for end := time.Now().Add(10 * time.Second); !taken.hasMessage("the last one"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the queue did not drain")
		}
	}
}

// The first channel takes the notice, so it does not wait any more. A slower
// channel still sends its copy, unless a later attempt had the size of the
// same pool recorded before that.
func TestSecondChannelLooksForALaterRecordedSize(t *testing.T) {
	for name, tc := range map[string]struct {
		later string // the pool of the attempt whose size is recorded since
		sends int
	}{"recorded since": {"train", 0}, "another pool recorded since": {"other", 1}, "nothing recorded since": {"", 1}} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			p.unclear = "it is not known"
			c, st, fast := sizedFixture(t, p, "")
			slow := &recordingNotifier{}
			first, second := notify.NewAsync(fast, c.log), notify.NewAsync(slow, c.log)
			first.Channel, second.Channel = "slack", "webhook"
			c.notifier = notify.Multi{first, second}
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			sweepSizes(c, 1)
			drainQueue(t, first, fast)
			if s := mustIncident(t, st, id).Successor; s.NoticePending() || len(sizeNotices(fast)) != 1 {
				t.Fatalf("the first channel did not take the notice: %+v, sent %+v", s, sizeNotices(fast))
			}
			if tc.later != "" {
				p.change(func() { p.unclear = "" })
				nextAttempt(t, c, st, id, "inc-1-a1", func(s *types.SuccessorRecord) {
					s.Outcome, s.Pool = types.SuccessorReplaced, tc.later
					s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizePending}
				})
				c.sweepPoolSizes(t.Context())
				c.sweepPoolSizes(t.Context())
				if s := mustIncident(t, st, id).Successor; s.PoolSize.State != types.PoolSizeSet {
					t.Fatalf("the later size is not recorded: %+v", s.PoolSize)
				}
			}
			if auditHas(trail(t, st, id), successorNoticeDroppedAction, "") {
				t.Fatalf("a notice that was sent has a row that it was dropped%s", dump(trail(t, st, id)))
			}
			drainQueue(t, second, slow)
			if sent := sizeNotices(slow); len(sent) != tc.sends {
				t.Fatalf("the second channel sent %+v, want %d", sent, tc.sends)
			}
		})
	}
}

// A size recorded before the attempt a notice is about says nothing against
// that notice.
func TestQueuedNoticeAfterAnEarlierRecordedSizeIsSent(t *testing.T) {
	p := newSizedPlatform()
	c, st, taken := sizedFixture(t, p, "")
	queue := notify.NewAsync(taken, c.log)
	c.notifier = queue
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	sweepSizes(c, 2)
	if s := mustIncident(t, st, id).Successor; s.PoolSize.State != types.PoolSizeSet {
		t.Fatalf("the first size is not recorded: %+v", s.PoolSize)
	}
	p.change(func() { p.unclear = "it is not known" })
	nextAttempt(t, c, st, id, "inc-1-a1", func(s *types.SuccessorRecord) {
		s.Outcome = types.SuccessorReplaced
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizePending}
	})
	sweepSizes(c, 2)
	drainQueue(t, queue, taken)
	if sent := sizeNotices(taken); len(sent) != 1 {
		t.Fatalf("sent %+v, want the notice of the second attempt", sent)
	}
}

// pagedSummary captures the summary and the notice in custom details.
type pagedSummary struct{ text, message string }

func (s *pagedSummary) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	var event struct {
		Payload struct {
			Summary string `json:"summary"`
			Details struct {
				Message string `json:"message"`
			} `json:"custom_details"`
		} `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		return nil, err
	}
	s.text, s.message = event.Payload.Summary, event.Payload.Details.Message
	return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
}

// When the commands would not fit, the warning that they may be out of
// date stays with them in custom details.
func TestEarlierNoticeKeepsItsWarningOnPagerDuty(t *testing.T) {
	const id, pool = "fell-off-bus-gke-production-gpu-com-inference-serving-abc12345-bbzz-00aabbcc", "inference-serving-workers"
	resize := func(size int) string {
		return fmt.Sprintf("gcloud container clusters resize production-gpu-compute --node-pool %s --num-nodes %d --location northamerica-northeast1-c --project production-model-project", pool, size)
	}
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	sizeOpen(t, st, p, id, "n2", time.Minute)
	changeRecord(t, st, id, func(s *types.SuccessorRecord) { s.Pool = pool })
	if err := c.settlePoolSize(t.Context(), mustIncident(t, st, id), addfirst.RecordedSize{
		State: addfirst.SizeUnclear, Size: "3 nodes per zone", Now: "3 nodes per zone", Recorded: "4 nodes per zone",
		Command: resize(3) + " to keep 3 per zone, or " + resize(4) + " to go back to 4 per zone, which adds nodes that the cloud provider can bill",
		Why:     "node pool " + pool + " had 3 nodes per zone before the replacement, fewer than the 4 GKE had on record",
	}, nil); err != nil {
		t.Fatal(err)
	}
	nextAttempt(t, c, st, id, id+"-a1", func(s *types.SuccessorRecord) { s.Outcome = types.SuccessorNotCreated })
	got := &pagedSummary{}
	hook := pagerduty.New("test-only")
	hook.Endpoint, hook.HTTPClient = "https://events.example.test", &http.Client{Transport: got}
	c.notifier = hook
	c.sweepSuccessorNotices(t.Context())
	stored := againSentence + "Incident " + id
	if !strings.HasPrefix(got.message, stored) || !strings.Contains(got.message, resize(3)) ||
		!strings.Contains(got.message, resize(4)) || !strings.Contains(got.message, "can bill") {
		t.Fatalf("missing warning, commands or cost in custom details: %q", got.message)
	}
	if strings.Contains(got.text, "gcloud") || strings.Contains(got.text, "check the pool") {
		t.Fatalf("shortened summary gives instructions: %q", got.text)
	}
}

// A record written over keeps only what still waits: its own notice about the
// size once another operation takes its place, and the ones it kept itself.
func TestEarlierNoticesKeepWhatStillWaits(t *testing.T) {
	size := &types.PoolSizeRecord{State: types.PoolSizeNotSet}
	kept := types.EarlierNotice{Operation: "a0", Pool: "train", Notice: "zero"}
	record := func(state string, size *types.PoolSizeRecord) *types.SuccessorRecord {
		return &types.SuccessorRecord{Successor: cloud.Successor{Operation: "a1", Pool: "train"}, Outcome: types.SuccessorReplaced,
			Notice: "one.", NoticeState: state, PoolSize: size, EarlierNotices: []types.EarlierNotice{kept}}
	}
	own := types.EarlierNotice{Operation: "a1", Pool: "train", Notice: againSentence + "one."}
	for name, tc := range map[string]struct {
		old       *types.SuccessorRecord
		operation string
		want      []types.EarlierNotice
	}{
		"another operation":  {record(types.SuccessorNoticePending, size), "a2", []types.EarlierNotice{kept, own}},
		"the same operation": {record(types.SuccessorNoticePending, size), "a1", []types.EarlierNotice{kept}},
		"already sent":       {record("sent", size), "a2", []types.EarlierNotice{kept}},
		"not about the size": {record(types.SuccessorNoticePending, nil), "a2", []types.EarlierNotice{kept}},
		"no record":          {nil, "a2", nil},
	} {
		if got := earlierNotices(tc.old, tc.operation); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// A channel can accept a notice while the incident goes on with another
// attempt. What is saved then is about that notice and no other.
func TestNoticeAcceptedWhileAnotherAttemptStarts(t *testing.T) {
	earlier := func(operation string) types.EarlierNotice {
		return types.EarlierNotice{Operation: operation, Pool: "train", Notice: operation}
	}
	for name, tc := range map[string]struct {
		operation string
		end       func(c *Controller, id, operation string) error
		left      []types.EarlierNotice
		rows      int
	}{
		"sent as the last attempt's":        {"inc-1-a1", endAsLast, []types.EarlierNotice{earlier("inc-1-b")}, 1},
		"sent as an earlier attempt's":      {"inc-1-a1", endAsEarlier, []types.EarlierNotice{earlier("inc-1-b")}, 1},
		"no longer kept, last attempt's":    {"inc-1-gone", endAsLast, []types.EarlierNotice{earlier("inc-1-b"), earlier("inc-1-a1")}, 0},
		"no longer kept, earlier attempt's": {"inc-1-gone", endAsEarlier, []types.EarlierNotice{earlier("inc-1-b"), earlier("inc-1-a1")}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, _ := sizedFixture(t, p, "")
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			changeRecord(t, st, id, func(s *types.SuccessorRecord) {
				s.Notice, s.NoticeState = "the last attempt's own", types.SuccessorNoticePending
				s.EarlierNotices = []types.EarlierNotice{earlier("inc-1-b"), earlier("inc-1-a1")}
			})
			if err := tc.end(c, id, tc.operation); err != nil {
				t.Fatal(err)
			}
			s := mustIncident(t, st, id).Successor
			if !s.NoticePending() || !slices.Equal(s.EarlierNotices, tc.left) {
				t.Errorf("successor %+v, want %+v left", s, tc.left)
			}
			rows := 0
			for _, e := range trail(t, st, id) {
				if e.Action == "successor-notice-sent" {
					rows++
				}
			}
			if rows != tc.rows {
				t.Errorf("%d sent rows, want %d", rows, tc.rows)
			}
		})
	}
}

func endAsLast(c *Controller, id, operation string) error {
	return c.endSuccessorNotice(context.Background(), id, operation, types.SuccessorNoticeSent, "successor-notice-sent", "sent")
}

func endAsEarlier(c *Controller, id, operation string) error {
	return c.endEarlierNotice(context.Background(), id, operation, "successor-notice-sent", "sent")
}

// An earlier notice waits for the last attempt's own pool size, and is not
// sent once that attempt had the size recorded: it would not be true.
func TestPoolSizeNoticeOfTheAttemptBeforeIsDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		pool  string
		sends int
	}{"same pool": {"train", 0}, "another pool": {"other", 1}} {
		t.Run(name, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, notifier := sizedFixture(t, p, "")
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			changeRecord(t, st, id, func(s *types.SuccessorRecord) {
				s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: tc.pool, Notice: "the size was not recorded"}}
			})
			c.sweepSuccessorNotices(t.Context())
			if s := mustIncident(t, st, id).Successor; len(s.EarlierNotices) != 1 || len(sizeNotices(notifier)) != 0 {
				t.Fatalf("before the size is settled: %+v, sent %+v", s, sizeNotices(notifier))
			}
			sweepSizes(c, 3)
			s := mustIncident(t, st, id).Successor
			if s.PoolSize.State != types.PoolSizeSet || s.FollowUp() || len(sizeNotices(notifier)) != tc.sends ||
				auditHas(trail(t, st, id), "successor-notice-dropped", "the pool's size was recorded since") == (tc.sends > 0) {
				t.Fatalf("successor %+v, size %+v, sent %+v", s, s.PoolSize, sizeNotices(notifier))
			}
			if c.successorNotices.slots[noticeKey{id, "inc-1-b"}] != nil {
				t.Error("the pauses of a notice that ended are kept")
			}
			for _, e := range sizeNotices(notifier) {
				if about := e.Incident.Successor; about.Operation != "inc-1-b" || about.Pool != tc.pool {
					t.Errorf("the event is about %s in pool %s", about.Operation, about.Pool)
				}
			}
		})
	}
}

// The last attempt did not have the size recorded either, so the notice of the
// one before is still true and is sent.
func TestPoolSizeNoticeOfTheAttemptBeforeWhenNeitherIsRecorded(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizeNotSet}
		s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: "train", Notice: "the size was not recorded"}}
	})
	c.sweepSuccessorNotices(t.Context())
	sent := sizeNotices(notifier)
	if s := mustIncident(t, st, id).Successor; s.FollowUp() || len(sent) != 1 || sent[0].Message != "the size was not recorded" {
		t.Fatalf("successor %+v, sent %+v", s, sent)
	}
}

// Without a channel both the notice of an earlier attempt and the last one's
// end as skipped, and the log gets the text of each once.
func TestPoolSizeNoticesWithoutAChannel(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	log, logged := logOnly(t)
	c.notifier = log
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	var last string
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		last = s.Operation
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizeNotSet}
		s.NoticeState, s.Notice = types.SuccessorNoticePending, "the last attempt's size was not recorded"
		s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: "train", Notice: "the size was not recorded"}}
	})
	for range 2 {
		c.sweepSuccessorNotices(t.Context())
	}
	var skipped []string
	for _, e := range trail(t, st, id) {
		if e.Action == "successor-notice-skipped" && e.Result == "no notification channel" {
			skipped = append(skipped, e.Params["operation"])
		}
	}
	if s := mustIncident(t, st, id).Successor; s.FollowUp() || s.NoticeState != types.SuccessorNoticeSkipped || !slices.Equal(skipped, []string{"inc-1-b", last}) {
		t.Fatalf("successor %+v, skipped %q", s, skipped)
	}
	kind := string(notify.EventPoolSizeNotRecorded)
	want := []loggedNotice{{kind, id, "the size was not recorded"}, {kind, id, "the last attempt's size was not recorded"}}
	if lines := logged(); !slices.Equal(lines, want) {
		t.Fatalf("logged %+v; want %+v", lines, want)
	}
}

// The drop is part of recording the size: another attempt that begins before
// the notices are looked at next does not bring the old one back.
func TestPoolSizeNoticeIsDroppedAsTheSizeIsRecorded(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	other := types.EarlierNotice{Operation: "inc-1-c", Pool: "other", Notice: "the other pool's size was not recorded"}
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: "train", Notice: "the size was not recorded"}, other}
	})
	c.successorNotices.due(id, "inc-1-b", time.Now())
	for range 2 {
		c.sweepPoolSizes(t.Context())
	}
	if s := mustIncident(t, st, id).Successor; s.PoolSize.State != types.PoolSizeSet || !slices.Equal(s.EarlierNotices, []types.EarlierNotice{other}) {
		t.Fatalf("successor %+v, size %+v", s, s.PoolSize)
	}
	if len(c.successorNotices.slots) != 0 {
		t.Errorf("the dropped notice still has a retry: %v", c.successorNotices.slots)
	}
	nextAttempt(t, c, st, id, "inc-1-a2", func(s *types.SuccessorRecord) { s.Outcome = types.SuccessorNotCreated })
	next := restartWith(t, c, st, p)
	next.notifier = notifier
	sweepSizes(next, 3)
	drops := 0
	for _, e := range trail(t, st, id) {
		if e.Action == "successor-notice-dropped" {
			drops++
			if e.Params["operation"] != "inc-1-b" {
				t.Errorf("the row is about %s", e.Params["operation"])
			}
		}
	}
	if sent := sizeNotices(notifier); drops != 1 || len(sent) != 1 || sent[0].Message != other.Notice {
		t.Fatalf("%d drops, sent %+v", drops, sent)
	}
}

// Only a size that was recorded makes an earlier notice untrue: every other
// step and end of the follow-up leaves it waiting.
func TestEarlierNoticeStaysUntilTheSizeIsRecorded(t *testing.T) {
	earlier := []types.EarlierNotice{{Operation: "inc-1-b", Pool: "train", Notice: "the size was not recorded"}}
	for _, state := range []string{types.PoolSizeSending, types.PoolSizeUnchanged, types.PoolSizeAutoscaled, types.PoolSizeNotSet} {
		t.Run(state, func(t *testing.T) {
			p := newSizedPlatform()
			c, st, _ := sizedFixture(t, p, "")
			id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
			changeRecord(t, st, id, func(s *types.SuccessorRecord) { s.EarlierNotices = earlier })
			if err := c.savePoolSize(t.Context(), mustIncident(t, st, id), types.PoolSizeRecord{State: state}, "", "", "", nil, nil); err != nil {
				t.Fatal(err)
			}
			s := mustIncident(t, st, id).Successor
			if s.PoolSize.State != state || !slices.Equal(s.EarlierNotices, earlier) {
				t.Errorf("successor %+v, size %+v", s, s.PoolSize)
			}
		})
	}
}

// pickyChannel refuses the messages that contain refuse.
type pickyChannel struct {
	recordingNotifier
	refuse string
	tries  int
}

func (n *pickyChannel) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if strings.Contains(ev.Message, n.refuse) {
		n.tries++
		return errors.New("refused")
	}
	return n.recordingNotifier.Notify(ctx, ev)
}

// A notice that no channel accepts waits alone, with its own pauses: the
// other earlier ones and the last attempt's go out.
func TestRefusedNoticeHoldsUpNoOther(t *testing.T) {
	p := newSizedPlatform()
	c, st, _ := sizedFixture(t, p, "")
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizeNotSet}
		s.Notice, s.NoticeState = "the last one", types.SuccessorNoticePending
		s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: "train", Notice: "the first one"}, {Operation: "inc-1-c", Pool: "train", Notice: "the second one"}}
	})
	picky := &pickyChannel{refuse: "the first one"}
	c.notifier = picky
	c.sweepSuccessorNotices(t.Context())
	if !picky.hasMessage("the second one") || !picky.hasMessage("the last one") {
		t.Fatalf("the first sweep sent %+v", picky.events)
	}
	for range 2 {
		c.sweepSuccessorNotices(t.Context())
	}
	s := mustIncident(t, st, id).Successor
	if len(s.EarlierNotices) != 1 || s.EarlierNotices[0].Operation != "inc-1-b" || s.NoticePending() || picky.tries != 1 {
		t.Fatalf("successor %+v, %d tries, sent %+v", s, picky.tries, picky.events)
	}
	c.successorNotices.mu.Lock()
	c.successorNotices.slots[noticeKey{id, "inc-1-b"}].at = time.Now().Add(-time.Second)
	c.successorNotices.mu.Unlock()
	picky.refuse = "nothing"
	c.sweepSuccessorNotices(t.Context())
	if s := mustIncident(t, st, id).Successor; s.FollowUp() || !picky.hasMessage("the first one") {
		t.Fatalf("successor %+v, sent %+v", s, picky.events)
	}
}

// The event of an earlier notice carries nothing of the last operation.
func TestEarlierNoticeEventIsAboutItsOperation(t *testing.T) {
	p := newSizedPlatform()
	c, st, notifier := sizedFixture(t, p, "")
	id := sizeOpen(t, st, p, "inc-1", "n2", time.Minute).ID
	changeRecord(t, st, id, func(s *types.SuccessorRecord) {
		s.PoolSize = &types.PoolSizeRecord{State: types.PoolSizeNotSet}
		s.State = map[string]string{"later": "x"}
		s.EarlierNotices = []types.EarlierNotice{{Operation: "inc-1-b", Pool: "other", Notice: "the size was not recorded"}}
	})
	c.sweepSuccessorNotices(t.Context())
	sent := sizeNotices(notifier)
	want := &types.SuccessorRecord{Successor: cloud.Successor{Operation: "inc-1-b", Pool: "other"}}
	if len(sent) != 1 || !reflect.DeepEqual(sent[0].Incident.Successor, want) {
		t.Fatalf("sent %+v", sent)
	}
}
