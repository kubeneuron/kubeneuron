// SPDX-License-Identifier: Apache-2.0

// Package types contains the wire and domain types shared between the
// controller, the agent, the CLI, and external integrations.
package types

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

const (
	// AgentRegistrationPath is versioned so a new narrow registration POST can
	// never be decoded by the legacy full-Node registration handler, including
	// when separate requests reach different Pods during a rolling update.
	AgentRegistrationPath = "/api/v1/agents/register/narrow-v1"
	// AgentRegistrationProtocol is the exact capability token an agent requires
	// before it sends the narrow registration payload.
	AgentRegistrationProtocol = "kubeneuron-agent-registration/v1"
	// AgentRegistrationV2Path/Protocol are the v2 registration route beside
	// v1. v2's contract is "arming is always declared": the payload MUST carry
	// destructive_armed. A new route, not a new field on v1 — the v1 handler
	// strict-decodes (unknown fields 400) and the v1 capability is an exact
	// whole-body match, so neither side of v1 can be extended without breaking
	// one direction of a rolling upgrade. Agents probe v2 first and fall back
	// to v1 (omitting the field) against older controllers.
	AgentRegistrationV2Path     = "/api/v1/agents/register/narrow-v2"
	AgentRegistrationV2Protocol = "kubeneuron-agent-registration/v2"
	// AgentArmingHeader carries the controller's arming answer on a v2
	// registration response: whether THIS node's agent should arm its
	// destructive executor, computed from the compiled
	// spec.safety.destructiveExecution.nodeSelector against the node's
	// labels. The agent adopts the answer each registration tick (unless its
	// arming was pinned by an explicit --enable-destructive-actions flag),
	// which is what lets ONE DaemonSet cover the whole fleet: arming is data
	// served over the authenticated channel, not scheduling geometry. An
	// absent header (an older controller) changes nothing — the agent keeps
	// its current state, which defaults to unarmed.
	AgentArmingHeader = "X-KubeNeuron-Agent-Arming"
	// AgentActionLeasePath is the versioned agent action-delivery route. An
	// agent only executes work claimed through this lease-bearing protocol;
	// old agents therefore fail closed during a rolling upgrade instead of
	// completing a reclaimed action without a lease token.
	AgentActionLeasePath = "/api/v1/agents/actions/lease-v1"
	// AgentActionLeaseHeader carries the opaque delivery lease between the
	// controller and the authenticated agent. It is deliberately an HTTP
	// header, not action configuration, so it cannot be mistaken for a
	// playbook parameter or rendered in normal action/audit output.
	AgentActionLeaseHeader = "X-KubeNeuron-Action-Lease"
	// AgentActionLeaseExpiresHeader carries the controller's RFC3339Nano lease
	// expiry. The agent persists it with the opaque token and only resumes a
	// crash-interrupted action while that exact lease remains current.
	AgentActionLeaseExpiresHeader = "X-KubeNeuron-Action-Lease-Expires-At"
	// AgentSignalSourcesPath accepts authenticated source availability snapshots.
	AgentSignalSourcesPath = "/api/v1/agents/signal-sources/report-v1"
	// AgentAcceleratorReportPath is the versioned, observation-only inventory
	// and runtime-preflight report sent by an authenticated node agent. A
	// controller that has not wired this exact protocol must not accept it.
	AgentAcceleratorReportPath = "/api/v1/agents/accelerators/report-v1"
	// AgentAcceleratorProfilePath is the authenticated, controller-owned
	// profile lookup used by an agent before it emits an observation bound to
	// an AcceleratorRuntimeProfile. The node identity comes from the Pod-bound
	// request, never from a query parameter, so an agent cannot ask for another
	// node's selected profile.
	AgentAcceleratorProfilePath = "/api/v1/agents/accelerators/profile-v1"
	// AgentBootIDHeader carries the agent's current node boot identity on
	// action claims and results. The server binds each claim to the boot
	// that made it and rejects a result from a different boot: a reboot
	// mid-execution makes the outcome unknown, not complete.
	AgentBootIDHeader = "X-KubeNeuron-Executor-Boot-Id"
	// AgentActionRefusalHeader carries an action's machine-readable refusal
	// code alongside its result.
	//
	// A HEADER, not a field on the result body, for the reason stated at the
	// v2 registration route above: the result route strict-decodes, so an
	// unknown field is a 400. A new agent posting to a controller that
	// predates the code — which happens on rollback, and whenever agents are
	// upgraded first — would have had every result rejected, retried, and
	// finally timed out. An unknown HEADER is ignored by every version, in
	// both directions, with no negotiation and no second route.
	AgentActionRefusalHeader = "X-KubeNeuron-Action-Refusal"
	// AgentEventRejectedHeader marks a controller response that SEMANTICALLY
	// rejects the posted event: retrying can never succeed, so the agent must
	// drop the event instead of spooling or replaying it. The header — not the
	// bare status code — is the poison signal, because a 400 alone also means
	// "this controller is older than the agent" (strict JSON decoding during a
	// rolling upgrade) or a middlebox rejection, and those events must keep
	// spooling and drain once the skew clears.
	AgentEventRejectedHeader = "X-KubeNeuron-Event-Rejected"
	// AgentPodPendingHeader marks the controller's refusal of a request whose
	// token passes every check but that its Pod has not started running yet,
	// as for a moment after the agent starts: the agent registers again soon
	// instead of at its next registration tick. No other refusal carries it,
	// and an older controller never sets it, so without it the agent waits as
	// before.
	AgentPodPendingHeader = "X-KubeNeuron-Agent-Pod-Pending"
)

// Target identifies what an incident or signal is about: a whole node, or a
// specific GPU on a node. GPUUUID is empty for node-scoped targets.
type Target struct {
	Node     string `json:"node"`
	GPUUUID  string `json:"gpu_uuid,omitempty"`
	GPUIndex int    `json:"gpu_index,omitempty"`
	// PCIAddr is the device's normalized bus address (types.NormalizePCIAddress),
	// empty when the signal's source did not name one.
	//
	// It exists because GPUUUID alone is not a complete device identity at the
	// moment it is needed most. A kernel fault that knocks a GPU off the bus
	// names the device by PCI address and CANNOT name it by UUID: nvidia-smi
	// no longer lists it. Before this field, every such incident was addressed
	// as "some GPU on this node", which had two consequences an operator paid
	// for. Two different unattributed GPUs on one node became one incident,
	// because nothing in the key told them apart. And when the vendor tool
	// resolved the same PCI address to a real UUID seconds later, that precise
	// signal was discarded as a duplicate of the vague one, so the incident
	// stayed unattributed and — after the ladder had already cordoned and
	// drained the node — was refused a reset and parked for a human with
	// "reset target unattributed".
	//
	// It is therefore matched on, not merely reported: it distinguishes two
	// unattributed devices, and it is the key the store promotes an
	// unattributed incident onto its real UUID by.
	//
	// Always store the normalized form. Sources spell the address differently
	// (see NormalizePCIAddress) and a raw value here would compare unequal to
	// itself across sources.
	PCIAddr string `json:"pci_addr,omitempty"`
}

// IsGPU reports whether the target is a single GPU rather than a whole node.
func (t Target) IsGPU() bool { return t.GPUUUID != "" }

// IsDeviceScoped reports whether the target is about ONE accelerator rather
// than the whole machine.
//
// Distinct from IsGPU, which asks only whether a UUID is known. A target
// carrying a bus address but no UUID names exactly one physical device — the
// card that fell off the bus — and the two questions came apart the day two
// unattributed GPUs on one node stopped collapsing into a single incident.
//
// Ask this wherever the answer decides how much capacity an incident covers.
// Both capacity counters used to ask IsGPU there, so a PCI-only incident was
// charged the node's ENTIRE inventory; with one incident per device, an 8-GPU
// node losing its PCIe switch billed 64 GPU-seconds per second.
func (t Target) IsDeviceScoped() bool { return t.GPUUUID != "" || t.PCIAddr != "" }

// IsUnattributed reports whether the target names a device that has not been
// resolved to a GPU UUID. Such a target can still name a physical device
// through PCIAddr; that is what makes an incident on it promotable rather than
// permanently unfixable.
func (t Target) IsUnattributed() bool { return t.GPUUUID == "" }

// AgentResultGrace is how long AFTER an action's own deadline its result is
// still accepted.
//
// An action's lease used to end exactly at its deadline, which made a
// timing-out action's result unreportable by construction: the executor
// cancels the work at T, POSTs the reason a moment later, and the store's
// completion predicate requires the lease to still be live. So the one result
// worth having — WHY it timed out, which processes still held the device — was
// the one guaranteed to be rejected, and the controller saw a generic timeout
// instead. The action then looked reclaimable and could be dispatched again;
// for the shipped 12h WaitIdle rung that is another twelve hours.
//
// It lives here because three components must agree on it: the store sizes the
// lease with it, the controller waits this much longer than the agent's budget
// for an answer, and the agent reports inside it. Two of those knew the number
// and the third did not.
const AgentResultGrace = 15 * time.Second

// ProblemClass is a normalized failure category. Signals from different
// sources (XID events, vmalert alerts) map into the same class so the policy
// engine has a single vocabulary.
type ProblemClass string

// MaxClassLength is the longest class configuration may name.
const MaxClassLength = 63

// Validate checks a class named in configuration: letters, digits, '-',
// '_' and '.', starting with a letter or a digit, at most MaxClassLength
// characters. Classes are compared exactly, so "XID-79" and "xid-79" are
// two classes. A class becomes part of incident IDs, metric
// labels, notification texts and the CLI commands they print, so a class
// with any other character is refused where it is written, not escaped
// where it is used. Every built-in class follows the rule.
func (c ProblemClass) Validate() error {
	if c == "" {
		return fmt.Errorf("class is required")
	}
	if len(c) > MaxClassLength {
		return fmt.Errorf("class %q is longer than %d characters", string(c), MaxClassLength)
	}
	for i, r := range c {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '-' || r == '_' || r == '.'):
		default:
			return fmt.Errorf("class %q: use letters, digits, '-', '_' and '.', starting with a letter or a digit", string(c))
		}
	}
	return nil
}

