// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// noticeMarker stands for what a cloud error can carry; no notice may.
const noticeMarker = "arn:aws:iam::000000000000:role/NOTICE-MARKER"

const settleEnded = `Then run kubeneuronctl resolve inc-7 --cloud-operation-settled --reason "<what you found>"`

// keptIncident is an incident on n1 whose add-first operation op-1 is in
// phase, with the successor's machine and node as given.
func keptIncident(state types.IncidentState, phase cloud.SuccessorPhase, providerID, node string) *types.Incident {
	now := time.Now()
	return &types.Incident{ID: "inc-7", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus, State: state,
		Playbook: "cloud-replace", OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
		CloudIdentity: &cloud.NodeIdentity{Node: "n1", NodeUID: "uid-n1", InstanceID: "i-n1", ProviderID: "aws:///zone/i-n1"},
		Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Instance: "i-n1", Pool: "train",
			Phase: phase, ProviderID: providerID, RequestedAt: now}, Node: node}}
}

// successorKept is the successor_kept notifications of id.
func successorKept(r *recordingNotifier, id string) []notify.NotifyEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.NotifyEvent
	for _, ev := range r.events {
		if ev.Kind == notify.EventSuccessorKept && ev.Incident != nil && ev.Incident.ID == id {
			out = append(out, ev)
		}
	}
	return out
}

