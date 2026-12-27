// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// told are the notices sent about incident id that hand a remove-first
// replacement to an operator, by kind.
func told(c *Controller, id string) []notify.NotifyEvent {
	r := c.notifier.(*recordingNotifier)
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.NotifyEvent
	for _, ev := range r.events {
		if ev.Incident != nil && ev.Incident.ID == id && strings.Contains(ev.Message, settlementCommand(id)) {
			out = append(out, ev)
		}
	}
	return out
}

func endedAs(t *testing.T, st *sqlite.Store, id string, state types.IncidentState, age time.Duration) {
	t.Helper()
	inc := mustIncident(t, st, id)
	inc.State = state
	inc.RemoveFirst.PlannedAt = inc.RemoveFirst.PlannedAt.Add(-age)
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

// grown is a grow in flight on a pool read as obs, with err.
func grown(obs removefirst.GrowObservation, err error, edit func(*types.RemoveFirstRecord)) func(*testing.T) (*Controller, *sqlite.Store, string) {
	return func(t *testing.T) (*Controller, *sqlite.Store, string) {
		r, st, id := growing(t, &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{obs}, readErr: err}, 0)
		if edit != nil {
			inc := mustIncident(t, st, id)
			edit(inc.RemoveFirst)
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
		}
		return r, st, id
	}
}

// deleting is a targeted delete sent for a machine now read as state.
func deleting(state removefirst.Observation, settle removefirst.SettleResult, settleErr error, provider string) func(*testing.T) (*Controller, *sqlite.Store, string) {
	return func(t *testing.T) (*Controller, *sqlite.Store, string) {
		p := &growPlatform{plannedPlatform: newPlannedPlatform(), deleteState: state, settle: settle, settleErr: settleErr}
		r, st, id := growing(t, p, 0)
		inc := mustIncident(t, st, id)
		if err := r.claimDeleteIntent(t.Context(), inc, *inc.CloudIdentity, "gpu", "machine-old", ""); err != nil {
			t.Fatal(err)
		}
		if provider != "" {
			inc = mustIncident(t, st, id)
			inc.RemoveFirst.Provider = provider
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
		}
		return r, st, id
	}
}

// resizing is a pool one node short, with its platform and controller
// changed by edit.
func resizing(edit func(*testing.T, *plannedPlatform, *Controller)) func(*testing.T) (*Controller, *sqlite.Store, string) {
	return func(t *testing.T) (*Controller, *sqlite.Store, string) {
		p, r, st, id := resizeNext(t)
		edit(t, p, r)
		return r, st, id
	}
}

// failingContinue answers every repeat of a replacement with err.
type failingContinue struct {
	*plannedPlatform
	err error
}

func (p *failingContinue) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	return plan, p.err
}

// unrecorded is a removal without a recorded outcome whose repeat fails with
// err.
func unrecorded(err error) func(*testing.T) (*Controller, *sqlite.Store, string) {
	return func(t *testing.T) (*Controller, *sqlite.Store, string) {
		p, r, st, id := resizeNext(t)
		inc := mustIncident(t, st, id)
		inc.RemoveFirst.Phase = cloud.RemoveFirstDeleting
		if uerr := st.UpdateIncident(t.Context(), inc); uerr != nil {
			t.Fatal(uerr)
		}
		return restartWith(t, r, st, &failingContinue{p, err}), st, id
	}
}

// handoverPaths leaves a remove-first replacement open in each way the sweep
// ends with a hand-over to an operator.
var handoverPaths = []struct {
	name  string
	age   time.Duration
	setup func(t *testing.T) (*Controller, *sqlite.Store, string)
	want  string
}{
	{"grow with an incomplete record", 0, grown(removefirst.GrowObservation{}, nil, func(r *types.RemoveFirstRecord) { delete(r.State, stateMarker) }),
		"its record is incomplete"},
	{"grow failed in the cloud", 0, grown(removefirst.GrowObservation{State: removefirst.GrowChanged, Size: 3}, nil, func(r *types.RemoveFirstRecord) { r.State[stateGrowFailed] = "capacity" }),
		"failed in the cloud"},
	{"grow that does not match the pool", 0, grown(removefirst.GrowObservation{State: removefirst.GrowChanged, Size: 5, Detail: "it has 5 nodes"}, nil, nil),
		"the pool does not match it"},
	{"grow unread for an hour", 2 * removeFirstDeadline, grown(removefirst.GrowObservation{}, errors.New("unreadable"), nil),
		"was started more than an hour ago"},
	{"deleted from a pool left larger", 0, deleting(removefirst.Deleted, removefirst.SettleResult{Size: 3, Before: 2, Extra: true}, cloud.ErrNeedsOperator, ""),
		"now has one node more than planned"},
	{"deleted from a pool unread for an hour", 2 * removeFirstDeadline, deleting(removefirst.Deleted, removefirst.SettleResult{}, errors.New("unreadable"), ""),
		"could not confirm that pool gpu is back to 2 nodes"},
	{"machine name used again", 0, deleting(removefirst.IdentityChanged, removefirst.SettleResult{}, nil, "azure"),
		"A machine with this name is listed now"},
	{"node claimed by nobody", 0, deleting(removefirst.Listed, removefirst.SettleResult{}, nil, ""),
		"no longer the one handling the original node"},
	{"delete unconfirmed for an hour", 2 * removeFirstDeadline, deleting(removefirst.Listed, removefirst.SettleResult{}, nil, ""),
		"was started more than an hour ago"},
	{"resize that needs an approval", 0, resizing(func(t *testing.T, _ *plannedPlatform, r *Controller) {
		r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
	}),
		"the approval can no longer be requested"},
	{"resize that needs an approval, pool unread", 2 * removeFirstDeadline, resizing(func(t *testing.T, p *plannedPlatform, r *Controller) {
		r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
		p.set(func(p *plannedPlatform) { p.sizeErr = errors.New("unreadable") })
	}), "could not confirm that the pool size was set back"},
	{"resize held for an hour", 2 * removeFirstDeadline, resizing(func(_ *testing.T, _ *plannedPlatform, r *Controller) { r.gate.Pause() }),
		"has had 3 of 4 nodes for more than an hour"},
	{"resize held for an hour, pool unread", 2 * removeFirstDeadline, resizing(func(_ *testing.T, p *plannedPlatform, r *Controller) {
		r.gate.Pause()
		p.set(func(p *plannedPlatform) { p.sizeErr = errors.New("unreadable") })
	}), "could not confirm that the pool size was set back"},
	{"resize refused by the cloud", 0, unrecorded(fmt.Errorf("pool changed: %w", cloud.ErrNeedsOperator)), "KubeNeuron"},
	{"replacement failing for an hour", 2 * removeFirstDeadline, unrecorded(errors.New("unavailable")), "started more than an hour ago"},
	{"pool gone", 0, unrecorded(fmt.Errorf("private-project: %w: %w", cloud.ErrNeedsOperator, removefirst.ErrPoolGone)), "no longer exists"},
	{"instance group that does not match the plan", 0, unrecorded(fmt.Errorf("private-project: %w", mutation.ErrGroupIdentity)),
		"could not match the saved plan"},
	{"old machine not deleted", 2 * removeFirstDeadline, unrecorded(&removefirst.InstanceNotDeleted{State: "RUNNING"}),
		"Find the old machine with your cloud provider"},
	{"no machine identity", 0, func(t *testing.T) (*Controller, *sqlite.Store, string) {
		_, r, st, id := resizeNext(t)
		inc := mustIncident(t, st, id)
		inc.CloudIdentity = nil
		if err := st.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		return r, st, id
	}, "cannot confirm which cloud machine"},
}

