// SPDX-License-Identifier: Apache-2.0

// Package controller wires the kubeneuron-controller: signal ingestion,
// incident lifecycle, playbook execution through safety gates, approvals,
// and notifications. See docs/design.md for the full remediation flow.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/diagredact"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Controller is the control-plane brain.
type Controller struct {
	trainingRoutes   trainingRouteCache
	approvalRetry    approvalRedelivery
	successorNotices successorNotices
	pendingNotices   pendingNoticeSchedule
	store            store.Store
	sink             store.EventSink
	gate             *safety.Gate
	flap             *safety.FlapDetector
	platform         platform.Platform
	actuator         actuator.Actuator
	notifier         notify.Notifier
	log              *slog.Logger

	signals        chan types.Signal
	droppedSignals atomic.Uint64
	// criticalEnqueueWait and poolReadTimeout replace the constants of the
	// same name when set; they are fields only so tests can shorten them.
	criticalEnqueueWait time.Duration
	poolReadTimeout     time.Duration
	eventOutbox         store.EventOutbox
	eventWake           chan struct{}
	// interruptionWake runs the interruption pass at once when the cloud's
	// interruption queue delivers a notice.
	interruptionWake chan struct{}
	eventWorkerID    string

	// inFlight tracks incidents whose current step is executing in its own
	// goroutine, so the reconcile tick never double-drives them.
	inFlightMu sync.Mutex
	inFlight   map[string]bool

	// background counts the goroutines that Run and its walk start: the walk
	// itself, the janitors, the receiver of the cloud's notices and the
	// steps. Run waits for them.
	background sync.WaitGroup

	// policyAssessed remembers, per incident, the last policy-scope
	// assessment in the audit trail: the denial text, or "" once recovery is
	// available again. Absent means not loaded yet. It keeps those rows
	// exact without reading the trail on every tick.
	addFirst    addFirstChecks
	removeFirst addFirstChecks
	poolMarks   poolMarks
	// removeFirstPools serializes the check for an open plan on a pool with
	// the write of a new one.
	removeFirstPools sync.Mutex
	// held are the notes of remove-first resizes held in each pool.
	held heldResizeNotes
	// refusals are the last add-first capacity refusals in each pool.
	refusals       capacityRefusals
	successorPoll  time.Duration // zero: defaultSuccessorPoll
	holdDispatches sync.Map      // incident IDs with a notification assessment or dispatch in progress
	// untouched is when the pool first showed the recorded add-first or
	// remove-first delete of an incident's operation untouched, without a
	// reading since that did not.
	untouched sync.Map
	// unsavedHandovers are, per incident, the hand-over of its replacement
	// to an operator that the store did not take (see retryUnsavedHandover).
	unsavedHandovers sync.Map
	// nodeMarks is, per open incident, the janitor's last record of a live
	// read that found no Node of its name (see nodeMark).
	nodeMarks        sync.Map
	policyAssessedMu sync.Mutex
	policyAssessed   map[string]string
	// successorRetries remembers, per incident, the detail of the last
	// successor-retrying record, so a failed retry does not read the trail.
	successorRetriesMu sync.Mutex
	successorRetries   map[string]string

	// interruptions remembers the interruption notices already recorded.
	interruptions interruptionState

	// logOnce suppresses repeated explanations of conditions that persist.
	//
	// Keyed strings, ONE map, and bounded — because the keys include node
	// names. This control plane replaces nodes, so node names are not a
	// bounded set: an unbounded map keyed by them grows for the life of the
	// process, which is the exact argument that removed the `node` label from
	// kubeneuron_workloads_evicted_total. Losing a suppression entry costs one
	// repeated log line; the alternative costs memory forever.
	logOnce *lru
	// holds records why an incident waits at a hold, one row per hold.
	holds holdTrail
	// facts keeps what a pass has read from the trails of open incidents.
	facts passFacts
	// turns bounds the provider checks of waiting incidents in one pass.
	turns checkTurns
	// janitorTurns spaces the failed calls of the janitors, which run beside
	// the reconcile walk: they have a time and waits of their own.
	janitorTurns checkTurns
	// firstReports is each node's last agent report when Run started.
	firstReports firstReports
	// inventory is what the Kubernetes inventory sync last wrote.
	inventory inventorySync
	// health is the confirmation state of the accelerator health signals.
	health healthSignals
	// journal is the journal label state: mount failures and the reason
	// each node has no journal.
	journal journalLabels
	// agentSignalSources, when set, replaces the controller's own
	// AgentSignalSources; tests set it.
	agentSignalSources func(node string) []types.AgentSignalSource

	// armingHoldSince records when each incident FIRST hit the
	// arming-in-flight hold (in scope, agent freshly unarmed). The
	// propagation grace is measured from this first observation — never from
	// StateChangedAt, which pre-ages during pauses, maintenance windows, and
	// playbook cooldowns that hold an incident in EVALUATING without
	// touching it, and would make the very first arming check "expire" a
	// grace that never ran. Entries are cleared on an armingProceed verdict
	// for an agent-destructive step and on every committed state transition,
	// so the map cannot leak. In-memory is a deliberate trade: a controller
	// restart or failover mid-hold restarts the grace (bounded at one extra
	// grace per restart) — a durable anchor would re-import the F1 hazard
	// of measuring time the check never observed.
	armingHoldMu    sync.Mutex
	armingHoldSince map[string]time.Time

	// recoveredSlots holds the per-step (reboot-class) gate occupancy seeded on
	// leadership acquisition from durable EXECUTING incidents (see
	// RebuildGateOccupancy). Each entry is released exactly once — the first
	// time its incident leaves EXECUTING — so the reserved step slot is handed
	// back as recovery re-admits or closes it. The incident's REMEDIATION slot
	// has no in-memory tracking at all: ownership is the durable
	// Incident.RemediationSlotHeld bit, written atomically with the EXECUTING
	// and halting transitions.
	//
	recoveredMu    sync.Mutex
	recoveredSlots map[string]recoveredSlot

	// gateCountMu orders a rebuild's seeding of remediation slots against
	// the halting releases. While the gate is uncounted, a halting release
	// finds no slot to free; releasedUncounted keeps the incident's ID so a
	// later rebuild, whose listing may still show the incident holding its
	// slot, does not seed a slot nothing would release.
	gateCountMu       sync.Mutex
	releasedUncounted map[string]bool

	// reconcileEvery paces the walk; set before Run only, never reloaded.
	reconcileEvery time.Duration

	// runtime is the current immutable RuntimeConfig snapshot (never nil);
	// runtimeMu serializes read-modify-write installs (the reloader vs the
	// per-field test hooks). See runtimeconfig.go.
	runtime   atomic.Pointer[RuntimeConfig]
	runtimeMu sync.RWMutex

	// dispatchMu is the final fence between an agent polling the durable queue
	// and an operator emergency stop. NextAction holds its read side through
	// the claim; a pause or a DryRun transition holds the write side while it
	// tombstones undelivered work. This gives the stop lever a real linearization
	// point instead of merely changing what future reconciles might enqueue.
	dispatchMu sync.RWMutex

	// holdsLease says whether this process holds the leader Lease; nil means
	// it always does, as without leader election. See ConfigureLease.
	holdsLease func() bool

	// pinnedEvidence holds the accelerator evidence captured when an incident
	// quiesced the vendor stack, keyed by incident ID. See pinAcceleratorEvidence.
	pinnedEvidenceMu sync.Mutex
	pinnedEvidence   map[string]pinnedAcceleratorEvidence

	// cordonReported remembers which stuck cordons have been announced.
	cordonReported cordonReportedKeys
	// failedReleases counts failed hold releases and refused cleanup attempts.
	failedReleases failedReleases

	// firstJanitorPass is closed when this process completes its first janitor
	// pass. See FirstJanitorPass.
	firstJanitorPass     chan struct{}
	firstJanitorPassOnce sync.Once
	// janitorGaps holds what the janitor passes could not read.
	janitorGaps janitorGaps

	cloudAssessmentMu  sync.Mutex
	cloudAssessments   map[string]*cloudAssessment
	cloudWarnMu        sync.Mutex
	cloudWarnings      map[[2]string]cloudWarning
	cloudWarningsSwept time.Time
	// poolWarnings is the reason last logged for each pool check that
	// failed, by cloud, pool and check.
	poolWarnMu   sync.Mutex
	poolWarnings map[[3]string]string

	// providerHolds is what this controller knows of each incident's
	// provider hold: read from the incident's audit when it enters the hold,
	// kept while the hold is checked (provider_hold.go).
	providerHoldMu    sync.Mutex
	providerHolds     map[string]*providerHoldState
	providerHoldSwept time.Time

	// unreadTrails are the steps held because the audit trail could not be
	// read before a checkpoint request, by incident (checkpoint_step.go).
	unreadTrailMu sync.Mutex
	unreadTrails  map[string]unreadTrail

	// checkpointNow and checkpointPoll are the clock and the observation pace
	// of the checkpoint coordination pre-phase (checkpoint.go). Both are nil /
	// zero in production, meaning the wall clock and the default interval;
	// tests set them so a bounded wait can be driven without sleeping through
	// it.
	checkpointNow  func() time.Time
	checkpointPoll time.Duration
	// checkpointStamps is what this process knows of the checkpoint requests
	// and notices on workloads (checkpoint_clear.go).
	checkpointStamps checkpointStamps

	// signalNodeRead runs after ingest read a signal's Node, or skipped the
	// read, and before the transaction that takes the signal. It is nil in
	// production; tests change an incident in between.
	signalNodeRead func()

	// operations owns the durable product workflows.  It is nil only
	// for legacy/out-of-tree stores that do not implement OperationalStore;
	// their API surface fails closed instead of keeping workflow state in
	// process memory.
	operations *operations.Manager

	inventoryWake       chan struct{}
	inventoryDiagnostic func(context.Context) (string, error)
	// runtimeClassDiagnostic says why agent Pods do not run with the
	// RuntimeClass the owner named, and on how many nodes where it counts.
	runtimeClassDiagnostic func(context.Context) (string, int, error)
	firstAlert             firstAlertRecord
	published              publishedConfig
	configReload           configReload
	pauseSetWrite          pauseSetWrite
	retention              configuredRetention

	// agentGPUAccess reads agentGPUAccessDiagnostic of the agent DaemonSet;
	// gpuAccess is its last reading (see agentGPUAccessReason).
	agentGPUAccess func(context.Context) (string, error)
	gpuAccess      atomic.Pointer[gpuAccessReading]

	// agentStartRefusals reads, per node, why its agent does not start;
	// startRefusals is its last reading, renewed under startRefusalsMu (see
	// agentStartRefusedNodes).
	agentStartRefusals func(context.Context) (map[string]string, error)
	startRefusalsMu    sync.Mutex
	startRefusals      *startRefusalReading

	// nodeAgentPods reads the live agent Pods of one node, or of the whole
	// installation for the shared check in a pass.
	nodeAgentPods nodeAgentPodsReader

	// agentData marks the nodes where the installation's agent ran (see
	// ConfigureAgentDataMarks).
	agentData agentDataMarks

	// nodePauses is the node pause set this process last wrote to the store
	// (see ApplyNodeConfigs); nil until the first write.
	nodePauses atomic.Pointer[map[string]bool]
}

