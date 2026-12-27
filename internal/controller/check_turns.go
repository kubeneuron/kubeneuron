// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// passCheckBudget is how long the provider checks of waiting incidents
	// may take in one reconcile pass, those right before a step included. A
	// check that has begun is finished, and two are made whatever the others
	// took: the first turn of a pass, and one check right before a step.
	passCheckBudget = 2 * time.Second
	// checkTurnAge is how long the answer of a check stands. A step that
	// takes the node out of service asks again right before it starts.
	checkTurnAge = time.Minute
	// providerCheckTimeout bounds the provider calls of one check. The
	// provider clients leave some of their calls without a limit.
	providerCheckTimeout = 30 * time.Second
)

// checkTurns shares the time that one reconcile pass has for provider checks
// among the incidents that wait for one. While its state, its step and the
// configuration stay the same, an incident has a turn at most once in
// checkTurnAge, whatever the check answers, an error included; when the time
// of a pass is used up, the others keep their place for the next pass and
// the hold they have. It never admits a step: an incident without a recent
// answer is held. Outside a pass it bounds nothing.
type checkTurns struct {
	mu     sync.Mutex
	now    func() time.Time // nil is time.Now
	inPass bool
	given  int
	starts int // checks right before a step
	spent  time.Duration
	// lastJumped is whether the last turn went to one that goes before the
	// others.
	lastJumped bool
	// starter is the incident whose check right before its step this pass
	// makes even when its time is used up: it waits longest for that check.
	starter string
	asked   map[string]bool
	entries map[string]*checkTurn
	sweeps  map[string]sweepTurn
	// retries spaces the calls that failed. It has a time of its own.
	retries passRetries
}

// checkTurn is one waiting incident's last turn and its place in the queue
// for the next.
type checkTurn struct {
	key    cloudAssessmentKey
	at     time.Time // when the last turn started; zero before the first
	passed bool

	// hold is how the turn that held the step recorded it, for the passes
	// between two turns.
	hold turnHold

	queued bool
	due    time.Time
	// jump puts the incident before those that only wait for their next
	// check: jumped is the reason that has had its turn.
	jump   bool
	jumpAt time.Time
	jumped turnJump

	// startSince is since when a passed incident waits for the check right
	// before its step; zero when it does not.
	startSince time.Time
}

// turnJump is why an incident goes before the others, once: its node is
// already in remediation and it is at a new step, or a person decided its
// approval round.
type turnJump struct {
	step    string
	epoch   int
	decided bool
}

// turnHold is the part of a hold that each pass records again: its note for
// the incident's trail, and that it counts as a deferral.
type turnHold struct {
	note    *heldNote
	counted bool
}

type turnVerdict int

const (
	turnNow    turnVerdict = iota // check now
	turnPassed                    // the last check still stands and holds nothing
	turnHeld                      // the last check still stands and holds the step
	turnQueued                    // no time left in this pass
)

func (t *checkTurns) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *checkTurns) begin() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inPass, t.given, t.starts, t.spent = true, 0, 0, 0
	t.asked = map[string]bool{}
	t.starter = ""
	t.retries.begin(t.clock())
}

// waitedLonger breaks ties by incident ID for both kinds of last check.
func waitedLonger(id string, since time.Time, firstID string, firstSince time.Time) bool {
	return firstID == "" || since.Before(firstSince) || (since.Equal(firstSince) && id < firstID)
}

// chooseStarter keeps the pass's check right before a step for the incident
// that waits longest for it, among those whose last check still stands. It
// comes after the turns: they renew the checks of a pass that began more than
// checkTurnAge after the last.
func (t *checkTurns) chooseStarter() {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	var since time.Time
	for id, e := range t.entries {
		if e.startSince.IsZero() || !e.passed || now.Sub(e.at) >= checkTurnAge {
			continue
		}
		if waitedLonger(id, e.startSince, t.starter, since) {
			t.starter, since = id, e.startSince
		}
	}
}

