// SPDX-License-Identifier: Apache-2.0

// Package decision contains KubeNeuron's side-effect-free decision and
// evidence evaluator.  It deliberately depends only on immutable inputs: it
// does not read a clock, Kubernetes, a database, or the controller's mutable
// safety gate.  Every caller captures those facts into a Snapshot first.
//
// Keeping this package pure is a safety boundary.  A preview, a simulation,
// and the controller's last-mile admission can then make the same decision
// about the same evidence instead of each carrying a slightly different
// interpretation of "fresh", "selected", or "safe".
package decision

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/spoken"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// EvaluatorVersion is stored with every DecisionSnapshot and result.  A
// version bump is an explicit compatibility event: callers can tell whether a
// historical decision was made under the same contract as a current one.
const EvaluatorVersion = "v1"

// State is the operator-facing disposition of a decision.
type State string

const (
	StateEligible     State = "Eligible"
	StateObservedOnly State = "ObservedOnly"
	StateBlocked      State = "Blocked"
	StateUnknown      State = "Unknown"
	// StateNotApplicable says there is nothing to assess on the node: no
	// accelerator was detected on it. Only a request that observes the node
	// gets it, and it permits nothing.
	StateNotApplicable State = "NotApplicable"
)

// States are every state, in the order readers list them.
var States = []State{StateEligible, StateObservedOnly, StateBlocked, StateUnknown, StateNotApplicable}

// Valid reports whether s is one of States.
func (s State) Valid() bool { return slices.Contains(States, s) }

// ReasonCode is a stable machine-readable explanation.  Do not rename a
// value: APIs, CLI output, audit exports, and policy automation use these as a
// product contract.  New causes require a new code.
type ReasonCode string

const (
	ReasonEvidenceStale           ReasonCode = "EvidenceStale"
	ReasonProfileMismatch         ReasonCode = "ProfileMismatch"
	ReasonDriverUnsupported       ReasonCode = "DriverUnsupported"
	ReasonNoHealthyAgent          ReasonCode = "NoHealthyAgent"
	ReasonMaintenanceWindowClosed ReasonCode = "MaintenanceWindowClosed"
	ReasonEmergencyStopActive     ReasonCode = "EmergencyStopActive"
	ReasonIncidentConflict        ReasonCode = "IncidentConflict"
	ReasonSharedOwnershipConflict ReasonCode = "SharedOwnershipConflict"
	ReasonSelectorExcluded        ReasonCode = "SelectorExcluded"
	ReasonApprovalMissing         ReasonCode = "ApprovalMissing"
	ReasonAutonomyBudgetExhausted ReasonCode = "AutonomyBudgetExhausted"
	ReasonCapabilityMissing       ReasonCode = "CapabilityMissing"
	ReasonSnapshotIncomplete      ReasonCode = "SnapshotIncomplete"
	ReasonEvidenceSourceMissing   ReasonCode = "EvidenceSourceMissing"
	// ReasonConfigurationChanged says that the immutable configuration
	// revision an operation was approved/simulated against is no longer the
	// revision represented by this live snapshot.  It is intentionally a
	// distinct contract from ProfileMismatch: a valid new profile is still not
	// authority to execute an old autonomy plan.
	ReasonConfigurationChanged ReasonCode = "ConfigurationChanged"
	// ReasonTopologyUnqualified says the captured device topology
	// classification (internal/topology) refused device-scoped actions on the
	// node: partitioned (MIG), shared (time-sliced), DRA-managed, mixed or
	// unknown. It is added for a physical-device reset request, and for a
	// report that is not ready only because such a topology withholds the
	// reset. It only ever narrows: a snapshot without a classification is
	// evaluated exactly as before.
	ReasonTopologyUnqualified ReasonCode = "TopologyUnqualified"
	// ReasonResetUnavailable says the report matches the profile and is
	// degraded only because the node offers no reset for its GPUs, where the
	// guest has no PCI reset for the device, and at most because the agent has no DCGM
	// client, which leaves the runtime version unattested. A diagnostic is
	// still eligible there when the agent has a client; an accelerator action
	// never is.
	ReasonResetUnavailable ReasonCode = "ResetUnavailable"
	// ReasonRuntimeNotReady says the report matches the profile and the agent
	// did not confirm the runtime for any other reason: DCGM does not answer
	// it, it has no DCGM client, DCGM and the driver disagree, or the report
	// is not ready.
	ReasonRuntimeNotReady ReasonCode = "RuntimeNotReady"
	// ReasonNoAccelerators says no accelerator was detected on the node: its
	// agent registered no GPU when it last reported, whether or not it still
	// reports, and never sent an accelerator report, and the node advertises
	// no accelerator resource or label (see AcceleratorPresence).
	ReasonNoAccelerators ReasonCode = "NoAccelerators"
	// ReasonNoGPUActionAllowed says, for a request that observes the node, that
	// its report matches the profile and is ready, and that the profile
	// allows none of the GPU actions the agent reports, at the scopes it
	// reports them. An empty allowedActions, a profile for observation only,
	// is the usual case. Agents report no node-level action, so the profile's
	// node-level entries (NodeStepAction) do not count here: they are checked
	// when a playbook starts.
	ReasonNoGPUActionAllowed ReasonCode = "NoGPUActionAllowed"
	// ReasonAgentStartRefused says, for a request that observes the node,
	// that the agent on the node does not start, and why, from the exit code
	// of its Pod (see AgentStartRefusal).
	ReasonAgentStartRefused ReasonCode = "AgentStartRefused"
	// ReasonNodePaused says a GPUNodeConfig pauses the node. A Quick or
	// Extended health check reports HealthCheckNodePaused instead once the
	// controller has taken up the pause.
	ReasonNodePaused ReasonCode = "NodePaused"
	// ReasonMaintenanceWindowOpen says a maintenance window is open for the
	// node and the request is not one that may run in it.
	ReasonMaintenanceWindowOpen ReasonCode = "MaintenanceWindowOpen"
	// ReasonConfigurationNotLoaded replaces MaintenanceWindowClosed and
	// MaintenanceWindowOpen when the controller has not yet loaded the
	// configuration the operator published: the window that holds the
	// request was read from the configuration before it.
	ReasonConfigurationNotLoaded ReasonCode = "ConfigurationNotLoaded"
)

// ActionClass tells the evaluator why a decision is being requested.  The
// class changes safety gates, but never makes an action permitted by itself.
type ActionClass string

const (
	ActionObserve    ActionClass = "observe"
	ActionDiagnostic ActionClass = "diagnostic"
	ActionSimulate   ActionClass = "simulate"
	ActionRemediate  ActionClass = "remediate"
	ActionAutonomous ActionClass = "autonomous"
)

const (
	HealthCheckDryRun ReasonCode = "HealthCheckDryRun"
	HealthCheckPaused ReasonCode = "HealthCheckPaused"
	// HealthCheckNodePaused says a GPUNodeConfig pauses the check's node.
	HealthCheckNodePaused ReasonCode = "HealthCheckNodePaused"
)

// HealthCheckExplanation says why a Quick or Extended check on node does not
// run and what to do; it is empty for a reason that does not stop one.
func HealthCheckExplanation(r ReasonCode, node string) string {
	switch r {
	case HealthCheckNodePaused:
		return "Quick and Extended health checks do not run on node " + node + " while a GPUNodeConfig pauses it. A Passive check still works. To run this check, set paused: false in that GPUNodeConfig or delete it"
	case HealthCheckPaused:
		return "Quick and Extended health checks do not run while automation is paused. A Passive check still works. To run this check, resume automation: kubeneuronctl resume"
	case HealthCheckDryRun:
		return "Quick and Extended health checks do not run while the installation is in DryRun: in this mode the agent is not given diagnostic actions. A Passive check still works. Turning execution on also lets recovery policies act. To run this check, set spec.safety.executionMode to Enabled"
	default:
		return ""
	}
}

// HealthCheckHold is a health check whose diagnostic action an agent holds
// on the node. State is the check's state when the snapshot was taken,
// queued or timed_out; Deadline is the check's deadline and HeldUntil the
// end of the agent's hold on its action.
type HealthCheckHold struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Deadline  time.Time `json:"deadline"`
	HeldUntil time.Time `json:"held_until"`
}

// healthCheckHoldExplanation says which health check holds the node and
// until when; it is empty for any other holder. A queued check is in
// progress only before its deadline: the controller marks it timed_out in a
// later pass, and until then the deadline has passed all the same.
func healthCheckHoldExplanation(s Snapshot) string {
	hold := s.HealthCheckHold
	if hold == nil {
		return ""
	}
	switch {
	case hold.State == "queued" && hold.Deadline.After(s.EvaluatedAt):
		return "Health check " + hold.ID + " is in progress on node " + s.Node.Name + "; its deadline is " + utcSecondAfter(hold.Deadline) +
			". Send this request again when that check has ended: kubeneuronctl health-check show " + hold.ID
	case hold.State == "queued" || hold.State == "timed_out":
		return "Health check " + hold.ID + " on node " + s.Node.Name + " passed its deadline without a result. The agent can still report its result until " +
			utcSecondAfter(hold.HeldUntil) + ", and requests like this one are blocked for the node until then. " +
			"Send this request again after that time, or sooner if kubeneuronctl health-check show " + hold.ID + " shows a result from the agent"
	default:
		return ""
	}
}

// utcSecondAfter is t in UTC, rounded up to the whole second, so that the
// time a text names is never before t.
func utcSecondAfter(t time.Time) string {
	t = t.UTC()
	if whole := t.Truncate(time.Second); whole.Before(t) {
		t = whole.Add(time.Second)
	}
	return t.Format(time.RFC3339)
}

