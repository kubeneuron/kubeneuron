// SPDX-License-Identifier: Apache-2.0

// Package metrics exposes the controller's Prometheus instrumentation. All
// series carry the kubeneuron_ prefix; scraping is served on the public
// listener at /metrics (no node secrets appear in label values).
package metrics

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var (
	AgentAuthLiveGets = promauto.NewCounterVec(prometheus.CounterOpts{Name: "kubeneuron_agent_auth_live_gets_total", Help: "Agent authentication object reads sent to the Kubernetes API: cache fallbacks, and fresh reads of an agent Pod the cache shows Pending."}, []string{"resource"})

	// SignalsTotal counts normalized signals entering the incident pipeline.
	SignalsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_signals_total",
		Help: "Normalized signals ingested, by source and problem class.",
	}, []string{"source", "class"})

	// SignalsDropped counts signals lost to ingest-queue overflow.
	SignalsDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_signals_dropped_total",
		Help: "Signals dropped because the ingest queue was full.",
	})

	// DuplicateEvents counts at-least-once replays rejected by event ID.
	DuplicateEvents = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_events_duplicate_total",
		Help: "Agent events ignored as replay duplicates.",
	})

	// IncidentsOpened counts incident creation by class.
	IncidentsOpened = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_incidents_opened_total",
		Help: "Incidents opened, by problem class.",
	}, []string{"class"})

	// IncidentEvidence counts opened incidents by the evidence recorded for
	// them: fault location, vendor software state and network resource. A
	// signal that could not be read counts as unknown, never as ok.
	IncidentEvidence = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_incident_evidence_total",
		Help: "Incidents opened, by problem class, fault location, vendor software state and network resource state; an unread signal counts as unknown.",
	}, []string{"class", "location", "software", "network"})

	// StepsExecuted counts playbook step outcomes.
	StepsExecuted = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_steps_total",
		Help: "Playbook steps executed, by outcome (ok, failed, dry_run).",
	}, []string{"outcome"})

	// GateDenials counts safety-gate refusals (pause, cooldown, concurrency).
	GateDenials = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_gate_denials_total",
		Help: "Step attempts denied by the safety gate; a held step counts on every retry.",
	})

	// EscalationsTotal counts ladder escalations.
	EscalationsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_escalations_total",
		Help: "Playbook escalations after a failed step or verification, or a rung refused before it ran.",
	})

	// StackRestoreFailures counts failed attempts by the accelerator-stack
	// janitor to restore a quiesced node's monitoring. A growing rate means a
	// node's GPU monitoring is staying down and its agent needs attention;
	// the once-only stuck-restore notification names the node.
	StackRestoreFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_stack_restore_failures_total",
		Help: "Failed accelerator-stack restore attempts by the janitor.",
	})

	// --- Recovery outcome: what the fleet got back -------------------------
	//
	// These three answer the question an operator's budget holder asks:
	// how much accelerator capacity was degraded, how much of it came back,
	// and how much of that needed a human. Everything else in this file is
	// process telemetry; this block is the outcome.

	// IncidentDuration measures wall time from open to the terminal state per
	// incident — KubeNeuron's MTTR — observed once, on that transition. An
	// incident parked in NEEDS_HUMAN is observed only when it ends; a dry-run
	// incident, or one that ends while dry-run is on, never is. Labelled by
	// how it ended (resolved, expired or superseded), because "resolved in 4
	// minutes" and "expired after 4 hours" are different stories that a
	// single average would blend into nonsense.
	IncidentDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "kubeneuron_incident_duration_seconds",
		Help: "Wall time from incident open to its terminal state, by class and outcome.",
		// 30s to ~9h: fast automated recoveries at the bottom, approval
		// waits (12h default TTL) spilling into the top bucket.
		Buckets: []float64{30, 60, 300, 900, 1800, 3600, 7200, 14400, 32400},
	}, []string{"class", "outcome"})

	// ReplacementOverlapSeconds measures how long an add-first successor and
	// the node it replaces ran side by side: from the successor's acceptance
	// to the end of its operation. Both are billed for that time. Labelled by
	// provider, pool and how the operation ended; never by workload.
	ReplacementOverlapSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kubeneuron_replacement_overlap_seconds",
		Help:    "Time from an add-first successor's acceptance to the end of its operation, by provider, pool and outcome.",
		Buckets: []float64{60, 300, 900, 1800, 3600, 7200, 14400, 43200},
	}, []string{"provider", "pool", "outcome"})

	// IncidentsRecovered counts incidents that the controller resolved from
	// VERIFYING and whose history records a live remediation step, split by
	// whether a human decision was needed. unattended="true" is the
	// automation's actual yield: degradation the fleet absorbed without
	// waking anybody.
	IncidentsRecovered = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_incidents_recovered_total",
		Help: "Incidents the controller resolved from VERIFYING with a recorded live remediation step, by class and whether they needed a human decision.",
	}, []string{"class", "unattended"})

	// DegradedGPUSeconds accumulates GPU-seconds spent under an incident that
	// REACHED A TERMINAL STATE, labelled by how it ended. It is deliberately
	// NOT called "unavailable": a degraded GPU may still have been serving.
	// Divide by 3600 for GPU-hours; the outcome="resolved" share also
	// holds incidents closed by a person or without a remediation step.
	//
	// "Terminal" is load-bearing and is the one thing to understand before
	// reading this series. It is recorded exactly once, when the incident
	// resolves or expires, so a park/unpark cycle cannot charge the same time
	// twice — and so an incident sitting in NEEDS_HUMAN contributes NOTHING
	// here until somebody closes it. That population is the fleet's worst
	// capacity loss, so read this counter beside kubeneuron_degraded_gpus,
	// which is the scrape-time gauge of what is degraded right now, including
	// everything a human still owns. `kubeneuronctl report` answers the
	// windowed version of the same question from the incident store and does
	// charge parked incidents.
	DegradedGPUSeconds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_degraded_gpu_seconds_total",
		Help: "GPU-seconds charged when an incident reached a terminal state, by class and outcome (resolved includes incidents closed by a person or without a remediation step). Parked incidents are counted by kubeneuron_degraded_gpus until they close.",
	}, []string{"class", "outcome"})

	// DegradedAcceleratorSeconds is DegradedGPUSeconds per accelerator
	// resource, in each resource's own device: GPU-seconds for nvidia.com/gpu
	// and amd.com/gpu, TPU chip-seconds for google.com/tpu, AWS Neuron
	// device-seconds for aws.amazon.com/neuron and aws.amazon.com/neurondevice. Charged on the same terminal
	// transition, with the devices the incident recorded when it opened; an
	// incident that recorded none is not charged here, because its count is
	// not known. Never sum across resources: the units differ.
	DegradedAcceleratorSeconds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_degraded_accelerator_seconds_total",
		Help: "Device-seconds charged when an incident reached a terminal state, by class, outcome and accelerator resource, in that resource's own device. Incidents with no recorded device count are in kubeneuron_degraded_node_seconds_device_count_unknown_total. Keep the resource label when aggregating: each resource counts time in its own device unit.",
	}, []string{"class", "outcome", "resource"})

	// DegradedNodeSecondsDeviceCountUnknown is the rest of the incidents
	// DegradedAcceleratorSeconds leaves out: those that recorded no device
	// count, charged in node-seconds on the same terminal transition, the
	// node-hours block of the report.
	DegradedNodeSecondsDeviceCountUnknown = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_degraded_node_seconds_device_count_unknown_total",
		Help: "Node-seconds charged when an incident with no recorded device count reached a terminal state, by class and outcome. No device count is guessed.",
	}, []string{"class", "outcome"})

	// --- Protection: what the fleet did NOT lose ---------------------------
	//
	// Sibling of the recovery-outcome block above, and outcome rather than
	// process telemetry for the same reason: the system protects workloads
	// constantly — evicting GPU pods ahead of a destructive step, refusing a
	// reset while the device is busy, holding for a maintenance window,
	// blocking on a concurrency cap — and until these two series none of it
	// was countable. The number of times automation chose NOT to disrupt is
	// the protection story; without it, a platform team can only see the
	// disruptions that did happen.

	// WorkloadsEvicted counts GPU workloads moved off a node ahead of a
	// destructive step, by the problem class that caused it. reason is the
	// incident's class rather than the step name: "which faults cost us
	// evictions" is the question a capacity owner asks, and the step is always
	// the same one.
	//
	// There is deliberately no node label. Node names are not a bounded set in
	// a KubeNeuron fleet — this control plane REPLACES nodes, so every
	// ReplaceNode mints a name that never appears again, and a cluster
	// autoscaler mints more. A per-node series would grow for the life of the
	// process and never shrink, which is the classic way a metric takes the
	// monitoring stack down at the moment the fleet is busiest. Which node was
	// evicted is recorded where it can be queried without unbounded retention
	// cost: the incident record and its audit trail.
	WorkloadsEvicted = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_workloads_evicted_total",
		Help: "GPU workloads evicted by an evict_gpu_workload step, by problem class; a drain's evictions are not counted.",
	}, []string{"reason"})

	// ForcedUnmanagedEvictions counts pods destroyed by a drain that was told
	// to proceed anyway — pods with no controller, which nothing recreates.
	//
	// Separate from WorkloadsEvicted because it is a different event. An
	// ordinary eviction moves work; this one ends it, and the pods it ends are
	// typically somebody's `kubectl run` or the debug shell an engineer left
	// open on the node that is failing. A platform team should be able to see
	// that this ever happens without reading the audit trail, and to alert if
	// it starts happening often — a playbook with force set on the wrong rung
	// looks exactly like a healthy fleet until somebody asks where their job
	// went.
	//
	// No node label, for the reason given above WorkloadsEvicted.
	ForcedUnmanagedEvictions = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_forced_unmanaged_evictions_total",
		Help: "Pods with no controller destroyed by a forced drain; nothing recreates these.",
	})

	// DestructiveStepsDeferred counts the times a guard stopped a destructive
	// step, or held one back to wait for checkpoints (DeferCheckpointWait), by
	// why. Use the Defer* constants below — the label set is closed, so a new
	// deferral path adds a named constant rather than an ad-hoc string.
	//
	// It counts DECISIONS, not incidents: a hold that persists (a maintenance
	// window, a paused node) is re-decided on every reconcile pass and counts
	// again each time, so rate() reads as "how much protection is currently in
	// force" while a one-shot refusal appears once. Deduplicating per incident
	// would need in-memory state that a controller restart leaks.
	//
	// Dry-run incidents and playbooks with no disruptive rung are deliberately
	// excluded by the caller: neither was ever going to touch a workload, and
	// counting them would inflate the protection story with events that risked
	// nothing.
	DestructiveStepsDeferred = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_destructive_steps_deferred_total",
		Help: "Times a guard stopped a destructive playbook step, or held one back to wait for checkpoints (checkpoint_wait), by guard.",
	}, []string{"reason"})

	// CheckpointRequests counts checkpoint coordination outcomes, one per
	// workload a request went out to, plus one `skipped` per disruption step
	// where no request went out at all. The label set is closed: use the
	// checkpoint.Outcome constants (acknowledged, exited, expired, unreachable,
	// skipped), never an ad-hoc string.
	//
	// acknowledged / (acknowledged + expired) is the number that proves the
	// feature works: the share of coordinated disruptions where a job was told
	// and said "done" before anything was killed. exited is kept separate
	// because it also covers a job that simply crashed.
	//
	// No node, pod or incident label, for the reason given above
	// WorkloadsEvicted: those sets are unbounded, and which workload was asked
	// is recorded on the incident's audit trail.
	CheckpointRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_checkpoint_requests_total",
		Help: "Checkpoint coordination outcomes by workload (acknowledged, exited, expired, unreachable) or per step when nothing was requested (skipped).",
	}, []string{"outcome"})
	// CloudInterruptions counts interruptions the cloud announced and what
	// came of the checkpoint warning: announced, warned, no-jobs, not-asked,
	// checkpointed-in-time, missed, unknown, ended; and, for a queue, foreign
	// (another cluster's instance) and unrecognised. Pool and instance type stay out
	// of the labels.
	CloudInterruptions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_cloud_interruptions_total",
		Help: "Cloud interruption notices by provider and kind, by outcome: the notice's lifecycle, the interruption queue's handling and the checkpoint warning's result.",
	}, []string{"provider", "kind", "outcome"})

	// CheckpointAdvisories counts advisory outcomes at approval park: one
	// stamped/unreachable per eligible workload the round tried to notify,
	// one withdrawn per notice withdrawn when the round ended without its
	// disruption, and one skipped per round that sent nothing at all. The
	// label set is closed (checkpoint.AdvisoryOutcomes) and carries no node,
	// pod, namespace or incident; which Pods were notified is on the
	// incident's audit trail.
	CheckpointAdvisories = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_checkpoint_advisories_total",
		Help: "Checkpoint advisory outcomes of an approval round: stamped and unreachable per workload at park, withdrawn and unreachable per notice when the round ends, skipped per round that sent nothing.",
	}, []string{"outcome"})

	// CheckpointGroupRequests counts the outcomes of requests sent to group
	// PEERS — members of a coordinated workload's checkpoint group that the
	// disruption itself does not touch — with the Phase 1 outcome vocabulary
	// plus skipped (a group too large, or peers beyond a node when crossNode
	// is off, are not asked). Closed label set; no group label.
	CheckpointGroupRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_checkpoint_group_requests_total",
		Help: "Checkpoint requests to group peers by outcome (acknowledged, exited, expired, unreachable, skipped).",
	}, []string{"outcome"})

	// ImpactPreviews counts impact preview computations per approval round by
	// result: computed, unavailable (the reason is on the record), or
	// truncated (computed, with more workloads than it itemised). Closed
	// label set; no incident or node label.
	ImpactPreviews = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_impact_previews_total",
		Help: "Impact preview computations at approval park or on an operator's recompute, by result (computed, unavailable, truncated).",
	}, []string{"result"})

	// ImpactPreviewSeconds observes how long one preview took to gather and
	// render, bounded by the policy budget (at most 60s).
	ImpactPreviewSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "kubeneuron_impact_preview_seconds",
		Help:    "Seconds one impact preview took to gather and render.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 30, 60},
	})

	// ApprovalsBound counts recorded approval decisions by what the client
	// bound them to: the round only, the round and the impact digest, or
	// nothing (an older client). Closed label set.
	ApprovalsBound = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_approvals_bound_total",
		Help: "Approval decisions by what the client bound them to (round, round_and_impact, none).",
	}, []string{"binding"})

	// CheckpointWaitSeconds observes, per workload with a request in force,
	// the elapsed time from the request's durable requested-at on the object
	// until its outcome settled. A request resumed after a controller restart
	// measures its whole window, not only the resuming step's sleep. Every
	// observation is bounded to [0, checkpoint.MaxWaitCeiling] by the
	// controller (checkpoint.ObservedWait), so a stale or tampered
	// requested-at can neither go negative nor exceed the top bucket. It is
	// what calibrates the policy: a p90 far under maxWait means the ceiling is
	// too generous, a cliff at the ceiling means jobs are being cut off.
	CheckpointWaitSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "kubeneuron_checkpoint_wait_seconds",
		Help: "Seconds from a checkpoint request's durable requested-at until its outcome settled, per workload a drain or GPU-workload eviction asked on its node; group peers are not observed.",
		// 1s to 30m: an immediate acknowledgement at the bottom, the
		// installation-wide maxWait ceiling (checkpoint.MaxWaitCeiling) at the top.
		Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 900, 1800},
	})

	// RuntimeConfigInfo is an info metric identifying the loaded runtime
	// configuration: exactly one series with the digest of the
	// operator-compiled snapshot currently live in this process. Alert on it
	// disagreeing with KubeNeuron.status.configDigest for longer than the
	// kubelet ConfigMap sync period — that is a config rollout that never
	// landed. Reset+set on every successful reload keeps it single-series.
	RuntimeConfigInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_runtime_config_info",
		Help: "Identity of the loaded runtime configuration (value is always 1).",
	}, []string{"digest"})

	// AuthFailures counts rejected authentication attempts by API surface
	// (operator, webhook, agent). A burst is either a misconfigured client
	// or someone probing; both deserve an alert before they page as an
	// outage elsewhere.
	AuthFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_auth_failures_total",
		Help: "Rejected authentication attempts by API surface, plus operator requests refused while too many authentications are in flight and webhook alerts naming an unknown node.",
	}, []string{"api"})

	// AgentAuthRefusals counts agent requests refused although they are not
	// failed authentications, by reason: pod_pending when the token is that of
	// an agent Pod that has not started running yet, as for a moment after an
	// agent starts. AuthFailures does not count them, so that an agent rollout
	// does not look like someone probing.
	AgentAuthRefusals = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_agent_auth_refusals_total",
		Help: "Agent requests refused although they are not failed authentications, by reason (pod_pending: the agent's Pod has not started running yet).",
	}, []string{"reason"})

	// NotificationsDropped counts notifications not delivered, by kind:
	// dead_letter when delivery attempts were exhausted, event or
	// approval_request when the channel's queue had no room for one. Approval requests are
	// among the droppable items, so this must be alertable.
	NotificationsDropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_notifications_dropped_total",
		Help: "Notifications not delivered: delivery attempts exhausted (dead_letter) or no room in the channel's queue (event, approval_request).",
	}, []string{"kind"})

	// ApprovalRequestRedeliveries counts approval requests handed again to a
	// configured notification channel that had not accepted the round's
	// request yet, once per channel; a round still in a channel's queue is
	// not handed again and not counted.
	ApprovalRequestRedeliveries = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_approval_request_redeliveries_total",
		Help: "Approval requests sent again because a notification channel had not accepted them.",
	})

	// SuccessorNoticeResends counts notices of a kept successor sent again
	// because no notification channel had accepted them.
	SuccessorNoticeResends = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_successor_notice_resends_total",
		Help: "Notices of a kept replacement machine sent again because no notification channel had accepted them.",
	})

	// ReconcileSeconds observes one full reconcile pass over the live
	// incident set. A growing tail warns of store contention or an incident
	// backlog long before signal-queue drops appear.
	ReconcileSeconds = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "kubeneuron_reconcile_seconds",
		Help: "Duration of one reconcile pass: the successor sweeps and the walk over incidents from OPEN to VERIFYING.",
		// 5 is the limit of the alert KubeNeuronReconcileSlow. Without a bucket
		// that ends there, passes of a little over 4.096s read as far over 5s.
		Buckets: []float64{0.001, 0.004, 0.016, 0.064, 0.256, 1.024, 4.096, 5, 16.384},
	})

	// DecisionEvaluations is the bounded result distribution of the shared
	// evaluator. `adapter` is a closed internal call-site name (never a node,
	// tenant, or user), so the native readiness/preview/autonomy product can
	// be observed without creating unbounded Prometheus series.
	DecisionEvaluations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_decision_evaluations_total",
		Help: "Shared decision-evaluator results by adapter and disposition.",
	}, []string{"adapter", "state"})

	// DecisionEvaluationSeconds exposes evaluator cost independently of the
	// surrounding API operation. A slow fleet preview is actionable only when
	// operators can tell whether capture, compilation, or pure evaluation is
	// the contributor.
	DecisionEvaluationSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "kubeneuron_decision_evaluation_seconds",
		Help:    "Wall time spent in the shared pure decision evaluator by adapter.",
		Buckets: prometheus.ExponentialBuckets(0.00005, 4, 8), // 50µs .. ~819ms
	}, []string{"adapter"})

	// DecisionEvidenceStale makes a source/evidence degradation visible before
	// a plan reaches an autonomy gate. The reason label is a closed reason-code
	// subset rather than raw diagnostic text.
	DecisionEvidenceStale = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_decision_stale_evidence_total",
		Help: "Shared decisions held for stale, absent, or unhealthy evidence by adapter and reason.",
	}, []string{"adapter", "reason"})

	// DecisionCompatibilityHolds counts live reset admissions where the shared
	// evaluator would hold while the established compatibility gate continues
	// its narrower pinned-evidence path. It is a detector, not evidence that a
	// device action occurred; operators use it to retire compatibility cases.
	DecisionCompatibilityHolds = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_decision_compatibility_holds_total",
		Help: "Live reset admissions the shared evaluator held while the compatibility gate remained authoritative, by disposition.",
	}, []string{"state"})

	// TopologyClassifications counts device topology classifications
	// (internal/topology) by the topology found and whether device-scoped
	// actions were eligible or refused. Both label sets are closed: topology
	// is one of the six topology.Topology values and result is eligible or
	// refused. Deliberately a counter with no node label rather than a
	// per-node gauge — a fleet's node set is unbounded, and which node was
	// classified how is answered by the readiness API, not by a series.
	TopologyClassifications = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_topology_classifications_total",
		Help: "Device topology classifications by topology (whole-device, mig, time-sliced, dra-managed, mixed, unknown) and result (eligible, refused).",
	}, []string{"topology", "result"})

	// AcceleratorHealthNodes is how many nodes each health profile reads in
	// each state. Node names stay out: nodes are replaced, so they are not a
	// bounded set.
	AcceleratorHealthNodes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_accelerator_health_nodes",
		Help: "Accelerator nodes by health source, profile and state (healthy, fault, unknown). Unknown is a node without a fresh signal, never a healthy one. Ignored counts, in addition, the nodes reporting a problem on a signal that is read and not acted on.",
	}, []string{"source", "profile", "state"})

	// AcceleratorHealthIgnoredNodes is how many nodes report a signal that
	// is read and not acted on, by its reason: degraded or networking-issue
	// (TPU health from Cloud Monitoring), or the reason of a DRA device taint
	// that is read and not acted on (non-fatal-xid, peer-tainted,
	// interconnect, effect-none, undocumented-taint). No other reason is a
	// label value.
	AcceleratorHealthIgnoredNodes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_accelerator_health_ignored_nodes",
		Help: "Accelerator nodes reporting a signal that is read and not acted on, by health source, profile and reason (degraded, networking-issue, non-fatal-xid, peer-tainted, interconnect, effect-none, undocumented-taint).",
	}, []string{"source", "profile", "reason"})

	// AcceleratorFaultsNotActedOn counts the agent's faults that open no
	// incident because their source is off, by source and class. No node
	// label.
	AcceleratorFaultsNotActedOn = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_accelerator_faults_not_acted_on_total",
		Help: "Accelerator faults an agent read whose source is not switched on to open incidents, by source and class.",
	}, []string{"source", "class"})

	// DRAHealthReads counts the reads of the DRA device taints, by outcome:
	// ok, api-unavailable, forbidden, timeout, list-failed, bounds-exceeded,
	// dynamic-client-unavailable.
	DRAHealthReads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_dra_health_reads_total",
		Help: "Reads of device health from the resource.k8s.io/v1 ResourceSlices, by outcome (ok, api-unavailable, forbidden, timeout, list-failed, bounds-exceeded, dynamic-client-unavailable).",
	}, []string{"outcome"})

	// DRAHealthDevices is how many DRA devices of each profile the last
	// read found in each state. No node or device label.
	DRAHealthDevices = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_dra_health_devices",
		Help: "DRA devices by profile and state (fault, unknown, ignored, unmonitored, no-health-taint). No-health-taint and unmonitored are not health: the device says nothing.",
	}, []string{"profile", "state"})

	// CloudHealthReads counts the reads of accelerator health from the
	// cloud's monitoring, by outcome: ok, permission-denied, api-error, or
	// no-nodes when no node needed one and nothing was asked of the cloud.
	CloudHealthReads = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_cloud_health_reads_total",
		Help: "Reads of accelerator health from the cloud's monitoring, by outcome (ok, permission-denied, api-error, no-nodes).",
	}, []string{"outcome"})

	// ActionsPending is the durable action-queue depth (queued work agents
	// have not yet completed).
	ActionsPending = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "kubeneuron_actions_pending",
		Help: "Durable queued actions not yet claimed by an agent; sustained non-zero can mean an agent that is unreachable or not registered.",
	})

	// CordonsUnreadable is how many cordoned nodes the janitor is refusing to
	// touch because their KubeNeuron cordon annotations do not parse.
	//
	// The refusal itself is right — guessing at an owner set would release a
	// machine several remediations may be holding mid-reset — but its cost is a
	// GPU node held out of the fleet by nothing at all, and the only trace was
	// one log line, deduplicated forever after. Nobody greps for a warning they
	// have never seen. That is capacity nobody can bill for and nobody can find:
	// the incident row that would explain it is long gone, kubectl shows an
	// ordinary cordon, and there is no owner to ask.
	//
	// Recomputed on every listing rather than incremented, so it falls back to
	// zero by itself the moment somebody fixes or removes the annotation, and so
	// a controller restart does not lose the count.
	CordonsUnreadable = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "kubeneuron_cordon_state_unreadable_nodes",
		Help: "Cordoned nodes left alone by the janitor because their KubeNeuron cordon annotations cannot be read.",
	})

	// DeadLettered counts work that permanently left the claimable pool after
	// exhausting its attempt budget, by queue.
	//
	// Both dead-letter sweeps were silent UPDATEs: an agent event that failed
	// ingestion eight times, or a queued action no agent could complete,
	// disappeared with nothing to log and nothing to alert on. That is the one
	// moment when work stops being retried, which makes it the one moment
	// somebody has to be told.
	DeadLettered = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_dead_lettered_total",
		Help: "Queued actions or agent events that exhausted their attempt budget and left the claimable pool, by queue (actions, events).",
	}, []string{"queue"})

	// TLSCertificateNotAfter exposes the expiry (unix seconds) of every TLS
	// artifact a process loaded at startup. Certificates load only at
	// process start, so these values are exact for the process lifetime;
	// alerting on them replaces an unmonitored calendar obligation (the
	// fleet leaf has a hard 100-day ceiling).
	TLSCertificateNotAfter = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_tls_certificate_not_after_seconds",
		Help: "NotAfter of loaded TLS material (unix seconds), by artifact; bundles report their earliest expiry.",
	}, []string{"certificate"})
)

