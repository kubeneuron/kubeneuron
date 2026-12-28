# Product tour

What KubeNeuron does and how you use it, shown on generated sample data. The panel and Grafana pictures below were captured from a simulated four-node GPU fleet (`go run ./test/paneldemo .`): the controller code and API of the product, run in-process with the repository's sample playbooks in `configs/` and synthetic XID events. No cluster and no GPU hardware is involved.

## What you are looking at

KubeNeuron is a vendor-neutral GPU fleet reliability control plane: it
detects degradation, automates recovery steps when policy allows, and
reports how incidents end. Kernel-log detection ships for NVIDIA (validated
on hardware) and AMD (CPU-only evidence); the fault envelope and accelerator
seam are vendor-agnostic by construction.

Three components, all shipped as distroless images:

| Component | Runs as | Job |
|---|---|---|
| **operator** | Deployment | compiles your CRDs into an immutable config snapshot; owns controller/agent workloads |
| **controller** | Deployment (1 replica SQLite / 2 replicas PostgreSQL HA) | the incident state machine, safety gates, REST API, this panel |
| **agent** | DaemonSet on the nodes `spec.agent.nodeSelector` selects (every node when unset) | kmsg XID watcher, `nvidia-smi` runtime evidence, action executor over mTLS |

## 1. Sign in as yourself

