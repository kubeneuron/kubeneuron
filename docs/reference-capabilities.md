# Capability matrix — what ships, per vendor

This page answers one question honestly: **is KubeNeuron really
vendor-neutral?** The product sentence says "a vendor-neutral GPU fleet
reliability control plane". That is a statement about construction, not about
shipped support, and the difference is exactly what this table records.

Every cell below was derived by reading the code, not the roadmap. A cell that
says *shipped* names the file that backs it. Where the code is weaker than a
reader would assume, the note says so.

## Agent signals with node-level actions disabled

| Source | What the agent can observe |
|---|---|
| NVIDIA DCGM hostengine | Field 230 reports the most recent numeric XID. Repeated identical XIDs between polls may be missed, so an `xid-app` threshold may never be reached. The shipped exporter profile omits field 230. Without a readable kernel log or a reachable DCGM hostengine, numeric XIDs are unavailable. A CPU-only test uses a DCGM fixture to verify that an XID reaches the controller and opens an incident. |
| NVIDIA SMI | When available, successive samples can show a rise in volatile uncorrectable ECC errors or a transition to row-remap failure. Neither reading supplies a numeric XID. |
| AMD kernel log | Without kernel log access, kernel ring timeouts (`driver-hang`) and kernel PCIe errors (`pcie`) are unavailable. The agent reads the kernel log from the node's journal where it can; see [Kernel log from the journal](#kernel-log-from-the-journal). |
| AMD SMI | Not read in an operator-managed installation: the operator does not set the agent's `--amd-detection` flag. With it set, ECC counts come from amd-smi and retired pages only from the rocm-smi fallback. |

## Kernel log from the journal

With node-level actions disabled, the agent reads kernel entries from one
read-only journal directory per node (experimental). The controller
chooses the directory from the node's OS image with the table in
`internal/controller/journal_os_images.go`; an override in
`spec.agent.kernelLog.journal.nodeOverrides` comes first. OS names
describe the node images the table matches, nothing more. Sources were
reviewed on 2026-11-19.