func (t *checkTurns) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inPass = false
	// An incident that did not come to its step in the pass kept for it does
	// not keep the place from the others.
	t.leaveStartLocked(t.starter)
	t.retries.end(t.clock())
}

func (t *checkTurns) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = nil
	t.sweeps = nil
	t.retries = passRetries{}
}

// keep forgets every incident not in waiting.
func (t *checkTurns) keep(waiting map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id := range t.entries {
		if !waiting[id] {
			t.forgetLocked(id)
		}
	}
}

func (t *checkTurns) roomLocked() bool {
	return t.given == 0 || t.spent < passCheckBudget
}

func (t *checkTurns) room() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.roomLocked()
}

// forgetLocked drops id with its places.
func (t *checkTurns) forgetLocked(id string) {
	t.leaveStartLocked(id)
	delete(t.entries, id)
}

// leaveStartLocked ends id's wait for the check right before its step.
func (t *checkTurns) leaveStartLocked(id string) {
	if t.starter == id {
		t.starter = ""
	}
	if e := t.entries[id]; e != nil {
		e.startSince = time.Time{}
	}
}

// leaveStart ends id's wait for the check right before its step: the safety
// gate would not admit the step now, so nothing is asked for it.
func (t *checkTurns) leaveStart(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.leaveStartLocked(id)
}

type checkPlace struct {
	id   string
	jump bool
	at   time.Time
	plan *types.Incident // non-nil for a remove-first sweep
}

// order puts the due step checks and sweep observations in one queue.
// Those that go before the others take every second turn at most while
// others wait. The other turns go to those due longest.
func (t *checkTurns) order(places []checkPlace) []checkPlace {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	for id, e := range t.entries {
		switch {
		case e.jump:
			places = append(places, checkPlace{id: id, jump: true, at: e.jumpAt})
		case e.queued:
			places = append(places, checkPlace{id: id, at: e.due})
		case now.Sub(e.at) >= checkTurnAge:
			places = append(places, checkPlace{id: id, at: e.at.Add(checkTurnAge)})
		}
	}
	slices.SortFunc(places, func(a, b checkPlace) int {
		if a.jump != b.jump {
			if a.jump {
				return -1
			}
			return 1
		}
		if n := a.at.Compare(b.at); n != 0 {
			return n
		}
		if n := cmp.Compare(a.id, b.id); n != 0 {
			return n
		}
		// The same incident can have an open plan and a waiting step.
		if a.plan != nil && b.plan == nil {
			return -1
		}
		if b.plan != nil && a.plan == nil {
			return 1
		}
		return 0
	})
	jumps := 0
	for jumps < len(places) && places[jumps].jump {
		jumps++
	}
	first, others := places[:jumps], places[jumps:]
	ordered := make([]checkPlace, 0, len(places))
	for jump := !t.lastJumped; len(first)+len(others) > 0; jump = !jump {
		from := &others
		if len(others) == 0 || (jump && len(first) > 0) {
			from = &first
		}
		ordered = append(ordered, (*from)[0])
		*from = (*from)[1:]
	}
	return ordered
}

// ask is what incident id does at this point of the pass. first reports that
// nothing recorded yet says why a queued incident waits: this step of it was
// not checked before, or a person has just decided its round.
func (t *checkTurns) ask(id string, key cloudAssessmentKey, jump turnJump) (verdict turnVerdict, hold turnHold, first bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return turnNow, turnHold{}, false
	}
	alreadyAsked := t.asked[id]
	t.asked[id] = true
	now := t.clock()
	e := t.entries[id]
	if e == nil {
		e = &checkTurn{}
		if t.entries == nil {
			t.entries = map[string]*checkTurn{}
		}
		t.entries[id] = e
	}
	checked := !e.at.IsZero() && e.key == key
	if checked && now.Sub(e.at) < checkTurnAge {
		if e.passed {
			return turnPassed, turnHold{}, false
		}
		return turnHeld, e.hold, false
	}
	if !e.queued {
		e.queued, e.due = true, now
		if checked {
			e.due = e.at.Add(checkTurnAge)
		}
	}
	if jump != (turnJump{}) && jump != e.jumped && !e.jump {
		e.jump, e.jumpAt = true, now
	}
	// The ordinary walk can arrive more than a minute after checkDue.
	// Queue an expired answer then, without giving a second turn this pass.
	if !alreadyAsked && t.roomLocked() {
		t.given++
		t.lastJumped = e.jump
		return turnNow, turnHold{}, false
	}
	if checked && !e.passed {
		hold = e.hold
	}
	if t.starter == id {
		// Its last check stands no longer, so it does not come to its step in
		// this pass. It keeps its place, and another may use the check.
		t.starter = ""
	}
	first = e.at.IsZero() || e.key.step != key.step
	if key.state == types.StateAwaitingApproval {
		first = jump.decided && e.jump
	}
	return turnQueued, hold, first
}

