// SPDX-License-Identifier: Apache-2.0

// Package operations implements the durable product workflows:
// explainable readiness, candidate policy impact previews, bounded
// diagnostics, and no-side-effect remediation simulations.
//
// The package does not know how to read Kubernetes or execute an action.  Its
// caller supplies captured decision snapshots and the existing durable action
// queue.  That separation keeps parsing/preview code away from cluster write
// credentials and makes every workflow testable from fixtures.
package operations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	// CompilerVersion belongs in every candidate and preview, because a
	// compiler change can alter how an otherwise identical YAML bundle is
	// normalized or validated. v1 wrote the profiles and policies of the
	// normalized bundle with their Go field names as keys; v2 writes their
	// JSON keys, which are their YAML names.
	CompilerVersion              = "v2"
	maxCandidateBytes            = 1 << 20
	defaultCandidateTTL          = 24 * time.Hour
	maxQuickDiagnosticTimeout    = 10 * time.Minute
	maxExtendedDiagnosticTimeout = 30 * time.Minute
	maxFleetActiveDiagnostics    = 10
	maxNodeActiveDiagnostics     = 1
)

var (
	ErrUnavailable         = owntext.New("operations: durable workflow store is unavailable")
	ErrIncompleteInventory = owntext.New("inventory snapshot is incomplete or stale")
	ErrIdempotencyConflict = owntext.New("operations: idempotency key was reused for a different request")
	ErrInvalidState        = owntext.New("operations: invalid lifecycle transition")
)

// invalidState is ErrInvalidState with a sentence of its own in place of the
// sentinel's words: one that says why the transition is refused and what to
// do instead.
type invalidState struct{ text string }

func (e invalidState) Error() string      { return e.text }
func (invalidState) KubeNeuronText()      {}
func (invalidState) Is(target error) bool { return target == ErrInvalidState }

// SnapshotBuilder captures all mutable evidence required for one decision.
// It must return a fully self-contained Snapshot; operations never falls back
// to a live read after it receives one.
type SnapshotBuilder func(context.Context, string, decision.Request) (decision.Snapshot, error)

// NodeLister provides the currently managed fleet.  The manager sorts its
// answer itself so preview output does not depend on informer/map order.
type NodeLister func(context.Context) ([]*types.Node, error)

// IncidentCreator turns an approved, frozen simulation into the existing
// durable remediation incident workflow.  It is deliberately an injected
// callback: simulations cannot reach a controller by accident.
type IncidentCreator func(context.Context, types.Signal) (*types.Incident, error)

// IncidentReader lets an idempotent simulation-to-incident request return the
// original incident without re-ingesting a signal on replay.
type IncidentReader func(context.Context, string) (*types.Incident, error)

// AutonomyMaintenanceWindowResolver answers whether one of a plan's named
// maintenance windows currently covers a node. It is injected because window
// names and selector evaluation belong to the controller's live configuration,
// not to a persisted autonomy plan.
type AutonomyMaintenanceWindowResolver func(context.Context, string, []string) (bool, error)

// AutonomyEffectExecutor is the explicit hardware-qualified seam for a
// GPUAutonomyPlan. The manager invokes it only after persisting a fresh,
// evaluator-approved effect record. Implementations MUST treat EffectID as an
// idempotency key: after a controller restart the same admitted effect can be
// presented again, but it must never turn into a second device action.
//
// The stock controller intentionally supplies no executor. That keeps new
// installations in observable simulation-only rollout mode until a deployment
// wires a qualified adapter for its hardware and compensation model.
type AutonomyEffectExecutor func(context.Context, AutonomyEffectRequest) (AutonomyEffectResult, error)

// RuntimeContractCoverageBuilder assesses how well the configured runtime
// contract covers one node and vendor from the controller's current evidence.
// It is read-only: the manager never persists its result, and a builder must
// not write. A node that has no retained report for the vendor is a Missing
// attestation, not an error; an unavailable report store or a store read
// failure is an error so it can never be mistaken for healthy coverage.
type RuntimeContractCoverageBuilder func(context.Context, string, types.AcceleratorVendor) (config.RuntimeContractCoverage, error)

// TopologyBuilder classifies one node's device topology (internal/topology)
// from the controller's current evidence. Read-only: the manager never
// persists its result and a builder must not write. Missing evidence is an
// ordinary (refused) classification, not an error; a node unknown to the
// inventory is store.ErrNotFound and an unavailable store is an error, so
// "could not assess" is never presented as an assessed node.
type TopologyBuilder func(context.Context, string) (topology.Classification, error)

// NodeInCluster reports whether the cluster lists a node of that name. It
// reads the cluster's own node objects, not the inventory.
type NodeInCluster func(context.Context, string) (bool, error)

// Manager owns only durable product resources.  The workflow store is also
// the existing controller action queue, which lets quick/extended diagnostics
// retain lease and emergency-stop semantics rather than inventing a second
// dispatcher.
type Manager struct {
	healthCheckStopReason           func(ctx context.Context, node string) decision.ReasonCode
	resources                       store.OperationalStore
	workflow                        store.Store
	buildSnapshot                   SnapshotBuilder
	listNodes                       NodeLister
	createIncident                  IncidentCreator
	getIncident                     IncidentReader
	autonomyExecute                 AutonomyEffectExecutor
	autonomyMaintenanceWindowActive AutonomyMaintenanceWindowResolver
	buildRuntimeContractCoverage    RuntimeContractCoverageBuilder
	buildTopology                   TopologyBuilder
	nodeInCluster                   NodeInCluster
	publishedConfigNotLoaded        PublishedConfigReader
	// diagnosticMu serializes the check-and-admit portion of a diagnostic
	// request in the elected controller. The durable queue remains the source
	// of truth across restart; this narrow mutex closes the otherwise ordinary
	// same-process race where two requests both see the final fleet slot free.
	diagnosticMu sync.Mutex
	now          func() time.Time
	log          *slog.Logger
}

// Options wires a Manager.  No nil dependency is silently replaced with an
// in-memory fake: writes fail closed when durable backing is unavailable.
type Options struct {
	HealthCheckStopReason           func(ctx context.Context, node string) decision.ReasonCode
	Resources                       store.OperationalStore
	Workflow                        store.Store
	BuildSnapshot                   SnapshotBuilder
	ListNodes                       NodeLister
	CreateIncident                  IncidentCreator
	GetIncident                     IncidentReader
	AutonomyEffectExecutor          AutonomyEffectExecutor
	AutonomyMaintenanceWindowActive AutonomyMaintenanceWindowResolver
	BuildRuntimeContractCoverage    RuntimeContractCoverageBuilder
	BuildTopology                   TopologyBuilder
	NodeInCluster                   NodeInCluster
	// PublishedConfigNotLoaded is read only for a request a maintenance
	// window holds. Nil keeps the window's own reason.
	PublishedConfigNotLoaded PublishedConfigReader
	Now                      func() time.Time
	// Logger receives what reconciliation does to the action queue. Nil
	// discards it.
	Logger *slog.Logger
}

func New(options Options) *Manager {
	now := options.Now
	if now == nil {
		now = time.Now
	}
	log := options.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Manager{
		healthCheckStopReason:           options.HealthCheckStopReason,
		resources:                       options.Resources,
		workflow:                        options.Workflow,
		buildSnapshot:                   withoutNodeAddresses(options.BuildSnapshot),
		listNodes:                       options.ListNodes,
		createIncident:                  options.CreateIncident,
		getIncident:                     options.GetIncident,
		autonomyExecute:                 options.AutonomyEffectExecutor,
		autonomyMaintenanceWindowActive: options.AutonomyMaintenanceWindowActive,
		buildRuntimeContractCoverage:    options.BuildRuntimeContractCoverage,
		buildTopology:                   options.BuildTopology,
		nodeInCluster:                   options.NodeInCluster,
		publishedConfigNotLoaded:        options.PublishedConfigNotLoaded,
		now:                             now,
		log:                             log,
	}
}

func (m *Manager) requireResources() error {
	if m == nil || m.resources == nil {
		return ErrUnavailable
	}
	return nil
}

// inTx runs fn over one operational transaction. Every mutation of an
// operational record goes through it, so the request's idempotency key, the
// resource change and its audit events commit together or not at all. A store
// that cannot commit them atomically is refused rather than written
// statement by statement: a key without its change replays as a success that
// never happened, and a change without its audit event is unaccountable.
// Inside fn every read and write goes through the Tx it is given.
func (m *Manager) inTx(ctx context.Context, fn func(store.OperationalTx) error) error {
	if err := m.requireResources(); err != nil {
		return err
	}
	transactional, ok := m.resources.(store.OperationalTransactionalStore)
	if !ok {
		return owntext.Errorf("%w: operational store cannot commit operational writes atomically", ErrUnavailable)
	}
	return transactional.WithOperationalTx(ctx, fn)
}

func (m *Manager) requireSnapshots() error {
	if err := m.requireResources(); err != nil {
		return err
	}
	if m.buildSnapshot == nil {
		return owntext.Errorf("%w: decision snapshot builder is unavailable", ErrUnavailable)
	}
	return nil
}

// Readiness is the read-only explanation returned to fleet/node callers.  A
// state-changing workflow captures the same structure into a DecisionSnapshot
// resource; GET readiness never creates surprising writes.
type Readiness struct {
	Node     string            `json:"node"`
	Snapshot decision.Snapshot `json:"snapshot"`
	Decision decision.Result   `json:"decision"`
	// Topology is the node's read-only device topology classification. It is
	// present on a single-node readiness answer when the controller supplies
	// a topology builder, and absent on fleet pages and older controllers.
	// It explains; it never changes the Decision above.
	Topology *topology.Classification `json:"topology,omitempty"`
	// Hints are notes on the node beside the Decision, from
	// decision.Hints; absent without one and from older controllers. They
	// never change the Decision above.
	Hints []decision.Hint `json:"hints,omitempty"`
}

// ReadinessFilter is the fleet explorer's stable, read-only filter. Tenant
// and cluster are read from conventional node labels
// (kubeneuron.io/tenant and kubeneuron.io/cluster) because the historical
// node inventory predates multi-tenant envelope fields; a deployment that
// does not attach those labels simply has no matching scoped nodes.
type ReadinessFilter struct {
	State     decision.State
	Vendor    types.AcceleratorVendor
	Profile   string
	Tenant    string
	Cluster   string
	StaleOnly bool
	Limit     int
	AfterNode string
}

// OperationalListOptions is the common list/query contract for durable
// resources. The (created_at,id) cursor is deliberately represented as
// a pair internally; HTTP turns it into an opaque value, so callers cannot
// accidentally depend on a database timestamp format.
type OperationalListOptions struct {
	reconcileWork  bool
	State          string
	Tenant         string
	Cluster        string
	Limit          int
	CreatedSince   time.Time
	CreatedUntil   time.Time
	AfterCreatedAt time.Time
	AfterID        string
	IncludeExpired bool
}

func (m *Manager) listOperationalResources(ctx context.Context, kind types.OperationalResourceKind, options OperationalListOptions) ([]*types.OperationalResource, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	if options.Limit <= 0 {
		options.Limit = 100
	}
	return m.resources.ListOperationalResources(ctx, types.OperationalResourceFilter{
		ReconcileWork: options.reconcileWork, Kind: kind, State: options.State, Tenant: options.Tenant, Cluster: options.Cluster,
		Limit: options.Limit, CreatedSince: options.CreatedSince, CreatedUntil: options.CreatedUntil,
		AfterCreatedAt: options.AfterCreatedAt, AfterID: options.AfterID, IncludeExpired: options.IncludeExpired,
		Now: m.now(),
	})
}

// ErrNodeGone refuses a node whose stored record carries the controller's
// "gone" mark. The API answers it with 404 and the error's text.
var ErrNodeGone = owntext.New("Kubernetes deleted its Node object")

// refuseGoneNode is ErrNodeGone for a node whose stored record carries the
// controller's "gone" mark. The routes that judge one node refuse such a node
// instead of judging its stored record. A read that fails, or a node with no
// record, is left to the builder, which answers as it did before.
func (m *Manager) refuseGoneNode(ctx context.Context, node string) error {
	if m.workflow == nil {
		return nil
	}
	record, err := m.workflow.GetNode(ctx, node)
	if err != nil || record == nil || record.DeletedAt == nil {
		return nil
	}
	return owntext.Errorf("node %q is gone: %w", node, ErrNodeGone)
}

// refuseGoneNodeOutsideCluster is refuseGoneNode for the routes that judge a
// node of the cluster without an agent: a node marked gone whose name the
// cluster lists again is judged as such a node, and the controller's snapshot
// builder leaves its stored record out. rejoined reports such a node, so the
// caller leaves out the accelerator reports of the node that left as well. A
// failed read of the cluster is ErrUnavailable.
func (m *Manager) refuseGoneNodeOutsideCluster(ctx context.Context, node string) (rejoined bool, err error) {
	gone := m.refuseGoneNode(ctx, node)
	if gone == nil || m.nodeInCluster == nil {
		return false, gone
	}
	found, err := m.nodeInCluster(ctx, node)
	if err != nil {
		m.log.Warn("gone node check: reading the cluster's node failed", "node", node, "err", err)
		return false, errNodeInventoryUnavailable
	}
	if found {
		return true, nil
	}
	return false, gone
}

// errNodeInventoryUnavailable is ErrUnavailable with the text the API gives
// for a failed read of the cluster's nodes.
var errNodeInventoryUnavailable error = nodeInventoryUnavailable{}

type nodeInventoryUnavailable struct{}

func (nodeInventoryUnavailable) Error() string        { return "node inventory unavailable" }
func (nodeInventoryUnavailable) KubeNeuronText()      {}
func (nodeInventoryUnavailable) Is(target error) bool { return target == ErrUnavailable }

