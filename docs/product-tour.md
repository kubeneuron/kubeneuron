# Product tour

What KubeNeuron does and how you use it, on live, moving data. The panel
and Grafana visuals below were captured against a real controller driving
a simulated four-node GPU fleet (`go run ./test/paneldemo .` — the same
controller code and API as production, run in-process with the repository's
sample playbooks in `configs/`, with synthetic XID events). The identical flow has also been proven end to end on real
hardware — see [Proven on real hardware](#proven-on-real-hardware).

**Demo video:** [kubeneuron-demo.webm](assets/tour/kubeneuron-demo.webm) —
one take: connect, inspect a parked incident, approve the destructive step
as a named human, watch the ladder finish, hit the big red button.

## What you are looking at

KubeNeuron is a vendor-neutral GPU fleet reliability control plane: it
detects degradation, protects workloads, automates safe recovery, and
measures recovered capacity. Kernel-log detection ships for NVIDIA (validated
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

Filter chips (active / awaiting approval / needs human / closed) keep the
queue readable at fleet scale. Row-remap events (`row-remap-ok`, XID 63)
ride observe-first playbooks; the ECC double-bit error walked
drain-and-reset; the H100 that fell off the bus is parked at its reboot
approval gate.

![Incidents](assets/tour/03-incidents.png)

## 4. Destructive steps wait for a named human

Clicking an incident opens its drawer: metadata, **playbook progress**
(cordon ✓ → drain ✓ → collect-bundle ✓ → reboot, waiting), and the audit
timeline. `Reboot` is declared `approval: Required` in the playbook — a
CRD admission rule refuses reboot playbooks without it — so the incident
holds in `AWAITING_APPROVAL` until someone decides or the approval TTL
(`spec.approvals.ttl`, 12h by default) runs out. Approve and Reject exist only in that state.

![Approval gate in the incident drawer](assets/tour/04-drawer-approval.png)

## 5. The audit trail is the system of record

Click any incident: its full history renders as a timeline — every state
transition, the acting identity, each step's outcome. The golden-ringed
entry is the human approval, recorded as `user:demo` — the identity that
signed in, not a free-text claim; OIDC sign-ins carry the verified email
and actions with the shared static token are marked `token:<name>`. In DryRun mode every action is stored as
`DRY-RUN: would execute …` — the workflow runs end to end, the node stays
untouched.

![Approved incident with the full audit timeline](assets/tour/05-approved.png)

This trail survives controller restarts and upgrades, each covered by an
automated test. A takeover is covered by a controller test: a second
controller takes over an incident that the first left in the middle of a
step, on a SQLite and on a PostgreSQL store, and the trail keeps every
earlier entry and goes on without a gap. The step, which runs through the
node's agent, continues under the approval already given. The test does not
run the leader election itself and has not run on a cluster.

## 6. The big red button

One click pauses all automation globally: incidents hold position, nothing
new executes, the pause itself is audited, and a banner stays up until an
(audited) resume. Two more independent brakes exist — per-node pause via
`GPUNodeConfig` and time-boxed `GPUMaintenanceWindow`s.

![Automation paused](assets/tour/06-paused.png)

## 7. Grafana: the fleet on one screen

The shipped dashboard (`deploy/grafana/kubeneuron-dashboard.json`,
35 panels) leads with the recovery row a capacity owner reads — GPU-hours
degraded and returned to service, unattended-recovery share, MTTR p50/p90
by class — and then covers both the fleet and KubeNeuron itself: incident
states and rates, playbook step outcomes, escalations, gate denials, agent
event delivery and spool backlog, reconcile latency, notification drops,
and TLS expiry. The dependency profile
(`deploy/kubernetes/dependencies/`) installs a VictoriaMetrics stack whose
vmagent scrapes the controller, agents, and operator automatically; point
any Grafana at it and import the dashboard (UID `kubeneuron-overview`).

![Grafana overview dashboard](assets/tour/grafana-dashboard.png)

The DCGM panels (ECC errors, GPU temperature) fill in when dcgm-exporter
runs on the nodes; the alert pack next to the dashboard
(`KubeNeuronIncidentNeedsHuman`, `KubeNeuronAgentSpoolBacklog`,
`KubeNeuronTLSCertExpiringSoon`, …) ships with per-alert
[runbooks](runbooks.md).

## 8. The operator console

An interactive operator console — **[open it live](https://kubeneuron.com/console)**
— presents the same incident model as three focused views. Every value
below is from a real remediation cycle recorded on live EKS (g4dn / Tesla
T4): a kernel-injected XID 79 (`fell-off-bus`) that walked
cordon → drain → approval → `ReplaceNode` → close-as-replaced.

<video controls autoplay muted loop playsinline poster="assets/tour/console-incidents.png" style="width:100%;border-radius:10px">
  <source src="assets/tour/console-demo.webm" type="video/webm">
  <source src="assets/tour/console-demo.mp4" type="video/mp4">
</video>

The **incident** view is master/detail: the escalation ladder as a
timeline, the destructive step held at an approval gate, the raw kernel
signal and its classification, and the audit trail — including
evidence-based reset refusal, where a virtualized instance has no PCI
reset and the console shows the cloud replace substituted for it.

![Operator console — incident detail with the escalation ladder and approval gate](assets/tour/console-incidents.png)

The **fleet** view is a node map: every GPU node with its accelerators,
ECC state, temperature, utilization, and exactly where it sits in
remediation — healthy, observing, cordoned, remediating, needs-human, or
replaced.

![Operator console — fleet node map](assets/tour/console-fleet.png)

The **playbook** view renders each escalation ladder as a step flow. The
whole-node rungs (`Reboot`, `RecycleNode`, `ReplaceNode`) are forced to
require approval by the compiler, and the engine asks approval for every
step that runs on the node, `GPUReset` included; the action catalog beside
it is the closed set of allow-listed steps.

![Operator console — playbook editor and action catalog](assets/tour/console-playbooks.png)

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

## Proven on real hardware

In an earlier AWS EKS run on a Tesla T4 (g4dn, AL2023 NVIDIA AMI),
the agent ran the host's
`nvidia-smi` from inside its distroless image via `spec.agent.hostTooling`
mounts and registered the physical GPU (UUID, model, node boot ID).
In rc.2, with node-level actions off, the agent asks the NVIDIA container
runtime for access to the GPUs and driver utilities by default. This
inventory path uses no host mounts. See the [operations guide](operations.md#nvidia-host-tooling-in-the-agent-daemonset).

The earlier run injected this line into the kernel log:

```text
NVRM: Xid (PCI:00000000:00:1E.0): 79, pid=1234, GPU has fallen off the bus.
```

The injected signal triggered the full cordon → drain → **approval** → reboot → uncordon
dry-run ladder with the approver identity in the audit trail:

```text
OPEN → EVALUATING          [system]           evaluate
EVALUATING → EXECUTING     [system]           cordon   DRY-RUN: would execute platform.cordon
EVALUATING → EXECUTING     [system]           drain    DRY-RUN: would execute platform.drain
EVALUATING → AWAITING_APPROVAL [system]       reboot   step requires human approval
AWAITING_APPROVAL → EXECUTING [token:e2e2-human] reboot DRY-RUN: would execute agent.reboot
EVALUATING → EXECUTING     [system]           uncordon DRY-RUN: would execute platform.uncordon
EXECUTING → VERIFYING      [system]           uncordon
```

## What this tour deliberately did not show

Broad destructive autonomy. `executionMode: Enabled` — real (non-dry-run)
side effects — is supported but off by default, confined by
`spec.safety.destructiveExecution` (a non-empty node selector plus an
exact acknowledgement) and enforced at admission, compilation, controller
dispatch, and the agent executor. Section 8 shows exactly that confined
path live: a real `ReplaceNode` terminating an EKS instance. Autonomy
beyond the confined blast radius stays deliberately gated, and per-device
GPU reset remains hardware-gated (bare metal). DryRun with human-approved,
audited workflows is the recommended production mode today.