// A hand-over of a replacement whose incident has ended tells an operator
// once, and leaves the incident as it ended.
func TestRemoveFirstHandoverOfAnEndedIncidentIsTold(t *testing.T) {
	for _, path := range handoverPaths {
		for _, state := range []types.IncidentState{types.StateResolved, types.StateExpired, types.StateSuperseded, types.StateNeedsHuman} {
			t.Run(path.name+"/"+string(state), func(t *testing.T) {
				r, st, id := path.setup(t)
				endedAs(t, st, id, state, path.age)
				for range 3 {
					r.sweepRemoveFirst(t.Context())
				}
				got := mustIncident(t, st, id)
				if got.State != state || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
					t.Fatalf("state=%s record=%+v%s", got.State, got.RemoveFirst, dump(trail(t, st, id)))
				}
				sent := told(r, id)
				if len(sent) != 1 || sent[0].Kind != notify.EventRemoveFirstHandover || sent[0].Incident.State != state {
					t.Fatalf("notices %+v, want one %s in state %s", sent, notify.EventRemoveFirstHandover, state)
				}
				opening := "Incident " + id + " ended as " + string(state) + ". "
				if state == types.StateNeedsHuman {
					opening = "Incident " + id + " waits for an operator. "
				}
				if want := opening + got.RemoveFirst.Reason; sent[0].Message != want || !strings.Contains(want, path.want) {
					t.Fatalf("notice %q, want %q", sent[0].Message, want)
				}
				if strings.Contains(sent[0].Message, "private-project") {
					t.Fatalf("notice %q carries the cloud's error", sent[0].Message)
				}
				if left := waitingNotices(t, st); len(left) != 0 {
					t.Fatalf("%d notices still wait", len(left))
				}
				noticeIs(t, st, id, types.SuccessorNoticeSent)
			})
		}
	}
}

// With no channel but the log the notice does not wait, and the record says
// that no channel had it.
func TestRemoveFirstHandoverNoticeWithoutAChannelIsSkipped(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	var logged bytes.Buffer
	r.notifier = &notify.Log{Logger: slog.New(slog.NewTextHandler(&logged, nil))}
	for range 2 {
		r.sweepRemoveFirst(t.Context())
	}
	if left := waitingNotices(t, st); len(left) != 0 {
		t.Fatalf("%d notices still wait", len(left))
	}
	if n := strings.Count(logged.String(), string(notify.EventRemoveFirstHandover)); n != 1 {
		t.Fatalf("logged %d times, want once: %s", n, logged.String())
	}
	noticeIs(t, st, id, types.SuccessorNoticeSkipped)
}

// A hand-over of an earlier attempt's replacement stops the incident at
// NEEDS_HUMAN, and that move's notice is the only one.
func TestRemoveFirstHandoverOnAnotherAttemptIsToldOnce(t *testing.T) {
	for _, path := range handoverPaths {
		if strings.HasPrefix(path.name, "resize that needs an approval") {
			// Another attempt's record is held as such before its policy is
			// read, and is handed over after an hour.
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			r, st, id := path.setup(t)
			inc := mustIncident(t, st, id)
			inc.Attempt++
			if err := st.UpdateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			endedAs(t, st, id, types.StateEvaluating, path.age)
			for range 3 {
				r.sweepRemoveFirst(t.Context())
			}
			got := mustIncident(t, st, id)
			sent := told(r, id)
			noticeIs(t, st, id, "")
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || len(sent) != 1 || sent[0].Kind != notify.EventNeedsHuman {
				t.Fatalf("state=%s record=%+v notices=%+v%s", got.State, got.RemoveFirst, sent, dump(trail(t, st, id)))
			}
		})
	}
}

// onceRefusingNotifier refuses the first refuse sends.
type onceRefusingNotifier struct {
	recordingNotifier
	refuse int
}

func (n *onceRefusingNotifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	if n.refuse > 0 {
		n.refuse--
		return errors.New("the channel is down")
	}
	return n.recordingNotifier.Notify(ctx, ev)
}

// A channel that refuses the NEEDS_HUMAN notice leaves the record open after
// the incident moved. The next pass ends the record and sends no second
// notice: the first one is stored and is sent again.
func TestRemoveFirstHandoverAfterARefusedNoticeIsNotToldTwice(t *testing.T) {
	r, st, _, id := listedAfterRestart(t)
	endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
	n := &onceRefusingNotifier{refuse: 1}
	r.notifier = notify.Multi{&noticeChannel{refusing: true}, n}
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	got := mustIncident(t, st, id)
	if got.State != types.StateNeedsHuman || !got.RemoveFirst.Open() {
		t.Fatalf("state=%s record=%+v, want the record open after the refused notice", got.State, got.RemoveFirst)
	}
	r.sweepRemoveFirst(ctx)
	waiting := waitingNotices(t, st)
	if got = mustIncident(t, st, id); got.RemoveFirst.Open() || len(waiting) != 1 || waiting[0].Kind != string(notify.EventNeedsHuman) {
		t.Fatalf("record=%+v waiting=%+v, want it ended with the one stored notice", got.RemoveFirst, waiting)
	}
}

// endedRemoval leaves an ended incident's unconfirmed removal ready to hand over.
func endedRemoval(t *testing.T) (*Controller, *sqlite.Store, *retryCountingPlatform, string) {
	t.Helper()
	r, st, p, id := listedAfterRestart(t)
	endedAs(t, st, id, types.StateExpired, 2*removeFirstDeadline)
	return r, st, p, id
}