// NodeReadiness evaluates one current snapshot without persisting it.
func (m *Manager) NodeReadiness(ctx context.Context, node string) (*Readiness, error) {
	if err := m.requireSnapshots(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(node) == "" {
		return nil, owntext.New("node is required")
	}
	if _, err := m.refuseGoneNodeOutsideCluster(ctx, node); err != nil {
		return nil, err
	}
	snapshot, err := m.buildSnapshot(ctx, node, decision.Request{Class: decision.ActionObserve})
	if err != nil {
		return nil, err
	}
	m.notePublishedConfig(ctx, &snapshot)
	return &Readiness{
		Node: node, Snapshot: snapshot, Decision: m.evaluateDecision("readiness", snapshot),
		Hints: decision.Hints(snapshot),
	}, nil
}

// NodeReadinessWithTopology is NodeReadiness plus the node's device topology
// classification when a builder is wired. The single-node HTTP route uses it;
// fleet pages deliberately do not, so a page stays one snapshot per node. A
// failed classification is an error, never a silently absent field.
func (m *Manager) NodeReadinessWithTopology(ctx context.Context, node string) (*Readiness, error) {
	item, err := m.NodeReadiness(ctx, node)
	if err != nil {
		return nil, err
	}
	if m.buildTopology == nil || m.refuseGoneNode(ctx, node) != nil {
		// The topology of a node marked gone would be read from its stored
		// record, which the readiness above left out.
		return item, nil
	}
	classification, err := m.buildTopology(ctx, node)
	if err != nil {
		return nil, err
	}
	item.Topology = &classification
	return item, nil
}

// NodeTopology classifies one current node's device topology without
// persisting anything. It is an observation about evidence and never
// authorizes an effect.
func (m *Manager) NodeTopology(ctx context.Context, node string) (*topology.Classification, error) {
	if m == nil || m.buildTopology == nil {
		return nil, owntext.Errorf("%w: topology classifier is unavailable", ErrUnavailable)
	}
	if strings.TrimSpace(node) == "" {
		return nil, owntext.New("node is required")
	}
	if err := m.refuseGoneNode(ctx, node); err != nil {
		return nil, err
	}
	classification, err := m.buildTopology(ctx, node)
	if err != nil {
		return nil, err
	}
	return &classification, nil
}

// evaluateDecision is the sole metrics seam around the pure evaluator. It
// does not feed metrics back into the result, so all adapters remain
// deterministic for the same frozen Snapshot.
func (m *Manager) evaluateDecision(adapter string, snapshot decision.Snapshot) decision.Result {
	started := time.Now()
	result := decision.Evaluate(snapshot)
	metrics.DecisionEvaluationSeconds.WithLabelValues(adapter).Observe(time.Since(started).Seconds())
	metrics.DecisionEvaluations.WithLabelValues(adapter, string(result.State)).Inc()
	for _, reason := range result.ReasonCodes {
		switch reason {
		case decision.ReasonEvidenceStale, decision.ReasonNoHealthyAgent, decision.ReasonEvidenceSourceMissing:
			metrics.DecisionEvidenceStale.WithLabelValues(adapter, string(reason)).Inc()
		}
	}
	return result
}

// FleetReadiness evaluates each supplied node in stable name order.  A node
// whose snapshot cannot be captured is represented as Unknown only when the
// builder returned a usable snapshot; a hard capture error remains visible to
// the caller instead of becoming a misleading healthy fleet count.
func (m *Manager) FleetReadiness(ctx context.Context) ([]Readiness, error) {
	// Keep the legacy all-fleet helper genuinely all-fleet.  The HTTP path is
	// deliberately page-bounded, but callers such as an internal aggregate
	// must not silently lose node 501 just because the public page cap exists.
	// Reusing the same page routine keeps its sorting and evaluator semantics
	// identical to REST while avoiding a second fleet walk implementation.
	var out []Readiness
	after := ""
	for {
		items, next, err := m.FleetReadinessPage(ctx, ReadinessFilter{Limit: 500, AfterNode: after})
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if next == "" {
			return out, nil
		}
		if next <= after {
			return nil, owntext.Errorf("%w: readiness cursor did not advance", ErrIncompleteInventory)
		}
		after = next
	}
}

// FleetReadinessPage evaluates a stable name-ordered fleet page. It computes
// one snapshot per included node and returns the final node name as an
// internal cursor; the HTTP layer makes that cursor opaque. An incomplete
// capture remains an error rather than being silently counted as healthy.
func (m *Manager) FleetReadinessPage(ctx context.Context, filter ReadinessFilter) ([]Readiness, string, error) {
	if err := m.requireSnapshots(); err != nil {
		return nil, "", err
	}
	if m.listNodes == nil {
		return nil, "", owntext.Errorf("%w: node inventory lister is unavailable", ErrUnavailable)
	}
	if filter.Limit <= 0 {
		filter.Limit = 100
	}
	if filter.Limit > 500 {
		return nil, "", owntext.New("readiness limit exceeds 500")
	}
	nodes, err := m.listNodes(ctx)
	if err != nil {
		return nil, "", err
	}
	// Every listed node is validated before the sort touches it: the sort
	// comparator dereferences Name, so a nil or nameless entry must be rejected
	// as an incomplete inventory rather than allowed to panic. Sorting a
	// caller-owned copy keeps the lister's slice untouched.
	for _, node := range nodes {
		if node == nil || strings.TrimSpace(node.Name) == "" {
			return nil, "", owntext.Errorf("%w: inventory contains a node without a name", ErrIncompleteInventory)
		}
	}
	nodes = append([]*types.Node(nil), nodes...)
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	ctx = withPublishedConfigMemo(ctx)
	out := make([]Readiness, 0, min(filter.Limit, len(nodes)))
	for _, node := range nodes {
		if filter.AfterNode != "" && node.Name <= filter.AfterNode {
			continue
		}
		if !readinessScopeMatches(node, filter) {
			continue
		}
		item, err := m.NodeReadiness(ctx, node.Name)
		if err != nil {
			return nil, "", owntext.Errorf("readiness for node %q: %w", node.Name, err)
		}
		if filter.State != "" && item.Decision.State != filter.State {
			continue
		}
		if filter.Vendor != "" && (item.Snapshot.Report == nil || item.Snapshot.Report.Vendor != filter.Vendor) {
			continue
		}
		if filter.Profile != "" && (item.Snapshot.Profile == nil || item.Snapshot.Profile.Name != filter.Profile) {
			continue
		}
		if filter.StaleOnly && !decisionIsStale(item.Decision) {
			continue
		}
		out = append(out, *item)
		if len(out) == filter.Limit+1 {
			// The final item merely proves there is another page. Do not return
			// it; the last returned name is the resume cursor.
			out = out[:filter.Limit]
			return out, out[len(out)-1].Node, nil
		}
	}
	return out, "", nil
}

func readinessScopeMatches(node *types.Node, filter ReadinessFilter) bool {
	return operationalNodeScopeMatches(node, filter.Tenant, filter.Cluster)
}

// RuntimeContractCoverageFilter is the fleet coverage explorer's stable,
// read-only filter. Vendor is required: coverage is defined per (node,
// vendor) pair and a fleet page must not silently pick one. Tenant and
// cluster use the same conventional node labels as ReadinessFilter.
type RuntimeContractCoverageFilter struct {
	Vendor    types.AcceleratorVendor
	Tenant    string
	Cluster   string
	Limit     int
	AfterNode string
}

func (m *Manager) requireRuntimeContractCoverage() error {
	if m == nil || m.buildRuntimeContractCoverage == nil {
		return owntext.Errorf("%w: runtime contract coverage builder is unavailable", ErrUnavailable)
	}
	return nil
}

func validRuntimeContractVendor(vendor types.AcceleratorVendor) error {
	if !vendor.Valid() {
		return owntext.Errorf("vendor must be a vendor id: lowercase letters, digits, and hyphens, at most %d characters (got %q)", types.MaxAcceleratorVendorLength, vendor)
	}
	return nil
}

// NodeRuntimeContractCoverage assesses one current node and vendor without
// persisting anything. It is an observation about evidence and never
// authorizes an effect.
func (m *Manager) NodeRuntimeContractCoverage(ctx context.Context, node string, vendor types.AcceleratorVendor) (*config.RuntimeContractCoverage, error) {
	if err := m.requireRuntimeContractCoverage(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(node) == "" {
		return nil, owntext.New("node is required")
	}
	if err := validRuntimeContractVendor(vendor); err != nil {
		return nil, err
	}
	if err := m.refuseGoneNode(ctx, node); err != nil {
		return nil, err
	}
	coverage, err := m.buildRuntimeContractCoverage(ctx, node, vendor)
	if err != nil {
		return nil, err
	}
	return &coverage, nil
}

// FleetRuntimeContractCoveragePage assesses a stable name-ordered fleet page
// for one vendor. It mirrors FleetReadinessPage: the final node name is the
// internal resume cursor, and a node whose coverage cannot be built is an
// error rather than a silently omitted (and therefore healthy-looking) row.
func (m *Manager) FleetRuntimeContractCoveragePage(ctx context.Context, filter RuntimeContractCoverageFilter) ([]config.RuntimeContractCoverage, string, error) {
	if err := m.requireRuntimeContractCoverage(); err != nil {
		return nil, "", err
	}
	if m.listNodes == nil {
		return nil, "", owntext.Errorf("%w: node inventory lister is unavailable", ErrUnavailable)
	}
	if err := validRuntimeContractVendor(filter.Vendor); err != nil {
		return nil, "", err
	}
	if filter.Limit <= 0 {
		filter.Limit = 100
	}
	if filter.Limit > 500 {
		return nil, "", owntext.New("runtime contract coverage limit exceeds 500")
	}
	nodes, err := m.listNodes(ctx)
	if err != nil {
		return nil, "", err
	}
	// Every listed node is validated before the sort touches it: the sort
	// comparator dereferences Name, so a nil or nameless entry must be rejected
	// as an incomplete inventory rather than allowed to panic. Sorting a
	// caller-owned copy keeps the lister's slice untouched.
	for _, node := range nodes {
		if node == nil || strings.TrimSpace(node.Name) == "" {
			return nil, "", owntext.Errorf("%w: inventory contains a node without a name", ErrIncompleteInventory)
		}
	}
	nodes = append([]*types.Node(nil), nodes...)
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	out := make([]config.RuntimeContractCoverage, 0, min(filter.Limit, len(nodes)))
	for _, node := range nodes {
		if filter.AfterNode != "" && node.Name <= filter.AfterNode {
			continue
		}
		if !operationalNodeScopeMatches(node, filter.Tenant, filter.Cluster) {
			continue
		}
		coverage, err := m.buildRuntimeContractCoverage(ctx, node.Name, filter.Vendor)
		if err != nil {
			return nil, "", owntext.Errorf("runtime contract coverage for node %q: %w", node.Name, err)
		}
		out = append(out, coverage)
		if len(out) == filter.Limit+1 {
			// The final item merely proves there is another page. Do not return
			// it; the last returned name is the resume cursor.
			out = out[:filter.Limit]
			return out, out[len(out)-1].NodeName, nil
		}
	}
	return out, "", nil
}

// operationalNodeScopeMatches is the common tenant/cluster boundary for
// durable resources. Scope comes from controller-owned node labels,
// never from a client-supplied resource alone: otherwise a request could label
// itself as tenant A while evaluating a tenant B node.
func operationalNodeScopeMatches(node *types.Node, tenant, cluster string) bool {
	if node == nil {
		return false
	}
	tenant, cluster = strings.TrimSpace(tenant), strings.TrimSpace(cluster)
	if tenant != "" && node.Labels["kubeneuron.io/tenant"] != tenant {
		return false
	}
	if cluster != "" && node.Labels["kubeneuron.io/cluster"] != cluster {
		return false
	}
	return true
}

func requireSnapshotScope(snapshot decision.Snapshot, tenant, cluster string) error {
	if !operationalNodeScopeMatches(&snapshot.Node, tenant, cluster) {
		return owntext.Errorf("%w: node %q is outside requested tenant/cluster scope", ErrInvalidState, snapshot.Node.Name)
	}
	return nil
}

// requireReportedDevice refuses a device ID that no retained accelerator
// report of the node lists. The decision checks the device only for an
// accelerator action, so a health check, or a simulation without an action,
// would otherwise accept any string as its device and store it. The snapshot
// holds one report, picked by vendor, so the device is looked up in every
// report the node has, as GET /api/v1/nodes/{name}/accelerators lists them.
// A node marked gone that the cluster lists again (rejoined) has no report of
// its own yet: the stored reports are those of the node that left.
func (m *Manager) requireReportedDevice(ctx context.Context, snapshot decision.Snapshot, rejoined bool, deviceID string) error {
	if deviceID == "" {
		return nil
	}
	var reports []*types.AgentAcceleratorReport
	if source, ok := m.workflow.(store.AcceleratorReportStore); ok && !rejoined {
		listed, err := source.ListAcceleratorReports(ctx, snapshot.Node.Name)
		if err != nil {
			m.log.Warn("device check: reading the node's accelerator reports failed", "node", snapshot.Node.Name, "err", err)
			return ErrUnavailable
		}
		reports = listed
	}
	return requireReportedDevice(snapshot, reports, deviceID)
}

// requireReportedDevice is the check of a device ID against the snapshot's
// report and the node's other reports.
func requireReportedDevice(snapshot decision.Snapshot, reports []*types.AgentAcceleratorReport, deviceID string) error {
	if deviceID == "" {
		return nil
	}
	if snapshot.Report != nil {
		reports = append([]*types.AgentAcceleratorReport{snapshot.Report}, reports...)
	}
	if len(reports) == 0 {
		return owntext.Errorf("node %q has no accelerator report, so device %q cannot be checked: leave device_id out, or send it once the node's agent has reported", snapshot.Node.Name, deviceID)
	}
	for _, report := range reports {
		if report == nil {
			continue
		}
		for _, device := range report.Devices {
			if device.ID == deviceID {
				return nil
			}
		}
	}
	return owntext.Errorf("device %q is not among the devices in the accelerator reports of node %q: send a device ID from GET /api/v1/nodes/%s/accelerators", deviceID, snapshot.Node.Name, snapshot.Node.Name)
}

// snapshotNodeScope copies controller-owned tenant/cluster labels into a
// durable evidence envelope. Captures use labels rather than request fields so
// a caller cannot relabel a cross-tenant node in an otherwise valid payload.
func snapshotNodeScope(snapshot decision.Snapshot) (string, string) {
	return strings.TrimSpace(snapshot.Node.Labels["kubeneuron.io/tenant"]), strings.TrimSpace(snapshot.Node.Labels["kubeneuron.io/cluster"])
}

// scopeOrNodeLabels fills a tenant or cluster the request left out from the
// node's labels. The stored run or simulation used to keep an empty scope, so
// a list filtered by the node's tenant or cluster did not show it. The request
// digest is taken before this, so a retry that again leaves them out replays.
func scopeOrNodeLabels(snapshot decision.Snapshot, tenant, cluster string) (string, string) {
	labelTenant, labelCluster := snapshotNodeScope(snapshot)
	if tenant == "" {
		tenant = labelTenant
	}
	if cluster == "" {
		cluster = labelCluster
	}
	return tenant, cluster
}

func decisionIsStale(result decision.Result) bool {
	for _, reason := range result.ReasonCodes {
		if reason == decision.ReasonEvidenceStale || reason == decision.ReasonNoHealthyAgent || reason == decision.ReasonEvidenceSourceMissing {
			return true
		}
	}
	return false
}

// DecisionSnapshot is the immutable persisted form used by preview,
// simulation, incident creation, and autonomy.  The payload includes both
// inputs and the evaluator answer so historical replay does not read current
// policy or telemetry.
type DecisionSnapshot struct {
	ID        string            `json:"id"`
	Tenant    string            `json:"tenant,omitempty"`
	Cluster   string            `json:"cluster,omitempty"`
	Snapshot  decision.Snapshot `json:"snapshot"`
	Decision  decision.Result   `json:"decision"`
	CreatedAt time.Time         `json:"created_at"`
}

func (m *Manager) captureDecision(ctx context.Context, w store.OperationalWriter, actor string, snapshot decision.Snapshot, requestID string) (*DecisionSnapshot, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	now := m.now().UTC()
	if snapshot.EvaluatedAt.IsZero() {
		snapshot.EvaluatedAt = now
	}
	m.notePublishedConfig(ctx, &snapshot)
	tenant, cluster := snapshotNodeScope(snapshot)
	captured := &DecisionSnapshot{
		ID:        newID("decision"),
		Tenant:    tenant,
		Cluster:   cluster,
		Snapshot:  snapshot,
		Decision:  m.evaluateDecision("snapshot", snapshot),
		CreatedAt: now,
	}
	payload, err := marshalPayload(captured)
	if err != nil {
		return nil, err
	}
	expires := captured.Decision.ExpiresAt.UTC()
	if expires.IsZero() {
		// A malformed/unknown snapshot is never authority, but it still needs
		// a retention anchor so a stream of failed captures cannot outlive the
		// configured operational-data window forever.
		expires = now
	}
	if err := w.CreateOperationalResource(ctx, &types.OperationalResource{
		Kind: types.ResourceDecisionSnapshot, ID: captured.ID, State: "captured", Actor: actor,
		Tenant: tenant, Cluster: cluster, ConfigDigest: captured.Decision.ConfigDigest,
		Payload: payload, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires,
	}); err != nil {
		return nil, err
	}
	if err := m.auditThrough(ctx, w, types.ResourceDecisionSnapshot, captured.ID, actor, "capture", requestID, captured.ID, nil, captured.Decision.HumanSummary); err != nil {
		return nil, err
	}
	return captured, nil
}

// CandidateUpload is the API input for a candidate configuration.  Content is
// YAML or JSON (JSON is valid YAML); callers must supply an idempotency key for
// all write APIs.
type CandidateUpload struct {
	Content        []byte    `json:"-"`
	Tenant         string    `json:"tenant,omitempty"`
	Cluster        string    `json:"cluster,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	IdempotencyKey string    `json:"-"`
}

// CandidateConfiguration is an immutable validated compiler input.  Original
// bytes are not returned by default; Normalized is strict canonical JSON that
// can be replayed without YAML aliases/comments changing semantics.
type CandidateConfiguration struct {
	ID               string                             `json:"id"`
	ResourceVersion  int                                `json:"resource_version"`
	State            string                             `json:"state"`
	APIVersion       string                             `json:"api_version"`
	Kind             string                             `json:"kind"`
	OriginalDigest   string                             `json:"original_digest"`
	NormalizedDigest string                             `json:"normalized_digest"`
	Normalized       json.RawMessage                    `json:"normalized"`
	CompilerVersion  string                             `json:"compiler_version"`
	Actor            string                             `json:"actor"`
	Tenant           string                             `json:"tenant,omitempty"`
	Cluster          string                             `json:"cluster,omitempty"`
	CreatedAt        time.Time                          `json:"created_at"`
	ExpiresAt        time.Time                          `json:"expires_at"`
	RevokedAt        *time.Time                         `json:"revoked_at,omitempty"`
	RevokedBy        string                             `json:"revoked_by,omitempty"`
	RevocationReason string                             `json:"revocation_reason,omitempty"`
	Profiles         []config.AcceleratorRuntimeProfile `json:"profiles,omitempty"`
	Policies         []config.Policy                    `json:"policies,omitempty"`
}

// candidateBundle is deliberately a small, strict configuration envelope.  A
// candidate may carry a profile-only change, a policy-only change, or both;
// it never contains executable scripts or arbitrary controller flags.
type candidateBundle struct {
	APIVersion          string                             `yaml:"apiVersion" json:"api_version"`
	Kind                string                             `yaml:"kind" json:"kind"`
	AcceleratorProfiles []config.AcceleratorRuntimeProfile `yaml:"accelerator_profiles" json:"accelerator_profiles,omitempty"`
	Policies            []config.Policy                    `yaml:"policies" json:"policies,omitempty"`
}

// candidateMetadata and the CR-shaped types below intentionally model only
// fields that can influence a preview.  They are not Kubernetes API objects:
// parsing a candidate must be possible in an isolated process that has no
// cluster credentials.  Keeping them local also means an unrecognised future
// CR field is rejected instead of being silently omitted from the candidate
// digest.
type candidateMetadata struct {
	Name       string `yaml:"name"`
	UID        string `yaml:"uid,omitempty"`
	Generation int64  `yaml:"generation,omitempty"`
}

type candidateLabelSelector struct {
	MatchLabels      map[string]string `yaml:"matchLabels"`
	MatchExpressions []any             `yaml:"matchExpressions,omitempty"`
}

type candidateRuntimeActionPolicy struct {
	Action                               types.AcceleratorAction        `yaml:"action"`
	Scopes                               []types.AcceleratorTargetScope `yaml:"scopes"`
	RequireVerifiedUnpartitionedTopology bool                           `yaml:"requireVerifiedUnpartitionedTopology,omitempty"`
}

type candidateRuntimeProfileSpec struct {
	KubeNeuronRef  string                         `yaml:"kubeNeuronRef,omitempty"`
	NodeSelector   candidateLabelSelector         `yaml:"nodeSelector"`
	Vendor         types.AcceleratorVendor        `yaml:"vendor"`
	ProfileDigest  string                         `yaml:"profileDigest"`
	DriverVersion  string                         `yaml:"driverVersion"`
	RuntimeVersion string                         `yaml:"runtimeVersion"`
	MaxReportAge   string                         `yaml:"maxReportAge"`
	AllowedActions []candidateRuntimeActionPolicy `yaml:"allowedActions,omitempty"`
}

type candidateRuntimeProfileCR struct {
	APIVersion string                      `yaml:"apiVersion"`
	Kind       string                      `yaml:"kind"`
	Metadata   candidateMetadata           `yaml:"metadata"`
	Spec       candidateRuntimeProfileSpec `yaml:"spec"`
}

type candidateSignalMatch struct {
	// Decode the known unsupported selector explicitly, so the refusal can
	// name it without copying an arbitrary YAML decoder error.
	NodeSelector yaml.Node               `yaml:"nodeSelector,omitempty"`
	Class        types.ProblemClass      `yaml:"class"`
	Vendor       types.AcceleratorVendor `yaml:"vendor,omitempty"`
	Source       string                  `yaml:"source,omitempty"`
	Severity     string                  `yaml:"severity,omitempty"`
}

type candidateRemediationPolicySpec struct {
	KubeNeuronRef string               `yaml:"kubeNeuronRef,omitempty"`
	Priority      int32                `yaml:"priority,omitempty"`
	Match         candidateSignalMatch `yaml:"match"`
	PlaybookRef   string               `yaml:"playbookRef"`
	Parameters    map[string]string    `yaml:"parameters,omitempty"`
}

type candidateRemediationPolicyCR struct {
	APIVersion string                         `yaml:"apiVersion"`
	Kind       string                         `yaml:"kind"`
	Metadata   candidateMetadata              `yaml:"metadata"`
	Spec       candidateRemediationPolicySpec `yaml:"spec"`
}

// CreateCandidate validates, normalizes, and durably stores a candidate
// without applying it to Kubernetes.  Parsing has no cluster client and no
// write credential; callers can run it in a separately sandboxed process in
// deployments that need a stronger isolation boundary.
func (m *Manager) CreateCandidate(ctx context.Context, actor string, upload CandidateUpload) (*CandidateConfiguration, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" {
		return nil, false, owntext.New("actor is required")
	}
	if strings.TrimSpace(upload.IdempotencyKey) == "" {
		return nil, false, owntext.New("idempotency key is required")
	}
	if len(upload.Content) == 0 || len(upload.Content) > maxCandidateBytes {
		return nil, false, owntext.Errorf("candidate content must be between 1 and %d bytes", maxCandidateBytes)
	}
	// Parse and validate before reserving the retry key. A malformed upload is
	// not an operation, so it must not poison a key that an operator retries
	// after fixing YAML or an expiry typo.
	bundle, normalized, err := compileCandidate(upload.Content)
	if err != nil {
		return nil, false, err
	}
	now := m.now().UTC()
	requestedExpiry := upload.ExpiresAt.UTC()
	expires := requestedExpiry
	if expires.IsZero() {
		expires = now.Add(defaultCandidateTTL)
	}
	if !expires.After(now) {
		return nil, false, owntext.New("candidate expiry must be in the future")
	}
	digest := digestBytes(upload.Content)
	requestDigest := digestJSON(struct {
		ContentDigest string    `json:"content_digest"`
		Tenant        string    `json:"tenant"`
		Cluster       string    `json:"cluster"`
		ExpiresAt     time.Time `json:"expires_at,omitempty"`
	}{ContentDigest: digest, Tenant: strings.TrimSpace(upload.Tenant), Cluster: strings.TrimSpace(upload.Cluster), ExpiresAt: requestedExpiry})
	reservation := &types.OperationalIdempotencyRecord{
		Kind: types.ResourceCandidateConfiguration, Actor: actor, Key: scopedIdempotencyKey("upload", upload.IdempotencyKey),
		RequestDigest: requestDigest, ResourceID: newID("candidate"),
	}
	candidate := &CandidateConfiguration{
		ID: reservation.ResourceID, ResourceVersion: 1, State: "uploaded",
		APIVersion:       bundle.APIVersion,
		Kind:             bundle.Kind,
		OriginalDigest:   digest,
		NormalizedDigest: digestBytes(normalized),
		Normalized:       normalized,
		CompilerVersion:  CompilerVersion,
		Actor:            actor,
		Tenant:           strings.TrimSpace(upload.Tenant),
		Cluster:          strings.TrimSpace(upload.Cluster),
		CreatedAt:        now,
		ExpiresAt:        expires,
		Profiles:         bundle.AcceleratorProfiles,
		Policies:         bundle.Policies,
	}
	payload, err := marshalPayload(candidate)
	if err != nil {
		return nil, false, err
	}
	var replayed *CandidateConfiguration
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		claimed, created, err := w.PutOperationalIdempotency(ctx, reservation)
		if err != nil {
			return err
		}
		if !created {
			if claimed.RequestDigest != requestDigest {
				return ErrIdempotencyConflict
			}
			replayed, err = m.getCandidateIn(ctx, w, claimed.ResourceID)
			return err
		}
		if err := w.CreateOperationalResource(ctx, &types.OperationalResource{
			Kind: types.ResourceCandidateConfiguration, ID: candidate.ID, State: "uploaded", Actor: actor,
			Tenant: candidate.Tenant, Cluster: candidate.Cluster, ConfigDigest: candidate.NormalizedDigest,
			Payload: payload, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires, Version: candidate.ResourceVersion,
		}); err != nil {
			return err
		}
		return m.auditThrough(ctx, w, types.ResourceCandidateConfiguration, candidate.ID, actor, "upload", upload.IdempotencyKey, "", map[string]string{"original_digest": digest, "normalized_digest": candidate.NormalizedDigest}, "validated")
	})
	if err != nil {
		return nil, false, err
	}
	if replayed != nil {
		return replayed, true, nil
	}
	return candidate, false, nil
}

func compileCandidate(content []byte) (candidateBundle, json.RawMessage, error) {
	// Decode a minimal header first, then decode exactly the selected schema
	// with KnownFields.  This accepts both the purpose-built review bundle and
	// the native CR-shaped objects operators already keep in Git, while still
	// rejecting a field that a newer schema could otherwise smuggle past an old
	// compiler.
	var header struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	if err := decodeSingleCandidateDocument(content, &header, false); err != nil {
		return candidateBundle{}, nil, err
	}
	if header.APIVersion != "kubeneuron.io/v1alpha1" {
		return candidateBundle{}, nil, owntext.Errorf("candidate schema: unsupported apiVersion %q", header.APIVersion)
	}

	var bundle candidateBundle
	switch header.Kind {
	case "CandidateConfiguration":
		if err := decodeSingleCandidateDocument(content, &bundle, true); err != nil {
			return candidateBundle{}, nil, err
		}
	case "AcceleratorRuntimeProfile":
		var profileCR candidateRuntimeProfileCR
		if err := decodeSingleCandidateDocument(content, &profileCR, true); err != nil {
			return candidateBundle{}, nil, err
		}
		profile, err := compileCandidateRuntimeProfile(profileCR)
		if err != nil {
			return candidateBundle{}, nil, err
		}
		bundle = candidateBundle{APIVersion: header.APIVersion, Kind: "CandidateConfiguration", AcceleratorProfiles: []config.AcceleratorRuntimeProfile{profile}}
	case "GPURemediationPolicy":
		var policyCR candidateRemediationPolicyCR
		if err := decodeSingleCandidateDocument(content, &policyCR, true); err != nil {
			return candidateBundle{}, nil, err
		}
		policy, err := compileCandidateRemediationPolicy(policyCR)
		if err != nil {
			return candidateBundle{}, nil, err
		}
		bundle = candidateBundle{APIVersion: header.APIVersion, Kind: "CandidateConfiguration", Policies: []config.Policy{policy}}
	default:
		return candidateBundle{}, nil, owntext.Errorf("candidate schema: unsupported kind %q", header.Kind)
	}
	if len(bundle.AcceleratorProfiles) == 0 && len(bundle.Policies) == 0 {
		return candidateBundle{}, nil, owntext.New("candidate schema: at least one profile or policy is required")
	}
	seenProfiles := make(map[string]struct{}, len(bundle.AcceleratorProfiles))
	for _, profile := range bundle.AcceleratorProfiles {
		if err := profile.Validate(); err != nil {
			return candidateBundle{}, nil, owntext.Errorf("candidate profile %q: %w", profile.Name, err)
		}
		if _, exists := seenProfiles[profile.Name]; exists {
			return candidateBundle{}, nil, owntext.Errorf("candidate schema: duplicate profile %q", profile.Name)
		}
		seenProfiles[profile.Name] = struct{}{}
	}
	for index, policy := range bundle.Policies {
		if strings.TrimSpace(string(policy.Match.Class)) == "" || strings.TrimSpace(policy.Playbook) == "" {
			return candidateBundle{}, nil, owntext.Errorf("candidate policy %d requires match.class and playbook", index)
		}
	}
	normalized, err := json.Marshal(bundle)
	if err != nil {
		return candidateBundle{}, nil, fmt.Errorf("normalize candidate: %w", err)
	}
	return bundle, normalized, nil
}

// candidateSchemaError keeps the decoder error out of the refusal. It can
// contain a value from the submitted document.
type candidateSchemaError struct{ err error }

func (e candidateSchemaError) Error() string {
	return "candidate schema: check the YAML syntax, field names and value types"
}
func (e candidateSchemaError) Unwrap() error { return e.err }
func (candidateSchemaError) KubeNeuronText() {}

// classRuleError is a class check's refusal of a requested class. Its
// sentence is KubeNeuron's own, with the class quoted, so the refusal names
// the class and the rule (escaped) instead of a fixed text.
type classRuleError struct{ err error }

func (e classRuleError) Error() string { return e.err.Error() }
func (e classRuleError) Unwrap() error { return e.err }
func (classRuleError) KubeNeuronText() {}

func decodeSingleCandidateDocument(content []byte, destination any, knownFields bool) error {
	decoder := yaml.NewDecoder(strings.NewReader(string(content)))
	decoder.KnownFields(knownFields)
	if err := decoder.Decode(destination); err != nil {
		return candidateSchemaError{err}
	}
	// A second YAML document is a configuration-smuggling attempt. A review is
	// always for exactly one object, so an uploader cannot hide a different CR
	// behind a valid first document.
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return owntext.New("candidate schema: exactly one document is required")
		}
		return candidateSchemaError{err}
	}
	return nil
}

func compileCandidateRuntimeProfile(in candidateRuntimeProfileCR) (config.AcceleratorRuntimeProfile, error) {
	if in.Metadata.Name == "" {
		return config.AcceleratorRuntimeProfile{}, owntext.New("candidate AcceleratorRuntimeProfile metadata.name is required")
	}
	if len(in.Spec.NodeSelector.MatchExpressions) > 0 {
		return config.AcceleratorRuntimeProfile{}, owntext.New("candidate AcceleratorRuntimeProfile nodeSelector.matchExpressions is not supported; use matchLabels")
	}
	maxAge, err := time.ParseDuration(in.Spec.MaxReportAge)
	if err != nil {
		return config.AcceleratorRuntimeProfile{}, fmt.Errorf("candidate AcceleratorRuntimeProfile spec.maxReportAge: %w", err)
	}
	profileUID := strings.TrimSpace(in.Metadata.UID)
	if profileUID == "" {
		// A candidate is intentionally not applied to Kubernetes, so it has no
		// API-server UID yet. Derive a visibly candidate-only identity that is
		// bound to its normalized fields rather than pretending it is a live CR.
		profileUID = "candidate-" + strings.TrimPrefix(digestJSON(struct {
			Name string                      `json:"name"`
			Spec candidateRuntimeProfileSpec `json:"spec"`
		}{in.Metadata.Name, in.Spec}), "sha256:")[:16]
	}
	generation := in.Metadata.Generation
	if generation <= 0 {
		generation = 1
	}
	profile := config.AcceleratorRuntimeProfile{
		Name: in.Metadata.Name, NodeSelector: copySelector(in.Spec.NodeSelector.MatchLabels), Vendor: in.Spec.Vendor,
		ProfileDigest: in.Spec.ProfileDigest, DriverVersion: in.Spec.DriverVersion, RuntimeVersion: in.Spec.RuntimeVersion,
		ProfileUID: profileUID, ProfileGeneration: generation, MaxReportAge: config.Duration(maxAge),
		AllowedActions: make([]config.AcceleratorActionPolicy, 0, len(in.Spec.AllowedActions)),
	}
	for _, action := range in.Spec.AllowedActions {
		profile.AllowedActions = append(profile.AllowedActions, config.AcceleratorActionPolicy{
			Action: action.Action, Scopes: append([]types.AcceleratorTargetScope(nil), action.Scopes...),
			RequireVerifiedUnpartitionedTopology: action.RequireVerifiedUnpartitionedTopology,
		})
	}
	if err := profile.Validate(); err != nil {
		return config.AcceleratorRuntimeProfile{}, owntext.Errorf("candidate AcceleratorRuntimeProfile %q: %w", profile.Name, err)
	}
	return profile, nil
}

func compileCandidateRemediationPolicy(in candidateRemediationPolicyCR) (config.Policy, error) {
	if strings.TrimSpace(in.Metadata.Name) == "" {
		return config.Policy{}, owntext.New("candidate GPURemediationPolicy metadata.name is required")
	}
	if strings.TrimSpace(string(in.Spec.Match.Class)) == "" || strings.TrimSpace(in.Spec.PlaybookRef) == "" {
		return config.Policy{}, owntext.Errorf("candidate GPURemediationPolicy %q requires spec.match.class and spec.playbookRef", in.Metadata.Name)
	}
	if !in.Spec.Match.NodeSelector.IsZero() {
		return config.Policy{}, owntext.New("candidate GPURemediationPolicy does not support spec.match.nodeSelector")
	}
	if in.Spec.Match.Source != "" || in.Spec.Match.Severity != "" {
		return config.Policy{}, owntext.Errorf("candidate GPURemediationPolicy %q uses unsupported match fields source or severity", in.Metadata.Name)
	}
	if in.Spec.Match.Vendor != "" && !in.Spec.Match.Vendor.Valid() {
		return config.Policy{}, owntext.Errorf("candidate GPURemediationPolicy %q has unsupported vendor %q", in.Metadata.Name, in.Spec.Match.Vendor)
	}
	return config.Policy{
		Match:    config.Match{Class: in.Spec.Match.Class, Vendor: in.Spec.Match.Vendor},
		Playbook: in.Spec.PlaybookRef, Params: copySelector(in.Spec.Parameters),
	}, nil
}

func (m *Manager) getCandidate(ctx context.Context, id string) (*CandidateConfiguration, error) {
	return m.getCandidateIn(ctx, m.resources, id)
}

func (m *Manager) getCandidateIn(ctx context.Context, w store.OperationalWriter, id string) (*CandidateConfiguration, error) {
	resource, err := w.GetOperationalResource(ctx, types.ResourceCandidateConfiguration, id)
	if err != nil {
		return nil, err
	}
	var candidate CandidateConfiguration
	if err := json.Unmarshal(resource.Payload, &candidate); err != nil {
		return nil, fmt.Errorf("candidate %q is corrupt: %w", id, err)
	}
	candidate.ResourceVersion = resource.Version
	candidate.State = resource.State
	return &candidate, nil
}

// GetCandidate returns one immutable candidate.  It remains available after
// expiry for authorized audit readers; Preview independently refuses to use an
// expired candidate as an active input.
func (m *Manager) GetCandidate(ctx context.Context, id string) (*CandidateConfiguration, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	return m.getCandidate(ctx, id)
}

// ListCandidates returns a stable, scope-filtered page of immutable uploaded
// candidates. Expired candidates remain listable when IncludeExpired is set,
// because expiry revokes use as an active input but must not erase the review
// and audit record that explains a prior preview.
func (m *Manager) ListCandidates(ctx context.Context, options OperationalListOptions) ([]*CandidateConfiguration, error) {
	resources, err := m.listOperationalResources(ctx, types.ResourceCandidateConfiguration, options)
	if err != nil {
		return nil, err
	}
	out := make([]*CandidateConfiguration, 0, len(resources))
	for _, resource := range resources {
		var candidate CandidateConfiguration
		if err := json.Unmarshal(resource.Payload, &candidate); err != nil {
			return nil, fmt.Errorf("candidate %q is corrupt: %w", resource.ID, err)
		}
		candidate.ResourceVersion = resource.Version
		candidate.State = resource.State
		out = append(out, &candidate)
	}
	return out, nil
}

// RevokeCandidate is a logical deletion: it makes a candidate unusable for
// new previews immediately while retaining normalized bytes and its immutable
// audit history for incident/review replay. This is safer than a physical
// DELETE, which would turn a formerly reviewable policy change into a hole in
// the audit trail.
func (m *Manager) RevokeCandidate(ctx context.Context, actor, id, reason, idempotencyKey string, expectedVersion int) (*CandidateConfiguration, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(id) == "" || strings.TrimSpace(reason) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("actor, candidate ID, revocation reason, and idempotency key are required")
	}
	resource, err := m.resources.GetOperationalResource(ctx, types.ResourceCandidateConfiguration, id)
	if err != nil {
		return nil, false, err
	}
	requestDigest := digestJSON(struct {
		ID              string `json:"id"`
		Reason          string `json:"reason"`
		ExpectedVersion int    `json:"expected_version"`
	}{ID: id, Reason: reason, ExpectedVersion: expectedVersion})
	// Check a prior successful retry before looking at the current lifecycle
	// state: a replay naturally sees the candidate as revoked.
	storageKey := scopedIdempotencyKey("revoke", idempotencyKey)
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceCandidateConfiguration, actor, storageKey); lookupErr == nil {
		if existing.RequestDigest != requestDigest || existing.ResourceID != id {
			return nil, false, ErrIdempotencyConflict
		}
		candidate, getErr := m.getCandidate(ctx, id)
		return candidate, true, getErr
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	if expectedVersion > 0 && expectedVersion != resource.Version {
		return nil, false, store.ErrOperationalConflict
	}
	if resource.State != "uploaded" {
		return nil, false, owntext.Errorf("%w: candidate %q is %s", ErrInvalidState, id, resource.State)
	}
	var revoked, replayed *CandidateConfiguration
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		record, created, err := w.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
			Kind: types.ResourceCandidateConfiguration, Actor: actor, Key: storageKey,
			RequestDigest: requestDigest, ResourceID: id,
		})
		if err != nil {
			return err
		}
		if !created {
			if record.RequestDigest != requestDigest || record.ResourceID != id {
				return ErrIdempotencyConflict
			}
			replayed, err = m.getCandidateIn(ctx, w, id)
			return err
		}
		// Re-read inside the transaction: the checks above ran before the key
		// was claimed, and the change below must apply to this exact version.
		resource, err := w.GetOperationalResource(ctx, types.ResourceCandidateConfiguration, id)
		if err != nil {
			return err
		}
		if expectedVersion > 0 && expectedVersion != resource.Version {
			return store.ErrOperationalConflict
		}
		if resource.State != "uploaded" {
			return owntext.Errorf("%w: candidate %q is %s", ErrInvalidState, id, resource.State)
		}
		var candidate CandidateConfiguration
		if err := json.Unmarshal(resource.Payload, &candidate); err != nil {
			return fmt.Errorf("candidate %q is corrupt: %w", id, err)
		}
		now := m.now().UTC()
		candidate.State, candidate.RevokedAt, candidate.RevokedBy, candidate.RevocationReason = "revoked", &now, actor, reason
		candidate.ResourceVersion = resource.Version + 1
		payload, err := marshalPayload(candidate)
		if err != nil {
			return err
		}
		resource.State, resource.Actor, resource.Payload = candidate.State, actor, payload
		resource.ExpiresAt = &now
		if err := w.UpdateOperationalResource(ctx, resource, resource.Version); err != nil {
			return err
		}
		candidate.ResourceVersion = resource.Version
		revoked = &candidate
		return m.auditThrough(ctx, w, types.ResourceCandidateConfiguration, id, actor, "revoke", idempotencyKey, "", map[string]string{"reason": reason}, "revoked")
	})
	if err != nil {
		return nil, false, err
	}
	if replayed != nil {
		return replayed, true, nil
	}
	return revoked, false, nil
}

// NodeDecisionDelta explains the before/after answer for one node in a policy
// impact preview.  Both results include their own config digest and evidence
// refs, so the diff can be exported/replayed without live controller logs.
//
// RuntimeContractImpact is the pre-deploy static runtime contract statement
// for the node.  It is absent on previews persisted before the field existed.
type NodeDecisionDelta struct {
	Node                  string                          `json:"node"`
	Before                decision.Result                 `json:"before"`
	After                 decision.Result                 `json:"after"`
	Changed               bool                            `json:"changed"`
	RuntimeContractImpact *CandidateRuntimeContractImpact `json:"runtime_contract_impact,omitempty"`
}

// PolicyImpactPreview is an immutable, replayable before/after answer for one
// candidate against one frozen fleet inventory.  RuntimeContractImpactVersion
// and RuntimeContractProfileChange were added later and are empty on older
// persisted previews, whose per-node deltas then carry no impact statement.
type PolicyImpactPreview struct {
	ID                           string                       `json:"id"`
	ResourceVersion              int                          `json:"resource_version"`
	CandidateID                  string                       `json:"candidate_id"`
	CandidateDigest              string                       `json:"candidate_digest"`
	Tenant                       string                       `json:"tenant,omitempty"`
	Cluster                      string                       `json:"cluster,omitempty"`
	InventorySnapshotID          string                       `json:"inventory_snapshot_id"`
	EvaluatorVersion             string                       `json:"evaluator_version"`
	RuntimeContractImpactVersion string                       `json:"runtime_contract_impact_version,omitempty"`
	RuntimeContractProfileChange RuntimeContractProfileChange `json:"runtime_contract_profile_change,omitempty"`
	CreatedAt                    time.Time                    `json:"created_at"`
	NewlyEligible                []NodeDecisionDelta          `json:"newly_eligible"`
	NewlyBlocked                 []NodeDecisionDelta          `json:"newly_blocked"`
	ChangedObservedOnly          []NodeDecisionDelta          `json:"changed_observed_only"`
	Unchanged                    []NodeDecisionDelta          `json:"unchanged"`
}

type fleetSnapshot struct {
	ID          string         `json:"id"`
	CandidateID string         `json:"candidate_id"`
	Tenant      string         `json:"tenant,omitempty"`
	Cluster     string         `json:"cluster,omitempty"`
	CapturedAt  time.Time      `json:"captured_at"`
	Decisions   []capturedNode `json:"decisions"`
}

type capturedNode struct {
	Node                  string                          `json:"node"`
	Before                decision.Snapshot               `json:"before"`
	After                 decision.Snapshot               `json:"after"`
	BeforeResult          decision.Result                 `json:"before_result"`
	AfterResult           decision.Result                 `json:"after_result"`
	RuntimeContractImpact *CandidateRuntimeContractImpact `json:"runtime_contract_impact,omitempty"`
}

// CreatePreview evaluates a candidate against one frozen fleet input.  Any
// incomplete/stale snapshot rejects the preview rather than producing a
// plausible diff from mixed-time telemetry.
func (m *Manager) CreatePreview(ctx context.Context, actor, candidateID, idempotencyKey string) (*PolicyImpactPreview, bool, error) {
	if err := m.requireSnapshots(); err != nil {
		return nil, false, err
	}
	if m.listNodes == nil {
		return nil, false, owntext.Errorf("%w: node inventory lister is unavailable", ErrUnavailable)
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(candidateID) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("actor, candidate ID, and idempotency key are required")
	}
	candidate, err := m.getCandidate(ctx, candidateID)
	if err != nil {
		return nil, false, err
	}
	if candidate.State != "uploaded" {
		return nil, false, owntext.Errorf("%w: candidate %q is %s", ErrInvalidState, candidate.ID, candidate.State)
	}
	if !candidate.ExpiresAt.After(m.now()) {
		return nil, false, owntext.Errorf("candidate %q is expired", candidate.ID)
	}
	requestDigest := digestJSON(struct {
		CandidateID string `json:"candidate_id"`
		Digest      string `json:"digest"`
	}{candidateID, candidate.NormalizedDigest})

	nodes, err := m.listNodes(ctx)
	if err != nil {
		return nil, false, err
	}
	// Every listed node is validated before the sort touches it: the sort
	// comparator dereferences Name, so a nil or nameless entry must be rejected
	// as an incomplete inventory rather than allowed to panic. The rejection
	// happens before any snapshot is built or the retry key is reserved, so the
	// operator can retry once the inventory is complete. Sorting a caller-owned
	// copy keeps the lister's slice untouched.
	for _, node := range nodes {
		if node == nil || strings.TrimSpace(node.Name) == "" {
			return nil, false, owntext.Errorf("%w: inventory includes an unnamed node", ErrIncompleteInventory)
		}
	}
	nodes = append([]*types.Node(nil), nodes...)
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	captured := make([]capturedNode, 0, len(nodes))
	preview := &PolicyImpactPreview{
		ID: newID("preview"), ResourceVersion: 1, CandidateID: candidate.ID, CandidateDigest: candidate.NormalizedDigest,
		Tenant: candidate.Tenant, Cluster: candidate.Cluster,
		InventorySnapshotID: newID("inventory"), EvaluatorVersion: decision.EvaluatorVersion,
		RuntimeContractImpactVersion: CandidateRuntimeContractImpactVersion,
		RuntimeContractProfileChange: RuntimeContractProfileChangeNone,
		CreatedAt:                    m.now().UTC(),
	}
	if len(candidate.Profiles) > 0 {
		preview.RuntimeContractProfileChange = RuntimeContractProfileChangeReplaced
	}
	for _, node := range nodes {
		if !operationalNodeScopeMatches(node, candidate.Tenant, candidate.Cluster) {
			continue
		}
		before, err := m.buildSnapshot(ctx, node.Name, decision.Request{Class: decision.ActionObserve})
		if err != nil {
			// The capture error can be a Kubernetes error; it goes to the log,
			// not into the text the operator API sends.
			m.log.Warn("candidate preview: capturing a node failed", "node", node.Name, "err", err)
			return nil, false, owntext.Errorf("%w: capture of node %s failed; the controller log has the error", ErrIncompleteInventory, node.Name)
		}
		if !operationalNodeScopeMatches(&before.Node, candidate.Tenant, candidate.Cluster) {
			return nil, false, owntext.Errorf("%w: node %s moved outside candidate tenant/cluster scope during capture", ErrIncompleteInventory, node.Name)
		}
		beforeResult := m.evaluateDecision("preview", before)
		if incomplete(beforeResult) {
			// The readiness summary is KubeNeuron's sentence, as the readiness
			// route returns it.
			return nil, false, owntext.Errorf("%w: node %s has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says: %s",
				ErrIncompleteInventory, node.Name, beforeResult.HumanSummary)
		}
		after, contract, err := snapshotWithCandidate(before, candidate)
		if err != nil {
			return nil, false, owntext.Errorf("candidate decision for node %s: %w", node.Name, err)
		}
		afterResult := m.evaluateDecision("preview", after)
		// An After answer of Unknown normally means the captured inventory is
		// unusable. The one deliberate exception is a candidate profile that
		// selects the node: its report is withheld by design, because no
		// pre-deploy report can attest a profile that is not deployed, so the
		// evaluator's fail-closed Unknown is the correct candidate answer and
		// not an inventory defect.
		if incomplete(afterResult) && contract.impact.AfterDecisionEvidence != RuntimeContractAfterEvidenceCandidateProfileNoReport {
			return nil, false, owntext.Errorf("%w: candidate node %s: %s", ErrIncompleteInventory, node.Name, afterResult.HumanSummary)
		}
		// Defense in depth: a candidate profile can only become Eligible from
		// fresh post-deploy evidence, which a preview never has.
		if contract.impact.ProfileChange == RuntimeContractProfileChangeReplaced && afterResult.State == decision.StateEligible {
			return nil, false, owntext.Errorf("candidate decision for node %s: preview produced Eligible for an undeployed candidate profile", node.Name)
		}
		impact := contract.impact
		delta := NodeDecisionDelta{Node: node.Name, Before: beforeResult, After: afterResult, Changed: !resultsEqual(beforeResult, afterResult), RuntimeContractImpact: &impact}
		switch {
		case beforeResult.State != decision.StateEligible && afterResult.State == decision.StateEligible:
			preview.NewlyEligible = append(preview.NewlyEligible, delta)
		case beforeResult.State == decision.StateEligible && afterResult.State != decision.StateEligible:
			preview.NewlyBlocked = append(preview.NewlyBlocked, delta)
		case beforeResult.State == decision.StateObservedOnly || afterResult.State == decision.StateObservedOnly:
			if delta.Changed {
				preview.ChangedObservedOnly = append(preview.ChangedObservedOnly, delta)
			} else {
				preview.Unchanged = append(preview.Unchanged, delta)
			}
		default:
			if delta.Changed {
				preview.NewlyBlocked = append(preview.NewlyBlocked, delta)
			} else {
				preview.Unchanged = append(preview.Unchanged, delta)
			}
		}
		captured = append(captured, capturedNode{Node: node.Name, Before: before, After: after, BeforeResult: beforeResult, AfterResult: afterResult, RuntimeContractImpact: &impact})
	}

	inventory := fleetSnapshot{ID: preview.InventorySnapshotID, CandidateID: candidate.ID, Tenant: candidate.Tenant, Cluster: candidate.Cluster, CapturedAt: preview.CreatedAt, Decisions: captured}
	inventoryPayload, err := marshalPayload(inventory)
	if err != nil {
		return nil, false, err
	}
	payload, err := marshalPayload(preview)
	if err != nil {
		return nil, false, err
	}
	// Capture/compile validation is intentionally complete before claiming the
	// retry key. An incomplete inventory is a normal, recoverable condition;
	// reserving first would leave a key pointing at no preview and make the
	// operator unable to retry after fresh evidence arrives.
	currentCandidate, err := m.getCandidate(ctx, candidate.ID)
	if err != nil {
		return nil, false, err
	}
	if currentCandidate.ResourceVersion != candidate.ResourceVersion || currentCandidate.State != "uploaded" || currentCandidate.NormalizedDigest != candidate.NormalizedDigest {
		return nil, false, owntext.Errorf("%w: candidate %q changed while its preview was captured", ErrInvalidState, candidate.ID)
	}
	if !currentCandidate.ExpiresAt.After(m.now()) {
		return nil, false, owntext.Errorf("candidate %q is expired", candidate.ID)
	}
	reservation := &types.OperationalIdempotencyRecord{
		Kind: types.ResourcePolicyImpactPreview, Actor: actor, Key: scopedIdempotencyKey("preview", idempotencyKey),
		RequestDigest: requestDigest, ResourceID: preview.ID,
	}
	var previous *PolicyImpactPreview
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		claimed, created, err := w.PutOperationalIdempotency(ctx, reservation)
		if err != nil {
			return err
		}
		if !created {
			if claimed.RequestDigest != requestDigest {
				return ErrIdempotencyConflict
			}
			previous, err = m.getPreviewIn(ctx, w, claimed.ResourceID)
			return err
		}
		if err := w.CreateOperationalResource(ctx, &types.OperationalResource{
			Kind: types.ResourceDecisionSnapshot, ID: inventory.ID, State: "captured", Actor: actor,
			Tenant: candidate.Tenant, Cluster: candidate.Cluster, ConfigDigest: candidate.NormalizedDigest,
			Payload: inventoryPayload, CreatedAt: preview.CreatedAt, UpdatedAt: preview.CreatedAt, ExpiresAt: &candidate.ExpiresAt,
		}); err != nil {
			return err
		}
		if err := w.CreateOperationalResource(ctx, &types.OperationalResource{
			Kind: types.ResourcePolicyImpactPreview, ID: preview.ID, State: "complete", Actor: actor,
			Tenant: candidate.Tenant, Cluster: candidate.Cluster, ConfigDigest: candidate.NormalizedDigest,
			Payload: payload, CreatedAt: preview.CreatedAt, UpdatedAt: preview.CreatedAt, ExpiresAt: &candidate.ExpiresAt, Version: preview.ResourceVersion,
		}); err != nil {
			return err
		}
		if err := m.auditThrough(ctx, w, types.ResourceDecisionSnapshot, inventory.ID, actor, "capture-fleet", idempotencyKey, "", map[string]string{"candidate_id": candidate.ID}, "captured"); err != nil {
			return err
		}
		return m.auditThrough(ctx, w, types.ResourcePolicyImpactPreview, preview.ID, actor, "preview", idempotencyKey, inventory.ID, map[string]string{"candidate_id": candidate.ID}, "complete")
	})
	if err != nil {
		return nil, false, err
	}
	if previous != nil {
		return previous, true, nil
	}
	return preview, false, nil
}

func (m *Manager) getPreview(ctx context.Context, id string) (*PolicyImpactPreview, error) {
	return m.getPreviewIn(ctx, m.resources, id)
}

func (m *Manager) getPreviewIn(ctx context.Context, w store.OperationalWriter, id string) (*PolicyImpactPreview, error) {
	resource, err := w.GetOperationalResource(ctx, types.ResourcePolicyImpactPreview, id)
	if err != nil {
		return nil, err
	}
	var preview PolicyImpactPreview
	if err := json.Unmarshal(resource.Payload, &preview); err != nil {
		return nil, fmt.Errorf("preview %q is corrupt: %w", id, err)
	}
	preview.ResourceVersion = resource.Version
	return &preview, nil
}

func (m *Manager) GetPreview(ctx context.Context, id string) (*PolicyImpactPreview, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	return m.getPreview(ctx, id)
}

// ListPreviews provides the audit/console view of immutable previews. The
// candidate-centric endpoint remains the convenient way to retrieve the
// latest result for one candidate; this list is intentionally stable for
// export and review queues.
func (m *Manager) ListPreviews(ctx context.Context, options OperationalListOptions) ([]*PolicyImpactPreview, error) {
	resources, err := m.listOperationalResources(ctx, types.ResourcePolicyImpactPreview, options)
	if err != nil {
		return nil, err
	}
	out := make([]*PolicyImpactPreview, 0, len(resources))
	for _, resource := range resources {
		var preview PolicyImpactPreview
		if err := json.Unmarshal(resource.Payload, &preview); err != nil {
			return nil, fmt.Errorf("preview %q is corrupt: %w", resource.ID, err)
		}
		preview.ResourceVersion = resource.Version
		out = append(out, &preview)
	}
	return out, nil
}

// LatestPreviewForCandidate returns the most recently created retained preview
// for a candidate.  Preview IDs remain immutable and are exposed inside the
// response; this convenience read powers the candidate-centric REST route.
func (m *Manager) LatestPreviewForCandidate(ctx context.Context, candidateID string) (*PolicyImpactPreview, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	var latest *PolicyImpactPreview
	options := OperationalListOptions{Limit: 500, IncludeExpired: true}
	for {
		resources, err := m.listOperationalResources(ctx, types.ResourcePolicyImpactPreview, options)
		if err != nil {
			return nil, err
		}
		for _, resource := range resources {
			var preview PolicyImpactPreview
			if err := json.Unmarshal(resource.Payload, &preview); err != nil {
				return nil, fmt.Errorf("preview %q is corrupt: %w", resource.ID, err)
			}
			preview.ResourceVersion = resource.Version
			if preview.CandidateID != candidateID {
				continue
			}
			if latest == nil || preview.CreatedAt.After(latest.CreatedAt) || (preview.CreatedAt.Equal(latest.CreatedAt) && preview.ID > latest.ID) {
				copy := preview
				latest = &copy
			}
		}
		if len(resources) < options.Limit {
			break
		}
		last := resources[len(resources)-1]
		if !options.AfterCreatedAt.IsZero() && (last.CreatedAt.Before(options.AfterCreatedAt) || (last.CreatedAt.Equal(options.AfterCreatedAt) && last.ID <= options.AfterID)) {
			return nil, owntext.Errorf("%w: preview cursor did not advance", ErrIncompleteInventory)
		}
		options.AfterCreatedAt, options.AfterID = last.CreatedAt, last.ID
	}
	if latest == nil {
		return nil, store.ErrNotFound
	}
	return latest, nil
}

// snapshotWithCandidate builds the hypothetical After snapshot for one captured
// node and returns the runtime contract statement that explains exactly which
// profile and report it carries:
//
//   - A policy-only candidate is not a profile replacement.  The live profile
//     and captured report stay in place so the policy-impact decision is the
//     live decision under the candidate digest.
//   - A candidate profile that selects the node is carried without the
//     captured report.  A report produced before deployment cannot attest a
//     profile that is not deployed, even if its UID, digest, and versions
//     happen to match, so the evaluator fails closed on missing evidence
//     rather than being handed pre-deploy evidence as candidate proof.
//   - Uncovered, Ambiguous, or Invalid candidate selection keeps the captured
//     report but no profile: the existing reduced-depth fallback that permits
//     observation only and never turns into an action permission. The After
//     snapshot says that no candidate profile selects the node on an
//     Uncovered selection, and that more than one does on an Ambiguous one.
func snapshotWithCandidate(before decision.Snapshot, candidate *CandidateConfiguration) (decision.Snapshot, candidateRuntimeContract, error) {
	after, err := cloneSnapshot(before)
	if err != nil {
		return decision.Snapshot{}, candidateRuntimeContract{}, err
	}
	after.ConfigDigest = candidate.NormalizedDigest
	contract := assessCandidateRuntimeContract(before, candidate)
	switch contract.impact.AfterDecisionEvidence {
	case RuntimeContractAfterEvidenceLiveProfileCapturedReport:
		// Live profile and captured report are preserved verbatim.
	case RuntimeContractAfterEvidenceCandidateProfileNoReport:
		selected := *contract.profile
		after.Profile = &selected
		after.ProfileSelection = ""
		after.Report = nil
		after.EvidenceRefs = withoutAcceleratorReportEvidence(after.EvidenceRefs)
	default:
		after.Profile = nil
		switch contract.impact.StaticSelection {
		case RuntimeContractStaticSelectionUncovered:
			after.ProfileSelection = decision.ProfileSelectionNone
		case RuntimeContractStaticSelectionAmbiguous:
			after.ProfileSelection = decision.ProfileSelectionAmbiguous
		default:
			after.ProfileSelection = ""
		}
	}
	return after, contract, nil
}

// withoutAcceleratorReportEvidence drops accelerator report evidence refs a
// live adapter captured alongside the report.  Once the report itself is
// withheld from a candidate decision, its ref must not remain as an apparent
// evidence source for that decision.
func withoutAcceleratorReportEvidence(refs []decision.EvidenceRef) []decision.EvidenceRef {
	if len(refs) == 0 {
		return refs
	}
	kept := make([]decision.EvidenceRef, 0, len(refs))
	for _, ref := range refs {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ref.Source)), "accelerator-report/") {
			continue
		}
		kept = append(kept, ref)
	}
	return kept
}

func cloneSnapshot(in decision.Snapshot) (decision.Snapshot, error) {
	blob, err := json.Marshal(in)
	if err != nil {
		return decision.Snapshot{}, err
	}
	var out decision.Snapshot
	if err := json.Unmarshal(blob, &out); err != nil {
		return decision.Snapshot{}, err
	}
	return out, nil
}

func incomplete(result decision.Result) bool {
	return result.State == decision.StateUnknown
}

func resultsEqual(a, b decision.Result) bool {
	// ConfigDigest necessarily changes across an accepted candidate and
	// EvaluatedAt may differ by nanoseconds.  The preview's "changed" contract
	// is the outcome/gates/limits an operator would act on.
	if a.State != b.State || len(a.ReasonCodes) != len(b.ReasonCodes) || len(a.AllowedActions) != len(b.AllowedActions) || a.Limits != b.Limits {
		return false
	}
	for i := range a.ReasonCodes {
		if a.ReasonCodes[i] != b.ReasonCodes[i] {
			return false
		}
	}
	for i := range a.AllowedActions {
		if a.AllowedActions[i] != b.AllowedActions[i] {
			return false
		}
	}
	return true
}

// HealthCheckProfile is an explicitly bounded diagnostic capability.
type HealthCheckProfile string

const (
	HealthCheckPassive  HealthCheckProfile = "Passive"
	HealthCheckQuick    HealthCheckProfile = "Quick"
	HealthCheckExtended HealthCheckProfile = "Extended"
)

type HealthCheckRequest struct {
	Node     string             `json:"node"`
	DeviceID string             `json:"device_id,omitempty"`
	Profile  HealthCheckProfile `json:"profile"`
	Reason   string             `json:"reason"`
	Deadline time.Time          `json:"deadline,omitempty"`
	Tenant   string             `json:"tenant,omitempty"`
	Cluster  string             `json:"cluster,omitempty"`
	// These two grants are supplied by the authorization adapter after role
	// and change-budget checks. Extended diagnostics refuse a caller that only
	// claims a profile name; an API layer must make both explicit.
	ElevatedAuthorizationGranted bool   `json:"elevated_authorization_granted,omitempty"`
	DisruptionBudgetApproved     bool   `json:"disruption_budget_approved,omitempty"`
	IdempotencyKey               string `json:"-"`
}

type HealthCheckRun struct {
	ID                 string             `json:"id"`
	ResourceVersion    int                `json:"resource_version"`
	Node               string             `json:"node"`
	DeviceID           string             `json:"device_id,omitempty"`
	Profile            HealthCheckProfile `json:"profile"`
	State              string             `json:"state"`
	Reason             string             `json:"reason"`
	Actor              string             `json:"actor"`
	Tenant             string             `json:"tenant,omitempty"`
	Cluster            string             `json:"cluster,omitempty"`
	DecisionSnapshotID string             `json:"decision_snapshot_id"`
	Decision           decision.Result    `json:"decision"`
	ActionID           string             `json:"action_id,omitempty"`
	Deadline           time.Time          `json:"deadline"`
	EvidenceDigest     string             `json:"evidence_digest,omitempty"`
	Outcome            string             `json:"outcome,omitempty"`
	DiagRuns           int                `json:"diag_runs,omitempty"`
	DiagReading        string             `json:"diag_reading,omitempty"`
	LateResult         *LateResult        `json:"late_result,omitempty"`
	CreatedAt          time.Time          `json:"created_at"`
	UpdatedAt          time.Time          `json:"updated_at"`
	CompletedAt        *time.Time         `json:"completed_at,omitempty"`
}

// LateResult is the result an agent reported for a timed-out check's
// action after the deadline, while it still held the action. The check's
// own state stays timed_out.
type LateResult struct {
	State          string    `json:"state"`
	Outcome        string    `json:"outcome"`
	EvidenceDigest string    `json:"evidence_digest,omitempty"`
	ReceivedAt     time.Time `json:"received_at"`
}

// timedOutHeldNote follows the outcome of a check that timed out while an
// agent still held its action until heldUntil: that agent can still report a
// result. The time is cut down to the whole second, so a result reported
// before the printed time is always taken; when no such time is after now,
// the note names the hold instead.
func timedOutHeldNote(heldUntil, now time.Time) string {
	if end := heldUntil.UTC().Truncate(time.Second); end.After(now) {
		return "If the agent reports a result before " + end.Format(time.RFC3339) + ", it is kept with this check as late_result; the state stays timed_out"
	}
	return "If the agent reports a result while it still holds this check's action, it is kept with this check as late_result; the state stays timed_out"
}

// CreateHealthCheck creates a durable run. Passive runs capture existing
// evidence only; Quick and Extended runs use the existing leased action queue
// with explicit timeout/diag level and cannot bypass the global stop.
func (m *Manager) CreateHealthCheck(ctx context.Context, actor string, request HealthCheckRequest) (*HealthCheckRun, bool, error) {
	if err := m.requireSnapshots(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(request.Node) == "" || strings.TrimSpace(request.Reason) == "" || strings.TrimSpace(request.IdempotencyKey) == "" {
		return nil, false, owntext.New("actor, node, reason, and idempotency key are required")
	}
	if request.Profile != HealthCheckPassive && request.Profile != HealthCheckQuick && request.Profile != HealthCheckExtended {
		return nil, false, owntext.Errorf("unsupported health-check profile %q", request.Profile)
	}
	request.Tenant, request.Cluster = strings.TrimSpace(request.Tenant), strings.TrimSpace(request.Cluster)
	request.DeviceID = strings.TrimSpace(request.DeviceID)
	now := m.now().UTC()
	requestedDeadline := request.Deadline.UTC()
	deadline, err := diagnosticDeadline(now, request.Profile, requestedDeadline)
	if err != nil {
		return nil, false, err
	}
	requestDigest := digestJSON(struct {
		Node, DeviceID, Profile, Reason string
		Tenant, Cluster                 string
		Deadline                        time.Time
		ElevatedAuthorizationGranted    bool
		DisruptionBudgetApproved        bool
	}{request.Node, request.DeviceID, string(request.Profile), request.Reason, strings.TrimSpace(request.Tenant), strings.TrimSpace(request.Cluster), requestedDeadline,
		request.ElevatedAuthorizationGranted, request.DisruptionBudgetApproved})
	reservation := &types.OperationalIdempotencyRecord{
		Kind: types.ResourceHealthCheckRun, Actor: actor, Key: scopedIdempotencyKey("request", request.IdempotencyKey),
		RequestDigest: requestDigest, ResourceID: newID("health"),
	}
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceHealthCheckRun, actor, scopedIdempotencyKey("request", request.IdempotencyKey)); lookupErr == nil {
		if existing.RequestDigest != requestDigest {
			return nil, false, ErrIdempotencyConflict
		}
		run, getErr := m.getHealthCheck(ctx, existing.ResourceID)
		return run, true, getErr
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	decisionRequest := decision.Request{Class: decision.ActionDiagnostic, TargetDeviceID: request.DeviceID}
	if request.Profile == HealthCheckPassive {
		// A Passive check only reads the evidence the node already has, so it
		// is judged as observing the node: its run carries the readiness of
		// the node, Blocked only where readiness is, and completes whatever
		// that says.
		decisionRequest.Class = decision.ActionObserve
	}
	if request.Profile == HealthCheckQuick {
		// A person tests a node in its maintenance window: the window holds
		// automation, not a check someone asks for, and Extended runs only
		// there.
		decisionRequest.AllowDuringMaintenance = true
	}
	if request.Profile == HealthCheckExtended {
		decisionRequest.MaintenanceRequired = true
		decisionRequest.AllowDuringMaintenance = true
		decisionRequest.ApprovalRequired = true
		decisionRequest.ApprovalGranted = request.ElevatedAuthorizationGranted && request.DisruptionBudgetApproved
		decisionRequest.ElevatedAuthorizationGranted = request.ElevatedAuthorizationGranted
		decisionRequest.DisruptionBudgetApproved = request.DisruptionBudgetApproved
	}
	rejoined, err := m.refuseGoneNodeOutsideCluster(ctx, request.Node)
	if err != nil {
		return nil, false, err
	}
	snapshot, err := m.buildSnapshot(ctx, request.Node, decisionRequest)
	if err != nil {
		return nil, false, err
	}
	if err := requireSnapshotScope(snapshot, request.Tenant, request.Cluster); err != nil {
		return nil, false, err
	}
	request.Tenant, request.Cluster = scopeOrNodeLabels(snapshot, request.Tenant, request.Cluster)
	if err := m.requireReportedDevice(ctx, snapshot, rejoined, request.DeviceID); err != nil {
		return nil, false, err
	}
	if request.Profile != HealthCheckPassive && m.workflow == nil {
		return nil, false, owntext.Errorf("%w: diagnostic action queue is unavailable", ErrUnavailable)
	}
	// A quick/extended request must atomically observe the existing queued
	// runs and reserve its own slot before it can enqueue work. The public
	// mutation path is leader-fenced, and this mutex makes that check-and-write
	// sequence deterministic inside the elected controller process.
	m.diagnosticMu.Lock()
	defer m.diagnosticMu.Unlock()
	// A same-key retry may have waited behind the original request. Recheck
	// before testing capacity: the original queued run is its result, not a
	// reason to reject the retry as a second diagnostic.
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceHealthCheckRun, actor, scopedIdempotencyKey("request", request.IdempotencyKey)); lookupErr == nil {
		if existing.RequestDigest != requestDigest {
			return nil, false, ErrIdempotencyConflict
		}
		run, getErr := m.getHealthCheck(ctx, existing.ResourceID)
		return run, true, getErr
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	if request.Profile == HealthCheckPassive {
		snapshot.HealthCheckStopReason = ""
	} else if m.healthCheckStopReason != nil {
		snapshot.HealthCheckStopReason = m.healthCheckStopReason(ctx, request.Node)
	}
	if request.Profile != HealthCheckPassive && snapshot.HealthCheckStopReason == "" {
		if err := m.checkDiagnosticConcurrency(ctx, request.Node); err != nil {
			return nil, false, err
		}
	}
	m.describeHealthCheckHold(ctx, request.Node, &snapshot)
	snapshot.Limits.Deadline = deadline
	var run, replayed *HealthCheckRun
	var resource *types.OperationalResource
	var queuedAction *types.Action
	var capturedID string
	// The key claim, the captured decision, the run and its audit event are one
	// transaction. The diagnostic is queued only after they commit, so an agent
	// can never claim work whose product record does not exist.
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		claimed, created, err := w.PutOperationalIdempotency(ctx, reservation)
		if err != nil {
			return err
		}
		if !created {
			if claimed.RequestDigest != requestDigest {
				return ErrIdempotencyConflict
			}
			replayed, err = m.getHealthCheckIn(ctx, w, claimed.ResourceID)
			return err
		}
		captured, err := m.captureDecision(ctx, w, actor, snapshot, request.IdempotencyKey)
		if err != nil {
			return err
		}
		capturedID = captured.ID
		run = &HealthCheckRun{
			ID: reservation.ResourceID, ResourceVersion: 1, Node: request.Node, DeviceID: request.DeviceID, Profile: request.Profile,
			Reason: request.Reason, Actor: actor, Tenant: request.Tenant, Cluster: request.Cluster,
			DecisionSnapshotID: captured.ID, Decision: captured.Decision,
			Deadline: deadline, CreatedAt: now, UpdatedAt: now,
		}
		if request.Profile == HealthCheckPassive {
			run.State = "completed"
			run.Outcome = "captured existing evidence without device work"
			run.EvidenceDigest = evidenceDigest(captured.Snapshot)
			completed := now
			run.CompletedAt = &completed
		} else {
			if !captured.Decision.Permitted() {
				run.State = "blocked"
				run.Outcome = captured.Decision.HumanSummary
				completed := now
				run.CompletedAt = &completed
			} else {
				run.State = "queued"
				// The agent puts the action ID into the path it posts the
				// result to, and agents of earlier versions do not escape it:
				// "healthcheck/<run ID>" made two path segments there, and the
				// controller answered every result with 404. The run's own ID
				// is one segment as it is.
				run.ActionID = run.ID
				diagLevel := "1"
				if request.Profile == HealthCheckExtended {
					diagLevel = "2"
				}
				queuedAction = &types.Action{
					ID: run.ActionID, Type: types.ActionRunDiag, Timeout: deadline.Sub(now),
					Params: map[string]string{"diag_level": diagLevel, "health_check_id": run.ID, "device_id": request.DeviceID},
				}
				if request.Profile == HealthCheckQuick {
					queuedAction.Params[types.QuickPersistenceRetryParam] = "true"
				}
			}
		}
		payload, err := marshalPayload(run)
		if err != nil {
			return err
		}
		resource = &types.OperationalResource{
			Kind: types.ResourceHealthCheckRun, ID: run.ID, State: run.State, Actor: actor,
			Tenant: request.Tenant, Cluster: request.Cluster, ConfigDigest: run.Decision.ConfigDigest,
			Payload: payload, CreatedAt: now, UpdatedAt: now, ExpiresAt: &deadline, Version: run.ResourceVersion,
		}
		if err := w.CreateOperationalResource(ctx, resource); err != nil {
			return err
		}
		return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, actor, "request", request.IdempotencyKey, captured.ID, map[string]string{"profile": string(run.Profile), "node": run.Node}, run.State)
	})
	if err != nil {
		return nil, false, err
	}
	if replayed != nil {
		return replayed, true, nil
	}
	if queuedAction != nil {
		// The queue is a different store, so it cannot join the transaction
		// above. A queue failure becomes a durable failed run, recorded with its
		// audit event in a second transaction; a retry of the key replays that
		// failed run rather than queueing a second diagnostic.
		if err := m.workflow.EnqueueAction(ctx, request.Node, *queuedAction); err != nil {
			failedAt := m.now().UTC()
			run.State = "failed"
			run.Outcome = "diagnostic action could not be queued before dispatch"
			run.UpdatedAt, run.CompletedAt = failedAt, &failedAt
			run.ResourceVersion = resource.Version + 1
			failedPayload, marshalErr := marshalPayload(run)
			if marshalErr != nil {
				return nil, false, marshalErr
			}
			resource.State, resource.Payload = run.State, failedPayload
			recordErr := m.inTx(ctx, func(w store.OperationalTx) error {
				if err := w.UpdateOperationalResource(ctx, resource, resource.Version); err != nil {
					return err
				}
				return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, "system", "queue-failed", request.IdempotencyKey, capturedID, nil, run.Outcome)
			})
			if recordErr != nil {
				m.log.Warn("health checks: recording a queue failure failed", "run", run.ID, "err", recordErr)
				return nil, false, fmt.Errorf("queue health check: %w (and recording the failure failed too)", err)
			}
			run.ResourceVersion = resource.Version
			return run, false, fmt.Errorf("queue health check: %w", err)
		}
	}
	return run, false, nil
}

// describeHealthCheckHold names, in a snapshot whose request conflicts with
// an owner of node, the health check that owns it when that is the only
// owner: no open incident holds the node's repair slot, and every action
// under a live lease on the node is that check's diagnostic. The check must
// be in progress or timed out; any other owner leaves the snapshot as it is.
// The hold only explains a decision that is already blocked, so a failed
// read is logged and the request is decided without the explanation.
func (m *Manager) describeHealthCheckHold(ctx context.Context, node string, snapshot *decision.Snapshot) {
	if !snapshot.OwnershipConflict || m.workflow == nil {
		return
	}
	leases, ok := m.workflow.(store.ActiveActionLeaseLister)
	if !ok {
		return
	}
	hold, err := m.healthCheckHold(ctx, node, leases)
	if err != nil {
		m.log.Warn("health checks: reading the check that holds the node failed", "node", node, "err", err)
		return
	}
	snapshot.HealthCheckHold = hold
}

// healthCheckHold is the hold that describeHealthCheckHold names, or nil.
func (m *Manager) healthCheckHold(ctx context.Context, node string, leases store.ActiveActionLeaseLister) (*decision.HealthCheckHold, error) {
	incidents, err := m.workflow.ListIncidents(ctx, store.IncidentFilter{Node: node})
	if err != nil {
		return nil, err
	}
	for _, incident := range incidents {
		if incident != nil && !incident.State.Terminal() && incident.RemediationSlotHeld {
			return nil, nil
		}
	}
	held, err := leases.ActiveActionLeases(ctx, node)
	if err != nil {
		return nil, err
	}
	var hold *decision.HealthCheckHold
	for _, action := range held {
		id := action.Action.Params["health_check_id"]
		if action.IncidentID != "" || action.Action.Type != types.ActionRunDiag || id == "" || (hold != nil && hold.ID != id) {
			return nil, nil
		}
		if hold == nil {
			hold = &decision.HealthCheckHold{ID: id}
		}
		if action.LeaseExpiresAt.After(hold.HeldUntil) {
			hold.HeldUntil = action.LeaseExpiresAt
		}
	}
	if hold == nil {
		return nil, nil
	}
	run, err := m.getHealthCheck(ctx, hold.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if run.State != "queued" && run.State != "timed_out" {
		return nil, nil
	}
	hold.State, hold.Deadline = run.State, run.Deadline.UTC()
	return hold, nil
}

func (m *Manager) checkDiagnosticConcurrency(ctx context.Context, node string) error {
	resources, err := m.resources.ListOperationalResources(ctx, types.OperationalResourceFilter{
		Kind: types.ResourceHealthCheckRun, State: "queued", Limit: 500, IncludeExpired: true,
	})
	if err != nil {
		return err
	}
	fleet, nodeActive := 0, 0
	for _, resource := range resources {
		var run HealthCheckRun
		if err := json.Unmarshal(resource.Payload, &run); err != nil {
			return fmt.Errorf("health check %q is corrupt: %w", resource.ID, err)
		}
		fleet++
		if run.Node == node {
			nodeActive++
		}
	}
	if nodeActive >= maxNodeActiveDiagnostics {
		return owntext.Errorf("diagnostic concurrency limit reached for node %q", node)
	}
	if fleet >= maxFleetActiveDiagnostics {
		return owntext.Errorf("fleet diagnostic concurrency limit reached (%d)", maxFleetActiveDiagnostics)
	}
	return nil
}

func diagnosticDeadline(now time.Time, profile HealthCheckProfile, requested time.Time) (time.Time, error) {
	max := maxQuickDiagnosticTimeout
	if profile == HealthCheckExtended {
		max = maxExtendedDiagnosticTimeout
	}
	if requested.IsZero() {
		return now.Add(max), nil
	}
	requested = requested.UTC()
	if !requested.After(now) || requested.After(now.Add(max)) {
		return time.Time{}, owntext.Errorf("%s diagnostic deadline must be in the next %s", profile, max)
	}
	return requested, nil
}

func (m *Manager) getHealthCheck(ctx context.Context, id string) (*HealthCheckRun, error) {
	return m.getHealthCheckIn(ctx, m.resources, id)
}

func (m *Manager) getHealthCheckIn(ctx context.Context, w store.OperationalWriter, id string) (*HealthCheckRun, error) {
	resource, err := w.GetOperationalResource(ctx, types.ResourceHealthCheckRun, id)
	if err != nil {
		return nil, err
	}
	var run HealthCheckRun
	if err := json.Unmarshal(resource.Payload, &run); err != nil {
		return nil, fmt.Errorf("health check %q is corrupt: %w", id, err)
	}
	run.ResourceVersion = resource.Version
	return &run, nil
}

func (m *Manager) GetHealthCheck(ctx context.Context, id string) (*HealthCheckRun, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	return m.getHealthCheck(ctx, id)
}

// ListNodeHealthChecks is retained for callers that only need the first page.
// New REST callers use ListNodeHealthChecksPage so an active node's oldest
// records cannot silently disappear after the shared store's 500-row scan cap.
func (m *Manager) ListNodeHealthChecks(ctx context.Context, node string, limit int) ([]*HealthCheckRun, error) {
	runs, _, _, err := m.ListNodeHealthChecksPage(ctx, node, OperationalListOptions{Limit: limit, IncludeExpired: true})
	return runs, err
}

// ListNodeHealthChecksPage filters a stable operational-resource stream by
// node while retaining the underlying (created_at,id) cursor. The cursor is
// the last returned match, rather than the last scanned non-match, so a resume
// never skips a health check interleaved with another node's history.
func (m *Manager) ListNodeHealthChecksPage(ctx context.Context, node string, options OperationalListOptions) ([]*HealthCheckRun, time.Time, string, error) {
	if err := m.requireResources(); err != nil {
		return nil, time.Time{}, "", err
	}
	if strings.TrimSpace(node) == "" {
		return nil, time.Time{}, "", owntext.New("node is required")
	}
	if options.Limit <= 0 {
		options.Limit = 100
	}
	if options.Limit > 500 {
		return nil, time.Time{}, "", owntext.New("health-check limit exceeds 500")
	}
	// Node is inside the normalized payload rather than an envelope column, so
	// scan in store-sized pages. This keeps the SQL shared by SQLite/PostgreSQL
	// portable while still providing a complete cursor-paged node history.
	scan := options
	scan.Limit = 500
	out := make([]*HealthCheckRun, 0)
	for {
		resources, err := m.listOperationalResources(ctx, types.ResourceHealthCheckRun, scan)
		if err != nil {
			return nil, time.Time{}, "", err
		}
		for _, resource := range resources {
			var run HealthCheckRun
			if err := json.Unmarshal(resource.Payload, &run); err != nil {
				return nil, time.Time{}, "", fmt.Errorf("health check %q is corrupt: %w", resource.ID, err)
			}
			run.ResourceVersion = resource.Version
			if run.Node != node {
				continue
			}
			if len(out) == options.Limit {
				last := out[len(out)-1]
				return out, last.CreatedAt, last.ID, nil
			}
			out = append(out, &run)
		}
		if len(resources) < scan.Limit {
			return out, time.Time{}, "", nil
		}
		last := resources[len(resources)-1]
		if !scan.AfterCreatedAt.IsZero() && (last.CreatedAt.Before(scan.AfterCreatedAt) || (last.CreatedAt.Equal(scan.AfterCreatedAt) && last.ID <= scan.AfterID)) {
			return nil, time.Time{}, "", owntext.Errorf("%w: health-check cursor did not advance", ErrIncompleteInventory)
		}
		scan.AfterCreatedAt, scan.AfterID = last.CreatedAt, last.ID
	}
}

// ListHealthChecks returns durable checks across a tenant/cluster page. Use
// ListNodeHealthChecks for the node drill-down route; this method is the
// console queue/export backing path.
func (m *Manager) ListHealthChecks(ctx context.Context, options OperationalListOptions) ([]*HealthCheckRun, error) {
	resources, err := m.listOperationalResources(ctx, types.ResourceHealthCheckRun, options)
	if err != nil {
		return nil, err
	}
	out := make([]*HealthCheckRun, 0, len(resources))
	for _, resource := range resources {
		var run HealthCheckRun
		if err := json.Unmarshal(resource.Payload, &run); err != nil {
			return nil, fmt.Errorf("health check %q is corrupt: %w", resource.ID, err)
		}
		run.ResourceVersion = resource.Version
		out = append(out, &run)
	}
	return out, nil
}

// CancelHealthCheck transitions only a queued run.  A leased action may have
// started on an agent already; that case remains running until its bounded
// outcome is observed instead of falsely reporting a cancellation.
func (m *Manager) CancelHealthCheck(ctx context.Context, actor, id string, expectedVersion int) (*HealthCheckRun, error) {
	run, _, err := m.cancelHealthCheck(ctx, actor, id, expectedVersion, nil)
	return run, err
}

// cancelHealthCheck tombstones the queued diagnostic, then records the
// cancelled run and its audit event in one transaction, together with the
// request's idempotency key when claim is set. The queue is a separate store,
// so the tombstone comes first: it is the irreversible half, and it only
// succeeds for an action no agent has claimed. If the transaction then fails,
// a retry finds the action already cancelled and records the run.
func (m *Manager) cancelHealthCheck(ctx context.Context, actor, id string, expectedVersion int, claim func(store.OperationalTx) (bool, error)) (*HealthCheckRun, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	resource, err := m.resources.GetOperationalResource(ctx, types.ResourceHealthCheckRun, id)
	if err != nil {
		return nil, false, err
	}
	if expectedVersion > 0 && expectedVersion != resource.Version {
		return nil, false, store.ErrOperationalConflict
	}
	var run HealthCheckRun
	if err := json.Unmarshal(resource.Payload, &run); err != nil {
		return nil, false, err
	}
	if run.State != "queued" {
		return nil, false, owntext.Errorf("%w: health check %q is %s", ErrInvalidState, id, run.State)
	}
	canceller, ok := m.workflow.(store.PendingActionCanceller)
	if !ok {
		return nil, false, owntext.Errorf("%w: queue does not support pending-action cancellation", ErrUnavailable)
	}
	cancelled, err := canceller.CancelPendingAction(ctx, run.ActionID)
	if err != nil {
		return nil, false, err
	}
	if !cancelled {
		queued, getErr := m.workflow.GetAction(ctx, run.ActionID)
		if getErr != nil || !queued.Cancelled {
			return nil, false, owntext.Errorf("%w: health check action is no longer pending", ErrInvalidState)
		}
		// Cancelled by an earlier attempt whose record did not commit.
	}
	var result, replayed *HealthCheckRun
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		if claim != nil {
			replay, err := claim(w)
			if err != nil {
				return err
			}
			if replay {
				replayed, err = m.getHealthCheckIn(ctx, w, id)
				if err == nil && replayed.State != "cancelled" {
					return owntext.Errorf("%w: prior health-check cancellation did not complete", ErrInvalidState)
				}
				return err
			}
		}
		current, err := w.GetOperationalResource(ctx, types.ResourceHealthCheckRun, id)
		if err != nil {
			return err
		}
		if current.Version != resource.Version {
			return store.ErrOperationalConflict
		}
		now := m.now().UTC()
		run.State, run.Outcome, run.UpdatedAt = "cancelled", "cancelled by operator before agent claim", now
		run.CompletedAt = &now
		run.ResourceVersion = current.Version + 1
		payload, err := marshalPayload(run)
		if err != nil {
			return err
		}
		current.State, current.Actor, current.Payload = run.State, actor, payload
		if err := w.UpdateOperationalResource(ctx, current, current.Version); err != nil {
			return err
		}
		run.ResourceVersion = current.Version
		result = &run
		return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, id, actor, "cancel", "", run.DecisionSnapshotID, nil, run.Outcome)
	})
	if err != nil {
		return nil, false, err
	}
	if replayed != nil {
		return replayed, true, nil
	}
	return result, false, nil
}

// CancelHealthCheckRequest is the public idempotent cancellation operation.
// A retry after a successful cancellation returns the durable terminal run;
// it never tries to tombstone a leased agent action a second time.
func (m *Manager) CancelHealthCheckRequest(ctx context.Context, actor, id, idempotencyKey string, expectedVersion int) (*HealthCheckRun, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(id) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("actor, health-check ID, and idempotency key are required")
	}
	digest := digestJSON(struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expected_version"`
		Action          string `json:"action"`
	}{ID: id, ExpectedVersion: expectedVersion, Action: "cancel"})
	storageKey := scopedIdempotencyKey("cancel", idempotencyKey)
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceHealthCheckRun, actor, storageKey); lookupErr == nil {
		if existing.RequestDigest != digest || existing.ResourceID != id {
			return nil, false, ErrIdempotencyConflict
		}
		run, getErr := m.getHealthCheck(ctx, id)
		if getErr != nil {
			return nil, false, getErr
		}
		if run.State != "cancelled" {
			return nil, false, owntext.Errorf("%w: prior health-check cancellation did not complete", ErrInvalidState)
		}
		return run, true, nil
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	// Reject stale/terminal requests before reserving their key. A client can
	// then reread a run that was claimed by an agent and make an appropriate
	// next decision instead of being trapped behind a failed cancellation key.
	resource, err := m.resources.GetOperationalResource(ctx, types.ResourceHealthCheckRun, id)
	if err != nil {
		return nil, false, err
	}
	if expectedVersion > 0 && expectedVersion != resource.Version {
		return nil, false, store.ErrOperationalConflict
	}
	var current HealthCheckRun
	if err := json.Unmarshal(resource.Payload, &current); err != nil {
		return nil, false, fmt.Errorf("health check %q is corrupt: %w", id, err)
	}
	if current.State != "queued" {
		return nil, false, owntext.Errorf("%w: health check %q is %s", ErrInvalidState, id, current.State)
	}
	if _, ok := m.workflow.(store.PendingActionCanceller); !ok {
		return nil, false, owntext.Errorf("%w: queue does not support pending-action cancellation", ErrUnavailable)
	}
	return m.cancelHealthCheck(ctx, actor, id, expectedVersion, func(w store.OperationalTx) (bool, error) {
		record, created, err := w.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
			Kind: types.ResourceHealthCheckRun, Actor: actor, Key: storageKey, RequestDigest: digest, ResourceID: id,
		})
		if err != nil {
			return false, err
		}
		if !created && (record.RequestDigest != digest || record.ResourceID != id) {
			return false, ErrIdempotencyConflict
		}
		return !created, nil
	})
}

