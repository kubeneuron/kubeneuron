// SPDX-License-Identifier: Apache-2.0

// Package store persists controller state: incidents, the append-only audit
// log, approvals, and node inventory. The default implementation is SQLite
// (internal/store/sqlite); a Postgres implementation can slot in behind the
// same interface for multi-writer HA setups.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = owntext.New("store: not found")
	// ErrConflict is returned by UpdateIncident when the row still exists but
	// its version no longer matches the caller's snapshot: another writer
	// advanced it in between. It is the optimistic-concurrency signal that the
	// caller must re-read and retry rather than overwrite; it is deliberately
	// distinct from ErrNotFound, which means the row is gone for good.
	ErrConflict = owntext.New("store: incident update conflict")
	// ErrLeaseLost is returned when an action result is submitted with a
	// lease that is no longer current. Callers must not treat this as a
	// successful completion: the action may have been reclaimed and executed
	// by another agent after its lease expired.
	ErrLeaseLost = errors.New("store: action lease lost")
	// ErrExecutorBootMismatch is returned when an action result arrives from
	// a different node boot than the one that claimed the action: the node
	// rebooted mid-execution and the outcome must be treated as unknown.
	ErrExecutorBootMismatch = errors.New("store: action result from a different executor boot")
	// ErrActionForeignNode is returned when a node submits a result for an
	// action that belongs to a different node. It is an authorization failure,
	// not a transient one: the caller must never retry, and the API surfaces it
	// as a 403 rather than a 5xx.
	ErrActionForeignNode = errors.New("store: action belongs to another node")
	// ErrEventLeaseLost is returned when an outbox event is acknowledged with
	// a lease that is no longer current. The worker must not treat this as a
	// successful completion: another worker may have reclaimed the event after
	// its lease expired.
	ErrEventLeaseLost = errors.New("store: event lease lost")
	// ErrRegistrationChanged prevents a heartbeat from overwriting another
	// Node's registration before the controller has confirmed the new UID.
	ErrRegistrationChanged = errors.New("store: node registration changed")
	// ErrStaleAcceleratorReport is returned when a report would replace a
	// newer report for the same node and accelerator vendor, or when a
	// different report claims the same observation timestamp. Callers must
	// obtain a fresh preflight observation rather than treating stale runtime
	// capability data as current.
	ErrStaleAcceleratorReport = errors.New("store: stale accelerator report")
	// ErrOperationalConflict is returned when a durable resource was
	// updated from an obsolete resource version, or when an idempotency key is
	// reused for a different request.  Callers must re-read rather than
	// overwriting the current decision/audit state.
	ErrOperationalConflict = owntext.New("store: operational resource conflict")
)

// RoundEnded is returned by DecideApprovalRound when the decision's round is
// no longer the incident's open round: the incident has left
// AWAITING_APPROVAL, or a new round has replaced it. State and Epoch are the
// incident's, read in the decision's transaction. It is an ErrConflict: the
// incident changed after the caller read it.
type RoundEnded struct {
	State types.IncidentState
	Epoch int
}

func (e RoundEnded) Error() string {
	return fmt.Sprintf("store: approval round ended: incident in state %s at round %d", e.State, e.Epoch)
}

func (e RoundEnded) Is(target error) bool { return target == ErrConflict }

// AuditFilter selects the union of these kinds of evidence in audit order.
// An entry matching more than one condition is returned once. Empty selects none.
type AuditFilter struct {
	Actions          []string
	Results          []string
	Entered          types.IncidentState // changes to this state
	Transitions      bool                // all changes of state
	StepOutcomes     bool                // possible outcomes under any step name, regardless of admission mode
	RepeatedRequests bool                // possible new rounds within AWAITING_APPROVAL
	ExecutionWitness bool                // one row within EXECUTING, for evidence a step ran
	Terminal         bool                // rows in any terminal state
}

