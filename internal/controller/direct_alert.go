// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
)

// The worker can finish after a pass ends. Use the same retry entries and
// interval as the walk, but keep them with the claims, outside pass cleanup.
// Waiting on a channel costs no time in the walk. Only a fresh observation
// by the caller can start another attempt.
type cordonReportedKeys struct {
	mu      sync.Mutex
	claims  map[retryKey]*alertClaim
	retries passRetries
	records map[retryKey]bool
}

type alertClaim struct {
	accepted bool
}

func alertKey(node, incident string) retryKey {
	return retryKey{incident: incident, place: retryPlace(node)}
}

// claimAlert returns nil for an outstanding attempt, an accepted alert or
// one still waiting after failure. Forgetting an alert invalidates queued
// copies, including copies sleeping between attempts. A late callback must
// never acknowledge a newer occurrence of the same condition.
func (c *Controller) claimAlert(node, incident string) func(context.Context, notify.NotifyEvent) {
	return c.claimDirect(node, incident, "", nil)
}

// A hold is checked live before each attempt. Only an acceptance may
// clear its token, and only if the same generation still holds the node.
type holdNotice func(ctx context.Context, accepted bool) (bool, error)

func (c *Controller) claimDirect(node, incident, step string, hold holdNotice) func(context.Context, notify.NotifyEvent) {
	if c.notifier == nil {
		return nil
	}
	key := alertKey(node, incident)
	r := &c.cordonReported
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claims[key] != nil {
		return nil
	}
	if e := r.retries.entries[key]; e != nil && e.due.After(c.janitorTurns.clock()) {
		return nil
	}
	delete(r.retries.entries, key)
	if r.claims == nil {
		r.claims = map[retryKey]*alertClaim{}
	}
	claim := &alertClaim{}
	r.claims[key] = claim
	return func(ctx context.Context, ev notify.NotifyEvent) {
		ev.Dropped = func(ctx context.Context) (bool, error) {
			r.mu.Lock()
			gone := r.claims[key] != claim
			r.mu.Unlock()
			if gone || hold == nil {
				return gone, nil
			}
			current, err := hold(ctx, false)
			return err == nil && !current, err
		}
		notify.Direct(ctx, c.notifier, ev, func(worker context.Context, ok bool, sendErr error) {
			if ok && hold != nil {
				// Worker lifetime, not the pass that queued the alert.
				ack, cancel := context.WithTimeout(worker, 2*time.Second)
				_, err := hold(ack, true)
				cancel()
				if err != nil {
					c.log.Warn("recording acceptance of a kept node notice failed, the notice may repeat", "node", ev.Node, "err", err)
					ok = false
				}
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.claims[key] != claim {
				return
			}
			if ok {
				if hold != nil {
					delete(r.claims, key)
				} else {
					claim.accepted = true
				}
				return
			}
			delete(r.claims, key)
			now := c.janitorTurns.clock()
			r.retries.put(key, now.Add(checkTurnAge), now)
			fields := []any{"kind", ev.Kind, "node", ev.Node, "incident", ev.IncidentID}
			if step != "" {
				fields = append(fields, "step", step)
			}
			if sendErr != nil {
				fields = append(fields, "err", stepLogError(sendErr))
			}
			c.log.Warn("direct alert remains pending, will retry if still needed", fields...)
		})
	}
}

func (c *Controller) forgetCordonReported(node, incidentID string) {
	r := &c.cordonReported
	r.mu.Lock()
	defer r.mu.Unlock()
	key := alertKey(node, incidentID)
	delete(r.claims, key)
	delete(r.retries.entries, key)
}

// The cordon and taint share one claim when a single notice covers both.
// Either may outlive the other. A lost acknowledgement leaves a token
// for a later pass, including on another leader.
func (c *Controller) reportKept(ctx context.Context, token string, ev notify.NotifyEvent, hold holdNotice) {
	if report := c.claimDirect("kept/"+ev.Node, token, "", hold); report != nil {
		report(ctx, ev)
	}
}

// A successful listing can invalidate a queued alert. Snapshot its
// generation first so a concurrent new occurrence survives an older list.
// A failed listing never retires anything.
type listedAlerts map[retryKey]*alertClaim

func (c *Controller) outstandingAlerts(actions ...string) listedAlerts {
	r := &c.cordonReported
	r.mu.Lock()
	defer r.mu.Unlock()
	// A failure whose condition disappeared will never be claimed
	// again. Its wait can be discarded as soon as it is due.
	now := c.janitorTurns.clock()
	for k, e := range r.retries.entries {
		if !e.due.After(now) {
			delete(r.retries.entries, k)
		}
	}
	var pending listedAlerts
	for k, claim := range r.claims {
		if claim.accepted {
			continue
		}
		action, _, scoped := strings.Cut(string(k.place), "/")
		if !scoped {
			action = ""
		}
		for _, a := range actions {
			if a == action {
				if pending == nil {
					pending = make(listedAlerts)
				}
				pending[k] = claim
				break
			}
		}
	}
	return pending
}

func (c *Controller) retireMissingAlerts(missing listedAlerts) {
	if len(missing) == 0 {
		return
	}
	r := &c.cordonReported
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, old := range missing {
		if r.claims[k] == old && !old.accepted {
			delete(r.claims, k)
		}
	}
}