// Request is the requested operation.  AcceleratorAction and Scope are
// intentionally explicit: an action name without its target scope is not an
// authority to touch a physical device.
type Request struct {
	Class             ActionClass                  `json:"class"`
	AcceleratorAction types.AcceleratorAction      `json:"accelerator_action,omitempty"`
	Scope             types.AcceleratorTargetScope `json:"scope,omitempty"`
	TargetDeviceID    string                       `json:"target_device_id,omitempty"`
	ApprovalRequired  bool                         `json:"approval_required,omitempty"`
	ApprovalGranted   bool                         `json:"approval_granted,omitempty"`
	// MaintenanceRequired is used by bounded extended diagnostics. It says a
	// window must be open; AllowDuringMaintenance is separate because ordinary
	// remediation remains paused while that same window is active. A Quick
	// health check sets only AllowDuringMaintenance: it runs inside a window
	// and outside one.
	MaintenanceRequired          bool `json:"maintenance_required,omitempty"`
	AllowDuringMaintenance       bool `json:"allow_during_maintenance,omitempty"`
	ElevatedAuthorizationGranted bool `json:"elevated_authorization_granted,omitempty"`
	DisruptionBudgetApproved     bool `json:"disruption_budget_approved,omitempty"`
}

// EvidenceRef identifies evidence used by a decision without copying a raw,
// potentially sensitive diagnostic payload into every API response.
type EvidenceRef struct {
	Source     string    `json:"source"`
	ID         string    `json:"id"`
	ObservedAt time.Time `json:"observed_at"`
	Digest     string    `json:"digest"`
}

// Limits captures the bounds the caller must continue to enforce after an
// Eligible result.  Zero values mean that the corresponding limit was not
// present in the captured effective configuration, never "unlimited".
type Limits struct {
	Deadline           time.Time `json:"deadline,omitempty"`
	EvidenceExpiresAt  time.Time `json:"evidence_expires_at,omitempty"`
	MaxConcurrentNodes int       `json:"max_concurrent_nodes,omitempty"`
	MaxActionsPerHour  int       `json:"max_actions_per_hour,omitempty"`
	RetryLimit         int       `json:"retry_limit,omitempty"`
}

// ProfileSelection says why a snapshot has no Profile: no profile selects the
// node, or more than one does. It is empty where a profile is selected, where
// the builder could not tell, and on a snapshot captured before it existed.
type ProfileSelection string

const (
	ProfileSelectionNone      ProfileSelection = "none"
	ProfileSelectionAmbiguous ProfileSelection = "ambiguous"
)

// AcceleratorPresence says what the builder found out about the node's
// accelerators where the snapshot has no Report. It is empty where it found
// nothing out, and on a snapshot captured before it existed.
type AcceleratorPresence string

// AcceleratorPresenceNone says that no accelerator was detected on the node:
// its agent registered no GPU, no accelerator report from it was ever stored,
// and the platform says the node advertises no accelerator resource, at any
// count, and carries no label that GPU or TPU nodes carry.
const AcceleratorPresenceNone AcceleratorPresence = "none"

// AcceleratorPresenceUnseen says that the node shows NVIDIA GPUs, with an
// nvidia.com/ resource or label, and that its agent, which reports, registered
// none: the agent does not see them. The node's evidence is missing all the
// same; only the explanation and the required action read it.
const AcceleratorPresenceUnseen AcceleratorPresence = "unseen"

// Snapshot is the immutable, versioned input to Evaluate.  The builder that
// captures live state owns data access and time; this type owns only the
// semantics of evaluating it.
//
// A nil Profile is meaningful: it means this node can be observed but no
// reviewed runtime contract was selected.  A nil Report means evidence was
// unavailable, which is Unknown rather than a permissive default, except for
// a request judged as readiness (see JudgedAsReadiness) on a node with no
// accelerator detected or one that no profile selects (see
// AcceleratorPresence and ProfileSelection).
type Snapshot struct {
	Version      string    `json:"version"`
	EvaluatedAt  time.Time `json:"evaluated_at"`
	ConfigDigest string    `json:"config_digest"`
	// RequiredConfigDigest is set by a caller that has an immutable approval
	// or simulation binding (currently GPUAutonomyPlan).  Evaluate compares it
	// to the captured effective configuration rather than allowing an adapter
	// to overwrite a live digest with the historical one.
	RequiredConfigDigest string                            `json:"required_config_digest,omitempty"`
	Node                 types.Node                        `json:"node"`
	Report               *types.AgentAcceleratorReport     `json:"report,omitempty"`
	Profile              *config.AcceleratorRuntimeProfile `json:"profile,omitempty"`
	// ProfileSelection is set by the builder where Profile is nil because no
	// profile, or more than one, selects the node: for its report's vendor,
	// or, for a request judged as readiness on a node that never reported,
	// for the vendor of the GPUs its agent registered. With a Report it changes what
	// the decision says, not the decision; without one, such a request is
	// ObservedOnly rather than Unknown.
	ProfileSelection ProfileSelection `json:"profile_selection,omitempty"`
	// FirstReportDue is set by the builder, for a request judged as readiness
	// on a node that never reported, where exactly one profile selects it for the
	// vendor of the GPUs its agent registered: Profile is that profile, and
	// the agent's first report is due now that a profile selects its node.
	// The node's evidence is missing all the same; only the explanation reads
	// it.
	FirstReportDue bool `json:"first_report_due,omitempty"`
	// AcceleratorPresence is set by the builder, for a request judged as
	// readiness, where Report is nil because no accelerator was detected on
	// the node. Only such a request reads it.
	AcceleratorPresence AcceleratorPresence `json:"accelerator_presence,omitempty"`
	// GPUVisibilityReason is set by the builder where AcceleratorPresence is
	// unseen and the agent DaemonSet says why its agents read no NVIDIA GPU:
	// the GPUVisibility reason HostToolingNotConfigured,
	// RuntimeDidNotExposeGPUs or DeviceAccessDisabled. Only the explanation
	// reads it.
	GPUVisibilityReason string `json:"gpu_visibility_reason,omitempty"`
	// AgentStartRefusal is set by the builder where the node's agent Pod is
	// not ready and its agent last exited because it refuses to start:
	// SMIMissing, where it could not find nvidia-smi on a node whose PCI bus
	// shows an NVIDIA GPU or cannot be read, or DriverUnavailable, where
	// nvidia-smi could not read the GPUs. A request that observes the node is
	// refused for that cause; any other request is decided as before, and
	// where it is not eligible, its explanation names the cause first. Any
	// other value is ignored.
	AgentStartRefusal string `json:"agent_start_refusal,omitempty"`
	// HostToolingDisabled records that node-level actions are disabled.
	HostToolingDisabled bool `json:"host_tooling_disabled,omitempty"`
	// NodeLevelDenial names the missing permission reported by the operator.
	NodeLevelDenial string `json:"node_level_denial,omitempty"`
	// DCGMIPathSet records whether the installation specifies a client path.
	DCGMIPathSet bool `json:"dcgmi_path_set,omitempty"`
	// AgentSilentSince is set by the builder where AcceleratorPresence is
	// none and the node's agent no longer reports (see AgentSilent): it is
	// the time of the agent's last registration, at which it registered no
	// GPU, so the snapshot shows that the presence was found out without an
	// agent that reports. The evaluator reads the node's AgentLastSeen.
	AgentSilentSince time.Time `json:"agent_silent_since,omitzero"`
	Request          Request   `json:"request"`
	// EvidenceRefs records the individual immutable source facts selected by
	// the live adapter. Source names power explicit autonomy requirements.
	EvidenceRefs            []EvidenceRef `json:"evidence_refs,omitempty"`
	EvidenceSources         []string      `json:"evidence_sources,omitempty"`
	RequiredEvidenceSources []string      `json:"required_evidence_sources,omitempty"`

	// EvidenceMaxAge and AgentMaxAge are captured policy values.  A
	// non-positive EvidenceMaxAge falls back to the selected profile's
	// MaxReportAge; a non-positive AgentMaxAge defaults to ten minutes.
	EvidenceMaxAge time.Duration `json:"evidence_max_age"`
	AgentMaxAge    time.Duration `json:"agent_max_age"`

	// HealthCheckStopReason captures the dispatch gate for an active health check.
	HealthCheckStopReason   ReasonCode `json:"health_check_stop_reason,omitempty"`
	GlobalPaused            bool       `json:"global_paused,omitempty"`
	EmergencyStop           bool       `json:"emergency_stop,omitempty"`
	MaintenanceActive       bool       `json:"maintenance_active,omitempty"`
	ChangeFreeze            bool       `json:"change_freeze,omitempty"`
	IncidentConflict        bool       `json:"incident_conflict,omitempty"`
	OwnershipConflict       bool       `json:"ownership_conflict,omitempty"`
	SelectorExcluded        bool       `json:"selector_excluded,omitempty"`
	AutonomyBudgetExhausted bool       `json:"autonomy_budget_exhausted,omitempty"`

	// PublishedConfigNotLoaded is captured only for a request a maintenance
	// window holds (see MaintenanceWindowHolds): the controller has not yet
	// loaded the configuration the operator published.
	PublishedConfigNotLoaded bool `json:"published_config_not_loaded,omitempty"`

	// HealthCheckHold is the health check whose action an agent holds on the
	// node, captured for a health check or simulation request when that hold
	// alone is the ownership conflict.
	HealthCheckHold *HealthCheckHold `json:"health_check_hold,omitempty"`

	// Topology is the node's device topology classification, captured by the
	// live adapter for physical-device reset requests. It can only refuse: a
	// refused or absent-but-required classification blocks a device-scoped
	// reset, and nothing in it ever makes an action eligible. Nil means the
	// adapter did not capture one, which leaves the evaluation unchanged.
	Topology *topology.Classification `json:"topology,omitempty"`

	Limits Limits `json:"limits,omitempty"`
}