| Node image | Directory | Status | Source |
|---|---|---|---|
| Amazon Linux 2023 (EKS) | `/var/log/journal` | journal files readable by an unprivileged Pod, checked on a live node (AL2023.12.20261112, EKS v1.34.12); kernel record to incident through the agent not yet checked | [AL2023 journald](https://docs.aws.amazon.com/linux/al2023/ug/journald.html) |
| Bottlerocket (EKS) | `/var/log/journal` | from documentation, not checked | [Bottlerocket restricted filesystem](https://bottlerocket.dev/en/os/1.50.x/concepts/restricted-filesystem/) |
| Container-Optimized OS (GKE) | `/var/log/journal` | journal files readable by an unprivileged Pod, and an injected kernel record read from the journal opened an incident through the agent, checked once on a live CPU node (Container-Optimized OS, kernel 6.12.105+, GKE v1.35.8-gke.1796000) | [GKE node images](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/node-images) |
| Ubuntu (GKE, AKS) | `/var/log/journal` | from documentation, not checked | [GKE node images](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/node-images), [AKS kubelet logs](https://learn.microsoft.com/en-us/azure/aks/kubelet-logs) |
| Azure Linux (AKS) | `/var/log/journal` | from documentation, not checked | [AKS kubelet logs](https://learn.microsoft.com/en-us/azure/aks/kubelet-logs) |
| kind node image | `/run/log/journal` | checked on kind (Debian-based node image): the label, the mount and the move between agent DaemonSets (`hack/kind-journal.sh`) | [kind node image](https://kind.sigs.k8s.io/docs/design/node-image/) |

Another image keeps the agent without a journal mount, and its kernel log
source reads `os-image-not-recognized`. If the agent cannot read the
mounted journal, for example because of file permissions or a security
module, the source reads `journal-unreadable`; KubeNeuron adds no
privilege for it.

The agent skips what it cannot read in the journal and reads on:

- an entry it cannot decode or that is too large to read in one cycle;
- an archived journal file it cannot read or that was removed before it
  was read;
- the oldest journal files, beyond the newest 128;
- the entries between a saved read position it cannot use and the end of
  the journal, where it starts again.

Any kernel fault in what it skipped is lost and opens no incident. The
source reads `journal-unreadable` from the skip until ten minutes after
the last one, and `kubeneuron_agent_journal_unreadable_entries_total`
counts the skips. The agent does not store or log the content of what it
skipped.

## Live cloud evidence

In the guides, the marks "Run once" and "Seen once" that name an Amazon EKS, AKS or GKE cluster with one NVIDIA T4 describe runs on pre-release builds. Remove-first on an autoscaled GKE pool was run once, on a pre-release build of v1.0.0-rc.3.

On Amazon EKS, in a node pool with real NVIDIA Tesla T4 GPUs, KubeNeuron replaced a node twice under an Automatic policy, with no manual approvals: add-first, then remove-first on the node that had replaced the first. Each fault was injected as an NVIDIA XID 79 line in the node's kernel log; the GPU itself was healthy. The test also reported each fault as a Node condition, in the form of the EKS node monitoring agent, which was not installed: `AcceleratedHardwareReady=False` with the reason `NvidiaXID79Error`, kept on the Node until the Node was deleted. KubeNeuron verified each new node by readiness, advertised capacity and the device inventory its agent reported, and the driver answered; device health was not checked. While each new node was verified, the condition on the Node of the removed machine and the KubeNeuronAgentDown alert for it were recorded in the audit trail of the incident that replaced the node: no other incident opened, and neither replacement needed a person. Separately from KubeNeuron, the run checked the GPU on each new node with nvidia-smi (Tesla T4, driver 580.178.04) and the CUDA vectorAdd sample, which passed. This was run once, on 25 November 2026, on images built from commit 3fe83723d270e0e3615a37f4d62d51383a67b297 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest).

Add-first and remove-first replacement each completed once on an EKS fixed-size node group with NVIDIA T4 nodes, with a synthetic GPU fault signal. KubeNeuron observed the accelerator inventory and driver response on both replacement nodes. Device health was not checked. Add-first opened no separate agent-down incident for the removed node. In remove-first, `accelerator-unallocatable`, `agent-down` and `exporter-down` incidents opened for the node being removed before its deletion was confirmed; KubeNeuron ran no step for them, and they were marked `SUPERSEDED` when the replacement was verified. On AKS, add-first and remove-first each completed once on a fixed-size pool with NVIDIA T4 nodes, with a synthetic GPU fault signal. KubeNeuron observed the accelerator inventory and driver response on both replacement nodes. Device health was not checked. For both removed nodes the controller logged that it ignored the alert, and no agent-down incident opened.

In runs on 11 December 2026 (UTC), on pre-release builds, on clusters with NVIDIA T4 nodes, the following was also seen. Each item names the clouds where it was seen.

- **Fault read by the agent (EKS, GKE).** The test wrote an XID 79 line to the node's kernel log and set no Node condition. The agent read the line and the incident opened from that read. The GPU itself was healthy.
- **Accelerator inventory (EKS, AKS, GKE).** The agent reported the node's Tesla T4. No other GPU model was read.
- **Reset capability (EKS, GKE, AKS).** On EKS and GKE the agent reported that the guest has no PCI reset for the device and did not declare the reset capability; on EKS a requested reset was refused. On AKS the agent declared the reset capability, and no reset was requested there. No reset ran on any of them.
- **Impact preview (EKS, AKS).** It was computed each time an incident waited for an approval: at each of the two approvals of a reboot incident on EKS, and at each of the three approvals of the add-first replacement on AKS. Every preview showed the `whole-device` layout and device actions refused; the EKS previews showed no Pod eligible for checkpoint.
- **Quick health check (EKS, GKE).** Requested by the operator and run by the agent as `dcgmi diag -r 1` through its configured `dcgmi` client. On EKS it completed before the agent Pod restarted, and another completed afterwards. On GKE it ran and ended as failed.
- **Reboot (EKS).** A reboot playbook ran with dry-run off: drain and reboot were approved, the reboot ran, the Node came back Ready with a new boot ID and was uncordoned, and the incident was resolved. On a node that was not armed, the controller refused a reboot before it requested approval. The idempotency guard acting on a rebooted node is not on record.
- **Cordon and drain (EKS, AKS, GKE).** Both ran before each replacement in those runs: add-first and remove-first on EKS, add-first and remove-first on AKS, and on GKE remove-first on an autoscaled pool and add-first on CPU nodes.

In the cloud runs for v1.0.0-rc.3, on pre-release builds, a Quick health check was requested on nodes with one NVIDIA T4 and a DCGM 4.5 client on EKS, AKS and GKE. On EKS the test found GPU persistence mode on: readiness showed no persistence-mode hint, and the Quick health check completed with the outcome that the DCGM tests that ran passed. On AKS and on GKE the test found persistence mode off: readiness showed the hint, and the Quick health check was recorded as failed, its outcome naming DCGM's software test and persistence mode. After the test turned the mode on by hand with `nvidia-smi` on its own node, the hint went away and a Quick health check completed; the test then turned the mode off again. A Quick health check on a GPU with a real fault has not run.

On GKE, add-first completed once on a fixed-size pool of CPU nodes that advertised a GPU resource.

On GKE with v1.0.0-rc.2, in one check in November 2026 on a Tesla T4 node, when the add-first resize was refused for GPU quota, KubeNeuron withdrew its request, the pool returned to its size of one node, the original node stayed in service and was not cordoned, and the incident was handed to the operator (`NEEDS_HUMAN`). GKE's record of the node pool still showed the requested size afterwards. KubeNeuron's next request is computed from the instance group's size, not from that record; we have not checked on a live cluster whether GKE itself acts on it.

The kind tests run on CPU-only Kubernetes nodes without GPUs or cloud API calls.
Each live-cloud entry applies only to the path and run shown.

| Path | Unit tests or simulated provider | kind (CPU only) | Live cloud |
|---|---|---|---|
| EKS and AKS add-first across zones of a fixed-size pool with `AnyPoolZone` | Simulated provider only. EKS: through the successor's zone. AKS: until the successor is created; its zone, its readiness and the removal of the old machine are not checked | No | No |
| EKS add-first on a fixed-size single-zone managed node group | Simulated EKS and Auto Scaling APIs, sequence from a live run | No | Yes, once, on pre-release builds: EKS add-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). The controller was updated during the incident. Not repeated on v1.0.0-rc.1. The live run used a single-zone group; add-first across zones (AnyPoolZone) was tested with a simulated EKS provider only. |
| EKS managed nodegroup replacement (remove-first) | AWS provider and contract tests | Controller approval, cordon and drain only | Yes, once, on a pre-release build: EKS remove-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). Not repeated on v1.0.0-rc.1. |
| AKS add-first on a fixed-size single-zone node pool | Simulated AKS API and provider contract tests | No | Yes, three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): AKS add-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; in the last two runs under an Automatic policy, without manual approvals, on AKS 1.36, Ubuntu 24.04, Standard_D2s_v3 nodes in a fixed-size single-zone user node pool; verification depth: node readiness and advertised capacity; no GPU was present and device health on the new node was not checked). |
| AKS remove-first replacement on a fixed-size node pool | Simulated AKS API and provider contract tests | No | Yes, three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): AKS remove-first replacement on a fixed-size node pool completed on a live cluster (CPU nodes, synthetic accelerator capacity; in the last two runs under an Automatic policy, without manual approvals, and, as documented for a fixed-size pool, the pool grew by one node before the machine was deleted; verification depth: node readiness and advertised capacity; no GPU was present and device health was not checked). |
| AKS add-first and remove-first on a Tesla T4 node pool | — | No | Yes, once, on 26 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): both completed under an Automatic policy, without manual approvals (Standard_NC4as_T4_v3, Ubuntu 24.04, AKS 1.36, NVIDIA driver installed by AKS, NVIDIA device plugin; the test reported each fault only as a `GPUMissing=True` Node condition while the GPU was present; verification depth: node readiness, advertised capacity and the agent's device inventory; device health was not checked). |
| AKS remove-first on autoscaled node pools; restart; refusal of configured multi-zone pools before growth | Simulated AKS API and provider contract tests | No | No |
| GKE Standard add-first on a fixed-size single-zone node pool | Simulated GKE and Compute Engine APIs | No | Yes, three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): GKE Standard add-first replacement completed on a live cluster (fixed-size single-zone node pool; in the last two runs under an Automatic policy, without manual approvals, on GKE 1.35, Container-Optimized OS, e2-standard-2 CPU nodes, synthetic `nvidia.com/gpu` capacity; verification depth: node readiness and advertised capacity; no GPU was present and device health on the new node was not checked). |
| GKE Standard remove-first on a fixed-size pool, with a recorded size restore | Simulated GKE and Compute Engine APIs | No | Yes, three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): GKE Standard remove-first replacement on a fixed-size pool completed on a live cluster, with the pool's size restored (in the last two runs under an Automatic policy, without manual approvals; CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity; no GPU was present and device health was not checked). |
| GKE Standard remove-first on a Tesla T4 node | — | No | Yes, once, on 27 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): completed under an Automatic policy, without manual approvals (Spot node, n1-standard-4 with one Tesla T4, Container-Optimized OS, GKE 1.35, NVIDIA driver and device plugin installed by GKE; GCP preempted no machine during the run; the test reported the fault as one XID 79 kernel-log line while the GPU was present; the agent saw no GPU, so verification depth: node readiness and advertised capacity; device health was not checked). Add-first on accelerator hardware on GKE did not complete; see the next row. |
| GKE Standard add-first on a Tesla T4 node | — | No | Yes, once, in November 2026, on the published v1.0.0-rc.2 images, and it did not complete: the resize was refused for GPU quota, as described above (Spot node, n1-standard-4 with one Tesla T4, Container-Optimized OS, GKE 1.35, NVIDIA driver installed by GKE; the test reported the fault as one XID 79 kernel-log line while the GPU was present). A completed add-first replacement on accelerator hardware was not run on GKE. |
| GKE Standard remove-first on autoscaled pools; fixed-size pools of several equal zones | Simulated GKE and Compute Engine APIs. Autopilot is observation-only. | No | Run once on an autoscaled GKE pool with one NVIDIA T4 node, on a pre-release build and with a synthetic GPU fault signal. KubeNeuron terminated the instance and did not resize the pool. The pool created a replacement. KubeNeuron checked node readiness and advertised accelerator capacity; the device inventory of the new node was not checked. Fixed-size pools of several equal zones were tested with simulated APIs only. |
| Incident resolves after a cloud replacement (add-first and remove-first) | Simulated provider | No | Yes, once per order, on pre-release builds, on EKS, AKS and GKE Standard: the incident resolved by itself after the replacement in the runs listed above (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). Not repeated on v1.0.0-rc.1. Repeated for both orders on GKE Standard and AKS on a pre-release build (25 November 2026), and on GKE Standard, AKS, the EKS and AKS Tesla T4 nodes and the GKE Tesla T4 node (remove-first only) described above on images built from commit 3fe83723 — the code released as v1.0.0-rc.2. |
| DryRun and Approval modes | Controller policy tests | DryRun: the dry-run audit row and the absence of the checkpoint advisory are checked. Approval exercises drain after approval. | DryRun: no. Approval: run once on an AKS cluster with one NVIDIA T4, during add-first replacement on a pre-release build: cordon, drain and replace each waited for an approval given with `kubeneuronctl` and recorded in the audit trail. |
| Automatic mode | Controller policy tests | The CI kind replacement scenarios run under an Automatic policy | No |
| Managed monitoring (Collector, metrics store, Grafana and alert delivery to controller) | Operator and rule tests | Synthetic DCGM input through the Managed stack | No for the current stack |
| NVIDIA fault detection | Agent parser fixtures | Synthetic DCGM input exercises metric alerts | Yes for injected kernel XID lines: seen on Amazon EKS and GKE clusters with NVIDIA T4 nodes, where the agent read an injected XID 79 line from the kernel log and the incident opened from that read (see [Live cloud evidence](#live-cloud-evidence)). No fault of a real GPU has been observed. |
| AMD fault detection | Synthetic amdgpu kernel logs and AMD SMI / ROCm SMI polling fixtures | No | No |
| Node conditions in incident context | Controller and API tests | Installer suite checks the node's UID and `Ready` condition in incident detail and audit | No |
| AWS interruption queue (EventBridge to SQS: spot warning, rebalance, AWS Health scheduled change, instance state change) | Event parser on the AWS documentation examples (2026-11-18), simulated SQS queue, provider contract and controller tests | No | No |
| Accelerator health from Kubernetes nodes ([profiles](accelerator-health.md)) | Profile and controller tests with fake nodes | No | No. Experimental: signal names from vendor documentation, not validated on hardware |
| TPU health from Google Cloud Monitoring (`infra_health`, Google Cloud Beta; opt-in, [how it is read](accelerator-health.md#tpu-health-from-google-cloud-monitoring-opt-in)) | State table, fake Cloud Monitoring API, REST client against a local test server, controller tests with fake nodes | No | No. Experimental, not validated against a live GKE cluster; whether Google writes the metric for GKE nodes is not confirmed |
| Device health from Kubernetes DRA device taints (`resource.k8s.io/v1` ResourceSlices, Kubernetes beta in 1.36; opt-in, [how it is read](accelerator-health.md#device-taints-from-kubernetes-dra-opt-in)) | Profile table, fake dynamic client (served, not served, forbidden, no taints), controller tests with fake devices; read against a Kubernetes 1.36.4 API server in kind with a hand-written ResourceSlice (`hack/kind-dra-health.sh`, in a weekly workflow that is not a required check) | No | No. Experimental: taint keys from the NVIDIA and AWS Neuron driver documentation, not run against a driver on hardware; Kubernetes and the drivers may change them |
| AWS Neuron device health from the driver's sysfs on the node (`aws-neuron-sysfs`, incidents opt-in, [how it is read](accelerator-health.md#aws-neuron-device-health-from-the-drivers-sysfs-incidents-opt-in)) | Package tests on synthetic sysfs trees (`internal/agent/neuronsysfs`): counters, component list, unreadable devices, baselines across restarts and boots; agent tests on synthetic trees (two reads for a component, counter rise, report of vendor `aws`) and through the controller's agent routes to the stored report and the event archive | No | No. Experimental, not validated against a live AWS Trainium or Inferentia node; file paths and meanings are taken from AWS documentation (reviewed 2026-11-18) |
| AWS Neuron device health from Amazon CloudWatch, read off the node | Not built | No | Not built. We found no per-device health signal that AWS publishes without an agent on the node, as of 2026-11-18: [EC2 status checks](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_PerformanceStatusSummary.html) and [AWS Health](https://docs.aws.amazon.com/health/latest/ug/aws-health-concepts-and-terms.html) name an instance, not a device, and the [EC2 accelerator metrics](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/viewing_metrics_with_cloudwatch.html) describe NVIDIA GPUs only. The per-device ECC metric of [Container Insights](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Container-Insights-metrics-enhanced-EKS.html) and the `NeuronHealthCheck` namespace of the [Neuron node problem detector](https://awsdocs-neuron.readthedocs-hosted.com/en/latest/deploy/infrastructure/problem-detector.html) come from agents the user runs on the node; the detector's node condition is already read ([profiles](accelerator-health.md#profiles)) |
| Node conditions read and not acted on (AKS `XIDError`, `GPUECCError`, `GPUClockThrottling`, `UnhealthyNvidiaDevicePlugin`, `UnhealthyNvidiaDCGMServices`; EKS DCGM reasons) | Profile and controller tests with fake nodes | No | No. Counted as `ignored`, never an incident: none of them says enough to blame the node ([why, per condition](accelerator-health.md#read-not-acted-on)) |
| Training reports | Authentication, ownership, storage and recovery timing tests | Two CPU processes in one Job pod train a synthetic linear model. The second loads the first process's checkpoint and reduces the loss. Both report over HTTPS with a projected pod token, and the test verifies the stored checkpoint, resume and progress reports | No live cloud or GPU training run. |

## How to read a cell

| Status | Means |
|---|---|
| **shipped & hardware-validated** | The code path exists, is tested, **and has executed against real accelerator hardware of that vendor** with recorded evidence: a run listed under [Live cloud evidence](#live-cloud-evidence) that covers the cell's whole claim, or a captured fixture. |
| **shipped, not hardware-validated** | The code path exists and is exercised by unit tests against fixtures. It has never run against that vendor's hardware. Fixtures are written by humans; they prove the parser, not the world. |
| **shipped, hardware evidence limited** | The code path exists, is tested, **and a stated part of it has executed against real hardware** in a run listed under [Live cloud evidence](#live-cloud-evidence), but the recorded assertions cover only a subset of what the row claims. The cell's note names the cloud, the GPU, exactly what was observed, and what was not. This is not *hardware-validated*: everything the note does not list keeps the standing of the row above. |
| **seam only (no implementation)** | The interface, type, registry entry, or config surface accepts the vendor, and nothing implements it. An operator enabling it gets nothing — see the *silent no-op* warnings below for the two places where "nothing" is worse than an error. |
| **not applicable** | The capability is meaningless for that vendor by construction (an NVIDIA-native encoding for a non-NVIDIA device). |

At present no cell on this page holds **shipped & hardware-validated**.

Two rules govern edits to this page:

1. A cell may be promoted to *hardware-validated* only against a run with a
   kept record, listed under [Live cloud evidence](#live-cloud-evidence), or a
   captured fixture. The same holds for *hardware evidence limited*: its note
   must point at that run and list what it showed.
   "It should work" is not evidence.
2. `hack/verify-docs.sh` machine-checks Table 1 against the filesystem in both
   directions (see [Anti-rot](#anti-rot)). Editing the table without editing
   the code — or vice versa — fails CI.

## Table 1 — vendor-specific capabilities

These are the capabilities whose implementation is tied to a vendor's driver,
tooling, kernel-log format, or Kubernetes resource names.

<!-- vendor-matrix:start -->

| Capability | NVIDIA | AMD | Intel |
|---|---|---|---|
| Kernel-log fault detection (`/dev/kmsg`) | shipped, hardware evidence limited (injected XID 79 on NVIDIA T4, EKS and GKE; [evidence](#evidence-per-shipped-cell)) — `internal/agent/kmsg/watcher.go` | shipped, not hardware-validated — `internal/agent/kmsg/amdgpu.go` | seam only (no implementation) |
| Polled telemetry fault detection (DCGM / vendor SMI) | shipped, not hardware-validated — `internal/agent/gpuhealth/gpuhealth.go` | code present, not enabled in an operator-managed installation, not hardware-validated — `internal/agent/amdhealth/amdhealth.go` (the operator does not set the agent's `--amd-detection` flag; fixtures are synthetic: the amd-smi field names follow the amd-smi CLI source, not a capture). From amd-smi the agent reads the device list (PCI address, UUID), ECC error counts and hotspot temperature. XGMI link errors, retired pages and thermal throttling are not read from amd-smi in this release. Not validated on AMD hardware. | seam only (no implementation) |
| Metric-alert fault detection (vmalert → Alertmanager, or the managed vmalert → controller) | shipped, not hardware-validated — `configs/vmalert/gpu-rules.yaml`, `configs/vmalert/gpu-alert-rules.yaml`, `internal/detect/alertmanager.go` | seam only (no implementation) | seam only (no implementation) |
| XID catalog (vendor-native fault encoding) | shipped, hardware evidence limited (XID 79 only; [evidence](#evidence-per-shipped-cell)) — `internal/detect/xid.go` | not applicable | not applicable |
| Neutral fault catalog (`(vendor, code)` → class) | shipped, not hardware-validated — `internal/detect/fault.go` (9 NVIDIA rows; coverage pinned by `fault_coverage_test.go`) | shipped, not hardware-validated — `internal/detect/fault.go` (9 AMD rows; `fault_coverage_test.go` pins that they reuse existing classes, at the XID severity where an XID reaches the class) | seam only (no implementation) |
| Accelerator inventory and runtime attestation | shipped, hardware evidence limited (NVIDIA T4 only; [evidence](#evidence-per-shipped-cell)) — `internal/agent/nvml/smi.go`, `internal/accelerator/nvidia/nvidia.go` | seam only (no implementation) | seam only (no implementation) |
| Idle / device-holder preflight | shipped, not hardware-validated — `internal/agent/executor/executor.go`, `internal/agent/nvml/holders.go` | seam only (no implementation) | seam only (no implementation) |
| Per-device reset | shipped, not hardware-validated — `internal/agent/nvml/smi.go`, `internal/agent/nvml/resetcap.go` | seam only (no implementation) | seam only (no implementation) |
| Quiesce / restore of the vendor monitoring stack | shipped, not hardware-validated — `internal/platform/kubernetes/acceleratorstack.go`, `internal/agent/executor/acceleratorhost.go` | seam only (no implementation) | seam only (no implementation) |
| Vendor diagnostics (diag run, bug-report bundle) | shipped, hardware evidence limited (Quick check only; [evidence](#evidence-per-shipped-cell)) — `internal/agent/executor/executor.go` | seam only (no implementation) | seam only (no implementation) |
| Driver reload / reinstall | seam only (no implementation) — `internal/agent/executor/executor.go` runs an operator-provisioned script; KubeNeuron ships none | seam only (no implementation) | seam only (no implementation) |

<!-- vendor-matrix:end -->

## Table 2 — vendor-independent capabilities

Two capabilities moved here in the round that added AMD detection: Kubernetes
node GPU inventory and `evict_gpu_workload` used to hardcode `nvidia.com/gpu`,
which made an AMD or Intel node inventory as zero GPUs and made the eviction
step report success without evicting anything. Pod matching now accepts any vendor's GPU
resource name (`isAcceleratorResource` in
`internal/platform/kubernetes/kubernetes.go`, including NVIDIA MIG
partitions), and node inventory counts the resources of the recognised
vendor domains (`acceleratorCount`), so they need no vendor package and belong on this side of the
line — hardware evidence limited on NVIDIA (T4 only), exercised by unit tests for the rest.

These actions use platform APIs. Experimental AMD detection reads ring
timeouts, uncorrectable ECC errors, page retirement and PCIe errors from
the amdgpu kernel log. With its `--amd-detection` flag, which the operator
does not set, the agent also reads health data from AMD SMI tools. Synthetic tests cover both paths. AMD hardware validation
is still outstanding. Intel requires a manually opened incident or a
configured supported alert source.

A fresh installation uses the cloud policies in `config/cloud-policies`.
Node-level policies in `config/policies` require the installer option
`--policy-pack bare-metal-alpha` (Alpha, not validated on real hardware).
The table below records the evidence for each action.

| Capability | Status | Notes |
|---|---|---|
| Cordon / drain | shipped, hardware evidence limited | `internal/platform/kubernetes/kubernetes.go`. Both ran on NVIDIA T4 nodes in the runs under [Live cloud evidence](#live-cloud-evidence) (cordon → drain → `ReplaceNode`). Vendor-blind: eviction is a pod operation. The PDB-blocked retry loop is fixture-tested only — no run on record has had an eviction refused by a budget. |
| Uncordon | shipped, hardware evidence limited | Same file. The uncordon after a reboot playbook ran once on an EKS cluster with one NVIDIA T4. The cordon janitor's recovery path has not run on hardware. |
| Node reboot | shipped, hardware evidence limited | `internal/agent/executor/executor.go`. See the note below. |
| Cloud node replacement | See [live cloud evidence](#live-cloud-evidence) for provider-specific test coverage. | Historical and current paths are listed separately there. |
| Cloud node recycle (stop/start in place) | not available on the shipped providers | `internal/platform/kubernetes/cloud_guard.go`, `internal/cloud/aws/ec2.go`. On AWS stop/start recycle is disabled for every node: KubeNeuron refuses a recycle before it calls EC2, and refuses a member of an Auto Scaling group already before approval (`cloud.ErrRecycleNotViable`). GKE and AKS have no recycle, and the operator rejects a playbook with `RecycleNode` that a policy reaches. The successful path has never run. |

## Table 3 — GPU reliability observability (NVIDIA / DCGM only)

Earlier 0.x builds, no longer published, reported hardware runs for some rows of this table. No record of those runs is kept, so they are not counted here.

The GPU metric catalog describes a read-only observability layer beside the detection and
remediation paths above: a metric catalog, a wider dcgm-exporter profile, a
scrape label contract, recording rules, five Grafana boards and shadow-only
alerts. Every row is NVIDIA-specific by construction (the inputs are DCGM
field ids through dcgm-exporter). No row of this table has a run on record on
GPU hardware; every row is **shipped, not hardware-validated**.
The catalog maps NVIDIA/DCGM sources only, and mapping
any other vendor's exporter is a later phase. The layer adds no action, no rung,
no controller or agent code path, no CRD field, no store migration and no
controller RBAC; a cell here is a claim about what an operator can *see*,
never about what KubeNeuron *does*.

| Capability | Status | Notes |
|---|---|---|
| Metric catalog (`kubeneuron_gpu_*` names, units, DCGM field ids, support cells) | shipped, not hardware-validated | `internal/gpucatalog`, rendered to `config/gpu-metrics/catalog.yaml` and `docs/reference-gpu-metrics.md`. No catalog support cell is `validated`: no run on record has read these series on a GPU. Every cell is `declared`, `not-applicable` or `unknown`. |
| dcgm-exporter reliability profile (tier T0 + T1 fields) | shipped, not hardware-validated | `deploy/kubernetes/dependencies/gpu-operator/values.yaml`, pinned to the catalog in both directions by `internal/gpucatalog`. The fields are listed from NVIDIA documentation. Reversible by the documented rollback. |
| Scrape label contract (`gpu_uuid`, `gpu_model`, optional `node_pool`, `mig_profile`, admin-set `cluster`; no `driver`) | shipped, not hardware-validated | `deploy/kubernetes/dependencies/observability/vmagent.yaml`, relabel rules evaluated by `internal/depprofile`. Needs read-only `nodes` access that the VictoriaMetrics operator's generated ClusterRole grants. |
| Canonical and derived recording rules | shipped, not hardware-validated | `configs/vmalert/gpu-recording-rules.yaml`, mirrored in the deployed VMRule; catalog ⇄ rules pinned in both directions by `internal/gpucatalog`. No formula synthesises a sample: a missing input is a missing series. `promtool check rules` (Prometheus v3.16.0) and `vmalert -dryRun` (v1.157.0) pass on the rule files and on the dashboard queries, and one set of rule unit tests passes in both promtool and vmalert-tool (`make check-rules`, in CI; a check of the files, not a run against a live Prometheus). The unit tests have no expectations for the derived memory thermal headroom, power, throttle-share, clock and memory-used ratios or the per-second rates of retired pages, PCIe replays and NVLink errors; those rules have the syntax checks only. |
| Fail-slow peer score (`kubeneuron_gpu_fail_slow_score_ratio`) | shipped, not hardware-validated — experimental | The fallback ratio-to-peer-median score with a throttle gate and a three-device floor, not a robust median/MAD score; formula in the catalog. No run on record has computed it for a real peer group, so its discrimination is untested. |
| Grafana boards (Fleet Reliability Overview, Health & Errors, Fail-slow Radar, Remediation & Recovered Capacity, GPU Passport) | shipped, not hardware-validated | The five boards in `deploy/grafana/` generated from `internal/gpucatalog/dashboards.go` and pinned by `internal/metrics/dashboard_test.go`. Provisioned into a pinned Grafana 12.4.17 by the kind fixture (`make test-gpu-observability-kind`), where every variable and panel query executes against synthetic series without a query error; never loaded against live GPU data. |
| Shadow-only alerts (`ShadowGpu*`) | shipped, not hardware-validated — observation only | `configs/vmalert/gpu-shadow-rules.yaml`, mirrored in the deployed VMRule. Routed to humans ahead of the controller webhook, absent from the controller's alert-to-class map, pinned by `internal/detect/shadow_isolation_test.go` and `internal/depprofile/shadow_routing_test.go`; the kind fixture fires one rule on a synthetic input through vmalert and the shipped Alertmanager route tree and sees it reach the human receiver only, with zero requests at the controller webhook address. No run on record has fired a rule on a real cluster. Not a detection capability of the product: no shadow alert opens an incident. |

Promoting any row to *hardware-validated* follows rule 1 above: a recorded
run on this code, not the fact that the files exist. The Tesla T4 has no
NVLink, no row remapping and no MIG, so the rows that read those fields cannot
be validated on it; nothing here is evidence for A100/H100.

## Table 4 — Workload-safe recovery

Earlier 0.x builds, no longer published, reported hardware runs for some rows of this table. No record of those runs is kept, so they are not counted here.

The CPU-only evidence behind every cell is the same: unit tests, the offline
kind gate (`make test-integration-kind`, which drives the advisory, the
preview, a group peer on a second worker and a real drain on bare Pods) and
the examples fixture (`make test-workload-safe-kind`, which no CI job runs; it drives the three
`examples/checkpoint/*` toys through a real installation with the Kueue and
KubeRay versions pinned in `deploy/kubernetes/dependencies/versions.lock.yaml`).
On GPU hardware two things in this table have a run on record: the impact
preview was computed at each approval park, seen once on an AKS and once on an
EKS cluster with one NVIDIA T4, and in the AKS run each approval was given with
the preview's digest. The preview showed the `whole-device` layout on AKS, and `whole-device` or `unknown` on EKS; each time device actions were refused and no Pod was eligible for checkpoint. Nothing else in this table
has run on GPU hardware, and every row stays **shipped, not hardware-validated**.
The release adds no
remediation action, no device-scoped action on partitioned or shared GPUs,
no write to Kueue, Ray or DRA objects, and no network path from the
controller to any workload; the [design record](workload-safe-recovery-design.md)
carries the argument.

| Capability | Status | Notes |
| --- | --- | --- |
| Device topology classification (`whole-device`, `mig`, `time-sliced`, `dra-managed`, `mixed`, `unknown`; fail-closed) | shipped, not hardware-validated | `internal/topology`, read from node status, GPU Feature Discovery labels and, under the DRA opt-in alone, read-only `resourceslices`. Anything but `whole-device` renders `device_actions: refused`; the classifier only narrows, and the action registry gains no device-scoped action (pinned by the bijection test). Evidence: unit tables, and eight synthetic node forms the kind gate places on a node and removes (`hack/kind-integration.sh`). On GPU hardware two layouts have been seen, inside that preview, both with device actions refused: `whole-device`, and on EKS `unknown` for a node with one NVIDIA T4, where the classifier did not determine the layout. |
| Checkpoint advisory at approval park | shipped, not hardware-validated | `internal/checkpoint/advisory.go`, `internal/controller/advisory.go`. Closed `kubeneuron.io/checkpoint-advisory-*` key set, round-bound, withdrawn best effort when the round ends without its disruption, nothing patched in `DryRun`, bounded by its own budget (default 10s, ceiling 60s). Evidence: unit tests; the kind gate sees the advisory on opted-in Pods only, the withdrawal after a rejection, and the dry-run audit row; the examples fixture, which no CI job runs, sees the toy trainers checkpoint on it. |
| Checkpoint groups (gang peers, `crossNode` opt-in, `maxGroupSize`) | shipped, not hardware-validated | `internal/checkpoint/group.go`, `internal/platform/kubernetes/group.go`, `internal/controller/group.go`. One paged, read-only Pod list per group, capped; peers get a deadline from the Phase 1 formula and no veto. Evidence: unit tests; the kind gate's second worker receives the peer request, acknowledges, and keeps its Pod and its node untouched. No run on record has exercised a cross-node gang on GPUs. |
| Impact preview and digest-bound approve | shipped, not hardware-validated | `internal/impact`, `internal/controller/impact.go`, store migrations SQLite 0024 / PostgreSQL 0015, `GET …/impact-preview`, `kubeneuronctl incidents impact`, the panel drawer. Counts and contexts, never an estimate of saved or lost training. `requireForApproval` refuses an approve without the current round's digest (409). Evidence: unit tests on both stores; the kind gate's 409 without and with a stale digest, 204 with the current one, and the digest on the incident detail. On GPU hardware: the preview was computed in the two runs named above the table. In the AKS run each approval was given with the preview's digest, and the decision recorded on the incident carries the same digest. That an approve with another digest is refused is checked in an offline test only. An approve sent without `--impact-digest` carries no digest; see [`kubeneuronctl approve`](reference-cli.md#commands). |
| Incident job map | Controller RBAC | By default the controller may `get` individual Jobs, JobSets, RayClusters and RayJobs named in the controller owner chain of an affected pod. Missing or inaccessible owners leave the job status unknown. |
| Read-only workload context (`batchJobs`, `kueue`, `kuberay`) | shipped, not hardware-validated | `internal/platform/kubernetes/context.go`, dynamic clients, `get,list,watch` alone on `batch/jobs` and `ray.io/{rayclusters,rayjobs}` and `list` alone on `kueue.x-k8s.io/workloads`, granted only while the matching opt-in is set (pinned by `internal/operator` tests). Read-only context from Kueue and KubeRay, demonstrated in kind, not validated on a production fleet: the examples fixture installs Kueue v0.20.11 and the KubeRay operator chart 1.7.1 from pinned archives, sees `context.kueue` and `context.ray` on the toy Pods, and checks that no Kueue or Ray object gained a KubeNeuron field manager. That is a demonstration of the annotation protocol, not evidence that any framework integrates with KubeNeuron. |
| One eligibility function (`drain-excluded`, `not-gpu-holder`, `group-invalid`, `group-too-large`, `budget-exhausted`, `platform-unsupported`, beside the Phase 1 codes) | shipped, not hardware-validated | `internal/checkpoint/eligibility.go`, shared by the advisory, the groups, the preview and the request. Evidence: unit tables; the kind gate's bystander Pod stays `not-opted-in` in the preview and is never stamped. On GPU hardware only the not-eligible side has been seen, inside that preview. |
| Checkpoint examples (`examples/checkpoint/{plain-job,kueue-job,kuberay-ray-train}`) | shipped, not hardware-validated — examples, not product code | CPU-only toys that read the advisory and the request off their own Pod through the Downward API and checkpoint a step counter; the Job toys acknowledge by leaving, the Ray toy by writing the state key with its own namespaced Role. Evidence: `hack/kind-workload-safe.sh --verify` runs the trainer and sidecar locally and fails its own assertions on 28 deliberate defects; the cluster run drives all three through advisory, preview, request and drain. Not a hardware result and not a statement about any training framework. |

## Evidence, per shipped cell

**Kernel-log detection — hardware evidence limited (injected XID 79 only).** `internal/agent/kmsg/watcher.go`
parses `NVRM: Xid (PCI:…): NN,` lines. In the runs under
[Live cloud evidence](#live-cloud-evidence) the agent read an injected XID 79
line from the kernel log of NVIDIA T4 nodes on Amazon EKS and GKE, and the
incident opened from that read. *Scope limit:* the lines were injected, not
produced by a failing GPU, and no other XID was injected in those runs; the
claim "we catch a real GPU dying" rests on the XID text format, not on an
observed failure.

**Polled telemetry — not hardware-validated (DCGM path).** `internal/agent/gpuhealth`
polls `dcgmi dmon -e 230` and falls back to `nvidia-smi -q`. No run on record
has detected a fault through the `gpuhealth` source: on an EKS cluster with
NVIDIA T4 nodes the poll logged no read failure, and no XID went through that
path.
The `nvidia-smi -q` fallback is driven only by a hand-written fixture
(`internal/agent/gpuhealth/testdata/`) describing an A100 nobody has run.

**Metric-alert detection — not hardware-validated.** `configs/vmalert/gpu-rules.yaml`
is written against `DCGM_FI_*` series and `internal/detect/alertmanager.go` maps
rule names to problem classes; a unit test cross-checks rules against the map.
With the Managed store, `configs/vmalert/gpu-alert-rules.yaml` (thermal, power,
remapped-row budget, PCIe replays, exporter down, agent down) goes from the
managed vmalert straight to the controller's `/api/v1/webhooks/vmalert`; in the
installer suite, vmalert v1.157.0 evaluates the rules against VictoriaMetrics
fed over OTLP from a fake exporter, and `GpuThermalThrottle` fires; the other
rules are not shown firing there. A notifier body captured from vmalert
v1.147.0 is replayed in a unit test.
`exporter-down`, `agent-down` and `ecc-dbe-history` (from
`GpuDoubleBitEccAggregate`, a lifetime count) are observe only. No hardware
run has fired an alert through vmalert into the controller.

**XID catalog — hardware evidence limited (injected XID 79 only).** `internal/detect/xid.go` classified
the injected XID 79 lines of the runs above into `ClassFellOffBus`. No run on
record has classified another XID read off a live node; `ClassECCSBERate` and
its 3-in-24h threshold hold for XID 92 are checked in unit tests only.

**Neutral fault catalog — not hardware-validated.** `internal/detect/fault.go`
holds 21 rows across three vendors: 9 `nvidia`, 9 `amd` and 3 `aws`. The NVIDIA source uses the
`nvidia-smi -q` fallback. The managed agent detects AMD faults from matching
`amdgpu` kernel-log entries. Additional AMD rows map signals from
`internal/agent/amdhealth`, which an operator-managed installation does not enable.
The AWS rows map the agent's read of the AWS Neuron driver's sysfs tree. `fault_coverage_test.go` fails the build if any class the XID
catalog can reach stops being reachable through a neutral `(vendor, code)` row.
`GPUSignalMapping.spec.faults[]` can add further rows declaratively
(`internal/detect/catalog.go`, covered by `catalog_test.go`).

**Classification is vendor-neutral; verification DEPTH is not.** A GPU-scoped
incident clears `verifyRuntimeEvidence` (`internal/controller/reconcile.go`)
against an accelerator report — and a runtime-attested report exists only
for NVIDIA; the agent's AWS Neuron sysfs reader posts an observation-only
`aws` report. An AMD
incident is therefore verified on the agent's durable heartbeat, the same
evidence a node-scoped incident uses, and the controller logs that the depth
was reduced. It resolves; it is simply attested less strongly, and that is
stated rather than hidden. In every case the heartbeat counts only if the
controller received it after the incident began verifying.

**An accelerator adapter's report raises that depth.** When the agent runs an
accelerator adapter for such a vendor (`spec.agent.adapters`), the adapter
posts an observation-only report for the node and vendor. The accelerator
report protocol accepts any well-formed vendor id (lowercase letters, digits,
and hyphens, at most 32 characters), so this works for vendors beyond the five
built-in constants (`nvidia`, `amd`, `intel`, `google`, `aws`). When a current (at most five minutes old) report exists,
the incident is verified against it instead of the heartbeat alone: the report
must be stamped by the agent more than a minute after the incident began
verifying, must not be `not-ready`, and the target device must be in its inventory as a
physical GPU. An observation-only report is `degraded` or `observed` at best
by design, and that is accepted; the resolve audit entry says the device was present and the
runtime was not attested. With no current report the heartbeat path above
still applies. Only an authenticated agent can name an incident's vendor:
a `vendor` annotation on an Alertmanager alert, or on a manual trigger, is
ignored, and an agent event whose fault names a malformed vendor id is
rejected.

**An NVIDIA node that no `AcceleratorRuntimeProfile` selects is verified the
same way, and for the same reason.** The operator-managed agent asks the
controller which profile selects its node and, when none does, holds
observation: it posts no accelerator report at all (the default-deny that
keeps a DaemonSet from claiming capabilities during a rollout). A profile is a
contract that narrows accelerator actions; the standard install ships none,
and creating one is not a prerequisite for closing an incident. So on such a
node the report cannot exist by construction, and a real (non-dry-run)
device-scoped incident resolves on the durable heartbeat plus the quiet
window, with the resolve audit entry naming that reduced depth. Without a
profile no accelerator-runtime action (reset, quiesce) can have been admitted
for that incident either, so the ladder it verifies is the same platform
ladder a node-scoped incident runs. The full-depth check is unchanged
wherever the agent WAS told to report: a node a profile selects still fails
closed on a missing or stale report, a fresh report that says the runtime is
not ready is never outranked by the heartbeat, and overlapping profiles or
unresolvable node labels fail closed with the cause in the reason. On a node
whose GPUs cannot be reset, as on the EKS and GKE VMs in our runs, a report that
is `degraded` for that reason alone, or also because DCGM does not answer the
agent or the agent has no DCGM client, verifies the incident when the
topology is verified unpartitioned, the target GPU is in the report, and its
driver answered after the step; the resolve audit entry names that depth.
This is checked in unit tests; it has not run on a live cluster. On the AKS VM in our run the agent reported that a GPU reset is available. A GPU reset has not run on a live cluster, so whether it works there is unknown.

**What AMD still does not get: arming, per-device reset, or a device-holder
preflight with anything to read.** Detection, classification, cordon, drain
and resolution work; the destructive rungs do not. The honest summary is that
for AMD this is a detect-protect-and-close product, not yet a
repair-the-device one.

**Accelerator inventory — hardware evidence limited (NVIDIA T4 only).** In the runs under
[Live cloud evidence](#live-cloud-evidence) the agent reported the device
inventory of NVIDIA T4 nodes. The parser of
`nvidia-smi --query-gpu=index,uuid,name,pci.bus_id`, `driver_version` and
`mig.mode.current` is also checked against the Tesla T4 sample in
`internal/agent/nvml/testdata/`. No run on record has read another GPU model.

**Kubernetes GPU inventory — hardware evidence limited (NVIDIA T4 only); targeted eviction — not hardware-validated.**
`internal/platform/kubernetes/kubernetes.go` now spans every recognised
vendor: `acceleratorCount` reads the device count from whichever vendor
resource the node advertises, and `podUsesGPU` matches any vendor's GPU or MIG
partition. The capacity read was seen on EKS and AKS clusters with NVIDIA T4
nodes (advertised capacity and the agent's inventory; see Live cloud evidence);
the non-NVIDIA paths are covered by tests only. No run on record has executed
`evict_gpu_workload` on GPU hardware.

**Idle / device-holder preflight — not hardware-validated.** No run on record
has run `EnsureIdle` or the holder enumeration on a GPU. The production reset
path uses the UUID-addressed variants (`EnsureIdleByUUID`,
`DeviceHoldersByUUID`, `nvidia-smi … -i <uuid>`), added to close the
resolve→reset renumber window; the source marks them `HARDWARE-DEPENDENT`.

**Per-device reset — not hardware-validated, and no successful reset has ever
been observed.** `SMI.ResetGPUByUUID` shells out to `nvidia-smi --gpu-reset`. Where
the guest has no PCI reset for the device (`/sys/bus/pci/devices/<addr>/reset`
absent), `nvml.ResetCapability` returns unsupported and the NVIDIA adapter
withholds the capability. **On EKS and GKE clusters with one NVIDIA T4 the
agent withheld the reset capability, and on the EKS cluster a requested reset
was refused; no reset has run on hardware.** On an AKS cluster with one NVIDIA T4 the agent declared the
reset capability; no reset was requested there. When the node's fresh
report says so, the controller does not start a playbook with a GPU reset on
the node and moves the incident on to the next playbook, such as reboot; the
[Operations guide](operations.md#resetting-a-gpu-means-stopping-nvidias-own-monitoring)
lists the conditions. This is checked in unit tests; it has not run on a live
cluster. Bare metal is required to change this cell.

**Quiesce / restore — not hardware-validated.** No run on record has exercised
either step on GPU hardware, and `hack/hw-e2e.sh` has no quiesce phase. The
node-side release exists because a settled stack cannot be inferred from pod
labels: a device plugin shipped in a machine image can carry labels the
controller does not recognise and still hold `/dev/nvidia0` after the step
reports success. It remains the prerequisite for a reset that has itself never
succeeded.

**Vendor diagnostics — hardware evidence limited (Quick check only).** An operator-requested Quick health
check (`dcgmi diag -r 1`, run by the agent through its configured `dcgmi`
client) completed on an EKS cluster with one NVIDIA T4. On an AKS and a GKE
cluster with one NVIDIA T4 it was recorded as failed while GPU persistence mode
was off, and completed after the test turned the mode on by hand with
`nvidia-smi`. No run on record has run
`dcgmi diag` as a playbook step outside dry-run, or `nvidia-bug-report.sh`.

**Node reboot — hardware evidence limited (seen once on NVIDIA T4).** On an EKS cluster with one NVIDIA T4
a reboot playbook ran with dry-run off: drain and reboot were approved, the
agent reported the reboot as started, the Node came back Ready with a new boot
ID, and the incident was resolved after the check that follows the reboot. The
idempotency guard acting on a rebooted node is not on record. In the same run a reboot on a node that was not armed was
refused. `Executor.PreflightReboot` checks that the reboot can run before a
human is asked to approve it.

## Vendor matching for inventory and eviction

Most missing vendor support fails loudly — no driver, no detection source, no
events. Two places used to fail **quietly**, which is worse. Both are fixed;
they are kept here because the shape of the failure is the one to look for
when adding the next vendor.

1. **Node GPU count.** `nodeFromK8s` read `nvidia.com/gpu` capacity, so an AMD
   node (`amd.com/gpu`) or Intel node (`gpu.intel.com/i915`) was inventoried
   with **zero GPUs** and looked like a healthy CPU node. It now counts
   whichever recognised vendor resource the node advertises, preferring whole
   devices over MIG partitions so the mixed strategy does not count the same
   silicon twice.
2. **Targeted GPU-pod eviction.** `platform.evict_gpu_workload` selected pods
   by the same `nvidia.com/gpu` limit. On a non-NVIDIA node — and, as
   [the MIG decision](mig-decision.md) records, on a MIG node running the
   device plugin's *mixed* strategy, where pods request
   `nvidia.com/mig-1g.5gb` — it evicted nothing and **reported success**. The
   matcher now spans every vendor and MIG partitions, and evicting zero pods
   is reported as the refusal it is rather than as a completed step.

The two matchers are deliberately **not** the same function, and that
asymmetry is the thing to preserve. Deciding which pods hold a device errs
toward matching: a false positive costs one extra eviction on a node already
being drained, while a false negative leaves a live training job on hardware
about to be reset. Deciding which nodes are in the fleet errs toward refusing:
everything in the fleet is a machine a playbook may cordon, drain and reboot,
so membership is anchored to recognised vendor domains and a GPU-shaped
resource from anywhere else is ignored and logged.

## What is actually vendor-neutral today

Neutral **by construction** and proven by tests: the fault envelope
(`types.FaultSignal{Vendor, Source, Code}`), the `(vendor, code) → ProblemClass`
table, `AcceleratorVendor` as a first-class type (`nvidia`, `amd`, `intel`,
`google`, `aws` all validate), the accelerator report protocol, `GPUSignalMapping`
fault overrides, the action registry's `Vendor` field, the incident model, the
safety gates, and the approval protocol.

NVIDIA-specific joints a second vendor hits, in the order they break — the
ledger in [design.md §2.4c](design.md) with this page's cell for each:

| Joint | Matrix consequence |
|---|---|
| ~~`verifyRuntimeEvidence` reads an NVIDIA accelerator report for every GPU-class target~~ | A vendor with no runtime adapter now verifies on the agent heartbeat, logged as reduced depth, instead of holding for a report nothing can produce |
| arming requires the concrete `*nvml.SMI` driver | no non-NVIDIA node can be armed for destructive execution |
| the physical-reset gate is `CapabilityNVIDIAReset` / `allowNVIDIAReset` only | per-device reset is structurally NVIDIA-only, not merely unimplemented |
| device-holder preflight (`holders.go`) has no non-NVIDIA report to read | it reads the incident's own vendor now, but only NVIDIA agents produce holder data, so the pre-cordon obstruction check is unprotected elsewhere — conservative in direction, absent in effect |
| the quiesce stack manipulates NVIDIA components | the reset-prerequisite rungs are NVIDIA-only |

## Anti-rot

`hack/verify-docs.sh` enforces this page mechanically:

- **Derived fact (both directions).** Table 1's AMD and Intel columns are
  extracted between the `vendor-matrix` markers. If a non-NVIDIA implementation
  appears in the tree (`internal/agent/<vendor>*` or
  `internal/accelerator/<vendor>*`) while the column still says *seam only*, the
  build fails — the matrix went stale behind the code. If a column claims
  *shipped* while no such package exists, the build fails — the matrix went
  optimistic ahead of the code.
- **Forbidden claims.** `hack/stale-claims.txt` carries patterns for the prose
  spellings of shipped multi-vendor support: a non-NVIDIA vendor named as
  supported / shipped / hardware-validated, a sentence claiming support for
  NVIDIA plus a second vendor, a claim that a non-NVIDIA detection source or
  driver ships, and the vendor tools (`amd-smi`, `rocm-smi`, `xpu-smi`) named as
  implemented. They fail the build in any published document — **including this
  one**, which is why the spellings above are described rather than quoted; the
  first draft of this paragraph failed CI against its own examples.

When a vendor genuinely lands, both halves move in the same commit: the cells,
and the removal of the now-true patterns from `hack/stale-claims.txt`. That is
the same discipline that caught five documents claiming a rejected execution
mode two releases after it shipped.
