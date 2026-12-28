// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// nodeReadAge is how old the list of the nodes, their readiness, and the
	// answer that nothing confirms an alert may be for a decision. A pass can
	// last longer than that.
	nodeReadAge = 5 * time.Second
	// changedIncidentsByID is up to how many changed incidents are read by
	// their IDs. Above it, all open ones are read in one list.
	changedIncidentsByID = 256
)

// trailFacts is what the decision of an automatic policy needs from the audit
// trail of another open incident, and what the start of a step needs from the
// trail of its own.
type trailFacts struct {
	// version is the version of the incident before its trail was read. A step
	// that starts changes it in the transaction that writes the step's rows.
	version int
	alert   alertRecord
	// recoveries are the policies that started a step of the incident, by actor.
	recoveries map[string]policyStart
	// runs says how the steps of the present attempt ran.
	runs auditrows.Runs
	// unasked says that the incident went back to its first step and no
	// approval was asked for since.
	unasked bool
	// corroborated is the answer of corroborates, once it is asked for.
	corroborated *bool
	// readAt is when the read of the trail began.
	readAt time.Time
}

// expired reports whether the facts are too old for a decision. A report of
// the agent that confirms an alert does not change the incident's version, so
// "not confirmed" holds for nodeReadAge only. The other answer stays as long as
// the facts do, for lasting ones also in later passes: at worst the circuit
// breaker counts a node too many, and holds or trips too early.
func (f trailFacts) expired() bool {
	return f.corroborated != nil && !*f.corroborated && time.Since(f.readAt) >= nodeReadAge
}

// lasting reports whether the facts are true for as long as the incident is in
// this version, also in a later pass.
func (f trailFacts) lasting() bool { return f.alert.settled() }

// passFacts keeps what the decisions of one reconcile pass read. Each
// decision looks at every open incident and at every node of the pool; without
// this, the reads of a pass grow with the square of the number of open
// incidents. Only lasting trail facts and the wait for a readiness check
// carry over to the next pass.
type passFacts struct {
	mu   sync.Mutex
	pass *passReads
	// lasting are the trail facts for the next pass.
	lasting map[string]trailFacts
	waiting map[string]time.Time
}

// passReads belongs to one pass. A read that ends after its pass is kept here
// and not in the next pass.
type passReads struct {
	mu   sync.Mutex
	byID map[string]trailFacts
	// Only the early evaluation shares this read. A match never authorizes a write.
	publication sync.Once
	digest      string
	digestErr   error
	firstList   sync.Once
	pools       map[string]string
	poolsErr    error
	// fleetMu protects the last complete list and any failure. Entries
	// are shared by version and callers must not change them.
	fleetMu     sync.Mutex
	incidents   map[string]*types.Incident
	activeErr   error
	inventoryMu sync.Mutex
	nodesErr    error
	// nodesAt and readyAt are when the reads began, zero before the first.
	nodes           []*types.Node
	nodesAt         time.Time
	ready           map[string]bool
	readyErr        error
	readyAt         time.Time
	missing         map[string]readyAnswer
	failedList      bool
	failedGets      map[string]error
	unwrittenChecks int
	// Reserve one chance for the longest wait from the preceding pass.
	reserved          string
	deferAt           time.Time
	waiting, deferred map[string]time.Time

	tooling hostToolingReads
}

func (p *passFacts) begin() { p.beginWithTurns(nil) }

func (p *passFacts) beginWithTurns(turns *checkTurns) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pass = &passReads{byID: map[string]trailFacts{}, incidents: map[string]*types.Incident{}}
	maps.Copy(p.pass.byID, p.lasting)
	p.pass.waiting = p.waiting
	p.waiting = nil
	// Even on a stopped clock, new deferrals must queue behind all
	// those from earlier passes. Resolve ties within a pass by ID.
	p.pass.deferAt = time.Now()
	for id, since := range p.pass.waiting {
		if !p.pass.deferAt.After(since) {
			p.pass.deferAt = since.Add(time.Nanosecond)
		}
		// A paced sweep may not even be due in the next pass.
		// Keep its place until it gets a turn, but reserve only when due.
		if turns != nil {
			if due, paced := turns.sweepDue(id); paced {
				p.pass.deferReadiness(id)
				if !due {
					continue
				}
			}
		}
		if waitedLonger(id, since, p.pass.reserved, p.pass.waiting[p.pass.reserved]) {
			p.pass.reserved = id
		}
	}
}

// startSweep drops the wait carried over while a repeat was not due.
// Another guard can now hold the repeat before it needs a readiness check.
// Keep the original age in waiting in case the check is deferred again.
func (p *passFacts) startSweep(id string) {
	if pass := p.current(); pass != nil {
		pass.mu.Lock()
		delete(pass.deferred, id)
		pass.mu.Unlock()
	}
}