// The notice is stored with the end of the record: a controller that stops
// before a channel accepts it leaves it for the next one, which sends it
// once.
func TestRemoveFirstHandoverNoticeSurvivesARestart(t *testing.T) {
	r, st, p, id := endedRemoval(t)
	refusing, _ := shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	r.notifier = refusing
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	waiting := waitingNotices(t, st)
	if got := mustIncident(t, st, id); got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || len(waiting) != 1 || waiting[0].State != types.StateExpired {
		t.Fatalf("record=%+v waiting=%+v", got.RemoveFirst, waiting)
	}
	noticeIs(t, st, id, types.SuccessorNoticePending)

	channel := &noticeChannel{}
	again := restartWith(t, r, st, p)
	again.notifier, _ = shippedNoticeNotifier(t, channel)
	again.sweepRemoveFirst(ctx)
	again.sweepPendingNotices(ctx)
	waitNotice(t, "the stored notice sent", func() bool { return len(waitingNotices(t, st)) == 0 })
	again.sweepRemoveFirst(ctx)
	again.sweepPendingNotices(ctx)
	if got, want := channel.got(), []string{"remove_first_handover " + id + " EXPIRED"}; !slices.Equal(got, want) {
		t.Fatalf("channel got %q, want %q", got, want)
	}
	noticeIs(t, st, id, types.SuccessorNoticeSent)
}

// A notice that no channel accepts within the events retention window is
// dropped, and the record says so. One whose drop cannot be recorded waits.
func TestRemoveFirstHandoverNoticeThatNoChannelAcceptedExpires(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	r.notifier, _ = shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	r.ConfigureStoreRetention(time.Hour, 0)
	old := waitingNotices(t, st)[0]
	if err := st.DeletePendingNotice(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	old.CreatedAt = time.Now().Add(-r.StoreRetention(ctx).Events - time.Hour)
	if _, err := st.AddPendingNotice(ctx, old); err != nil {
		t.Fatal(err)
	}
	r.store = noticeStateRefusingStore{st}
	r.sweepPendingNotices(ctx)
	if len(waitingNotices(t, st)) != 1 {
		t.Fatal("the notice was dropped without a record of it")
	}
	noticeIs(t, st, id, types.SuccessorNoticePending)
	r.store = st
	r.sweepPendingNotices(ctx)
	if len(waitingNotices(t, st)) != 0 {
		t.Fatal("the notice still waits")
	}
	noticeIs(t, st, id, types.RemoveFirstNoticeExpired)
}

// A notice whose delivery cannot be recorded stays stored and is sent again.
func TestRemoveFirstHandoverNoticeWaitsForItsRecord(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	ctx := t.Context()
	r.store = noticeStateRefusingStore{st}
	r.sweepRemoveFirst(ctx)
	if len(waitingNotices(t, st)) != 1 {
		t.Fatal("the notice was dropped without a record of it")
	}
	noticeIs(t, st, id, types.SuccessorNoticePending)
	r.store = st
	r.pendingNotices.forget(waitingNotices(t, st)[0].ID) // the next send is due
	r.sweepPendingNotices(ctx)
	if len(waitingNotices(t, st)) != 0 {
		t.Fatal("the notice still waits")
	}
	if n := len(told(r, id)); n != 2 {
		t.Fatalf("sent %d times, want it sent again", n)
	}
	noticeIs(t, st, id, types.SuccessorNoticeSent)
}

// noticeStateRefusingStore fails to write that a notice no longer waits.
type noticeStateRefusingStore struct{ *sqlite.Store }

func (s noticeStateRefusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(noticeStateRefusingTx{tx}) })
}

type noticeStateRefusingTx struct{ store.Tx }

func (t noticeStateRefusingTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	if r := inc.RemoveFirst; r != nil && r.NoticeState != "" && r.NoticeState != types.SuccessorNoticePending {
		return errors.New("the store is read-only")
	}
	return t.Tx.UpdateIncident(ctx, inc)
}

// noticeIs checks what incident id's record says of its hand-over notice,
// and that one audit row says it when the notice no longer waits.
func noticeIs(t *testing.T, st *sqlite.Store, id, want string) {
	t.Helper()
	inc := mustIncident(t, st, id)
	ended := want != "" && want != types.SuccessorNoticePending
	if r := inc.RemoveFirst; r.NoticeState != want || (r.NoticeAt != nil) != ended {
		t.Fatalf("the record says the notice is %q at %v, want %q", r.NoticeState, r.NoticeAt, want)
	}
	rows := 0
	for _, e := range trail(t, st, id) {
		if strings.HasPrefix(e.Action, "remove-first-notice-") {
			rows++
			if e.Action != "remove-first-notice-"+want || e.FromState != inc.State || e.ToState != inc.State || e.Params[removeFirstOperationParam] != inc.RemoveFirst.Operation {
				t.Fatalf("row %+v, want one of a notice that is %q", e, want)
			}
		}
	}
	if ended != (rows == 1) || rows > 1 {
		t.Fatalf("%d rows for a notice that is %q%s", rows, want, dump(trail(t, st, id)))
	}
}

// An operator who records the outcome before a channel accepted the notice
// is not sent it afterwards.
func TestSettledRemoveFirstHandoverNoticeIsDropped(t *testing.T) {
	r, st, p, id := endedRemoval(t)
	r.notifier, _ = shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	if len(waitingNotices(t, st)) != 1 {
		t.Fatal("no stored notice")
	}
	if _, _, err := r.ResolveSettledCloudOperation(ctx, id, "alice", "machine checked", 0, "settle"); err != nil {
		t.Fatal(err)
	}
	channel := &noticeChannel{}
	again := restartWith(t, r, st, p)
	again.notifier, _ = shippedNoticeNotifier(t, channel)
	again.sweepPendingNotices(ctx)
	for _, left := range waitingNotices(t, st) {
		if left.Kind == string(notify.EventRemoveFirstHandover) {
			t.Fatalf("the notice still waits: %+v", left)
		}
	}
	noticeIs(t, st, id, types.SuccessorNoticeDropped)
	for _, got := range channel.got() {
		if strings.HasPrefix(got, string(notify.EventRemoveFirstHandover)) {
			t.Fatalf("sent %q after the settlement", got)
		}
	}
}

// laterAttempt opens the removal of a later attempt of incident id.
func laterAttempt(t *testing.T, st *sqlite.Store, id string) {
	t.Helper()
	inc := mustIncident(t, st, id)
	inc.Attempt++
	inc.RemoveFirst.Operation = successorOperation(inc)
	inc.RemoveFirst.Outcome, inc.RemoveFirst.Reason, inc.RemoveFirst.EndedAt = "", "", nil
	inc.RemoveFirst.NoticeState, inc.RemoveFirst.NoticeAt = "", nil
	inc.RemoveFirst.Phase = cloud.RemoveFirstDeleting
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

// A hand-over of a later attempt's replacement is told on its own.
func TestRemoveFirstHandoverOfALaterAttemptIsToldAgain(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	laterAttempt(t, st, id)
	r.sweepRemoveFirst(ctx)
	if sent := told(r, id); len(sent) != 2 {
		t.Fatalf("%d notices, want one per attempt%s", len(sent), dump(trail(t, st, id)))
	}
}

// noticeRefusingStore fails to store notices.
type noticeRefusingStore struct{ *sqlite.Store }

func (s noticeRefusingStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(noticeRefusingTx{tx}) })
}