const (
	ClassXIDApp          ProblemClass = "xid-app"           // XID 13/31/43/46: usually workload bugs
	ClassECCDBE          ProblemClass = "ecc-dbe"           // XID 48/95, volatile DBE counters
	ClassECCSBERate      ProblemClass = "ecc-sbe-rate"      // XID 92: high correctable-error rate
	ClassECCContained    ProblemClass = "ecc-contained"     // XID 94: contained ECC error
	ClassRowRemapOK      ProblemClass = "row-remap-ok"      // XID 63: remap recorded, reset pending
	ClassRowRemapFailure ProblemClass = "row-remap-failure" // XID 64 or DCGM remap failure
	ClassRowRemapBudget  ProblemClass = "row-remap-budget"  // remapped rows near exhaustion
	ClassNVLink          ProblemClass = "nvlink"            // XID 74, NVLink CRC errors
	ClassFellOffBus      ProblemClass = "fell-off-bus"      // XID 79
	ClassGSPError        ProblemClass = "gsp-error"         // XID 119/120
	ClassThermal         ProblemClass = "thermal"           // thermal throttle / critical temp
	ClassPower           ProblemClass = "power"             // power brake / PSU issues
	ClassPCIe            ProblemClass = "pcie"              // PCIe replay storms
	ClassDriverHang      ProblemClass = "driver-hang"       // nvidia-smi timeout, amdgpu ring timeout
	ClassGPULost         ProblemClass = "gpu-lost"          // GPU count below inventory
	ClassDiagFailure     ProblemClass = "diag-failure"      // dcgmi diag failed
	ClassAgentDown       ProblemClass = "agent-down"        // kubeneuron-agent heartbeat stale
	ClassExporterDown    ProblemClass = "exporter-down"     // GPU metrics exporter stopped reporting
	// ClassECCDBEHistory: the GPU's aggregate DBE counter, a count over the
	// device's life that survives reboots, is above the alert's threshold. It
	// says the device had uncorrectable errors, not that it has one now.
	ClassECCDBEHistory ProblemClass = "ecc-dbe-history"
	// ClassCloudInterruption: the cloud announced it will take or disturb the
	// node (spot reclaim, rebalance hint, maintenance). It is not a fault of
	// the node and never enters a recovery ladder.
	ClassCloudInterruption ProblemClass = "cloud-interruption"
	// ClassAcceleratorFault: the node reports an uncorrectable accelerator
	// error that no class above names, read from a Kubernetes Node.
	ClassAcceleratorFault ProblemClass = "accelerator-fault"
	// ClassAcceleratorUnallocatable: the node advertises fewer allocatable
	// accelerator devices than its capacity. Software or hardware, nothing
	// says which.
	ClassAcceleratorUnallocatable ProblemClass = "accelerator-unallocatable"
)

// Severity of a signal.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// SignalSource identifies which pipeline produced a signal.
type SignalSource string

const (
	SourceAgentEvent   SignalSource = "agent-event"  // fast path: agent kmsg/NVML watcher
	SourceAlertmanager SignalSource = "alertmanager" // slow path: vmalert -> Alertmanager webhook
	SourceManual       SignalSource = "manual"       // operator-triggered via API/CLI
	SourceCloudNotice  SignalSource = "cloud-notice" // an interruption the cloud announced
	SourceNodeHealth   SignalSource = "node-health"  // a health profile read from the Kubernetes Node
)

// Signal is a normalized observation about a target. Both Alertmanager
// alerts and agent events are converted into Signals before they reach the
// incident state machine.
type Signal struct {
	Target     Target            `json:"target"`
	Class      ProblemClass      `json:"class"`
	Severity   Severity          `json:"severity"`
	Source     SignalSource      `json:"source"`
	Evidence   map[string]string `json:"evidence,omitempty"` // e.g. xid, raw kmsg line, alert labels
	ObservedAt time.Time         `json:"observed_at"`
	// GPUIndexUnknown says the source named the GPU of Target without a usable
	// index, and Target.GPUIndex is 0 only for want of one. It is not stored.
	GPUIndexUnknown bool `json:"-"`
}

// GPUIndexKnown reports whether Target.GPUIndex is an index that the signal's
// source gave. An agent sends -1 when it names no GPU by index.
func (s Signal) GPUIndexKnown() bool {
	return !s.GPUIndexUnknown && s.Target.GPUIndex >= 0
}

// Vendor is the accelerator vendor this signal names, or "" when it says
// nothing. Detectors carry it in Evidence because not every source knows one:
// an Alertmanager rule or a bare kernel line may not.
//
// One accessor rather than the map lookup spelled at each site, because the
// answer now decides which remediation ladder runs. An NVIDIA reset ladder
// selected for an AMD card is not a failed step, it is the wrong hammer on
// somebody's hardware.
//
// Only an authenticated agent can name a vendor. Alertmanager annotations and
// manual triggers also land in Evidence, and a "vendor" key there must not
// choose the ladder or the verification depth of an incident, so for any
// other source, and for a malformed id, the answer is "".
func (s Signal) Vendor() AcceleratorVendor {
	if s.Source != SourceAgentEvent {
		return ""
	}
	vendor := AcceleratorVendor(s.Evidence["vendor"])
	if !vendor.Valid() {
		return ""
	}
	return vendor
}

// IncidentState is a state of the per-target incident state machine.
type IncidentState string

// TerminalIncidentError carries the state that prevented an operator action.
type TerminalIncidentError struct {
	State IncidentState
	Err   error
}

func (e *TerminalIncidentError) Error() string { return e.Err.Error() }
func (e *TerminalIncidentError) Unwrap() error { return e.Err }

// KubeNeuronWrapper says the error's text is the wrapped error's
// (owntext.Wrapper).
func (e *TerminalIncidentError) KubeNeuronWrapper() {}

// WithTerminalState annotates a refusal while preserving its original cause.
func (s IncidentState) WithTerminalState(err error) error {
	if err != nil && s.Terminal() {
		return &TerminalIncidentError{State: s, Err: err}
	}
	return err
}

const (
	StateOpen             IncidentState = "OPEN"
	StateObserving        IncidentState = "OBSERVING"
	StateEvaluating       IncidentState = "EVALUATING"
	StateAwaitingApproval IncidentState = "AWAITING_APPROVAL"
	StateExecuting        IncidentState = "EXECUTING"
	StateVerifying        IncidentState = "VERIFYING"
	StateNeedsHuman       IncidentState = "NEEDS_HUMAN"
	StateResolved         IncidentState = "RESOLVED"
	StateExpired          IncidentState = "EXPIRED"
	StateSuperseded       IncidentState = "SUPERSEDED"
)

// IncidentStates is every state of the incident state machine.
func IncidentStates() []IncidentState {
	return []IncidentState{
		StateOpen, StateObserving, StateEvaluating, StateAwaitingApproval, StateExecuting,
		StateVerifying, StateNeedsHuman, StateResolved, StateExpired, StateSuperseded,
	}
}

// Terminal reports whether the state ends the incident lifecycle.
func (s IncidentState) Terminal() bool {
	return s == StateResolved || s == StateExpired || s == StateSuperseded
}

// Halted reports whether automated remediation has ended for the state: the
// incident is lifecycle-terminal (RESOLVED/EXPIRED) or parked for a human
// (NEEDS_HUMAN, which only a manual decision leaves). This is the single
// definition behind the store's claim guard (a queued action whose incident
// is halted must never be handed to an agent), the controller's
// active-incident checks, and the remediation-slot release — the three copies
// previously drifting past each other.
func (s IncidentState) Halted() bool {
	return s.Terminal() || s == StateNeedsHuman
}

// StepMode describes recorded step outcomes across all attempts of an incident.
// An older response may omit it. Readers preserve unfamiliar values.
type StepMode string

const (
	StepDryRun      StepMode = "dry_run"
	StepLive        StepMode = "live"
	StepMixed       StepMode = "mixed"
	StepNotRecorded StepMode = "not_recorded"
	StepUnreadable  StepMode = "unreadable"
)

// Label is the human-readable step mode. Keep unfamiliar values visible.
func (m StepMode) Label() string {
	switch m {
	case "", StepNotRecorded:
		return "not recorded"
	case StepDryRun:
		return "dry run"
	case StepMixed:
		return "partly dry run"
	case StepUnreadable:
		return "could not be read"
	default:
		return string(m)
	}
}

// Incident is one open problem on one target. At most one non-terminal
// incident exists per (Target, Class); correlated signals attach to it.
type Incident struct {
	ID         string        `json:"id"`
	Target     Target        `json:"target"`
	Class      ProblemClass  `json:"class"`
	State      IncidentState `json:"state"`
	Playbook   string        `json:"playbook,omitempty"`
	StepIndex  int           `json:"step_index"`
	Attempt    int           `json:"attempt"`
	DryRun     bool          `json:"dry_run"`
	SignalSeen int           `json:"signals_seen"`
	// StepMode is computed for readers. DryRun on the stored incident records
	// the mode at opening and does not change when the installation reloads.
	StepMode StepMode `json:"step_mode,omitempty"`
	// RecoveryNotChecked is set only for an explicit unchecked resolution.
	RecoveryNotChecked bool `json:"recovery_not_checked,omitempty"`
	// Vendor is the accelerator vendor the originating fault named, empty
	// when the signal did not say (every XID, every alert, and every row
	// that predates the column). It exists so a preflight can tell an
	// IMPOSSIBLE device action from one whose evidence has not arrived yet:
	// a reset scoped to one vendor can never satisfy an incident about
	// another's device, and treating that as missing evidence holds the
	// incident — after cordon and drain — forever.
	Vendor AcceleratorVendor `json:"vendor,omitempty"`
	// RemediationSlotHeld records durably that this incident holds its
	// target's safety-gate remediation slot: set in the same transaction as
	// its first EXECUTING transition, cleared in the same transaction as the
	// transition that halts it. A new leader rebuilds gate occupancy from
	// this bit; the gate's in-memory refcounts are a projection of it.
	RemediationSlotHeld bool `json:"remediation_slot_held,omitempty"`
	// ApprovalEpoch identifies the incident's current approval round: bumped
	// in the same transaction as each park (and re-park) for approval, which
	// also records the round's "requested" row. See Approval.ParkEpoch.
	ApprovalEpoch int       `json:"approval_epoch,omitempty"`
	OpenedAt      time.Time `json:"opened_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// StateChangedAt is when State last changed. Unlike UpdatedAt it is not
	// bumped by attaching duplicate signals, so timeouts that anchor to a
	// state (approval TTL, verification quiet windows) cannot be postponed
	// by a signal storm.
	StateChangedAt time.Time `json:"state_changed_at"`
	// LastSignalAt is when a signal last joined the incident. Only ingest
	// moves it; a signal after StateChangedAt in VERIFYING is a recurrence.
	LastSignalAt time.Time  `json:"last_signal_at"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
	// Version is the optimistic-concurrency counter. The store bumps it on
	// every UpdateIncident and matches on its prior value, so a writer holding
	// a stale snapshot cannot overwrite a row a concurrent writer has since
	// advanced. It is exposed as resource_version for first-class incident
	// operations (acknowledge and resolve) rather than asking API clients to
	// infer concurrency from a timestamp.
	Version int `json:"resource_version"`
	// RepairNodeUID pins the Kubernetes inventory incarnation for repair ownership.
	RepairNodeUID string `json:"-"`
	// ApprovalNotified names the notification channels that accepted the
	// request of an approval round. While a configured channel is missing
	// for the current round, the controller sends the request to it again.
	// Only the store's MarkApprovalNotified writes it; UpdateIncident leaves
	// it alone, so a writer holding an older copy cannot unmark a channel.
	ApprovalNotified ApprovalNotification `json:"-"`
	// CloudIdentity is the original target pinned when the incident opens.
	// Nil on legacy/unidentified incidents; never infer authorization from it.
	CloudIdentity *cloud.NodeIdentity `json:"cloud_identity,omitempty"`
	// Successor is the node brought up to replace the target before it is
	// drained (add-first replacement), from the moment it is planned. Nil
	// when the incident never prepared one.
	Successor *SuccessorRecord `json:"successor,omitempty"`
	// RemoveFirst is the planned remove-first replacement of the target, from
	// the moment it is planned, on a pool whose size the controller sets back
	// after the delete. Nil when the incident never planned one.
	RemoveFirst *RemoveFirstRecord `json:"remove_first,omitempty"`
	// Accelerators are the accelerator devices the incident covered when it
	// opened, from the node's inventory at that moment: one device of its
	// resource for a device-scoped incident, every device of the node for a
	// node-scoped one. Empty when the count was not known, and on incidents
	// opened before it was recorded.
	Accelerators []IncidentAccelerator `json:"accelerators,omitempty"`
	// DeletedNodeGPUs freezes the report's fallback inventory when the node
	// disappears. A zero means that the agent listed no GPUs. This count
	// says nothing about the resources known when the incident opened.
	DeletedNodeGPUs *int `json:"-"`
}