// IncidentFilter narrows ListIncidents.
type IncidentFilter struct {
	// Nonterminal includes parked and unknown states, excluding only terminal ones.
	Nonterminal bool
	Class       types.ProblemClass
	// PlanPool restricts a successor or remove-first listing to the named
	// pool and pinned provider. Empty names still compare for equality.
	PlanPool *PlanPool
	// MachineUID keeps live (non-dry-run) replacement candidates with
	// this pinned Node UID or remove-first delete target UID.
	MachineUID string
	// IDs restricts results to these incidents. A nil slice leaves IDs unrestricted.
	IDs    []string
	States []types.IncidentState
	Node   string
	Limit  int
	// OpenSuccessor keeps only incidents whose add-first successor operation
	// has not ended.
	OpenSuccessor bool
	// SuccessorNotice keeps only incidents whose successor record has work
	// left after its operation (SuccessorRecord.FollowUp): a notice that
	// waits for a notification channel, or a pool size to record.
	SuccessorNotice bool
	// KeptSuccessor keeps only incidents whose successor was left running for
	// an operator and is not settled yet.
	KeptSuccessor bool
	// OpenRemoveFirst keeps only incidents whose planned remove-first
	// replacement has not ended.
	OpenRemoveFirst bool
	// UnsettledRemoveFirst keeps only incidents whose remove-first
	// replacement was left for an operator, is not settled yet and names
	// its pool.
	UnsettledRemoveFirst bool
	// ActiveSince keeps incidents whose lifetime reaches into [ActiveSince,
	// now): everything not lifecycle-terminal is kept regardless of when it
	// opened, and a terminal incident is kept when it ended at or after the
	// cutoff. It is the window filter behind the recovery report — an
	// incident opened last month and resolved yesterday still cost capacity
	// yesterday, so "opened after the cutoff" would be the wrong question.
	//
	// It is a PREFILTER: implementations may keep a little more than asked
	// (see the sqlcore note on text timestamp ordering). Callers that need an
	// exact boundary must compare the returned timestamps themselves.
	ActiveSince time.Time
}

// PlanPool identifies a pool by name and the scheme of the pinned provider ID.
type PlanPool struct{ Provider, Name string }

// IncidentVersion says which version of an incident the store holds.
type IncidentVersion struct {
	ID      string
	Version int
}

// Tx groups mutations that must commit atomically. The state machine
// contract (internal/playbook/statemachine.go) requires an incident change
// and its audit entry to persist in the same transaction.
type Tx interface {
	// LockApprovalRound takes the same lock as DecideApprovalRound before
	// checking for a missing withdrawal entry. Take it before other locks.
	LockApprovalRound(ctx context.Context, incident string, round int) error
	// DecideApprovalRound follows Store.DecideApprovalRound, leaving the
	// transaction open for the notice of a withdrawal.
	DecideApprovalRound(ctx context.Context, a *types.Approval, audit *types.AuditEntry) (first *types.Approval, recorded bool, err error)
	NodeRemediationOwner(context.Context, string, string) (string, error)
	ReleaseVanishedRepairNode(ctx context.Context, node, uid string) error
	ClaimRepairStep(ctx context.Context, node, uid, incident, actionID string, device bool, now time.Time) (bool, error)
	ReleaseRepairStep(ctx context.Context, incident string) error
	// ReleaseNodeRepairStep drops the incident's node-wide claim, unless it
	// is held for a reboot whose outcome is unknown.
	ReleaseNodeRepairStep(ctx context.Context, incident string) error
	// ReleaseHeldRepairStep drops the incident's node-wide claim, also when
	// it is held for a reboot.
	ReleaseHeldRepairStep(ctx context.Context, incident string) error
	// ClaimNodeRemediation returns the winning incident ID for this Node identity.
	ClaimNodeRemediation(ctx context.Context, node, uid, incidentID string, at time.Time) (string, error)
	ReleaseNodeRemediation(ctx context.Context, incidentID string) error
	ReleaseRepairFollowers(ctx context.Context, ownerID string, at time.Time, reason string) (int, error)
	// GetOpenIncident reads the current non-terminal incident for a target and
	// problem class through the same transaction as its subsequent mutation.
	// It is deliberately the only incident read exposed on Tx today: event
	// workflow consumers use it to decide whether to open or update an
	// incident, then persist the decision and its audit entry atomically.
	GetOpenIncident(ctx context.Context, target types.Target, class types.ProblemClass) (*types.Incident, error)
	// GetIncident reads an incident by ID through the transaction, so a caller
	// can re-read the current row (and its optimistic version) inside the same
	// transaction as the mutation it is about to apply.
	GetIncident(ctx context.Context, id string) (*types.Incident, error)
	// ListIncidents reads through the transaction, so a check of other rows
	// and the write it guards commit together.
	ListIncidents(ctx context.Context, f IncidentFilter) ([]*types.Incident, error)
	// GetNode reads a node's inventory through the transaction, for what an
	// incident records of it when it opens.
	GetNode(ctx context.Context, name string) (*types.Node, error)
	CreateIncident(ctx context.Context, inc *types.Incident) error
	// UpdateIncident persists inc guarded by its optimistic version. It returns
	// ErrConflict when the stored row has a newer version than inc.Version, and
	// ErrNotFound when the row is absent. On success it bumps inc.Version to the
	// value it just persisted.
	UpdateIncident(ctx context.Context, inc *types.Incident) error
	// PromoteIncidentTarget gives an incident that could only be addressed by
	// PCI address the GPU UUID a later, more precise signal carried. It is the
	// ONLY statement in this store that changes which device an incident is
	// about (SetIncidentGPUIndex changes where on the node that device is),
	// and it is fenced on the incident's version, on the UUID still being
	// empty, and on the PCI address it was matched by, so a promotion happens
	// exactly once even when two precise signals are ingested concurrently.
	// It returns ErrConflict when the row is no longer promotable (already
	// promoted, advanced, or terminal) and ErrNotFound when it is gone; both
	// mean re-read and retry, never overwrite.
	//
	// Without it an incident opened by a kernel fault stayed unattributed for
	// life, and the reset preflight — correctly treating an empty UUID as
	// permanently unfixable — parked a node that had already been cordoned and
	// drained for a human, although the exact device had been identified
	// seconds after the fault.
	PromoteIncidentTarget(ctx context.Context, inc *types.Incident, to types.Target) error
	// SetIncidentGPUIndex stores the index that the node reports for the GPU
	// of inc, whose UUID stays. It is fenced on the version and the UUID of
	// inc and refuses a terminal row: ErrConflict and ErrNotFound are those of
	// PromoteIncidentTarget. On success inc has the index and the new version.
	SetIncidentGPUIndex(ctx context.Context, inc *types.Incident, index int) error
	AuditTrail(ctx context.Context, incidentID string) ([]*types.AuditEntry, error)
	AuditMatches(ctx context.Context, incidentID string, filter AuditFilter) ([]*types.AuditEntry, error)
	// AuditEntries is AuditTrail limited to the entries with the given
	// actions, for a check that does not need the whole trail.
	AuditEntries(ctx context.Context, incidentID string, actions ...string) ([]*types.AuditEntry, error)
	// LastNodeAuditIncident finds the latest retained receipt on a node.
	// A playbook step called action is not one. It returns the incident ID,
	// or the empty string if no receipt matches.
	LastNodeAuditIncident(ctx context.Context, node, action, key, value string) (string, error)
	AppendAudit(ctx context.Context, e *types.AuditEntry) error
	RecordApproval(ctx context.Context, a *types.Approval) error
	// CancelUnclaimedActionsForIncident cancels the incident's queued actions
	// that no agent holds: pending ones, and leased ones whose lease has
	// ended. It returns each action it cancelled.
	CancelUnclaimedActionsForIncident(ctx context.Context, incidentID string) ([]CancelledAction, error)
	// AddPendingNotice stores n as a notice that waits for a notification
	// channel and sets n.ID. A notice with the dedup key of one still
	// waiting returns false with that row's ID (zero if already removed).
	// Errors are separate from a duplicate.
	AddPendingNotice(ctx context.Context, n *PendingNotice) (bool, error)
	// PendingNoticeID returns zero if the notice no longer waits.
	PendingNoticeID(ctx context.Context, key string) (int64, error)
	// AppendAuditWithID returns the appended row's identity.
	AppendAuditWithID(ctx context.Context, e *types.AuditEntry) (int64, error)
}

