# Alert runbooks

One entry per shipped alert. `runbook_url` on every rule of
`configs/vmalert/gpu-rules.yaml` and `self-rules.yaml`, and of their copy in
the dependency profile, points at the matching heading. The shadow rules
and the alerts the operator gives a managed vmalert (`gpu-alert-rules.yaml`)
carry none; their entries are keyed by alert name. General triage order: check the incident the alert opened
(`kubeneuronctl incidents --node <node>`), then the dashboard, then this
page. In DryRun mode every "playbook" reference below is a logged plan, not
an executed action. An alert alone does not let an Automatic policy replace
the node: until the agent or the node's health profile reports the same
class on that node, the replacement waits for approval, and the incident
says what to check. When the agent or the node's health profile confirms,
the request is withdrawn and the policy re-evaluates the step.

## GPU signal alerts (feed the controller webhook)

### GpuDoubleBitEccVolatile

Uncorrectable (double-bit) ECC error in the last 5 minutes. **Critical.**
Workloads on this GPU may have produced corrupt results. Expect a
`drain-and-reset` incident; verify workloads rescheduled, then confirm row
remap took effect (see `GpuRowRemapPending`). Recurrence after a reset →
RMA path.

### GpuDoubleBitEccAggregate

Lifetime DBE count is elevated (>4). Not an active fault by itself — an
RMA-evaluation signal. On the self-managed stack, or wherever
`gpu-rules.yaml` is loaded, this alert opens an `ecc-dbe-history`
incident; the operator-managed vmalert does not evaluate it.
`ecc-dbe-history` is observe only: KubeNeuron records and notifies it and
runs no step on the node, whatever policy binds the class, and the incident
places no `kubeneuron.io/degraded` taint. A repeat of the alert within the
observation window (24 hours unless the policy sets `window`) joins the
open incident of that GPU and sends no notification; the incident resolves
once the alert has not repeated for that window. A double-bit error the GPU
reports now (XID 48 or `GpuDoubleBitEccVolatile`) opens an `ecc-dbe`
incident of its own. `kubeneuronctl incidents show <id>` prints
`opened by: alert GpuDoubleBitEccAggregate` for an incident this alert
opened. While the incident is `OBSERVING`, `kubeneuronctl status` and the
Overview of the panel do not count it with the other incidents; one line
says how many GPUs have such an incident. Check the trend on the ECC
dashboard panel; pair with `GpuRemappedRowsHigh` to decide replacement.

### GpuRowRemapPending

A row remap is queued and needs a GPU reset to apply. Expect a
`reset-when-idle` incident; the reset must wait for the GPU to be idle. If
it stays pending for days, the node never idles — schedule a maintenance
window.

### GpuRowRemapFailure

Row remap **failed**: memory can no longer be remapped around the fault.
**Critical.** The device is done — expect the `rma` playbook: drain,
quarantine, hardware escalation. Do not return the GPU to service.

### GpuRemappedRowsHigh

≥8 uncorrectable remapped rows: the remap budget (bank exhaustion proxy) is
nearly spent. Plan RMA before `GpuRowRemapFailure` fires in production
hours. The alert opens a `row-remap-budget` incident: the `cloud` policy
pack only observes it, and the `bare-metal-alpha` pack runs the `rma`
playbook, which cordons the node and asks for approval before the drain.

### GpuNvlinkCrcErrors

Sustained NVLink CRC errors. Check cabling/backplane seating and NVLink
topology first — this is frequently mechanical. Expect `drain-and-reset`;
if errors persist across reset, escalate to hardware.

### GpuPcieReplayHigh

PCIe replay storm (>1000/h). Observe first (the shipped policy does):
transient storms accompany thermal events. Persistent → reseat the card /
riser; recurring after reseat → RMA.

### GpuThermalThrottle

HW slowdown/thermal throttle asserted ≥10m. **Facility signal, not a GPU
fault — do not reset.** Check inlet temperature, airflow, and neighboring
nodes; a rack-level pattern means cooling, a single-GPU pattern means a dead
fan or dried paste.

### GpuTempCritical

Sustained >88 °C. Drain the node and investigate cooling immediately;
sustained critical temperature degrades the device.

### GpuPowerBrake

External HW power brake asserted ≥10m — PSU/PDU/facility power event.
Check the power side; not remediable from software.

### GpuExporterDown