// IncidentAccelerator is one accelerator resource an incident covered.
type IncidentAccelerator struct {
	// Resource is the extended resource name, e.g. nvidia.com/gpu.
	Resource string     `json:"resource"`
	Unit     DeviceUnit `json:"unit"`
	Count    int64      `json:"count"`
}

// Remove-first outcomes. An empty outcome is a plan still open: the instance
// may be deleted and the pool's size not yet set back.
const (
	RemoveFirstDeleteConfirmed = "delete-confirmed" // the targeted delete was acknowledged or observed
	RemoveFirstRestored        = "restored"         // the instance was deleted and the pool set back to its size
	RemoveFirstNotStarted      = "not-started"      // refused or abandoned before the delete
	RemoveFirstNeedsOperator   = "needs-operator"   // left for a person, with the reason and the command
)

// RemoveFirstRecord is the incident's durable record of a planned
// remove-first replacement.
type RemoveFirstRecord struct {
	cloud.RemoveFirstPlan
	// Version zero is the original GKE resize plan. Version one also pins
	// the provider and Kubernetes machine identity before a targeted delete.
	Version        int                 `json:"version,omitempty"`
	Provider       string              `json:"provider,omitempty"`
	DeleteActionID string              `json:"delete_action_id,omitempty"`
	DeleteTarget   *cloud.NodeIdentity `json:"delete_target,omitempty"`
	MachineName    string              `json:"machine_name,omitempty"`
	// CapacityReason records the classified cause of a failed pool grow.
	CapacityReason string `json:"capacity_reason,omitempty"`
	// EndedAt is when the plan closed with Outcome.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	Outcome string     `json:"outcome,omitempty"`
	// Reason explains an open growth hold or the final outcome.
	Reason string `json:"reason,omitempty"`
	// OwnReason says that Reason of an ended plan is KubeNeuron's own text,
	// as SuccessorRecord.OwnReason does.
	OwnReason bool `json:"own_reason,omitempty"`
	// NoticeState is where the notice of a hand-over whose incident had
	// already ended stands: pending until a notification channel accepts it,
	// then sent at NoticeAt, or another state of SuccessorRecord.Notice.
	// Empty when the incident's own move to NEEDS_HUMAN told the operator.
	NoticeState string     `json:"notice_state,omitempty"`
	NoticeAt    *time.Time `json:"notice_at,omitempty"`
}

// Open reports whether the plan has not ended yet.
func (r *RemoveFirstRecord) Open() bool { return r != nil && r.Outcome == "" }

// HoldsPool reports whether the plan was left for an operator, is not
// settled yet and names its pool. A plan with no pool name holds no pool.
func (r *RemoveFirstRecord) HoldsPool() bool {
	return r != nil && r.Outcome == RemoveFirstNeedsOperator && r.Pool != ""
}

// Clone returns a deep copy.
func (r *RemoveFirstRecord) Clone() *RemoveFirstRecord {
	if r == nil {
		return nil
	}
	c := *r
	if r.DeleteTarget != nil {
		target := *r.DeleteTarget
		c.DeleteTarget = &target
	}
	if r.State != nil {
		c.State = make(map[string]string, len(r.State))
		for k, v := range r.State {
			c.State[k] = v
		}
	}
	if r.EndedAt != nil {
		t := *r.EndedAt
		c.EndedAt = &t
	}
	if r.NoticeAt != nil {
		t := *r.NoticeAt
		c.NoticeAt = &t
	}
	return &c
}

// Successor outcomes. An empty outcome is an operation still open: the
// successor exists or may exist and has neither taken over nor been removed.
const (
	SuccessorReplaced       = "replaced"        // the target was removed; the successor took over
	SuccessorReleased       = "released"        // the replacement was abandoned and the successor removed
	SuccessorNotCreated     = "not-created"     // abandoned before any successor existed
	SuccessorHandedOver     = "needs-operator"  // left for a person, with the reason
	SuccessorCapacityDenied = "capacity-denied" // the pool could not give a successor
)

// SettledByOperator is the outcome of an add-first or remove-first operation
// that an operator settled. Its reason is what they found.
const SettledByOperator = "settled-by-operator"

// SuccessorRecord is the incident's durable record of an add-first
// successor: the provider's operation, the Kubernetes node it became, and
// how long two nodes ran.
type SuccessorRecord struct {
	cloud.Successor
	ZoneConstrainedPods       int    `json:"zone_constrained_pods,omitempty"`
	ZoneConstraintsUnreadable bool   `json:"zone_constraints_unreadable,omitempty"`
	ZoneConstrainedVolumes    int    `json:"zone_constrained_volumes,omitempty"`
	OriginalZone              string `json:"original_zone,omitempty"`
	SuccessorZone             string `json:"successor_zone,omitempty"`
	// Node is the successor's Kubernetes node name, once it is registered.
	Node string `json:"node,omitempty"`
	// NodeUID is that node's UID; the agent registration must match it.
	NodeUID string `json:"node_uid,omitempty"`
	// Expected is what the successor must offer, taken from the replaced node
	// when the operation was planned: each of its accelerator resources, at
	// the larger of the node's capacity and its agent's last count.
	Expected map[string]int64 `json:"expected,omitempty"`
	// ExpectedGPUs is how many accelerators the replaced node's agent last
	// reported; the successor's agent must report at least as many.
	ExpectedGPUs int `json:"expected_gpus,omitempty"`
	// ReadyAt is when the successor was accepted: Ready, schedulable, and its
	// accelerators allocatable and reported by an agent registered after the
	// request. Two nodes run from here.
	ReadyAt *time.Time `json:"ready_at,omitempty"`
	// DeleteIntentAt is when the replacement step first recorded that it
	// may delete the pinned instance, and DeleteActionID is that step's
	// action. From then on the delete may have reached the cloud: the
	// successor is never released, and how far the delete got is read from
	// the pool, not from the pinned node.
	DeleteIntentAt *time.Time `json:"delete_intent_at,omitempty"`
	DeleteActionID string     `json:"delete_action_id,omitempty"`
	// DeleteSentAt is when the cloud was first seen to have accepted that
	// delete. Without it a recorded delete may not have been sent, may have
	// been refused, or its answer was lost.
	DeleteSentAt *time.Time `json:"delete_sent_at,omitempty"`
	// CleanupFailedAt is when removing the successor of an abandoned
	// replacement first failed in a way that is tried again. The limit after
	// which an operator gets it runs from here, across restarts.
	CleanupFailedAt *time.Time `json:"cleanup_failed_at,omitempty"`
	// EndedAt is when the operation closed with Outcome.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	Outcome string     `json:"outcome,omitempty"`
	// CapacityReason is the classified cause of a capacity-denied outcome.
	// Records written before it existed have none: the cause is unknown.
	CapacityReason string `json:"capacity_reason,omitempty"`
	// Reason is why it ended that way, or why it waits.
	Reason string `json:"reason,omitempty"`
	// OwnReason says that Reason of an ended operation is KubeNeuron's own
	// text. Without it the operation was ended by an earlier release, which
	// could keep the cloud provider's text there.
	OwnReason bool `json:"own_reason,omitempty"`
	// Notice tells an operator about a successor that this operation left
	// running when no handover of the incident did. NoticeState is pending
	// until a notification channel accepts it, then sent at NoticeAt;
	// skipped at NoticeAt when no channel is configured, or dropped when an
	// operator settled the operation first.
	Notice      string     `json:"notice,omitempty"`
	NoticeState string     `json:"notice_state,omitempty"`
	NoticeAt    *time.Time `json:"notice_at,omitempty"`
	// PoolSize follows the write of the pool's size to the cloud's own record
	// after the operation ended; nil when the cloud keeps none, or nothing
	// was requested. The operation's outcome does not depend on it.
	PoolSize *PoolSizeRecord `json:"pool_size,omitempty"`
	// EarlierNotices are the waiting notices about a pool's size of the
	// operations before this one, oldest first. Each is removed once a
	// channel accepted it, or none is configured.
	EarlierNotices []EarlierNotice `json:"earlier_notices,omitempty"`
}

// EarlierNotice is the notice of an ended operation whose incident went on
// with another one before any channel accepted it.
type EarlierNotice struct {
	Operation string `json:"operation"`
	Pool      string `json:"pool,omitempty"`
	Notice    string `json:"notice"`
}

