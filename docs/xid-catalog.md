# XID Error Catalog

Which NVIDIA XID errors KubeNeuron reacts to, and why. The authoritative
classification table is `internal/detect/xid.go`; this document explains the
reasoning. Reference: [NVIDIA XID errors documentation](https://docs.nvidia.com/deploy/xid-errors/).

XID codes not listed here are still counted (metrics + event archive) but
open no incident.

## Hardware-critical — act immediately

| XID | Meaning | Response | Why |
|---|---|---|---|
| **48** | Double-bit ECC error | `drain-and-reset` | Uncorrectable memory fault. Workloads on this GPU are producing corrupt results or crashing. After the reset, check that the row remap took effect: KubeNeuron's own check after the reset does not read the remap state, and a remap still pending reaches it only as the `GpuRowRemapPending` alert below. Recurrence points to RMA. |
| **95** | Uncontained ECC error | `drain-and-reset` | GPU state is corrupt beyond containment. Same treatment as 48; recurrence → RMA. |
| **64** | Row remap failed | `rma` | The row remap could not be recorded, so the memory fault cannot be retired in place. The `rma` playbook cordons and drains the node, collects a bundle and opens a ticket, each step with approval where it is marked; it does not reset the GPU, and the node stays cordoned for hardware service. |
| **79** | GPU has fallen off the bus | `fell-off-bus` (drain → reboot, approval) | The device vanished from PCIe; a GPU reset can't reach it. Only a reboot (or power cycle) can bring it back. Recurrence indicates hardware (riser, power, board) → RMA. |
| **74** | NVLink error | `drain-and-reset` | Link-level fault. Often recoverable by reset. If the reset or the check after it fails, the ladder escalates to `reboot`. A fault that resolves and comes back 3 times within 24 h goes to a person (flap protection); recurring NVLink errors suggest cabling or topology. |

## Driver / GSP — reset ladder

| XID | Meaning | Response | Why |
|---|---|---|---|
| **119** | GSP RPC timeout | `gpu-reset` (idle GPU only) → `drain-and-reset` → `reboot` → `driver-reinstall` (file install only) → `rma` | GSP firmware stopped responding. Usually a reset clears it; persistent recurrence means a driver/firmware problem. `gpu-reset` resets only a GPU nothing is using and otherwise stops for a person; each later rung runs when the one before it fails. |
| **120** | GSP error | same as 119 | Same subsystem, same ladder. |

## Contained / informational — surgical response

| XID | Meaning | Response | Why |
|---|---|---|---|
| **94** | Contained ECC error (A100+) | `workload-restart` | The error was contained to one workload's context. Only that workload is corrupt — evict it, keep the GPU in service. If the eviction or the check after it fails, the ladder escalates to `drain-and-reset`. A fault that resolves and comes back 3 times within 24 h goes to a person (flap protection): containment may be masking a degrading part. |
| **63** | Row remap recorded | `reset-when-idle` | The recovery mechanism worked: a failing row was retired. The remap applies on the next reset, so there is no urgency — wait for idle instead of evicting work. |
| **92** | High single-bit ECC rate | observe | Corrected errors — no data corruption. Watch the trend; combine with volatile SBE counters before acting. |

## Application-level — observe first

| XID | Meaning | Response | Why |
|---|---|---|---|
| **13** | Graphics engine exception | observe (`xid-app`) | Almost always a workload bug (bad kernel, OOB access). Suspect hardware only when different workloads trip it on the same GPU. |
| **31** | GPU memory page fault | observe (`xid-app`) | Same: an application dereferencing bad pointers, not a hardware fault — unless it recurs across workloads. |
| **43** | Reset channel verification error | observe (`xid-app`) | Usually secondary to an application termination or another GPU fault. Tracked for correlation, never acted on alone. |
| **46** | GPU stopped processing | observe (`xid-app`) | App crash noise. Tracked for correlation, never acted on alone. |

All four share the class `xid-app`: each opens or joins the same observe
incident and counts toward one threshold for the class, not for each code. It
is 3 in 1 h with the file install and the operator's baseline policies, and,
where a policy sets no threshold of its own (as the installer's cloud
policies), 10 in 24 h. Reaching it sends a notification; no step runs on the
node. Read from the code.

## Non-XID signals (metrics path)

See `configs/vmalert/gpu-rules.yaml`:

- **ECC DBE volatile counters** — metrics backstop for XID 48/95.
- **ECC DBE lifetime counter above 4** (`ecc-dbe-history`): a record of past
  errors, not an active fault. Recorded and notified, never acted on; see
  [the runbook](runbooks.md#gpudoublebiteccaggregate).
- **Row remap pending / failure / uncorrectable rows ≥ 8** — remap lifecycle
  and bank-exhaustion proxy; the last is an RMA-evaluate signal.
- **Thermal throttle / temp > 88 °C / power brake** — facility problems.
  Draining protects workloads, but resetting the GPU fixes nothing — these
  route to observe, not to the reset ladder.
- **NVLink CRC errors** (`nvlink`): the same class and ladder as XID 74.
- **PCIe replay storms** (`pcie`) — a link degradation trend; observe.
- **Exporter down** (`exporter-down`): a monitoring gap, not a fault. The
  controller records and notifies it and never runs a step for it.
- **The Kubernetes Node reports an accelerator fault** (`accelerator-fault`)
  or **fewer allocatable devices than capacity** (`accelerator-unallocatable`):
  read from Node conditions and labels by the experimental
  [health profiles](accelerator-health.md).
- **Agent heartbeat stale** (`agent-down`): no data from the node. Recorded
  and notified, never acted on: every rung above observe would run through
  the agent that stopped answering.