dcgm-exporter on the node stopped answering scrapes for 5m, or its series
stopped arriving: an exporter crash, a hung driver or a dead node. The
incident is `exporter-down`, and the controller only records and notifies
it: no data is not evidence of a GPU fault, so no step runs, in any mode and
whatever policy binds the class. Per-GPU alerts with the same `node` and
`cluster` labels are inhibited while this fires (dependency profile); where
only one of the two alerts carries `cluster`, both are delivered. Where
`configs/vmalert/gpu-alert-rules.yaml` raises this alert or
`KubeNeuronAgentDown`, it does not fire while no controller sends series,
nor in the hour after the controller with the same `cluster` and
`installation` labels, or the last controller with the same `cluster` label,
has fallen silent: a node that is lost while that controller is silent too
is reported late, or not at all, and an alert that is already open resolves
about two minutes after that controller falls silent, though the node is
still lost. Check the exporter pod, then `nvidia-smi` responsiveness on the
node.

### KubeNeuronAgentDown

The KubeNeuron agent on the node is unreachable (3m), or on the Managed
metrics path its series stopped arriving. The incident is `agent-down`
("no data from the node"), and the controller only records and notifies it:
no step runs, in any mode and whatever policy binds the class. Check the agent Pod of the node
(`kubectl -n <ns> logs <agent-pod>`, where
`kubectl -n <ns> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName=<node>`
names it),
its `/readyz`, and the mTLS material if it logs TLS errors.