// ReconcileHealthChecks observes action completion, cancellation and timeout,
// and then cancels what a timed-out check leaves in the queue. It performs no
// new device work; queue delivery remains owned by the agent protocol and
// global emergency-stop path.
func (m *Manager) ReconcileHealthChecks(ctx context.Context) error {
	if err := m.requireResources(); err != nil {
		return err
	}
	if m.workflow == nil {
		return nil
	}
	observed := m.observeQueuedHealthChecks(ctx)
	return errors.Join(observed, m.settleTimedOutHealthChecks(ctx))
}

// observeQueuedHealthChecks moves each queued run to the outcome of its
// action, or to timed_out once its deadline has passed.
func (m *Manager) observeQueuedHealthChecks(ctx context.Context) error {
	return m.reconcileQueuedHealthChecks(ctx, "")
}

// StopQueuedHealthChecks records the reason for a safety transition before
// the controller cancels the rest of the action queue.
func (m *Manager) StopQueuedHealthChecks(ctx context.Context, reason decision.ReasonCode) error {
	if reason != decision.HealthCheckPaused && reason != decision.HealthCheckDryRun {
		return fmt.Errorf("unexpected dispatch stop reason %q", reason)
	}
	return m.reconcileQueuedHealthChecks(ctx, reason)
}

