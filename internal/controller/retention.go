// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strconv"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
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
		Reason: "training reports go to the incidents of the last " + inHours(trainingReportWindow)}
	if neuronHeldFor > floor.Window {
		floor = HistoryFloor{Window: neuronHeldFor,
			Reason: "the Neuron health view reads back the faults of the last " + inHours(neuronHeldFor)}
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
			Reason: "policy " + pol.Name + " has nodeCooldown " + inHours(pol.Automatic.NodeCooldown)}
	}
	return floor
}

// StoreRetention is the retention a pass applies. Events covers the raw
// events, outbox, finished actions, idempotency keys and operational
// summaries; Incidents covers the terminal incidents with their history.
// Zero keeps them forever.
type StoreRetention struct {
	ConfiguredEvents, ConfiguredIncidents time.Duration
	// Events and Incidents are the configured windows, each raised to the
	// floor when it is shorter.
	Events, Incidents time.Duration
	Floor             HistoryFloor
}

// Raised reports whether the floor lengthened either window.
func (r StoreRetention) Raised() bool {
	return r.Events != r.ConfiguredEvents || r.Incidents != r.ConfiguredIncidents
}

// ConfigureStoreRetention records the retention the store was started with,
// so the retention pass and the status answer from the same values.
func (c *Controller) ConfigureStoreRetention(events, incidents time.Duration) {
	c.retention.events, c.retention.incidents = events, incidents
}

// StoreRetention reports the retention the next pass applies.
func (c *Controller) StoreRetention(ctx context.Context) StoreRetention {
	floor := c.HistoryFloor(ctx)
	raise := func(d time.Duration) time.Duration {
		if d > 0 && d < floor.Window {
			return floor.Window
		}
		return d
	}
	return StoreRetention{
		ConfiguredEvents: c.retention.events, ConfiguredIncidents: c.retention.incidents,
		Events: raise(c.retention.events), Incidents: raise(c.retention.incidents),
		Floor: floor,
	}
}

type configuredRetention struct{ events, incidents time.Duration }

// inHours writes a window as the CR writes it, in hours.
func inHours(d time.Duration) string {
	return strconv.FormatFloat(d.Hours(), 'f', -1, 64) + "h"
}