type noticeRefusingTx struct{ store.Tx }

func (noticeRefusingTx) AddPendingNotice(context.Context, *store.PendingNotice) (bool, error) {
	return false, errors.New("the notice table is full")
}

// noticelessStore keeps no notices.
type noticelessStore struct{ store.Store }

// A store that fails to keep the notice keeps the record open too, for the
// next pass; one that keeps no notices has it sent once.
func TestRemoveFirstHandoverNoticeTheStoreCannotKeep(t *testing.T) {
	t.Run("write fails", func(t *testing.T) {
		r, st, _, id := endedRemoval(t)
		r.store = noticeRefusingStore{st}
		r.sweepRemoveFirst(t.Context())
		if got := mustIncident(t, st, id); !got.RemoveFirst.Open() || len(told(r, id)) != 0 {
			t.Fatalf("record=%+v notices=%d, want it open and nothing sent", got.RemoveFirst, len(told(r, id)))
		}
		r.store = st
		r.sweepRemoveFirst(t.Context())
		if got := mustIncident(t, st, id); got.RemoveFirst.Open() || len(told(r, id)) != 1 {
			t.Fatalf("record=%+v notices=%d, want it ended and told", got.RemoveFirst, len(told(r, id)))
		}
	})
	t.Run("keeps no notices", func(t *testing.T) {
		r, st, _, id := endedRemoval(t)
		r.store = noticelessStore{st}
		for range 2 {
			r.sweepRemoveFirst(t.Context())
		}
		if got := mustIncident(t, st, id); got.RemoveFirst.Open() || len(told(r, id)) != 1 {
			t.Fatalf("record=%+v notices=%d, want it ended and told once", got.RemoveFirst, len(told(r, id)))
		}
		noticeIs(t, st, id, "")
	})
}

// An incident that ended between the read and the write keeps its record
// open for the next pass, which says the state it is in.
func TestRemoveFirstHandoverOfAnIncidentThatChangedIsRetried(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	ctx := t.Context()
	stale := mustIncident(t, st, id)
	stale.State = types.StateNeedsHuman
	if err := r.parkRemoveFirst(ctx, stale, "x."); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if got := mustIncident(t, st, id); !got.RemoveFirst.Open() || len(told(r, id)) != 0 {
		t.Fatalf("record=%+v notices=%d", got.RemoveFirst, len(told(r, id)))
	}
}

// auditlessStore cannot read the audit trail.
type auditlessStore struct{ *sqlite.Store }

func (auditlessStore) DecisionTrail(context.Context, string) ([]*types.AuditEntry, error) {
	return nil, errors.New("the trail is unreadable")
}

// Whether the operator was told is read from the audit trail: one that
// cannot be read keeps the record open and sends nothing.
func TestRemoveFirstHandoverWithAnUnreadableTrailWaits(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	r.store = auditlessStore{st}
	r.sweepRemoveFirst(t.Context())
	if got := mustIncident(t, st, id); !got.RemoveFirst.Open() || len(told(r, id)) != 0 {
		t.Fatalf("record=%+v notices=%d, want it open and nothing sent", got.RemoveFirst, len(told(r, id)))
	}
	r.store = st
	r.sweepRemoveFirst(t.Context())
	if got := mustIncident(t, st, id); got.RemoveFirst.Open() || len(told(r, id)) != 1 {
		t.Fatalf("record=%+v notices=%d, want it ended and told", got.RemoveFirst, len(told(r, id)))
	}
}

// Only the move that handed this replacement over counts as telling: not a
// row of the replacement saved while the incident already waited for an
// operator, and not the hand-over of an earlier attempt's replacement.
func TestRemoveFirstHandoverIsToldDespiteOtherRows(t *testing.T) {
	for name, row := range map[string]func(operation string) *types.AuditEntry{
		"a saved phase": func(operation string) *types.AuditEntry {
			return &types.AuditEntry{FromState: types.StateNeedsHuman, Action: "remove-first-deleting", Params: map[string]string{removeFirstOperationParam: operation}}
		},
		"an earlier attempt": func(operation string) *types.AuditEntry {
			return &types.AuditEntry{FromState: types.StateExecuting, Action: "quarantine", Params: map[string]string{removeFirstOperationParam: operation + "-earlier"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _, id := listedAfterRestart(t)
			endedAs(t, st, id, types.StateNeedsHuman, 2*removeFirstDeadline)
			ctx := t.Context()
			entry := row(mustIncident(t, st, id).RemoveFirst.Operation)
			entry.IncidentID, entry.Time, entry.ToState, entry.Actor = id, time.Now(), types.StateNeedsHuman, "system"
			if err := st.AppendAudit(ctx, entry); err != nil {
				t.Fatal(err)
			}
			r.sweepRemoveFirst(ctx)
			if sent := told(r, id); len(sent) != 1 || sent[0].Kind != notify.EventRemoveFirstHandover {
				t.Fatalf("sent %+v, want one notice%s", sent, dump(trail(t, st, id)))
			}
		})
	}
}

// The notice names the signals recorded while the machine was being removed,
// as the hand-over of an incident that has not ended does.
func TestRemoveFirstHandoverNoticeNamesTheSignalsOfTheRemoval(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	ctx := t.Context()
	if err := st.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: id, Time: time.Now(), FromState: types.StateExecuting, ToState: types.StateExecuting, Actor: "system",
		Action: replacedNodeSignalAction, Params: map[string]string{removalParam: removalUnconfirmed, "signal_class": "agent-down"},
	}); err != nil {
		t.Fatal(err)
	}
	r.sweepRemoveFirst(ctx)
	sent := told(r, id)
	if len(sent) != 1 || strings.Count(sent[0].Message, "were recorded on this incident and opened no incident of their own: agent-down.") != 1 {
		t.Fatalf("sent %+v, want one notice that names agent-down", sent)
	}
}

