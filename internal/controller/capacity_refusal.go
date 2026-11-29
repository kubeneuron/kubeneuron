// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// capacityRefusalReadEvery is how often the inventory pass reads the
// refusals from the store when this controller ended no successor since.
const capacityRefusalReadEvery = time.Minute

// capacityRefusals are the last add-first capacity refusals by pool, as the
// last read of the incident records found them.
type capacityRefusals struct {
	mu sync.Mutex
	// pools is replaced whole by each read and never changed after, so a
	// reader may keep it without the lock.
	pools  map[string]*types.CapacityRefusal
	readAt time.Time
	// stale is set when this controller ended a successor as capacity-denied
	// or replaced, so the next pass reads at once.
	stale bool
}

// reread makes the next inventory pass read the refusals again.
func (r *capacityRefusals) reread() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stale = true
}

// due reports whether a pass at now reads the refusals.
func (r *capacityRefusals) due(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stale || r.readAt.IsZero() || now.Sub(r.readAt) >= capacityRefusalReadEvery
}

// noteCapacityRefusals reads the add-first successors that ended within the
// window and keeps each pool's last refusal, at most once a minute unless
// this controller ended a successor since. A failed read keeps what the
// previous read found and is tried again a minute later.
func (c *Controller) noteCapacityRefusals(ctx context.Context, now time.Time) {
	if !c.refusals.due(now) {
		return
	}
	c.refusals.mu.Lock()
	c.refusals.stale = false
	c.refusals.mu.Unlock()
	cutoff := now.Add(-types.CapacityRefusalWindow)
	incs, err := c.store.ListIncidents(ctx, store.IncidentFilter{ActiveSince: cutoff})
	if err != nil {
		if c.logOnce.first("pool-refusal-read") {
			c.log.Warn("could not read the last capacity refusals of the pools", "err", err)
		}
		c.refusals.mu.Lock()
		c.refusals.readAt = now
		c.refusals.mu.Unlock()
		return
	}
	pools := lastCapacityRefusals(incs, cutoff)
	c.refusals.mu.Lock()
	defer c.refusals.mu.Unlock()
	c.refusals.pools, c.refusals.readAt = pools, now
}

// lastCapacityRefusals is each pool's last add-first successor that the
// cloud refused at or after cutoff, unless a later one in the pool replaced
// its node. Remove-first records are not read: their refusals do not concern
// add-first.
func lastCapacityRefusals(incs []*types.Incident, cutoff time.Time) map[string]*types.CapacityRefusal {
	refused := map[string]*types.CapacityRefusal{}
	replaced := map[string]time.Time{}
	for _, inc := range incs {
		s := inc.Successor
		if s == nil || s.Pool == "" || s.EndedAt == nil || s.EndedAt.Before(cutoff) {
			continue
		}
		at := s.EndedAt.UTC()
		switch s.Outcome {
		case types.SuccessorCapacityDenied:
			if last := refused[s.Pool]; last == nil || at.After(last.At) {
				refused[s.Pool] = &types.CapacityRefusal{Reason: capacityreason.Known(s.CapacityReason).Refusal(), At: at}
			}
		case types.SuccessorReplaced:
			if at.After(replaced[s.Pool]) {
				replaced[s.Pool] = at
			}
		}
	}
	for pool, r := range refused {
		if replaced[pool].After(r.At) {
			delete(refused, pool)
		}
	}
	return refused
}

// lastRefusals is the map of the last read. Callers must not change it.
func (c *Controller) lastRefusals() map[string]*types.CapacityRefusal {
	c.refusals.mu.Lock()
	defer c.refusals.mu.Unlock()
	return c.refusals.pools
}