Where the agent on the node last exited with code 78 or 79 and the kubelet
restarts it, the incident says instead that there is no data from the node
because its agent does not start, with the cause and what to check (see
[An agent Pod restarts with exit code 78 or 79](troubleshooting.md#an-agent-pod-restarts-with-exit-code-78-or-79)).
Checked in unit tests; it has not run on a live cluster.

The `up` rule of the dependency profile and of `configs/vmalert/gpu-rules.yaml`
needs an agent target that the scrape finds: if the agent DaemonSet is gone
altogether, it does not fire. Readiness then shows a GPU node whose agent
stopped reporting as `Unknown` with the reason `NoHealthyAgent`, and says
since when its agent has not reported (`kubeneuronctl readiness`, the
panel's Readiness page). `kubeneuronctl nodes` shows, under
`AGENT LAST SEEN`, how long ago each node's agent last registered.

While KubeNeuron replaces a node, the alert fires for the machine the
replacement removed, a few minutes after its agent stopped, and can keep
firing for about an hour. The controller ignores the alert if it finds the
original Node gone.
In a remove-first replacement, an alert that arrives after the replacement
recorded the deletion of the machine and before the deletion is confirmed
opens no `agent-down` incident, unless KubeNeuron could not read the Node.
While the cluster still has the old Node with the same UID, the alert is
recorded in the audit trail of the replacement incident as
`replaced-node-signal` with `removal=unconfirmed`, and no step runs for
it. With the first such record for a fault class and device, the
controller queues one `action_taken` notice of the replacement incident:
`KubeNeuron recorded agent-down for node <node> while it had no confirmation from the cloud provider that the node's machine was deleted. If the machine is still in service, check this signal now. KubeNeuron does not start a separate repair for this report.`
The controller queues no periodic reminder for this record. Delivery
can be retried, so the notice can arrive more than once. If the replacement is then handed to a person
before the deletion is confirmed, the hand-over names `agent-down` among the
signals recorded for the machine and asks you to check them if the machine is
still in service. After a refused deletion that leaves the machine read as
still in the pool, or a hand-over, the alert opens an `agent-down` incident as
usual, unless the deletion is confirmed later.
While the cluster still has the old Node with the same UID,
the alert can appear as `replaced-node-signal` in the audit trail of the
replacement incident. If the Node is gone when the alert arrives, or its
UID differs from the one the controller recorded, look in the controller
log. In those cases the controller skips the alert without adding an audit
entry. Read from the code and from the alert rule.

After `spec.agent.nodeSelector` stops selecting a node, the alert fires for
that node for about an hour after its agent left. This was seen once on a
kind cluster.

Once the controller has loaded the new selector, such a node opens no
`agent-down` incident. While the change is taking effect, an alert can still
open one; KubeNeuron sends the usual notification, then closes the incident
once it sees that the selector excludes the node, and sends the closing
notification. Read from the code.
An incident opened and closed this way was seen once on an EKS cluster with
one NVIDIA T4, on a node whose agent had stopped reporting before the
selector changed.

If the node's agent still reports to the controller, KubeNeuron opens no
incident for the alert: check that the agent Pod on the node is not
restarting and that the agent's metrics reach the metrics store. Checked in
unit tests, and was seen once on a kind cluster. It has not run on a live
cluster.

## Shadow-only GPU alerts (route to humans, never to the controller)

Every `ShadowGpu*` rule in `configs/vmalert/gpu-shadow-rules.yaml` (deployed
as the `kubeneuron-gpu-shadow` VMRule, group `gpu-shadow`) is observation
for people. None of them opens an incident, climbs a ladder or touches a
node, and the isolation is pinned at three levels by unit tests: the names
never start with `Gpu`, so the controller webhook route cannot match them;
every rule carries `kubeneuron_shadow="true"`, which the shipped
Alertmanager config routes to the `human-default` receiver before the
webhook route is consulted; and no shadow name is in the controller's
alert map, so a mis-routed one would be dropped as unknown. They all have
`severity: info`. They read only the canonical and derived
`kubeneuron_gpu_*` series the recording rules produce (see the
[GPU metric catalog](reference-gpu-metrics.md)); a GPU whose exporter does
not report an input has no shadow alert for it, and that silence is No
data, not health. None of these rules has run against GPU hardware in this
tree; the thresholds are starting defaults.

There is no `runbook_url` on these rules yet; the entries below are keyed by
alert name. Every entry begins with the same sentence because it is the
property that matters most: nothing you see here is acted on by KubeNeuron.
Investigation guidance is read-only on purpose. If a shadow alert convinces
you a device needs a reset, drain or RMA, the path is the existing one: the
controller-facing `Gpu*` rule for the same fault, or a human-opened
incident through the controller (see `KubeNeuronIncidentExpired` below for
the command), never an action taken by hand because an info-level shadow
alert fired.

Useful read-only starting points for all of them:

- The **Fail-slow Radar** and **Health & Errors** dashboards
  (`deploy/grafana/`) show the firing series next to its peers; the
  **Remediation & Recovered Capacity** board has a "Cluster/model/node/UUID · shadow
  alerts" panel reading `ALERTS{kubeneuron_shadow="true"}`.
- `kubeneuronctl incidents --node <node>` tells you whether a
  controller-facing rule or the agent has *also* seen something on the node.
  A shadow alert with no incident is the expected state.
- `kubectl -n gpu-operator logs ds/nvidia-dcgm-exporter --tail=200` shows
  whether the exporter is reporting the inputs at all.

### ShadowGpuPcieLinkWidthDegraded

This rule does not trigger remediation and goes to humans. The PCIe link
has trained narrower than its maximum width (`kubeneuron_gpu_pcie_link_width_ratio < 1`)
for 15 minutes. Width, unlike generation, does not drop at idle on a
healthy board, so a sustained ratio below 1 usually means a badly seated
card or riser, a damaged slot, or a host topology that never offered the
full width. Compare `kubeneuron_gpu_pcie_link_width{kind="max"}` and
`{kind="current"}` for the device, check whether other GPUs on the same
node show the same ratio (a host-level limit rather than a device fault),
and look at `kubeneuron_gpu_pcie_replays_per_second` on the Health & Errors
board. On a cloud VM the width is whatever the hypervisor passed through
and may be below the physical maximum by design. Anything mechanical is a
maintenance-window task; `GpuPcieReplayHigh` is the controller-facing rule
for a replay storm.

### ShadowGpuNvlinkLinkDegraded

This rule does not trigger remediation and goes to humans. NVLink replay or
recovery errors have accrued continuously for 15 minutes
(`kubeneuron_gpu_nvlink_errors_per_second{type=~"replay|recovery"} > 0`);
the `type` label on the firing series says which. These are link-level
retraining events, distinct from the CRC flit storm the controller-facing
`GpuNvlinkCrcErrors` rule acts on. Read the per-type rates for the device
and its NVLink peers on the Health & Errors board; a pattern on both ends
of a link points at cabling, the backplane or the NVSwitch, a single device
points at the card. No hardware this project has run on has NVLink, so this
series has never been observed by the project; absence on a Tesla T4 is
correct.

### ShadowGpuFailSlow

This rule does not trigger remediation and goes to humans. The experimental
peer score `kubeneuron_gpu_fail_slow_score_ratio` has been at or above
0.15 for 30 minutes: the device's SM clock ratio has sat at least 15 % below
the median of its `gpu_model` peers while it was throttled, and the model
had at least three devices reporting. The score is recorded only when all
three gates hold, so a device with no sample is unscored, not healthy; a
peer group smaller than three can never score. The peer group is the devices
with the same `gpu_model` and the same `cluster` label, not the node;
without that label on any series it is the `gpu_model` in the store. The GPU
of a single-GPU node is scored when at least three devices of its peer group
report. The formula is in the derived-signals table of the [GPU metric
catalog](reference-gpu-metrics.md). It has not been validated on any peer
group larger than one by this project, so treat it as a pointer, not a
verdict: open the Fail-slow Radar board, compare the device's SM clock ratio
and throttle share by reason against its peers, and check
`kubeneuron_gpu_thermal_headroom_celsius` and `kubeneuron_gpu_power_ratio`
on its GPU Passport. A thermal or power cause usually shows up as
`ShadowGpuThermalHeadroomLow` or a `GpuThermalThrottle` incident on the same
device; a device that is slow with headroom to spare is the one worth a
closer look.

### ShadowGpuThermalHeadroomLow

This rule does not trigger remediation and goes to humans. The GPU has had
at most 5 °C of headroom before its slowdown temperature for 15 minutes
(`kubeneuron_gpu_thermal_headroom_celsius <= 5`); the headroom is the
device's reported thermal margin, or the slowdown threshold minus the GPU
temperature where no margin is reported. This is a facility signal: inlet
temperature, airflow, a failed fan or dried thermal paste. Check whether
neighbouring GPUs and nodes show the same trend on the Fleet Reliability
Overview (a rack pattern is cooling; one device is a fan or paste), read
`kubeneuron_gpu_throttle_share_ratio{reason="thermal"}` to see whether it
is already throttling, and do not reset the GPU: heat is not cleared by a
reset. The controller-facing `GpuThermalThrottle` and `GpuTempCritical`
rules open a `thermal` incident. The shipped policies bind that class to
an observe playbook that records and notifies; a node is drained for
temperature when a policy of your own binds `thermal` to a draining
playbook.

### ShadowGpuMemoryThermalHeadroomLow

This rule does not trigger remediation and goes to humans. GPU memory has
had at most 5 °C of headroom before its maximum operating temperature for
15 minutes (`kubeneuron_gpu_memory_thermal_headroom_celsius <= 5`). Same
causes and same reading as `ShadowGpuThermalHeadroomLow`, for the HBM or
GDDR rather than the die. Whether the Tesla T4 reports a memory temperature
or its limit at all has not been established, so on that hardware the series
may simply be absent, which is No data and correct. Inspect cooling; do not
reset.

### ShadowGpuMemoryBeyondRepair

This rule does not trigger remediation and goes to humans. The derived
hard-fault component named by the `component` label has been set for 5
minutes: `row_remap_failed` (DCGM field 395, a row remap that could not
complete) or `unrepairable` (field 1507, the DCGM 4.x unrepairable-memory
flag). Either means row remapping or page retirement can no longer repair
the device's memory, and the honest disposition is RMA evaluation. For
`row_remap_failed` the controller-facing `GpuRowRemapFailure` rule reads the
same source and runs the `rma` playbook, so expect an incident alongside
this alert; for `unrepairable` no controller rule reads field 1507, so this
alert is the only signal and a person must decide. Read the device's ECC
error rates and its row-remap failed and pending state on the Health & Errors
board and
`kubeneuronctl incidents --node <node>`. Field 1507 has not been observed
on any GPU by this project.

### ShadowGpuRowRemapPending

This rule does not trigger remediation and goes to humans. A row remap has
been pending a GPU reset for 5 minutes, read from the canonical
`kubeneuron_gpu_row_remap_pending` series. It is the shadow twin of the
controller-facing `GpuRowRemapPending` rule, which reads the same DCGM
field (396) from the raw series and schedules `reset-when-idle`; this one
exists to show, in the same Alertmanager, what the canonical series sees.
Expect the controller-facing incident to be the one that acts. If this
fires and `kubeneuronctl incidents --node <node>` shows nothing, the gap is
worth understanding before anything else (a rule evaluation difference, an
inhibited alert, a paused node), and the `GpuRowRemapPending` runbook above
applies. Row remapping is Ampere and later; the series is absent on a
Tesla T4.

## Workload-safe recovery alerts (route to humans)

Both rules read counters that exist only on an installation that opted into
`spec.safety.impactPreview` or `spec.safety.checkpointCoordination.advisory`
([operations](operations.md#checkpoint-coordination-opt-in)). They
describe a courtesy that did not reach its audience, never a fault on a
GPU: no remediation is slower, faster or different because they fired.
One exception: with `impactPreview.requireForApproval` on, the unavailable
preview that `KubeNeuronImpactPreviewUnavailable` reports holds the
approve until a recompute succeeds, so that remediation starts later.
KubeNeuron counts acknowledgements, exits and expiries; it does not
measure saved or lost training progress, and no entry here does either.

### KubeNeuronImpactPreviewUnavailable

This rule does not trigger remediation and goes to humans. An incident
parked for approval and the impact preview for that round could not be
computed, so the approver was offered an incident without the counts they
were promised. The `impact-preview-unavailable` audit row names the reason:
`WorkloadListingTimeout`, `WorkloadListingFailed`, `PayloadTooLarge` or
`NoPendingStep`.

1. Find the round: `kubeneuronctl incidents --state AWAITING_APPROVAL`,
   then `kubeneuronctl incidents impact <id>`; an unavailable preview
   prints its reason in the `UNAVAILABLE` row and lists no workloads.
2. If `requireForApproval` is on, the approve is held until a recompute
   succeeds; rejecting is never held. Recompute from the panel's incident
   drawer or with `POST /api/v1/incidents/<id>/impact-preview/recompute`
   (operator token, `Idempotency-Key`), read the new preview
   (`kubeneuronctl incidents impact <id>`), then approve with its digest
   (`kubeneuronctl approve <id> --round <n> --impact-digest <digest>`).
3. A repeating `WorkloadListingTimeout` means the topology read and the Pod
   listing of the node together take longer than `impactPreview.budget` on
   this fleet: raise the budget (at most 60s). A repeating `PayloadTooLarge`
   means the rendered preview exceeds its record bound: lower `maxItems`. A
   repeating `WorkloadListingFailed` is RBAC or API availability: check that the ClusterRoleBinding `<name>-controller-base`
   and, for a context resolver, `<name>-controller-context-<group>` still
   name the controller's ServiceAccount, and that their ClusterRoles exist.
   Prevention: watch `kubeneuron_impact_previews_total{result="unavailable"}`
   stay at zero for a while before turning `requireForApproval` on.

### KubeNeuronCheckpointAdvisoryUnreachable

This rule does not trigger remediation and goes to humans. Opted-in Pods on a
node whose incident parked for approval could not be stamped with the
`kubeneuron.io/checkpoint-advisory-*` keys. Nothing waited and nothing was
blocked; those Pods were not warned ahead of the approval and will still
receive the bounded request itself if the disruption is approved. The rule
also fires when a round ended without its disruption and a notice could not
be withdrawn; then the `checkpoint-advisory-withdraw` audit row names the
workloads after `unreachable`, and the controller log has
`checkpoint advisory: withdrawal failed` for each, or
`checkpoint advisory: withdrawal listing failed` when the node's workloads
could not be listed.

1. Read the `checkpoint-advisory` audit row of the incident
   (`kubeneuronctl incidents show <id>`): it names the workloads that were
   stamped and, after `unreachable`, those that were not. The error for each
   is only in the controller log:
   `kubectl -n <ns> logs deploy/<name>-controller | grep -F 'checkpoint advisory: stamp failed'`.
   A workload that was gone by then counts as unreachable and logs nothing.
2. In that log, `forbidden` means the controller lost `pods: patch`: the operator binds
   it to the ClusterRole `kubeneuron-controller-checkpoint` while
   `checkpointCoordination.enabled` is true and, after a switch-off, while
   the condition `CheckpointCleanupPending` has the reason `InProgress`;
   check that it is still true on the KubeNeuron. The operator logs a compile only when it fails, so its log
   does not show the change that removed the grant. A context deadline means `advisory.budget` (default
   10s, ceiling 60s) is too short for the number of opted-in Pods on the
   node.
3. If the bounded request itself could not reach the Pods either
   (`kubeneuron_checkpoint_requests_total{outcome="unreachable"}` grows),
   the cause is the same grant; fix the grant, not the budget.

## Self-monitoring alerts (route to humans)

### KubeNeuronControllerDown

A controller is unreachable (3m). If it is the only one, there is no
ingestion, no reconcile walk and there are no notifications; if there are
two, the other can still lead. For a target that does not answer, this alert
mutes none of the five alerts named under `KubeNeuronControllersAllDown`
below: that alert does it when no controller answers.
Check the Deployment (`Recreate` on SQLite and PostgreSQL HA installs — a
rollout implies a short gap), the PVC, and controller logs. Signals are not
lost: Alertmanager retries and agents spool events durably. The alert fires
for a controller target that the scrape finds and that does not answer. It
also fires when the scrape job `kubeneuron-controller` has had no target for
3m; that alert names no Pod. Then either no controller Pod runs, as after
the Deployment is deleted or scaled to zero, or the scrape does not find the
Pods, as when vmagent is down or, in your own Prometheus, the job that
scrapes the controller has another name: name it `kubeneuron-controller`. A
rollout that leaves the job without a target for less than 3m does not fire
it. When the store holds the controllers of more than one installation or
cluster, the alert for a controller that is gone fires only when none of
them has a target left. While the alert for a job without a target fires,
the dependency profile's Alertmanager mutes those of the five alerts that
carry no `cluster` label; where your series carry a `cluster` label, they
are not muted.

### KubeNeuronControllersAllDown

The scrape finds controller targets and none of them has answered for 3m. If
no controller runs, there is no ingestion, no remediation walk and no
notification; the rule cannot tell a controller that is down from one the
scrape does not reach. While this fires, the dependency profile's
Alertmanager inhibits `KubeNeuronAgentDown`, `KubeNeuronSignalsDropped`,
`KubeNeuronNotificationsDropped`, `KubeNeuronAgentSpoolBacklog` and
`KubeNeuronIncidentNeedsHuman` that carry the same installation and cluster
labels; the other alerts still fire. The same Alertmanager mutes this alert
while `KubeNeuronControllerDown` with the same labels fires, so it reaches
you only when no single target has failed for 3m by itself, as when the Pods
are replaced again and again and none ever answers. Check as under
`KubeNeuronControllerDown`: the Deployment, the PVC and the controller logs.

The rule and the muting go by the labels `installation` and `cluster`. A
label that neither alert carries counts as equal; an alert that carries one
of them is not muted by a `KubeNeuronControllersAllDown` that lacks it, nor
the reverse. The profile's vmagent sets `installation` on every series it
scrapes from the controller and the agents. Series that you also push into
the profile's store over OTLP do not carry it, so this alert does not mute
an alert that fires on them while it mutes the scraped copy. Two
installations of the same name in two clusters whose series carry no
`cluster` label are one installation to the rule: it fires only when no
controller answers in either.

### KubeNeuronControllerNoLeader

At least one controller answers the scrape, and none that answers has
reported that it leads for 5m. While no controller leads there is no
ingestion, no remediation walk and there are no notifications. The alert is
for an installation with two controller replicas (PostgreSQL store); a
controller that runs without leader election always reports that it leads.
`KubeNeuronControllerDown` stays quiet in this state, because a standby
answers the scrape. The alert also fires when a controller leads and the
scrape does not reach it while the standby answers.

1. See which Pod holds the Lease:
   `kubectl -n <ns> get lease <name>-controller -o jsonpath='{.spec.holderIdentity}'`.
2. If the holder is a Pod that runs, read its log
   (`kubectl -n <ns> logs <pod>`). If it has
   `leadership acquired; starting the remediation walk`, that Pod leads and
   the scrape does not reach it. If not, it holds the Lease and has not taken
   up the leader's work. After its start, the other Pod logs nothing about
   the Lease while the holder renews it.
3. If the Lease names no holder, or a Pod that is gone, read the log of each
   controller Pod. `Error retrieving lease lock`,
   `Error initially creating lease lock` and a repeated
   `Failed to update lease` are a Pod that could not read, create or write
   the Lease. `taking the lead failed; releasing leadership` is a Pod that
   got the Lease and gave it up again before it led; the process ends after
   that line, so look for it in `kubectl -n <ns> logs <pod> --previous`.
   `another replica leads or can soon take the leader Lease; exiting at
   once` is a Pod that had led and whose process still ran when its time as
   the leader was up; where `the leader Lease was not renewed in time or
   names another replica; no longer acting as the leader` comes before it,
   that line gives the reason. `leadership lost; exiting for a clean
   restart` is a Pod whose part in the election ended, also in a normal stop
   and also for a standby, so this line alone shows neither a fault nor that
   the Pod led. Look for these lines in the previous log as well.
4. A standby is not ready while it cannot reach PostgreSQL, and its log says
   so. While the Lease names a leader, a standby is also not ready while it
   cannot reach that leader. With one controller Pod ready, the `Ready`
   condition of the KubeNeuron resource can name the Pod that is not. While
   the Deployment replaces its Pods, with a problem of the store's schema
   version, or with no controller Pod ready
   (`no controller pod is ready, so no replica is the leader yet`), it says
   that instead and names no Pod.

In a store that only receives the push, as the Managed store, this alert
does not exist: see [When telemetry is lost](observability.md#when-telemetry-is-lost).

### KubeNeuronIncidentNeedsHuman

Automation deliberately stopped: quarantine after flapping, a rejected
approval, or an exhausted escalation ladder. Read the incident's audit
trail (`kubeneuronctl incidents show <id>`), fix or RMA the underlying
issue, then `resolve` with your actor identity. If a step of the incident
cordoned the node, it stays cordoned until `resolve`.

### KubeNeuronSignalsDropped

The ingest queue overflowed — incidents may be missing. Usually a signal
storm or a stalled store. Check controller CPU/IO and the reconcile
latency panel; consider raising alert grouping in Alertmanager during the
storm.

### KubeNeuronNotificationsDropped

Check the kind label. A dead_letter means delivery attempts failed; event or
approval_request means the channel's queue had no room for one: for an
approval request the queue was full, for an event it can have had free
places that it keeps for other messages. **Approval requests may be
among the lost messages.** `kubeneuronctl status` lists the notifications
the controller lost since it started, by cause, with the time and channel of
the last loss. Check Slack/webhook/PagerDuty reachability. An
approval request that a channel did not accept is sent again while the round
waits for a decision; an incident notice that no channel accepted is stored
and sent again until one channel accepts it, see
[Notification delivery](operations.md#notification-delivery). Pending
approvals are visible via `kubeneuronctl incidents --state AWAITING_APPROVAL`.

### KubeNeuronAgentSpoolBacklog

An agent has >100 undelivered events for 15m: the controller is unreachable
*from that node* (network policy, DNS, TLS). The spool is durable and
bounded; events replay on reconnect. Check connectivity from the node to
the controller Service on :8443.

### KubeNeuronTLSCertExpiringSoon

A loaded TLS artifact expires in under 30 days; the `certificate` label
names it. An expired certificate takes agent transport down fleet-wide.

- Issuer Operator, `agent-client-ca` or `controller-server-ca`: the
  operator does not renew CAs. Follow
  [Issuing new CAs](operations.md#issuing-new-cas).
- Issuer Operator, `controller-server-leaf` or `fleet-client-leaf`: the
  operator renews these certificates when 36 of their 90 days are left,
  before this alert fires, and rolls the controller and the agents. If the
  alert fires for one of them, the renewal or the rollout is late: check
  the conditions and events of the KubeNeuron resource, and whether the
  controller Deployment and the agent DaemonSets have rolled out.
- `public-server-leaf` is the certificate in
  `spec.tls.publicServerSecretRef`, under either issuer: renew it where it
  was issued.
- With issuer External, do not wait: rotation is manual and phased. Follow
  the rotation procedure with `hack/tls-rotate.sh` (server and client
  directions separately). The fleet client leaf has a hard 100-day
  ceiling.

### KubeNeuronIncidentExpired

`KubeNeuronIncidentExpired` reports incidents in `EXPIRED`. With the bundled
observability rules, an incident that goes to `NEEDS_HUMAN` triggers
`KubeNeuronIncidentNeedsHuman`. When the approval deadline passes (default
12h), the requested step does not run.
An incident goes to `NEEDS_HUMAN` when one of its earlier steps may have
changed the node, when it still holds its cordon of the node, or when the
requested step had started before a controller restart. A step that could
change the node counts when the history holds its start or its outcome,
unless the history records it as a dry run. Inspect the history with `kubeneuronctl incidents show <id>`,
check the node and its workloads, and finish with `kubeneuronctl resolve <id>`
when the node is safe. The cordon janitor then releases this incident's hold.

Any other incident closes as `EXPIRED`. A fresh signal can open another
incident. To start remediation again without waiting for a signal, run
`kubeneuronctl remediate <node> --class <class> --actor <you>`.
Incidents already closed as expired before the upgrade retain their
history. Check the node for a cordon left by those older incidents before
returning it to service.

Prevention: shorten `spec.approvals.ttl` so a forgotten request fails fast,
or route approvals to a channel with an on-call rotation. Notifications are
droppable by design, so treat this alert — not the Slack ping — as the
reliable signal.

### KubeNeuronAgentNeverAcked

The agent process is alive and serving metrics, but the controller has
never acknowledged its registration — so the faults only this agent
reports are invisible and no agent step can execute on it, while the pod
looks healthy. Metric alerts for the node still open incidents, but no step starts from
such an alert alone. Where the playbook of the incident has a step: for an
alert that names a GPU, KubeNeuron waits about five minutes for a report of
the agent and then hands the incident to a person, and the incident of an
alert that names no GPU goes to a person at once. Until a report
of the agent is stored, a step starts only when the node's health profile
reports the same fault class on the node. An incident that had already
started a step goes on.
`KubeNeuronAgentDown` will NOT fire for this.

1. Read the agent's own verdict:
   `kubectl -n <ns> logs <agent-pod> | grep -i "registration"`, where
   `kubectl -n <ns> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName=<node>`
   names the agent Pod of the node — look
   for `controller registration never acknowledged` and the reason it
   carries (a failed TLS handshake, a `401` or `403` status, a refused
   connection). The reason does not name the controller's address.
2. Follow the identity ladder in
   [troubleshooting](troubleshooting.md#agent-pods-are-running-but-not-ready): CA
   mismatch, expired leaf (hard 100-day ceiling), URI-SAN vs. a recreated
   root UID, Pod-token race.
3. **If the whole fleet is affected at once** (expired leaf or wrong CA),
   do not reach for the phased rotation — that is a planned-change tool. Use
   `hack/tls-emergency-recover.sh` with explicitly approved replacement
   leaf Secrets; it retains both CA bundles and records recovery
   annotations. It needs OpenSSL 1.1.1 or later first on `PATH`; the
   `openssl` of macOS is LibreSSL, which the script refuses. It cannot
   recover an expired CA: follow
   [Issuing new CAs](operations.md#issuing-new-cas).

### KubeNeuronStackRestoreFailing

The accelerator-stack janitor keeps failing to restore a node whose vendor
stack was quiesced for a reset. That node's GPU monitoring is **down**, and
because `GpuExporterDown` inhibits the per-GPU alerts with the same `node`
and `cluster` labels, the blind spot hides itself. Act on this alert, not on
the silence.

1. Read why the restore fails:
   `kubectl -n <ns> logs deploy/<name>-controller | grep -iE "restor|quiesce"`.
   The counter grows only when a restore attempt fails, on the lines
   `restoring node accelerator state failed, will retry` (the host side,
   which the node's agent restores) and
   `restoring accelerator stack failed, will retry` (the node's labels); the error is on the line. While the janitor holds
   the restore for an incident that still runs or is not yet rewound, the
   counter does not grow.
2. Clear the cause the error names, for example the node's agent (see
   [KubeNeuronAgentDown](#kubeneuronagentdown)). The janitor then restores the
   stack; after a try in which the controller's part failed, that can take
   about a minute, or longer when other calls that failed are waiting too.
3. Last resort, by hand on the node: set back to `true` the
   `nvidia.com/gpu.deploy.<component>` labels that the node annotation
   `kubeneuron.io/quiesced-accelerator-stack` lists, which the quiesce set to
   `false`, and confirm the
   device-plugin and DCGM pods return. Re-check
   `kubeneuron_stack_restore_failures_total` stops growing.

### KubeNeuronAuthFailureBurst

More than ten rejected authentications in five minutes on the named API
surface. Either a misconfigured client (a rotated token that some caller
did not pick up) or someone probing. On the `operator` and `webhook`
surfaces the per-source-IP limiter throttles online brute force, so this
is a signal to investigate, not an outage. The `agent` surface has no
such limiter. Check the controller log lines for the source: on the
`operator` surface `operator authentication failed`,
`operator token sign-in failed` or `operator password sign-in failed`; on the
`webhook` surface `webhook authentication failed`, `rejecting Alertmanager
webhook` or `dropping Alertmanager alert for unknown node` (a node outside
the inventory, or one Kubernetes deleted, unless the incident that replaced
it is open or ended less than two hours ago). A single sign-on
that the callback refuses, at the state check, the code exchange, the identity
token or the account check, logs `operator single sign-on refused` with a
reason. It counts in the per-source limiter, so a source that reaches the
limit gets `429` and no line, but it is not counted in
`kubeneuron_auth_failures_total` on any surface, so it does not raise this
alert. On the `operator` surface, a request refused with `503` while too
many authentications are in flight, and one refused with `429` because its
source is blocked and the credential was already refused, count in this
metric but log no line. A failure on the `agent` surface logs no line
either. Verify that the token Secrets match what callers hold. On the `agent`
API, a node whose clock runs several minutes behind is another cause: agents'
ServiceAccount tokens expire after 20 minutes, the kubelet of that node
replaces a token late, and the agent presents it after it has expired. Check
that the node's clock is synchronised. The requests of an agent whose Pod has
not started running yet, as during an agent rollout, are not counted: they are
in `kubeneuron_agent_auth_refusals_total`.

### KubeNeuronActionQueueStuck

Agent actions have been pending for 30 minutes: work was dispatched that
nobody claimed. Usually the target node's agent is unreachable,
unregistered (see **KubeNeuronAgentNeverAcked**), or its lease keeps
expiring. Identify the node from the incident
(`kubeneuronctl incidents --state EXECUTING`) and check that agent first.

### KubeNeuronAgentEventsRejected

The controller semantically rejected events from this node's agent, so the
agent dropped them rather than spooling forever. Detections are being
discarded. The controller rejects an event this way only for its content:
it carries both an XID and a neutral fault, or a fault vendor id that is
not valid. A partial upgrade does not raise this alert: an older
controller's 400 carries no rejection marker, so the agent keeps spooling
those events. Find the source in the log lines
`event permanently rejected by the controller` of the agent pod on that
node: `kubectl -n <ns> logs <agent-pod> | grep "permanently rejected"`.

### KubeNeuronReconcileSlow

The reconcile walk's p99 exceeded 5s for 15 minutes: approvals resume late
and verification windows stretch. Check the open-incident count
(`kubeneuron_incidents`) and store latency — SQLite on a slow PVC and a
large open-incident backlog are the usual causes. Controllers that a label
other than those of the Pod and its node tells apart, such as `installation`
or `cluster`, are judged each by itself, and the summary names the
installation and the cluster where the series carry those labels. Where one
store holds both the scraped and the pushed series of a controller, the
alert fires once for each. In a store that keeps the dotted OTLP names
`service.instance.id` or `k8s.node.name` as labels, each process is judged
by itself, and a change of leader starts the 15 minutes again.
