# KubeNeuron

**A vendor-neutral GPU fleet reliability control plane that detects
degradation, automates recovery steps when policy allows, and reports how
incidents end.**

KubeNeuron models GPU and driver signals (XID errors, ECC faults, row-remap
exhaustion, NVLink/PCIe degradation, thermal events) as an audited,
policy-driven escalation ladder: observe → workload restart → GPU reset →
drain-and-reset → reboot → driver remediation → hardware escalation.

!!! warning "Status: dry-run by default; confined destructive execution supported"
    The end-to-end **dry-run** loop is implemented and tested, and remains
    the default and recommended mode. `Enabled` mode (real side effects) is
    supported but off by default: it must be confined by
    `spec.safety.destructiveExecution` (a non-empty node selector plus an
    exact acknowledgement), enforced at admission, compilation, controller
    dispatch, and the agent executor. The EKS, AKS and GKE replacement paths each completed on a live cluster with CPU nodes and synthetic accelerator capacity. On accelerator hardware, EKS and AKS were each run once on a Tesla T4 node pool: add-first and remove-first, with a fault reported by the test on a healthy GPU. On GKE, only remove-first was run, once, on a node with a Tesla T4; add-first on GKE is not validated on accelerator hardware; start in DryRun. See the [live cloud evidence table](reference-capabilities.md#live-cloud-evidence) for what was tested and how.

## Why KubeNeuron

- **Typed, closed remediation actions** — configuration can select actions
  and scripts, never inject commands.
- **Fail-closed safety at every layer** — dry-run by default, concurrency
  caps, cooldowns, flap quarantine, human approvals with TTL, maintenance
  windows, per-node pauses, and a transactional audit trail for every
  transition.
- **Two detection paths** — kernel-log XIDs seconds after they happen
  (agent fast path) and metric alerts from vmalert, sent straight to the
  controller by the Managed store or through your Alertmanager (slow
  path), converging on one incident per (target, class).
- **No new trust surface for actions** — agents poll a durable work queue
  over their existing mTLS + Pod-token channel; nodes accept no inbound
  actions and hold no server certificate. The agent's only listener is
  plain HTTP on port 9402, for probes and metrics.

## Where to start

| I want to… | Read |
|---|---|
| See the loop work in 15 minutes, no GPU | [Quickstart](quickstart.md) |
| Install on a cluster | [Production install](install.md) |
| Run it day-2: tokens, pauses, backups, metrics | [Operations](operations.md) |
| Write or tune remediation behavior | [Playbook authoring](playbook-authoring.md) |
| Understand why each XID maps where it does | [XID catalog](xid-catalog.md) |
| Know exactly what ships for my vendor | [Capability matrix](reference-capabilities.md) |
| Understand the architecture and its honest limits | [Design](design.md) |

See [Data and privacy](data-and-privacy.md) for agent privileges, stored data and outbound connections.