func (p *passFacts) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pass == nil {
		return
	}
	p.pass.mu.Lock()
	defer p.pass.mu.Unlock()
	// A due sweep can miss its turn, for example if a newer version
	// appeared in the active list. Keep it waiting, but move an unused
	// reservation behind this pass's deferrals. Otherwise the same sweep
	// can take the last chance away from every other pool on every pass.
	if id := p.pass.reserved; id != "" {
		if _, kept := p.pass.deferred[id]; kept {
			p.pass.deferred[id] = p.pass.deferAt.Add(time.Nanosecond)
		}
	}
	p.waiting = maps.Clone(p.pass.deferred)
	p.lasting = map[string]trailFacts{}
	for id, facts := range p.pass.byID {
		if facts.lasting() {
			p.lasting[id] = facts
		}
	}
	p.pass = nil
}

// reset forgets what earlier passes read. The store may have been replaced
// under another leader, and a version would then not mean the same.
func (p *passFacts) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lasting = nil
	p.waiting = nil
}

// current is the running pass, or nil outside a pass.
func (p *passFacts) current() *passReads {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pass
}

func (r *passReads) get(inc *types.Incident) (trailFacts, bool) {
	if r == nil {
		return trailFacts{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	facts, ok := r.byID[inc.ID]
	return facts, ok && facts.version == inc.Version && !facts.expired()
}

// keep forgets the facts about incidents that are not in open.
func (r *passReads) keep(open []*types.Incident) {
	if r == nil {
		return
	}
	ids := make(map[string]bool, len(open))
	for _, inc := range open {
		ids[inc.ID] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.byID, func(id string, _ trailFacts) bool { return !ids[id] })
}

func (r *passReads) put(id string, facts trailFacts) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byID[id] = facts
}

// passIncidents refreshes active versions even on a repeated hold.
// Remember a failed read for this pass. The previous list cannot
// authorise a step or trip the breaker after a failed refresh.
func (c *Controller) passIncidents(ctx context.Context) ([]*types.Incident, error) {
	pass := c.facts.current()
	if pass == nil {
		return c.openIncidents(ctx)
	}
	pass.fleetMu.Lock()
	defer pass.fleetMu.Unlock()
	if pass.activeErr != nil {
		return nil, pass.activeErr
	}
	open, err := c.refreshIncidents(ctx, pass)
	pass.activeErr = err
	return open, err
}

func (c *Controller) refreshIncidents(ctx context.Context, pass *passReads) ([]*types.Incident, error) {
	versions, err := c.store.IncidentVersions(ctx, activeIncidentStates())
	if err != nil {
		return nil, err
	}
	rows := make(map[string]*types.Incident, len(versions))
	var changed []string

	for _, v := range versions {
		if inc := pass.incidents[v.ID]; inc != nil && inc.Version == v.Version {
			rows[v.ID] = inc
		} else {
			changed = append(changed, v.ID)
		}
	}

	if len(changed) > 0 {
		filter := store.IncidentFilter{States: activeIncidentStates()}
		if len(changed) <= changedIncidentsByID {
			filter.IDs = changed
		}
		read, err := c.store.ListIncidents(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, inc := range read {
			rows[inc.ID] = inc
		}
	}
	open := make([]*types.Incident, 0, len(versions))
	for _, v := range versions {
		// One that is missing was closed between the two reads.
		if inc := rows[v.ID]; inc != nil {
			open = append(open, inc)
		}
	}

	pass.incidents = rows
	return open, nil
}

// Successful inventory reads last nodeReadAge. A failed fleet read
// holds every dependent decision until the next pass.
func (c *Controller) passNodes(ctx context.Context) ([]*types.Node, error) {
	pass := c.facts.current()
	if pass == nil {
		return c.store.ListNodes(ctx)
	}
	pass.inventoryMu.Lock()
	defer pass.inventoryMu.Unlock()
	if pass.nodesErr == nil && time.Since(pass.nodesAt) >= nodeReadAge {
		pass.nodesAt = time.Now()
		pass.nodes, pass.nodesErr = c.store.ListNodes(ctx)
		if pass.nodesErr != nil {
			pass.nodes = nil
		}
	}
	return pass.nodes, pass.nodesErr
}

type readyAnswer struct {
	ready bool
	err   error
}

type nodesWithLabels interface {
	NodesReadyAndLabels(context.Context) (map[string]bool, map[string]map[string]string, error)
}

// Whichever check comes first supplies both answers. Readiness keeps
// its own short lifetime. Waiting pool checks share the first list or
// its failure for the pass, even after a readiness refresh.
func (pass *passReads) readNodeList(ctx context.Context, all nodesWithLabels) {
	pass.firstList.Do(func() {
		at := time.Now()
		ready, labels, err := all.NodesReadyAndLabels(ctx)
		pass.poolsErr = err
		pass.pools = make(map[string]string, len(labels))
		for name, values := range labels {
			pass.pools[name] = poolFromLabels(values)
		}
		if ctx.Err() == nil {
			pass.mu.Lock()
			pass.ready, pass.readyErr, pass.readyAt = ready, err, at
			pass.mu.Unlock()
		}
	})
}

// poolNodeReady is NodeReady for the decisions of a pass: one request for all
// nodes answers them for nodeReadAge, a failed one too. A node that the
// answer lacks is asked for by its name.
func (c *Controller) poolNodeReady(ctx context.Context, platform nodeReadiness, node string) (bool, error) {
	pass := c.facts.current()
	all, ok := c.platform.(nodesReadiness)
	if pass == nil || !ok {
		return platform.NodeReady(ctx, node)
	}
	if nodes, ok := c.platform.(nodesWithLabels); ok {
		pass.readNodeList(ctx, nodes)
	}
	pass.mu.Lock()
	ready, err, readAt := pass.ready, pass.readyErr, pass.readyAt
	failed := pass.failedList
	getErr := pass.failedGets[node]
	answer, found := pass.missing[node]
	pass.mu.Unlock()
	if getErr != nil {
		return false, getErr
	}
	if !failed && time.Since(readAt) >= nodeReadAge {
		found = false
		readAt = time.Now()
		ready, err = all.NodesReady(ctx)
		// A caller that was cancelled says nothing about the API server.
		if ctx.Err() == nil {
			pass.mu.Lock()
			pass.ready, pass.readyErr, pass.readyAt, pass.missing = ready, err, readAt, nil
			pass.mu.Unlock()
		}
	}
	if err != nil {
		return false, err
	}
	if answer, ok := ready[node]; ok {
		return answer, nil
	}
	if found {
		return answer.ready, answer.err
	}
	value, err := platform.NodeReady(ctx, node)
	if ctx.Err() == nil {
		pass.mu.Lock()
		if pass.readyAt.Equal(readAt) {
			if pass.missing == nil {
				pass.missing = map[string]readyAnswer{}
			}
			pass.missing[node] = readyAnswer{value, err}
		}
		pass.mu.Unlock()
	}
	return value, err
}

// trailFactsOf reads the trail of inc, once in a pass while the incident does
// not change and the facts have not expired, and not at all while lasting facts
// from an earlier pass are there. inc must come from the store after the pass
// began. A failed read is not kept.
func (c *Controller) trailFactsOf(ctx context.Context, inc *types.Incident) (trailFacts, error) {
	pass := c.facts.current()
	if facts, ok := pass.get(inc); ok {
		return facts, nil
	}
	facts, err := c.readTrailFacts(ctx, inc)
	if err != nil {
		return trailFacts{}, err
	}
	pass.put(inc.ID, facts)
	return facts, nil
}

func (c *Controller) readTrailFacts(ctx context.Context, inc *types.Incident) (trailFacts, error) {
	readAt := time.Now()
	trail, err := c.store.AuditMatches(ctx, inc.ID, policyEvidence())
	if err != nil {
		return trailFacts{}, err
	}
	return trailFacts{version: inc.Version, readAt: readAt, alert: readAlertRecord(trail), recoveries: policyStarts(trail),
		runs: attemptRuns(trail), unasked: startedAgainUnasked(trail)}, nil
}

// alertRecordOf is what the trail of inc says now about the check of its
// alert. A row that settles the check need not change the incident's version,
// so only a settled record comes from the pass or is kept for it. As for
// trailFactsOf, inc must come from the store after the pass began: a version
// that a rolled-back write left in memory must not get here.
func (c *Controller) alertRecordOf(ctx context.Context, inc *types.Incident) (alertRecord, error) {
	pass := c.facts.current()
	if facts, ok := pass.get(inc); ok && facts.lasting() {
		return facts.alert, nil
	}
	facts, err := c.readTrailFacts(ctx, inc)
	if err != nil {
		return alertRecord{}, err
	}
	if facts.lasting() {
		pass.put(inc.ID, facts)
	}
	return facts.alert, nil
}

// countsAsUnhealthy is corroborates for the circuit breaker, which writes
// nothing into the trail of another incident.
func (c *Controller) countsAsUnhealthy(ctx context.Context, inc *types.Incident) (bool, error) {
	pass := c.facts.current()
	facts, err := c.trailFactsOf(ctx, inc)
	if err != nil {
		return false, err
	}
	if facts.corroborated == nil {
		ok, _, err := c.corroborates(ctx, inc, facts.alert)
		if err != nil {
			return false, err
		}
		facts.corroborated = &ok
		pass.put(inc.ID, facts)
	}
	return *facts.corroborated, nil
}

// currentHoldEvidence includes same-state decisions and confirmations.
// Repeat holds can also end when a delete or resize is recorded.
func currentHoldEvidence() store.AuditFilter {
	actions := append(types.HoldSupersedingActions(), types.RepeatHoldEndActions()...)
	return store.AuditFilter{Transitions: true, Actions: append(actions,
		"approval-approved", "approval-rejected", "approval-withdrawn", recoveryHeldAction, alertMatchedAction, evidence.ConfirmAction)}
}

// readAlertRecord also needs to know if the incident ever ran, even when
// the only surviving evidence is an entry within EXECUTING.
func policyEvidence() store.AuditFilter {
	f := currentHoldEvidence()
	f.ExecutionWitness = true
	// attemptRuns needs every outcome, and a new approval round can
	// follow start-again without leaving AWAITING_APPROVAL.
	f.StepOutcomes = true
	f.RepeatedRequests = true
	f.Actions = append(f.Actions, openAction, policyAuthorisedAction)
	return f
}
