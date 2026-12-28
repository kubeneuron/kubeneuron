// SPDX-License-Identifier: Apache-2.0

package safety

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// StateStore persists small safety-state snapshots so cooldowns and flap
// history survive a controller restart. Persistence is write-through and
// best-effort: the in-memory state stays authoritative, and a failed write
// is logged rather than blocking the gate — losing a snapshot degrades to
// the old restart-amnesia behavior, never to a blocked remediation path.
type StateStore interface {
	SaveSafetyState(ctx context.Context, kind string, payload []byte) error
	LoadSafetyState(ctx context.Context, kind string) ([]byte, error)
}

// statePersistenceTimeout bounds I/O while the gate mutex is held. A stalled
// database must not turn the pause endpoint or a reconcile admission check
// into an unbounded process-wide lock.
const statePersistenceTimeout = 5 * time.Second

func boundedStateContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, statePersistenceTimeout)
}

const (
	stateKindCooldowns = "cooldowns"
	stateKindFlap      = "flap"
	stateKindPause     = "pause"
)

// pauseSnapshot is deliberately separate from cooldowns: a pause is a
// durable operator intent, not a cache that may safely age out.  Actor and
// ChangedAt are retained so the restored state has an accountable explanation.
// After a resume the actor is empty: the audit row of the resume names it.
type pauseSnapshot struct {
	Paused    bool      `json:"paused"`
	Actor     string    `json:"actor,omitempty"`
	ChangedAt time.Time `json:"changed_at,omitempty"`
	// StoreOlder says the controller paused because the store is older than
	// the one it last used. A version without this field ignores it and keeps
	// the pause.
	StoreOlder bool `json:"store_older,omitempty"`
	// StoreOther says the controller paused because the store is not the one
	// it last used. An earlier version ignores it and keeps the pause.
	StoreOther bool `json:"store_other,omitempty"`
}

