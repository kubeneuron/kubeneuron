// SPDX-License-Identifier: Apache-2.0

// Package safety enforces the cluster-wide guard rails every remediation
// must pass before executing: concurrency limits, per-target cooldowns, flap
// detection, and the global pause switch. All execution paths in the
// controller go through Gate.Allow — never around it.
package safety

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	actionreg "github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Limits are the operator-configured safety limits (configs/policies.yaml).
type Limits struct {
	// MaxConcurrentRemediations caps how many targets may be mid-remediation
	// at once. A target counts from its first admitted step until its incident
	// reaches a terminal state — not merely while a step is executing, or N
	// incidents could interleave their steps and far exceed the cap.
	MaxConcurrentRemediations int
	// MaxConcurrentReboots caps reboot-class actions specifically.
	MaxConcurrentReboots int
	// DryRun makes every action a logged no-op.
	DryRun bool
}

// DenialKind classifies a refusal into the lever that caused it. It exists so
// a caller can label a metric without parsing Reason, which is human-facing
// prose that changes whenever the message improves.
type DenialKind string

const (
	// DenialGlobalPause: the fleet-wide pause switch is down.
	DenialGlobalPause DenialKind = "global_pause"
	// DenialCooldown: this (target, action) pair ran recently.
	DenialCooldown DenialKind = "cooldown"
	// DenialConcurrency: a remediation or reboot cap is full.
	DenialConcurrency DenialKind = "concurrency"
)

// Denial explains why an action was not allowed. It is surfaced in metrics,
// logs, and the incident audit trail.
type Denial struct {
	// Kind is the machine-readable lever; Reason is what a human reads.
	Kind   DenialKind
	Reason string
	// Cap names which concurrency cap refused, for a DenialConcurrency, and
	// Limit is that cap's configured value when it refused.
	Cap   DenialCap
	Limit int
}

// DenialCap tells the concurrency refusals apart.
type DenialCap string

const (
	// CapRemediations: MaxConcurrentRemediations targets are in remediation.
	CapRemediations DenialCap = "remediations"
	// CapReboots: MaxConcurrentReboots reboot-class steps are in progress.
	CapReboots DenialCap = "reboots"
	// CapUncounted: the remediations in progress are not counted yet.
	CapUncounted DenialCap = "uncounted"
)

func (d *Denial) Error() string { return "safety: " + d.Reason }

// DenialKindOf reports the lever behind an admission error, and whether the
// error was a *Denial at all. Callers use it instead of a type switch so the
// classification stays in one place.
func DenialKindOf(err error) (DenialKind, bool) {
	var denial *Denial
	if errors.As(err, &denial) {
		return denial.Kind, true
	}
	return "", false
}

// Gate is the single admission point for remediation actions.
type Gate struct {
	mu     sync.Mutex
	limits Limits
	paused bool
	// pauseActor and pauseChangedAt make the durable red-button state
	// inspectable when a new leader restores it.  They are not used as an
	// authorization decision; identity is owned by the API boundary.
	pauseActor     string
	pauseChangedAt time.Time
	// storeOlder is set while the pause includes the controller's own, made
	// because the store is older than the one it last used. Resume clears it.
	storeOlder bool
	// storeOther is set while the pause includes the controller's own, made
	// because the store is not the one it last used. Resume clears it.
	storeOther bool
	// active and reboots are refcounts per target key (node[/gpu-uuid]).
	// Several concurrent incidents may act on the same target; the target
	// counts once against the limit, and its slot is only released when the
	// last in-flight action for it finishes.
	active  map[string]int
	reboots map[string]int // subset of active running reboot-class actions
	// uncounted is set while active and reboots do not yet hold the
	// remediations a previous leader admitted: a new leader that could not
	// read them from the store. The caps cannot be checked against counts
	// that are known to be short, so new remediations and reboot-class steps
	// wait until the controller has counted them (SetUncounted(false)).
	uncounted bool
	// cooldownUntil[key] = time before which the (target, action) pair may
	// not run again. Key: target|action.
	cooldownUntil map[string]time.Time
	now           func() time.Time
	// store, when set via RestoreAndPersist, receives a write-through
	// snapshot of cooldownUntil after every change so restarts keep them.
	store    StateStore
	storeLog *slog.Logger
}

// NewGate builds a Gate with the given limits.
func NewGate(limits Limits) *Gate {
	return &Gate{
		limits:        limits,
		active:        map[string]int{},
		reboots:       map[string]int{},
		cooldownUntil: map[string]time.Time{},
		now:           time.Now,
	}
}