// done ends the turn that id started at started.
func (t *checkTurns) done(id string, key cloudAssessmentKey, jump turnJump, started time.Time, passed bool, hold turnHold) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return
	}
	t.spent += t.clock().Sub(started)
	e := t.entries[id]
	if e == nil {
		return
	}
	if jump != (turnJump{}) {
		e.jumped = jump
	}
	if !passed || e.key != key {
		t.leaveStartLocked(id)
	}
	e.key, e.at, e.passed, e.hold = key, started, passed, hold
	e.queued, e.jump = false, false
}

// drop forgets id's turn, which began at started: the incident moved.
func (t *checkTurns) drop(id string, started time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inPass {
		t.spent += t.clock().Sub(started)
	}
	t.forgetLocked(id)
}

// settle forgets the place of an incident that a pass held for another
// reason, before it asked for a check.
func (t *checkTurns) settle(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inPass && !t.asked[id] {
		t.forgetLocked(id)
	}
}

// waiting reports whether id is queued for a check.
func (t *checkTurns) waiting(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[id]
	return e != nil && e.queued
}

// mayRecheck reports whether id's step may ask the provider again right before
// it starts. These checks share the time of the pass with the turns. When it
// is used up, one is still made in the pass, for the incident that waits
// longest for it, and the rest keep their place.
func (t *checkTurns) mayRecheck(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return true
	}
	if t.starter == id || t.spent < passCheckBudget || (t.starter == "" && t.starts == 0) {
		t.leaveStartLocked(id)
		return true
	}
	if e := t.entries[id]; e != nil && e.startSince.IsZero() {
		e.startSince = t.clock()
	}
	return false
}

// startCheck is the check right before a step.
type startCheck struct {
	turns *checkTurns
	id    string
	began time.Time
	took  time.Duration
	// refused is the hold it recorded when it refused the step.
	refused *turnHold
}

// answered ends the time of the check. A refusal is the incident's turn: the
// next is due in checkTurnAge.
func (s *startCheck) answered(refused *turnHold) {
	if s != nil {
		s.took, s.refused = s.turns.clock().Sub(s.began), refused
	}
}

// end counts the check against the pass, whether its step started or not.
func (s *startCheck) end() {
	if s == nil {
		return
	}
	t := s.turns
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.inPass {
		return
	}
	t.starts++
	t.spent += s.took
	if e := t.entries[s.id]; e != nil && s.refused != nil {
		e.at, e.passed, e.hold = s.began, false, *s.refused
		e.queued, e.jump = false, false
	}
}

// asksProvider reports whether step waits for the provider's answer before
// it is authorised.
func (c *Controller) asksProvider(ctx context.Context, inc *types.Incident, step *playbook.Step) bool {
	return c.cloudRecoveryLadder(ctx, inc.Playbook) || cloudRecoveryAction(step.Action) ||
		(inc.CloudIdentity != nil && takesNodeOutOfService(step.Action))
}