// Deferral reasons for DestructiveStepsDeferred. The set is closed on
// purpose: a metric whose label values are invented at each call site cannot
// be alerted on, and the value of this series is completeness — a missing
// path makes it lie by omission.
const (
	// DeferRecoveryUnavailable: cloud identity, repair evidence or capability,
	// or the policy's replacement strategy or recycle setting, does not permit
	// the step, independently of authorization mode.
	DeferRecoveryUnavailable = "recovery_unavailable"
	// DeferNotIdle: an idle guard (agent.idle_check / agent.wait_idle) refused
	// because the device was still in use, so the destructive rung it guards
	// never ran. Counted only when the agent said so in
	// types.ActionResult.Refusal — an idle probe that could not run at all
	// (missing nvidia-smi, wedged driver, timeout) fails the same step but is
	// not evidence that any workload was spared, and is deliberately absent
	// from this series.
	DeferNotIdle = "not_idle"
	// DeferDeviceHolders: processes hold the GPU that KubeNeuron cannot
	// release, so a reset playbook is refused before its first disruptive step.
	DeferDeviceHolders = "device_holders"
	// DeferMaintenanceWindow: a declared maintenance window covers the node.
	DeferMaintenanceWindow = "maintenance_window"
	// DeferNodePaused: the node is paused by a GPUNodeConfig.
	DeferNodePaused = "node_paused"
	// DeferAutomaticLimit: an automatic policy's limit (concurrency or
	// cool-down) holds the step for now.
	DeferAutomaticLimit = "automatic_limit"
	// DeferConfigNotLoaded: the controller has not yet loaded the
	// configuration the operator published.
	DeferConfigNotLoaded = "config_not_loaded"
	// DeferConcurrencyCap: MaxConcurrentRemediations or MaxConcurrentReboots is
	// full — the guard that stops a fleet-wide fault from draining half the
	// cluster at once.
	DeferConcurrencyCap = "concurrency_cap"
	// DeferPlaybookCooldown: the target is inside a cooldown recorded by an
	// earlier run of this playbook (or of this action class on the gate).
	DeferPlaybookCooldown = "playbook_cooldown"
	// DeferUnarmedAgent: the node's agent is not armed for destructive
	// execution, so the step is held or routed away before a human is asked to
	// approve something the node will refuse.
	DeferUnarmedAgent = "unarmed_agent"
	// DeferAgentNotStarted: the node's agent does not start because it cannot
	// find nvidia-smi, so a playbook or step that needs the agent waits for it
	// before the incident goes to a person.
	DeferAgentNotStarted = "agent_not_started"
	// DeferAlertNodeReport: only a metric alert reported the fault, so the
	// playbook waits for the next report of the node's agent, to check that it
	// lists the GPU the alert names, before the incident goes to a person.
	DeferAlertNodeReport = "alert_node_report"
	// DeferConfinement: the node is outside — or cannot be proven inside —
	// spec.safety.destructiveExecution.nodeSelector, the declared blast radius.
	DeferConfinement = "confinement"
	// DeferRecycleNotViable: the instance behind the node provably cannot be
	// stop/started (an autoscaling-group member), so the recycle is refused
	// before approval.
	DeferRecycleNotViable = "recycle_not_viable"
	// DeferGlobalPause: the safety gate's big red button is down. Distinct from
	// node_paused, which is one node declared out of scope by configuration;
	// this is a human having stopped all automation fleet-wide, and blending
	// the two would hide which lever is actually holding a remediation.
	DeferGlobalPause = "global_pause"
	// DeferAcceleratorEvidence: the runtime evidence a capability-gated reset
	// needs is missing, stale, or bound to different hardware. The step is
	// held, not escalated, so this is genuinely a deferral: fail-closed on
	// absent evidence is the single most common reason a reset does not run.
	DeferAcceleratorEvidence = "accelerator_evidence"
	// DeferCheckpointWait: a drain or GPU-workload eviction really waited for
	// opted-in workloads to checkpoint before disrupting them. Counted once per
	// disruption step, and only when a wait actually happened: a step whose
	// requests all settled on the first look, or that made no request, did not
	// defer anything.
	DeferCheckpointWait = "checkpoint_wait"
	// DeferTopologyUnqualified: the legacy reset evidence passed but the
	// device topology classifier (internal/topology) refused the device-scoped
	// reset — the node is MIG-partitioned, time-sliced, DRA-managed, mixed,
	// or its topology could not be established. Narrowing only: nothing the
	// classifier says ever lets a reset through that the legacy gate refused.
	DeferTopologyUnqualified = "topology_unqualified"
	// DeferProfileAction: the runtime profile that selects the node does not
	// allow the step's action, or whether it does cannot be told yet.
	DeferProfileAction = "profile_action"
)