// RestoreAndPersist loads previously stored cooldowns into the gate and
// enables write-through persistence for future changes. Expired cooldowns
// are dropped during restore.
func (g *Gate) RestoreAndPersist(ctx context.Context, store StateStore, log *slog.Logger) error {
	persistCtx, cancel := boundedStateContext(ctx)
	defer cancel()
	payload, err := store.LoadSafetyState(persistCtx, stateKindCooldowns)
	if err != nil {
		return fmt.Errorf("load persisted cooldowns: %w", err)
	}
	pausePayload, err := store.LoadSafetyState(persistCtx, stateKindPause)
	if err != nil {
		return fmt.Errorf("load persisted pause: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if payload != nil {
		restored := map[string]time.Time{}
		if err := json.Unmarshal(payload, &restored); err != nil {
			return fmt.Errorf("decode persisted cooldowns: %w", err)
		}
		now := g.now()
		for key, until := range restored {
			if now.Before(until) {
				g.cooldownUntil[key] = until
			}
		}
	}
	if pausePayload != nil {
		var pause pauseSnapshot
		if err := json.Unmarshal(pausePayload, &pause); err != nil {
			return fmt.Errorf("decode persisted pause: %w", err)
		}
		g.paused, g.pauseActor, g.pauseChangedAt = pause.Paused, pause.Actor, pause.ChangedAt
		// An earlier version kept who resumed in the row; the rewrite
		// below drops that name.
		if !pause.Paused {
			g.pauseActor = ""
		}
		g.storeOlder = pause.Paused && pause.StoreOlder
		g.storeOther = pause.Paused && pause.StoreOther
	}
	g.store, g.storeLog = store, log
	g.persistLocked(persistCtx)
	if err := g.persistPauseLocked(persistCtx, g.pauseLocked()); err != nil && g.storeLog != nil {
		g.storeLog.Warn("persisting restored global pause failed; state survives in memory only", "err", err)
	}
	return nil
}

// persistLocked snapshots the cooldown map. Called with g.mu held.
func (g *Gate) persistLocked(ctx context.Context) {
	if g.store == nil {
		return
	}
	payload, err := json.Marshal(g.cooldownUntil)
	if err == nil {
		err = g.store.SaveSafetyState(ctx, stateKindCooldowns, payload)
	}
	if err != nil && g.storeLog != nil {
		g.storeLog.Warn("persisting gate cooldowns failed; state survives in memory only", "err", err)
	}
}

// persistPauseLocked writes an explicit pause replacement. Called with g.mu
// held. Unlike cooldown persistence, its error reaches SetPaused so the API
// never acknowledges a pause that cannot survive failover.
func (g *Gate) persistPauseLocked(ctx context.Context, pause pauseSnapshot) error {
	return g.persistPauseChangeLocked(ctx, pause, nil)
}

// PauseAuditStore writes the pause state and the operational audit event of
// its change in one transaction: the state never names an actor the audit
// does not, and a failed write leaves neither.
type PauseAuditStore interface {
	SaveSafetyStateWithAudit(ctx context.Context, kind string, payload []byte, event *types.OperationalAuditEvent) error
}

// persistPauseChangeLocked writes pause, and with it event when the change is
// one the audit records. A store without PauseAuditStore keeps the state
// only.
func (g *Gate) persistPauseChangeLocked(ctx context.Context, pause pauseSnapshot, event *types.OperationalAuditEvent) error {
	if g.store == nil {
		return fmt.Errorf("global pause persistence is unavailable")
	}
	payload, err := json.Marshal(pause)
	if err != nil {
		return err
	}
	if audited, ok := g.store.(PauseAuditStore); ok && event != nil {
		return audited.SaveSafetyStateWithAudit(ctx, stateKindPause, payload, event)
	}
	return g.store.SaveSafetyState(ctx, stateKindPause, payload)
}

// pauseEvent is the audit event of a change from the gate's current pause to
// next, or nil when nothing the audit records changed: pausing what is paused
// or resuming what runs writes no row.
func (g *Gate) pauseEvent(next pauseSnapshot, reason, note string) *types.OperationalAuditEvent {
	action := ""
	switch {
	case next.Paused && !g.paused:
		action = "pause"
	case !next.Paused && g.paused:
		action = "resume"
	case next.Paused && next.StoreOlder && !g.storeOlder,
		next.Paused && next.StoreOther && !g.storeOther:
		action = "pause"
	default:
		return nil
	}
	event := &types.OperationalAuditEvent{Kind: types.ResourceAutomationPause, ResourceID: types.AutomationPauseResource,
		Time: next.ChangedAt, Actor: next.Actor, Action: action}
	if action == "pause" && next.StoreOlder && !g.storeOlder {
		event.Actor = "controller"
		reason = "store-older"
	}
	if action == "pause" && next.StoreOther && !g.storeOther {
		event.Actor = "controller"
		reason = "store-other"
	}
	if reason != "" || note != "" {
		event.Params = map[string]string{}
	}
	if reason != "" {
		event.Params["reason"] = reason
	}
	if note != "" {
		event.Params["operator_reason"] = note
	}
	return event
}

func (g *Gate) pauseLocked() pauseSnapshot {
	return pauseSnapshot{Paused: g.paused, Actor: g.pauseActor, ChangedAt: g.pauseChangedAt, StoreOlder: g.storeOlder, StoreOther: g.storeOther}
}

func (g *Gate) setPauseLocked(pause pauseSnapshot) {
	g.paused, g.pauseActor, g.pauseChangedAt, g.storeOlder, g.storeOther = pause.Paused, pause.Actor, pause.ChangedAt, pause.StoreOlder, pause.StoreOther
}

// flapSnapshot is the persisted form of FlapDetector state.
type flapSnapshot struct {
	Reopens        map[string][]time.Time `json:"reopens"`
	PendingResolve map[string]time.Time   `json:"pending_resolve"`
}

// RestoreAndPersist loads previously stored flap history into the detector
// and enables write-through persistence. Entries outside the window are
// dropped on the next Record call via the normal GC.
func (f *FlapDetector) RestoreAndPersist(ctx context.Context, store StateStore, log *slog.Logger) error {
	persistCtx, cancel := boundedStateContext(ctx)
	defer cancel()
	payload, err := store.LoadSafetyState(persistCtx, stateKindFlap)
	if err != nil {
		return fmt.Errorf("load persisted flap state: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if payload != nil {
		var snap flapSnapshot
		if err := json.Unmarshal(payload, &snap); err != nil {
			return fmt.Errorf("decode persisted flap state: %w", err)
		}
		if snap.Reopens != nil {
			f.reopens = snap.Reopens
		}
		if snap.PendingResolve != nil {
			f.pendingResolve = snap.PendingResolve
		}
		f.gcLocked()
	}
	f.store, f.storeLog = store, log
	f.persistLocked(persistCtx)
	return nil
}

// persistLocked snapshots the flap state. Called with f.mu held.
func (f *FlapDetector) persistLocked(ctx context.Context) {
	if f.store == nil {
		return
	}
	payload, err := json.Marshal(flapSnapshot{Reopens: f.reopens, PendingResolve: f.pendingResolve})
	if err == nil {
		err = f.store.SaveSafetyState(ctx, stateKindFlap, payload)
	}
	if err != nil && f.storeLog != nil {
		f.storeLog.Warn("persisting flap history failed; state survives in memory only", "err", err)
	}
}