func (c *Controller) assessmentKey(ctx context.Context, inc *types.Incident, step *playbook.Step) cloudAssessmentKey {
	key := cloudAssessmentKey{state: inc.State, step: stepContentHash(inc.Playbook, step), runtime: c.runtimeConfig(ctx)}
	if inc.CloudIdentity != nil {
		key.pin = *inc.CloudIdentity
	}
	return key
}

// checkTurnHandle is the turn an incident has now.
type checkTurnHandle struct {
	c       *Controller
	ctx     context.Context
	inc     *types.Incident
	step    *playbook.Step // the assessment, possibly for a later recycle
	at      *playbook.Step // the actual step that owns this turn
	jump    turnJump
	started time.Time
	was     types.Incident
	counted bool // the hold counts as a deferral on every pass
	over    bool
}

// finish ends the turn. It is called with passed once the check holds
// nothing, and deferred without: whatever ends the check before that holds
// the step.
func (h *checkTurnHandle) finish(passed bool) {
	if h == nil || h.over {
		return
	}
	h.over = true
	if h.inc.State != h.was.State || h.inc.StepIndex != h.was.StepIndex || h.inc.Playbook != h.was.Playbook || h.inc.Attempt != h.was.Attempt {
		h.c.turns.drop(h.inc.ID, h.started)
		return
	}
	h.c.turns.done(h.inc.ID, h.c.assessmentKey(h.ctx, h.inc, h.at), h.jump, h.started, passed,
		turnHold{note: h.c.holds.met(h.inc.ID), counted: h.counted})
}

// takeTurn is whether inc's step is checked with the provider now. A turn it
// gives starts from no earlier answer, so that every part of it is as old as
// the turn. step is the step the provider is asked about, and at the one the
// incident is at.
func (c *Controller) takeTurn(ctx context.Context, inc *types.Incident, step, at *playbook.Step) (turnVerdict, *checkTurnHandle) {
	jump := turnJump{}
	round, _ := ctx.Value(approvalRoundKey{}).(*approvalRound)
	if key := stepContentHash(inc.Playbook, at); inc.State == types.StateAwaitingApproval && round != nil && round.decision != nil {
		jump = turnJump{step: key, epoch: inc.ApprovalEpoch, decided: true}
	} else if inc.RemediationSlotHeld {
		jump = turnJump{step: key}
	}
	// A check of the rung before its cordon cannot stand in for the
	// viability probe at the recycle step itself.
	verdict, hold, first := c.turns.ask(inc.ID, c.assessmentKey(ctx, inc, at), jump)
	switch verdict {
	case turnNow:
		c.forgetChecks(inc)
		return verdict, &checkTurnHandle{c: c, ctx: ctx, inc: inc, step: step, at: at, jump: jump, started: c.turns.clock(), was: *inc}
	case turnQueued:
		if first {
			c.holds.note(inc.ID, heldNote{step: at.Name, action: at.Action, text: at.Name + waitingForFirstCheck, ifNone: true})
		}
	}
	if hold.note != nil {
		c.holds.note(inc.ID, *hold.note)
	}
	if hold.counted {
		c.deferStep(inc, at, metrics.DeferRecoveryUnavailable)
	}
	return verdict, nil
}

// waitingForFirstCheck is the hold of a step that waits for its first check
// with the cloud provider.
const waitingForFirstCheck = " held: waiting for its turn for the next check with the cloud provider; KubeNeuron has not made that check yet"

// waitingForStartCheck is the hold of a step whose check passed and that waits
// for the one right before it starts.
const waitingForStartCheck = " held: waiting for its turn for the check with the cloud provider that KubeNeuron makes right before the step"

// forgetChecks drops the answers kept for inc's attempt in a pass, whose
// turns decide how long an answer stands.
func (c *Controller) forgetChecks(inc *types.Incident) {
	c.turns.mu.Lock()
	inPass := c.turns.inPass
	c.turns.mu.Unlock()
	if !inPass {
		return
	}
	c.cloudAssessmentMu.Lock()
	delete(c.cloudAssessments, inc.ID)
	c.cloudAssessmentMu.Unlock()
	key := successorOperation(inc)
	for _, checks := range []*addFirstChecks{&c.addFirst, &c.removeFirst} {
		checks.mu.Lock()
		for k := range checks.entries {
			if k == key || (len(k) > len(key) && k[:len(key)+1] == key+"/") {
				delete(checks.entries, k)
			}
		}
		checks.mu.Unlock()
	}
	c.poolMarks.mu.Lock()
	delete(c.poolMarks.checks, key)
	c.poolMarks.mu.Unlock()
}

