// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// passRetryBudget is how long failed tries and parks with previews may take
// together, beside passCheckBudget. A try that has begun is finished, and when
// the time is used up the one that waits longest is still made.
const passRetryBudget = 2 * time.Second

// retrySoonFor is how long a call of retrySoon is made again on the next pass
// after it failed, from its first try on. A provider can announce an
// interruption two minutes ahead or less, and a wait of checkTurnAge would
// leave no time for the checkpoint warning.
const retrySoonFor = 2 * time.Minute

// errRetryLater is why an incident stays where it is without a new try: the
// last one failed less than checkTurnAge ago, or the pass has no time left for
// failed tries. Whoever returns it has asked and written nothing.
var errRetryLater = owntext.Errorf("the last try failed; the next one is made later")

// errNotSettled is why a look at a replacement is made again although nothing
// failed: the provider is not done with it, or its delete may not be sent yet.
// It is handed to done like a failure, so that the next look is a try like the
// others.
var errNotSettled = owntext.Errorf("the replacement is not settled yet; it is looked at again later")

// retryPlace is a call of the reconcile pass that is made again after it
// failed, or after it found a replacement not settled.
type retryPlace string

const (
	retryUnsavedHandover  retryPlace = "unsaved-handover"
	retryAbandoned        retryPlace = "abandoned-successor"
	retryKept             retryPlace = "kept-successor"
	retryRecordedDelete   retryPlace = "recorded-delete"
	retryOverdueInterrupt retryPlace = "overdue-interruption"
	retryCordonedNodes    retryPlace = "cordoned-nodes"
	retryWorkers          retryPlace = "training-workers"
	retryPendingList      retryPlace = "pending-list"
	retryPendingRow       retryPlace = "pending-row"
	retryOperationList    retryPlace = "operation-list"
	retryOperationNotice  retryPlace = "operation-notice"
	retryImpactPreview    retryPlace = "impact-preview"
	retryConditions       retryPlace = "node-conditions"
	retryNodeRecreated    retryPlace = "node-recreated"
	retryVerifyEvidence   retryPlace = "verify-evidence"
	retryInterruptionEnd  retryPlace = "interruption-end"
	retryWarningOutcome   retryPlace = "warning-outcome"
	retryHoldRelease      retryPlace = "hold-release"
	retryHoldUnknown      retryPlace = "hold-unknown"
	retryHoldMark         retryPlace = "hold-mark"
	retryHoldsDropped     retryPlace = "holds-dropped"
	retryUnknownCleared   retryPlace = "unknown-holds-cleared"
	retryTaintRecords     retryPlace = "taint-records-cleared"
	retryTaintRemoval     retryPlace = "taint-removal"
	retryTaintPlacing     retryPlace = "taint-placing"
	retryTaintUnknown     retryPlace = "taint-unknown"
	retryTaintOwners      retryPlace = "taint-owners"
	retryAgentDataMark    retryPlace = "agent-data-mark"
	retryJournalLabel     retryPlace = "journal-label"
	retryStampClear       retryPlace = "stamp-clear"
	retryGoneNode         retryPlace = "gone-node"
	retryAgentDownEnd     retryPlace = "agent-down-end"
	retryRecreatedAgent   retryPlace = "recreated-agent-node"
	retryRepairIdentity   retryPlace = "repair-identity"
	retryStackRestore     retryPlace = "stack-restore"
	retryTakeNotice       retryPlace = "take-notice"
	retryResponseEnded    retryPlace = "response-ended"
	retryResetPreflight   retryPlace = "reset-preflight"
)

// retryKey is one incident's call; an empty incident is for a call that is the
// same for all of them. A janitor's call that is for a node has the node there.
type retryKey struct {
	incident string
	place    retryPlace
}

// holdRetry is the key of a call for one owner's hold on a node.
func holdRetry(node, owner string, place retryPlace) retryKey {
	return retryKey{node + "/" + owner, place}
}

func (k retryKey) before(other retryKey) bool {
	if k.incident != other.incident {
		return k.incident < other.incident
	}
	return k.place < other.place
}

// passRetries is the part of checkTurns that spaces the tries of calls that
// failed. An entry says only that the call is not made again yet: a place that
// has to wait does what it did after the failure, and never takes the entry
// for an answer.
type passRetries struct {
	entries map[retryKey]*retryEntry
	answers map[retryKey]*unsavedAnswer
	// failed includes time spent parking rounds with an impact preview.
	failed time.Duration
	// starter is the entry that waits longest when the pass begins: its try is
	// made even when the time is used up.
	starter retryKey
	// urgent is the notice of a repeated retrySoon call that has the least time
	// left when the pass begins: what it waits for is tried once even when the
	// time is used up.
	urgent string
	// walked is whether the pass came to every incident.
	walked bool
	// missed is whether the pass left some calls out without asking for each.
	missed bool
}