The controller serves an embedded control panel (no separate deployment).
See [Signing in to the panel](operations.md#signing-in-to-the-panel) for the sign-in options and session limits.

![Login](assets/tour/01-login.png)

## 2. The fleet at a glance

The Overview answers "does anything need me?" in one look: stat cards for
active incidents, pending approvals, and agent health; **fleet health
cards with a per-GPU grid** — every square is one physical GPU, amber
when it has an incident in flight, red when it waits on a human, and grey when the node's agent has not
reported in the last three minutes: the square is then the last inventory
that agent sent, and "GPUs watched" does not count it; and a
recent-activity feed. Here: an A100 production pair, an H100 trainer, and
a T4 inference box — 28 GPUs.

![Overview](assets/tour/02-overview.png)

## 3. Incidents, filtered to what matters

Filter chips (active / awaiting approval / needs human / closed) keep the queue readable at fleet scale. In the Incidents header, `live` means the last list refresh succeeded. Read `Step mode so far` under the incident ID for recorded step results. Neither label predicts how the next step will run. The pictures in sections 3–5 show older labels. The `dry-run` beside each ID and the `Mode` row in section 4 show the mode at opening. In this picture four sample incidents wait for a decision: two row-remap incidents (`row-remap-ok`, XID 63) on the `reset-when-idle` playbook, an ECC double-bit error on `drain-and-reset`, and an H100 that fell off the bus on `fell-off-bus`.

![Incidents](assets/tour/03-incidents.png)

## 4. Destructive steps wait for a named human

Clicking an incident opens its drawer: what is known about the incident (class, node, fault location, the approval request), **playbook progress** (cordon ✓ → drain, waiting) and the audit timeline. Here the drain waits for a decision: the incident holds in `AWAITING_APPROVAL` until someone decides or the approval TTL (`spec.approvals.ttl`, 12h by default) runs out. Approve and Reject exist only in that state. A `Reboot` step must be declared `approval: Required`: a CRD admission rule refuses reboot playbooks without it.

![Approval gate in the incident drawer](assets/tour/04-drawer-approval.png)

## 5. The audit trail is the system of record

Click any incident: its full history renders as a timeline — every state
transition, the acting identity, each step's outcome. The gold-ringed entries record the human approval as `user:demo` — the identity that
signed in, not a free-text claim; OIDC sign-ins carry the verified email
and actions with the shared static token are marked `token:<name>`. In DryRun mode a simulated step is stored with a result such as `DRY-RUN: would execute …`. Not every step after a switch to DryRun is simulated. A step whose action a node's agent had already taken up before the switch can still be waited for and recorded as it ran; after a controller restart this needs that the agent had already answered or still held an unexpired lease on the action within the step's timeout. A restore of an accelerator stack can run for real when the incident's recorded quiesce on that node is confirmed. Neither is certain to succeed. `Step mode so far` in the list and in the drawer sums up what the recorded step results say.

![The audit trail after a human approval](assets/tour/05-approved.png)

This trail survives controller restarts and upgrades, each covered by an
automated test. A takeover is covered by a controller test: a second
controller takes over an incident that the first left in the middle of a
step, on a SQLite and on a PostgreSQL store, and the trail keeps every
earlier entry and goes on without a gap. The step, which runs through the
node's agent, continues under the approval already given. The test does not
run the leader election itself and has not run on a cluster.

## 6. The big red button

One click pauses all automation globally: incidents hold position, nothing
new executes, the pause itself is audited, and an "Automation paused" notice
with a **Resume** button stays in the side bar until an (audited) resume. Two more independent brakes exist — per-node pause via
`GPUNodeConfig` and time-boxed `GPUMaintenanceWindow`s.

![Automation paused](assets/tour/06-paused.png)

## 7. Grafana: the fleet on one screen

The shipped dashboard (`deploy/grafana/kubeneuron-dashboard.json`,
35 panels) leads with the recovery row a capacity owner reads — degraded
GPU-hours by how each incident ended, unattended-recovery share, MTTR p50/p90
by class — and then covers both the fleet and KubeNeuron itself: incident
states and rates, playbook step outcomes, escalations, gate denials, agent
event delivery and spool backlog, reconcile latency, notification drops,
and TLS expiry. The dependency profile
(`deploy/kubernetes/dependencies/`) installs a VictoriaMetrics stack whose
vmagent scrapes the controller, agents, and operator automatically; point
any Grafana at it and import the dashboard (UID `kubeneuron-overview`).

![Grafana overview dashboard](assets/tour/grafana-dashboard.png)

In this picture the recovery row is empty: its panels fill in as incidents
close, and none of the four sample incidents has closed yet. The picture
shows an older title on the first panel. Resolved incidents include those
closed by a person or without a remediation step, so that panel does not
say whether a GPU was available again.

The DCGM panels (ECC errors, GPU temperature) fill in when dcgm-exporter
runs on the nodes; the alert pack next to the dashboard
(`KubeNeuronIncidentNeedsHuman`, `KubeNeuronAgentSpoolBacklog`,
`KubeNeuronTLSCertExpiringSoon`, …) ships with per-alert
[runbooks](runbooks.md).

## 8. The fleet view

The **Fleet** view lists the nodes the controller knows: for each node the
number of GPUs and their model, the partition topology, whether the node is
paused, and when its agent was last seen. Like the pictures above, it was
captured from the simulated fleet (`go run ./test/paneldemo .`), with
generated sample data.

![Fleet view of the panel, generated sample data](assets/tour/panel-fleet.png)

## Using it day to day

Everything the panel shows is also in the CLI and REST API:

```console
$ kubeneuronctl incidents               # list, filter by state/node
$ kubeneuronctl incidents show <id>     # detail and audit trail for that incident
```

Review the pending step and its impact, then run the approval command printed
for that round.

Pause automation for this installation. A step already running can finish.

```console
$ kubeneuronctl pause
```

Resume automation when you are ready for it to act again.

```console
$ kubeneuronctl resume
```

Configuration is CRDs all the way down — playbooks, policies, maintenance
windows, per-node overrides — compiled by the operator into an immutable,
digest-addressed snapshot (invalid config fails closed; the running
controller keeps its last good snapshot):

```console
$ kubectl get kubeneurons,gpuplaybooks,gpuremediationpolicies
```

See the [operations guide](operations.md), [install guide](install.md),
and [REST API reference](reference-api.md).

## What this tour deliberately did not show

Broad destructive autonomy. `executionMode: Enabled` — real (non-dry-run)
side effects — is supported but off by default, confined by
`spec.safety.destructiveExecution` (a non-empty node selector plus an
exact acknowledgement) and enforced at admission, compilation, controller
dispatch, and the agent executor. Autonomy
beyond the confined blast radius stays deliberately gated, and per-device
GPU reset remains hardware-gated (bare metal). DryRun with human-approved,
audited workflows is the recommended production mode today.