// Result is a complete evaluator answer.  It is safe to persist verbatim in a
// DecisionSnapshot and safe to render in the operator console.
//
// Explanation is what HumanSummary says after the state and reason codes,
// following " — ": for the reasons that need it, what happened and what to
// check. It is empty when the codes say it all, and in a result recorded by
// an earlier controller, which has it only in HumanSummary.
type Result struct {
	EvaluatorVersion string                    `json:"evaluator_version"`
	State            State                     `json:"state"`
	ReasonCodes      []ReasonCode              `json:"reason_codes"`
	HumanSummary     string                    `json:"human_summary"`
	Explanation      string                    `json:"explanation,omitempty"`
	EvidenceRefs     []EvidenceRef             `json:"evidence_refs"`
	RequiredActions  []string                  `json:"required_actions,omitempty"`
	AllowedActions   []types.AcceleratorAction `json:"allowed_actions,omitempty"`
	Limits           Limits                    `json:"limits"`
	ConfigDigest     string                    `json:"config_digest"`
	EvaluatedAt      time.Time                 `json:"evaluated_at"`
	ExpiresAt        time.Time                 `json:"expires_at"`
}

// Permitted reports whether this result may be used to start the requested
// operation.  ObservedOnly and NotApplicable are deliberately false: read
// access is not action authority.
func (r Result) Permitted() bool { return r.State == StateEligible }

// Evaluate makes one deterministic decision from a captured snapshot.
func Evaluate(s Snapshot) Result {
	if s.Version == "" {
		s.Version = EvaluatorVersion
	}
	result := Result{
		EvaluatorVersion: EvaluatorVersion,
		ConfigDigest:     s.ConfigDigest,
		EvaluatedAt:      s.EvaluatedAt.UTC(),
		Limits:           s.Limits,
	}
	if result.EvaluatedAt.IsZero() || strings.TrimSpace(s.Node.Name) == "" || strings.TrimSpace(s.Node.UID) == "" {
		return finalize(result, StateUnknown, []ReasonCode{ReasonSnapshotIncomplete}, s)
	}
	if result.ConfigDigest == "" {
		result.ConfigDigest = ConfigDigest(s.Profile)
	}

	result.EvidenceRefs = append([]EvidenceRef(nil), s.EvidenceRefs...)
	if s.Report != nil && !hasEvidenceSource(result.EvidenceRefs, "accelerator-report/"+string(s.Report.Vendor)) {
		result.EvidenceRefs = append(result.EvidenceRefs, reportEvidence(*s.Report))
	}
	result.AllowedActions = allowedActions(s)

	// A global stop is always first.  It blocks effects even if the evidence is
	// otherwise excellent, and it must not be hidden behind a lower-level
	// profile mismatch.
	if s.Request.Class == ActionDiagnostic && HealthCheckExplanation(s.HealthCheckStopReason, s.Node.Name) != "" {
		return finalize(result, StateBlocked, []ReasonCode{s.HealthCheckStopReason}, s)
	}
	if s.EmergencyStop || s.GlobalPaused {
		return finalize(result, StateBlocked, []ReasonCode{ReasonEmergencyStopActive}, s)
	}
	if s.ChangeFreeze {
		return finalize(result, StateBlocked, []ReasonCode{ReasonNodePaused}, s)
	}
	if s.Request.MaintenanceRequired && !s.MaintenanceActive {
		return finalize(result, StateBlocked, []ReasonCode{maintenanceWindowReason(s, ReasonMaintenanceWindowClosed)}, s)
	}
	if s.MaintenanceActive && !s.Request.AllowDuringMaintenance {
		return finalize(result, StateBlocked, []ReasonCode{maintenanceWindowReason(s, ReasonMaintenanceWindowOpen)}, s)
	}
	if s.SelectorExcluded {
		return finalize(result, StateBlocked, []ReasonCode{ReasonSelectorExcluded}, s)
	}
	if s.OwnershipConflict {
		return finalize(result, StateBlocked, []ReasonCode{ReasonSharedOwnershipConflict}, s)
	}
	if s.IncidentConflict {
		return finalize(result, StateBlocked, []ReasonCode{ReasonIncidentConflict}, s)
	}
	if strings.TrimSpace(s.RequiredConfigDigest) != "" && result.ConfigDigest != s.RequiredConfigDigest {
		return finalize(result, StateBlocked, []ReasonCode{ReasonConfigurationChanged}, s)
	}
	if s.Request.Class == ActionAutonomous && s.AutonomyBudgetExhausted {
		return finalize(result, StateBlocked, []ReasonCode{ReasonAutonomyBudgetExhausted}, s)
	}
	if s.Request.ApprovalRequired && !s.Request.ApprovalGranted {
		return finalize(result, StateBlocked, []ReasonCode{ReasonApprovalMissing}, s)
	}
	if s.Request.MaintenanceRequired &&
		(!s.Request.ElevatedAuthorizationGranted || !s.Request.DisruptionBudgetApproved) {
		return finalize(result, StateBlocked, []ReasonCode{ReasonApprovalMissing}, s)
	}

	// An agent that does not start on the node says why, whatever the node
	// shows and its last report says: nothing on the node is assessed until
	// it starts.
	if observing(s.Request) && agentStartRefusedExplanation(s) != "" {
		return finalize(result, StateBlocked, []ReasonCode{ReasonAgentStartRefused}, s)
	}
	// A node with no accelerator detected has nothing to assess, whether or
	// not its agent still reports: the builder finds that out from what the
	// agent registered when it last reported and from what the node shows
	// now. That is an answer for a request judged as readiness only; a node
	// on which no agent ever registered, and any other request, still needs
	// an agent that reports.
	if JudgedAsReadiness(s) && s.Report == nil && s.AcceleratorPresence == AcceleratorPresenceNone && agentRegistered(s) {
		return finalize(result, StateNotApplicable, []ReasonCode{ReasonNoAccelerators}, s)
	}
	if !agentHealthy(s) {
		return finalize(result, StateUnknown, []ReasonCode{ReasonNoHealthyAgent}, s)
	}
	// Where the operator reports a permission missing for node-level actions,
	// the agent runs without the host tooling mounts and so without a DCGM
	// client: a diagnostic cannot run on a node that a profile selects,
	// whatever its last report, which an agent sent before may still say.
	if diagnosing(s.Request) && s.Profile != nil && denialExplanation(s) != "" {
		return finalize(result, StateBlocked, []ReasonCode{ReasonRuntimeNotReady}, s)
	}
	if !reportFresh(s) {
		// A GPU node that no profile selects can only be observed: its agent
		// sends no report until one does, so the node has none, or the last
		// one it sent, which names the profile the controller selected then,
		// ages. That is an answer for observing the node, and for a
		// diagnostic, which readiness answers the same way: any other
		// request still finds no fresh evidence, and so does a report that
		// names no profile, which an agent sends with or without one.
		if (observing(s.Request) || diagnosing(s.Request)) && s.Profile == nil &&
			(s.ProfileSelection == ProfileSelectionNone || s.ProfileSelection == ProfileSelectionAmbiguous) &&
			(s.Report == nil || s.Report.ProfileUID != "") {
			return finalize(result, StateObservedOnly, []ReasonCode{ReasonProfileMismatch}, s)
		}
		return finalize(result, StateUnknown, []ReasonCode{ReasonEvidenceStale}, s)
	}
	if len(missingEvidenceSources(s)) > 0 {
		return finalize(result, StateBlocked, []ReasonCode{ReasonEvidenceSourceMissing}, s)
	}

	// Observation remains useful without an action-capable profile.  It is
	// intentionally not Eligible: callers may display telemetry but cannot
	// turn that display into a remediation authorization.
	if s.Profile == nil {
		return finalize(result, StateObservedOnly, []ReasonCode{ReasonProfileMismatch}, s)
	}
	// A runtime version that DCGM did not attest is a report that is not
	// ready, read as such below; nothing is ever Eligible on it.
	unattested := false
	if err := s.Profile.CheckReportIdentity(s.EvaluatedAt, *s.Report); err != nil {
		if !runtimeUnattested(err, *s.Report) {
			return finalize(result, StateBlocked, reasonsForProfileError(err), s)
		}
		unattested = true
	}
	if unattested || s.Report.Readiness != types.AcceleratorReadinessReady {
		// A diagnostic needs DCGM and an unpartitioned GPU, not a reset, and
		// observing the node needs nothing it lacks, not even a DCGM client:
		// no accelerator action can pass here, so it is observed only, with
		// the reason. Everything else stays blocked here, whatever the
		// profile allows.
		if !unattested && diagnosticWithoutReset(s) {
			return finalize(result, StateEligible, nil, s)
		}
		if observing(s.Request) && unpartitioned(s) &&
			(onlyResetUnavailable(*s.Report) || resetUnavailableWithoutDCGMClient(*s.Report)) {
			return finalize(result, StateObservedOnly, []ReasonCode{ReasonResetUnavailable}, s)
		}
		return finalize(result, StateBlocked, notReadyReasons(s), s)
	}

	if observing(s.Request) {
		if len(result.AllowedActions) == 0 {
			return finalize(result, StateObservedOnly, []ReasonCode{ReasonNoGPUActionAllowed}, s)
		}
		return finalize(result, StateEligible, nil, s)
	}

	// Diagnostic profiles may be allowed by an observation-capable report.  A
	// specific accelerator action still has to be both profile-authorized and
	// report-declared before the durable work queue sees it.
	if s.Request.AcceleratorAction == "" {
		if s.Request.Class == ActionDiagnostic {
			return finalize(result, StateEligible, nil, s)
		}
		return finalize(result, StateBlocked, []ReasonCode{ReasonCapabilityMissing}, s)
	}
	if err := s.Profile.CheckAction(s.EvaluatedAt, *s.Report, s.Request.AcceleratorAction, s.Request.Scope); err != nil {
		return finalize(result, StateBlocked, reasonsForProfileError(err), s)
	}
	if s.Request.TargetDeviceID != "" && !containsTargetDevice(*s.Report, s.Request.TargetDeviceID) {
		return finalize(result, StateBlocked, []ReasonCode{ReasonCapabilityMissing}, s)
	}
	// The topology classification is consulted LAST and can only take away:
	// every check above has already passed, and a refused classification
	// turns that pass into a block. It is never consulted for a node-scoped
	// action, which is how node-scoped rungs keep their whole-node behaviour.
	if deviceScopedReset(s.Request) && s.Topology != nil && !s.Topology.Eligible() {
		return finalize(result, StateBlocked, []ReasonCode{ReasonTopologyUnqualified}, s)
	}
	return finalize(result, StateEligible, nil, s)
}

