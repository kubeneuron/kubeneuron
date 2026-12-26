// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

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
// trail of another open incident.
type trailFacts struct {
	// version is the version of the incident before its trail was read. A step
	// that starts changes it in the transaction that writes the step's rows.
	version int
	alert   alertRecord
	// recoveries are the policies that started a step of the incident, by actor.
	recoveries map[string]policyStart
	// corroborated is the answer of corroborates, once it is asked for.
	corroborated *bool
	// readAt is when the read of the trail began.
	readAt time.Time
}

// expired reports whether the facts are too old for a decision. A report of
// the agent that confirms an alert does not change the incident's version, so
// "not confirmed" holds for nodeReadAge only. The other answer stays for the
// pass: at worst the circuit breaker counts a node too many, and holds or trips
// too early.
func (f trailFacts) expired() bool {
	return f.corroborated != nil && !*f.corroborated && time.Since(f.readAt) >= nodeReadAge
}

// passFacts keeps what the decisions of one reconcile pass read. Each
// decision looks at every open incident and at every node of the pool; without
// this, the reads of a pass grow with the square of the number of open
// incidents. Outside a pass it keeps nothing.
type passFacts struct {
	mu   sync.Mutex
	pass *passReads
}

// passReads belongs to one pass. A read that ends after its pass is kept here
// and not in the next pass.
type passReads struct {
	mu   sync.Mutex
	byID map[string]trailFacts
	// incidents are the open incidents by ID, each as of its version. Callers
	// share them and must not change them.
	incidents map[string]*types.Incident
	// nodesAt and readyAt are when the reads began, zero before the first.
	nodes    []*types.Node
	nodesAt  time.Time
	ready    map[string]bool
	readyErr error
	readyAt  time.Time
}

func (p *passFacts) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pass = &passReads{byID: map[string]trailFacts{}, incidents: map[string]*types.Incident{}}
}

func (p *passFacts) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pass = nil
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

func (r *passReads) put(id string, facts trailFacts) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byID[id] = facts
}

// passIncidents is openIncidents for the decisions of a pass. It asks the
// store each time which incidents are open and in which version, so a step
// that started earlier in the pass counts, and reads only those that are new
// or changed. The approval notice, the training workers and the device count
// of a deleted node change without a new version: no decision reads them here.
func (c *Controller) passIncidents(ctx context.Context) ([]*types.Incident, error) {
	pass := c.facts.current()
	if pass == nil {
		return c.openIncidents(ctx)
	}
	versions, err := c.store.IncidentVersions(ctx, activeIncidentStates())
	if err != nil {
		return nil, err
	}
	rows := make(map[string]*types.Incident, len(versions))
	var changed []string
	pass.mu.Lock()
	for _, v := range versions {
		if inc := pass.incidents[v.ID]; inc != nil && inc.Version == v.Version {
			rows[v.ID] = inc
		} else {
			changed = append(changed, v.ID)
		}
	}
	pass.mu.Unlock()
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
	pass.mu.Lock()
	defer pass.mu.Unlock()
	pass.incidents = rows
	return open, nil
}

// passNodes is ListNodes of the store for the decisions of a pass: one read
// serves them for nodeReadAge. A failed read is not kept.
func (c *Controller) passNodes(ctx context.Context) ([]*types.Node, error) {
	pass := c.facts.current()
	if pass != nil {
		pass.mu.Lock()
		nodes, readAt := pass.nodes, pass.nodesAt
		pass.mu.Unlock()
		if time.Since(readAt) < nodeReadAge {
			return nodes, nil
		}
	}
	readAt := time.Now()
	nodes, err := c.store.ListNodes(ctx)
	if err != nil || pass == nil {
		return nodes, err
	}
	pass.mu.Lock()
	defer pass.mu.Unlock()
	pass.nodes, pass.nodesAt = nodes, readAt
	return nodes, nil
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
	pass.mu.Lock()
	ready, err, readAt := pass.ready, pass.readyErr, pass.readyAt
	pass.mu.Unlock()
	if time.Since(readAt) >= nodeReadAge {
		readAt = time.Now()
		ready, err = all.NodesReady(ctx)
		// A caller that was cancelled says nothing about the API server.
		if ctx.Err() == nil {
			pass.mu.Lock()
			pass.ready, pass.readyErr, pass.readyAt = ready, err, readAt
			pass.mu.Unlock()
		}
	}
	if err != nil {
		return false, err
	}
	if answer, ok := ready[node]; ok {
		return answer, nil
	}
	return platform.NodeReady(ctx, node)
}

// trailFactsOf reads the trail of inc, once in a pass while the incident does
// not change and the facts have not expired. inc must come from the store after
// the pass began. A failed read is not kept.
func (c *Controller) trailFactsOf(ctx context.Context, inc *types.Incident) (trailFacts, error) {
	pass := c.facts.current()
	if facts, ok := pass.get(inc); ok {
		return facts, nil
	}
	readAt := time.Now()
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return trailFacts{}, err
	}
	facts := trailFacts{version: inc.Version, readAt: readAt, alert: readAlertRecord(trail), recoveries: policyStarts(trail)}
	pass.put(inc.ID, facts)
	return facts, nil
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
