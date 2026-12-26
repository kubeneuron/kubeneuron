# KubeNeuron external dependency profile

The manifests in this directory install third-party software that is not part of KubeNeuron, including the NVIDIA GPU Operator and the NVIDIA driver, container toolkit and DCGM exporter images, VictoriaMetrics, Node Feature Discovery and others. Each is provided by its own vendor under its own licence terms; some, such as the NVIDIA driver, are proprietary. Your cluster pulls these images directly from the vendors' registries, and by installing them you accept their terms. KubeNeuron does not redistribute them. The NVIDIA images, the driver among them, come from NVIDIA's registry `nvcr.io` under NVIDIA's own licence terms; the lock names them by tag only, with no digest.

This directory is a version-pinned reference profile for the upstream
components that supply GPU telemetry, metric storage, rule evaluation, and
alert delivery to KubeNeuron. It is a convenience, not a dependency: bring
your own Prometheus/Alertmanager stack if you have one — KubeNeuron only
needs DCGM metrics scraped and an Alertmanager that can reach the webhook.

## Ownership boundary

These resources are not owned by the KubeNeuron reconciler:

- NVIDIA GPU Operator owns GPU drivers and its node operands, including
  dcgm-exporter.
- VictoriaMetrics Operator owns VMSingle, VMAgent, VMAlert, VMAlertmanager,
  their workloads, and their storage objects.
- A cluster administrator owns installation, platform-specific settings,
  backup, upgrades, and removal of both upstream operators.

KubeNeuron does not install, change or watch the resources of this profile.
Even though dedicated upstream operators own them, declare the profile's
endpoints to KubeNeuron as `External`; `spec.observability.alertmanager`
accepts only `External`. Deleting a `KubeNeuron` custom resource does not
delete anything in this directory.

Do not install this profile together with `deploy/kubernetes/base`. The older
static stack contains duplicate dcgm-exporter, VictoriaMetrics, vmalert, and
Alertmanager workloads with different versions and service names.

## Locked versions

The machine-readable source of truth is [versions.lock.yaml](versions.lock.yaml).
On 2026-12-19 the four files then in the lock were downloaded from the addresses
in the lock and their SHA-256 compared with the lock, the seven image digests
then in the lock were compared with the digest each registry returns for the
tag, and every image tag in the lock was found in its registry, the NVIDIA
driver tag with the `ubuntu22.04` and `ubuntu24.04` suffixes. Five more
image digests were added to the lock later (Node Feature Discovery, the
VictoriaMetrics Operator, vmagent, Alertmanager and Kueue): each is the
digest of the image index that the registry returned for the tag in the lock
on 2026-12-21 (UTC). The VictoriaMetrics Operator manifest and image digest now in the lock are those of v0.75.2 and replace the earlier ones: on 2026-12-23 (UTC) the manifest was downloaded from the address in the lock and its SHA-256 compared with the lock, and the digest is the one the registry returned for the tag.

| Component | Pin | Installation source |
|---|---:|---|
| NVIDIA GPU Operator chart and operator/validator | `v26.3.3` | NVIDIA NGC Helm repository |
| Node Feature Discovery chart/image | `0.18.3` / `v0.18.3` | Bundled GPU Operator dependency |
| NVIDIA driver | `580.196.11` | GPU Operator chart value; runtime image tag includes the detected node OS suffix |
| NVIDIA driver manager | `v0.11.0` | GPU Operator chart value |
| NVIDIA Container Toolkit | `v1.19.1` | GPU Operator chart value |
| NVIDIA Device Plugin / GPU Feature Discovery | `v0.19.3` | GPU Operator chart value |
| NVIDIA dcgm-exporter | `4.5.3-4.8.2-distroless` | GPU Operator chart value |
| NVIDIA MIG Manager | `v0.14.5` | GPU Operator chart value |
| NVIDIA DCGM | `4.5.2-1-ubuntu22.04` | GPU Operator chart value; off in this profile (`dcgm.enabled: false`) |
| VictoriaMetrics Operator | `v0.75.2` | Upstream no-webhook release manifest |
| VictoriaMetrics, vmagent, and vmalert | `v1.157.0` | Explicit custom-resource image tags |
| Alertmanager | `v0.32.2` | Explicit custom-resource image tag |
| OpenTelemetry Collector (k8s distribution) | `0.165.0` | Not installed by this profile; default image of the collector the KubeNeuron operator runs when `spec.observability.collector.mode` is `Managed` |
| vmalert-tool | `v1.157.0` | Not installed by this profile; runs the alert-rule tests of this repository |
| Prometheus (`promtool`) | `v3.16.0` | Not installed by this profile; checks the rule files and dashboards of this repository |
| Grafana | `12.4.17` | Not installed by this profile; see below |
| Kueue manifest and image | `v0.20.11` | Not installed by this profile; used by the workload examples' kind test |
| KubeRay operator chart | `1.7.1` | Not installed by this profile; used by the workload examples' kind test |
| Ray (CPU image) | `2.60.0-py311-cpu` | Not installed by this profile; the image of the KubeRay checkpoint example, and used by the workload examples' kind test |

The locked GPU Operator chart SHA-256 is
`59abb5852a24b3ae0ef757bfea3051f419acbf559ee5efd72f0672d28af56a68`.
The locked VictoriaMetrics Operator manifest SHA-256 is
`22eb3d1715487936c7fe6c997afc81a4ad52ef071fbc013f431e30d3350a4bad`.

The lock holds a SHA-256 for the four downloaded files: the GPU Operator
chart, the VictoriaMetrics Operator manifest, the Kueue manifest and the
KubeRay operator chart. The manifests of this profile name the
VictoriaMetrics, vmagent, vmalert, Alertmanager and Node Feature Discovery
images by version tag and digest
(`<tag>@sha256:<digest>`), with the digest the lock records for the image.
They name the NVIDIA images by version tag, not by digest. The
VictoriaMetrics Operator runs from the upstream manifest, which names its
image by version tag; the lock records a digest for that tag, and nothing in
this profile uses it. The operator also starts its config-reloader image
(`victoriametrics/operator:config-reloader-v0.75.2`) next to vmagent, vmalert
and Alertmanager; that is the operator's default, by version tag, and the
profile does not set it. The lock records a digest for twelve images
(VictoriaMetrics, vmagent, vmalert, Alertmanager, Node Feature Discovery,
the VictoriaMetrics Operator, vmalert-tool, Prometheus, the OpenTelemetry
Collector, Grafana, Ray and Kueue). If your cluster must run only images
named by digest, pin the NVIDIA images, the VictoriaMetrics Operator image
and its config-reloader image yourself.

`vmalertmanager.yaml` sets Alertmanager's `--enable-feature=utf8-strict-mode`
in `extraArgs`: the VictoriaMetrics Operator v0.75.2 sets that flag from the
version in the image tag and, by reading its code, does not do so when a
digest follows the tag. Keep that line while the image is named with a
digest.

The lock also carries an `images.grafana` entry (tag plus digest). The profile
installs no Grafana. The same image is the default image of the Grafana that
the KubeNeuron operator runs when `spec.observability.grafana.mode` is
`Managed`, unless the operator is started with its `--grafana-image` flag, and
the kind GPU observability fixture (`test/integration/gpu-observability/`)
provisions the checked-in `deploy/grafana` boards into it. Grafana is licensed
under AGPL-3.0; your cluster pulls the image from its publisher, and
KubeNeuron does not redistribute or change it.