// PendingNotice is an incident notice that no notification channel has
// accepted yet. Message is KubeNeuron's text of the notice; State is the
// incident's state when the notice was written, which a notice sent later
// shows rather than the state the incident has by then.
type PendingNotice struct {
	ID         int64
	Kind       string
	IncidentID string
	Node       string
	State      types.IncidentState
	DedupKey   string
	Message    string
	CreatedAt  time.Time
}

// PendingNoticeStore keeps the incident notices that wait for a notification
// channel, so a notice the controller could not hand over before it stopped,
// or that no channel accepted, is sent again. A store without it sends each
// notice once.
type PendingNoticeStore interface {
	AddPendingNotice(ctx context.Context, n *PendingNotice) (bool, error)
	// ListPendingNotices returns the waiting notices, oldest first.
	ListPendingNotices(ctx context.Context) ([]*PendingNotice, error)
	// OldestPendingNotice returns the first waiting row of incidentID, or nil.
	OldestPendingNotice(ctx context.Context, incidentID string) (*PendingNotice, error)
	// OlderPendingNotice reports whether a notice of the same incident
	// written before notice id still waits.
	OlderPendingNotice(ctx context.Context, incidentID string, id int64) (bool, error)
	// PendingNoticeWaits reports whether notice id still waits.
	PendingNoticeWaits(ctx context.Context, id int64) (bool, error)
	// DeletePendingNotice removes a notice; one already removed is no error.
	DeletePendingNotice(ctx context.Context, id int64) error
	// SetPendingNoticeMessage replaces the text of a notice that still waits.
	SetPendingNoticeMessage(ctx context.Context, id int64, message string) error
}

// CancelledAction is a queued action that CancelUnclaimedActionsForIncident
// cancelled. Taken says that an agent had leased it and its lease ended
// without an answer; otherwise no agent had taken it.
type CancelledAction struct {
	ID    string
	Type  types.ActionType
	Taken bool
}

