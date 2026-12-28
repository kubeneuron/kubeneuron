# Upgrading and rolling back

This runbook covers upgrading KubeNeuron itself. Third-party dependencies
(GPU Operator, VictoriaMetrics stack) have their own pinned procedure in
[`deploy/kubernetes/dependencies/`](https://github.com/kubeneuron/kubeneuron/tree/main/deploy/kubernetes/dependencies).

The API is `v1alpha1`: minor releases may change it without conversion
support. Read the release notes for every version you skip.

The commands on this page are written for the defaults: the operator in
namespace `kube-neuron`, as the install manifest and `install.sh` place it,
and an installation named `kubeneuron` in namespace `kube-neuron`. With Helm,
the operator Deployment `kubeneuron-operator` is in the release namespace:
use that namespace in the commands that name `deployment/kubeneuron-operator`.
For another installation, use its namespace (`spec.namespace`) and the names
of its CA Secrets (`spec.tls.serverCASecretRef.name` and
`spec.tls.clientCASecretRef.name`; `install.sh` names them
`<name>-controller-server-ca` and `<name>-agent-client-ca`).

## Moving from 0.x to v1.0

Upgrading from 0.x releases is not supported. Uninstall the 0.x installation, then install v1.0.

Helm skips existing CRDs from the chart’s `crds/` directory without checking their release line, so follow the same removal steps below before installing v1.0 with Helm.

Back up policies, configuration and incident history before uninstalling. Back up the state store separately. The old installer can remove install-managed policies shared by multiple installations. Removing a CRD deletes every object of that type across the cluster.

0.x releases are no longer published. Use the copy of the installer and of the release manifest that you downloaded when you installed 0.x. For each installation, run that installer with its original name and namespace:

```sh
bash ./install.sh --uninstall --name "$NAME" --namespace "$NS"
```

After removing all 0.x installations, inspect the original release manifest before deleting it. Its resources can include shared CRDs and a namespace. Deleting a namespace also deletes its PVCs. Once backups are complete, remove the shared operator with `kubectl delete --ignore-not-found -f "$OLD_MANIFEST"`. For v0.7.0 and v0.8.0, remove any remaining CRDs with the command below. For another 0.x release, use the list in that release's manifest.

```sh
kubectl delete crd --ignore-not-found \
  acceleratorruntimeprofiles.kubeneuron.io gpuautonomyplans.kubeneuron.io \
  gpumaintenancewindows.kubeneuron.io gpunodeconfigs.kubeneuron.io \
  gpuplaybooks.kubeneuron.io gpuremediationpolicies.kubeneuron.io \
  gpusignalmappings.kubeneuron.io kubeneurons.kubeneuron.io
```

Check for retained PVCs and external databases before installing v1.0. Select fresh storage so the new installation starts without the old state.

If you no longer have the 0.x installer or manifest, remove the installation by hand after the backups: delete each `KubeNeuron` object and wait for its workloads to go, delete the installation namespaces (this deletes their PVCs; volumes with a `Retain` policy and external databases stay, as noted above), delete the CRDs of the `kubeneuron.io` group (`kubectl get crd -o name | grep kubeneuron.io` lists them), then find and delete what is left at cluster scope:

```sh
kubectl get clusterrole,clusterrolebinding,validatingwebhookconfiguration,mutatingwebhookconfiguration -o name | grep -i kubeneuron
```

The remaining instructions apply to installations running v1.0.0-rc.1 or later.

## Upgrading from v1.0.0-rc.2

The operator and the managed observability Pods no longer run on GPU nodes,
labelled `nvidia.com/gpu.present=true`, `cloud.google.com/gke-accelerator`, `eks.amazonaws.com/instance-gpu-count` or `karpenter.azure.com/sku-gpu-manufacturer`. The controller already stayed off nodes with the first
label, and now stays off nodes with the other three as well. Otherwise the new
operator Pod stays `Pending` and the upgrade does not take effect. Before you
upgrade a cluster where the nodes without these labels have taints the
operator does not tolerate, give the operator a toleration for them in your
copy of the manifest or the chart's values, or add a node without a GPU and
without such taints. Before you upgrade a cluster where every node has one of
these labels, or where you choose not to do either, allow GPU nodes:

- with install.sh, run this release's install.sh with `--allow-gpu-nodes`;
- with the chart, upgrade with `--set affinity=null` and set
  `spec.controller.allowGPUNodes: true`;
- with the install manifest, remove the `affinity` from its operator
  Deployment and set `spec.controller.allowGPUNodes: true`.

If the managed metrics store's volume is bound to a node with one of the GPU
labels above, or to a zone containing only such nodes, its Pod stays
`Pending` after the upgrade. The placement rule also applies when upgrading
from v1.0.0-rc.1. Read from the code.

Seen on a kind cluster during an upgrade from v1.0.0-rc.2: the volume was
bound to a GPU-labelled node. The installation reported `Ready=True`, while
`ObservabilityStoreReady` was `False` with reason `Unschedulable` and
install.sh reported that the metrics store was unavailable. Move the volume
to storage accessible from an eligible node, or explicitly allow the
controller and managed observability Pods on GPU nodes. For the default
installation, apply that opt-in with

```sh
kubectl patch kubeneuron kubeneuron --type=merge -p '{"spec":{"controller":{"allowGPUNodes":true}}}'
```

If the controller uses a volume tied to a GPU node and an incident has cordoned
that node, its replacement Pod stays Pending at either upgrade step until
the node is uncordoned. Seen in an upgrade rehearsal on a kind cluster.

With GPU nodes allowed, the kubelet of a GPU node that runs the operator or the controller holds their rights; see [Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run). See [Nodes without GPUs for the operator and the controller](install.md#nodes-without-gpus-for-the-operator-and-the-controller).

The operator now manages KubeNeuron installations only in the namespaces of
its `--installation-namespaces` flag, with the RoleBinding
`kubeneuron-operator-namespace` in each. The install manifest gives it
`kube-neuron`, with the binding there. The Helm chart gives it the namespaces
of the value `installationNamespaces`, by default the release namespace, and
makes the binding in each. In any other namespace the operator changes
nothing: the installation's controller and agents keep running as they are,
and its Ready condition is False with reason `NamespaceNotPermitted`. These
are the namespaces of your installations:

```sh
kubectl get kubeneurons -o jsonpath='{range .items[*]}{.spec.namespace}{"\n"}{end}' | sort -u
```

- With install.sh, run this release's install.sh as for any upgrade. It adds
  the namespace of every KubeNeuron resource in the cluster and makes the
  bindings.
- With Helm, list these namespaces in `installationNamespaces`, for example
  `--set 'installationNamespaces={kube-neuron,research}'`, and run
  `helm upgrade`. Each must exist.
- With the install manifest, after you apply it, create the binding in each
  of these namespaces other than `kube-neuron`, then set the flag to all of
  them, comma-separated, here for `research`:

  ```sh
  kubectl -n research create rolebinding kubeneuron-operator-namespace \
    --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator
  kubectl -n kube-neuron patch deployment kubeneuron-operator --type=json -p '[
    {"op": "test", "path": "/spec/template/spec/containers/0/args/4", "value": "--installation-namespaces=kube-neuron"},
    {"op": "replace", "path": "/spec/template/spec/containers/0/args/4", "value": "--installation-namespaces=kube-neuron,research"}]'
  ```

  The patch changes nothing and fails unless the flag is
  `--installation-namespaces=kube-neuron`, as the manifest sets it. Applying
  the manifest again sets the flag back to `kube-neuron`.

The operator checks its namespaces when it starts and every minute. When the
ones it may work in change, it says so in its log and stops, and Kubernetes
starts it again with them.

A Managed collector now finds dcgm-exporter only in the namespaces of the
operator's `--dcgm-exporter-namespaces` flag, by default `gpu-operator`, with
the RoleBinding `kubeneuron-operator-dcgm-exporter` in each. install.sh adds
the namespaces where it finds dcgm-exporter and makes the bindings. With Helm,
list them in `dcgmExporterNamespaces`. With the install manifest, create the
binding, as in [Metrics path](install.md#metrics-path-specobservability). Until
then `ObservabilityGPUMetricsReady` is False and names the namespaces where the
operator looked.

During an upgrade from v1.0.0-rc.2 with managed observability, if the
KubeNeuron resource names no dcgm-exporter namespace, the `Ready` condition
can report `ReconciliationFailed` with a message that the operator cannot
list Services at the cluster scope. The operator of v1.0.0-rc.2 writes it
while it still runs after the new manifest has narrowed its permissions.
The permissions error clears when the new operator takes over and updates
the condition. That can be after the KubeNeuron resource is patched: the
operator of v1.0.0-rc.2 does not give up its leader lease when it stops, so
the new operator waits until that lease runs out. Seen on a kind cluster
without a GPU, in an upgrade from v1.0.0-rc.2 to a local build; there `Ready`
was then False with reason `RuntimeUnavailable` while the controller and the
agents rolled out, and True once they were ready. If the permissions error
stays, read the operator log:

```sh
kubectl -n kube-neuron logs deployment/kubeneuron-operator
```

The operator no longer makes a ClusterRole for each installation. The install
manifest and the Helm chart now come with the ClusterRoles of the controller:
`kubeneuron-controller-base`, and for the features that need more access
`kubeneuron-controller-checkpoint`, `kubeneuron-controller-dra`,
`kubeneuron-controller-context-batch`, `kubeneuron-controller-context-kueue`
and `kubeneuron-controller-context-ray`. The operator binds the controller of
each installation to the base role and to the role of each feature the
installation enables, with the ClusterRoleBindings `<name>-controller-base`,
`<name>-controller-checkpoint` and so on. The controller's access to the
ServiceAccounts, the agent DaemonSets and the Lease of its installation, by
name, is in the Role `<name>-controller` in the installation namespace.

The ClusterRole and ClusterRoleBinding `<name>-controller` that the rc.2
operator made remain after the upgrade and still give the controller the
access of rc.2: this release's operator may neither change nor delete them.
Once the operator has bound the controller to the new roles, and while the
binding exists, the installation's `LegacyControllerRole` condition is True
and names the command that deletes both; the installation stays Ready. While
a new role that the installation needs does not exist, the operator does not
set the condition, and Ready is False and names the role.

- With install.sh, run this release's install.sh as for any upgrade. It
  waits up to 120 seconds for the condition to become True, then deletes the
  two of the installation it upgrades. If the condition is not True by then,
  it deletes nothing, says that it kept them, and asks you to run it again
  later.
- With Helm or the install manifest, and for any other installation, delete
  them once the first command prints True:

  ```sh
  kubectl get kubeneuron <name> -o jsonpath='{.status.conditions[?(@.type=="LegacyControllerRole")].status}'
  kubectl delete clusterrolebinding,clusterrole <name>-controller --ignore-not-found
  ```

The operator removes the condition at its next reconcile, which runs at
least every 3 minutes when nothing else changes.

This release also brings the ValidatingAdmissionPolicy
`kubeneuron-operator-grants` and its binding, for Kubernetes 1.30 or later.
The paragraph on the operator's rights in
[Data and privacy](data-and-privacy.md#connections) says what the API server
refuses with them.

- With install.sh, the script applies them on Kubernetes 1.30 or later and
  stops with an error if it cannot: the kubectl account needs `get`,
  `create` and `patch` on `validatingadmissionpolicies` and
  `validatingadmissionpolicybindings`. On Kubernetes 1.29 it says that the
  API server does not make this check; run install.sh again after the
  cluster is upgraded to 1.30 or later.
- With Helm, the chart includes them when the cluster is 1.30 or later.
  After a cluster upgrade from 1.29, run `helm upgrade` again.
- With the install manifest, apply them yourself, as step 1 of
  [Upgrade order](#upgrade-order) says.

The policy does not change or remove the rc.2 binding `<name>-controller`:
the API server applies it to requests, not to stored objects. While the
rc.2 operator still runs after the policy is applied, a binding that it
asks for can be refused; the refusal is in its log.

With a PostgreSQL store, the controller Service now targets the controller
Pod's `api` port (8090) instead of its `http` port (8080). The Service's own
port is still 8080, so clients that use the Service need no change. If you
wrote your own NetworkPolicy, Ingress or mesh rule that admits API traffic to
controller Pods on port 8080, also admit port 8090 before you upgrade. Scrape
metrics from the Pod's `http` port as before. The two controller Pods also
connect to each other on port 9444; if a default-deny NetworkPolicy covers
the installation namespace, admit this port between the controller Pods.
If the port is blocked, part of the requests to the controller fail, then the
standby stops being ready and the KubeNeuron object reports it in its Ready
condition.

Before step 1, a healthy v1.0.0-rc.2 PostgreSQL pair can report
`Ready=False` with reason `RuntimeUnavailable` because only its leader is
ready. Check that both controller Pods are Running, one is 1/1 Ready and
the standby is 0/1, and that `kubeneuronctl status` answers through the
controller Service for this installation. If those checks pass, this is how a
healthy pair looks in v1.0.0-rc.2, and the upgrade can start. Seen in an
upgrade rehearsal on a kind cluster.

Step 1 can replace the controller and agent Pods of each installation once,
still using the rc.2 images, when the operator applies the new Pod templates
before step 2. Step 2 replaces them with the new images.
With the install manifest, plan for two interruptions to the API,
panel and webhooks as the controller Pods are replaced. With PostgreSQL,
do step 2 immediately after step 1: between the steps the Service already
targets the new API port, which the rc.2 controller does not serve. Requests
to the controller API through the Service (kubeneuronctl, the web panel and
alert webhooks) are refused between the steps. The
Ready condition names `spec.controller.image`. After step 2 both controller
Pods become Ready and the API answers again. SQLite also has both Pod
replacements, but its Service keeps the same port. Seen in an upgrade
rehearsal on a kind cluster.

The store migrations of this release go up to SQLite 0048 and PostgreSQL 0039.
The first (SQLite 0042, PostgreSQL 0033) adds the indexes by which the hourly
retention pass finds the records it deletes. The next (SQLite 0043, PostgreSQL
0034) adds a column with a constant default, which records whether the notice
of a kept replacement machine waits for a notification channel; it rewrites no
rows. The next (SQLite 0044, PostgreSQL 0035) adds a column that records
whether a replacement machine was left running for an operator and is not
settled yet, and sets it on the incidents that have such a machine; it rewrites
only those rows. The next (SQLite 0045, PostgreSQL 0036) adds an empty table
for incident notices that wait for a notification channel; it changes no
existing table. The next (SQLite 0046, PostgreSQL 0037) adds a column that
marks an incident whose remove-first replacement is left for an operator and
whose record names the node pool; it rewrites only those rows. The next (SQLite
0047, PostgreSQL 0038) adds a column on incidents for a GPU count and fills it,
for the records of nodes already marked as gone, on the incidents on those
nodes that recorded no accelerators, no GPU UUID and no PCI address and no node
UID other than the record's (see [data and
privacy](data-and-privacy.md#deletion-and-access)); it rewrites only those
rows. The last (SQLite 0048, PostgreSQL 0039) adds indexes on existing tables,
for reads the controller makes in its reconcile pass; it adds no column and
rewrites no rows. No migration deletes a row. Each migration is committed by
itself, and a controller that starts after an interrupted upgrade continues
with the migrations that are still missing.
The
record of a node marked as gone 30 days or longer before the upgrade can be
deleted on the first complete read of the Node objects after it, under the
rules on that page.
The controller builds the indexes before it starts serving, so the first start after
the upgrade takes longer on a large store. Until the build finishes the
controller Pod is not Ready: the controller Service has no endpoint and
requests through it are refused. A request sent to the Pod's `http` port
(8080) is answered with 503 "store migration in progress"; with a PostgreSQL
store, the Pod's `api` port (8090) is not open until the controller serves.
The Pod is not restarted, however long the build takes. If you start the controller yourself, point its
readiness probe at `/readyz` and its liveness probe at `/healthz`: `/healthz`
answers while the store is migrated, so the build is not interrupted, and
`/readyz` answers only when the controller serves. With a SQLite store, also
set `SQLITE_TMPDIR` to the directory of the store, so that the build writes its
temporary files on the volume whose free space the controller checks, and not
to `/var/tmp` or `/tmp`.

With a SQLite store, make sure the controller's volume has enough free space
before you upgrade. While the controller builds the indexes the store grows.
Before it runs any migration on an existing store, the controller computes the
space the index builds that are still missing can need, from the records they
will index and with a margin, and compares it with the free space of the
volume. The amount can be more than the indexes take in the end and more than
the size of the store, so the check can refuse a volume on which the builds
would have fit. A backup made in [step 1](#before-any-upgrade) through the
controller (the backup endpoint or the backup CronJob) is written on the same
volume, but a backup that succeeded does not show that there is room for the
migration, and neither does a VolumeSnapshot. To estimate the free space,
compare the size of the downloaded backup with the capacity of the volume
(`kubectl -n <namespace> get pvc <name>-controller-state`), or, if you collect
kubelet metrics, read `kubelet_volume_stats_available_bytes` for that claim.

With too little space the controller migrates nothing in that start: it stops
with a message that names the space it needs, the space the volume has and the
schema the store is at, which the Ready condition of the KubeNeuron object and
`kubectl describe pod` show, and restarts until there is enough. Enlarge the
volume (`spec.workflowStore.sqlite.size`, if your storage class allows
expansion). The controller also migrates nothing and stops when it cannot read
the free space of the volume or count the records; its message then says that
the store could not be opened, and the log of the stopped controller has the
cause. A controller built for a platform other than Linux and macOS cannot
read the free space, so it does not open an existing store that still needs an
index build.

The volume can still fill up after the check, while a migration runs. In a
unit test with a write limit set in SQLite, the migration that hit the limit
was rolled back, the store stayed at the schema before it, and the next open
completed the migration; no volume was filled. When a migration fails and the
controller has confirmed that the schema is still the one from before that
migration, it stops with a message that names the migration and that schema;
in every other case its message says that the store could not be opened. After
you enlarge the volume, the next start makes the same check where the store
already exists and, if the check passes, goes on with the migrations that are
still missing.

Whether the previous images can open the store without a restore depends on
the schema the message names: v1.0.0-rc.2 opens a store that is still at
SQLite 0041 and refuses a newer one. For v1.0.0-rc.1 the limit is the schema
that "Upgrading from v1.0.0-rc.1" below names as the one the upgrade starts
from (both read from the tags). A store at a newer schema needs the restore of
the backup taken before the upgrade, as described below for the return to
v1.0.0-rc.2.

`spec.workflowStore.retention` needs this release's KubeNeuron CRD, which step 1
of the [upgrade order](#upgrade-order) applies. Helm does not update CRDs that
are already installed: with Helm, apply the chart's `crds/` directory with
`kubectl apply -f` first. With an earlier CRD the API server drops the field
without an error, the controller keeps its default retention, and the
`StoreRetention` condition shows both periods as not set.

The controller now opens the SQLite store at exactly the path given in `-db`.
Before, a path that contains `?`, `#` or a percent sequence such as `%41` was
read as a URI, and the store file was created under a different name: the path
cut at the `?` or `#`, or with the sequence decoded. This affects only a
controller that you start yourself with such a path; an installation through
the operator always uses `/var/lib/kube-neuron/kubeneuron.db`. If you run one,
stop the controller and rename the existing store file to the path given in
`-db`, together with its `-wal`, `-shm` and `-journal` files if they exist,
before you start this version. Otherwise the controller starts with a new,
empty store, and the earlier file stays under its old name.

The operator now keeps the signing key of each CA it issued in a Secret of its
own, `<CA Secret>-signing-key`, which no KubeNeuron Pod refers to: by default
`kubeneuron-controller-server-ca-signing-key` and
`kubeneuron-agent-client-ca-signing-key`. Until now the key was in the CA
Secret itself. Agent and controller Pods refer to the CA Secrets, so the
kubelet of a node running one of them could read a key. On its first reconcile
after the upgrade, the operator copies each key into the new Secret and then
removes it from the CA Secret. Moving the keys changes no certificate and
restarts no Pod. The operator moves the keys under issuer External too, out of
each CA Secret it issued itself before the switch, and changes nothing else in
it. If a script of yours reads `ca.key` from a CA Secret, have it read
`<CA Secret>-signing-key` instead.

The upgrade moves the keys but does not change them. If you have reason to
think that the kubelet credentials of a node running a KubeNeuron agent or
controller were compromised before the upgrade, issue new CAs after it, as in
[Issuing new CAs](operations.md#issuing-new-cas).

If you back up or copy the Secrets of this namespace, the two new Secrets hold
the CA keys; a CA Secret restored without its signing-key Secret gives
`CARotationRequired`.

Agents now get ServiceAccount tokens that expire after 20 minutes instead of
an hour, so the upgrade rolls each agent DaemonSet once, node by node.

An uninstall with this release's `install.sh` keeps the Secrets that
`install.sh` from v1.0.0-rc.2 or earlier created: `<name>-operator-api-token`,
`<name>-webhook-token` and, with the panel, `<name>-panel-users`, which holds
the panel accounts and their password hashes. The script names each Secret it
kept. To remove one, run: `kubectl -n <namespace> delete secret <name>`

Secrets that `install.sh` from v1.0.0-rc.2 or earlier wrote hold their
content a second time, in the
`kubectl.kubernetes.io/last-applied-configuration` annotation. An upgrade
with this release's `install.sh` removes that annotation from
`<name>-operator-api-token`, `<name>-webhook-token` and
`<name>-panel-users` where they carry it, and keeps their keys. For each
one it prints
`removed the annotation kubectl.kubernetes.io/last-applied-configuration from Secret <namespace>/<secret>; its keys are unchanged`.
If it prints a warning for a Secret instead, or if you upgrade with the
Helm chart or the install manifest, run this for each of these Secrets:

```sh
kubectl -n <namespace> annotate secret <secret> kubectl.kubernetes.io/last-applied-configuration-
```

The command removes the annotation from the Secret and keeps its keys. On
a Secret that does not carry the annotation it changes nothing, and
`kubectl` can still print `secret/<secret> annotated`.
If you manage one of these Secrets yourself with `kubectl apply`, your
next `kubectl apply` of it warns that the annotation is missing and can
write it again; for that one apply, a key that you removed from your file
can stay in the Secret.

Agents of v1.0.0-rc.2 have the same registration protocols and register
with the new controller during the rolling upgrade. Read from the code.

Before you upgrade:

- Back up the workflow store: this release migrates it (SQLite 0042 to 0048,
  PostgreSQL 0033 to 0039), and a return to v1.0.0-rc.2 needs that backup
  restored, because its controller refuses a store with a newer schema.
- A runtime profile's `allowedActions` list now limits every repair step on
  the nodes the profile selects, not only a GPU reset. Before you upgrade,
  add to each AcceleratorRuntimeProfile the entries for the steps you want
  KubeNeuron to run there;
  [Allow actions on a GPU node](accelerator-runtime-profiles.md#allow-actions-on-a-gpu-node)
  has the table and an example. Without them, and with an empty list, an
  incident on those nodes goes to a person before the first step. Nodes that
  no profile selects are unchanged.
- **Signal mappings.** The API now rejects a `GPUSignalMapping` with entries
  in `labels`, or whose `source` is not `xid` with `xidCodes`, `alertmanager`
  with `alertName` or `fault` with `faults`. Such a mapping already stopped
  the configuration of the installation it names. Before you upgrade, fix or
  delete such mappings. One that stays is, on Kubernetes 1.30 or newer,
  refused at the next change of its spec; on Kubernetes 1.29 every write to
  it is refused, including the operator's status updates, until it follows
  the rules. It can still be corrected in one change or deleted. List what
  you have:

  ```sh
  kubectl get gpusignalmappings -o custom-columns=MAPPING:.metadata.name,SOURCE:.spec.source,XIDCODES:.spec.xidCodes,ALERT:.spec.alertName,FAULTS:.spec.faults,LABELS:.spec.labels
  ```

  A row is fine when SOURCE is `xid` and XIDCODES is set, `alertmanager` and
  ALERT is set, or `fault` and FAULTS is set, and LABELS shows `<none>` or
  `map[]`. An unset column shows `<none>`.
- **Playbook approvals.** The API now rejects a `GPUPlaybook` with a
  `RecycleNode` or `ReplaceNode` step whose approval is not `Required`, as it
  already did for `Reboot`. Such a playbook already stopped the configuration
  of its installation. Before you upgrade, fix or delete such playbooks. One
  that stays is, on Kubernetes 1.30 or newer, refused at a change of its spec
  that does not fix the approval; on Kubernetes 1.29 every write to it is
  refused, including the operator's status updates, until its approval is
  fixed. It can still be corrected in one change or deleted. This lists each
  playbook and step to fix (it needs `jq`):

  ```sh
  kubectl get gpuplaybooks -o json | jq -r '.items[] | .metadata.name as $p | .spec.steps[] | select((.action == "Reboot" or .action == "RecycleNode" or .action == "ReplaceNode") and .approval != "Required") | "\($p)\t\(.name)"'
  ```
- **Maintenance windows with `pauseAutomation: false`.** The API now rejects a
  `GPUMaintenanceWindow` with `pauseAutomation: false`. Such a window already
  stopped the configuration of the installation it names. Before you upgrade,
  set `pauseAutomation: true` in such windows or delete them. One that stays
  is, on Kubernetes 1.30 or newer, refused at a change of its spec that keeps
  `false`; on Kubernetes 1.29 every write to it is refused, including the
  operator's status updates, until it is corrected. It can still be corrected
  in one change or deleted. List what you have:

  ```sh
  kubectl get gpumaintenancewindows -o custom-columns=WINDOW:.metadata.name,PAUSE:.spec.pauseAutomation
  ```

  A row that shows `false` is one to correct.
- **Fault class names.** A fault class in `spec.match.class` of a
  `GPURemediationPolicy`, `spec.class` of a `GPUSignalMapping` and
  `spec.safety.checkpointCoordination.skipClasses` may now contain only
  letters, digits, `-`, `_` and `.`, start with a letter or a digit and be at
  most 63 characters long ([Class names](playbook-authoring.md#class-names)).
  List the classes you use:

  ```sh
  kubectl get gpuremediationpolicies -o custom-columns=POLICY:.metadata.name,CLASS:.spec.match.class
  kubectl get gpusignalmappings -o custom-columns=MAPPING:.metadata.name,CLASS:.spec.class
  kubectl get kubeneurons -o custom-columns=NAME:.metadata.name,SKIPCLASSES:.spec.safety.checkpointCoordination.skipClasses
  ```

  Rename a class outside the rule before you upgrade. Otherwise the operator
  of this release stops publishing configuration, the `KubeNeuron` reports
  `ConfigurationValid=False` with the object, the field and the class, and the
  controller and the agents keep running the previous version with the
  configuration they had, until the class is renamed. Read from the code.
  Seen on a kind cluster with Kubernetes 1.33: after the new CRDs were applied
  over a policy with the class `xid/79`, a write that left the class unchanged
  was accepted, a change to `xid/48` was refused and a change to `XID-48` was
  accepted, and a new signal mapping with the class `xid/79` was refused. On
  Kubernetes 1.29 a change of the metadata or of the spec of such an object is
  refused until its class follows the rule; the operator's status updates are
  accepted, and the object can still be corrected in one change or deleted.
  Seen on a kind cluster with Kubernetes 1.29.
- **Playbook params.** A step param whose name starts with `kubeneuron.` is
  now refused, as described under [Before any upgrade](#before-any-upgrade).
  This lists each playbook and step with such a param (it needs `jq`):

  ```sh
  kubectl get gpuplaybooks -o json | jq -r '.items[] | .metadata.name as $p | .spec.steps[] | select((.params // {}) | keys | any(startswith("kubeneuron."))) | "\($p)\t\(.name)"'
  ```

  Seen on a kind cluster: it listed the step of a playbook with such a param
  and no step of a playbook without one.
- **Helm with another `serviceAccount.name`.** The chart's
  `serviceAccount.name` now names only the operator's ServiceAccount and the
  subjects of the bindings that point to it. The Roles, ClusterRoles and
  bindings are named `kubeneuron-operator-*` whatever the value; the charts
  of v1.0.0-rc.1 and v1.0.0-rc.2 named them after the value. With the default
  value nothing changes. With another value, `helm upgrade` creates the
  `kubeneuron-operator-*` objects and deletes those named after the value. A
  binding you made yourself to one of the deleted roles then grants nothing:
  make it again to the `kubeneuron-operator-*` one. This lists the bindings
  and the roles they point to:

  ```sh
  kubectl get clusterrolebindings,rolebindings -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,KIND:.roleRef.kind,ROLE:.roleRef.name
  ```

  Seen on a kind cluster with `--set serviceAccount.name=kn-op`, without
  operator images: `helm upgrade` from a pre-release chart replaced the
  `kn-op*` Roles, ClusterRoles and bindings with `kubeneuron-operator*` ones,
  the operator Deployment kept the ServiceAccount `kn-op`, and a
  ClusterRoleBinding made by hand to `kn-op-namespace` stayed while that
  ClusterRole was gone.
- **Reading the text behind audit records.** Text from a cloud provider,
  Kubernetes or an agent in an incident's audit trail is now left out of
  `GET /api/v1/incidents/{id}`, `kubeneuronctl incidents show` and the panel.
  `kubeneuronctl incidents show <id> --details` reads it with the operator API
  token, or with a Kubernetes token whose RBAC grants `get` on the subresource
  `kubeneurons/diagnostics`; `get` on the object does not cover it, and a
  panel session is refused. Give that rule to the people who need the text,
  as described under [Tokens](operations.md#tokens). Read from the code.
- **The reason of a replacement that ended before the upgrade.** For an
  add-first or remove-first replacement that ended under the earlier
  release, `GET /api/v1/incidents`, `GET /api/v1/incidents/{id}` and the
  body of the generic webhook now carry `details withheld: …` in place
  of the saved reason (`successor.reason`, `remove_first.reason`), also
  when the reason was KubeNeuron's own sentence; `kubeneuronctl incidents
  show` prints that sentence in place of the reason of an add-first
  replacement. A reason that an operator typed when settling the
  replacement is not withheld by this rule. The audit entry
  `remove-first-needs-operator` that the earlier release wrote has its
  `result` withheld in the same way in `GET /api/v1/incidents/{id}`, the
  panel and `kubeneuronctl incidents show`. With the access described in
  the item above, `kubeneuronctl incidents show <id> --details` prints
  the saved reason of an add-first replacement and, for a remove-first
  replacement, the audit entry of the plan's end, whose `result`
  contains the same text. A script that reads these fields can need a
  change. When the earlier release saved the hand-over
  of an add-first replacement to an operator and the notification for it
  is sent after the upgrade, the notification says that the replacement
  was handed to an operator before this version was installed and does
  not carry the saved reason. An incident that the earlier release left
  with a person while its replacement was still open gets one more
  notification, once. Read from the code.
- **The cause of a failed step.** For a step that fails, a recovery that is
  held and a handover, records written after the upgrade hold KubeNeuron's
  own explanation in their detail, and the error from the cloud provider,
  Kubernetes or the workflow store is written to the controller log with
  the incident and, for a step, the step. Keep the controller log if you
  need these causes later. Records written before the upgrade are not
  changed. A script that matches the text of a failed step's `result`, of
  an escalation notification, of the `ConfigurationValid` message, of the
  generic webhook's retry and dead-letter log lines, or of a `400`, `404`
  or `413` answer of the operator API can need the new wording; see
  [the API reference](reference-api.md). Read from the code.
- **Clients of the operator API.** Readiness has the new reasons
  `AgentStartRefused` and `NoGPUActionAllowed`: a client that checks reason codes
  against a closed list must accept them. `GPUVisibility` is now `False` with
  reason `SMIMissing` or `DriverUnavailable` while the agents on some nodes do
  not start for those causes, also while other agents report GPUs. A script
  that signs in with `POST /api/v1/login` must send one JSON object of at most
  4 KiB, with nothing but white space after it. Read from the code.
- **The panel.** A token pasted into the panel is exchanged for a session: 1
  hour with a Kubernetes token, up to 12 hours with the static token. After a
  sign-in with a token, the panel does not run Extended diagnostics or
  approvals that require a role: run them with `kubeneuronctl` and your
  token. Read from the code.
- **install.sh.** A re-run of this release's `install.sh` reads the Kubernetes
  server version with `kubectl get --raw=/version`. If it cannot, it stops and
  says to check your kubectl context and your access to the API server with
  that command. Read from the code.
- **Incidents for one GPU.** `POST /api/v1/incidents` now refuses `gpu_index`
  without `gpu_uuid` with `400`; before, it opened an incident for the whole
  node. Send `gpu_uuid`, with or without `gpu_index`, or neither for the whole
  node. An incident that was opened before the upgrade with a UUID and an index
  that is not that GPU's takes the GPU's index before its next step that the
  node's agent runs, or runs a part of, when the node's agent has reported in
  the last five minutes and its list names the GPU exactly once and with an
  index. Without that, and for an action that was queued before the upgrade,
  its idle check, wait and quiesce steps are refused before they start, and the
  GPU is left as it was. If a step was refused this way, resolve that incident
  once the refused step has ended (`kubeneuronctl resolve <incident-id>`), and
  open a new one with the UUID.
- **Requests the API now refuses.** `POST /api/v1/incidents` needs the name of
  a node of the cluster that is not gone from it, and, when it names a GPU, a
  UUID that the node's agent reported once. A `device_id` in
  `POST /api/v1/simulations` or `POST /api/v1/health-checks` must be a device
  from one of the node's accelerator reports
  (`GET /api/v1/nodes/<node>/accelerators`); leave it out for a node that has
  no report. `resource_version` and `park_epoch` must not
  be negative: send the value you read, or leave the field out for no check.
  Each of these was accepted before and now gets `400`. The
  `kubeneuronctl remediate quickstart-demo` command from the quickstart of
  earlier releases is one of these requests: run it with the name of a node of
  the cluster.
- **More requests the API now refuses.** For scripts that call the API
  themselves: send only `username` and `password` to `POST /api/v1/login`; in a
  `state` filter send only states the list holds, with no empty item (a state
  that is not known used to match nothing and now gets `400`, also through
  `kubeneuronctl incidents --state` and
  `kubeneuronctl runtime-qualifications list --state`); `port` in
  `GET /api/v1/targets` must be a number from 1 to 65535; and leave out body
  fields that a route does not read, which the API reference lists per route.
  `kubeneuronctl` and the panel send none of the refused body fields. A health
  check or a simulation created before the upgrade keeps an empty tenant and
  cluster, so the `tenant` and `cluster` list filters still do not find it.
- **Health checks in DryRun or while automation is paused.** From v1.0.0-rc.3,
  a Quick or Extended health check requested while automation is paused or the
  installation is in DryRun is recorded as `blocked` with the reason
  `HealthCheckPaused` or `HealthCheckDryRun`; the same value is in the
  record's snapshot field `health_check_stop_reason`. A request whose node
  record is incomplete is still `Unknown` with `SnapshotIncomplete`. In
  v1.0.0-rc.2 a request in DryRun was decided as in Enabled mode: for a node
  with no accelerator report it was `Unknown` with `EvidenceStale` and
  `refresh_evidence`, when the node record was complete, the node's agent
  healthy and no earlier check had refused the request. An installation is in
  DryRun unless you changed its
  execution mode. If a script or an alert reads the reason of a health check,
  add the two new values. Passive checks are not affected. Checked in unit
  tests and by reading the v1.0.0-rc.2 code; not run on a live cluster.
- **Idle steps without NVIDIA tooling.** With node-level actions on and no
  `spec.agent.hostTooling`, `IdleCheck` and `WaitIdle` are now refused, and
  the playbook stops with the incident handed to a person (`NEEDS_HUMAN`),
  where, for an incident that names a GPU, the step used to pass unchecked and
  the playbook went on. Set `spec.agent.hostTooling` together with node-level
  actions, so that the steps can check the GPU.
- **Playbooks with a verify step.** A verify step now waits for evidence from
  after the step before it (see Fixed in the changelog). It waits up to the
  step's `timeout`, or 30 minutes when the step sets none; the playbooks of
  the policy packs set none. When the evidence does not come, the step's audit
  entry reads `FAILED: the step did not finish in time`, with a detail such as
  `verify.node_health: no agent heartbeat from <node> since the step before
  ended (context deadline exceeded)`, and the playbook's failure path runs.
  When KubeNeuron cannot tell whether a runtime profile selects the node, for
  example because two profiles select it, the detail says so, and the step
  fails at its timeout in the same way. Until then `kubeneuronctl incidents
  show` gives the state `EXECUTING`, and the last audit row is the verify
  step's. If a playbook of your own has a verify step, set a `timeout` on it
  that fits how long your nodes take to report again after the step before it.
  If it runs `VerifyGPUHealth` on NVIDIA nodes that an
  `AcceleratorRuntimeProfile` selects, check before you upgrade that those
  nodes' agents send accelerator reports: `kubeneuronctl runtime-contracts
  coverage --vendor nvidia` lists those nodes with `SELECTION Exact`, and
  `ATTESTATION Missing` or `Stale` on such a row means no current report.
  Without a report from after the step before, the step now fails. A verify
  step after a `Reboot` fails at once, with `FAILED: the step returned an
  error`, when the node's agent had sent no boot ID before the reboot.
- **Idle checks where nvidia-smi gives no process ID.** The agent's idle check
  now fails when the GPU's process list from `nvidia-smi
  --query-compute-apps=pid` has a line that is not a process ID, such as
  `[N/A]`. Before, a list of only one `[N/A]` line counted as idle; any other
  list with a line that is not a process ID was a `not_idle` refusal. On a
  node where nvidia-smi prints one `[N/A]` line for a GPU, an idle check step
  that passed before now fails, a wait for an idle GPU that passed before runs
  to its timeout and fails, and a GPU reset is refused, each with `cannot tell
  whether GPU <n> is idle: the process list had a line that is not a process
  ID`; the playbook stops there and the incident goes to a person. To see
  whether a node answers this way, run `nvidia-smi --query-compute-apps=pid
  --format=csv,noheader` on it while a workload uses its GPUs: every line is a
  process ID; any other line makes the check fail. If there is one, run GPU
  steps on that node by hand, after you have checked yourself that no workload
  uses the GPU, until nvidia-smi there gives process IDs. No such node was
  looked for or tested. Read from the code.
- **Playbooks with an `EvictGPUWorkload` step, and the impact preview.** The
  step now evicts more pods and takes longer. It also evicts a pod that mounts
  `/dev` or a GPU device file from the host, and a pod whose ResourceClaim
  holds a GPU; DaemonSet and mirror pods are not counted through a volume or a
  claim ([the rule](playbook-authoring.md)). A pod that mounts `/dev` or a
  path under `/dev/dri` for another purpose is evicted too. The impact
  preview, the checkpoint advisory and the dry-run count use the same rule.
  After the evictions the step waits until the pods whose eviction Kubernetes
  accepted are gone from the node. The built-in `kubeneuron-workload-restart`
  playbook gives its evict step 10 minutes; a step with no timeout of its own
  has 30 minutes; checkpoint coordination uses the same time. If the step is
  ended by its timeout during this wait, the step fails, its audit entry reads
  `FAILED: the step did not finish in time`, and the playbook's failure path
  runs. The controller log then names up to five of the evicted pods that
  KubeNeuron had not seen leave: it has `evicted pods still on <node>: …` when
  the last list of the node's pods succeeded, and
  `evicted pods last seen on <node>: …` or
  `evicted pods not known to have left <node>: …` when that list failed. An
  error returned just before the timeout can make the audit entry read
  `FAILED: the step returned an error` instead.
  Before, the step ended at once and the next step started. To tell GPU pods
  from others the controller now needs `get` on `resourceclaims` in
  `resource.k8s.io`. The install manifest and the Helm chart add this rule to
  the ClusterRole `kubeneuron-controller-base`. If you edited the controller's
  ClusterRoles by hand, add the rule before you upgrade (`apiGroups:
  ["resource.k8s.io"]`, `resources: ["resourceclaims"]`, `verbs: ["get"]`).
  Without it the step fails on the first pod that references a claim and is
  not counted in another way, with `… could not be read (forbidden); nothing
  was evicted`, and evicts nothing; the impact preview shows each such pod as
  using a GPU, with `claim_unreadable: forbidden` and the warning
  `ResourceClaimUnreadable`. On a cluster that does not serve
  `resource.k8s.io/v1` the same happens with `not-found`, at every approval.
  Pods that reference no ResourceClaim are not affected.
- **Installations with `spec.safety.verifyQuietWindow` of 6 minutes or less.**
  An incident in `VERIFYING` now resolves only on a heartbeat that the
  controller received after the incident entered `VERIFYING`, and on an
  accelerator report stamped by the agent more than a minute after that (see
  Fixed in the changelog). Before, a heartbeat or a report from before the
  last step ended could count. With such a window an incident can now stay in
  `VERIFYING` after the window has passed, until that evidence comes; a
  `verify-waiting` entry of its audit trail then says `no agent heartbeat
  since the last step ended` or, for example, `no nvidia accelerator report
  since the last step ended`. If none comes by the evidence deadline (three
  quiet windows, at least 10 minutes), the incident goes to a person. On a
  node whose clock is behind the controller's, a report counts that much
  later; if that is past the evidence deadline, the incident goes to a person.
  With a window of more than 6 minutes nothing changes. Read from the code.
- **After a controller start or a change of leader.** New remediations, and
  reboot and driver reinstall steps, now wait until the controller has counted
  the remediations in progress from its workflow store (see Fixed in the
  changelog). Before, they were admitted also when that count had failed.
  While the store cannot be read they stay held, and the controller log gives
  the reason `the remediations already in progress are not counted yet: this
  controller could not read them from the workflow store when it took the
  lead`; check why the controller cannot read its store. A step that was
  running at the start and that the controller cannot resolve, for example
  because its playbook is no longer in the configuration, now counts against
  `spec.safety.maxConcurrentReboots` until it ends. No setting changes. Read
  from the code.
- **Playbooks with a Drain step.** Without `params.force`, Drain now waits for
  a pod with no controller whose deletion was already requested, until the pod
  is gone (see Fixed in the changelog). Before, the step ended without waiting
  for it. On a node with such a pod the step now takes as long as the pod
  takes to go. A pod that does not go, for example one with a finalizer that
  nothing removes, fails every Drain of that node at the step's `timeout`,
  with `params.force` too, until the pod or what keeps it is removed; what
  follows is the same as for any Drain that times out. The error names the
  pods left: find the named pod and remove what keeps it. Read from the code.
- **Dry-run and a controller restart.** After a restart with the installation
  switched to dry-run, the controller now waits for the result of an action
  that the node's agent has answered or still holds under an unexpired lease,
  within the step's `timeout`, and records the step with its real result; when
  the action succeeded, the recovery report counts the step as a remediation
  (see Fixed in the changelog). Before, the step was recorded as simulated.
  Steps whose action is withdrawn, and the steps that follow, are simulated as
  before. Read from the code.
- **Per-node pause.** The agent of a node paused by a `GPUNodeConfig` is now
  given only `restore_accelerator_host`: a queued step action that no agent
  holds is withdrawn, and a queued Quick or Extended health check that the agent
  has not received is cancelled (see Fixed and Changed in the changelog).
  Before, the agent was still given what was already queued. An action or check
  an agent holds under an unexpired lease is not stopped. A step whose action
  was withdrawn before any agent took it is evaluated again when the pause is
  lifted, and asks for approval again if it needs approval. A step whose action
  an agent took and did not answer before its lease ended fails at the pause and
  is not asked for approval again; the incident goes to the next playbook, which
  waits for the pause to be lifted, or to `NEEDS_HUMAN`. A Quick or Extended
  health check on a paused node is blocked with the new reason
  `HealthCheckNodePaused` instead of `MaintenanceWindowClosed`; if you match on
  the reason, add the new one. During a rolling upgrade, a controller of the
  earlier release still gives out queued actions by the earlier rule until it is
  replaced. Read from the code.
- **Store retention.** If `spec.workflowStore.retention` is shorter than
  `spec.safety.flapWindow` (24h when not set) or than the longest `cooldown`
  of your playbooks, the longer value now applies, and incidents and events
  are kept that long. `kubeneuronctl status` shows the period that applies and
  what raised it. Read from the code.
- **Remove-first replacement.** A `ReplaceNode` step that removes the node
  first now ends only when the cloud reports the machine as deleted (see Fixed
  in the changelog). Before, it ended when the terminate request was accepted
  (AWS) or when the cloud's delete operation finished (GCP in a node pool with
  the autoscaler, Azure); a GKE node pool of fixed size already waited. On AWS
  the step now waits until the instance is `terminated`; on GCP and Azure it
  then reads until the machine is gone. A step with a short `timeout` can fail
  where it passed before. The installer's cloud pack gives the step `timeout:
  20m`; if your own playbook gives it less, check the value. The timeout does
  not send the delete again, and the removal stays watched until the machine
  is read as deleted or, after an hour, is handed to a person. If the step
  fails this way, check in the cloud whether the machine is gone before you
  act on the node; a next playbook named in your configuration still runs its
  cordon and drain. The hand-over then names `kubeneuronctl resolve <id>
  --cloud-operation-settled --reason "<what you found>"`; use it, not a plain
  `resolve`, which closes the incident and leaves the removal open. Read from
  the code.
- **Configuration files that fail to load.** While the controller cannot load
  its configuration files, it now starts no step other than a `notify.*` step;
  before, it went on under the configuration it had loaded (see Fixed in the
  changelog). A change with a mistake in one file, or a file the controller
  cannot read, therefore holds every new recovery step on every node until the
  files load (running steps go on, notifications are sent). After a change,
  check `kubeneuronctl status`: when two polls in a row have failed, it prints
  a line that begins `the controller has failed to load its configuration
  files since <time>`. A webhook receiver gets the new `kind` value
  `config_not_loaded`; in PagerDuty the alert is closed by a person. Read from
  the code.
- **Hand-over of a remove-first replacement after its incident ended.** When a
  replacement that removes the node first is handed to an operator after its
  incident has ended, or while the incident already waits for an operator for
  another reason, KubeNeuron now sends a notification of its own (see Fixed in
  the changelog). A webhook receiver gets the new `kind` value
  `remove_first_handover`. In PagerDuty it is a new alert at `critical` with
  its own `dedup_key`, apart from the incident's alert, and it is closed by a
  person. Hand-overs made before the upgrade are not told afterwards:
  `kubeneuronctl incidents show <id>` and the audit trail have them. Read from
  the code.
- **Cordon janitor log lines.** After a refusal by the API server (HTTP 403,
  or a conflict or an invalid object that remains after four attempts), the
  WARN lines `recording a held cordon failed, will retry` and
  `recording a cordon kept for an unknown incident failed, will retry` are now
  written once per controller start or change of leader for each node and
  hold, not on every pass, and
  `clearing the cordon bookkeeping of uncordoned nodes failed, will retry` is
  replaced by
  `clearing the cordon bookkeeping of a node a human uncordoned failed, will retry`,
  written once per node (see Changed in the changelog). If you alert on these
  lines, alert on a single line and on the new text.
- **Replacement and interruption clean-up log lines.** After a refusal by the
  API server (HTTP 403, or a conflict or an invalid object that remains after
  four attempts), the WARN lines
  `removing an abandoned successor failed; retrying` and
  `could not release an ended interruption's cordon` are now written once per
  node and incident per controller start or change of leader, not on every
  pass (see Changed in the changelog). If you alert on these lines, alert on a
  single line.
- **Degraded-taint log lines.** After a refusal by the API server (HTTP 403,
  or a conflict or an invalid object that remains after four attempts), the
  WARN lines about the degraded taint that are listed under Changed in the
  changelog are now written once per node per controller start or change of
  leader, and
  `clearing the records of degraded taints removed by hand failed, will retry`
  is replaced by
  `clearing the records of a degraded taint removed by hand failed, will retry`.
  If you alert on these lines, alert on a single line and on the new text.
- **A node without `nvidia-bug-report.sh` no longer stops a ladder at
  `CollectBundle`.** The step is refused, the audit says so, and the ladder
  goes on: `<name>-rma` opens its ticket without a bundle and `<name>-reboot`
  asks for its reboot approval without one. This applies once the controller
  and the node's agent both run this release. Until then the step fails and
  the incident goes to a person as before; with a new agent the failed
  step's detail is the refusal sentence.
- A node pool where a remove-first cloud replacement was left for an operator
  now holds a new remove-first replacement, before its node is cordoned, until
  the outcome is recorded, also for records written before the upgrade that name
  a pool; a replacement that has already cordoned or drained its node is refused
  at its replace step. After the upgrade run `kubeneuronctl status`; for each
  pool it lists as waiting for an operator, check the pool's size, set it back
  if it is short, and run
  `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"`.
- **Two more node labels keep KubeNeuron's Pods away.** The operator, the
  controller and the managed observability Pods no longer run on nodes with
  the label `nvidia.com/gpu=true` or `neuron.amazonaws.com/present=true`. A
  Pod on such a node moves during the upgrade. If every node that takes these
  Pods today has one of the two, the new Pods stay `Pending`, and the
  controller and the metrics store are not running until a node takes them.
  Before you upgrade such a cluster, add a node without these labels, or set
  `spec.controller.allowGPUNodes: true` and, for the operator, install the
  chart with `--set affinity=null` or remove the `affinity` from the install
  manifest's Deployment. A backup CronJob that you applied from the sample is
  your copy and does not change.
- **Incidents that wait for approval under a hold.** An incident whose
  approval request was rejected, or passed its deadline, while its step was
  held stayed in `AWAITING_APPROVAL`. The new controller ends such a request
  on its first pass, also for a rejection recorded before the upgrade: the
  incident goes to `EXPIRED` or `NEEDS_HUMAN`, with the usual notice for that
  state.
- **Roles.** A Kubernetes group named `diagnostics-extended` or
  `disruption-budget-approver` no longer holds the role. After the upgrade,
  bind each role to the group that held it, or to the users and
  ServiceAccounts that need it:

  ```sh
  kubectl create clusterrolebinding <binding-name> --clusterrole=kubeneuron-role-diagnostics-extended --group=<group>
  kubectl create clusterrolebinding <binding-name> --clusterrole=kubeneuron-role-disruption-budget-approver --group=<group>
  ```

  Instead of `--group=<group>`, use `--user=<user>` or
  `--serviceaccount=<namespace>:<name>`. Binding the group you used before
  keeps the same people. Until a binding exists, Extended health checks and
  autonomy approvals with a role are refused for everyone with `403`; the
  refusal names the missing role. If you install ClusterRoles by hand, add the
  two new ones. See
  [Roles for Extended health checks and autonomy approvals](operations.md#roles-for-extended-health-checks-and-autonomy-approvals).
- **Scripts that approve or reject through the API.** A decision that reaches
  the controller just as its approval round ends is now answered 409 and is
  not recorded; before, it was answered 204 and recorded, and no step ran
  because of it. The answer is the one a decision on an ended round already
  got: the header `X-Incident-Terminal-State` for a closed incident,
  `X-Approval-Conflict: request-changed` for a new round, the incident's state
  in the body otherwise. Treat it as not recorded and read the incident again.
- **Reasons for a paused node and an open maintenance window.** Readiness, a
  simulation, a repair, an autonomy plan and the decision a Passive health
  check carries are still `Blocked` for a node that a `GPUNodeConfig` pauses.
  For a node with an open maintenance window the same requests are still
  `Blocked`, except that of autonomy plans only one that names no maintenance
  window is. In both cases the reason is no longer `MaintenanceWindowClosed`.
  A paused node now reports `NodePaused` with the next step `unpause_node`; an
  open window reports `MaintenanceWindowOpen` with the next step
  `wait_for_maintenance_window_to_close`. If a script or an alert matches on
  `MaintenanceWindowClosed` or on `wait_for_maintenance_window` for these two
  cases, add the new values. `MaintenanceWindowClosed` with
  `wait_for_maintenance_window` stays for a request that needs a maintenance
  window when none is open: an Extended health check, and an autonomy plan
  that names windows of which none is active. A Quick or Extended health check
  on a paused node keeps `HealthCheckNodePaused`; in the short time before the
  controller has taken up a new pause it reports `NodePaused` (before:
  `MaintenanceWindowClosed`). No decision changes: only the reason, the next
  step and the explanation. Checked in unit tests; not run on a live cluster.
- **Reason while a published configuration is not loaded.** A request that
  would be `Blocked` with `MaintenanceWindowClosed` or `MaintenanceWindowOpen`
  now reports `ConfigurationNotLoaded` with the next step
  `check_configuration_load` while the configuration that the operator
  published is not the one the controller has loaded. It is still `Blocked`.
  If a script or an alert matches on `MaintenanceWindowClosed`,
  `MaintenanceWindowOpen` or their next steps, add the new values, and have it
  ask again after the load instead of waiting for a window. Checked in unit
  tests; not run on a live cluster.
- **Reasons of a health check for a node that has sent no accelerator
  report.** Before, a Quick or Extended health check for such a node, while
  its agent reported, was `Unknown` with `EvidenceStale` and the next step
  `refresh_evidence` where no other reason came first. Now it reports one
  of these:
  - `NotApplicable` with `NoAccelerators` and no next step, where the agent
    registered no GPUs and the Kubernetes Node shows no accelerator, also
    where the agent no longer reports (before, in that case: `Unknown` with
    `NoHealthyAgent` and `refresh_evidence`);
  - `Unknown` with `EvidenceStale` and the next step `check_agent_gpu_access`,
    where the Node shows NVIDIA GPUs and the agent registered none;
  - `ObservedOnly` with `ProfileMismatch` and `review_runtime_profile`, where
    the agent registered GPUs and no `AcceleratorRuntimeProfile` selects the
    node, or more than one does;
  - `Blocked` with `RuntimeNotReady` and `allow_node_level_actions`, where the
    agent reports, a profile selects the node and node-level actions are not
    allowed; where no GPUs are detected on that node, the first case applies.

  In the other cases the reason and the next step stay, and a node whose agent
  last refused to start is not changed. If a script or an alert matches on
  `EvidenceStale`, `NoHealthyAgent` or `refresh_evidence` for a health check,
  add these values. A script that asked again after `refresh_evidence` should
  not ask again for `NoAccelerators`: there is nothing to check on that node.
  The health check still ends `blocked` and nothing is queued. While
  automation is paused or the installation is in DryRun, a Quick or Extended
  health check reports `HealthCheckPaused` or `HealthCheckDryRun` instead, and
  none of these reasons shows. Checked in unit tests; not run on a live
  cluster.
- **Scripts that match the `403` body.** When a Kubernetes token lacks the
  right on the KubeNeuron object that a request needs, the `403` body is no
  longer `operator authentication failed`: it now names the missing right,
  `get` for a read and `update` for a change. Do not match on the body. Match
  on the status `403` and the header `KubeNeuron-Refusal: object-right`; a
  request refused for missing roles carries `KubeNeuron-Refusal: roles`. A
  controller of an earlier version sets no such header. The `403` for the
  backup download and for an incident's details carries no such header, and
  its body is unchanged. The `401` body is unchanged. Checked in unit tests;
  not run on a live cluster.
- On AKS, let open replacements finish before you upgrade. A replacement
  that an earlier release started has no saved list that pairs each
  machine of the pool with its Azure resource ID, and the new controller
  checks the pool against that list before each write: such a
  replacement can need an operator after
  the upgrade. A restore of a backup taken before the
  upgrade can bring such a record back. Read from the code; no upgrade
  with an open replacement was run.
- **An External store with a Managed collector.** `ObservabilityStoreReady`
  is no longer `True` with reason `External`: it now says whether the store
  accepts what the collector sends, see
  [Whether an External store accepts the metrics](observability.md#whether-an-external-store-accepts-the-metrics).
  After the upgrade, and after a later change of the KubeNeuron's spec that
  replaces the collector's Pod, it is `Unknown` until the operator has reads
  to compare. A script that waits for `True` must allow for `Unknown`, and
  one that matches the reason `External` finds it no longer. The upgrade
  changes the collector's configuration and replaces its Pod once; the
  collector then serves its delivery counters on port 8888 of its Pod. Its
  NetworkPolicy admits only the operator there; where the cluster's network
  plugin does not enforce NetworkPolicy, any Pod that can reach the
  collector's Pod can read them. If a policy of your own limits what the
  operator's Pod may connect to, allow port 8888 of the collector's Pods, or
  the condition stays `Unknown`. If you set
  `--otel-collector-image` on the operator, see
  [Metrics path](install.md#metrics-path-specobservability) for what the
  image must report. A script that matches the line `✓ KubeNeuron is Ready.`
  of install.sh does not find it while the condition is `False`. Read from
  the code, with no policy of that kind tried; an upgrade from v1.0.0-rc.2 with an External store was not run,
  and the collector's memory and CPU use with the new setting were not
  measured.

During and after the upgrade:

- While a controller of v1.0.0-rc.2 still runs, it gives out the actions of
  agent steps by its own rule. When an agent step ran out of time while an
  agent held its action without answering, that controller can give the action
  to an agent again once its lease ends, when an agent asks for work and the
  action has attempts left, also after the incident went on to another step. An
  agent that had not started the action can then run it and its result can be
  stored, and the audit trail has no entry for it. This release
  withdraws such an action and records the withdrawal. The old rule ends when
  the last controller Pod of v1.0.0-rc.2 is replaced. To avoid it, upgrade
  while no incident runs a step through an agent: `kubeneuronctl incidents`
  shows the state of each incident. Read from the code.
- Panel sessions are kept in the controller's memory, as in v1.0.0-rc.2: after
  the controller restarts, sign in again. A browser tab can still hold a
  token from the panel of v1.0.0-rc.1 or v1.0.0-rc.2, in its session storage
  under `kn-token`. When the page of this release loads in that tab, it
  erases the token; if it finds no session, it uses the token once to open
  one. A tab that stays open on the old page keeps the token: after the
  upgrade, reload or close every tab that had the panel open. Read from the
  code.
- Incidents behave differently in two cases, see the
  [changelog](https://github.com/kubeneuron/kubeneuron/blob/main/CHANGELOG.md).
  A playbook with a GPU reset on a node whose runtime profile does not allow
  the reset needs an operator before its first step, without a cordon or a
  drain. An incident with an agent step on a node whose agent exits with code
  78 waits before that step and needs an operator after 15 minutes. Read from
  the code.
- **Playbooks changed while an incident is in progress.** When a controller
  restarts in the middle of an agent step whose action or parameters were
  changed in the configuration since the action was queued, the outcome
  depends on whether an agent had taken the earlier action. When no agent had,
  the earlier action is withdrawn and the step's own action is queued under the
  same ID, under an `Approval` policy after a new approval. When an agent had,
  the step fails with `FAILED: the action ID of this step already holds a
  different action, so this step's action was not sent to the node`, and the
  playbook named in its `spec.onFailure.playbookRef` (`on_failure.escalate_to`
  in a playbook file) runs or the incident goes to a person (see Fixed in the
  changelog). Before, the step was recorded as done with the earlier action's
  result. Change the steps of a playbook when no incident is in the middle of
  it, or expect one of these two outcomes for such an incident. An upgrade does not change your
  playbooks by itself: the installer keeps the GPUPlaybook resources that
  exist. If you replace the playbooks of v1.0.0-rc.1 or v1.0.0-rc.2 with the
  current ones, two steps differ in their parameters: the `collect-bundle`
  step of `kubeneuron-rma` (`rma` in the playbook files) no longer sets
  `diag_level`, and the `reinstall` step of `driver-reinstall` (playbook files
  only) no longer sets `script`. Replace them when no incident is in the
  middle of one of these steps. Read from the code.
- **A failed `Uncordon` step.** The audit entry and the escalation notice of a
  failed `Uncordon` step no longer carry the API server's answer. They carry
  one of two fixed sentences (see Changed in the changelog), and the answer is
  in the controller log. If you match on the old text, or read the cause in
  the notice, change that. If you alert on the repeated log line
  `releasing an abandoned remediation's hold on a node failed, will retry`,
  use the `node_kept` notice or the `uncordon-failed` audit entry instead; the
  line is now written once. A `node_kept` notice is now also sent when the
  node of a closed incident cannot be uncordoned (see Fixed in the changelog).
  The PagerDuty alert of that notice is closed by a person. A `node_kept`
  notice that no notification channel accepted is now sent again and can
  arrive more than once; a cordon or a `kubeneuron.io/degraded` taint that
  v1.0.0-rc.2 marked as kept gets no notice for that mark after the upgrade
  (see Fixed in the changelog). Read from the code.

Under issuer Operator, start a return to v1.0.0-rc.2 by putting the signing
key of each CA back into its CA Secret (described below for the v1.0.0-rc.2
operator). Then restore the store:

To return to rc.2 after the controller has migrated the store (SQLite 0042 or
later, PostgreSQL 0033 or later), stop writes, restore the store backup you
made before the upgrade, and then start the rc.2 controller. The migrations are
committed one by one, so a controller that stopped during the upgrade, for
example because its Pod was removed, can leave the store at a number in
between. The same rule holds then: a store at SQLite 0042 or later, or
PostgreSQL 0033 or later, needs the restore, and a store still at SQLite 0041
or PostgreSQL 0032 does not. With a SQLite store, when the controller stopped
with the message that names the space it needs and the space the volume has,
that message also names the schema the store is at. The controller makes that
check before the first migration of a start, so the store is still at SQLite
0041 unless an earlier start already migrated part of the way. A migration
that fails later for want of space falls under the rule above. The rc.2
controller refuses a store that needs the restore with a log line that names
the store's number (`database
schema version N is newer than this binary's M; upgrade the binary instead of
downgrading the store`). Read from the code of this release and of v1.0.0-rc.2.
Restoring the backup also discards workflow changes made after the backup.
Incidents and audit records written after the backup are not in the restored
store, and neither are incident notices that were waiting for a notification
channel. A node that such an incident still keeps cordoned or tainted with
`kubeneuron.io/degraded` stays so: the controller of v1.0.0-rc.2 keeps the
cordon and the taint of an incident it has no record of, and can send one notice
naming the node. Check each such node, and uncordon it (and remove the taint)
yourself when it can return to service. Read from the code of v1.0.0-rc.2.
The controller of v1.0.0-rc.2 tries on its own to start again the
accelerator-stack components that such an incident stopped; if that keeps
failing, it can send a notice for the node, once per controller process. Read
from the code of v1.0.0-rc.2. An approval request of
such an incident can no longer be decided: the API answers that the incident is
not found, and no step runs. Read from the code of v1.0.0-rc.2.

The rc.2 controller keeps the default retention whatever
`spec.workflowStore.retention` says. The conditions `StoreRetention`,
`NotificationChannelsConfigured` and `SignInActive` stay on the KubeNeuron
resource as this release last set them, because the rc.2 operator does not
update them, so `StoreRetention` can name periods that the rc.2 controller
does not use. Seen in an upgrade rehearsal on a kind cluster; for
`SignInActive` read from the code.

- With Helm and another `serviceAccount.name`, the return makes the Roles,
  ClusterRoles and bindings named after the value again and deletes the
  `kubeneuron-operator-*` ones. Make again, to the old role, a binding you
  moved before the upgrade. Read from the charts.
- The CRDs of v1.0.0-rc.2 drop the rule for class names; renamed classes stay
  valid.
- After the restore, `GET /api/v1/incidents/{id}` of v1.0.0-rc.2 returns each
  audit record of the backup with its parameters as stored. Text from a cloud
  provider, Kubernetes or an agent that this release kept out of that answer
  is then in it again for every reader of the API, a panel session included.
  This text can include cloud resource paths, a node address or a GPU serial.
  Before you return, check who holds an API token or a panel account; if
  someone among them must not see it, take away that access first. Read from
  the code of v1.0.0-rc.2.
- A browser holding a session from this release's panel signs in again. Read
  from the code.
- The agents of this release keep `amdhealth-sent.json` in the directory of
  the spool and `neuron-sent.json` in that of the action journal. The agent of
  v1.0.0-rc.2 does not read them. After a restart it sends a fault of the AMD
  health poll or the AWS Neuron source that is still present again, and a new
  incident opens if the earlier one was resolved. Read from the code.
- The directory `/var/lib/kube-neuron` on the nodes needs no cleanup: the
  agent of v1.0.0-rc.2 reads the event spool, the action journal and the
  kernel-log positions that this release wrote. Read from the code.
- A step that an agent of this release refuses because it has no DCGM client,
  or refuses before it starts, is recorded by the controller of v1.0.0-rc.2 as
  a failed step. Read from the code.

A machine deleted after the backup stays deleted in the cloud, even if the
restored store shows its removal as pending or has no record of it. Before
restoring, let open replacements finish or pause remediation and check the
outcome of any cloud calls already in flight. Compare each affected pool’s
actual size with its planned size before resuming remediation.

After the restore, the rc.2 controller pauses automation by itself when it can
read the record of the store that the controller of this release last used and
the restored store is older than that. When it newly pauses for this reason, it
tries to send one `store_older` notice, and `kubeneuronctl status` says why
automation is paused. Seen in an upgrade rehearsal on a kind cluster with a
PostgreSQL store restored from `pg_dump`. Check the incidents and the nodes
as in [Verify after either restore](operations.md#sqlite-workflow-store-backup-and-restore),
compare the pools as above, and then resume automation with
`kubeneuronctl resume`.

Before you return with the rc.2 install manifest or the rc.2 install.sh,
delete the admission policy and its binding. The rc.2 operator binds the
ClusterRole `<name>-controller`, and with the policy the API server
refuses that binding:

```sh
kubectl delete validatingadmissionpolicybinding/kubeneuron-operator-grants \
  validatingadmissionpolicy/kubeneuron-operator-grants --ignore-not-found
```

On Kubernetes 1.29 there is nothing to delete; skip the command, which
fails there because the API server does not know these kinds. With Helm
there is no step by hand: the two objects belong to the release, and the
upgrade to the rc.2 chart deletes them.

To return to the rc.2 operator, apply the rc.2 install manifest or Helm chart
and wait for the rollout. Then put the signing key of each CA back into its CA
Secret: the rc.2 operator reads the key only from the CA Secret, and this
release's operator, while it runs, removes it from there again. Do this if the
Secrets `<CA Secret>-signing-key` exist, under either issuer. The commands are
for the default installation; for another one, use its namespace and CA Secret
names as described at the top of this page:

```sh
kubectl -n kube-neuron rollout status deployment/kubeneuron-operator
for ca in kubeneuron-controller-server-ca kubeneuron-agent-client-ca; do
  kubectl -n kube-neuron get secret "$ca-signing-key" -o go-template='{"data":{"ca.key":"{{index .data "ca.key"}}"}}' |
    kubectl -n kube-neuron patch secret "$ca" --type=merge --patch-file=/dev/stdin
done
```

Until this step, under issuer Operator the rc.2 operator reports
`TLSMaterialValid=False` with reason `CARotationRequired` and stops before it
updates the controller and the agents; Pods that already run can keep running.
Under issuer
External it only sends Warning events `TLSCARotationRequired` and
`TLSMaterialExpiring`, which say that the authority material is unreadable,
and the installation stays Ready. After the step
the CA Secrets hold the keys again, as in rc.2, so the kubelet of a node
running a Pod that refers to a CA Secret can read its key again. The next
upgrade moves the keys out again. The Secrets `<CA Secret>-signing-key` remain
until you delete them or the KubeNeuron resource.

Under issuer Operator, the rc.2 operator then carries on by itself, with no
further step: once it has read the keys and its pass succeeds,
`TLSMaterialValid` goes away, and the controller and the agents restart where
their Pod templates changed. With a SQLite store the KubeNeuron resource is then
Ready again. Once it is, this prints `True`:

```sh
kubectl get kubeneuron <name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'
```

With a PostgreSQL store it prints `False`, also after the restore: under the
rc.2 operator only one of the two controller Pods is ready, as before the
upgrade, and the KubeNeuron resource reports `Ready=False` with reason
`RuntimeUnavailable`. After the restore, check instead that one controller
Pod is 1/1 Ready, the other is 0/1, and `kubeneuronctl status` answers.
Seen in an upgrade rehearsal on a kind cluster with a PostgreSQL store.

When the rc.2 operator runs, it makes the ClusterRole and ClusterRoleBinding
`<name>-controller` again. Applying the rc.2 install manifest deletes nothing
that is not in it, so the ClusterRoles of this release stay, and the bindings
`<name>-controller-<role>` keep giving the controller their access. If they
stay, the controller keeps that access too, also for a feature that you turn off
on rc.2. With the install manifest or
install.sh, delete those ClusterRoles once
`kubectl get clusterrolebinding <name>-controller` finds the binding of each
installation again:

```sh
kubectl delete clusterrole kubeneuron-controller-base kubeneuron-controller-checkpoint \
  kubeneuron-controller-dra kubeneuron-controller-context-batch \
  kubeneuron-controller-context-kueue kubeneuron-controller-context-ray --ignore-not-found
```

With Helm, the rollback deletes the six ClusterRoles at once. The bindings
`<name>-controller-<role>` remain, and so do the Role and RoleBinding
`<name>-controller` in the installation namespace. Without their roles the
bindings give nothing; the next upgrade uses them again.

With Helm, from the rollback until the rc.2 operator makes the binding
`<name>-controller` again, the controller has no cluster-wide access unless
another binding gives it: it cannot list Nodes or review the tokens of agents.
Under issuer Operator the
rc.2 operator makes the binding only after the key step above, so run that
step right after the rollback. In our checks in November 2026 on a kind
cluster, the controller logged no error in that time and the Ready condition
did not show it. In an upgrade rehearsal on a kind cluster with a PostgreSQL
store, three incidents were open during that time, in DryRun mode and with
no replacement in flight. They stayed as they were: the controller logged
warnings that it could not read Nodes and kept each incident open. Before
the rollback, let open replacements finish or pause remediation.

For the Service port, returning to rc.2 needs no extra step: the rc.2
operator sends the Service back to the http port.

**Maintenance windows with `matchExpressions`.** The API rejects a
maintenance window whose `nodeSelector` has a nonempty `matchExpressions`
list. A window stored with one already stopped the configuration of its
installation. Before you upgrade, replace the expressions with `matchLabels`
or delete the window. One that stays is, on Kubernetes 1.30 or newer, refused
at a change of its spec that keeps the expressions; on Kubernetes 1.29 every
write to it is refused, including the operator's status updates, until the
expressions are removed, so its own status no longer changes. It can still be
corrected in one change or deleted. The `KubeNeuron` reports
`ConfigurationValid=False` with a message that names the window; with several
such objects it names one at a time. This lists the windows to correct (it
needs `jq`):

```sh
kubectl get gpumaintenancewindows -o json | jq -r '.items[] | select(.spec.nodeSelector.matchExpressions | length > 0) | .metadata.name'
```

Two messages you may see during this upgrade, from a rehearsal on a kind
cluster: with install.sh, the v1.0.0-rc.2 operator logged `ReconcileFailed`
warnings while it could not list Services, and they stopped when the new
operator took over; with the chart, `kubectl apply` of the CRDs printed a
warning about a missing `last-applied-configuration` annotation for each CRD
and then configured it. Both installations reached Ready.

On GKE, a fixed-size pool in one zone where v1.0.0-rc.2 replaced a node by
adding the new one first can have a node count on record with GKE that is one
higher than the pool. The first remove-first replacement in such a pool after
the upgrade is then refused before the step its incident has reached, normally
the cordon; the reason names both
numbers and prints two commands, one that keeps the pool's size and one that
goes back to the count on record, and the next attempt can go on after you ran
the one you chose. An add-first replacement that v1.0.0-rc.2 planned and that
ends after the upgrade has no count in its plan: when at its end the pool is
back at its earlier size and the count on record is higher or could not be read,
you can get a `pool_size_not_recorded` notice that says the
count before the replacement is not known. See
[The node count GKE has on record](cloud-gcp.md#the-node-count-gke-has-on-record).
Read from the code and checked in unit tests with a simulated GKE; not run on
GKE.

### Checkpoint requests and notices written before the upgrade

v1.0.0-rc.1 and v1.0.0-rc.2 never removed a checkpoint request from a Pod
and wrote no installation mark. After the upgrade the controller clears a
request or notice without a mark through its incident, when the workflow
store still knows that incident. One whose incident the store no longer
knows stays: the request, also after its deadline has passed (the shipped
examples ignore it from then); a notice that was not withdrawn stays standing,
without an end, and a withdrawn one stays withdrawn. A notice from
before the upgrade gets its mark only when its next round is written. This
lists the Pods that carry a request or a notice, with the incident each
names. A notice line ends with the time of the notice and, when the Pod has
one, the time of a withdrawal. The notice is withdrawn when the withdrawal is
not before the time of the notice; an earlier withdrawal belongs to an
earlier round, and the notice stands:

```sh
kubectl get pods -A -o jsonpath='{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-incident)]}{.metadata.namespace} {.metadata.name} request {.metadata.annotations.kubeneuron\.io/checkpoint-incident}{"\n"}{end}{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident)]}{.metadata.namespace} {.metadata.name} notice {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident} {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-at} {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-withdrawn-at}{"\n"}{end}'
```

The command below removes both the request and the notice from a Pod, and a
Pod can carry a request of one incident and a notice of another. Before you
run it, read the Pod's request and notice as they are then and check every
incident they name with every KubeNeuron installation in the cluster:
`kubeneuronctl incidents show <incident>`. Run it only if none of the
installations has any of these incidents. If you cannot identify a record or
cannot make every check, leave both:

```sh
kubectl annotate pod -n <namespace> <pod> kubeneuron.io/checkpoint-requested-at- kubeneuron.io/checkpoint-deadline-at- kubeneuron.io/checkpoint-incident- kubeneuron.io/checkpoint-reason- kubeneuron.io/checkpoint-next-action- kubeneuron.io/checkpoint-installation- kubeneuron.io/checkpoint-step- kubeneuron.io/checkpoint-advisory- kubeneuron.io/checkpoint-advisory-at- kubeneuron.io/checkpoint-advisory-incident- kubeneuron.io/checkpoint-advisory-round- kubeneuron.io/checkpoint-advisory-reason- kubeneuron.io/checkpoint-advisory-next-action- kubeneuron.io/checkpoint-advisory-installation- kubeneuron.io/checkpoint-advisory-withdrawn-at-
```

A request that v1.0.0-rc.1 or v1.0.0-rc.2 wrote also names no step; this
version writes the step that asked into the request key
`kubeneuron.io/checkpoint-step`. When the upgrade happens while a step waits
for such a request, the request, its deadline and an answer already given
stay, and the controller adds the key. When a step meets such a request
later, it takes the request as an earlier step's if its request time is
before the start of the current step in the incident's audit trail, and then
makes a new request. Both times come from a controller's clock; when they
come from two controllers whose clocks differ, the comparison can be wrong by
that difference. After a downgrade, v1.0.0-rc.1 and v1.0.0-rc.2 neither read
nor remove `kubeneuron.io/checkpoint-step`, so it can stay beside a request
they write; this version ignores a value that names another incident than the
request beside it. From this version on, a workload that stays alive and
answered only the first request of an incident is waited for until the
deadline of each new request and counted `expired`; see "When a later step
asks again" in `docs/operations.md`.

Read from the code and checked in unit tests; not run as an upgrade from
v1.0.0-rc.2.

## Upgrading from v1.0.0-rc.1

With managed observability and no dcgm-exporter namespace in the KubeNeuron
resource, the v1.0.0-rc.1 operator also lists Services at the cluster scope.
It can report the same permissions error if it reconciles after the new
manifest narrows its permissions. Read from its code.

The controller becomes Ready after it normalizes stored timestamps. Startup time depends on the size of the store and how many timestamps need rewriting. If normalization does not finish, the controller logs a warning and starts anyway; it repeats the normalization on its next start.

Back up the workflow store before upgrading. The upgrade migrates the store
from SQLite 0037, PostgreSQL 0028 to SQLite 0048, PostgreSQL 0039, and
v1.0.0-rc.1 refuses the migrated store.

The first migration (SQLite 0038, PostgreSQL 0029) stores when a signal last
joined each incident; existing rows take their last update time.

The node inventory migration adds
`deleted_at` to existing records (SQLite 0039, PostgreSQL 0030). Existing rows
start with a null timestamp. After its node cache has synced, the controller
can mark a missing agent registration on a successful inventory sweep. Its
record remains available at `GET /api/v1/nodes/{node}`.

The following migration (SQLite 0040, PostgreSQL 0031) indexes open remove-first
records for recovery after a restart. The controller continues existing GKE plans.

The next migration (SQLite 0041, PostgreSQL 0032) records which notification
channels accepted the approval request of the current round. A round that is
awaiting approval at the upgrade has no record yet, so each configured channel
receives its approval request once more after the upgrade.

To return to rc.1, follow [From v1.0.0-rc.2 to v1.0.0-rc.1](#from-v100-rc2-to-v100-rc1),
including its steps for a return from this release.

The step about the `kubectl.kubernetes.io/last-applied-configuration`
annotation under [Upgrading from v1.0.0-rc.2](#upgrading-from-v100-rc2)
applies to an upgrade from v1.0.0-rc.1 too.

### Download the rc.1 CLI

If you need the matching CLI before upgrading, choose the v1.0.0-rc.1 archive
for your machine ([Linux x86-64](https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/kubeneuronctl-v1.0.0-rc.1-linux-amd64.tar.gz), [Linux ARM64](https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/kubeneuronctl-v1.0.0-rc.1-linux-arm64.tar.gz), [macOS Intel](https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/kubeneuronctl-v1.0.0-rc.1-darwin-amd64.tar.gz), [macOS Apple silicon](https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/kubeneuronctl-v1.0.0-rc.1-darwin-arm64.tar.gz)). Verify the archive against the
[rc.1 checksum file](https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/checksums-v1.0.0-rc.1.txt)
before extracting it. The [Quickstart](quickstart.md#install-in-dryrun-mode)
shows how to check the archive and put the executable on your PATH.

## Before any upgrade

Before upgrading the operator, check that an eligible node has room for
one more Pod. The rolling update starts the new operator Pod while the old
one is still running. With default observability, budget for six Pods across
untainted, non-GPU nodes plus one agent Pod per eligible node. See the
[installation requirements](install.md#nodes-without-gpus-for-the-operator-and-the-controller).

After v1.0.0-rc.1, installations that omit `spec.safety.impactPreview.enabled` compute and store an advisory preview at each approval round and include its summary in configured approval notifications. Set it to `false` to retain the previous behavior. An existing explicit `false` remains effective. The default budget is 15 seconds. Workload-context resolvers and mandatory previews remain opt-in. For a round already awaiting approval, the controller computes a preview on explicit recompute or at the next park for approval; this default change preserves a timely approval already recorded for the same round and step.

After v1.0.0-rc.1, the agent reads NVIDIA GPUs through the NVIDIA container runtime by default (`spec.agent.deviceAccess: NvidiaRuntime`). The upgrade rolls every agent DaemonSet of an installation without node-level actions once, node by node, to add two environment variables and one argument; no host path is added. On nodes with the NVIDIA runtime as default, the agents then report each GPU's model and UUID and the driver version (see [Data and privacy](data-and-privacy.md)). Set `deviceAccess: None` before upgrading to keep the previous behaviour: the agent reads no NVIDIA devices unless node-level actions and host tooling are enabled.

From v1.0.0-rc.3, a playbook step param whose name starts with `kubeneuron.` is refused; that prefix is reserved for the controller's audit records (see [playbook authoring](playbook-authoring.md)). Rename such params before upgrading. Until then the configuration is refused: the installation reports `ConfigurationValid=False` naming the playbook, the step and the param, and the operator leaves the earlier controller running on its earlier playbooks. A controller that reads playbook files itself does not start. Read from the code.

If a policy's circuit breaker tripped on rc.1, upgrading preserves the trip for that policy revision. Look for `circuit-breaker-tripped` in the policy's operational audit. Review the pool's health before setting a new `spec.automatic.enabledAt` to resume automatic authorisation for new incidents. An incident already in `AWAITING_APPROVAL` still needs an operator decision.

1. Back up the workflow store. For [SQLite](operations.md#sqlite-workflow-store-backup-and-restore),
   verify the snapshot opens. For PostgreSQL, take a custom-format dump and run
   step 1 of [Restore a PostgreSQL backup](operations.md#restore-a-postgresql-backup)
   to verify the database and archive. Schema migrations are **forward-only**: an
   older controller refuses a database touched by a newer one, so the only
   rollback path for the store is a restore.
2. Note the running versions: `kubectl -n kube-neuron get deployment
   kubeneuron-operator -o jsonpath='{.spec.template.spec.containers[0].image}'`
   and the `spec.controller.image` / `spec.agent.image` on your root object.
3. Check the Ready condition of each installation with `kubectl get kubeneurons -o yaml`.
   Resolve a degraded installation before upgrading. For a v1.0.0-rc.1 or
   v1.0.0-rc.2 PostgreSQL pair, use the standby check in
   [Upgrading from v1.0.0-rc.2](#upgrading-from-v100-rc2). A healthy v1.0.0-rc.1
   pair looks the same: `Ready=False` with reason `RuntimeUnavailable`, one
   controller Pod 1/1 Ready and the standby 0/1. Seen in an upgrade rehearsal
   on a kind cluster.

## Upgrade order

Always: **CRDs → operator → controller/agent images.**

Upgrading from v1.0.0-rc.1: run both upgrade steps without a pause; install.sh does
both in one call. Between step 1 and step 2 a v1.0.0-rc.1 controller Pod does
not run if it starts with a configuration whose replacement block has
`successor_zone`, which the configuration made by step 1 for the default cloud
pack has: once no controller Pod runs, the API, the panel and webhooks refuse
requests, and no recovery runs. A v1.0.0-rc.1 agent Pod that starts with the
flag `--nvidia-runtime-devices`, which the operator of this release sets unless
node-level actions are enabled or `deviceAccess` is `None`, stops at start-up as
well, on one node per DaemonSet at a time; the other agents can lose readiness
while no controller acknowledges their reports. While the controller is down,
the Ready condition does not name the cause; `kubectl logs --previous` of the
controller Pod does once its container has failed before. Step 2 replaces both
with the new version. Seen in upgrade
rehearsals on a kind cluster, with a SQLite store and with a PostgreSQL store, by the
install manifest with a pause between the steps. If v1.0.0-rc.1 was installed with
the Helm chart, a controller Pod that starts between `helm upgrade` and step 2
does not run either, under the same condition: an agent Pod that starts with
that flag stops as well, the Ready condition does not name the cause while
`kubectl logs --previous` of the controller Pod does once its container has
failed before, and step 2 replaces both. Seen
in an upgrade rehearsal on a kind cluster with a PostgreSQL store.

1. **CRDs and operator** (from the release's install manifest):

   ```sh
   kubectl apply -f kubeneuron-install-vX.Y.Z.yaml
   kubectl -n kube-neuron rollout status deployment/kubeneuron-operator --timeout=5m
   ```

   On Kubernetes 1.30 or later, also apply the admission policy of the same
   release. It is not in the install manifest; it is a file of its own
   among the release's files:

   ```sh
   kubectl apply -f kubeneuron-operator-grants-policy-vX.Y.Z.yaml
   ```

   If the rollout does not finish and the operator Pod is Pending, see
   [Nodes without GPUs for the operator and the controller](install.md#nodes-without-gpus-for-the-operator-and-the-controller).

   CRD schema additions are backward-compatible within `v1alpha1`; the
   operator tolerates older stored objects. CEL rules added by a release
   apply to *new* writes only — existing stored objects are not re-validated
   until modified.

2. **Controller and agent images.** This example selects the target release
   by tag. To pin the images by digest, substitute the complete controller
   and agent references from that release's `images.txt`.

   ```sh
   kubectl patch kubeneuron <name> --type=merge -p '{
     "spec": {
       "controller": {"image": "ghcr.io/kubeneuron/kubeneuron/controller:vX.Y.Z"},
       "agent":      {"image": "ghcr.io/kubeneuron/kubeneuron/agent:vX.Y.Z"}
     }
   }'
   ```

   On SQLite installs the controller Deployment uses `Recreate` with a
   single replica: expect a short public-API/webhook outage while the new
   Pod starts (Alertmanager retries deliveries). PostgreSQL HA installs run
   two replicas, but the controller Deployment also uses Recreate: expect an
   API/webhook outage while the new Pods start and one of them takes the
   lease. With the rc.3 controller, both Pods can become Ready when they reach
   PostgreSQL. Read from the rc.3 controller code. Each agent DaemonSet rolls node by node; each agent
   turns Ready only after a fresh durable registration acknowledgment from
   the new controller.

3. **Verify the upgrade.** Put the target release's `kubeneuronctl` first on
   your `PATH`. If you use the [Quickstart port-forward](quickstart.md#install-in-dryrun-mode),
   start it again in the second terminal when the old controller Pod is
   replaced and the connection closes. In the terminal with your API token,
   run `kubeneuronctl status`. Check that the first line reads
   `controller: <version>` with the target release before continuing.

   On a kind cluster with SQLite, during an upgrade from v1.0.0-rc.1 to
   v1.0.0-rc.2, the rc.2 installer printed `KubeNeuron is Ready` while the
   rc.1 controller still answered. The rc.1 CLI did not print a controller
   version even after rc.2 was running. The rc.3 installer waits for Ready
   at the current installation generation and for the operator and controller
   Deployments to finish rolling out. Read from the rc.3 installer code.

   If you roll back to a release that does not report its version,
   the expected first line from this release's `kubeneuronctl` is
   `controller: version not reported (this controller is from a release that does not report it)`.

   Check the root's Ready condition. When the **running** controller is
   v1.0.0-rc.1 or v1.0.0-rc.2 and the store is PostgreSQL, a healthy root
   can report `Ready=False` with reason `RuntimeUnavailable`. Only the leader
   becomes Ready, so a generic wait for root Ready times out. Confirm that
   both controller Pods are Running, one is 1/1 Ready, and authenticated
   `kubeneuronctl status` answers through this installation's controller
   Service. Seen on a kind cluster with v1.0.0-rc.1 and v1.0.0-rc.2 and an
   external PostgreSQL database. With rc.3, check for root `Ready=True`.

   Also check that controller `/metrics` is serving, the agent DaemonSets
   are fully available, and a synthetic signal walks to an incident
   (see [Open a first dry-run incident](quickstart.md#open-a-first-dry-run-incident)). With node-level actions disabled, check the kernel-log source in `kubeneuronctl health` after rollout. See [Kernel log from the node's journal](install.md#kernel-log-from-the-nodes-journal) for the unprivileged agent's read-only mount and fault coverage.

## Version skew

Before it registers, the agent asks the controller which registration
protocol it serves, and registers only with a protocol of its own
(`kubeneuron-agent-registration/v2`, or `/v1` with an older controller). An
agent and a controller that have no protocol in common do not register: the
agent stays not Ready instead of reporting to a controller that would read it
wrongly. v1.0.0-rc.2 and this release have the same protocols: during the
upgrade, an agent of v1.0.0-rc.2 registers with the new controller and
carries out its actions, with the limits in the changelog's "Read before
upgrading". Mixed versions with v1.0.0-rc.1 were not checked. Upgrade the
controller first, then the agents, as described above; do not run mixed
versions longer than a rolling upgrade needs.

The second run of a Quick health check (see
[GPU persistence mode and DCGM's software test](operations.md#gpu-persistence-mode-and-dcgms-software-test))
needs a controller and an agent of this release: with an earlier version of
either, the diagnostic runs once, as before. If you roll the controller back
to an earlier version while such a health check is still queued and the earlier
controller then finds its result, its record ends as `completed` or `failed`
without `diag_reading` and `diag_runs`, so a
`completed` record does not show whether a second run was made. Checked in
tests of this release's code; for v1.0.0-rc.2, read from the code.

## Rolling back

### From v1.0.0-rc.2 to v1.0.0-rc.1

Let active multi-zone add-first replacements finish, or pause remediation and
check the outcome of any cloud calls already in flight, then follow these
steps in order. For PostgreSQL, complete step 1 of
[Restore a PostgreSQL backup](operations.md#restore-a-postgresql-backup) with
the pre-upgrade archive while the current operator and controllers are still
running. Continue only after the database and archive checks succeed.

1. If you return from this release, not from rc.2, first delete the
   admission policy and its binding, as on the way back to rc.2.
   Apply the rc.1 install manifest and wait for the rc.1 operator rollout
   to complete. This also restores the rc.1 CRDs.

   ```sh
   kubectl apply -f https://github.com/kubeneuron/kubeneuron/releases/download/v1.0.0-rc.1/kubeneuron-install-v1.0.0-rc.1.yaml
   kubectl -n kube-neuron rollout status deployment/kubeneuron-operator
   ```

2. Set `spec.controller.image` and `spec.agent.image` on each root object to
   their rc.1 digests. The rc.1 controller refuses to start until the backup
   is restored because the schema of the store is newer than the rc.1
   binary knows.
3. If you return from this release, not from rc.2, put the signing key of
   each CA back into its CA Secret, as on the way back to rc.2. Do this if
   the Secrets `<CA Secret>-signing-key` exist. The commands are for the
   default installation:

   ```sh
   for ca in kubeneuron-controller-server-ca kubeneuron-agent-client-ca; do
     kubectl -n kube-neuron get secret "$ca-signing-key" -o go-template='{"data":{"ca.key":"{{index .data "ca.key"}}"}}' |
       kubectl -n kube-neuron patch secret "$ca" --type=merge --patch-file=/dev/stdin
   done
   ```

   Until this step, under issuer Operator, the rc.1 operator reports
   `TLSMaterialValid=False` with reason `CARotationRequired` and changes
   nothing in the installation: the controller and agents of this release
   keep running, and the images of step 2 are not applied. After the step
   the rc.1 operator applies them and makes the ClusterRoleBinding
   `<name>-controller` again, and the rc.1 controller refuses the store as
   step 2 says. Seen in an upgrade rehearsal on a kind cluster with a
   PostgreSQL store.

   If you skip this step, the rc.1 operator does not bring the controller
   back after step 5: it stays at zero replicas, no controller Pod becomes
   Ready in step 6, and the agents of this release stop being Ready. Doing
   this step then brings up the rc.1 controller and agents. Seen in an
   upgrade rehearsal on a kind cluster with a PostgreSQL store.
4. If you return from this release, its ClusterRoles and the bindings
   `<name>-controller-<role>` remain after step 1. Seen in an upgrade
   rehearsal on a kind cluster. The bindings keep giving the controller the
   access of those roles. Once `kubectl get clusterrolebinding <name>-controller`
   finds the binding of each installation again, delete the ClusterRoles:

   ```sh
   kubectl delete clusterrole kubeneuron-controller-base kubeneuron-controller-checkpoint \
     kubeneuron-controller-dra kubeneuron-controller-context-batch \
     kubeneuron-controller-context-kueue kubeneuron-controller-context-ray --ignore-not-found
   ```

   The bindings then remain without their roles and give the controller
   nothing. Seen in an upgrade rehearsal on a kind cluster. They are deleted
   with the KubeNeuron object.

5. For SQLite, download the v1.0.0-rc.1 restore helper before stopping
   either Deployment, as described in [Restore a SQLite backup](operations.md#restore-a-sqlite-backup).
   For PostgreSQL, continue with step 2 of [Restore a PostgreSQL backup](operations.md#restore-a-postgresql-backup)
   using the archive verified at the start of this rollback.
   Scale the operator to zero, then scale each controller to zero and wait
   for its pods to terminate. Restore the pre-upgrade backup for each
   workflow store. Restoring discards incidents and audit entries written
   since the backup was taken. Signals that the controller accepted after the
   backup are not in the restored store, and their senders do not send them
   again. A machine deleted after the backup stays deleted in the cloud, even
   if the restored store shows its removal as pending or has no record of it.
   After the rollback, check the nodes and pools that had incidents since the
   backup, and compare each affected pool’s actual size with its planned size
   before resuming remediation.
6. Restart the rc.1 operator. Verify that the rc.1 agent Pods and a
   controller Pod become Ready and that `kubeneuronctl status` answers. With
   a PostgreSQL store only one of the two rc.1 controller Pods becomes Ready:
   the other stays 0/1, and the KubeNeuron resource reports `Ready=False`
   with reason `RuntimeUnavailable`, as before the upgrade from rc.1. Seen in
   an upgrade rehearsal on a kind cluster.

The rc.1 CRD drops `spec.agent.deviceAccess` from the KubeNeuron object.
If you set it to `None`, reapply that setting when you upgrade again.
Otherwise rc.2 uses its default, `NvidiaRuntime`. Both CRDs accept an
explicit `spec.safety.impactPreview.enabled: false`.

The rc.1 GPURemediationPolicy CRD also drops `spec.replacement.successorZone`.
If a policy used `AnyPoolZone`, reapply it after upgrading again. Otherwise
rc.2 uses `SameZone` for that policy.

After the rollback, two Roles added by rc.2 remain with their RoleBindings:
`<name>-runtime-reader` grants read access to one ConfigMap, and
`<name>-agent-auth-reader` grants list and watch on ServiceAccounts and
DaemonSets in the installation namespace. Both are deleted with the KubeNeuron
object. The rc.1 operator removes the controller's read access to persistent
volume claims and persistent volumes from its ClusterRole.

After a return from this release, its Role `<name>-controller` and the
RoleBinding of that name remain as well, and so do objects of its install
manifest: the ClusterRoles `kubeneuron-operator-dcgm-exporter` and
`kubeneuron-operator-namespace`, and the RoleBinding
`kubeneuron-operator-namespace` in `kube-neuron`, which binds the operator to
the ClusterRole of that name. Seen in an upgrade rehearsal on a kind cluster.
The KubeNeuron object owns the Role and RoleBinding `<name>-controller`, so
they are deleted with it; the objects of the manifest are not. The
manifest's Roles and RoleBindings `kubeneuron-operator-node-events` in
`default` and `kubeneuron-operator-autoscaler-status` in `kube-system` remain
too, because `kubectl apply` does not delete objects. If this release was
installed with `install.sh`, its RoleBindings `kubeneuron-operator-namespace`
in the other installation namespaces and `kubeneuron-operator-dcgm-exporter`
in the dcgm-exporter namespaces remain as well; they carry the labels
`app.kubernetes.io/name=kube-neuron` and
`app.kubernetes.io/component=operator`. Read from the code. Remove them per
namespace as the RoleBinding in `kube-neuron` below. To remove these objects
of the manifest:

```sh
kubectl delete clusterrole kubeneuron-operator-dcgm-exporter kubeneuron-operator-namespace --ignore-not-found
kubectl -n kube-neuron delete rolebinding kubeneuron-operator-namespace --ignore-not-found
kubectl -n default delete role,rolebinding kubeneuron-operator-node-events --ignore-not-found
kubectl -n kube-system delete role,rolebinding kubeneuron-operator-autoscaler-status --ignore-not-found
```

After a return from this release, the conditions `StoreRetention`,
`NotificationChannelsConfigured` and `SignInActive` stay on the KubeNeuron
resource as this release last set them, because the rc.1 operator does not
update them. Seen in an upgrade rehearsal on a kind cluster; for
`SignInActive` read from the code. The condition
`LegacyControllerRole` may stay as well. Seen in an upgrade rehearsal on a
kind cluster. The rc.1 controller keeps its default retention whatever
`StoreRetention` says.

When you upgrade again after this rollback, to rc.2 or to this release, the
controller can pause automation because the restored store is older than the one
it last used; check with `kubeneuronctl status` whether automation is paused,
and if it is, check the incidents and run `kubeneuronctl resume`.

Rolling back only the controller and agent images fails. The rc.2 operator
passes `--nvidia-runtime-devices` to the agent, except when
`spec.agent.deviceAccess` is `None` or node-level actions are enabled. The
rc.1 agent exits on startup because it does not recognize that flag. Where
the flag is passed, no agent runs, and no fault is detected through the
agents, until the rollback is completed in the order above.

The upgrade from rc.1, the refusal by rc.1, the rollback in this order and a
second upgrade were rehearsed on kind for both stores. The return from this
release to rc.1 in this order was rehearsed on kind with a PostgreSQL store.
A second upgrade to this release, after a return without step 4, was
rehearsed on kind with a PostgreSQL store. They were not rehearsed on a cloud
cluster.

### Other release pairs

- **Images only** (no schema migration in between): patch the root object
  back to the previous digests. The store is untouched.
- **After a schema migration**: the older controller will refuse the newer
  database (`database schema version N is newer than this binary's M;
  upgrade the binary instead of downgrading the store`). Scale the controller
  to zero, restore the pre-upgrade snapshot onto the state PVC, then roll the images back. Incidents and audit rows written after the
  backup are lost — that is the RPO of your backup schedule.
- **Operator/CRDs**: re-apply the previous release's install manifest.
  Kubernetes does not remove already-stored fields; older operators ignore
  spec fields they do not know, and compilation stays fail-closed.

## Certificate material during upgrades

Upgrades do not rotate TLS Secrets. If an upgrade window coincides with a
planned rotation, finish the rotation first — `hack/tls-rotate.sh` phases
record exact root generations and will refuse to continue across an
unexpected generation change.

## Bare-metal alpha recovery

After upgrading, existing bare-metal installations switch to observation until
both node-level permissions are enabled. To resume node-level actions, set the Helm
value `operator.allowNodeLevelActions=true` and set `spec.safety.nodeLevelActions: true`
in each installation that requires them. With node-level actions the agent
reads NVIDIA GPUs only through `spec.agent.hostTooling`: set it too. Without
it the agents report no NVIDIA GPUs, and once a node advertises an
accelerator resource, `GPUVisibility` is `False` with reason
`HostToolingNotConfigured` (see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset)).
With operator permission disabled, a request in the CR produces an
`OperatorPermissionRequired` warning and affected playbooks run only their
observation fallback.

A missing installation opt-in
appears as `InstallationOptInRequired`. In file-based mode, the controller
rejects a node-level playbook at startup when `safety.node_level_actions` is
disabled. Enable the setting or remove those playbooks before restarting.