// SetSignalCatalog installs the declarative signal-override catalog.
func (c *Controller) SetSignalCatalog(catalog *detect.Catalog) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Catalog = catalog })
}

// ApplyNodeConfigs persists per-node desired state: the listed paused nodes
// become the complete pause set (the walk consults it before every step).
func (c *Controller) ApplyNodeConfigs(ctx context.Context, configs []config.NodeConfig) error {
	var paused []string
	for _, n := range configs {
		if n.Paused {
			paused = append(paused, n.NodeName)
		}
	}
	if err := c.store.ApplyNodeConfigPauses(ctx, paused); err != nil {
		// The new pauses hold at once; a lifted one holds until written.
		if prev := c.nodePauses.Load(); prev != nil {
			held := map[string]bool{}
			for n := range *prev {
				held[n] = true
			}
			for _, n := range paused {
				held[n] = true
			}
			c.nodePauses.Store(&held)
		}
		return err
	}
	set := make(map[string]bool, len(paused))
	for _, n := range paused {
		set[n] = true
	}
	c.nodePauses.Store(&set)
	if len(paused) > 0 {
		c.log.Warn("nodes paused by GPUNodeConfig", "nodes", paused)
	}
	return nil
}

// SetMaintenanceWindows installs the maintenance windows the walk consults;
// execution holds while a window covering the target node is active.
func (c *Controller) SetMaintenanceWindows(windows []config.MaintenanceWindow) {
	windows = append([]config.MaintenanceWindow(nil), windows...)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Windows = windows })
}

// SetEngine swaps the playbook engine in place. Config changes reload the
// engine here instead of rolling the controller Deployment: under leader
// election a rolling update deadlocks (only the leader is Ready, so a new pod
// can never become Ready to retire the old one), which left config changes
// unable to take effect at all.
func (c *Controller) SetEngine(engine *playbook.Engine) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Engine = engine })
}

// currentEngine returns the LIVE engine (unpinned). Reconcile-path reads use
// c.runtimeConfig(ctx).Engine so they observe the snapshot pinned for their
// advance; this accessor remains for callers with no call-tree pin.
func (c *Controller) currentEngine() *playbook.Engine {
	return c.runtime.Load().Engine
}

// SetQuiesceForbiddenHolders installs the process names whose presence on a node
// forbids a per-device reset there. See the CRD field of the same name: some
// processes hold the GPU and must not be stopped, and declaring them turns a
// reset into an early refusal rather than a cordoned node and a late failure.
func (c *Controller) SetQuiesceForbiddenHolders(names []string) {
	names = append([]string(nil), names...)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.QuiesceForbidden = names })
}

func (c *Controller) forbiddenHolders(ctx context.Context) []string {
	return c.runtimeConfig(ctx).QuiesceForbidden
}

// SetDestructiveNodeSelector installs the compiled
// spec.safety.destructiveExecution.nodeSelector — the declared blast radius.
// On an Enabled install the controller refuses to run a destructive platform
// step (cordon, drain, evict, recycle/replace) against a node whose labels do
// not match it, so the confinement the agent DaemonSet already has covers the
// controller path too. An empty selector disables the check (every other
// execution mode is globally dry-run, so nothing executes anyway).
func (c *Controller) SetDestructiveNodeSelector(selector map[string]string) {
	var copied map[string]string
	if len(selector) > 0 {
		copied = make(map[string]string, len(selector))
		for k, v := range selector {
			copied[k] = v
		}
	}
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.DestructiveSelector = copied })
}

func (c *Controller) destructiveNodeSelector(ctx context.Context) map[string]string {
	return c.runtimeConfig(ctx).DestructiveSelector
}

// SetAcceleratorRuntimeProfiles installs the server-owned runtime contracts
// consulted before a physical NVIDIA reset. These profiles only narrow what a
// ready agent may do; they never change the global execution mode. An empty
// set is intentional default-deny for accelerator remediation.
func (c *Controller) SetAcceleratorRuntimeProfiles(profiles []config.AcceleratorRuntimeProfile) error {
	if err := ValidateAcceleratorRuntimeProfiles(profiles); err != nil {
		return err
	}
	profiles = append([]config.AcceleratorRuntimeProfile(nil), profiles...)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) {
		rc.AcceleratorProfiles = profiles
		rc.profilesApplied = true
	})
	return nil
}

// ValidateAcceleratorRuntimeProfiles performs the non-mutating half of profile
// installation. Runtime reload validates before its only fallible store write,
// so a failed reload cannot expose any part of a new configuration.
func ValidateAcceleratorRuntimeProfiles(profiles []config.AcceleratorRuntimeProfile) error {
	seen := make(map[string]struct{}, len(profiles))
	for _, profile := range profiles {
		if err := profile.Validate(); err != nil {
			return err
		}
		if _, duplicate := seen[profile.Name]; duplicate {
			return fmt.Errorf("duplicate accelerator runtime profile %q", profile.Name)
		}
		seen[profile.Name] = struct{}{}
	}
	return nil
}

// criticalEnqueueWait bounds how long a critical signal may block its
// ingestion goroutine waiting for queue space before it is counted dropped.
const criticalEnqueueWait = 2 * time.Second

// poolReadTimeout bounds one provider read the pool checks make for a node.
const poolReadTimeout = 10 * time.Second

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// actionLeaseDuration is the minimum lease for actions without an explicit
// timeout. The store extends a claim to cover any declared action timeout;
// lease renewal is a later protocol extension.
const actionLeaseDuration = time.Hour