func (m *Manager) reconcileQueuedHealthChecks(ctx context.Context, stopReason decision.ReasonCode) error {
	filter := types.OperationalResourceFilter{ReconcileWork: true, Kind: types.ResourceHealthCheckRun, State: "queued", Limit: 500, IncludeExpired: true}
	var cursor workCursor
	for {
		resources, err := m.resources.ListOperationalResources(ctx, filter)
		if err != nil {
			return err
		}
		for _, resource := range resources {
			var run HealthCheckRun
			if err := json.Unmarshal(resource.Payload, &run); err != nil {
				return fmt.Errorf("health check %q is corrupt: %w", resource.ID, err)
			}
			queued, err := m.workflow.GetAction(ctx, run.ActionID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			now := m.now().UTC()
			changed := false
			cancelUnissued := false
			diagReading := ""
			if stopReason != "" && (errors.Is(err, store.ErrNotFound) || queued.Attempts != 0 || queued.Cancelled || queued.Done || queued.Dead) {
				continue
			}
			stopped := stopReason
			if stopped == "" && m.healthCheckStopReason != nil {
				stopped = m.healthCheckStopReason(ctx, run.Node)
			}
			switch {
			case errors.Is(err, store.ErrNotFound):
				run.State, run.Outcome, changed = "failed", "diagnostic action record disappeared", true
			case queued.Cancelled:
				run.State, run.Outcome, changed = "cancelled", "cancelled by safety stop or operator", true
			case queued.Done:
				run.State, run.Outcome, run.EvidenceDigest, diagReading = diagnosticActionResultSummary(queued.Result, func() []int {
					return m.persistenceModeOffGPUs(ctx, run.Node)
				})
				if run.Profile == HealthCheckQuick && queued.Result != nil {
					if diag, ok := types.ParseDiagResult(queued.Result.Diag); ok {
						run.DiagRuns = diag.Runs
						if diag.Runs == 2 {
							run.DiagReading = diagReading
						}
					}
				}
				changed = true
			case queued.Dead:
				run.State, run.Outcome, changed = "failed", "diagnostic action exhausted its lease retry budget", true
			case queued.Attempts == 0 && stopped != "":
				cancelUnissued = true
				run.State, run.Outcome, changed = "cancelled", "This check was cancelled before the agent received it: "+decision.HealthCheckExplanation(stopped, run.Node), true
			case now.After(run.Deadline):
				cancelUnissued = queued.Attempts == 0
				run.State, changed = "timed_out", true
				if cancelUnissued {
					run.Outcome = "The agent was not given this check before its deadline. Run the check again once the agent on the node reports; to see whether it does: kubeneuronctl health"
				} else {
					run.Outcome = "The controller issued this check but received no result before the deadline. See the agent's log on the node"
				}
			}
			if !changed {
				continue
			}
			run.UpdatedAt, run.CompletedAt = now, &now
			run.ResourceVersion = resource.Version + 1
			payload, err := marshalPayload(run)
			if err != nil {
				return err
			}
			resource.State, resource.Payload = run.State, payload
			err = m.inTx(ctx, func(w store.OperationalTx) error {
				if cancelUnissued {
					cancelled, err := w.CancelUnissuedAction(ctx, run.ActionID)
					if err != nil {
						return err
					}
					if !cancelled {
						return store.ErrOperationalConflict
					}
				}
				if run.State == "timed_out" && !cancelUnissued {
					cancelled, err := w.CancelUnheldAction(ctx, run.ActionID)
					if err != nil {
						return err
					}
					if cancelled {
						if err := m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, "system", "cancel-action", "", run.DecisionSnapshotID, map[string]string{"action_id": run.ActionID}, "the check had timed out and no agent held its action; the action was cancelled and is not issued again"); err != nil {
							return err
						}
					} else {
						run.Outcome += ". " + timedOutHeldNote(queued.LeaseExpiresAt, now)
						if resource.Payload, err = marshalPayload(run); err != nil {
							return err
						}
					}
				}
				if err := w.UpdateOperationalResource(ctx, resource, resource.Version); err != nil {
					return err
				}
				var details map[string]string
				if diagReading != "" {
					details = map[string]string{"diag_reading": diagReading}
				}
				if run.DiagRuns != 0 {
					if details == nil {
						details = map[string]string{}
					}
					details["diag_runs"] = strconv.Itoa(run.DiagRuns)
				}
				return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, "system", "complete", "", run.DecisionSnapshotID, details, run.Outcome)
			})
			if err != nil {
				if errors.Is(err, store.ErrOperationalConflict) {
					continue
				}
				return err
			}
			run.ResourceVersion = resource.Version
		}
		if len(resources) < filter.Limit {
			return nil
		}
		last := resources[len(resources)-1]
		if !cursor.advance(last.CreatedAt, last.ID) {
			return owntext.Errorf("%w: health-check reconciliation cursor did not advance", ErrIncompleteInventory)
		}
		filter.AfterCreatedAt, filter.AfterID = last.CreatedAt, last.ID
	}
}

