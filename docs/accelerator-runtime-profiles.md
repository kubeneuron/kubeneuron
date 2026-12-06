# Accelerator runtime profiles

KubeNeuron can observe GPU signals and replace a node without an
`AcceleratorRuntimeProfile`. A profile tells KubeNeuron which nodes share a
reviewed GPU configuration, which driver and DCGM client versions to expect,
how fresh the agent's report must be, and which GPU actions are allowed.
Selecting a node does not establish that it can reset a GPU or run a DCGM
diagnostic. Readiness also uses the evidence reported by its agent.

## Select a test worker

On a disposable kind cluster with the default installation named `kubeneuron`,
choose a worker from `kubectl get nodes`. With the port-forward and CLI token
from the [quickstart](quickstart.md), check its initial decision:

```sh
worker=<worker-name>
kubeneuronctl --server http://127.0.0.1:8080 readiness "$worker"
kubectl label node "$worker" kubeneuron.io/profile-demo=true
```

Apply this cluster-scoped profile. The digest and versions are sample values
for this exercise. On real nodes use the digest of the configuration you
reviewed and the versions of the installed driver and DCGM client. The empty
action list grants no physical GPU reset permission.

```sh
kubectl apply -f - <<'EOF_PROFILE'
apiVersion: kubeneuron.io/v1alpha1
kind: AcceleratorRuntimeProfile
metadata:
  name: kind-profile-demo
spec:
  kubeNeuronRef: kubeneuron
  vendor: nvidia
  nodeSelector:
    matchLabels:
      kubeneuron.io/profile-demo: "true"
  profileDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  driverVersion: "570.1"
  runtimeVersion: dcgm-4.1
  maxReportAge: 10m
  allowedActions: []
EOF_PROFILE
```

## Check Readiness

Check that the operator compiled the profile, then inspect the worker:

```sh
kubectl get acceleratorruntimeprofile kind-profile-demo -o yaml
kubeneuronctl --server http://127.0.0.1:8080 readiness "$worker"
```

Under `status.conditions`, look for `type: Ready`, `status: "True"` and
`reason: Compiled`. This condition tells you whether the operator compiled
the profile. For the worker's readiness decision, open **Readiness** in the
panel or use the single-node command above. In the v1.0.0-rc.3 CLI, the fleet
`kubeneuronctl readiness` table also has a `PROFILE` column.

On a CPU-only kind worker with the published rc.2 controller, the profile
reported `Ready=True` and `Compiled` while the worker's readiness remained
`Unknown` with `EvidenceStale`. In the v1.0.0-rc.3 controller code, a worker
whose agent reports no GPUs and whose node has no accelerator resources or
labels gets
`NotApplicable` with reason `NoAccelerators`: **Readiness** names the worker
under its table among the nodes with no GPUs detected, not as a row. This is
checked in unit tests and in kind. It has not run on a live cluster.

With the operator-managed NVIDIA agent, the first accelerator report arrives
only after the controller selects a profile for the node. Until then,
**Readiness** shows a GPU node whose agent registered its GPUs as
`ObservedOnly` / `ProfileMismatch`, with the grey **no runtime profile**
badge, and **Fleet** shows its topology in grey with **no runtime profile**.
Neither is a cause for attention: the **observed only** card stays grey
while every node observed only is one of these. The controller picks a
compiled profile up a little after the operator reports `Compiled`. If you still see this badge right after that,
check Readiness again. After a profile selects the node and before that
first report, Readiness shows `Unknown` / `EvidenceStale`, names the profile
in **Profile**, and says that the agent has not sent its first report yet.
The grey **observed only** card was checked in kind. The state before the
first report was checked in unit tests and has not run in kind or on a live cluster.

In kind with a simulated NVIDIA GPU, applying the example made
`kind-profile-demo` appear in **Profile** once the agent reported. Readiness
showed `Blocked` / `DriverUnsupported` and the action `review_runtime_profile`:
the reported driver version differed from `570.1` in the example.
Compare the reported versions with the versions you reviewed for the node.
This example was checked in kind and has not run on a live cluster.

Remove the test profile and its selector label when finished:

```sh
kubectl delete acceleratorruntimeprofile kind-profile-demo
kubectl label node "$worker" kubeneuron.io/profile-demo-
```

After cleanup, while the last GPU report was still fresh, the kind worker
showed `ObservedOnly` / `ProfileMismatch`, the grey **no runtime profile**
badge and a dash (—) in the **Profile** column. Readiness keeps that answer
once the report is old: the agent sends no report while no profile selects
its node, and its last report names the profile that selected the node
then. This is checked in unit tests and in kind. It has not run on a live
cluster.

## Allow actions on a GPU node

Without a working DCGM client the agent cannot attest the client version or
run a DCGM diagnostic. On a cloud GPU node without reset support, node
replacement can still be the recovery path. Adding a profile alone does
not give a node either capability.

Choose a selector that matches the intended nodes and set the three profile
values for the configuration you reviewed:

- `profileDigest` is an identifier you supply for the reviewed configuration,
  in the form `sha256:` followed by 64 lowercase hexadecimal digits. The
  controller sends it to the agent. When checking report identity, KubeNeuron
  compares the value in the report with the value in the selected profile.
  This comparison checks the identifier only.
- `driverVersion` is the NVIDIA driver version on the node. Read it with
  `nvidia-smi --query-gpu=driver_version --format=csv,noheader`. The GPUs
  on the node should report the same version.
- `runtimeVersion` identifies the DCGM client configured for the agent.
  Run that client's `--version` and use the form `dcgm-X.Y` (for example,
  `dcgm-4.1`). See [DCGM runtime attestation](operations.md#dcgm-runtime-attestation-required-for-gpu-resets)
  for client setup and the agent's check of the host engine.

**Quick and Extended DCGM diagnostics** need a matching profile and current
runtime evidence. Neither health check requires an `allowedActions` entry,
including `collect-diagnostics`. An empty list can therefore be used for
diagnostics. Extended also checks maintenance, elevated authorization and
disruption-budget approval.

**Node recovery** steps are checked against the same list. On a node that a
profile selects, a playbook step runs only when `allowedActions` has an entry
with the action the step needs, at scope `node`:

| Step action | Entry it needs |
|---|---|
| `Cordon` | `quarantine-node` |
| `Drain`, `EvictGPUWorkload` | `evacuate-workloads` |
| `QuiesceAcceleratorStack` | `restart-runtime` |
| `Reboot` | `reboot-node` |
| `RecycleNode`, `ReplaceNode` | `replace-node` |
| `agent.driver_reload` | `restart-runtime` |
| `agent.driver_reinstall` | `reboot-node` |
| `agent.run_script` | `reboot-node` |

The last three rows are actions of a playbook file. They can be used only in
an installation where the controller loads playbook files written by hand
(not managed by the operator); a GPUPlaybook has no such action. No profile
action describes a script, so a script step needs `reboot-node`.

Diagnostics, health verification, idle checks, notices and tickets, uncordon
and the restore of the accelerator stack need no entry. If the profile lacks
an entry that any step of the playbook needs, as with the empty list, the
playbook does not start: the incident goes to a person before the first step,
also when a next playbook is configured, and the node is not cordoned or
drained by this incident. The handover names the profile, the step and the
entry to add. If profiles of more than one vendor select the node, each of
them must have the entry. If the profile changes after the playbook started
and no longer allows a later step, that step is not run and the incident goes
to a person; the node stays as the earlier steps left it, and may be cordoned
or drained. If KubeNeuron cannot tell which profile applies (for example,
more than one profile of the same vendor selects the node, or the node list
cannot be read), the step waits, and the incident goes to a person after the
evidence deadline. A node that no profile
selects is not checked for these steps, and a dry-run incident is not
stopped.

**Physical GPU reset** requires a `reset-device` entry at scope
`physical-device`. The schema also accepts `collect-diagnostics` and
`verify-health`; no step needs them. An entry allows a step. It does not
launch one.

While the selected profile allows none of the GPU actions that the node's agent
reports, as with the empty list, **Readiness** shows a node whose report
matches the profile and is ready as `ObservedOnly` / `NoGPUActionAllowed`, in
grey with **no GPU action allowed**, and its explanation names the profile.
This is checked in unit tests; it has not run on a live cluster.

Readiness does not show the node-level steps (cordon, drain, reboot and the
others in the table above): those are checked when a playbook starts. A
profile with only node-level entries still shows `NoGPUActionAllowed` while its
cordon and drain steps run.

Where the profile has no `reset-device` entry, as with the empty list, a
playbook with a GPU reset step does not start on the node: the incident goes
to a person before the first step, and the node is not cordoned or drained.
If a fresh report from the node's agent already says that no GPU reset can
succeed there, KubeNeuron instead moves on to the next playbook, if any, as
on a cloud GPU node without reset support. A dry-run incident is not
stopped. See "A GPU reset needs a runtime profile that allows it" in the
[Operations guide](operations.md#resetting-a-gpu-means-stopping-nvidias-own-monitoring).
This is checked in unit tests, and was run once on a kind cluster without
NVIDIA GPUs with a profile that has `allowedActions: []`; it has not run on a
live cluster.

With the empty list no playbook with a repair step starts on the selected
nodes; playbooks without a repair step still run, and agent health checks are
not affected. To let the shipped recovery playbooks run there, use the
entries below. For a reset, add the `reset-device` entry as well.

```yaml
allowedActions:
  - action: quarantine-node
    scopes: [node]
  - action: evacuate-workloads
    scopes: [node]
  - action: reboot-node
    scopes: [node]
  - action: replace-node
    scopes: [node]
```

For a reset, the agent must also report a matching physical GPU with verified unpartitioned topology,
and the controller's execution and safety checks must pass.

```yaml
allowedActions:
  - action: reset-device
    scopes: [physical-device]
    requireVerifiedUnpartitionedTopology: true
```