// runtimeUnattested reports whether the profile refused the report only for
// its runtime version, and the report names none because DCGM did not answer
// the agent: the runtime is not ready, not unsupported. A version the agent
// attested and the profile does not pin is still unsupported.
func runtimeUnattested(err error, report types.AgentAcceleratorReport) bool {
	var version *config.RuntimeVersionError
	if !errors.As(err, &version) || strings.TrimSpace(version.Attested) != "" ||
		report.Readiness == types.AcceleratorReadinessReady {
		return false
	}
	for _, reason := range report.ReadinessReasons {
		if types.DCGMNotAvailable(reason) {
			return true
		}
	}
	return false
}

// observing reports whether the request only observes the node.
func observing(request Request) bool {
	return request.Class == "" || request.Class == ActionObserve
}

// JudgedAsReadiness reports whether a request on a node that has sent no
// accelerator report gets the decision that readiness gives there: one that
// observes the node, and a diagnostic with no accelerator action, such as a
// Quick or Extended health check, on a node whose agent is not known to
// refuse to start. Readiness answers that refusal alone, and the reason it
// gives the diagnostic is not one for a node that may have GPUs. The builder
// fills the fields that this decision reads for such a request only.
func JudgedAsReadiness(s Snapshot) bool {
	return observing(s.Request) || (diagnosing(s.Request) && agentStartRefusedExplanation(s) == "")
}

// diagnosing reports whether the request is a diagnostic with no accelerator
// action.
func diagnosing(request Request) bool {
	return request.Class == ActionDiagnostic && request.AcceleratorAction == ""
}

// diagnosticWithoutReset reports whether the request is a diagnostic, with no
// accelerator action, on a report that is not ready only because the GPUs
// cannot be reset, on a topology verified unpartitioned by the agent and not
// refused by the classifier. Any other reason a report gives refuses it.
func diagnosticWithoutReset(s Snapshot) bool {
	return diagnosing(s.Request) && onlyResetUnavailable(*s.Report) && unpartitioned(s)
}

// onlyResetUnavailable reports whether a degraded report gives reasons and
// every one of them says only that the GPU cannot be reset.
func onlyResetUnavailable(report types.AgentAcceleratorReport) bool {
	if report.Readiness != types.AcceleratorReadinessDegraded || len(report.ReadinessReasons) == 0 {
		return false
	}
	for _, reason := range report.ReadinessReasons {
		if !types.ResetUnavailable(reason) {
			return false
		}
	}
	return true
}

// resetUnavailableWithoutDCGMClient reports whether a degraded report says
// that the GPUs cannot be reset and that DCGM is not available to the agent,
// which is no DCGM client, and nothing else.
func resetUnavailableWithoutDCGMClient(report types.AgentAcceleratorReport) bool {
	if report.Readiness != types.AcceleratorReadinessDegraded {
		return false
	}
	reset, noClient := false, false
	for _, reason := range report.ReadinessReasons {
		switch {
		case types.ResetUnavailable(reason):
			reset = true
		case reason == types.ReasonDCGMNotAvailable:
			noClient = true
		default:
			return false
		}
	}
	return reset && noClient
}

// unpartitioned reports whether the agent verified the topology unpartitioned
// and the classifier, when consulted, refuses nothing but the report's
// readiness: a whole-device layout whose report is not ready is refused with
// ReportNotReady alone, which says nothing against the layout.
func unpartitioned(s Snapshot) bool {
	if s.Report.TopologySafety != types.AcceleratorTopologyVerifiedUnpartitioned {
		return false
	}
	return s.Topology == nil || s.Topology.Eligible() || refusedOnlyForReadiness(*s.Topology)
}

func refusedOnlyForReadiness(c topology.Classification) bool {
	return c.Topology == topology.TopologyWholeDevice && len(c.Reasons) == 1 && c.Reasons[0] == topology.ReasonReportNotReady
}

// notReadyReasons names why a report that matches the profile is not ready.
// Where the agent has no DCGM client, a diagnostic is refused for the client
// and any other request for the reset.
func notReadyReasons(s Snapshot) []ReasonCode {
	withoutClient := resetUnavailableWithoutDCGMClient(*s.Report)
	switch {
	case withoutClient && diagnosing(s.Request):
		return []ReasonCode{ReasonRuntimeNotReady}
	case !onlyResetUnavailable(*s.Report) && !withoutClient:
		return []ReasonCode{ReasonRuntimeNotReady}
	case !unpartitioned(s):
		return []ReasonCode{ReasonTopologyUnqualified}
	default:
		return []ReasonCode{ReasonResetUnavailable}
	}
}

// ResetUnavailable reports whether the snapshot shows that a physical-device
// reset cannot succeed on the node, as a fact the agent reports rather than
// evidence still to come: Evaluate refuses the reset request it holds with
// ReasonResetUnavailable alone once only the evidence decides. That is a
// healthy agent's fresh report for the selected profile, degraded only
// because its reset probe found that the node offers no reset for its GPUs
// (types.ResetUnsupported), and at most because the agent has no DCGM
// client, on a topology verified unpartitioned. A probe that could not
// answer is not such a fact, and neither is any other reset-unavailable
// reason.
//
// The stops, windows, conflicts and approvals of the snapshot are not read:
// they decide whether an action may start now, not whether a reset can work
// on this node.
func ResetUnavailable(s Snapshot) bool {
	if !deviceScopedReset(s.Request) || observing(s.Request) || s.EvaluatedAt.IsZero() ||
		strings.TrimSpace(s.Node.Name) == "" || strings.TrimSpace(s.Node.UID) == "" ||
		!agentHealthy(s) || s.Report == nil || !reportFresh(s) || len(missingEvidenceSources(s)) > 0 || s.Profile == nil {
		return false
	}
	if err := s.Profile.CheckReportIdentity(s.EvaluatedAt, *s.Report); err != nil && !runtimeUnattested(err, *s.Report) {
		return false
	}
	for _, reason := range s.Report.ReadinessReasons {
		if types.ResetUnavailable(reason) && !types.ResetUnsupported(reason) {
			return false
		}
	}
	reasons := notReadyReasons(s)
	return len(reasons) == 1 && reasons[0] == ReasonResetUnavailable
}

// deviceScopedReset reports whether a request asks for the one action the
// topology classifier gates: a physical-device reset.
func deviceScopedReset(request Request) bool {
	return request.AcceleratorAction == types.AcceleratorActionResetDevice &&
		request.Scope == types.AcceleratorScopePhysicalDevice
}

func finalize(result Result, state State, reasons []ReasonCode, s Snapshot) Result {
	result.State = state
	result.ReasonCodes = canonicalReasons(reasons)
	result.RequiredActions = requiredActions(result.ReasonCodes, s)
	result.Explanation = explanation(state, result.ReasonCodes, s)
	// Any other request than one that observes the node is decided as
	// before on a node whose agent does not start. Where it is not
	// eligible, its explanation says that first.
	if refused := agentStartRefusedExplanation(s); refused != "" && state != StateEligible && !observing(s.Request) {
		if result.Explanation != "" {
			refused += ". " + result.Explanation
		}
		result.Explanation = refused
	}
	result.HumanSummary = summary(state, result.ReasonCodes)
	if result.Explanation != "" {
		result.HumanSummary += " — " + result.Explanation
	}
	result.ExpiresAt = result.EvaluatedAt
	if s.Report != nil {
		maxAge := evidenceMaxAge(s)
		if maxAge > 0 {
			expires := s.Report.ObservedAt.UTC().Add(maxAge)
			if expires.After(result.ExpiresAt) {
				result.ExpiresAt = expires
			}
			result.Limits.EvidenceExpiresAt = expires
		}
	}
	if !result.Limits.Deadline.IsZero() && (result.ExpiresAt.IsZero() || result.Limits.Deadline.Before(result.ExpiresAt)) {
		result.ExpiresAt = result.Limits.Deadline.UTC()
	}
	return result
}

// AgentSilent reports whether the node's agent registered before the
// snapshot was taken and has not reported since, within the agent max age.
func AgentSilent(s Snapshot) bool { return agentRegistered(s) && !agentHealthy(s) }

// agentRegistered reports whether the node's agent registered before the
// snapshot was taken, whether or not it still reports.
func agentRegistered(s Snapshot) bool {
	return !s.Node.AgentLastSeen.IsZero() && !s.Node.AgentLastSeen.After(s.EvaluatedAt)
}

func agentHealthy(s Snapshot) bool {
	if !agentRegistered(s) {
		return false
	}
	maxAge := s.AgentMaxAge
	if maxAge <= 0 {
		maxAge = 10 * time.Minute
	}
	return s.EvaluatedAt.Sub(s.Node.AgentLastSeen) <= maxAge
}

func evidenceMaxAge(s Snapshot) time.Duration {
	if s.EvidenceMaxAge > 0 {
		return s.EvidenceMaxAge
	}
	if s.Profile != nil && s.Profile.MaxReportAge.Std() > 0 {
		return s.Profile.MaxReportAge.Std()
	}
	return 10 * time.Minute
}