// RepairClaim is an incident's claim on the repair of a node identity, with
// the state the incident was in when the claim was listed. Node and NodeUID
// are empty for an incident whose claim is gone while others still wait for
// it.
type RepairClaim struct {
	Node, NodeUID string
	IncidentID    string
	State         types.IncidentState
}

// Store is the persistence interface used by the controller.
type Store interface {
	ListRepairNodeIdentities(context.Context) ([]types.Node, error)
	// ListRepairClaims lists every incident's claim on the repair of a node,
	// and every incident that others wait for although its claim is gone.
	ListRepairClaims(context.Context) ([]RepairClaim, error)
	// ListHeldRepairSteps lists every incident's claim on a node-wide repair
	// step while the incident holds no claim on the repair of the node.
	ListHeldRepairSteps(context.Context) ([]RepairClaim, error)
	// WithTx runs fn inside one transaction: either every mutation made
	// through the Tx commits, or none do. fn must not retain the Tx.
	WithTx(ctx context.Context, fn func(Tx) error) error

	// Incidents. UpdateIncident is guarded by the incident's optimistic
	// version: it returns ErrConflict when a concurrent writer has advanced the
	// row past inc.Version, and bumps inc.Version on success.
	CreateIncident(ctx context.Context, inc *types.Incident) error
	UpdateIncident(ctx context.Context, inc *types.Incident) error
	GetIncident(ctx context.Context, id string) (*types.Incident, error)
	// GetOpenIncident returns the non-terminal incident for (target, class),
	// or ErrNotFound.
	GetOpenIncident(ctx context.Context, target types.Target, class types.ProblemClass) (*types.Incident, error)
	ListIncidents(ctx context.Context, f IncidentFilter) ([]*types.Incident, error)
	// IncidentVersions returns the IDs and versions of the incidents in the
	// given states, in the order of ListIncidents.
	IncidentVersions(ctx context.Context, states []types.IncidentState) ([]IncidentVersion, error)
	// CountIncidentsByState returns incident counts grouped by state.
	CountIncidentsByState(ctx context.Context) (map[types.IncidentState]int, error)

	// Audit log (append-only)
	AppendAudit(ctx context.Context, e *types.AuditEntry) error
	AuditTrail(ctx context.Context, incidentID string) ([]*types.AuditEntry, error)
	AuditMatches(ctx context.Context, incidentID string, filter AuditFilter) ([]*types.AuditEntry, error)
	// AuthorisedSince checks for an entry into execution by actor at or after since.
	AuthorisedSince(ctx context.Context, incidentID, actor string, since time.Time) (bool, error)
	// DecisionTrail is AuditTrail without the rows that regrouped the incident
	// by its fault location and that a later such row replaced. Their number
	// grows with the open incidents, and no decision reads them.
	DecisionTrail(ctx context.Context, incidentID string) ([]*types.AuditEntry, error)
	// ExecutedStepResults returns, for each requested incident that has any,
	// the Result text of every durable step outcome and each legacy transition
	// INTO EXECUTING. It is the durable answer to "did a playbook step actually
	// run for this incident", which nothing on the incident row can give:
	// StepIndex is reset by every escalation and RemediationSlotHeld is
	// cleared when the incident halts.
	//
	// Bulk rather than per incident on purpose. The recovery report asks this
	// of every resolved incident in its window, and AuditTrail would issue one
	// query per row of a report that already caps itself at 100,000 rows.
	// Incidents with no such row are absent from the map rather than present
	// with an empty slice, so "nothing ran" and "not asked about" stay
	// distinguishable at the call site.
	ExecutedStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error)
	// DisplayStepResults also identifies the incidents whose latest resolution
	// explicitly records a skipped check. Both answers use the same snapshot.
	DisplayStepResults(ctx context.Context, incidentIDs []string) (results map[string][]string, unchecked map[string]bool, err error)
	// VerifiedStepResults returns ExecutedStepResults evidence for IDs whose latest
	// transition into RESOLVED was a system resolve from VERIFYING. When an
	// incident is reopened and closed again, the latest closure determines
	// eligibility. Callers select currently resolved incidents and distinguish
	// live from simulated step results.
	VerifiedStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error)
	// ReportStepResults also accepts a system resolve-unchecked from VERIFYING
	// for incidents opened in dry run. Only a simulated remediation step
	// can count towards their projection.
	ReportStepResults(ctx context.Context, incidentIDs []string) (map[string][]string, error)

	// Approvals
	RecordApproval(ctx context.Context, a *types.Approval) error
	// LatestApproval returns the most recent approvals ROW of any kind for an
	// incident (requests and decisions alike), or ErrNotFound.
	//
	// Deprecated for protocol decisions: it ignores approval rounds, which is
	// exactly the bug class the round-scoped queries below retired. Use
	// GetApprovalRequest/FirstApprovalDecision with the incident's
	// ApprovalEpoch; this remains only as a raw inspection read (tests, UI).
	LatestApproval(ctx context.Context, incidentID string) (*types.Approval, error)
	// GetApprovalRequest returns the "requested" record of one approval round
	// (park epoch) — what the human was asked. ErrNotFound: no record; a
	// decision must not be honored for such a round.
	GetApprovalRequest(ctx context.Context, incidentID string, epoch int) (*types.Approval, error)
	// FirstApprovalDecision returns the first human decision of one round,
	// or ErrNotFound while the round is undecided. The first decision is
	// final; later rows of the same round are ignored. Decisions of earlier
	// epochs are invisible by construction.
	FirstApprovalDecision(ctx context.Context, incidentID string, epoch int) (*types.Approval, error)
	// DecideApprovalRound records a decision of a round, a person's or the
	// controller's withdrawal, only while the round has none. It returns
	// the round's decision and whether that is a: recorded is false when
	// another decision was recorded first. The check and the write are one
	// step on every store, so of concurrent decisions exactly one is
	// recorded. An undecided round whose incident is no longer awaiting
	// approval at that round takes no decision: RoundEnded, read in the
	// same step, so a state change committed before the decision refuses it. audit, when set, is the decision's audit entry: it is
	// appended in the same transaction, so a decision is recorded with its
	// entry or not at all, and a decision not recorded appends none.
	DecideApprovalRound(ctx context.Context, a *types.Approval, audit *types.AuditEntry) (first *types.Approval, recorded bool, err error)

	// Action queue (controller -> agent dispatch). EnqueueAction is
	// idempotent on Action.ID, except that an action withdrawn before any
	// agent took it is queued again; the owning incident is Action.IncidentID
	// (empty for unowned work such as janitor restores).
	// ClaimNextAction atomically leases the oldest
	// available action for a node. At most one unexpired lease can exist for a
	// node, and an expired lease is eligible to be reclaimed. The returned
	// QueuedAction carries the opaque lease token that must be supplied to
	// CompleteClaimedAction. The requested duration is a minimum; the store
	// extends the lease to cover the action's declared timeout. A non-positive
	// lease duration is invalid. The action of a health check that has ended
	// (an operational resource of kind health-check-run with the action's ID,
	// no longer queued) is not available: nothing waits for its result.
	EnqueueAction(ctx context.Context, node string, a types.Action) error
	// EnqueueUnlessUnfinished queues a, an action that no incident owns,
	// unless node already has an unfinished one of its type that no incident
	// owns, and returns the ID of the action that counts: a's own or the
	// oldest unfinished one's. Finished ones are removed. All of it is one
	// transaction, so of several callers only one queues. a's ID must be new.
	EnqueueUnlessUnfinished(ctx context.Context, node string, a types.Action) (string, error)
	ClaimNextAction(ctx context.Context, node, bootID string, leaseDuration time.Duration) (*types.QueuedAction, error)
	// CompleteClaimedAction conditionally completes an action only when the
	// supplied lease token still owns an unexpired lease. It returns
	// ErrLeaseLost for a stale, expired, or incorrect token.
	CompleteClaimedAction(ctx context.Context, actionID, leaseToken, bootID string, res types.ActionResult) error
	// CancelPendingActionsForSafetyStop tombstones every undelivered action
	// across the fleet when automation is paused or switched to DryRun, except
	// restore_accelerator_host. The exception is an undo operation which puts
	// monitoring back after a prior quiesce; all other automation, including
	// diagnostic work, waits for a newly authorized incident after the stop.
	//
	// As with incident cancellation, pending work and expired leases are safe
	// to revoke; an unexpired lease may already be executing and is left alone.
	CancelPendingActionsForSafetyStop(ctx context.Context) (int64, error)

	// NextPendingAction and CompleteAction are legacy unleased helpers. New
	// dispatch paths must use ClaimNextAction and CompleteClaimedAction so a
	// stale agent result cannot complete a reclaimed action.
	NextPendingAction(ctx context.Context, node string) (*types.QueuedAction, error)
	CompleteAction(ctx context.Context, actionID string, res types.ActionResult) error
	GetAction(ctx context.Context, actionID string) (*types.QueuedAction, error)

	// Node inventory / state
	UpsertNode(ctx context.Context, n *types.Node) error
	// UpsertAgentRegistration persists only agent-owned inventory fields. On an
	// existing node it must preserve controller-managed inventory and state.
	UpsertAgentRegistration(ctx context.Context, n *types.Node) error
	// ReplaceAgentRegistration saves the previous registration's GPU count
	// and replaces it only if the confirmed predecessor still owns the row.
	ReplaceAgentRegistration(ctx context.Context, oldUID string, n *types.Node) error
	// UpsertKubernetesInventory records a node read from its Kubernetes Node
	// object: its UID and Devices, with InventoryKubernetes as the source. A
	// node whose agent has registered is left untouched: the agent is the
	// source of truth.
	UpsertKubernetesInventory(ctx context.Context, n *types.Node) error
	// UpdateNodeLabels records the labels a registered agent's node carries
	// now, read from its Kubernetes Node object. It writes only while the
	// row's UID is uid, or unknown: another UID is another machine, whose
	// agent has yet to register. A row no agent registered is not written.
	UpdateNodeLabels(ctx context.Context, name, uid string, labels map[string]string) error
	// DeleteKubernetesInventory removes the row of a node read from
	// Kubernetes whose Node object is gone. A row an agent registered, or
	// one a pause config holds, is kept.
	DeleteKubernetesInventory(ctx context.Context, name string) error
	// MarkAgentNodeDeleted also saves the GPU count on incidents whose
	// reports would otherwise depend on this node's registration.
	MarkAgentNodeDeleted(ctx context.Context, name, uid string, observed time.Time) error
	// ListGoneNodes lists the rows of registered nodes marked deleted at or
	// before goneBefore, not paused, that no incident still reads: none on
	// the node is open or held by a replacement, repair or waiting follower.
	ListGoneNodes(ctx context.Context, goneBefore time.Time) ([]*types.Node, error)
	// DeleteGoneNode deletes such a row only while it still is one, with
	// the UID read. It reports whether a row was deleted.
	DeleteGoneNode(ctx context.Context, name, uid string, goneBefore time.Time) (bool, error)
	GetNode(ctx context.Context, name string) (*types.Node, error)
	ListNodes(ctx context.Context) ([]*types.Node, error)
	// ListRetainedNodes includes deleted registrations for historical reporting.
	ListRetainedNodes(ctx context.Context) ([]*types.Node, error)
	// ApplyNodeConfigPauses makes the given set the complete list of paused
	// nodes: listed nodes become paused (inventory rows are created as
	// needed), every other node is unpaused, atomically. Node configs are
	// the single source of per-node pause state.
	ApplyNodeConfigPauses(ctx context.Context, pausedNodes []string) error

	Close() error
}