// An operation that leaves a running successor behind for an incident that
// ended or went on to another attempt tells an operator once, with the
// incident's state first and the settlement command last, whichever branch
// kept the successor. Nothing of a cloud error reaches the channels, and the
// incident's state does not change.
func TestKeptSuccessorIsToldOnceWhenNoHandoverTellsOfIt(t *testing.T) {
	needsOperator := fmt.Errorf("%s: %w", noticeMarker, cloud.ErrNeedsOperator)
	for _, tc := range []struct {
		name  string
		inc   *types.Incident
		setup func(*successorPlatform)
		want  string
	}{
		{
			name: "ended, request only",
			inc:  keptIncident(types.StateResolved, cloud.SuccessorRequested, "", ""),
			want: "Incident inc-7 ended as RESOLVED. KubeNeuron asked pool train for a replacement for node n1. KubeNeuron did not take back its request, because that could leave the pool a node short; a machine the pool creates for it is billed by your cloud. Check the machines and the size of pool train, and remove the extra machine if the pool does not need it. " + settleEnded,
		},
		{
			name: "expired, machine",
			inc:  keptIncident(types.StateExpired, cloud.SuccessorCreated, "aws:///zone/i-n9", ""),
			want: "Incident inc-7 ended as EXPIRED. KubeNeuron created machine i-n9 in pool train as a replacement for node n1. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills. Check machine i-n9 in pool train and whether the pool needs it, and remove the machine if it does not. " + settleEnded,
		},
		{
			name: "superseded, node",
			inc:  keptIncident(types.StateSuperseded, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9"),
			want: "Incident inc-7 ended as SUPERSEDED. KubeNeuron added node n9 to pool train as a replacement for node n1. KubeNeuron kept it, because removing it could leave the pool a node short; it is a running machine that your cloud bills. Check node n9 and whether pool train needs it, and remove the node if it does not. " + settleEnded,
		},
		{
			name: "another attempt",
			inc: func() *types.Incident {
				inc := keptIncident(types.StateEvaluating, cloud.SuccessorRequested, "", "")
				inc.Attempt = 1
				return inc
			}(),
			want: "Incident inc-7 goes on with another attempt. KubeNeuron asked pool train for a replacement for node n1. KubeNeuron did not take back its request, because that could leave the pool a node short; a machine the pool creates for it is billed by your cloud. Check the machines and the size of pool train, and remove the extra machine if the pool does not need it. " + settleEnded,
		},
		{
			name:  "busy successor",
			inc:   keptIncident(types.StateResolved, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9"),
			setup: func(p *successorPlatform) { p.created, p.successorWorkload = time.Now(), true },
			want:  "Incident inc-7 ended as RESOLVED. Replacement node n9 in pool train is running workload ml/trainer-0, so KubeNeuron did not remove it. Pool train may now have one node more than planned, and that node is billed. Check its workloads and the size of the pool, and remove the extra node when it is safe. " + settleEnded,
		},
		{
			name:  "removal not confirmed",
			inc:   keptIncident(types.StateResolved, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9"),
			setup: func(p *successorPlatform) { p.releaseErr = needsOperator },
			want:  "Incident inc-7 ended as RESOLVED. KubeNeuron could not confirm that the replacement node for n1 was removed from pool train. The pool may not have the planned number of nodes; a node more than planned can be billed. Check which machines remain in pool train and its size, then run kubeneuronctl resolve inc-7 --cloud-operation-settled --reason \"<what you found>\"",
		},
		{
			name:  "successor not identified",
			inc:   keptIncident(types.StateResolved, cloud.SuccessorRequested, "", ""),
			setup: func(p *successorPlatform) { p.nextPool = "other" },
			want:  "Incident inc-7 ended as RESOLVED. KubeNeuron could not confirm which machine in pool train it added as a replacement for node n1, so it removed none. The pool may have one node more than planned, and that node is billed. Check which machines remain in pool train and its size, then run kubeneuronctl resolve inc-7 --cloud-operation-settled --reason \"<what you found>\"",
		},
		{
			name: "old machine gone",
			inc:  keptIncident(types.StateResolved, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9"),
			setup: func(p *successorPlatform) {
				p.releaseErr = fmt.Errorf("%s: %w: %w", noticeMarker, addfirst.ErrOldInstanceGone, cloud.ErrNeedsOperator)
			},
			want: "Incident inc-7 ended as RESOLVED. The replacement failed after the old machine of node n1 was deleted. The new node n9 was kept, and pool train has the planned number of nodes. Check that the new node is Ready, then run kubeneuronctl resolve inc-7 --cloud-operation-settled --reason \"<what you found>\"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			if tc.setup != nil {
				tc.setup(p)
			} else {
				p.removeOutside("n1", false)
			}
			if err := st.CreateIncident(ctx, tc.inc); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				c.sweepSuccessors(ctx)
				c.sweepSuccessorNotices(ctx)
			}
			sent := successorKept(notifier, tc.inc.ID)
			if len(sent) != 1 || sent[0].Message != tc.want {
				t.Fatalf("notices %+v; want one saying\n%s", sent, tc.want)
			}
			if notifications(notifier, tc.inc.ID, notify.EventNeedsHuman, "") != 0 {
				t.Fatal("a needs_human notification for an incident that is not handed over")
			}
			raw, err := json.Marshal(sent[0])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "NOTICE-MARKER") {
				t.Fatalf("the notice carries the cloud's error: %s", raw)
			}
			got, entries := mustIncident(t, st, tc.inc.ID), trail(t, st, tc.inc.ID)
			s := got.Successor
			if got.State != tc.inc.State || s.Outcome != types.SuccessorHandedOver || s.NoticeState != types.SuccessorNoticeSent || s.NoticeAt == nil ||
				!auditHas(entries, "successor-notice-sent", "notifier") {
				t.Fatalf("state %s, successor %+v; want the state kept and the notice sent%s", got.State, s, dump(entries))
			}
		})
	}
}

// refusingChannel refuses every notification until ok is set.
type refusingChannel struct {
	recordingNotifier
	ok bool
}

func (f *refusingChannel) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	f.mu.Lock()
	ok := f.ok
	f.mu.Unlock()
	if err := f.recordingNotifier.Notify(ctx, ev); err != nil || !ok {
		return errors.New("the channel is down")
	}
	return nil
}