The automated checks of this repository read these files, compare the values,
the manifests and this README with the lock, and check the files that the
`observability/` kustomization lists. A kind test
(`make test-dependencies-profile-kind`) installs the profile on a kind cluster
that has no GPU and no KubeNeuron: the GPU Operator with this profile's
values, the VictoriaMetrics Operator and the observability resources. It
checks that the rules load without an error and that the
`KubeNeuronControllerDown` alert reaches Alertmanager. It does not run the
driver, the container toolkit, the device plugin, GPU Feature Discovery,
dcgm-exporter or the MIG manager: they need a GPU node. In CI this test is an
optional job: it reports and does not block. `hack/hw-e2e.sh` installs a
variant of this profile (`driver.enabled=false`, `dcgm.enabled=true`) on a
cluster with GPU nodes; it runs only when started by hand, or from a weekly
schedule that is off unless a repository variable turns it on, and each run
waits for a person's approval.

No recorded run of this project has installed the NVIDIA driver through this
profile on a GPU node. With `driver.enabled: true` this project has installed
the profile only on kind clusters without a GPU. In this project's test round
of 15 December 2026 on Amazon EKS, AKS and GKE, with one NVIDIA Tesla T4 node
each, the driver came from the node image on EKS and from the cloud's own
installation on AKS and GKE. Only the EKS run installed the GPU Operator from
this profile as it stood then, with `driver.enabled=false` and
`dcgm.enabled=true`. There GPU Feature Discovery, the Node Feature Discovery
worker and the DCGM host engine ran on the GPU node, from the images that the
run resolved for the tags v0.19.3, v0.18.3 and 4.5.2-1-ubuntu22.04. The run
records do not show whether the validator, the container toolkit and
dcgm-exporter of this profile ran there, or whether this profile's device
plugin or the one that eksctl installed advertised the GPU. The driver manager
and the MIG manager did not run there: the driver was off, and the node was
labelled `nvidia.com/mig.capable=false`. The AKS and GKE runs did not install
the GPU Operator.

Two pins differ from the defaults of the GPU Operator chart v26.3.3: the
driver, where the chart's default is 580.126.20, and the MIG manager, where
the chart's default is v0.14.2. When read on 19 December 2026, NVIDIA's
[component matrix](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/platform-support.html)
for GPU Operator 26.3 listed driver 580.196.11 for v26.3.3, and listed MIG
manager 0.14.0 and 0.14.2 and not v0.14.5.

## What this profile installs

```text
NVIDIA GPU Operator -> dcgm-exporter Service ---+
KubeNeuron controller, agents and operator -----+
                                                |
                                                v
                                             VMAgent
                                                |
                                                v
                                            VMSingle
                                                |
                                                v
VMRule ----------------------------------> VMAlert -> VMAlertmanager
                                                       |            \
                                                       v             v
                               KubeNeuron controller webhook   human-default receiver
                               (Gpu* alerts and                (ShadowGpu* and the other
                                KubeNeuronAgentDown)            KubeNeuron* alerts)
```