// RecordHealthCheckActionResult is called once an agent's result for
// actionID, the action of health check runID, has been stored, while the
// agent still held the action. A check that already timed out keeps that
// result as its late_result, written once with a late-result audit event;
// its state stays timed_out. A check still queued is written again unchanged
// under its next version, so that a reconciliation that read the check, and
// the action before this result, cannot write timed_out over it: its write
// conflicts and the next pass completes the check from the result. Any other
// check is left as it is.
func (m *Manager) RecordHealthCheckActionResult(ctx context.Context, runID, actionID string) error {
	if m.resources == nil || m.workflow == nil {
		return nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		resource, err := m.resources.GetOperationalResource(ctx, types.ResourceHealthCheckRun, runID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var run HealthCheckRun
		if err := json.Unmarshal(resource.Payload, &run); err != nil {
			return fmt.Errorf("health check %q is corrupt: %w", runID, err)
		}
		if run.ActionID != actionID {
			return nil
		}
		version := resource.Version
		run.ResourceVersion = version + 1
		switch {
		case run.State == "queued":
			if resource.Payload, err = marshalPayload(run); err != nil {
				return err
			}
			err = m.resources.UpdateOperationalResource(ctx, resource, version)
		case run.State == "timed_out" && run.LateResult == nil:
			var queued *types.QueuedAction
			if queued, err = m.workflow.GetAction(ctx, actionID); err != nil {
				return err
			}
			if !queued.Done {
				return nil
			}
			state, outcome, evidence, _ := diagnosticActionResultSummary(queued.Result, func() []int {
				return m.persistenceModeOffGPUs(ctx, run.Node)
			})
			now := m.now().UTC()
			run.LateResult = &LateResult{State: state, Outcome: outcome, EvidenceDigest: evidence, ReceivedAt: now}
			run.UpdatedAt = now
			if resource.Payload, err = marshalPayload(run); err != nil {
				return err
			}
			err = m.inTx(ctx, func(w store.OperationalTx) error {
				if err := w.UpdateOperationalResource(ctx, resource, version); err != nil {
					return err
				}
				return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, "system", "late-result", "", run.DecisionSnapshotID, map[string]string{"action_id": actionID, "state": state}, outcome)
			})
		default:
			return nil
		}
		if !errors.Is(err, store.ErrOperationalConflict) {
			return err
		}
	}
	return owntext.Errorf("%w: health check %q kept changing while its action's result was recorded", store.ErrOperationalConflict, runID)
}