// A notice no channel has accepted waits: it is sent again once the pause
// after the last send is over, not before, and at once after a restart. Once
// a channel accepts it, it is not sent again.
func TestKeptSuccessorNoticeIsSentUntilAChannelAcceptsIt(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	down := &refusingChannel{}
	c.notifier = down
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	resends := testutil.ToFloat64(metrics.SuccessorNoticeResends)
	sends := func() int { return len(successorKept(&down.recordingNotifier, inc.ID)) }
	c.sweepSuccessorNotices(ctx)
	c.sweepSuccessorNotices(ctx)
	if n := sends(); n != 1 || !mustIncident(t, st, inc.ID).Successor.NoticePending() {
		t.Fatalf("%d sends before the pause; want one, and the notice still waiting", n)
	}
	c.successorNotices.mu.Lock()
	c.successorNotices.slots[noticeKey{inc.ID, inc.Successor.Operation}].at = time.Now().Add(-time.Second)
	c.successorNotices.mu.Unlock()
	c.sweepSuccessorNotices(ctx)
	if n, counted := sends(), testutil.ToFloat64(metrics.SuccessorNoticeResends)-resends; n != 2 || counted != 1 {
		t.Fatalf("%d sends after the pause, %v resends counted; want two and one", n, counted)
	}
	c.successorNotices = successorNotices{} // a restart
	down.mu.Lock()
	down.ok = true
	down.mu.Unlock()
	for range 3 {
		c.sweepSuccessorNotices(ctx)
	}
	if n, got := sends(), mustIncident(t, st, inc.ID); n != 3 || got.Successor.NoticeState != types.SuccessorNoticeSent {
		t.Fatalf("%d sends, notice %q; want three and sent", n, got.Successor.NoticeState)
	}
}

// The notice is sent again only after the first pause is over, which is
// longer than one send can take in a channel's queue (about 61 s), and then
// at the longer pauses, the last one repeated.
func TestKeptSuccessorNoticeWaitsLongerThanTheQueueBeforeItIsSentAgain(t *testing.T) {
	var r successorNotices
	at := time.Now()
	if due, before := r.due("i1", "op1", at); !due || before != 0 {
		t.Fatalf("first send: due %v, %d before; want due, none before", due, before)
	}
	// Each pause can be a tenth shorter or longer than its nominal value.
	for i, pause := range []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		if due, _ := r.due("i1", "op1", at.Add(pause*9/10-time.Second)); due {
			t.Fatalf("send %d was due before %v", i+2, pause*9/10)
		}
		at = at.Add(pause * 11 / 10)
		if due, before := r.due("i1", "op1", at); !due || before != i+1 {
			t.Fatalf("send %d: due %v, %d before; want due after %v, %d before", i+2, due, before, pause*11/10, i+1)
		}
	}
}

// asyncChannel delivers through a notify.Async, as a configured channel
// does, so that "sent" means accepted and not queued.
func TestKeptSuccessorNoticeIsSentOnlyOnceAChannelAccepts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	inner := &refusingChannel{}
	async := notify.NewAsync(inner, slog.New(slog.NewTextHandler(io.Discard, nil)))
	async.Channel = "slack"
	async.Start(ctx)
	c.notifier = notify.Multi{&notify.Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, async}
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	c.sweepSuccessorNotices(ctx)
	// The queue retries for up to about 61 s before it gives up; the notice
	// must not be recorded as sent meanwhile.
	waitFor(t, func() bool { return len(successorKept(&inner.recordingNotifier, inc.ID)) > 0 })
	if mustIncident(t, st, inc.ID).Successor.NoticeState != types.SuccessorNoticePending {
		t.Fatal("the notice was recorded as sent while the channel refused it")
	}
	inner.mu.Lock()
	inner.ok = true
	inner.mu.Unlock()
	waitFor(t, func() bool { return mustIncident(t, st, inc.ID).Successor.NoticeState == types.SuccessorNoticeSent })
	if !auditHas(trail(t, st, inc.ID), "successor-notice-sent", "slack") {
		t.Fatalf("no record of the channel that accepted it%s", dump(trail(t, st, inc.ID)))
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// logOnly is the notifier of a controller with no notification channel, and
// logged reads the notices that it wrote to the controller log.
func logOnly(t *testing.T) (notify.Notifier, func() []loggedNotice) {
	var out bytes.Buffer
	return notify.Multi{&notify.Log{Logger: slog.New(slog.NewJSONHandler(&out, nil))}}, func() []loggedNotice {
		t.Helper()
		var lines []loggedNotice
		for dec := json.NewDecoder(bytes.NewReader(out.Bytes())); dec.More(); {
			var l loggedNotice
			if err := dec.Decode(&l); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, l)
		}
		return lines
	}
}