// eventOutboxLeaseDuration bounds recovery after a controller dies while an
// event is being classified. Raw events are already durable at this point;
// the lease merely serializes their asynchronous hand-off to the signal
// queue.
const eventOutboxLeaseDuration = 30 * time.Second

const eventOutboxDrainLimit = 64

// New assembles a controller.
func New(
	st store.Store,
	sink store.EventSink,
	engine *playbook.Engine,
	gate *safety.Gate,
	flap *safety.FlapDetector,
	plat platform.Platform,
	act actuator.Actuator,
	notifier notify.Notifier,
	log *slog.Logger,
) *Controller {
	// A nil gate is observation-only.  Seed the runtime snapshot as DryRun in
	// that case: no caller may accidentally turn a controller built without a
	// safety gate into a live executor.
	limits := safety.Limits{DryRun: true}
	if gate != nil {
		limits = gate.Limits()
	}
	c := &Controller{
		store:            st,
		sink:             sink,
		gate:             gate,
		flap:             flap,
		platform:         plat,
		actuator:         act,
		notifier:         notifier,
		log:              log,
		signals:          make(chan types.Signal, 256),
		eventWake:        make(chan struct{}, 1),
		interruptionWake: make(chan struct{}, 1),
		inventoryWake:    make(chan struct{}, 1),
		eventWorkerID:    fmt.Sprintf("controller-%d", time.Now().UnixNano()),
		inFlight:         map[string]bool{},
		// Sized well past any real fleet's distinct (condition, node) pairs, so
		// eviction is a backstop rather than something a normal install meets.
		logOnce:          newLogOnce(4096),
		armingHoldSince:  map[string]time.Time{},
		recoveredSlots:   map[string]recoveredSlot{},
		reconcileEvery:   defaultReconcileInterval,
		firstJanitorPass: make(chan struct{}),
	}
	c.runtime.Store(&RuntimeConfig{
		SafetyLimits: &limits,
		Engine:       engine,
		VerifyQuiet:  defaultVerifyQuietWindow,
		ApprovalTTL:  defaultApprovalTTL,
	})
	if outbox, ok := sink.(store.EventOutbox); ok {
		c.eventOutbox = outbox
	}
	if resources, ok := st.(store.OperationalStore); ok {
		c.operations = operations.New(operations.Options{
			HealthCheckStopReason:           c.healthCheckStopReason,
			Resources:                       resources,
			Workflow:                        st,
			BuildSnapshot:                   c.BuildOperatorDecisionSnapshot,
			ListNodes:                       c.Nodes,
			CreateIncident:                  c.CreateIncidentFromSimulation,
			GetIncident:                     c.store.GetIncident,
			AutonomyMaintenanceWindowActive: c.autonomyMaintenanceWindowActive,
			BuildRuntimeContractCoverage:    c.BuildRuntimeContractCoverage,
			BuildTopology:                   c.BuildTopologyClassification,
			NodeInCluster:                   c.NodeInCluster,
			PublishedConfigNotLoaded:        c.publishedConfigNotLoaded,
			Logger:                          c.log,
		})
	}
	return c
}

// SetReconcileInterval overrides the reconcile tick (tests, dev).
func (c *Controller) SetReconcileInterval(d time.Duration) {
	if d > 0 {
		c.reconcileEvery = d
	}
}

// FirstJanitorPass is closed once the janitors have completed their first pass
// in this process. Store retention waits for it, so a cordon left by an incident
// that resolved while the controller was down is released by the janitor
// before retention can prune the row that explains it.
func (c *Controller) FirstJanitorPass() <-chan struct{} { return c.firstJanitorPass }

func (c *Controller) sawFirstJanitorPass() bool {
	select {
	case <-c.firstJanitorPass:
		return true
	default:
		return false
	}
}

// StopTimeout is how long Run waits, once its context ended, for the
// goroutines it started. It is one of the waits of the controller's exit,
// which together stay well inside the time its Pod gets to stop. A leader
// that gives the Lease up has less: its lock ends the process earlier.
// part of the exit-time sum in TestExitEndsWellBeforeThePodIsKilled
const StopTimeout = 8 * time.Second

// waitBackground waits up to StopTimeout for the goroutines Run started, the
// walk among them. Most end with their context. What they do on purpose after
// it ended, such as the record of a delete the cloud accepted, would be cut
// off if the process ended first.
func (c *Controller) waitBackground() {
	done := make(chan struct{})
	go func() {
		c.background.Wait()
		close(done)
	}()
	timeout := time.NewTimer(StopTimeout)
	defer timeout.Stop()
	select {
	case <-done:
	case <-timeout.C:
		c.log.Warn("work in progress did not end in time; stopping without it", "waited", StopTimeout.String())
	}
}

// Run starts the reconcile loop and blocks until ctx is done and the
// goroutines it started ended, for which it waits up to StopTimeout. The loop
// is one of them: a pass can be inside a call that does not end with ctx, and
// Run then returns without it.
func (c *Controller) Run(ctx context.Context) error {
	c.background.Go(func() { c.runWalk(ctx) })
	<-ctx.Done()
	c.waitBackground()
	return nil
}

// runWalk is the reconcile loop: the walk over the open incidents, and the
// signals and stored events that arrive between two passes.
func (c *Controller) runWalk(ctx context.Context) {
	tick := time.NewTicker(c.reconcileEvery)
	defer tick.Stop()
	outboxTick := time.NewTicker(eventOutboxLeaseDuration)
	defer outboxTick.Stop()
	// Before the first reconcile, rebuild the safety gate's occupancy from the
	// durable EXECUTING incidents so the concurrency caps hold across a leader
	// failover (see RebuildGateOccupancy). A store error does not block the
	// walk: the gate admits no new remediation and no reboot-class step until
	// a later reconcile pass has counted the ones in progress.
	c.countGate(ctx)
	// Drain once before waiting for new input so a restart resumes events that
	// were archived before the previous controller process died.
	c.drainEventOutbox(ctx)
	// The store may have changed under another leader: record and sweep the
	// node inventory afresh.
	c.inventory.reset()
	c.health.reset()
	c.holds.reset()
	c.facts.reset()
	c.turns.reset()
	c.janitorTurns.reset()
	c.firstReports.reset()
	if _, err := c.firstReport(ctx, ""); err != nil {
		c.log.Warn("cannot read the last reports of the agents; the first check that needs them reads them again", "err", stepLogError(err))
	}
	// Janitors run on their own goroutine, NOT the walk thread. They are
	// idempotent reconcilers that talk only to the store and the platform, and
	// they can legitimately block on slow externals (an unresponsive agent's
	// bounded restore wait, apiserver calls) — which previously stretched every
	// reconcile tick and delayed signal draining exactly when a fleet event
	// made the janitors busiest. Walk-vs-janitor writes to the same incident
	// are already safe: janitors skip inFlight incidents and every store write
	// is guarded by optimistic versioning, so a racing update degrades to one
	// side's ErrConflict and a retry next tick.
	c.background.Go(func() { c.runJanitors(ctx) })
	if q, ok := c.platform.(cloudInterruptionQueue); ok && q.CloudInterruptionQueueConfigured() {
		c.background.Go(func() { c.receiveCloudInterruptions(ctx, q) })
	}
	for {
		select {
		case <-ctx.Done():
			return
		case sig := <-c.signals:
			if err := c.ingest(ctx, sig); err != nil {
				c.log.Error("signal ingestion failed", "err", err, "class", sig.Class, "node", sig.Target.Node)
			}
		case <-tick.C:
			c.reconcile(ctx)
		case <-c.eventWake:
			c.drainEventOutbox(ctx)
		case <-outboxTick.C:
			c.drainEventOutbox(ctx)
		}
	}
}