type retryEntry struct {
	due   time.Time // when the call may be tried again
	last  time.Time // when the last try began; zero before the first
	asked bool      // in this pass
	// first is when the first try of a retrySoon call began; zero for others.
	first  time.Time
	notice soonNotice
	err    error // of the last try; nil before the first
}

// soonNotice is the announced interruption that a call of retrySoon is for.
type soonNotice struct {
	key      string
	deadline time.Time
	// assumed is how long after the first try a notice without a deadline is
	// taken to end.
	assumed time.Duration
}

func (n soonNotice) due(first time.Time) time.Time {
	if !n.deadline.IsZero() {
		return n.deadline
	}
	return first.Add(n.assumed)
}

// unsavedAnswer is what a live read answered while the write it was read for
// did not go through. what is that write.
type unsavedAnswer struct {
	at    time.Time
	what  string
	value any
	asked bool
}

func (r *passRetries) begin(now time.Time) {
	r.failed, r.starter, r.urgent, r.walked, r.missed = 0, retryKey{}, "", false, false
	var first *retryEntry
	var least time.Time
	for key, e := range r.entries {
		e.asked = false
		// The notice cannot be tried until its list succeeds. Reserving
		// the turn for the row could leave the list waiting forever.
		if key.place == retryPendingRow && r.entries[retryKey{place: retryPendingList}] != nil ||
			key.place == retryOperationNotice && r.entries[retryKey{place: retryOperationList}] != nil {
			continue
		}
		if e.due.After(now) {
			continue
		}
		if first == nil || e.due.Before(first.due) || (e.due.Equal(first.due) && key.before(r.starter)) {
			first, r.starter = e, key
		}
		if e.first.IsZero() || now.Sub(e.first) > retrySoonFor {
			continue
		}
		due := e.notice.due(e.first)
		if due.After(now) && (r.urgent == "" || due.Before(least) || (due.Equal(least) && e.notice.key < r.urgent)) {
			r.urgent, least = e.notice.key, due
		}
	}
	for _, a := range r.answers {
		a.asked = false
	}
}

// end forgets the calls that a complete pass had no use for: their incident
// moved on. A pass that left some out cannot tell those, so it forgets only the
// ones that could be made again by now.
func (r *passRetries) end(now time.Time) {
	if !r.walked {
		return
	}
	for key, e := range r.entries {
		if !e.asked && (!r.missed || !e.due.After(now)) {
			delete(r.entries, key)
		}
	}
	for key, a := range r.answers {
		if !a.asked {
			delete(r.answers, key)
		}
	}
}

// walkedAll notes that the pass came to every incident.
func (t *checkTurns) walkedAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retries.walked = true
}

// passTurnsKey marks the context of a pass with the checkTurns of its loop.
type passTurnsKey struct{}

func withPassTurns(ctx context.Context, t *checkTurns) context.Context {
	return context.WithValue(ctx, passTurnsKey{}, t)
}

// retryIn is retry in the pass that ctx is of: the reconcile walk and the
// janitors run beside each other, and each spaces its own tries. Outside a pass
// the call is made.
func retryIn(ctx context.Context, key retryKey) (try bool, done func(error)) {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return true, func(error) {}
	}
	return t.retry(key)
}

// retrySoon is retryIn for a call that an announced interruption waits for. The
// first try is made at once, whatever the others of the pass took. A failed one
// is made again on the next pass for retrySoonFor, and after that as the others
// are. The failed tries share the time of the pass with the others, except the
// one for the notice with the least time left. A wait that retryIn left for the
// same key does not count: nothing waited for that try.
func retrySoon(ctx context.Context, key retryKey, notice soonNotice) (try bool, done func(error)) {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return true, func(error) {}
	}
	started := t.time()
	first := started
	t.mu.Lock()
	if e := t.retries.entries[key]; t.inPass && e != nil {
		if e.first.IsZero() {
			delete(t.retries.entries, key)
		} else {
			first = e.first
		}
	}
	t.mu.Unlock()
	try, tried := t.try(key, true, time.Time{}, notice.key)
	if !try {
		return false, nil
	}
	return true, func(err error) {
		tried(err)
		t.soon(key, notice, first, started)
	}
}

