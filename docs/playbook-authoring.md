# Playbook authoring

Remediation behavior is data: **policies** bind a normalized problem class
to a **playbook**, and a playbook is an ordered list of typed steps with an
optional escalation target. On Kubernetes both arrive as CRDs
(`GPURemediationPolicy`, `GPUPlaybook`); the operator compiles them into
the controller's runtime files.

`DryRun` is the default and every step is an audited no-op in it. Real
execution requires `executionMode: Enabled`, which in turn requires
`spec.safety.destructiveExecution` naming the permitted nodes and carrying the
exact acknowledgement string — and each step still passes the safety, runtime
attestation, and approval gates at execution time.

## The mental model

```
signal (class, vendor) ──policy (exact vendor, then first generic fallback)──▶ playbook
playbook: step₁ → step₂ → … → verify quiet window → RESOLVED
   any step fails ──▶ on_failure.escalate_to (next rung) ──▶ … ──▶ NEEDS_HUMAN
```

- One open incident per (target, class); duplicate signals attach to it.
- A step marked `approval: Required` parks the incident in
  `AWAITING_APPROVAL` until a human decides (TTL-bounded), unless a policy
  in `Automatic` mode authorises it within its limits. A node-level action
  (`IdleCheck`, `WaitIdle`, `GPUReset`, `QuiesceAcceleratorStack`,
  `RestoreAcceleratorStack`, `RunDiag`, `CollectBundle`, `Reboot`) parks
  there too, whatever its `approval` says, and no policy authorises it.
- After the last step the incident waits out the configured quiet window in
  `VERIFYING`; a recurring signal there fails verification and escalates.
  When the quiet window has passed, KubeNeuron reads the step records of the incident, over all its attempts, before it resolves the incident on its own. It checks recovery first when a step result says that the step ran for real or leaves the outcome of a real step unknown, when an earlier version recorded a step as started for real, when a step started and may have run for real without a conclusive result, or when the incident opened outside dry run and no result of a simulated step is recorded. A result that says a step was not started asks for no check by itself. The execution mode at that moment does not waive the check. On the ordinary path KubeNeuron then resolves only on a heartbeat of the node's agent, and an accelerator report where one is read, from after the last step ended; a recycle and a replacement are checked on their own evidence. In every other case KubeNeuron resolves the incident without a check: the audit action is `resolve-unchecked`, the result and the notification say `Recovery was not checked.`, and this close starts no playbook cooldown. `Step mode so far` can read `dry run` on an incident that is checked, because a step start without a conclusive result is no step result. If the step records cannot be read, the incident stays in `VERIFYING`. An incident opened for an interruption announced by the cloud follows its own rules.
- The playbook `cooldown` throttles repeat runs on the same target.

## Actions (closed set)

`Reboot` has run once on NVIDIA hardware, on an EKS cluster with one NVIDIA
T4. `GPUReset`, `QuiesceAcceleratorStack` and `RestoreAcceleratorStack` have
not run on GPU hardware in any run on record. The EKS and GKE VMs in our runs
exposed no PCI reset. On the AKS VM in our run the agent reported that a GPU reset is available. A GPU reset has not run on a live cluster, so whether it works there is unknown.

| CRD action | Intended effect | Notes |
|---|---|---|
| `Observe` | records; notifies with `params.note` when set | observe-first playbooks hold in OBSERVING; policy `params.threshold`/`window` control escalation |
| `Cordon` / `Uncordon` | Kubernetes cordon | intended to annotate the node with the incident reason |
| `Drain` | Eviction API drain | intended PDB-aware behavior; set a generous `timeout`; `params.force` — see below |
| `EvictGPUWorkload` | evicts the pods it can tell use a GPU, then waits until they are gone | intended XID 94 targeted restart. A pod counts when a container requests an accelerator resource, when one of its volumes is a hostPath to `/dev` or to a device file under `/dev/nvidia`, `/dev/kfd`, `/dev/dri`, `/dev/accel` or `/dev/neuron`, or when one of its ResourceClaims has a device allocated by the `gpu.nvidia.com`, `gpu.amd.com` or `neuron.aws.com` DRA driver. A claim of any other driver does not count. DaemonSet and mirror pods are not counted through a hostPath volume or a claim. A privileged container with no such volume is not counted: its spec does not say that it uses a GPU. The step reads the claims of a pod only when the pod references one and is not already counted, one claim at a time (`get`). When a claim cannot be read, or has not been created yet, the step fails, names the pod and the claim, and evicts nothing. After the evictions it waits until none of the pods whose eviction Kubernetes accepted is left on the node; a new pod with the same name does not count. If the step's time ends during this wait, the step fails, the controller log names up to five of the evicted pods that KubeNeuron had not seen leave, and the playbook's failure path runs. |
| `GPUReset` | `nvidia-smi --gpu-reset` on the node | refuses while any process holds the device node, naming the holders; pair with `QuiesceAcceleratorStack` |
| `QuiesceAcceleratorStack` / `RestoreAcceleratorStack` | stops/restarts the GPU vendor's own monitoring on the node | required before `GPUReset` on a GPU Operator cluster (see below) |
| `RunDiag` | `dcgmi diag -r <params.diag_level> -j`, without `-j` when the client's `diag` help does not list `--json` | levels 1–3; runs the node's dcgmi client named in `spec.agent.hostTooling.dcgmiPath`. A diagnostic that cannot start hands the incident to an operator (`NEEDS_HUMAN`) instead of escalating |
| `CollectBundle` | `nvidia-bug-report.sh` | the agent runs it host-side into a bundle. When the agent finds no `nvidia-bug-report.sh`, it refuses the step before anything runs: the audit shows the refusal and `step-outcome: not started`, and the ladder goes on to its next step. A script that is found and fails fails the step. |
| `Reboot` | asks the host's init to reboot, from PID 1's namespaces | **must** set `approval: Required`; idempotent on `boot_id` so a retry cannot bounce the node twice |
| `RecycleNode` | cloud stop/start of the instance | approval-forced; no provider shipped with KubeNeuron runs it: disabled on AWS for every node, and the operator rejects it on GKE and AKS |
| `ReplaceNode` | terminates the instance for the autoscaler to replace | approval-forced; AWS via scoped IRSA |
| `IdleCheck` / `WaitIdle` | GPU idleness probes | the action journal persists intent and outcome across agent restarts |
| `VerifyGPUHealth` / `VerifyNodeHealth` | health probes | A verify step waits for a heartbeat of the node's agent received after the step before it ended. After a `Reboot` in the same playbook run it also waits for a boot ID that is set and differs from the one the agent had when the reboot was sent. For an incident that names a GPU, `VerifyGPUHealth` also looks at the agent's accelerator report. While the incident as the step has it lacks the GPU's UUID or the vendor, the step reads the stored incident at each check and uses the UUID and the vendor stored there, so what follows also applies to a GPU that a signal names while the step waits; a check at which that read fails does not pass. `VerifyGPUHealth` needs that report for an NVIDIA GPU on a node that an `AcceleratorRuntimeProfile` selects: the report must list the GPU and be stamped by the agent more than a minute after the step before it ended. On any other node the step passes on the heartbeat and the boot ID alone, and no GPU is looked at; if the agent has sent a report for that vendor in the last five minutes, the report must be from after the step before and list the GPU. No node has a runtime profile unless you created one. When KubeNeuron cannot tell whether a profile selects the node, the step does not pass. A report that lists the GPU is not a check of the GPU's health. At the step's timeout the step fails, its audit entry says what was missing, and the playbook's failure path runs; a later `Uncordon` does not. The step does not use DCGM. |
| `OpenTicket` | notification carrying `params.note` | intended end of the ladder (RMA) |
| `CheckpointWarning` | asks opted-in jobs to checkpoint before the deadline the cloud announced | only in a `cloud-interruption` policy's playbook, beside `Cordon`; a policy of another class that reaches it is rejected; needs no approval; see [Announced cloud interruptions](cloud-interruptions.md) |

**Incidents that name no NVIDIA GPU.** `IdleCheck`, `WaitIdle`,
`QuiesceAcceleratorStack` and `GPUReset` work on an NVIDIA GPU that the node's
agent lists. An incident for a device of another vendor (an AMD GPU, an AWS
Neuron device), and an incident for a kernel-log fault that the agent could
not match to a GPU, name no such GPU. For these incidents:

- A playbook that has a `GPUReset` step is refused before its first step:
  nothing is cordoned, drained or reset, and the incident goes to a person
  (`NEEDS_HUMAN`).
- In a playbook without `GPUReset`, `IdleCheck` and `WaitIdle` fail or are
  refused. That stops the playbook: the incident goes to a person
  (`NEEDS_HUMAN`), the steps after it do not run, and the node keeps a cordon
  that an earlier step applied.
- In a playbook without `GPUReset`, `QuiesceAcceleratorStack` fails. When the
  incident carries no GPU UUID, it stops the stack components before it fails;
  the components then stay stopped while the incident runs, and are restored
  by a `RestoreAcceleratorStack` step, or after the incident is handed to a
  person or ends. When the incident names a device the agent does not list,
  the step is refused before anything is stopped. No built-in playbook uses
  this step.

Steps for the whole node run as on any node: for these incidents use a
playbook that has node steps only. In the built-in pack, an AMD ring timeout,
page retirement and uncorrectable ECC error go to playbooks that have a reset
step, so these incidents go to a person before the first step, with the node
untouched; an AWS Neuron fault goes to a playbook of node steps only. Read
from the code; the AMD routes are covered by tests. Not run on AMD or Neuron
hardware.

`DriverReload`/`DriverReinstall`/`RunScript` are not CRD actions. A file
playbook spells them `agent.driver_reload`, `agent.driver_reinstall` and
`agent.run_script`; they run a script from the agent's `--scripts-dir` by a
fixed name (`driver_reload.sh`, `driver_reinstall.sh`) or a strictly
validated `params.script`, never command content from configuration.
KubeNeuron stores the script's output with one change: a value on a line or
under a key that names a serial number is replaced by `[removed]`. A script
that needs its full output kept must write it to a place of its own.

### Step params

An action reads only the step `params` listed for it here; an action not
listed reads none.

| Param | Read by | Value |
|---|---|---|
| `diag_level` | `RunDiag` | `1`, `2` or `3`; `1` when absent |
| `force` | `Drain` | a boolean, off when absent; see below |
| `note` | `Observe`, `OpenTicket` | the message of the notification; without it the step sends no message of its own. A step handled as a dry run does not send it. When KubeNeuron did not store the note and no notification channel took it, the step fails; with no channel configured, writing the note to the controller log is enough. The incident then goes on as after any failed step: to the playbook in `on_failure.escalate_to` if one is configured and the attempt limit allows it, otherwise to a person |
| `script` | `agent.run_script`, in a file playbook | the name of a script in the agent's `--scripts-dir` |

A param that its action does not read does not block the playbook: it has no
effect, and a warning that names the step, the action and the param appears in
the GPUPlaybook's `ParamsRead` condition and in the controller's log. Two
exceptions are rejected: `force` on any action but `Drain`, and a param whose
name starts with `kubeneuron.`, a prefix the controller keeps for its own
audit records.

### `Drain` and `params.force`

A pod with no controller has nothing that would recreate it elsewhere, so
evicting it destroys work outright. `kubectl drain` refuses such a node for that
reason and makes you type `--force`; `Drain` refuses for the same reason, before
it evicts anything, and names the pods.

A pod with no controller whose deletion was already requested is not refused:
without `params.force` Drain does not evict it, and waits until it is gone,
within the step's `timeout`.

`params.force: "true"` is how a playbook says the eviction should happen anyway.
It is off by default, there is no global switch, and **the step must also set
`approval: Required`** — the loader refuses the playbook otherwise. The pods it
destroys are usually somebody's `kubectl run` or the debug shell an engineer
left open on the very node that is failing, so the eviction should be a decision
written down in a playbook and confirmed by a human, not a default nobody chose.

Approval is required because every other gate that reasons about blast radius —
the action registry, the destructive-step confinement, the compiler's whole-VM
rule — sees an unchanged `Drain`. An ordinary drain moves work; this one ends
it. `RecycleNode` and `ReplaceNode` force approval because they destroy an
instance; this destroys a tenant's running job.