func (c *Controller) reconcileNodeHolds(ctx context.Context) (bool, bool) {
	// Snapshot the counts before the platform can take its node snapshot.
	pending := c.failedReleases.pendingHolds()
	if snapshots, ok := c.platform.(interface {
		WithJanitorNodeSnapshot(context.Context) (context.Context, error)
	}); ok {
		snapshot, err := snapshots.WithJanitorNodeSnapshot(ctx)
		if err != nil {
			c.log.Warn("listing nodes for cordon and taint reconciliation failed", "err", err)
			c.janitorGaps.missed("nodes", stepLogError(err))
			return false, false
		}
		ctx = snapshot
	}
	var recorded map[string][]string
	if snapshot, ok := c.platform.(interface {
		SnapshotDegradedOwners(context.Context) map[string][]string
	}); ok {
		recorded = snapshot.SnapshotDegradedOwners(ctx)
	}
	if !c.reconcileListedCordons(ctx, pending) {
		return false, false
	}
	return true, c.reconcileTaintSnapshot(ctx, recorded)
}

// runJanitors drives the background reconcilers until ctx ends: monitoring
// that a playbook switched off must come back even when the playbook never
// reaches its restore step, a node a playbook cordoned must not stay out of
// service because the playbook died before uncordoning it, a degraded-node
// taint must not outlive the incident that placed it, incidents on deleted
// nodes must be closed as replaced, an agent-down incident must not wait for
// an agent that the agent selector took off its node nor stay open once its
// agent reports again, a closed incident must not keep the repair of its
// node from the incidents after it, and its checkpoint request must not stay
// on a workload. Each reads the cluster's own residue rather than this
// process's memory, so recovery survives a restart.
func (c *Controller) runJanitors(ctx context.Context) {
	tick := time.NewTicker(c.reconcileEvery)
	defer tick.Stop()
	for {
		// One pinned configuration snapshot per janitor pass, exactly like
		// the walk pins one per advance: a pass must never observe mixed
		// generations across its loop.
		c.janitorPass(c.pinRuntimeConfig(ctx))
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				break wait
			case <-c.interruptionWake:
				// A notice from the cloud's queue: the deadline may be two
				// minutes away, so it is not left for the next pass.
				c.interruptionPass(c.pinRuntimeConfig(ctx))
			}
		}
	}
}

// janitorPass runs every janitor once.
func (c *Controller) janitorPass(ctx context.Context) {
	c.janitorTurns.begin()
	defer c.janitorTurns.end()
	ctx = withPassTurns(ctx, &c.janitorTurns)
	c.syncAcceleratorInventory(ctx)
	c.pollNodeHealth(ctx)
	c.restoreAbandonedAcceleratorStacks(ctx)
	cordonsSeen, taintsSeen := c.reconcileNodeHolds(ctx)
	c.reconcileJournalLabels(ctx)
	c.markAgentDataNodes(ctx)
	c.resolveIncidentsOnVanishedNodes(ctx)
	c.resolveAgentDownOffAgentNodes(ctx)
	c.resolveAgentDownOnReportingNodes(ctx)
	c.releaseRepairsOfClosedIncidents(ctx)
	c.pollInterruptions(ctx)
	stampsSeen := c.clearCheckpointStamps(ctx)
	stampsSeen = c.finishCheckpointCoordination(ctx) && stampsSeen
	// Retention waits for a pass that saw every cordon, taint and
	// checkpoint stamp. A pass that could not list them does not count.
	if cordonsSeen && taintsSeen && stampsSeen {
		c.firstJanitorPassOnce.Do(func() { close(c.firstJanitorPass) })
	} else {
		passMissed(ctx)
	}
	c.janitorGaps.passEnded()
	c.janitorTurns.walkedAll()
}

// interruptionPass polls the announced interruptions between two janitor
// passes. It comes to no other call, so no wait ends with it.
func (c *Controller) interruptionPass(ctx context.Context) {
	c.janitorTurns.begin()
	defer c.janitorTurns.end()
	c.pollInterruptions(withPassTurns(ctx, &c.janitorTurns))
}

// --- httpapi.Backend implementation ---

// HandleSignal implements httpapi.Backend. When the queue is full, a
// critical signal briefly blocks its ingestion goroutine for a chance to
// enqueue — silently losing e.g. an XID 79 during a signal storm is worse
// than bounded backpressure. Every loss is counted and logged with the
// running total so storms are visible, never silent.
func (c *Controller) HandleSignal(r *http.Request, sig types.Signal) {
	c.enqueueSignal(r, sig)
}

// IngestSignal is the durable Alertmanager path.  A webhook receives 2xx only
// after the incident state and audit mutation commit, so a full in-memory
// queue cannot turn an acknowledged critical signal into a silent loss. Agent
// event ingestion has its own durable outbox; direct local producers retain
// HandleSignal's bounded asynchronous path.
func (c *Controller) IngestSignal(ctx context.Context, sig types.Signal) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return c.ingest(ctx, sig)
}

// enqueueSignal adds a directly received signal to the bounded in-memory
// queue. It returns false when it could not be accepted; HTTP ingestion uses
// the return only for logging/metrics, while the durable outbox keeps the raw
// event leased for retry instead of treating that case as a loss.
func (c *Controller) enqueueSignal(r *http.Request, sig types.Signal) bool {
	select {
	case c.signals <- sig:
		return true
	default:
	}
	if sig.Severity == types.SeverityCritical {
		done := context.Background().Done()
		if r != nil {
			done = r.Context().Done()
		}
		t := time.NewTimer(orDefault(c.criticalEnqueueWait, criticalEnqueueWait))
		defer t.Stop()
		select {
		case c.signals <- sig:
			return true
		case <-done:
		case <-t.C:
		}
	}
	metrics.SignalsDropped.Inc()
	n := c.droppedSignals.Add(1)
	c.log.Error("signal queue full, dropping",
		"class", sig.Class, "node", sig.Target.Node, "severity", sig.Severity, "dropped_total", n)
	return false
}

// DroppedSignals reports how many signals were lost to queue overflow since
// start; the raw agent events behind them remain archived in the event sink.
func (c *Controller) DroppedSignals() uint64 { return c.droppedSignals.Load() }

// HandleAgentEvent implements httpapi.Backend: archive the raw event before
// acknowledging it, then classify and ingest it as a signal when actionable.
// If the archive is unavailable the caller receives a non-2xx response, so
// the agent keeps the event in its fsynced spool for retry. Replay duplicates
// (same EventID already archived) are dropped here so at-least-once delivery
// cannot double-count signals.
func (c *Controller) HandleAgentEvent(r *http.Request, ev types.AgentEvent) error {
	if c.sink == nil {
		return errors.New("event sink is not configured")
	}
	fresh, err := c.sink.WriteEvent(r.Context(), &ev)
	if err != nil {
		c.log.Error("event archival failed", "err", err)
		return fmt.Errorf("archive agent event: %w", err)
	}
	if !fresh {
		metrics.DuplicateEvents.Inc()
		c.log.Debug("duplicate agent event ignored", "event_id", ev.EventID, "node", ev.Node, "xid", ev.XID)
		return nil
	}
	if c.eventOutbox != nil {
		// The raw event and its workflow item are one transaction. A 2xx here
		// is therefore safe even if this controller exits before classification:
		// Run resumes the durable item on startup.
		select {
		case c.eventWake <- struct{}{}:
		default:
		}
		return nil
	}
	if sig, ok := c.agentEventSignal(r.Context(), ev); ok {
		c.HandleSignal(r, sig)
	}
	return nil
}

// drainEventOutbox commits durable event processing and its incident/audit
// mutation together. If the controller exits, either both are committed or
// the lease expires for a clean retry; no transient signal queue lies between
// the durable boundaries.
func (c *Controller) drainEventOutbox(ctx context.Context) {
	if c.eventOutbox == nil {
		return
	}
	for range eventOutboxDrainLimit {
		claimed, err := c.eventOutbox.ClaimNextEvent(ctx, c.eventWorkerID, eventOutboxLeaseDuration)
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		if err != nil {
			c.log.Error("event outbox claim failed", "err", err)
			return
		}
		if sig, ok := c.agentEventSignal(ctx, claimed.Event); ok {
			if err := c.ingestClaimedEvent(ctx, claimed, sig); err != nil {
				if !errors.Is(err, store.ErrEventLeaseLost) {
					c.log.Error("event outbox workflow failed", "err", err, "event_id", claimed.Event.EventID)
				}
				return
			}
			continue
		}
		// A non-actionable raw event must still be acknowledged durably; the
		// empty callback means only the outbox completion is committed.
		if err := c.eventOutbox.ProcessClaimedEvent(ctx, claimed.OutboxID, claimed.LeaseToken, func(store.Tx) error { return nil }); err != nil {
			if !errors.Is(err, store.ErrEventLeaseLost) {
				c.log.Error("event outbox completion failed", "err", err, "event_id", claimed.Event.EventID)
			}
			return
		}
	}
}

