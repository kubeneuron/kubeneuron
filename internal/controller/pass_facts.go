// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"

	"github.com/kubeneuron/kubeneuron/pkg/types"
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
}

// passFacts keeps the facts for one reconcile pass. Each decision looks at
// every open incident; without this, the trails read in a pass grow with the
// square of the number of open incidents. Outside a pass it keeps nothing.
type passFacts struct {
	mu   sync.Mutex
	byID map[string]trailFacts
}

func (p *passFacts) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byID = map[string]trailFacts{}
}

func (p *passFacts) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byID = nil
}

func (p *passFacts) get(inc *types.Incident) (trailFacts, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	facts, ok := p.byID[inc.ID]
	return facts, ok && facts.version == inc.Version
}

func (p *passFacts) put(id string, facts trailFacts) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID != nil {
		p.byID[id] = facts
	}
}

// trailFactsOf reads the trail of inc, once in a pass while the incident does
// not change. inc must come from the store after the pass began. A failed read
// is not kept.
func (c *Controller) trailFactsOf(ctx context.Context, inc *types.Incident) (trailFacts, error) {
	if facts, ok := c.facts.get(inc); ok {
		return facts, nil
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil {
		return trailFacts{}, err
	}
	facts := trailFacts{version: inc.Version, alert: readAlertRecord(trail), recoveries: policyStarts(trail)}
	c.facts.put(inc.ID, facts)
	return facts, nil
}

// countsAsUnhealthy is corroborates for the circuit breaker, which writes
// nothing into the trail of another incident.
func (c *Controller) countsAsUnhealthy(ctx context.Context, inc *types.Incident) (bool, error) {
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
		c.facts.put(inc.ID, facts)
	}
	return *facts.corroborated, nil
}