// settleTimedOutHealthChecks cancels the action a timed-out check leaves in
// the queue. At the deadline only an action no agent has claimed is
// cancelled: one under a lease may still be running on its node, so it stays
// leased, and the claim passes it over from then on. Once its lease has
// expired the action is provably not executing, and it is cancelled here,
// with an audit event on the run and a line in the log. Left leased, the row
// would outlive its run, and the claim would issue it again once retention
// removed the run. An action still under its lease is left for a later pass.
// Only a timed-out run can leave an unfinished action: every other end state
// is reached from a terminal action or from none, and an operator cannot
// cancel a check whose action an agent has claimed.
func (m *Manager) settleTimedOutHealthChecks(ctx context.Context) error {
	canceller, ok := m.workflow.(store.UnheldActionCanceller)
	if !ok {
		return nil
	}
	filter := types.OperationalResourceFilter{ReconcileWork: true, Kind: types.ResourceHealthCheckRun, State: "timed_out", Limit: 500, IncludeExpired: true}
	var cursor workCursor
	for {
		resources, err := m.resources.ListOperationalResources(ctx, filter)
		if err != nil {
			return err
		}
		for _, resource := range resources {
			var run HealthCheckRun
			if err := json.Unmarshal(resource.Payload, &run); err != nil {
				return fmt.Errorf("health check %q is corrupt: %w", resource.ID, err)
			}
			if run.ActionID == "" {
				continue
			}
			queued, err := m.workflow.GetAction(ctx, run.ActionID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if queued.Terminal() {
				continue
			}
			cancelled, err := canceller.CancelUnheldAction(ctx, run.ActionID)
			if err != nil {
				return err
			}
			if !cancelled {
				continue
			}
			err = m.inTx(ctx, func(w store.OperationalTx) error {
				return m.auditThrough(ctx, w, types.ResourceHealthCheckRun, run.ID, "system", "cancel-action", "", run.DecisionSnapshotID,
					map[string]string{"action_id": run.ActionID}, "the check had timed out and no agent held its action; the action was cancelled and is not issued again")
			})
			if err != nil {
				return fmt.Errorf("health check %q: its action %q was cancelled, but the audit event was not recorded: %w", run.ID, run.ActionID, err)
			}
			m.log.Info("health checks: cancelled the action of a timed-out check, which no agent held; it is not issued again",
				"health_check", run.ID, "action", run.ActionID, "node", run.Node)
		}
		if len(resources) < filter.Limit {
			return nil
		}
		last := resources[len(resources)-1]
		if !cursor.advance(last.CreatedAt, last.ID) {
			return owntext.Errorf("%w: health-check settlement cursor did not advance", ErrIncompleteInventory)
		}
		filter.AfterCreatedAt, filter.AfterID = last.CreatedAt, last.ID
	}
}

// diagnosticActionResultSummary intentionally does not copy command output or
// error prose into a generally readable HealthCheckRun. Agent diagnostics can
// contain workload names, process arguments, paths, and occasionally secret
// material. The queue remains the restricted raw-evidence store; this product
// summary carries a content digest and a concise, safe outcome instead.
//
// reading supplies the fixed diag_reading token for an unreadable failure
// or a successful retry that excluded the persistence-mode requirement.
// For unreadable failures, persistenceOff supplies the indices of GPUs
// reported with persistence mode off in a fresh NVIDIA report.
func diagnosticActionResultSummary(result *types.ActionResult, persistenceOff func() []int) (state, outcome, evidence, reading string) {
	if result == nil {
		return "failed", "diagnostic action completed without a result", "", ""
	}
	blob, err := json.Marshal(result)
	if err == nil {
		evidence = digestBytes(blob)
	}
	// The agent's reading of DCGM's result picks the sentence; the state
	// comes from the exit status alone, as it did before the reading.
	diag, read := types.ParseDiagResult(result.Diag)
	if result.OK {
		if read && diag.Passed && diag.Runs == 2 {
			return "completed", diagPersistenceExcludedOutcome, evidence, "persistence-mode-excluded"
		}
		if read && diag.Passed {
			return "completed", diagPassedOutcome, evidence, ""
		}
		return "completed", "diagnostic ended without an error, but KubeNeuron has no passing reading of its result. This outcome does not say that any DCGM test passed. No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID", evidence, ""
	}
	if result.Refusal == types.RefusalNoDCGMClient {
		// A fixed text, not the agent's prose: the diagnostic never started.
		return "failed", types.NoDCGMClientMessage, evidence, ""
	}
	// An agent that says it could not read the result has looked at the
	// output already: dcgmi's prose is not searched for "not supported",
	// which DCGM also prints of a test it skipped.
	if read && diag.Unread != "" {
		if persistenceOff != nil {
			if gpus := persistenceOff(); len(gpus) > 0 {
				return "failed", diagUnreadPersistenceOutcome(gpus), evidence, diagReadingPersistenceOff
			}
		}
		if diag.Unread == types.DiagUnreadNoJSON {
			return "failed", diagUnreadNoJSONOutcome, evidence, diag.Unread
		}
		return "failed", diagUnreadOutcome, evidence, diag.Unread
	}
	// Failed tests the agent read come first: DCGM's JSON can say "not
	// supported" of a test it skipped, which is not the agent's capability.
	if read && !diag.Passed {
		// A text table identifies the test but carries no error code.
		// Keep the fresh setting hint separate from DCGM's finding.
		if len(diag.Failed) == 1 && diag.Unnamed == 0 && diag.Failed[0].Name == "software" &&
			len(diag.Failed[0].Codes) == 0 && persistenceOff != nil {
			if gpus := persistenceOff(); len(gpus) > 0 {
				return "failed", "DCGM's software test failed. The agent's latest report shows DCGM reading persistence mode off on " +
					diagGPUs(gpus) + ". This does not establish the cause of the failure. See docs/operations.md#gpu-persistence-mode-and-dcgms-software-test", evidence, ""
			}
		}
		return "failed", diagFailedOutcome(diag), evidence, ""
	}
	combined := strings.ToLower(result.Error + "\n" + result.Output)
	if strings.Contains(combined, "unsupported") || strings.Contains(combined, "not supported") {
		return "failed", "diagnostic capability is unsupported by the reporting agent", evidence, ""
	}
	return "failed", "diagnostic action failed and KubeNeuron has no reading of its result. This outcome does not say that the GPU is faulty. To learn more, look for this health check's ID in the log of the agent Pod on the node and in the agent's action journal on the node, /var/lib/kube-neuron/actions.jsonl; no KubeNeuron command shows either", evidence, ""
}

// diagReadingPersistenceOff is the audit detail diag_reading of an unread
// failure on a node whose fresh report says persistence mode is off.
const diagReadingPersistenceOff = "persistence-mode-off-reported"

// persistenceModeOffGPUs is the indices of the GPUs that the node's fresh
// NVIDIA report says have persistence mode off: the rule of the readiness
// hint. The report alone answers that, so the request is one that does not
// depend on a maintenance window. A snapshot that cannot be built gives none.
func (m *Manager) persistenceModeOffGPUs(ctx context.Context, node string) []int {
	if m.buildSnapshot == nil {
		return nil
	}
	snapshot, err := m.buildSnapshot(ctx, node, decision.Request{Class: decision.ActionObserve, AllowDuringMaintenance: true})
	if err != nil {
		return nil
	}
	return decision.PersistenceModeOffGPUs(snapshot)
}

// diagUnreadPersistenceOutcome is the outcome of an unread failure on a node
// whose fresh report says persistence mode is off on gpus, in product's
// words: "on GPU 0", "on GPUs 0, 1".
func diagUnreadPersistenceOutcome(gpus []int) string {
	return "diagnostic failed and its result could not be read; the agent's latest report shows DCGM reading persistence mode off on " +
		diagGPUs(gpus) + ". KubeNeuron could not identify the failed test. DCGM's software test can fail a GPU with persistence mode off: " +
		"see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test. This outcome does not say that the GPU is faulty"
}

func diagGPUs(gpus []int) string {
	names := make([]string, len(gpus))
	for i, gpu := range gpus {
		names[i] = strconv.Itoa(gpu)
	}
	on := "GPU "
	if len(gpus) > 1 {
		on = "GPUs "
	}
	return on + strings.Join(names, ", ")
}

// maxDiagTestsShown is how many failed tests an outcome names.
const maxDiagTestsShown = 3

// The outcomes of a DCGM diagnostic the agent read, in product's words. They
// name the test only: none says whether a GPU is healthy or faulty.
const (
	diagPersistenceExcludedOutcome = "diagnostic completed on a second run without DCGM's persistence-mode requirement; the DCGM tests that ran passed. In the first run DCGM's software test failed: DCGM reported that persistence mode is disabled for a GPU on the node. See docs/operations.md#gpu-persistence-mode-and-dcgms-software-test. This outcome does not say that persistence mode is on"
	diagPassedOutcome              = "diagnostic completed; the DCGM tests that ran passed"
	diagUnreadNoJSONOutcome        = "diagnostic failed and its result could not be read: the DCGM client on this node has no JSON output for diagnostics. " +
		"KubeNeuron could not identify the failed test. This outcome does not say that the GPU is faulty. Use a DCGM version whose dcgmi diag accepts --json, then run the check again"
	diagUnreadOutcome = "diagnostic failed and its result could not be read on this node. " +
		"KubeNeuron could not identify the failed test. This outcome does not say that the GPU is faulty. " +
		"No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID"
	diagPersistenceOutcome = "DCGM's software test failed: DCGM reported that persistence mode is disabled for a GPU on the node. Whether persistence mode is on depends on how the driver was installed on the node: see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test"
)

// diagFailedOutcome is the outcome of a diagnostic whose result the agent
// read as failed.
func diagFailedOutcome(diag types.DiagResult) string {
	// Persistence mode only when it is the whole story: the one failed test
	// is software, with that code and no other.
	if diag.OnlyPersistenceModeFailure() {
		return diagPersistenceOutcome
	}
	var names []string
	other := diag.Unnamed
	for _, test := range diag.Failed {
		if types.KnownDiagTestName(test.Name) {
			names = append(names, test.Name)
		} else {
			other++
		}
	}
	switch {
	case len(names) == 0 && other == 1:
		return "a DCGM test failed"
	case len(names) == 0:
		return fmt.Sprintf("%d DCGM tests failed", other)
	case len(names) == 1 && other == 0:
		return "DCGM's " + names[0] + " test failed"
	}
	if len(names) > maxDiagTestsShown {
		other += len(names) - maxDiagTestsShown
		names = names[:maxDiagTestsShown]
	}
	if other > 0 {
		names = append(names, fmt.Sprintf("%d more", other))
	}
	last := len(names) - 1
	return "DCGM tests failed: " + strings.Join(names[:last], ", ") + " and " + names[last]
}

type SimulationRequest struct {
	Node           string                       `json:"node"`
	DeviceID       string                       `json:"device_id,omitempty"`
	Action         types.AcceleratorAction      `json:"action,omitempty"`
	Scope          types.AcceleratorTargetScope `json:"scope,omitempty"`
	Class          types.ProblemClass           `json:"class"`
	Severity       types.Severity               `json:"severity,omitempty"`
	Rationale      string                       `json:"rationale"`
	Tenant         string                       `json:"tenant,omitempty"`
	Cluster        string                       `json:"cluster,omitempty"`
	IdempotencyKey string                       `json:"-"`
}

type SimulationStep struct {
	ID               string   `json:"id"`
	Action           string   `json:"action"`
	DependsOn        []string `json:"depends_on,omitempty"`
	Lock             string   `json:"lock,omitempty"`
	ExpectedEvidence []string `json:"expected_evidence,omitempty"`
	WouldRun         bool     `json:"would_run"`
	Reason           string   `json:"reason,omitempty"`
}

type RemediationSimulation struct {
	ID              string `json:"id"`
	ResourceVersion int    `json:"resource_version"`
	Node            string `json:"node"`
	DeviceID        string `json:"device_id,omitempty"`
	// Action and Scope bind a later autonomy envelope to the exact simulated
	// hardware effect.  Older snapshots without these fields intentionally
	// cannot qualify an autonomy plan; treating an observe-only simulation
	// as authority for a reset would violate the frozen-plan contract.
	Action             types.AcceleratorAction      `json:"action,omitempty"`
	Scope              types.AcceleratorTargetScope `json:"scope,omitempty"`
	Class              types.ProblemClass           `json:"class"`
	Severity           types.Severity               `json:"severity"`
	Rationale          string                       `json:"rationale"`
	Actor              string                       `json:"actor"`
	Tenant             string                       `json:"tenant,omitempty"`
	Cluster            string                       `json:"cluster,omitempty"`
	DecisionSnapshotID string                       `json:"decision_snapshot_id"`
	Decision           decision.Result              `json:"decision"`
	Steps              []SimulationStep             `json:"steps"`
	CreatedAt          time.Time                    `json:"created_at"`
	IncidentID         string                       `json:"incident_id,omitempty"`
}

func (m *Manager) CreateSimulation(ctx context.Context, actor string, request SimulationRequest) (*RemediationSimulation, bool, error) {
	if err := m.requireSnapshots(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(request.Node) == "" || strings.TrimSpace(request.Rationale) == "" || strings.TrimSpace(request.IdempotencyKey) == "" || strings.TrimSpace(string(request.Class)) == "" {
		return nil, false, owntext.New("actor, node, class, rationale, and idempotency key are required")
	}
	if err := request.Class.Validate(); err != nil {
		return nil, false, classRuleError{err}
	}
	if err := request.Class.Validate(); err != nil {
		return nil, false, err
	}
	if request.Severity == "" {
		request.Severity = types.SeverityWarning
	}
	request.Tenant, request.Cluster = strings.TrimSpace(request.Tenant), strings.TrimSpace(request.Cluster)
	request.DeviceID = strings.TrimSpace(request.DeviceID)
	digest := digestJSON(struct {
		Node, DeviceID, Action, Scope, Class, Severity, Rationale string
		Tenant, Cluster                                           string
	}{request.Node, request.DeviceID, string(request.Action), string(request.Scope), string(request.Class), string(request.Severity), request.Rationale, strings.TrimSpace(request.Tenant), strings.TrimSpace(request.Cluster)})
	reservation := &types.OperationalIdempotencyRecord{
		Kind: types.ResourceRemediationSimulation, Actor: actor, Key: scopedIdempotencyKey("simulate", request.IdempotencyKey),
		RequestDigest: digest, ResourceID: newID("simulation"),
	}
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceRemediationSimulation, actor, scopedIdempotencyKey("simulate", request.IdempotencyKey)); lookupErr == nil {
		if existing.RequestDigest != digest {
			return nil, false, ErrIdempotencyConflict
		}
		simulation, getErr := m.getSimulation(ctx, existing.ResourceID)
		return simulation, true, getErr
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	rejoined, err := m.refuseGoneNodeOutsideCluster(ctx, request.Node)
	if err != nil {
		return nil, false, err
	}
	snapshot, err := m.buildSnapshot(ctx, request.Node, decision.Request{
		Class: decision.ActionSimulate, AcceleratorAction: request.Action, Scope: request.Scope, TargetDeviceID: request.DeviceID,
	})
	if err != nil {
		return nil, false, err
	}
	if err := requireSnapshotScope(snapshot, request.Tenant, request.Cluster); err != nil {
		return nil, false, err
	}
	request.Tenant, request.Cluster = scopeOrNodeLabels(snapshot, request.Tenant, request.Cluster)
	if err := m.requireReportedDevice(ctx, snapshot, rejoined, request.DeviceID); err != nil {
		return nil, false, err
	}
	m.describeHealthCheckHold(ctx, request.Node, &snapshot)
	var simulation, replayed *RemediationSimulation
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		claimed, created, err := w.PutOperationalIdempotency(ctx, reservation)
		if err != nil {
			return err
		}
		if !created {
			if claimed.RequestDigest != digest {
				return ErrIdempotencyConflict
			}
			replayed, err = m.getSimulationIn(ctx, w, claimed.ResourceID)
			return err
		}
		simulation, err = m.createSimulationIn(ctx, w, actor, request, reservation.ResourceID, snapshot)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if replayed != nil {
		return replayed, true, nil
	}
	return simulation, false, nil
}

func (m *Manager) createSimulationIn(ctx context.Context, w store.OperationalWriter, actor string, request SimulationRequest, id string, snapshot decision.Snapshot) (*RemediationSimulation, error) {
	captured, err := m.captureDecision(ctx, w, actor, snapshot, request.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	simulation := &RemediationSimulation{
		ID: id, ResourceVersion: 1, Node: request.Node, DeviceID: request.DeviceID,
		Action: request.Action, Scope: request.Scope, Class: request.Class,
		Severity: request.Severity, Rationale: request.Rationale, Actor: actor,
		Tenant: strings.TrimSpace(request.Tenant), Cluster: strings.TrimSpace(request.Cluster), DecisionSnapshotID: captured.ID,
		Decision: captured.Decision, Steps: simulationGraph(captured.Decision, request), CreatedAt: m.now().UTC(),
	}
	payload, err := marshalPayload(simulation)
	if err != nil {
		return nil, err
	}
	state := "permitted"
	if !simulation.Decision.Permitted() {
		state = "blocked"
	}
	if err := w.CreateOperationalResource(ctx, &types.OperationalResource{
		Kind: types.ResourceRemediationSimulation, ID: simulation.ID, State: state, Actor: actor,
		Tenant: request.Tenant, Cluster: request.Cluster, ConfigDigest: simulation.Decision.ConfigDigest,
		Payload: payload, CreatedAt: simulation.CreatedAt, UpdatedAt: simulation.CreatedAt, ExpiresAt: &captured.Decision.ExpiresAt, Version: simulation.ResourceVersion,
	}); err != nil {
		return nil, err
	}
	if err := m.auditThrough(ctx, w, types.ResourceRemediationSimulation, simulation.ID, actor, "simulate", request.IdempotencyKey, captured.ID, map[string]string{"node": request.Node}, state); err != nil {
		return nil, err
	}
	return simulation, nil
}

func simulationGraph(result decision.Result, request SimulationRequest) []SimulationStep {
	wouldRun := result.Permitted()
	steps := []SimulationStep{
		{ID: "capture-decision", Action: "capture immutable evidence", ExpectedEvidence: []string{"node identity", "runtime report", "effective config digest"}, WouldRun: true},
		{ID: "evaluate", Action: "evaluate safety and capability gates", DependsOn: []string{"capture-decision"}, Lock: "decision:" + request.Node, WouldRun: true, Reason: result.HumanSummary},
	}
	if request.Action != "" {
		steps = append(steps,
			SimulationStep{ID: "acquire-ownership", Action: "acquire node/device ownership lease", DependsOn: []string{"evaluate"}, Lock: "target:" + request.Node + "/" + request.DeviceID, WouldRun: wouldRun, Reason: result.HumanSummary},
			SimulationStep{ID: "dispatch", Action: string(request.Action), DependsOn: []string{"acquire-ownership"}, Lock: "action:" + string(request.Action), ExpectedEvidence: []string{"fresh evidence", "approval", "scope"}, WouldRun: wouldRun, Reason: result.HumanSummary},
			SimulationStep{ID: "verify", Action: "verify post-action evidence", DependsOn: []string{"dispatch"}, ExpectedEvidence: []string{"fresh agent report"}, WouldRun: wouldRun},
		)
	}
	return steps
}

func (m *Manager) getSimulation(ctx context.Context, id string) (*RemediationSimulation, error) {
	return m.getSimulationIn(ctx, m.resources, id)
}

func (m *Manager) getSimulationIn(ctx context.Context, w store.OperationalWriter, id string) (*RemediationSimulation, error) {
	resource, err := w.GetOperationalResource(ctx, types.ResourceRemediationSimulation, id)
	if err != nil {
		return nil, err
	}
	var simulation RemediationSimulation
	if err := json.Unmarshal(resource.Payload, &simulation); err != nil {
		return nil, fmt.Errorf("simulation %q is corrupt: %w", id, err)
	}
	simulation.ResourceVersion = resource.Version
	return &simulation, nil
}

func (m *Manager) GetSimulation(ctx context.Context, id string) (*RemediationSimulation, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	return m.getSimulation(ctx, id)
}

// ListSimulations returns a stable review/export page. A simulation remains
// immutable even after it has spawned an incident; IncidentID is therefore a
// link, never a mutable rewrite of its frozen decision evidence.
func (m *Manager) ListSimulations(ctx context.Context, options OperationalListOptions) ([]*RemediationSimulation, error) {
	resources, err := m.listOperationalResources(ctx, types.ResourceRemediationSimulation, options)
	if err != nil {
		return nil, err
	}
	out := make([]*RemediationSimulation, 0, len(resources))
	for _, resource := range resources {
		var simulation RemediationSimulation
		if err := json.Unmarshal(resource.Payload, &simulation); err != nil {
			return nil, fmt.Errorf("simulation %q is corrupt: %w", resource.ID, err)
		}
		simulation.ResourceVersion = resource.Version
		out = append(out, &simulation)
	}
	return out, nil
}

// CreateIncidentFromSimulation is the sole bridge from a simulation to the
// live incident workflow.  It records the originating simulation and frozen
// decision in immutable operational audit data before returning the incident.
func (m *Manager) CreateIncidentFromSimulation(ctx context.Context, actor, simulationID, rationale string, expectedVersion int) (*types.Incident, error) {
	incident, _, err := m.createIncidentFromSimulation(ctx, actor, simulationID, rationale, expectedVersion, nil)
	return incident, err
}

// createIncidentFromSimulation opens the incident, then links it to the
// simulation and appends the audit event in one transaction, together with
// the request's idempotency key when claim is set. The incident lives in the
// workflow store and cannot join that transaction; opening it is idempotent
// (the controller returns the open incident for the same target and class), so
// a retry after a failed link finds the same incident and links it.
func (m *Manager) createIncidentFromSimulation(ctx context.Context, actor, simulationID, rationale string, expectedVersion int, claim func(store.OperationalTx) (bool, error)) (*types.Incident, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	if m.createIncident == nil {
		return nil, false, owntext.Errorf("%w: incident creator is unavailable", ErrUnavailable)
	}
	resource, err := m.resources.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulationID)
	if err != nil {
		return nil, false, err
	}
	if expectedVersion > 0 && expectedVersion != resource.Version {
		return nil, false, store.ErrOperationalConflict
	}
	var simulation RemediationSimulation
	if err := json.Unmarshal(resource.Payload, &simulation); err != nil {
		return nil, false, err
	}
	if simulation.IncidentID != "" {
		if m.getIncident != nil {
			incident, err := m.getIncident(ctx, simulation.IncidentID)
			return incident, false, err
		}
		return nil, false, owntext.Errorf("%w: simulation already created incident %s", ErrInvalidState, simulation.IncidentID)
	}
	if !simulation.Decision.Permitted() {
		return nil, false, owntext.Errorf("%w: simulation is blocked: %s", ErrInvalidState, simulation.Decision.HumanSummary)
	}
	if strings.TrimSpace(rationale) == "" {
		return nil, false, owntext.New("incident rationale is required")
	}
	if err := m.refuseGoneNode(ctx, simulation.Node); err != nil {
		return nil, false, err
	}
	deviceID := strings.TrimSpace(simulation.DeviceID)
	gpuIndex, err := m.simulationGPUIndex(ctx, simulation.Node, deviceID)
	if err != nil {
		return nil, false, err
	}
	incident, err := m.createIncident(ctx, types.Signal{
		Target: types.Target{Node: simulation.Node, GPUUUID: deviceID, GPUIndex: gpuIndex}, Class: simulation.Class,
		Severity: simulation.Severity, Source: types.SourceManual, ObservedAt: m.now().UTC(),
		Evidence: map[string]string{"actor": actor, "trigger": "simulation", "simulation_id": simulation.ID, "rationale": rationale},
	})
	if err != nil {
		return nil, false, err
	}
	replay := false
	err = m.inTx(ctx, func(w store.OperationalTx) error {
		if claim != nil {
			replayed, err := claim(w)
			if err != nil {
				return err
			}
			if replayed {
				replay = true
				return nil
			}
		}
		current, err := w.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulationID)
		if err != nil {
			return err
		}
		if current.Version != resource.Version {
			return store.ErrOperationalConflict
		}
		simulation.IncidentID = incident.ID
		simulation.ResourceVersion = current.Version + 1
		payload, err := marshalPayload(simulation)
		if err != nil {
			return err
		}
		current.State, current.Actor, current.Payload = "incident-created", actor, payload
		if err := w.UpdateOperationalResource(ctx, current, current.Version); err != nil {
			return err
		}
		return m.auditThrough(ctx, w, types.ResourceRemediationSimulation, simulation.ID, actor, "create-incident", "", simulation.DecisionSnapshotID, map[string]string{"incident_id": incident.ID, "rationale": rationale}, "created")
	})
	if err != nil {
		return nil, false, err
	}
	return incident, replay, nil
}

// simulationGPUIndex is the index of the GPU that the simulation names by
// UUID, as the node's agent last reported it. A simulation stores no index,
// and the steps that read a GPU by index would otherwise read GPU 0.
func (m *Manager) simulationGPUIndex(ctx context.Context, node, uuid string) (int, error) {
	if uuid == "" {
		return 0, nil
	}
	if m.workflow == nil {
		return 0, ErrUnavailable
	}
	record, err := m.workflow.GetNode(ctx, node)
	if errors.Is(err, store.ErrNotFound) {
		return 0, owntext.Errorf("node %q is not in the inventory, so GPU %q cannot be found on it", node, uuid)
	}
	if err != nil || record == nil {
		return 0, ErrUnavailable
	}
	switch index, count := types.RegisteredGPUIndex(record.GPUs, uuid); {
	case count == 1:
		return index, nil
	case count > 1:
		return 0, owntext.Errorf("GPU %q appears %d times among the GPUs that the agent of node %q reported, so its index is not known: no incident is opened for that GPU", uuid, count, node)
	}
	return 0, owntext.Errorf("GPU %q is not among the GPUs that the agent of node %q reported: simulate again with a UUID from GET /api/v1/nodes/%s", uuid, node, node)
}

// CreateIncidentFromSimulationRequest makes the simulation bridge safe under
// browser retry and client disconnect. The request key is bound to the frozen
// simulation version and rationale; a changed rationale is a different audit
// decision and is refused rather than silently attached to the old incident.
func (m *Manager) CreateIncidentFromSimulationRequest(ctx context.Context, actor, simulationID, rationale, idempotencyKey string, expectedVersion int) (*types.Incident, bool, error) {
	if err := m.requireResources(); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(simulationID) == "" || strings.TrimSpace(rationale) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("actor, simulation ID, rationale, and idempotency key are required")
	}
	digest := digestJSON(struct {
		SimulationID    string `json:"simulation_id"`
		Rationale       string `json:"rationale"`
		ExpectedVersion int    `json:"expected_version"`
	}{SimulationID: simulationID, Rationale: rationale, ExpectedVersion: expectedVersion})
	storageKey := scopedIdempotencyKey("create-incident", idempotencyKey)
	if existing, lookupErr := m.resources.GetOperationalIdempotency(ctx, types.ResourceRemediationSimulation, actor, storageKey); lookupErr == nil {
		if existing.RequestDigest != digest || existing.ResourceID != simulationID {
			return nil, false, ErrIdempotencyConflict
		}
		simulation, getErr := m.getSimulation(ctx, simulationID)
		if getErr != nil {
			return nil, false, getErr
		}
		if simulation.IncidentID == "" || m.getIncident == nil {
			return nil, false, owntext.Errorf("%w: original simulation-to-incident request did not complete", ErrInvalidState)
		}
		incident, getErr := m.getIncident(ctx, simulation.IncidentID)
		return incident, true, getErr
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	// Validate the frozen object before reserving a retry key. A blocked,
	// stale-version simulation is a normal review outcome, not a completed
	// mutation; reserving it would make the corrected request impossible to
	// submit with the same client retry key.
	resource, err := m.resources.GetOperationalResource(ctx, types.ResourceRemediationSimulation, simulationID)
	if err != nil {
		return nil, false, err
	}
	if expectedVersion > 0 && expectedVersion != resource.Version {
		return nil, false, store.ErrOperationalConflict
	}
	var simulation RemediationSimulation
	if err := json.Unmarshal(resource.Payload, &simulation); err != nil {
		return nil, false, fmt.Errorf("simulation %q is corrupt: %w", simulationID, err)
	}
	if simulation.IncidentID != "" {
		if m.getIncident == nil {
			return nil, false, owntext.Errorf("%w: simulation already created incident %s", ErrInvalidState, simulation.IncidentID)
		}
		incident, getErr := m.getIncident(ctx, simulation.IncidentID)
		return incident, false, getErr
	}
	if m.createIncident == nil {
		return nil, false, owntext.Errorf("%w: incident creator is unavailable", ErrUnavailable)
	}
	if !simulation.Decision.Permitted() {
		return nil, false, owntext.Errorf("%w: simulation is blocked: %s", ErrInvalidState, simulation.Decision.HumanSummary)
	}
	return m.createIncidentFromSimulation(ctx, actor, simulationID, rationale, expectedVersion, func(w store.OperationalTx) (bool, error) {
		record, created, err := w.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
			Kind: types.ResourceRemediationSimulation, Actor: actor, Key: storageKey, RequestDigest: digest, ResourceID: simulationID,
		})
		if err != nil {
			return false, err
		}
		if !created && (record.RequestDigest != digest || record.ResourceID != simulationID) {
			return false, ErrIdempotencyConflict
		}
		return !created, nil
	})
}