// RegisterNode implements httpapi.Backend. The controller, rather than the
// agent, is authoritative for the persisted heartbeat timestamp.
func (c *Controller) RegisterNode(r *http.Request, registration types.AgentRegistration) (types.AgentArming, error) {
	n := &types.Node{
		Name:          registration.Name,
		UID:           registration.NodeUID,
		GPUs:          registration.GPUs,
		BootID:        registration.BootID,
		AgentLastSeen: time.Now(),
	}
	// The tri-state mapping is deliberate: absent (a v1 registration, or an
	// old agent) is UNKNOWN, never a declared value in either direction.
	if registration.DestructiveArmed != nil {
		if *registration.DestructiveArmed {
			n.AgentArming = types.AgentArmingArmed
		} else {
			n.AgentArming = types.AgentArmingUnarmed
		}
	}
	if err := c.registerAgent(r.Context(), n); err != nil {
		c.log.Error("node registration failed", "err", err, "node", n.Name)
		return types.AgentArmingUnknown, err
	}
	c.notifyInventory()
	return c.servedArming(r.Context(), registration.Name), nil
}

// A heartbeat normally needs only the upsert. Do not replace an active
// registration on the strength of a delayed request for a different UID.
func (c *Controller) registerAgent(ctx context.Context, n *types.Node) error {
	if err := c.store.UpsertAgentRegistration(ctx, n); !errors.Is(err, store.ErrRegistrationChanged) {
		return err
	}
	old, err := c.store.GetNode(ctx, n.Name)
	if err != nil {
		return err
	}
	live, ok := c.platform.(liveNodeUIDReader)
	if !ok {
		return store.ErrRegistrationChanged
	}
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	uid, found, err := live.LiveNodeUID(readCtx, n.Name)
	if err != nil {
		return err
	}
	if !found || uid != n.UID {
		return store.ErrRegistrationChanged
	}
	if old.UID == n.UID {
		return c.store.UpsertAgentRegistration(ctx, n)
	}
	return c.store.ReplaceAgentRegistration(ctx, old.UID, n)
}

// servedArming answers whether one node's agent should arm its destructive
// executor: the compiled spec.safety.destructiveExecution.nodeSelector
// matched against the node's labels — the same computation the controller
// path's blast-radius confinement uses, so the two boundaries can never
// disagree about which nodes are in scope. Fail-closed on every uncertainty:
// no selector (not an Enabled install), unresolvable labels, or a non-match
// all answer unarmed; the next registration tick recovers a transient blip.
// A stale-armed window is inert by construction — destructive actions are
// dispatched by this same controller, which re-confines them at admission.
func (c *Controller) servedArming(ctx context.Context, node string) types.AgentArming {
	selector := c.runtimeConfig(ctx).DestructiveSelector
	if len(selector) == 0 {
		return types.AgentArmingUnarmed
	}
	labels, err := c.nodeLabelsForConfinement(ctx, node)
	if err != nil {
		return types.AgentArmingUnarmed
	}
	if labelsMatchSelector(selector, labels) {
		return types.AgentArmingArmed
	}
	return types.AgentArmingUnarmed
}

// HandleAcceleratorReport implements httpapi.AcceleratorReportBackend. The
// report is an authenticated, agent-owned observation; accepting it does not
// select a playbook, change an incident, or grant remediation permission. A
// controller without the durable report capability fails closed rather than
// acknowledging data it cannot retain for a later capability gate.
func (c *Controller) HandleAcceleratorReport(r *http.Request, report types.AgentAcceleratorReport) error {
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return errors.New("accelerator report store is not configured")
	}
	// An older agent puts a probe's or an adapter's text in its reasons;
	// the store keeps the reasons current agents write.
	types.NormalizeReadinessReasons(report.ReadinessReasons)
	if err := reports.UpsertAcceleratorReport(r.Context(), &report); err != nil {
		if !errors.Is(err, store.ErrStaleAcceleratorReport) {
			c.log.Error("accelerator report persistence failed", "err", err, "node", report.Node, "vendor", report.Vendor)
		}
		return err
	}
	c.notifyInventory()
	c.log.Debug("accelerator report persisted", "node", report.Node, "vendor", report.Vendor,
		"readiness", report.Readiness, "observed_at", report.ObservedAt)
	return nil
}

// NextAction implements httpapi.Backend: atomically claim the node's oldest
// normally available action, or only its compensating host restore during an
// emergency stop. The opaque claim token is returned only to the authenticated
// node and must accompany its result.
func (c *Controller) NextAction(r *http.Request, node string) (*types.QueuedAction, error) {
	c.dispatchMu.RLock()
	defer c.dispatchMu.RUnlock()
	bootID := r.Header.Get(types.AgentBootIDHeader)
	if c.dispatchStopReason() != "" {
		// A stop rejects all new remediation, but leaving a host whose GPU
		// stack KubeNeuron quiesced with monitoring disabled is not a safer
		// state. Do not claim normally and inspect the result: that would lease
		// a destructive action. The store performs the type filter atomically.
		restorative, ok := c.store.(store.RestorativeActionClaimer)
		if !ok {
			return nil, nil // out-of-tree stores remain fail-closed by default
		}
		queued, err := restorative.ClaimNextRestorativeAction(r.Context(), node, bootID, actionLeaseDuration)
		if err == store.ErrNotFound {
			return nil, nil
		}
		return queued, err
	}
	queued, err := c.store.ClaimNextAction(r.Context(), node, bootID, actionLeaseDuration)
	if err == store.ErrNotFound {
		return nil, nil
	}
	return queued, err
}

func (c *Controller) dispatchStopReason() decision.ReasonCode {
	// A controller intentionally built without a gate is an observation/test
	// seam, not a production remediation controller; preserve its legacy queue
	// behavior. Every runnable controller wires a gate and is fail-closed here.
	if c.gate == nil {
		return ""
	}
	if c.gate.Paused() {
		return decision.HealthCheckPaused
	}
	rc := c.runtime.Load()
	if rc != nil && rc.SafetyLimits != nil && rc.SafetyLimits.DryRun {
		return decision.HealthCheckDryRun
	}
	return ""
}

// healthCheckStopReason is why a Quick or Extended check on node is not
// given to its agent now: the installation's dispatch stop first, then a
// GPUNodeConfig that pauses the node.
func (c *Controller) healthCheckStopReason(ctx context.Context, node string) decision.ReasonCode {
	if reason := c.dispatchStopReason(); reason != "" || c.gate == nil {
		return reason
	}
	if c.nodePauseHolds(ctx, node) {
		return decision.HealthCheckNodePaused
	}
	return ""
}

// CompleteAction implements httpapi.Backend. The action must belong to the
// authenticated node; one node can never complete another node's work.
func (c *Controller) CompleteAction(r *http.Request, node, actionID, leaseToken string, res types.ActionResult) error {
	queued, err := c.store.GetAction(r.Context(), actionID)
	if err != nil {
		return err
	}
	if queued.Node != node {
		return fmt.Errorf("action %s belongs to node %s, not %s: %w", actionID, queued.Node, node, store.ErrActionForeignNode)
	}
	if queued.Action.Type != types.ActionRunDiag {
		// Only a diagnostic has a DCGM result to read.
		res.Diag = ""
	}
	// An agent from before the agent removed them can post serial numbers
	// in any action's output or error; they are removed, in the action's
	// mode, before the store.
	mode := diagredact.ModeFor(queued.Action.Type)
	res.Output, res.Error = mode.String(res.Output), mode.String(res.Error)
	if err := c.store.CompleteClaimedAction(r.Context(), actionID, leaseToken, r.Header.Get(types.AgentBootIDHeader), res); err != nil {
		return err
	}
	if queued.IncidentID != "" {
		c.recordLateResult(r.Context(), queued, res)
	}
	if id := queued.Action.Params["health_check_id"]; id != "" && queued.IncidentID == "" && queued.Action.Type == types.ActionRunDiag && c.operations != nil {
		// The result is stored; the check reads it on its next pass, or
		// keeps it as a late result when the check has already timed out.
		if err := c.operations.RecordHealthCheckActionResult(r.Context(), id, actionID); err != nil {
			c.log.Error("recording a health check's action result failed", "health_check", id, "action", actionID, "err", err)
		}
	}
	return nil
}

