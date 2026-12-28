# First run on Kubernetes

## Install in DryRun mode

With execution enabled, a KubeNeuron recovery policy can terminate a cloud
instance to replace the node. A fresh installation selects the cloud recovery pack and DryRun. Cloud recovery
uses provider APIs. Reboot through the node agent requires node-level actions,
allowed both by the operator flag `--allow-node-level-actions` and by
`spec.safety.nodeLevelActions: true` on the installation. `deploy/install.sh`
sets both with the explicit `--policy-pack bare-metal-alpha` option (Alpha,
not validated on real hardware). On a cloud cluster, see
[Allow node-level actions on a cloud cluster](install.md#allow-node-level-actions-on-a-cloud-cluster).
The cluster operator is responsible for
enabling execution and reviewing the policies that can act on workloads.

Start in an empty directory.

```sh
curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.3/install.sh && bash install.sh --version v1.0.0-rc.3
```

This saves the installer as `install.sh` in the current directory and runs it.
To read it first, run only the `curl` part.

A release candidate is a pre-release and installs only by its explicit
version. There is no latest release yet. Upgrading from 0.x is not supported.

Use a Kubernetes 1.29+ cluster with a default StorageClass. For a named release
of `kubeneuron/kubeneuron`, on Linux or macOS and on amd64 or arm64, the rc.2
and rc.3 installers print a CLI download command starting with `cli_dir=`;
otherwise they can print a link to the release instead. Run
it in the terminal where you ran the installer. It selects the archive for
that machine and release, verifies its checksum, and extracts the CLI.
If you installed rc.1, use the [rc.1 CLI downloads and checksums](upgrade.md#download-the-rc1-cli).
The rc.1 installer prints no download command. For rc.3 the four archives are:

| Platform | Archive |
| --- | --- |
| Linux x86-64 | `kubeneuronctl-v1.0.0-rc.3-linux-amd64.tar.gz` |
| Linux ARM64 | `kubeneuronctl-v1.0.0-rc.3-linux-arm64.tar.gz` |
| macOS Intel | `kubeneuronctl-v1.0.0-rc.3-darwin-amd64.tar.gz` |
| macOS Apple silicon | `kubeneuronctl-v1.0.0-rc.3-darwin-arm64.tar.gz` |

The example below downloads and extracts the CLI for Linux x86-64. To use
it for another release or platform, replace every occurrence of `v1.0.0-rc.3`
and `linux-amd64` with the tag and platform from your archive name. On macOS,
use `shasum -a 256 -c cli.sha256` in place of `sha256sum -c cli.sha256`.

```sh
cli_dir=$(mktemp -d) && (cd "$cli_dir" && curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.3/kubeneuronctl-v1.0.0-rc.3-linux-amd64.tar.gz && curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.3/checksums-v1.0.0-rc.3.txt && awk -v file=kubeneuronctl-v1.0.0-rc.3-linux-amd64.tar.gz '$2 == file {print; found++} END {exit found != 1}' checksums-v1.0.0-rc.3.txt > cli.sha256 && sha256sum -c cli.sha256 && tar -xzf kubeneuronctl-v1.0.0-rc.3-linux-amd64.tar.gz kubeneuronctl-v1.0.0-rc.3-linux-amd64 && mv kubeneuronctl-v1.0.0-rc.3-linux-amd64 kubeneuronctl)
```

See the [installation guide](install.md) to verify the signature on the release's
checksum file. The examples below use the default installation.

Put the CLI on your PATH for this terminal session, so that the commands KubeNeuron prints work as they are.

```sh
export PATH="$cli_dir:$PATH"
```

In a second terminal, start port forwarding to the controller and leave it running.

```sh
kubectl -n kube-neuron port-forward service/kubeneuron-controller 8080:8080
```

Back in the first terminal, run the command below to check the controller's
status. It reads the API token from the Kubernetes Secret and passes it to
`kubeneuronctl` through the `KUBENEURONCTL_TOKEN` environment variable.

```sh
KUBENEURONCTL_TOKEN=$(kubectl -n kube-neuron get secret kubeneuron-operator-api-token -o jsonpath='{.data.token}' | base64 -d) && export KUBENEURONCTL_TOKEN && kubeneuronctl --server http://127.0.0.1:8080 status
```

With the rc.2 or rc.3 CLI, the first line shows `controller: <version>`
when the controller reports its version. Against an rc.1 controller, it starts
with `controller: version not reported`. The rc.1 CLI starts with
`automation paused: true` or `automation paused: false` and omits the controller version.

## Check GPU visibility

```sh
kubeneuronctl --server http://127.0.0.1:8080 nodes
kubectl get kubeneuron kubeneuron -o jsonpath='{range .status.conditions[*]}{.type}{"="}{.status}{" "}{.reason}{"\n"}{end}'
```

To see the GPUs the agent discovered, use `kubeneuronctl nodes` for the
count on each node or open **Fleet** in the panel for the models.
On a fresh installation, the agent waits for a controller runtime profile to
select its node before sending an NVIDIA runtime report. Until the first
report arrives, `GET /api/v1/nodes/{node}/accelerators` can return `[]` and
the **Evidence** column on **Readiness** can show `unavailable` even when
**Fleet** lists a GPU. Once the report arrives, the API lists it and
**Readiness** can show its age. Read from the code.

In our November 2026 check of v1.0.0-rc.2 on an AKS cluster without GPU nodes,
a fresh installation reported `Ready=True` together with
`NodeLevelActionsAllowed=False`, `GPUVisibility=False`,
`CloudRecoveryAvailable=False`, `KernelLogSource=Unknown`, and
`ObservabilityGPUMetricsReady=False`. These conditions did not prevent the
DryRun demo. Cloud recovery reported `ProviderNotConfigured` because
`spec.cloud.provider` was unset. For live replacement on AKS, see the
[Azure setup guide](cloud-azure.md#setup). Without a notification channel, an
installation also reports `NotificationChannelsConfigured=False` with the
reason `LogOnly`: notifications go only to the controller log. `Ready` does
not depend on it.

The installer selects host tooling for x86-64 GPU nodes labelled
`nvidia.com/gpu.present=true` when they all report Amazon Linux 2023 with
host drivers, or Ubuntu with the GPU Operator driver deployment label.
These labels identify a likely filesystem layout. Successful inventory
requires working driver libraries and `nvidia-smi` on the selected nodes.
Use `--profile host-al2023` or `--profile gpu-operator-ubuntu` to select
one of these layouts explicitly. With mixed or unidentified layouts, or
where the GPU nodes lack that label, as on GKE with the NVIDIA driver that
GKE installs, auto-detection leaves host tooling unset and says why. It
says that host tooling is not needed only where no node has a GPU label or
advertises `nvidia.com/gpu`. Where it cannot read the nodes, it names the
label it looks for and says what you can set. Use `--profile none` to skip
host mounts deliberately. With `--policy-pack bare-metal-alpha`, a new
installation has node-level actions on, and the agent then reads NVIDIA GPUs
only through host tooling: where the installer leaves it unset on a cluster
with GPU nodes, or with `--profile none`, it says so in the words of
`HostToolingNotConfigured` below. A re-run of the installer selects no layout
and changes neither host tooling nor node-level actions. On a cluster with
GPU nodes, or with `--profile`, it says whether the existing installation
has host tooling set, in the same words where node-level actions are on
without it, or, if it cannot read the installation, points to the
`GPUVisibility` condition.

By default, without node-level actions, the agent reads the GPUs through the
NVIDIA container runtime and needs none of these mounts; see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).
`RuntimeDidNotExposeGPUs` means Kubernetes advertises NVIDIA GPUs but the
agents see none; `DeviceAccessDisabled` means `spec.agent.deviceAccess` is
`None`. `HostToolingNotConfigured` means node-level actions are on and
`spec.agent.hostTooling` is not set: the agent then reads NVIDIA GPUs only
through host tooling, so it reports none. `AgentRuntimeClassPodsNotCreated`
and `AgentRuntimeClassNotStarting` mean the agent Pods do not run with the
RuntimeClass set in `spec.agent.runtimeClassName`.

A `GPUVisibility` reason of `SMIMissing` means that on a node whose PCI bus
has an NVIDIA GPU, or whose PCI bus it could not read, the agent could not
find the executable in the mounted binary directory. For `DriverUnavailable`, check
the host driver and its libraries. With the number of nodes in its message,
the condition is `False` with either reason while other agents report
GPUs, and `Unknown` while no agent reports: the agents on those nodes do not start, and `kubeneuronctl readiness`
shows their nodes as `Blocked` with `AgentStartRefused` (see
[An agent Pod restarts with exit code 78 or 79](troubleshooting.md#an-agent-pod-restarts-with-exit-code-78-or-79)).
To find those nodes, look for the agent Pods that restart, with their node
in the `NODE` column, in `kubectl -n <ns> get pods -l kubeneuron.io/agent=true -o wide`.
Checked in unit tests; it has not run on a live cluster. `NoGPUResource` means fresh reports
contain zero GPUs and Kubernetes advertises no accelerator resource.
When node-level actions are enabled, `ResetAvailable` requires a fresh matching DCGM reset attestation. A node
can report GPU inventory while reset is unavailable.

Compare agent inventory with the GPU resources advertised by the node's
device plugin. For driver paths and DCGM client requirements, see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).

## Open a first dry-run incident

Use a fresh DryRun installation. These commands submit a synthetic XID
application fault for a node of your cluster, find its incident, and show its
policy-selected playbook and audit trail. The installer binds this class to the
observe playbook, which has no node action, and in DryRun KubeNeuron performs
no node actions: nothing is cordoned, drained or sent to the node's agent. In
the first line, replace `<node>` with a name from `kubectl get nodes`.

<!-- first-run-recipe -->
```sh
node='<node>'
kubeneuronctl --server http://127.0.0.1:8080 remediate "$node" --class xid-app
[ "$?" -eq 0 ] &&
rows=$(kubeneuronctl --server http://127.0.0.1:8080 incidents) &&
incident=$(printf '%s\n' "$rows" | awk -v node="$node" '$3 == "xid-app" && $4 == node && !id {id=$1} END {print id}') &&
if [ -n "$incident" ]; then
  kubeneuronctl --server http://127.0.0.1:8080 incidents show "$incident"
else
  printf '%s\n' 'Demo incident not found. Repeat the lookup.' >&2
  false
fi
```

If the CLI cannot reach the controller, restart the port-forward in the other
terminal. If the CLI already printed `manual signal accepted`, repeat the lookup
starting at `rows=$(...)` to find the incident you submitted.

Look for the line `Mode at open · dry run` and the observe playbook. `Step mode so far` reads `not recorded` here: no step result is recorded for this incident. You may first see `OPEN` or
`OBSERVING`. The incident shows the node's conditions and any training jobs on
it and stays under the observe playbook. Close it when you have looked: while
it is open, an XID application fault that the node's agent reports is added to
it instead of opening an incident of its own, and so is this command if you run
it again for the same node (`signals:   2`).

```sh
kubeneuronctl --server http://127.0.0.1:8080 resolve "$incident"
```

Repeat the show command: it now has `state:     RESOLVED` and the audit entry
`manual-resolve` with `manually resolved`. If you leave the incident open, it
closes by itself after 24 hours without another signal (audit entry
`observe-quiet`, `no recurrence within 24h0m0s`; one hour with
`--policy-pack bare-metal-alpha`); unlike `resolve`, that close is counted in
the node's flap history for this fault class, so a later whole-node incident of
this class on that node inside the flap window counts as a reopen.

Open the panel at the address printed by the installer. After the demo incident
closes, choose **Incidents → Closed** and open the row with the ID from the CLI.

To read the notification text for the same incident, run this in the terminal
where you set `incident`. The default installation writes the notifications to
the controller log. The `message` field contains the text.

```sh
kubectl -n kube-neuron logs deploy/kubeneuron-controller | grep -F 'incident notification' | grep -F -- "$incident"
```

### Request your first health check

In the terminal where you set `node`, request a Quick health check:

```sh
kubeneuronctl --server http://127.0.0.1:8080 health-check "$node" --profile Quick --reason 'First Quick health check'
```

The default installation is in DryRun, so the command exits 0 and returns a
record in which `state` is `blocked` and `decision.reason_codes` contains
`HealthCheckDryRun`: in this mode the
agent is not given diagnostic actions, and no diagnostic runs. The record is
the expected result here, not a fault. Its outcome text names the setting that
lets Quick run; that setting turns execution on for the whole installation, so
read [Try Approval on a test cluster](#try-approval-on-a-test-cluster) before
you change it. When execution is on, a Quick health check runs the DCGM
diagnostic next to the workloads on the node: KubeNeuron does not check that
the GPUs are idle and does not cordon the node.

A Passive health check works in DryRun. It uses the evidence KubeNeuron already
has and does no work on the device:

```sh
kubeneuronctl --server http://127.0.0.1:8080 health-check "$node" --profile Passive --reason 'First Passive health check'
```

It returns a record in which `state` is `completed`. In the panel, under
**Operations → Health check**, choose **Quick** or **Passive** (the form opens
with Passive selected), enter the same node name and a reason, then click
**Request health check**. Read the **STATE** and **OUTCOME** columns of the
**Health checks** table. For all options
of the command, see the [CLI reference](reference-cli.md).

For the local Go walkthrough, see the [developer demo](developer-demo.md).
To configure real node replacement, follow the guide for your provider:
[Amazon EKS](cloud-aws.md), [Azure Kubernetes Service (AKS)](cloud-azure.md),
or [Google Kubernetes Engine (GKE)](cloud-gcp.md).

## Try Approval on a test cluster

Use only a disposable multi-node kind cluster with the default DryRun
installation. Enabling execution applies to the whole installation and lets
the starter Approval policies request approval on every node. The demo policy
matches `driver-hang` on any node. The destructive execution selector permits
destructive steps, including cordon, only on nodes with the demo label. Choose a schedulable worker without workloads
you need. This playbook only cordons and uncordons it. Automatic replacement
requires an eligible cloud pool and a configured provider.

Use the same CLI terminal and port-forward as above. Run `kubectl get nodes`
and replace `<node-name>` below with your worker's name. The acknowledgement
in the patch consents to destructive actions on nodes carrying the demo label.
The manifest below is also available as `examples/approval/try-approval.yaml`.

```sh
worker='<node-name>'
kubectl label node "$worker" kubeneuron.io/approval-demo=true
kubectl apply -f - <<'EOF'
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata: { name: try-approval }
spec:
  kubeNeuronRef: kubeneuron
  target: Node
  cooldown: "1m"
  steps:
    - { name: cordon,   action: Cordon, approval: Required }
    - { name: uncordon, action: Uncordon }
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata: { name: try-approval }
spec:
  kubeNeuronRef: kubeneuron
  priority: 1
  match: { class: driver-hang }
  playbookRef: try-approval
  mode: Approval
EOF
kubectl patch kubeneuron kubeneuron --type merge -p '{"spec":{"safety":{"executionMode":"Enabled","destructiveExecution":{"nodeSelector":{"kubeneuron.io/approval-demo":"true"},"acknowledgement":"I understand these nodes may be reset, rebooted, or destroyed"}}}}'
```

Reconnect the port-forward if it stopped. In the shell where you exported
`KUBENEURONCTL_TOKEN`, run this configuration check (needs `jq`):

```sh
runtime_config=$(printf 'Authorization: Bearer %s\n' "$KUBENEURONCTL_TOKEN" |
  curl -fsS -H @- http://127.0.0.1:8080/api/v1/runtime-config) &&
printf '%s\n' "$runtime_config" | jq -es '
  .[0] | {source_digest, published: .published.config_digest} |
  if all(.[]; type == "string" and length > 0) then .
  else error("Expected both source_digest and published.config_digest") end'
```

Repeat until both fields show the same nonempty digest for the updated
configuration. An incident opened
before the controller reloads can still use the DryRun playbook. See
[when a configuration change takes effect](operations.md#when-a-configuration-change-takes-effect).
Open a new incident and find its ID
in the row for your worker and the class `driver-hang`:

```sh
kubeneuronctl --server http://127.0.0.1:8080 remediate "$worker" --class driver-hang
kubeneuronctl --server http://127.0.0.1:8080 incidents
```

Run `kubeneuronctl --server http://127.0.0.1:8080 incidents show <id>` with that ID. Wait for
`AWAITING_APPROVAL`, check that the playbook is `try-approval` and the pending
step is `cordon`, then inspect the impact with `kubeneuronctl --server http://127.0.0.1:8080 incidents impact <id>`.
To approve, run the `kubeneuronctl approve` command printed by `incidents show`
with the current round and impact digest. To decline instead, run
`kubeneuronctl --server http://127.0.0.1:8080 reject <id> --round <round>` with the round shown. The audit records `approval-rejected`, the incident enters
`NEEDS_HUMAN`, and cordon does not run. Review the rejected step and check
whether the worker needs another repair. The audit gives the command
`kubeneuronctl resolve <id>`. To record what you checked, run
`kubeneuronctl --server http://127.0.0.1:8080 resolve <id> --reason "<what you checked>"`.
Allow the one-minute playbook cooldown before repeating on the same worker.

After approval, run `kubeneuronctl --server http://127.0.0.1:8080 incidents show <id>`
again. If you approved cordon on a worker without the demo label, the incident
enters `NEEDS_HUMAN`. The `quarantine` audit entry explains that the worker
is outside `spec.safety.destructiveExecution.nodeSelector` and cordon did
not run. Check the worker's labels and follow the instructions in that entry.

On the labelled worker, look for `cordoned <worker>` and then `uncordoned <worker>` in the audit
trail. Check that `kubectl get node "$worker"` shows the worker as Ready and
schedulable. The incident enters `VERIFYING` after uncordon. Run `incidents show`
again after the ten-minute quiet window. In the kind walkthrough, the controller
closed the incident as `RESOLVED` and the final `resolve` audit entry read
`healthy: quiet for 10m0s`.
If verification ends in `NEEDS_HUMAN`, read the cause under `verify-evidence`
and check the worker's health and its KubeNeuron agent before resolving manually.

When you are done, after either path, restore the initial configuration:

```sh
kubectl patch kubeneuron kubeneuron --type merge -p '{"spec":{"safety":{"executionMode":"DryRun","destructiveExecution":null}}}'
kubectl delete gpuremediationpolicy try-approval
kubectl delete gpuplaybook try-approval
kubectl label node "$worker" kubeneuron.io/approval-demo-
```