// RestorativeActionClaimer is an optional narrow extension of Store for an
// emergency stop. It can claim only the host-restore action which reverses a
// KubeNeuron-initiated accelerator-stack quiesce. A controller without this
// extension remains fail-closed while stopped.
//
// Kept separate from Store so an out-of-tree Store implementation cannot
// silently turn a newly introduced stopped-mode dispatch path into ordinary
// action delivery.
type RestorativeActionClaimer interface {
	ClaimNextRestorativeAction(ctx context.Context, node, bootID string, leaseDuration time.Duration) (*types.QueuedAction, error)
}

// ActiveActionLeaseInspector is an optional narrow extension of Store that
// reports whether a node currently has an action under a live lease: an
// action in state 'leased' whose lease has not yet expired. It never inspects
// pending, expired, or terminal rows, so a caller can use it to decide whether
// an agent may still be executing on the node without touching the queue.
type ActiveActionLeaseInspector interface {
	HasActiveActionLease(ctx context.Context, node string) (bool, error)
}

// ActiveActionLeaseLister is an optional narrow extension of Store that lists
// the actions on a node that are under a live lease, by the same predicate as
// HasActiveActionLease, so a caller can say which action holds the node.
type ActiveActionLeaseLister interface {
	ActiveActionLeases(ctx context.Context, node string) ([]*types.QueuedAction, error)
}