// PoolSizeRecord is how far the size of a pool was written to the cloud's own
// record of it, which growing the pool for a successor left one node too high.
type PoolSizeRecord struct {
	State string `json:"state"`
	// Size is the size to be on record, in words.
	Size string `json:"size,omitempty"`
	// Sends counts the writes the cloud may have taken, each recorded here
	// before it is sent, and Refusals the ones it answered that it did not
	// take. The last of either was at SentAt.
	Sends    int        `json:"sends,omitempty"`
	Refusals int        `json:"refusals,omitempty"`
	SentAt   *time.Time `json:"sent_at,omitempty"`
	// Reason is why the size was not recorded.
	Reason string `json:"reason,omitempty"`
	// Unconfirmed is that a write was sent and the cloud's record does not
	// show it: the size may be on record.
	Unconfirmed bool       `json:"unconfirmed,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
}

// States of PoolSizeRecord.
const (
	PoolSizePending    = "pending"      // to be read, and written if needed
	PoolSizeSending    = "sending"      // a write was recorded and may have reached the cloud
	PoolSizeSet        = "set"          // the cloud has the size on record after a write
	PoolSizeUnchanged  = "unchanged"    // no write was needed
	PoolSizeAutoscaled = "autoscaled"   // the cloud's autoscaler owns the size
	PoolSizeNotSet     = "not-recorded" // left for an operator, with the reason
)

// Open reports whether the size may still be written.
func (p *PoolSizeRecord) Open() bool {
	return p != nil && (p.State == PoolSizePending || p.State == PoolSizeSending)
}

// NotSet reports whether the size was left for an operator to record.
func (p *PoolSizeRecord) NotSet() bool { return p != nil && p.State == PoolSizeNotSet }

// Clone returns a deep copy.
func (p *PoolSizeRecord) Clone() *PoolSizeRecord {
	if p == nil {
		return nil
	}
	c := *p
	if p.SentAt != nil {
		t := *p.SentAt
		c.SentAt = &t
	}
	if p.EndedAt != nil {
		t := *p.EndedAt
		c.EndedAt = &t
	}
	return &c
}

// States of SuccessorRecord.Notice.
const (
	SuccessorNoticePending = "pending"
	SuccessorNoticeSent    = "sent"
	SuccessorNoticeSkipped = "skipped"
	SuccessorNoticeDropped = "dropped"
	// RemoveFirstNoticeExpired is a remove-first hand-over's notice that no
	// channel accepted within the events retention window.
	RemoveFirstNoticeExpired = "expired"
)

// Open reports whether the operation has not ended yet.
func (s *SuccessorRecord) Open() bool { return s != nil && s.Outcome == "" }

// KeptIncident is an incident whose successor KubeNeuron left running for an
// operator and that is not settled yet.
type KeptIncident struct {
	Incident    string        `json:"incident"`
	State       IncidentState `json:"state"`
	KeptMachine KeptMachine   `json:"kept_machine"`
}

// KeptMachine is what is known of a kept successor, and whether its notice
// reached a notification channel. Node and Machine are both empty when the
// machine could not be identified.
type KeptMachine struct {
	Node    string     `json:"node,omitempty"`
	Machine string     `json:"machine,omitempty"`
	Pool    string     `json:"pool,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
	// Notice is the record's NoticeState: empty when the incident itself
	// hands the machine over.
	Notice   string     `json:"notice,omitempty"`
	NoticeAt *time.Time `json:"notice_at,omitempty"`
}

// Kept reports whether the record's successor was left running for an
// operator and is not settled yet.
func (s *SuccessorRecord) Kept() bool { return s != nil && s.Outcome == SuccessorHandedOver }

// NoticePending reports whether the record's notice waits for a channel.
func (s *SuccessorRecord) NoticePending() bool {
	return s != nil && s.NoticeState == SuccessorNoticePending
}

// FollowUp reports whether the record has work left after its operation: a
// notice to send, its own or an earlier one, or a pool size to record.
func (s *SuccessorRecord) FollowUp() bool {
	return s.NoticePending() || s != nil && (s.PoolSize.Open() || len(s.EarlierNotices) > 0)
}

// Clone returns a deep copy.
func (s *SuccessorRecord) Clone() *SuccessorRecord {
	if s == nil {
		return nil
	}
	c := *s
	if s.State != nil {
		c.State = make(map[string]string, len(s.State))
		for k, v := range s.State {
			c.State[k] = v
		}
	}
	if s.Expected != nil {
		c.Expected = make(map[string]int64, len(s.Expected))
		for k, v := range s.Expected {
			c.Expected[k] = v
		}
	}
	if s.ReadyAt != nil {
		t := *s.ReadyAt
		c.ReadyAt = &t
	}
	if s.DeleteIntentAt != nil {
		t := *s.DeleteIntentAt
		c.DeleteIntentAt = &t
	}
	if s.DeleteSentAt != nil {
		t := *s.DeleteSentAt
		c.DeleteSentAt = &t
	}
	if s.CleanupFailedAt != nil {
		t := *s.CleanupFailedAt
		c.CleanupFailedAt = &t
	}
	if s.EndedAt != nil {
		t := *s.EndedAt
		c.EndedAt = &t
	}
	if s.NoticeAt != nil {
		t := *s.NoticeAt
		c.NoticeAt = &t
	}
	c.PoolSize = s.PoolSize.Clone()
	c.EarlierNotices = slices.Clone(s.EarlierNotices)
	return &c
}

// ApprovalNotification is which channels accepted round Epoch's request.
type ApprovalNotification struct {
	Epoch    int      `json:"epoch"`
	Channels []string `json:"channels"`
}

// Accepted reports the channels that accepted round epoch's request.
func (n ApprovalNotification) Accepted(epoch int) map[string]bool {
	out := map[string]bool{}
	if n.Epoch == epoch {
		for _, ch := range n.Channels {
			out[ch] = true
		}
	}
	return out
}

// Clone returns a deep copy. Use it whenever an incident crosses a goroutine
// boundary (for example async notification queues) so the reconcile loop can
// keep mutating its copy without racing the reader.
func (i *Incident) Clone() *Incident {
	if i == nil {
		return nil
	}
	c := *i
	if i.CloudIdentity != nil {
		pin := *i.CloudIdentity
		c.CloudIdentity = &pin
	}
	c.Successor = i.Successor.Clone()
	c.RemoveFirst = i.RemoveFirst.Clone()
	c.Accelerators = slices.Clone(i.Accelerators)
	if i.DeletedNodeGPUs != nil {
		count := *i.DeletedNodeGPUs
		c.DeletedNodeGPUs = &count
	}
	c.ApprovalNotified.Channels = slices.Clone(i.ApprovalNotified.Channels)
	if i.ResolvedAt != nil {
		t := *i.ResolvedAt
		c.ResolvedAt = &t
	}
	return &c
}

// AuditEntry records one state transition or action of an incident. The
// audit log is append-only.
type AuditEntry struct {
	ID         int64             `json:"id"`
	IncidentID string            `json:"incident_id"`
	Time       time.Time         `json:"time"`
	FromState  IncidentState     `json:"from_state"`
	ToState    IncidentState     `json:"to_state"`
	Actor      string            `json:"actor"` // "system" or a user identity
	Action     string            `json:"action,omitempty"`
	Params     map[string]string `json:"params,omitempty"`
	Result     string            `json:"result,omitempty"`
	DryRun     bool              `json:"dry_run"`
	// DetailsWithheld is set in a read response when the entry's cause,
	// detail or result was left out for the reader (see WithholdDetails).
	// It is never stored.
	DetailsWithheld bool `json:"details_withheld,omitempty"`
}

// ActionType enumerates everything an Actuator can be asked to do.
type ActionType string

const (
	ActionGPUReset        ActionType = "gpu_reset"
	ActionIdleCheck       ActionType = "idle_check"
	ActionWaitIdle        ActionType = "wait_idle"
	ActionRunDiag         ActionType = "run_diag"
	ActionCollectBundle   ActionType = "collect_bundle"
	ActionReboot          ActionType = "reboot"
	ActionDriverReload    ActionType = "driver_reload"
	ActionDriverReinstall ActionType = "driver_reinstall"
	ActionRunScript       ActionType = "run_script"
	// ActionQuiesceAcceleratorHost releases the node-side handles on the GPU
	// that no Kubernetes label can reach: the persistence daemon holds the
	// device even on a fully drained node, and a reset fails while it does.
	ActionQuiesceAcceleratorHost ActionType = "quiesce_accelerator_host"
	// ActionRestoreAcceleratorHost undoes it.
	ActionRestoreAcceleratorHost ActionType = "restore_accelerator_host"
	ActionPowerCycle             ActionType = "power_cycle"
)

// Action is a single unit of work executed on a node. ID is deterministic —
// hash(incident, step, attempt) — so replays after a controller restart are
// idempotent: executors keep a short-lived cache of completed action IDs.
type Action struct {
	ID string `json:"id"`
	// IncidentID is the incident this action was enqueued for. It is carried
	// explicitly (not smuggled through Params) so the actuator can stamp it onto
	// the durable queue entry, which is what the store matches when the
	// incident leaves the step and its actions no agent holds are withdrawn. Empty for actions
	// not bound to an incident.
	IncidentID string            `json:"incident_id,omitempty"`
	Type       ActionType        `json:"type"`
	Params     map[string]string `json:"params,omitempty"`
	Timeout    time.Duration     `json:"timeout,omitempty"`
}

// QueuedAction is an Action dispatched to a node through the durable work
// queue: the controller enqueues, the node's agent polls it over the
// authenticated channel, executes, and posts the result back.
type QueuedAction struct {
	Node       string        `json:"node"`
	IncidentID string        `json:"incident_id,omitempty"`
	Action     Action        `json:"action"`
	Done       bool          `json:"done"`
	Result     *ActionResult `json:"result,omitempty"`
	// LeaseToken and LeaseExpiresAt are populated only by a claimed action.
	// The token is opaque and must accompany the action result; it prevents a
	// stale agent from completing work after the lease was reclaimed.
	LeaseToken     string    `json:"lease_token,omitempty"`
	LeaseExpiresAt time.Time `json:"lease_expires_at,omitempty"`
	// Attempts counts issued leases: crash/failover replays attach to the
	// same action and surface here instead of dispatching twice silently.
	Attempts int `json:"attempts,omitempty"`
	// ExecutorBootID is the node boot that claimed the action; a result from
	// a different boot is rejected as completion evidence.
	ExecutorBootID string `json:"executor_boot_id,omitempty"`
	// Cancelled marks undelivered work tombstoned by the controller.
	Cancelled bool `json:"cancelled,omitempty"`
	// Dead marks work that exhausted its attempt budget. It is a TERMINAL
	// state like the other two, and it is the one that keeps being forgotten:
	// a row in it can never be claimed again, so code that tests only Done and
	// Cancelled reads it as "still in flight" and waits for something that will
	// never happen.
	Dead bool `json:"dead,omitempty"`
}

// Terminal reports whether this action can never make further progress.
//
// It exists because the answer was being spelled out inline, differently, at
// every new site that needed it — and eight review rounds running found the
// same defect wearing a different hat: the store's prune query knew three
// terminal states, the discard knew two, the janitor's re-dispatch probe knew
// two different ones. Each omission wedged a node's GPU monitoring for the
// retention window while consuming a shared budget on every tick.
//
// So there is one predicate, and asking it is the only supported way to know.
func (q QueuedAction) Terminal() bool { return q.Done || q.Dead || q.Cancelled }