type loggedNotice struct{ Kind, Incident, Message string }

// Without a notification channel the notice is not kept waiting: the log gets
// its text once, and the audit and incidents show say it was not sent. Paused
// automation does not hold it.
func TestKeptSuccessorNoticeWithoutAChannel(t *testing.T) {
	log, logged := logOnly(t)
	for _, tc := range []struct {
		name     string
		notifier notify.Notifier
		want     string
	}{
		{"log only", log, types.SuccessorNoticeSkipped},
		{"none", nil, types.SuccessorNoticeSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			c.notifier = tc.notifier
			p.removeOutside("n1", false)
			inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.sweepSuccessors(ctx)
			for range 2 {
				c.sweepSuccessorNotices(ctx)
			}
			got, entries := mustIncident(t, st, inc.ID), trail(t, st, inc.ID)
			if got.Successor.NoticeState != tc.want || !auditHas(entries, "successor-notice-skipped", "no notification channel") {
				t.Fatalf("notice %q; want %q%s", got.Successor.NoticeState, tc.want, dump(entries))
			}
			if tc.notifier == nil {
				return
			}
			want := []loggedNotice{{string(notify.EventSuccessorKept), inc.ID, got.Successor.Notice}}
			if lines := logged(); got.Successor.Notice == "" || !slices.Equal(lines, want) {
				t.Fatalf("logged %+v; want %+v", lines, want)
			}
		})
	}
}

// A record that could not be saved keeps the notice waiting: the next pass
// logs it again rather than lose it.
func TestKeptSuccessorNoticeIsLoggedAgainWhenItsEndIsNotSaved(t *testing.T) {
	log, logged := logOnly(t)
	c, _, _ := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
	c.notifier = log
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	ends := 0
	for _, failure := range []error{errors.New("the store is away"), nil} {
		err := c.sendOperationNotice(t.Context(), inc, notify.EventSuccessorKept, "op-1", "the text", func(context.Context, string, string, string) error {
			ends++
			return failure
		})
		if !errors.Is(err, failure) || ends != len(logged()) {
			t.Fatalf("error %v, %d ends, logged %+v", err, ends, logged())
		}
	}
	err := c.sendOperationNotice(t.Context(), nil, notify.EventSuccessorKept, "op-1", "the text", func(context.Context, string, string, string) error {
		ends++
		return nil
	})
	if err == nil || ends != 2 {
		t.Fatalf("a notice that the log refused: error %v, %d ends", err, ends)
	}
}

func TestKeptSuccessorNoticeIsSentWhileAutomationIsPaused(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	c.gate.Pause()
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.reconcile(ctx)
	c.reconcile(ctx)
	if n := len(successorKept(notifier, inc.ID)); n != 1 {
		t.Fatalf("%d notices under pause; want one", n)
	}
}

// An operator who settles the operation before a channel took the notice
// knows of the machine: the notice is dropped, not sent.
func TestKeptSuccessorNoticeSettledFirstIsDropped(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	c.notifier = &refusingChannel{}
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	if _, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "bob", "removed the extra machine", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	c.notifier = notifier
	c.successorNotices = successorNotices{}
	c.sweepSuccessorNotices(ctx)
	got := mustIncident(t, st, inc.ID)
	if n := len(successorKept(notifier, inc.ID)); n != 0 || got.Successor.NoticeState != types.SuccessorNoticeDropped {
		t.Fatalf("%d notices, notice %q; want none and dropped", n, got.Successor.NoticeState)
	}
}