// PendingActionCanceller is the narrow cancellation operation used by bounded
// diagnostics.  It can tombstone only an action that has not been leased to an
// agent; a leased action may already be affecting a node and must report its
// real outcome instead of being relabelled as cancelled.
type PendingActionCanceller interface {
	CancelPendingAction(ctx context.Context, actionID string) (bool, error)
}

// UnissuedActionCanceller cancels a pending action only before its first lease.
type UnissuedActionCanceller interface {
	CancelUnissuedAction(ctx context.Context, actionID string) (bool, error)
}

// UnheldActionCanceller is the narrow operation that settles the queue entry
// of a diagnostic whose health check ended without its result. It tombstones
// one action that no live lease holds: one still pending, or one whose lease
// has expired, which is provably not executing. An action under a live lease
// may still be affecting its node and is left exactly as it is; false means
// nothing was cancelled, and the caller asks again after the lease ends.
type UnheldActionCanceller interface {
	CancelUnheldAction(ctx context.Context, actionID string) (bool, error)
}

// EventSink receives raw events for long-term archival/analytics. The
// default sink is the primary store itself; a ClickHouse sink can be added
// for fleet-scale analytics (design.md §ClickHouse) — the controller fans
// out to all configured sinks.
type EventSink interface {
	// WriteEvent archives ev. It reports false when an event with the same
	// non-empty EventID is already stored — an at-least-once replay
	// duplicate the caller must not process again.
	WriteEvent(ctx context.Context, ev *types.AgentEvent) (bool, error)
}