// Pause freezes all automated execution (the "big red button").  It remains
// available to tests and early startup, where no persistent store has been
// attached yet.  The operator API must use SetPaused, which refuses to claim a
// durable pause when its write fails.
func (g *Gate) Pause() { g.setPausedBestEffort(true, "") }

// Resume re-enables automated execution. See Pause for why the operator API
// uses SetPaused instead.
func (g *Gate) Resume() { g.setPausedBestEffort(false, "") }

// Paused reports the pause state.
func (g *Gate) Paused() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.paused }

// PauseChange says who made the last change of the pause and when, as it
// was stored. Both are empty before the first change, and the actor is
// empty after a resume.
func (g *Gate) PauseChange() (actor string, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pauseActor, g.pauseChangedAt
}

// PausedForOlderStore reports whether the pause includes the controller's
// own, made because the store is older than the one it last used.
func (g *Gate) PausedForOlderStore() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused && g.storeOlder
}

// PausedForOtherStore reports whether the pause includes the controller's
// own, made because the store is not the one it last used.
func (g *Gate) PausedForOtherStore() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused && g.storeOther
}

// PauseForOlderStore durably adds the controller's own reason to the pause.
// A pause already in the store keeps its actor and time: the reason is added
// to the operator's record, not put in its place.
func (g *Gate) PauseForOlderStore(ctx context.Context) error {
	return g.pauseForStore(ctx, func(pause *pauseSnapshot) { pause.StoreOlder = true })
}

// PauseForOtherStore is PauseForOlderStore for a store that is not the one
// the controller last used.
func (g *Gate) PauseForOtherStore(ctx context.Context) error {
	return g.pauseForStore(ctx, func(pause *pauseSnapshot) { pause.StoreOther = true })
}

func (g *Gate) pauseForStore(ctx context.Context, reason func(*pauseSnapshot)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.store == nil {
		return errors.New("global pause persistence is unavailable")
	}
	pause := g.pauseLocked()
	if !pause.Paused {
		pause = pauseSnapshot{Paused: true, Actor: "controller", ChangedAt: g.now().UTC()}
	}
	reason(&pause)
	event := g.pauseEvent(pause, "", "")
	if event != nil {
		event.Time = g.now().UTC()
	}
	persistCtx, cancel := boundedStateContext(ctx)
	defer cancel()
	if err := g.persistPauseChangeLocked(persistCtx, pause, event); err != nil {
		return err
	}
	g.setPauseLocked(pause)
	return nil
}

// DryRun reports whether the gate is in dry-run mode.
func (g *Gate) DryRun() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.limits.DryRun }

// Limits returns a point-in-time copy of the gate's accounting limits.  The
// controller seeds each immutable runtime snapshot from it; callers must not
// retain the result as a live view.
func (g *Gate) Limits() Limits { g.mu.Lock(); defer g.mu.Unlock(); return g.limits }

// SetPaused changes the global pause only after its replacement state was
// durably written.  A red button that acknowledges success in one leader's
// memory but disappears on failover is worse than a visible 503: it invites an
// operator to believe remediation stopped while a replacement process resumes
// it.  Store attachment happens in RestoreAndPersist before the controller API
// is exposed.
func (g *Gate) SetPaused(ctx context.Context, paused bool, actor string) error {
	return g.SetPausedBecause(ctx, paused, actor, "")
}

// SetPausedBecause is SetPaused with the reason the audit records. Pausing
// what is already paused keeps the first pause, its actor and its time, and
// resuming what runs changes nothing: only a change writes state and an audit
// row, so the actor of a pause in force is always the one its row names.
func (g *Gate) SetPausedBecause(ctx context.Context, paused bool, actor, reason string) error {
	return g.SetPausedWithNote(ctx, paused, actor, reason, "")
}

// SetPausedWithNote is SetPausedBecause with the operator's own reason for the
// change, which the audit row records as operator_reason next to reason, the
// source of the change. A request that changes nothing records nothing.
func (g *Gate) SetPausedWithNote(ctx context.Context, paused bool, actor, reason, note string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.store == nil {
		return errors.New("global pause persistence is unavailable")
	}
	if paused == g.paused {
		return nil
	}
	// Resuming clears the controller's reason.
	pause := pauseSnapshot{Paused: paused, Actor: actor, ChangedAt: g.now().UTC()}
	event := g.pauseEvent(pause, reason, note)
	// Only the audit row of a resume names who resumed: the state keeps an
	// actor only while a pause is in force.
	if !paused {
		pause.Actor = ""
	}
	persistCtx, cancel := boundedStateContext(ctx)
	defer cancel()
	if err := g.persistPauseChangeLocked(persistCtx, pause, event); err != nil {
		return err
	}
	g.setPauseLocked(pause)
	return nil
}