// checkFirst marks an advance that only has the incident's turn: it stops
// before anything the walk decides in its own order. passed reports that the
// walk still has to advance the incident.
type checkFirst struct{ passed bool }

type checkFirstKey struct{}

func checkingFirst(ctx context.Context) *checkFirst {
	mark, _ := ctx.Value(checkFirstKey{}).(*checkFirst)
	return mark
}

// stopAfterCheck reports whether this advance ends here because it only has
// the incident's turn.
func stopAfterCheck(ctx context.Context) bool {
	mark := checkingFirst(ctx)
	if mark != nil {
		mark.passed = true
	}
	return mark != nil
}

// checkDue gives the incidents whose check is due their turns, the one that
// waits longest first, until the pass has no time left for them. It returns
// the incidents it is through with: the walk advances the others, in its own
// order.
func (c *Controller) checkDue(ctx context.Context, incidents []*types.Incident, plans []checkPlace) map[string]bool {
	due := c.turns.order(plans)
	if len(due) == 0 {
		return nil
	}
	byID := make(map[string]*types.Incident, len(incidents))
	for _, inc := range incidents {
		byID[inc.ID] = inc
	}
	through := map[string]bool{}
	for _, place := range due {
		id := place.id
		if !c.turns.room() {
			break
		}
		inc := byID[id]
		if c.isInFlight(id) {
			continue
		}
		if plan := place.plan; plan != nil {
			// The active list was read after the open plans. A different
			// version leaves this observation for the next pass.
			if inc != nil && inc.Version != plan.Version {
				continue
			}
			c.turns.sweep(plan, func() {
				c.facts.startSweep(id)
				c.sweepRemoveFirstPlan(ctx, plan)
			})
			if inc != nil && (plan.State.Halted() || (plan.Version != inc.Version && !c.refreshAfterSweep(ctx, inc))) {
				through[id] = true
			}
			continue
		}
		if inc == nil || through[id] {
			continue
		}
		mark := &checkFirst{}
		c.advanceOne(context.WithValue(ctx, checkFirstKey{}, mark), inc)
		if !mark.passed {
			through[id] = true
		}
	}
	return through
}

// errProviderNoAnswer is a provider check that providerCheckTimeout ended.
var errProviderNoAnswer = owntext.Errorf("the check with the cloud provider did not finish within 30 seconds")

type checkDeadlineKey struct{}

// withCheckDeadline gives the provider calls made under ctx one limit
// together. Only those calls end at it: the writes of a hold do not.
func withCheckDeadline(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkDeadlineKey{}, time.Now().Add(providerCheckTimeout))
}

// answerInTime makes one provider call of a check within the check's limit.
// A call that the limit ends returns errProviderNoAnswer, which no caller
// takes for an answer.
func answerInTime[T any](ctx context.Context, call func(context.Context) (T, error)) (T, error) {
	deadline, ok := ctx.Value(checkDeadlineKey{}).(time.Time)
	if !ok {
		deadline = time.Now().Add(providerCheckTimeout)
	}
	limited, cancel := context.WithDeadlineCause(ctx, deadline, errProviderNoAnswer)
	defer cancel()
	out, err := call(limited)
	if !time.Now().Before(deadline) {
		var none T
		return none, errProviderNoAnswer // a late answer counts for none, whatever it says
	}
	return out, err
}

// answerErrInTime is answerInTime for a call that answers with an error only.
func answerErrInTime(ctx context.Context, call func(context.Context) error) error {
	_, err := answerInTime(ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, call(ctx) })
	return err
}
