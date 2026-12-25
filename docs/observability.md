# Observability

KubeNeuron detects and recovers without any metrics stack. The metrics path
is for you: dashboards, metric-based detection of the faults the agent cannot
see itself, and the numbers behind them. This page says what each part of
that path promises, which combinations work, and what happens when a part of
it stops. Field-by-field configuration is in
[Production install](install.md#metrics-path-specobservability).

## What runs where

```text
controller, agents ────────────OTLP/HTTP──▶ Collector ──OTLP──▶ metrics store ◀── Grafana
dcgm-exporter (if present)  ◀──scrape─────┘                       │
                                                                   ▼
                                     vmalert: recording rules, and metric alerts ──▶ controller

agents ──mTLS──▶ controller        (detection and recovery: no metrics involved)
controller ──▶ database            (incidents, approvals, audit trail, GPU-hours)
```

`deploy/install.sh` writes `spec.observability` with `collector`, `store`
and `grafana` all `Managed`, so the operator runs all four parts in the
installation namespace. An installation created without these blocks, or
upgraded from a release that had none, keeps them `Disabled`: an upgrade
never starts a Collector, a store or Grafana by itself. Re-running the
installer without `--observability` leaves an existing installation's
`observability` block as it is, External endpoints and Secret references
included; only a new installation gets `Managed` by default. An explicit
`--observability managed` or `--observability disabled` always applies.
Before it applies anything Managed, the installer prints: "Installing
third-party components, unmodified, pulled from their publishers:
OpenTelemetry Collector, VictoriaMetrics, vmalert (Apache-2.0) and Grafana
(AGPL-3.0). Use --observability disabled to skip them."
`spec.observability.alertmanager` is optional and informational: absent
means none, and the Managed store sends its alerts to the controller
without one.

## The three contracts

**1. KubeNeuron's own metrics.** The controller, agents and operator keep
their Prometheus `/metrics` endpoints. With a Collector, the controller and
agents also push the same registry over OTLP: one set of instruments, the
same `kubeneuron_*` names and labels on both paths. The operator pushes only
when you set the `OTEL_*` variables on its Deployment
([OTLP export](reference-metrics.md#otlp-export)); the manifest, the chart and
`install.sh` do not set them. Otherwise read its metrics from `/metrics`. The names stay as they are; the OpenTelemetry GPU
semantic conventions are still in development, and
[Metrics](reference-metrics.md) lists every series. Feed one backend from
OTLP or from a scrape of `/metrics`, never both, or every series is stored
twice. With two controller replicas, only the one that leads pushes; a
standby's series are only on its `/metrics`. The operator does the same when
it pushes: with leader election (the default) only the operator replica that
leads pushes, and with `--leader-elect=false` every replica does. Each series
the controller and agents push carries `k8s.namespace.name`,
`kubeneuron.installation` and `k8s.node.name`, never the names of your pods,
jobs or namespaces. Read from the code.

**2. The metrics store.** The Managed store is single-node VictoriaMetrics
(Apache-2.0), by default on a 20Gi claim with 30 days of retention. It has no backup and
no authentication: a NetworkPolicy admits only the Collector, vmalert and
Grafana. It is a starter store; for anything you need to keep, point the
Collector at your own store instead. The Managed store comes with vmalert,
which writes the `kubeneuron_gpu_*` series the dashboards read and sends
metric alerts to the controller. An External store gets neither: run
`configs/vmalert/gpu-recording-rules.yaml` and
`configs/vmalert/gpu-alert-rules.yaml` against it yourself. The rule files
in `configs/vmalert` and the dashboard queries are plain PromQL: CI loads
them with promtool (Prometheus v3.16.0) and with vmalert v1.157.0
(`make check-rules`). The unit tests of `gpu-rules.yaml`, of `self-rules.yaml`
and of some of the recording rules in `gpu-recording-rules.yaml` run in both;
those of `gpu-alert-rules.yaml` run in promtool (`make check-rules`) and in
vmalert-tool (`make test-alert-rules`), and `gpu-shadow-rules.yaml` has none.
That is a check of the files, not a run against a live Prometheus. One
difference stays between the two: vmalert counts the first sample of a new
counter as an increase from 0 and Prometheus does not, so during the first
hour of a counter that starts above 0 the
`kubeneuron_gpu_memory_hard_fault_active` ECC and row-remap components can
read 1 on vmalert and 0 on Prometheus.

**3. Dashboards.** A Managed Grafana runs the unmodified Grafana OSS image
(AGPL-3.0), pulled from Docker Hub, with the six boards from
`deploy/grafana` and the store as a read-only datasource. With your own
Grafana, import those JSON files and add the store as a Prometheus
datasource.

The audit trail and the GPU-hours report never travel over this path: they
stay in the controller's database.

## Query the Managed store from your terminal

With the default installation, start a local port-forward and leave it
running while you check VictoriaMetrics.

```sh
kubectl port-forward svc/kubeneuron-metrics-store 8428:8428 -n kube-neuron
```

In another terminal, run a PromQL query. The result for `vector(1)` has
`status` set to `success` and a sample value of `"1"`. Stop the
port-forward with Ctrl-C when you finish.

```sh
curl -fsSG --data-urlencode 'query=vector(1)' http://127.0.0.1:8428/api/v1/query
```

## Combinations

| Collector | Store | Grafana | Works |
|---|---|---|---|
| Managed | Managed | Managed or Disabled | yes: the default |
| Managed | External | Managed (with `grafana.datasource.url`) or Disabled | yes: your store, our Collector and rules you run |
| External | External | Managed (with `grafana.datasource.url`) or Disabled | yes: your Collector routes the metrics; the store is only Grafana's datasource |
| **External** | **Managed** | any | **not offered**: the Managed store accepts writes only from the Managed Collector and has no authentication to open it to yours |
| Disabled | Disabled | Disabled | yes: no metrics path at all |
| Disabled | Managed | any | accepted, but nothing writes into the store: dashboards stay empty and `AlertDetectionConfigured` is `False` with reason `NoCollector` |

The installation is rejected for the External Collector with a Managed
store, for a Managed Grafana without a store to read, and for a Managed
Grafana on an External store without `grafana.datasource.url`.

## Detection from metric alerts

On NVIDIA six fault classes reach KubeNeuron only as metric alerts, because
the agent's kernel-log path does not see them: `thermal`, `power`,
`row-remap-budget`, `pcie`, `exporter-down` and `agent-down`. With the
Managed store vmalert evaluates their rules and the controller opens the
incidents; the table of alerts and thresholds is in
[Production install](install.md#metrics-path-specobservability).
`exporter-down` and `agent-down` only record and notify: no data is not
evidence of a GPU fault.

What has been checked: every rule loads in the pinned promtool and
vmalert. In a VictoriaMetrics and vmalert of the pinned versions,
`GpuThermalThrottle` (`thermal`) fires on synthetic series and reaches the
controller with the real vmalert request. The rules of `exporter-down` and
`agent-down` have unit tests in vmalert-tool. For `power`, the unit test
covers the rule's form in `gpu-rules.yaml`, not the one the Managed vmalert
loads. For `GpuTempCritical` (`thermal`), `row-remap-budget` and `pcie` only
the rule expression is checked. None of the six has been tried on NVIDIA
hardware with the fault itself. Read from the rule tests and the test
scripts.

`AlertDetectionConfigured` on the KubeNeuron resource says whether metric
alerts reach the controller: `True` with the Managed store once vmalert
runs and can reach the controller (it needs a Managed Collector, `spec.notifications.webhookToken`
and, with `spec.tls.publicServerSecretRef`, the CA under `ca.crt` in that
Secret); with an External store `False` until the controller accepts the first
alert. Read from the code.

## When telemetry is lost

| What stops | What you lose | What keeps working |
|---|---|---|
| Collector | new metrics; `ObservabilityCollectorReady` shows the loss. No incident opens: the liveness alerts fire only while the controller's own series still reaches the store, and it comes through the same Collector | detection from the agents, recovery, approvals, audit |
| Metrics store | dashboards and the six metric-alert classes | detection from the agents, recovery, approvals, audit |
| vmalert | the `kubeneuron_gpu_*` series the GPU dashboards read, and the six metric-alert classes; `ObservabilityRulesReady` turns `False` | detection from the agents, recovery, approvals, audit |
| Grafana | dashboards | everything else |
| Controller | incidents from metric alerts until it is back; vmalert sends a firing alert again at every evaluation, so it arrives then | metrics and dashboards |
| everything (`--observability disabled`) | metrics, dashboards and the six metric-alert classes | detection from the agents, recovery, approvals, audit |

A component never waits for telemetry: a failed export is dropped and
counted in `kubeneuron_telemetry_export_failures_total`, and the next one
carries current values. `ObservabilityCollectorReady`,
`ObservabilityStoreReady`, `ObservabilityRulesReady` and
`ObservabilityGrafanaReady` report each Managed part. With a Managed
Collector and an External store, `ObservabilityStoreReady` says instead
whether the store accepts what the Collector sends, see the next section.

With two controller replicas (PostgreSQL store), only the replica that
leads pushes metrics. While no replica leads, nothing is pushed. In a store
that only receives the push, as the Managed store, the "Controller up" tile
then goes to 0 about two minutes after the last push. Panels of current
values keep their last value for some minutes and then show none (in a test
with constructed pushes: still there after four minutes, gone after ten),
except "Notifications dropped (24h)", which goes to 0; panels that count
over an hour or a day keep what is in that window. The alert rules that read
the controller's series or wait for the controller's push go quiet, also one
that was firing. The Managed store does not evaluate
`KubeNeuronControllerNoLeader`, so there the tile is the only sign in that store; it also
shows 0 when a controller leads and its push does not arrive. Where the
controllers are scraped, "Controller up" stays 1 while every controller Pod
answers, also when none leads; there `KubeNeuronControllerNoLeader` is the
sign. Counts that the old leader did not get to push are not in the store.

In a store that holds several installations or clusters, "Controller up"
shows one value for each pair of `installation` and `cluster` labels on the
controllers' series, and "Agents down" and the GPU ECC chart keep nodes of
the same name apart where the series with the node name carry `cluster`, or,
for "Agents down", where `target_info` carries it. Controllers whose series
carry the same two labels, or neither, share one value; that is so in a
Prometheus that receives the push directly and keeps both labels on
`target_info` only. A Prometheus or vmagent in each cluster that sends on by
remote write with `cluster` as an external label tells them apart; so does
promoting the installation name in the receiving Prometheus, when the names
differ. An agent that has no `cluster` anywhere is not counted in "Agents
down" while a node of the same name in a cluster that sets the label reports
through `target_info`. In a store that only receives the push, the value of
a stopped controller shows 0 for up to an hour after its last push while
another is live, and then goes. For up to an hour after `cluster` is first
set, "Controller up" shows 0 under the old labels next to the new value, and
in a store without `target_info` "Agents down" can count agents seen under
the old labels as down. Apart from these three panels and the GPU
temperature and TLS certificate charts, which draw one line per series, the
panels of the "KubeNeuron" dashboard show totals, shares, percentiles, or
one lowest or highest value, over all installations and clusters in the
store.

## Whether an External store accepts the metrics

With a Managed Collector and an External store, the operator reads the
Collector's delivery counters about once a minute and writes what they show
to the condition `ObservabilityStoreReady` of the KubeNeuron resource:

| Status | Reason | What the counters show |
|---|---|---|
| `True` | `Delivering` | the store accepted metrics from the Collector |
| `True` | `DeliveringWithRefusals` | the store accepted metrics, and part of the data was refused or given up and is lost |
| `False` | `NotDelivering` | the store accepted nothing: what the Collector sent was refused or given up and is lost, or data has waited in the Collector for 3 minutes and the Collector keeps retrying |
| `Unknown` | `NothingToDeliver` | the Collector has had no metrics to send for 3 minutes |
| `Unknown` | `DeliveryUnknown` | no answer: the operator has too few reads to compare, could not read the counters, or the Collector does not report them |

The condition's message says which case it is and what to check. "Accepted"
means that the store answered the Collector's write with success; the
operator does not check that the data can be queried.

`Unknown` is not a fault by itself. After an installation, after an upgrade
to this version and after a change of the KubeNeuron's spec that replaces
the Collector's Pod (another endpoint, for example) the condition is
`Unknown` with `DeliveryUnknown` until the operator has reads to compare: a
script that waits for `True` must allow for it. For a store the Collector
has never reached, the condition is `Unknown` until the Collector gives up
its first data, and `False` after that. When a read fails, the operator
restarts or the Collector's Pod is new, the last answer given for the
present spec stands for up to 3 minutes; if the operator has no new answer
by then, the condition turns `Unknown`. A read that fails never turns the
condition `False`. If a policy of your own limits what the operator's Pod
may connect to, allow port 8888 of the Collector's Pods, or the condition
stays `Unknown`.

For this the Collector serves the counters on port 8888 of its Pod, and its
NetworkPolicy admits only the operator there;
[Data and privacy](data-and-privacy.md#connections) names the
series. In every other setup the Collector does not serve them, and for an
External store without a Managed Collector the condition is `True` with
reason `External`: the operator does not check that store.

Seen on a local kind cluster with a made-up credential: with a credential
that the store refused, the condition was `False`, and after the Secret was
corrected it turned `True` without a restart of the Collector. When the
store went away, the condition was `False`. After a change to an endpoint
where nothing listens it was `Unknown` and then `False`. The rest is read
from the code and checked in unit tests; the sentence on a policy of your
own is by reading, and no such policy was tried.

## Uninstalling

`deploy/install.sh --uninstall` keeps the metrics store's claim, with the
metrics of its retention period (30 days by default) including node names,
and prints the command to erase it. `--uninstall --delete-data` deletes it together with the controller's
state, after confirmation. Only the claim labelled as this installation's
store is deleted: another installation's in the same namespace and an
External store are never touched.