// firstTries is when the first try of each retrySoon call of place began that
// failed and is not done yet. It is no try.
func firstTries(ctx context.Context, place retryPlace) map[string]time.Time {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	began := map[string]time.Time{}
	for key, e := range t.retries.entries {
		if key.place == place && !e.first.IsZero() {
			began[key.incident] = e.first
		}
	}
	return began
}

// soon makes the call of key, whose try that began at started failed, due on
// the next pass while retrySoonFor from first is not over.
func (t *checkTurns) soon(key retryKey, notice soonNotice, first, started time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.retries.entries[key]
	if e == nil {
		return
	}
	e.first, e.notice = first, notice
	if started.Sub(first) < retrySoonFor {
		e.due = started
	}
}

// retryDue is whether the pass that ctx is of may make the call of key as far as
// its last failure goes. It is asked before work that only the call has a use
// for, and is no try: the call itself still asks retryIn.
func retryDue(ctx context.Context, key retryKey) bool {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.retries.entries[key]
	if !t.inPass || e == nil {
		return true
	}
	e.asked = true
	return !e.due.After(t.clock())
}

// lastFailure is what the last try of key ended with, nil when none failed. It
// is no try.
func lastFailure(ctx context.Context, key retryKey) error {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e := t.retries.entries[key]; e != nil {
		return e.err
	}
	return nil
}

// retryNodes makes a call that changes several nodes, with a wait for each node
// whose change failed: the call leaves such a node out until its wait is over,
// and changes the others. waiting gets each node left out. A failure before the
// first node has a wait of its own, and made is false while that one runs.
func retryNodes(ctx context.Context, place retryPlace, waiting func(node string), call func(context.Context) ([]string, error)) (changed []string, made bool, err error) {
	try, done := retryIn(ctx, retryKey{place: place})
	if !try {
		// No node is asked about, so their waits have to outlast the pass.
		passMissed(ctx)
		return nil, false, nil
	}
	nodeFailed := false
	changed, err = call(platform.WithNodeTurns(ctx, func(node string) (bool, func(error)) {
		try, done := retryIn(ctx, retryKey{node, place})
		if !try {
			waiting(node)
			return false, nil
		}
		return true, func(err error) {
			nodeFailed = nodeFailed || err != nil
			done(err)
		}
	}))
	if nodeFailed {
		done(nil)
	} else {
		done(err)
	}
	if stoppedEarly(err) {
		passMissed(ctx)
	}
	return changed, true, err
}

// stoppedEarly is whether err, of a call that changes several nodes, can mean
// that the call did not come to all of them: it goes on only past a refusal
// that names its node.
func stoppedEarly(err error) bool {
	for _, err := range joinedErrors(err) {
		if r, ok := err.(platform.NodeChangeRefused); !ok || r.Node == "" {
			return true
		}
	}
	return false
}

// passMissed notes that the pass ctx is of left some calls out without asking
// for each: it could not read what they are for, or the call they are part of
// waits.
func passMissed(ctx context.Context) {
	t, _ := ctx.Value(passTurnsKey{}).(*checkTurns)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retries.missed = true
}

// retry is whether the pass makes the call of key now. The caller hands the
// outcome to done. The first try is made at once unless earlier failures used
// up the time of the pass; after a failure the next follows in checkTurnAge at
// the earliest.
func (t *checkTurns) retry(key retryKey) (try bool, done func(error)) {
	return t.try(key, false, time.Time{}, "")
}

// retryBy is retry for a call whose outcome counts differently after deadline:
// the first try after it is made at once, whatever the last one left open and
// however long the others of the pass took. A zero deadline is none.
func (t *checkTurns) retryBy(key retryKey, deadline time.Time) (try bool, done func(error)) {
	return t.try(key, false, deadline, "")
}

// repeat is retry for a call whose first try does not wait for the time of the
// pass: only a call that failed before does.
func (t *checkTurns) repeat(key retryKey) (try bool, done func(error)) {
	return t.try(key, true, time.Time{}, "")
}

func (t *checkTurns) try(key retryKey, firstAtOnce bool, deadline time.Time, notice string) (bool, func(error)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return true, func(error) {}
	}
	r, now := &t.retries, t.clock()
	e := r.entries[key]
	overdue := !deadline.IsZero() && now.After(deadline) && (e == nil || !e.last.After(deadline))
	urgent := notice != "" && notice == r.urgent && (e == nil || !e.asked)
	if e != nil {
		e.asked = true
		if e.due.After(now) && !overdue {
			return false, nil
		}
	}
	first := r.starter == key
	// Do not let a newly arrived park jump ahead of the reserved preview,
	// even when the walk comes to the new one first.
	waitForPreview := key.place == retryImpactPreview && r.starter.place == retryImpactPreview
	if !first && !urgent && !overdue && (e != nil || !firstAtOnce) && (r.failed >= passRetryBudget || waitForPreview) {
		if e == nil {
			r.put(key, now, time.Time{})
		}
		return false, nil
	}
	if first {
		r.starter = retryKey{}
	}
	return true, func(err error) { t.tried(key, now, err) }
}