// RecordCertBundleExpiry parses PEM material and records the earliest
// NotAfter under the given artifact name. Unparseable material records
// nothing — the TLS layer itself will reject it loudly.
func RecordCertBundleExpiry(name string, pemData []byte) {
	earliest := time.Time{}
	rest := pemData
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if earliest.IsZero() || cert.NotAfter.Before(earliest) {
			earliest = cert.NotAfter
		}
	}
	if !earliest.IsZero() {
		TLSCertificateNotAfter.WithLabelValues(name).Set(float64(earliest.Unix()))
	}
}

// scrapeOnly holds what /metrics serves and the OTLP export, which reads the
// default registry, leaves out.
var scrapeOnly = prometheus.NewRegistry()

// Handler serves the default registry and scrapeOnly. When a collector fails,
// the scrape is a 500 that says so in a fixed sentence; the collector's error,
// which can carry another system's text, goes to the log.
func Handler() http.Handler {
	return promhttp.InstrumentMetricHandler(prometheus.DefaultRegisterer,
		promhttp.HandlerFor(loggedGatherer{prometheus.Gatherers{prometheus.DefaultGatherer, scrapeOnly}}, promhttp.HandlerOpts{}))
}

// errGatherFailed is what a failed scrape answers in place of the cause.
var errGatherFailed = errors.New("a metric collector failed; the log has the cause")

