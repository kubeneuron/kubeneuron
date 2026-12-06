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

**Node recovery** uses the playbook and its own safety checks. Leaving
`replace-node`, `quarantine-node`, `evacuate-workloads` or `reboot-node` out
of a selected profile does not disable the corresponding node-level steps.

**Physical GPU reset** requires a `reset-device` entry. The schema also
accepts `restart-runtime`, `collect-diagnostics`, `verify-health` and the
four node-level action names above. These names describe capabilities used
in decisions and plans. Adding a name does not launch a playbook step.

While the selected profile allows none of the actions that the node's agent
reports, as with the empty list, **Readiness** shows a node whose report
matches the profile and is ready as `ObservedOnly` / `NoActionAllowed`, in
grey with **no GPU action allowed**, and its explanation names the profile.
This is checked in unit tests; it has not run on a live cluster.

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

For a reset, replace the empty list with the entry below. The agent must
also report a matching physical GPU with verified unpartitioned topology,
and the controller's execution and safety checks must pass.

```yaml
allowedActions:
  - action: reset-device
    scopes: [physical-device]
    requireVerifiedUnpartitionedTopology: true
```
