# KubeNeuron — Design Document

> This document is the architecture and its invariants (see §2.4): the seams,
> the concurrency/lifecycle rules, and the reasoning behind them. For the
> current capability surface, `README.md` and the
> [capability matrix](reference-capabilities.md) are the quickest references.

KubeNeuron monitors NVIDIA GPU clusters for hardware and driver failures and
drives a configurable, audited escalation ladder. The controller runs on
Kubernetes: it accepts no other platform.

The Kubernetes control-plane paths (workflow walk, action queue, operator API,
CLI, approvals, authenticated registration) are implemented;
`executionMode: Enabled` is a supported, off-by-default mode gated by
`spec.safety.destructiveExecution`. Dry-run remains the default.

## 1. Goals and non-goals

### Goals

- Detect the GPU failure catalog (XID errors, ECC faults, row-remap
  exhaustion, thermal/power events, NVLink/PCIe degradation, and driver
  hangs) quickly enough for operational response.
- Select remediation from typed, declarative policy and playbook data.
- Automate only actions that pass dry-run, concurrency, cooldown, approval,
  verification, and audit controls.
- Keep desired Kubernetes configuration separate from durable incident and
  workflow state.
- Preserve seams for Kubernetes and bare-metal actuation without coupling the
  core incident model to one scheduler.

### Non-goals

- KubeNeuron is not a general node-health system; use established node tooling
  for unrelated disk, network, and kernel problems.
- It is not a scheduler or workload retry service.
- Hardware validation is NVIDIA-only. AMD detection ships unvalidated and
  Intel is a seam; the per-vendor grading lives in
  `docs/reference-capabilities.md`, which CI machine-checks against the
  code in both directions.
- The KubeNeuron operator does not run Alertmanager, PostgreSQL, or
  ClickHouse. External installations or their dedicated upstream operators
  own their storage, backup, and upgrades. Metrics are the exception when
  `spec.observability` asks for it: a `Managed` collector, store, or Grafana
  is run by the operator (§2.3).

## 2. Architecture

### 2.1 Components and maturity

KubeNeuron builds four custom Go binaries. The operator is the Kubernetes
desired-state control plane; the controller is the runtime incident/workflow
control plane.

| Component | Runs on | Responsibility | Current state |
|---|---|---|---|
| **`kubeneuron-operator`** | Kubernetes control plane | Watch KubeNeuron CRDs, validate and compile configuration, reconcile runtime ConfigMaps and controller/agent workloads. | Implemented: compiles the configuration kinds into runtime ConfigMaps, reconciles the controller and agent workloads, issues TLS material with `spec.tls.issuer: Operator`, and runs the `Managed` observability components. |
| **`kubeneuron-controller`** | Runtime control plane | Ingest signals, correlate incidents, select playbooks, apply safety gates, execute and verify steps, persist audit data. | Implemented: full state walk, durable action queue, approvals, escalation, transactional audit, operator REST API. |
| **`kubeneuron-agent`** | Every GPU node | Watch kernel events, publish inventory and signals, spool during outages, execute local actions. | Registration/events use mTLS plus Pod-bound Kubernetes identity. Kernel watcher with reopen, fsynced spool with replay dedup, action-queue polling, a node-local exclusive action journal (intent/lease/outcome recovery), nvidia-smi driver with idle-check, diag/bundle/guarded-reboot actions. |
| **`kubeneuronctl`** | Operator workstation | Inspect state, decide approvals, trigger supported operations, and pause/resume automation. | The commands work against the operator REST API; `passwd` only prints a bcrypt password hash for `spec.auth.users`, locally. |

Supporting integrations are not KubeNeuron binaries:

| Integration | Responsibility | Current repository state |
|---|---|---|
| dcgm-exporter / node_exporter | GPU and host metrics | A pinned GPU Operator profile supplies dcgm-exporter; node_exporter remains outside the reference dependency profile. |
| VictoriaMetrics / vmagent / vmalert | Metric storage, scraping, and rule evaluation | With `spec.observability.store.mode: Managed` the operator runs a single-node VictoriaMetrics on a PersistentVolumeClaim and vmalert with the shipped rules; the installer asks for it on a new installation. The pinned upstream-operator profile under `deploy/kubernetes/dependencies` (vmagent, VMSingle, vmalert, Alertmanager) is a separate administrator workflow for an `External` store. |
| Alertmanager | Group and route alerts to the controller and humans | Nothing in KubeNeuron runs one. The pinned profile routes to the implemented webhook; a `Managed` store's vmalert sends its alerts to the controller without one. Approval interaction does not exist. |
| SQLite | Single-process development store | Implemented for controller incidents/audit foundations. |
| PostgreSQL | Durable workflow store for HA operation | Implemented and operator-accepted: DSN from a mounted Secret, leader-elected controller pair. The shared store tests run on both stores (see §2.5). |
| ClickHouse | Optional raw-event archive | Not implemented: `spec.archive.clickHouse` may only be omitted or `Disabled`. |
| Grafana | Dashboards and external drill-through | `Managed` runs the official Grafana image with the store as its datasource and the KubeNeuron dashboards provisioned; `External` is the administrator's own Grafana. Remediation decisions, evidence, and audit remain in the native controller console. |

### 2.2 Kubernetes API and operator reconciliation

The `kubeneuron.io/v1alpha1` API contains eight cluster-scoped kinds. Each schema
has a status subresource, and the reconciler publishes generation-bound
`Ready` status on the root installation and on every selected child
configuration kind.

| Kind | Desired state |
|---|---|
| `KubeNeuron` | Root installation: target namespace, images, execution mode, safety settings, workflow store, TLS references, and observability/archive integration declarations. |
| `GPURemediationPolicy` | Priority-ordered mapping from a normalized problem class to a playbook. |
| `GPUPlaybook` | Typed steps selected from a closed action enum, with approval and failure/escalation metadata. |
| `GPUSignalMapping` | Declarative XID / alert / neutral-fault-code overrides compiled into signal-mappings.yaml and applied by the detection catalog to agent events, alerts, and the signals read from Node conditions and DRA device taints that carry an XID or an NVIDIA fault code; the others keep their built-in class (§2.4c). Label matchers, and a source without its matcher, are rejected at admission and when the configuration compiles. |
| `GPUMaintenanceWindow` | Time-bounded automation pause for selected nodes; compiled into windows.yaml and enforced by the reconcile walk. The node selector takes `matchLabels` only: the API rejects a nonempty `matchExpressions` list. |
| `GPUNodeConfig` | Per-node settings compiled into node-configs.yaml; `paused` is the complete per-node pause set (SSH/BMC refs rejected fail-closed). |
| `AcceleratorRuntimeProfile` | Server-owned driver/DCGM/capability contract that narrows accelerator actions; it never enables execution by itself. |
| `GPUAutonomyPlan` | Declarative, time-bounded autonomy record. The operator validates it and writes its status; the runtime does not act on it. Simulations, approvals, rollout observations and audit belong to the separate plans created through the controller's API. |

The configuration objects use `spec.kubeNeuronRef` to select their root
`KubeNeuron` object. `GPUAutonomyPlan` deliberately has its own narrow
envelope and cannot be turned into a hardware action by a GitOps write alone.
The intended reconciliation boundary is:

```text
KubeNeuron + referenced configuration CRs
                  |
                  v
        validate supported subset
                  |
                  v
 deterministic policies/playbooks/config digest
                  |
                  +----> runtime ConfigMaps
                  +----> controller ServiceAccount, Service, PVC, Deployment, PDB
                  +----> agent ServiceAccount and DaemonSet
                  +----> root status conditions and observed digest
```

The current reconciler performs that core compile/converge path. It rejects
several values the runtime cannot consume rather than silently ignoring them,
defaults an omitted execution mode to `DryRun`, and watches all eight kinds.
Runtime configuration kinds compile into policies/playbooks YAML,
`windows.yaml`, `signal-mappings.yaml`, `node-configs.yaml`, and
accelerator-profile data, and the configuration digest covers every runtime
file. A change of the compiled configuration does not roll a workload: the
kubelet updates the mounted ConfigMaps, the controller re-reads them every 15
seconds and applies a new digest in place on every replica, and a file that
fails to parse leaves the previous configuration in force while steps other
than notifications are held until the files load. The agents do not
read the configuration snapshot. `GPUAutonomyPlan` is validated and receives
a status; the runtime does not act on the resource. The plans created
through the controller's durable operational API are separate records, and
that API owns their frozen simulation, distinct approvals, rollout observations, and effect hand-off. A value the runtime cannot consume fails closed: the API rejects
SSH/BMC references, a maintenance window's nonempty `matchExpressions`, and
a signal mapping with label matchers or with a `source` other than `xid`
with `xidCodes`, `alertmanager` with `alertName` or `fault` with `faults`;
the compile rejects such a signal mapping as well. A configuration that
fails to compile publishes nothing for its installation: the root and every
configuration object of the installation report `Ready=False` with
`CompilationFailed` and the error, and the controller keeps the configuration
published before. A maintenance window saved with `matchExpressions`, or a
signal mapping saved with label matchers or such a source, before the API
rejected them therefore holds back every configuration change of its
installation until it is corrected or removed; the windows published before
keep their selectors and schedules.
SQLite state is mounted from an owned, grow-only PersistentVolumeClaim.
Readiness requires a Bound, fully resized claim and current observed
Deployment/DaemonSet generations; the agent readiness endpoint specifically
requires a durable controller registration acknowledgment within the
configured stale window, and the Pod propagates a failure after its next
10-second readiness probe. A versioned capability preflight prevents a new
narrow-payload agent from posting to a legacy full-node registration endpoint;
coordinated rolling-upgrade behavior is not implemented. Reconciliation
failures overwrite stale Ready state. The reconciler wires the authenticated
agent ingress described below, issues the installation's TLS material when
`spec.tls.issuer: Operator` (foreign material is read and warned about, never
replaced), and publishes generation-bound Ready status on every selected child
configuration kind. It renews the two 90-day leaves (controller server and
agent client) before they expire. It does not renew a CA (ten years): from 45
days before a CA expires, the root reports `TLSMaterialValid=False` with
`CARotationRequired`, nothing else in the installation converges, and a
person issues new CAs as `docs/operations.md` describes. When a CA the
operator issued did not sign the certificate in a leaf Secret without the
operator's label, the root reports the same condition with
`LeafNotSignedByCA`, replaces nothing, and the rest converges. Per-workload TLS
revisions roll exactly the consumers that mount changed material. With
`spec.workflowStore.type: Postgres` the controller also mounts the server-CA
bundle, with which the standby verifies the leader on its pair connection, so
a change of the server CA rolls the controller as well as the agents. The operator
does not check the availability of an `External` collector or store: their
condition says so with the reason `External`. The one exception is an
`External` store with a `Managed` collector: there `ObservabilityStoreReady`
says whether the store accepts what the collector sends, from the
collector's delivery counters. Store backup is a controller
API (`GET /api/v1/backup`), not an operator-scheduled policy. When the root
is deleted, owner-reference garbage collection removes what it owns; a
retained SQLite claim (§8) and the claim of a `Managed` store have no owner
and stay.