// Two attempts' hand-overs wait as two notices, and only the one about the
// current record is still sent.
func TestWaitingRemoveFirstHandoverOfAnEarlierAttemptIsDropped(t *testing.T) {
	r, st, p, id := endedRemoval(t)
	r.notifier, _ = shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	laterAttempt(t, st, id)
	r.sweepRemoveFirst(ctx)
	if waiting := waitingNotices(t, st); len(waiting) != 2 {
		t.Fatalf("waiting %+v, want one notice per attempt", waiting)
	}
	channel := &noticeChannel{}
	again := restartWith(t, r, st, p)
	again.notifier, _ = shippedNoticeNotifier(t, channel)
	again.sweepPendingNotices(ctx)
	waitNotice(t, "both notices gone", func() bool { return len(waitingNotices(t, st)) == 0 })
	if got, want := channel.got(), []string{"remove_first_handover " + id + " EXPIRED"}; !slices.Equal(got, want) {
		t.Fatalf("channel got %q, want %q", got, want)
	}
	// The earlier notice's end is not taken for the current one's.
	noticeIs(t, st, id, types.SuccessorNoticeSent)
}

// noticeKeepingStore fails to delete notices.
type noticeKeepingStore struct{ *sqlite.Store }

func (noticeKeepingStore) DeletePendingNotice(context.Context, int64) error {
	return errors.New("the store is read-only")
}

// A notice that was recorded as sent but could not be deleted is sent again,
// and the record and the audit trail keep the first delivery.
func TestRemoveFirstHandoverNoticeSentAgainIsRecordedOnce(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	ctx := t.Context()
	r.store = noticeKeepingStore{st}
	r.sweepRemoveFirst(ctx)
	noticeIs(t, st, id, types.SuccessorNoticeSent)
	first := *mustIncident(t, st, id).RemoveFirst.NoticeAt
	r.store = st
	r.pendingNotices.forget(waitingNotices(t, st)[0].ID) // the next send is due
	r.sweepPendingNotices(ctx)
	if n, left := len(told(r, id)), len(waitingNotices(t, st)); n != 2 || left != 0 {
		t.Fatalf("sent %d times with %d waiting, want it sent again and gone", n, left)
	}
	noticeIs(t, st, id, types.SuccessorNoticeSent)
	if again := *mustIncident(t, st, id).RemoveFirst.NoticeAt; !again.Equal(first) {
		t.Fatalf("the record says sent at %s, want the first delivery at %s", again, first)
	}
}

// unreadableIncidentStore cannot read incidents.
type unreadableIncidentStore struct{ *sqlite.Store }

func (unreadableIncidentStore) GetIncident(context.Context, string) (*types.Incident, error) {
	return nil, errors.New("the incident is unreadable")
}

// A notice whose incident cannot be read waits, and so do the later notices
// of that incident, so that they are not sent before it.
func TestWaitingRemoveFirstHandoverOfAnUnreadableIncidentWaits(t *testing.T) {
	r, st, p, id := endedRemoval(t)
	r.notifier, _ = shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	ctx := t.Context()
	r.sweepRemoveFirst(ctx)
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, err := r.addNotice(ctx, tx, &store.PendingNotice{
			Kind: string(notify.EventNeedsHuman), IncidentID: id, Node: "n1", State: types.StateNeedsHuman, DedupKey: "later", Message: "later",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A channel without a queue: what is sent is there when the pass returns.
	sent := &recordingNotifier{}
	again := restartWith(t, r, st, p)
	again.notifier = sent
	again.store = unreadableIncidentStore{st}
	again.sweepPendingNotices(ctx)
	if len(sent.events) != 0 || len(waitingNotices(t, st)) != 2 {
		t.Fatalf("sent %+v with %d waiting, want both to wait", sent.events, len(waitingNotices(t, st)))
	}
	again.store = st
	again.sweepPendingNotices(ctx)
	if len(sent.events) == 0 || sent.events[0].Kind != notify.EventRemoveFirstHandover {
		t.Fatalf("sent %+v, want the hand-over first", sent.events)
	}
}

// A hand-over of a record that has already ended is not told again.
func TestRemoveFirstHandoverOfAnEndedRecordIsNotTold(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	r.sweepRemoveFirst(t.Context())
	if err := r.parkRemoveFirst(t.Context(), mustIncident(t, st, id), "x."); err != nil {
		t.Fatal(err)
	}
	if sent := told(r, id); len(sent) != 1 {
		t.Fatalf("%d notices, want one", len(sent))
	}
}

// readingStore runs onRead before the nth read of an incident, or fails that
// read when onRead is nil.
type readingStore struct {
	*sqlite.Store
	nth, reads int
	onRead     func()
}

func (s *readingStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	s.reads++
	if s.reads == s.nth {
		if s.onRead == nil {
			return nil, errors.New("the read was interrupted")
		}
		s.onRead()
	}
	return s.Store.GetIncident(ctx, id)
}

// restoredHandover leaves the hand-over notice of an ended incident waiting
// after a restart, of the given age, and a channel without a queue:
// what is sent is there when the pass returns.
func restoredHandover(t *testing.T, age time.Duration) (*Controller, *sqlite.Store, *recordingNotifier, string) {
	t.Helper()
	r, st, p, id := endedRemoval(t)
	r.notifier, _ = shippedNoticeNotifier(t, &noticeChannel{refusing: true})
	r.sweepRemoveFirst(t.Context())
	waiting := waitingNotices(t, st)
	if len(waiting) != 1 {
		t.Fatalf("waiting %+v, want the hand-over", waiting)
	}
	if err := st.DeletePendingNotice(t.Context(), waiting[0].ID); err != nil {
		t.Fatal(err)
	}
	waiting[0].CreatedAt = time.Now().Add(-age)
	if _, err := st.AddPendingNotice(t.Context(), waiting[0]); err != nil {
		t.Fatal(err)
	}
	again := restartWith(t, r, st, p)
	sent := &recordingNotifier{}
	again.notifier = sent
	return again, st, sent, id
}

// otherNotice stores a waiting notice of incident id with message as its text.
func otherNotice(t *testing.T, st *sqlite.Store, id, message string, age time.Duration) {
	t.Helper()
	if _, err := st.AddPendingNotice(t.Context(), &store.PendingNotice{
		Kind: string(notify.EventNeedsHuman), IncidentID: id, Node: "n1", State: types.StateNeedsHuman,
		DedupKey: message, Message: message, CreatedAt: time.Now().Add(-age),
	}); err != nil {
		t.Fatal(err)
	}
}

// The notice is built from the read that showed the hand-over still waits: a
// record that changes, or cannot be read, after that never gives the old text
// another replacement's operation or none.
func TestWaitingRemoveFirstHandoverIsBuiltFromTheReadThatPassed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nth        int
		replace    bool
		sent, left int
	}{
		{name: "nothing changes", nth: 0, sent: 1},
		{name: "the first read fails", nth: 1, left: 1},
		{name: "a second read would fail", nth: 2, sent: 1},
		{name: "replaced before the first read", nth: 1, replace: true},
		{name: "replaced before a second read", nth: 2, replace: true, sent: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st, sent, id := restoredHandover(t, 0)
			row := waitingNotices(t, st)[0]
			operation := mustIncident(t, st, id).RemoveFirst.Operation
			reads := &readingStore{Store: st, nth: tc.nth}
			if tc.replace {
				reads.onRead = func() { laterAttempt(t, st, id) }
			}
			r.store = reads
			r.sweepPendingNotices(t.Context())
			if left := waitingNotices(t, st); len(sent.events) != tc.sent || len(left) != tc.left {
				t.Fatalf("sent %+v with %d waiting, want %d and %d", sent.events, len(left), tc.sent, tc.left)
			}
			for _, ev := range sent.events {
				if r := ev.Incident.RemoveFirst; ev.Message != row.Message || r == nil || r.Operation != operation || ev.Incident.State != types.StateExpired {
					t.Fatalf("sent %q in state %s about %+v, want the text of operation %s", ev.Message, ev.Incident.State, r, operation)
				}
			}
		})
	}
}

