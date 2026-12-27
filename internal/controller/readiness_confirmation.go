// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	readinessMismatch = "a fresh read of node readiness in the pool did not match the earlier one; KubeNeuron decides again when it next reaches this check"
	readinessTurn     = "the check of node readiness in this pool is waiting for its turn"
)

// readinessCheck keeps the inputs to the breaker that did not come from the
// readiness list. Only the remaining members need a live answer.
type readinessCheck struct {
	pass            *passReads
	all             nodesReadiness
	one             nodeReadiness
	policy          playbook.Policy
	names           []string
	members, faults int
	tripCount       int
	step            string
	unread          bool
}

func (p *readinessCheck) trips(n int) bool {
	auto := p.policy.Automatic
	return p.members > 0 && n >= auto.MinUnhealthy() && n*100 > auto.MaxUnhealthyPercent*p.members
}

func (pass *passReads) deferReadiness(id string) {
	if pass.deferred == nil {
		pass.deferred = map[string]time.Time{}
	}
	since := pass.waiting[id]
	if since.IsZero() {
		since = pass.deferAt
	}
	pass.deferred[id] = since
}

// Charge before the read, refund only after a write. A contradiction,
// read failure or a later hold consumes one of the two tries in the pass.
func (p *readinessCheck) confirm(ctx context.Context, c *Controller, inc *types.Incident) string {
	if p == nil || p.pass == nil || len(p.names) == 0 {
		return ""
	}
	pass := p.pass
	pass.mu.Lock()
	if pass.reserved == inc.ID {
		pass.reserved = ""
	}
	if pass.unwrittenChecks >= 2 || (pass.unwrittenChecks == 1 && pass.reserved != "") {
		pass.deferReadiness(inc.ID)
		pass.mu.Unlock()
		return readinessTurn
	}
	delete(pass.deferred, inc.ID)
	delete(pass.waiting, inc.ID)
	pass.unwrittenChecks++
	pass.mu.Unlock()
	at := time.Now()
	ready, listErr := p.all.NodesReady(ctx)
	err := listErr
	missing := map[string]readyAnswer{}
	n := p.faults
	bad := p.names[0]
	if err == nil {
		for _, name := range p.names {
			answer, ok := ready[name]
			if !ok {
				answer, err = p.one.NodeReady(ctx, name)
				missing[name] = readyAnswer{answer, err}
				if err != nil {
					bad = name
					break
				}
			}
			if !answer {
				n++
			}
		}
	}
	// A newer answer replaces even one that would have allowed the
	// proposed write. A failed confirmation lasts for the rest of the pass.
	pass.mu.Lock()
	pass.ready, pass.readyAt, pass.readyErr, pass.missing = ready, at, listErr, missing
	pass.failedList = listErr != nil
	// Failure to look up a missing member withholds only decisions
	// that need that member. Other pools can use the new list.
	if listErr == nil && err != nil {
		if pass.failedGets == nil {
			pass.failedGets = make(map[string]error)
		}
		pass.failedGets[bad] = err
	}
	pass.mu.Unlock()
	if err != nil {
		return fmt.Sprintf("the readiness of pool node %s cannot be read (%s)", bad, c.ownReason(inc.ID, err))
	}
	if p.tripCount != 0 && p.tripCount != n || p.tripCount == 0 && p.trips(n) {
		return readinessMismatch
	}
	return ""
}

type repeatAuditParentKey struct{}

// The provider's deadline also bounds the readiness check. If that check
// times out, its hold can still be recorded while the controller leads.
func repeatTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithValue(parent, repeatAuditParentKey{}, parent), successorSweepTimeout)
}

// Repeats run outside the walk that normally records a step hold.
func (p *readinessCheck) recordRepeat(ctx context.Context, c *Controller, inc *types.Incident, why string) {
	c.recordRepeatHold(ctx, inc, types.HeldForRepeatReadiness, p.step+" held by policy "+p.policy.Name+": "+why)
}

func (c *Controller) stopRepeat(ctx context.Context, inc *types.Incident, why string) {
	// Only an interrupted or restarted replacement can show this wait.
	// In particular, do not read an ended incident's trail here.
	if inc.State == types.StateExecuting || inc.State == types.StateEvaluating {
		c.recordRepeatHold(ctx, inc, types.HeldForReplacementRepeat, why)
	}
}

func (c *Controller) recordRepeatHold(ctx context.Context, inc *types.Incident, kind, text string) {
	if parent, ok := ctx.Value(repeatAuditParentKey{}).(context.Context); ok {
		ctx = parent
	}
	auditCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c.writeHold(auditCtx, inc, heldNote{text: text, params: map[string]string{types.HeldForParam: kind}})
}

func (p *readinessCheck) confirmRepeat(ctx context.Context, c *Controller, inc *types.Incident) string {
	why := p.confirm(ctx, c, inc)
	if why != "" {
		p.recordRepeat(ctx, c, inc, why)
	}
	return why
}

func (p *readinessCheck) written() {
	if p != nil && p.pass != nil && len(p.names) > 0 {
		p.pass.mu.Lock()
		p.pass.unwrittenChecks--
		p.pass.mu.Unlock()
	}
}

func (p *readinessCheck) holds(ctx context.Context, c *Controller, inc *types.Incident, step *playbook.Step) bool {
	if reason := p.confirm(ctx, c, inc); reason != "" {
		c.deferStep(inc, step, metrics.DeferAutomaticLimit)
		c.logOnceStepHeld(inc, step, p.policy, reason)
		return true
	}
	return false
}