func (r *passRetries) put(key retryKey, due, last time.Time) {
	if r.entries == nil {
		r.entries = map[retryKey]*retryEntry{}
	}
	r.entries[key] = &retryEntry{due: due, last: last, asked: true}
}

// tried ends the try of key that began at started. A write that another writer
// was ahead of is no failure: the next pass works from the new row.
func (t *checkTurns) tried(key retryKey, started time.Time, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// A park pays for the whole round start even on success. It never
	// leaves a failed-call delay for a later round.
	if key.place == retryImpactPreview {
		t.retries.failed += t.clock().Sub(started)
	}
	if err == nil || errors.Is(err, store.ErrConflict) || key.place == retryImpactPreview {
		delete(t.retries.entries, key)
		return
	}
	t.retries.failed += t.clock().Sub(started)
	t.retries.put(key, started.Add(checkTurnAge), started)
	t.retries.entries[key].err = err
}

// unsaved is what was read less than checkTurnAge ago for the write what of
// key, when that write did not go through.
func (t *checkTurns) unsaved(key retryKey, what string) (any, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.retries.answers[key]
	if !t.inPass || a == nil || a.what != what || t.clock().Sub(a.at) >= checkTurnAge {
		return nil, false
	}
	a.asked = true
	return a.value, true
}

// keepUnsaved keeps value, read at at, for the next try of the write.
func (t *checkTurns) keepUnsaved(key retryKey, what string, at time.Time, value any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return
	}
	if t.retries.answers == nil {
		t.retries.answers = map[retryKey]*unsavedAnswer{}
	}
	t.retries.answers[key] = &unsavedAnswer{at: at, what: what, value: value, asked: true}
}

func (t *checkTurns) forgetUnsaved(key retryKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.retries.answers, key)
}

func (t *checkTurns) time() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.clock()
}

// passWalkKey marks the context of the reconcile walk: a person's request can
// change an incident while a pass runs, and has nothing to repeat.
type passWalkKey struct{}

// passObservation is the observation of a node that a pass made for one change
// of an incident, and when. at is zero for one that an earlier pass made.
type passObservation struct {
	key  retryKey
	what string
	at   time.Time
}

type passObservationKey struct{}

// changeNodeContext is ctx with the observation of the node for the audit row
// of one change of a pass: the one kept from a pass in which the same change
// did not go through, or a new one. ctx is returned as it is when it has one
// already, and outside the walk; the transitions of a running step are its own,
// and do not repeat with the passes.
func (c *Controller) changeNodeContext(ctx context.Context, inc *types.Incident, from types.IncidentState, change string) context.Context {
	node := inc.Target.Node
	if ctx.Value(nodeAuditKey{node}) != nil || ctx.Value(passWalkKey{}) == nil || c.isInFlight(inc.ID) {
		return ctx
	}
	o := passObservation{key: retryKey{inc.ID, retryConditions}, what: string(from) + "/" + change + "/" + node}
	if value, ok := c.turns.unsaved(o.key, o.what); ok {
		ctx = context.WithValue(ctx, nodeAuditKey{node}, value)
	} else {
		o.at = c.turns.time()
		ctx = c.withDecisionNodeContext(ctx, node)
	}
	return context.WithValue(ctx, passObservationKey{}, o)
}

// transitionNodeContext is changeNodeContext for one transition. The caller
// hands the outcome of the write to saved. When the write fails, or the change
// waits for the repair step of another incident, the next tries of the same
// change record the same observation, with the time it was made, for up to
// checkTurnAge. Nothing is decided from it.
func (c *Controller) transitionNodeContext(ctx context.Context, inc *types.Incident, from, to types.IncidentState, action string) (observed context.Context, saved func(error)) {
	observed = c.changeNodeContext(ctx, inc, from, string(to)+"/"+action)
	o, ok := observed.Value(passObservationKey{}).(passObservation)
	if !ok {
		return observed, func(error) {}
	}
	return observed, func(err error) {
		switch {
		case err == nil || errors.Is(err, store.ErrConflict):
			c.turns.forgetUnsaved(o.key)
		case !o.at.IsZero():
			c.turns.keepUnsaved(o.key, o.what, o.at, observed.Value(nodeAuditKey{inc.Target.Node}))
		}
	}
}