func (g *Gate) setPausedBestEffort(paused bool, actor string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	pause := pauseSnapshot{Paused: paused, Actor: actor, ChangedAt: g.now().UTC(), StoreOlder: paused && g.storeOlder, StoreOther: paused && g.storeOther}
	if g.store != nil {
		persistCtx, cancel := boundedStateContext(context.Background())
		err := g.persistPauseLocked(persistCtx, pause)
		cancel()
		if err != nil && g.storeLog != nil {
			g.storeLog.Warn("persisting global pause failed; state survives in memory only", "err", err)
		}
	}
	g.setPauseLocked(pause)
}

// SetDryRun toggles dry-run mode at runtime (admin API).
func (g *Gate) SetDryRun(v bool) { g.mu.Lock(); g.limits.DryRun = v; g.mu.Unlock() }

// ApplyLimits installs a new limit set on a RUNNING gate, leaving every piece
// of live state — held slots, cooldowns, pause — exactly where it is.
//
// It exists because the controller reloads its configuration in place rather
// than rolling its Deployment (the operator keeps the config-digest off the
// pod template on purpose: under leader election a rollout deadlocks). Until
// this, the reload re-installed playbooks, profiles and the confinement
// selector but never these, so `spec.safety.executionMode` did nothing at all
// to a running controller — an installation switched to Enabled executed
// nothing.
//
// It does NOT by itself stop an incident that is already open. The dry-run
// decision was stamped on each incident when it opened, so making the gate
// answer differently changes nothing for work already in flight; the
// controller has to consult this gate at execution time as well, which is what
// Controller.effectiveDryRun does. Both halves are needed, and this comment
// claimed the whole fix for a while when it was only one of them.
//
// Lowering a concurrency cap below what is currently held is allowed and does
// not evict anything: the in-flight work finishes and the new cap binds the
// next admission. Preempting a running remediation to satisfy a config change
// would be a more violent act than the change asked for.
func (g *Gate) ApplyLimits(limits Limits) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limits = limits
}

// Allow admits the FIRST step of a remediation on a target, reserving the
// target's remediation slot and the step's reboot-class slot. The remediation
// slot is held until ReleaseRemediation (the incident terminalized); the step's
// reboot slot until StepDone. Subsequent steps of the same remediation are
// admitted with AllowHeld. A non-nil error is always *Denial.
func (g *Gate) Allow(target types.Target, action types.ActionType) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	key := targetKey(target)
	if denial := g.firstDenialLocked(key, action); denial != nil {
		return denial
	}

	g.active[key]++
	if isRebootClass(action) {
		g.reboots[key]++
	}
	return nil
}

// AllowHeld admits one more step for a target that already holds a remediation
// slot: it applies the per-step checks (pause, cooldown, the reboot cap) but
// not the remediation cap, and reserves only the step's reboot-class slot.
// Without this split, releasing and re-acquiring the target slot between steps
// let MaxConcurrentRemediations cap concurrent steps instead of concurrent
// remediations. A non-nil error is always *Denial.
func (g *Gate) AllowHeld(target types.Target, action types.ActionType) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if denial := g.heldDenialLocked(targetKey(target), action); denial != nil {
		return denial
	}
	if isRebootClass(action) {
		g.reboots[targetKey(target)]++
	}
	return nil
}

// WouldAllow is what Allow would answer now. It reserves nothing, so only
// Allow admits a step.
func (g *Gate) WouldAllow(target types.Target, action types.ActionType) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if denial := g.firstDenialLocked(targetKey(target), action); denial != nil {
		return denial
	}
	return nil
}

// WouldAllowHeld is what AllowHeld would answer now. It reserves nothing, so
// only AllowHeld admits a step.
func (g *Gate) WouldAllowHeld(target types.Target, action types.ActionType) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if denial := g.heldDenialLocked(targetKey(target), action); denial != nil {
		return denial
	}
	return nil
}

// firstDenialLocked is Allow's denial, or nil. Called with g.mu held.
func (g *Gate) firstDenialLocked(key string, action types.ActionType) *Denial {
	if denial := g.stepDenialLocked(key, action); denial != nil {
		return denial
	}
	if g.uncounted {
		return &Denial{Kind: DenialConcurrency, Reason: uncountedReason, Cap: CapUncounted}
	}
	if g.active[key] == 0 && len(g.active) >= g.limits.MaxConcurrentRemediations {
		return &Denial{Kind: DenialConcurrency,
			Reason: fmt.Sprintf("concurrency limit reached (%d targets in remediation)", len(g.active)),
			Cap:    CapRemediations, Limit: g.limits.MaxConcurrentRemediations}
	}
	return nil
}