func reportFresh(s Snapshot) bool {
	if s.Report == nil || s.Report.ObservedAt.IsZero() || s.Report.ObservedAt.After(s.EvaluatedAt) {
		return false
	}
	return s.EvaluatedAt.Sub(s.Report.ObservedAt) <= evidenceMaxAge(s)
}

func allowedActions(s Snapshot) []types.AcceleratorAction {
	if s.Profile == nil || s.Report == nil {
		return nil
	}
	set := make(map[types.AcceleratorAction]struct{})
	for _, policy := range s.Profile.AllowedActions {
		for _, capability := range s.Report.Capabilities {
			if capability.Action != policy.Action {
				continue
			}
			for _, scope := range policy.Scopes {
				for _, reported := range capability.Scopes {
					if scope == reported {
						set[policy.Action] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]types.AcceleratorAction, 0, len(set))
	for action := range set {
		out = append(out, action)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func containsTargetDevice(report types.AgentAcceleratorReport, id string) bool {
	for _, device := range report.Devices {
		if device.ID == id {
			return true
		}
	}
	return false
}

func reasonsForProfileError(err error) []ReasonCode {
	var notReady *config.ReportNotReadyError
	if errors.As(err, &notReady) {
		return []ReasonCode{ReasonRuntimeNotReady}
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "older than max_report_age"), strings.Contains(message, "observation is in the future"):
		return []ReasonCode{ReasonEvidenceStale}
	case strings.Contains(message, "driver version"), strings.Contains(message, "runtime version"):
		return []ReasonCode{ReasonDriverUnsupported}
	case strings.Contains(message, "not allowed"), strings.Contains(message, "does not declare"), strings.Contains(message, "topology"), strings.Contains(message, "does not contain"):
		return []ReasonCode{ReasonCapabilityMissing}
	default:
		return []ReasonCode{ReasonProfileMismatch}
	}
}

// MaintenanceWindowHolds reports whether Evaluate holds the request for a
// maintenance window: one it needs is not open, or one is open that it may
// not run in. Only then does the loaded configuration's age change the
// answer, so a live adapter reads the published configuration only then.
func MaintenanceWindowHolds(s Snapshot) bool {
	s.PublishedConfigNotLoaded = false
	result := Evaluate(s)
	return result.State == StateBlocked && len(result.ReasonCodes) == 1 &&
		(result.ReasonCodes[0] == ReasonMaintenanceWindowClosed || result.ReasonCodes[0] == ReasonMaintenanceWindowOpen)
}

// maintenanceWindowReason is the reason for a request a maintenance window
// holds: the window's own, or that the configuration it was read from is not
// the published one.
func maintenanceWindowReason(s Snapshot, window ReasonCode) ReasonCode {
	if s.PublishedConfigNotLoaded {
		return ReasonConfigurationNotLoaded
	}
	return window
}

var reasonOrder = map[ReasonCode]int{
	ReasonSnapshotIncomplete:      0,
	ReasonEmergencyStopActive:     1,
	ReasonMaintenanceWindowClosed: 2,
	ReasonNodePaused:              2,
	ReasonMaintenanceWindowOpen:   2,
	ReasonConfigurationNotLoaded:  2,
	ReasonSelectorExcluded:        3,
	ReasonSharedOwnershipConflict: 4,
	ReasonIncidentConflict:        5,
	ReasonApprovalMissing:         6,
	ReasonAutonomyBudgetExhausted: 7,
	ReasonNoHealthyAgent:          8,
	ReasonEvidenceStale:           9,
	ReasonProfileMismatch:         10,
	ReasonDriverUnsupported:       11,
	ReasonCapabilityMissing:       12,
	ReasonEvidenceSourceMissing:   13,
	ReasonConfigurationChanged:    14,
	ReasonTopologyUnqualified:     15,
	ReasonResetUnavailable:        16,
	ReasonRuntimeNotReady:         17,
	ReasonNoAccelerators:          18,
	ReasonNoGPUActionAllowed:      19,
	ReasonAgentStartRefused:       20,
}

func canonicalReasons(in []ReasonCode) []ReasonCode {
	if len(in) == 0 {
		return []ReasonCode{}
	}
	set := make(map[ReasonCode]struct{}, len(in))
	for _, reason := range in {
		set[reason] = struct{}{}
	}
	out := make([]ReasonCode, 0, len(set))
	for reason := range set {
		out = append(out, reason)
	}
	sort.Slice(out, func(i, j int) bool {
		return reasonOrder[out[i]] < reasonOrder[out[j]]
	})
	return out
}

func requiredActions(reasons []ReasonCode, s Snapshot) []string {
	var out []string
	for _, reason := range reasons {
		switch reason {
		case ReasonEvidenceStale:
			if agentSeesNoGPUs(s) {
				// Fresh evidence cannot come from an agent that does not
				// see the GPUs.
				out = append(out, "check_agent_gpu_access")
			} else if staleUnderDenial(s) {
				out = append(out, "allow_node_level_actions")
			} else {
				out = append(out, "refresh_evidence")
			}
		case ReasonNoHealthyAgent:
			out = append(out, "refresh_evidence")
		case ReasonAgentStartRefused:
			if s.AgentStartRefusal == "DriverUnavailable" {
				out = append(out, "check_nvidia_driver")
			} else {
				out = append(out, "fix_host_tooling")
			}
		case ReasonEvidenceSourceMissing:
			out = append(out, "restore_required_evidence_source")
		case ReasonProfileMismatch, ReasonDriverUnsupported, ReasonCapabilityMissing, ReasonNoGPUActionAllowed:
			out = append(out, "review_runtime_profile")
		case ReasonConfigurationChanged:
			out = append(out, "review_configuration_revision")
		case ReasonMaintenanceWindowClosed:
			out = append(out, "wait_for_maintenance_window")
		case ReasonNodePaused:
			out = append(out, "unpause_node")
		case ReasonMaintenanceWindowOpen:
			out = append(out, "wait_for_maintenance_window_to_close")
		case ReasonConfigurationNotLoaded:
			out = append(out, "check_configuration_load")
		case ReasonEmergencyStopActive:
			out = append(out, "resume_automation_after_safety_review")
		case ReasonIncidentConflict, ReasonSharedOwnershipConflict:
			out = append(out, "resolve_conflicting_ownership")
		case ReasonSelectorExcluded:
			out = append(out, "adjust_declared_scope")
		case ReasonApprovalMissing:
			out = append(out, "collect_required_approval")
		case ReasonAutonomyBudgetExhausted:
			out = append(out, "wait_for_autonomy_budget")
		case ReasonTopologyUnqualified:
			out = append(out, "review_device_topology")
		case ReasonResetUnavailable:
			out = append(out, "replace_node_to_repair")
		case ReasonRuntimeNotReady:
			if denialExplanation(s) == "" {
				out = append(out, "check_node_runtime")
				break
			}
			out = append(out, "allow_node_level_actions")
			if runtimeCausesBeyondDenial(s) {
				out = append(out, "check_node_runtime")
			}
		}
	}
	return out
}

func summary(state State, reasons []ReasonCode) string {
	if len(reasons) == 0 {
		if state == StateEligible {
			return "all captured safety, identity, and evidence requirements are satisfied"
		}
		return string(state)
	}
	return fmt.Sprintf("%s: %s", state, strings.Join(reasonStrings(reasons), ", "))
}

// explanation says, for the reasons that need it, what happened and what to
// check, in the agent's terms rather than its raw output. The state tells a
// request refused for a reason from one that only observes the node.
func explanation(state State, reasons []ReasonCode, s Snapshot) string {
	if len(reasons) == 1 {
		if text := HealthCheckExplanation(reasons[0], s.Node.Name); text != "" {
			return text
		}
	}
	var out []string
	for _, reason := range reasons {
		switch reason {
		case ReasonResetUnavailable:
			text := "the GPUs on this node cannot be reset: no device reset is available for them. " +
				"KubeNeuron does not run a GPU reset here; a health check is not refused for this reason. To repair such a node, use a playbook that replaces it"
			if state == StateBlocked {
				// The request is the one refused: a simulation or a request
				// that names an accelerator action.
				text = "the GPUs on this node cannot be reset: no device reset is available for them, and this request is refused for that reason. " +
					"On such a node KubeNeuron refuses every simulation and every request that names an accelerator action. " +
					"A health check is not refused for this reason. A playbook that replaces the node is not decided here"
			}
			if denial := denialExplanation(s); denial != "" {
				// A report sent before the permission went missing may still
				// name a DCGM client.
				text += ". " + denial
			} else if s.Report != nil && resetUnavailableWithoutDCGMClient(*s.Report) {
				if s.HostToolingDisabled {
					text += ". " + defaultDCGMExplanation
				} else if s.DCGMIPathSet {
					text += ". The agent reports no DCGM client. Check that the dcgmi client exists on the node at the path set in spec.agent.hostTooling.dcgmiPath"
				} else {
					text += ". DCGM diagnostics are not set up on this node: the agent has no DCGM client. " +
						"To run them, install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
				}
			}
			out = append(out, text)
		case ReasonRuntimeNotReady:
			out = append(out, runtimeExplanation(s))
		case ReasonNodePaused:
			out = append(out, "A GPUNodeConfig pauses node "+s.Node.Name+": while it does, KubeNeuron answers Blocked for the node and starts no simulation, repair step or autonomy plan on it. To lift the pause, set paused: false in that GPUNodeConfig or delete it")
		case ReasonMaintenanceWindowOpen:
			out = append(out, "A maintenance window is open for node "+s.Node.Name+": until it closes, this request is Blocked, and KubeNeuron starts no simulation or repair step on the node and no autonomy plan that names no maintenance window")
		case ReasonConfigurationNotLoaded:
			out = append(out, "The controller has not yet loaded the published configuration, so the maintenance windows it applies to node "+s.Node.Name+" can differ from the published ones. Until it has loaded it, this request is Blocked. To check, read /api/v1/runtime-config: source_digest is what the controller loaded, published.config_digest what was published. If they stay different or source_digest is missing, look in the controller's log for a failed reload and at the Ready condition of the KubeNeuron object for a failed reconcile. Ask again when they match")
		case ReasonMaintenanceWindowClosed:
			if s.Request.Class == ActionDiagnostic {
				out = append(out, "An Extended health check runs only while a maintenance window is open for node "+s.Node.Name+", and none is open now. Send it again while one is open. A Quick health check needs no maintenance window")
			} else {
				out = append(out, "This request names maintenance windows and runs only while one of them is open for node "+s.Node.Name+"; none of them is open now. An autonomy plan names its windows in spec.guardrails.maintenanceWindows")
			}
		case ReasonSharedOwnershipConflict:
			if text := healthCheckHoldExplanation(s); text != "" {
				out = append(out, text)
			} else {
				out = append(out, "KubeNeuron did not find node "+s.Node.Name+" free for this request: an incident holds the node's repair slot, or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents")
			}
		case ReasonIncidentConflict:
			out = append(out, "An incident for node "+s.Node.Name+" is not closed: its state is not RESOLVED, EXPIRED or SUPERSEDED. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents")
		case ReasonApprovalMissing:
			out = append(out, "An approval that this request needs is not recorded. For an autonomy plan, each role the plan names must approve it after its current simulation was attached; an approval given before another simulation was attached does not count")
		case ReasonDriverUnsupported:
			if text := driverExplanation(s); text != "" {
				out = append(out, text)
			}
		case ReasonTopologyUnqualified:
			out = append(out, topologyExplanation(s))
		case ReasonProfileMismatch:
			if text := profileExplanation(s); text != "" {
				out = append(out, text)
			} else if state == StateBlocked && s.Profile != nil {
				out = append(out, "KubeNeuron could not match the agent's accelerator report for node "+s.Node.Name+" to the AcceleratorRuntimeProfile "+s.Profile.Name+" that selects it. "+
					"This happens when the report was made for a different version of the profile, when it names a different vendor, or when the profile or the report is not valid. "+
					"While that is so, this request is Blocked. If the agent's next report does not match either, check the profile and the agent log on this node")
			}
		case ReasonNoAccelerators:
			out = append(out, noAcceleratorsExplanation(s))
		case ReasonNoGPUActionAllowed:
			out = append(out, noGPUActionAllowedExplanation(s))
		case ReasonAgentStartRefused:
			out = append(out, agentStartRefusedExplanation(s))
		case ReasonNoHealthyAgent:
			switch {
			case observing(s.Request):
				if text := agentExplanation(s); text != "" {
					out = append(out, text)
				}
			case diagnosing(s.Request):
				if text := healthCheckAgentExplanation(s); text != "" {
					out = append(out, text)
				}
			}
		case ReasonEvidenceStale:
			switch {
			case JudgedAsReadiness(s) && s.Report == nil && s.FirstReportDue:
				out = append(out, "a runtime profile selects this node; its agent has not sent the first accelerator report yet. "+
					"If this does not change in a few minutes, check the agent pod on this node and its log")
			case agentSeesNoGPUs(s):
				out = append(out, unseenExplanation(s))
			case staleUnderDenial(s):
				out = append(out, denialExplanation(s))
			case s.Report != nil && s.Profile != nil && agentHealthy(s):
				out = append(out, staleReportExplanation(s))
			case agentSendsNoReport(s):
				out = append(out, "the agent on this node reports in, but it registered no GPUs and has sent no accelerator report. Check the agent log on this node")
			}
		case ReasonSnapshotIncomplete:
			if noCurrentRecord(s) {
				out = append(out, "KubeNeuron has no current record of node "+s.Node.Name+": the cluster lists it, but no KubeNeuron agent has registered from it since it joined the cluster. "+
					"Until one does, KubeNeuron assesses nothing on this node. Check the agent Pod on the node: kubectl -n <namespace> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName="+s.Node.Name+
					" (<namespace> is the namespace the KubeNeuron agents run in)")
			}
		}
	}
	return strings.Join(out, ". ")
}

// agentSendsNoReport reports whether a request judged as readiness finds no
// report on a node whose agent reports in and registered no GPU, where the
// builder found out nothing about the node's accelerators: the Kubernetes
// Node shows an accelerator that is not NVIDIA's, or it could not be read.
func agentSendsNoReport(s Snapshot) bool {
	return JudgedAsReadiness(s) && s.Report == nil && agentHealthy(s) && len(s.Node.GPUs) == 0 &&
		s.AcceleratorPresence == "" && !s.FirstReportDue
}

// noCurrentRecord reports whether the snapshot names a node and carries
// neither a UID for it nor an agent heartbeat: the builder captures that for
// a node the cluster lists and from which no agent registered since it
// joined the cluster. An agent registration without a UID (the panel demo's
// stand-in authenticator gives none) is not such a node.
func noCurrentRecord(s Snapshot) bool {
	return !s.EvaluatedAt.IsZero() && strings.TrimSpace(s.Node.Name) != "" && strings.TrimSpace(s.Node.UID) == "" &&
		s.Node.AgentLastSeen.IsZero()
}

// staleUnderDenial reports whether the stale report of a node that a profile
// selects, from an agent that still reports in, comes with a permission that
// the operator reports missing for node-level actions: without the host
// tooling mounts the agent may send no newer report, and only the permission
// gets it one.
func staleUnderDenial(s Snapshot) bool {
	return s.Report != nil && s.Profile != nil && agentHealthy(s) && denialExplanation(s) != ""
}

// staleReportExplanation says how old the node's last accelerator report is,
// for an agent that still reports in on a node that a profile selects: only
// there does the agent send reports.
func staleReportExplanation(s Snapshot) string {
	at := s.Report.ObservedAt.UTC().Format(time.RFC3339)
	if s.Report.ObservedAt.After(s.EvaluatedAt) {
		return "the last accelerator report from this node's agent is dated " + at + ", later than the controller's clock. Check the clock on this node"
	}
	maxAge := evidenceMaxAge(s)
	if s.Profile != nil && s.Profile.MaxReportAge.Std() > 0 && s.Profile.MaxReportAge.Std() < maxAge {
		maxAge = s.Profile.MaxReportAge.Std()
	}
	return "the last accelerator report from this node's agent is from " + at + ", older than " + spoken.Duration(maxAge) +
		". The agent still reports in, but has sent no newer accelerator report. Check the agent log on this node"
}

// agentSeesNoGPUs reports whether a request judged as readiness finds no
// report on a node that shows NVIDIA GPUs and whose agent registered none.
func agentSeesNoGPUs(s Snapshot) bool {
	return JudgedAsReadiness(s) && s.Report == nil && s.AcceleratorPresence == AcceleratorPresenceUnseen
}

// unseenExplanation says that the agent does not see the node's NVIDIA GPUs
// and, where the agent DaemonSet says, why, in the words of the GPUVisibility
// condition and kubeneuronctl status.
func unseenExplanation(s Snapshot) string {
	const unseen = "this node shows NVIDIA GPUs, but its agent registered none and has sent no accelerator report. "
	switch s.GPUVisibilityReason {
	case "HostToolingNotConfigured", "RuntimeDidNotExposeGPUs", "DeviceAccessDisabled":
		return unseen + strings.TrimSuffix(inventory.DiagnosticMessage(s.GPUVisibilityReason), ".")
	}
	if denial := denialExplanation(s); denial != "" {
		return unseen + strings.TrimSuffix(denial, ".")
	}
	return unseen + "Check how the agent reads the GPUs (spec.agent.deviceAccess, and spec.agent.hostTooling with node-level actions; " +
		"see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset) and the agent log on this node"
}

// noAcceleratorsExplanation says that no GPU was detected on the node and,
// where its agent no longer reports, when it last did.
func noAcceleratorsExplanation(s Snapshot) string {
	if agentHealthy(s) {
		return "no GPUs detected on this node: its agent reports none, and the node advertises no accelerator resources or labels, " +
			"so there is nothing to assess here. If the node has a GPU, check that its driver and device plugin are installed"
	}
	return "no GPUs detected on this node: when its agent last reported, at " + s.Node.AgentLastSeen.UTC().Format(time.RFC3339) +
		", it found none, and the node advertises no accelerator resources or labels, so there is nothing to assess here. " +
		"No KubeNeuron agent has reported from this node since then. If you did not remove the agent on purpose, check the agent pod on this node"
}

// noGPUActionAllowedExplanation says that the node's profile allows none of the
// actions that its agent reports and, where the agent reports that it can
// reset the node's GPUs and the profile lists no reset, how to allow one. An
// agent that reports no action at all is named instead of the profile. Where
// the profile has node-level entries, it says that they are checked when a
// playbook starts, not here.
func noGPUActionAllowedExplanation(s Snapshot) string {
	if len(s.Report.Capabilities) == 0 {
		return "the agent on this node reports no GPU action, so KubeNeuron runs no GPU reset here"
	}
	text := "the runtime profile " + s.Profile.Name +
		" allows none of the GPU actions that the agent reports on this node, so KubeNeuron runs no GPU reset here"
	if names := nodeLevelEntries(s.Profile.AllowedActions); len(names) > 0 {
		text += ". Its node-level entries (" + strings.Join(names, ", ") +
			") are not part of this check: they are checked when a playbook starts"
	}
	if slices.ContainsFunc(s.Profile.AllowedActions, func(policy config.AcceleratorActionPolicy) bool {
		return policy.Action == types.AcceleratorActionResetDevice
	}) {
		return text
	}
	for _, capability := range s.Report.Capabilities {
		if capability.Action == types.AcceleratorActionResetDevice &&
			slices.Contains(capability.Scopes, types.AcceleratorScopePhysicalDevice) {
			return text + `. To allow a GPU reset, add an entry with action reset-device to spec.allowedActions of the profile; ` +
				`see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`
		}
	}
	return text
}

// NodeStepAction reports whether action is one that a playbook step needs on
// a node at scope node: cordon, drain, eviction, the stop of the accelerator
// stack, reboot and replacement. The controller checks these when a playbook
// starts; its table of step actions is pinned to this list by a test.
func NodeStepAction(action types.AcceleratorAction) bool {
	switch action {
	case types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads,
		types.AcceleratorActionRestartRuntime, types.AcceleratorActionRebootNode,
		types.AcceleratorActionReplaceNode:
		return true
	default:
		return false
	}
}

// nodeLevelEntries names, in the profile's order, the actions of the entries
// that allow a node step action at scope node. A valid profile lists an action
// at a scope once.
func nodeLevelEntries(policies []config.AcceleratorActionPolicy) []string {
	var names []string
	for _, policy := range policies {
		if NodeStepAction(policy.Action) && slices.Contains(policy.Scopes, types.AcceleratorScopeNode) {
			names = append(names, string(policy.Action))
		}
	}
	return names
}

// agentStartRefusedExplanation says why the agent on the node does not
// start and what to check, from AgentStartRefusal, and nothing for any other
// value. The text is the code's, never the agent's own output.
func agentStartRefusedExplanation(s Snapshot) string {
	cause := inventory.StartRefusalCause(s.AgentStartRefusal)
	if cause == "" {
		return ""
	}
	return "the agent on this node does not start: " + cause + ". " + agentStartRefusedSteps + inventory.StartRefusalAdvice(s.AgentStartRefusal)
}

// agentStartRefusedSteps says what a node whose agent does not start keeps
// from KubeNeuron.
const agentStartRefusedSteps = "KubeNeuron runs no step on this node that needs the agent. "

// agentExplanation says that no agent runs on the node, or since when the
// one that does has not reported. A selector that no longer selects the node
// takes its agent off, and leaves no agent pod to check. The snapshot does
// not say whether spec.agent.nodeSelector still selects the node, so the
// text names that cause before the agent pod. A last report later than the
// evaluation time gets no text: "has not reported since" would name a time
// still to come.
func agentExplanation(s Snapshot) string {
	if s.Node.AgentLastSeen.After(s.EvaluatedAt) {
		return ""
	}
	if s.Node.AgentLastSeen.IsZero() {
		return "no KubeNeuron agent runs on this node. Check that the agent DaemonSet has a pod on it: " +
			"its node selector and tolerations decide where the agent runs"
	}
	return "the agent on this node has not reported since " + s.Node.AgentLastSeen.UTC().Format(time.RFC3339) +
		". If spec.agent.nodeSelector no longer selects this node, no agent runs on it: make the selector match its labels to watch it again. " +
		"Otherwise, check the agent pod on this node and its log"
}

// healthCheckAgentExplanation says, for a Quick or Extended health check,
// that the node's agent never reported or since when it has not, so the check
// cannot run there. A last report later than the evaluation time gets no
// text: "has not reported since" would name a time still to come.
func healthCheckAgentExplanation(s Snapshot) string {
	if s.Node.AgentLastSeen.After(s.EvaluatedAt) {
		return ""
	}
	const rest = ", so a Quick or Extended health check cannot run there. " +
		"A Passive check still completes: it records what KubeNeuron already knows about the node. "
	if s.Node.AgentLastSeen.IsZero() {
		return "No agent has reported from node " + s.Node.Name + rest +
			"To see when the node's agent last reported: kubeneuronctl nodes, column AGENT LAST SEEN"
	}
	return "The agent on node " + s.Node.Name + " has not reported since " + s.Node.AgentLastSeen.UTC().Format(time.RFC3339) + rest +
		"To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN"
}

// profileExplanation says why no profile applies to a node where the builder
// says that no profile, or more than one, selects it, and nothing otherwise.
func profileExplanation(s Snapshot) string {
	if s.Profile != nil {
		return ""
	}
	switch s.ProfileSelection {
	case ProfileSelectionNone:
		return "no AcceleratorRuntimeProfile selects this node, so KubeNeuron runs no GPU reset and no DCGM diagnostic on it. " +
			"Observation and node replacement do not need a profile. " +
			`To allow those actions, create an AcceleratorRuntimeProfile that selects the node; see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`
	case ProfileSelectionAmbiguous:
		return "more than one AcceleratorRuntimeProfile selects this node, so KubeNeuron applies none. " +
			"Change their selectors so that only one selects it"
	}
	return ""
}

// driverExplanation names the driver or runtime version that the node's
// report gives and the one its profile names, where they differ, and nothing
// otherwise.
func driverExplanation(s Snapshot) string {
	if s.Report == nil || s.Profile == nil {
		return ""
	}
	const until = "Until they match, KubeNeuron runs no GPU reset and no DCGM diagnostic on this node. "
	switch {
	case s.Report.DriverVersion != s.Profile.DriverVersion:
		return fmt.Sprintf("the agent reports NVIDIA driver %s on this node, and the AcceleratorRuntimeProfile %s names driver %s. "+until+
			"If the node runs the driver you want, set spec.driverVersion of the profile to it; otherwise install the driver the profile names",
			reported(s.Report.DriverVersion), s.Profile.Name, s.Profile.DriverVersion)
	case !config.RuntimeVersionSatisfies(s.Report.RuntimeVersion, s.Profile.RuntimeVersion):
		return fmt.Sprintf("the agent reports runtime %s on this node, and the AcceleratorRuntimeProfile %s names runtime %s. "+until+
			"If the node runs the runtime you want, set spec.runtimeVersion of the profile to it; otherwise install the runtime the profile names",
			reported(s.Report.RuntimeVersion), s.Profile.Name, s.Profile.RuntimeVersion)
	}
	return ""
}

// reported is a version as the agent reported it, or says that it reported
// none.
func reported(version string) string {
	if strings.TrimSpace(version) == "" {
		return "(none)"
	}
	return version
}

const defaultDCGMExplanation = "DCGM diagnostics are not set up on this node: the agent has no DCGM client. To run them, allow node-level actions and set host tooling with a dcgmi client: see docs/install.md#allow-node-level-actions-on-a-cloud-cluster"

// denialExplanation is the text of the permission that the operator reports
// missing for node-level actions, as status says it, or "" without one. For
// an agent without a DCGM client it takes the place of the text on DCGM: the
// agent runs without the host tooling mounts.
func denialExplanation(s Snapshot) string {
	if s.NodeLevelDenial == "" {
		return ""
	}
	return inventory.DiagnosticMessage(s.NodeLevelDenial)
}

// runtimeExplanation says why the runtime is not confirmed. Where the agent
// has no DCGM client and the report gives no other reason, it says what that
// withholds and how to give the agent one, or which permission keeps the host
// tooling from it; otherwise it names the report's causes and what to check.
func runtimeExplanation(s Snapshot) string {
	// Without the permission the agent has no DCGM client, whatever a report
	// sent before says, and may have sent no report since. A report that
	// names other causes still says them, after the permission.
	if denial := denialExplanation(s); denial != "" {
		if runtimeCausesBeyondDenial(s) {
			return denial + ". " + runtimeCausesExplanation(s)
		}
		return denial
	}
	if s.Report != nil && onlyWithoutDCGMClient(*s.Report) {
		if s.HostToolingDisabled {
			return defaultDCGMExplanation
		}
		if s.DCGMIPathSet {
			return "The agent reports no DCGM client. Check that the dcgmi client exists on the node at the path set in spec.agent.hostTooling.dcgmiPath"
		}
		switch {
		case diagnosing(s.Request):
			return "the DCGM diagnostic cannot run on this node: the agent has no DCGM client. " +
				"Install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
		case !resetUnavailableNamed(*s.Report):
			return "KubeNeuron runs no GPU reset on this node: the agent has no DCGM client, so the runtime is not confirmed. " +
				"Install DCGM on the node and set spec.agent.hostTooling.dcgmiPath to its dcgmi client"
		}
	}
	return runtimeCausesExplanation(s)
}

// DCGMClientCheck is shared by readiness and diagnostic handover.
const DCGMClientCheck = "Check that spec.agent.hostTooling.dcgmiPath names a dcgmi client that runs on this node, " +
	"and that every library it loads is in a directory listed in spec.agent.hostTooling.libDirs. Check the agent log for the probe error."

// runtimeCausesExplanation names the causes the report gives for a runtime
// that is not confirmed and what to check.
func runtimeCausesExplanation(s Snapshot) string {
	if s.Report != nil && slices.ContainsFunc(s.Report.ReadinessReasons, types.DCGMClientNotStarted) {
		return fmt.Sprintf("the agent could not confirm the GPU runtime on this node: %s. %s", notReadyCauses(s.Report), DCGMClientCheck)
	}
	return fmt.Sprintf("the agent could not confirm the GPU runtime on this node: %s. "+
		"Check that the driver and DCGM on the node are the ones the node's AcceleratorRuntimeProfile names, then run kubeneuronctl health %s",
		notReadyCauses(s.Report), s.Node.Name)
}

// runtimeCausesBeyondDenial reports whether, under a denied node-level
// permission, the node's report gives causes for a runtime that is not
// confirmed beyond the missing DCGM client the denial explains. A diagnostic
// is refused for the denial alone, whatever the report says.
func runtimeCausesBeyondDenial(s Snapshot) bool {
	return !diagnosing(s.Request) && s.Report != nil && s.Report.Readiness != types.AcceleratorReadinessReady &&
		!onlyWithoutDCGMClient(*s.Report)
}

// onlyWithoutDCGMClient reports whether a degraded report says that the agent
// has no DCGM client and gives no reason beyond what follows from it and GPUs
// that cannot be reset.
func onlyWithoutDCGMClient(report types.AgentAcceleratorReport) bool {
	if report.Readiness != types.AcceleratorReadinessDegraded || !types.NoDCGMClient(report.ReadinessReasons) {
		return false
	}
	for _, reason := range report.ReadinessReasons {
		switch {
		case types.ResetUnavailable(reason), reason == types.ReasonDCGMNotAvailable,
			reason == types.ReasonDCGMAttestationUnavailable, reason == types.ReasonRuntimeNotAttested:
		default:
			return false
		}
	}
	return true
}

func resetUnavailableNamed(report types.AgentAcceleratorReport) bool {
	for _, reason := range report.ReadinessReasons {
		if types.ResetUnavailable(reason) {
			return true
		}
	}
	return false
}

// topologyExplanation says why the device topology withholds the action: on a
// report that is not ready, from the agent's verdict, and on a ready report,
// from the classifier's reasons.
func topologyExplanation(s Snapshot) string {
	if s.Report == nil || s.Report.Readiness != types.AcceleratorReadinessReady || s.Topology == nil {
		return "the GPUs on this node are partitioned or shared, or the agent could not tell how they are divided, " +
			"so KubeNeuron runs no GPU reset and no diagnostic here. To see what the agent found, run kubeneuronctl nodes topology " + s.Node.Name
	}
	causes, shared := topologyCauses(s.Topology.Reasons)
	if shared {
		return fmt.Sprintf("KubeNeuron does not reset this GPU as a whole device: it is partitioned or shared (%s), "+
			"and such a reset would hit every workload on it. To see how the GPU is divided, run kubeneuronctl nodes topology %s", causes, s.Node.Name)
	}
	if causes != "" {
		causes = " (" + causes + ")"
	}
	return fmt.Sprintf("KubeNeuron does not reset this GPU as a whole device: it could not tell how the GPU is divided%s. "+
		"To see what it found, run kubeneuronctl nodes topology %s", causes, s.Node.Name)
}

// topologyWords puts the classifier's reasons in KubeNeuron's words.
// ReasonTopologyUnknown has none: "it could not tell how the GPU is divided"
// already says it.
var topologyWords = map[topology.ReasonCode]string{
	topology.ReasonMigPartitioned:           "MIG",
	topology.ReasonTimeSliced:               "time-slicing",
	topology.ReasonDraManaged:               "Dynamic Resource Allocation",
	topology.ReasonMixedTopology:            "more than one of MIG, time-slicing and Dynamic Resource Allocation",
	topology.ReasonReplicasLabelInvalid:     "the node's " + topology.LabelGPUReplicas + " label is not valid",
	topology.ReasonMigStrategyLabelInvalid:  "the node's " + topology.LabelMIGStrategy + " label is not valid",
	topology.ReasonDraObservationInvalid:    "the Dynamic Resource Allocation objects seen for the node are not consistent",
	topology.ReasonWholeDeviceCountMismatch: "the agent's report and the node's " + topology.ResourceWholeGPU + " resource disagree on the number of GPUs",
	topology.ReasonReportMissing:            "there is no report from the agent",
	topology.ReasonReportStale:              "the agent's report is out of date",
	topology.ReasonReportNotReady:           "the agent's report is not ready",
	topology.ReasonReportNoPhysicalDevices:  "the agent's report lists no physical GPU",
	topology.ReasonNoAccelerators:           "no accelerator was detected on the node",
}

// topologyCauses puts the classifier's reasons in KubeNeuron's words, and
// says whether every one of them is a partition or a sharing of the GPU.
func topologyCauses(reasons []topology.ReasonCode) (string, bool) {
	shared := len(reasons) > 0
	var causes []string
	for _, reason := range reasons {
		switch reason {
		case topology.ReasonMigPartitioned, topology.ReasonTimeSliced, topology.ReasonDraManaged, topology.ReasonMixedTopology:
		default:
			shared = false
		}
		if reason == topology.ReasonTopologyUnknown {
			continue
		}
		if word, ok := topologyWords[reason]; ok {
			causes = append(causes, word)
		} else {
			causes = append(causes, string(reason))
		}
	}
	return strings.Join(causes, "; "), shared
}

// notReadyCauses puts a report's readiness reasons in KubeNeuron's words.
func notReadyCauses(report *types.AgentAcceleratorReport) string {
	if report == nil {
		return "there is no report"
	}
	var causes []string
	add := func(cause string) {
		for _, have := range causes {
			if have == cause {
				return
			}
		}
		causes = append(causes, cause)
	}
	if report.Readiness == types.AcceleratorReadinessNotReady {
		add("the agent reports the runtime not ready")
	}
	startFailed := slices.ContainsFunc(report.ReadinessReasons, types.DCGMClientNotStarted)
	noClient := types.NoDCGMClient(report.ReadinessReasons)
	for _, reason := range report.ReadinessReasons {
		switch {
		case startFailed && (types.DCGMNotAvailable(reason) || reason == types.ReasonRuntimeNotAttested):
			add("the agent's DCGM client did not start")
		case types.DCGMNotAvailable(reason) && noClient:
			add("the agent has no DCGM client")
		case types.DCGMNotAvailable(reason):
			add("DCGM does not answer the agent")
		case types.ResetUnavailable(reason):
			add("the GPUs cannot be reset")
		default:
			add("the agent gives another reason, shown by kubeneuronctl health")
		}
	}
	if len(causes) == 0 {
		return "the agent gives no reason"
	}
	return strings.Join(causes, "; ")
}

func reasonStrings(reasons []ReasonCode) []string {
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		out = append(out, string(r))
	}
	return out
}

func reportEvidence(report types.AgentAcceleratorReport) EvidenceRef {
	blob, _ := json.Marshal(report)
	digest := sha256.Sum256(blob)
	return EvidenceRef{
		Source:     "accelerator-report/" + string(report.Vendor),
		ID:         report.Node + "/" + string(report.Vendor),
		ObservedAt: report.ObservedAt.UTC(),
		Digest:     "sha256:" + hex.EncodeToString(digest[:]),
	}
}

func hasEvidenceSource(refs []EvidenceRef, source string) bool {
	for _, ref := range refs {
		if ref.Source == source {
			return true
		}
	}
	return false
}

func missingEvidenceSources(snapshot Snapshot) []string {
	if len(snapshot.RequiredEvidenceSources) == 0 {
		return nil
	}
	missing := make([]string, 0)
	for _, source := range snapshot.RequiredEvidenceSources {
		source = strings.ToLower(strings.TrimSpace(source))
		if source != "" && !evidenceSourceFresh(snapshot, source) {
			missing = append(missing, source)
		}
	}
	sort.Strings(missing)
	return missing
}

// evidenceSourceFresh refuses to turn a bare source name into authority. A
// required source must carry a timestamped evidence ref (or be one of the two
// legacy facts with an explicit timestamp on Snapshot itself). This lets an
// autonomy plan distinguish “DCGM was configured” from “a fresh DCGM-backed
// capability fact was captured for this decision.”
func evidenceSourceFresh(snapshot Snapshot, source string) bool {
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "agent" && agentHealthy(snapshot) {
		return true
	}
	if snapshot.Report != nil && source == "accelerator-report/"+string(snapshot.Report.Vendor) && reportFresh(snapshot) {
		return true
	}
	maxAge := evidenceMaxAge(snapshot)
	for _, ref := range snapshot.EvidenceRefs {
		if strings.ToLower(strings.TrimSpace(ref.Source)) != source || ref.ObservedAt.IsZero() || ref.ObservedAt.After(snapshot.EvaluatedAt) {
			continue
		}
		if snapshot.EvaluatedAt.Sub(ref.ObservedAt) <= maxAge {
			return true
		}
	}
	return false
}

// ConfigDigest returns the stable digest of a selected runtime profile.  Live
// callers normally pass the digest of their complete effective configuration;
// this fallback keeps standalone previews and tests explicit and deterministic.
// Autonomy plans and their approvals are bound to it, so it encodes the
// profile as digestProfile, not with the profile's own JSON keys: renaming
// those must not change a digest.
func ConfigDigest(profile *config.AcceleratorRuntimeProfile) string {
	if profile == nil {
		return ""
	}
	blob, _ := json.Marshal(newDigestProfile(*profile))
	digest := sha256.Sum256(blob)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// digestProfile is a runtime profile as ConfigDigest encodes it: the fields of
// config.AcceleratorRuntimeProfile in their order, keyed by their Go names, as
// encoding/json wrote the profile before it had JSON keys of its own.
// TestConfigDigestCoversEveryProfileField fails when the profile gains a field
// that is not here.
type digestProfile struct {
	Name              string
	NodeSelector      map[string]string
	Vendor            types.AcceleratorVendor
	ProfileDigest     string
	DriverVersion     string
	RuntimeVersion    string
	ProfileUID        string
	ProfileGeneration int64
	MaxReportAge      config.Duration
	AllowedActions    []digestActionPolicy
}

// digestActionPolicy is config.AcceleratorActionPolicy without its JSON keys.
type digestActionPolicy struct {
	Action                               types.AcceleratorAction
	Scopes                               []types.AcceleratorTargetScope
	RequireVerifiedUnpartitionedTopology bool
}

func newDigestProfile(p config.AcceleratorRuntimeProfile) digestProfile {
	out := digestProfile{
		Name: p.Name, NodeSelector: p.NodeSelector, Vendor: p.Vendor, ProfileDigest: p.ProfileDigest,
		DriverVersion: p.DriverVersion, RuntimeVersion: p.RuntimeVersion,
		ProfileUID: p.ProfileUID, ProfileGeneration: p.ProfileGeneration, MaxReportAge: p.MaxReportAge,
	}
	if p.AllowedActions != nil {
		out.AllowedActions = make([]digestActionPolicy, len(p.AllowedActions))
		for i, action := range p.AllowedActions {
			out.AllowedActions[i] = digestActionPolicy(action)
		}
	}
	return out
}