Three VMRules are deployed from `observability/rules.yaml`: `kubeneuron-gpu`
(the controller-facing `Gpu*` alerts and KubeNeuron self-monitoring),
`kubeneuron-gpu-recording` (the v0.7 canonical and derived `kubeneuron_gpu_*`
recording rules, no alerts) and `kubeneuron-gpu-shadow` (the v0.7
`ShadowGpu*` alerts, which route to humans only; see
[Shadow-only alert routing](#shadow-only-alert-routing)).

The generated in-cluster integration endpoints are:

| Dependency | Endpoint |
|---|---|
| VictoriaMetrics | `http://vmsingle-kubeneuron.kubeneuron-monitoring.svc:8429` |
| Alertmanager | `http://vmalertmanager-kubeneuron.kubeneuron-monitoring.svc:9093` |
| Controller webhook target | `http://kubeneuron-controller.kube-neuron.svc:8080/api/v1/webhooks/alertmanager` |

For a KubeNeuron custom resource that uses this profile, keep the KubeNeuron
collector off and declare the store and Alertmanager of this profile as
external endpoints. If you want the Grafana that the KubeNeuron operator runs,
point its datasource at the same store:

```yaml
observability:
  collector: {mode: Disabled}
  store:
    mode: External
    endpoint: http://vmsingle-kubeneuron.kubeneuron-monitoring.svc:8429
  grafana:
    mode: Managed
    datasource: {url: http://vmsingle-kubeneuron.kubeneuron-monitoring.svc:8429}
  alertmanager:
    mode: External
    endpoint: http://vmalertmanager-kubeneuron.kubeneuron-monitoring.svc:9093
```

The repository sample (`config/samples/kubeneuron_v1alpha1_kubeneuron.yaml`)
carries the collector, store and Grafana lines above as comments, beside its
default of a Managed collector, store and Grafana, and names this profile's
Alertmanager endpoint. While the collector is `Disabled`, KubeNeuron sends no
metrics to `store.endpoint`; the address above is the store's query address,
the one the Grafana datasource uses. The field is described as an OTLP/HTTP
base URL, which for VictoriaMetrics ends in `/opentelemetry`: a `Managed`
collector would need that form, and this profile was not run with one.

## Prerequisites and decisions

Before installation, confirm all of the following:

- The operator has cluster-administrator access and has `kubectl` v1.31 or
  newer (the install steps use `kubectl wait --for=create`), Helm 4, `curl`,
  `sha256sum`, `jq` 1.6 or newer, `openssl`, and Bash (step 2 of the
  installation runs `hack/wait-for-crds.sh` of this repository). The Helm
  commands on this page were not run with Helm 3.
- The Kubernetes and host OS/container-runtime combination appears in the
  [NVIDIA GPU Operator 26.3 platform support matrix](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/platform-support.html).
- GPU nodes have compatible kernels and homogeneous supported operating-system
  versions, or use a reviewed pre-installed driver configuration.
- No incompatible cluster-wide Node Feature Discovery installation already
  exists. If one does, set `nfd.enabled: false` in
  [gpu-operator/values.yaml](gpu-operator/values.yaml).
- Decide whether GPU Operator installs the driver. This profile explicitly
  enables driver `580.196.11`, the toolkit, device plugin, and bounded automatic
  driver rollout. Set `driver.enabled: false` only after validating the
  pre-installed-driver path in NVIDIA's documentation.
- A `ReadWriteOnce` StorageClass can bind the VMSingle `100Gi` request. Set an
  explicit `storageClassName` in `observability/vmsingle.yaml` if the cluster
  has no suitable default, and decide its PV reclaim policy before continuing.
- The cluster can pull from `nvcr.io`, `registry.k8s.io`, and the image
  registries listed in the lock.
- This is a dedicated VictoriaMetrics Operator installation. If the cluster
  already has a compatible shared operator, reuse it deliberately and do not
  later remove its release or CRDs.

The GPU namespace enforces the privileged Pod Security level because NVIDIA's
node operands require host access. Review that exception under the cluster's
security policy.

## Install in dependency order

Run commands from the repository root. Downloading and verifying artifacts
before applying them prevents a mutable remote response from bypassing the
lock.

```sh
PROFILE=deploy/kubernetes/dependencies
ARTIFACT_DIR="$(mktemp -d)"

GPU_CHART="$ARTIFACT_DIR/gpu-operator-v26.3.3.tgz"
helm pull gpu-operator \
  --repo https://helm.ngc.nvidia.com/nvidia \
  --version v26.3.3 \
  --destination "$ARTIFACT_DIR"
printf '%s  %s\n' \
  59abb5852a24b3ae0ef757bfea3051f419acbf559ee5efd72f0672d28af56a68 \
  "$GPU_CHART" | sha256sum -c -

VM_OPERATOR_MANIFEST="$ARTIFACT_DIR/vm-operator-v0.75.2-no-webhook.yaml"
curl -fsSL \
  https://github.com/VictoriaMetrics/operator/releases/download/v0.75.2/install-no-webhook.yaml \
  -o "$VM_OPERATOR_MANIFEST"
printf '%s  %s\n' \
  22eb3d1715487936c7fe6c997afc81a4ad52ef071fbc013f431e30d3350a4bad \
  "$VM_OPERATOR_MANIFEST" | sha256sum -c -
```

### 1. NVIDIA GPU Operator

Review `gpu-operator/values.yaml` against the target platform before running
the Helm command. Keep the deterministic release name `gpu-operator`; the
upgrade and removal procedures depend on it.

```sh
kubectl apply -k "$PROFILE/gpu-operator"
helm upgrade --install gpu-operator "$GPU_CHART" \
  --namespace gpu-operator \
  --values "$PROFILE/gpu-operator/values.yaml" \
  --wait \
  --timeout 30m

kubectl wait --for=jsonpath='{.status.state}'=ready \
  clusterpolicy/cluster-policy --timeout=30m
kubectl rollout status daemonset/nvidia-dcgm-exporter \
  --namespace gpu-operator --timeout=15m
kubectl get endpointslices --namespace gpu-operator \
  -l kubernetes.io/service-name=nvidia-dcgm-exporter
kubectl get nodes -o json | jq \
  '.items[] | select(.status.allocatable["nvidia.com/gpu"] != null) |
   {name: .metadata.name, gpus: .status.allocatable["nvidia.com/gpu"]}'
```

Do not continue until `cluster-policy` is ready, every intended GPU node
reports the expected allocatable GPU count, and the `nvidia-dcgm-exporter`
Service has endpoints.

### 2. VictoriaMetrics Operator

The no-webhook artifact intentionally avoids a cert-manager dependency. Its
CRDs are larger than the client-side-apply annotation limit, so use
server-side apply. The script `hack/wait-for-crds.sh` then reads each of the
five CRDs until its `Established` condition is `True`, for up to 300 seconds
for all five together. It stops at once when it cannot read a CRD, and it
names the CRD when it stops.

```sh
kubectl apply --server-side \
  --field-manager=kubeneuron-dependencies \
  -f "$VM_OPERATOR_MANIFEST"

bash hack/wait-for-crds.sh 300 \
  crd/vmsingles.operator.victoriametrics.com \
  crd/vmagents.operator.victoriametrics.com \
  crd/vmalertmanagers.operator.victoriametrics.com \
  crd/vmalerts.operator.victoriametrics.com \
  crd/vmrules.operator.victoriametrics.com
kubectl rollout status deployment/vm-operator \
  --namespace vm --timeout=10m
```

The remote Kustomize entry point in `victoria-metrics-operator/` exists for
rendering and comparison. The checksum-verified local artifact above is the
authoritative installation path.

### 3. Observability resources

The aggregate `observability/kustomization.yaml` is useful for rendering and
later idempotent convergence. Initial installation is deliberately staged so
each dependency has a readiness gate.

```sh
kubectl apply -f "$PROFILE/observability/namespace.yaml"
```

Alertmanager sends alerts to the KubeNeuron controller with a bearer token. It
reads the token from the Secret `kubeneuron-alertmanager-webhook-token` in
`kubeneuron-monitoring`, and the controller compares it with the token in its
own Secret, so both Secrets must hold the same token. The Alertmanager Pod does
not become ready without this Secret. Create it now, in one of two ways.

If KubeNeuron is not installed yet, generate a new token straight into the
Secret. The command does not print the token, does not put it on a command
line and does not write it to a file. If `openssl` is missing or fails, the
command stops and creates no Secret. Step 4 copies the token to KubeNeuron
from this Secret.

```sh
openssl rand -hex 32 | tr -d '\n' |
  kubectl create secret generic kubeneuron-alertmanager-webhook-token \
    --namespace kubeneuron-monitoring --from-file=token=/dev/stdin \
    --dry-run=client -o json |
  jq -e '(.data.token // "" | @base64d) as $token |
    if $token | test("^[0-9a-f]{64}$") then . else error("no 64-character token was generated") end' |
  kubectl create -f -
```

If KubeNeuron is already installed, copy its token; do not generate a new one.
The command uses the one-command installer's default names: the Secret
`kubeneuron-webhook-token` in the namespace `kube-neuron`. For an installation
made from the Helm chart or by hand, use the installation's namespace and the
Secret and key named in `spec.notifications.webhookToken`; see
[docs/install.md](../../../docs/install.md#4-tokens-and-notifications).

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

With the Secret in place, whichever way you created it, apply the remaining
resources in this order. The commands wait for the volume claim, the
Deployments and the Alertmanager Pod that the VictoriaMetrics operator
creates, first until each exists and then until it is bound or ready.

```sh
kubectl apply -f "$PROFILE/observability/vmsingle.yaml"
kubectl wait --for=create --timeout=10m \
  pvc/vmsingle-kubeneuron --namespace kubeneuron-monitoring
kubectl wait --for=jsonpath='{.status.phase}'=Bound --timeout=10m \
  pvc/vmsingle-kubeneuron --namespace kubeneuron-monitoring
kubectl wait --for=create --timeout=10m \
  deployment/vmsingle-kubeneuron --namespace kubeneuron-monitoring
kubectl rollout status deployment/vmsingle-kubeneuron \
  --namespace kubeneuron-monitoring --timeout=10m

kubectl apply -f "$PROFILE/observability/vmagent.yaml"
kubectl wait --for=create --timeout=10m \
  deployment/vmagent-kubeneuron --namespace kubeneuron-monitoring
kubectl rollout status deployment/vmagent-kubeneuron \
  --namespace kubeneuron-monitoring --timeout=10m

kubectl apply -f "$PROFILE/observability/vmalertmanager.yaml"
kubectl wait --for=create --timeout=10m \
  pod/vmalertmanager-kubeneuron-0 --namespace kubeneuron-monitoring
kubectl wait --for=condition=Ready --timeout=10m \
  pod/vmalertmanager-kubeneuron-0 --namespace kubeneuron-monitoring

kubectl apply -f "$PROFILE/observability/vmalert.yaml"
kubectl wait --for=create --timeout=10m \
  deployment/vmalert-kubeneuron --namespace kubeneuron-monitoring
kubectl rollout status deployment/vmalert-kubeneuron \
  --namespace kubeneuron-monitoring --timeout=10m

kubectl apply -f "$PROFILE/observability/rules.yaml"
kubectl get vmsingle,vmagent,vmalertmanager,vmalert,vmrule \
  --namespace kubeneuron-monitoring
```

In a separate terminal, port-forward `service/vmagent-kubeneuron` on port
`8429` and inspect `/targets`. Then port-forward
`service/vmsingle-kubeneuron` on port `8429` and query
`DCGM_FI_DEV_GPU_TEMP`. Do not treat the profile as healthy until every
intended dcgm-exporter endpoint is up and a DCGM series is queryable.

### 4. KubeNeuron

If you generated the token in step 3, copy it from the Alertmanager Secret to
KubeNeuron's token Secret before you install KubeNeuron. The names below are
the one-command installer's defaults. The installer keeps a
`kubeneuron-webhook-token` Secret that already exists and does not replace its
token. If you copied the token of an installed KubeNeuron in step 3, skip this
block.

```sh
kubectl create namespace kube-neuron
kubectl -n kubeneuron-monitoring get secret kubeneuron-alertmanager-webhook-token -o json |
  jq -e --arg sourceKey token '
    (.data[$sourceKey] // "") as $value |
    if $value == "" then error("Source Secret has no value for key \($sourceKey)")
    else {apiVersion: "v1", kind: "Secret",
          metadata: {name: "kubeneuron-webhook-token", namespace: "kube-neuron"},
          data: {token: $value}} end' |
  kubectl create -f -
```

Install KubeNeuron CRDs/operator separately only after the dependencies are
healthy. Apply a reviewed KubeNeuron resource with the endpoints above last.
The Alertmanager receiver can exist before the controller and will retry, but
that temporary delivery failure is not dependency readiness.

## dcgm-exporter metrics profile (reliability profile)

[gpu-operator/values.yaml](gpu-operator/values.yaml) creates a
`kubeneuron-dcgm-metrics` ConfigMap through the chart-supported
`dcgmExporter.config` fields, and ClusterPolicy points dcgm-exporter at it.
Since v0.7 the list is the **reliability profile**: exactly the tier T0
(baseline) and tier T1 (reliability) fields of the
[GPU metric catalog](../../../docs/reference-gpu-metrics.md) that carry a
canonical `kubeneuron_gpu_*` mapping and are not deferred, each under the
series name the pinned exporter uses for its field id. A unit test in
`internal/gpucatalog` pins the list to the catalog in both directions, so a
field cannot be added to one without the other.

**What this changes, and what it does not.** The profile adds observability
only: it tells the exporter to emit more series. It adds no detector
threshold and no playbook, and it starts no remediation. The
controller-facing `Gpu*` rules in the `kubeneuron-gpu` VMRule still read
only the nine series the v0.6.1 profile listed; every series the reliability
profile adds is read by the recording rules only (the
`kubeneuron-gpu-recording` VMRule, which produces the canonical and derived
`kubeneuron_gpu_*` series), and the only alerts over those are the
shadow-only `ShadowGpu*` rules, which route to humans and open no incident.
The agent's own GPU health path (`dcgmi dmon` on field 230 and `nvidia-smi`)
is unchanged and independent of this profile.

**Unvalidated by construction.** Only the nine v0.6.1 series were ever
scraped by a recorded run of this project (Tesla T4, v0.6.0-era). Every other
row is listed from NVIDIA documentation and has not been observed on any GPU
by this project. Several are documented as absent on the Tesla T4 (NVLink
counters, row remapping), unknown for it (memory temperature and its limit,
the unrepairable-memory flag) or unvalidated anywhere (the sync-boost,
board-limit and reliability throttle counters 242/243/245, the DCGM 4.x
field 1507). The exporter is expected to skip a field the GPU does not report
rather than fail to start; that expectation is an assumption the hardware
gate checks, not something this profile asserts. Deliberately absent:
`DCGM_FI_DEV_XID_ERRORS` (230, a sticky last-XID gauge with no canonical
series), `DCGM_FI_DEV_GPU_RECOVERY_ACTION` (1523, cataloged only),
`DCGM_FI_DEV_PSTATE` (190), every profiling field except the PCIe byte rates
(`DCGM_FI_PROF_*`, tier T2, including the NVLink byte rates 1011/1012) and
every vGPU field.

### Rollout

The profile is the default of this directory: the `helm upgrade --install`
in step 1 applies it. On an existing installation, re-run the same command
with the updated values and let the exporter pick the ConfigMap up:

```sh
helm upgrade gpu-operator "$GPU_CHART" \
  --namespace gpu-operator \
  --values "$PROFILE/gpu-operator/values.yaml" \
  --wait \
  --timeout 30m
kubectl rollout restart daemonset/nvidia-dcgm-exporter --namespace gpu-operator
kubectl rollout status daemonset/nvidia-dcgm-exporter \
  --namespace gpu-operator --timeout=15m
```

GPU Operator updates the ConfigMap in place; dcgm-exporter reads its metrics
list at start, so the restart is what makes the new list take effect. Verify
with a series the v0.6.1 profile did not have, for example
`DCGM_FI_DEV_ECC_SBE_VOL_TOTAL` or `DCGM_FI_DEV_POWER_USAGE`, on the
exporter's `/metrics` or in VMSingle. A series documented as absent for the
GPU model (for example any `DCGM_FI_DEV_NVLINK_*` on a Tesla T4) is expected
to be missing, not zero.

### Rollback

Rolling back is the same command with the v0.6.1 list. Replace
`dcgmExporter.config.data` in `gpu-operator/values.yaml` with the nine-series
list below (byte-for-byte the v0.6.1 content), then run the rollout commands
above:

```yaml
    data: |-
      # Format: DCGM FIELD, Prometheus metric type, help message
      DCGM_FI_DEV_ECC_DBE_VOL_TOTAL, counter, Total volatile double-bit ECC errors.
      DCGM_FI_DEV_ECC_DBE_AGG_TOTAL, counter, Total aggregate double-bit ECC errors.
      DCGM_FI_DEV_ROW_REMAP_PENDING, gauge, Whether a row remap is pending.
      DCGM_FI_DEV_ROW_REMAP_FAILURE, gauge, Whether row remapping has failed.
      DCGM_FI_DEV_UNCORRECTABLE_REMAPPED_ROWS, counter, Uncorrectable remapped rows.
      DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL, counter, Total NVLink flow-control CRC errors.
      DCGM_FI_DEV_PCIE_REPLAY_COUNTER, counter, Total PCIe retries.
      DCGM_FI_DEV_CLOCK_THROTTLE_REASONS, gauge, Active clock-throttle reason bitmask.
      DCGM_FI_DEV_GPU_TEMP, gauge, GPU temperature in degrees Celsius.
```

Every controller-facing alert rule reads one of these nine or, for
`GpuExporterDown`, the exporter's scrape `up` series, so the
incident-opening rules keep their inputs. What the rollback removes is the
input of the v0.7 layer built on the added series: the canonical and derived
`kubeneuron_gpu_*` series they fed stop being recorded (no rule synthesises
a zero, so they go absent), the v0.7 dashboards show No data for those
panels, and the shadow alerts over them fall silent. Nothing breaks, and the
forward rollout restores all of it. To take the v0.7 rules out as well,
`kubectl delete vmrule kubeneuron-gpu-recording kubeneuron-gpu-shadow
--namespace kubeneuron-monitoring`; the controller-facing `kubeneuron-gpu`
VMRule is a separate object and keeps working. No controller, agent or
store state is involved in either step.

## Scrape label contract (dcgm-exporter series)

[observability/vmagent.yaml](observability/vmagent.yaml) declares, in its
`dcgm-exporter` job, which labels a dcgm-exporter series carries and where
each comes from. Everything in it is observability only: it copies or
derives labels that already exist, invents none, and starts nothing. **No
shipped rule or dashboard may require an optional label** (`node_pool`,
`mig_profile`, `cluster`, `pod`/`namespace`/`container`): a query over those
must work when the label is absent. A unit test in `internal/depprofile`
parses the inline scrape config as relabel rules and evaluates them, so the
table below is pinned, not described.

| Label | Source | When the source is missing |
|---|---|---|
| `node` | relabel of the pod's node name (`__meta_kubernetes_pod_node_name`) | always present for pod-backed endpoints |
| `gpu_uuid` | metric relabel copying the exporter's `UUID` label; `UUID` is kept | the exporter always sets it |
| `gpu_model` | metric relabel copying the exporter's `modelName` label; `modelName` is kept | the exporter always sets it |
| `gpu`, `pci_bus_id`, `device`, `Hostname` | exporter | as emitted |
| `pod`, `namespace`, `container` | exporter's Kubernetes mapping | empty while no workload holds the GPU; optional |
| `node_pool` | node label via `attach_metadata: {node: true}`, lowest precedence first: `kubeneuron.io/node-pool` (manual fallback), `karpenter.sh/nodepool`, `cloud.google.com/gke-nodepool`, `eks.amazonaws.com/nodegroup` (wins when several exist); each rule matches only a non-empty value (`regex: (.+)`) | **absent**, never an empty string or `unknown`; optional |
| `mig_profile` | metric relabel copying the exporter's `GPU_I_PROFILE`, which exists only with MIG enabled | absent without MIG (always absent on a Tesla T4); optional and unvalidated |
| `cluster` | **administrator-provided**: `spec.externalLabels.cluster` on the VMAgent resource (VictoriaMetrics operator field). Not set by default and not derivable from in-cluster metadata | absent; optional |
| `driver` | **intentionally absent** (see below) | absent |

### Setting `cluster`

No in-cluster object names the cluster, so this profile ships no default and
no placeholder. If more than one cluster writes into one store, stamp the
name on every series vmagent writes by setting `externalLabels` on the
VMAgent resource. Either add it to a copy of `observability/vmagent.yaml`:

```yaml
spec:
  externalLabels:
    cluster: prod-eu-west-1
```

or patch the installed resource in place (the operator rolls the vmagent
Deployment):

```sh
kubectl patch vmagent kubeneuron --namespace kubeneuron-monitoring \
  --type merge \
  -p '{"spec": {"externalLabels": {"cluster": "prod-eu-west-1"}}}'
kubectl rollout status deployment/vmagent-kubeneuron \
  --namespace kubeneuron-monitoring --timeout=10m
```

To remove it, patch `{"spec": {"externalLabels": null}}`. The label is
present exactly when you set it; nothing shipped assumes it exists. If
series of the controller or of the nodes reach the store by another sender
as well, set the same `cluster` there in the same step; `docs/operations.md`
says what the liveness alerts do in between.

### Driver label decision (v0.7 M2)

`driver` is **not** produced. Two candidate sources exist, and neither has
been verified end to end by this project, so neither is wired in:

- GPU Feature Discovery (`gfd.enabled: true` in the values, image `v0.19.3`)
  labels nodes with `nvidia.com/cuda.driver-version.full` (and the deprecated
  `nvidia.com/cuda.driver.major`/`.minor`/`.rev`). With node metadata
  attached, a relabel of
  `__meta_kubernetes_node_label_nvidia_com_cuda_driver_version_full` would
  carry it. The label name is documented upstream; that the pinned GFD sets
  it on the nodes this profile runs on has not been observed by any run of
  this project.
- dcgm-exporter can stamp `DCGM_FI_DRIVER_VERSION` as a label on every
  series when the metrics CSV lists it with type `label` (its stock
  `default-counters.csv` does). This profile does not list it, because the
  profile is pinned to the catalog's metric fields and a `label` row is not
  one; adding it is a separate, reviewed change.

Until one path is verified in a cluster, no rule or dashboard may assume a
`driver` label, and the fail-slow peer group is `(cluster, gpu_model)`
without it. A placeholder would be worse than absence: it would make peers
of GPUs that are not.

### Read-only access to nodes

`attach_metadata: {node: true}` makes vmagent list and watch Node objects
through the Kubernetes API. This profile ships no RBAC of its own for that.
The VictoriaMetrics operator generates, for every VMAgent it reconciles in
cluster-wide mode, a ClusterRole and ClusterRoleBinding named
`monitoring:kubeneuron-monitoring:vmagent-kubeneuron`, bound to the
ServiceAccount `vmagent-kubeneuron` it also creates, and that role grants
`get`, `list`, `watch` on core `nodes`, `nodes/metrics`, `services`,
`endpoints`, `pods` and `namespaces`, and on endpointslices and ingresses. It
also grants `get` alone on the `/metrics` non-resource URLs and on two
OpenShift resources, `routers/metrics` and `registry/metrics`. No write verb
is granted. This was verified in
the VictoriaMetrics operator v0.75.2 source
(`internal/controller/operator/factory/vmagent/rbac.go`, functions
`getClusterWideRules` and `createK8sAPIAccess`), not assumed from
documentation; a unit test fails if the operator pin changes without this
statement being re-verified.

Two conditions keep that role in place, and the same test pins both in
`observability/vmagent.yaml`: the resource must not set
`serviceAccountName` (a custom account would not be bound to the generated
role) and must not set `ingestOnlyMode: true` (then the operator generates
no scrape RBAC at all). The operator must also run cluster-wide, which the
pinned `install-no-webhook.yaml` does (`WATCH_NAMESPACE` is empty); an
operator restricted to a namespace list generates namespaced Roles without
`nodes`, and `node_pool` would then be silently absent on every series. In
that configuration, add a ClusterRole with exactly `get`, `list`, `watch` on
core `nodes` bound to `vmagent-kubeneuron`; nothing more is needed and
nothing more should be granted.

## Shadow-only alert routing

The `kubeneuron-gpu-shadow` VMRule (canonical file
`configs/vmalert/gpu-shadow-rules.yaml`, group `gpu-shadow`) carries the v0.7
`ShadowGpu*` alerts: PCIe link width degraded, NVLink link degraded,
fail-slow, thermal headroom low, memory thermal headroom low, memory beyond
repair and row remap pending. They read only the recorded `kubeneuron_gpu_*`
series, never a dcgm-exporter series directly, and they are observation for
humans: no shadow alert opens an incident or reaches the controller. The
boundary is enforced at three levels, each pinned by a unit test
(`internal/detect/shadow_isolation_test.go`,
`internal/depprofile/shadow_routing_test.go`):

1. **Names.** Every alert is `ShadowGpu*`, never `Gpu*`, so the controller
   webhook route in `observability/vmalertmanager.yaml`
   (`alertname =~ "Gpu.*|KubeNeuronAgentDown"`) cannot match it.
2. **Routing.** Every rule carries `kubeneuron_shadow="true"`, and the
   Alertmanager config has an explicit route for that label to the
   `human-default` receiver placed *before* the webhook route, with
   `continue: false`. The routing test evaluates the rendered route tree:
   a shadow label set lands on `human-default`, and a `GpuDoubleBitEccVolatile`
   label set still lands on `kubeneuron`, unchanged.
3. **Code.** No `ShadowGpu*` name is in the controller's alert-to-class map,
   whose content is pinned to its pre-v0.7 golden list, so the controller
   would drop a shadow alert as unknown even if it were mis-routed.

The label is spelled `kubeneuron_shadow` because Prometheus label names are
`[a-zA-Z_][a-zA-Z0-9_]*`; a Kubernetes-style spelling with a dot and a
slash is invalid in rule labels, Alertmanager matchers and `ALERTS{}`
selectors, and a test forbids that spelling (and its underscore-sanitised
form) anywhere in `configs/`, `deploy/` and `docs/`.
Every shadow rule has `severity: info`. The `human-default` receiver is a
placeholder in this profile (an empty receiver drops notifications), so wire
it to a real channel before expecting to see a shadow alert outside the
dashboards, which read them from vmalert's `ALERTS{kubeneuron_shadow="true"}`
series. Disabling the shadow layer is `kubectl delete vmrule
kubeneuron-gpu-shadow --namespace kubeneuron-monitoring`; the controller
holds no state about it. Each shadow alert has a runbook entry in
`docs/runbooks.md`, and no shadow rule has been exercised against GPU
hardware by this project.

## Alert-rule scope

The following problem classes the controller can map from an alert name
have no shipped rule in this profile, because no scraped series carries
them (the agent reports driver hangs, lost devices and failed diagnostics
through its own event path, not through a metric an alert could read):

- `GpuLost`
- `GpuDriverHang`
- `GpuDcgmDiagFailed`

They may be added only with an input series, a scrape configuration and an
integration test proving that series exists. `KubeNeuronAgentDown` does
ship (group `gpu-liveness`, read from the `kubeneuron-agent` scrape job).
Hardware-specific DCGM fields can still be absent on unsupported GPU models;
validate rule inputs against every target GPU family before relying on them.

## Upgrade order

Never make dependency upgrades from the KubeNeuron reconciler. Update the
lock, values, and manifests through a separate reviewed change, verify new
artifact checksums, read every intervening upstream release note, and keep
KubeNeuron remediation in `DryRun` throughout the maintenance window.

Read this before step 2 when the cluster runs VictoriaMetrics Operator
v0.73.1, the release the profile of v1.0.0-rc.2 names, and this profile
brings v0.75.2:

- Coming from the profile of v1.0.0-rc.2, steps 2 and 3 can replace the
  Pods of vmagent, vmalert and Alertmanager more than once. In one
  rehearsal on a kind cluster, from that profile, each of these three
  Pods was replaced twice and the VMSingle Pod once. The rehearsal did
  not record the cause. By reading, the first replacement follows the new
  operator of step 2: each of the three runs the operator's
  config-reloader; its image changes with the operator, and by the
  upstream update notes of v0.75.0 it gets a new argument,
  `--target-dir`. The second follows step 3: this profile brings newer
  versions of the four images and names them with a digest.
- Alertmanager in this profile has no persistent volume. By reading the
  profile, its silences and its notification log do not survive a
  replacement of its Pod: an alert you silenced can notify again, and an
  alert that is still firing can be sent again. This was not checked in
  the rehearsal. Note the silences you need before step 2 and set them
  again after step 3, not between the two steps.
- The manifest of step 2 changes the ClusterRole `vm-operator`. The
  operator gets two new rights on Pods, `patch` and `delete`, and every
  verb on NetworkPolicies. These apply in all namespaces of the cluster.
  Several rules that allowed every verb now name the verbs, and the
  operator no longer reads CustomResourceDefinitions.
- Apply the whole manifest, as step 2 says, not only the Deployment.
  By the upstream update notes of v0.75.0, the VTAgent
  CustomResourceDefinition must be installed and the operator's
  ClusterRole must allow `vtagents`, also when VTAgent is not used;
  without them the operator stops. By reading the upstream code, v0.74.0
  and later also look up NetworkPolicies on each reconcile and fail
  without the new right.
- The manifest adds two CustomResourceDefinitions, `vldistributed` and
  `vtagents` in the group `operator.victoriametrics.com`. This profile
  creates no object of either kind, and the operator still needs the
  `vtagents` one, as said above. The manifest removes none.

1. Back up or snapshot the VMSingle volume and record current CR, workload,
   target, and rule health. This README gives no command for the backup; use
   the snapshot method of your storage or the backup tooling that
   VictoriaMetrics documents. The backup covers the profile's VMSingle only,
   not a metrics store that KubeNeuron runs itself (`Managed` under
   `spec.observability`).
2. Apply the new checksum-verified VictoriaMetrics Operator CRDs/operator
   server-side. Wait for `deployment/vm-operator` before touching its CRs. The
   commands are the download block and the block of install step 2, unchanged.
3. Update and apply one lifecycle file at a time, waiting between them:
   `vmsingle.yaml`, `vmagent.yaml`, `vmalertmanager.yaml`, `vmalert.yaml`, then
   `rules.yaml`. Do not run the namespace line or the token commands of
   install step 3 again; no command of the upgrade changes the Alertmanager
   token Secret.

   The README of v1.0.0-rc.2 has no command that creates the Secret
   `kubeneuron-alertmanager-webhook-token`. If the profile was installed from
   that README, check that the Secret exists before this step, and if it does
   not, create it as install step 3 describes:

   ```sh
   kubectl get secret kubeneuron-alertmanager-webhook-token --namespace kubeneuron-monitoring
   ```

   Do not reuse the waits of install step 3 here. On an upgrade the objects
   they wait for already exist, and in rehearsals some of them returned while
   the Pod from before the upgrade was still the ready one. The commands below
   wait after each apply until the VictoriaMetrics operator has seen the
   object's new generation and reports it `operational`, and for the three
   Deployments they then run `kubectl rollout status`. After `rules.yaml` they
   compare the names and expressions of the applied rules with the rules
   vmalert serves, every 5 seconds for up to 10 minutes. They need `jq`.

   ```sh
   kubectl apply -f "$PROFILE/observability/vmsingle.yaml"
   generation=$(kubectl get vmsingle/kubeneuron --namespace kubeneuron-monitoring \
     -o jsonpath='{.metadata.generation}')
   kubectl wait --for=jsonpath='{.status.observedGeneration}'="$generation" \
     --timeout=10m vmsingle/kubeneuron --namespace kubeneuron-monitoring
   kubectl wait --for=jsonpath='{.status.updateStatus}'=operational \
     --timeout=10m vmsingle/kubeneuron --namespace kubeneuron-monitoring
   kubectl rollout status deployment/vmsingle-kubeneuron \
     --namespace kubeneuron-monitoring --timeout=10m

   kubectl apply -f "$PROFILE/observability/vmagent.yaml"
   generation=$(kubectl get vmagent/kubeneuron --namespace kubeneuron-monitoring \
     -o jsonpath='{.metadata.generation}')
   kubectl wait --for=jsonpath='{.status.observedGeneration}'="$generation" \
     --timeout=10m vmagent/kubeneuron --namespace kubeneuron-monitoring
   kubectl wait --for=jsonpath='{.status.updateStatus}'=operational \
     --timeout=10m vmagent/kubeneuron --namespace kubeneuron-monitoring
   kubectl rollout status deployment/vmagent-kubeneuron \
     --namespace kubeneuron-monitoring --timeout=10m

   kubectl apply -f "$PROFILE/observability/vmalertmanager.yaml"
   generation=$(kubectl get vmalertmanager/kubeneuron --namespace kubeneuron-monitoring \
     -o jsonpath='{.metadata.generation}')
   kubectl wait --for=jsonpath='{.status.observedGeneration}'="$generation" \
     --timeout=10m vmalertmanager/kubeneuron --namespace kubeneuron-monitoring
   kubectl wait --for=jsonpath='{.status.updateStatus}'=operational \
     --timeout=10m vmalertmanager/kubeneuron --namespace kubeneuron-monitoring

   kubectl apply -f "$PROFILE/observability/vmalert.yaml"
   generation=$(kubectl get vmalert/kubeneuron --namespace kubeneuron-monitoring \
     -o jsonpath='{.metadata.generation}')
   kubectl wait --for=jsonpath='{.status.observedGeneration}'="$generation" \
     --timeout=10m vmalert/kubeneuron --namespace kubeneuron-monitoring
   kubectl wait --for=jsonpath='{.status.updateStatus}'=operational \
     --timeout=10m vmalert/kubeneuron --namespace kubeneuron-monitoring
   kubectl rollout status deployment/vmalert-kubeneuron \
     --namespace kubeneuron-monitoring --timeout=10m

   kubectl apply -f "$PROFILE/observability/rules.yaml"
   want=$(kubectl get vmrule --namespace kubeneuron-monitoring -o json |
     jq -c '[.items[].spec.groups[].rules[] |
       "\(if (.alert // "") != "" then .alert else .record end) \(.expr | tostring | gsub("^\\s+|\\s+$"; ""))"] | sort')
   served=no
   for attempt in $(seq 1 120); do
     if kubectl get --raw "/api/v1/namespaces/kubeneuron-monitoring/services/http:vmalert-kubeneuron:8080/proxy/api/v1/rules" |
       jq -e --argjson want "$want" '[.data.groups[].rules[] |
         "\(.name) \(.query | gsub("^\\s+|\\s+$"; ""))"] | sort == $want' >/dev/null; then
       served=yes
       break
     fi
     sleep 5
   done
   if [ "$served" = yes ]; then
     echo "vmalert serves the applied rules"
   else
     echo "vmalert does not serve the applied rules after 10 minutes" >&2
     false
   fi
   ```

   For Alertmanager the wait relies on the status the operator reports. The
   rules check compares rule names and expressions only, not labels,
   annotations or `for`. When a file changes the Pod of VMSingle or of
   Alertmanager, there is a time with no ready Pod of that component: each has
   one replica, and the old Pod is removed before the new one is ready.
4. Upgrade GPU Operator independently with the newly verified chart archive:

   ```sh
   helm upgrade gpu-operator "$GPU_CHART" \
     --namespace gpu-operator \
     --values "$PROFILE/gpu-operator/values.yaml" \
     --wait \
     --timeout 30m
   ```

   Wait for `cluster-policy` readiness, GPU allocatable resources, exporter
   endpoints, and vmagent targets after the rollout.
5. Upgrade KubeNeuron separately, as
   [docs/upgrade.md](../../../docs/upgrade.md) describes, after steps 2 to 4
   have ended without an error and the waits named in step 4 have ended. When
   KubeNeuron runs its own metrics store, rules engine or Grafana (`Managed`
   under `spec.observability`, which the one-command installer sets for a new
   installation unless told otherwise), the new operator can come with other
   images for them, and the upgrade then replaces their Pods too. The backup
   of step 1 does not cover their data.

Steps 2 and 3 as written here were rehearsed once on a kind cluster without a
GPU and without KubeNeuron installed, from the profile of v1.0.0-rc.2 with the
Alertmanager token Secret created first, to this one, and then run once more
with nothing changed. In that rehearsal the waits of each component ended only
after its new Pod was ready, and the rules check only after vmalert served the
applied rules. That rehearsal ran when both profiles named VictoriaMetrics
Operator v0.73.1. Steps 2 and 3 were rehearsed once more on such a
cluster, with the Secret created first, from the profile of v1.0.0-rc.2
with v0.73.1 to this one with v0.75.2: afterwards vmalert served every
group of `rules.yaml` with no error, and a second run of the same steps
replaced no Pod.
The `helm upgrade` of step 4 was run once, in another rehearsal on such a
cluster: no driver, device plugin, DCGM or MIG manager Pod ran, so it shows
the GPU Operator's new values in the `ClusterPolicy`, not a driver rollout.
Steps 2 and 3 with the Alertmanager token Secret missing were rehearsed once
on such a cluster: the Secret check ended with NotFound, and after the Secret
was created as install step 3 describes, the step 3 block ended with a ready
Alertmanager Pod. No backup was made with a command of this README, which
gives none for step 1, and step 5 was not run to a released version.

Do not downgrade VictoriaMetrics storage or NVIDIA driver components merely
by restoring an older tag. Check the upstream compatibility and rollback
instructions first; on-disk formats and host changes can make a tag rollback
unsafe.

## Removal order and retained data

Removal is the reverse dependency order. Keep both upstream operators running
until they have finalized their custom resources.

1. Remove KubeNeuron configuration/root resources and its runtime first, after
   making a separate decision about the controller's SQLite data.

   For an installation made with `install.sh`, this is `install.sh --uninstall`;
   [Remove an installation and keep its data](../../../docs/uninstall.md#remove-an-installation-and-keep-its-data)
   describes it. That uninstall does not remove the KubeNeuron operator, its
   permissions or the KubeNeuron CRDs, and this section gives no step for
   removing them: docs/uninstall.md says how to remove the operator and lists
   what to review afterwards. Unless it is run with `--delete-data`, the
   uninstall also leaves `/var/lib/kube-neuron` on every node where an agent
   ran, with the local action journal (`actions.jsonl`) and the event queue
   (`spool.jsonl`); the same page says what these files can hold and how to
   delete them.

   If you created `kubeneuron-webhook-token` yourself in step 4, the uninstall
   of the installer in this repository keeps it and prints
   `kept secret/kubeneuron-webhook-token: no install.sh label`. The Secret holds
   a credential; delete it yourself with the command below. The uninstall of the
   v1.0.0-rc.2 installer deletes this Secret itself, and by its code so does
   that of v1.0.0-rc.1; the command then ends with `NotFound`, and there is
   nothing left to delete.

   ```sh
   kubectl -n kube-neuron delete secret kubeneuron-webhook-token
   ```

   No step in this section deletes the namespace `kube-neuron` that install step
   4 creates. If it is still there after KubeNeuron is removed and nothing else
   uses it, you can delete it yourself. Read this first: deleting the namespace
   deletes everything in it, and that includes the volume claims that the
   installer's uninstall keeps unless it is run with `--delete-data`. For the
   installation name `kubeneuron` of install step 4 these are
   `kubeneuron-controller-state`, the controller's SQLite store with the
   incidents and their audit history, and `kubeneuron-metrics-store`, the
   metrics store that KubeNeuron runs itself; each is there only if the
   installation used it. Where the reclaim policy of their volumes is `Delete`,
   the volumes and their data can be deleted with the claims. Copy or snapshot
   what you must keep before you run the command. This section gives no command
   for that; for the controller's SQLite store see
   [SQLite workflow store: backup and restore](../../../docs/operations.md#sqlite-workflow-store-backup-and-restore).
   When the operator runs in this namespace, the command also deletes the
   operator's Deployment; objects outside the namespace, such as the operator's
   ClusterRoles and the KubeNeuron CRDs, stay.

   ```sh
   kubectl delete namespace kube-neuron
   ```

2. Stop evaluation and delivery, then ingestion:

   ```sh
   kubectl delete -f "$PROFILE/observability/rules.yaml" --wait
   kubectl delete -f "$PROFILE/observability/vmalert.yaml" --wait
   kubectl delete -f "$PROFILE/observability/vmagent.yaml" --wait
   kubectl delete -f "$PROFILE/observability/vmalertmanager.yaml" --wait
   kubectl delete secret kubeneuron-alertmanager-webhook-token --namespace kubeneuron-monitoring
   ```

   The Alertmanager token Secret is in none of the profile's manifests, so the
   first four deletes leave it. The last line deletes it.

3. Back up/snapshot VMSingle and inspect the StorageClass and PV reclaim
   policy. Delete VMSingle only when its data disposition is explicit:

   ```sh
   kubectl delete -f "$PROFILE/observability/vmsingle.yaml" --wait
   kubectl get pvc,pv --namespace kubeneuron-monitoring
   ```

   `removePvcAfterDelete: false` preserves `pvc/vmsingle-kubeneuron` when the
   VMSingle CR is deleted. Deleting the namespace still deletes that PVC; a
   `Delete` reclaim policy can then destroy its PV and data. Leave the
   namespace/PVC in place, or snapshot/copy the data and verify the retained
   PV, before deleting the namespace. Do not use `kubectl delete -k
   observability` as a shortcut. The `kubectl get pvc,pv` line above lists the
   claims of that namespace and every PersistentVolume of the cluster, because a
   PersistentVolume has no namespace. In a rehearsal on a kind cluster without a
   GPU, the profile was installed again over the kept namespace and claim:
   VMSingle used the same claim and served series written before the removal.
4. Remove VictoriaMetrics Operator only if it is dedicated to this profile and
   no VictoriaMetrics CR remains anywhere in the cluster:

   ```sh
   kubectl get vmsingle,vmagent,vmalertmanager,vmalert,vmrule --all-namespaces
   kubectl delete -f "$VM_OPERATOR_MANIFEST" --wait
   ```

   Its release manifest includes cluster-wide CRDs. Removing it while another
   installation uses those CRDs is destructive.
5. Remove GPU Operator last, and only if no other GPU workload depends on it:

   ```sh
   helm uninstall gpu-operator --namespace gpu-operator --wait
   kubectl delete -f "$PROFILE/gpu-operator/namespace.yaml" --wait
   ```

   `operator.cleanupCRD: false` intentionally leaves NVIDIA CRDs for an
   explicit cluster-administrator cleanup. NVIDIA driver modules can remain
   loaded after Helm removal; follow the upstream uninstall procedure before
   deleting CRDs, unloading modules, or rebooting nodes.

   In a rehearsal of these removal steps on a kind cluster without a GPU and
   without KubeNeuron installed, these were still there after the last command,
   besides the namespace `kubeneuron-monitoring` with the VMSingle claim and the
   NVIDIA CRDs named above: the three Node Feature Discovery CRDs
   (`nodefeatures.nfd.k8s-sigs.io`, `nodefeaturerules.nfd.k8s-sigs.io` and
   `nodefeaturegroups.nfd.k8s-sigs.io`), with no objects; on each node the empty
   directory `/etc/kubernetes/node-feature-discovery/features.d/`; and, on the
   machine that ran the install, the directory `$ARTIFACT_DIR` with the two
   downloaded files. Check that nothing else in the cluster uses Node Feature
   Discovery before you delete these CRDs. This is what was seen on that
   cluster, not a full list for every cluster, and it does not cover what the
   uninstall of KubeNeuron leaves; for that see step 1 and docs/uninstall.md.

VMSingle retains metrics for 30 days but this profile provides no backup job.
Alertmanager has no persistent volume, so silences and notification state are
ephemeral. The NVIDIA images, the VictoriaMetrics Operator image and its
config-reloader image are named by version tag only; pin them by digest
before relying on this profile in production.

## Deliberate exclusions

- cert-manager: not needed because the VictoriaMetrics Operator
  `install-no-webhook` artifact is used.
- PostgreSQL: the KubeNeuron controller supports it as the HA workflow
  store, but this dependency profile does not provision a PostgreSQL server
  — bring your own and reference its DSN Secret in `spec.workflowStore`.
- ClickHouse: raw-event archive ingestion is not implemented and the operator
  rejects enabled archive configuration.
- Grafana, node_exporter, ingress, external authentication, TLS, HA, and
  automated backup: outside this reference profile.
- NVIDIA GDS/GDRCopy, vGPU/VFIO, KubeVirt/Kata sandbox, and confidential
  computing operands: explicitly disabled in the base values; enable and pin
  them only in a reviewed platform-specific overlay.
- KubeNeuron operator/controller/agent images: built and released separately;
  the repository sample names the controller and agent images by release
  tag, not by digest.
- KubeNeuron-agent alert rules: excluded until their metrics path exists, as
  described above.

## Official upstream references

- [NVIDIA GPU Operator 26.3 installation](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/getting-started.html)
- [NVIDIA GPU Operator 26.3 release notes](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/release-notes.html)
- [NVIDIA GPU Operator 26.3 uninstall](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.3/uninstall.html)
- [NVIDIA GPU Operator v26.3.3 release](https://github.com/NVIDIA/gpu-operator/releases/tag/v26.3.3)
- [VictoriaMetrics Operator setup](https://docs.victoriametrics.com/operator/setup/)
- [VictoriaMetrics Operator v0.75.2 release](https://github.com/VictoriaMetrics/operator/releases/tag/v0.75.2)
- [VictoriaMetrics Operator VMSingle lifecycle and storage](https://docs.victoriametrics.com/operator/resources/vmsingle/)
- [VictoriaMetrics v1.157.0 release](https://github.com/VictoriaMetrics/VictoriaMetrics/releases/tag/v1.157.0)
- [Alertmanager v0.32.2 release](https://github.com/prometheus/alertmanager/releases/tag/v0.32.2)