// heldDenialLocked is AllowHeld's denial, or nil. Called with g.mu held.
func (g *Gate) heldDenialLocked(key string, action types.ActionType) *Denial {
	if denial := g.stepDenialLocked(key, action); denial != nil {
		return denial
	}
	if g.uncounted && isRebootClass(action) {
		return &Denial{Kind: DenialConcurrency, Reason: uncountedReason, Cap: CapUncounted}
	}
	return nil
}

// uncountedReason is the denial while the gate's counts are known to be short.
const uncountedReason = "the remediations already in progress are not counted yet: this controller could not read them from the workflow store when it took the lead"

// SetUncounted marks the gate's counts as short of the remediations in
// progress (true) or complete again (false). While they are short, Allow
// admits no new remediation and AllowHeld no reboot-class step, because
// neither cap can be checked; other steps of a remediation that already holds
// its slot still run.
func (g *Gate) SetUncounted(uncounted bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.uncounted = uncounted
}

// Uncounted reports whether the gate's counts are marked short.
func (g *Gate) Uncounted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.uncounted
}

// stepDenialLocked evaluates the per-step admission checks shared by Allow and
// AllowHeld. Called with g.mu held; returns the denial, or nil when the step
// is admitted.
func (g *Gate) stepDenialLocked(key string, action types.ActionType) *Denial {
	if g.paused {
		return &Denial{Kind: DenialGlobalPause, Reason: "system is paused"}
	}
	if until, ok := g.cooldownUntil[key+"|"+string(action)]; ok && g.now().Before(until) {
		return &Denial{Kind: DenialCooldown, Reason: fmt.Sprintf("cooldown until %s for %s on %s", until.Format(time.RFC3339), action, key)}
	}
	if isRebootClass(action) && g.reboots[key] == 0 && len(g.reboots) >= g.limits.MaxConcurrentReboots {
		return &Denial{Kind: DenialConcurrency, Reason: fmt.Sprintf("reboot concurrency limit reached (%d in progress)", len(g.reboots)),
			Cap: CapReboots, Limit: g.limits.MaxConcurrentReboots}
	}
	return nil
}

// OccupyRemediation unconditionally reserves a target's remediation slot,
// bypassing every admission check (pause, cooldown, limits). It exists for one
// caller: rebuilding the gate's occupancy from durable state on leadership
// acquisition, so MaxConcurrentRemediations stays an invariant across a leader
// failover. A new leader that started with empty slots would admit
// remediations past the cap while agents were still running leased destructive
// actions the previous leader had admitted. Each occupied slot is released by
// ReleaseRemediation when its incident terminalizes, exactly like a slot
// reserved by Allow.
func (g *Gate) OccupyRemediation(target types.Target) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active[targetKey(target)]++
}

// OccupyStep unconditionally reserves the reboot-class slot for a recovered
// in-flight step (rebuild-on-leadership only; a no-op for non-reboot actions).
// Released by StepDone when the recovered incident leaves EXECUTING.
func (g *Gate) OccupyStep(target types.Target, action types.ActionType) {
	if !isRebootClass(action) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reboots[targetKey(target)]++
}

// StepDone releases the per-step reservation of a matching Allow/AllowHeld —
// the reboot-class slot — and records the action's cooldown. The target's
// remediation slot stays held until ReleaseRemediation: releasing it here,
// between steps, is what reduced MaxConcurrentRemediations to a per-step cap.
func (g *Gate) StepDone(target types.Target, action types.ActionType, cooldown time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := targetKey(target)
	if isRebootClass(action) && g.reboots[key] > 0 {
		if g.reboots[key]--; g.reboots[key] == 0 {
			delete(g.reboots, key)
		}
	}
	if cooldown > 0 {
		g.cooldownUntil[key+"|"+string(action)] = g.now().Add(cooldown)
	}
	g.pruneCooldownsLocked()
	if cooldown > 0 {
		persistCtx, cancel := boundedStateContext(context.Background())
		g.persistLocked(persistCtx)
		cancel()
	}
}

// Done fully releases one admitted action: its per-step reservation and its
// target's remediation slot, in one call. It is StepDone followed by
// ReleaseRemediation, for callers whose remediation is a single admitted
// action. The controller's step lifecycle keeps the two apart: StepDone at
// step end, ReleaseRemediation when the incident terminalizes.
func (g *Gate) Done(target types.Target, action types.ActionType, cooldown time.Duration) {
	g.StepDone(target, action, cooldown)
	g.ReleaseRemediation(target)
}

