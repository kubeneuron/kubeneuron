# kubeneuron Helm chart

Installs the KubeNeuron CRDs and operator. It deliberately does **not**
create an installation: the root `KubeNeuron` object, its TLS Secrets, and
API/webhook tokens are a separate, reviewed step — see the
[production install guide](../../../docs/install.md).

```sh
helm install kubeneuron ./deploy/helm/kubeneuron \
  --namespace kube-neuron --create-namespace \
  --set image.tag=vX.Y.Z
```

The chart's manifests mirror `config/default` + `config/rbac` (a repo test
pins the RBAC rules together); `kubectl apply -k config/default` remains the
kustomize-native equivalent. The chart adds three things the manifest does not
have: the RoleBinding `kubeneuron-operator-dcgm-exporter` in each namespace of
`dcgmExporterNamespaces` that exists, the pre-delete Job
`kubeneuron-operator-uninstall-check`, and, when the cluster is Kubernetes
1.30 or later, the ValidatingAdmissionPolicy `kubeneuron-operator-grants`
with its binding, written for the chart's operator ServiceAccount and the
release namespace.

## Installation namespaces

The operator manages KubeNeuron installations only in the namespaces of
`installationNamespaces`, by default the release namespace. In each of them
the chart binds the operator's rights on the objects of an installation
(RoleBinding `kubeneuron-operator-namespace`), and each must exist before
`helm install` or `helm upgrade`. In any other namespace the operator changes
nothing, and the installation's Ready condition is False with reason
`NamespaceNotPermitted`.

```sh
helm upgrade --install kubeneuron ./deploy/helm/kubeneuron \
  --namespace kube-neuron --set image.tag=vX.Y.Z \
  --set 'installationNamespaces={kube-neuron,research}'
```

`dcgmExporterNamespaces`, by default `gpu-operator`, lists where the operator
may look for dcgm-exporter for an installation with a Managed collector. The
chart binds that read (RoleBinding `kubeneuron-operator-dcgm-exporter`) in each
of them that exists; after you create one, run `helm upgrade` again.

## DCGM client

DCGM is not bundled in the agent image. The agent uses the narrower
`nvidia-smi` health source unless a working `dcgmi` client is provided.
Without DCGM runtime attestation, accelerator readiness stays degraded and
destructive actions remain blocked. KubeNeuron does not install the client:
install it on the node yourself and set `spec.agent.hostTooling.dcgmiPath` of
the KubeNeuron installation to its path.

## CRDs and upgrades

CRDs live in `crds/`: Helm installs them on first install but **never
upgrades or deletes them**. On chart upgrades apply the release's CRDs
explicitly first:

```sh
kubectl apply -f ./deploy/helm/kubeneuron/crds/
helm upgrade kubeneuron ./deploy/helm/kubeneuron \
  --namespace kube-neuron --set image.tag=vX.Y.Z
```

For each CRD that Helm installed, `kubectl apply` warns that the
`kubectl.kubernetes.io/last-applied-configuration` annotation is missing and
adds it; the CRDs are still updated. Seen in an upgrade rehearsal on a kind
cluster. Do not apply the whole install manifest instead: on an installation
made with Helm, server-side apply of it reports conflicts with the field
manager `helm`, among them on the KubeNeuron CRD, and exits with an error.
Seen in an upgrade rehearsal on a kind cluster.

The objects without a conflict are still applied. On an installation of
v1.0.0-rc.1 these include ClusterRoles, Roles and RoleBindings that the chart
of this release makes, and `helm upgrade` then stops with
`invalid ownership metadata`. If that happened, delete those objects and run
the two commands above again:

```sh
kubectl delete clusterrole kubeneuron-controller-base kubeneuron-controller-checkpoint \
  kubeneuron-controller-dra kubeneuron-controller-context-batch \
  kubeneuron-controller-context-kueue kubeneuron-controller-context-ray \
  kubeneuron-operator-dcgm-exporter kubeneuron-operator-namespace
kubectl -n kube-neuron delete rolebinding kubeneuron-operator-namespace
kubectl -n default delete role,rolebinding kubeneuron-operator-node-events
kubectl -n kube-system delete role,rolebinding kubeneuron-operator-autoscaler-status
```

Seen in an upgrade rehearsal on a kind cluster with Helm 4.

See [docs/upgrade.md](../../../docs/upgrade.md) for the full order and
rollback rules.

## Accelerator adapters

`agentAdapters` lists accelerator adapters the operator enables on the agents
of every KubeNeuron installation. Each entry has the shape of
`spec.agent.adapters` (`vendor`, `options`, optional `hostTooling`), and an
installation's own entry replaces the default for the same vendor. The chart
passes the list to the operator as `--default-agent-adapters`; it is empty by
default, and NVIDIA observation is on either way.

```sh
helm upgrade --install kubeneuron ./deploy/helm/kubeneuron \
  --namespace kube-neuron --set image.tag=vX.Y.Z \
  --set-json 'agentAdapters=[{"vendor":"amd","options":{"tool":"amd-smi"}}]'
```

The adapter must be registered in the agent image. The published agent image
registers only the NVIDIA adapter, so the `amd` entry above is an example for a
custom agent build; a vendor that has no registered adapter gets a not-ready
report on every node. See
[docs/operations.md](../../../docs/operations.md#accelerator-adapters-in-the-agent).
