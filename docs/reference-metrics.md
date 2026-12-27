# Metrics reference

All KubeNeuron series carry the `kubeneuron_` prefix. The controller serves
them on the public listener at `/metrics`; the agent on its health port
(`:9402`) at `/metrics`. The dependency profile's vmagent scrapes both, plus
the operator's controller-runtime metrics.

This page lists the series the controller and agent processes *emit*. The
`kubeneuron_gpu_*` series are different: they are recorded by vmalert from
dcgm-exporter series under the dependency profile, not served by any
KubeNeuron process, and their catalog (DCGM field, unit, factor, labels,
derived formulas, no-data semantics and hardware-support cells) is the
generated [GPU metric catalog](reference-gpu-metrics.md). The control-plane tier (Tier T4 in the catalog) maps
the existing `kubeneuron_incidents`, `kubeneuron_degraded_gpus`,
`kubeneuron_degraded_gpu_seconds_total` and related series below without
renaming them.

Both processes link the same metrics package, so each also serves the other's
label-less series at `0` (for example `kubeneuron_actions_pending` and
`kubeneuron_reconcile_seconds` on every agent). Scope queries by `job`.

The panel and CLI compute period estimates from the incident store. See [how the recovery report counts GPU-hours](reference-cli.md#how-we-count).

## Controller

| Series | Type | Labels | Meaning |
|---|---|---|---|
| `kubeneuron_incidents` | gauge | `state` | current incidents per state; alert on `state="NEEDS_HUMAN"` |
| `kubeneuron_signals_total` | counter | `source`, `class` | normalized signals entering the pipeline |
| `kubeneuron_signals_dropped_total` | counter | — | signals lost to ingest-queue overflow |
| `kubeneuron_events_duplicate_total` | counter | — | agent events already archived under the same event ID (a replay or resend), acknowledged and ignored |
| `kubeneuron_incidents_opened_total` | counter | `class` | incidents opened |
| `kubeneuron_incident_evidence_total` | counter | `class`, `location` (`this-node`, `shared`, `unknown`), `software` (`ok`, `degraded`, `unknown`), `network` (`present`, `missing`, `unknown`) | incidents opened, by the [evidence](reference-api.md#incident-evidence) recorded for them; a signal that could not be read counts as `unknown`, never as healthy |
| `kubeneuron_steps_total` | counter | `outcome` (`ok`, `failed`, `dry_run`) | playbook steps executed |
| `kubeneuron_accelerator_health_nodes` | gauge | `source`, `profile`, `state` | accelerator nodes each [health profile](accelerator-health.md) reads as `healthy`, `fault` or `unknown`; unknown is a node without a fresh signal, never a healthy one. `ignored` counts, in addition, the nodes reporting a problem on a condition that is read and not acted on. No node label |
| `kubeneuron_accelerator_health_ignored_nodes` | gauge | `source`, `profile`, `reason` | accelerator nodes reporting a signal that is read and not acted on, by reason: `degraded` or `networking-issue` (TPU health from [Cloud Monitoring](accelerator-health.md#tpu-health-from-google-cloud-monitoring-opt-in)), `non-fatal-xid`, `peer-tainted`, `interconnect`, `effect-none` or `undocumented-taint` ([DRA device taints](accelerator-health.md#device-taints-from-kubernetes-dra-opt-in)); no other reason is a label value. No node label |
| `kubeneuron_accelerator_faults_not_acted_on_total` | counter | `source` (`aws-neuron-sysfs`), `class` | faults an agent read and the controller did not act on, because their source is [off by default](accelerator-health.md#sources-off-by-default) and not switched on. Every such fault is counted; `kubeneuronctl health` shows the newest of each node, device and fault code from the last 24 hours, at most 1000, and none once the source is switched on. No node label |
| `kubeneuron_dra_health_reads_total` | counter | `outcome` | reads of the [DRA device taints](accelerator-health.md#device-taints-from-kubernetes-dra-opt-in): `ok`, `api-unavailable`, `forbidden`, `timeout`, `list-failed`, `bounds-exceeded`, `dynamic-client-unavailable` |
| `kubeneuron_dra_health_devices` | gauge | `profile`, `state` | DRA devices the last read found as `fault`, `unknown`, `ignored`, `unmonitored` or `no-health-taint`; the last two say nothing about health. No node or device label |
| `kubeneuron_cloud_health_reads_total` | counter | `outcome` (`ok`, `permission-denied`, `api-error`, `no-nodes`) | reads of accelerator health from the cloud's monitoring; `no-nodes` is a read with no node to ask about, which asks the cloud nothing. Experimental, not validated against a live cloud |
| `kubeneuron_actions_pending` | gauge | — | agent actions dispatched and not yet claimed; sustained non-zero means an unreachable or unregistered agent |
| `kubeneuron_reconcile_seconds` | histogram | — | reconcile-walk duration; p99 above a few seconds delays approvals and verification |
| `kubeneuron_decision_evaluations_total` | counter | `adapter`, `state` | shared evaluator outcomes for the closed adapters `live-admission`, `readiness`, `preview`, and `snapshot`; use it to spot a growing `Blocked`/`Unknown` population without adding a node label. `state` is `Eligible`, `ObservedOnly`, `Blocked`, `Unknown` or `NotApplicable`; a `readiness` or `preview` decision on a node with no GPUs detected, whose agent has registered and sent no report, is `NotApplicable`; one on a node with no fresh report, whose agent has reported within the last 5 minutes, that no runtime profile selects or more than one does, and that has never reported or last reported under a profile, is `ObservedOnly`. Neither is `Unknown`, and neither is counted in `kubeneuron_decision_stale_evidence_total`. A node whose agent has not reported within 5 minutes is `Unknown` and is counted there |
| `kubeneuron_decision_evaluation_seconds` | histogram | `adapter` | time spent inside the pure shared evaluator; separate from inventory capture and candidate compilation |
| `kubeneuron_decision_stale_evidence_total` | counter | `adapter`, `reason` | decisions held for `EvidenceStale`, `NoHealthyAgent`, or `EvidenceSourceMissing`; a rising rate is an evidence-source/agent investigation signal, not a remediation-success signal |
| `kubeneuron_decision_compatibility_holds_total` | counter | `state` | NVIDIA device-reset admissions that the shared evaluator would not have permitted (by its `state`), counted while the reset's own gate still decides; it never proves that a hardware action occurred or was stopped |
| `kubeneuron_stack_restore_failures_total` | counter | — | failed accelerator-stack restores by the janitor — a growing rate means a node's GPU monitoring is staying down |
| `kubeneuron_cordon_state_unreadable_nodes` | gauge | — | cordoned nodes whose KubeNeuron cordon-owner or held-owner annotation cannot be parsed; the cordon janitor leaves them cordoned. Recomputed on every cordon listing, so it returns to `0` once the annotation is fixed or removed |
| `kubeneuron_runtime_config_info` | gauge | `digest` | identity of the loaded runtime configuration (always 1); a digest lagging `KubeNeuron.status.configDigest` is a rollout that never landed |
| `kubeneuron_incident_duration_seconds` | histogram | `class`, `outcome` | wall time from open to the terminal state, observed once on that transition — MTTR, split by how the incident ended: `outcome` is `resolved`, `expired` or `superseded`; `resolved` includes incidents closed by a person or without a remediation step. An incident parked in `NEEDS_HUMAN` is not observed until it ends; a dry-run incident, or one that ends while dry-run is on, never is |
| `kubeneuron_incidents_recovered_total` | counter | `class`, `unattended` | incidents that the controller resolved from `VERIFYING` and whose history records a live remediation step; `unattended="true"` means no approval round was opened. `cloud-interruption` incidents are not counted: they degrade nothing |
| `kubeneuron_degraded_gpu_seconds_total` | counter | `class`, `outcome` | GPU-seconds charged when an incident reached a terminal state (`cloud-interruption` and `ecc-dbe-history` incidents are not counted); divide by 3600 for degraded GPU-hours. The resolved share includes manual closures and observe-only incidents. Use the recovery report for the GPU-hours of incidents counted as recovered. Recorded once per incident, on its terminal transition only, and never for dry-run — so an incident parked in `NEEDS_HUMAN` contributes **nothing here** until somebody closes it |
| `kubeneuron_degraded_accelerator_seconds_total` | counter | `class`, `outcome`, `resource` | device-seconds charged on the same terminal transition, per accelerator resource and in its own device: GPU-seconds for `nvidia.com/gpu` and `amd.com/gpu`, TPU chip-seconds for `google.com/tpu`, AWS Neuron device-seconds for `aws.amazon.com/neuron` and `aws.amazon.com/neurondevice`; divide by 3600 for hours. Counted with the devices the incident recorded when it opened; an incident with no recorded count is not charged here but in `kubeneuron_degraded_node_seconds_device_count_unknown_total`. AWS Neuron devices are the accelerators (AWS Trainium and AWS Inferentia) that the `aws.amazon.com/neuron` resource counts. KubeNeuron is not affiliated with AWS and is unrelated to the AWS Neuron SDK. **Keep the `resource` label when aggregating**: each resource counts time in its own device unit. Never for dry-run, `cloud-interruption` or `ecc-dbe-history` incidents |
| `kubeneuron_degraded_node_seconds_device_count_unknown_total` | counter | `class`, `outcome` | node-seconds charged on the same terminal transition for incidents that recorded no device count when they opened (the report's node-hours block); no device count is guessed, so they are in no device-second series |
| `kubeneuron_degraded_gpus` | gauge | `class`, `owner` | GPUs under a non-terminal incident right now (`cloud-interruption`, `ecc-dbe-history` and dry-run incidents are not counted). `owner="human"` is the `NEEDS_HUMAN` population — capacity that stays lost until a person acts — and is exactly what the counter above cannot show; `owner="automation"` is every other non-terminal state. An incident counts the GPUs recorded when it opened (a TPU or AWS Neuron incident counts `0`); without that record, a device-scoped incident counts `1` and a node-scoped one the node's GPU count — `0` on a node whose accelerators are not GPUs, `1` when the node cannot be read or lists no GPUs |
| `kubeneuron_workloads_evicted_total` | counter | `reason` | GPU workloads evicted by a `platform.evict_gpu_workload` step, one per accepted eviction, by problem class — what remediation cost (a `platform.drain` counts nothing here). No `node` label by design: this control plane replaces nodes, so node names are an unbounded set and a per-node series would grow for the life of the process. Per-node detail lives in the incident record and audit trail |
| `kubeneuron_forced_unmanaged_evictions_total` | counter | — | Pods with no controller whose eviction Kubernetes accepted during a forced drain — nothing recreates them. A pod is added when Kubernetes accepts its eviction; a refused eviction adds nothing, and an accepted one stays counted when the drain fails later. Within one controller process a pod is counted once, also when more than one drain of its node lists it; the controller keeps this in memory only, so it is not kept across a controller restart or a change of leader. The count does not show that a pod ended. Without force such a drain is refused and evicts nothing. No node label |
| `kubeneuron_destructive_steps_deferred_total` | counter | `reason` | destructive steps that did **not** run, by the guard that stopped them — what remediation deliberately did not cost |
| `kubeneuron_topology_classifications_total` | counter | `topology`, `result` | device topology classifications by the layout found (`whole-device`, `mig`, `time-sliced`, `dra-managed`, `mixed`, `unknown`) and the verdict on device-scoped actions (`eligible`, `refused`). Both label sets are closed. A node with no accelerator detected (topology `none`) is not classified and is not counted. Counted once per classification wherever it ran: a `GET /api/v1/nodes/{node}/topology` or single-node readiness read, the reset gate's narrowing step, and every decision snapshot built for a `reset-device` request with `physical-device` scope (a `POST /api/v1/simulations` with that shape, and the shared-evaluator snapshot the live reset admission records before its narrowing step) each add one, so one admission of a reset adds more than one observation, and a polled API inflates it. It is a rate of classifications, not a node count and not a count of refused resets. No node label by design; which node classified how is the API's answer. `result="refused"` with `topology="unknown"` is any input the classifier could not trust: the node's advertisement unobserved or implausible, a malformed GPU Feature Discovery label, an unrecognised sharing strategy, missing, stale or not-ready agent evidence, a contradiction between the report and the advertisement, or a Dynamic Resource Allocation observation that was not performed or failed the classifier's consistency checks; with any other topology it is the layout itself refusing |
| `kubeneuron_checkpoint_requests_total` | counter | `outcome` | checkpoint coordination outcomes ahead of a `platform.drain` or `platform.evict_gpu_workload` (emitted only under an enabled `spec.safety.checkpointCoordination`): one count per eligible workload the step tried to ask (`acknowledged` — explicit `checkpoint-state: complete:<incident>`, bound to the `checkpoint-incident` stamped on the Pod; a plain `complete` does not count; `exited` — terminated, deleted or replaced, which also covers a crash and a Pod already gone before any request reached it; `expired` — its own stamped deadline passed unanswered; `unreachable` — the request could not be stamped, a foreign request the listing did not show refused it, the Pod could not be read, or the coordination budget ran out or the step was cancelled before the Pod's own deadline, so this outcome includes cases where no request ever reached the object; a step whose workload listing failed counts one `unreachable` and goes ahead), plus one `skipped` per disruption step where no request went out at all (skipped class, no eligible workload, no budget, platform without the capability). The label set is closed. `acknowledged / (acknowledged + expired)` is the share of coordinated disruptions where the job was told and said "done" before anything was killed. No node, pod, namespace or incident label; which workload was asked is on the incident's audit trail |
| `kubeneuron_cloud_interruptions_total` | counter | `provider`, `kind`, `outcome` | cloud interruption notices and the checkpoint warning they led to (experimental): `announced` once per notice recorded, `ended` once per notice of an incident closed because the notice is no longer present on a node that is still there (cancelled or completed), and per warning `warned` (opted-in jobs were found and a request was tried for each, even when it reached none of them), `no-jobs` (none on the node), `not-asked` (checkpoint coordination off or unsupported, or the jobs could not be listed) or `missed` (the deadline left no time); once the warned jobs settle or the deadline passes, `checkpointed-in-time` (every asked job reported a checkpoint or finished), `missed`, or `unknown` (the jobs could not be read at the deadline). `provider` is `aws`, `azure`, `gcp` or `unknown`; `kind` is `spot-reclaim`, `rebalance`, `scheduled-maintenance`, `host-maintenance` or `unknown`. The AWS interruption queue also counts `foreign` once per notice for an instance that is not one of this cluster's nodes, and `unrecognised` with kind `unknown` once per queue message it cannot read or does not act on. Closed label sets; no node, pool or instance type label |
| `kubeneuron_impact_previews_total` | counter | `result` | impact preview computations at approval park and on an operator's recompute (emitted only under `spec.safety.impactPreview.enabled`): `computed`, `truncated` (computed, with more workloads than it itemised) or `unavailable` (the reason is on the record, except when the preview could not be rendered, which leaves no record). Closed label set, no incident or node label |
| `kubeneuron_impact_preview_seconds` | histogram | — | seconds one impact preview took to gather and render, bounded by the policy `budget` (at most 60s); a p90 near the budget means the listing or the topology read is slow enough to start producing unavailable previews |
| `kubeneuron_approvals_bound_total` | counter | `binding` | approval decisions by what the client bound them to: `round` (`park_epoch` only), `round_and_impact` (also the impact digest the human read), `none` (an older client). Closed label set |
| `kubeneuron_checkpoint_group_requests_total` | counter | `outcome` | checkpoint requests sent to group peers — members of a coordinated workload's `kubeneuron.io/checkpoint-group` that the disruption itself does not touch (emitted only under `spec.safety.checkpointCoordination.groups.enabled`): the same outcomes as `kubeneuron_checkpoint_requests_total` (`acknowledged`, `exited`, `expired`, `unreachable`) per peer, plus `skipped` for each peer not asked (on another node with `crossNode` off) and once per group not asked at all (above `maxGroupSize`, or a listing that failed or ran out of budget). The step's own `kubeneuron_checkpoint_requests_total` counts only the node's candidates. Closed label set; no group label |
| `kubeneuron_checkpoint_advisories_total` | counter | `outcome` | checkpoint advisory outcomes at approval park (emitted only under `spec.safety.checkpointCoordination.advisory.enabled`): `stamped` and `unreachable` once per eligible workload the round tried to notify, `withdrawn` once per notice withdrawn when the round ended without its disruption, `unreachable` also once per Pod whose notice could not be withdrawn and once per withdrawal whose listing failed, `skipped` once per round that sent nothing (advisory or coordination off is silent, not skipped; a skipped class, no disruption downstream, no eligible workload, a failed listing, a platform without the capability, or a dry run). The label set is closed. No node, pod, namespace or incident label; which Pods were notified is on the incident's audit trail |
| `kubeneuron_checkpoint_wait_seconds` | histogram | — | per workload with a request in force that a drain or GPU-workload eviction asked on its own node (group peers are not observed), the elapsed seconds from that request's durable `checkpoint-requested-at` on the Pod until its outcome settled. A request stamped fresh measures from the moment the step issued it; a same-incident request resumed after a controller restart keeps its original request time, so the observation spans the whole window the workload was given, including the part elapsed before the restart; an honored foreign request measures from its own request time. The start is never later than the step's own request time and never more than the 30m ceiling before it, and the observation itself is bounded to 0..30m (`checkpoint.MaxWaitCeiling`), so a stale or tampered stamp cannot produce a negative observation or one above the ceiling even when the step waits on after it; an observation of exactly 30m may therefore be a cut-off value rather than a measured one. It includes near-zero observations for requests that settled on the first look (an immediate acknowledgement, a resumed window that had already expired), so it is *not* only the time the step spent sleeping; the `checkpoint_wait` deferral reason below counts the steps that actually paused. This is what calibrates `spec.safety.checkpointCoordination.maxWait`: a p90 far under the ceiling means it is more generous than jobs need, a cliff at the ceiling means jobs are being cut off. Buckets run from 1s to the 30m ceiling |
| `kubeneuron_dead_lettered_total` | counter | `queue` (`actions`, `events`) | work that exhausted its attempt budget and left the claimable pool for good. Non-zero means something stopped being retried without succeeding: a queued action no agent could complete, or an agent event that failed ingestion. Both sweeps were silent before this series existed |
| `kubeneuron_gate_denials_total` | counter | — | step attempts denied by the safety gate (pause, cooldown, concurrency, capability); a held step counts on every retry |
| `kubeneuron_escalations_total` | counter | — | ladder escalations after a failed step or verification, or a rung refused before it ran |
| `kubeneuron_notifications_dropped_total` | counter | `kind` (`event`, `approval_request`, `dead_letter`) | notifications a channel's queue had no room for, or dead-lettered after delivery retries. A stored notice that no channel's queue had room for is not counted; one that another channel's queue took is counted for the channel without room. An approval request is counted for each offer a queue had no room for |
| `kubeneuron_successor_notice_resends_total` | counter | — | notices of a kept replacement machine sent again because no notification channel had accepted them; the first resend of each notice also logs a warning. A rate that does not fall to zero means a notice keeps failing to reach any channel |
| `kubeneuron_replacement_overlap_seconds` | histogram | `provider`, `pool`, `outcome` | how long an add-first successor and the node it replaces both ran: from the successor's acceptance (Ready, schedulable, its accelerators allocatable and reported by a newly registered agent) to the end of the operation, observed once when an operation with an accepted successor ends. `provider` is the scheme of the incident's cloud provider ID (such as `aws`, `gce` or `azure`), empty when it has none; `pool` is the successor's node pool; `outcome` is how the operation ended, for example `replaced`, `released` or `needs-operator`. Buckets from 60 s to 12 h |
| `kubeneuron_approval_request_redeliveries_total` | counter | — | approval requests sent again to a configured notification channel that had not accepted the round's request, once per channel; each also logs a warning. A request that a channel's queue takes after it had no room for it is counted in the same way. A resend that finds the request still in the channel's delivery queue is not counted |
| `kubeneuron_agent_auth_live_gets_total` | counter | `resource` | Agent authentication reads that fell back to the Kubernetes API, by resource. The counter increases when the cache has not synchronized or when an object is missing from it, and when the cache shows an agent's Pod Pending, at most once every 10 seconds for each Pod. If it grows steadily, check the controller's Role and its log. |
| `kubeneuron_auth_failures_total` | counter | `api` (`operator`, `webhook`, `agent`) | rejected authentication attempts: a credential refused with `401` or `403`, including a refused sign-in (`operator`); for `operator`, also a request refused with `503` because too many authentications are in flight, and a known-bad credential sent again from a throttled source; for `webhook`, also every request while no webhook token is configured, and one per alert in an accepted request that names a node the controller does not know. Single sign-on refusals are not counted. Agent requests are never throttled; throttling of the other endpoints is described below the table. A request of an agent whose Pod has not started running yet is not counted here but in `kubeneuron_agent_auth_refusals_total` |
| `kubeneuron_agent_auth_refusals_total` | counter | `reason` (`pod_pending`) | agent requests that the controller refused although they are not failed authentications: `pod_pending` when the token passes every check but its Pod has not started running yet, as for a moment after an agent starts. When its registration at start is refused this way, the agent registers again every second, up to five times, then leaves later tries to its registration interval; any other request refused this way waits for its own next try |
| `kubeneuron_tls_certificate_not_after_seconds` | gauge | `certificate` | NotAfter (unix s) of the TLS certificates and CA bundles listed below; bundles report their earliest expiry. |
| `kubeneuron_controller_leading` | gauge | — | `1` on the controller replica that leads, and on a controller that runs without leader election; `0` on a standby. Served only on `/metrics`; it is not in the OTLP export |

Authentication throttling: after 20 authentication failures from one source
address within a minute of its first failure, counted together across the
operator API, sign-in, single sign-on and the webhook, those endpoints answer
that source's failing requests with `429` until the minute ends. A valid token
or password still passes; a single sign-on callback from that source is
refused until the minute ends, valid or not. A throttled request is not
counted again in `kubeneuron_auth_failures_total` on the webhook, or on an
operator API without operator authentication. A password sign-in refused with
`503` because too many sign-ins are in flight is not counted. Agent requests
are never throttled.

`kubeneuron_destructive_steps_deferred_total` `reason` values: `not_idle`
(an idle guard found the device busy), `device_holders` (processes hold the GPU
that KubeNeuron cannot release), `maintenance_window`, `node_paused` (a
GPUNodeConfig pause), `global_pause` (the fleet-wide switch), `concurrency_cap`,
`playbook_cooldown`, `alert_node_report` (only a metric alert reported the
fault, and the controller waits for the next report of the node's agent before
a step starts), `automatic_limit` (an automatic policy's concurrency
limit, cool-down or unreadable pool holds the step), `config_not_loaded`
(the controller has not yet loaded the configuration the operator published), `recovery_unavailable`
(the policy's replacement strategy or recycle setting does not allow the step;
for a step that takes the node out of service, the cloud provider's recovery
eligibility is not established, another repairer is acting on the node, a
recycle or replace targets one host of a multi-host TPU slice, or accelerator
health has not been read since this controller became leader; or an add-first
replacement cannot be planned; in any mode), `unarmed_agent`, `agent_not_started` (the node's agent does not
start because it cannot find nvidia-smi, and a step needs it), `confinement` (outside the declared
destructiveExecution blast radius), `recycle_not_viable`,
`accelerator_evidence` (a reset held for missing or stale runtime evidence),
`checkpoint_wait` (a drain or GPU-workload eviction really paused for
opted-in workloads to checkpoint first; counted once per step and only when a
wait actually happened, never for a request that settled on the first look),
`profile_action` (at the start of a step, the runtime profile that selects the
node has no entry for the step's action at scope node, and the step goes to a
person; or the profile cannot be resolved yet, and the step waits),
and `topology_unqualified` (the runtime evidence passed but
the device topology classifier refused the device-scoped reset because the
node is MIG-partitioned, time-sliced, DRA-managed, mixed, or its topology
could not be established; narrowing only, so nothing the classifier says lets
a reset through that the evidence gate refused, and every such refusal also
counts once under `kubeneuron_topology_classifications_total{result="refused"}`).
It counts *decisions*, so a hold that persists — a maintenance window, a paused
node — is counted again on every reconcile pass: read it with `rate()` as "how
much protection is currently in force", and one-shot refusals as single events.
Dry-run incidents and playbooks with no disruptive rung never appear, because
neither was going to touch a workload.

`not_idle` counts only a guard the agent reported as a refusal: the device was
genuinely held by live processes. An idle probe that could not run at all — a
missing `nvidia-smi`, a wedged driver, a timeout — or one whose process list
had a line that is not a process ID fails the same step and fails just as
closed, but it is not evidence that a workload was spared, so it is
deliberately absent. An agent older than the refusal field reports no refusals,
which under-counts protection rather than inventing it. A `not_idle` refusal
also stops the ladder and hands the incident to a human rather than escalating,
because every rung above the guard is more destructive than the one it just
stopped — expect `kubeneuron_incidents_recovered_total` not to move for these
and `NEEDS_HUMAN` to gain one.

The controller increments `kubeneuron_incidents_recovered_total` when the
audit trail records a live remediation and the controller resolves the
incident from VERIFYING. Manual closures, observe-only incidents, and
simulated actions are excluded. If the audit read fails, the controller
logs the error and skips the increment. The recovery report reads the
stored evidence when requested.

`kubeneuron_degraded_gpu_seconds_total` measures time spent degraded.
A live incident closed manually or after observation still contributes
degraded time under `outcome="resolved"`. DryRun contributes to neither
counter.

The two recovery series answer different questions and must be read together.
The counter is what FINISHED: closed incidents, charged once, so a park and
unpark cannot bill the same hour twice. The gauge is what is HAPPENING: it
includes the parked incidents the counter deliberately omits (dry-run,
`cloud-interruption` and `ecc-dbe-history` incidents are in neither). To get
degraded GPU-hours over a window including parked incidents, integrate the
gauge (`sum_over_time(kubeneuron_degraded_gpus[7d]) * <scrape interval> / 3600`)
or ask `kubeneuronctl report`, which computes it from the incident store and
does charge parked incidents.

!!! note "Store-derived gauges come from the leader only"
    `kubeneuron_degraded_gpus`, `kubeneuron_incidents` and
    `kubeneuron_actions_pending` describe the fleet, not the process reporting
    them: they are counted from the shared workflow store on the scrape. On a
    multi-replica PostgreSQL installation only the leader answers, so
    `sum(...)` is correct — every replica answering would have reported the
    same numbers once per replica. `kubeneuron_degraded_gpus` and
    `kubeneuron_incidents` are absent from a standby's output entirely;
    `kubeneuron_actions_pending` is a plain gauge, so it reads `0` there rather
    than disappearing. Collection is also bounded, so a slow or failing store
    costs empty `kubeneuron_degraded_gpus` and `kubeneuron_incidents` gauges,
    with `kubeneuron_actions_pending` left at its last value, rather than a
    scrape timeout that marks the whole target down.

`certificate` label values: `controller-server-leaf`, `agent-client-ca`,
`public-server-leaf` (when public TLS is enabled) and `controller-server-ca`
(in pair mode) on the controller; `fleet-client-leaf`, `controller-server-ca`
on the agent.

## Agent

| Series | Type | Labels | Meaning |
|---|---|---|---|
| `kubeneuron_agent_events_posted_total` | counter | — | fault events the controller accepted, from every detection source, live or replayed from the spool |
| `kubeneuron_agent_events_spooled_total` | counter | — | events diverted to the durable spool after a failed post |
| `kubeneuron_agent_spool_depth` | gauge | — | undelivered events currently spooled |
| `kubeneuron_agent_journal_unreadable_entries_total` | counter | — | journal entries, journal files and saved read positions the agent could not read and skipped; the kernel faults in them are lost |
| `kubeneuron_agent_detections_total` | counter | `source` (`kmsg`, `kmsg-amd`, `gpuhealth`, `amdhealth`, `aws-neuron-sysfs`) | faults observed per detection source, counted before deduplication — the only way to tell which source saw a fault |
| `kubeneuron_agent_detections_deduplicated_total` | counter | `source` | detections dropped because the same fault on the same GPU, from this or another source, was posted or spooled within the last 2 minutes; `source` is the source of the dropped copy |
| `kubeneuron_agent_events_rejected_total` | counter | — | events the controller refused as invalid (`conflicting-identity`, `invalid-vendor`, `invalid-gpu-index`) and the agent dropped instead of spooling, live or on spool replay — non-zero means detections are being discarded. Any other refused post is spooled and retried |
| `kubeneuron_agent_registration_acks_total` | counter | — | durable controller registration acknowledgments |
| `kubeneuron_agent_signal_source_unavailable` | gauge | `source` (`nvidia-kmsg`, `amd-kmsg`, `nvidia-dcgm`, `aws-neuron-sysfs`), `class`, `reason` | `1` while the agent cannot read a source for a problem class, `0` while it can; it says nothing about device health. Each source is described below the table |
| `kubeneuron_agent_health_source` | gauge | `source` (`dcgm`, `nvidia-smi`, `none`) | which second-source GPU health probe served the last poll: `1` for it, `0` for the other two; `none` means neither answered. Present only where the agent runs that probe (a local nvidia-smi, or DCGM configured) |

`kubeneuron_agent_signal_source_unavailable` by source: `nvidia-kmsg` (the XID
classes) and `amd-kmsg` (`driver-hang`, `pcie`) are `1` when neither the
kernel log nor the journal can be read, with `reason` `journal-unreadable`
when a journal is configured, else `kernel-log-unavailable`. `nvidia-dcgm`
(the XID classes, `reason` `xid-field-unavailable`) is `1` until a DCGM poll
reads the XID field, so it stays `1` without DCGM. `aws-neuron-sysfs`
(`accelerator-fault`) exists only on a node with the Neuron sysfs tree;
`reason` is `permission-denied`, `read-error`, `too-many-devices` or
`unexpected-value`, and empty while readable.

No agent series has a `node` label. The dependency profile's vmagent adds
`node` and `installation` to every series it scrapes from an agent.

Both processes also export the standard Go runtime and process collectors.

## OTLP export

The controller, agent and operator can also push their metrics to an
OpenTelemetry Collector over OTLP. The OpenTelemetry Prometheus bridge reads
the same registry that serves `/metrics`, so each series arrives under its
`kubeneuron_*` name with the same labels and the same values; there is one
set of instruments, not two. Feed one backend from either OTLP or a scrape of
`/metrics`, not both, or every series is stored twice. With two controller
replicas, only the one that leads pushes; a standby's series are only on its
`/metrics`. The operator does the same when it pushes: with leader election
(the default) only the operator replica that leads pushes, and with
`--leader-elect=false` every replica does. `kubeneuron_controller_leading` is
never pushed.

Export is off until an endpoint is set. For the controller and the agents,
the operator sets the endpoint from `spec.observability.collector`. `Managed`
(what `install.sh` writes on a new installation) and `External` turn export on
and add the resource attributes `k8s.namespace.name`, `kubeneuron.installation`
and `k8s.node.name`; `Disabled` leaves it off. For the operator itself, set the
variables on its Deployment; the manifest, the chart and `install.sh` do not
set them. The standard variables configure it:

| Variable | Effect |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | Collector address; setting either turns export on |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL` | unset or `http/protobuf`, the only transport (port 4318 on a Collector); `grpc` is refused |
| `OTEL_EXPORTER_OTLP_HEADERS`, `_CERTIFICATE`, `_CLIENT_CERTIFICATE`, `_CLIENT_KEY`, `_TIMEOUT` | transport, as in the OpenTelemetry specification |
| `OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_METRIC_EXPORT_TIMEOUT` | milliseconds; defaults 30000 and 10000 |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | resource; `service.name` defaults to `kubeneuron-controller`, `kubeneuron-agent` or `kubeneuron-operator` |
| `OTEL_SDK_DISABLED=true`, `OTEL_METRICS_EXPORTER=none` | turn export off |

Pass credentials for the Collector in `OTEL_EXPORTER_OTLP_HEADERS` (for
example `Authorization=Bearer ...`), never in the endpoint URL: an export
error is logged with the URL it was sent to. Take the value of that
variable from a Secret (`valueFrom.secretKeyRef`): a literal `value:` is
stored in the Deployment object itself. This is for the operator's own
export. For the controller and the agents, the operator passes the credential
of `spec.observability.collector.authorizationSecretRef` itself, and they
send it as written in the Secret. In `OTEL_EXPORTER_OTLP_HEADERS` a comma
separates headers and a `%` starts a percent escape, as in the OpenTelemetry
specification: write a comma that belongs to the value as `%2C` and a `%` as
`%25`.

Telemetry never holds a process up. An unsupported value (another exporter or
protocol) is logged and the process runs without export. At most one batch is
in flight, bounded by the export timeout; a batch that fails is dropped
(series are cumulative, so the next one carries current values) and counted:

| Series | Type | Meaning |
|---|---|---|
| `kubeneuron_telemetry_export_failures_total` | counter | OTLP exports that failed and were dropped; present only while export is on |

At shutdown the last batch is flushed for at most 5 seconds. Detection and
recovery do not depend on telemetry: with the Collector down they work as
before.

No label that KubeNeuron declares carries a person's identity, a credential, an
endpoint URL or the name of a user's workload (namespace, pod, training job).
The operator also exports controller-runtime's client metric
`rest_client_requests_total`, whose `host` label is the address of the
Kubernetes API server.

## Shipped alerts

The dependency profile's `kubeneuron-self` VMRule group covers:
`KubeNeuronControllerDown`, `KubeNeuronControllersAllDown`,
`KubeNeuronControllerNoLeader`,
`KubeNeuronIncidentNeedsHuman`,
`KubeNeuronSignalsDropped`, `KubeNeuronNotificationsDropped`,
`KubeNeuronAgentSpoolBacklog`, `KubeNeuronTLSCertExpiringSoon` (30 days
before expiry), `KubeNeuronAuthFailureBurst`,
`KubeNeuronStackRestoreFailing`, `KubeNeuronActionQueueStuck`,
`KubeNeuronIncidentExpired`, `KubeNeuronAgentEventsRejected`,
`KubeNeuronAgentNeverAcked`, and `KubeNeuronReconcileSlow`, plus the two
workload-safe recovery rules, `KubeNeuronImpactPreviewUnavailable` and
`KubeNeuronCheckpointAdvisoryUnreachable`, which fire only on installations
that opted into those blocks and never trigger remediation. Running your own
Prometheus instead of the reference profile? Load
[`configs/vmalert/self-rules.yaml`](https://github.com/kubeneuron/kubeneuron/blob/main/configs/vmalert/self-rules.yaml):
it has the same rules, and every rule links to its [runbook](runbooks.md)
entry. The rules that read `up` need your scrape jobs named
`kubeneuron-controller` and `kubeneuron-agent`, as the profile's vmagent
names them. `KubeNeuronControllerDown` fires for a controller target that
does not answer, and also when the job `kubeneuron-controller` has had no
target for 3m: under another job name it fires until you rename the job.
When the store holds the controllers of more than one installation or
cluster, it fires for a controller that is gone only when none of them has a
target left. `KubeNeuronControllersAllDown` fires when controller targets are
listed and none with the same `installation` and `cluster` labels has answered
for 3m. The profile's Alertmanager mutes five alerts that need a controller
while it fires, and mutes it while `KubeNeuronControllerDown` fires with the
same labels; the [runbook](runbooks.md#kubeneuroncontrollersalldown) names the
five and the labels this goes by. An Alertmanager of your own has none of this
unless you copy the `inhibit_rules` of the profile's `vmalertmanager.yaml`:
without them every alert is delivered, and an outage of all controllers gives
both critical alerts. `KubeNeuronControllerNoLeader` reads
`kubeneuron_controller_leading` from the scrape of the controllers. It needs
the label `installation` on the scraped controller series, which the profile's
vmagent sets from the Pod label `app.kubernetes.io/instance`: where a scrape
set-up of your own does not set it and one store holds the controllers of more
than one installation, a controller that leads in any of them, or a controller
of an earlier release that answers the scrape in any of them, keeps the alert
quiet for all. When one store holds the controllers of more than one cluster,
the rule tells the clusters apart by the label `cluster`, which the profile
does not set by default: set it on the series of every cluster, as
["Setting `cluster`"](https://github.com/kubeneuron/kubeneuron/blob/main/deploy/kubernetes/dependencies/README.md#setting-cluster)
in the dependency profile's README describes. Where it is not set, a
controller that leads in one cluster, or a controller of an earlier release
that answers the scrape there, keeps the alert quiet for an installation of
the same name in another cluster. The alert is also quiet while a controller
that does not serve the series answers the scrape, as one of an earlier
release during an upgrade. The rule reads only what the answering controllers
report: it also fires when a controller leads and the scrape does not reach it
while a standby answers. A store that only receives the push does not have the
series, so the rule has nothing to read there; the Managed store is such a
store and does not load this group.
`KubeNeuronAgentDown` is not a self-health alert: it is in the
`gpu-liveness` group and goes to the controller webhook, like the GPU-signal
alerts (`Gpu*`) of the `gpu-*` groups.

Two more VMRules ship with the dependency profile, and neither
feeds the controller. `kubeneuron-gpu-recording`
([`configs/vmalert/gpu-recording-rules.yaml`](https://github.com/kubeneuron/kubeneuron/blob/main/configs/vmalert/gpu-recording-rules.yaml))
holds only `record:` rules, the canonical and derived `kubeneuron_gpu_*`
series of the catalog. `kubeneuron-gpu-shadow`
([`configs/vmalert/gpu-shadow-rules.yaml`](https://github.com/kubeneuron/kubeneuron/blob/main/configs/vmalert/gpu-shadow-rules.yaml))
holds the seven shadow-only alerts `ShadowGpuPcieLinkWidthDegraded`,
`ShadowGpuNvlinkLinkDegraded`, `ShadowGpuFailSlow`,
`ShadowGpuThermalHeadroomLow`, `ShadowGpuMemoryThermalHeadroomLow`,
`ShadowGpuMemoryBeyondRepair` and `ShadowGpuRowRemapPending`. Each carries
`kubeneuron_shadow="true"` and `severity: info`, is routed to the
`human-default` receiver ahead of the webhook route, is absent from the
controller's alert-to-class map, and has a
[runbook](runbooks.md#shadow-only-gpu-alerts-route-to-humans-never-to-the-controller)
entry that opens by saying so. They trigger no remediation. None of them has
been exercised on GPU hardware by this project.