Each pod without a controller whose eviction Kubernetes accepts in a forced
drain is named in a warning in the controller's log
(`Kubernetes accepted a forced eviction of a pod without a controller`, field
`pods`; the step's own output says only `drained <node>`) and counted by
`kubeneuron_forced_unmanaged_evictions_total`, so "where did my job go" has an
answer that does not depend on a Kubernetes Event for a pod that no longer
exists. Neither the warning nor the count shows that the pod ended.

The trade-off is real in both directions. Without `force`, one transient bare
pod makes that node undrainable — and because every rung of the shipped ladder
from `drain-and-reset` on begins with `cordon, drain`, the refusal fires at
each one in turn: three rungs in the CRD pack (four in the file ladders), as
many pages, and no repair, ending in `NEEDS_HUMAN`. Nothing more destructive
runs, which is the point, but nothing is fixed either. Decide per playbook which
is worse for the fault class it handles.

Two spellings that used to fail quietly now fail at load: a non-boolean value
(`force: yes` read as "no" and you found out at 3am), and `force` on any action
other than `Drain`, where it was validated and then silently ignored.

### Checkpoint coordination before `Drain` and `EvictGPUWorkload`

> The v1.0.0 release candidates have not run this protocol on GPU hardware. It
> is checked in unit tests and the kind gate `hack/kind-integration.sh` only,
> and it has not been tried with a real checkpointing workload.

A training job that can checkpoint would rather be told than evicted. When the
installation enables `spec.safety.checkpointCoordination`, the two disruption
steps gain a bounded pre-phase: opted-in Pods on the node are told, through
annotations on their own Pod, that a disruption is coming and by when, and the
step waits for them to acknowledge or for the deadline, whichever is first. It
is a property of the steps, not a playbook action: nothing changes in a
playbook, and every existing `Drain`/`EvictGPUWorkload` gets it. The full
design is in [checkpoint coordination](checkpoint-coordination-design.md).

**The policy (installation-wide, default off).** The block must name the
namespaces whose Pods may opt in; an enabled block without that allowlist is
rejected by the CRD:

```yaml
spec:
  safety:
    checkpointCoordination:
      enabled: true
      namespaces: [ml-training, ml-research]   # explicit allowlist, required
      defaultWait: 5m                          # for a Pod that requests nothing
      maxWait: 15m                             # ceiling; at most 30m
      skipClasses: [fell-off-bus, gpu-lost]    # the default: device already gone
```

**The workload opts in** with one annotation and may *request* a shorter
wait. The request only ever shortens the policy: the wait granted is the
request when present, parseable and positive, `defaultWait` otherwise, and
never more than `maxWait`. `"True"` and `"yes"` are not opt-ins.

```yaml
apiVersion: v1
kind: Pod
metadata:
  namespace: ml-training
  annotations:
    kubeneuron.io/checkpoint: "true"
    kubeneuron.io/checkpoint-max-wait: "8m"
spec:
  containers:
    - name: trainer
      image: registry.example.com/trainer:1.4.2
      volumeMounts:
        - name: podinfo
          mountPath: /etc/podinfo
          readOnly: true
  volumes:
    - name: podinfo
      downwardAPI:
        items:
          - path: annotations
            fieldRef:
              fieldPath: metadata.annotations
```

**KubeNeuron requests** by patching seven annotations onto that Pod, and the
Downward API volume above delivers them to the container with **no RBAC at
all**: the trainer polls `/etc/podinfo/annotations` for
`kubeneuron.io/checkpoint-deadline-at` (an absolute RFC 3339 time),
`kubeneuron.io/checkpoint-reason` (the problem class),
`kubeneuron.io/checkpoint-next-action` (`platform.drain` or
`platform.evict_gpu_workload`), `kubeneuron.io/checkpoint-incident`,
`kubeneuron.io/checkpoint-requested-at`, and
`kubeneuron.io/checkpoint-installation` (the mark of the installation that
asked, `<installation UID>/<incident>`; a trainer does not need it), and
`kubeneuron.io/checkpoint-step` (the step that asked,
`<incident>/<action ID>`; only KubeNeuron reads it). The
controller removes the seven keys when the incident is resolved, expired or
superseded or goes to a person, so a request can stay on the Pod after its
deadline: treat a request whose deadline has passed as over. The kubelet refreshes the file on
its sync loop, not instantly; budget for that when choosing a short
`checkpoint-max-wait`.

**The workload acknowledges** on one of two paths:

- **Exit.** Write the checkpoint and terminate. The Pod reaching
  `Succeeded`/`Failed`, being deleted, or disappearing is the
  acknowledgement (counted as `exited`). No rights, no library.
- **Patch** `kubeneuron.io/checkpoint-state: "complete:<incident>"` onto its
  own Pod, where `<incident>` is exactly the value of
  `kubeneuron.io/checkpoint-incident` it read from the request (counted as
  `acknowledged`). This path requires the workload to **already hold
  `patch` on its own Pod**, for example through a training operator's
  ServiceAccount; KubeNeuron grants no such rights and never writes a value
  under this key; the one case in which it removes the key is under "When a
  later step asks again" below. The acknowledgement is bound to the request: a plain
  `complete`, a value naming another incident (for example one left over
  from an earlier disruption of the same long-lived Pod), a different case or
  surrounding whitespace is not an acknowledgement, and neither is
  `in-progress`. There is no "extend". The same incident recognizes its
  bound answer after a controller restart.

  ```sh
  # inside the container, after the checkpoint is durably written
  INCIDENT=$(grep '^kubeneuron.io/checkpoint-incident=' /etc/podinfo/annotations | cut -d= -f2- | tr -d '"')
  kubectl annotate pod "$POD_NAME" --overwrite \
    "kubeneuron.io/checkpoint-state=complete:${INCIDENT}"
  ```

**When a later step asks again.** A request belongs to the step that made
it. A step that runs again after a controller restart, or that was held and
is tried again, keeps its request: the request time stays, the deadline is
never moved later, and an answer already given counts. Another step of the
same incident (a later step of the playbook, a step of the next playbook, or
another attempt) can meet a Pod that still carries the earlier request, for
example a group member on another node or a Pod whose eviction failed. That
step makes a new request, with its own
`kubeneuron.io/checkpoint-requested-at` and
`kubeneuron.io/checkpoint-deadline-at`. In the same write the controller
removes `kubeneuron.io/checkpoint-state` from that Pod if its value is
exactly `complete:<incident>` for the incident that asks, so an answer given
before the new request does not count for it. It removes no other value of
that key. A trainer that stays alive has to answer each request: one that
does not answer the new request is waited for until the new deadline and
counted `expired`. A live request of another incident is not replaced.

**What the wait cannot do.** The deadline is operator policy, stamped on the
Pod as an absolute time so a controller restart resumes the same window. Each
Pod gets its own deadline (its `checkpoint-max-wait` request or the policy
default, never more than `maxWait` nor, under a policy in `Automatic` mode,
its `checkpointWait`), the step waits until the latest of them,
and every deadline is bounded also by the step's own `timeout` minus a
reserve kept for the disruption itself: a `Drain` with a `timeout` shorter than
`maxWait` waits less, and one too short to leave anything after the reserve
does not wait at all. The reserve is kept whatever the platform does: the
whole pre-phase, including the listing, the patches and its own audit rows,
runs under its own deadline equal to that budget and borrows nothing from the
step's remaining time, so a slow API cannot spend the time the disruption
needs. The one exception is the audit row naming the checkpoint groups
skipped because the budget ran out before they were listed: it is written
past the spent budget, under its own cap, and may take a little longer. The
deadline stamped on a Pod is measured from the moment that window opened,
before the listing, so a slow listing shortens what a Pod is promised
rather than extending it past the window. When the deadline passes, or the
budget runs out, the step disrupts exactly as before; a Pod still open when
the budget ends before its own deadline is counted `unreachable` rather than
`expired`. Neither is a failure and neither escalates.
Pods that appear on the node after the pre-phase listed it are not asked. A
`Drain` asks only the Pods it will evict: finished Pods, mirror and DaemonSet
Pods, and (unless the step sets `force: "true"`) Pods without a controller are
neither asked nor waited for, since the drain leaves them alone.
`EvictGPUWorkload` asks every Pod it will evict: the step lists the node and
counts its GPU Pods (see its row above) once, before the pre-phase, and
evicts only the Pods of that listing that are still on the node as the same
Pod. A Pod that appears during the wait is neither asked nor evicted.
Each eviction request of a `Drain` or an `EvictGPUWorkload` step carries the
UID of the Pod the step listed as a precondition, which asks Kubernetes not to
evict another Pod that has the same namespace and name. A request that evicts
nothing can still use up a disruption that a PodDisruptionBudget allows: in a
test, kube-apiserver v1.34.1 answered a request that carried the UID of a Pod
already replaced by another of the same name with a conflict and evicted
nothing, and the allowed disruptions of the budget still went from 1 to 0. The
test ran no disruption controller, so how long a cluster keeps that entry was
not measured. A
`checkpoint-max-wait` shorter than a second is honored as written; the stamped
deadline keeps the fraction. In `DryRun` nothing is patched and nothing waits;
the audited output says how many Pods would have been asked. That count
decides GPU use as the step does; a Pod whose claim cannot be read is
counted, and the output names it with the reason.

**Advisory at approval park (default off).** With
`checkpointCoordination.advisory.enabled: true`, the moment an incident parks
for human approval with a `Drain` or `EvictGPUWorkload` still downstream in
its playbook, every eligible Pod — the same eligibility as the request:
allowlisted namespace, opted in, not a skipped class, and one the disruption
would actually touch — is stamped with a closed set of **advisory** keys,
distinct from the request keys:

```yaml
kubeneuron.io/checkpoint-advisory:             "true"
kubeneuron.io/checkpoint-advisory-at:          "2026-11-03T10:14:02Z"
kubeneuron.io/checkpoint-advisory-incident:    "inc-8f2a"
kubeneuron.io/checkpoint-advisory-round:       "3"              # the approval round
kubeneuron.io/checkpoint-advisory-reason:      "ecc-dbe"
kubeneuron.io/checkpoint-advisory-next-action: "platform.drain"
kubeneuron.io/checkpoint-advisory-installation: "<installation UID>/inc-8f2a"
```

Before an `EvictGPUWorkload`, the advisory decides GPU use as the step does; a
Pod whose claim cannot be read is advised although it may not use a GPU, and
the advisory's audit row names it with the reason.

An advisory carries no deadline and starts no wait: it is the minutes a
human takes to decide, handed to the job as lead time. The request with its
deadline still arrives at the disruption step exactly as above. One stamp
goes out per Pod per approval round (a re-park is a new round and a new
stamp; a controller restart finds its own stamp and writes nothing). If the
round ends without the disruption — rejected, expired, resolved by hand —
the controller stamps `kubeneuron.io/checkpoint-advisory-withdrawn-at` and
tries again in later passes if that write failed; the advisory keys stay as
the record of which round was advised, and no workload-owned key is ever
removed. A trainer reading its own annotations
should treat the advisory as "checkpoint if you can" and the request as "you
have until this time". Dry-run stamps nothing and audits how many Pods it
would have advised. The advisory uses the same allowlist, Pod-identity
confinement and `pods: patch` grant as the request and adds no RBAC; its
`budget` (default 10s, at most 60s) bounds the listing and stamping of one
round, whose audit row may be written a little after it, and never delays the
approval. The v1.0.0 release candidates have not run this feature on GPU hardware; it is
checked in unit tests and on CPU-only kind.

**Checkpoint groups (default off).** A Pod may declare
`kubeneuron.io/checkpoint-group: "<name>"` (a DNS label, at most 63
characters; anything else is ignored and, while `groups.enabled` is true,
shown as `group-invalid` in the impact preview). The group is every live Pod
in the same namespace with the same value. With
`checkpointCoordination.groups.enabled: true`, when a
`Drain` or `EvictGPUWorkload` on a node coordinates with a member, the
member's **peers** receive the same request keys — the same incident,
their own deadline from the same formula, from the same request time — and
nothing else: disruption stays on the one node, peers are never evicted,
their nodes are never cordoned, and the step waits for them no longer than
the same bounded window (`min(maxWait, budget)`; a peer asking for less gets
less, nothing a peer carries gets it more). Each member acknowledges for
itself (`checkpoint-state: complete:<incident>`, or exit); there is no group
leader and no aggregate state on any Pod. `groups.crossNode` is **off by
default**: the group is then the members on the disrupted node, which is
lead time for local ranks with zero new blast radius; `true` stamps peers on
other nodes in allowlisted namespaces. A group above `groups.maxGroupSize`
(default 64, at most 512) has its peers skipped — the step asks only the
node's members, counts the skip, and the preview flags the group. There is
no derivation of a group from an owner reference: the annotation is the
whole contract, and the examples show a Job template and a Ray worker group
setting it.

## Why a GPU reset needs a quiesce step

Draining the node is not enough to reset a GPU. NVIDIA's own components keep
open handles on the device nodes: on a stock GPU Operator install, measured on
live hardware, `nv-hostengine`, `dcgm-exporter` and the device plugin each hold
`/dev/nvidia0` without ever appearing as compute applications. With any of them
running, `nvidia-smi --gpu-reset` fails with exit 19 and the text "currently in
use by another process", which names nothing.

`QuiesceAcceleratorStack` does two things. It switches off the three GPU
Operator components that hold the device (`dcgm`, `dcgm-exporter`,
`device-plugin`) by setting the vendor's own
`nvidia.com/gpu.deploy.<component>` node label to `false`, touching only those
whose label was `true` so a restore never enables something the cluster had
deliberately switched off. Then it asks the node itself to release
what no label can reach — chiefly `nvidia-persistenced`, an ordinary host
service that holds the device even on a fully drained node — and to confirm,
from its own process table, that nothing holds the GPU any more.

That confirmation is deliberately the node's job. Inferring it from pod labels
failed on a real cluster: the device plugin came from the machine image rather
than the GPU Operator, carried labels the controller did not recognise, and the
step reported a settled stack while the plugin still held `/dev/nvidia0`. If
anything still holds the device when the step's timeout expires, the step fails
with those processes named rather than clearing a reset that cannot work.

Before the node stops anything, it reads the GPU's persistence mode with
nvidia-smi and, when the agent's last NVIDIA report found DCGM's GPUs to be the
node's, tries to read it with DCGM too. When both give a reading and they
differ, it reads both again after a short wait; when they still differ, the
step fails and no host state is changed:

```
quiesce_accelerator_host: nvidia-smi and DCGM report different persistence modes for GPU <uuid> (nvidia-smi: <on|off>, DCGM: <on|off>); no host state was changed. Check the NVIDIA driver and DCGM on the node, then retry
```

On a retry of a quiesce that already changed the host, the check is not
repeated. DCGM reading on and nvidia-smi off while `nvidia-persistenced` runs
is not refused: the daemon holds the mode, and stopping it is what the step
does.
When DCGM gives no reading, there is no cross-check: the step goes on and its
output ends `persistence mode read by nvidia-smi only`. The labels that stop
the GPU Operator's DCGM are set before this read, so on a node where the GPU
Operator runs DCGM, DCGM can already be stopping and give no reading. On such a
node the step then goes on with nvidia-smi alone, as before this change (read
from the code). The cross-check takes effect where DCGM stays reachable during
the quiesce, for example where DCGM is installed on the host.

The refusal fails the step like any other failure. "No host state was changed"
is about the node half only: the GPU Operator labels that the platform half set
before it are already in place when the step refuses, and they stay until the
controller restores them. With an `onFailure` playbook the incident goes on to
that playbook and the node stays quiesced while it runs; without one the
incident goes to `NEEDS_HUMAN`, and the controller restores the labels and the
node. Checked in unit tests; not run on a live cluster.

Two consequences worth knowing:

- **DCGM supplies the attestation the reset gate requires, and stopping it
  erases that attestation.** For a GPU-target incident the quiesce step
  therefore validates the evidence first and pins it; if the evidence is not
  already good enough to admit a reset, nothing is switched off at all. A
  node-target quiesce checks no evidence and pins only its claim on the node.
  The reset gate accepts the pinned evidence while the pinned report is at most
  5 minutes old, counted from when it was observed. The reset asks for approval
  after the quiesce; approved later than that, it is checked against the live
  report, which carries no attestation while DCGM is stopped, and is refused.
  Read from the code.
- **Monitoring always comes back.** `RestoreAcceleratorStack` is the explicit
  step, but the controller also restores automatically once the incident stops
  running, so a playbook that fails at the reset cannot leave the cluster blind.

Components outside the GPU Operator are not covered, and this is not
hypothetical: on EKS the NVIDIA device plugin ships in the machine image as a
`kube-system` DaemonSet with no `nvidia.com/gpu.deploy.*` label, so nothing
KubeNeuron does stands it down. Measured on that cluster, the quiesce released
everything else — the DCGM engine, the exporter, the persistence daemon — and
then failed by name on the one it could not reach:

```
quiesce_accelerator_host: GPU 0 is still held by 3 process(es): nvidia-device-p(<pid>) holds /dev/nvidia-uvm, nvidia-device-p(<pid>) holds /dev/nvidia0, nvidia-device-p(<pid>) holds /dev/nvidiactl
```

The message is one line. Its count is of open device nodes per process, so one
process holding three device nodes counts as 3. When the deadline ended the
wait, `(the wait for release ended: context deadline exceeded)` follows.

Stand such a plugin down yourself before the reset, or the step will keep
failing this way. It fails loudly rather than proceeding into a reset that
cannot succeed.

## Compiler-enforced safety rules

The operator rejects (fail-closed), among others:

- `Reboot` without `approval: Required`;
- a GPU-targeted playbook containing node-scoped steps unless it declares
  `effects: [nodeScheduling]`;
- policies referencing unknown playbooks, escalation to missing playbooks,
  duplicate playbook names, invalid durations.

The controller applies the whole-node rule to file playbooks too (the
`-playbooks` directory, read at start and on every reload): a step with
`agent.reboot`, `platform.recycle_node` or `platform.replace_node` that does
not say `approval: required` is refused, and the reload keeps the running
configuration. The shipped file ladders in `configs/playbooks` set
`approval: required` at the same steps as the CRD pack in `config/policies`:
at the first step that ends running work (drain, eviction or device reset),
at every reboot and at the ticket step of `rma`; the file-only
`driver-reinstall` also sets it at its reinstall. KubeNeuron also asks for
approval before every step that runs on the node, whatever the step says: an
idle check, a wait for an idle GPU, a GPU reset, a diagnostic run, the quiesce
or restore of the accelerator stack, a bundle collection, a reboot, and in a
file playbook a driver reload or reinstall or a script. In `drain-and-reset`
the reset asks again after the drain, and the node stays cordoned while it
waits.

File playbooks are decoded strictly: an unknown or misspelt key (for example
`approve: required`) and a second YAML document in one file are errors at
start and on reload, never silently ignored.

A file configuration with `dry_run: false` must also say where destructive
steps may run: either `destructive_execution_node_selector` with the node
labels, or `destructive_execution_all_nodes: true` to allow every node. A live
configuration with neither is refused at start, and a reload keeps the
running configuration. The operator always compiles the selector from
`spec.safety.destructiveExecution.nodeSelector`.

### Class names

A class named in configuration uses letters, digits, `-`, `_` and `.`,
starts with a letter or a digit, and has at most 63 characters. All built-in
classes follow this rule. Classes are compared exactly: `XID-79` and `xid-79`
are two classes. A class becomes part of incident IDs, metric labels,
notification texts and the CLI commands they print, so a class with any other
character is refused where it is written:

- custom resources: `spec.match.class` of a `GPURemediationPolicy`,
  `spec.class` of a `GPUSignalMapping` and
  `spec.safety.checkpointCoordination.skipClasses` of the `KubeNeuron`; the
  API server refuses a new or changed value outside the rule, and so does the
  operator when it compiles the configuration;
- the controller configuration file: `match.class` of a policy,
  `safety.checkpoint_coordination.skip_classes`, and `class` of a signal
  override;
- the class of a simulation (`POST /api/v1/simulations`) and of a manual
  incident (`POST /api/v1/incidents`).

Before upgrading: if one of your own policies or signal mappings names a
class outside the rule, the operator of this release stops publishing
configuration and does not update the controller or the agents: they keep
running the previous version with the configuration they had, until the class
is renamed. The `KubeNeuron` says `ConfigurationValid` `False` with the
object, the field and the class; its policies, playbooks and mappings say
`Ready` `False` with reason `CompilationFailed` and point to that condition. Rename such a class before you upgrade. Checked in
unit tests. To list the classes you use:

```sh
kubectl get gpuremediationpolicies -o custom-columns=POLICY:.metadata.name,CLASS:.spec.match.class
kubectl get gpusignalmappings -o custom-columns=MAPPING:.metadata.name,CLASS:.spec.class
```

An object stored before the rule, with a class outside it, stays in the
cluster, and the new CRDs apply over it. On a Kubernetes server with CRD
validation ratcheting (seen on 1.33), the API server checks the rule only
when the class is written, so other changes to such an object are accepted.
On a server without it, any change of the spec of such an object is refused
until the class follows the rule; this was not checked. A file configuration
with such a class is refused at start, and a reload keeps the running
configuration.

Checked in unit tests. Seen on a kind cluster with Kubernetes 1.33: the new
CRDs applied over stored objects with a class outside the rule, a write that
left the class unchanged was accepted, a new or changed class outside the
rule was refused and one with upper-case letters accepted, and the two
commands above listed the classes. It has not run on a live cluster.

## A worked example

The quiesce, reset and restore steps are node-level actions, so the operator
accepts this playbook only when the `KubeNeuron` named `fleet` sets
`spec.safety.nodeLevelActions: true`, and only beside a playbook named
`reboot` for its escalation.

```yaml
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata: { name: drain-and-reset }
spec:
  kubeNeuronRef: fleet
  target: GPU
  cooldown: "1h"
  # Cordon/Drain and the quiesce steps act on the whole node, so a GPU-target
  # playbook must declare that effect; the compiler rejects it otherwise.
  effects: [nodeScheduling]
  steps:
    - { name: cordon,   action: Cordon }
    - { name: drain,    action: Drain,    timeout: "30m" }
    - { name: quiesce,  action: QuiesceAcceleratorStack, timeout: "5m" }
    - { name: reset,    action: GPUReset, timeout: "5m" }
    - { name: restore,  action: RestoreAcceleratorStack, timeout: "5m" }
    - { name: verify,   action: VerifyGPUHealth }
    - { name: uncordon, action: Uncordon }
  onFailure: { playbookRef: reboot }
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata: { name: ecc-dbe }
spec:
  kubeNeuronRef: fleet
  priority: 10
  match: { class: ecc-dbe }
  playbookRef: drain-and-reset
  mode: Approval
```

## Recovery modes

When several policies match, a policy scoped to the incident's vendor wins
over an unscoped one; within each, the lower numeric `spec.priority` wins.
The installer's starter policies use 900.

Each `GPURemediationPolicy` says who authorises a step that stops work for the
incidents it matches (`spec.mode`):

| Mode | What happens |
|---|---|
| `DryRun` | Every step is simulated and audited; nothing executes. |
| `Approval` (default) | Each step that needs approval waits for a named person: a step with `approval: required`, a [node-level action](#the-mental-model), recycling or replacing the node, and, where the policy adds the replacement node first, the first cordon, drain or GPU workload eviction before the replacement, unless the playbook recycles the node in between. Any other step, such as a cordon, a drain or a GPU workload eviction without `approval: required`, runs without one. A `CheckpointWarning` runs without approval. |
| `Automatic` | The same steps run without a person, within `spec.automatic`. |

Switching a policy to `DryRun` simulates only incidents opened after the change.
A replacement already running continues. Its next step that needs approval (a
step with `approval: required`, a [node-level action](#the-mental-model),
recycling or replacing the node, or, where the policy adds the replacement node
first, the first cordon, drain or GPU workload eviction before the replacement,
unless the playbook recycles the node in between) waits for a person, also where
the policy was `Automatic`. Any other step, such as a cordon, a drain or a GPU
workload eviction without `approval: required`, runs as before the switch, and
verification and notification proceed. An add-first successor already requested
stays in the pool. To hold subsequent steps, run `kubeneuronctl pause`. A step
already running can finish.

The installation-wide `spec.safety.executionMode` still applies on top: under
`DryRun` nothing executes whatever the policy says.

An incident opened while `spec.safety.executionMode` was `DryRun` stays
simulated for its whole life, also after the mode is switched to `Enabled`.

For an incident opened under `Enabled`, steps are simulated while the mode is
`DryRun`. After the mode is back at `Enabled`, and before a step after the
first one runs for real, KubeNeuron reads from the incident's audit trail how
the earlier steps of the present attempt ran. If one of them was only a dry run
then, except in the cases named below, the step does not run: the playbook
starts again from its first step as a new attempt, and the audit trail gets a
`start-again` entry. No notification is sent for the `start-again` entry
itself. A new approval request is still sent where one is needed.

An approval given before the playbook started again does not count for the new
attempt. An incident that was waiting for approval asks again, now for the
first step, also where the policy would not ask for approval of that step.

If the audit trail cannot be read, the step does not start. The hold is
written, when that write succeeds, as a `recovery-held` audit entry with the
text `<step> held: the audit trail cannot be read, and it says whether the
earlier steps ran for real`. While an incident waits for approval of the first
step of a new attempt, a failed read gives the text `<step> held: the audit
trail cannot be read, and it says whether approval was asked for this step`.

A step that restores an accelerator stack which an earlier step of the incident
stopped for real still runs, whatever was simulated before it. A replacement
that was handed to an operator stays with the operator; its playbook does not
start again.

A step that already ran for real can run a second time. For example: a reboot
ran for real, a later step was simulated under `DryRun`, and the mode went back
to `Enabled` before the last step. The playbook then starts again, and the node
is rebooted again, after a new approval.

Each new start uses one attempt of the incident's attempt limit, so the
incident can go to a person (`NEEDS_HUMAN`) before the end of its ladder. At
the limit the playbook does not start again; the incident goes to a person.

When the steps of an incident run for real and its signal comes back during
verification, and a step of the repair was only simulated in the present
attempt and did not run for real in it, or steps of the attempt were simulated
and none of its steps ran for real, KubeNeuron runs the same playbook again as
a new attempt and does not go on to the next playbook. Cordon and drain count
as steps of the repair. Reads, checks, notices, an uncordon and the restore of
an accelerator stack do not; every other step does. While its steps are
simulated, the incident goes on to the next playbook.

In DryRun or while automation is paused, the agent is not given Quick or Extended diagnostic actions. A Passive check still reads existing evidence. Turning execution on also lets recovery policies act.

> **Warning.** Automatic mode acts without asking. For the node pools and fault classes you list here, KubeNeuron drains the node and restarts or replaces it through your cloud provider's API as soon as the conditions of your policy are met. Workloads on that node are stopped. A replacement instance may not be available, and the cloud provider bills instances according to its own terms. When replacement adds a node first, two instances run and are billed until the old one is removed, and your quota must allow the extra instance. You are responsible for the policy you set here and for its effect on your workloads. Start in dry-run, then in approval mode, before enabling automatic mode.

An automatic policy is an approval given in advance, not the absence of one.
Every step it starts is audited with the actor `policy:<name>`, the policy's
generation, and who it declares enabled automatic mode and when
(`enabledBy`, `enabledAt`). KubeNeuron records these as declared and cannot
verify them; the Kubernetes API audit log shows who actually changed the
policy. Any identifier your organisation uses is enough; it is stored in the
policy and in the audit trail. `kubeneuronctl incidents show <id>` lists, per executed step, whether a
person approved it or a policy authorised it, and `kubectl get gpolicy` shows
each policy's mode and its effective mode (`DryRun` while the installation is
not `Enabled`).
For the `cloud-interruption` class, `spec.interruption.lead` (default `10m`,
from `1m` to `60m`) is how long before the announced deadline the warning and
the cordon start; see [Announced cloud interruptions](cloud-interruptions.md).

`spec.automatic` must name the node pools (`nodeSelector`, never empty) and
carries the limits:

- `maxConcurrentNodes` (and optionally `maxConcurrentNodesPerPool` with
  `poolLabel`): nodes the policy recovers at once. A reached limit holds the
  step until it clears. A recovery counts in the pool its step was authorised
  in until it ends, also after its node was replaced.
- `nodeCooldown`: minimum time between two automatic recoveries of one node.
- `checkpointWait`: the longest wait for a job's checkpoint before a disruption
  (needs `spec.safety.checkpointCoordination`).
- `maxUnhealthyPercent` and `minUnhealthyNodes` (default 2): the circuit
  breaker. When more than this share of a pool's nodes (selected by
  `poolLabel`) have an open incident or are not Ready, and at least
  `minUnhealthyNodes` of them, the step goes to a person. An open
  `ecc-dbe-history` incident does not count: it is a lifetime count of
  double-bit ECC errors, not a fault now. An open `cloud-interruption`
  incident does not count either. An open incident that only a metric
  alert reported and that has started no step counts only once the node's
  agent has listed the GPU the alert names; one whose alert names no GPU does
  not count, except that of `KubeNeuronAgentDown` while the controller has no
  current report of that agent. The breaker of an interruption's cordon
  counts only open `cloud-interruption` incidents, not nodes that are not
  Ready. The pool is the
  nodes that exist in the cluster now, by the labels they carry now; a node
  that was replaced or deleted is not counted, nor one still joining (an
  add-first successor not yet accepted, or a node KubeNeuron has not recorded
  yet). The breaker stays
  tripped for that revision of the policy; a person returns it to automatic by
  changing the policy.
- `qualifiedProfiles`: names of `AcceleratorRuntimeProfile` objects. A
  recycle or a replacement runs without approval only when the node's profile
  is listed here; a replacement also needs the incident's
  [evidence](reference-api.md#incident-evidence) to locate the fault on this
  node (`this-node`). With an empty list or a node on an unlisted or unknown
  profile, the recycle or the replacement waits for approval, and so does a
  replacement whose fault is `shared` or `unknown`; the incident states the
  reason.
  An incident opened by a manual signal (`kubeneuronctl remediate` or a
  simulation) has the location `unknown` where a detector's signal would give
  `this-node`, and a detector signal that joins it later does not change it.
  An incident opened by a metric alert has the location `unknown` too, until
  a signal of the agent or of the node's health profile for the same class
  on the node joins it. When the agent or the node's health profile
  confirms, the approval request is withdrawn and the policy re-evaluates the
  step. Before the policy is asked at all, an incident that only a metric
  alert opened waits until the node's agent lists the GPU the alert names;
  without that it goes to a person and no step runs
  ([reference](reference-api.md#check-an-incoming-alertmanager-alert)). After
  the agent listed the GPU the location is still `unknown`, so a recycle can
  run without approval on a listed profile, and a replacement cannot.
  With an empty list, the policy's `AutomaticReplacement` condition is
  `False` with reason `NoQualifiedProfiles`.
  With RemoveFirst, cordon needs no approval and can run before the profile
  check; the step that first needs authorisation (drain in the supplied
  playbook) is where an unqualified profile stops the incident, before drain
  and the recycle or replacement. With AddFirst, cordon requests the
  successor, so the check applies already at cordon.
  Listing a profile is the operator's decision; KubeNeuron does not verify
  that an automatic recycle or replacement is safe for it. The cordon of a
  cloud interruption is not held by `qualifiedProfiles`; pauses, maintenance
  windows, the circuit breaker, limits and cooldowns hold it. DryRun is
  unchanged.
  This release ships no `AcceleratorRuntimeProfile` for AMD nodes. With the
  supplied configuration, a recycle or a replacement on an AMD node requires
  approval.
  Replacement has not been exercised on AMD nodes; with the supplied policies
  an incident from an `amdgpu` kernel-log fault goes to an operator.
- Per-node pause and maintenance windows hold automatic steps exactly as they
  hold every other step.

An Automatic policy with an `automatic` configuration reports
`AutomaticReplacement`: it is True when at least one profile is listed. It
and the REPLACEMENT column of `kubeneuronctl pools` speak of replacement; a
recycle follows the same list.
When the list is nonempty, `QualifiedProfilesResolved` also reports whether
all listed profiles exist. A missing name also appears in the REPLACEMENT column of `kubeneuronctl pools` for affected pools. The condition checks references. Node labels and the incident vendor determine which profile applies when an incident opens.

A policy's conditions show that the operator accepted a change; the controller acts on it once it has loaded the configuration, which can be a minute or more later. Until then no step starts and none is parked for approval, whether a policy, a person or no approval at all would start it: the step is held with `the controller has not yet loaded the published configuration` and retried, and a recorded approval stays recorded. It goes on, under the loaded configuration, once `source_digest` in `GET /api/v1/runtime-config` equals `published.config_digest` there (the `config-digest` in the ConfigMap `<name>-runtime`); a switch of the installation to DryRun therefore applies to every step that starts after the change, and a policy switched to DryRun applies as described above. Notification steps are not held. `kubeneuronctl status` reports a configuration left unloaded for more than five minutes. To stop automation at once, use `kubeneuronctl pause`; a cloud operation that has already started may still complete.

A step goes to a person (approval) when the node is outside the policy's pools
or when the circuit breaker trips. A policy in `Automatic` mode whose playbook
or escalation path has a step that runs a command on the node itself (GPU
reset, reboot, driver reload or reinstall, scripts) is refused when the
operator compiles the configuration, as for a class outside the rule: the
`KubeNeuron` says `ConfigurationValid` `False` with `policy "<name>": policy
in Automatic mode cannot use node-level action "<action>" in playbook
"<playbook>"; use Approval mode`, and the controller and the agents keep the
configuration they had. Such a policy needs `Approval` mode: node-level
actions are alpha, not validated on real hardware, and no automatic policy can
authorise them. A pool the cloud provider has not confirmed can be recovered
without its own repair interfering is different: recovery is unavailable there
in every mode, the step is held, and no approval is asked.
Switching a policy back to `Approval` parks the next step of incidents already
in progress.

The following fields apply to the steps a policy runs, in every mode; a person's
approval does not lift them:

- `replacement.strategy`: `AddFirst` (default) brings up the new node and
  waits until it is ready with its accelerators before the old one is drained
  and removed; `RemoveFirst` removes the old node first and is used only when
  named. Where the node's provider or pool cannot prepare a replacement
  first, a replace step under `AddFirst` is held as unavailable and no
  approval is asked; it is never done the other way. Add-first is available
  on single-zone EKS managed node groups whose size is declared fixed, on
  fixed-size AKS node pools and on fixed-size GKE Standard node pools in one
  zone (all experimental; start in DryRun); on other pools, a policy that
  needs node replacement names `RemoveFirst` explicitly. See [Add-first replacement](#add-first-replacement).
- `replacement.successorTimeout` (default `30m`, from `5m` to `2h`): how long
  the prepared replacement may take to become ready under `AddFirst`.
  Add-first replacement creates one additional node in the pool before the old
  node is drained. Your cloud provider bills both nodes while they overlap,
  and the additional node needs quota. If the new node does not become ready
  within `successorTimeout`, KubeNeuron removes it only when it is the node
  this operation created and no workload runs on it. Otherwise the pool stays
  one node larger until a person removes it, and the incident says so.
- `replacement.successorZone` applies only to `AddFirst`. The default,
  `SameZone`, refuses a multi-zone pool. With `AnyPoolZone`, EKS or AKS
  chooses a configured zone for the successor. KubeNeuron removes the old
  node after the successor is ready. Zone constraints on workloads are advisory.
  Pods that need the original zone (zonal volumes, zone node affinity) will not schedule on the new node. Use `AnyPoolZone` only for workloads without such requirements.
  Multi-zone GKE pools remain unavailable because the resize adds a node in every zone.
- `recycle.enabled` (default false): the optional restart through the cloud API.
  Without it, a recycle is skipped as not applicable: it is not attempted, not
  counted as failed or as an escalation, and does not use up the escalation
  cap. A rung that recovers only by recycling is skipped before it starts
  (before its cordon), and the incident continues with the first rung on its
  `on_failure.escalate_to` path that does not; a recycle followed by a replace
  in the same rung moves on to the next step. The audit trail records
  `recycle skipped: …`. A recycle the cloud provider does not allow for the
  node is skipped the same way. When the escalation path ends or returns to a
  rung already passed, the incident is held as unavailable before that
  playbook's cordon.
  A recycle the provider stops allowing after its rung has started, with no
  replace after it in the rung, fails the rung: that is an ordinary
  escalation, and it spends an attempt. A skip is not a recovery and never leads to verification.
  A restart through the cloud API drains the node before it is tried, so it can interrupt the workload before a prepared replacement is ready; the add-first guarantee does not cover it.

Both are checked before the first disruptive step, together with the cloud
provider's eligibility. When no recovery step on the incident's path (its
playbook and the playbooks it escalates to) can run under the policy — for
a replace under `AddFirst`, even after an enabled recycle the replace would
back up, or a recycle-only path without `recycle.enabled` — the incident is
held at the step it has reached, normally the cordon: KubeNeuron does not
start that step for a recovery that cannot follow, and no approval is asked
while it is held. Once the policy changes, the
hold lifts and the audit trail records `recovery-available-again`.

An automatic policy authorises only cloud recovery ladders: playbooks with a
recycle or replace step through the cloud API on their path. On any other
playbook the step is parked for a person.

Automatic mode is never enabled by default, by the installer or by a sample.
To enable it, copy the commented example, fill in the pools, limits and your
name, and keep the acknowledgement text as it is. It belongs on a cloud ladder
(cordon, drain and replacement through the cloud API):

```yaml
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata: { name: fell-off-bus-cloud }
spec:
  kubeNeuronRef: fleet
  priority: 10
  match: { class: fell-off-bus }
  playbookRef: fleet-cloud-replace  # the installer's cloud ladder for `fleet`: cordon, drain, replace
  mode: Approval              # state the mode explicitly
  # A policy in Automatic mode whose path has node-level actions (GPU reset,
  # reboot, driver operations) is refused; those need Approval mode.
  # mode: Automatic
  # automatic:
  #   nodeSelector: { node.kubernetes.io/instance-type: p4d.24xlarge }
  #   poolLabel: eks.amazonaws.com/nodegroup
  #   maxConcurrentNodes: 1
  #   nodeCooldown: 6h
  #   maxUnhealthyPercent: 25
  #   minUnhealthyNodes: 2
  #   qualifiedProfiles: [p4d-h100]   # AcceleratorRuntimeProfile names; listing one is your decision
  #   enabledBy: "Jane Doe, platform team"
  #   enabledAt: "2026-11-15T09:00:00Z"
  #   acknowledgement: "I understand that automatic mode drains and replaces nodes without asking"
  # replacement: { strategy: AddFirst }
  # recycle: { enabled: false }
```

### Add-first replacement

Under `replacement.strategy: AddFirst`, a rung that replaces the node prepares
a replacement before draining the affected node. If the prepared replacement
is not ready, KubeNeuron does not start draining or deleting the old node
under this policy and shows why it is waiting.

The phases, in order, as the audit trail and `kubeneuronctl incidents show <id>`
report them:

1. **Planned** (`successor-planned`). The provider reads the node's pool and
   records its size and members. Nothing changes in the cloud. Under
   `Approval`, this is when the step is parked; the approval request says
   "This step creates one temporary additional node in pool <pool>. The cloud
   provider bills it until the old node is deleted." Rejecting it ends the
   operation as `not-created`.
2. **Requested** (`successor-requesting`, `successor-requested`). The pool is
   asked for one more node. The same limits as for any other disruptive step
   (concurrency, cooldown, unhealthy share) are checked first. The request
   time is recorded before the request, so a restart continues the same
   operation and never asks twice.
3. **Created** (`successor-created`). Exactly one new machine in the pool is
   tied to the operation. If there is none, or more than one could be ours,
   the operation is handed to an operator (see below).
4. **Ready** (`successor-ready`). The new node is Ready and schedulable, it
   joined after the request, its KubeNeuron agent registered after the request
   and reports its GPUs, and it offers at least the accelerators the old node
   had. When the old node's agent reported no devices, the agent's GPUs are
   not required, and the row says `is Ready and advertises the same
   accelerator capacity. Device health on it was not checked`. Until then the
   audit records `successor-waiting` with the reason.
5. **Cordon, drain, replace.** Only now is the old node cordoned and drained
   as the playbook says, and the replace step removes the old node, leaving
   the pool at its size before the request (`successor-replaced`).

Under `DryRun`, nothing is created and the pool is not read: the simulated
step carries the approval request's sentence with `the node's pool` in place
of `pool <pool>`.

**Timeout.** If the replacement is not ready within
`replacement.successorTimeout` of the request, the old node is left alone and
the step fails like any other, so the ladder escalates or stops. A
replacement that was created is cordoned and removed only if it runs nothing
but DaemonSet pods (`successor-released`); if other work has already been
scheduled on it, it is uncordoned and kept, and the incident records that the
pool is one node larger. KubeNeuron never evicts work to clean up. The same
release runs when the incident is resolved, rejected or abandoned during the
overlap. While the old node is gone, a replacement is never removed. A
replacement KubeNeuron keeps returns to service, also when an earlier attempt
to remove it had cordoned it. If the node of a replacement is still registered
ten minutes after the cloud accepted the removal of its machine, KubeNeuron
keeps it cordoned and tells an operator.

**Restarts and later approvals.** Under `Approval`, a controller restart
while the replacement is prepared returns the step to a new approval round.
The replacement already requested keeps coming up, but nothing is drained
without the new approval, and if the replacement is still not ready after
`replacement.successorTimeout` it is released as above. A replacement that
is ready stays, and is billed, while the incident waits for the approval of
its next step, until the incident ends.

**Transient errors.** A failed cloud or cluster call while the replacement
comes up is recorded (`successor-retrying`) and retried until
`replacement.successorTimeout`; it does not fail the step, since the request
may already have been accepted.

**What the replacement must offer** is recorded when the operation is
planned: each accelerator resource of the old node, at the larger of its
capacity and allocatable count, and the number of GPUs its agent last
registered, which the replacement's agent must register too. On a node with a
single accelerator resource that resource is also counted at no less than the
agent's number. A device that has fallen off the bus therefore still counts.
A node with no accelerators on record is held as unavailable before anything
is requested.

**No capacity.** If the pool has no capacity or quota for one more node,
KubeNeuron withdraws its request, and this step does not cordon or drain the
old node. When KubeNeuron can confirm that what it requested was removed, the
operation ends as `capacity-denied`. The incident's reason says what the cloud
refused; on GKE it names the quota and region that Compute Engine named. The
ladder then goes on as after any failed step. Where it ends, if no step of the
incident had acted on the node, the handover says that no step of the incident
changed the node, that KubeNeuron withdrew its request, and what the cloud
refused. If a machine appeared after the request, it says that KubeNeuron asked
the cloud to delete it and that the cloud may have billed it. On GKE it can add
that the refused request can leave the size GKE has on record for the node pool
above the pool's size, and it points to the `pool size` line of `kubeneuronctl
incidents show`. When KubeNeuron cannot confirm that what it requested was
removed, the replacement needs an operator, as described next.

**Needs an operator** (`successor-needs-operator`). KubeNeuron stops changing
the pool and records why when:

- the pool changed in a way that cannot be tied to this operation (no new
  machine, or more than one);
- the replacement runs work and was kept after a timeout;
- the pool's members changed before the replacement existed, so restoring
  its size could remove a node KubeNeuron did not create.

Once the hand-over is saved in the replacement's record, the incident waits
for a person (`NEEDS_HUMAN`) in the playbook that ran the replacement:
KubeNeuron starts no next playbook for it, also when
`on_failure.escalate_to` names one. While the workflow store refuses that
save, the step stays held and KubeNeuron tries the save again, once more on
the same or the next pass and after that about a minute after each try that
failed, or later when other calls that failed are waiting too. When the
refusal meets the step's own run, the step is held with
`the hand-over of the replacement to an operator is not saved yet`;
otherwise it keeps the held text it had. The hand-over that waits for the
save is kept in the controller's memory only: a controller that starts
before the save succeeds finds the replacement still open, follows it from
the cloud provider again, which can include new requests to the cloud
provider, and starts no next playbook from it.

Check the pool's size and members against the incident's record, remove what
is not needed, and resolve the incident.

**Billing and quota.** Add-first replacement creates one additional node in
the pool before the old node is drained. Your cloud provider bills both nodes
while they overlap, and the additional node needs quota. If the new node does
not become ready within `successorTimeout`, KubeNeuron removes it only when it
is the node this operation created and no workload runs on it. Otherwise the
pool stays one node larger until a person removes it, and the incident says
so.
The pool needs headroom for one more node in its size limit and in your quota
for that instance type. KubeNeuron shows only how long the overlap lasted, in
the incident and in the `kubeneuron_replacement_overlap_seconds` histogram
(labels `provider`, `pool`, `outcome`); what it costs depends on your
provider's rates.

In Automatic mode a replacement policy with `AddFirst` creates billed nodes
without a person approving each one.

### Verification after a replacement

The node that was replaced is gone, so its incident is verified on the node
that took its place. That node is found in one of three ways (the
`replacement_correlation` below):

- **Add-first:** the cloud operation named it. It is the node KubeNeuron
  accepted (`successor-ready`), and its name and UID must still be the ones
  that were accepted.
- **Remove-first:** before the delete, KubeNeuron records the old node's pool
  from its pool label (`eks.amazonaws.com/nodegroup`,
  `cloud.google.com/gke-nodepool` or `kubernetes.azure.com/agentpool`) and
  the UIDs of the pool's nodes (`replacement-pool`). Where the provider
  compared the pool's instances before and after the resize (GKE fixed-size
  and AKS fixed pools), the one new instance it found is the node
  (`resize-diff`). Otherwise (`pool`) a node is new when its UID is not in
  that set, so a node that comes back under the old name counts as new. It
  is accepted only if it is the only new node of the pool. If two or more
  nodes joined, for example during a scale-out, KubeNeuron cannot tell which
  one replaced the node, and it does not guess. Read from the code.

After the replacement removed the machine, the incident's fault can still be
reported for it: by its agent while the machine shuts down, by node health from
the last condition on its Node, or by an alert rule that looks back over a
window, which can fire even after the cloud deleted the Node. While the Node
read for such a report is still the removed machine's, by name and UID, the
report is recorded in the audit trail as `replaced-node-signal` and does not
fail the verification. A report that arrives after the cloud deleted the Node
is recorded the same way, as long as no Node exists under that name. A report
from a new Node under the same name, or for a Node that could not be read,
still counts as the fault coming back. Where the replacement machine takes the
name of the removed one, as can happen on GKE, an alert that still fires for
the removed machine after the new Node has registered therefore counts as the
fault coming back.

For two hours after the incident ended or went to NEEDS_HUMAN, such a report is
still recorded on it and opens no incident of its own, as long as the Node is
gone, or is still the removed machine's and is either not Ready or being
deleted. After that, or when that Node is Ready and is not being deleted, the
report opens an incident as usual.

The new node must be Ready and schedulable, and offer at least the
accelerators the incident covered. When the incident recorded none, because
the old node's agent does not inventory its vendor's devices, a remove-first
replacement compares the new node with the accelerator resources the old node
advertised, recorded with its pool before the delete. Which report is then expected follows the
accelerators the incident covered:

| Accelerator | What is confirmed |
|---|---|
| NVIDIA (`nvidia.com/...`) | a fresh agent report from the new node lists its GPUs, at least as many as the old node's agent reported, and does not call them not ready. A runtime that is not attested (no DCGM available to the agent, no runtime profile, or a GPU that cannot be reset on a virtualized instance) does not hold the new node: the old node gave no more |
| AWS Neuron (`aws.amazon.com/neuron...`) | a fresh agent report from the new node lists a device: device presence observed; runtime not attested |
| any other, or a pool whose nodes run no agent | no agent report exists for it, so KubeNeuron uses the node's Kubernetes readiness and advertised accelerator capacity; where the old node ran an agent, the new node's agent must have reported too |

The new node is not asked for more than the old one gave. When the old node's
agent never reported NVIDIA or AWS Neuron accelerators before the replacement
(no report from that node and no accelerators in its registration), for
example because the container runtime did not expose the devices to it, the
new node is checked by its Kubernetes readiness and advertised accelerator
capacity, and its agent must have been heard after the replacement. If the
new node's agent reports its devices anyway, they are checked as in the table;
a report that fails those checks does not hold the new node, which is then
checked by readiness and capacity as above.
An agent whose report a fault emptied had still reported, so the new node's
report is required. The `replaced-node-devices` audit row records, once per
node, what the old node's agent had reported and how many devices
(`device_count`); a replacement without that row, or without the count, is
checked as in the table with at least one device.

The resolution says in its first sentence how the node was found:
`Replaced by node <new>, named by the cloud operation.`, `Replaced by node
<new>, the only instance that joined pool <pool> during the resize.` or
`Node <new> is Ready. It was the only node that joined pool <pool> after the
removal.` Its
second sentence says what was confirmed, no more than the new node's report
says:

- `Fresh accelerator inventory and driver health observed.`: a ready report.
  On a node whose guest has no PCI reset for the device, the agent reports
  `degraded` even when DCGM discovery finds every GPU. The replacement
  therefore cannot produce this resolution on that node.
- `Accelerator inventory and driver probe observed; DCGM not available to the
  agent, device health not checked.`: the agent listed the devices and its
  node health probe through `nvidia-smi` passed in the same observation,
  including on a GPU that cannot be reset. The driver answered; that is not a
  statement that the GPU is healthy.
- `Accelerator inventory observed on the new node; DCGM not available to the
  agent, device health not checked.`: the agent listed the devices; no driver
  probe is on record.
- The same two with `runtime not attested` in place of `DCGM not available to
  the agent`, when DCGM answered but the runtime is not attested.
- `Device presence observed; runtime not attested.`, or `Verification used
  Kubernetes node readiness and advertised accelerator capacity.`

KubeNeuron verified the new node by readiness, advertised capacity and the
device inventory its agent reported; device health was not checked unless the
sentence says so. The same
text is in the RESOLVED notification. `kubeneuronctl incidents show` prints
the new node on a `replaced:` line. The audit entry records
`infrastructure_evidence: verified_replacement_node`, `replacement_node`,
`replacement_node_uid` and `replacement_correlation`:

| `replacement_correlation` | How the node was found |
|---|---|
| `successor` | the cloud operation that added the node returned its instance (add-first). |
| `resize-diff` | KubeNeuron compared the pool's members before the first change and after the resize finished; exactly one instance was new, and it is this node (remove-first on GKE fixed-size and AKS fixed pools). |
| `pool` | the only node that joined the pool after the removal; the instance was not identified separately. |

`resize-diff` has been exercised with simulated providers only. A GKE zonal
group or an AKS pool with more than 100 instances is not compared and stays
on `pool`; so does a
replacement whose resize added no instance or more than one. With
`resize-diff`, the audit entry also records `replacement_provider_id`.
The incident keeps its original target. `kubeneuronctl report` counts it as
recovered, and the degraded time ends when the new node is confirmed. This
says the node was confirmed, not that a workload resumed.

While verification waits, `kubeneuronctl incidents show` lists what it waits
for on a `verify-waiting` audit row, written again only when the reason
changes. If that evidence is not there by the verification deadline, the incident
goes to `NEEDS_HUMAN` with what is missing, for example:

- `No node joined pool <pool> after the removal.`
- `New node <new> is not Ready.`
- `No fresh accelerator report from new node <new>.`
- `New node <new> reports no accelerator devices.` (its report lists none)
- `New node <new> reports <k> of <n> accelerator devices.` (`<n>` is what the
  old node's agent reported)
- `New node <new> reports its accelerators not ready.` (the agent's reasons
  are in its report, `GET /api/v1/nodes/<new>/accelerators`)
- `Several nodes joined pool <pool> after the removal. KubeNeuron could not determine which one replaced the node.`

Such an incident is not counted as recovered, and no second replacement is
started.

## Authoring guidelines

1. **Every rung must leave the node safe on failure** — cordon before
   anything disruptive, and remember failure walks *up* the ladder, so the
   next rung inherits a cordoned, drained node.
2. **Put verification inside the playbook** and rely on the quiet window;
   a signal recurring during `VERIFYING` is your escalation trigger.
3. **Reserve approvals for irreversibility** (reboot, driver reinstall,
   RMA quarantine). Approval fatigue is a real failure mode.
4. **Tune cooldowns against your flap window** — the flap detector
   quarantines a (target, class) that reopens 3× in 24 h by default; a
   cooldown shorter than your typical recurrence just burns rungs.
5. **Test in dry-run**: `kubeneuronctl remediate <node> --class <class>`
   drives the exact ladder as audited no-ops.

### Cloud recovery availability

Cloud playbooks can be installed before `spec.cloud.provider` is configured:
this keeps detection and incident reporting available. The installation then
reports `CloudRecoveryAvailable=False`, reason `ProviderNotConfigured`.
Configuring a provider changes this condition to `Unknown`, not `True`: the
controller must still verify each incident's pinned node identity, permissions,
repair policy and replacement strategy before it can cordon or drain. A human
approval cannot override missing provider eligibility. Incident details show
the last recorded provider and policy assessments, including their timestamps;
these assessments are not promises of replacement capacity or recovery success.