// loggedGatherer logs a failed gather and returns errGatherFailed instead.
type loggedGatherer struct{ prometheus.Gatherer }

func (g loggedGatherer) Gather() ([]*dto.MetricFamily, error) {
	families, err := g.Gatherer.Gather()
	if err != nil {
		slog.Error("gathering metrics failed", "err", err)
		return families, errGatherFailed
	}
	return families, nil
}

// RegisterLeading installs the gauge that tells the leader from a standby;
// leading is called on every scrape. Only the leader exports over OTLP, so
// there the gauge could only read 1 and it is left out.
func RegisterLeading(leading func() bool) {
	scrapeOnly.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "kubeneuron_controller_leading",
		Help: "1 on the controller replica that leads, and on a controller that runs without leader election; 0 on a standby. Only on /metrics, not exported over OTLP.",
	}, func() float64 {
		if leading() {
			return 1
		}
		return 0
	}))
}

// incidentStates is the fixed label set for the state gauge.
var incidentStates = types.IncidentStates()

// stateCollector exports kubeneuron_incidents{state} from a count function
// evaluated at scrape time.
type stateCollector struct {
	desc  *prometheus.Desc
	count func() map[types.IncidentState]int
}

// RegisterIncidentStates installs the per-state incident gauge; count is
// called on every scrape and must be cheap (a single GROUP BY).
func RegisterIncidentStates(count func() map[types.IncidentState]int) {
	prometheus.MustRegister(&stateCollector{
		desc: prometheus.NewDesc(
			"kubeneuron_incidents",
			"Incidents currently in each state. Scrape-time collector; absent on a standby replica.",
			[]string{"state"}, nil,
		),
		count: count,
	})
}