// recordLateResult writes to the incident's trail the result of an action
// that came after its step had ended: nothing waits for it any more, and
// without the entry the trail would not show that the action ran. The entry
// names the step, the action and whether it succeeded; the agent's own
// message stays in the action queue. A failure to write it is logged; the
// result itself is stored.
func (c *Controller) recordLateResult(ctx context.Context, queued *types.QueuedAction, res types.ActionResult) {
	inc, err := c.store.GetIncident(ctx, queued.IncidentID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	id := queued.Action.ID
	if err == nil && inc.State == types.StateExecuting && actionID(inc) == id {
		return // the step waits for this result and records it
	}
	if err == nil {
		var trail []*types.AuditEntry
		if trail, err = c.decisionTrail(ctx, inc.ID); err == nil {
			params := map[string]string{"action_id": id, "outcome": "failed"}
			if res.OK {
				params["outcome"] = "ok"
			}
			step := "an earlier step"
			if name := startedStepName(trail); name != "" && actionID(inc) == id {
				step, params["step"] = "step "+name, name
			}
			err = c.store.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: inc.ID, Time: time.Now(),
				FromState: inc.State, ToState: inc.State,
				Actor: "system", Action: "late-result",
				Params: params,
				Result: fmt.Sprintf("The agent on node %s answered action %s of %s after the step had ended: %s.", queued.Node, id, step, params["outcome"]),
				DryRun: inc.DryRun,
			})
		}
	}
	if err != nil {
		c.log.Error("recording an action result that came after its step ended failed",
			"incident", queued.IncidentID, "action", id, "err", err)
	}
}

// --- incident lifecycle ---

// ingest attaches a signal to an existing open incident or opens a new one.
// Its incident and audit mutations share a transaction even for direct signal
// sources, matching the durable outbox path below.
func (c *Controller) ingest(ctx context.Context, sig types.Signal) error {
	if c.observeOnlyNodeGone(ctx, sig) || c.agentNotScheduled(ctx, sig) || c.agentReporting(ctx, sig) {
		return nil
	}
	outcome, err := c.ingestWithNode(ctx, sig, func(fn func(store.Tx) error) error {
		return c.store.WithTx(ctx, fn)
	})
	if err != nil {
		return err
	}
	return c.afterSignalCommitted(ctx, sig, outcome)
}

// ingestClaimedEvent processes an outbox item in the same transaction as its
// incident/audit mutation. A crash can therefore leave either both changes
// committed or neither; a reclaimed item can never increase SignalSeen twice.
func (c *Controller) ingestClaimedEvent(ctx context.Context, claimed *store.ClaimedEvent, sig types.Signal) error {
	outcome, err := c.ingestWithNode(ctx, sig, func(fn func(store.Tx) error) error {
		return c.eventOutbox.ProcessClaimedEvent(ctx, claimed.OutboxID, claimed.LeaseToken, fn)
	})
	if err != nil {
		return err
	}
	return c.afterSignalCommitted(ctx, sig, outcome)
}

// errSignalNodeNotRead stops a transaction that needs the Node of its signal
// when ingest did not read it: the open incident that made the read
// unnecessary has ended or removed its machine since.
var errSignalNodeNotRead = errors.New("the signal's node was not read")

// signalNode is what ingest read of a signal's Node before the transaction.
type signalNode struct {
	// read says the Node was read. Without the read, a decision that needs
	// the Node stops the transaction.
	read bool
	// identity is the Node the read found, nil when it found none or failed.
	identity *cloud.NodeIdentity
	// uid identifies the Node even when it has no usable cloud identity.
	uid string
	// absent prevents a retained registration overriding a direct NotFound.
	absent bool
	// outOfService says the Node found is not Ready or is being deleted, as
	// the Node of a machine the cloud removed is until it is gone.
	outOfService bool
	// deleted says the Kubernetes API answered that no Node of the name
	// exists.
	deleted bool
}

// ingestWithNode reads sig's Node when an incident needs it and runs ingestTx
// in the transaction inTx starts. A transaction stopped for the Node runs
// once more after the read; a Node that cannot be read then counts as it
// always has.
func (c *Controller) ingestWithNode(ctx context.Context, sig types.Signal, inTx func(func(store.Tx) error) error) (ingestOutcome, error) {
	var outcome ingestOutcome
	run := func(node signalNode) error {
		if c.signalNodeRead != nil {
			c.signalNodeRead()
		}
		return inTx(func(tx store.Tx) error {
			var err error
			outcome, err = c.ingestTx(ctx, tx, sig, node)
			return err
		})
	}
	err := run(c.captureCloudIdentity(ctx, sig, false))
	if errors.Is(err, errSignalNodeNotRead) {
		err = run(c.captureCloudIdentity(ctx, sig, true))
	}
	return outcome, err
}

// ingestTx performs the durable incident mutation for one signal. It does not
// notify or update metrics: those effects happen only after the transaction
// commits, so an outbox retry has no duplicated incident accounting. node is
// what ingest read of sig's Node; without the read, a decision that needs the
// Node stops the transaction.
func (c *Controller) ingestTx(ctx context.Context, tx store.Tx, sig types.Signal, node signalNode) (ingestOutcome, error) {
	inc, err := tx.GetOpenIncident(ctx, sig.Target, sig.Class)
	if errors.Is(err, store.ErrNotFound) && sig.Source == types.SourceAgentEvent && sig.Target.IsGPU() {
		inc, err = tx.GetOpenIncident(ctx, types.Target{Node: sig.Target.Node}, sig.Class)
		if err == nil && !fromRemovedMachine(inc, sig, node) {
			if err := recordAgentDeviceJoin(ctx, tx, inc, sig); err != nil {
				return ingestOutcome{}, err
			}
		}
	}
	switch {
	case err == store.ErrNotFound:
		if !node.read {
			return ingestOutcome{}, errSignalNodeNotRead
		}
		owner, err := replacingIncidentTx(ctx, tx, sig, node)
		if err != nil {
			return ingestOutcome{}, err
		}
		if owner != nil {
			return c.recordReplacedNodeSignal(ctx, tx, owner, sig, node, false, "")
		}
		opened, notice, err := c.openIncidentTx(ctx, tx, sig, node, "")
		return ingestOutcome{opened: opened, notice: notice}, err
	case err != nil:
		return ingestOutcome{}, err
	}
	if !node.read && removedMachineDecides(inc, sig) {
		return ingestOutcome{}, errSignalNodeNotRead
	}
	if fromRemovedMachine(inc, sig, node) {
		return c.recordReplacedNodeSignal(ctx, tx, inc, sig, node, true, "")
	}
	if renewedBeforeStep(inc, sig) {
		return ingestOutcome{}, recordSignalBeforeStep(ctx, tx, inc, sig)
	}
	var outcome ingestOutcome
	if inc.Target.PCIAddr != "" && inc.Target.IsUnattributed() && sig.Target.IsGPU() {
		// The store returned this incident as a PROMOTION candidate: it was
		// opened from a kernel fault that could only name the device by PCI
		// address, and this signal names the SAME address with a real GPU UUID.
		//
		// Taking the identification is the whole point. An empty GPU UUID is
		// read downstream as a permanent infeasibility — errResetTargetUnattributed
		// — so leaving it empty here condemns an incident whose device is known
		// to be parked for a human AFTER the ladder has cordoned and drained
		// the node. Attaching the signal without promoting would be exactly the
		// old defect wearing a different shape.
		//
		// It is the store's conditional UPDATE that makes this safe under
		// concurrency, not this check: if two precise signals for one device
		// are ingested at once, only one promotion matches and the other gets
		// ErrConflict, which propagates and is retried against a row that by
		// then simply matches on its UUID.
		if err := tx.PromoteIncidentTarget(ctx, inc, types.Target{
			Node:     inc.Target.Node,
			GPUUUID:  sig.Target.GPUUUID,
			GPUIndex: sig.Target.GPUIndex,
			PCIAddr:  inc.Target.PCIAddr,
		}); err != nil {
			return ingestOutcome{}, err
		}
		device := inc.Target.GPUUUID
		if sig.GPUIndexKnown() {
			device += fmt.Sprintf(" (index %d)", inc.Target.GPUIndex)
		}
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: time.Now(),
			FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: "promote-target",
			Result: fmt.Sprintf("device at PCI %s identified as %s; the incident is no longer unattributed",
				inc.Target.PCIAddr, device),
			DryRun: inc.DryRun,
		}); err != nil {
			return ingestOutcome{}, err
		}
	}
	inc.SignalSeen++
	inc.UpdatedAt = time.Now()
	inc.LastSignalAt = inc.UpdatedAt
	// Backfill the vendor from a later signal. AMD and NVIDIA deliberately
	// SHARE problem classes (internal/detect/fault.go), and the open-incident
	// lookup is keyed by (target, class) — so an incident opened by an
	// Alertmanager alert or a manual operator trigger, neither of which names a
	// vendor, can later be joined by the agent's own event that does. Taking
	// that identification is what lets the reset preflight tell an impossible
	// device action from one still waiting for evidence.
	//
	// First identification wins and is never overwritten: two vendors on one
	// (node, GPU, class) would mean the target itself is wrong, and silently
	// flipping the answer under a running remediation is worse than keeping
	// the one the incident was reasoned about with.
	if vendor := sig.Vendor(); !inc.Vendor.Valid() && vendor.Valid() {
		inc.Vendor = vendor
		if err := recordVendor(ctx, tx, inc); err != nil {
			return ingestOutcome{}, err
		}
	}
	if err := tx.UpdateIncident(ctx, inc); err != nil {
		return ingestOutcome{}, err
	}
	if evidence.Confirms(sig.Source) {
		if err := recordNodeConfirmation(ctx, tx, inc, sig); err != nil {
			return ingestOutcome{}, err
		}
	}
	return outcome, nil
}