// A copy of the notice that still waits in a channel's queue is held against
// the record as it is when the channel sends: no sweep has to come first, and
// it is no matter that another channel took the notice before.
func TestQueuedKeptSuccessorNoticeIsNotSentOnceSettled(t *testing.T) {
	for name, tc := range map[string]struct {
		settle, taken bool
	}{
		"settled": {true, false}, "settled after another channel took it": {true, true},
		"not settled": {false, false}, "not settled, another channel took it": {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, slow := successorFixture(t, recoverymode.Automatic, p, "")
			fast := &recordingNotifier{}
			first, second := notify.NewAsync(fast, c.log), notify.NewAsync(slow, c.log)
			first.Channel, second.Channel = "slack", "webhook"
			c.notifier = notify.Multi{first, second}
			p.removeOutside("n1", false)
			inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.sweepSuccessors(t.Context())
			c.sweepSuccessorNotices(t.Context())
			if tc.taken {
				drainQueue(t, first, fast)
			}
			if s := mustIncident(t, st, inc.ID).Successor; s.Outcome != types.SuccessorHandedOver || s.NoticePending() == tc.taken {
				t.Fatalf("successor %+v", s)
			}
			if tc.settle {
				if _, _, err := c.ResolveSettledCloudOperation(t.Context(), inc.ID, "bob", "removed the extra machine", 0, "settle"); err != nil {
					t.Fatal(err)
				}
			}
			drainQueue(t, second, slow)
			if sent := successorKept(slow, inc.ID); (len(sent) == 0) != tc.settle {
				t.Fatalf("sent %+v%s", sent, dump(trail(t, st, inc.ID)))
			}
		})
	}
}

// The notice speaks of its own replacement: one that is no longer on the
// incident, or that another took the place of, has nothing left to say.
func TestKeptSuccessorNoticeIsAboutItsOwnReplacement(t *testing.T) {
	c, st, _ := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
	kept := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	kept.Successor.Outcome = types.SuccessorHandedOver
	gone := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	gone.ID, gone.Successor = "inc-gone", nil
	for _, inc := range []*types.Incident{kept, gone} {
		if err := st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		id, operation string
		want          bool
	}{
		"its own": {kept.ID, kept.Successor.Operation, false},
		"another": {kept.ID, kept.Successor.Operation + "-next", true},
		"none":    {gone.ID, kept.Successor.Operation, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := c.noticeDropped(t.Context(), notify.EventSuccessorKept, tc.id, tc.operation, "")
			if err != nil || got != tc.want {
				t.Fatalf("dropped %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// The settlement command a notice ends with works on an incident that
// expired or was superseded: it settles the operation and keeps the state.
func TestSettlementOfAKeptSuccessorOnAnEndedIncident(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateResolved, types.StateExpired, types.StateSuperseded} {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			p.removeOutside("n1", false)
			inc := keptIncident(state, cloud.SuccessorRequested, "", "")
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			c.sweepSuccessors(ctx)
			changed := mustIncident(t, st, inc.ID).StateChangedAt
			got, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "bob", "removed the extra machine", 0, "settle")
			if err != nil {
				t.Fatal(err)
			}
			entries := trail(t, st, inc.ID)
			end := lastEntry(entries, "cloud-operation-settled")
			if !mustIncident(t, st, inc.ID).StateChangedAt.Equal(changed) {
				t.Fatalf("the state did not change, but its time moved from %s", changed)
			}
			if got.State != state || got.Successor.Outcome != "settled-by-operator" || end == nil || end.ToState != state {
				t.Fatalf("state %s, successor %+v; want %s and settled%s", got.State, got.Successor, state, dump(entries))
			}
		})
	}
}

// An incident that waits outside a step for its operation goes to an
// operator when the sweep keeps the successor of its gone node: with the
// handover of a step that timed out on it, not with a notice. Its approval
// round ends; a decision on it is refused, and the step does not run.
func TestSweptSuccessorOfAWaitingIncidentGoesToAnOperator(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Approval, p, "")
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	parked := parkedAt(t, c, st, id, "cordon")
	timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, parked).SuccessorTimeout)
	parked.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(parked), Instance: "i-n1", Pool: "train",
		Phase: cloud.SuccessorRequested, RequestedAt: time.Now().Add(-2 * timeout)}}
	if err := st.UpdateIncident(ctx, parked); err != nil {
		t.Fatal(err)
	}
	p.removeOutside("n1", false)
	c.sweepSuccessors(ctx)
	c.sweepSuccessorNotices(ctx)
	got := mustIncident(t, st, id)
	want := lateSuccessorKeptHandover(parked, timeout).message()
	if got.State != types.StateNeedsHuman || got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.NoticeState != "" {
		t.Fatalf("state %s, successor %+v; want NEEDS_HUMAN with the successor handed over and no notice", got.State, got.Successor)
	}
	if n := notifications(notifier, id, notify.EventNeedsHuman, want); n != 1 || len(successorKept(notifier, id)) != 0 {
		t.Fatalf("%d handovers saying %q, %d notices; want one handover", n, want, len(successorKept(notifier, id)))
	}
	if err := c.DecideApproval(ctx, id, "bob", "test", types.ApprovalApproved, parked.ApprovalEpoch, "ok", ""); err == nil {
		t.Fatal("a decision on the handed-over round was recorded")
	}
	c.reconcile(ctx)
	if requests, _, _, _, _ := p.counts(); requests != 0 || p.cordonedNode("n1") || mustIncident(t, st, id).State != types.StateNeedsHuman {
		t.Fatalf("the step ran after the handover: %d requests, n1 cordoned: %v", requests, p.cordonedNode("n1"))
	}
}