// DegradedGPUsGauge is the scrape-time companion to
// DegradedGPUSeconds: how many accelerators are under a non-terminal incident
// right now, split by problem class and by whether automation is still working
// the incident or a human owns it.
//
// It exists because DegradedGPUSeconds is recorded once, on the terminal
// transition, so an incident parked in NEEDS_HUMAN contributes NOTHING to it —
// permanently, and for exactly the population that matters most, the ones
// automation could not recover. `kubeneuronctl report` deliberately keeps
// charging those incidents, so the two answers disagreed. Integrating this
// gauge over time (`sum_over_time`) closes the gap without double-counting the
// counter, which is the idiomatic split: a counter for what finished, a gauge
// for what is still happening.
type degradedGPUCollector struct {
	desc  *prometheus.Desc
	count func() map[DegradedKey]int
}

// DegradedKey identifies one currently-degraded population.
type DegradedKey struct {
	Class string
	// Owner is "automation" while the ladder is still working the incident,
	// and "human" once it has been handed over. The distinction is the point:
	// capacity sitting in NEEDS_HUMAN is lost until somebody acts, and that is
	// a different operational fact from capacity mid-remediation.
	Owner string
}

// RegisterDegradedGPUs installs the currently-degraded gauge; count is called
// on every scrape and must be cheap.
func RegisterDegradedGPUs(count func() map[DegradedKey]int) {
	prometheus.MustRegister(&degradedGPUCollector{
		desc: prometheus.NewDesc(
			"kubeneuron_degraded_gpus",
			"GPUs currently under a non-terminal incident, by problem class and owner (automation or human); dry-run, cloud-interruption and ecc-dbe-history incidents are not counted. Scrape-time collector; absent on a standby replica.",
			[]string{"class", "owner"}, nil,
		),
		count: count,
	})
}

func (c *degradedGPUCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *degradedGPUCollector) Collect(ch chan<- prometheus.Metric) {
	for key, n := range c.count() {
		ch <- prometheus.MustNewConstMetric(
			c.desc, prometheus.GaugeValue, float64(n), key.Class, key.Owner)
	}
}

func (c *stateCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *stateCollector) Collect(ch chan<- prometheus.Metric) {
	counts := c.count()
	// A nil map means "this process is not the one counting" — the standby of a
	// leader-elected pair, whose collector declines rather than reading the
	// shared store a second time. Publish nothing at all in that case.
	//
	// Enumerating the state list regardless would emit a full set of zeros,
	// which is a different claim: `sum()` still adds up correctly, but any
	// panel or alert reading the raw series sees a replica confidently
	// asserting there are no incidents in any state.
	if counts == nil {
		return
	}
	for _, state := range incidentStates {
		ch <- prometheus.MustNewConstMetric(
			c.desc, prometheus.GaugeValue, float64(counts[state]), string(state))
	}
}
