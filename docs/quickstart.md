# First run on Kubernetes

## Install in DryRun mode

With execution enabled, a KubeNeuron recovery policy can terminate a cloud
instance to replace the node. A fresh installation selects the cloud recovery pack and DryRun. Cloud recovery
uses provider APIs. Reboot through the node agent requires the explicit
`--policy-pack bare-metal-alpha` option (Alpha, not validated on real hardware). The cluster operator is responsible for enabling execution and
reviewing the policies that can act on workloads.

```sh
curl -fsSL https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.2/install.sh | bash -s -- --version v1.0.0-rc.2
```

A release candidate is a pre-release and installs only by its explicit
version. There is no latest release yet. Upgrading from 0.x is not supported.

Use a Kubernetes 1.29+ cluster with a default StorageClass. In the terminal
where you ran the installer, copy and run its CLI download command (the line
starting with `cli_dir=`). It selects the archive for that machine and the
installed release, verifies its checksum, and extracts the CLI. On macOS the
command uses `shasum -a 256 -c`. For rc.2 the four archives are:

| Platform | Archive |
| --- | --- |
| Linux x86-64 | `kubeneuronctl-v1.0.0-rc.2-linux-amd64.tar.gz` |
| Linux ARM64 | `kubeneuronctl-v1.0.0-rc.2-linux-arm64.tar.gz` |
| macOS Intel | `kubeneuronctl-v1.0.0-rc.2-darwin-amd64.tar.gz` |
| macOS Apple silicon | `kubeneuronctl-v1.0.0-rc.2-darwin-arm64.tar.gz` |

If the installer output is unavailable, the following example works on Linux
x86-64. For another platform, use the command printed by the installer.
Replace every occurrence of `v1.0.0-rc.2` in the examples with the version
you installed.

```sh
cli_dir=$(mktemp -d) && (cd "$cli_dir" && curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.2/kubeneuronctl-v1.0.0-rc.2-linux-amd64.tar.gz && curl -fsSLO https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.2/checksums-v1.0.0-rc.2.txt && awk -v file=kubeneuronctl-v1.0.0-rc.2-linux-amd64.tar.gz '$2 == file {print; found++} END {exit found != 1}' checksums-v1.0.0-rc.2.txt > cli.sha256 && sha256sum -c cli.sha256 && tar -xzf kubeneuronctl-v1.0.0-rc.2-linux-amd64.tar.gz kubeneuronctl-v1.0.0-rc.2-linux-amd64 && mv kubeneuronctl-v1.0.0-rc.2-linux-amd64 kubeneuronctl)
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

The first line, `controller: <version>`, identifies the controller that answered.

## Check GPU visibility

```sh
kubeneuronctl --server http://127.0.0.1:8080 nodes
kubectl get kubeneuron kubeneuron -o jsonpath='{range .status.conditions[*]}{.type}{"="}{.status}{" "}{.reason}{"\n"}{end}'
```

In our November 2026 check of v1.0.0-rc.2 on an AKS cluster without GPU nodes,
a fresh installation reported `Ready=True` together with
`NodeLevelActionsAllowed=False`, `GPUVisibility=False`,
`CloudRecoveryAvailable=False`, `KernelLogSource=Unknown`, and
`ObservabilityGPUMetricsReady=False`. These conditions did not prevent the
DryRun demo. Cloud recovery reported `ProviderNotConfigured` because
`spec.cloud.provider` was unset. For live replacement on AKS, see the
[Azure setup guide](cloud-azure.md#setup).

The installer selects host tooling for x86-64 GPU nodes labelled
`nvidia.com/gpu.present=true` when they all report Amazon Linux 2023 with
host drivers, or Ubuntu with the GPU Operator driver deployment label.
These labels identify a likely filesystem layout. Successful inventory
requires working driver libraries and `nvidia-smi` on the selected nodes.
Use `--profile host-al2023` or `--profile gpu-operator-ubuntu` to select
one of these layouts explicitly. With mixed or unidentified layouts,
auto-detection leaves host tooling unset. Use `--profile none` to skip
host mounts deliberately.

By default the agent reads the GPUs through the NVIDIA container runtime and
needs none of these mounts; see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).
`RuntimeDidNotExposeGPUs` means Kubernetes advertises NVIDIA GPUs but the
agents see none; `DeviceAccessDisabled` means `spec.agent.deviceAccess` is
`None`. `AgentRuntimeClassPodsNotCreated` and `AgentRuntimeClassNotStarting`
mean the agent Pods do not run with the RuntimeClass set in
`spec.agent.runtimeClassName`.

A `GPUVisibility` reason of `SMIMissing` means the agent could not find the
executable in the mounted binary directory. For `DriverUnavailable`, check
the host driver and its libraries. `NoGPUResource` means fresh reports
contain zero GPUs and Kubernetes advertises no accelerator resource.
When node-level actions are enabled, `ResetAvailable` requires a fresh matching DCGM reset attestation. A node
can report GPU inventory while reset is unavailable.

Compare agent inventory with the GPU resources advertised by the node's
device plugin. For driver paths and DCGM client requirements, see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).

## Open a first dry-run incident

Use a fresh DryRun installation. These commands submit a synthetic XID
application fault for the fictitious node `quickstart-demo`, find its
incident, and show its policy-selected playbook and audit trail. The
installer binds this class to the observe playbook.

<!-- first-run-recipe -->
```sh
kubeneuronctl --server http://127.0.0.1:8080 remediate quickstart-demo --class xid-app
incident=$(kubeneuronctl --server http://127.0.0.1:8080 incidents | awk '$3 == "xid-app" && $4 == "quickstart-demo" && !id {id=$1} END {print id}')
if [ -n "$incident" ]; then
  kubeneuronctl --server http://127.0.0.1:8080 incidents show "$incident"
fi
```

If `incident` is empty, check that the port-forward is still running. Start it
again if needed, then repeat the lookup and show commands above.

Look for `dry-run:   true` and the observe playbook. You may first see `OPEN` or
`OBSERVING`. The expected outcome is `RESOLVED` with `node-unknown` because
the demo node is fictitious. Repeat the show command to see the final audit trail.

To see what KubeNeuron does on a node of your cluster, run the same command
with a node name from `kubectl get nodes`. The incident shows the node's
conditions and any training jobs on it, stays under the observe playbook, and
closes after an hour without another signal. In DryRun KubeNeuron performs no
node actions.

```sh
kubeneuronctl --server http://127.0.0.1:8080 remediate <node> --class xid-app
```

To close it sooner, run
`kubeneuronctl --server http://127.0.0.1:8080 resolve <incident-id>`.

For the local Go walkthrough, see the [developer demo](developer-demo.md).
To configure real node replacement, follow the guide for your provider:
[Amazon EKS](cloud-aws.md), [Azure Kubernetes Service (AKS)](cloud-azure.md),
or [Google Kubernetes Engine (GKE)](cloud-gcp.md).