// ClaimedEvent is a raw agent event leased to a workflow worker. OutboxID is
// an opaque durable queue identifier; Event.EventID remains the agent's
// capture-time identifier used to deduplicate at-least-once delivery.
//
// A worker may process an event at least once: if it dies before completing
// the lease, another worker can reclaim it after LeaseExpiresAt. Workflow
// consumers must therefore use Event.EventID (when present) as their own
// idempotency key.
type ClaimedEvent struct {
	OutboxID       int64
	Event          types.AgentEvent
	Attempt        int
	LeaseToken     string
	LeaseExpiresAt time.Time
}

// EventOutbox is the durable hand-off from event archival to asynchronous
// workflow processing. ArchiveAndEnqueueEvent commits the raw archive row and
// its pending outbox row in one transaction; a successful replay of an
// already archived non-empty EventID returns fresh=false and never enqueues a
// second workflow item.
//
// ClaimNextEvent leases one pending (or expired) item to workerID. Completion
// is conditional on the still-current, unexpired lease token, preventing a
// stale worker from acknowledging work reclaimed by another worker.
// Implementations may support multiple concurrent workers.
type EventOutbox interface {
	EventSink

	ArchiveAndEnqueueEvent(ctx context.Context, ev *types.AgentEvent) (fresh bool, err error)
	ClaimNextEvent(ctx context.Context, workerID string, leaseDuration time.Duration) (*ClaimedEvent, error)
	// ProcessClaimedEvent runs fn and marks the claimed workflow item done in
	// one transaction, but only while leaseToken is still the current,
	// unexpired claim. A stale token runs no callback. If fn returns an error
	// (or the claim expires before commit), every mutation made through Tx and
	// the completion marker roll back together. The event can then be retried
	// after its lease expires.
	ProcessClaimedEvent(ctx context.Context, outboxID int64, leaseToken string, fn func(Tx) error) error

	// CompleteClaimedEvent is retained for consumers that have no state change
	// to commit with the acknowledgement. New workflow consumers should use
	// ProcessClaimedEvent so incident/audit changes cannot be committed before
	// their durable outbox acknowledgement.
	CompleteClaimedEvent(ctx context.Context, outboxID int64, leaseToken string) error
}

// AcceleratorReportStore retains the latest agent-owned accelerator runtime
// report for every (node, vendor) pair. It is deliberately a narrow optional
// extension rather than part of Store while controller wiring is introduced:
// existing consumers that only need incidents, actions, and inventory do not
// gain an accidental runtime-profile dependency.
//
// UpsertAcceleratorReport is idempotent for an identical replay. It returns
// ErrStaleAcceleratorReport when report.ObservedAt is older than the retained
// report, or when a different payload claims the same timestamp. That
// fail-closed ordering prevents out-of-order agent delivery from restoring an
// obsolete readiness or capability declaration.
type AcceleratorReportStore interface {
	UpsertAcceleratorReport(ctx context.Context, report *types.AgentAcceleratorReport) error
	GetAcceleratorReport(ctx context.Context, node string, vendor types.AcceleratorVendor) (*types.AgentAcceleratorReport, error)
	// ListAcceleratorReports returns reports for node, ordered by node then
	// vendor. An empty node lists the current report for every node/vendor.
	ListAcceleratorReports(ctx context.Context, node string) ([]*types.AgentAcceleratorReport, error)
	// DeleteAcceleratorReport deletes the stored report of report's node and
	// vendor only while it is the one read: same node UID, same observation
	// time. A report written since the read stays. It reports whether a row
	// was deleted.
	DeleteAcceleratorReport(ctx context.Context, report *types.AgentAcceleratorReport) (bool, error)
}

// ApprovalNotificationStore records which notification channels accepted an
// approval round's request, so the controller can send it again to the
// others, also after a restart. A store without it sends each request once.
type ApprovalNotificationStore interface {
	// MarkApprovalNotified records that channel accepted round epoch's
	// request of incident id. It is a no-op when epoch is no longer the
	// incident's current round or the channel is already recorded.
	MarkApprovalNotified(ctx context.Context, id string, epoch int, channel string) error
}

