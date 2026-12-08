// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
)

// HistoryFloor is the shortest store retention that keeps what the controller
// reads back by age. An automatic policy's node cooldown looks for the node's
// last recovery in incidents and their audit; training reports go to the
// incidents of the last trainingReportWindow; the Neuron health view reads
// back the raw faults and incidents of the last neuronHeldFor. A shorter
// retention deletes history a check still reads: a policy could recover the
// same node again before its cooldown ended.
type HistoryFloor struct {
	Window time.Duration
	// Reason says what sets the window.
	Reason string
}

// HistoryFloor reports the floor for the runtime configuration in use now.
func (c *Controller) HistoryFloor(ctx context.Context) HistoryFloor {
	floor := HistoryFloor{Window: trainingReportWindow,
		Reason: "training reports go to the incidents of the last " + store.InHours(trainingReportWindow)}
	if neuronHeldFor > floor.Window {
		floor = HistoryFloor{Window: neuronHeldFor,
			Reason: "the Neuron health view reads back the faults of the last " + store.InHours(neuronHeldFor)}
	}
	engine := c.runtimeConfig(ctx).Engine
	if engine == nil {
		return floor
	}
	for _, pol := range engine.Policies() {
		if pol.Mode != recoverymode.Automatic || pol.Automatic == nil || pol.Automatic.NodeCooldown <= floor.Window {
			continue
		}
		floor = HistoryFloor{Window: pol.Automatic.NodeCooldown,
			Reason: "policy " + pol.Name + " has nodeCooldown " + store.InHours(pol.Automatic.NodeCooldown)}
	}
	return floor
}

// storeFloor is the HistoryFloor raised to what the controller reads back at
// start: the incidents resolved within the flap window rebuild the flap
// history, and those within a playbook's cooldown rebuild that cooldown. The
// record of a gone node keeps to the HistoryFloor alone.
func (c *Controller) storeFloor(ctx context.Context) HistoryFloor {
	floor := c.HistoryFloor(ctx)
	if c.flap != nil && c.flap.Window() > floor.Window {
		floor = HistoryFloor{Window: c.flap.Window(),
			Reason: "the flap history is read back from the incidents of the last " + store.InHours(c.flap.Window()) + " (flapWindow)"}
	}
	if engine := c.runtimeConfig(ctx).Engine; engine != nil {
		if name, cooldown := engine.LongestCooldown(); cooldown > floor.Window {
			floor = HistoryFloor{Window: cooldown, Reason: "playbook " + name + " has cooldown " + store.InHours(cooldown)}
		}
	}
	return floor
}

// ConfigureStoreRetention records the retention the store was started with,
// so the retention pass and the status answer from the same values.
func (c *Controller) ConfigureStoreRetention(events, incidents time.Duration) {
	c.retention.events, c.retention.incidents = events, incidents
}

// StoreRetention reports the retention the next pass applies.
func (c *Controller) StoreRetention(ctx context.Context) store.Retention {
	floor := c.storeFloor(ctx)
	raise := func(d time.Duration) time.Duration {
		if d > 0 && d < floor.Window {
			return floor.Window
		}
		return d
	}
	return store.Retention{
		ConfiguredEvents: c.retention.events, ConfiguredIncidents: c.retention.incidents,
		Events: raise(c.retention.events), Incidents: raise(c.retention.incidents),
		Floor: floor.Window, FloorReason: floor.Reason,
	}
}

// RecordRetentionPass keeps how the last retention pass stands, for status.
func (c *Controller) RecordRetentionPass(pass store.RetentionPass) {
	c.retention.lastPass.Store(&pass)
}

// LastRetentionPass reports the last retention pass this controller ran;
// false before its first.
func (c *Controller) LastRetentionPass() (store.RetentionPass, bool) {
	pass := c.retention.lastPass.Load()
	if pass == nil {
		return store.RetentionPass{}, false
	}
	return *pass, true
}

type configuredRetention struct {
	events, incidents time.Duration
	lastPass          atomic.Pointer[store.RetentionPass]
}