// ReleaseRemediation releases the target's remediation slot reserved by Allow
// (or OccupyRemediation). Slots are refcounted: the target frees its slot only
// when every incident remediating it has released, so one incident finishing
// cannot release a slot another incident on the same target still holds.
func (g *Gate) ReleaseRemediation(target types.Target) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := targetKey(target)
	if g.active[key] > 0 {
		if g.active[key]--; g.active[key] == 0 {
			delete(g.active, key)
		}
	}
}

// RecordCooldown notes a cooldown for the (target, action) pair without
// touching concurrency slots. Use it when the cooldown is decided at a point
// that holds no reservation (for example when an incident resolves after its
// steps already released their slots).
func (g *Gate) RecordCooldown(target types.Target, action types.ActionType, cooldown time.Duration) {
	if cooldown <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cooldownUntil[targetKey(target)+"|"+string(action)] = g.now().Add(cooldown)
	g.pruneCooldownsLocked()
	persistCtx, cancel := boundedStateContext(context.Background())
	g.persistLocked(persistCtx)
	cancel()
}

// Cooldown is a cooldown read back from the store: the pair of target and
// action may not run again before Until.
type Cooldown struct {
	Target types.Target
	Action types.ActionType
	Until  time.Time
}

// RestoreCooldowns keeps the cooldowns that resolutions recorded in the store
// started, so a cooldown whose write was lost, or never made because the
// process ended first, holds after a restart. A cooldown that already ended
// is dropped, and one that ends later than the restored one stays.
func (g *Gate) RestoreCooldowns(cooldowns []Cooldown) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, changed := g.now(), false
	for _, c := range cooldowns {
		key := targetKey(c.Target) + "|" + string(c.Action)
		if !c.Until.After(now) {
			continue
		}
		if held, ok := g.cooldownUntil[key]; ok && !held.Before(c.Until) {
			continue
		}
		g.cooldownUntil[key], changed = c.Until, true
	}
	if !changed {
		return
	}
	g.pruneCooldownsLocked()
	persistCtx, cancel := boundedStateContext(context.Background())
	g.persistLocked(persistCtx)
	cancel()
}

// CooldownRemaining reports how long the (target, action) pair remains in
// cooldown; zero means it may run now.
func (g *Gate) CooldownRemaining(target types.Target, action types.ActionType) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.cooldownUntil[targetKey(target)+"|"+string(action)]
	if !ok {
		return 0
	}
	if remaining := until.Sub(g.now()); remaining > 0 {
		return remaining
	}
	return 0
}

// pruneCooldownsLocked drops expired cooldown entries so the map does not
// grow without bound over months of operation. Called with g.mu held.
func (g *Gate) pruneCooldownsLocked() {
	now := g.now()
	for key, until := range g.cooldownUntil {
		if !now.Before(until) {
			delete(g.cooldownUntil, key)
		}
	}
}

// isRebootClass delegates to the action registry so the reboot-class set lives
// in one place with the rest of each action's facts.
func isRebootClass(a types.ActionType) bool {
	return actionreg.IsRebootClass(a)
}

// targetKey is the identity the gate counts, refcounts and cools down by. Two
// incidents about the SAME target deliberately share one slot — the cap is a
// cap on targets in remediation, not on incidents — so this function must not
// map two DIFFERENT devices onto one key.
//
// It used to, and the day two unattributed GPUs on one node stopped collapsing
// into a single incident, that started to matter. With no UUID the key was the
// bare node, so a PCIe switch failure — eight cards falling off one node's bus,
// the classic correlated fault — produced eight incidents that all shared one
// key. Each was then admitted by the refcount as though it were another action
// on the same device, and MaxConcurrentRemediations, which the operator sets
// precisely to bound this, never fired. A correlated multi-device failure is
// exactly when a blast-radius cap most needs to hold.
//
// The bus address is the device identity available before a UUID is, which is
// the whole reason it is on the Target. Using it here also makes the release
// after a promotion precise: releasing the old key used to decrement a count
// siblings were sharing.
//
// A target with neither a UUID nor an address is node-scoped, and still keys to
// the node alone — unchanged.
func targetKey(t types.Target) string {
	if t.PCIAddr != "" {
		// A later signal can promote this target from PCI-only to a UUID without
		// changing the physical device. Keep the gate under that immutable
		// identity, rather than moving a reservation after a transaction commits.
		return t.Node + "/pci:" + types.NormalizePCIAddress(t.PCIAddr)
	}
	if t.IsGPU() {
		return t.Node + "/" + t.GPUUUID
	}
	return t.Node
}