// A hand-over older than the window is dropped, never sent, also by the pass
// that follows an accepted notice.
func TestExpiredRemoveFirstHandoverIsNotSentOnEitherPath(t *testing.T) {
	const window = 100 * 24 * time.Hour
	sweep := func(r *Controller, _ *sqlite.Store, _ string) { r.sweepPendingNotices(t.Context()) }
	next := func(r *Controller, st *sqlite.Store, id string) { r.sendIncidentNotices(t.Context(), st, id) }
	for _, tc := range []struct {
		name string
		run  func(*Controller, *sqlite.Store, string)
		age  time.Duration
		want string
	}{
		{"sweep, old", sweep, window + time.Hour, types.RemoveFirstNoticeExpired},
		{"sweep, fresh", sweep, window - time.Hour, types.SuccessorNoticeSent},
		{"next notice, old", next, window + time.Hour, types.RemoveFirstNoticeExpired},
		{"next notice, fresh", next, window - time.Hour, types.SuccessorNoticeSent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, st, sent, id := restoredHandover(t, tc.age)
			r.ConfigureStoreRetention(window, 0)
			tc.run(r, st, id)
			if want := tc.want == types.SuccessorNoticeSent; want != (len(sent.events) == 1) || len(sent.events) > 1 {
				t.Fatalf("sent %+v", sent.events)
			}
			if left := waitingNotices(t, st); len(left) != 0 {
				t.Fatalf("still waiting: %+v", left)
			}
			noticeIs(t, st, id, tc.want)
		})
	}
}

// acceptingNotifier runs onAccept each time it accepts a notice.
type acceptingNotifier struct {
	recordingNotifier
	onAccept func()
}

func (n *acceptingNotifier) Notify(ctx context.Context, ev notify.NotifyEvent) error {
	n.onAccept()
	return n.recordingNotifier.Notify(ctx, ev)
}

// A hand-over that gets too old while the incident's earlier notice is being
// sent does not follow it.
func TestRemoveFirstHandoverThatExpiresWhileItWaitsItsTurnIsNotSent(t *testing.T) {
	const age = 200 * 24 * time.Hour
	for _, expires := range []bool{false, true} {
		t.Run(fmt.Sprintf("expires=%t", expires), func(t *testing.T) {
			r, st, _, id := restoredHandover(t, age)
			row := waitingNotices(t, st)[0]
			if err := st.DeletePendingNotice(t.Context(), row.ID); err != nil {
				t.Fatal(err)
			}
			otherNotice(t, st, id, "earlier", age)
			if _, err := st.AddPendingNotice(t.Context(), row); err != nil {
				t.Fatal(err)
			}
			r.ConfigureStoreRetention(2*age, 0)
			sent := &acceptingNotifier{onAccept: func() {
				if expires {
					r.ConfigureStoreRetention(age/2, 0)
				}
			}}
			r.notifier = sent
			r.sweepPendingNotices(t.Context())
			want, state := []notify.EventKind{notify.EventNeedsHuman, notify.EventRemoveFirstHandover}, types.SuccessorNoticeSent
			if expires {
				want, state = want[:1], types.RemoveFirstNoticeExpired
			}
			if got := sent.kinds(); !slices.Equal(got, want) || len(waitingNotices(t, st)) != 0 {
				t.Fatalf("sent %v with %d waiting, want %v", got, len(waitingNotices(t, st)), want)
			}
			noticeIs(t, st, id, state)
		})
	}
}

// While an old or settled hand-over cannot be recorded or deleted, nothing of
// its incident is sent, on either path; the incident's next notice goes out
// once the hand-over is gone, and other incidents do not wait.
func TestRemoveFirstHandoverThatCannotBeDroppedKeepsLaterNoticesWaiting(t *testing.T) {
	const window = 100 * 24 * time.Hour
	stores := map[string]func(*sqlite.Store) store.Store{
		"record": func(st *sqlite.Store) store.Store { return noticeStateRefusingStore{st} },
		"delete": func(st *sqlite.Store) store.Store { return noticeKeepingStore{st} },
	}
	for name, failing := range stores {
		for _, settled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, settled=%t", name, settled), func(t *testing.T) {
				age, want := window+time.Hour, types.RemoveFirstNoticeExpired
				if settled {
					age, want = 0, types.SuccessorNoticeDropped
				}
				r, st, sent, id := restoredHandover(t, age)
				r.ConfigureStoreRetention(window, 0)
				if settled {
					inc := mustIncident(t, st, id)
					inc.RemoveFirst.Outcome = types.RemoveFirstRestored
					if err := st.UpdateIncident(t.Context(), inc); err != nil {
						t.Fatal(err)
					}
				}
				otherNotice(t, st, id, "later", 0)
				openedWaiting(t, st, "other")
				r.store = failing(st)
				ps := r.store.(store.PendingNoticeStore)
				r.sendIncidentNotices(t.Context(), ps, id)
				r.sweepPendingNotices(t.Context())
				if len(sent.events) != 1 || sent.events[0].Incident.ID != "other" {
					t.Fatalf("sent %+v, want only the other incident's notice", sent.events)
				}
				r.store = st
				r.sweepPendingNotices(t.Context())
				if len(sent.events) != 2 || sent.events[1].Message != "later" {
					t.Fatalf("sent %+v, want then only the later notice", sent.events)
				}
				noticeIs(t, st, id, want)
			})
		}
	}
}