// ListAuditEvents exposes append-only operational events to the API/console.
// The store query is cursor-paged and never returns raw diagnostic payloads.
func (m *Manager) ListAuditEvents(ctx context.Context, filter types.OperationalAuditFilter) ([]*types.OperationalAuditEvent, error) {
	if err := m.requireResources(); err != nil {
		return nil, err
	}
	events, err := m.resources.ListOperationalAuditEvents(ctx, filter)
	if err != nil {
		return nil, err
	}
	return publicAutonomyAudit(events), nil
}

func newID(prefix string) string { return prefix + "-" + uuid.NewString() }

func marshalPayload(value any) (json.RawMessage, error) {
	blob, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(blob), nil
}

func digestBytes(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func digestJSON(value any) string {
	blob, _ := json.Marshal(value)
	return digestBytes(blob)
}

// scopedIdempotencyKey keeps the caller-visible Idempotency-Key local to one
// operation.  Reusing "retry-1" for a candidate upload and a later logical
// revocation is normal client behaviour; sharing one storage partition for
// those unrelated effects would turn that safe reuse into a false conflict.
// The raw key still appears in the audit request_id so an operator can trace
// the exact value the client sent.
func scopedIdempotencyKey(operation, key string) string {
	return operation + ":" + key
}

func evidenceDigest(snapshot decision.Snapshot) string {
	if snapshot.Report == nil {
		return ""
	}
	blob, _ := json.Marshal(snapshot.Report)
	return digestBytes(blob)
}

// withoutNodeAddresses wraps a snapshot builder so that snapshots leave out the
// node's SSH and BMC addresses. Snapshots reach readiness, preview and
// simulation responses, and the decision code does not read the addresses.
func withoutNodeAddresses(build SnapshotBuilder) SnapshotBuilder {
	if build == nil {
		return nil
	}
	return func(ctx context.Context, name string, request decision.Request) (decision.Snapshot, error) {
		snapshot, err := build(ctx, name, request)
		snapshot.Node.SSHAddr = ""
		snapshot.Node.BMCAddr = ""
		return snapshot, err
	}
}

// A legacy whole-second timestamp sorts after every fraction of the same
// second. Track page ends within that second instead of comparing decoded
// times there. The database resumes on the complete stored key.
type workCursor struct {
	second time.Time
	seen   map[string]bool
}

func (c *workCursor) advance(at time.Time, id string) bool {
	second := at.Truncate(time.Second)
	if second.Before(c.second) || at.IsZero() || id == "" {
		return false
	}
	if !second.Equal(c.second) {
		c.second = second
		c.seen = make(map[string]bool)
	}
	if c.seen[id] {
		return false
	}
	c.seen[id] = true
	return true
}