// An incident that ends after the sweep read it, and before the sweep saves
// the outcome, keeps its state: the operator gets the notice of an ended
// incident, and no handover.
func TestSweptSuccessorOfAnIncidentThatEndedMeanwhileSendsANotice(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateResolved, types.StateNeedsHuman} {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			p := newSuccessorPlatform()
			c, st, notifier := successorFixture(t, recoverymode.Approval, p, "")
			registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			parked := parkedAt(t, c, st, id, "cordon")
			timeout := recoverymode.EffectiveSuccessorTimeout(c.incidentPolicy(ctx, parked).SuccessorTimeout)
			parked.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(parked), Instance: "i-n1", Pool: "train",
				Phase: cloud.SuccessorRequested, RequestedAt: time.Now().Add(-2 * timeout)}}
			if err := st.UpdateIncident(ctx, parked); err != nil {
				t.Fatal(err)
			}
			p.removeOutside("n1", false)
			read := mustIncident(t, st, id)
			why := c.successorAbandoned(ctx, read)
			if why == "" {
				t.Fatal("the sweep does not take the successor as abandoned")
			}
			ended := mustIncident(t, st, id)
			ended.State = state
			if err := st.UpdateIncident(ctx, ended); err != nil {
				t.Fatal(err)
			}
			if err := c.keepSweptSuccessor(ctx, read, why); err != nil {
				t.Fatalf("keeping the successor: %v; want it kept", err)
			}
			got, entries := mustIncident(t, st, id), trail(t, st, id)
			if got.State != state || got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.NoticeState != types.SuccessorNoticePending {
				t.Fatalf("state %s, successor %+v; want %s with the notice waiting%s", got.State, got.Successor, state, dump(entries))
			}
			c.sweepSuccessorNotices(ctx)
			if n := notifications(notifier, id, notify.EventNeedsHuman, ""); n != 0 || len(successorKept(notifier, id)) != 1 || movedToAPerson(trail(t, st, id)) != "" {
				t.Fatalf("%d handovers, %d notices; want one notice%s", n, len(successorKept(notifier, id)), dump(trail(t, st, id)))
			}
		})
	}
}