// A settled hand-over is not dropped before its turn: while an earlier notice
// of its incident waits, its row and its record stay as they are.
func TestSettledRemoveFirstHandoverWaitsForItsTurn(t *testing.T) {
	r, st, _, id := restoredHandover(t, 0)
	row := waitingNotices(t, st)[0]
	if err := st.DeletePendingNotice(t.Context(), row.ID); err != nil {
		t.Fatal(err)
	}
	otherNotice(t, st, id, "earlier", 0)
	if _, err := st.AddPendingNotice(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	inc := mustIncident(t, st, id)
	inc.RemoveFirst.Outcome = types.RemoveFirstRestored
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	channel := &noticeChannel{refusing: true}
	r.notifier = channel
	r.sendIncidentNotices(t.Context(), st, id)
	makeDue(r)
	r.sweepPendingNotices(t.Context())
	if left := waitingNotices(t, st); channel.count() != 2 || len(left) != 2 {
		t.Fatalf("%d sends with %d waiting, want the earlier notice sent twice and both waiting", channel.count(), len(left))
	}
	noticeIs(t, st, id, types.SuccessorNoticePending)

	channel.mu.Lock()
	channel.refusing = false
	channel.mu.Unlock()
	makeDue(r)
	r.sweepPendingNotices(t.Context())
	if got, left := channel.got(), waitingNotices(t, st); len(got) != 1 || !strings.HasPrefix(got[0], string(notify.EventNeedsHuman)) || len(left) != 0 {
		t.Fatalf("channel got %q with %d waiting, want only the earlier notice", got, len(left))
	}
	noticeIs(t, st, id, types.SuccessorNoticeDropped)
}

// An old hand-over whose incident is no longer stored is dropped too: there is
// no record left to say so in.
func TestExpiredRemoveFirstHandoverOfADeletedIncidentIsDropped(t *testing.T) {
	const window = 100 * 24 * time.Hour
	st := noticeStore(t)
	channel := &noticeChannel{}
	r := noticeController(st, channel, nil)
	r.ConfigureStoreRetention(window, 0)
	if _, err := st.AddPendingNotice(t.Context(), &store.PendingNotice{
		Kind: string(notify.EventRemoveFirstHandover), IncidentID: "gone", Node: "node-a", State: types.StateResolved,
		DedupKey: "gone/handover", Message: "left for an operator", CreatedAt: time.Now().Add(-window - time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	r.sweepPendingNotices(t.Context())
	if left := waitingNotices(t, st); len(left) != 0 || channel.count() != 0 {
		t.Fatalf("%d waiting after %d sends, want it dropped unsent", len(left), channel.count())
	}
}

// An old notice of any kind that cannot be deleted keeps the incident's later
// notices waiting too, on either path.
func TestOldIncidentNoticeThatCannotBeDeletedKeepsLaterNoticesWaiting(t *testing.T) {
	const window = 100 * 24 * time.Hour
	r, st, sent, id := restoredHandover(t, 0)
	r.ConfigureStoreRetention(window, 0)
	if err := st.DeletePendingNotice(t.Context(), waitingNotices(t, st)[0].ID); err != nil {
		t.Fatal(err)
	}
	otherNotice(t, st, id, "old", window+time.Hour)
	otherNotice(t, st, id, "later", 0)
	r.store = noticeKeepingStore{st}
	r.sendIncidentNotices(t.Context(), noticeKeepingStore{st}, id)
	r.sweepPendingNotices(t.Context())
	if len(sent.events) != 0 || len(waitingNotices(t, st)) != 2 {
		t.Fatalf("sent %+v, want both to wait", sent.events)
	}
	r.store = st
	r.sweepPendingNotices(t.Context())
	if len(sent.events) != 1 || sent.events[0].Message != "later" || len(waitingNotices(t, st)) != 0 {
		t.Fatalf("sent %+v, want only the later notice", sent.events)
	}
}

// A hand-over recorded as expired is not sent when its row outlived that
// record and the window has been made longer since.
func TestRemoveFirstHandoverRecordedAsExpiredStaysExpired(t *testing.T) {
	const window = 100 * 24 * time.Hour
	r, st, sent, id := restoredHandover(t, window+time.Hour)
	r.ConfigureStoreRetention(window, 0)
	r.store = noticeKeepingStore{st}
	r.sweepPendingNotices(t.Context())
	noticeIs(t, st, id, types.RemoveFirstNoticeExpired)
	r.store = st
	r.ConfigureStoreRetention(2*window, 0)
	r.sweepPendingNotices(t.Context())
	if left := waitingNotices(t, st); len(sent.events) != 0 || len(left) != 0 {
		t.Fatalf("sent %+v with %d waiting, want it gone unsent", sent.events, len(left))
	}
	noticeIs(t, st, id, types.RemoveFirstNoticeExpired)
}

// A copy of the notice that still waits in a channel's queue is held against
// the record as it is when the channel sends, whether or not another channel
// took the notice before.
func TestQueuedRemoveFirstHandoverIsHeldAgainstItsRecord(t *testing.T) {
	const window = 100 * 24 * time.Hour
	settle := func(t *testing.T, r *Controller, _ *sqlite.Store, id string) {
		if _, _, err := r.ResolveSettledCloudOperation(t.Context(), id, "alice", "machine checked", 0, "settle"); err != nil {
			t.Fatal(err)
		}
	}
	later := func(t *testing.T, _ *Controller, st *sqlite.Store, id string) { laterAttempt(t, st, id) }
	handedOver := func(t *testing.T, r *Controller, st *sqlite.Store, id string) {
		laterAttempt(t, st, id)
		r.sweepRemoveFirst(t.Context())
	}
	expire := func(t *testing.T, r *Controller, st *sqlite.Store, id string) {
		r.ConfigureStoreRetention(window, 0)
		p := waitingNotices(t, st)[0]
		if err := st.DeletePendingNotice(t.Context(), p.ID); err != nil {
			t.Fatal(err)
		}
		p.CreatedAt = time.Now().Add(-window - time.Hour)
		if _, err := st.AddPendingNotice(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		r.sweepPendingNotices(t.Context())
		noticeIs(t, st, id, types.RemoveFirstNoticeExpired)
	}
	for name, tc := range map[string]struct {
		taken bool // another channel took the notice first
		since func(t *testing.T, r *Controller, st *sqlite.Store, id string)
		sends int
		state string // how the notice stands after the next sweep, if the record is still its own
	}{
		"nothing since":                                 {false, nil, 1, types.SuccessorNoticeSent},
		"nothing since, another channel took it":        {true, nil, 1, types.SuccessorNoticeSent},
		"settled since":                                 {false, settle, 0, types.SuccessorNoticeDropped},
		"settled since another channel took it":         {true, settle, 0, types.SuccessorNoticeSent},
		"a later attempt since":                         {false, later, 0, ""},
		"a later attempt since another channel took it": {true, later, 0, ""},
		"a later attempt handed over too":               {true, handedOver, 1, ""}, // its own
		"expired since":                                 {false, expire, 0, types.RemoveFirstNoticeExpired},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _, id := endedRemoval(t)
			fast, slow := &recordingNotifier{}, &recordingNotifier{}
			first, second := notify.NewAsync(fast, r.log), notify.NewAsync(slow, r.log)
			first.Channel, second.Channel = "slack", "webhook"
			r.notifier = notify.Multi{first, second}
			r.sweepRemoveFirst(t.Context())
			if tc.taken {
				drainQueue(t, first, fast)
				noticeIs(t, st, id, types.SuccessorNoticeSent)
			}
			if tc.since != nil {
				tc.since(t, r, st, id)
			}
			drainQueue(t, second, slow)
			sent := 0
			for _, kind := range slow.kinds() {
				if kind == notify.EventRemoveFirstHandover {
					sent++
				}
			}
			if sent != tc.sends {
				t.Fatalf("the slow channel sent %d hand-overs, want %d%s", sent, tc.sends, dump(trail(t, st, id)))
			}
			r.sweepPendingNotices(t.Context())
			for _, left := range waitingNotices(t, st) {
				if left.Kind == string(notify.EventRemoveFirstHandover) {
					t.Fatalf("the notice still waits: %+v", left)
				}
			}
			if tc.state != "" {
				noticeIs(t, st, id, tc.state)
			}
		})
	}
}

// A store that keeps no notices sends the hand-over once, and a channel's queue
// holds that copy against the record as well.
func TestQueuedRemoveFirstHandoverThatIsNotStoredIsHeldAgainstItsRecord(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled=%t", settled), func(t *testing.T) {
			r, st, _, id := endedRemoval(t)
			slow := &recordingNotifier{}
			queue := notify.NewAsync(slow, r.log)
			r.notifier = notify.Multi{queue}
			r.store = noticelessStore{st}
			r.sweepRemoveFirst(t.Context())
			if got := mustIncident(t, st, id); got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator {
				t.Fatalf("record %+v, want it left for an operator", got.RemoveFirst)
			}
			want := []notify.EventKind{notify.EventRemoveFirstHandover}
			if settled {
				want = nil
				if _, _, err := r.ResolveSettledCloudOperation(t.Context(), id, "alice", "machine checked", 0, "settle"); err != nil {
					t.Fatal(err)
				}
			}
			drainQueue(t, queue, slow)
			var got []notify.EventKind
			for _, kind := range slow.kinds() {
				if kind == notify.EventRemoveFirstHandover {
					got = append(got, kind)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the channel sent %v, want %v", got, want)
			}
		})
	}
}

// An incident that cannot be read says nothing about its notice, so the queue
// asks again; one that is no longer stored has nothing left to settle.
func TestQueuedRemoveFirstHandoverOfAnIncidentThatIsNotRead(t *testing.T) {
	r, st, _, id := endedRemoval(t)
	r.sweepRemoveFirst(t.Context())
	key := removeFirstNoticeKey(mustIncident(t, st, id))
	if dropped, err := r.handoverNoticeDropped(t.Context(), id, key); dropped || err != nil {
		t.Fatalf("dropped %t, %v, want it sent", dropped, err)
	}
	if dropped, err := r.handoverNoticeDropped(t.Context(), "gone", key); !dropped || err != nil {
		t.Fatalf("deleted incident: dropped %t, %v, want it dropped", dropped, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if dropped, err := r.handoverNoticeDropped(t.Context(), id, key); dropped || err == nil {
		t.Fatalf("unreadable incident: dropped %t, %v, want an error", dropped, err)
	}
}

// Change the provider answer during the reads that prepare the hand-over.
// Only the answer after both reads may end the record.
type handoverReads struct {
	*growPlatform
	audit func()
}

func (p handoverReads) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.audit()
	return nil, errors.New("node unavailable")
}

func TestRemoveFirstHandoverReadsAfterPreparation(t *testing.T) {
	for _, name := range []string{"grow", "delete", "ended", "settlement"} {
		t.Run(name, func(t *testing.T) {
			p := &growPlatform{plannedPlatform: newPlannedPlatform(),
				reads:       []removefirst.GrowObservation{{State: removefirst.GrowChanged}},
				deleteState: removefirst.Unknown, settle: removefirst.SettleResult{Confirmed: true}}
			c, st, id := growing(t, p, 2*removeFirstDeadline)
			ctx := t.Context()
			want, settles := types.RemoveFirstNotStarted, 0
			if name != "grow" {
				inc := mustIncident(t, st, id)
				if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, testGrow.Pool, testGrow.Machine, ""); err != nil {
					t.Fatal(err)
				}
				want, settles = types.RemoveFirstDeleteConfirmed, 1
				if name == "ended" {
					endedAs(t, st, id, types.StateExpired, 2*removeFirstDeadline)
				} else {
					endedAs(t, st, id, inc.State, 2*removeFirstDeadline)
				}
				if name == "settlement" {
					p.deleteState = removefirst.Deleted
					p.settleErr = removefirst.ErrTargetChanged
				}
			}
			audits, trails := 0, 0
			change := func() {
				if name == "ended" && trails < 2 || name != "ended" && (audits == 0 || trails == 0) {
					return
				}
				p.reads[0] = removefirst.GrowObservation{State: removefirst.GrowNotApplied, Size: testGrow.Before}
				p.deleteState = removefirst.Deleted
				p.settleErr = nil
			}
			c.platform = handoverReads{p, func() { audits++; change() }}
			c.store = resizeTrail{st, func(string) { trails++; change() }}
			c.sweepRemoveFirst(ctx)
			got := mustIncident(t, st, id)
			if got.RemoveFirst.Outcome != want || got.State == types.StateNeedsHuman || p.settles != settles || audits+trails != 2 {
				t.Fatalf("outcome=%q state=%s settlements=%d audit=%d trail=%d", got.RemoveFirst.Outcome, got.State, p.settles, audits, trails)
			}
		})
	}
}

func TestHeldResizeReadsAfterAudit(t *testing.T) {
	for _, paused := range []bool{true, false} {
		p, c, st, id := resizeNext(t)
		endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
		if paused {
			c.gate.Pause()
		} else {
			p.needsOperator = true
		}
		reads := 0
		c.platform = resizeReads{p, func(at string) {
			if at == "audit" {
				reads++
				p.set(func(p *plannedPlatform) { p.size = p.before })
			}
		}}
		c.sweepRemoveFirst(t.Context())
		got := mustIncident(t, st, id)
		if reads != 1 || got.RemoveFirst.Outcome != types.RemoveFirstRestored {
			t.Errorf("paused=%t reads=%d outcome=%q", paused, reads, got.RemoveFirst.Outcome)
		}
	}
}