// recordVendor records that inc, open until now without a vendor, took one from
// the node's own signal. The vendor decides which policy, reset and
// verification fit the incident, so the trail says when it became known. An
// incident that opened with a vendor has no such row.
func recordVendor(ctx context.Context, tx store.Tx, inc *types.Incident) error {
	return tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: vendorAction, DryRun: inc.DryRun,
		Params: map[string]string{"vendor": string(inc.Vendor)},
		Result: fmt.Sprintf("The node's own signal names the vendor of this incident's accelerator: %s; the incident had none.", inc.Vendor),
	})
}

// recordNodeConfirmation records once that the node's own report of the
// class joined the incident. For an incident a metric alert opened, it is
// what places the fault on the node (evidence.Latest) and what lets its steps
// start without a check of the alert's GPU (checkAlertedGPU).
func recordNodeConfirmation(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal) error {
	// Only the open row and an earlier confirmation are read, not the trail:
	// the agent reports often, and most incidents are not an alert's.
	entries, err := tx.AuditEntries(ctx, inc.ID, openAction, evidence.ConfirmAction)
	if err != nil {
		return err
	}
	if !readAlertRecord(entries).alertOnly {
		return nil // not an alert's incident, or confirmed before
	}
	if err := takeSignalGPUIndex(ctx, tx, inc, sig); err != nil {
		return err
	}
	return tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: evidence.ConfirmAction, DryRun: inc.DryRun,
		Params: map[string]string{"source": string(sig.Source)},
		Result: "The node reported the class of this incident itself.",
	})
}

// takeSignalGPUIndex gives an incident that an alert opened the index of its
// GPU from the node's own signal or, when that names none, from the agent's
// list, and records a change. A step that runs keeps the index it started
// with. An error ends the transaction, and inc with it: ingestTx read it there
// and hands it to nobody.
func takeSignalGPUIndex(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal) error {
	if !inc.Target.IsGPU() || sig.Target.GPUUUID != inc.Target.GPUUUID || inc.State == types.StateExecuting {
		return nil
	}
	if sig.GPUIndexKnown() {
		return changeGPUIndex(ctx, tx, inc, sig.Target.GPUIndex, "The node's own signal names")
	}
	node, err := tx.GetNode(ctx, inc.Target.Node)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return takeListedGPUIndex(ctx, tx, inc, node)
}

func recordAgentDeviceJoin(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal) error {
	trail, err := tx.AuditTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	for _, entry := range trail {
		if entry.Action == "agent-device-signal" && entry.Params["gpu_uuid"] == sig.Target.GPUUUID {
			return nil
		}
	}
	return tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: "agent-device-signal", DryRun: inc.DryRun,
		Params: map[string]string{"gpu_uuid": sig.Target.GPUUUID, "source": string(sig.Source)},
		Result: "Device signal joined the open node incident for the same class.",
	})
}

// ingestOutcome carries the parts of a committed ingest that have effects
// outside the transaction. They are deliberately deferred until after commit,
// so an outbox retry of a rolled-back transaction cannot double-count an
// incident or notify about one that never became durable.
type ingestOutcome struct {
	// replacement owns removal when opened handles an interruption only.
	replacement string
	opened      *types.Incident
	// notice is the stored row of opened's notice; 0 when none was stored.
	notice int64
	// removingNotice is for the existing replacement, not a new incident.
	removingNotice *storedNotice
}

func (c *Controller) openIncidentTx(ctx context.Context, tx store.Tx, sig types.Signal, observed signalNode, replacement string) (*types.Incident, int64, error) {
	now := time.Now()
	dryRun := true
	if limits := c.runtimeConfig(ctx).SafetyLimits; limits != nil {
		dryRun = limits.DryRun
	}
	inc := &types.Incident{
		ID:             incidentID(sig, now),
		CloudIdentity:  observed.identity,
		RepairNodeUID:  observed.uid,
		Target:         sig.Target,
		Class:          sig.Class,
		State:          types.StateOpen,
		DryRun:         dryRun,
		SignalSeen:     1,
		OpenedAt:       now,
		UpdatedAt:      now,
		StateChangedAt: now,
		LastSignalAt:   now,
	}
	// The agent's events name their vendor; other signals do not. Carrying
	// it onto the incident is what lets the reset preflight distinguish an
	// impossible device action from one still waiting for evidence.
	if vendor := sig.Vendor(); vendor.Valid() {
		inc.Vendor = vendor
	}
	if engine := c.runtimeConfig(ctx).Engine; engine != nil {
		if book, ok := engine.Select(sig); ok {
			inc.Playbook = book.Name
		}
		// A policy in dry-run mode simulates its incidents for life, like the
		// installation-wide dry-run: stamped at open, never lifted later.
		if pol, ok := engine.PolicyFor(sig.Class, sig.Vendor()); ok && pol.Mode == recoverymode.DryRun {
			inc.DryRun = true
		}
	}
	// The devices the incident covers, from the node's inventory now: the
	// report counts them later, when the inventory may have changed.
	node, err := tx.GetNode(ctx, inc.Target.Node)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, 0, err
	}
	// Keep the last known UID even if the Node was gone at opening.
	// Otherwise a later registration can verify this incident by name
	// alone. A retained registration still identifies the old Node.
	if node != nil && inc.RepairNodeUID == "" {
		inc.RepairNodeUID = node.UID
	}
	// The fallback above does not establish which devices were present.
	_, liveReader := c.platform.(liveNodeUIDReader)
	if node != nil && node.DeletedAt == nil && !observed.absent &&
		(observed.uid != "" || !liveReader) && matchesIncidentInventory(inc, node) {
		inc.Accelerators = incidentAccelerators(node, inc)
	}
	if err := tx.CreateIncident(ctx, inc); err != nil {
		return nil, 0, err
	}
	// A manual trigger is opened by the person who sent it.
	opener := "system"
	if sig.Source == types.SourceManual && sig.Evidence["actor"] != "" {
		opener = sig.Evidence["actor"]
	}
	if err := tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: now,
		FromState: inc.State, ToState: inc.State,
		Actor: opener, Action: openAction,
		Params: openParams(sig, node), DryRun: inc.DryRun,
	}); err != nil {
		return nil, 0, err
	}
	// The notice is stored with the incident. Why an agent-down incident's
	// agent does not start is read after the commit and added to it then.
	notice, err := c.addNotice(ctx, tx, &store.PendingNotice{
		Kind: string(notify.EventOpened), IncidentID: inc.ID, Node: inc.Target.Node, State: inc.State,
		DedupKey: inc.ID + "/" + string(notify.EventOpened), Message: openingNotice(inc, sig, "", replacement),
	})
	if err != nil {
		return nil, 0, err
	}
	return inc, notice, nil
}