// The filter finds an ended incident whose notice waits, by the derived
// column, until the notice is sent.
func TestWaitingNoticeIsListed(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	now := time.Now()
	inc.Successor.Outcome, inc.Successor.EndedAt = types.SuccessorHandedOver, &now
	inc.Successor.Notice, inc.Successor.NoticeState = "the notice", types.SuccessorNoticePending
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	listed, err := st.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true})
	if err != nil || len(listed) != 1 {
		t.Fatalf("listed %d, %v; want the incident", len(listed), err)
	}
	inc.Successor.NoticeState = types.SuccessorNoticeSent
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if listed, err := st.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true}); err != nil || len(listed) != 0 {
		t.Fatalf("listed %d, %v once sent; want none", len(listed), err)
	}
	// So is an operation whose pool size is still to record.
	for _, state := range []string{types.PoolSizePending, types.PoolSizeSending, types.PoolSizeSet, types.PoolSizeUnchanged, types.PoolSizeAutoscaled, types.PoolSizeNotSet} {
		inc.Successor.PoolSize = &types.PoolSizeRecord{State: state}
		if err := st.UpdateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		want := 0
		if state == types.PoolSizePending || state == types.PoolSizeSending {
			want = 1
		}
		if listed, err := st.ListIncidents(ctx, store.IncidentFilter{SuccessorNotice: true}); err != nil || len(listed) != want {
			t.Fatalf("listed %d, %v with the pool size %s; want %d", len(listed), err, state, want)
		}
	}
}

// namedChannel is a synchronous channel that names itself and may be down.
type namedChannel struct {
	refusingChannel
	name string
}

func (n *namedChannel) ChannelName() string { return n.name }

// One channel that accepts is enough: the notice is not sent again, to it or
// to the one that is down.
func TestKeptSuccessorNoticeAcceptedByOneOfTwoChannels(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	slack := &namedChannel{name: "slack"}
	slack.ok = true
	webhook := &namedChannel{name: "webhook"}
	c.notifier = notify.Multi{&notify.Log{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, slack, webhook}
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	for range 3 {
		c.sweepSuccessorNotices(ctx)
		c.successorNotices = successorNotices{} // due again, as after a restart
	}
	got := mustIncident(t, st, inc.ID)
	sent, refused := len(successorKept(&slack.recordingNotifier, inc.ID)), len(successorKept(&webhook.recordingNotifier, inc.ID))
	if got.Successor.NoticeState != types.SuccessorNoticeSent || sent != 1 || refused != 1 ||
		!auditHas(trail(t, st, inc.ID), "successor-notice-sent", "slack") {
		t.Fatalf("notice %q, %d to slack, %d to webhook; want sent, one each", got.Successor.NoticeState, sent, refused)
	}
}

// A kept successor is listed until an operator settles its operation.
func TestKeptMachinesListsAKeptSuccessorUntilSettled(t *testing.T) {
	ctx := context.Background()
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	p.removeOutside("n1", false)
	inc := keptIncident(types.StateResolved, cloud.SuccessorRequested, "", "")
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	c.sweepSuccessors(ctx)
	kept, err := c.KeptMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := mustIncident(t, st, inc.ID).Successor
	if len(kept) != 1 || kept[0].Incident != inc.ID || kept[0].State != types.StateResolved ||
		kept[0].KeptMachine.Pool != s.Pool || kept[0].KeptMachine.Since == nil || kept[0].KeptMachine.Notice != s.NoticeState {
		t.Fatalf("kept machines = %+v, want incident %s with pool %q and notice %q", kept, inc.ID, s.Pool, s.NoticeState)
	}
	if _, _, err := c.ResolveSettledCloudOperation(ctx, inc.ID, "bob", "removed the extra machine", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	if kept, err := c.KeptMachines(ctx); err != nil || len(kept) != 0 {
		t.Fatalf("after settlement: %+v, %v; want none", kept, err)
	}
}