`spec.observability` declares each metrics component as `Managed`, `External`,
or `Disabled`. With `Managed` the operator runs it in the installation
namespace: an OpenTelemetry Collector for `collector`, a single-node
VictoriaMetrics on a PersistentVolumeClaim plus vmalert with the shipped
rules for `store`, and Grafana for `grafana`. An `External` collector or
store may carry a credential Secret (`authorizationSecretRef`) that the
operator never reads. The `alertmanager` block is informational and the
deprecated `victoriaMetrics` block is never a metrics destination. ClickHouse
may only be omitted or explicitly disabled. The installer asks for `Managed`
on a new installation. The version-pinned reference profile under
[`deploy/kubernetes/dependencies`](https://github.com/kubeneuron/kubeneuron/tree/main/deploy/kubernetes/dependencies)
is a separate cluster-administrator workflow: nothing in KubeNeuron applies
it.

The manual install order from a source tree is shown below. The generated
CRDs use Kubernetes quantity CEL functions and conservatively require
Kubernetes 1.29 or newer.

```sh
kubectl apply -k config/default
kubectl apply -k config/samples
```

[`config/default`](https://github.com/kubeneuron/kubeneuron/tree/main/config/default) installs the generated CRDs, RBAC, and
operator deployment. [`config/samples`](https://github.com/kubeneuron/kubeneuron/tree/main/config/samples) contains a
development root/configuration set. Samples and image references must be
reviewed before use; installation success is not a production-readiness
signal.

### 2.3 Runtime data flows

The metrics path follows `spec.observability`. With the `Managed` components:

```text
kubeneuron-agent / controller metrics (OTLP), dcgm-exporter (scraped)
  -> OpenTelemetry Collector -> VictoriaMetrics -> vmalert
  -> POST /api/v1/webhooks/vmalert/api/v2/alerts on kubeneuron-controller
```

With the pinned upstream-operator profile:

```text
dcgm-exporter / kubeneuron-controller / agent / operator metrics
  -> vmagent -> VictoriaMetrics -> vmalert -> Alertmanager
  -> POST /api/v1/webhooks/alertmanager on kubeneuron-controller
```

Both receivers are implemented and authenticated: operator-managed
installations require a bearer token (`spec.notifications.webhookToken`), and
the routes fail closed when the token is unconfigured. An unknown severity
label falls back to the class's default severity. An alert for a node the
controller does not know is dropped only while the operator API is enabled
(`spec.notifications.operatorAPIToken`, which the installer and the sample
set): without it the controller cannot read its inventory and accepts the
node name from the alert labels.

The discrete-event path is:

```text
kernel /dev/kmsg, DCGM and nvidia-smi reads (and the AMD and AWS Neuron sources)
  -> kubeneuron-agent parses and classifies
  -> POST /api/v1/events on kubeneuron-controller
  -> durable incident/event handling
```

The HTTP event and registration receivers, kernel watcher, and on-disk spool
exist. Registration uses a versioned narrow agent-owned payload, returns
success only after a store upsert, server-stamps the heartbeat, and drives
agent readiness from a recent acknowledgment. It does not overwrite
the node metadata registration does not carry, such as the labels read from the
Kubernetes Node, and fails closed against a legacy full-node registration route.
Spool replay is bounded, FIFO, and leaves a failed tail on disk. Registration
and event transport authentication plus Kubernetes node authorization exist
on the operator path, and the store keeps the Kubernetes Node UID of each node
and of each accelerator report. HTTP 202 for an event means it is committed:
the event row and its outbox entry are written in one store transaction
before the answer, and a failed write answers 503, so the agent keeps the
event and sends it again. The controller classifies the row read back from
the outbox, so an event committed before a restart still opens its incident.
The agent does not link NVML: its NVIDIA readings come from the kernel log,
DCGM, and nvidia-smi.

#### Agent identity boundary

The controller separates public HTTP on port 8080 from agent ingress on port
8443. Health and the alert webhooks are registered only on the public
listener; registration capability/heartbeat and events are registered only on
8443. With `spec.workflowStore.type: Postgres` the public routes are also
served on Pod port 8090, which the controller Service targets there and which
the standby carries to the leader; probes and metrics stay on 8080 on every
replica. The agent listener requires TLS 1.3 and a client certificate signed
by the configured agent-client CA bundle. There is no plaintext redirect or
fallback.

Four installation-local Secret references are required on the root CR. Their
`namespace` fields must be omitted; the operator always resolves them in
`spec.namespace`:

1. controller serving `tls.crt`/`tls.key`, with `serverAuth` and the exact
   controller Service DNS SAN;
2. the agent-client CA bundle;
3. a shared fleet client `tls.crt`/`tls.key`, whose current, non-CA
   `clientAuth` leaf is valid for at most 100 days and has exactly one URI SAN:
   `spiffe://kubeneuron.io/installation/<root-UID>/agent`;
4. the controller-server CA bundle used by agents.

CA references default to the key `ca.crt` and may select another key. Key-pair
references may not select a single key. This design requires no service mesh,
cert-manager, or external PKI service. Who issues the material follows
`spec.tls.issuer`. With `Operator`, which the installer sets, the operator
issues the CAs and leaves itself, keeps each CA's signing key in a Secret of
its own, and owns what it issues: those Secrets are deleted with the
`KubeNeuron` resource. With `External`, the API default, the four Secrets come
from an existing PKI or another issuer; the operator reads them, warns about
material it cannot use, and never replaces a Secret it does not own. The
operator reads Secrets by name and live: it neither caches nor watches them.
Its Role grants `get`, `create`, and `update` on Secrets only in the
installation namespaces, without `list`, `watch`, or `delete`. Beyond TLS it
also creates and owns the admin Secret of a `Managed` Grafana.

With `issuer: Operator` a first installation has no TLS step of its own: the
operator issues the material once the root exists, and the pending managed
workloads start. With `issuer: External` a first installation creates
`spec.namespace`, installs the CRDs/operator, creates the root with the
intended four Secret names, and reads the root UID. The administrator then
issues the server and fleet leaves, creates the two key-pair and two CA-bundle
Secrets, and lets the pending managed workloads start. The kind harness
performs exactly this `External` bootstrap with ephemeral local CAs.

The shared fleet leaf proves installation membership only. Node authorization
comes from a second proof on every request: a twenty-minute projected,
Pod-bound ServiceAccount token with audience `kubeneuron-controller`. The
agent rereads the token file for every request. The controller reuses a
successful token review for up to 60 seconds and never past the token's
expiry; after that it asks the Kubernetes API again. On every request it
checks the Pod and ServiceAccount UIDs from the token against its cached view
of the cluster, which follows the API through a watch. So an agent's access
ends when the controller sees the Pod's deletion through the watch, or, if the
watch lags, when the next token review is rejected by the Kubernetes API.
The controller also checks the Running Pod's labels, ServiceAccount, DaemonSet
owner, node binding and Node. An unsynchronized informer or missing object
triggers a live GET. The JSON node name
must equal this server-derived principal; a mismatch is rejected before any
backend mutation. Missing/invalid credentials return 401, valid credentials
for the wrong identity return 403, and Kubernetes API infrastructure failures
return 503.

Both proofs are required. Server authentication prevents the projected bearer
token from being sent to an impersonated controller. The fleet certificate
gates installation membership but is shared, while the Pod-bound token
identifies the current workload/node but is not accepted without that
independent client-certificate gate.

Certificates and CA pools are loaded at process start; there is no hot
reload. When the data of a mounted TLS Secret changes under the same name, the
operator rolls, at its next reconcile, exactly the workloads that mount it
(with a PostgreSQL store, the server CA rolls the controller too). Routine renewal
with `issuer: Operator` works that way. For Secrets of your own,
`hack/tls-rotate.sh` rotates through immutable, uniquely versioned Secrets and
reference-driven process rollouts; it refuses a TLS Secret that has an
owner, so it does not rotate the material the operator issued. It advances
exactly one server or client direction through `TrustExpanded`,
`LeafActivated`, and explicitly approved `OldTrustRetired` annotations. The
current transaction marker also binds the declared Secret names, CA keys, and
UIDs; it rejects opposite-direction/same-ID collisions,
plan substitution, phase-relevant target replacement under the same name/with
a new UID when a phase is applied, and reuse of the currently recorded
terminal ID. A resume run of a phase already recorded also checks that the
Secrets the root references in that phase still have the UIDs the plan
bound. IDs must be
globally unique because the marker is overwritten by the next transaction.
It validates Secret shape, immutability, and non-ownership, then waits for the
exact workload Secret reference, rollout, root generation/phase, and root
readiness; with `spec.workflowStore.type: Postgres` a server-CA phase waits
for the controller as well. A controller rollout is complete only after every
managed agent's registration acknowledgment sequence advances from a baseline
taken after the replacements are ready (one replica with SQLite, two with
PostgreSQL), avoiding cross-node clock comparisons. The sequence counts
durable acknowledgments in the agent's memory, so an agent Pod that replaced
one in the baseline passes with its first acknowledgment.
Recorded phases are resumable convergence checks. A phase patch is a
`resourceVersion` compare-and-swap against the root the helper validated; when
the operator's status write wins that race, the helper re-reads the root and
retries (bounded, default five times) only if `spec.tls` and every TLS
transaction annotation are unchanged, accepts a root that already carries
exactly the planned result, and otherwise fails closed with a drift diagnostic.
Ordered rollback works before contraction, while `rollback-retirement`
restores overlap trust after a failed final contraction before leaf/trust
rollback. Rollback validates only the remaining material it needs, and the
helper never owns or deletes input Secrets. A step that moves a CA reference
from another key to the default `ca.crt` removes the old key from the root.

Routine server ordering is agents trusting old+new server CAs, controller
activation of the new server leaf, then agents trusting only the new server
CA. Routine client ordering is the controller trusting old+new client CAs,
agents activating the new fleet leaf, then the controller trusting only the
new client CA. Only one direction may be active in the helper at a time. Ref
changes naturally map server-leaf/client-CA changes to the controller
Deployment and client-leaf/server-CA changes to the agent DaemonSet, and,
with a PostgreSQL store, server-CA changes to the controller too. With
SQLite the controller is a single `Recreate` replica, so its TLS phases cause
real ingress downtime; this is not zero-downtime rotation.

The helper is an operator-adjacent offline procedure, not an operator-enforced
transaction or candidate validator. Direct root edits can bypass it. It does
not parse candidate certificate chains before rollout, issue or renew
certificates, schedule expiry, implement CRL/OCSP, pin leaves, or orchestrate
emergency revocation. Bad material fails through workload/root readiness and
can be rolled back while overlap trust remains. Leaf renewal under an unchanged
CA does not revoke a stolen old leaf; effective revocation requires removing
the old CA and terminating all processes that loaded it. Actions reach the
agent over this same authenticated channel: the agent polls the durable
action queue.

The remediation path is:

```text
signal -> correlate incident -> policy/playbook selection
  -> safety admission -> optional approval -> execute typed action
  -> verify health and quiet window -> resolve or escalate
  -> persist every transition and decision
```

This path is implemented for dry-run operation and exercised end to end by
`test/e2e`: the reconcile loop advances incidents through observe thresholds,
gate admission, approval parking, execution, verification quiet windows,
escalation, and flap quarantine, persisting every transition with its audit
row in one store transaction. Actions dispatch through a durable work queue
that the agent polls over its authenticated channel. Hardware effects remain
bounded by the configured runtime profile, current evidence,
destructive-execution scope, approvals, and deployed agent capabilities; a
supported driver/runtime combination still requires the deployment's
qualification procedure.

When an agent has no actions to run, it waits up to 15 seconds between polls, so it can take that long, plus the time of the request itself, before the agent picks up a newly queued action. After processing an action, the agent checks for the next one immediately.

The approval path parks an incident in `AWAITING_APPROVAL`, records an
authenticated decision and channel, and expires it after a TTL without ever
auto-approving. REST, CLI, and the native control panel record decisions;
Slack interactive delivery remains an optional integration.

### 2.4 Platform and actuation seams

Actuation is split into three concerns:

1. **Inventory** — nodes and GPUs known to the runtime. Kubernetes inventory
   is based on native objects; bare metal uses inventory data and eventual
   agent registration.
2. **Workload control** — cordon, drain/eviction, and uncordon through the
   `internal/platform` interface. A Kubernetes implementation exists; wider
   workflow integration is incomplete.
3. **Node actuation** — typed local actions through `internal/actuator`.
   The agent, through the durable action queue, is the node-action path. The
   API rejects SSH and BMC references, which no actuator consumes, and a CRD
   cannot carry an arbitrary node command.

Deployment mapping:

| Concern | Kubernetes operator path | Bare metal / local path |
|---|---|---|
| desired configuration | cluster-scoped CRDs | YAML configuration files |
| agent | operator-managed DaemonSet | not supported |
| controller | operator-managed Deployment | not supported: the controller accepts only the Kubernetes platform |
| metrics/alerting | `Managed` components run by the operator, or external services | Compose or external services |
| node discovery | Kubernetes API plus agent registration | inventory file plus agent registration |

Only the operator-managed Kubernetes column has the current authenticated
identity wiring. Legacy static Kubernetes, Compose, and systemd assets still
describe the retired plaintext/bare-metal path; current fail-closed binaries
do not form a supported runtime from those assets.

### 2.4a The action registry (`internal/action`)

Every action KubeNeuron can take — playbook-visible or runtime-only — is one
declarative record in a single registry, keyed by its wire string
(`platform.drain`, `agent.gpu_reset`, ...). A record declares everything the
rest of the system needs to know about the action:

- **Executor kind** (platform / agent / verify / notify) — controller dispatch
  derives from it, not from string prefixes.
- **Safety-gate class** (`GateAction`) — every gated step takes the global
  remediation slot of its target; the class decides whether the reboot cap
  applies too and keys the step's cooldown.
- **`ForcesApproval`** — the compiler refuses the step unless it declares
  `approval: Required`, and the walk parks the step for approval whatever the
  playbook says.
- **`Destructive`** — the controller's blast-radius confinement
  (`spec.safety.destructiveExecution.nodeSelector`) refuses the step on any
  node it cannot prove is inside the declared scope. Quiesce is in this set:
  standing down DCGM and the device plugin degrades a node like a drain does.
- **`CapabilityGate`** — the runtime-evidence gate (today: NVIDIA reset
  requires a fresh, profile-matched accelerator report).
- **`CloudPrimitive`** — the provider capability a cloud action needs; the
  operator rejects a playbook whose configured provider lacks it.

The operator compiler, controller dispatch, playbook validation, safety gate,
and confinement all read the registry. A few controller paths also name
actions by wire string, for behavior the registry does not declare: which
steps take a node out of service, which node steps claim repair ownership,
the steps around a cloud recycle or replacement, and the add-first
successor. The reboot cap also lists
`power_cycle`, which has no record: no playbook or actuator emits it. Adding
an action is one registry record plus its executor, and an entry in those
lists where it applies — tests pin the CRD enum ↔ registry bijection and the
exact destructive set.

### 2.4b The cloud provider seam (`pkg/cloud`)

Node-scope remediation on virtualized instances (where a PCI-level GPU reset
is impossible — seen on an EKS cluster with one NVIDIA T4) is a cloud concern behind a
provider-neutral seam. Each provider registers by name and owns three things:

1. **Its providerID scheme** — `InstanceID(providerID)` parses the
   Kubernetes node providerID in the provider's own format; the platform
   layer never learns any scheme.
2. **Its primitives** — `Recycle` (stop/start: tears down and re-establishes
   GPU passthrough in place) and `Replace` (terminate for the autoscaler).
3. **Its capability declaration** — static, credential-free, queried by the
   operator at compile time so a `RecycleNode`/`ReplaceNode` playbook that a
   policy reaches, directly or through `onFailure`, is rejected when the
   configured provider cannot perform it. A playbook no policy reaches never
   runs, so it is not checked: the cloud pack's optional recycle ladder does
   not invalidate an AKS or GKE installation.

Capabilities are provider-scoped; **viability is instance-scoped**.
`CheckRecycle` renders a per-instance verdict (typed
`cloud.ErrRecycleNotViable`) — the AWS provider refuses stop/start for
autoscaling-group members, whose group would terminate a stopped instance
mid-recycle. The controller consults it at the incident's turn for a check
with the cloud provider once a `recycle_node` step is current, asks a second
time when the answer is a refusal, and escalates at admission only when the
second answer refuses too, instead of asking a human to approve a step that
will fail by timeout; `RecycleNode` re-checks before issuing the
stop. On AWS no recycle reaches EC2, whatever the instance: the registry
declares stop/start, so the operator accepts such a playbook, but the
provider the controller builds does not offer it, so the guard refuses every
recycle before it calls the provider; the verdict only brings the refusal of
an autoscaling-group member forward to admission.
Before it asks the cloud, the step writes a `cloud-recycle-requested`
row with its action ID, and the pin update after the recycle carries the same
ID. A step recovered after a restart is done if its pin update is there, and
goes to a person if only its request is: the cloud is not asked twice for one
step attempt. A request that cannot be written is not sent. A recycle the guard
refuses before it calls the provider writes `cloud-recycle-not-asked` with the
same ID, and its recovery takes the ladder's ordinary path. A replacement
through a provider that records no delete intent of its own does the same
with `cloud-replace-requested` and `cloud-replace-not-asked`; its proof is the
step's successful outcome, which names the same ID. The package imports only the standard library; SDKs are linked only by
the binaries that wire a provider. Adding a cloud is a new package plus one
registry line.

**Add-first replacement** is an optional second contract,
`cloud.SuccessorProvider`, declared by `Capabilities.AddFirst`. The controller
drives one operation per attempt (`<incident>-a<attempt>`) through
planned → requested → created and persists the record on the incident after
every call, so a restart continues it and never grows the pool twice. The
plan is recorded before the first request; the request time is recorded
before the request. The controller, not the provider, decides that the
successor is ready (Ready, schedulable, joined and agent-registered after the
request, accelerators at least the old node's), and only then lets the rung
cordon the old node. When the old node's agent reported no devices (a vendor
it does not inventory), the successor is ready when it is Ready, has at least
the old node's allocatable accelerator resources and its agent has registered
since the request; the health of the successor's devices is not checked then; `ReplaceWithSuccessor` removes the old instance and
restores the pool's size. The controller records that delete on the incident
before it sends it. If the call does not answer, even across a restart, it
keeps the successor and reads from the pool how far the delete got; with a
provider that cannot read its pool, the replacement goes to an operator no
later than an hour after the record.
An abandoned operation — timeout, rejection,
resolution, a new attempt — is released: a successor running only DaemonSet
pods is removed; anything else, and any pool change the provider cannot
attribute (`ErrNeedsOperator`), is handed to an operator and never changed
again automatically. A provider without the contract keeps today's
behaviour: `AddFirst` holds, `RemoveFirst` is unchanged. Its mirror,
`cloud.RemoveFirstChecker`, is optional too: a provider whose pools may
refuse remove-first (GKE, for Autopilot or a fixed-size pool of unequal
zones) answers `CheckRemoveFirst` before each step that cordons, drains,
evicts GPU workloads or replaces, and the controller holds that step with
the reason; KubeNeuron does not start it. A provider
whose pool must have its size set back after the delete implements
`cloud.PlannedRemoveFirstProvider`: the controller records the plan on the
incident (`remove_first`) before the first call, again before the delete,
and after every step, and the reconcile pass finishes an open plan from the
record alone, one per pool.
A provider that implements `ReplaceNamedWithIntent` records the machine
before it deletes it, and signals from that machine after a remove-first
replacement are recorded in the audit trail of the incident. With a provider
that does not, such a signal is taken as a new one: the same fault counts as
a recurrence, and a fault of another class opens its own incident.

### 2.4c The fault envelope (`AgentEvent.Fault`)

XID stays the NVIDIA-native fault encoding for sources that observe a genuine
XID (the kmsg NVRM line, DCGM's last-XID field). Every other fault the agent
reports — the nvidia-smi ECC/row-remap counter fallback, the AMD kernel and
health sources, the AWS Neuron sysfs reader — travels as a vendor-neutral
`FaultSignal{vendor, source, code, attributes}` beside it. The invariants:

- **Exactly one identity per event.** Classification is Fault-first, and the
  controller rejects an event carrying both a nonzero XID and a Fault at
  ingest rather than interpreting the ambiguity.
- **The envelope is durable.** The controller acknowledges an event before
  classifying it and always classifies the row read back from the event
  outbox, so the fault envelope (and PCI address) are persisted columns, not
  request-scoped values. System tests cross this exact seam.
- **One policy surface.** `internal/detect/fault.go` maps `(vendor, code)`
  into the same `ProblemClass` vocabulary as the XID catalog, cross-source
  dedup keys on the shared class, and `GPUSignalMapping` overrides cover both
  encodings of agent events (`xidCodes` and `faults`), by alert name
  Alertmanager and vmalert alerts, and the signals the controller reads from
  Node conditions or DRA device taints that carry an XID or an NVIDIA fault
  code: `xidCodes` reach the EKS node monitoring agent's
  `NvidiaXID<code>Error` and the NVIDIA DRA driver's `gpu.nvidia.com/xid`
  taint, and the `faults` `nvidia/ecc-dbe` and `nvidia/nvlink-error` reach
  the EKS reasons `NvidiaDoubleBitError` and `NvidiaNVLinkError`. When only
  one of the two encodings is remapped, such a report can have another class
  than the agent's incident of the same condition, and then opens an
  incident of its own. The agent
  deduplicates an XID and a neutral event of one condition by the built-in
  class, so when only one of the two encodings is remapped, the class of the
  incident depends on which event arrives first. The signals of Node
  conditions and DRA device taints that carry neither keep their class
  ([accelerator-health.md](accelerator-health.md#classes-from-a-gpusignalmapping)
  lists them).

**Vendor seam ledger.** The data model is vendor-neutral, but a second
accelerator vendor meets these NVIDIA-specific joints: (1) for a GPU target
of NVIDIA, or of no named vendor, `verifyRuntimeEvidence` reads the node's
NVIDIA accelerator report; for another vendor, which has no runtime adapter,
it verifies on that vendor's observation report when there is one, and
otherwise on the agent heartbeat, and the resolve audit names that depth;
(2) arming requires the concrete `*nvml.SMI` driver (constructor guard and
served-arming adoption); (3) the physical-reset gate is
`CapabilityNVIDIAReset`/`allowNVIDIAReset` only; (4) the device-holder
preflight reads the report of the incident's own vendor, NVIDIA when the
incident names none; a reset playbook for an incident of another vendor, or
for an incident without a vendor on a node whose reports include none of the
reset's vendor, is refused before any step and handed to a person, and
reported device holders escalate the incident to the next playbook; with no
report, or no device holders in it, the node-side preflight is the backstop;
(5) the quiesce stack manipulates NVIDIA components.

Joints (2)–(5) withhold a capability another vendor does not have; joint (1)
keeps the detections of such a vendor able to resolve. AMD detection is an
opt-in amd-smi/rocm-smi poller and amdgpu kernel-log parsing in the agent,
mapped onto the shared fault catalog, with no AMD runtime adapter, reset or
quiesce.

The seam itself sits lower than the decisions that need it:
`pkg/accelerator` (the vendor-neutral model and adapter registry) is consumed
by the AGENT, together with the NVIDIA adapter in
`internal/accelerator/nvidia`, and the agent translates the model into wire
structs, while the CONTROLLER imports neither and names NVIDIA itself in many
places: fixed and fallback vendors, filters on an NVIDIA report, tables that
list NVIDIA, dispatches on NVIDIA or AMD, and resource and label strings such
as `nvidia.com/gpu`. A second vendor therefore needs a dispatch point in the
controller, not only an adapter.

### 2.4d Concurrency and lifecycle invariants

These are the rules the controller's correctness rests on.

- **The durable bit is truth; the gate is a projection.**
  `Incident.RemediationSlotHeld` is set atomically with the first EXECUTING
  transition and cleared atomically with the halting one; the in-memory
  `safety.Gate` refcounts are rebuilt from the bits on leadership
  acquisition. The refcounts never persist; the bit never caches. A new cap
  must follow the same shape. Cooldowns, flap history, and the pause are kept
  differently: the gate writes them through to the store, so a restart keeps
  them, and a failed cooldown or flap write is only logged. A change of the
  pause also appends an `automation-pause` operational audit event in the
  transaction that writes it; pausing what is paused, or resuming what runs,
  changes and appends nothing.
- **Approvals are rounds.** Each park mints `Incident.ApprovalEpoch` and its
  `park_epoch`-stamped request record in one transaction; decisions inherit
  the round's request identity and epoch; resume consults only the current
  round. Epoch 0 is the pre-upgrade population and is never consulted as a
  round — such parks are migrated into round 1 and re-decided. The round
  also travels to the click: notifications render it, and a decision that
  carries the round it displayed (`park_epoch` in the decision body,
  `--round` on the CLI, automatic in the panel) is refused if a re-park has
  superseded it. A round-less decision binds to the current round. A
  decision, a person's or the controller's withdrawal, is written with its
  audit row in one transaction (`Store.DecideApprovalRound`); a person's
  decision whose write fails is answered `503`
  `decision-not-recorded` and the round stays open.
- **`StateChangedAt` is the write-fence.** Signal ingest owns
  `SignalSeen`/`UpdatedAt` and never touches `StateChangedAt`; every
  field-level rewrite that changes an incident's playbook position without a
  state change (the quiesce rewind) must bump `StateChangedAt`, and
  `transition()`/`parkForApproval()` conflict when the fresh row's value
  differs from their caller's snapshot. This is what makes the janitors safe
  on their own goroutine.
- **Configuration is pinned per pass.** One immutable `RuntimeConfig`
  snapshot behind an atomic pointer; the walk pins one snapshot per advance
  (carried on the call-tree context, inherited by the step goroutine) and
  each janitor pass pins its own; unpinned callers read live. Never pin
  twice; never install piecewise.
- **Arming is served, and undo is always allowed.** The controller answers
  each v2 registration with the node's arming, computed by the same
  selector-vs-labels match as blast-radius confinement. An agent started
  without `--enable-destructive-actions` adopts it live, and its executor
  consults it per dispatch; an agent started with that flag stays armed and
  ignores a served "unarmed". The operator never renders the flag.
  `restore_accelerator_host`
  executes even unarmed — it can only replay a prior quiesce's snapshot —
  so shrinking the blast radius can never strand a quiesced node. The
  arming-in-flight hold (in scope, agent freshly unarmed) is bounded by a
  propagation grace anchored to the FIRST hold observation — never to
  `StateChangedAt`, which pre-ages behind pauses, windows, and cooldowns. The
  anchor is kept in memory; a verdict other than a hold clears it, and so
  does every transition committed through `transitionWithRepairStep`, the
  path of every way back into EVALUATING.
- **Loaded configuration is identifiable.** The controller publishes the
  operator-compiled snapshot digest it is actually running (`/readyz`
  suffix, `kubeneuron_runtime_config_info`, `GET /api/v1/runtime-config`);
  a digest lagging `KubeNeuron.status.configDigest` is a rollout that has
  not landed. Playbook binding is open-time; the ONE exception is the
  narrow late-bind: an incident with NO playbook may be bound in OBSERVING
  when a matching policy appears (write-fence bump + `bind-playbook` audit
  row) — bound incidents are never re-bound.
- **MIG instances are not remediation units.** The physical GPU is. A
  `MIG-` instance UUID is refused by the reset preflight fail-closed;
  remediation targets the parent device or escalates to a human.
  Per-instance reset is rejected permanently, not pending: NVIDIA exposes
  no such primitive, and recovering at instance granularity means
  destroying and recreating instances — a MIG-manager lifecycle operation
  that changes what the scheduler advertises, which a remediation step
  must never do. The decided parent semantics
  ([mig-decision.md](mig-decision.md)) are: remediate the parent only with
  the parent's instances enumerated, only when EVERY instance is idle, and
  only with the blast radius (instances, pods, namespaces) named in the
  approval — opt-in, and today still refused because none of it can be
  validated without A100/H100 MIG hardware. Note the asymmetry this
  leaves: node-scope rungs (drain, reboot, recycle, replace) have no MIG
  awareness at all and destroy every instance on the node today.

### 2.5 Scale posture

- SQLite is the single-replica default; **PostgreSQL is an implemented HA
  store** on the shared `sqlcore` engine, with migrations under an advisory
  lock, tests for no double lease, and Lease-based leader election (lease
  15 s, renew deadline 10 s); the standby passes the connections it
  receives on to the leader. Only the replica that holds the Lease writes
  the workflow state: the walk and every route that writes to the store run
  there alone, and so do the restore of the gate's cooldowns, the flap
  history and the pause, the pause of `--start-paused`, and the cancellation
  of undelivered actions in the shared queue. A standby restores none of the
  shared state; the replica that takes the Lease restores it, pauses with
  `--start-paused`, and installs its configuration again before its first
  walk. Every replica migrates the schema when it opens the store, before
  the election, so in a rolling upgrade the new replica migrates while the
  previous release still leads; a migration therefore only adds. The pair
  still does not have exactly one writer: the election does no fencing and
  no store write carries a leadership term. A leader that runs and cannot
  renew its Lease starts to end its work as the leader at least two seconds
  before another replica can take the Lease, by its own clock, counted from
  the start of its last successful renewal; requests that do not end with
  that work end with the process, which exits half a second before that time
  at the latest. A process that is frozen as a whole for longer than its
  Lease cannot stop itself and can still write when it wakes, a Lease that a
  person deletes or edits can be taken at once, and a request that was
  already sent when the process ends can still be carried out. Incident
  updates are version-checked, so two writers of one incident conflict
  instead of overwriting each other. A controller that loses the Lease
  exits.
- The shared store tests (claims after a lease, action leases, agent
  registration, impact previews, operational resources and their
  transactions, accelerator reports, the event outbox, pause, decision,
  backup and audit-detail records, health-check actions, operational expiry,
  pruning) run on both stores. PostgreSQL also has tests of its own for
  concurrent claims and for migrations at concurrent starts: with eight
  starts at once each migration is recorded once, and when the newest
  migration is made to fail it leaves neither its change nor its version
  row. Other store tests are still written for one store: some run on SQLite
  only, and some have a separate copy for PostgreSQL. Among them are the
  tests of restore replay, device identity, training workers, incident
  listing, repair claims and the regression fixes. The tests of SQLite
  files, pragmas and older timestamps concern SQLite only, and the backup
  endpoint exists for SQLite only. The DSN from a Secret and the controller
  pair are checked on rendered manifests.
- On failover the new leader rebuilds gate occupancy from the durable slot
  bits, and reads node marks, the approval redelivery schedule, and which
  policies it already assessed back from the store. Other in-memory state
  starts over: evidence pins (an incident left quiesced goes back to its
  quiesce step and attests again from scratch), the repeat schedule of an
  add-first delete (the next repeat comes after one minute; the one-hour
  deadline from the durable delete intent still applies), the arming hold
  anchor, cooldowns and flap history whose write had failed, what the
  controller had read of node health, notifications still queued in memory,
  and the sign-in sessions of the panel. A step that runs through a node's
  agent continues under the approval already given; a step the controller
  carries out itself is evaluated again and asks again if it needs approval.
- The design avoids requiring a message broker: Alertmanager retry, the
  durable agent spool, and the controller-side event outbox cover their
  respective delivery boundaries, with system tests crossing the seams.

## 3. Detection catalog

Static XID classification lives in `internal/detect/xid.go`; rationale is in
[xid-catalog.md](xid-catalog.md). Alert rules live in
`configs/vmalert/gpu-rules.yaml`; a vmalert the operator manages loads
`configs/vmalert/gpu-alert-rules.yaml`, which has no alert for the DBE
counters, pending or failed row remaps, or NVLink CRC errors.
`GPUSignalMapping` overrides the built-in classification declaratively for
all three encodings of agent events and alerts — XID codes, alert names, and
vendor-neutral fault codes — and is compiled by the operator into
`signal-mappings.yaml` for the detection catalog. It also classifies the
signals the controller reads from Node conditions and DRA device taints that
carry an XID or an NVIDIA fault code; the other signals there keep the
built-in classification (§2.4c).
An alert with a mapped name starts a step on its own only when it carries a
`UUID` label and the node's agent lists that GPU.

The default response is the one the shipped policy packs bind: the cloud
pack, which `deploy/install.sh` installs on a new installation, and the
bare-metal pack in `config/policies/`, which it installs with
`--policy-pack bare-metal-alpha`. A controller run from files
(`configs/policies.yaml`) binds the bare-metal ladders, and its `reboot`
playbook escalates to a driver reinstall before RMA. In both packs a step
waits for a person's approval when its playbook marks it, when it is a
node-level agent action such as an idle check, a GPU reset, a bundle
collection or a reboot, and when it replaces a node. An installation starts
in dry-run, and a target and class whose incident reopens a third time
within 24 hours go to a person (§4.3). In the table, *then* names the
playbook that runs when the one before it fails; a failed idle check or wait
for idle stops the ladder for a person instead.

| Signal | Class | Bare-metal pack | Cloud pack |
|---|---|---|---|
| XID 48, 95 (DBE / uncontained ECC) | `ecc-dbe` | drain-and-reset; then reboot; then RMA | drain and add-first node replacement |
| XID 64 (row remap failed) | `row-remap-failure` | RMA: drain, diagnostic bundle, ticket; no reset | observe |
| XID 79 (fell off the bus) | `fell-off-bus` | drain, diagnostic bundle, reboot; then RMA | as XID 48, 95 |
| XID 74 (NVLink) | `nvlink` | as XID 48, 95 | as XID 48, 95 |
| XID 119/120 (GSP) | `gsp-error` | reset of an idle GPU; then as XID 48, 95 | observe |
| XID 94 (contained ECC) | `ecc-contained` | eviction of the GPU's workload; then as XID 48, 95 | observe |
| XID 63 (remap recorded) | `row-remap-ok` | reset once the GPU is idle; then as XID 48, 95 | observe |
| XID 13/31/43/46 (application-level) | `xid-app` | observe | observe |
| ECC DBE volatile counter | `ecc-dbe` | as XID 48, 95 | as XID 48, 95 |
| ECC DBE lifetime counter above 4 | `ecc-dbe-history` | observe only | observe only |
| Remap pending / failure / budget | `row-remap-ok` / `row-remap-failure` / `row-remap-budget` | pending as XID 63; failure and budget as XID 64 | observe |
| Thermal/power events | `thermal`, `power` | observe | observe |
| NVLink CRC / PCIe replay storms | `nvlink` / `pcie` | NVLink as XID 74; PCIe observe | NVLink as XID 74; PCIe observe |
| Exporter down | `exporter-down` | observe only | observe only |
| Agent metrics endpoint down for 3 minutes | `agent-down` | observe only | observe only |

*Observe* records the incident and notifies; a signal that recurs up to the
threshold of its policy or of the detection catalog notifies again, and the
incident resolves after a quiet window. *Observe only* is the same without
the threshold: no step runs, whatever policy binds the class. An
`ecc-dbe-history` incident also places no `kubeneuron.io/degraded` taint
and keeps none on the node: the lifetime counter persists across resets, so
the alert, and with it the incident, can last as long as the GPU.

An observe-only signal for a Node that is gone, or that registered again with
another UID than the one the controller stored, is dropped with a log line:
nothing is recorded or notified. When the Node cannot be read, the signal is
recorded.

## 4. Remediation design

### 4.1 Incident state machine

The transition validator is implemented in
`internal/playbook/statemachine.go`:

```text
signal -> OPEN -> EVALUATING -> EXECUTING -> VERIFYING -> RESOLVED
            |          |             ^            |
            |          v             | approved   | verification failed
            |   AWAITING_APPROVAL ----+            v
            |          |                       EVALUATING
            |          v expired/rejected
            |    EXPIRED / NEEDS_HUMAN
            +-> OBSERVING -- threshold --> EVALUATING
```

A confirmed live change of the pinned Node UID, provider/instance identity, or
boot ends the old incident as `SUPERSEDED` ("target changed; recovery
unverified"). For an incident whose playbook has a cloud recycle or replace
step, a changed Node UID while no cloud work of the incident's own has started
means the Node was registered again as another object and KubeNeuron did not
remove it: the incident ends as `SUPERSEDED` with audit action
`node-recreated-outside` and sends the closing notification. Without a pinned
cloud identity, only a Node created after the incident opened counts as
another object. In `VERIFYING`, an incident that recorded its Node's UID,
has no cloud work of its own on record and is neither a simulation nor a
cloud interruption can end this way whatever its playbook: the controller
reads the Node when the fault is reported again, and before it resolves the
incident, and an agent
registration or accelerator report with another UID is not evidence that the
original node recovered. The cases in which verification waits instead are
listed in [operations](operations.md). Before `VERIFYING`, an incident whose
playbook has no cloud step does not end this way: each destructive node step
it reaches is refused with "node identity
changed since the incident opened", and the incident escalates as after a
failed step, to `NEEDS_HUMAN` at the end of the ladder. This terminal
state permits a new signal to open a fresh incident. Incomplete evidence and
read errors remain holds, not proof of a changed target. For an incident whose
playbook has a cloud recycle or replace step, or that started one, a missing
Node is proof only from two live reads at least a minute apart, and only while
no cloud work of the incident's own has started: the first read that finds no
Node is recorded (`node-not-found`), the second ends the incident as
`SUPERSEDED` (`node-removed-outside`) with the closing notification, a read
that finds the Node starts over (`node-found`), and a read error changes
nothing. With cloud work of its own, the incident is left to recovery
verification; when that work is a ready successor and nothing was deleted
yet, the pool decides: the incident ends as `SUPERSEDED` and keeps the
successor once the pool shows the old machine gone, and goes to
`NEEDS_HUMAN` if the old machine is still in the pool or if that is not
settled within an hour. A machine that another incident's replacement
removed, matched by Node UID and instance, is different: the incident opened
on it ends with that incident (audit action `machine-replaced-by-incident`). If
the other incident resolved after verifying its replacement, this one ends as
`SUPERSEDED` and sends the closing notification for the one it sent at open.
If the other incident ended any other way, this one goes to `NEEDS_HUMAN`.
Until the other incident ends, this one holds. Where no other rule for a
missing Node applies and no step of the incident is running, an incident whose
Node is missing is closed as `RESOLVED` with audit action `node-gone`
(`node-unknown` when the incident has no recorded Node UID) and a resolved
notification. KubeNeuron checks once more that the Node is missing before it
writes the close. Neither action says that a replacement node exists.
The report counts a resolved
incident as recovered only when the controller resolved it from
`VERIFYING` and its history records a live remediation step, so such a close is not a recovery. Superseded incidents have a
separate count and degraded GPU-hours category in the report; they never count
as recovered or enter MTTR.

Our own guarded recycle may update the pin only after the same Node and instance
return Ready with a new boot. The verified operation result, new pin, and audit
are committed atomically with a stale-state check. This proves a new boot, not
accelerator recovery: a fresh inventory report from the new boot is still
required. Device health is verified only for NVIDIA, as a `Ready` report or a
fresh driver probe. For other vendors (AWS Neuron, for example), the devices
being present is enough for an incident without a device ID, and the resolve
audit entry names that reduced depth.
For an incident without a GPU UUID, one observed physical GPU can satisfy the inventory check. A node can therefore pass with fewer GPUs than before the restart because the incident does not retain a pre-restart device count.
If the controller crashes before saving the result, it does not infer ownership
of a later boot change.

A superseded incident's cordon is retained with its owner and held evidence.
A subsequent incident can add its own owner; completing it does not release the
old held owner. Release of that retained hold requires explicit intervention.
After checking the node identity, health, and all remaining incident owners, an
operator must release the retained cordon manually through Kubernetes, using
`kubectl uncordon <node-name>`. Do not do this while another incident or operator
still requires the node to remain cordoned. This is an operator decision, not an
automatic recovery outcome. `kubectl uncordon` returns the node to service.
The next janitor pass removes KubeNeuron's record of the retained hold from the
Node. With the last hold it also removes KubeNeuron's other cordon annotations,
and the `karpenter.sh/do-not-disrupt` pin when the restore record shows that
KubeNeuron set it. A `kubeneuron.io/cordon-handoff` stays, and so does the pin
on a node that carries one. It does not cordon the node again. A cordon for
another incident before that pass joins the retained hold, and the node stays
cordoned after that incident ends. The notification
about a node left cordoned is sent once per controller process; a restarted
controller sends it again.
An initially external cordon is never converted into permission to uncordon.

Any active state may fail closed to `NEEDS_HUMAN`. The controller's periodic
reconciler performs this walk (see `internal/controller/reconcile.go`), with
long-running steps in per-incident goroutines and orphaned-execution recovery
after controller restarts.


#### Native repair modes

A provider reports how its cloud's own node repair stands for the pinned
node, and recovery proceeds only in two of its modes. In `off` the cloud
does not repair the node itself. In `not-ready-only` the cloud's repair
cannot be turned off but acts only on a NotReady node: recovery is allowed
while the node is Ready on both reads around the provider's checks, the
provider sees no repair under way and its permission check passes. In
`on`, `per-node-veto` without evidence of an effective veto, or `unknown`,
recovery holds.

While recovery holds, an incident whose ladder, from its current playbook on,
has a cloud recycle or replace step waits before each of its steps, the steps
on the node included. An incident with a pinned cloud identity also waits
before its cordon, drain and GPU-workload eviction. The mode does not hold the
steps on the node itself (GPU reset, reboot, driver reload or reinstall, a
script, quiescing the accelerator stack) of an incident whose ladder has no
cloud step. The shipped default ladder in `configs/playbooks` has no cloud
step, and its `gpu-reset` and `reset-when-idle` playbooks reset the GPU
without a cordon; the playbooks in `configs/cloud-playbooks` recycle and
replace.

A provider that judges repair from node events names their sources; the
platform then reads the node's events from the `default` namespace, keeps
those sources' reason and time from the last hour (and any event with no
time at all, as possibly recent) and never their message.
A denied, failed or truncated read leaves the events unknown, not empty.
An event proves a repair is under way, never that none is.

A replacement that cannot get a successor instance before anything is
deleted (a quota, an allocation failure) fails with its own reason,
"replacement capacity unavailable", never as success.

#### AKS agent pools (experimental)

The Azure provider replaces a node by deleting its machine through the AKS
agent pool API; there is no supported single-node restart, so it declares no
recycle. On a fixed-size pool it first grows the pool by one under an
`If-Match` write that also tags the pool with the replacement, and deletes
the old machine only once AKS lists the new one and the pool has settled; a
missing successor fails as `ErrReplacementCapacity` with nothing deleted. On
an autoscaled pool the provider sets no size: it deletes the machine and
leaves the size to the cluster autoscaler, so the pool can be one node short
until the autoscaler adds one, if it does. Add-first is refused on an
autoscaled pool, and so is a replacement on an autoscaled pool that still
carries a replacement tag, which needs an operator. It reports
`not-ready-only`: AKS auto-repair
cannot be turned off and acts on NotReady nodes, so recovery needs a Ready
node, fully read node events with no `aks-auto-repair` event in the last hour,
and a settled pool. That check runs once before the step: between the
scale-up, which takes minutes, and `deleteMachines` within the same call it is
not repeated, so a node that turns NotReady in that window can be under
auto-repair while it is deleted. Preparing the successor as its own phase
before the cordon closes this.

Open questions for a live AKS run: whether `deleteMachines` lowers the pool's
count (if it does not, the provider stops with "needs an operator" and never
shrinks the pool); whether a listed machine is a node ready for work, as the
stable Machines API carries no machine state; the auto-repair event source and
its behaviour on Ready nodes; and the error codes of quota and capacity
failures.

#### GKE node pools (experimental)

The GCP provider replaces a node on GKE Standard by deleting its instance
from the node pool's managed instance group (`deleteInstances`, a Compute
Engine call GKE does not document for node pools), with a request ID derived
from the operation; on an autoscaled pool the ID comes from the instance
alone, so every delete of the same instance name sends the same ID. Sizes change only through GKE `nodePools.setSize`, as an
absolute node count that never lowers a zone: add-first grows a fixed-size
single-zone pool by one, and remove-first on a fixed-size pool, whose zones
must all have the same count, sets the pool back to that count once the
instance is gone. Remove-first on a fixed-size pool records a plan on the
incident before anything changes, with the count of every zone, and records
the delete and then the resize before it sends each, so after a controller
that stops between the two calls, or an answer that is lost, KubeNeuron reads
the plan again at the replacement's turn for a check with the cloud provider,
and then sets the size back, finds the size already set back and finishes the
plan, marks the plan needs-operator, or leaves the plan open for a later turn.
On an autoscaled pool remove-first needs no plan of sizes:
it records the instance on the incident, deletes it by name, and leaves the
size to the autoscaler. Neither plan writes a marker into Google Cloud: the
add-first plan records the pool's members and its resize operations, and a
lost answer is recognised as the one resize the plan had not seen, started
after the request time (a minute is allowed for the clocks) and leaving the
group's target size one above the planned size. It reports
`not-ready-only` where auto-repair is on, which GKE documents for NotReady,
no-status and full-boot-disk nodes only. It refuses while a GKE auto-repair
runs that is not clearly on another pool or cluster (one that names the
cluster, a node or an instance alone counts), while any other GKE operation
runs on the pool or one of its nodes, and while the pool's instance group acts
on the instance. Autopilot reports
`on` and is observe-only. Host maintenance holds recovery.

Open questions for a live GKE run: whether GKE accepts a member deleted from a
node pool's group without restoring it; when a new member is listed and its capacity error codes; the
operation `targetLink` forms.

#### AWS managed nodegroup observations

Set `spec.cloud.aws.clusterName` on the KubeNeuron resource. Each node supplies its
`eks.amazonaws.com/nodegroup` label for discovery. The reader verifies the
pinned instance belongs to a backing Auto Scaling group before using the policy. It
uses EKS DescribeNodegroup, ListUpdates and DescribeUpdate, Auto Scaling
DescribeAutoScalingInstances, DescribeAutoScalingGroups and
DescribeScalingActivities, and EC2 DescribeInstanceStatus. Its AWS identity
needs read access to these operations. Missing access or incomplete evidence
holds recovery.

The reader checks the pinned instance's group membership, native repair
setting, update history, scaling activities and scheduled EC2 events. An
absent `nodeRepairConfig` reads as repair off, the EKS default. It requires a
running instance and 30 minutes since the group's last update other than a
size change, then reads the policy, membership, launch template, version and
update history again. It does not use the nodegroup's `modifiedAt`, which EKS
moves without an update. A repair started before native repair was disabled
could outlast that window. Each hold carries KubeNeuron's reason and
action. When a cloud recovery check holds a step, the controller records KubeNeuron's
reason in the incident audit and writes the provider diagnostic
to its log. Audit records for these checks written before the upgrade can still contain the text
of a denied call, including the ARN of the controller's role. Replacement requires EC2 to confirm a TerminateInstances DryRun for the
pinned instance before disruption and again before termination. Managed groups
remain ineligible for stop/start recycle.

With these eligibility checks, both replacement orders have completed on a
live EKS cluster.
Once, on a pre-release build: EKS remove-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). Not repeated on v1.0.0-rc.1.
Once, on pre-release builds: EKS add-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). The controller was updated during the incident. Not repeated on v1.0.0-rc.1.
On accelerator hardware, each was run once on a Tesla T4 node pool on images built from the v1.0.0-rc.2 code, with a fault reported by the test on a healthy GPU. Remove-first replacement calls
`TerminateInstances` first, and the Auto Scaling group then launches a
successor. Add-first raises the group's desired size first, on a single-zone
group whose size is declared fixed (see [cloud-aws.md](cloud-aws.md)).

### 4.2 Escalation ladder

YAML and CRD playbooks describe the following rungs:

1. **observe** — record and notify at a threshold.
2. **workload-restart** — evict only an affected workload.
3. **gpu-reset** — check idle state and reset through the agent.
4. **drain-and-reset** — cordon, PDB-aware drain, reset, verify, uncordon.
5. **reboot** — approval, drain, guarded reboot, verify, uncordon.
6. **driver remediation** — approval, controlled repair, reboot, verify.
7. **hardware escalation** — approval, quarantine, diagnostics, ticket/RMA.

The playbook loader and typed CRD compiler implement useful validation, but
execution and verification for this ladder are incomplete. Actions reach the
agent through the durable action queue; the gRPC contract in
`api/proto/agent/v1/agent.proto` is not wired. Diagnostics (`dcgmi diag`) run
as a playbook step or on demand through `kubeneuronctl health-check`. The
agent collects a bug-report bundle on the node and returns its path as the
step's output; nothing ships the bundle off the node. A reboot needs the boot
ID the controller recorded and does not run again on a node that has already
booted since. SSH is a skeleton, and the API rejects SSH and BMC references.
Ticket integration is a placeholder: `notify.ticket` sends a notification and
opens no ticket.

### 4.3 Safety mechanisms

| Mechanism | Behavior |
|---|---|
| dry-run | An installation starts in dry-run: the file configuration seeds `dry_run: true`, and an omitted `executionMode` compiles to dry-run. Steps are simulated and audited as `DRY-RUN: would execute`, except a step whose action a node's agent had answered or still held when a controller restarted: its result is waited for and recorded as it is; notifications are still sent; where a channel's message about an incident states a mode, it is the step mode recorded so far, as [Data and privacy](data-and-privacy.md) describes per channel. A compensating restore of an accelerator stack the incident quiesced runs live. |
| typed actions | A playbook step names an action of a closed set: the CRD enum and the playbook validation reject any other. Configuration cannot pass a command line to a node; a playbook file written by hand can select `agent.run_script`, which runs a script from the agent's scripts directory chosen by an allow-listed file name. |
| concurrency/cooldown | The gate caps concurrent remediations and reboots and holds an action on a target for its playbook's cooldown. Cooldowns are stored, and on leader hand-off the occupancy is rebuilt from the incidents that hold a slot. |
| flap detection | A target and class whose incident reopens a third time within 24 hours (the default) go to a person (`NEEDS_HUMAN`) with a needs-human notification, before a playbook starts. |
| approvals | A step that needs approval parks its incident until a person approves or rejects it through the operator API, which the CLI and the panel call (§5 names the actor). The request also ends without a person. After its TTL, 12 hours by default, it expires, and a later decision is not honoured. The controller withdraws a request that an Automatic policy asked only because a metric alert alone had reported the fault, once the node confirms the fault, and the policy then decides the step again. It also withdraws the request of a reset step once a fresh report says that the GPU cannot be reset, and the incident goes to a person. Of a withdrawal and a person's decision, the one recorded first stands. Slack, PagerDuty and webhook notifications are one-way; a Slack approval request names the `kubeneuronctl` command. |
| pause | The global pause holds every step. It changes only after it is stored, and a controller that cannot read the stored pause does not start or take the lead. A per-node pause and a maintenance window hold their node's steps; an unreadable node pause, or window labels that cannot be resolved, hold too. The operator API, and through it the CLI and the panel, controls only the global pause; per-node pauses and windows come from configuration (`GPUNodeConfig` `spec.paused`, `GPUMaintenanceWindow`). The global pause still lets an incident's compensating accelerator-stack restore start. |
| idempotency | A step attempt keeps its action ID when it is dispatched again, after a controller restart or a poll retry; the agent records every claimed action in an on-disk journal before it runs it, so after a restart it reports a completed ID's result from the journal rather than running it again, and an action interrupted mid-run is reported as outcome unknown; reported entries are kept for 24 hours. Escalation to the next playbook gets a new ID. An agent claims an action under a lease and completes it with the lease token; operational mutations need an `Idempotency-Key`, stored with the change. |
| audit | An incident transition and its audit row, with actor, transition, step parameters and the dry-run flag, are written in one transaction. So are an approval decision, a person's or the controller's withdrawal, with its row; the start of a step an Automatic policy authorised with the policy's row; a late playbook binding with its row; and an impact preview record with its row. A step's outcome is written in the transaction of the transition that ends the step. If that transaction fails, the step runs again from EXECUTING with the same action ID: a Kubernetes, agent or verify step does nothing more on the node, and a notify step sends its message again. The outcome of `platform.recycle_node` and `platform.replace_node` is written on its own before that transition, because running such a step again would act on the cloud a second time; if that write fails, the incident goes to a person and the step is not run again for that failure. Other rows about actions outside the store, in Kubernetes, the cloud and notifications, are written after the action and are missing if the store fails at that moment. Operational audit records are hash-chained per resource; incident audit rows are not. |
| verification | An incident resolves once its quiet window passes without the signal and, where recovery is checked on the ordinary path, the node's agent heartbeat is fresh and was received after verification began. For this resolution, recovery is checked when a step of the incident ran for real, has a result that leaves the outcome of a real step unknown, or started and may have run for real without a conclusive result, and when the incident opened outside dry run and no result of a simulated step is recorded; the execution mode at the end of the quiet window does not waive the check. A recycle and a replacement are checked on their own evidence, and an incident opened for an interruption announced by the cloud follows its own rules. Any other incident is resolved without a check, with the audit action `resolve-unchecked` and no playbook cooldown. A GPU incident of NVIDIA, or of no named vendor, also needs a fresh NVIDIA accelerator report, stamped by the agent more than a minute after verification began, that is ready and lists the GPU, or that is degraded only because the GPU cannot be reset (and DCGM may not answer), on an unpartitioned topology, with a healthy driver probe taken after verification began. A GPU incident of another vendor resolves on that vendor's observation report, under the same stamp rule, or the heartbeat. A signal during verification escalates; missing evidence goes to a person at the evidence deadline. |

Neither `Postgres` nor `executionMode: Enabled` is a default: the `KubeNeuron`
resource requires a workflow store type, an omitted execution mode is
dry-run, and the controller binary defaults to SQLite. `Paused` is an
execution mode that compiles to dry-run and starts the controller with the
global pause set, again at each start and whenever a replica takes over as
leader; it requires an operator API token, and lifting the pause through the
operator API leaves dry-run on. SQLite uses a
single-writer PVC; PostgreSQL is the supported HA workflow store.

## 5. Web UI

The native control panel has these product surfaces:

1. Fleet and GPU health.
2. Incidents, audit history, and approvals.
3. Manual operations and pause/resume.

Each change made through the operator API names an actor: the signed-in or
Kubernetes identity, or, with the shared operator token, the name the request
gives, recorded as `token:<name>` and not verified. Incident decisions
(approve, reject, acknowledge, resolve), impact preview recomputes, a pause or
resume that changes the global pause, and the changes to candidates, previews,
health checks, simulations, autonomy plans and runtime contract qualifications
write an audit record with that actor. A manual incident trigger that opens an
incident names that actor in the incident's `open` record; one that joins an
open incident of the same target and class records no actor. Pausing what is
paused, or resuming what runs, writes no audit record and keeps the first
actor; sign-in and sign-out are not recorded. For panel sessions, see [Signing in to the panel](operations.md#signing-in-to-the-panel); Kubernetes RBAC provides the
recommended API authorization.

Current state: `web/dist/index.html` is a deliberately dependency-free native
operations console embedded and served by the controller. It covers fleet
readiness, candidate preview, diagnostics, simulation-to-incident handoff,
autonomy lifecycle controls, and the audit explorer. See
[web/README.md](https://github.com/kubeneuron/kubeneuron/blob/main/web/README.md).

## 6. APIs

In an operator-managed installation, routes marked *operator credentials*
accept the operator bearer token (`spec.notifications.operatorAPIToken`), a
panel session, or a Kubernetes bearer token
whose principal Kubernetes RBAC allows to `get` (reads) or `update`
(changes) the installation's `KubeNeuron` object. With no operator token
configured, they answer 503.

| Route | Purpose | State |
|---|---|---|
| `POST /api/v1/webhooks/alertmanager` on 8080 | slow-path alert ingestion | implemented; bearer token required for operator-managed installations (`spec.notifications.webhookToken`); a directly started development binary may opt out only with explicit `-allow-insecure-webhook` |
| `POST /api/v1/webhooks/vmalert/api/v2/alerts` on 8080 | alerts from vmalert (Alertmanager API v2 body), mapped as the Alertmanager webhook maps them | implemented; the same bearer token |
| `POST /api/v1/events` on 8443 | agent event ingestion; replay-deduplicated by capture event ID | implemented; mTLS plus Pod/node authorization |
| `GET /api/v1/agents/register/narrow-v2`, `GET /api/v1/agents/register/narrow-v1` on 8443 | exact narrow-registration capability preflight | implemented; mTLS plus Pod/node authorization |
| `POST /api/v1/agents/register/narrow-v2`, `POST /api/v1/agents/register/narrow-v1` on 8443 | narrow agent registration/heartbeat; durable acknowledgment. The agent registers through v2, which also declares whether it is armed for destructive actions, and falls back to v1 against a controller without v2 | implemented; mTLS plus Pod/node authorization |
| `GET /api/v1/agents/actions/lease-v1` on 8443 | atomically claims the oldest available action for the authenticated node | implemented; mTLS plus Pod/node authorization, opaque lease token, and RFC3339Nano lease-expiry header |
| `POST /api/v1/agents/actions/lease-v1/{id}/result` on 8443 | node posts a result for its current action lease | implemented; node ownership and unexpired lease token enforced |
| `GET /livez`, `GET /readyz`, `GET /metrics` on agent port 9402 | process liveness, recent durable registration acknowledgment, and agent Prometheus telemetry | implemented; plain HTTP; not GPU health |
| `GET /healthz` | controller liveness | implemented |
| `GET /readyz` | controller readiness: `ready` on the leader, with the digest of the loaded configuration; `standby` on a standby whose standby check passes | implemented; no authentication |
| `GET /api/v1/incidents[/{id}]`, `GET /api/v1/nodes[/{node}]` | fleet and incident state; `/{id}` adds the incident's audit trail | implemented; operator credentials |
| `POST /api/v1/incidents[/{id}/approve\|reject\|resolve]` | manual trigger, decisions, manual resolution | implemented; operator credentials; the actor is audited as §5 describes |
| `GET/POST/DELETE /api/v1/pause` | global automation control | implemented; operator credentials |
| `GET /api/v1/targets` | vmagent HTTP service discovery | implemented; operator credentials |
| `GET /metrics` | controller Prometheus telemetry | implemented |
| `POST /api/v1/login`, `GET /api/v1/auth/oidc/*`, `GET /api/v1/session` | operator identity: password users (`spec.auth.users`) and OIDC, server-side sessions; decisions audited under the verified identity | implemented |
| `GET /api/v1/runtime-config` | identity and shape of the configuration live in this controller (on the leader, `/readyz` carries the same digest without authentication) | implemented; operator credentials |
| role authorization for critical operations | Extended diagnostics and autonomy approvals require a role, held by a Kubernetes identity through the right `use` on `kubeneurons/role-<role>` and checked with a SubjectAccessReview on each request; shared tokens and browser sessions hold no role | implemented |

Controller→agent actions flow through the durable store-backed work queue
above: the agent polls over its authenticated channel and posts results, so
the agent has no listener for actions and no serving certificate; its only
listener is the plain-HTTP port 9402 in the table.
`api/proto/agent/v1/agent.proto` defines an
`ExecuteAction`/`GetHealth`/`GetInventory` gRPC contract; it is not wired.

`kubeneuronctl` implements incident control, pause/resume, readiness,
candidates/previews, health checks, simulations/incidents, autonomy plans and
the audit explorer against the authenticated operator REST API.

## 7. Repository layout

- `api/v1alpha1` — Kubernetes API source types and generated deepcopy code.
- `config/crd/bases` — generated CRD YAML.
- `config/default` — operator CRD/RBAC/deployment Kustomize entry point.
- `config/samples` — development custom-resource examples.
- `config/policies` — the baseline policy pack (`kubectl apply -k
  config/policies`): a GPURemediationPolicy for every problem class the
  detectors can emit, and the GPUPlaybook ladders they bind to. Coverage is
  gated by `internal/operator/policy_pack_test.go`.
- `cmd/kubeneuron-operator` — operator process.
- `internal/operator` — CRD compilation, resource construction, and
  reconciliation.
- `cmd/kubeneuron-controller`, `internal/controller`, `internal/httpapi` —
  runtime controller and ingestion APIs.
- `cmd/kubeneuron-agent`, `internal/agent` — node process, watcher, spool, and
  executor foundations.
- `cmd/kubeneuronctl` — CLI surface.
- `internal/platform`, `internal/actuator` — scheduler and node-action seams.
- `internal/playbook`, `internal/safety`, `internal/store` — workflow model,
  guardrails, and persistence.
- `configs` — current file-based local/bare-metal policies, playbooks, and
  alert rules.
- `deploy` — static development Kubernetes, Compose, and systemd assets.
- `test/simulator` — synthetic event producer; it is not a full fake action
  executor.

## 8. Persistence and optional analytics

SQLite (on a `ReadWriteOnce` claim) and PostgreSQL are both implemented and
operator-accepted controller stores. PostgreSQL is the HA choice: the DSN
comes from a mounted Secret, the controller Deployment is stateless, and the
shared store tests run on both stores (see §2.5 for which tests run on
SQLite only). Migration heads travel in lockstep (sqlite 0048 / postgres 0039, including the indexes for reads of the reconcile pass, the GPU count saved on an incident whose node is gone, whether an incident's remove-first replacement is left for an operator and its record names the node pool, the incident notices that wait for a notification channel, whether a kept successor is not settled yet, whether the notice of a kept successor waits for a notification channel, the indexes the retention pass deletes by, which notification channels accepted the approval request of the current round, the indexed remove-first delete intent, the observed deletion time of registered nodes, node inventory source, incident-linked training progress and checkpoint reports, the remove-first plan of an incident, the accelerator devices an incident covered when it opened, per-node repair ownership, and when a signal last joined an incident).

The operator provisions a `ReadWriteOnce` claim for SQLite, defaulting to
`5Gi`. Reconciliation preserves API-selected/bound fields, permits only
storage-request growth, records omitted/empty/named storage-class intent, and
rejects intent changes or shrink attempts. The API requires a stable
`workflowStore.sqlite` parent and makes workflow-store type immutable so nested
transition validation cannot be bypassed by removal/re-addition. Storage
growth rolls the single controller and readiness waits for reported capacity
and cleared resize state. The claim is controller-owned by the root
`KubeNeuron`, so deleting that root triggers claim garbage collection, and the
PersistentVolume reclaim policy then controls data retention. The supported
uninstall (`deploy/install.sh --uninstall` without `--delete-data`) keeps the
claim instead: it marks the claim for this root's name and UID and waits for
the operator to remove its owner reference, and if that does not happen within
two minutes it does not remove the installation. A later root of the same name
adopts the marked claim; the operator does not adopt a claim marked for
another name or one that another object owns. The controller
offers a SQLite snapshot endpoint and the operations runbook defines a
stop/restore procedure. Schema migrations remain forward-only: rollback after
a migration restores a pre-upgrade snapshot rather than running an old binary
against a new schema.

ClickHouse is not implemented: `spec.archive.clickHouse` may only be omitted
or `Disabled`.

## 9. Testing strategy

Existing unit coverage includes selected XID parsing/mapping, playbook/state
validation, safety behavior, kernel parsing, operator snapshot compilation,
PVC mutation rules, generation-aware runtime readiness, ownership collisions,
and stale Ready-condition clearing. Registration tests cover strict HTTP
acknowledgment, preservation of node fields registration does not carry, staleness, and
loss/recovery transitions. A checked-in, CPU-only kind target installs and
establishes all eight CRDs, exercises the CEL admission matrix of every kind
except `AcceleratorRuntimeProfile`, whose CEL rules no harness checks, and
reconciles `GPUPlaybook` and `GPURemediationPolicy` fixtures. It also verifies
minimal operator RBAC, durable registration-readiness loss/recovery, the
controller owner of the core managed objects (the ConfigMaps, ServiceAccounts,
Service, claim, Deployment, DaemonSet, PodDisruptionBudget, Role, RoleBinding
and ClusterRoleBinding), root readiness, collision non-adoption/failure
status, recovery, and an acknowledged no-op reconciliation. The owner check
does not cover the inventory-summary ConfigMap and the reader Roles and
RoleBindings the operator also owns, nor the objects only some installations
have. The default cluster has one control-plane and two worker nodes, all on
the digest-pinned Kubernetes v1.33.12 image.
Authentication coverage includes distinct bearer-token checks for the public
operator API and Alertmanager webhook, public/plaintext separation, valid and
invalid certificate chains, another installation URI, malformed,
wrong-audience and wrong-ServiceAccount tokens, deleted-Pod token revocation,
spoofed node payloads, a real managed-agent rogue-certificate readiness
failure/recovery, and TLS input-Secret UID/data-hash/non-ownership checks. The
same harness creates immutable versioned candidates, proves an invalid server
key-pair phase reports `Ready=False/RuntimeUnavailable`, rejects same-ID and
substituted-plan continuations, and rolls back even after the failed/unused
candidates are quarantined. A separate incompatible final-CA probe proves a
failed trust contraction can restore overlap trust and unwind in safe order.
It also proves explicit dual-leaf emergency recovery from an unavailable root
using externally provisioned leaves signed by the existing CAs; it does not
provide automatic expiry detection, issuance, CA recovery, or revocation. The
run then completes routine server and client trust expansion, leaf
activation, and old-trust retirement. It verifies exact generation/reference
convergence, fresh post-controller agent acknowledgments, workload-scoped
rollouts, terminal idempotence, bound plan/Secret UIDs, absence of Secret data
in last-applied annotations, new-identity success, and rejection of both
retired trust directions.
The node-identity checks prove rejection of an arbitrary mismatched node
name, not node-A credentials against a real node B. CI also runs the
`functional` suite on a digest-pinned Kubernetes v1.29.14 image, the
documented minimum; that job reports and does not block, and it runs no TLS
rotation, readiness-outage or collision scenario.