func (c *Controller) afterSignalCommitted(ctx context.Context, sig types.Signal, outcome ingestOutcome) error {
	metrics.SignalsTotal.WithLabelValues(string(sig.Source), string(sig.Class)).Inc()
	if outcome.removingNotice != nil {
		return c.sendNotice(ctx, outcome.removingNotice)
	}
	opened := outcome.opened
	if opened == nil {
		return nil
	}
	// The signal and open audit are durable before the Kubernetes lookup.
	if params := c.decisionNodeContext(ctx, opened.Target.Node, nil); params != nil {
		err := c.store.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: opened.ID, Time: time.Now(), Actor: "system", Action: "node-context",
			FromState: types.StateOpen, ToState: types.StateOpen, Params: params, DryRun: opened.DryRun,
		})
		if err != nil {
			c.log.Warn("could not record opening node conditions", "incident", opened.ID, "err", err)
		}
	}
	refusal := c.agentDownRefusal(ctx, opened)
	c.recordEvidence(ctx, opened, sig.Source, refusal)
	metrics.IncidentsOpened.WithLabelValues(string(opened.Class)).Inc()
	notice := &storedNotice{
		ev:         notify.NotifyEvent{Kind: notify.EventOpened, Incident: opened, Message: openingNotice(opened, sig, refusal, outcome.replacement)},
		incidentID: opened.ID, to: opened.State, id: outcome.notice,
	}
	if ps, ok := c.store.(store.PendingNoticeStore); ok && notice.id > 0 && notice.ev.Message != openingNotice(opened, sig, "", outcome.replacement) {
		if err := ps.SetPendingNoticeMessage(ctx, notice.id, notice.ev.Message); err != nil {
			// Sent now with it; sent again, if it must be, without it.
			c.log.Warn("could not add to the stored notice of an opened incident", "incident", opened.ID, "err", err)
		}
	}
	return c.sendNotice(ctx, notice)
}

func openingNotice(inc *types.Incident, sig types.Signal, refusal, replacement string) string {
	if replacement != "" {
		return fmt.Sprintf("The cloud announced an interruption on %s. Incident %s handles removal of the machine. This incident handles the interruption only and runs no repair.", inc.Target.Node, replacement)
	}
	return openedMessage(inc, sig, refusal)
}

// openedMessage is the notification of a new incident that sig opened. For an
// observe-only class with advice it also names the GPU, with its index only
// when sig gave one, says why nothing runs and what a person can do: such an
// incident can stay open for months, and this notification is the one message
// it sends until it resolves. An agent-down incident whose agent does not
// start for refusal (see agentDownRefusal) says why, and what to check.
func openedMessage(inc *types.Incident, sig types.Signal, refusal string) string {
	message := fmt.Sprintf("incident opened: %s on %s (playbook: %s)", inc.Class, inc.Target.Node, orNone(inc.Playbook))
	reason, _ := detect.ObserveOnly(inc.Class)
	advice := detect.ObserveOnlyAdvice(inc.Class)
	if why, what, ok := detect.AgentDoesNotStart(refusal); ok {
		reason, advice = why, what
	}
	if advice == "" {
		return message
	}
	switch {
	case !inc.Target.IsGPU():
	case sig.GPUIndexKnown():
		message += fmt.Sprintf(", GPU %d (%s)", inc.Target.GPUIndex, inc.Target.GPUUUID)
	default:
		message += ", GPU " + inc.Target.GPUUUID
	}
	return fmt.Sprintf("%s. %s%s. KubeNeuron takes no action on the node. %s",
		message, strings.ToUpper(reason[:1]), reason[1:], advice)
}

// notify sends an event, tolerating an absent notifier.
//
// Four call sites dereferenced c.notifier directly and three checked it first —
// the same question answered two ways, which is the shape every one of the last
// several review rounds found something in. New accepts a nil notifier, so the
// unguarded sites were a panic waiting for a caller that passes one; the binary
// always builds a notify.Multi with a log sink, so no shipped configuration
// reaches it, but "no shipped configuration" is a property of main.go rather
// than of this package. The site that mattered most was quarantine: the panic
// would be on the FAIL-CLOSED path, taking down the control plane at the exact
// moment an incident was being parked for a human.
func (c *Controller) notify(ctx context.Context, event notify.NotifyEvent) error {
	if c.notifier == nil {
		return nil
	}
	event.Incident = c.noticeIncident(ctx, event.Incident)
	return c.notifier.Notify(ctx, event)
}

// incidentID is deterministic enough for uniqueness and readable in Slack:
// <class>-<node>-<hash8>.
func incidentID(sig types.Signal, t time.Time) string {
	// The bus address is part of the hashed identity because two DIFFERENT
	// unattributed GPUs on one node now keep two incidents, and they share
	// everything else that goes into this hash except the instant they opened.
	h := sha256.Sum256([]byte(sig.Target.Node + sig.Target.GPUUUID + sig.Target.PCIAddr + string(sig.Class) + t.Format(time.RFC3339Nano)))
	return fmt.Sprintf("%s-%s-%s", sig.Class, sig.Target.Node, hex.EncodeToString(h[:4]))
}

func orNone(s string) string {
	if s == "" {
		return "none (observe only)"
	}
	return s
}

// captureCloudIdentity runs before the database transaction. Detection must
// remain available during API outages; missing evidence leaves the incident
// unpinned and therefore ineligible for cloud mutation. Later signals never
// overwrite a pin or silently backfill a legacy incident after approval.
// It returns what it read of the Node, if it read it: force reads it whatever
// the open incident needs.
func (c *Controller) captureCloudIdentity(ctx context.Context, sig types.Signal, force bool) signalNode {
	// Only a new incident needs a snapshot, and a signal of an incident that
	// removed its machine or is removing it: the snapshot says whether that
	// machine sent it. The transaction checks again: a concurrent opener makes
	// this read redundant, while an incident that ends or removes its
	// machine before the transaction stops it, and the transaction runs again
	// after a forced read (never silent re-pinning).
	if !force {
		if open, err := c.store.GetOpenIncident(ctx, sig.Target, sig.Class); err == nil {
			if signalMachine(open) == nil {
				return signalNode{}
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return signalNode{}
		}
	}
	// Take the registration snapshot first. The guarded mark below cannot
	// retire a registration that arrived while the API read was in flight.
	old, _ := c.store.GetNode(ctx, sig.Target.Node)
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	node := c.readSignalNode(readCtx, sig.Target.Node)
	if node.identity != nil {
		node.uid = node.identity.NodeUID
	} else if node.deleted {
		node.absent = true
	} else if live, ok := c.platform.(liveNodeUIDReader); ok {
		if uid, found, err := live.LiveNodeUID(readCtx, sig.Target.Node); err == nil {
			node.absent = !found
			if found {
				node.uid = uid
			}
		}
	}
	if node.uid != "" && old != nil && !old.AgentLastSeen.IsZero() && !old.Paused &&
		old.DeletedAt == nil && old.UID != "" && old.UID != node.uid {
		if err := c.store.MarkAgentNodeDeleted(ctx, old.Name, old.UID, time.Now().UTC()); err != nil {
			c.log.Warn("could not mark a vanished agent node", "node", old.Name, "err", err)
		}
	}
	if node.uid == "" && !node.absent {
		// Only a synced inventory publishes UIDs. A cached value is enough
		// to pin the incident, never to retire a registration.
		node.uid = c.inventory.nodeUIDs()[sig.Target.Node]
	}
	return node
}

func (c *Controller) readSignalNode(readCtx context.Context, name string) signalNode {
	observer, ok := c.platform.(platform.CloudNodeObserver)
	if !ok {
		return signalNode{read: true}
	}
	var ref cloud.NodeRef
	var deleting bool
	var err error
	if d, ok := observer.(platform.NodeDeletionObserver); ok {
		ref, deleting, err = d.CloudNodeDeleting(readCtx, name)
	} else {
		ref, err = observer.CloudNode(readCtx, name)
	}
	if err != nil {
		return signalNode{read: true, deleted: errors.Is(err, platform.ErrNodeNotFound)}
	}
	if err := ref.Identity.Validate(); err != nil {
		return signalNode{read: true}
	}
	return signalNode{read: true, identity: &ref.Identity, outOfService: !ref.Ready || deleting}
}
