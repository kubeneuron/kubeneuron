# Production install (operator-managed Kubernetes)

The operator-managed path is the only supported authenticated deployment
shape. It requires Kubernetes **1.29+** (the CRDs use quantity CEL
functions); the integration harness pins and tests v1.33. Before applying
resources, `install.sh` reads the server version from the current kubectl
context. If the check fails, use `kubectl config current-context` to confirm
the target and `kubectl get --raw=/version` to check access to its API server.
For a first installation, follow the [Quickstart](quickstart.md) to install in
DryRun and open a test incident.

## Recovery policies installed by the script

On a fresh installation, `deploy/install.sh` selects `--policy-pack cloud`
and sets the installation's execution mode to `DryRun`. The default policies
use `Approval`. Five classes select the replacement playbook: `fell-off-bus`, `gpu-lost`, `ecc-dbe`, `nvlink` and `accelerator-fault`. `cloud-interruption` selects its own playbook, which sends a checkpoint warning and, after approval, cordons the node. The other bundled bindings select observation.

To choose a ladder for one class, edit its `GPURemediationPolicy`.
Set `spec.playbookRef` to the installation's observe, cloud-replace or
cloud-recycle playbook. The recycle ladder additionally requires
`spec.recycle.enabled: true` and escalates to replacement. None of the
providers shipped with KubeNeuron runs its recycle: on AWS the recycle
playbook is skipped or held before its cordon, and on GKE and AKS the
operator rejects it. The default
replacement strategy is `AddFirst`, which needs a provider that can prepare
a replacement first: today, AWS on a single-zone EKS managed node group
whose size is declared fixed, Azure on a fixed-size AKS node pool and GCP on
a fixed-size GKE Standard node pool in one zone. All three are experimental.
Add-first completed on a live cluster on each of them; how often, and on
which nodes, is listed in the
[live cloud evidence table](reference-capabilities.md#live-cloud-evidence).
With `replacement.successorZone: AnyPoolZone`, add-first also supports fixed-size multi-zone EKS and AKS pools. This placement was tested with simulated providers only; on AKS, until the successor is created.
Start in DryRun. Elsewhere,
an incident whose ladder includes replacement stays in `EVALUATING` before the step it has reached, normally the cordon. Its
audit records `recovery-unavailable` and explains that the provider lacks
add-first and the policy has not selected remove-first. See
[Add-first replacement](playbook-authoring.md#add-first-replacement). Check the installation's
`CloudRecoveryAvailable` condition for provider configuration and the
incident for the eligibility decision on its node.

A repeat install preserves edited policies and reports missing cloud pack
objects. It adds the policies that the installation's pack gained since the
installation was created, and says so; a policy you deleted stays deleted.
The annotation `kubeneuron.io/policy-pack-revision` of the `KubeNeuron`
object records the pack revision the installation has. On a fresh installation, `--policy-pack bare-metal-alpha` explicitly
selects the node-level pack (Alpha, not validated on real hardware). See [Bare metal (alpha)](bare-metal.md) for its
prerequisites and hardware validation status.

## Nodes without GPUs for the operator and the controller

With the default observability stack, allow room across untainted, non-GPU
nodes for six Pods: one each for the operator, controller, Grafana, metrics
store, metrics rules and OpenTelemetry Collector. With PostgreSQL as the workflow
store, the controller runs two Pods, bringing the total to seven before counting
agents. The agent DaemonSet also
runs one Pod on each eligible node, including these nodes. Leave room for
one more operator Pod during a rolling upgrade.

On a cluster where every node has a GPU, run install.sh with
`--allow-gpu-nodes`.
If every node has a GPU label, install.sh stops before it applies anything
unless you pass `--allow-gpu-nodes` or this KubeNeuron already has
`spec.controller.allowGPUNodes: true`.
With the flag it applies the operator without its `affinity` and sets
`spec.controller.allowGPUNodes: true`, and a later run for the same
KubeNeuron keeps both, also without the flag. A run for another KubeNeuron
does not take the setting from this one: without the flag its controller is
kept off GPU nodes, and where every node has a GPU label that run stops.
Where a node without a GPU label exists, such a run applies the operator,
which the installations share, without its `affinity` while any KubeNeuron
of the cluster has `spec.controller.allowGPUNodes: true`, and names those
resources; when none has it, the run applies the operator with its
`affinity`. If
install.sh cannot read the KubeNeuron resources or the operator
Deployment for this, it stops before it applies anything. The chart and
the install manifest do not read the KubeNeuron resources: with them the
operator has the `affinity` you install it with.
With GPU nodes allowed, the kubelet of a GPU node that runs the operator or
the controller holds their rights; see
[Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run).
With the chart or the manifest, set
`spec.controller.allowGPUNodes: true` and install the chart with
`--set affinity=null`, or remove the `affinity` from the operator Deployment
of the install manifest. Otherwise the operator, the controller and the
managed observability Pods stay `Pending`: they do not run on GPU nodes,
labelled `nvidia.com/gpu.present=true`, `nvidia.com/gpu=true`, `cloud.google.com/gke-accelerator`, `eks.amazonaws.com/instance-gpu-count`, `neuron.amazonaws.com/present=true` or `karpenter.azure.com/sku-gpu-manufacturer`, only the agent does. The installation is not
`Ready` while the controller Pod is `Pending`, and an observability
condition such as `ObservabilityStoreReady` is `False` with reason
`Unschedulable` and says what to set.

Elsewhere the cluster needs at least one node without a GPU for them,
preferably a node pool for system workloads: the node that runs a Pod holds
its rights, see
[Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run).
If the operator Pod cannot be scheduled, for example because the nodes
without a GPU have taints it does not tolerate, install.sh prints the
scheduler's message instead of waiting without one.

On AKS, a GPU node of a node pool on which nothing has set
`nvidia.com/gpu.present=true` is not excluded. In our checks in November
2026, a GPU node created by AKS node auto-provisioning had neither
`kubernetes.azure.com/accelerator` nor `nvidia.com/gpu.present=true`, and no
taint. KubeNeuron keeps these Pods off nodes with the label
`karpenter.azure.com/sku-gpu-manufacturer`, which we saw on such a node; a
CPU node of node auto-provisioning did not have this label. install.sh warns
about the AKS GPU nodes with the label `kubernetes.azure.com/accelerator`, or
`karpenter.azure.com/sku-gpu-name` on nodes of node auto-provisioning, that
the rule does not exclude, exist when it runs and have no `NoSchedule` or
`NoExecute` taint, and continues; a GPU node without either label is not
listed. Taints that Kubernetes or Karpenter set themselves, as on a cordoned
node, and `node.cilium.io/agent-not-ready`, which a node has until Cilium
runs on it, do not count. Put a taint on your GPU node pools. For an
existing pool, Microsoft documents `az aks nodepool update` with
`--node-taints`, for example `sku=gpu:NoSchedule`, in
[Use node taints in an Azure Kubernetes Service (AKS) cluster](https://learn.microsoft.com/en-us/azure/aks/use-node-taints).
GPU workloads in the pool then need a toleration for that taint, and so do
the agents, in `spec.agent.tolerations`; install.sh sets one that tolerates
every taint.

## Kernel log from the node's journal

With node-level actions disabled, the agent has no access to `/dev/kmsg`.
It reads kernel fault records from the node's systemd journal instead
(experimental). The agent has read-only access to the node's systemd
journal directories. It reads only kernel entries (`_TRANSPORT=kernel`),
matches them against its fault patterns and sends only the classified
event to the controller. It does not store, forward or log journal
entries, and does not read entries of other transports.

When the journal is disabled or unavailable and node-level actions are disabled, numeric NVIDIA XIDs depend on a reachable DCGM hostengine exposing field 230. The shipped exporter profile omits that field. Polling its last value can miss repeated identical XIDs. Without the hostengine, numeric XIDs are unavailable.

The agent mounts one journal directory per node, `/var/log/journal` or
`/run/log/journal`. The controller picks it from the node's OS image and
records the choice in the node label `kubeneuron.io/journal-dir` (`var` or
`run`). It sets the label only on accelerator nodes where the agent runs,
and changes it only on nodes that the installation's
`spec.agent.nodeSelector` matches, so installations with their agents on
separate node pools keep to their own nodes. Installations whose agents
share a node are not supported: their agents share the node's state
directory.
The agent DaemonSets are `<name>-agent` (no journal mount, for nodes
without the label), `<name>-agent-detect-journal-var` and
`<name>-agent-detect-journal-run`; each node runs exactly one of them. When the controller labels a node, its agent Pod moves to the matching journal DaemonSet. Its spool and cursors stay in `/var/lib/kube-neuron`. Scripts that wait for agent rollouts should select all three with `app.kubernetes.io/instance=<name>,kubeneuron.io/agent=true`. A
node whose OS image is not in the table keeps `<name>-agent`, and its
kernel log source reads `os-image-not-recognized` in `kubeneuronctl health`.
If the journal Pod cannot start within three minutes, the controller
removes the label (`journal-mount-failed`) and tries again after an hour or
after the node's OS image or your override changes. See the
[capability matrix](reference-capabilities.md#kernel-log-from-the-journal)
for which OS images were checked.

In every mode, including `DryRun`, KubeNeuron adds one label,
`kubeneuron.io/journal-dir`, to accelerator nodes to choose the agent's
journal mount. It runs no recovery action. Set
`spec.agent.kernelLog.journal.enabled: false` to remove the label and the
mount.

For an image the table does not know, set the directory by node selector;
the first matching override wins, and `none` mounts nothing. Choose `var`
when `/var/log/journal` exists on the node, and `run` when the node keeps its
journal only under `/run/log/journal`:

```yaml
spec:
  agent:
    kernelLog:
      journal:
        nodeOverrides:
          - nodeSelector: {node.kubernetes.io/instance-type: p5.48xlarge}
            dir: var
```

`deploy/install.sh --uninstall` removes the label when no other
installation remains in the cluster. It looks for other installations again
before it changes each Node. If one of these later checks finds one, or
cannot read the installations, it removes no further label and prints that
it stopped. If it cannot confirm that the label was removed from a Node
after two attempts, the uninstall stops at that step with an error. An
installation that is created while the
uninstall runs can still have the label removed from a Node; its controller
sets the label again in its next pass that succeeds, while it still chooses
a journal directory for the node. Until then the node can change to an agent
Pod without the journal mount, and a kernel fault that is recorded only in
the journal can be reported late or missed. Removing the label does not
change the journal on the host. After an uninstall with Helm or by
hand, remove it yourself, and only when no KubeNeuron installation in the
cluster still uses the label:

```sh
kubectl label nodes --all kubeneuron.io/journal-dir-
```

## DCGM client

DCGM is not bundled in the agent image. The agent uses the narrower
`nvidia-smi` health source unless a working `dcgmi` client is provided.
Without DCGM runtime attestation, accelerator readiness stays degraded and
a GPU reset remains blocked; a node reboot does not need the attestation (see
[DCGM runtime attestation](operations.md#dcgm-runtime-attestation-required-for-gpu-resets)).
KubeNeuron does not install the client:
install it on the node yourself and set `hostTooling.dcgmiPath` to its path.

## Allow node-level actions on a cloud cluster

A fresh installation selects the cloud recovery pack, which replaces nodes
through the provider's API, and node-level actions stay off. A reboot through
the node agent, a GPU reset and DCGM diagnostics are node-level actions. They
need two permissions:

- the operator's, for every installation in the cluster:
  `--allow-node-level-actions` of `deploy/install.sh`;
- the installation's: `spec.safety.nodeLevelActions: true`.

```sh
./deploy/install.sh --version <version> --allow-node-level-actions
```

The flag adds `--allow-node-level-actions=true` to the operator's Deployment
and changes nothing else: the installation's spec, its policy pack and its
execution mode stay as they are. A re-run without the flag keeps the
permission. With Helm, set `operator.allowNodeLevelActions=true` instead.
The installer's summary says what the operator allows and what the
installation asks for.

Then turn node-level actions on for the installation and set its host
tooling in one edit:

```sh
kubectl patch kubeneuron kubeneuron --type merge -p '{"spec": {
  "safety": {"nodeLevelActions": true},
  "agent": {"nodeSelector": {"eks.amazonaws.com/nodegroup": "gpu"},
            "hostTooling": {"binDir": "/usr/bin", "libDirs": ["/usr/lib64"]}}}}'
```

Set them together: with node-level actions the agent runs privileged and
reads NVIDIA GPUs only through the host tooling, so without it the agents
report no NVIDIA GPUs and `GPUVisibility` turns `False` with reason
`HostToolingNotConfigured`. The paths above are the ones the EKS run below
used on the Amazon EKS Amazon Linux 2023 NVIDIA AMI with a Tesla T4; for
other node images see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).

On the GKE cluster in our run, the GPU node lacked the `nvidia.com/gpu.present`
label. On a fresh install the installer said that host tooling is not set and
named that label. Seen once on a GKE cluster with one NVIDIA T4. Where the
installer cannot read the nodes, it names the label it looks for; that case
was checked with installer tests against a stand-in for kubectl and has not
run on a live cluster. Set `spec.agent.hostTooling` for the node image
when enabling node-level actions.

The `nodeSelector` is not needed with these paths, which exist on every
node: an agent on a node without an NVIDIA GPU starts without GPUs. It keeps
the agents on the GPU nodes, here the EKS managed node group `gpu`. It is
needed where `binDir` or `libDirs` exist only on the nodes with NVIDIA GPUs:
an agent Pod does not start on a node that lacks a directory it mounts, and
the installation stops being Ready. For DCGM, add `dcgmiPath` and
`dcgmEndpoint` (see [DCGM client](#dcgm-client)).

On a running installation, the alert `KubeNeuronAgentDown` can keep firing
for about an hour after the selector removes the agent from a node. If you
route the alert to receivers of your own, expect it there. Seen on a kind
cluster.

Once the controller has loaded the new selector, such a node opens no
`agent-down` incident. While the change is taking effect, an alert can still
open one; KubeNeuron sends the usual notification, then closes the incident
once it sees that the selector excludes the node, and sends the closing
notification. Read from the code.
An incident opened and closed this way was seen once on an EKS cluster with
one NVIDIA T4, on a node whose agent had stopped reporting before the
selector changed.

Recovery policies still decide which actions run, and the execution mode
still applies: in `DryRun` no node action is performed. The controller
still sets the agent data mark, an annotation on the Node object of each
node with an agent Pod; see [Uninstall](uninstall.md). Quick and Extended
health checks run only with `spec.safety.executionMode: Enabled`; see
[`kubeneuronctl health-check`](reference-cli.md).

What has run on a live cluster: a reboot through the node agent, with
approval, with these permissions and host tooling, run once on an EKS cluster
with one NVIDIA T4. A Quick health check through the agent's DCGM client ran once on an EKS cluster with one NVIDIA T4. Extended health checks and GPU reset have not run on a
live cluster.

### Take the operator permission back

The installer does not take the permission back, because the operator is
shared by every installation in the cluster; it refuses
`--allow-node-level-actions=false`. First, on each installation that uses
node-level actions, turn them off and remove its host tooling in one edit:

```sh
kubectl patch kubeneuron kubeneuron --type merge -p '{"spec": {
  "safety": {"nodeLevelActions": false}, "agent": {"hostTooling": null}}}'
```

Without node-level actions the agent does not mount `spec.agent.hostTooling`;
an adapter's own `hostTooling` keeps its read-only bin and lib mounts, without
devices. If
`spec.agent.hostTooling` stays set, the message of `NodeLevelActionsAllowed`
(reason `InstallationOptInRequired`) keeps saying that the host tooling waits
for node-level actions. Seen on a kind cluster. Then remove
`--allow-node-level-actions=true` from the arguments of the `operator`
container:

```sh
kubectl -n kube-neuron edit deployment kubeneuron-operator
```

With Helm, set `operator.allowNodeLevelActions=false`. A later run of
`deploy/install.sh` keeps the permission off unless it is given
`--allow-node-level-actions`, or `--policy-pack bare-metal-alpha` for an
installation that does not exist yet, which turns it on and says so. An installation that still asks for node-level
actions then reports `NodeLevelActionsAllowed` `False` with reason
`OperatorPermissionRequired`, and its node-level playbooks fall back to
observation.

## 0. Dependencies (separately owned)

Install and verify the version-pinned dependency profile first — GPU
Operator (supplies dcgm-exporter) and the VictoriaMetrics operator —
following
[`deploy/kubernetes/dependencies/`](https://github.com/kubeneuron/kubeneuron/tree/main/deploy/kubernetes/dependencies).
The metrics path of KubeNeuron's own components can instead be run by the
operator; see [Metrics path](#metrics-path-specobservability).

### Metrics path (`spec.observability`)

`spec.observability.collector` and `spec.observability.store` each take
`mode: Managed | External | Disabled`; a block left out is `Disabled`.

| | Managed | External | Disabled |
|---|---|---|---|
| `collector` | the operator runs an OpenTelemetry Collector (`otel/opentelemetry-collector-k8s`) as `<name>-otel-collector`; the controller and agents export OTLP/HTTP to it | the controller and agents export to `endpoint` | nothing is exported |
| `store` | the operator runs single-node VictoriaMetrics as `<name>-metrics-store` on a PersistentVolumeClaim, and vmalert as `<name>-metrics-rules` for its recording rules | the collector exports to `endpoint` | the collector drops what it receives |
| `grafana` | the operator runs Grafana as `<name>-grafana` with the store as its datasource and the dashboards provisioned | you run your own Grafana and load `deploy/grafana/*.json` into it; `endpoint` is required, accepted and not read: KubeNeuron does not call it or link to it | no Grafana |

- **An external store must accept OTLP over HTTP**: VictoriaMetrics
  (`http://<host>:8428/opentelemetry`) or Prometheus started with
  `--web.enable-otlp-receiver` (`http://<host>:9090/api/v1/otlp`). Prometheus
  remote-write is not supported. Each series carries the resource attributes
  `k8s.namespace.name`, `kubeneuron.installation` and `k8s.node.name` (no
  names of your pods, jobs or namespaces); VictoriaMetrics stores them as
  labels, Prometheus only those listed in
  `otlp.promote_resource_attributes`.
- **Credentials never go in the URL.** `authorizationSecretRef` names a
  Secret key in the installation namespace whose value is the whole
  `Authorization` header, for example `Bearer <token>`. With an `External`
  collector, the controller and the agents send the value as written, without
  white space or a line break at its ends. With an empty value, a value of
  only white space, or a line break inside the value, they do not export, and
  their log line `OTLP metrics export disabled: could not start` names the
  variable `KUBENEURON_OTLP_AUTHORIZATION`, not the value. A running Pod
  keeps the value it started with: after you change the
  Secret, restart the controller and the agents.
- **The store credential.** With an `External` store and a Managed
  collector, the collector reads the value of
  `spec.observability.store.authorizationSecretRef` from a file mounted from
  the Secret and sends it as written, without white space and line breaks at
  its ends. After you change the Secret, the running collector uses the new
  value without a restart. With a line break inside the value the collector
  delivers nothing to the store, and its log has a line with
  `invalid header field value` that does not hold the value. With an empty
  value or a value of only white space the collector stops when it starts
  and sends nothing; its log says that the credentials file `is empty`.
- **Whether the store accepts the metrics.** With an `External` store and a
  Managed collector, the condition `ObservabilityStoreReady` says whether
  the store accepts what the collector sends: `True`, `False` with reason
  `NotDelivering`, or `Unknown` while the operator has no answer, as after
  an installation, an upgrade to this version or a change of the spec that
  replaces the collector's Pod. The reasons are in
  [Observability](observability.md#whether-an-external-store-accepts-the-metrics).
  With an `External` collector the operator does not check the store.
- **An external collector with a Managed store is rejected**: the external
  collector decides where metrics go. With an external collector the
  store's `endpoint` is not used.
- **The Managed store has no backup.** Its claim (`storage.size`, default
  `20Gi`; `storage.storageClassName`; `retention`, default `30d`) survives a
  switch to External or Disabled and the deletion of the installation: the
  operator never deletes it; delete it by hand. After the installation is
  deleted, the claim still holds the metrics of its `retention` period,
  including node names. To erase them:
  `kubectl delete pvc <name>-metrics-store -n <namespace>`, where `<name>` is
  the KubeNeuron resource and `<namespace>` its `spec.namespace`. Until the
  claim is Bound, `ObservabilityStoreReady` is `False` with reason
  `StoragePending`. `storage.ephemeral: true` uses an emptyDir instead and
  loses the data with the pod.
- **The Managed store has no authentication.** It is a ClusterIP Service
  behind a NetworkPolicy that admits only the collector, the recording
  rules evaluator and Grafana; where NetworkPolicy is not enforced, the
  store is reachable inside the cluster without authentication.
- **The Managed store comes with its rules.** A vmalert
  (`<name>-metrics-rules`) evaluates
  `configs/vmalert/gpu-recording-rules.yaml` against the store and writes
  the `kubeneuron_gpu_*` series the dashboards read back into it.
  `ObservabilityRulesReady` reports it. **With an External store the
  recording rules are yours to run**: load that file into the rule
  evaluator of your Prometheus or VictoriaMetrics (the file is plain PromQL,
  see [observability](observability.md)), or the GPU dashboards stay empty.
- **The Managed store detects the faults that reach KubeNeuron on NVIDIA
  only as metric alerts.** The same vmalert evaluates
  `configs/vmalert/gpu-alert-rules.yaml` and sends what fires to the
  controller (`/api/v1/webhooks/vmalert`, the Alertmanager API v2 body),
  with the webhook token from `notifications.webhookToken` as a bearer
  header read from a file, never in the URL; no Alertmanager is installed,
  and `spec.observability.alertmanager` is optional (absent means none).
  The six classes, with the thresholds of the dependency profile:

  | Class | Alert | Fires when |
  |---|---|---|
  | `thermal` | `GpuThermalThrottle`, `GpuTempCritical` | HW slowdown or thermal throttle for 10m; temperature above 88 °C for 5m |
  | `power` | `GpuPowerBrake` | HW power brake for 10m |
  | `row-remap-budget` | `GpuRemappedRowsHigh` | 8 or more uncorrectable remapped rows for 10m |
  | `pcie` | `GpuPcieReplayHigh` | more than 1000 PCIe replays in an hour |
  | `exporter-down` | `GpuExporterDown` | dcgm-exporter `up` is 0, or the node's GPU series stopped arriving, for 5m |
  | `agent-down` | `KubeNeuronAgentDown` | the node's agent series stopped arriving, for 3m |

  **`exporter-down` and `agent-down` never start an action**: they say
  that data stopped arriving, not that a GPU failed, so the controller only
  records and notifies them, in every mode and whatever policy binds them.
  A node removed by a scale-down or replaced under the same name opens
  neither, though its series stay "seen in the last hour" for a while.
  The alert expressions aggregate to the node and GPU, so the workload
  labels never reach an alert, also with `keepWorkloadLabels: true`.
  vmalert reaches nothing but DNS, the store and the controller Pods on
  ports 8080 and 8090 (with a PostgreSQL workflow store the controller
  Service's port 8080 leads to 8090, otherwise to 8080);
  with `tls.publicServerSecretRef` it speaks https and verifies the
  controller with that Secret's `ca.crt`. The operator copies the PEM
  certificates in `ca.crt`, and nothing else, into the ConfigMap
  `<name>-metrics-rules-ca`, and vmalert reads only that copy, not the
  Secret, which also holds the private key; a new `ca.crt` restarts vmalert.
  Without a certificate in `ca.crt` there,
  `AlertDetectionConfigured` is `False` with reason
  `NotifierCAUnavailable`: add the CA that signed `tls.crt` under that key.
  Without a Managed Collector nothing writes into the Managed store, and
  `AlertDetectionConfigured` is `False` with reason `NoCollector`.
  Otherwise it is `True` once vmalert is available.
  **With an External store the alert rules are yours to run** against your
  store, pointed at the controller webhook. `AlertDetectionConfigured` is
  `False` with reason `ExternalStore` until the controller accepts the first
  alert, then `True` with reason `AlertReceived` and the time it arrived.
- The collector's NetworkPolicy admits OTLP from the installation's
  controller and agents and from the operator. For an external store it
  allows egress to the store's port on any address, since a NetworkPolicy
  cannot name a host, and it admits the operator alone on port 8888, where
  the operator reads the collector's delivery counters.
- **GPU metrics from the dcgm-exporter already in the cluster.** A Managed
  collector scrapes dcgm-exporter, for example the one GPU Operator
  installs. **KubeNeuron does not install dcgm-exporter**; without one there
  are no GPU metrics. The operator looks for the Service
  `collector.dcgmExporter.serviceName` (default `nvidia-dcgm-exporter`) in
  `collector.dcgmExporter.namespace` or, with no namespace, in each
  namespace of its `--dcgm-exporter-namespaces` flag (Helm value
  `dcgmExporterNamespaces`), by default `gpu-operator`. It looks nowhere
  else. In each of them it needs the RoleBinding
  `kubeneuron-operator-dcgm-exporter`, which lets it read Services and Pods
  there, and nothing else. install.sh adds each namespace where it finds a
  dcgm-exporter Service and makes the binding there. The Helm chart makes
  the binding in each namespace of the value that exists when you run
  `helm install` or `helm upgrade`. The install manifest has none, as the
  namespace may not exist yet: create it once dcgm-exporter runs.

  ```sh
  kubectl -n gpu-operator create rolebinding kubeneuron-operator-dcgm-exporter \
    --clusterrole=kubeneuron-operator-dcgm-exporter --serviceaccount=kube-neuron:kubeneuron-operator
  ```

  For dcgm-exporter in another namespace, create the binding there too and
  set the flag to all the namespaces, comma-separated, here for
  `monitoring`:

  ```sh
  kubectl -n monitoring create rolebinding kubeneuron-operator-dcgm-exporter \
    --clusterrole=kubeneuron-operator-dcgm-exporter --serviceaccount=kube-neuron:kubeneuron-operator
  kubectl -n kube-neuron patch deployment kubeneuron-operator --type=json -p '[
    {"op": "test", "path": "/spec/template/spec/containers/0/args/5", "value": "--dcgm-exporter-namespaces=gpu-operator"},
    {"op": "replace", "path": "/spec/template/spec/containers/0/args/5", "value": "--dcgm-exporter-namespaces=gpu-operator,monitoring"}]'
  ```

  The patch changes nothing and fails unless the flag is
  `--dcgm-exporter-namespaces=gpu-operator`, as the manifest sets it; if you
  changed it before, put its value in the `test` line. Applying the manifest
  again sets the flag back to `gpu-operator`.

  It scrapes the Ready pods behind the Service's
  `gpu-metrics` port (job `dcgm-exporter`, every 30 seconds, 10-second
  timeout, at most 5000 samples a pod per scrape); a host-network exporter
  is scraped on its node's address. The series travel over OTLP, so in the
  store `job` arrives as `service.name="dcgm-exporter"` and `instance` as
  `service.instance.id`; write your own rules against those.
- **Target updates are not immediate.** The pods are looked up again every
  two minutes and written to a ConfigMap the collector reads without
  restarting; the kubelet takes up to another minute or two to refresh the
  mounted file, and the collector rereads it every minute. A new GPU node
  is scraped within about five minutes.
- Series carry `node`, `gpu_uuid`, `gpu_model` and `kubeneuron.installation`,
  plus `node_pool` and `mig_profile` where they exist, the same labels as
  the dependency profile's vmagent job. **The `pod`, `namespace`,
  `container` and `pod_uid` labels that dcgm-exporter adds for the workload
  holding a GPU are dropped before anything is stored**;
  `keepWorkloadLabels: true` keeps them, and then the store holds the names
  of your workloads. Any other label you enable in dcgm-exporter itself is
  stored as the exporter sends it; KubeNeuron does not filter it.
- `ObservabilityGPUMetricsReady` reports what is scraped, `NotFound` when
  there is no such Service where the operator looked, `NoReadyPods` when it
  has no Ready pods, and `NamespaceNotPermitted` when
  `collector.dcgmExporter.namespace` is not one of the namespaces where the
  operator may look.
  `dcgmExporter.scrape: false` turns scraping off. **If you already scrape
  dcgm-exporter into the store you point KubeNeuron at, set
  `scrape: false`**, or every GPU series is stored twice.
- The collector's NetworkPolicy lets it reach only the exporter pods on
  that port (by the node's address for a host-network exporter); a
  NetworkPolicy in the exporter's namespace must admit it as well.
- The four images (collector, store, vmalert, Grafana) are pinned by digest
  in the operator (override with the operator flags
  `--otel-collector-image`, `--metrics-store-image`, `--metrics-rules-image`
  and `--grafana-image`, for a mirror; neither the Helm chart nor install.sh
  sets them, so add them to the arguments of the operator Deployment) and in
  `deploy/kubernetes/dependencies/versions.lock.yaml`; they are pulled from
  their publishers, not redistributed by KubeNeuron. With a store credential
  set, a collector image of your own must include the `headers_setter`
  extension with its setting `value_file`; without it the collector stops
  when it starts. With an `External` store, a collector image of your own
  must also take the settings the operator writes for the collector's own
  metrics and report the delivery counters. An image that rejects the
  settings does not start; with an image that starts and does not report
  the counters, `ObservabilityStoreReady` is `Unknown` with reason
  `DeliveryUnknown`. Tried locally with `otel/opentelemetry-collector-k8s`,
  without a store credential: 0.110.0, 0.135.0, 0.140.0 and 0.143.0 rejected
  the configuration and did not start; 0.144.0, 0.147.0 and 0.155.0 started
  and did not report the counters; 0.165.0, the pinned version, reports
  them. The versions between 0.155.0 and 0.165.0 were not tried. With a
  Grafana data source credential set, a Grafana image
  of your own must have `/bin/sh` and `/run.sh`; without them Grafana does
  not start.
- **A Managed Grafana installs Grafana (AGPL-3.0), unmodified, pulled from
  Docker Hub (`grafana/grafana`).** It needs a Managed or External store and shows
  the six boards from `deploy/grafana` with the store as a read-only
  datasource. With an External store set `grafana.datasource.url` to the
  store's query address (`http://<host>:8428` for VictoriaMetrics,
  `http://<host>:9090` for Prometheus) and, if it needs one,
  `grafana.datasource.authorizationSecretRef` to a Secret key holding the
  whole `Authorization` header; Grafana sends it as a header, never in the
  URL, as written and without white space and line breaks at its ends. With
  this credential set, Grafana starts through a short script that reads the
  value from a file mounted from the Secret. Grafana keeps the value it
  started with: after you change the Secret, run
  `kubectl rollout restart deployment/<name>-grafana -n <namespace>`. With a
  line break inside the value the queries of the boards fail and nothing is
  sent to the store; no line of KubeNeuron's reports this case, you see it
  as failed queries in Grafana. With an empty value or a value of only white
  space Grafana does not start, and its log says `KubeNeuron: the data
  source credential in /etc/grafana/datasource/authorization is empty or
  cannot be read`. `ObservabilityGrafanaReady` reports the Deployment.
- **It is reachable only from inside the installation namespace**: a
  ClusterIP Service behind a NetworkPolicy that admits port 3000 from that
  namespace alone. With a Managed store Grafana reaches nothing but DNS
  and the store; with an External store, egress is open on the datasource
  port to any address, because the store's address cannot be named in the
  policy.
  Open it with `kubectl port-forward svc/<name>-grafana 3000:3000 -n <namespace>`.
  In another terminal, run the command below to display the Grafana password
  and use it to sign in as `admin`. Substitute your Secret name and namespace
  if they differ from the installer defaults.

  ```sh
  (
    password=$(kubectl -n kube-neuron get secret kubeneuron-grafana-admin \
      -o jsonpath='{.data.admin-password}') || exit 1
    if [ -z "$password" ]; then
      echo 'The Grafana Secret has no admin-password value.' >&2
      exit 1
    fi
    printf '%s' "$password" | base64 -d
  )
  ```

- **Anonymous access, sign-up, snapshots, public dashboards, the plugin
  catalogue, usage reporting and update checks are off.** Boards edited in
  the UI are not kept: Grafana runs on an emptyDir and the provisioned
  boards win on restart.
- **The admin account stays in the cluster.** The operator generates the
  password once into the Secret `<name>-grafana-admin`, which belongs to the
  installation and is deleted with it; switching Grafana to Disabled
  removes Grafana but keeps the Secret until then. A password you put in
  the Secret yourself is not overwritten; restart the Deployment
  (`kubectl rollout restart deployment/<name>-grafana -n <namespace>`) to
  apply it.
- `spec.observability.victoriaMetrics` is deprecated and is not a metrics
  destination: the collector never sends to it, and `ObservabilityStoreReady`
  says so until `store` is set. Set together with `store`, the installation
  is rejected.

## 1. CRDs and operator

Without a source checkout, follow the [quickstart](quickstart.md) to install
from release artifacts. For a manual installation, run the following commands
from the root of the source tree for your release.

```sh
kubectl apply -k config/default
kubectl get crd | grep kubeneuron.io   # eight CRDs Established
kubectl -n kube-neuron get deployment kubeneuron-operator
```

On Kubernetes 1.30 or later, also apply the ValidatingAdmissionPolicy
`kubeneuron-operator-grants` and its binding:

```sh
kubectl apply -k config/admission
```

With them the API server refuses some bindings and Secrets that the
operator's ServiceAccount asks for. The paragraph on the operator's rights
in [Data and privacy](data-and-privacy.md#connections) says which, and what
the policy does not check. The file is written for the operator
`kubeneuron-operator` in the namespace `kube-neuron`. Kubernetes 1.29 does
not have this kind of object, and the command fails there. install.sh
applies the policy by itself.

The install also creates two cluster-scoped ClusterRoles,
`kubeneuron-role-diagnostics-extended` and
`kubeneuron-role-disruption-budget-approver`. They are bound to nobody and
grant nothing until you bind them; see
[Roles for Extended health checks and autonomy approvals](operations.md#roles-for-extended-health-checks-and-autonomy-approvals).

!!! tip "One-command install"
    [`deploy/install.sh`](https://github.com/kubeneuron/kubeneuron/blob/main/deploy/install.sh)
    (also attached to every release as `install-vX.Y.Z.sh`) performs the
    whole procedure below in one run: CRDs + operator, generated tokens
    and a panel admin password, a starter configuration in DryRun (it includes Approval policies that act only after you enable execution), and
    a readiness wait — then prints how to access the panel. See [Signing in to the panel](operations.md#signing-in-to-the-panel).
    `--admin USER` names the panel user it creates (default `admin`;
    `--admin ""` creates none), and `--manifest FILE` applies an install
    manifest you downloaded earlier instead of downloading one. It does not
    generate TLS material; the operator issues that itself. It is the fastest path to a working
    DryRun installation; return to this page for production TLS,
    notifications, and real playbooks. In every mode, including `DryRun`,
    KubeNeuron adds one label, `kubeneuron.io/journal-dir`, to accelerator
    nodes to choose the agent's journal mount. It runs no recovery action.
    Set `spec.agent.kernelLog.journal.enabled: false` to remove the label
    and the mount. For a new installation it writes the
    whole metrics path as `Managed` (see [Observability](observability.md))
    and first names the third-party components it pulls;
    `--observability disabled` leaves it off. Once the installation is
    Ready, it waits up to 120 seconds for the components of the metrics
    path that the operator runs. Its summary names those that are not
    running by then, with the scheduler's message for a Pod that cannot be
    scheduled, and the run still ends with status 0. With an External store
    and a Managed collector it also prints what `ObservabilityStoreReady`
    says when that is not `True`, with the command to read it again. It
    does not wait for an answer: right after an installation or a change
    the condition can still be `Unknown` or not reported. When the condition
    is `False` and the components the operator runs are available, the
    summary starts with
    `KubeNeuron is Ready; condition ObservabilityStoreReady is False` and
    not with `✓ KubeNeuron is Ready.` A re-run on an existing
    installation keeps what it has: the API and webhook tokens, the panel
    users and the KubeNeuron's spec, including its `observability` block
    (External endpoints and Secret references) or its lack of one. It
    updates only the component images, the operator Deployment that the
    installations share and, when you pass them, `--observability` and
    `--allow-gpu-nodes`. Pass the installation's `--namespace` on every
    re-run. A run with another namespace, or without the flag for an
    installation outside `kube-neuron`, stops before it changes anything and
    names the namespace to pass. `--uninstall` removes the installation
    while retaining SQLite state and the metrics store's claim;
    `--uninstall --delete-data` explicitly removes both after confirmation.
    Reinstall with the same name, namespace and storage settings to reuse it. See the [uninstall guide](uninstall.md) for Helm removal, data retention and node cleanup.

    Start in an empty directory.

    ```sh
    curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.3/install.sh && bash install.sh --version v1.0.0-rc.3
    ```

    This saves the installer as `install.sh` in the current directory and runs it.
    To read it first, run only the `curl` part.

    Once the installation is Ready, follow the [Quickstart](quickstart.md) to connect kubeneuronctl, check the controller's status, and open a test incident.

    Pin a concrete version in anything repeatable: it selects the matching
    signed images and install manifest.

!!! note "What the release pins, and how to check it yourself"
    Every release publishes `images.txt` — the four images by digest. The
    install manifest pins the operator image by its digest, and the versioned
    installer pins the controller and agent images by theirs, so a re-pushed
    tag cannot change what an already-downloaded artifact installs. The
    `kubeneuronctl` image is listed in `images.txt`; neither artifact deploys
    it. If you mirror images into your own registry, override
    either component with the installer flags `--controller-image` /
    `--agent-image`.

    The assets are covered by a single `checksums-vX.Y.Z.txt`, signed with
    cosign against this repository's GitHub OIDC identity. To verify a release
    end to end — asset set, checksum coverage, signature, and digest pinning —
    set `RELEASE_TAG` to the tag you downloaded and run:

    ```sh
    hack/verify-release.sh "$RELEASE_TAG"
    ```

    For v1.0.0-rc.2 and later, the minimum supported verifier for both
    checksum bundles and image signatures is Cosign 3.1.4. The standard
    Cosign 2.5.2 image verification command does not find the new image
    signatures. To verify the signed
    checksum file from the release downloads:

    ```sh
    identity="https://github.com/kubeneuron/kubeneuron/.github/workflows/release.yaml@refs/tags/$RELEASE_TAG"
    issuer=https://token.actions.githubusercontent.com
    sums="checksums-$RELEASE_TAG.txt"
    cosign verify-blob --bundle "$sums.sigstore.json" --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" "$sums"
    ```

    For v1.0.0-rc.1 use its original
    detached signature and certificate. With the same variables, run:

    ```sh
    cosign verify-blob --signature "$sums.sig" --certificate "$sums.pem" --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" "$sums"
    ```

    Verify each published image using
    `cosign verify --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" <image@digest>`.

## 2. Namespace and root object

Create the runtime namespace yourself (the operator deliberately never
creates or owns it). The operator manages an installation only in a
namespace of its `--installation-namespaces` flag, with the RoleBinding
`kubeneuron-operator-namespace` there. The manifest gives it `kube-neuron`,
with the binding. For another namespace, create the binding there and set
the flag to all the namespaces, comma-separated, here for `research`:

```sh
kubectl -n research create rolebinding kubeneuron-operator-namespace \
  --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator
kubectl -n kube-neuron patch deployment kubeneuron-operator --type=json -p '[
  {"op": "test", "path": "/spec/template/spec/containers/0/args/4", "value": "--installation-namespaces=kube-neuron"},
  {"op": "replace", "path": "/spec/template/spec/containers/0/args/4", "value": "--installation-namespaces=kube-neuron,research"}]'
```

The patch changes nothing and fails unless the flag is
`--installation-namespaces=kube-neuron`, as the manifest sets it; if you
changed it before, put its value in the `test` line. Applying the manifest
again sets the flag back to `kube-neuron`.

install.sh does both for its `--namespace`. With Helm, list the namespaces
in the value `installationNamespaces`. Otherwise the operator changes
nothing in the namespace, and the installation's Ready condition is False
with reason `NamespaceNotPermitted`. The operator checks its namespaces
when it starts and every minute; when the ones it may work in change, it
stops, and Kubernetes starts it again with them.

Then create the root `KubeNeuron`. Start from
[`config/samples/`](https://github.com/kubeneuron/kubeneuron/tree/main/config/samples)
and review every image and endpoint. Keep `executionMode: DryRun`. The sample
uses SQLite. To use an external PostgreSQL database, create the connection
Secret and set the workflow store on this root before applying it. See
[PostgreSQL workflow store](operations.md#postgresql-workflow-store-ha-installations).

Read back the installation UID — the certificate identity depends on it:

```sh
ROOT_UID=$(kubectl get kubeneuron <name> -o jsonpath='{.metadata.uid}')
```

## 3. TLS certificate issuers

Agent↔controller traffic requires TLS 1.3 mTLS plus a projected Pod-bound
ServiceAccount token. With `spec.tls.issuer: Operator`, which `install.sh` sets,
the operator issues and auto-renews all TLS material itself — no cert-manager,
service mesh, or manual Secrets are required. For a new manual installation
using operator-issued certificates, keep the four TLS Secret references from
the sample in step 2 and set `spec.tls.issuer` to `Operator`. The field defaults
to `External`.

Foreign material in the
managed Secrets is only read and warned about, never overwritten, and
per-workload TLS revisions roll exactly the consumers that mount changed
material. The operator reads these Secrets each time it reconciles the
installation, when nothing else changes every 2 minutes while a Managed
collector scrapes dcgm-exporter and every 3 minutes otherwise, and does not watch
them, so a Secret that is replaced or deleted is not acted on at once.

To bring your own PKI instead, you (or an offline issuer) create the
material once, as four Secrets:

1. **Controller serving leaf** — `serverAuth`, subject/SAN covering
   `<name>-controller.<namespace>.svc`.
2. **Agent fleet client leaf** — `clientAuth`, a current non-CA leaf valid
   **at most 100 days**, whose *only* URI SAN is exactly:

   ```
   spiffe://kubeneuron.io/installation/<ROOT_UID>/agent
   ```

   This proves membership in this installation; node identity comes from
   the projected token, so the shared leaf is not a node credential.
3. Two CA bundles: the CA that signed the agent leaf (verified by the
   controller) and the CA that signed the controller leaf (verified by
   agents).

Create them in `spec.namespace` under the names referenced by `spec.tls`
(key-pair Secrets as `kubernetes.io/tls`; CA bundles under `ca.crt` or a
custom key). References must omit `namespace`. With bring-your-own
material the operator wires the volume mounts and reads the Secrets, to
warn before a certificate expires and to roll the workloads that mount one
that changed. It never owns, changes or generates their data.

If the installation used operator-issued material before, the operator keeps
the signing keys of those CAs in the Secrets `<CA Secret>-signing-key`, which
no KubeNeuron Pod refers to, and no longer uses them. If a CA Secret it issued
still holds its key, where v1.0.0-rc.2 and earlier kept it, the operator moves
the key there and changes nothing else in that Secret, when that CA Secret is
still labelled as managed by KubeNeuron and controlled by this installation, the
key matches the first CA certificate in it, and `<CA Secret>-signing-key` is
absent or controlled by this installation. The condition
`SigningKeysRetained` names these Secrets. They are deleted with the KubeNeuron
resource. If you will not go back to issuer Operator with these CAs, delete
them, for example `kubectl -n kube-neuron delete secret
kubeneuron-controller-server-ca-signing-key
kubeneuron-agent-client-ca-signing-key`.

!!! note "Rotation"
    Operator-issued certificates renew automatically. Renewal rolls exactly
    the workloads that mount the changed material. The CAs the operator
    issues are valid for 10 years and are not renewed: see
    [Issuing new CAs](operations.md#issuing-new-cas). For bring-your-own
    material, issuance, renewal, and revocation are manual
    and certificate changes require coordinated workload restarts. The
    kind harness tests an immutable-versioned rotation procedure end to
    end — follow that pattern (new versioned Secrets → expand trust →
    switch leaf → contract trust).

!!! tip "cert-manager convenience path"
    [`deploy/cert-manager/`](https://github.com/kubeneuron/kubeneuron/tree/main/deploy/cert-manager)
    sets up two dedicated in-cluster CAs and auto-renewing 90-day leaves
    (renewed 35 days out, ahead of the 30-day expiry alert); its README shows
    how to copy the two CA certificates for `spec.tls`. When a leaf is
    renewed, the operator rolls the workload that mounts it. CA rotation
    deliberately stays the manual expand/contract procedure above.

## 4. Tokens and notifications

The one-command installer already creates these as `<name>-operator-api-token`
and `<name>-webhook-token`, and a re-run keeps them; create them by hand
only on the manual path, and
keep the names consistent with whichever path you used:

```sh
openssl rand -hex 32 | kubectl -n <ns> create secret generic <name>-operator-api-token --from-file=token=/dev/stdin
openssl rand -hex 32 | kubectl -n <ns> create secret generic <name>-webhook-token --from-file=token=/dev/stdin
```

Each token goes from `openssl` to `kubectl` through a pipe and is not
written to a file. An earlier version of this page wrote the two tokens to
the files `operator-token` and `webhook-token` in the current directory;
if you followed it, delete those files.

For Slack notifications, store the incoming-webhook URL without putting it
on a command line. In bash or zsh, run this line alone; it waits for
input. Paste the URL and press Enter:

```sh
read -rs slack_url
```

Then run the other two lines:

```sh
printf '%s' "$slack_url" | kubectl -n <ns> create secret generic <name>-slack --from-file=webhook-url=/dev/stdin
unset slack_url
```

Do not paste the three lines at once: `read` can then take the next line
as its input instead of the URL.

The controller requires the token in `spec.notifications.webhookToken` for
incoming Alertmanager requests. The Managed vmalert reads the Secret in the
installation namespace.

If you use the external dependency profile, first create its
`kubeneuron-monitoring` namespace as described in the
[observability resource instructions](https://github.com/kubeneuron/kubeneuron/blob/main/deploy/kubernetes/dependencies/README.md#3-observability-resources).
Its VMAlertmanager mounts `kubeneuron-alertmanager-webhook-token` in that
namespace and reads its `token` key for the bearer header. The command below
uses the one-command installer's defaults. For another installation, use its
namespace and the source Secret named in `spec.notifications.webhookToken.name`.
If `spec.notifications.webhookToken.key` is set, replace `token` after
`--arg sourceKey` with that key. Keep the destination key named `token`.

```sh
kubectl -n kube-neuron get secret kubeneuron-webhook-token -o json |
  jq -e --arg sourceKey token '
    (.data[$sourceKey] // "") as $value |
    if $value == "" then error("Source Secret has no value for key \($sourceKey)")
    else {apiVersion: "v1", kind: "Secret",
          metadata: {name: "kubeneuron-alertmanager-webhook-token", namespace: "kubeneuron-monitoring"},
          data: {token: $value}} end' |
  kubectl apply --server-side -f -
```

Reference the API Secret from
`spec.notifications.operatorAPIToken` to enable `kubeneuronctl`, the web
panel, and `http_sd`; it is mandatory when `executionMode: Paused` so an
authenticated operator can resume the gate. Slack is optional and is
referenced from `spec.notifications.slack`.

### Send incident notifications to a webhook

For the default installation, put a URL the controller can reach in a
private file named `receiver-url`. For a receiver with credentials, use
HTTPS and put the bearer token in a second private file named
`receiver-token`. For a receiver without authentication, omit
`--from-file=token=receiver-token`. With v1.0.0-rc.2, the outgoing webhook
sends no bearer header even when this token is set.

```sh
kubectl -n kube-neuron create secret generic demo-notification \
  --from-file=url=receiver-url --from-file=token=receiver-token &&
kubectl patch kubeneuron kubeneuron --type=merge \
  -p '{"spec":{"notifications":{"webhook":{"name":"demo-notification"}}}}'
```

Setting this Secret reference restarts the controller. After its new Pod
is Ready, reopen the [controller port-forward](quickstart.md#install-in-dryrun-mode)
and [open the DryRun demo incident](quickstart.md#open-a-first-dry-run-incident).
Compare the incident ID from the CLI with the `incident.id` in your receiver's
JSON requests. On a kind cluster with v1.0.0-rc.2, a local receiver without
authentication received an `opened` POST and a `resolved` POST with that ID.
See [Notification delivery](operations.md#notification-delivery)
for the payload fields and how the controller handles delivery failures.

### Change a panel password

1. Choose the existing panel user and the Secret referenced by `spec.auth.users.name` in the installation namespace. The installer defaults are user `admin`, Secret `kubeneuron-panel-users` and namespace `kube-neuron`. You need permission to patch that Secret. Anyone with permission to read it can obtain the password hashes.
2. Set the user and Secret name below and substitute your installation namespace for `kube-neuron`. Run the pipeline in a terminal with `kubeneuronctl`, `jq` and `kubectl` available. Enter the new password at the hidden prompt. The hash passes through the pipe. The merge patch updates the selected user's key and removes the `kubectl.kubernetes.io/last-applied-configuration` annotation if the Secret carries it; the other users' keys stay.
3. On each controller Pod, the new password takes effect once the kubelet updates the mounted Secret. The next request from any of that user's earlier password sessions requires a new sign-in. Other users keep their passwords and sessions. After replacing the generated first-login password, you can delete the installer's separate `<name>-panel-admin` Secret.

```bash
users_secret=kubeneuron-panel-users
panel_user=admin
kubeneuronctl passwd |
  jq -Rn --arg user "$panel_user" '{metadata: {annotations: {"kubectl.kubernetes.io/last-applied-configuration": null}}, stringData: {($user): input}}' |
  kubectl -n kube-neuron patch secret "$users_secret" --type=merge --patch-file=/dev/stdin
```

In Chrome on v1.0.0-rc.2, a sign-in just after the password change returned HTTP 401, then a later attempt with the same password succeeded.

## 5. Configuration objects

Apply your `GPUPlaybook` and `GPURemediationPolicy` set (samples provide a
starting pair), plus optional `GPUMaintenanceWindow`, `GPUSignalMapping`,
and `GPUNodeConfig` objects. Everything compiles into digest-covered
ConfigMaps. A change does not roll the controller: the kubelet updates the
mounted ConfigMaps, and the controller re-reads them every 15 seconds and
applies them in place. Validation is fail-closed twice — at admission (CEL)
and in the operator compiler.

A `GPUSignalMapping` applies to the agent's events, to alerts, and to the
signals the controller reads from Kubernetes Node conditions and DRA device
taints that carry an XID or an NVIDIA fault code. The other Node conditions
and DRA device taints, allocatable below capacity, and TPU health from Google
Cloud Monitoring keep their class (see
[accelerator health](accelerator-health.md#classes-from-a-gpusignalmapping)).
An alert whose name a mapping gives a class starts a step on its own only when
it carries a `UUID` label and the node's agent lists that GPU
([reference](reference-api.md#check-an-incoming-alertmanager-alert)).
To keep KubeNeuron from acting on the DRA device taints, leave
`spec.safety.acceleratorHealth.dra.enabled` off, its default. KubeNeuron has
no switch for the Node conditions: the policy of the signal's class decides
what such an incident does.

## 6. Verify

```sh
kubectl get kubeneuron <name> -o jsonpath='{.status.conditions}'   # Ready=True/RuntimeAvailable
kubectl -n <ns> get deploy,ds,pvc                                  # controller 1/1, agents ready
```

For a default one-command installation, start the port-forward in the
[Quickstart](quickstart.md). In another terminal, read the API token from the
Secret and pass the header to curl on standard input:

```sh
kubectl -n kube-neuron get secret kubeneuron-operator-api-token \
  -o go-template='Authorization: Bearer {{.data.token | base64decode}}{{"\n"}}' |
  curl -fsS -H @- http://127.0.0.1:8080/api/v1/nodes
```

For a manual installation, read the token from the Secret created in
step 4 in the same way:

```sh
kubectl -n <ns> get secret <name>-operator-api-token \
  -o go-template='Authorization: Bearer {{.data.token | base64decode}}{{"\n"}}' |
  curl -fsS -H @- http://<controller>:8080/api/v1/nodes
```

Agent DaemonSet readiness means "durable controller registration
acknowledged within 90 s" — it is a connectivity signal, not GPU health.

## 7. Burn in

Run at least two weeks in `DryRun`, watching `kubeneuron_*` metrics and the
audit trails of the incidents the system *would* have remediated.
`executionMode: Enabled` is supported but off by default: admission and
compilation require `spec.safety.destructiveExecution` with a non-empty node
selector and an exact acknowledgement; controller dispatch requires the
compiled node selector (a hand-written controller config may set
`destructive_execution_all_nodes: true` instead), and an operator-managed
agent is armed only by the controller's answer for its node's labels. The
agent records every side effect in a crash-safe action journal (intent before
start, outcome before reporting).
Confine any move to `Enabled` to the narrowest node selector that covers
the fleet you intend. For example, the following fragment of a KubeNeuron
resource enables execution installation-wide and limits destructive actions
to nodes labelled for a test:

```yaml
spec:
  safety:
    executionMode: Enabled
    destructiveExecution:
      nodeSelector: {kubeneuron.io/approval-demo: "true"}
      acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"
```


### EKS managed nodegroups

Add-first and remove-first replacement each completed once on a live EKS
cluster with CPU nodes and synthetic accelerator capacity, on pre-release
builds. On accelerator hardware, each was run once on a Tesla T4 node pool on
images built from the v1.0.0-rc.2 code, with a fault reported by the test on a
healthy GPU (see the
[live cloud evidence table](reference-capabilities.md#live-cloud-evidence)).
Start in `DryRun` mode. Remove-first terminates the EC2 instance first, then
its Auto Scaling group launches a successor. The default `AddFirst` strategy
raises the group's size first. Declare the group size fixed. The default
`SameZone` placement requires a single-zone group. For a multi-zone group,
set `replacement.successorZone: AnyPoolZone` if workloads can run in any
zone of the group. This placement was tested with simulated providers only
(see [cloud-aws.md](cloud-aws.md)). On an ineligible group the incident waits before the step it has reached, normally the cordon, and says why.

For an AWS installation, set `spec.cloud.aws.clusterName` on the KubeNeuron
resource to the name of the EKS cluster. The operator passes it to the
controller. Each node's `eks.amazonaws.com/nodegroup` label identifies the
group to inspect. The controller verifies instance membership through AWS
before using the group's repair policy. Omitting the cluster name keeps
cloud recovery unavailable.