// ActionResult is the outcome of executing an Action.
type ActionResult struct {
	ActionID string `json:"action_id"`
	OK       bool   `json:"ok"`
	Output   string `json:"output,omitempty"`
	Error    string `json:"error,omitempty"`
	// Refusal is a machine-readable reason the action declined to act, as
	// distinct from failing to act. Empty means the failure was not a
	// recognised refusal — including on an older agent that predates it,
	// which is why every consumer must treat an empty value as "no evidence
	// of a refusal" rather than guessing from Error's prose. A code may only
	// move a decision toward stopping; without one, a decision is what it was
	// before the field existed. See idleGuardStopped and
	// diagnosticNeverStarted.
	//
	// `json:"-"` is deliberate: this travels in AgentActionRefusalHeader, not
	// in the strict-decoded result body. The agent's action journal keeps it
	// beside the result, so a result posted again after an agent restart
	// still carries it.
	Refusal string `json:"-"`
	// Diag is what the agent read from a run_diag result, in the canonical
	// form of AgentDiagResultHeader, which says why when it could not read
	// the result; empty on an older agent. Like Refusal it is `json:"-"`: it travels in the
	// header, and the store and the agent's journal keep it beside the
	// result. It never decides an action's state, which is OK alone.
	Diag       string    `json:"-"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
}

// Refusal codes carried in ActionResult.Refusal. They are wire values: renaming
// one silently changes what a controller counts as protection.
const (
	// RefusalNotIdle: an idle guard found live processes still holding the
	// device. The guard did its job — this is the protection working, and it
	// is NOT the same event as an idle probe that could not run at all.
	RefusalNotIdle = "not_idle"
	// RefusalNoDCGMClient: run_diag found no DCGM client to run, so no
	// diagnostic started. It says nothing about the GPU.
	RefusalNoDCGMClient = "no_dcgm_client"
	// RefusalNotStarted: the agent declined the action before its side
	// effect: a precondition failed (the node is not armed, the GPU moved or
	// is held, the lease or deadline ran out), so the device is as it was.
	// A failure of the side effect itself never carries it.
	RefusalNotStarted = "not_started"
	// RefusalNoBundleScript: collect_bundle found no nvidia-bug-report.sh to
	// run, so nothing ran and no bundle exists. A script that is found and
	// fails never carries it.
	RefusalNoBundleScript = "no_bundle_script"
)

// NoDCGMClientMessage is what the agent and a health check say when run_diag
// refuses with RefusalNoDCGMClient. KubeNeuron ships no DCGM client: the
// client is the node's, named by spec.agent.hostTooling.dcgmiPath.
const NoDCGMClientMessage = "the DCGM diagnostic did not start: the agent has no DCGM client; " +
	"check that DCGM is installed on the node with its dcgmi client directly in binDir, " +
	"then name that client in spec.agent.hostTooling.dcgmiPath"

// NoBundleScriptMessage is what the agent and the audit say when
// collect_bundle refuses with RefusalNoBundleScript.
const NoBundleScriptMessage = "the diagnostic bundle was not collected: the agent found no nvidia-bug-report.sh to run. " +
	"The script is installed with NVIDIA's driver on the host; a node with another vendor's accelerator has none. " +
	"On an NVIDIA node, check that the script is in the directory named by spec.agent.hostTooling.binDir"

// KnownRefusal reports whether code is a refusal this build understands. A
// code from a newer agent must read as "no refusal", not as an unknown one:
// every consumer treats a known code as a positive claim.
func KnownRefusal(code string) bool {
	switch code {
	case RefusalNotIdle, RefusalNoDCGMClient, RefusalNotStarted, RefusalNoBundleScript:
		return true
	}
	return false
}

// GPUInfo describes a single GPU on a node.
type GPUInfo struct {
	Index int    `json:"index"`
	UUID  string `json:"uuid"`
	Model string `json:"model,omitempty"`
}

// RegisteredGPUIndex is the index that gpus give the GPU with uuid, compared
// trimmed, and the number of entries in gpus with that UUID. Only a count of 1
// names one index: 0 is a GPU the list does not have, and more is a UUID
// reported twice, which the shipped agent does not send but an older or
// another client can.
func RegisteredGPUIndex(gpus []GPUInfo, uuid string) (index, count int) {
	for _, gpu := range gpus {
		if strings.TrimSpace(gpu.UUID) != uuid {
			continue
		}
		if count == 0 {
			index = gpu.Index
		}
		count++
	}
	return index, count
}

// GPUVendor is the vendor that every one of gpus names by its model or UUID:
// NVIDIA for a model that starts "NVIDIA" or a GPU-… or MIG-… UUID, AMD for
// a model that starts "AMD". Empty for no GPUs, for a GPU that names
// neither, and for GPUs of both.
func GPUVendor(gpus []GPUInfo) AcceleratorVendor {
	var vendor AcceleratorVendor
	for _, g := range gpus {
		var v AcceleratorVendor
		model := strings.ToUpper(g.Model)
		switch {
		case strings.HasPrefix(model, "NVIDIA"), strings.HasPrefix(g.UUID, "GPU-"), strings.HasPrefix(g.UUID, "MIG-"):
			v = AcceleratorVendorNVIDIA
		case strings.HasPrefix(model, "AMD"):
			v = AcceleratorVendorAMD
		default:
			return ""
		}
		if vendor != "" && v != vendor {
			return ""
		}
		vendor = v
	}
	return vendor
}

// Node is an inventory entry: everything the controller knows about a node.
type Node struct {
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	Name      string     `json:"name"`
	// UID is the immutable platform node identity. Kubernetes reports and
	// acceleration gates bind to it so a deleted/recreated node with the same
	// name cannot inherit old runtime evidence.
	UID      string            `json:"uid,omitempty"`
	Platform string            `json:"platform"` // "kubernetes" | "baremetal" | ...
	Labels   map[string]string `json:"labels,omitempty"`
	// SSHAddr and BMCAddr are actuation fallbacks for bare-metal nodes when
	// the agent is unreachable. Empty on Kubernetes nodes.
	SSHAddr string    `json:"ssh_addr,omitempty"`
	BMCAddr string    `json:"bmc_addr,omitempty"`
	GPUs    []GPUInfo `json:"gpus,omitempty"`
	BootID  string    `json:"boot_id,omitempty"` // guards reboot idempotency
	Paused  bool      `json:"paused,omitempty"`  // maintenance: no auto-actions
	// AgentLastSeen is the last heartbeat/registration from kubeneuron-agent.
	AgentLastSeen time.Time `json:"agent_last_seen,omitempty"`
	// AgentArming is the tri-state destructive-arming fact the node's agent
	// reported at its last registration. Empty means unknown: an agent too
	// old to report it, or one talking to this controller through the v1
	// registration protocol.
	AgentArming AgentArming `json:"agent_arming,omitempty"`
	// InventorySource is where the row comes from: InventoryAgent once
	// kubeneuron-agent registered, InventoryKubernetes for a node read from
	// its Kubernetes Node object because no agent registered. Empty is a row
	// from before the field, or one a pause config created.
	InventorySource string `json:"inventory_source,omitempty"`
	// Devices are the whole accelerator devices the Kubernetes Node
	// advertises, recorded for a node without an agent. Where the agent runs,
	// its GPUs are the source of truth and Devices is empty.
	Devices []DeviceCount `json:"devices,omitempty"`
}

// Inventory sources of a node row.
const (
	InventoryAgent      = "agent"
	InventoryKubernetes = "kubernetes"
)

// DeviceCount is one accelerator resource a Kubernetes Node advertises.
type DeviceCount struct {
	// Resource is the extended resource name, e.g. google.com/tpu.
	Resource    string `json:"resource"`
	Capacity    int64  `json:"capacity"`
	Allocatable int64  `json:"allocatable"`
	// Unit is what one count of Resource is: a GPU, a TPU chip, or an AWS
	// accelerator device. Counts of different units are never summed.
	Unit DeviceUnit `json:"unit"`
}

// DeviceUnit names what one count of an accelerator resource is.
type DeviceUnit string

const (
	DeviceUnitGPU     DeviceUnit = "gpu"
	DeviceUnitTPUChip DeviceUnit = "tpu-chip"
	// DeviceUnitAWSDevice is one device of aws.amazon.com/neuron.
	DeviceUnitAWSDevice DeviceUnit = "aws-device"
)

// AgentArming is the destructive-arming state a node's agent declares at
// registration. Empty is UNKNOWN and must never be treated as a declared
// value in either direction.
type AgentArming string

const (
	AgentArmingUnknown AgentArming = ""
	AgentArmingArmed   AgentArming = "armed"
	AgentArmingUnarmed AgentArming = "unarmed"
)

// AgentRegistration is the inventory data an agent is allowed to own. Fields
// such as platform, labels, actuation addresses, and pause state are managed by
// the controller and must not be writable through the registration endpoint.
type AgentRegistration struct {
	Name   string    `json:"name"`
	GPUs   []GPUInfo `json:"gpus,omitempty"`
	BootID string    `json:"boot_id,omitempty"`
	// DestructiveArmed reports whether this agent process was started with
	// --enable-destructive-actions. Pointer, not bool: it is omitted entirely
	// on the v1 wire (old controllers reject unknown fields with strict JSON
	// decoding), and absent means unknown — an old agent, or a new agent
	// talking to an old controller. The v2 registration protocol REQUIRES it.
	DestructiveArmed *bool `json:"destructive_armed,omitempty"`
	// NodeUID is installed only by the authenticated HTTP handler. It is
	// intentionally excluded from JSON so an agent cannot self-assert an
	// immutable platform identity in a registration body.
	NodeUID string `json:"-"`
}

// AgentEvent is what kubeneuron-agent pushes to the controller on the fast
// path (POST /api/v1/events).
type AgentEvent struct {
	// EventID is assigned once when the agent captures the event. Spool
	// replay is at-least-once; the controller deduplicates on this ID so a
	// resend after a lost acknowledgment cannot double-count a signal.
	EventID  string `json:"event_id,omitempty"`
	Node     string `json:"node"`
	GPUIndex int    `json:"gpu_index"`
	GPUUUID  string `json:"gpu_uuid,omitempty"`
	// PCIAddr is the GPU's PCI address when the source knows it (the kmsg XID
	// line always carries it, even when the device has fallen off the bus and
	// cannot be resolved to an index/UUID). It disambiguates two distinct GPUs
	// that fail with the same XID on one node while both are unattributed.
	PCIAddr string `json:"pci_addr,omitempty"`
	// XID is the NVIDIA-native fault encoding. It stays authoritative for the
	// two paths that carry a GENUINE XID: the kmsg NVRM line and DCGM's real
	// last-XID field (DCGM_FI_DEV_XID_ERRORS). It is NOT a universal fault
	// identity: a non-NVIDIA source, or an NVIDIA source that observes a fault
	// without a real XID, uses Fault instead and leaves XID zero.
	XID int `json:"xid"`
	// Fault is the optional, vendor-neutral fault descriptor. It is the honest
	// landing place for a fault that is not an XID — a future AMD/Intel source,
	// or the nvidia-smi ECC/row-remap counter fallback, which observes a real
	// NVIDIA fault it must not pretend is an XID. The field is additive and
	// optional so the wire stays backward-tolerant. Exactly one identity may
	// be set per event: classification is Fault-first (a set Fault is
	// authoritative and the XID is not consulted), and the controller rejects
	// an event carrying both a nonzero XID and a Fault at ingest.
	Fault     *FaultSignal `json:"fault,omitempty"`
	Raw       string       `json:"raw,omitempty"` // original kmsg line
	Timestamp time.Time    `json:"timestamp"`
}

// FaultSignal is a vendor-neutral fault descriptor carried on an AgentEvent
// beside the NVIDIA-specific XID. It keeps XID as the NVIDIA-native encoding
// rather than the universal one: a source that has a genuine XID sets XID; a
// source that does not (a non-NVIDIA accelerator, or the nvidia-smi ECC/remap
// fallback) describes the fault here. The detector maps (Vendor, Code) to a
// ProblemClass alongside the XID catalog, so a migrated NVIDIA fault classifies
// to exactly the class its former synthesized XID produced.
type FaultSignal struct {
	// Vendor is the accelerator vendor: "nvidia", "amd", "intel", ...
	Vendor string `json:"vendor"`
	// Source is the detection source that observed the fault: "kmsg", "dcgm",
	// "nvidia-smi", ... It is provenance, not classification input.
	Source string `json:"source"`
	// Code is a vendor-native fault code string, e.g. "ecc-dbe" or
	// "row-remap-failure". It is deliberately not an XID: XID stays the
	// NVIDIA-specific encoding on its own field.
	Code string `json:"code"`
	// Attributes carries optional source-specific detail (observed counters,
	// etc.). It never carries classification authority.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// AcceleratorVendor identifies the runtime that owns the reported
// accelerators. The protocol is open: any well-formed vendor id is accepted,
// so a new accelerator adapter can report without a protocol change. Being
// reportable never makes a vendor executable: physical reset still requires a
// runtime preflight that only the NVIDIA path provides, and the controller
// grants nothing to a vendor on the strength of its name.
type AcceleratorVendor string

const (
	AcceleratorVendorNVIDIA AcceleratorVendor = "nvidia"
	AcceleratorVendorAMD    AcceleratorVendor = "amd"
	AcceleratorVendorIntel  AcceleratorVendor = "intel"
	AcceleratorVendorGoogle AcceleratorVendor = "google"
	// AcceleratorVendorAWS is the vendor of AWS Neuron devices (AWS
	// Trainium and AWS Inferentia).
	AcceleratorVendorAWS AcceleratorVendor = "aws"
)

// MaxAcceleratorVendorLength bounds a vendor id. Vendor reaches metric
// labels, log fields, and the audit trail, so it is short and plain.
const MaxAcceleratorVendorLength = 32

// AcceleratorVendorPattern is the vendor id format, for CRD and API schemas.
// It matches what Valid accepts.
const AcceleratorVendorPattern = `^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`

// Valid reports whether v is a well-formed vendor id: 1 to
// MaxAcceleratorVendorLength lowercase ASCII letters, digits, and hyphens,
// starting and ending with a letter or digit. It is the same rule as
// accelerator.Vendor.Valid in the adapter contract.
func (v AcceleratorVendor) Valid() bool {
	if len(v) == 0 || len(v) > MaxAcceleratorVendorLength {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i != 0 && i != len(v)-1:
		default:
			return false
		}
	}
	return true
}

// AcceleratorDeviceFamily is the broad device architecture. A physical or
// partitioned GPU and a TPU use the same report envelope, but their topology
// is never inferred from an ordinal.
type AcceleratorDeviceFamily string

const (
	AcceleratorFamilyGPU AcceleratorDeviceFamily = "gpu"
	AcceleratorFamilyTPU AcceleratorDeviceFamily = "tpu"
	// AcceleratorFamilyNeuron is an AWS Neuron device (Trainium or
	// Inferentia), named by its index in the driver's tree.
	AcceleratorFamilyNeuron AcceleratorDeviceFamily = "neuron"
)

func (f AcceleratorDeviceFamily) valid() bool {
	return f == AcceleratorFamilyGPU || f == AcceleratorFamilyTPU || f == AcceleratorFamilyNeuron
}

// AcceleratorDeviceKind distinguishes an independently recoverable physical
// device from a logical partition. A partition must not inherit its parent's
// remediation capabilities.
type AcceleratorDeviceKind string

const (
	AcceleratorDevicePhysical  AcceleratorDeviceKind = "physical"
	AcceleratorDevicePartition AcceleratorDeviceKind = "partition"
)

func (k AcceleratorDeviceKind) valid() bool {
	return k == AcceleratorDevicePhysical || k == AcceleratorDevicePartition
}

// AgentAcceleratorDevice is one stable device identity from an agent-owned
// vendor runtime. ID is a UUID or provider identity, never a transient
// ordinal. A partition references a physical device in the same report.
type AgentAcceleratorDevice struct {
	ID               string                  `json:"id"`
	Kind             AcceleratorDeviceKind   `json:"kind"`
	Family           AcceleratorDeviceFamily `json:"family"`
	Model            string                  `json:"model,omitempty"`
	ParentID         string                  `json:"parent_id,omitempty"`
	PartitionProfile string                  `json:"partition_profile,omitempty"`
	Attributes       map[string]string       `json:"attributes,omitempty"`
	// DriverHealthyAt records a healthy node driver probe in the same
	// observation that enumerated this physical GPU.
	DriverHealthyAt *time.Time `json:"driver_healthy_at,omitempty"`
}

// Attributes of an NVIDIA GPU in an accelerator report. They are attributes,
// not fields, because a controller decodes a report strictly: a field it does
// not know would refuse the report of a later agent, and an attribute it does
// not read it keeps and ignores.
const (
	// DeviceAttributeNVIDIAGPUIndex is the GPU's index as nvidia-smi gives it.
	DeviceAttributeNVIDIAGPUIndex = "nvidia.com/gpu-index"
	// DeviceAttributeNVIDIAPersistenceMode is the GPU's persistence mode as
	// DCGM gave it to the agent with the report: PersistenceModeEnabled or
	// PersistenceModeDisabled. It is absent where the agent could not read
	// it from DCGM, and from an agent of an earlier version.
	DeviceAttributeNVIDIAPersistenceMode = "nvidia.com/persistence-mode"
	PersistenceModeEnabled               = "enabled"
	PersistenceModeDisabled              = "disabled"
)

// AcceleratorTopologySafety is the agent's explicit statement about whether
// it completely understands partitioning. Unknown and partitioned topologies
// are safe observations, but they are not permission to reset a physical
// device. Only verified-unpartitioned can support that declaration.
type AcceleratorTopologySafety string

const (
	AcceleratorTopologyUnknown               AcceleratorTopologySafety = "unknown"
	AcceleratorTopologyVerifiedUnpartitioned AcceleratorTopologySafety = "verified-unpartitioned"
	AcceleratorTopologyPartitioned           AcceleratorTopologySafety = "partitioned"
	AcceleratorTopologyUnsafe                AcceleratorTopologySafety = "unsafe"
)

func (s AcceleratorTopologySafety) valid() bool {
	switch s {
	case AcceleratorTopologyUnknown, AcceleratorTopologyVerifiedUnpartitioned,
		AcceleratorTopologyPartitioned, AcceleratorTopologyUnsafe:
		return true
	default:
		return false
	}
}

// AcceleratorAction is a vendor-neutral semantic action. It is a capability
// declaration only: it never authorizes execution and does not bypass the
// controller's Enabled-mode gates.
type AcceleratorAction string

const (
	AcceleratorActionEvacuateWorkloads  AcceleratorAction = "evacuate-workloads"
	AcceleratorActionQuarantineNode     AcceleratorAction = "quarantine-node"
	AcceleratorActionResetDevice        AcceleratorAction = "reset-device"
	AcceleratorActionRestartRuntime     AcceleratorAction = "restart-runtime"
	AcceleratorActionRebootNode         AcceleratorAction = "reboot-node"
	AcceleratorActionCollectDiagnostics AcceleratorAction = "collect-diagnostics"
	AcceleratorActionVerifyHealth       AcceleratorAction = "verify-health"
	AcceleratorActionReplaceNode        AcceleratorAction = "replace-node"
)

func (a AcceleratorAction) valid() bool {
	switch a {
	case AcceleratorActionEvacuateWorkloads, AcceleratorActionQuarantineNode,
		AcceleratorActionResetDevice, AcceleratorActionRestartRuntime,
		AcceleratorActionRebootNode, AcceleratorActionCollectDiagnostics,
		AcceleratorActionVerifyHealth, AcceleratorActionReplaceNode:
		return true
	default:
		return false
	}
}

// AcceleratorTargetScope is the target scope for a semantic capability.
type AcceleratorTargetScope string

const (
	AcceleratorScopeNode           AcceleratorTargetScope = "node"
	AcceleratorScopePhysicalDevice AcceleratorTargetScope = "physical-device"
	AcceleratorScopePartition      AcceleratorTargetScope = "partition"
)

func (s AcceleratorTargetScope) valid() bool {
	return s == AcceleratorScopeNode || s == AcceleratorScopePhysicalDevice || s == AcceleratorScopePartition
}

// AgentAcceleratorCapability declares the target scopes for one semantic
// action that the local runtime has preflighted. The server validates it but
// merely persists it as observation in this protocol version.
type AgentAcceleratorCapability struct {
	Action AcceleratorAction        `json:"action"`
	Scopes []AcceleratorTargetScope `json:"scopes"`
}

// AcceleratorReadiness is the preflight result for the reported runtime. A
// missing or unknown value is invalid rather than implicitly ready.
type AcceleratorReadiness string

const (
	AcceleratorReadinessReady    AcceleratorReadiness = "ready"
	AcceleratorReadinessDegraded AcceleratorReadiness = "degraded"
	AcceleratorReadinessNotReady AcceleratorReadiness = "not-ready"
	// AcceleratorReadinessObserved is a report that observes the devices
	// and attests no runtime: nothing is wrong, and nothing is checked
	// beyond the devices being present.
	AcceleratorReadinessObserved AcceleratorReadiness = "observed"
)

func (r AcceleratorReadiness) valid() bool {
	return r == AcceleratorReadinessReady || r == AcceleratorReadinessDegraded || r == AcceleratorReadinessNotReady ||
		r == AcceleratorReadinessObserved
}

// Readiness reasons an NVIDIA agent gives when DCGM did not answer it. A
// reason that names DCGM otherwise, as a version or GPU count that does not
// match, means DCGM answered.
const (
	ReasonDCGMNotAvailable           = "DCGM is not available to the agent; device health is not checked"
	ReasonDCGMAttestationUnavailable = "DCGM runtime attestation unavailable"
	ReasonPrefixDCGMVersionProbe     = "DCGM runtime version probe failed: "
	ReasonPrefixDCGMDiscoveryProbe   = "DCGM discovery probe failed: "
)

// The readiness reasons an NVIDIA agent gives when a DCGM probe failed. The
// cause is the probe's own output, which the agent logs and does not report.
const (
	ReasonDCGMVersionProbeFailed        = ReasonPrefixDCGMVersionProbe + reasonCauseInAgentLog
	ReasonDCGMDiscoveryProbeFailed      = ReasonPrefixDCGMDiscoveryProbe + reasonCauseInAgentLog
	ReasonDCGMVersionClientNotStarted   = ReasonPrefixDCGMVersionProbe + clientNotStarted
	ReasonDCGMDiscoveryClientNotStarted = ReasonPrefixDCGMDiscoveryProbe + clientNotStarted
	clientNotStarted                    = "the DCGM client did not start; check the agent log for the probe error"
)

// reasonCauseInAgentLog ends a readiness reason whose cause an adapter, a
// device or a probe wrote: the agent logs that text and reports this.
const reasonCauseInAgentLog = "the agent log has the cause"

// AdapterReason says that a step of a vendor adapter's report failed, as
// "nvidia inventory failed", with the cause left to the agent log.
func AdapterReason(step string) string {
	return step + "; " + reasonCauseInAgentLog
}

// adapterReasonWithCause matches a reason an agent older than v1.0.0 wrote
// with an adapter's error text after the step that failed.
var adapterReasonWithCause = regexp.MustCompile(`^((?:nvidia|amd|intel|google|aws) ` +
	`(?:accelerator adapter is unavailable|inventory failed|inventory is invalid|capabilities unavailable|capabilities are invalid|` +
	`device \S+ has no valid target|health check of \S+ failed)): `)

// preflightReasonWithCause matches a reason an NVIDIA agent older than
// v1.0.0 wrote with a preflight probe's error, which can quote nvidia-smi's
// output, after the probe that failed.
var preflightReasonWithCause = regexp.MustCompile(`^((?:partition topology|driver version|inventory|capability|node health) probe failed): `)

// NormalizeReadinessReasons rewrites, in place, the readiness reasons that
// carry the text of a failed probe or adapter call, as older agents wrote
// them, into the reasons current agents write. The prefixes the controller
// classifies reasons by are kept.
func NormalizeReadinessReasons(reasons []string) {
	for i, reason := range reasons {
		switch {
		case DCGMClientNotStarted(reason):
			continue
		case strings.HasPrefix(reason, ReasonPrefixDCGMVersionProbe):
			reasons[i] = ReasonDCGMVersionProbeFailed
		case strings.HasPrefix(reason, ReasonPrefixDCGMDiscoveryProbe):
			reasons[i] = ReasonDCGMDiscoveryProbeFailed
		default:
			if m := adapterReasonWithCause.FindStringSubmatch(reason); m != nil {
				reasons[i] = AdapterReason(m[1])
			} else if m := preflightReasonWithCause.FindStringSubmatch(reason); m != nil {
				reasons[i] = AdapterReason(m[1])
			}
		}
	}
}

// ReasonRuntimeNotAttested is the reason an NVIDIA agent adds, beside the one
// that says why, when its preflight found the GPUs resettable and DCGM did not
// attest the runtime.
const ReasonRuntimeNotAttested = "NVIDIA runtime is not attested by matching local DCGM version and discovery probes"

// DCGMClientNotStarted recognizes only fixed reasons, never probe output.
func DCGMClientNotStarted(reason string) bool {
	return reason == ReasonDCGMVersionClientNotStarted || reason == ReasonDCGMDiscoveryClientNotStarted
}

// DCGMNotAvailable includes a client the agent could not start.
func DCGMNotAvailable(reason string) bool {
	return reason == ReasonDCGMNotAvailable || reason == ReasonDCGMAttestationUnavailable || dcgmProbeFailed(reason)
}

// NoDCGMClient reports whether readiness reasons say that the agent has no
// DCGM client: DCGM is not available to it, which is no dcgmi in its
// container, and no DCGM probe ran and failed. A probe can fail even with a
// client present. An agent older than v1.0.0-rc.2 says a
// probe failed in both cases, so it never reads as having no client.
func NoDCGMClient(reasons []string) bool {
	missing := false
	for _, reason := range reasons {
		switch {
		case reason == ReasonDCGMNotAvailable:
			missing = true
		case dcgmProbeFailed(reason):
			return false
		}
	}
	return missing
}

func dcgmProbeFailed(reason string) bool {
	return strings.HasPrefix(reason, ReasonPrefixDCGMVersionProbe) || strings.HasPrefix(reason, ReasonPrefixDCGMDiscoveryProbe)
}

// ReasonPrefixResetUnavailable begins every readiness reason an NVIDIA agent
// gives when its preflight withheld only the GPU reset: the kernel offers no
// PCI reset for the device, or the partition topology is not explicitly unpartitioned. The controller reads it
// to let a diagnostic run on such a node. A reason worded otherwise is not
// this reason, and a diagnostic is refused for it.
const ReasonPrefixResetUnavailable = "physical-device reset unavailable: "

// ResetUnavailable reports whether a readiness reason says only that the GPU
// cannot be reset.
func ResetUnavailable(reason string) bool {
	return strings.HasPrefix(reason, ReasonPrefixResetUnavailable)
}

// ResetUnsupported reports whether a readiness reason is an NVIDIA agent's
// answer that the node offers no reset for one of its GPUs, as in
// "physical-device reset unavailable: GPU 0 cannot be reset: the kernel
// exposes no PCI reset for device 0000:00:1e.0; …": its PCI reset probe
// answered, and the answer was no. A probe that could not answer, a partition
// topology, and a capability the adapter did not declare are not this answer.
func ResetUnsupported(reason string) bool {
	rest, ok := strings.CutPrefix(reason, ReasonPrefixResetUnavailable+"GPU ")
	if !ok {
		return false
	}
	index, detail, ok := strings.Cut(rest, " cannot be reset: ")
	if !ok || index == "" || strings.TrimSpace(detail) == "" {
		return false
	}
	for _, digit := range index {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// AgentAcceleratorReport is the vendor-neutral, agent-owned runtime report
// for one vendor on one node. It intentionally carries no execution request.
// All topology and capability data is declarative and is later subject to
// controller policy, configured execution mode, and verification gates.
type AgentAcceleratorReport struct {
	Node string `json:"node"`
	// NodeUID is server-stamped from the Pod-bound agent identity. Agents send
	// no value; persistence and controller gates use it to reject evidence from
	// a prior Kubernetes Node object that reused the same name.
	NodeUID string `json:"node_uid,omitempty"`
	// BootID is agent-reported, not server-attested. Empty legacy reports cannot prove cloud recovery.
	BootID           string                       `json:"boot_id,omitempty"`
	Vendor           AcceleratorVendor            `json:"vendor"`
	ObservedAt       time.Time                    `json:"observed_at"`
	Devices          []AgentAcceleratorDevice     `json:"devices"`
	DriverVersion    string                       `json:"driver_version,omitempty"`
	RuntimeVersion   string                       `json:"runtime_version,omitempty"`
	TopologySafety   AcceleratorTopologySafety    `json:"topology_safety"`
	Capabilities     []AgentAcceleratorCapability `json:"capabilities"`
	Readiness        AcceleratorReadiness         `json:"readiness"`
	ReadinessReasons []string                     `json:"readiness_reasons,omitempty"`
	ProfileDigest    string                       `json:"profile_digest,omitempty"`
	// ProfileUID and ProfileGeneration identify the exact Kubernetes
	// AcceleratorRuntimeProfile acknowledged by this observation. They are
	// empty only for unmanaged, observation-only reports; a controller profile
	// gate requires both fields to match its current profile.
	ProfileUID        string `json:"profile_uid,omitempty"`
	ProfileGeneration int64  `json:"profile_generation,omitempty"`
	// DeviceHolders are the processes currently holding a GPU device node.
	//
	// They are reported continuously, not only when a reset is attempted, so
	// the controller can refuse a reset playbook before it cordons and drains a
	// node whose device something will never release. An empty slice means
	// nothing holds a device; a nil slice means the agent did not look, and the
	// two must not be confused by a gate.
	//
	// Deliberately WITHOUT omitempty, unlike every other optional field here.
	// omitempty elides a zero-length slice whether or not it is nil, so the
	// wire could not carry the distinction at all: every report from a healthy
	// node whose agent looked and found the device clear arrived as "did not
	// look". The store goes to real trouble to preserve the difference, with
	// round-trip tests on both engines, and none of it could ever observe the
	// empty case. Harmless today — the one gate that reads this treats nil and
	// empty alike — and silently wrong in the permissive direction for the
	// next reader who asks whether the agent actually looked.
	DeviceHolders []AgentDeviceHolder `json:"device_holders"`
}

// AgentDeviceHolder is a process holding an accelerator device node. It is not
// the same thing as a compute application: on a stock GPU Operator node the
// vendor's own monitoring holds the device without ever running a CUDA context,
// and a reset fails for as long as it does.
type AgentDeviceHolder struct {
	PID     int    `json:"pid"`
	Command string `json:"command"`
	Device  string `json:"device"`
}

// AgentAcceleratorObservationProfile is the deliberately narrow controller
// response used to bind an agent observation to its selected runtime profile.
// It contains no action policy or execution setting: the controller remains
// the sole authority that resolves and evaluates those later.
type AgentAcceleratorObservationProfile struct {
	Vendor            AcceleratorVendor `json:"vendor"`
	ProfileDigest     string            `json:"profile_digest"`
	ProfileUID        string            `json:"profile_uid"`
	ProfileGeneration int64             `json:"profile_generation"`
	RuntimeVersion    string            `json:"runtime_version"`
}

// Validate rejects incomplete profile binding responses. The controller has
// already validated the full runtime profile; this wire validation prevents a
// malformed response from being silently copied into an agent report.
func (p AgentAcceleratorObservationProfile) Validate() error {
	if !p.Vendor.Valid() {
		return fmt.Errorf("accelerator observation profile: unsupported vendor %q", p.Vendor)
	}
	if !validSHA256ProfileDigest(p.ProfileDigest) {
		return fmt.Errorf("accelerator observation profile: profile digest must be a lowercase sha256 digest")
	}
	if strings.TrimSpace(p.ProfileUID) == "" || strings.TrimSpace(p.ProfileUID) != p.ProfileUID {
		return fmt.Errorf("accelerator observation profile: profile UID is required")
	}
	if p.ProfileGeneration <= 0 {
		return fmt.Errorf("accelerator observation profile: profile generation must be positive")
	}
	if strings.TrimSpace(p.RuntimeVersion) == "" || strings.TrimSpace(p.RuntimeVersion) != p.RuntimeVersion {
		return fmt.Errorf("accelerator observation profile: runtime version is required")
	}
	return nil
}

func validSHA256ProfileDigest(value string) bool {
	const prefix = "sha256:"
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+64 {
		return false
	}
	for _, char := range value[len(prefix):] {
		if (char < 'a' || char > 'f') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

// Validate checks report identity, topology, capability, and readiness
// invariants. It intentionally rejects ambiguous input rather than guessing
// that a declaration is safe. Empty device and capability lists are valid
// observations, because a not-ready runtime may be unable to enumerate them.
func (r AgentAcceleratorReport) Validate() error {
	if strings.TrimSpace(r.Node) == "" {
		return fmt.Errorf("accelerator report: node is required")
	}
	if strings.TrimSpace(r.Node) != r.Node {
		return fmt.Errorf("accelerator report: node must not have leading or trailing whitespace")
	}
	if r.BootID != "" && (strings.TrimSpace(r.BootID) != r.BootID || len(r.BootID) > 128) {
		return fmt.Errorf("boot_id must be a trimmed identity of at most 128 bytes")
	}
	if r.NodeUID != "" && (strings.TrimSpace(r.NodeUID) == "" || strings.TrimSpace(r.NodeUID) != r.NodeUID) {
		return fmt.Errorf("accelerator report: node UID must not have leading or trailing whitespace")
	}
	if !r.Vendor.Valid() {
		return fmt.Errorf("accelerator report: unsupported vendor %q", r.Vendor)
	}
	if r.ObservedAt.IsZero() {
		return fmt.Errorf("accelerator report: observed_at is required")
	}
	if r.ProfileUID != "" || r.ProfileGeneration != 0 {
		if strings.TrimSpace(r.ProfileUID) == "" || strings.TrimSpace(r.ProfileUID) != r.ProfileUID {
			return fmt.Errorf("accelerator report: profile UID is required when profile generation is set")
		}
		if r.ProfileGeneration <= 0 {
			return fmt.Errorf("accelerator report: profile generation must be positive when profile UID is set")
		}
	}
	if !r.TopologySafety.valid() {
		return fmt.Errorf("accelerator report: invalid topology safety %q", r.TopologySafety)
	}
	if !r.Readiness.valid() {
		return fmt.Errorf("accelerator report: invalid readiness %q", r.Readiness)
	}
	if r.Readiness == AcceleratorReadinessReady {
		if len(r.ReadinessReasons) != 0 {
			return fmt.Errorf("accelerator report: ready report cannot include readiness reasons")
		}
		if strings.TrimSpace(r.DriverVersion) == "" || strings.TrimSpace(r.RuntimeVersion) == "" {
			return fmt.Errorf("accelerator report: ready report requires driver and runtime versions")
		}
	} else if len(r.ReadinessReasons) == 0 {
		return fmt.Errorf("accelerator report: non-ready report requires readiness reasons")
	}
	for _, reason := range r.ReadinessReasons {
		if strings.TrimSpace(reason) == "" {
			return fmt.Errorf("accelerator report: readiness reasons must not be empty")
		}
	}

	devices := make(map[string]AgentAcceleratorDevice, len(r.Devices))
	for _, device := range r.Devices {
		if strings.TrimSpace(device.ID) == "" {
			return fmt.Errorf("accelerator report: device ID is required")
		}
		if _, duplicate := devices[device.ID]; duplicate {
			return fmt.Errorf("accelerator report: duplicate device ID %q", device.ID)
		}
		if !device.Kind.valid() {
			return fmt.Errorf("accelerator report: device %q has invalid kind %q", device.ID, device.Kind)
		}
		if !device.Family.valid() {
			return fmt.Errorf("accelerator report: device %q has invalid family %q", device.ID, device.Family)
		}
		if device.Kind == AcceleratorDevicePhysical && device.ParentID != "" {
			return fmt.Errorf("accelerator report: physical device %q cannot have a parent", device.ID)
		}
		if device.Kind == AcceleratorDevicePartition && strings.TrimSpace(device.ParentID) == "" {
			return fmt.Errorf("accelerator report: partition %q requires a physical parent", device.ID)
		}
		devices[device.ID] = device
	}
	for _, device := range r.Devices {
		if device.Kind != AcceleratorDevicePartition {
			continue
		}
		parent, found := devices[device.ParentID]
		if !found || parent.Kind != AcceleratorDevicePhysical || parent.Family != device.Family {
			return fmt.Errorf("accelerator report: partition %q has an invalid physical parent %q", device.ID, device.ParentID)
		}
	}
	if r.TopologySafety == AcceleratorTopologyVerifiedUnpartitioned {
		for _, device := range r.Devices {
			if device.Kind == AcceleratorDevicePartition {
				return fmt.Errorf("accelerator report: verified-unpartitioned topology contains partition %q", device.ID)
			}
		}
	}

	seenCapabilities := make(map[AcceleratorAction]map[AcceleratorTargetScope]struct{})
	for _, capability := range r.Capabilities {
		if !capability.Action.valid() {
			return fmt.Errorf("accelerator report: invalid capability action %q", capability.Action)
		}
		if len(capability.Scopes) == 0 {
			return fmt.Errorf("accelerator report: capability %q has no scopes", capability.Action)
		}
		if seenCapabilities[capability.Action] == nil {
			seenCapabilities[capability.Action] = make(map[AcceleratorTargetScope]struct{})
		}
		for _, scope := range capability.Scopes {
			if !scope.valid() {
				return fmt.Errorf("accelerator report: capability %q has invalid scope %q", capability.Action, scope)
			}
			if _, duplicate := seenCapabilities[capability.Action][scope]; duplicate {
				return fmt.Errorf("accelerator report: duplicate capability %q for scope %q", capability.Action, scope)
			}
			if capability.Action == AcceleratorActionResetDevice && scope == AcceleratorScopePhysicalDevice && r.TopologySafety != AcceleratorTopologyVerifiedUnpartitioned {
				return fmt.Errorf("accelerator report: physical device reset requires verified-unpartitioned topology")
			}
			seenCapabilities[capability.Action][scope] = struct{}{}
		}
	}
	return nil
}

// ApprovalDecision is a human decision on a pending approval — or, for
// ApprovalRequested, the system's durable record of what was asked.
type ApprovalDecision string

const (
	ApprovalApproved ApprovalDecision = "approved"
	ApprovalRejected ApprovalDecision = "rejected"
	// ApprovalWithdrawn is the controller's, not a person's: the round was
	// asked only because a metric alert alone reported the fault, and the
	// node has since confirmed it; or, on the channel
	// ApprovalChannelResetUnavailable, the step is a GPU reset the node's
	// fresh report says cannot succeed; or, on the channel
	// ApprovalChannelProviderUnavailable, the step cannot run until a person
	// acts on why the cloud provider holds it. Like a decision, it closes the
	// round.
	ApprovalWithdrawn ApprovalDecision = "withdrawn"
	// ApprovalRequested is not a decision: it records, at the moment an
	// incident parks for approval, the identity of the step the human is being
	// asked to approve. A later decision binds to this requested identity — the
	// step the human was shown — so a playbook hot-swap between the request and
	// the click cannot substitute the action being approved.
	ApprovalRequested ApprovalDecision = "requested"
)

// Approval records who decided what, and through which channel.
//
// The decision is bound to the identity of the step it was made for — not just
// the incident. A playbook can be hot-swapped in place (CR/ConfigMap edit) or an
// incident rewound while a decision is pending, either of which can change the
// action sitting at the incident's current step index. The bound identity lets
// the resume path detect that the current step is no longer the one that was
// approved and fail closed (re-park) rather than execute an action the human
// never saw. PlaybookName/StepAction/StepHash are empty for legacy rows recorded
// before this binding existed.
// ApprovalChannelResetUnavailable is the channel of the controller's
// withdrawal of a round whose step is a GPU reset the node's fresh report says
// cannot succeed: the incident goes to a person instead of waiting for a
// decision.
const ApprovalChannelResetUnavailable = "reset-unavailable"

// ApprovalChannelProviderUnavailable is the channel of the controller's
// withdrawal of a round whose step the cloud provider holds for a reason a
// person has to act on, such as a node whose group the provider cannot
// confirm. The incident waits; once the provider lets the step run, it is
// decided again.
const ApprovalChannelProviderUnavailable = "provider-unavailable"

type Approval struct {
	IncidentID string           `json:"incident_id"`
	StepName   string           `json:"step_name"`
	Decision   ApprovalDecision `json:"decision"`
	Actor      string           `json:"actor"`
	Channel    string           `json:"channel"` // "slack" | "cli" | "web"
	At         time.Time        `json:"at"`
	// PlaybookName is the playbook the approved step belonged to at decision time.
	PlaybookName string `json:"playbook_name,omitempty"`
	// StepAction is the wire action of the approved step (e.g. "agent.reboot").
	StepAction string `json:"step_action,omitempty"`
	// StepHash is a content hash over the approved step (playbook, name, action,
	// approval, params), so an edited step at the same index is detected even if
	// its name and action are unchanged.
	StepHash string `json:"step_hash,omitempty"`
	// ParkEpoch is the approval round this row belongs to: each park (and
	// re-park) of an incident bumps Incident.ApprovalEpoch, the park writes a
	// "requested" row carrying the new epoch, and a decision inherits the
	// epoch of the request it answers. Resume honors a decision only when its
	// epoch equals the incident's current one, so a decision can never be
	// carried across a re-park.
	ParkEpoch int `json:"park_epoch,omitempty"`
	// ImpactDigest, on a decision row, is the digest of the impact preview
	// the human was shown when they decided. Empty when
	// the client carried none. The controller refuses a decision whose digest
	// does not match the round's current preview when the policy requires
	// it; otherwise the digest is recorded as what was seen.
	ImpactDigest string `json:"impact_digest,omitempty"`
}

// ImpactPreviewOff is what kubeneuronctl and the web panel say about an
// approval round with no impact preview: the controller records one, or why
// it could not compute one, for every round while previews are on.
const ImpactPreviewOff = "impact preview is off — set spec.safety.impactPreview.enabled to see what this step affects"

// ImpactPreview is one durable impact-preview/v1 record of an approval round:
// what a human was shown about the node, its workloads
// and the disruption downstream when the incident parked. A round may hold
// several (a recompute appends; the newest by ComputedAt is the current one)
// and the Digest identifies exactly which was seen. Payload is the canonical
// JSON document; UnavailableReason is set, with an empty Payload, when the
// preview could not be computed.
type ImpactPreview struct {
	IncidentID        string          `json:"incident_id"`
	Epoch             int             `json:"epoch"`
	ComputedAt        time.Time       `json:"computed_at"`
	Version           string          `json:"version"`
	Digest            string          `json:"digest"`
	Payload           json.RawMessage `json:"payload,omitempty"`
	UnavailableReason string          `json:"unavailable_reason,omitempty"`
}