// ImpactPreviewStore persists the impact previews of approval rounds.
// It is an optional extension for the same reason as the
// others: a store without it means "no preview was retained", which the API
// reports as unavailable rather than inventing one.
type ImpactPreviewStore interface {
	// PutImpactPreview appends one record. (incident, epoch, computed_at) is
	// the key; a replay of the same triple is ErrConflict.
	PutImpactPreview(ctx context.Context, preview *types.ImpactPreview) error
	// PutImpactPreviewWithAudit is PutImpactPreview with the record's audit
	// entry appended in the same transaction: neither is kept without the
	// other.
	PutImpactPreviewWithAudit(ctx context.Context, preview *types.ImpactPreview, audit *types.AuditEntry) error
	// LatestImpactPreview returns the newest record of one approval round by
	// ComputedAt, or ErrNotFound when the round has none.
	LatestImpactPreview(ctx context.Context, incidentID string, epoch int) (*types.ImpactPreview, error)
	// ListImpactPreviews returns every record of one approval round, newest
	// first.
	ListImpactPreviews(ctx context.Context, incidentID string, epoch int) ([]*types.ImpactPreview, error)
}

// OperationalStore persists the durable product records introduced with the operations service.
// It is intentionally an optional extension: existing controller-only Store
// implementations remain safe and the API can fail closed when its durable
// backing is unavailable rather than silently becoming in-memory.
type OperationalStore interface {
	CreateOperationalResource(ctx context.Context, resource *types.OperationalResource) error
	GetOperationalResource(ctx context.Context, kind types.OperationalResourceKind, id string) (*types.OperationalResource, error)
	UpdateOperationalResource(ctx context.Context, resource *types.OperationalResource, expectedVersion int) error
	ListOperationalResources(ctx context.Context, filter types.OperationalResourceFilter) ([]*types.OperationalResource, error)
	PutOperationalIdempotency(ctx context.Context, record *types.OperationalIdempotencyRecord) (*types.OperationalIdempotencyRecord, bool, error)
	GetOperationalIdempotency(ctx context.Context, kind types.OperationalResourceKind, actor, key string) (*types.OperationalIdempotencyRecord, error)
	AppendOperationalAudit(ctx context.Context, event *types.OperationalAuditEvent) error
	ListOperationalAudit(ctx context.Context, kind types.OperationalResourceKind, resourceID string, limit int) ([]*types.OperationalAuditEvent, error)
	ListOperationalAuditEvents(ctx context.Context, filter types.OperationalAuditFilter) ([]*types.OperationalAuditEvent, error)
	// HasOperationalAudit reports whether the resource has an event of the
	// action whose parameter param is exactly value, however many events it has.
	HasOperationalAudit(ctx context.Context, kind types.OperationalResourceKind, resourceID, action, param, value string) (bool, error)
}

// OperationalTx is the transaction-scoped view of an OperationalStore. It
// exposes exactly the statements a workflow needs to make one durable
// mutation atomic: claim the request's idempotency key, create or
// version-guard the resource, and append the audit event(s) that describe
// the change. Every method has the same contract as its OperationalStore
// counterpart (ErrOperationalConflict on a stale version or forked audit
// chain, ErrNotFound for a missing row), but nothing done through the Tx is
// visible to other readers until WithOperationalTx commits, and everything is
// discarded together when it does not. Reads through the Tx see the Tx's own
// uncommitted writes. fn must not retain the Tx or call back into the store.
type OperationalTx interface {
	UnissuedActionCanceller
	UnheldActionCanceller
	OperationalWriter
}

// OperationalWriter is the resource and audit view shared by stores and transactions.
type OperationalWriter interface {
	GetOperationalResource(ctx context.Context, kind types.OperationalResourceKind, id string) (*types.OperationalResource, error)
	CreateOperationalResource(ctx context.Context, resource *types.OperationalResource) error
	UpdateOperationalResource(ctx context.Context, resource *types.OperationalResource, expectedVersion int) error
	PutOperationalIdempotency(ctx context.Context, record *types.OperationalIdempotencyRecord) (*types.OperationalIdempotencyRecord, bool, error)
	GetOperationalIdempotency(ctx context.Context, kind types.OperationalResourceKind, actor, key string) (*types.OperationalIdempotencyRecord, error)
	AppendOperationalAudit(ctx context.Context, event *types.OperationalAuditEvent) error
}

// OperationalTransactionalStore is an OperationalStore that can also run a
// group of operational writes as one transaction. It is a separate optional
// capability so that an out-of-tree OperationalStore keeps working for the
// workflows that write their key, resource, and audit as separate
// statements, while a workflow whose correctness depends on atomicity (the
// runtime contract qualification) can require it and fail closed otherwise.
//
// WithOperationalTx runs fn over one transaction: when fn returns nil every
// write made through the Tx commits together; when fn returns an error (or
// the commit fails) none of them persist, including an idempotency key
// claimed earlier in the same fn, so the key stays retryable. The error fn
// returned is passed through unchanged so callers can match it with
// errors.Is. Both SQL dialects provide this through the shared sqlcore engine.
type OperationalTransactionalStore interface {
	OperationalStore
	WithOperationalTx(ctx context.Context, fn func(OperationalTx) error) error
}
