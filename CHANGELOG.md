# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
with a pre-1.0 caveat: minor versions may contain breaking changes while the
API is `v1alpha1`.

## [Unreleased]

### Added

- With leader election, a failed write of the node pause set to the store was reported only in the controller log. From the second failed try in a row, while the configuration files themselves load, `kubeneuronctl status` now shows it, `GET /api/v1/runtime-config` returns `pause_set_not_written_since`, and the leader sends a `config_not_loaded` notice once per failure. Steps are not held for it. Checked in unit tests; it has not run on a cluster.

- The operator logs `reconcile passes keep ending in a write conflict`, with the installation's name and the text of the last conflict error from Kubernetes, when 20 reconcile passes in a row for one installation end in a write conflict. It logs the line once for such a run of passes, at Info level, and sets no Event and no condition. The count is kept in memory: a restarted operator counts from the start. Before, the operator retried without a log line. Checked in unit tests; it has not run on a cluster.

- A `node_kept` notice when the API server refuses KubeNeuron's removal of the taint `kubeneuron.io/degraded` from a node: it is sent with no incident after three refused passes in a row, once per controller start or change of leader, and again in the same run after a removal went through and three more passes were refused. Before, only the controller log said so. Checked in unit tests; it has not run on a cluster.

### Changed

- On a node where the agent finds no `nvidia-bug-report.sh`, the `CollectBundle` step is now refused before anything runs, the audit shows the refusal, and the ladder goes on to its next step: the ticket in `<name>-rma`, the reboot, still with its approval, in `<name>-reboot`. Before, the step failed and the incident went to a person before the ticket was opened. A script that is found and fails still fails the step. The step is in the `<name>-rma` and `<name>-reboot` ladders of the `bare-metal-alpha` policy pack and in the sample playbooks `rma`, `reboot` and `fell-off-bus` under `configs/playbooks`; the cloud policy pack has none. Checked in unit tests; it has not run on a node.
- The controller now stores an incident notice in the workflow store until a notification channel accepts it: the notices that an incident was opened, that an action was taken, that it needs a human, that it expired and that it was resolved or superseded, the note of a playbook `notify` step, a provider hold, a recovery hold and the withdrawal of an unconfirmed round. The leader sends a stored notice again at growing pauses, also after a controller restart or a change of leader, until one channel accepts it; with several channels, a channel that did not accept it does not get it again once another has. The notices of one incident are sent oldest first. A notice can be sent more than once, can arrive long after the event with the incident state of the time it was written, and can still be lost, in the cases `docs/operations.md` names. A stored notice that no channel accepted is dropped once it is older than the events retention period, which is set by default, or when retention deletes its incident. Before, an incident notice was not stored: when the tries of the delivery queue failed, or the controller stopped before them, it was not sent again. Other notices are not stored, among them all `node_kept` notices and some `needs_human` notices; `docs/operations.md` lists them. Approval requests and kept-successor notices keep their own resend. The upgrade adds one empty table to the workflow store. Checked in controller tests with stand-in channels on SQLite and in store tests on SQLite and PostgreSQL; it has not run on a cluster.
- `deploy/install.sh`, with the cloud policy pack: on a cluster where no node names AWS, Azure or Google Cloud in its provider ID, the note after the install now says that KubeNeuron has a cloud provider only for these three and, when the installation has none set, that it detects faults and opens incidents and that an incident whose recovery replaces or restarts the node waits with the reason `provider-not-configured`. Before, the note named docs/cloud-aws.md, docs/cloud-azure.md and docs/cloud-gcp.md; a cluster whose nodes name more than one provider, or whose nodes the installer could not read, still gets that line.
- By default the operator, the controller, the managed observability Pods and the backup CronJob sample now also stay off nodes with the label `nvidia.com/gpu=true` or `neuron.amazonaws.com/present=true`. The labels are taken from NVIDIA's and AWS's documentation; they were not checked on a node. A node without them is treated as before. `deploy/install.sh` and the chart's notes name the six labels. See docs/upgrade.md before you upgrade a cluster where every node that takes these Pods has one of the two.

### Fixed

- The result of a replacement step that removes the node first said `terminated the instance behind <node>` also when the instance had gone before KubeNeuron's delete, on Google Cloud and Azure, and KubeNeuron had deleted nothing. The result now says `the instance behind <node> is already gone and KubeNeuron did not delete it`. Read from the code and checked in unit tests; it has not run on a cluster.
- Without leader election, a failed write of the node pause set to the store was reported as `failed to load its configuration files`, although the files had been read. The audit row, the `kubeneuronctl status` line and the `config_not_loaded` notice now say that the write to the store failed. `GET /api/v1/runtime-config` returns the new field `reload_failure` in this case. Checked in unit tests; it has not run on a cluster.
- On AWS, the result of a replacement step that removes the node first said `terminated the instance behind <node>` also when EC2 answered that the instance was already shutting down or terminated before KubeNeuron's call. The result now says so. Taken from the EC2 documentation and checked in unit tests with a stand-in for EC2; it has not run on AWS.
- A `config_not_loaded` notice that no channel accepted was not sent again while the same failure lasted. The leader now sends it again, at growing pauses, until one channel accepts it or the failure ends. A channel that did not accept it does not get it once another channel has. Checked in unit tests; it has not run on a cluster.
- A `successor_kept` notice could be queued a second time while the first send was still being tried, so a channel could get it twice: the first resend came after about 1 minute, which can be less than the time one send is tried. The first resend now comes after about 2 minutes. A channel can still get the notice more than once in the cases `docs/operations.md` names. Read from the code and checked in unit tests; it has not run on a cluster.
- `kubeneuronctl nodes`, `pools`, `readiness` and `runtime-contracts coverage` printed the column header with no rows when there was nothing to list. Each now prints one line that says so, for example `No nodes.`. Checked in unit tests against empty answers; it has not run on a cluster.
- `kubeneuronctl` commands that read one object from the controller took an answer that was `null` or lacked that object as data: they printed zero values, for example `acknowledged:  (resource version 0)`, a bare `null` or `{}`, or a line such as `No accelerator health read yet.`, and exited with success. An empty answer ended the command with a bare `EOF`. `status` differed for the inventory summary: on `null` or `{}` it printed its lines and then failed with `invalid inventory summary`, and on an empty answer it printed `GPU inventory unknown: controller summary unavailable` and exited with success. On an empty version answer `status` ended with a bare `EOF`; it now prints `version not reported`, as it did for `null`. These commands now refuse such an answer with the error `<METHOD> <path>: the answer holds no <object>` and print nothing else. We know of no case where a KubeNeuron controller answers these commands that way; a proxy or another server at the controller's address can. List commands and commands that read no answer body are unchanged. Checked in unit tests against a stand-in server; it has not run on a cluster.
- `kubeneuronctl` named a request with its query string in an error, and the query can carry the actor's name and the values of other flags, such as a tenant name, a cluster name or a resource id, for example `DELETE /api/v1/pause?actor=<name>: 409 Conflict: …` from `resume`. This held for an error answer that `kubeneuronctl` does not explain, for the `cause:` line when the controller cannot be reached or its certificate is refused, and for a connection closed without an answer or another transport error that `kubeneuronctl` does not explain. In such a transport error the URL also showed the user name given in `--server`; the password was shown as `***`. These errors now name the path or the URL without its query string and without that user name; the request is sent as before. Read from the code and checked in unit tests against a stand-in server; it has not run on a cluster.
- `kubeneuronctl` list commands ended with a raw decoder error, for example `json: cannot unmarshal object into Go value of type []*types.Incident`, when the answer had another shape than the command reads, such as `{}` for `incidents`, `nodes` and `status` or `[]` for `pools`, `health`, `runtime-contracts coverage` and the paged lists. All of them but `health` ended with a bare `EOF` when the answer was empty. They now end with the error `<METHOD> <path>: the answer holds no <object>`, for example `GET /api/v1/incidents: the answer holds no list of incidents`. A `null` entry in a list ended `incidents` and `status` with a Go panic, gave a row of zero values, or with `--json` an entry of zero values, in `nodes`, `pools`, `health`, `readiness` and `runtime-contracts coverage`, and made `incidents --kept-machines` say that the controller does not support it; such an entry is now skipped. On a `null` answer `pools --json` printed `{"pools": null}`; it now prints `{"pools": []}`. `audit-events` and `runtime-qualifications list` print the answer as it came and are unchanged; they still end with `EOF` on an empty answer. We know of no case where a KubeNeuron controller answers these commands that way; a proxy or another server at the controller's address can. Checked in unit tests against a stand-in server; it has not run on a cluster.
- The output of an uncordon step on a node that other remediations still keep cordoned said `released this incident's hold on <node>` also when the incident held no cordon on that node. It now says `this incident holds no cordon on <node> now`, and as before how many other remediations still hold the node and that it stays cordoned. The controller's log line for this case changed the same way. The step succeeds as before. Checked in unit tests; it has not run on a cluster.
- When an operator closed an incident while its cloud replacement was still open, and KubeNeuron then ended that replacement by itself, the closed incident kept its hold on the node's repair step. Every later repair step on that node, including a device step such as a GPU reset, then waited with `waiting for the repair step held by incident <id>`. A controller restart did not end the wait, and `kubeneuronctl resolve <id> --cloud-operation-settled` was refused because the operation had already ended; the wait ended when the controller found no Node of that name, or one with another UID, or when retention deleted the closed incident. Now the hold on the repair step is released when the replacement ends, as it is when the replacement ends before the incident is closed. A hold left by an earlier version is released on the new controller's first pass after the upgrade. While the replacement is left for an operator, the hold is kept as before. Read from the code and checked in controller tests on SQLite and store tests on SQLite and PostgreSQL; it has not run on a cluster.
- The result of a replacement step that adds the new node first said `removed the instance behind <node>` also when KubeNeuron sent no delete because the cloud's group or node pool no longer listed the old machine. The result now says what the group or node pool showed and that KubeNeuron did not delete the machine. On Google Cloud, when Compute Engine refuses the delete and the instance group no longer lists the instance, the result says that. After a delete call whose outcome the cloud did not confirm, the result still says `removed` when the group or node pool has the planned members right after the call. Checked in unit tests with stand-ins for the three clouds; it has not run on a cloud.
- On AWS and Azure, the result of a replacement step that adds the new node first said `removed the instance behind <node>` when the cloud refused KubeNeuron's delete and the group or node pool then showed the replacement done. The result now says that the cloud refused the delete and what the group or node pool showed. On AWS this covers an access-denied answer; on Azure, a refusal at the start of the delete operation. When KubeNeuron had recorded a delete of the machine before the refused call, the result stays `removed`. Checked in unit tests with stand-ins for the two clouds; it has not run on a cloud.
- A remove-first cloud replacement that was left for an operator did not stop a new remove-first replacement in the same node pool. On a GKE node pool of fixed size in one zone, a repair that started while the pool was still one node short took the size it read then as the pool's size: it removed one instance and set the pool back to that smaller size. Now a remove-first `ReplaceNode` step in a node pool where such a replacement is left for an operator fails at once with `node pool <pool> waits for an operator after incident <id> (operation <op>): …; this repair is refused until then`, on AWS, Azure and GCP, until an operator records the outcome with `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"`. A plain `kubeneuronctl resolve <id>` does not end the refusal, and an add-first replacement is not refused. `kubeneuronctl status` lists each such pool. On AWS the pool name is the managed node group, read from the node's `eks.amazonaws.com/nodegroup` label. A node without that label, such as a node of a self-managed Auto Scaling group, gives a record with no pool name, and such a record refuses nothing: a replacement left for an operator on that node does not stop a later replacement in its Auto Scaling group. A closed incident with a record that holds a pool is kept, with its audit trail and the record of its node, past the incidents retention period until the outcome is recorded. The upgrade marks the records that exist and name a pool, so their pools refuse a remove-first replacement from the first start of the new controller. Read from the code and checked in controller, store and CLI tests on SQLite and PostgreSQL; it has not run on a cluster.
- A controller pass that had read an incident before an operator recorded the outcome of its cloud replacement with `kubeneuronctl resolve <id> --cloud-operation-settled` could write its own, older result over the operator's record. The resolved incident then showed an outcome such as `replaced` or `released` in place of `settled-by-operator`, or it was left for an operator again: it counted as holding an unsettled cloud operation, the settlement command had to be run a second time, and a new notice could be stored to send. In the same way, a remove-first plan could be opened again on the resolved incident: it counted as an unsettled cloud operation again and held its node pool against other remove-first replacements. Now such a late write is refused and the pass reads the incident again on its next run; the operator's record stays. Read from the code and checked in controller tests on SQLite; it has not run on a cluster.
- AWS Trainium and Inferentia: KubeNeuron read the list of failing components only at `neuron<N>/stats/hardware/health_status/unhealthy_components`. AWS documents that Neuron driver 2.31 and later keep this list at `neuron<N>/health_status/unhealthy_components`, so on such a driver KubeNeuron got no component signal. It now reads the list at `neuron<N>/health_status/` and the ECC counters at `neuron<N>/health_status/ecc_counters/` first, and at the paths under `neuron<N>/stats/hardware/` only when a file is not there. Taken from AWS documentation and checked in unit tests on synthetic trees; not checked on a node. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code.
- An incident could lose the record of its cloud instance. When KubeNeuron matched the node to its cloud instance after the incident had opened, a state change built from a copy of the incident read before that match wrote the cloud instance back to empty; examples are an operator's resolve, the controller closing the incident because its node was gone, and the opening of an approval round. The incident's record in the API then had no `cloud_identity`, while its audit trail had a `cloud-instance-matched` entry; if the incident went on to a replace or restart step, or to a cordon, drain or eviction before one, that step was held after its approval and did not start, and the audit trail got a `provider-recovery-unavailable` entry that starts with `KubeNeuron could not match this node to a cloud instance, so it cannot be replaced`. Now every state change and every approval round keeps the stored cloud instance. An incident that lost the record before the upgrade is matched again only while it waits in EVALUATING before its first step or approval round; any other such incident is not changed. Read from the code and checked in controller tests on SQLite for three of these paths (a manual resolve, the close of an incident whose node is gone, and an approval park), for the held step and for the new match; it has not run on a cluster.

## [v1.0.0-rc.3] - 2026-12-21

### Read before upgrading

- **Before upgrading:** Back up the workflow store: this release migrates it (SQLite 0042 to 0044, PostgreSQL 0033 to 0035), and a return to v1.0.0-rc.2 needs that backup restored, because its controller refuses a store with a newer schema.

- If your SQLite backup uses a Kubernetes token with only `get` on the KubeNeuron object, its next download after the upgrade will return `403`. Grant `get` on `kubeneurons/backup` in the `kubeneuron.io` API group through a ClusterRole and ClusterRoleBinding. To grant access to one installation, set `resourceNames` to its name. The repository backup CronJob uses the operator API token and needs no change.

- If you applied `config/cloud-policies` yourself, without install.sh, the upgrade
  adds nothing to it. This release adds one policy there,
  `kubeneuron-cloud-ecc-dbe-history`: copy it from `config/cloud-policies/policies.yaml`
  of this release into your own set. Applying the whole directory again would also
  overwrite the changes you made to the other policies. Without this policy an
  `ecc-dbe-history` incident is still only observed, with no action. Seen in an
  upgrade rehearsal on a kind cluster, on an installation that install.sh had left
  without this policy.

- Upgrading from v1.0.0-rc.1: run both upgrade steps without a pause; install.sh does
  both in one call. Between step 1 and step 2 the v1.0.0-rc.1 controller does not run
  if any policy has a replacement block, which the default cloud pack has: the API,
  the panel and webhooks refuse requests, and no recovery runs. The v1.0.0-rc.1
  agents stop as well, first on one node per DaemonSet, then on all nodes. While the
  controller is down, the Ready condition does not name the cause; `kubectl logs
  --previous` of the controller Pod does. Step 2 replaces both with the new version.
  Seen in upgrade rehearsals on a kind cluster, with a SQLite store and with a
  PostgreSQL store, by the install manifest with a pause between the steps.

- This release has three store migrations, up to SQLite 0044 and PostgreSQL
  0035. The first (SQLite 0042, PostgreSQL 0033) adds the indexes by which
  the hourly retention pass finds the records it deletes. The controller builds them before it
  starts serving, so the first start after the upgrade takes longer on a
  large store. The second adds one column and rewrites no rows. The third
  adds one column and rewrites only the incidents that keep a replacement
  machine for an operator. See
  [Upgrading from v1.0.0-rc.2](docs/upgrade.md#upgrading-from-v100-rc2).

- With a SQLite store, make sure the controller's volume has enough free space
  before you upgrade. While the controller builds the indexes the store grows,
  and the volume needs free space of about half the size of the store. See
  [Upgrading from v1.0.0-rc.2](docs/upgrade.md#upgrading-from-v100-rc2).

- If you parse the `message` of notifications: after `step <name> failed` an
  escalation no longer carries the error of the step, a step that succeeded
  sends `step <name> done` without its output, followed by `Details:
  kubeneuronctl incidents show <id> --details` when the step had output, and a
  hold of an add-first replacement no longer carries the error of the cloud.
  In the webhook payload, `incident.successor.reason` of a replacement handed
  to an operator no longer carries the error of the cloud either. Read the
  error and the output with `kubeneuronctl incidents show <id> --details`,
  which needs the operator API token or a Kubernetes token with `get` on
  `kubeneurons/diagnostics` (see Fixed).

- The panel, `GET /api/v1/incidents/{id}` and `kubeneuronctl incidents show`
  no longer show text from a cloud provider, Kubernetes or an agent in an
  incident's audit trail. In this release that text is read with the operator
  API token or a Kubernetes token with `get` on `kubeneurons/diagnostics`; a
  panel session cannot read it (see Fixed).

- New notice kind `successor_kept`: a replacement machine that KubeNeuron
  kept for an incident that has ended or gone on to another attempt. The
  webhook payload carries the `incident` object, as other incident notices
  do; PagerDuty receives a `warning` event with its own `dedup_key`
  `successor-kept/<incident>/<operation>`, sent as `sha256:` and its SHA-256
  digest when it is longer than 255 characters (see Fixed), which is not
  resolved automatically. If you route webhook notices by `kind`, add a route
  for it.

- After the upgrade the controller sends the `token` key of the
  `spec.notifications.webhook` Secret to the webhook URL. Before you upgrade,
  check that the value there is the one this receiver expects, and remove the
  key if you do not want a token sent.

- An uninstall with this release's `install.sh` keeps the Secrets that
  `install.sh` from v1.0.0-rc.2 or earlier created: `<name>-operator-api-token`,
  `<name>-webhook-token` and, with the panel, `<name>-panel-users`, which
  holds the panel accounts and their password hashes. The script names each
  Secret it kept. To remove one, run `kubectl -n <namespace> delete secret <name>`.
  See [Remove an installation and keep its data](docs/uninstall.md#remove-an-installation-and-keep-its-data).

- The operator manages KubeNeuron installations only in the namespaces of its new flag `--installation-namespaces`, each with the RoleBinding `kubeneuron-operator-namespace`. The install manifest and install.sh give it `kube-neuron`, the Helm chart its release namespace (value `installationNamespaces`). In any other namespace the operator changes nothing: the installation's controller and agents keep running as they are, and its Ready condition is False with reason `NamespaceNotPermitted` and the command that adds the namespace. install.sh adds the namespace of every KubeNeuron resource in the cluster by itself. With Helm or the install manifest, add them before you upgrade: see [Upgrading from v1.0.0-rc.2](docs/upgrade.md#upgrading-from-v100-rc2).

- A Managed collector finds dcgm-exporter only in the namespaces of the operator's new flag `--dcgm-exporter-namespaces` (Helm value `dcgmExporterNamespaces`, by default `gpu-operator`), each with the RoleBinding `kubeneuron-operator-dcgm-exporter`. Before, it looked in the whole cluster. install.sh adds each namespace where it finds a dcgm-exporter Service and makes the binding there. The Helm chart makes the binding in each namespace of the value that exists. The install manifest has none: create it yourself, as `docs/install.md` shows.

- The operator no longer makes a ClusterRole for each installation. It binds the controller of each installation to the ClusterRole `kubeneuron-controller-base` and to one more for each feature that needs more access; the install manifest and the Helm chart bring these roles. The ClusterRole and ClusterRoleBinding `<name>-controller` of the earlier operator remain and still give the controller its earlier access; the condition `LegacyControllerRole` says so and names the command that deletes them. install.sh deletes them when you run it for that installation (`--name <name> --namespace <namespace>`); it does not delete those of other installations. With Helm or the install manifest, delete them once that condition is True, and before you return to v1.0.0-rc.2 or v1.0.0-rc.1 read the step for these roles: see [Upgrading from v1.0.0-rc.2](docs/upgrade.md#upgrading-from-v100-rc2) and [From v1.0.0-rc.2 to v1.0.0-rc.1](docs/upgrade.md#from-v100-rc2-to-v100-rc1).

- On a cluster where every node has the label `nvidia.com/gpu.present=true`, `cloud.google.com/gke-accelerator`, `eks.amazonaws.com/instance-gpu-count` or `karpenter.azure.com/sku-gpu-manufacturer`, the operator stays `Pending` after this upgrade unless, before you upgrade, you run install.sh with the new flag `--allow-gpu-nodes`, or install the chart with `--set affinity=null` (or remove the `affinity` from the install manifest's Deployment) and set `spec.controller.allowGPUNodes: true`. The same holds where the operator now runs on a node with one of these labels and the nodes without them have taints it does not tolerate. A re-run of install.sh without `--allow-gpu-nodes` keeps GPU nodes allowed only where the KubeNeuron resource it updates has `spec.controller.allowGPUNodes: true`. Otherwise, on a cluster where every node has a GPU, install.sh stops before applying anything, also on a re-run, and says to add a node without a GPU or to run it again with `--allow-gpu-nodes`; on a cluster with a node without a GPU it applies the operator, which the installations of the cluster share, with its `affinity`. See [Nodes without GPUs for the operator and the controller](docs/install.md#nodes-without-gpus-for-the-operator-and-the-controller).

- Two kinds of node are no longer `Unknown` in readiness and in candidate previews. A node with no GPUs detected is `NotApplicable` with reason `NoAccelerators`, whether or not its agent still reports; one whose agent no longer reports, such as a node from which the agent was removed, was `Unknown` with reason `NoHealthyAgent`. A GPU node whose agent registered GPUs but has never sent an accelerator report, and that no runtime profile selects or more than one does, is `ObservedOnly` with reason `ProfileMismatch`. The fleet readiness filters `state=Unknown` and `stale=true` no longer return these nodes; `state=NotApplicable` and `state=ObservedOnly` do. `kubeneuron_decision_evaluations_total` counts them with `state="NotApplicable"` and `state="ObservedOnly"` for the adapters `readiness` and `preview`, not with `state="Unknown"`, and `kubeneuron_decision_stale_evidence_total` no longer counts them. If you alert on these counts or filter on `Unknown`, expect them to drop after the upgrade. `kubeneuronctl readiness` names the nodes with no GPUs detected on one line under its table, not in it; `kubeneuronctl readiness --json` prints every node, up to 10000. A node with a GPU label whose agent registered no GPUs is `Unknown` with reason `EvidenceStale`.

- `kubeneuronctl candidates list`, `health-check list`, `simulate list` and `autonomy list` now print every item, up to 10000, not the first 100; `next_cursor` is present only when the list was cut at 10000.

- Until the agent of a node is upgraded, the controller of this release handles that node's agent as in v1.0.0-rc.2 in two cases: a GPU reset that the earlier agent refused without a refusal code is handed to an operator as one whose outcome is unknown, and a `RunDiag` step on a node without a DCGM client is counted as a failed repair and the incident moves on to the next playbook. A reboot that the earlier agent refused is also handed to an operator as one whose outcome is unknown; v1.0.0-rc.2 went on to the next playbook. Do not start Quick or Extended health checks, and keep `RunDiag` out of your playbooks, until every agent is upgraded. A reboot that ran is counted as done with an agent of either release once the node comes back with a new boot ID. Checked in a Linux container with the v1.0.0-rc.2 agent built from source; it has not run on a live cluster. The `RunDiag` step on a node without a DCGM client also ran on a kind cluster with the published v1.0.0-rc.2 agent. By the code of both releases, a reset refused because the GPU is still in use is reported as such with either agent; the container run did not exercise it.

  To check that every agent is upgraded, see that each agent DaemonSet has rolled out, with UP-TO-DATE equal to DESIRED:

  ```sh
  kubectl -n <namespace> get daemonsets -l kubeneuron.io/agent=true
  ```

- API responses now use snake_case for every field. The runtime profile in readiness responses and the profiles and policies in candidate responses used Go field names (`DriverVersion` is now `driver_version`); recovery-mode settings used camelCase (`nodeCooldown` is now `node_cooldown`). Scripts that read these keys need the new names, which [Candidate configurations and policy impact](docs/reference-api.md#candidate-configurations-and-policy-impact) lists. Use the `kubeneuronctl` of the same release as the controller: with a candidate from this release's controller, `kubeneuronctl candidates upload`, `show` and `revoke` of an earlier release show the renamed fields whose names have more than one word, such as `DriverVersion` and `AllowedActions`, empty or zero, while the `normalized` text they print keeps their values. Candidates uploaded before the upgrade keep their stored `normalized` text and `normalized_digest`; uploading the same file again gives a new digest. Alertmanager and vmalert webhook input is unchanged.

- `GpuDoubleBitEccAggregate` now opens the class `ecc-dbe-history`, on which KubeNeuron takes no action (see Fixed). The upgrade leaves the `ecc-dbe` incidents that this alert opened before it as they are, with any cordon they placed, and the alert's repeats no longer reach them. To find those still open, run `kubeneuronctl incidents --class ecc-dbe --state OPEN,OBSERVING,EVALUATING,AWAITING_APPROVAL,EXECUTING,VERIFYING,NEEDS_HUMAN`; for each incident in the list, `kubeneuronctl incidents show <id>` prints `opened by: alert GpuDoubleBitEccAggregate` if this alert opened it. Before you close one, check that its GPU has reported no double-bit error since: no XID 48 in the kernel log of its node and no `GpuDoubleBitEccVolatile` alert for it. When the last incident that holds a node's cordon is closed, KubeNeuron uncordons the node. To close the incident, run `kubeneuronctl resolve <id>`.

- On the first check after the upgrade, KubeNeuron sends a notification for each incident that already waits for its cloud provider, for example on a node outside an EKS managed node group, unless the wait ends by itself, such as one for an update of the node pool, or the incident is simulated (`DryRun`). With PagerDuty, the reasons that need a person page at `critical`. Where such an incident waits for approval of the step, its approval round is withdrawn, unless the provider could not be read. See [Incidents that wait for the cloud provider](docs/operations.md#incidents-that-wait-for-the-cloud-provider).

- With node-level actions and `spec.agent.hostTooling` set, an agent that finds no `nvidia-smi` on a node whose PCI bus lists no NVIDIA GPU now starts without GPUs instead of exiting with status 78 (see Changed). If you alert on restarts of agent Pods, the agents on such nodes no longer trigger that alert for this reason. Where the bus lists an NVIDIA GPU, an agent without `nvidia-smi` still exits with status 78.

### Hardware evidence

On pre-release builds of v1.0.0-rc.3, the cloud runs covered the following scenarios on clusters with NVIDIA T4 nodes. On Amazon EKS, Azure Kubernetes Service (AKS) and Google Kubernetes Engine (GKE): the upgrade from v1.0.0-rc.2 with install.sh, an uninstall and a fresh install. On Amazon EKS, on a fixed-size node group of T4 nodes: add-first and remove-first replacement under an Automatic policy, each resolved without a person. On AKS, on a fixed-size pool of T4 nodes: add-first replacement under an Approval policy, where cordon, drain and replace each waited for an approval given with `kubeneuronctl` and recorded in the audit trail, and remove-first replacement under an Automatic policy, resolved without a person. On GKE: remove-first replacement of a T4 node in a node pool under the cluster autoscaler, and add-first replacement on CPU nodes that advertised a GPU resource, each resolved without a person; add-first on a GKE T4 node was not run. Each replacement ran once and started from a synthetic GPU fault signal on a healthy node, and KubeNeuron did not check device health on a new node. A Quick health check through a DCGM client installed on the node: on Amazon EKS the test found GPU persistence mode on, readiness showed no persistence-mode hint, and the Quick health check completed with the outcome that the DCGM tests that ran passed. On AKS and on GKE the test found persistence mode off: readiness showed the hint, and the Quick health check was recorded as failed, with the outcome that DCGM's software test failed because DCGM reported persistence mode disabled for a GPU on the node. The test then turned persistence mode on by hand with `nvidia-smi` on its own node: the hint went away, and a Quick health check completed with the outcome that the DCGM tests that ran passed; the test then turned the mode off again. On AKS and on GKE a Quick health check has completed only with persistence mode turned on by hand. A Quick health check with persistence mode off was not run on Amazon EKS. A Quick health check on a GPU with a real fault has not run. Moving `spec.agent.nodeSelector` off the T4 node and back: on Amazon EKS, on AKS and on GKE the readiness explanation named the selector, no `agent-down` incident was opened for the node, and the agent returned to the node. On GKE the test cleared host tooling when it selected the CPU pool and restored it when it reselected the T4 node. The cloud runs used the images of those builds, built before the release commit. The table and the paragraphs below describe the runs made for v1.0.0-rc.2 and earlier builds.

In the guides, the marks "Run once" and "Seen once" that name an Amazon EKS, AKS or GKE cluster with one NVIDIA T4 describe runs on pre-release builds. Remove-first on an autoscaled GKE pool was run once, on a pre-release build of v1.0.0-rc.3.

Extended health checks and the `RunDiag` step with DCGM have not run on a live cluster. On AKS the agent listed GPU reset as a capability. A GPU reset has not run on a live cluster.

### Security

- The panel no longer runs text from an incident ID as script. An ID carries the incident's node and class, and the manual incident route (`POST /api/v1/incidents`, `kubeneuronctl remediate`) took any node and class and a simulation any class. The panel put IDs into its buttons and rows in a way that let such an ID run as script in the browser of a person who clicked it. The script could act with that person's access to the panel and, if they signed in with a token, could read that token. Opening such an incident took the same right as approving a step. The panel now passes IDs to its actions as data. The manual route refuses a `node` that cannot be the name of a Kubernetes node (it is not a DNS-1123 subdomain), the manual and simulation routes refuse a class that does not follow the rule for class names (see Changed), and an alert whose node label cannot be the name of a Kubernetes node is dropped also when the operator API is off. The class of a `GPUSignalMapping`, which takes Kubernetes rights on a cluster-scoped resource to write, is now restricted too (see Changed); the panel no longer runs any ID as script. Commands printed in notifications and hand-overs now quote the ID. Incidents stored with such IDs can still be shown and resolved in the panel and with `kubeneuronctl`. Upgrade the controller. If people signed in to the panel with the static token while others could open incidents, change that token. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. Checked in unit tests, the panel's part with its script run in Node.js, and in headless Chrome against a stub of the controller's API: each panel action that carries an ID, clicked for IDs that hold such text, sent its request for that ID and ran none of the text. It has not run on a live cluster.

- A panel user who was already signed in with a password could retain access after their password changed or their account was removed, until sign-out, controller restart or session expiry up to 12 hours after sign-in. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Once the kubelet updates the mounted users Secret, the controller ends an affected password session on its next request. Replace an exposed password using the [panel password instructions](docs/install.md#change-a-panel-password). Checked in unit tests and by running the documented command in a kind cluster. The change has not been tested on a cloud cluster.

- The controller now refuses a password sign-in request that a page of another site sent, and, when the panel is served over HTTPS, keeps the session and the state of a single sign-on under way in cookies with the `__Host-` name prefix, which browsers accept only from the panel's own host; a request that carries two session cookies is treated as a request without a session. Before, a page of another site whose author had a panel account of their own could sign the browser of a person who opened it in to the panel under the author's account; a page on another subdomain of the panel's domain could do the same by adding a session cookie or, where single sign-on is set up, the state cookie of a sign-on the author had started. A panel page that was already open kept showing the person's own name; after a reload, the panel showed the author's name. Approvals that the person then made were recorded under the author's account. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code; the single sign-on case and what the panel shows are read from the code. The controller takes a request as HTTPS when it serves TLS itself or when the request's `X-Forwarded-Proto` header says `https`; behind a proxy that ends TLS without setting that header, the cookies keep their earlier names, and the panel should be served on a host that has no sibling subdomains whose pages someone else controls. With the controller serving HTTPS itself, a headless browser refused the prefixed cookies that a page on another subdomain tried to set, and the controller ignored the cookie without the prefix that the page set; the rest was checked in unit tests. It has not run on a live cluster.

- In v1.0.0-rc.1 and v1.0.0-rc.2 a failed cloud recovery re-check before a drain could write the provider's text into the incident audit. Unit tests reproduced this on both tags and confirmed that a failed direct replacement step returned the provider's text on both. For these checks, failed direct replace or recycle calls, and successor handovers, the incident now gives KubeNeuron's reason. When an AKS machine has been replaced but its pool tag could not be cleared, the audit and handover notification say so. Look in the controller log for the full provider message. It can include an AWS role ARN, a Google Cloud service account email or an Azure subscription ID. Restrict access to the operator API and backups to people who may see those identifiers. Older records retain their text until the incident is deleted under `spec.workflowStore.retention.incidents`, and existing backups follow your backup retention policy. The fix was checked in unit tests with simulated providers. For the check before a remove-first replacement on GKE, see Fixed. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code.

- In v1.0.0-rc.1 and v1.0.0-rc.2, an alert alone, genuine or sent by anyone who has the webhook token, could lead an Automatic policy to replace a node without confirmation by the agent. An Automatic policy no longer replaces a node for an incident that only metric alerts reported: the replacement waits for approval, and the incident says what to check. When the agent or the node's health profile reports the same class on that node, the approval request is withdrawn and the policy re-evaluates the step. If you relied on a replacement from an alert alone, for example where the agent does not report that class, approve those steps or expect them to wait.

- In v1.0.0-rc.1 and v1.0.0-rc.2, `spec.automatic.qualifiedProfiles` held only ladders that replace the node, although the documentation said that Automatic mode acts only on the listed profiles. An Automatic policy whose ladder restarts the node through the cloud API (`platform.recycle_node`) and does not escalate to a replacement could run that ladder on a node whose profile the list does not name, or that no AcceleratorRuntimeProfile selects, with a cloud provider that can recycle. None of the providers shipped with KubeNeuron can: on AWS such a ladder is held or skipped before its cordon, and on GKE and AKS the operator rejects a playbook with `RecycleNode`, so this could not happen with them. Now such a ladder waits for approval on that node, at its first step that needs authorisation, and the incident states the reason, as a replacement does; the cordon of a cloud interruption is not held by the list. After the upgrade, list the profile in `spec.automatic.qualifiedProfiles` if you have qualified it, or approve those steps. The supplied ladders are not affected: `cloud-recycle` escalates to `cloud-replace`, which the list already held. Checked in unit tests with a test provider that can recycle, on this release's code and on that of v1.0.0-rc.1 and v1.0.0-rc.2; it has not run on a live cluster.

- vmalert no longer refers to the controller's public TLS Secret, which also
  holds the private key of that certificate. The kubelet of a node may read
  the whole of any Secret that a Pod on that node refers to, so the kubelet
  credentials of the node that runs vmalert, which can be any node, could
  read that key. With that key and a position in the network, someone can
  pose as the controller's public endpoint and receive what clients send to
  it, such as operator API tokens. The operator now copies the certificates
  in the Secret's `ca.crt`, and only those, into the ConfigMap
  `<name>-metrics-rules-ca`, and vmalert verifies the controller with that
  copy. This concerns installations with the managed metrics store with
  `spec.notifications.webhookToken` set, and `spec.tls.publicServerSecretRef`
  naming a Secret that has a `ca.crt`, since v1.0.0-rc.1. Upgrading needs no
  step; vmalert restarts once. The upgrade does not change the key: if you
  have reason to think a node's kubelet credentials were taken, replace the
  certificate.

- The operator keeps the signing key of each CA it issues in a Secret of its
  own, `<CA Secret>-signing-key`, which no KubeNeuron Pod refers to. Before,
  the key was in the CA Secret, which agent and controller Pods refer to, and
  the kubelet of a node may read the whole of any Secret that a Pod on that
  node refers to. Someone who had the kubelet credentials of a node that runs
  an agent, and a position in the network between the agents and the
  controller's Service, could present a certificate that the agents accept as
  the controller's, receive the agents' reports and their access tokens, and
  with the tokens report to the real controller as the agents of other nodes,
  for example a fault that is not there; KubeNeuron would act on such a report
  as its policies say, up to replacing the node under an Automatic policy.
  With `spec.safety.nodeLevelActions` enabled, that party could also make an
  agent run the actions the agent has. This concerns installations whose CAs
  the operator issued (`spec.tls.issuer: Operator`, which install.sh sets),
  since v1.0.0-rc.1. On its first reconcile after the upgrade, the operator
  moves each key that matches its CA certificate out of the CA Secrets that it
  issued and this installation owns, under issuer Operator and under issuer
  External alike. Under issuer External, a key that does not match the
  certificate stays in the CA Secret, and so does any key while a Secret named
  `<CA Secret>-signing-key` exists that the operator does not take as the
  installation's: the condition `SigningKeyNotMoved` and a Warning Event of
  the same name say why and what to do, and `Ready` does not change. Under
  issuer Operator, where neither the CA Secret nor `<CA Secret>-signing-key`
  holds a key that matches the certificate, or where a Secret of that name
  exists that the operator does not take as the installation's, the TLS step
  fails, so the reconcile does not complete: the key stays where it is,
  `Ready` is `False`, and a Warning Event `ReconcileFailed` says why, with a
  Warning Event `TLSCARotationRequired` beside it where no key matches. Where
  the CA Secret's certificate key is itself `ca.key`, nothing is moved:
  v1.0.0-rc.2 kept only the signing key there, and the operator reports the CA
  certificate as unreadable, under issuer External with Warning Events only.
  See
  [TLS material and its renewal](docs/operations.md#tls-material-and-its-renewal).
  Read from the code. The upgrade moves the keys but does not change them: if
  you have reason to think a node's kubelet credentials were taken, issue new
  CAs as
  [Issuing new CAs](docs/operations.md#issuing-new-cas) describes. To return
  to v1.0.0-rc.2 or v1.0.0-rc.1, put the keys back once the earlier operator
  runs, as [Upgrading from v1.0.0-rc.2](docs/upgrade.md#upgrading-from-v100-rc2)
  and [From v1.0.0-rc.2 to v1.0.0-rc.1](docs/upgrade.md#from-v100-rc2-to-v100-rc1)
  show.

- The operator's permissions and its cache no longer cover the whole
  cluster, a known limitation of v1.0.0-rc.1 and v1.0.0-rc.2. In those
  releases its ClusterRole allowed it, in every namespace, to create, get, list, update
  and watch Secrets and to change the objects KubeNeuron makes; to get,
  list, watch and patch every Node and Pod and evict Pods; and to create,
  get, list, update and watch ClusterRoles and ClusterRoleBindings. Its
  cache held every object of these kinds, and the operator's ServiceAccount
  token gave all of this access. Now it holds its rights on the objects of
  an installation only in the namespaces where it manages installations,
  caches only the objects it made, and no longer holds the access it gives
  an installation's controller. In the whole cluster it may still get
  Namespaces by name, list Nodes, create, get and update
  ClusterRoleBindings, and get and bind the six ClusterRoles of the
  controller that the install manifest and the Helm chart bring. It may bind
  those roles to any subject, itself included, which gives that subject the
  controller's access; each such grant is a ClusterRoleBinding that can be
  seen in the cluster and in the API server's audit log where it is
  enabled. The upgrade does not remove the ClusterRole and
  ClusterRoleBinding `<name>-controller` that the earlier operator made for
  an installation: until they are deleted, they give its controller the
  access of the earlier release, as Read before upgrading says. The
  operator entries under Changed say more, and
  [Data and privacy](docs/data-and-privacy.md) lists what the operator may
  do.

- The operator, the managed vmalert, Grafana, collector and metrics store, and the backup sample no longer run on nodes labelled `nvidia.com/gpu.present=true`, as the controller already did. None of them, the controller included, runs on nodes with the label `cloud.google.com/gke-accelerator`, which GKE puts on its GPU nodes, `eks.amazonaws.com/instance-gpu-count`, which EKS Auto Mode puts on its GPU nodes, as AWS documents, or `karpenter.azure.com/sku-gpu-manufacturer`. In our checks in November 2026, a GPU node created by AKS node auto-provisioning had this label but neither `kubernetes.azure.com/accelerator` nor `nvidia.com/gpu.present=true`, and no taint; a CPU node of node auto-provisioning did not have this label; and a Pod with the rule got a node from AKS node auto-provisioning, EKS Auto Mode and GKE node auto-provisioning. The label `kubernetes.azure.com/accelerator` is not part of the rule: in our checks on a live AKS cluster with node auto-provisioning in November 2026, a Pod that required or preferred the absence of this label got no node. A node with GPUs but without any of these labels is not excluded. On EKS outside Auto Mode this is any GPU node on which nothing has set `nvidia.com/gpu.present=true`, for example a node with AMD GPUs, or one with NVIDIA GPUs and without NVIDIA's GPU Operator. Keep these Pods off such nodes with a taint; AWS's convention is `nvidia.com/gpu` with effect `NoSchedule`. On AKS this is any GPU node of a node pool on which nothing has set `nvidia.com/gpu.present=true`. Keep these Pods off such nodes with a taint on the node pool; install.sh warns about the AKS GPU nodes with the label `kubernetes.azure.com/accelerator`, or `karpenter.azure.com/sku-gpu-name` on nodes of node auto-provisioning, that exist when it runs and have none. Agents then need a toleration for that taint in `spec.agent.tolerations`; install.sh sets one that tolerates every taint. See [Where KubeNeuron's Pods run](docs/data-and-privacy.md#where-kubeneurons-pods-run). Since v1.0.0-rc.1 they could run on any node, and the kubelet of a node can read the Secrets of the Pods on it and get the token of their ServiceAccount: on an untainted GPU node, the operator's rights, the operator API token, the Alertmanager webhook token and the Grafana admin password. After the upgrade the operator and these Pods move off nodes with these labels, unless you set your own `affinity` in the chart's values, which takes precedence over the default. A backup CronJob you applied before is unchanged: add the affinity to your copy. A metrics store whose volume is bound to a node with these labels, or to a zone with only such nodes, stays `Pending`: `ObservabilityStoreReady` is `False` with reason `Unschedulable` and says what to do; the installation's `Ready` does not depend on it. The upgrade does not change the tokens and passwords these Pods use: if you have reason to think the kubelet credentials of a GPU node were taken, replace the operator API token, the Alertmanager webhook token and the Grafana admin password, and the authorization keys of the collector, the metrics store and the Grafana datasource if you set them.

- A Managed `spec.observability.grafana` now runs Grafana 12.4.16 by default instead of 12.4.13. Grafana 12.4.14, 12.4.15 and 12.4.16 fix security issues in Grafana; see Grafana's [release notes](https://github.com/grafana/grafana/blob/v12.4.16/CHANGELOG.md). Upgrading needs no step; Grafana restarts once. An image you set with the operator's `--grafana-image` is unchanged. If your cluster pulls images through a mirror or an allowlist, add the new image before you upgrade.

- A Managed `spec.observability.grafana` now runs Grafana with dashboard snapshots off. In v1.0.0-rc.1 and v1.0.0-rc.2 only sharing snapshots outside the cluster was off, although the installation guide said that snapshots were off: a signed-in Grafana user could create a snapshot, a copy of a dashboard and the data it shows, and anyone who had its link and could reach Grafana could open it without signing in. Grafana now refuses to create, list or open snapshots. Grafana restarts once after the upgrade; a snapshot made before is gone after the restart, as Grafana keeps its data on an emptyDir. Checked in local containers with the Grafana image that v1.0.0-rc.1 and v1.0.0-rc.2 pin and with the one this release pins, each with the settings of v1.0.0-rc.2 and with the new one; it has not run on a live cluster.

- A Managed `spec.observability.store` now runs VictoriaMetrics v1.157.0, and its rules evaluator vmalert v1.157.0, by default instead of v1.147.0; the dependencies profile in `deploy/kubernetes/dependencies` pins v1.157.0 too. The VictoriaMetrics releases in between fix security issues; see VictoriaMetrics' [release notes](https://docs.victoriametrics.com/victoriametrics/changelog/). Upgrading needs no step; the store and vmalert restart once. A store with a PersistentVolumeClaim starts on the same volume: in our check, v1.157.0 read the data that v1.147.0 had written. Images you set with the operator's `--metrics-store-image` and `--metrics-rules-image` are unchanged. If your cluster pulls images through a mirror or an allowlist, add the new images before you upgrade.

- Updated `golang.org/x/crypto` from v0.58.0 to v0.60.0 and `golang.org/x/net` from v0.62.0 to v0.64.0. For v1.0.0-rc.2, `govulncheck` (linux/amd64) listed GO-2026-5932 for `golang.org/x/crypto` only: it found no call from KubeNeuron's code into the affected package (`golang.org/x/crypto/openpgp`). With v0.60.0 `govulncheck` no longer lists it.

### Added

- `deploy/install.sh --allow-node-level-actions` allows node-level actions on the operator, for every installation in the cluster, with a warning that says so. It does not change the installation: its `spec.safety.nodeLevelActions`, policy pack and execution mode stay as they are. A re-run without the flag keeps the permission; `--allow-node-level-actions=false` is refused with a pointer to [taking the permission back](docs/install.md#take-the-operator-permission-back) by hand. The installer's summary now has a `Node-level actions` line saying what the operator allows and what the installation asks for. [Allow node-level actions on a cloud cluster](docs/install.md#allow-node-level-actions-on-a-cloud-cluster) shows how to turn them on with host tooling in one edit. Checked in installer tests and on kind; it has not run on a live cloud cluster.

- `kubeneuronctl incidents --node <node>` lists the incidents of one node, and `--class <class>` those of one class, such as `ecc-dbe-history`. Both combine with each other and with `--state`. A list that a filter leaves empty says which filter, for example `No incidents for node gpu-7.`; with no filter it says `No incidents.`, where it printed only the column headings before. Checked in unit tests; it has not run on a live cluster.

- `kubeneuronctl status` and the Overview of the control panel list the
  notifications the controller lost since the controller started, when it
  lost any: how many a full queue dropped and how many were dead-lettered
  after the last delivery attempt failed, with the approval requests among
  them and the time and channel of the last loss. When approval requests are
  among them, they point to the incidents waiting for approval.
  `GET /api/v1/notification-drops` returns the counts. After a restart of the
  controller or a change of leader they start again from zero. The KubeNeuron
  resource has a new condition, `NotificationChannelsConfigured`: `True` with
  the reason `Configured` names the configured channels and says that the
  operator does not see whether notifications arrive; `False` with the reason
  `LogOnly` says that notifications go only to the controller log. `Ready`
  does not depend on it. `configs/vmalert/self-rules.yaml` now has the
  `KubeNeuronNotificationsDropped` alert of the deployed observability
  profile; the vmalert that the operator runs for a Managed metrics store does
  not evaluate it. Checked in unit tests; it has not run on a live cluster.

- `kubeneuronctl pools` shows, next to the add-first availability of a pool, the last request for a new node that the cloud refused for lack of capacity or quota in the last 7 days, with its time and reason. A later replacement in the pool that succeeds clears it. It does not mean that the next request is refused too. The API carries it as `last_capacity_refusal`, without the cloud's own text.

- `spec.workflowStore.retention` in the KubeNeuron resource sets how long the
  workflow store keeps records, on SQLite and PostgreSQL. Until now only the
  controller flags `-store-audit-retention` and `-store-retention` set it, and
  an installation through the operator could not pass them. `incidents` is
  how long a terminal incident (RESOLVED, EXPIRED or SUPERSEDED) is kept
  after its last change, with its audit trail, approvals and impact previews;
  without it, incidents are kept until the store is deleted, as before.
  `events` is how long the raw events from the agents, delivered and failed
  outbox entries, finished queue actions, expired idempotency keys and expired
  summaries, such as decision snapshots and expired or invalidated runtime
  contract qualifications, are kept; an event that an outbox entry still
  refers to stays until that entry is deleted. Without it, 2160h (90 days), as
  before. Each is a duration of at least 24h, such as 720h for 30 days;
  minutes and seconds are taken too. Deletion cannot be undone, and backups
  and notifications already sent keep their copies. Open incidents, a closed
  incident that a node replacement or repair in progress depends on, and
  circuit-breaker trips are not deleted by age, and the period that applies is
  never shorter than the longest `nodeCooldown` of an Automatic policy.
  `kubeneuronctl status` and `GET /api/v1/store-retention` show the period
  that applies, and the `StoreRetention` condition what is configured. A
  change of `incidents` records an `IncidentRetentionChanged` Event, a Warning
  when the new period deletes records the old one kept: when it is set for the
  first time or gets shorter. Changing a period restarts the controller.

- `kubeneuronctl incidents --kept-machines` lists the replacement machines that KubeNeuron added and left running for an operator, and that are not settled yet: the incident and its state, the machine, its pool, since when it is kept, and whether its notice was sent. In the API, `GET /api/v1/incidents?kept_machines=true`. Such a machine is billed for as long as it runs, and stays in the list until an operator settles the incident's cloud operation. The command needs a controller that supports this list. With a v1.0.0-rc.1 or v1.0.0-rc.2 controller it asks you to upgrade the controller and prints no rows. Seen on a kind cluster with a v1.0.0-rc.2 controller. For v1.0.0-rc.1, read from its controller code.

- A `GPUPlaybook` step that carries a param its action does not read now gets a warning. The playbook's `ParamsRead` condition becomes `False` with reason `UnreadParams` and names the step, the action and the param, and the controller logs the same. The playbook is still accepted and runs as before. The playbook guide lists the params that each action reads.

- A decision in the API now carries its explanation in a field of its own, `explanation`. `human_summary` now goes on with `" — "` and the same explanation where the decision has one; in v1.0.0-rc.2 it had no explanation part. A script that compares the whole `human_summary` must allow for it. The panel and `kubeneuronctl readiness` read the new field, and fall back to `human_summary` for a decision that an earlier controller recorded. Checked in unit tests; it has not run on a live cluster.

- `kubeneuronctl status` now says, while automation is paused, who paused it and when, for example `paused by startup at 2026-11-30T09:00:05Z`. `GET /api/v1/pause` returns them as `actor` and `changed_at` (UTC) for the last pause or resume.

- An incident that waits because its cloud provider does not let KubeNeuron take the node out of service no longer waits silently. For a reason a person has to act on, such as a node outside an EKS managed node group whose group the provider cannot confirm (`repair-unconfirmed`), a missing cloud permission or a disabled cloud API, no cloud provider configured, or a node that KubeNeuron could not match to a cloud instance, KubeNeuron sends one notification for each incident and each reason code: why the incident waits with the reason code, and what to do, with any command to run at the end, without the provider's own text. KubeNeuron records it in the audit trail as `provider-recovery-notified` and does not send it again: not on the next check, not when the incident waits again for the same reason, and not after a restart of the controller or a change of leader. A notification can still be lost, for example when the notification queue is full, or, if the controller stops after sending it and before recording it, sent twice. A simulated incident (`DryRun`) sends none. These are sent as `needs_human`; a failed read of the provider and the provider's own repair on the pool are sent as `action_taken`, and a pool that is being updated or has just changed sends none. `kubeneuronctl status` and the Overview of the control panel print a line for each reason code with how many incidents wait, why and what to do, and `GET /api/v1/provider-holds` returns these lines. See [Incidents that wait for the cloud provider](docs/operations.md#incidents-that-wait-for-the-cloud-provider). Checked in unit tests; it has not run on a live cluster.

- Readiness now says why the agent does not start on a node. With host tooling set in `spec.agent.hostTooling` and node-level actions on, the agent exits with code 78 where it could not find nvidia-smi in the host tooling and the node's PCI bus shows an NVIDIA GPU or cannot be read, and with code 79 where it found nvidia-smi but could not read the NVIDIA GPUs with it; the kubelet restarts it. Agents of v1.0.0-rc.1 and v1.0.0-rc.2 exit with the same codes, code 78 also where the bus shows no NVIDIA GPU, read from their code, and no earlier controller names the cause in readiness. For an `observe` request such a node is now `Blocked` with the new reason `AgentStartRefused` and required action `fix_host_tooling` (code 78) or `check_nvidia_driver` (code 79). The explanation says the cause, that KubeNeuron runs no step on the node that needs the agent, and what to do. The controller reads the exit codes from the status of the agent Pods of every agent DaemonSet of the installation, the journal variants included, at most once a minute; the text comes from the controller, not from the agent. A client that checks reason codes against a closed list must accept `AgentStartRefused`. Other requests are decided as before; where one is not `Eligible`, its explanation starts with the same text. The live reset admission does not read the agent Pods. Checked in unit tests; it has not run on a live cluster.

- `GPUVisibility` now names the reason `SMIMissing` or `DriverUnavailable` while the agents on some nodes do not start for those causes, also while the other agents report GPUs: it is then `False`, and its message says on how many nodes and what to do. While no agent reports, it is `Unknown` with the same reason. `kubeneuronctl status` and the panel show the same text. With both causes it names `SMIMissing` and counts only the nodes with that cause. Before, the condition was `True` while any agent reported a GPU, and named these causes only when none did; read from the code of v1.0.0-rc.1 and v1.0.0-rc.2. The controller publishes the number of nodes in the key of the inventory summary that operators read since v1.0.0-rc.2; an operator of an earlier release says `True` as before. Checked in unit tests; it has not run on a live cluster.

- An `agent-down` incident on a node whose agent last exited with code 78 or 79 now says that the agent on this node does not start, with the cause and what to check: in its notification, in its detail (`kubeneuronctl incidents show`, the panel), in its evidence and in its hand-over when it keeps coming back. Its fault location stays `unknown`, so no automatic policy replaces the node for it. Another incident's GPU step on such a node that goes to a person names the same cause: a reset held past the deadline for the device information says that the step did not run, and a step whose answer was lost, or a verification that could not confirm recovery, gives the cause as the reason. This entry changes texts only. What an incident's steps do on a node whose agent exited with code 78 is in the `agent-start-held` entry under Changed. The controller reads the exit codes as for readiness; where it cannot read them, the texts are as before. The texts come from the controller, not from the agent. Checked in unit tests; it has not run on a live cluster.

- The agent now writes why it does not start, with code 78 or 79, in one line as the termination message of its container, which `kubectl describe pod` shows: `SMIMissing` or `DriverUnavailable` and the cause, with no path, device address or nvidia-smi output; its log keeps those. Checked in unit tests; it has not run on a live cluster.

- The panel and `kubeneuronctl` now say why a node's agent does not start, where readiness names the cause: `agent does not start: no nvidia-smi in host tooling` for code 78 (`SMIMissing`) and `agent does not start: nvidia-smi could not read the GPUs` for code 79 (`DriverUnavailable`). The node's card on the Overview page says it instead of a stale heartbeat, and its agent does not count as healthy; the **Agent last seen** column of the Fleet page says it under the time of the agent's last report. Both link to the Readiness page, which says it under the node's state and gives the cause in full, with what to do, among the reasons. `kubeneuronctl nodes` says it after the heartbeat age, and the `kubeneuronctl readiness` table after `AgentStartRefused`. The words come from the panel and `kubeneuronctl`, never from the agent's output. The node list, `GET /api/v1/nodes`, carries the cause as `agent_start_refusal`, from the same reading of the agent Pods as readiness. A controller of v1.0.0-rc.2 or earlier names no cause, and the panel and `kubeneuronctl` then show what they showed before. Checked in unit tests; it has not run on a live cluster.

- The `KubeNeuron` now reports the condition `SignInActive` when `spec.auth` sets `users` or `oidc`. Password and single sign-on are served with the operator API, which `spec.notifications.operatorAPIToken` enables. Without it the panel page loads, but sign-in and every operator API call are refused; nothing is served beyond the page itself. Before, a start-up log line said that the operator API is disabled; it does not mention sign-in. The condition is then `False` with reason `OperatorAPITokenMissing`, and the controller's start-up warning names `spec.auth`. It does not change `Ready`, and the configuration is published as before. The operations and API reference pages now state the prerequisite; they did not in v1.0.0-rc.1 and v1.0.0-rc.2, where the behaviour was the same, read from their code.

- `kubeneuronctl nodes gpus <node>` prints the GPUs that the node's agent reported, with the index, UUID and model of each, as a table or as JSON with `--json`. The `UUID` column is the value that `kubeneuronctl remediate --gpu-uuid` takes; before, no `kubeneuronctl` command listed a node's GPUs with their UUIDs, and they had to be read from `GET /api/v1/nodes/<node>`. The command reads that same call, so it works with a controller of an earlier version, and it writes nothing. Covered by tests, not run on a live cluster.

- `POST /api/v1/pause` and `POST /api/v1/autonomy/plans/{id}/approve` now record an optional `reason`; before, both took the field and dropped it. The reason of a pause is in the audit event of the pause as `params.operator_reason`, and only when the request pauses: a pause sent while automation is already paused writes no event, so its reason is not kept. The reason of an approval is in `params.reason` of the plan's `approve` audit event, and the same idempotency key with another reason is refused as a conflict. Both are read back only with `kubeneuronctl audit-events` or `GET /api/v1/audit-events`: the plan's record and the panel do not show them. A reason is stored as sent, with no length limit, and everyone who can read audit events sees it for as long as the audit trail is kept, so put no secret or personal data in it. `kubeneuronctl pause` and `kubeneuronctl autonomy approve` have no flag for a reason. Covered by tests, not run on a live cluster.
- A `node_kept` notice when a node was uncordoned by hand and KubeNeuron could not remove from it the annotations of incidents that have ended. It is sent after the API server has refused the change on three passes in a row, has no incident, and its PagerDuty `dedup_key` is `node-kept/<node>/`.
- `node_kept` notices for three cases in which the API server refuses KubeNeuron's change to a Node on three passes in a row: the cordon of an abandoned add-first replacement (the node stays in the pool and is billed), the release of that cordon (the node stays cordoned), and the release of the cordon of a cloud interruption that has ended (the node stays cordoned and the incident stays open). Each is sent once per controller start or change of leader.
- A `node_kept` notice when the taint `kubeneuron.io/degraded` was removed from a node outside KubeNeuron and KubeNeuron could not remove its records of that taint from the node. It is sent after the API server has refused the change on three passes in a row, has no incident, and its PagerDuty `dedup_key` is `node-kept/<node>/`.
- `kubeneuronctl readiness` and the panel's Readiness page now show a hint when the agent has a DCGM client and a GPU on the node has persistence mode off: DCGM's software test can fail such a GPU, and a health check can then be recorded as failed. The agent reports persistence mode per GPU with its accelerator report, as DCGM gives it. Where DCGM gives no mode for a GPU, or its GPU count differs from the agent's inventory, no mode is reported and no hint is shown. The hint does not change the readiness decision. An agent of an earlier version does not report it, and no hint is shown. Checked in unit tests and on a kind cluster with a test double of dcgmi. On AKS and GKE clusters with one NVIDIA T4, the hint was shown while persistence mode was off and went away after the test turned the mode on by hand; on an Amazon EKS cluster with one NVIDIA T4, where the test found the mode on, no hint was shown.

### Changed

- Downloading the SQLite workflow-store backup (`GET /api/v1/backup`) now takes the operator API token, or a Kubernetes token whose RBAC grants `get` on the subresource `kubeneurons/backup` of the installation. Before, `get` on the installation's object, the right for every read, was enough, and so was any panel session. A panel session is now refused with `403`, and so is a Kubernetes identity with `get` on the object only; the answer names the RBAC rule to grant. The backup CronJob in `deploy/kubernetes/backup/` uses the operator API token and needs no change; a job or person that downloads with a Kubernetes token needs the new rule in a ClusterRole bound with a ClusterRoleBinding, see docs/operations.md. Each download is now recorded in the operational audit with the actor, the time and the sign-in method, and nothing about the content; when that record cannot be written, no copy is sent. These records are deleted like other operational audit. Checked in unit tests, on SQLite and PostgreSQL stores, and on a kind cluster with images built from this release's code; it has not run on a live cluster.

- The operator no longer gives an installation's controller `patch` on the ConfigMap `<name>-inventory-summary`, and its ClusterRole `kubeneuron-operator` no longer allows `patch` on ConfigMaps. The controller reads that ConfigMap and writes it with `update`, as in v1.0.0-rc.1 and v1.0.0-rc.2 (read from their code), and the operator patches no ConfigMap: it held the verb only to give it. At its first reconcile after the upgrade the operator removes the verb from the Role `<name>-inventory-summary` of each installation. Checked in unit tests and an envtest audit; it has not run on a live cluster.

- The ClusterRole `kubeneuron-controller-context-kueue` allows only `list` on Kueue `workloads`, instead of `get`, `list` and `watch` on `workloads`, `localqueues` and `clusterqueues`. The Kueue resolver of the impact preview lists the Workloads of a Pod's namespace by the job-uid label of the Pod's owner and reads no other Kueue object, as in v1.0.0-rc.1 and v1.0.0-rc.2. Read from their code. Checked in unit tests; it has not run on a live cluster.

- The ClusterRole `kubeneuron-controller-dra` allows only `list` on `resourceslices`, instead of `get`, `list` and `watch`. The DRA read of the topology classifier and the DRA device-health read each list the ResourceSlices and neither gets nor watches one, as in v1.0.0-rc.1 and v1.0.0-rc.2. Read from their code. Checked in unit tests and an envtest audit; it has not run on a live cluster.

- The operator's ClusterRole `kubeneuron-operator` no longer allows `get` on the status of the `kubeneuron.io` resources, and allows `update` only on the status of GPUAutonomyPlans. The operator writes the other statuses with a merge patch and reads no status through its subresource, as in v1.0.0-rc.1 and v1.0.0-rc.2. Read from their code. Checked in unit tests and an envtest audit; it has not run on a live cluster.

- The reference dependency profile (`deploy/kubernetes/dependencies`) now pins NVIDIA MIG Manager v0.14.5 instead of v0.14.2, as a GPU Operator chart value; see its [release notes](https://github.com/NVIDIA/mig-parted/releases/tag/v0.14.5) and those of v0.14.3 and v0.14.4. No kind suite runs MIG Manager; this pin is only referenced.

- The reference dependency profile now pins Alertmanager v0.32.2 instead of v0.32.1; see its [release notes](https://github.com/prometheus/alertmanager/releases/tag/v0.32.2). The kind GPU observability suite runs it.

- The kind workload-safe suite (`hack/kind-workload-safe.sh`) now installs Kueue v0.20.9 instead of v0.20.4, by its release manifest; see the [release notes](https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.9) and those of v0.20.5 to v0.20.8. Kueue is not a KubeNeuron dependency; the suite runs one Kueue example Job and checks that KubeNeuron changed no Kueue Workload.

- The PostgreSQL store tests in CI and the kind pair-failover and upgrade-rollback suites now pin the `postgres:16-alpine` image at digest `sha256:f2f98726820d0342055351c6e9d36e705f5bfffb3dd53ff556325114b08afb6d`, the image that tag now names, instead of `sha256:81e77a4833487b8132fe4b00bedd39dc3f74b8641e387f19312a48f7de218c2e`.

- The hardware end-to-end script (`hack/hw-e2e.sh`) now runs its IRSA check with the AWS CLI image 2.17.65 instead of 2.17.62, pinned by digest; see the AWS CLI [changelog](https://github.com/aws/aws-cli/blob/2.17.65/CHANGELOG.rst). It runs only on a live cluster; no kind suite runs it.

- The AWS adapter now uses AWS SDK for Go v2 v1.48.2, with config v1.33.23, Auto Scaling v1.82.2, EC2 v1.350.2, EKS v1.105.8 and SQS v1.53.2.

- The device topology classification `topology-classification/v1` has new values: `topology` `none`, `device_actions` `not-applicable` and the reason `NoAccelerators`, for a node with no accelerator detected, the node that readiness shows as `NotApplicable` with `NoAccelerators`. A client that checks the document against a closed list of values must accept them; the version stays `topology-classification/v1`. Before, such a node, a CPU node for example, read `unknown` / `refused` with `ReportMissing` and `TopologyUnknown`, the Fleet page of the panel showed it in the warning colour, and every read added one to `kubeneuron_topology_classifications_total{topology="unknown",result="refused"}`. Now the panel shows `no GPUs` in grey, the counter does not count the node, and an impact preview does not warn that its device actions are refused. Checked in unit tests; it has not run on a live cluster.

- The Fleet page of the web panel no longer has a Platform column, and the node cards on the Overview no longer show the platform. The value named which part of KubeNeuron recorded the node first (`kubernetes` or `agent`), not where the node runs. The `platform` field of the nodes API is unchanged.

- The `kubeneuronctl readiness` table has a `PROFILE` column between `STATE` and `REASONS`. It names the AcceleratorRuntimeProfile that selects the node, as the **Profile** column of the panel's Readiness page does, and shows `-` where readiness names no profile, for example where no profile selects the node or more than one does. If you parse the table, `REASONS` is now the fourth column. The `--json` flag of `kubeneuronctl readiness` is new in this release. Checked in unit tests; it has not run on a live cluster.

- `GpuDoubleBitEccAggregate` opens the new class `ecc-dbe-history` instead of `ecc-dbe` (see Fixed). The shipped packs bind it to observation: `kubeneuron-ecc-dbe-history` in `config/policies`, `kubeneuron-cloud-ecc-dbe-history` in `config/cloud-policies`, `<name>-ecc-dbe-history` and `<name>-cloud-ecc-dbe-history` from install.sh, and `configs/policies.yaml`. install.sh run again adds the binding to an installation whose pack it installed (see Fixed); if you applied the policies yourself, see Read before upgrading. Without a binding the class is observe only all the same, and its notification names the playbook as `none (observe only)`. `kubeneuronctl incidents show` prints `opened by: alert <name>` for an incident that a metric alert opened.

- `kubeneuron_degraded_gpus`, `kubeneuron_degraded_gpu_seconds_total` and `kubeneuron_degraded_accelerator_seconds_total` no longer count `ecc-dbe-history` incidents, and `kubeneuronctl report` and the recovery report of the panel's Overview leave them out of every number, without a count: such an incident can stay open for as long as the GPU, which keeps serving. An incident of another class on the same GPU counts as before. Checked in unit tests; it has not run on a live cluster.

- `kubeneuronctl status` and the panel's Overview no longer count an `ecc-dbe-history` incident while it is `OBSERVING`: it is not in the incident counts of `status` or among the Overview's active incidents, and it does not colour its GPU's square in the fleet grid. A line after the counts, dim on the Overview, says instead how many GPUs have such an incident and how to list them, for example `2 GPUs have a history of double-bit ECC errors (observed, no action), not counted above. To list their incidents, run: kubeneuronctl incidents --class ecc-dbe-history --state OBSERVING`. In any other state such an incident counts as before. `GET /api/v1/incidents` marks it with `observed_lifetime_count: true`. Checked in unit tests; it has not run on a live cluster.

- The notification sent when an observed incident resolves after its observation window now gives the window in words, for example `observed incident resolved: quiet for 24 hours`; before, `quiet for 24h0m0s`. Checked in unit tests; it has not run on a live cluster.

- On the first read of the kernel log in a boot — a new node, the first boot after a reboot, or the first start of the agent — the agent now reads the kernel messages of that boot that the kernel log still holds and that were written in the ten minutes before it began to read the kernel log, from `/dev/kmsg` or the journal, instead of starting at the end. A fault printed in that window, such as an NVIDIA XID, is now read and handled like one printed while the agent runs; on a first installation this includes faults printed in the ten minutes before the agent began to read the kernel log. Older messages, and messages of an earlier boot, are still not read. Checked in kind, where a reboot is imitated by changing the boot ID. Run once on an EKS cluster with one NVIDIA T4, with a synthetic kernel message.

- Repeating a plain `kubeneuronctl resolve` (without `--actor`, `--reason`, `--cloud-operation-settled` and a non-zero `--resource-version`) on a resolved incident now exits with status 0 and says that nothing changed. Approve and reject explain when the incident is already closed. The health command tells you when the controller has no current agent report for a node and how to check its agent Pod.

- The controller now exits with status 1 when it stops on a failure while it is the leader: a failed configuration reload, a store error, or an error in its run loop. Before, it exited with status 0. Losing leadership to the other replica still exits with status 0, so a failover does not count as a failure.

- With a PostgreSQL store, both controller Pods are now ready and take requests. The standby passes each connection on the API, agent and training ports to the leader, which serves it, so `kubectl get deployment` shows the controller as 2/2 and the `KubePodNotReady` and `KubeDeploymentReplicasMismatch` alerts no longer fire for a healthy installation. A standby is ready while it can reach PostgreSQL and the leader on port 9444.

- With a PostgreSQL store, the controller Service now sends API requests to a new container port, `api` (8090). The Pod's `http` port (8080) still serves health checks and `/metrics`, and keeps answering only for its own Pod. With a SQLite store the Service still sends them to port 8080.

- With a PostgreSQL store, draining the node of the leading controller Pod now completes: the Pod is evicted and the standby takes over. Before, the drain waited. With a SQLite store it still waits, as documented.

- With a PostgreSQL store, a standby controller Pod now answers every operator route on its own port 8080 with `503` and `KubeNeuron-Unavailable: standby`, reads included; only the sign-in routes still answer there. Before, the standby answered most reads itself: `GET /api/v1/pause`, for example, showed the standby's own pause, which is not the leader's. Requests through the controller Service reach the leader as before.

- The controller now opens the SQLite store at exactly the path given in `-db`. Before, a path that contains `?`, `#` or a percent sequence such as `%41` was read as a URI, and the store file was created under a different name: the path cut at the `?` or `#`, or with the sequence decoded. This affects only a controller that you start yourself with such a path; an installation through the operator always uses `/var/lib/kube-neuron/kubeneuron.db`. If you run one, stop the controller and rename the existing store file to the path given in `-db`, together with its `-wal`, `-shm` and `-journal` files if they exist, before you start this version. Otherwise the controller starts with a new, empty store, and the earlier file stays under its old name.

- The restore helper (`deploy/kubernetes/backup/restore-helper.yaml`), the backup reader Pod in the operations guide and the checkpoint examples now run BusyBox 1.37 pinned by digest. The restore helper and the reader used BusyBox 1.36 by tag before. If your cluster pulls images through a mirror or an allowlist, add the new image before you use them.

- An incident that waited while another incident replaced its node now ends as SUPERSEDED once that replacement is verified. Before, it verified the new node itself and ended as RESOLVED, or went to NEEDS_HUMAN when the new node was found only as the one that joined the pool. The recovery report counts such an incident as superseded, not as a recovery, and it does not enter MTTR: one replaced node is one recovery. If you compare reports across versions, expect fewer recoveries for the same faults.

- Notifications: an escalation, a step that succeeded and a hold of an add-first replacement no longer carry the text of the cloud or of the node's agent, which can name a cloud account, a role, a full provider ID or a GPU serial. They name the step, say in KubeNeuron's words what kind of failure it was, give the short name of the machine when the step acts on it through the cloud, and point to `kubeneuronctl incidents show <id> --details`. The same holds for the reason recorded when a replacement is handed to an operator, which the webhook sends with the incident. The full error and the step's output stay in the incident's audit, as a detail that only `--details` reads (see Fixed). A hold whose new reason reads the same in the channels is not sent again.

- When the cloud refuses the new node of an add-first replacement, KubeNeuron now says what happened; what it does is unchanged. On GKE, the reason names the quota and region that Compute Engine named in its refusal, for example "The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider." On EKS and AKS, and when Compute Engine words its refusal otherwise, the reason reads as before. `kubeneuronctl incidents show`, and `successor_facts` in the API and the web panel, say that there is no successor: `none, the cloud refused a new node in pool <pool> (capacity-denied, operation <operation>)`, or `none, the request was withdrawn before a node existed (not-created, operation <operation>)`. Where the ladder ends after such a refusal and no step of the incident had acted, the handover and its notification start with the result: nothing was changed, the node still runs and is not cordoned, and KubeNeuron withdrew its request. They go on with what the cloud refused and what to do, and end with the command; the error stays in the audit as a detail. The audit records the step as `step-outcome: not started <action>`, not `step-outcome: unknown <action>`.

- When an Automatic policy holds a step for its `nodeCooldown`, the reason in the audit trail and in the controller's log now says that this policy started a recovery of the node less than that time ago. Before, it said that the node was recovered, also when that recovery had failed or the cloud had refused its new node. When a step is held is unchanged.

- An Automatic policy no longer replaces a node for an incident opened by a manual signal or a simulation: the replacement waits for approval. An incident opened by a detector, which a manual signal joins later, is unchanged.

- The evidence of a metric alert in the audit trail keeps only the `summary`, `description` and `runbook_url` annotations, each cut to 512 bytes. Before, it kept every annotation the alert carried.

- The controller reads the Slack webhook URL, the generic webhook URL and
  token, and the PagerDuty routing key again every 10 seconds, as it does the
  API token, so a key changed in its Secret is used without a restart. Before,
  it read them only when it started and went on sending notifications,
  approval requests included, to the old destination until it restarted.
  Removing the `token` key stops sending a token; a key that is empty or cannot
  be read keeps the value read before it.

- `kubeneuronctl incidents show` prints its approve and reject commands, and the hint of `kubeneuronctl approve` without `--impact-digest` prints its approve command, with the `--server` you gave when it is not the default, so that a copy reaches the same controller.

- The installer prints its next steps under a `Next steps` heading. After the CLI download it prints a step that puts the CLI on your `PATH` for the terminal session, and the commands after it, like those in the quickstart, run `kubeneuronctl` instead of `"$cli_dir/kubeneuronctl"`. The API token line names the Secret and says that the status command loads the token from it.

- The installer's `Sign in` line no longer shows the panel admin password it generates, as `admin / <password>`. It names the `<name>-panel-admin` Secret (key `password`), which holds the password in clear text, and prints the command that reads it. KubeNeuron does not use this Secret: after your first sign-in, change the password, then delete the Secret. `--uninstall` removes it.

- When `kubeneuronctl incidents impact` finds no impact preview, it says why and prints the command to run next: there is no such incident, the incident has not waited for approval, or no preview is recorded for that round. Before, it printed the controller's `404 Not Found` answer, `no impact preview for this round`, in each case.

- `kubeneuronctl health` shows a node whose agent found no accelerator as one line after the table, `<node>: the agent found no accelerator on this node, so it reads no accelerator sources here`. Before, it showed an `unknown` row for each source of the agent, such as `kernel-log-unavailable` for the kernel log. In the view (`GET /api/v1/accelerator-health`, `--json`), such a node has one `agent` row with the state `no-accelerator`. On another node, the reason `kernel-log-unavailable` now says why: the agent can read neither `/dev/kmsg` nor the journal there. The `KernelLogSource` condition lists it among the reasons.

- `kubeneuronctl incidents show` says `Node conditions: node not found in the cluster` when the controller did not find the incident's node, instead of `node no longer exists`: it cannot tell a deleted node from one that never existed, such as the quickstart's `quickstart-demo`. It no longer prints an empty `gpu:` line for an incident that names no GPU.

- The operator holds its rights on the objects of an installation only in the namespaces where it manages installations, through the new ClusterRole `kubeneuron-operator-namespace` and the RoleBinding of the same name in each of them, instead of in the whole cluster. These are Secrets, ConfigMaps, Services, ServiceAccounts, PersistentVolumeClaims, Deployments, DaemonSets, PodDisruptionBudgets, NetworkPolicies, Roles and RoleBindings. It can no longer list or watch Secrets in any namespace: it reads each one by name. It looks for dcgm-exporter only in the namespaces of its new flag `--dcgm-exporter-namespaces`, where it may read Services and Pods, and nothing else. In `default` and `kube-system` it keeps only the Roles that let an installation's controller list node Events on Azure and read the cluster autoscaler's status on AWS; where it may not list its Roles there, it makes no such grant, and the installation's `CloudRecoveryAvailable` condition says so, with reason `NamespaceNotPermitted`. When it starts and every minute, it asks the API server whether it may work in each of its namespaces, and it restarts when that changes. With Helm, the operator's leader-election Role also allows creating and patching Events, as in the install manifest.

- The operator's cache holds only the objects it makes for an installation, selected by their `app.kubernetes.io/managed-by=kubeneuron-operator` label, and no Secret, ClusterRole or ClusterRoleBinding: it reads those from the API server when it reconciles an installation. Before, it held every Secret, ConfigMap, Service, ServiceAccount, PersistentVolumeClaim, Role, RoleBinding, ClusterRole, ClusterRoleBinding, Deployment, DaemonSet, PodDisruptionBudget and NetworkPolicy of the cluster in memory. A TLS Secret that is replaced or deleted is now acted on at the operator's next reconcile, which runs every 3 minutes when nothing else changes, instead of at once.

- The operator no longer holds, in the whole cluster, the access it gives an installation's controller, such as getting, watching and patching Nodes and Pods, and may no longer create or change ClusterRoles. Of its rights on Nodes and Pods, it keeps in the whole cluster only `list` on Nodes; it lists Pods only in the installation namespaces and the namespaces of dcgm-exporter. The controller's ClusterRoles come with the install manifest and the Helm chart: `kubeneuron-controller-base`, and `kubeneuron-controller-checkpoint`, `kubeneuron-controller-dra`, `kubeneuron-controller-context-batch`, `kubeneuron-controller-context-kueue` and `kubeneuron-controller-context-ray` for the features that need more access. The operator may read and bind these six and no other ClusterRole; while one that an installation needs does not exist, that installation is not Ready. It binds the controller of each installation to the base role and to the role of each feature the installation enables, with the ClusterRoleBindings `<name>-controller-<role>`; when a feature is turned off, that binding no longer names the controller. The controller's access to the ServiceAccounts, the agent DaemonSets and the Lease of its installation, by name, is now in the Role `<name>-controller` in the installation namespace, and no longer in every namespace.

- Agents get ServiceAccount tokens that expire after 20 minutes instead of an hour, so a copy of an agent's token is of use for a shorter time. The kubelet renews the token before it expires, and the agent reads it again for every request. The controller asks the Kubernetes API to review an agent's token about once a minute, as before. Upgrading needs no step; the new lifetime rolls the agent DaemonSets once, node by node. The pair token of the standby controller keeps an hour, since the leader also checks that a pair connection comes from the Pod the token is bound to.

- `kubeneuron_auth_failures_total` no longer counts the requests of an agent whose Pod has not started running yet, as for a moment after the agent starts: the new counter `kubeneuron_agent_auth_refusals_total` counts them, with the label `reason="pod_pending"`. The rule of `KubeNeuronAuthFailureBurst` is unchanged. Your own rules and dashboards on `kubeneuron_auth_failures_total` no longer see these requests.

- `install.sh --uninstall --skip-open-incident-check` still checks for open incidents and no longer skips them in silence: a warning lists each incident with a cloud replacement in progress or waiting for the operator, with its pool and what the pool can be left with, or says that the check could not run and points to the provider check in docs/uninstall.md. The uninstall goes on as before. For a node whose machine an incident's replacement deleted, the uninstall no longer prints `kubectl uncordon` or the taint removal command; it says that the Node should disappear on its own.

- `kubeneuronctl incidents show <id>` for an incident that waits for an operator, or was closed, while its cloud replacement or remove-first operation has no confirmed outcome now ends with what to check in the cloud provider and the full `kubeneuronctl resolve <id> --cloud-operation-settled` command. The command's reason placeholder is now `"<what you found>"` in every command that KubeNeuron prints.

- The incident drawer of the web panel shows an add-first replacement's successor (node, pool, phase, outcome and reason), and, for an incident whose cloud operation has no confirmed outcome, what to check in the cloud provider and the `kubeneuronctl resolve <id> --cloud-operation-settled` command to copy. The panel does not run the command. The incident detail of the API carries them as `successor_facts` and `cloud_settlement`, with the same text as `kubeneuronctl incidents show`.

- The incident drawer of the web panel now shows what `kubeneuronctl incidents show` prints in four places where it differed. For an incident that ended in a verified replacement, it names the new node, its UID and how KubeNeuron identified it as the replacement; the API's incident detail carries this text as `replacement`. A fault named only by its vendor and PCI address, without a GPU UUID, shows the vendor and the address instead of reading as node-level. A node that the controller cannot find reads "node not found in the cluster", not "node no longer exists". An approval round for which the controller holds no impact preview reads "impact preview is off — set spec.safety.impactPreview.enabled to see what this step affects", not "the controller has none, or the route is not served".

- The overview of the web panel now lists the remove-first replacements that are waiting or need the operator, each with the line that `kubeneuronctl status` prints, for example `pool gpu: 3 of 4 nodes — replacement of worker-1 is waiting for remediation to be resumed (incident <id>)`. The API's incident list carries this line as `remove_first_held`.

- The summary of `install.sh` says more on a first install. On a cluster where no node has a GPU label or advertises `nvidia.com/gpu` it says that NVIDIA host tooling is not needed and that this is not an error; the GPU labels are the four that keep the operator and the controller off a node, and those of AKS GPU nodes. When the GPU nodes have mixed layouts, differing in architecture, OS image or the GPU Operator driver deployment label, or all have one layout that it does not recognise, it says which and points to the GPU visibility check in the quickstart. There, on a new installation with `--policy-pack bare-metal-alpha`, which turns node-level actions on, it says instead that the agent then reads NVIDIA GPUs only through `spec.agent.hostTooling` and what to set, in the words of the `GPUVisibility` reason `HostToolingNotConfigured`; it says the same with `--profile none` and that pack. Where the GPU nodes lack the label `nvidia.com/gpu.present=true`, as on GKE with the NVIDIA driver that GKE installs, it says that the installer selects host tooling only for nodes with that label and that the agent reads the GPUs through the NVIDIA container runtime by default; on GKE with that driver, where the agent did not see them that way in our runs, it says instead to set host tooling and allow node-level actions, and with `--policy-pack bare-metal-alpha` it uses the words of `HostToolingNotConfigured`. Where a new installation cannot read the nodes, it names the label `nvidia.com/gpu.present=true` that it looks for and says what you can set. A re-run, which selects no layout and changes neither host tooling nor node-level actions, says instead, unless it finds no GPU node on the cluster, whether the existing installation has `spec.agent.hostTooling` set: in the same words where node-level actions are on without it, and naming the `GPUVisibility` condition where it cannot read the installation. Before, a re-run named a profile, chosen by auto-detection or `--profile`, which it does not apply. After the cloud recovery note it names the page that sets up the provider of the cluster's nodes (EKS, AKS or GKE), or all three on any other cluster. The panel's address now says that it opens once the port-forward under Next steps is running.

- The Kubernetes clients now use v0.37.2 with controller-runtime v0.25.3. From client-go v0.35, the caches of the controller and the operator fill through a watch that streams the current objects, where the API server supports it, and otherwise through a list and a watch, as before. The client change alters no role that KubeNeuron grants and needs no step on upgrade. Checked in unit tests and on kind clusters with Kubernetes v1.33.12 and with v1.29.14, the oldest version KubeNeuron supports. Release binaries and images are built with Go 1.27.5. golang.org/x/net is updated to v0.64.0, together with golang.org/x/crypto v0.60.0. The GODEBUG settings that re-enabled legacy TLS (tlsrsakex, tls3des, tls10server) no longer have any effect: the [Go 1.27 release notes](https://go.dev/doc/go1.27) say that they have been removed permanently. If you set one of them on the controller, agent or CLI to reach an old proxy or webhook receiver, check that the other side supports current TLS before you upgrade.

- The SQLite store now runs on SQLite 3.54.1, which the controller carries in the Go driver `modernc.org/sqlite` v1.63.0. v1.0.0-rc.1 and v1.0.0-rc.2 carry SQLite 3.53.2 in driver v1.53.0.

- The agent image's `nsenter` is now built on Alpine 3.24 and statically linked against musl 1.2.6. It was built on Alpine 3.20, whose support ended on 1 April 2026, with musl 1.2.5. toybox stays at 0.8.13, and the agent calls `nsenter` as before. Upgrading needs no step.

- The release workflow's upgrade and rollback rehearsal now starts from `v1.0.0-rc.2`, the previous release, as well as from `v1.0.0-rc.1`, each time on both workflow stores.

- Times that the panel and kubeneuronctl show are in RFC 3339, in UTC and to the second, for example `2026-11-29T05:21:48Z`. Before, the panel showed some times with nanoseconds and some as `2026-11-29 05:21:48` without a time zone, and `kubeneuronctl incidents impact` and `nodes topology` showed nanoseconds. The deadline of an approval request, in `incidents show` and in notifications, and the times in EKS hold reasons and checkpoint audit entries take the same form. JSON output is unchanged. Audit entries recorded before the upgrade keep the form they were written in.

- The panel's playbook progress lists only the steps that ran and the step that waits for approval. Why the incident closed is shown below it, from the audit entry that closed it, instead of as a step with a check mark.

- When the controller does not answer the agent's registration, or answers that it is unavailable, the agent now tries again after about two seconds, then at growing pauses of up to about eight seconds, until the controller answers. Before, it tried again only at its next registration interval, so after a short controller outage, such as a restore, an agent could stay unready until then. A registration the controller refuses, for example with a rejected token, or one answered with a `Retry-After` header, is still tried again at the interval. The agent still reports unready when its last acknowledged registration is 90 seconds old. The agent now logs one line when its registrations start to fail, with the reason but not the controller's address, and one line when the controller acknowledges it again.

- The starter playbooks of the bare-metal-alpha pack, the file playbooks in `configs/playbooks` and the examples no longer carry `diag_level` and `quiet_window` on verification steps, `diag_level` on `CollectBundle`, `quarantine` on `OpenTicket`, or `script` on `agent.driver_reinstall`. Nothing read them: verification checks that the node is healthy and waits `spec.safety.verifyQuietWindow`, one value for the installation (ten minutes by default), and `agent.driver_reinstall` runs `driver_reinstall.sh` from the agent's `--scripts-dir`. If your own playbooks copy these params, the behaviour does not change when you remove them. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The readiness of a node whose GPUs cannot be reset, as on the EKS and GKE VMs in our runs, is now `ObservedOnly` with reason `ResetUnavailable` when no accelerator action is asked for. Before, it was `Blocked`. Such a node is repaired by replacement, so it no longer counts as blocked in the panel, in `kubeneuronctl readiness`, in the `state=Blocked` filter of the API, or in `kubeneuron_decision_evaluations_total{state="Blocked"}`. If you alert on that metric or filter on that state, expect the count to drop after the upgrade. A request for an action that resets a GPU on such a node is `Blocked` as before. The panel and `kubeneuronctl readiness` now show the explanation of a decision, not only its reason code. Checked in unit tests. Run once on an EKS cluster with one NVIDIA T4. The decision explanation on the Readiness page was also seen once on a GKE cluster with one NVIDIA T4.

- A node that no AcceleratorRuntimeProfile selects now says so in the panel's Readiness page and in `kubeneuronctl readiness`. The explanation says that KubeNeuron runs no GPU reset and no DCGM diagnostic on such a node, that observation and node replacement do not need a profile, and where to read about creating one. The panel shows the node in grey with "no runtime profile". Its state, `ObservedOnly` with reason `ProfileMismatch`, and its required action are unchanged. A node that more than one profile selects keeps its colour and now says that KubeNeuron applies none of them and that their selectors must be changed so that only one selects the node. Checked in unit tests. The text of `kubeneuronctl readiness` was seen once on an EKS cluster with one NVIDIA T4; the panel was not.

- Readiness now tells a node with no GPUs detected from a node whose evidence is missing. A node whose agent runs, registered no GPU and has never sent an accelerator report, and whose Kubernetes Node advertises no accelerator resource and carries none of the labels that KubeNeuron checks for as signs of a GPU or TPU, is `NotApplicable` with reason `NoAccelerators`. Its explanation says that no GPUs were detected and, if the node has a GPU, to check that its driver and device plugin are installed. Before, such a node, as a CPU or control-plane node where the agent runs, was `Unknown` with reason `EvidenceStale` and the action `refresh_evidence`, in red. The panel's Readiness page and `kubeneuronctl readiness` no longer count these nodes or show them as rows: they name them under the table, the first ten. A node that advertises an accelerator resource or carries such a label, or that reported before, stays `Unknown` with `EvidenceStale` until it reports, or is `ObservedOnly` as the next entry says. Where no healthy agent runs on a node, the readiness explanation now says whether no agent runs there or since when its agent has not reported. See [Readiness and evidence](docs/reference-api.md#readiness-and-evidence) for the labels. Checked in unit tests. Seen once on an EKS cluster with one NVIDIA T4: a CPU node whose agent ran was `NotApplicable` with `NoAccelerators`, and `kubeneuronctl readiness` named it under the table as a node with no GPUs detected.

- Readiness now tells a GPU node that waits for a runtime profile from a node whose evidence is missing. The operator-managed NVIDIA agent sends no accelerator report until one `AcceleratorRuntimeProfile` selects its node. A node whose agent registered GPUs and that has never sent a report, and that no profile selects for the vendor of those GPUs, or more than one does, is now `ObservedOnly` with reason `ProfileMismatch` and the action `review_runtime_profile` in readiness and in candidate previews, with the explanation of such a node that reported. Where no profile selects it, the panel shows it in grey as having no runtime profile. Before, such a node, as a GPU node in an installation without profiles, was `Unknown` with reason `EvidenceStale` and the action `refresh_evidence`, in red. A node that one profile selects stays `Unknown` with `EvidenceStale` until its first report, and so does a node that reported before. For a node that one profile selects, readiness now names that profile, in the panel's **Profile** column and for the `profile` filter of fleet readiness, and explains that its agent has not sent the first accelerator report yet and to check the agent's Pod and log if that does not change in a few minutes; a candidate preview that fails on such a node says the same. Before, **Profile** was empty there and readiness gave no explanation. A candidate preview assesses a candidate profile on such a node for the vendor of the GPUs its agent registered. Checked in unit tests. The node that no profile selects was seen once on an EKS cluster with one NVIDIA T4, in `kubeneuronctl readiness` and in a candidate preview; the node that one profile selects, before its first report, was not.

- The runtime profile of a readiness snapshot (`snapshot.profile`) and the profiles and policies of a candidate (`profiles`, `policies` and the text in `normalized`) now have snake_case keys, such as `driver_version` and, in the `automatic` settings of a policy, `node_cooldown`. Before, they had Go field names, such as `DriverVersion`, and the `automatic` settings had camelCase keys, such as `nodeCooldown`. Every field of an API response now has a snake_case name. The candidate compiler is now `v2`, because the same document now normalizes to other text, with another `normalized_digest`. A candidate uploaded before keeps its `normalized` text, its `normalized_digest` and `compiler_version` `v1`; its `profiles` and `policies` have the new keys, and it can still be previewed and revoked. The configuration digest of a decision, to which autonomy plans and their approvals are bound, is the same as before for the same configuration. `kubeneuronctl candidates upload`, `show` and `revoke` now print a candidate as the controller sends it, so they also show every field of a candidate from a controller of an earlier release. See [Candidate configurations and policy impact](docs/reference-api.md#candidate-configurations-and-policy-impact). Checked in unit tests; it has not run on a live cluster.

- A node with no GPUs detected is now `NotApplicable` with reason `NoAccelerators` in readiness and in candidate previews also when its agent no longer reports, such as a CPU node from which the agent was removed with `spec.agent.nodeSelector`: its agent registered no GPU when it last reported, the node has never sent an accelerator report, and its Kubernetes Node advertises no accelerator resource and carries none of the labels that KubeNeuron checks for as signs of a GPU or TPU. Its readiness snapshot carries `agent_silent_since`, the time of the agent's last registration, and its explanation says when the agent last reported and found no GPU, that no KubeNeuron agent has reported from the node since, and, if the agent was not removed on purpose, to check the agent pod on the node. The panel's Readiness page and `kubeneuronctl readiness` name such a node under the table with the other nodes with no GPUs detected, and end that line with `(N without a reporting agent)`. Before, such a node was `Unknown` with reason `NoHealthyAgent` and the action `refresh_evidence`, in red. A node whose agent no longer reports and that may have an accelerator stays `Unknown` with `NoHealthyAgent`: one that reported before, one whose agent registered a GPU, one whose Node advertises an accelerator resource or carries such a label, and one whose Node the controller cannot read; so does a node on which no agent ever registered whose Node advertises an accelerator resource, and any request other than `observe` is decided as before. A node on which no agent ever registered and whose Node advertises none is `Unknown` with reason `SnapshotIncomplete` (see Fixed). Checked in unit tests. Run once on an EKS cluster with one NVIDIA T4.

- Where readiness is `Unknown` with reason `NoHealthyAgent` because the agent on the node no longer reports, the explanation now names `spec.agent.nodeSelector` first: if the selector no longer selects the node, no agent runs on it, and to watch the node again the selector must match its labels; otherwise, check the agent pod on the node and its log. A node whose agent does not start because of exit code 78 or 79 is `Blocked` with `AgentStartRefused` instead (see Added). Checked in unit tests. The explanation naming the selector was seen once on each of three clusters (EKS, GKE and AKS), each with one NVIDIA T4.

- The documentation said that `RecycleNode` works on AWS nodes outside an autoscaling group. It does not: on AWS stop/start recycle is disabled for every node. The documentation of v1.0.0-rc.1 and v1.0.0-rc.2 has the same error; the behaviour is the same there, checked by a test on both tags. The operations guide now also says what an incident on a node outside an EKS managed node group shows and what you can do.

- The data and privacy page said that approval and audit records identify the person who approved, rejected or triggered an action. With the shared operator token they hold the name the client sent, which the controller does not verify; `kubeneuronctl` sends the local user name of the workstation unless `--actor` names another. The documentation of v1.0.0-rc.1 and v1.0.0-rc.2 has the same sentence; the behaviour is the same there, read from the code of both tags. The data and privacy page and the `kubeneuronctl` reference now say so. Seen on a kind cluster. SECURITY.md said that decisions made with a static bearer token are audited under the verified identity; it now says that the audit records the name the client sent as `token:<name>` and the controller does not verify it. SECURITY.md of v1.0.0-rc.1 and v1.0.0-rc.2 has the old sentence.

- With node-level actions on, the agent reads NVIDIA GPUs only through `spec.agent.hostTooling`, and without it reports none. The installation now says so when the spec is set: once a fresh inventory from the controller shows a node that advertises an accelerator resource, the operator sets `GPUVisibility` to `False` with reason `HostToolingNotConfigured`, also while agents started before the change still report GPUs, and records a Warning event with that reason on the KubeNeuron object when the condition takes it. Before, the condition named that reason only once the inventory counted no GPU. The text of that reason, which `kubeneuronctl status` shows too, now says what is on, why the agents report no NVIDIA GPUs, and what to set: `spec.agent.hostTooling` for the node image, or node-level actions off. Where `binDir` or `libDirs` exist only on the nodes with NVIDIA GPUs, it explains why to keep agents off the other nodes with `spec.agent.nodeSelector` first. For an `observe` request, a node that shows NVIDIA GPUs, with an `nvidia.com/` resource or label, whose agent reports but registered none and has never sent an accelerator report, stays `Unknown` with `EvidenceStale`, but its required action is now `check_agent_gpu_access` instead of `refresh_evidence`, and its explanation says that the agent registered no GPU and why: in the words of `GPUVisibility` where the arguments of the agent DaemonSet tell, otherwise what to check. Its snapshot carries `accelerator_presence: unseen` and that reason in `gpu_visibility_reason`. The panel's Readiness page and `kubeneuronctl readiness` show that action and explanation as they show others. Fleet readiness returns such a node for `state=Unknown` and `stale=true`, as before. See [NVIDIA host tooling](docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset) and [Readiness and evidence](docs/reference-api.md#readiness-and-evidence). Checked in unit tests. The operator condition `GPUVisibility=False` with reason `HostToolingNotConfigured` was seen once on a GKE cluster with one NVIDIA T4.

- With node-level actions and `spec.agent.hostTooling` set, an agent that finds no `nvidia-smi` now looks at the node's PCI bus. If the bus lists no NVIDIA GPU, the agent starts without GPUs and says so once in its log: it reports no GPU, and no destructive action is armed on the node. With `executionMode: Enabled`, where `spec.safety.destructiveExecution.nodeSelector` selects such a node, the agent also says in its log that the node is selected but stays unarmed: once after it starts, and again only after the controller has answered a registration of the agent with unarmed, for example while the selector did not select the node. Before, it exited with status 78 wherever it found no `nvidia-smi`, the kubelet kept restarting it, and the installation was not Ready until `spec.agent.nodeSelector` kept agents off such nodes. If the bus lists an NVIDIA GPU, or the agent cannot read the bus, the agent still exits with status 78 and `GPUVisibility` shows `SMIMissing`; its log now says which of the two it found. The agent reads the bus once, when it starts; if a node gets an NVIDIA GPU later, delete its agent Pod so that a new one reads the bus. Where `binDir` or `libDirs` exist only on the nodes with NVIDIA GPUs, `spec.agent.nodeSelector` is still needed: an agent Pod does not start on a node that lacks a directory it mounts. See [NVIDIA host tooling](docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset). Checked in unit tests and on a kind cluster without NVIDIA GPUs. Run once on an EKS cluster with one NVIDIA T4: without `nvidia-smi`, the agent started on the CPU node and refused to start on the T4 node.

- On a node matched to its cloud instance, an incident whose ladder has no `ReplaceNode` or `RecycleNode` step now waits for the cloud provider before its `Cordon`, `Drain` or `EvictGPUWorkload` step as one with such a step does: before the step's approval is requested, with the reason in `kubeneuronctl incidents show` and an audit row, and with the notification above. Before, such a step was refused only when it was to start, after its approval if it needed one, and only the controller log and a metric said why. An approval round already open for a step that waits for a reason a person has to act on is now withdrawn, with the reason in the notification unless the incident is simulated: approve or reject of it is answered `409` `already-decided` with the decision `withdrawn`, and when the step can run, KubeNeuron requests a new approval if the step still needs one. A decision recorded before the withdrawal stands. Checked in unit tests; it has not run on a live cluster.

- An incident that goes to a person (`NEEDS_HUMAN`) because the same problem keeps coming back on its target now says "The same problem (<class>) keeps coming back on <node>, so KubeNeuron handed it to a person." in its audit trail and its notification where KubeNeuron would not have repaired it, because its class is only observed, such as `agent-down`, or its playbook only observes or is missing; other such incidents still say "…so KubeNeuron stopped automatic repair for it." Checked in unit tests; it has not run on a live cluster.

- The API now rejects a `GPUSignalMapping` with entries in `labels`, or whose `source` is not `xid` with `xidCodes`, `alertmanager` with `alertName` or `fault` with `faults`. Before, such a mapping was accepted, and the operator's compile refused it: the installation it names published no new configuration until the mapping was corrected or removed. Before you upgrade, fix or delete such mappings. One that is still stored after the upgrade stays stored. On Kubernetes 1.30 or newer it accepts changes of its metadata and status and is refused at the next change of its spec; seen on Kubernetes 1.33. On Kubernetes 1.29 every write to it is refused until it follows the rules, including the operator's status updates, so its status no longer changes; it can still be corrected in one change or deleted; seen on Kubernetes 1.29. Checked against the API servers of kind clusters; it has not run on a live cluster. The old behaviour was present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code.

- The API now rejects a `GPUMaintenanceWindow` with `pauseAutomation: false`. Before, such a window was accepted, and the operator's compile refused it: the installation it names published no new configuration until the window was corrected or removed. Before you upgrade, set `pauseAutomation: true` in such windows or delete them. One that is still stored after the upgrade stays stored. On Kubernetes 1.30 or newer it accepts changes of its metadata and status, and a change of its spec is refused unless it sets `true`; seen on Kubernetes 1.33. On Kubernetes 1.29 every write to it is refused until it is corrected, including the operator's status updates, so its status no longer changes; it can still be corrected in one change or deleted; seen on Kubernetes 1.29. Checked against the API servers of kind clusters; it has not run on a live cluster. The old behaviour was present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code.

- A runtime profile's `allowedActions` list now limits every repair step on the nodes the profile selects, not only a GPU reset. A playbook starts only when the list has an entry, at scope `node`, with the action each of its steps needs: Cordon needs `quarantine-node`; Drain and EvictGPUWorkload need `evacuate-workloads`; QuiesceAcceleratorStack needs `restart-runtime`; Reboot needs `reboot-node`; RecycleNode and ReplaceNode need `replace-node`. In an installation where the controller loads playbook files written by hand (not managed by the operator), `agent.driver_reload` needs `restart-runtime`, and `agent.driver_reinstall` and `agent.run_script` need `reboot-node`; a script step is treated like a reboot because no profile action describes a script. Before, these steps ran whatever the list said, also with an empty list, although the field's description (`kubectl explain`) called an empty list observation-only. After an upgrade, an incident on a node whose profile lacks an entry that a step of its playbook needs goes to a person before the first step, also when a next playbook is configured, unless the playbook resets a GPU that the node's fresh report says cannot be reset (see Changed), and the node is not cordoned or drained by this incident; the handover names the profile and the entry to add. A profile with `allowedActions: []`, like the demo profile in docs/accelerator-runtime-profiles.md, is such a profile, and so is one with only a `reset-device` entry. Before you upgrade, add to each profile the entries for the steps you want KubeNeuron to run; docs/accelerator-runtime-profiles.md has the table and an example with the entries the shipped playbooks need. Nodes that no profile selects, installations with no profile and dry-run incidents are unchanged. The old behaviour was present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The Helm chart's `serviceAccount.name` now names only the operator's ServiceAccount and the subjects of the bindings that point to it. The operator's Roles, ClusterRoles and bindings are named `kubeneuron-operator` and `kubeneuron-operator-*` whatever the value. Before, the value named them too, in the charts of v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The commands that the operator prints in its messages name the ServiceAccount its Deployment runs as: the chart and the install manifest pass that name to the operator. An operator Deployment that does not pass the name prints `kubeneuron-operator`. With the default value the chart renders the same objects as before. An upgrade of a release installed with another value creates the `kubeneuron-operator` and `kubeneuron-operator-*` Roles, ClusterRoles and bindings and deletes those named after the value; read from the charts; seen on a kind cluster with `helm upgrade` from a pre-release chart, without operator images. A binding you made yourself to one of the deleted ClusterRoles must be made again to the one named `kubeneuron-operator` or `kubeneuron-operator-*`. Checked by rendering the chart in CI and in unit tests; the operator has not run with it on a live cluster.

- The pre-delete Job `kubeneuron-operator-uninstall-check` of the Helm chart and its Pod now carry the chart's standard labels and `additionalLabels`, with `app.kubernetes.io/component: uninstall-check`. Before, they carried none. The CRDs in the chart's `crds/` directory carry none, as before. Checked by rendering the chart in CI.

- Text from a cloud provider, Kubernetes or an agent in an incident's audit trail (an error behind a failed step, a handover, a held replacement or a held recovery, and a step's output) is left out of ordinary reads, with the exceptions listed in docs/data-and-privacy.md. Such text can name a cloud account, a role, a provider ID, a node address or a GPU serial. Each record keeps KubeNeuron's own sentence as its result and that text as a separate detail. The panel, `GET /api/v1/incidents/{id}` and `kubeneuronctl incidents show` leave the detail out. They also leave out the result of a record written by an earlier release whose result can be that text, including step-end and recovery-hold records, and read the recovery availability only from the records they send. They say where they left something out. A reason the controller writes when it holds a recovery or a replacement is its own sentence; the controller log keeps the error behind it. `GET /api/v1/incidents/{id}/diagnostics` and `kubeneuronctl incidents show <id> --details` send the detail to the operator API token and to a Kubernetes token whose RBAC grants `get` on the new subresource `kubeneurons/diagnostics`; a panel session is refused with `403`, see [operations](docs/operations.md#tokens). Before, anyone who could read an incident, including every panel session, read that text. The text stays in the workflow store and its backups. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; that the store keeps the detail as written is also checked on SQLite and PostgreSQL stores; it has not run on a live cluster.

- The controller leaves the SSH and BMC addresses of a bare-metal node out of `GET /api/v1/nodes`, `GET /api/v1/nodes/{node}` and the snapshots in readiness answers, previews and simulations. Before, any reader of the operator API, including every panel session, got them. The node records in the store and its backups keep them. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests, with a SQLite store; it has not run on a live cluster.

- When a remediation intelligence operation, an incident decision, resolve, acknowledge, settle or a backup download fails, the API keeps the HTTP status. If the error is one of KubeNeuron's own refusal sentences, callers see it, for example what is wrong with the request. For other errors the controller returns a fixed message and logs the underlying error. Failed impact previews and the published-configuration error in `GET /api/v1/runtime-config` also use fixed messages. Previously, the operations routes returned the text of any failure except not-found, including errors from the workflow store or a library. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The published-configuration error is in v1.0.0-rc.2 only. Other operator API routes can still return underlying error text. Checked in unit tests. This change has not run on a live cluster.

- When GPU-stack restoration stalls, the controller logs the cause and sends the node name, consequence and next step to the configured notification destinations. The generic webhook also filters stored replacement reasons on event and approval requests, including retries. Previously, the stuck-restoration alert sent the agent or Kubernetes failure cause to Slack, PagerDuty and the webhook. The webhook also received incident records with replacement reasons that could contain error text. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in notification and controller tests with local HTTP receivers. This change has not run on a live cluster. Delivery to Slack, PagerDuty or a real webhook receiver was not tested.

- When a failed check pauses or rolls back an autonomy plan, the controller records which check failed and logs the underlying error. Previously the rollout and operational-audit reads returned the error text from the failed check. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Both reads now withhold older reasons when their origin is unclear: the record's actor is `system`, the name the controller itself uses, or is empty. A Kubernetes identity, or a single sign-on identity without an email, named `system` is recorded the same way. An operator can still read the original in the workflow store or a backup containing the record. New transitions preserve operator-entered reasons. Checked in unit tests on SQLite and PostgreSQL. This change has not run on a live cluster.

- In the Events and conditions listed here, and in the SQLite controller's termination message, KubeNeuron now writes its own sentence and logs the underlying error. The operator's `ReconcileFailed` Event, the `Ready` condition and the conditions of the other configuration objects name the step that failed; the operator log keeps the error from Kubernetes, an admission webhook or the TLS material. Configuration objects other than the one that does not compile say that the installation's configuration did not compile and point to its `ConfigurationValid` condition; `ConfigurationValid` still shows the compile error of the installation's own configuration, which can quote a parser's message about a value in those objects; the `ConfigurationInvalid` Event, which is in the `default` namespace, carries a fixed sentence that points to `ConfigurationValid` and to `kubectl describe kubeneuron`. The SQLite controller's termination message, when its store does not open, is a fixed sentence or, for a volume too small, the sizes; the `Ready` condition repeats only those and points to `kubectl describe pod` for a message an earlier release wrote. The agent's accelerator report names the DCGM probe or adapter step that failed and logs its output; reports an earlier agent stored are read the same way. `/metrics` answers a failed collector with a fixed `500`, the controller answers a request body it cannot read with a fixed `400`, and the Slack and PagerDuty retry and dead-letter log lines carry only the HTTP status code for an answer with an error status, and for a request that got no answer the Go library's error text, with the endpoint's URL cut to its scheme and host; the generic webhook's line still carries the status line the receiver sent. Before, these places carried the underlying text, which can name nodes, cloud resources or devices; Events written by earlier releases stay until Kubernetes deletes them. See docs/data-and-privacy.md. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- Playbook validation refuses a step param whose name starts with `kubeneuron.`; that prefix is reserved for the controller. On an upgrade, a playbook applied on v1.0.0-rc.1 or v1.0.0-rc.2 with such a param makes the configuration refused: the installation reports `ConfigurationValid=False` with the step and the param, and the earlier controller keeps running until the param is renamed; a controller that reads playbook files itself does not start. Read from the code. Rename such params before upgrading, see docs/upgrade.md. Checked in unit tests; it has not run on a live cluster.

- The panel no longer keeps a pasted token in the browser. When you sign in with a token, the controller exchanges it for a session on its side, and the browser holds only a session cookie that page scripts cannot read. A session opened with the static token lasts up to 12 hours and closes when the token in the Secret is changed. A session opened with a Kubernetes token lasts 1 hour, then the panel asks you to sign in again; the controller does not keep the Kubernetes token. Kubernetes access rights are checked on every request, as before, with the groups your token had when you signed in. Until the session ends, it does not see that the token itself expired or was revoked, or that your groups changed after you signed in. A session does not open the actions that require a group: extended diagnostics and approvals that require a group no longer work in the panel after a token sign-in; run them with `kubeneuronctl` and your token. A tab that still holds a token from the earlier panel exchanges it once and erases it; you do not need to sign out. The panel's responses now carry a Content-Security-Policy and related headers that tell the browser to run only the panel's own script, to apply only the panel's own stylesheet, to send requests only to the panel's own address and not to show the panel inside a frame of another page. Session cookies of password and SSO sign-ins are now `SameSite=Strict`. Checked in unit tests and in a test of the panel's script. Seen on a kind cluster in dry-run mode, in headless Chrome with these headers: signed in with a password, with the static token and with a Kubernetes service account token, each approved and resolved an incident in the panel, was answered with the `kubeneuronctl` command when it asked for an Extended health check, and the browser reported no policy violation. Single sign-on after the provider's redirect: checked in unit tests and in headless Chrome against a test server with a stand-in provider on another site; the panel showed the signed-in session. The page carries no style attributes: checked in unit tests, and seen in headless Chrome against a test server: every element on each view had the same computed style as with style attributes, apart from timed error notices and the phase of one animation, and the browser reported no policy violation. It has not run on a live cluster.

- The Overview of the web panel shows the GPUs of a node whose agent has not reported in the last three minutes, or whose agent the controller says does not start, in grey with "last known: the agent has not reported since <time>" under them: they are the last inventory that agent sent, not the current state. "GPUs watched" counts only the GPUs of nodes with a live agent, with "+N last known" under it, the header says how many of all GPUs are last known, and the Fleet page marks their count "(last known)". Before, those GPUs were green and counted as watched; present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The panel now takes an agent as live, for its heartbeat dot and "agents healthy" too, while it reported within three minutes instead of two, the bound by which `kubeneuronctl status` counts reporting nodes. The controller decides this and gives it in the node list, `GET /api/v1/nodes`, as `agent_reporting`, so the panel does not compare the last report with the browser's clock. The two numbers can still differ for a node whose agent the controller says does not start while its last report is recent. Checked in unit tests; it has not run on a live cluster.

- An incident whose playbook has a step that runs through the agent (a GPU reset, a reboot, an idle check, a diagnostic) no longer runs that step on a node whose agent does not start because it could not find nvidia-smi in the host tooling (exit code 78). The incident waits before the step, and its audit trail says so (`agent-start-held`) with the time when it goes to a person. Once the agent's Pod has not been ready for 15 minutes and the kubelet has restarted the agent at least three times, the incident goes to a person (`NEEDS_HUMAN`) and does not move on to the next playbook: a replacement node from the same image would have the same host tooling. Before the first step nothing is cordoned or drained by the incident, so the node may stay schedulable with its fault until a person acts, and the hand-over says so; at a later step, also an approved one, the hand-over says what the incident's earlier steps did to the node. The hand-over gives the cause, since when the agent has not started, what to check and how to see the agent's Pod. Before, the playbook's steps ran, and an agent step that the agent could not run failed or was held and the ladder moved on; present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The global pause and a node's pause hold the incident first, and so does a maintenance window before an approval is asked. A playbook without agent steps, a dry-run incident, code 79, and a node whose agent Pods the controller cannot read, or which has none or two of them, are handled as before. The metric `kubeneuron_destructive_steps_deferred_total` has the new reason `agent_not_started`. Checked in unit tests. Also seen once on a kind cluster without NVIDIA GPUs, with an agent whose host tooling had no nvidia-smi and an NVIDIA GPU made up on the PCI bus it reads: before the first step of a playbook with a reboot step, the incident waited and then went to a person 15 minutes after the agent's Pod became not ready, and the node was not cordoned. It has not run on a live cluster.

- The controller now bounds the text of an event from a node's agent when it takes the event: the raw line to 1024 bytes, each fault attribute to 512 bytes, the fault source and code to 128 bytes each. A longer text is cut to that length and `…` is added after it. One event keeps at most 32 attributes; an attribute whose name is longer than 64 bytes is left out and counted, not cut. A GPU UUID or PCI address longer than 128 bytes is not cut, since a cut one could name another GPU: the controller takes the event as one without it. In a fault event, the attribute `identifiers_dropped` names the identifiers left out (`gpu_uuid`, `pci_addr`) and the attribute `attributes_dropped` counts the attributes left out; the audit trail shows them as `attr_identifiers_dropped` and `attr_attributes_dropped`. The controller adds these two; they do not count towards the 32. An XID event has no attributes, so an identifier left out of it is not marked. An attribute of either name that the agent sends is left out and counted. An event ID longer than 128 bytes is replaced by its SHA-256 digest, so a resent event is still recognised. The event archive, the evidence in the audit trail of the incident that the event opens, and the incident's target, which the webhook and PagerDuty notifications carry, keep the bounded event. Before, each of them kept the text as the agent sent it, up to the 1 MiB limit of the request. The controller cuts such an event; it does not refuse it, so the agents of earlier releases keep reporting. Events stored before the upgrade are kept as they were. Checked in unit tests; it has not run on a live cluster.

- A fault class named in configuration may now contain only letters, digits, `-`, `_` and `.`, start with a letter or a digit and be at most 63 characters long. This applies to `spec.match.class` of a `GPURemediationPolicy`, `spec.class` of a `GPUSignalMapping`, `spec.safety.checkpointCoordination.skipClasses` and the same fields of the controller configuration file. The class of a simulation and of a manual signal follows the same rule (see Security). All built-in classes and the shipped policy packs follow the rule. Classes are compared exactly: `XID-79` and `xid-79` are two classes. **Before upgrading:** if one of your own policies or signal mappings, or `skipClasses` of your `KubeNeuron`, names a class outside the rule, the operator of this release stops publishing configuration and does not update the controller or the agents: they keep running the previous version with the configuration they had, until the class is renamed. The `KubeNeuron` says `ConfigurationValid` `False` with the object, the field and the class. Rename such a class before you upgrade. Checked in unit tests. On Kubernetes 1.29 a change of the metadata or of the spec of such an object is refused until its class follows the rule; the operator's status updates are accepted, and the object can still be corrected in one change or deleted. Seen on a kind cluster with Kubernetes 1.29. To list the classes you use: `kubectl get gpuremediationpolicies -o custom-columns=POLICY:.metadata.name,CLASS:.spec.match.class`, `kubectl get gpusignalmappings -o custom-columns=MAPPING:.metadata.name,CLASS:.spec.class` and `kubectl get kubeneurons -o custom-columns=NAME:.metadata.name,SKIPCLASSES:.spec.safety.checkpointCoordination.skipClasses` ([Class names](docs/playbook-authoring.md#class-names)). Seen on a kind cluster with Kubernetes 1.33: the new CRDs applied over stored objects with a class outside the rule, a write that left the class unchanged was accepted, a new or changed class outside the rule was refused and one with upper-case letters accepted, and the two commands for policies and signal mappings listed the classes. The `kubeneurons` command was run on kind clusters with Kubernetes 1.29 and 1.33 and listed the skip classes of each `KubeNeuron`. It has not run on a live cluster.

- The password sign-in, `POST /api/v1/login`, now refuses a body that has anything other than white space after its JSON object: it answers 400 with `sign-in request has data after its JSON body` and issues no session. Before, it read the first JSON object and ignored what followed it. A body past 4 KiB is now refused with 413 even when its JSON object ends before the limit. The web panel sends one JSON object and signs in as before. The earlier behaviour is in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The token sign-in of the panel, `POST /api/v1/session/token`, new in this release, follows the same rules with a limit of 16 KiB. It takes only `token`. Checked in unit tests; it has not run on a live cluster.

- For each controller and agent series that the GPU metrics catalog lists, the help text that `/metrics` serves and the series' line in the catalog (`config/gpu-metrics/catalog.yaml` and its reference page) are now one text; where the two differed, the more precise wording was kept, and for two series the two were merged. Two texts of the shipped Grafana dashboards said more or less than their series count, and now say what is counted: the panel of evicted workloads counts only the evictions of an `evict_gpu_workload` step, not every workload evicted ahead of a destructive step, and the panel of impact previews also counts the previews an operator recomputed. The two dashboard texts are in v1.0.0-rc.1 and v1.0.0-rc.2. No metric name, label or bucket changed, so no query needs a change. Checked in unit tests.

- When Azure Resource Manager refuses the read of the controller's permissions on an AKS agent pool for lack of authorization, the pool's row in `kubeneuronctl pools` and the held recovery now say what to do: grant `Microsoft.Authorization/permissions/read` to the identity KubeNeuron uses, or check that it is the identity you expect. Azure's error code stays in the reason, as before; its message stays in the controller log. A read that fails with another code, or gets no answer, gets no such advice. v1.0.0-rc.1 and v1.0.0-rc.2 give no action there, read from their code. Checked in unit tests; it has not run on a live cluster.

- `kubeneuronctl` now refuses inputs it used to ignore silently: `--tenant`, `--cluster`, `--cursor` or `--limit` with `runtime-contracts coverage <node>` (they apply to the fleet list only); `autonomy create --actor` when the plan file names a different actor (before, the file's actor was used); and a negative `--round` with `incidents impact`, `approve` or `reject`.

- `POST /api/v1/incidents` now refuses with `400`: a `gpu_index` without `gpu_uuid` (before, it opened an incident for the whole node); a `gpu_index` that is not the index of the GPU the UUID names; a `gpu_uuid` that is not among the GPUs the node's agent reported, which includes a node whose agent has not registered, the UUID of a MIG instance and the ID of an AWS Neuron device such as `neuron0` (no step aimed at one GPU ever acted on a MIG instance or on a Neuron device: use the UUID of the GPU, or open the incident for the whole node); and a `gpu_uuid` on a node that is not in the inventory. `kubeneuronctl remediate` refuses `--gpu` without `--gpu-uuid`. Send the UUID, with or without its index, or neither for the whole node. An incident opened before the upgrade with a UUID and an index that is not that GPU's has its idle check, wait and quiesce steps refused before they start, and the GPU is left as it was: resolve that incident once the refused step has ended, and open a new one with the UUID.

- The operator API now refuses with `400` requests that it used to take without a check: `POST /api/v1/incidents` for a name that is not a node of the cluster, or for a node that is gone from it (before, it opened an incident for any well-formed node name); `POST /api/v1/simulations` and `POST /api/v1/health-checks` with a `device_id` that is not in any of the node's accelerator reports, or on a node that has no report (before, a simulation with an action came back `blocked`, and a simulation without an action and a health check were not checked); an incident for a GPU whose UUID the node's agent reported more than once; and a negative `resource_version` or `park_epoch` on every request that takes one (before, a negative value meant no check). `device_id` is also read without the spaces around it. The agents' event endpoint refuses a `gpu_index` below -1: no released agent sets one itself, and it could come only from a vendor tool that printed a negative index. The commands of `kubeneuronctl` that send these requests get the same refusals, `--resource-version` with a negative value among them; the CLI itself refuses a negative `--round`, and `runtime-qualifications observe` a negative `--resource-version`, before anything is sent. The quickstart of earlier releases opened its demo incident for `quickstart-demo`, a node that does not exist; that command now gets this `400`, and the quickstart uses a node of the cluster. Covered by tests, not run on a live cluster.

- Readiness, simulations and health checks for a node of the cluster that has no registered agent and advertises no accelerator resource used to answer `404`. They now return a record that says what can be judged without an agent: readiness and a Passive health check come back with decision `Unknown` and reason `SnapshotIncomplete`, the health check as `completed`; a Quick or Extended health check comes back `blocked`; a simulation with an action is recorded `blocked`; and no action is queued. A name that is not a node of the cluster still gets `404` on these routes. Present in v1.0.0-rc.2, read from its code. Covered by tests, not run on a live cluster.

- The operator API now refuses with `400` more requests that it used to take: a `POST /api/v1/login` body with a field other than `username` and `password`; in `GET /api/v1/incidents?state=`, a state that is not an incident state, or an empty item as in `OPEN,` (before, it matched nothing); in the `state` filter of the lists of candidates, previews, health checks, simulations, autonomy plans and runtime contract qualifications, a state the list does not hold (before, an empty page); in `GET /api/v1/targets?port=`, a number outside 1–65535 (before, it was written into every target as sent); and body fields that a route does not read: `reason`, `park_epoch` and `impact_digest` on the recompute of an impact preview, `park_epoch` and `impact_digest` on `POST /api/v1/pause`, `role` and `reason` on attaching a simulation to an autonomy plan, `simulation_id` on the approval of a plan, and `role` and `simulation_id` on a plan's pause, resume and rollback. `actor` is still taken on each of these routes. No released `kubeneuronctl` or panel sends the refused body fields. `kubeneuronctl incidents --state` and `kubeneuronctl runtime-qualifications list --state` pass their value on, so a state that is not known gets the same refusal there. Covered by tests, not run on a live cluster.

- List filters are read more loosely: a state in a `state` filter matches in any letter case and with spaces around it, and `node`, `tenant`, `cluster` and the filters of `GET /api/v1/audit-events` are read without the spaces around them.

- A health check or a simulation created without `tenant` or `cluster` now takes them from the node's `kubeneuron.io/tenant` and `kubeneuron.io/cluster` labels, so a list filtered by tenant or cluster finds it. Before, they were stored empty. Records created before the upgrade are not changed. A node without these labels still gets them empty.

- With the static operator token, `POST /api/v1/pause` with `?actor=` and a body that has no `actor` is now taken with the actor of the query string; before, it was refused with `400`.
- The controller now reads ResourceClaims. Its ClusterRole `kubeneuron-controller-base` has a new rule, `get` on `resourceclaims` in `resource.k8s.io`: the controller may read any ResourceClaim in any namespace, in every installation, whether or not a DRA feature is on. It reads them only to decide whether a pod holds a GPU: for a pod on the incident's node that references a claim and is not already counted as a GPU workload, it reads the claim to see which DRA driver allocated its devices. Four things do this: the `EvictGPUWorkload` step; the impact preview, each time an incident stops for approval, whatever step is waiting, and on a recompute request; the checkpoint advisory, when it is on, each time an incident stops for approval before an `EvictGPUWorkload` step; and a dry run of that step with checkpoint coordination on. So with the impact preview on (the default), claims are read also where no playbook has an `EvictGPUWorkload` step. The API reference of v1.0.0-rc.1 and v1.0.0-rc.2 said "No ResourceClaim object is ever read and nothing in the group is written". This release reads them in those four places; nothing in the group is written, and DRA discovery still reads no claim. The operator's own role is unchanged.
- A Quick or Extended health check asked for a node that a `GPUNodeConfig` pauses is now `blocked` with the reason `HealthCheckNodePaused` and the explanation `Quick and Extended health checks do not run on node <node> while a GPUNodeConfig pauses it. A Passive check still works. To run this check, set paused: false in that GPUNodeConfig or delete it`, unless automation is paused or dry-run is on: those are reported first, as `HealthCheckPaused` and `HealthCheckDryRun`. Before, it was blocked with `MaintenanceWindowClosed` and no explanation. A check that was queued before the pause and that the agent has not received is now `cancelled` with the outcome `This check was cancelled before the agent received it: ` followed by the same explanation; before, the agent was given it. A check the agent already holds is not stopped; its result is recorded when the agent answers. If its lease ends first, it is not given again and ends at its deadline with `The controller issued this check but received no result before the deadline. See the agent's log on the node`. `MaintenanceWindowClosed` stays the reason for a closed maintenance window, and readiness and the other requests for a paused node still report it.
- Docs: the recovery-modes table said that under an `Approval` policy each step that stops work waits for a named person. KubeNeuron asks a person only for a step with `approval: required`, a node-level action, recycling or replacing the node, and, where the policy adds the replacement node first, the first cordon, drain or GPU workload eviction before the replacement, unless the playbook recycles the node in between; any other step, such as a cordon, a drain or a GPU workload eviction without `approval: required`, runs without one. The table now says so; the behaviour is unchanged. Present in the docs of v1.0.0-rc.1 and v1.0.0-rc.2.
- The period that applies to `spec.workflowStore.retention` is never shorter than `spec.safety.flapWindow` and the longest `cooldown` of your playbooks. Where you set a shorter period, incidents with their audit entries, and the events, are kept for the longer one. The controller reads the resolved incidents of that time back at start to rebuild cooldowns and the flap count; a shorter period would delete them before they are read. A raise is shown: `kubeneuronctl status` and `GET /api/v1/store-retention` give the period that applies and what raised it, and the controller logs a `WARN` line `store retention raised to the history floor`. To get the shorter period back, lower the value that raised it. Checked in unit tests; it has not run on a cluster.
- Notifications have a new kind, `config_not_loaded`, sent when the controller has failed to load its configuration files on two polls in a row (see Fixed). The webhook body is `{"version":1,"kind":"config_not_loaded","message"}`; PagerDuty gets it at `warning` with `dedup_key` `config-not-loaded` and it is not resolved automatically. `GET /api/v1/runtime-config` has the new field `reload_failed_at`, present only after two polls in a row have failed, until the files load.
- A failed `Uncordon` step no longer carries the API server's answer. Before, the step's audit entry was `FAILED: ` followed by the error the API server returned, which can be an admission policy's own message, and the escalation's audit entry and notice carried the same error after `step <step> failed: `. Now each carries one of two fixed sentences in its place: `the node could not be uncordoned and stays cordoned` when the API server refused the change, or `the uncordon of the node was not confirmed; the node may still be cordoned` in every other case, for example when the API server gave no answer or the Node could not be read. The API server's answer is in the controller log, in the `err` field of the line `releasing this incident's cordon failed`. As before, the step is not repeated: the incident escalates to the next playbook of its ladder (in the baseline pack drain-and-reset, then reboot, then rma), or goes to `NEEDS_HUMAN` at the end of the ladder. The cloud playbooks that `install.sh` sets up, and the examples in `config/cloud-policies` and `configs/cloud-playbooks`, have no `Uncordon` step; this concerns the baseline playbooks and your own. Read from the code.
- The cordon janitor logs a refusal by the API server once per controller start or change of leader, not on every pass. Before, when the API server refused a change to the annotations of a Node with HTTP 403, the WARN lines `recording a held cordon failed, will retry`, `recording a cordon kept for an unknown incident failed, will retry` and `clearing the cordon bookkeeping of uncordoned nodes failed, will retry` (the first in v1.0.0-rc.1 and v1.0.0-rc.2, the other two in v1.0.0-rc.2) were written on every pass. Now the first two are written once per controller start or change of leader for each node and hold, and in place of the third a new line, `clearing the cordon bookkeeping of a node a human uncordoned failed, will retry`, is written once per node per controller start or change of leader. This holds for HTTP 403 and for a conflict or an invalid object (HTTP 409 or 422) that remains after four attempts. The API server's answer is in the `err` field. A pass that fails with any other error, such as a timeout or an HTTP 5xx answer, is logged on every pass, as before, the third with its old line, and the janitor still tries again on every pass. Read from the code.
- After a refusal by the API server (HTTP 403, or a conflict or an invalid object (HTTP 409 or 422) that remains after four attempts), the WARN lines `removing an abandoned successor failed; retrying` and `could not release an ended interruption's cordon` are written once per node and incident per controller start or change of leader. Before, in v1.0.0-rc.1 and v1.0.0-rc.2, they were written on every pass. A pass that fails with any other error, such as a timeout or an HTTP 5xx answer, is logged on every pass, as before. KubeNeuron still tries again on every pass. Read from the code.
- A refusal by the API server of a change for the degraded taint is logged once per node per controller start or change of leader, not each time the change is tried. Before, when the API server refused the change with HTTP 403, or, for the first four lines, with a conflict or an invalid object (HTTP 409 or 422) that remained after four attempts, these WARN lines were written each time KubeNeuron tried the change, the first two at a change of an incident and the others on every pass of the janitor or after a taint was set: `removing the degraded taint failed; the janitor will retry`, `marking a node degraded failed; the janitor will retry`, `marking a node degraded failed, will retry` and `removing a degraded taint failed, will retry` (v1.0.0-rc.1 and v1.0.0-rc.2), and `recording a degraded taint kept for an unknown incident failed, will retry`, `recording the incident behind a degraded taint failed, will retry`, `recording the incidents behind a degraded taint failed, will retry` and `clearing the records of degraded taints removed by hand failed, will retry` (v1.0.0-rc.2). Now each is written once per node per controller start or change of leader, and in place of the last a new line, `clearing the records of a degraded taint removed by hand failed, will retry`, is written for the node that was refused; a refused node no longer stops the clearing for the other nodes in that pass. This holds for HTTP 403 and for a conflict or an invalid object (HTTP 409 or 422) that remains after four attempts. The API server's answer is in the `err` field. Any other error, such as a timeout or an HTTP 5xx answer, is logged each time, as before, the last with its old line. KubeNeuron still tries again on later passes, as before. Read from the code.
- A failed Quick or Extended health check can now name the DCGM test that failed in its outcome, in `kubeneuronctl health-check show` and `list` and in the panel's health-check row. When the only failure is DCGM's software test reporting that persistence mode is disabled, the outcome says so. A completed health check says that the DCGM tests that ran passed, where the agent read that result. The agent now runs the diagnostic with `-j` where the client's `diag` help lists `--json`, so the restricted raw evidence it keeps is dcgmi's JSON output, not its table; the JSON can include the GPU's serial number, which the table did not. With an agent of an earlier version, a DCGM client whose `diag` help does not list `--json`, output the agent cannot read, or a result in which the agent read no failed test, the outcome is as before. Checked in unit tests and on a kind cluster with a test double of dcgmi. On AKS and GKE clusters with one NVIDIA T4 and a DCGM 4.5 client, with persistence mode off, a Quick health check was recorded as failed and its outcome named DCGM's software test and persistence mode; with the mode on, on those clusters and on an Amazon EKS cluster with one NVIDIA T4, a Quick health check completed and its outcome said that the DCGM tests that ran passed. The agent ran each of these diagnostics with `-j`.

### Fixed

- `kubeneuronctl` rejects extra arguments on commands that take none. Pasting `kubeneuronctl pause / resume` used to pause automation and report success. It now names the unexpected argument and exits before contacting the controller. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their CLI code. Checked in CLI tests and on a kind cluster with a v1.0.0-rc.2 controller.

- The Alertmanager and vmalert webhooks drop an alert whose node is not in the controller's inventory, because anyone with the webhook token can set the node label of an alert. A node label with spaces around the name of a known node passed this check. The alert could then open an incident for a node that does not exist, and that incident was not joined with the node's own incidents. Such an alert is now dropped like any other alert for an unknown node. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. Checked in unit tests; it has not run on a live cluster.

- When the controller refused a candidate configuration upload that it could not decode, its answer could repeat a value from the upload as it was sent, control characters included. `kubeneuronctl` prints such an answer as it is, so control characters from the upload reached the terminal or the log of whoever sent it. Sending such an upload takes an operator account. The answer now writes each such character as an escape and stays on one line, and so do the answers to other request bodies that the controller cannot decode. For a candidate configuration upload, present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. The answers to a JSON body repeated the key only in builds between v1.0.0-rc.2 and this release, which were not published. Checked in unit tests; it has not run on a live cluster.

- Slack messages now show the reason of a manual resolve and the actor name as plain text. Before, these values went into the message without escaping Slack's formatting characters, so a reason with such characters could show in the channel as a mention or as a link with a different caption, under the name of the KubeNeuron bot. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. Checked in tests on the request the controller sends; no message was sent to a Slack workspace.

- Where the agent reads GPU health from its `nvidia-smi -q` fallback, used when no DCGM client is set or found or a poll of it fails, it took whatever followed `GPU UUID :` as the GPU UUID of its events, also text that is no UUID, such as `[N/A]`. The events of GPUs with the same such text then carried the same GPU UUID. The controller then took a fault of a second such GPU of the same node as another signal of the first one's open incident of the same class and opened no incident for the second GPU. The fallback now takes only a `GPU-…` or `MIG-…` UUID; otherwise an event carries the UUID that the agent's inventory lists for the GPU's index. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. Checked in unit tests; it has not run on a live cluster.

- When the file system that holds the agent's state on a node filled up while the agent recorded an action step, and space was freed later, the agent wrote its next record on the same line as the record that had been cut short. At its next start the agent could not read that line of its action journal and exited with `opening action journal: decode action journal record N`, and the kubelet kept restarting it with the same result until a person repaired the file. The agent now writes each record on a line of its own after a write that failed, and at start reads a line that an earlier version left this way, rewrites the journal with one record per line and logs `recovered action journal lines`. A step that was running when the agent stopped is reported to the controller as outcome unknown and is not run again. Any other line that the agent cannot read still stops it; the error now names the file, the line and a section of docs/troubleshooting.md. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. Checked in unit tests, with writes cut short by a file size limit; it has not run on a live cluster.

- When the agent on one node kept restarting during an update of the agent, for example because it refused to start without a working `nvidia-smi`, the update stopped: the agent DaemonSet replaces at most one unavailable agent at a time, so the agents on the other nodes kept the previous version. The `Ready` condition said only `agent daemonset kubeneuron-agent is not fully available at its current generation`, and install.sh printed the raw conditions as JSON. Seen on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The `Ready` condition now names the node, says whether the update has stopped, and gives the command that shows why, for example: "the agent on node gpu-1 keeps restarting, so the agent update has stopped: 2 of 3 agents run the new version, and the rest still run the previous one. To see why: kubectl -n kube-neuron logs kubeneuron-agent-x7k2p --previous". This condition for a restarting agent was seen once on an EKS cluster with one NVIDIA T4 and once on a GKE cluster with one NVIDIA T4. On an Azure Kubernetes Service (AKS) cluster with one NVIDIA T4, one of two agents ran the new version. The condition named the node whose agent kept restarting, said that the agent update had stopped, and gave the logs command ending in `--previous`. Seen once. An agent that is not ready without restarting is named with `kubectl describe pod`, and more than three nodes are counted. An update with no agent in trouble says it is in progress, except while a new agent Pod is starting: then the condition says that the agent on that node is not ready, and gives the `describe pod` command. Seen on a kind cluster. When the installation does not become Ready in 5 minutes, install.sh prints `ERROR: KubeNeuron did not become Ready in 5 minutes.`, the other conditions that are not True and then the reason from the `Ready` condition, without JSON. The installer timeout output was checked in unit tests. Seen on a kind cluster; it has not run on a live cluster.

- A sign-out request that a page of another site sent without the session cookie cleared that cookie, so the page could sign a person out of the panel in their browser; nobody gained access. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. The controller now refuses such a sign-out as it refuses one with the cookie. Checked in unit tests; it has not run on a live cluster.

- During an update, the operator could report Grafana available while its previous Pod served traffic and the scheduler could not place the new Pod. install.sh then printed "✓ KubeNeuron is Ready." Seen on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The conditions for managed Grafana, metrics store, collector and recording rules evaluator Deployments now wait for the current rollout to finish. When a Pod cannot be scheduled, the condition reports the scheduling problem. Checked in unit tests; it has not run on a live cluster.

- The installation guide and Quickstart piped the installer download to Bash, so the shell could report success when the download failed. The installation guide also checked the API using a local token file that the one-command installer does not create. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their guides. The examples now run the installer only after a successful download and read the API token from the Kubernetes Secret for a one-command installation. On a kind cluster, these commands installed and verified v1.0.0-rc.2. A failed download printed an error and returned a non-zero exit status in an empty directory and in one containing an older installer. Neither attempt ran an installer.

- The upgrade guide now tells readers to use the target release's CLI, reopen the port-forward after the controller Pod is replaced and check the version that answers. In an upgrade from v1.0.0-rc.1 to v1.0.0-rc.2 on a kind cluster with SQLite, the installer reported Ready while v1.0.0-rc.1 still answered. After the upgrade the original panel password still worked. The operations guide now explains how to sign in or change the password when an earlier installer generated it.

- The install guide copied the Alertmanager token under a name the external profile did not mount. Its Grafana password command could return success with an empty result when the Secret was missing. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Both problems were seen on a kind cluster with v1.0.0-rc.2 and read from the v1.0.0-rc.1 guide and profile manifest. The guide now copies the token under the name the profile mounts and reports an error when it cannot read the Grafana password. The Quickstart demo also stops with an error if its controller port-forward is closed.

- The product tour now gives separate commands to pause and resume automation.
  With v1.0.0-rc.2 on a kind cluster, pasting the old combined example paused
  the installation and returned success. The CLI reference and guides now
  show how to inspect an incident's audit, record a reason after checking a
  cloud operation, read nodes with a token for the bound ServiceAccount, and
  export a private CA with a visible error if the Secret or its CA is missing.
  The reference also explains how to check the outcome of a CLI mutation
  before repeating it after a lost response and how to read a diagnostic
  record when the command returns success but the diagnostic is blocked.

- The PostgreSQL restore guide now checks the configured Secret key, the database and schema, the workflow tables and the archive before stopping the operator and controller. A query for lagging sequences also returned zero rows in an unrelated empty database. The upgrade guide now checks the controller Service when only the elected controller Pod is Ready. Seen on a kind cluster with v1.0.0-rc.1 and v1.0.0-rc.2 and an external PostgreSQL database.

- The SQLite restore guide could report success when removal of a stale WAL or shared-memory file failed. It also asked for the restore helper only after stopping the operator and controller, and its backup example used an in-cluster address and a different token variable from the Quickstart. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their guides. The guide now downloads the helper before stopping either Deployment, returns an error if cleanup fails, and shows how to take a backup through the Quickstart's port-forward. The uninstall guide also shows how to download the matching installer. The v1.0.0-rc.1 and v1.0.0-rc.2 installers delete the two token Secrets, panel user list and four controller and agent TLS Secrets by name, even when the user or cert-manager supplied them. Read from their installer code. On a single-node kind cluster with v1.0.0-rc.2 and SQLite, the restored backup contained the original demo incident. In a separate test fixture, failed removal returned a non-zero exit status.

- After `spec.agent.nodeSelector` stopped selecting a node of a running installation, its agent left the node, and `KubeNeuronAgentDown`, whose rule looks back over the last hour, kept firing for that node for about an hour. Each such node opened an `agent-down` incident, and while the alert fired, an incident closed with `kubeneuronctl resolve` opened again within seconds. Seen on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Once the controller has loaded the new selector, such a node opens no `agent-down` incident. Seen once on an EKS cluster with one NVIDIA T4 and once on a GKE cluster with one NVIDIA T4. While the change is taking effect, an alert can still open one; KubeNeuron sends the usual notification, then closes the incident once it sees that the selector excludes the node, and sends the closing notification. Read from the code. The controller logs once per node that it ignores the alert. An open or observed `agent-down` incident on a node that the selector no longer selects is closed by KubeNeuron, which gives the reason in its audit trail and its notification: "KubeNeuron closed this incident: spec.agent.nodeSelector no longer selects this node, so no agent runs on it. To watch this node again, make the selector match its labels". The alert itself still fires for about an hour after the agent left, and still reaches receivers of your own if you route it to them. The description of the alert now says "If spec.agent.nodeSelector no longer selects the node, KubeNeuron opens no incident for it once the controller has loaded the new selector." A node whose agent leaves because of a taint that the agent does not tolerate still opens `agent-down`, as before. The fix and the new description were checked in unit tests and on a kind cluster, and so was the taint case.

- When `spec.agent.nodeSelector` selected a node again while `KubeNeuronAgentDown`, whose rule looks back over the last hour, still fired for that node, the node opened an `agent-down` incident, with an "incident opened" notification, although its new agent was ready. Seen on a kind cluster. Nothing closed such an incident when the agent reported again: an observed `agent-down` incident closed only 24 hours after it last changed. Read from the code. In v1.0.0-rc.1 and v1.0.0-rc.2 too, such an alert opened or added to an `agent-down` incident and nothing closed it when the agent reported again, read from their code. An `agent-down` alert now opens no incident and adds to none when the node's agent registered with the controller after the alert started firing and within the last 5 minutes, and the controller logs once per node that it ignores the alert. An agent that stops reporting registers for the last time before its alert starts firing, so its alert opens `agent-down` as before. KubeNeuron closes an open or observed `agent-down` incident once the node's agent registers again after the incident opened, unless the incident ran a step, and gives the reason in its audit trail and its notification: "KubeNeuron closed this incident: the agent on this node reports again". Such a close counts for flap detection as a quiet close does: once a node's agent has stopped and come back `spec.safety.flapCount` times within `spec.safety.flapWindow`, its next `agent-down` incident is handed to a person. The description of the alert now also says "If the agent still reports to the controller, KubeNeuron opens no incident for it: check that the agent's metrics reach the metrics store." Checked in unit tests. Seen on a kind cluster: a node that `spec.agent.nodeSelector` selected again opened no incident while the alert still fired, and KubeNeuron closed the `agent-down` incident of a node whose agent came back, with that reason. Seen once on an EKS cluster with one NVIDIA T4 and once on a GKE cluster with one NVIDIA T4: when the selector selected the node again, its agent returned while the alert still fired and no agent-down incident opened. The flap count of such closes and the exception for an incident that ran a step were checked in unit tests only.

- Where `spec.agent.nodeSelector` did not select a node that advertises NVIDIA GPUs and the agents saw no GPU, the `GPUVisibility` condition and the GPU inventory line of `kubeneuronctl status` counted that node among the nodes whose agents see none, with reason `RuntimeDidNotExposeGPUs` and advice about the NVIDIA container runtime, although no agent runs on it. Seen on a kind cluster. Present in v1.0.0-rc.2, read from its code. Such a node is now left out of that count, and `kubeneuronctl status` and the overview of the panel say on a line of their own: "1 node with GPUs is outside spec.agent.nodeSelector: no agent runs on it and KubeNeuron does not watch it". Where the selector selects no node with NVIDIA GPUs, `GPUVisibility` says `NoGPUsReported`, or `AwaitingGPUAgents` while no agent reports, and the GPU inventory line says the same in its words. Checked in unit tests and on a kind cluster. The line of `kubeneuronctl status` about a node outside the selector was seen once on an AKS cluster with one NVIDIA T4 and once on a GKE cluster with one NVIDIA T4.

- The panel counted nodes outside `spec.agent.nodeSelector` as unhealthy agents: the agents healthy tile of the Overview and the heartbeat dot on their cards were red, although no agent is meant to run there. Seen on a kind cluster. Present in v1.0.0-rc.2, read from its code. Once their heartbeat is stale, the Overview now leaves them out of both numbers of that tile and shows a grey heartbeat dot with the caption "no agent: outside spec.agent.nodeSelector" on their cards. Checked in unit tests. Seen on a kind cluster: the excluded node stayed green and counted while its heartbeat was fresh, turned grey and left both counts when its heartbeat grew stale, and returned to green and counted when selected again. It has not run on a live cluster.

- Where node-level actions were not allowed, by the operator or because the installation had not enabled them, an incident whose policy names a playbook with a node-level step, such as `RunDiag`, was only observed and did not say why: its audit trail showed `observe` with an empty result, and no notification followed, while the incident still named that playbook. The incident now records the reason on that entry, which `kubeneuronctl incidents show` and the incident drawer of the panel show, and its notification says it once: `Node-level actions are not allowed for this installation, so this step did not run; the incident is only observed.`, followed by what the installation's `NodeLevelActionsAllowed` condition says. The note of any playbook that only observes is recorded and sent the same way. Seen on a kind cluster. The fix was checked in unit tests and on a kind cluster, with both causes; there, only playbooks that fell back to observation were run. It has not run on a live cluster.

- With node-level actions off, an agent on a node that `spec.safety.destructiveExecution.nodeSelector` selects logged `controller served an armed answer but this agent runs a non-real GPU driver; staying unarmed` as an ERROR every 30 seconds. It now logs it once, at INFO, and again only after the controller has answered it unarmed. Seen on a kind cluster. The fix was checked in unit tests and on a kind cluster. It has not run on a live cluster.

- Where the operator did not allow node-level actions, or the installation had not enabled them, `kubeneuronctl status` and the panel Overview said so, but readiness did not, and a Quick health check did not stop. While the last report of a node was fresh, readiness gave its earlier explanation and a Quick was queued, then failed with "diagnostic action failed; inspect restricted agent evidence by action ID". Once the report was older than the profile allows, readiness said `Unknown` / `EvidenceStale` and asked you to check the agent log, and a Quick was blocked with that text. Readiness now gives the text of the missing permission, the one `kubeneuronctl status` shows, with required action `allow_node_level_actions` once the report is stale, and a Quick or Extended health check on a node that a profile selects is blocked at once with `RuntimeNotReady` and that text; nothing is queued. A Passive check still completes. Seen on a kind cluster, with both causes. The fix was checked in unit tests of readiness and health-check admission, with a fresh and a stale report, and on a kind cluster; there, an installation that had not enabled node-level actions was seen only with a stale report. With node-level actions enabled, a Quick health check was admitted and completed once on an EKS cluster with one NVIDIA T4.

- A Quick health check on a node that no `AcceleratorRuntimeProfile` selects, or more than one does, and whose last accelerator report is stale, was blocked with `Unknown: EvidenceStale`. Where that report names the profile that selected the node then, the health check now gives the reason and text of readiness there, `ObservedOnly` / `ProfileMismatch` and why. Seen on a kind cluster. The fix was checked in unit tests and on a kind cluster. Where the stale report names no profile, and on a node that has never sent an accelerator report, as a GPU node in an installation without profiles, a Quick or Extended health check does not get `ProfileMismatch`: where no other reason comes first, it is blocked with `Unknown: EvidenceStale` (read from the code).

- While automation was paused, Operations in the panel showed both "Resume" and "⏸ Pause automation". It now shows only "Resume", under "Automation paused", and only "⏸ Pause automation" while automation runs. Seen on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The controls were checked in unit tests and on a kind cluster through a pause and resume. It has not run on a live cluster.

- A Passive health check was judged as a diagnostic, so where a Quick check would be blocked, `kubeneuronctl health-check` printed `"state": "completed"` for the Passive run next to a decision with `"state": "Blocked"`, for example `Blocked: IncidentConflict` on a node with an open incident. A Passive check is no longer judged as a diagnostic, so it no longer gets `Blocked` from the rules for diagnostics; its run carries the readiness of the node. Where readiness itself is `Blocked`, while automation is paused and for a report without a DCGM client, the Passive run still shows `Blocked`. For a Passive check, decision is the readiness of the node when the check ran, not a verdict on the check: a Passive check completes whatever it says. Quick and Extended checks are judged as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests. On a kind cluster, a Passive check requested while paused completed in the panel and its API decision said "Blocked: EmergencyStopActive". It has not run on a live cluster.

- install.sh, run again on an installation of v1.0.0-rc.2, printed `Missing gpuremediationpolicy.kubeneuron.io/<name>-cloud-ecc-dbe-history (pack version 1); preserving deletion.` for a policy that the installation never had, and left the class `ecc-dbe-history` without a policy. Seen in an upgrade rehearsal on a kind cluster from v1.0.0-rc.2. install.sh now adds the policies that the pack of the installation, cloud or bare-metal-alpha, gained since the installation was created, and says `Added <policy>: new in the <pack> pack since this installation was created.` A policy that you deleted stays deleted. install.sh records the revision of the pack in the annotation `kubeneuron.io/policy-pack-revision` of the `KubeNeuron` object; an installation without it, as every installation of v1.0.0-rc.1 and v1.0.0-rc.2 is, is at the first revision. An installation whose policies install.sh did not install gets nothing. Checked with installer tests against a kubectl stand-in; it has not run on a cluster.

- An `Observe` or `OpenTicket` step without a `note` sent the channels a message that was only its internal name, `notify.observe` or `notify.ticket`, before the message that the step was done. Such a step now sends no message of its own; the channels get only "step <name> done". With a `note`, the step still sends the note. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code; there the second message was "step <name>: notify.observe delivered". Checked in unit tests; it has not run on a live cluster.

- Quick and Extended health checks could queue in DryRun or while automation was paused and time out without an explanation. They now return a blocked run with the snapshot field `health_check_stop_reason` and reason `HealthCheckDryRun` or `HealthCheckPaused`. A check that was queued and not yet issued is now cancelled when dispatch stops, with the same reason. The deadline outcome says whether the controller issued the check. Passive checks still read existing evidence. Present in v1.0.0-rc.1 and v1.0.0-rc.2; read from their code. Checked in unit tests; the Quick check also on a kind cluster with a test double of dcgmi. Seen once on an EKS cluster with one NVIDIA T4 for an installation in DryRun; a paused installation, Passive mode and pause/resume were not.

- Readiness and Quick/Extended health checks could advise installing DCGM and setting `spec.agent.hostTooling.dcgmiPath` even when the path was already set and the agent could not mount host tooling. Readiness, health checks and status now explain whether the operator denied node-level actions or the installation needs to enable `spec.safety.nodeLevelActions`, and point to the cloud setup instructions. Where an installation has node-level actions off and `spec.agent.hostTooling` set, as after the operator permission is taken back, they and the `NodeLevelActionsAllowed` condition also say: `If you do not need node-level actions, remove spec.agent.hostTooling instead.` When mounting is allowed and the path is set, the checks advise verifying the binary at that path. The readiness snapshot exposes three optional fields: `host_tooling_disabled`, `node_level_denial` and `dcgmi_path_set`. Checked in unit tests; the texts in `kubeneuronctl status`, `GPUVisibility` and `NodeLevelActionsAllowed` were also seen on a kind cluster. It has not run on a live cluster.

- The summary of install.sh no longer says `✓ KubeNeuron is Ready.` while the OTel Collector, the metrics store, its rules or Grafana, which the operator runs for the installation, are not available. They do not count for the installation's `Ready` condition, and install.sh did not check them: where their Pods could not be scheduled, for example because the nodes had reached their Pod limit, it still ended with `✓ KubeNeuron is Ready.` and status 0. Once the installation is `Ready`, install.sh now waits up to 120 seconds for their conditions `ObservabilityCollectorReady`, `ObservabilityStoreReady`, `ObservabilityRulesReady` and `ObservabilityGrafanaReady`. If any of them is still not available, the summary starts with, for example, `KubeNeuron is Ready; metrics are not: Grafana, metrics store.` A last block names each one with the scheduler's message for a Pod it cannot place, or else the message of its condition. It points to the troubleshooting section on the node Pod limit when the scheduler says `Too many pods`, and gives the commands to see why and to check again later. The exit status stays 0, because detection by the agents and recovery do not depend on these components. A run on an existing installation does the same. When the installation does not become `Ready` within 5 minutes, install.sh now lists, before it fails, up to ten of its Pods that cannot be scheduled, each with the scheduler's message. Present in v1.0.0-rc.1 and v1.0.0-rc.2; this is read from their code. Checked with a test that runs install.sh against a kubectl stand-in; it has not run on a live cluster.

- The web panel no longer marks a GPU node that no AcceleratorRuntimeProfile selects as one that needs attention, as on a default install, which has no profile. The **observed only** card on Readiness stays grey when every ObservedOnly row has just one reason: `ResetUnavailable`, `NoGPUActionAllowed`, or `ProfileMismatch` because no runtime profile selects the node. If any ObservedOnly row has another combination of reasons or no reason code, the card is yellow. Read from the code. **Fleet** now shows the topology of such a node, `unknown` / `refused` or another refusal, in grey with **no runtime profile**, and its reasons in the tooltip; a node that a profile selects and whose topology is refused stays yellow. The panel now reads the topology from the readiness of the node, `GET /api/v1/nodes/{node}/readiness`, which carries it, so each node read while **Fleet** is open also counts a `readiness` decision in `kubeneuron_decision_evaluations_total`. Before, both were yellow. The API and the values it gives are unchanged. Checked in unit tests. The grey card was seen once on an EKS cluster with one NVIDIA T4 and once on a GKE cluster with one NVIDIA T4, each time for `ResetUnavailable` on a node that a profile selects.

- The Overview of the web panel now says when the agents see no GPUs that the nodes show, in the words of `kubeneuronctl status` and the `GPUVisibility` condition, for example "GPU inventory: Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none. …". Before, it showed "0 GPUs watched" and "no GPUs reported" and nothing else. `GET /api/v1/inventory-summary` carries this text as `diagnosticText`. On the Readiness page a stat card is coloured only when its count is not zero, as on the Overview: "0 blocked" and "0 unknown" were red, and "0 observed only" amber. For a node whose agent sees none of the NVIDIA GPUs the node shows, readiness now names the AcceleratorRuntimeProfile that selects it, as `kubeneuronctl runtime-contracts coverage` does: the Profile column of the panel was empty, and readiness filtered by that profile left the node out. Its decision is unchanged. Checked in unit tests and in the panel's tests on API documents; it has not run on a live cluster.

- With a PostgreSQL store, a change of the server CA now rolls the controller as well as the agents. The standby checks the leader's certificate with that CA, which it reads when it starts. `hack/tls-rotate.sh` now waits for the controller as well in a phase that changes the server CA, and completes a phase that rolls the controller while both controller Pods are ready. Checked in unit tests, in the tests of the script and in one server rotation and one client rotation on kind with a PostgreSQL store. The controller exports the expiry of that CA as `kubeneuron_tls_certificate_not_after_seconds` with `certificate="controller-server-ca"`, read when it starts.

- `hack/tls-rotate.sh` kept the old key of a CA reference that a phase moved from another key to the default `ca.crt`: the phase did not complete before its timeout, a rollback refused, and `spec.tls` needed a patch by hand. The phase now removes the key. A new run of a phase already recorded now also checks that the Secrets the phase references are the ones the rotation recorded, and refuses one replaced under the same name; before, it checked them only at the next phase. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in the tests of the script and on kind.

- `hack/tls-emergency-recover.sh` refused valid replacement leaf Secrets when the `openssl` on `PATH` was the one of macOS, which is LibreSSL: it stopped with `server candidate does not validate for <root>-controller.<namespace>.svc under the current server CA`. That `openssl` has no `verify -verify_hostname` and no `x509 -ext`, which the certificate checks use. The script now checks for both before it reads anything, and if they are missing it says that it needs OpenSSL 1.1.1 or later first on `PATH`. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in the tests of the script and with the `openssl` of macOS.

- Readiness of a node blocked with `DriverUnsupported` now says which NVIDIA driver, or which runtime, the agent reports on the node and which one the node's AcceleratorRuntimeProfile names, and what to change: the profile if the node runs the version you want, otherwise the node. Before, it said only `Blocked: DriverUnsupported`. The panel and `kubeneuronctl readiness` show it. Checked in unit tests; it has not run on a live cluster.

- Readiness of a node that an AcceleratorRuntimeProfile selects and whose agent still reports in, but whose last accelerator report is too old, now says when that report was made and what age it is older than, and to check the agent log on the node; a report dated after the controller's clock says to check the node's clock. Before, it said only `Unknown: EvidenceStale`. A preview of a candidate that KubeNeuron refuses because a node has no current evidence now says that the preview cannot say what the candidate changes on that node, and gives the node's readiness with its explanation. Before, it answered `operations: inventory snapshot is incomplete or stale: node <node>: Unknown: EvidenceStale`. Checked in unit tests; it has not run on a live cluster.

- `GpuDoubleBitEccAggregate` no longer cordons the node. The alert fires while the lifetime count of double-bit ECC errors of a GPU is above 4, a record of past errors and not an active fault, and it opened an `ecc-dbe` incident. Outside dry-run both shipped packs cordoned the node at once. After the drain was approved, the baseline pack drained the node and reset the GPU; the cloud pack drained the node and, after a second approval, replaced it. The count persists across resets, so the alert kept firing, and the Alertmanager of the dependency profile repeats it every 4 hours. After each close of the incident, the next repeat opened a new one and cordoned the node again; after the third verified recovery within 24 hours, the next incident went to a person; and a repeat during the 10-minute verification of the baseline pack counted as the error coming back, so the incident moved on to the reboot playbook and from there to RMA. The alert now opens the class `ecc-dbe-history`, which the controller keeps observe only whatever policy binds it: KubeNeuron records the incident, notifies when it opens, runs no step and places no `kubeneuron.io/degraded` taint for it. The notification and `kubeneuronctl incidents show` say what the count is, that KubeNeuron takes no action on the node, and what to do. Repeats join the open incident of the GPU, which resolves once the alert has not repeated for its observation window, 24 hours unless the policy sets `window`. A double-bit error that the GPU reports now, XID 48 or `GpuDoubleBitEccVolatile`, still opens `ecc-dbe`. Present in v1.0.0-rc.1 and v1.0.0-rc.2 where `gpu-rules.yaml` is evaluated, as in the dependency profile, and the alert reaches the KubeNeuron webhook, to which the Alertmanager of the dependency profile routes every `Gpu.*` alert; this is read from their code. Their runbook called the alert not an active fault by itself and did not say that it cordons the node. The operator-managed vmalert does not evaluate the rule. In those versions, route `GpuDoubleBitEccAggregate` to a receiver for people ahead of the route to the KubeNeuron webhook; this relies on Alertmanager taking the first matching route and was not tested. Checked in unit tests; it has not run on a live cluster.

- The circuit breaker of an Automatic policy counted a node of its pool as unhealthy while an incident that `GpuDoubleBitEccAggregate` opened was open on it. Where several nodes of a pool had a GPU with a lifetime count of double-bit ECC errors above 4, the breaker could trip, and from then on each step of that policy waited for a person until the policy was changed. These incidents are now `ecc-dbe-history`, which the breaker does not count; an incident of another class on the node still counts. Present in v1.0.0-rc.1 and v1.0.0-rc.2 where the alert reaches the KubeNeuron webhook, as in the entry above; this is read from their code. Checked in unit tests; it has not run on a live cluster.

- A `recycle_node` step that had recycled its machine could recycle it again, with a cloud provider that can recycle. None of the providers shipped with KubeNeuron can: AWS, GKE and AKS do not run `recycle_node` on any node, so this could not happen with them. With a provider that declares stop/start, for example one added through `pkg/cloud`, when the controller stopped, or the store refused the state change, after the recycle and before the incident left the step, recovery asked for the step again, and the cloud recycled the new machine a second time. With a person's approval, a new approval round asked for it, without saying that the recycle had run; under an Automatic policy, the policy authorised it again and no person was asked. The step now writes its request before it asks the cloud, and the new pin after the recycle names the same step attempt. A recycle recorded by this version is not run again; when KubeNeuron cannot tell whether the cloud acted, because the request is recorded without its result, the incident goes to a person, who checks in the cloud provider whether the machine was recreated. If the request cannot be written, the cloud is not asked. A recycle that KubeNeuron refuses before it asks the cloud is recorded as not asked, and the step goes on as any failed step. A recycle that v1.0.0-rc.2 or earlier started is not covered: its records do not name the step attempt. v1.0.0-rc.1 and v1.0.0-rc.2 have the same code: tested there with a test provider that can recycle. Checked in unit tests on SQLite with a test provider; it has not run on a live cluster or with a real cloud.

- A `replace_node` step through a cloud provider that records no delete intent of its own could ask the cloud for the replacement again. When the controller stopped, or the store refused the state change, after the replacement and before the incident left the step, recovery asked for the step again, and the cloud was asked again to remove the same instance. With a person's approval, a new approval round asked for it, without saying that the replacement had run; under an Automatic policy, the policy authorised it again and no person was asked. None of the providers shipped with this version takes that path: AWS, AKS and GKE record their own intent before they delete. The step now writes its request before it asks the cloud, and its outcome names the same step attempt. A replacement recorded by this version is not run again; when KubeNeuron cannot tell whether the cloud acted, because the request is recorded without its result, the incident goes to a person, who checks in the cloud provider whether the instance was removed. If the request cannot be written, the cloud is not asked. A replacement that KubeNeuron refuses before it asks the cloud is recorded as not asked, and the step goes on as any failed step. Another incident on the same machine waits for that person and is then handed over with it. A replacement that v1.0.0-rc.2 or earlier started is not covered: its records do not name the step attempt. In v1.0.0-rc.1 the shipped providers took this path to remove a node first: AWS, AKS, and GKE on a node pool under the cluster autoscaler; in v1.0.0-rc.2, GKE on such a pool. There a second approval round, or under an Automatic policy the policy without a person, asked for the step, and the cloud was asked a second time to remove the same instance: tested there with a test platform, and which provider takes the path with a test on each provider. What the cloud does with the second request was not tested. A replacement that adds the new node first was not asked for again in either release. Checked in unit tests on SQLite with a test provider; it has not run on a live cluster or with a real cloud.

- An approve or reject is now written with its audit record in one transaction. If that write fails, the decision is not recorded: the API answers `503` with the header `KubeNeuron-Unavailable: decision-not-recorded`, `kubeneuronctl` and the panel say that the decision was not recorded and must be made again, and the round stays open. The controller's withdrawal of an approval request is written with its `approval-withdrawn` audit record the same way, also when it withdraws the request of a reset step because a GPU reset is not possible on the node. The `policy-authorised` record of a step that an Automatic policy starts is written in the transaction that starts the step, a playbook bound to an incident after it opened in the transaction that binds it, and an impact preview with its audit record; a preview the store refuses has no audit record. The outcome record of a step is written in the transaction of the state change that follows the step. If that write fails, the step runs again with the same action ID and does nothing more on the node, except a notification step, which sends its message again. The outcome of `recycle_node` and `replace_node` is written on its own, because running such a step again would act on the cloud a second time; if that write fails, the incident goes to a person and the step is not run again for that failure. Other records of actions outside the store, in Kubernetes, the cloud and notifications, are still written after the action, and are missing if the store fails at that moment. An approve or reject refused as already decided names the recorded decision with its actor, channel and time. In v1.0.0-rc.1 and v1.0.0-rc.2 the records of an approve or reject, of a step started by a policy, of a late playbook binding, of an impact preview and of a step's outcome were written apart from the change itself, and a failed write was only logged, so the change could be kept without its record. This is read from their code. Checked in unit tests, on SQLite and PostgreSQL for the store and on SQLite for the step outcome; it has not run on a live cluster.

- The global automation pause is now in the operational audit. Each pause and resume appends an event of kind `automation-pause` with the actor and the reason: the actor of the request for `kubeneuronctl pause` and `resume` and the panel, `startup` for `--start-paused`, and `controller` when the controller pauses because a restored store is older than the one it last used. The event is written in the same transaction as the pause, so a pause is not stored without its event. Pausing what is already paused keeps the first pause and its actor and writes no event, and so does resuming what runs. While automation is paused, retention keeps the pause's audit. An incident triggered by hand with `kubeneuronctl remediate` is now opened in its audit with the actor of the request, not by `system`. In v1.0.0-rc.1 and v1.0.0-rc.2 the pause wrote no audit event and kept only its last actor, and a second pause replaced the first actor; an incident triggered by hand was opened in its audit by `system`. This is read from their code. `kubeneuronctl audit-events` and the panel's audit explorer of v1.0.0-rc.2 show the new kind as any other; this is read from their code too. Checked in unit tests on SQLite and PostgreSQL; it has not run on a live cluster.

- A resume from `kubeneuronctl resume`, the panel or `DELETE /api/v1/pause` while automation was not paused cancelled the undelivered agent actions of the whole fleet, except `restore_accelerator_host`, and the controller logged `automation pause changed`. A step whose action was cancelled failed without running, and its incident went on as after a failed step: to its next playbook, or to a person. Such a resume now changes nothing. A pause while automation is paused still cancels undelivered actions again, so a pause that answered with an error can be repeated. Present in v1.0.0-rc.1 and v1.0.0-rc.2: tested there. Checked in unit tests on SQLite and PostgreSQL; it has not run on a live cluster.

- With a PostgreSQL store, the standby controller no longer writes the safety state to the store it shares with the leader, and no longer cancels the actions the leader queued. It still applies schema migrations when it opens the store; a migration only adds. When it installed a configuration while its own pause was on, or a configuration that entered or left dry-run, it cancelled the undelivered agent actions of the whole fleet except `restore_accelerator_host`, which the leader had queued: a step whose action was cancelled failed without running, and its incident went on as after a failed step. Its own pause was on when it started with `executionMode: Paused` or while automation was paused, and stayed on after automation was resumed through the leader. At its start it also wrote back the cooldowns, the flap history and the pause it had read, which could overwrite a change the leader made meanwhile, and with `executionMode: Paused` it stored automation as paused while the leader ran resumed, so whether the next leader started paused depended on whether the standby had restarted since the resume. Now only the controller that holds the leader Lease writes this state. A controller that takes over as leader first restores it, as a controller does at start, and installs its configuration again. With `executionMode: Paused`, every controller that starts work, at its start or when it takes over as leader, pauses automation, with an audit event of actor `startup` and reason `start-paused` unless automation is paused already. A resume in this mode therefore lasts until the next restart of the controller or change of leader; to keep automation running, change `executionMode`. Present in v1.0.0-rc.1 and v1.0.0-rc.2: tested there; that the standby took these steps at its start and for each configuration it loaded is read from their code. Checked in unit tests on SQLite and PostgreSQL; it has not run on a live cluster.

- A `GPUSignalMapping` now also classifies the XIDs that the EKS node monitoring agent reports on `AcceleratedHardwareReady` (reason `NvidiaXID<code>Error`) and that the NVIDIA DRA driver sets as the device taint `gpu.nvidia.com/xid`. Its `faults` `nvidia/ecc-dbe` and `nvidia/nvlink-error` now classify the EKS reasons `NvidiaDoubleBitError` and `NvidiaNVLinkError`. Before, these signals kept their built-in class: an XID mapped to a class that no policy binds still opened an incident of its built-in class from these sources, bound to the playbook of that class. The mapping sets the class only; the severity stays the one the source gives. A changed mapping applies from the first controller pass after the controller loads it, and an open incident keeps its class and playbook. Signals that carry neither an XID nor an NVIDIA fault code keep their class; the [accelerator health guide](docs/accelerator-health.md#classes-from-a-gpusignalmapping) lists them. The behaviour of v1.0.0-rc.1 and v1.0.0-rc.2 is read from their code. Checked in unit tests; it has not run on a live cluster.

- The API now rejects a maintenance window whose `nodeSelector` has a nonempty `matchExpressions` list, with a message that points to `matchLabels`. In v1.0.0-rc.1 and v1.0.0-rc.2 the API accepted such a window, but the operator could not compile it. The previous configuration stayed active, so automation could act on nodes the new or edited window was meant to hold. Such a window held back every configuration change of the same installation until it was corrected or removed, not only changes of windows, and a window saved with expressions before the upgrade still does: new or changed policies, playbooks, signal mappings, accelerator runtime profiles, windows and `GPUNodeConfig` pauses do not reach the controller, a change of `spec.safety.executionMode` does not take effect, and the operator does not update the controller and the agents. The root `KubeNeuron` then reports `ConfigurationValid=False` with a message that names the window, and the window and the other configuration objects of the installation report `Ready=False` with reason `CompilationFailed`. On Kubernetes 1.29 the window does not show that: every write to such a window is refused until the expressions are removed, including the operator's status updates, so its status no longer changes. The `KubeNeuron` still reports `ConfigurationValid=False` with a message that names the window, or one such object at a time when there are several, and the window can still be corrected in one change or deleted. Seen on kind clusters with Kubernetes 1.29 and 1.33. Replace the expressions with labels that select the intended nodes. To stop automation meanwhile, use `kubeneuronctl pause`. The behaviour of v1.0.0-rc.1 and v1.0.0-rc.2 is read from their CRDs and operator code. The new rule was checked in kind against the Kubernetes API server; what a stored window holds back is checked in unit tests. It has not run on a live cluster.

- `configs/vmalert/self-rules.yaml`, the self-health alerts for your own
  Prometheus, now has the five alerts of the deployed observability profile
  that it lacked: `KubeNeuronControllerDown`, `KubeNeuronIncidentNeedsHuman`,
  `KubeNeuronSignalsDropped`, `KubeNeuronAgentSpoolBacklog` and
  `KubeNeuronTLSCertExpiringSoon`. In v1.0.0-rc.1 and v1.0.0-rc.2 the file
  lacked them and `KubeNeuronNotificationsDropped`, although its header said
  that the profile mirrors it. The rules that read `up` need your scrape jobs
  named `kubeneuron-controller` and `kubeneuron-agent`, as the profile's
  vmagent names them. Checked in unit tests; it has not run on a live
  cluster.

- `KubeNeuronControllerDown`, in the deployed observability profile and in
  `configs/vmalert/self-rules.yaml`, now also fires when the scrape job
  `kubeneuron-controller` has had no target for 3 minutes, as when no
  controller Pod runs. Before, it fired only for a controller target that
  the scrape found and that did not answer, so a controller that was gone
  altogether, as after its Deployment was deleted or scaled to zero, fired no
  alert. The rule was the same in v1.0.0-rc.1 and v1.0.0-rc.2, read from
  their rule files. A rollout
  that leaves the job without a target for less than 3 minutes does not fire
  it. In your own Prometheus the alert fires as long as the job that scrapes
  the controller has another name. When the store holds the controllers of
  more than one installation or cluster, the alert for a controller that is
  gone fires only when none of them has a target left. The runbook of
  `KubeNeuronAgentDown` now says that its `up` rule does not fire for an
  agent DaemonSet that is gone altogether, and where to see that the agents
  stopped reporting. Checked in rule unit tests with promtool and
  vmalert-tool; it has not run on a live cluster.

- AWS interruption queue: when the controller could not read a node from its store, it still acknowledged the node's notice, so the queue deleted the message and the notice opened no incident. Such a notice now stays on the queue and is handled on a later pass, once the store answers. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- A playbook with a GPU reset no longer cordons and drains a node whose GPU cannot be reset, as on the EKS and GKE VMs in our runs, for a reset that cannot succeed. In v1.0.0-rc.1 and v1.0.0-rc.2 its cordon and drain ran, the reset step waited for approval and, once approved, was held, and at the evidence deadline the incident went to a person (`NEEDS_HUMAN`) with the node still cordoned, although the Operations guide said that such a playbook is refused before it cordons or drains anything, and the capabilities reference that the ladder routes to reboot or replacement. Now the incident moves on to the next playbook before the first step when a fresh report of the node's agent says that a GPU of the node cannot be reset, the report is bound to the node by its UID and matches the node's `AcceleratorRuntimeProfile`, the topology is verified unpartitioned, and the report gives no other reason why the node is not ready, apart from an agent without a DCGM client. This comes before the check of the profile's `allowedActions` (see Fixed): a profile without a `reset-device` entry does not stop the move on. With the shipped playbooks, `gpu-reset` moves on to `drain-and-reset`, which moves on to `reboot` before its first step in the same way. When no next playbook is configured, the incident goes to a person and the node is not cordoned; the handover gives the command to cordon it. When such a report comes only after earlier steps ran, the reset step is not started and the incident moves on from it in the same way; a reset step that already waits for approval is not left for someone to approve: KubeNeuron withdraws the approval request, says so in the channels the request went to, and the incident goes to a person, and an approval sent after that is not recorded. A stale or missing report, a reset probe that failed instead of finding no reset, or a report that gives another reason as well still holds the reset step until the evidence deadline. Checked in unit tests, on this release's code and on that of v1.0.0-rc.1 and v1.0.0-rc.2; it has not run on a live cluster. On the AKS VM in our run the agent reported that a GPU reset is available. A GPU reset has not run on a live cluster, so whether it works there is unknown.

- The Operations guide and the installation guide said that the controller refuses a reboot on a node without DCGM runtime attestation. It does not: attestation gates a GPU reset only, and a reboot is held by arming on the node. The guides now say so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The README said that Approval mode asks an operator to authorize disruptive steps. With the shipped ladders, Approval mode cordons the node at once and asks an operator before any step that moves or stops workloads; under add-first replacement, the default, the cordon waits for approval as well. The README now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The installation guide said that the `CONTROLLER_IMAGE` and `AGENT_IMAGE` environment variables override the images that `deploy/install.sh` installs. The script does not read them, so an installation that mirrors its images still pulled the published ones; only the `--controller-image` and `--agent-image` flags set the images, and a released installer now reads no image digest from the environment either (see Fixed). The guide now names the flags. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The runbook for `KubeNeuronAgentNeverAcked` sent a fleet whose agents fail on an expired CA to `hack/tls-emergency-recover.sh`. The script cannot recover an expired CA; the runbook now sends that case to Issuing new CAs in the Operations guide. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The README said that maintenance windows hold automation. A window holds new steps; a cloud operation that has already started, such as a remove-first delete or resize or the delete of an add-first successor, is carried to its end during the window. The README now says so. Present in the documentation of v1.0.0-rc.2.

- The cloud interruptions guide said that an interruption incident whose node and notice are still there an hour after the deadline goes to a person. It does so only after its steps have run; in Approval mode, an incident whose approval expires without a decision is closed as `EXPIRED`. The guide now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The Operations guide said that the agent probes the reboot mechanism at startup when destructive actions are armed. It does so only with the static `--enable-destructive-actions` flag; the agents that the operator manages are armed by the controller at registration and run no probe. The guide now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The AKS guide said that the playbook has already cordoned and drained the node before a replacement. The shipped playbooks do; a custom playbook must do so itself. The guide now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The accelerator health guide said that a source not yet read in the current term holds every step that takes a node out of service. It holds the cordon, drain, evict, recycle and replace steps; other steps, such as a reboot, are not held. The guide now names the five steps. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The EKS guide said that KubeNeuron and EKS node auto repair do not act on the same node group. While auto repair is enabled, KubeNeuron does not replace the group's nodes, but an incident of a ladder without a `ReplaceNode` or `RecycleNode` step runs its steps on the node, such as a GPU reset or a reboot. Its cordon, drain and eviction of GPU workloads wait if KubeNeuron matched the node to its EC2 instance when the incident opened. The AWS, Azure and Google Cloud guides now say which steps wait. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The AKS guide said that on a pool under the cluster autoscaler, the autoscaler decides whether a new node comes after a remove-first replacement. It did not say that the pool then has one node fewer until the autoscaler adds one. The guide now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The restore steps of the Operations guide waited for the Available condition of the controller Deployment once the operator was back. Until the operator scales the controller up again, the Deployment has zero replicas and counts as Available, so the wait could end before the controller had started. With a PostgreSQL store under v1.0.0-rc.1 or v1.0.0-rc.2, the Deployment stays unavailable, because the standby controller Pod stays 0/1. Seen in upgrade rehearsals on a kind cluster with a PostgreSQL store. The guide now says to wait until a controller Pod is Ready. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The Operations guide said that after a restore the automation pause returns to its state at backup time, and named the controller's own pause only for a copy made through the backup endpoint. The controller also paused automation by itself after restores from `pg_dump`. Seen in upgrade rehearsals on a kind cluster. It finds such a copy, or a volume snapshot, older than the store it last used if it raised the store generation after the copy was made, which it does when it starts or becomes leader, after each copy through the backup endpoint, and every 5 minutes. The guide now says so, and says to resume automation last, after you have checked the incidents and the nodes. Present in the documentation of v1.0.0-rc.2.

- The Helm chart's README said to apply the release's whole install manifest with `kubectl apply --server-side` before `helm upgrade`. On an installation made with Helm, server-side apply reports a conflict with the field manager `helm` for each field that the manifest sets to another value, among them fields of the CRDs, and exits with an error. Seen in a server-side dry run with this release's manifest on an installation of the v1.0.0-rc.2 chart, in an upgrade rehearsal on a kind cluster. The README now applies the chart's `crds/` directory, as the upgrade guide does, and names the release namespace in `helm upgrade`, as the install command does. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- One paragraph of the playbook authoring guide said that the shipped file ladders ask a person at the first step that ends running work and at every reboot. KubeNeuron also asks before every step that runs on the node, whatever the step says, such as an idle check, a GPU reset or a bundle collection, so the reset of `drain-and-reset` asks again after its drain and the node stays cordoned while it waits. The same guide already said that a node-level action waits for approval whatever its `approval` says. The paragraph now agrees with it. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The runbook for `KubeNeuronAgentNeverAcked` said that no remediation can execute on the node. No agent step runs there, but metric alerts for the node still open incidents, and their cordon, drain and replace steps run. The runbook now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- The runbooks and the CLI reference gave `kubeneuronctl incidents --node <node>` to find the incidents of a node. The CLI has no such flag: the command fails with `error: unknown flag: --node`. The CLI now has the flag (see Added), and the runbooks use it. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2, whose CLI has no such flag either; this is read from their code.

- The GKE guide said that recovery runs only when no auto-repair or other GKE operation is running on the node's pool or cluster. At cluster level only an auto-repair holds recovery; any other operation holds it when it runs on the node's pool or one of its nodes. The guide now says so. Present in the documentation of v1.0.0-rc.1 and v1.0.0-rc.2.

- Documentation corrected against the code: the README, the quickstart, the installation, operations, upgrade and troubleshooting guides, the runbooks, the AWS, Azure, GKE and cloud interruption guides, the accelerator health guide, the design document, and the description of the `KubeNeuronAgentEventsRejected` alert rule.

- `kubeneuronctl readiness` showed only the first 100 nodes of the fleet, and the panel's Readiness page only the first 200, without saying that more remained. The Readiness page's counts counted only those. Both now read every page of the API, up to 10000 nodes, and at that ceiling say that more remain. `kubeneuronctl candidates list`, `health-check list`, `simulate list` and `autonomy list` now read every page too. The panel's lists of candidates, health checks, simulations, autonomy plans and audit events still show the latest 100; under a list that has more, the panel now says so and names the command that lists the rest. Present in v1.0.0-rc.1 and v1.0.0-rc.2: tested there for `kubeneuronctl readiness`; for the panel and the four lists, read from their code. Checked in tests against the controller's API; it has not run on a live cluster.

- With a PostgreSQL store, a healthy installation now reports Ready. Before, the Ready condition of the KubeNeuron resource stayed False (RuntimeUnavailable): only the leader of the two controller Pods answered readiness, so the controller Deployment never reported Available. Ready is now True when both Pods are Ready and neither has restarted after a failure in the last 10 minutes. After such a restart, the condition names the Pod and says how long ago it restarted.

- Backups: on a large SQLite store, the backup endpoint `GET /api/v1/backup` failed when making and sending the copy took longer than 30 seconds, and agent reports and API requests waited while the copy was made. The copy took the store's only connection; it is now made on a read-only connection of its own, so agent reports and API requests no longer wait for it. Making the copy has no time limit, and the controller ends a download only when it makes no progress for 30 seconds. One backup runs at a time: a second request meanwhile is answered with HTTP 503 and `Retry-After: 30`, and the backup CronJob waits that long before it retries. The CronJob log says how long the download took.

- Store retention: on a large SQLite store, agent reports and API requests
  waited while the hourly retention pass deleted old records, because it
  deleted them in one transaction. A pass that did not finish within 10
  minutes was stopped and its unfinished transaction undone, so on a store
  with much to delete the pass could fail every hour. The pass now deletes in
  batches, and the store keeps answering between them. A closed incident is
  deleted in one batch with its audit trail, approvals, impact previews and
  actions. A pass that a restart or a change of leader stops keeps what it
  deleted, and the next pass continues. The controller logs how much a pass
  deleted and whether it finished, and `kubeneuronctl status` and
  `GET /api/v1/store-retention` show how the last pass stands.

- After a replacement ended or went to NEEDS_HUMAN, a report from the removed machine (an alert rule that looks back over a window, or the old Node before the cloud deleted it) opened a new incident with its own notifications. Such a report can now be recorded in the audit trail of the incident that replaced the node, for two hours after that incident ended or went to NEEDS_HUMAN. An `agent-down` alert that arrives once the Node is gone can be dropped without an audit entry. During a remove-first replacement, a signal from the machine being removed that arrives before the deletion is confirmed is recorded in the audit trail of the incident that is removing the machine, as `replaced-node-signal` with `removal=unconfirmed`, once per fault class and device, and opens no incident of its own. This applies from the moment that incident records the deletion of the machine, just before it sends the delete request, while automation still works on the incident, to a signal for a Node that is still that machine's, by name and UID, or that no longer exists under that name. A signal recorded this way is not acted on: no step runs and no notification is sent for it, and the incident's own fault reported again does not count as a recurrence. This is so also when the signal reports a real fault and the machine stays in service. It lasts until the cloud provider confirms the deletion, the deletion is refused and the machine is read as still in the pool, or the incident is handed to a person. If the controller restarts after the deletion was recorded and before the delete request was sent, it can last up to an hour, and ends earlier if the cloud provider confirms or refuses the deletion. When the incident is handed to a person before the deletion is confirmed, the hand-over and its notification name the recorded fault classes and end with `If the machine is still in service, check them too.` After such a refusal or a hand-over, the next signals from the machine open incidents as usual, unless the deletion is confirmed later. Some signals are not recorded this way and open an incident of their own: a signal raised by a person, a signal for a Node of that name with a different UID, a signal whose Node could not be read, and a signal that arrives while the replacement is still adding a node to the pool, before it records the deletion. An `agent-down`, `exporter-down` or `ecc-dbe-history` signal for a Node that is gone is dropped without an audit entry in this window too. Add-first replacements are unchanged. An Alertmanager alert for a node whose record carries `deleted_at` is also accepted while an incident is removing that node's machine, automation still works on the incident and the deletion is not confirmed. The upgrade needs no migration: a remove-first replacement that is under way records its machine's signals this way from the first start of the new controller, and a separate incident that was opened before the upgrade stays open and is handled as before. Checked in unit tests with simulated providers, with `agent-down` and `fell-off-bus` signals; a cloud interruption notice, a Node health signal and other alerts were not tested in this window. It has not run on a cloud cluster.

- On a Google Kubernetes Engine (GKE) node pool under the cluster autoscaler, a remove-first replacement now records the machine it deletes, as on the other pools. After the deletion is confirmed, a signal from that machine can be recorded in the audit trail of the incident that replaced the node: the same fault reported again no longer counts as a recurrence, and an agent-down alert no longer opens its own incident. If the controller restarts before the delete answers, or the machine is already gone when the delete is sent, the replacement ends without a person once the pool's instance group and then Compute Engine both no longer have the machine. Otherwise a person is needed: after a refused delete the incident goes to NEEDS_HUMAN at once; after a restart it waits, and goes to NEEDS_HUMAN after an hour. Checked in unit tests and in kind with a simulated GKE API. Remove-first on an autoscaled node pool was run once on a GKE cluster with NVIDIA T4 nodes, with a synthetic GPU fault signal. No agent-down incident was opened for the removed node.

- After a step that repaired a machine in place, such as a reboot, node health reported the fault again from the condition the node's detector had written before the step, and the verification failed: the incident ran the next playbook of its ladder or went to NEEDS_HUMAN. A condition whose heartbeat is earlier than the time the incident began verifying is now recorded in the audit trail of the incident as `signal-before-step` and does not count as a recurrence; once the detector renews the condition with the fault, it does.

- When one fault opened two incidents of different classes on a node and one of them replaced the node, the other stayed in EVALUATING after the replacement, with no further notification, until someone closed it. It now ends as SUPERSEDED once the incident that replaced the node resolves after verifying the new node: its audit trail names that incident and the new node, it sends the closing notification for the one it sent when it opened, and the recovery report counts one recovery. If the incident that replaced the node ends without a verified replacement, for example closed manually, the other incident goes to NEEDS_HUMAN with the command to close it. An incident on a node whose machine another incident removed now ends the same way whether or not its playbook has a cloud step: it waits while the other incident works, is superseded once that incident has verified the replacement, and goes to an operator, naming that incident, when it ended any other way. Before, an incident whose playbook had no cloud step ended as RESOLVED when its Node was gone, while the other incident was still verifying the replacement. An incident that waited on another one whose record retention has since deleted goes to an operator too, naming it, since nothing says how that repair ended. A Node registered later under the same name is not taken for the replaced machine. An add-first replacement plan for which nothing was requested from the cloud no longer asks an operator to settle a cloud operation when its node is gone. Tested with simulated providers. On an Amazon EKS node group with NVIDIA T4 nodes, three incidents on a node whose machine a remove-first replacement removed were marked SUPERSEDED once the replacement was verified; seen once.

- An add-first replacement now survives a controller restart while the old machine is being deleted. The controller records the delete before it sends it, and after a restart reads from the pool whether the machine is gone: the incident then resolves on the new node, and on AKS the `kubeneuron-successor` tag is removed. Before, when the Node of the old machine was already gone, the incident stayed in EVALUATING without a notification and held a remediation slot, and on AKS the tag kept further replacements in the pool from running.

- An add-first replacement that failed after the old machine was deleted could remove the new node as well and leave the pool one node short. The new node is now kept on AKS and GKE too, as it was on EKS.

- An add-first replacement on EKS or AKS could go to NEEDS_HUMAN although it succeeded: on AKS when the delete of the old machine took longer than the replacement step, on EKS when the controller restarted while the old instance was still terminating, and on both when the answer to the delete was lost. The controller now waits until the pool shows the delete. With a provider that cannot read its pool, the incident goes to NEEDS_HUMAN no later than an hour after the delete was recorded.

- On AKS, the message of an unconfirmed add-first replacement said that the pool may have one node more than planned when it had one node less. It now says that the pool may not have the planned number of nodes.

- An incident whose Node something other than KubeNeuron deleted (the cluster autoscaler, the cloud provider or a person, for example) did not end when its playbook had a cloud step that had not started: it stayed in EVALUATING, AWAITING_APPROVAL or NEEDS_HUMAN until someone closed it. An approval decision was recorded but not acted on, and an approval request that expired did not end the incident. After its first step it also kept a remediation slot, so with `maxConcurrentRemediations` reached no other node was remediated. It now ends as SUPERSEDED without a person once two live reads of the Node, at least a minute apart, find none; the first is recorded in its audit trail, and a read that finds the Node starts over. It frees its remediation slot and sends a closing notification, which says that KubeNeuron did not remove the node. An approval request it had no longer applies: an approve is refused. A Node registered again under the same name as a new object ends the incident at once, and a fault reported again opens a new incident. An incident with a cloud operation of its own is still left to recovery verification, and one whose machine another incident replaced still ends with that incident. If KubeNeuron had already added a ready successor, the successor stays: the incident ends once the pool shows the old machine gone, and goes to NEEDS_HUMAN if the old machine is still in the pool or if that is not settled within an hour. A successor that was not ready in time is no longer deleted when the Node it was to replace is gone; the incident goes to NEEDS_HUMAN instead, and the handover names the successor. The recovery report counts such an incident as superseded, not as a recovery, and it does not enter MTTR. If you compare reports across versions, expect more superseded incidents for the same faults. Tested with simulated providers only.

- When an add-first replacement was abandoned after its incident ended or went on to another attempt, and KubeNeuron kept the new machine (the node it was to replace was gone, the new node ran workloads, the pool no longer confirmed which machine was the new one, or the cloud did not confirm a removal), only the audit trail said so, and the machine stayed running and billed with no notification. KubeNeuron now sends one `successor_kept` notice that names the machine and its pool, what to check and the settlement command. It sends the notice again, with growing pauses, until a notification channel accepts it, also while automation is paused. Without a notification channel only the audit trail and `kubeneuronctl incidents show` record it (`notice: not sent (no notification channel)`). An incident that waited outside a step for that replacement now goes to NEEDS_HUMAN instead, and its approval request no longer applies. `kubeneuronctl resolve <id> --cloud-operation-settled` now also settles the replacement of an incident that expired or was superseded; before, it failed with an illegal state transition. Tested with simulated providers only.

- With incident retention configured, the hourly retention pass could delete an ended incident whose replacement machine KubeNeuron had kept for an operator, before anyone settled it, and with it KubeNeuron's record of that machine. Such an incident is now kept until its cloud operation is settled.

- When KubeNeuron removed an unused add-first replacement (its incident was resolved, rejected or abandoned during the overlap, or the new node was not ready in time), an operator could get a `node_kept` notice for the new node. It said that the store had no record of incident `successor-release/<id>`, for example after a reinstall or a restore, and gave a `kubectl uncordon` command for a node whose machine KubeNeuron was removing. The cordon janitor now reads that cordon as part of the removal and leaves it alone while the removal runs. It returns the node to service when the new node stays in the pool: when it took over, when KubeNeuron kept it for an operator, or when an operator settled the replacement with `kubeneuronctl resolve <id> --cloud-operation-settled`. Before, a new node that KubeNeuron kept after a failed removal could stay cordoned until someone uncordoned it. If the new node is still registered ten minutes after the cloud accepted the removal of its machine, KubeNeuron keeps it cordoned and sends one `needs_human` notice for the incident, again after a controller restart. Tested with simulated providers only.

- After `kubectl uncordon` of a node that KubeNeuron had cordoned, KubeNeuron's `kubeneuron.io/cordon-*` annotations and its `karpenter.sh/do-not-disrupt` pin stayed on the Node when the incident that held the cordon ended without its own uncordon step: in `NEEDS_HUMAN`, expired, superseded, or resolved without reaching that step. Karpenter did not consolidate such a node, and the next incident to cordon it left it cordoned after that incident's own uncordon step. On its next pass, the cordon janitor now removes from a schedulable node the holds of such incidents and of incidents its store has no record of. With the last hold it removes its annotations, and the pin when the restore record shows that KubeNeuron set it and the node carries no `kubeneuron.io/cordon-handoff`. It does not cordon or uncordon the node, and it leaves the holds of incidents that still run to their own uncordon step. Present in v1.0.0-rc.1 and v1.0.0-rc.2: tested there. Checked in unit tests; it has not run on a live cluster.
- When a human uncordoned a node whose cordon KubeNeuron had kept for an incident its store had no record of, KubeNeuron also removed its pin from a node that carried a `kubeneuron.io/cordon-handoff`, so Karpenter could consolidate a node a person had taken over. It now leaves the pin there. Present in v1.0.0-rc.2: tested there. Checked in unit tests; it has not run on a live cluster.

- On AKS, a `kubeneuron-successor` or `kubeneuron-replacing` tag that a replacement left on a pool for an operator is now shown. `kubeneuronctl pools` reports the pool as unavailable and names the incident that left the tag. The next replacement in that pool waits before the node is cordoned, sends one notification saying which tag to remove, and continues once the tag is gone. Before, the pool was shown as available. An add-first replacement retried until its timeout, and a remove-first replacement got the refusal at the replace step, after the node was drained. KubeNeuron removes its own `kubeneuron-successor` tag only when the delete of the old machine was recorded and the pool shows that replacement finished with the node count written in the tag. The leader checks a pool at its next pass in four cases: after a replacement left its tag on the pool for an operator, after KubeNeuron removed its own `kubeneuron-successor` tag, after the next replacement in the pool was held by a tag, and after that replacement went on once the tag was removed. While the table shows a tag no replacement owns, the leader checks the pool again a minute after its last check, or ten minutes after a check that could not read the pool, as for every other pool. A pass still checks at most four pools. A row of `kubeneuronctl pools` whose last check could not read the pool's tags shows `tags: unknown` and why in REPLACEMENT until the next check, and `GET /api/v1/pools` gives `tags_read: false` with `tags_unread_reason` `read-failed` or `node-machine-unknown`. When the check could not find the cloud machine of the pool's node, the controller logs that too. Tested with simulated providers only.

- A manual signal (kubeneuronctl remediate, or a simulation) with a device-fault class or gpu-lost no longer counts as a fault located on the node. Before, its evidence said that the node's accelerator reported a device fault, and an Automatic policy with a qualified profile could replace the node without an approval.

- The generic notification webhook now sends the `token` key of its Secret (`spec.notifications.webhook`) as an `Authorization: Bearer` header, as documented. Before, the operator mounted the Secret but did not pass the token to the controller, so a receiver that requires the token rejected every notification, including approval requests. A Secret without the `token` key still sends no header.

- The controller logged `a node-scoped incident closed on a node with no registered GPU inventory; charging it one GPU` for an incident that was still open, every time the metrics were scraped. For an open incident it now logs once that the degraded GPU gauge counts it as one GPU; the line about a closed incident is logged when the incident closes.

- With issuer Operator, for a CA that expires within 45 days or has expired, or whose certificate cannot be read, the condition `TLSMaterialValid` with reason `CARotationRequired` said to follow the expand/activate/retire procedure. That procedure uses `hack/tls-rotate.sh`, which does not take material the operator issued. The condition and the Warning Event `TLSCARotationRequired` now say when the CA certificate expires or expired, or that it cannot be read, and point at [Issuing new CAs](docs/operations.md#issuing-new-cas). The CAs the operator issues are valid for 10 years. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The description of the alert `KubeNeuronTLSCertExpiringSoon` said to rotate with `hack/tls-rotate.sh` and that there is no automatic renewal, and its runbook sent every certificate to `hack/tls-rotate.sh`. For the certificates the operator issued, that was wrong: the operator renews them, and `hack/tls-rotate.sh` does not take material the operator issued. The description now says that the operator renews the certificates it issued but not a CA, and that with issuer External KubeNeuron renews nothing, and the runbook says what to do for each certificate. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- An agent that had just started was sometimes refused, because the controller did not see its Pod running yet. The agent registered only at its next attempt, up to one registration interval later (30 seconds by default), and each refusal was counted as a failed authentication, so an agent rollout on many nodes could fire `KubeNeuronAuthFailureBurst`; we did not see it fire. The controller now reads such a Pod again from the Kubernetes API before it refuses the agent, at most once every 10 seconds for each Pod, and counts that read in `kubeneuron_agent_auth_live_gets_total` with `resource="pods"`; the agent then tries again every second, up to five times, before it returns to its registration interval, and such a refusal is no longer counted as a failed authentication. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- With issuer Operator, the operator renewed the certificates of the controller and the agents when a third of their 90 days was left, about when the alert `KubeNeuronTLSCertExpiringSoon` starts to fire, so the alert could fire on each renewal until the Pods had restarted; we did not see it fire. The operator now renews them when 36 days are left, and the alert's description and runbook say that for these certificates the alert means that the renewal or the rollout is late. On its first reconcile after the upgrade, the operator renews the certificates that have between 30 and 36 days left, before it updates the controller and the agents, so these restart once. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- Run again on an existing installation, install.sh printed `KubeNeuron is Ready` from the Ready condition the replaced operator had left, before the new operator had rolled out the new controller and agents, and named each policy of the cloud pack as changed (`Preserving changed …`) although nobody had changed it. It now waits for the Ready the new operator reports for the updated installation and for the operator and the controller to finish rolling out, and names only the policies someone changed.

- `kubeneuronctl incidents show` with an empty incident ID, as the quickstart's `incident=$(…)` line leaves it when it finds no incident, said that the controller was from an older release and should be upgraded. `incidents show`, `incidents impact`, `approve`, `reject`, `acknowledge` and `resolve` now refuse an empty ID before any request and print the command that lists incidents. An incident ID with a `/` no longer gets the same wrong advice. `incidents show`, `acknowledge` and `resolve` for an incident the controller does not know now say that there is no such incident and print the same command, instead of the HTTP status. Present in v1.0.0-rc.2.

- An uninstall with install.sh no longer deletes a Secret that someone else put under one of the installation's Secret names, such as a `<name>-panel-users` Secret with your own panel accounts that install.sh only connected to the installation. Before, it deleted every Secret under these names, with or without `--delete-data`, so removing an installation and keeping its data also removed its panel accounts. install.sh now labels the Secrets it creates, and an uninstall deletes only those and the certificates the operator issued for the installation. For any other Secret under these names it prints `kept secret/<name>: no install.sh label`. Secrets created by install.sh from v1.0.0-rc.2 or earlier have no label, so an uninstall keeps them too, and so does a Secret rewritten without its labels by `kubectl replace` or `kubectl apply`; delete those you no longer need with `kubectl -n <namespace> delete secret <name>`. The token rotation in the operations guide now uses `kubectl patch`, which keeps the labels. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- An uninstall with install.sh now deletes a Secret, playbook, policy or managed volume claim only while it is still the object it checked. Before, it checked the object and then deleted whatever had that name, so an object that someone else replaced or changed in between was deleted too. Such an object now stays: the uninstall prints `kept <kind>/<name>: changed since it was read` and at the end asks you to run it again, which checks the object once more. With `--delete-data`, the SQLite volume claim stays only if it was deleted and created again in between; a change made to it in place does not keep it. If the installation itself was deleted and created again in between, the uninstall stops and deletes nothing. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The installer's next steps, after an install in DryRun, now have you open the first DryRun incident for a node of the cluster, with a name from `kubectl get nodes` in `remediate <node> --class xid-app`, and say that KubeNeuron puts the incident under the observe playbook and performs no node actions in DryRun. Before, they opened it for the fictitious node `quickstart-demo` and said that KubeNeuron records the incident and shows what it would do.

- The controller no longer logs an error when an incident changes while a pass is advancing it, for example when the incident of a node that is not in the cluster is closed. It logs that the next pass reads the incident again.

- When an incident was closed at the moment the controller was advancing it, the controller could still count that pass. The next incident for the same node and fault class could then go to `NEEDS_HUMAN` as a fault that keeps coming back one cycle early, and `kubeneuron_escalations_total` could count an escalation that was not recorded. Both now count only what was recorded. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The DCGM diagnostic now runs with the dcgmi client and the DCGM endpoint that the agent is configured with (`spec.agent.hostTooling.dcgmiPath`). This affects the Quick and Extended levels of `kubeneuronctl health-check` and the `RunDiag` playbook step. Before, the agent called a client at a fixed path in its own image, where there is none, so the diagnostic never started: the health check ended as `timed_out` (see the next entry), and a `RunDiag` step was counted as a failed repair and the incident moved on to the next playbook. A diagnostic that cannot start is no longer counted as a failed repair: the incident goes to `NEEDS_HUMAN` and says what to set. Present in v1.0.0-rc.1 and v1.0.0-rc.2; in those versions, do not use the Quick and Extended health checks and keep `RunDiag` out of your playbooks. Checked in unit tests and on a kind cluster with a test double of dcgmi. On an EKS cluster with one NVIDIA T4, a Quick health check through the agent's DCGM client completed before the agent Pod restarted, and another completed afterwards. Extended health checks, the `RunDiag` step and GPU reset have not run on a live cluster.

- A Quick or Extended `kubeneuronctl health-check` now ends with the result of its diagnostic. Before, the agent sent the result to a path that the controller does not serve, because the ID of a health check's action had a slash in it. The controller answered each attempt with 404, so the health check ended as `timed_out` at its deadline and the result was lost. Meanwhile the agent on that node could start no other action, such as a GPU reset or a `RunDiag` step, and a repair step whose timeout ran out first failed: the controller handed the diagnostic to the agent up to eight times, and each time held the node's place for an hour and 15 seconds. Present in v1.0.0-rc.1 and v1.0.0-rc.2; in those versions, do not start Quick or Extended health checks. Checked in unit tests and on a kind cluster with a test double of dcgmi. On an EKS cluster with one NVIDIA T4, KubeNeuron admitted the Quick health check, the agent ran the DCGM diagnostic, and the result was `completed` with the outcome `diagnostic action completed; raw result retained as restricted evidence`; another Quick health check after the agent Pod restarted completed with the same outcome. On AKS and on GKE the Quick health check was recorded as failed. On GKE, DCGM's message said, in its software check, that GPU persistence mode was disabled on the node; on AKS, a separate check of the node by the test showed that persistence mode was disabled. Extended health checks and GPU reset have not run on a live cluster.

- When an incident was resolved, for example with `kubeneuronctl resolve`, at the moment the controller was taking the node's repair for it, the closed incident could keep the repair of that node. Later incidents on the node then waited with `wait-for-node-repair: node repair is owned by incident <id>`, and no step ran for them until the node was deleted or replaced; a controller restart did not help. The controller no longer takes the repair for an incident that has changed in the meantime, and it now releases a repair that a closed incident still holds and records `release-node-repair` in that incident's audit trail. After the upgrade this happens by itself, and an incident that was waiting goes on. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- `kubeneuronctl health-check` at the Quick and Extended levels is no longer refused on nodes whose GPUs cannot be reset, such as the EKS and GKE VMs in our runs. Before, it ended as `blocked` with `ProfileMismatch` there even when the profile matched, because the check asked for a node that is ready for a GPU reset. A diagnostic now needs an unpartitioned GPU, a DCGM that answers, and the driver and DCGM versions that the profile names; actions that reset a GPU are refused there as before. When the profile matches and the node is not ready, the reason is now `ResetUnavailable` or `RuntimeNotReady` instead of `ProfileMismatch`. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests. On an EKS cluster with one NVIDIA T4, whose GPU cannot be reset, a Quick health check through the agent's DCGM client completed before the agent Pod restarted, and another completed afterwards. Extended health checks and GPU reset have not run on a live cluster.

- After a repair step that leaves the node in place, the verification of a GPU incident no longer asks for a node that is ready for a GPU reset. Before, on nodes whose GPUs cannot be reset, such as the EKS and GKE VMs in our runs, the incident waited in `VERIFYING` with `accelerator runtime is degraded, not ready` and went to `NEEDS_HUMAN` at the verification deadline, even when the step had worked. Verification now accepts such a node when the GPU is in the agent's report and the driver answered after the step. When DCGM does not answer the agent, the incident is still resolved, and its audit entry says that device health was not checked. Recovery that replaces the node, which the starter cloud playbooks use, was not affected. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests.

- The `GPUPlaybook` examples in the playbook guide and the operations guide named `onFailure.escalateTo`, a field the resource does not have; the field is `onFailure.playbookRef`. A playbook copied from those examples was rejected, or lost its escalation when applied without field validation.

- In an installation without a DCGM client, which is the default, a GPU node that an AcceleratorRuntimeProfile selects was `Blocked` with reason `DriverUnsupported` and the advice to review its runtime profile, in the panel and in `kubeneuronctl readiness`, though nothing was wrong with the profile. A node whose GPUs cannot be reset is now `ObservedOnly` with reason `ResetUnavailable` there, and its explanation says that DCGM diagnostics are not set up and how to set them up. A request for a DCGM diagnostic on such a node is `Blocked` with reason `RuntimeNotReady` and says that the agent has no DCGM client. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests. The readiness state, reason and explanation were seen once on an EKS cluster with one NVIDIA T4; the refused diagnostic request was not.

- The Profile column of the panel's Readiness page was always empty; it now names the AcceleratorRuntimeProfile that selects the node. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests. Seen once on an EKS cluster with one NVIDIA T4. On an AKS cluster with one NVIDIA T4, the Profile column of `kubeneuronctl readiness` named the profile; seen once.

- A candidate preview failed in a cluster where the agent runs on a node without GPUs, as it does on every node when `spec.agent.nodeSelector` is not set: `operations: inventory snapshot is incomplete or stale: node <node>: Unknown: EvidenceStale`. Such a node is now in the preview's `unchanged` list. A preview failed the same way on a GPU node that has never sent an accelerator report because no runtime profile selects it, as in an installation without profiles: the preview now takes such a node as `ObservedOnly`, and a candidate profile that selects it lists it in `changed_observed_only`. A preview also failed, with `Unknown: NoHealthyAgent`, on a node with no GPUs detected from which the agent was removed, as with `spec.agent.nodeSelector`; such a node is now in `unchanged` too. A GPU node that a profile selects and that has not reported still makes the preview fail, with `EvidenceStale`, and so does a node where no healthy agent runs and that may have an accelerator, such as a GPU node from which the agent was removed, with `NoHealthyAgent`. Present in v1.0.0-rc.1 and v1.0.0-rc.2; in those versions, a preview applies nothing, so apply the configuration with `kubectl`, without the preview's check of which nodes' decisions would change, and check `kubeneuronctl readiness <node>` for the GPU nodes. Checked in unit tests. Seen once on an EKS cluster with one NVIDIA T4: a preview listed a CPU node whose agent ran in `unchanged`, as `NotApplicable` with `NoAccelerators`.

- The `not_idle` reason of `kubeneuron_destructive_steps_deferred_total` now counts the idle checks that the agent refused because a process still held the GPU. Before, the controller dropped the refusal code that the agent sent with the failed step, so this reason stayed at 0. The step itself still stopped the repair and handed the incident to an operator. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- The controller no longer hands the diagnostic of a Quick or Extended `kubeneuronctl health-check` to the agent again after the health check has ended as `timed_out`. Before, when the agent held the diagnostic at the deadline and its result never arrived, for example because the agent lost it or the node could not be reached, the controller handed the diagnostic out again each time the lease expired, up to eight times, and each time held the node's place for an hour and 15 seconds. Now, once the lease has expired, the controller cancels the diagnostic and records `cancel-action` in the health check's audit trail. While the lease lasts, the diagnostic stays with the agent, which may still be running it. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- A GPU reset that the agent refused before it started — the GPU was still in use, had moved, was a MIG instance, or the node was not armed for it — was handed to an operator as a reset whose outcome is unknown, with advice to compare the action with the device. The operator is now told that the agent did not start the reset and why, and that the reset did not change the device; the repair is not escalated. A reset that failed once it was issued is handled as before. This needs the agent and the controller of this release; with an earlier agent, a refused reset is handed over as before, except one refused because the GPU was still in use, which the operator is told about as above. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- A reboot whose command failed, or that the agent did not answer, was treated as a failed step, and the repair escalated to the next playbook while the node may have been rebooting. KubeNeuron now waits within the step's timeout for the node to come back with a new boot ID, and then counts the reboot as done. If the node does not come back, the repair escalates only when no step of the next playbook runs through the node's agent, as in a node replacement. Otherwise the incident is handed to an operator, and KubeNeuron starts no other repair on the node until the incident is resolved or the node comes back with a new boot ID. A reboot that the agent refused before running its command is handed to an operator with the reason and is not escalated. A playbook with a reboot on a node whose agent registered it as not armed still moves on to the next playbook before its first step, as before. With an earlier agent, a refused reboot is handled as one whose outcome is unknown. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- A reboot that ran could be counted as failed: when the agent posted its result from the node's new boot, the controller did not accept it, waited for the step to time out and escalated to the next playbook. The reboot now counts as done once the node comes back with a new boot ID. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests. On an EKS cluster with one NVIDIA T4, the reboot step was recorded as complete without timeout or escalation; the node returned Ready with a new boot ID and the incident resolved. Seen once.

- Once no `AcceleratorRuntimeProfile` selected a GPU node any more, because the profile that did was removed or its selector changed, or because another profile selected the node too, readiness for an `observe` request turned the node from `ObservedOnly` with `ProfileMismatch` to `Unknown` with `EvidenceStale` and required action `refresh_evidence` as soon as its last report was older than ten minutes, and every candidate preview failed with `operations: inventory snapshot is incomplete or stale: node <node>: Unknown: EvidenceStale`. The operator-managed agent sends no report while no single profile selects its node, so that report only aged. Such a node now stays `ObservedOnly` with `ProfileMismatch` for an `observe` request whatever the age of its last report, where that report names the profile that selected the node then, as the NVIDIA reports of the operator-managed agent do: fleet readiness returns it for `state=ObservedOnly` instead of `state=Unknown` and `stale=true`, and previews include it. A node that a profile selects, a report that names no profile, and every other request still need a fresh report. Present in v1.0.0-rc.1 and v1.0.0-rc.2: for readiness tested there, for the preview read from their code. Checked in unit tests; it has not run on a live cluster.

- For an incident without a playbook, such as an incident of a class that no policy binds, `kubeneuronctl incidents show` printed `playbook:   (step 0, attempt 0)` with an empty name, `kubeneuronctl incidents` left the `PLAYBOOK` column empty, and the panel's incident list and incident drawer showed `—` with step 0 and attempt 0. They now say `none`, with no step or attempt. The API is unchanged: it leaves out `playbook` for such an incident. Seen in an upgrade rehearsal on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- The KubeRay example, `examples/checkpoint/kuberay-ray-train`, let Ray place a training worker on the head Pod, which is not opted in and gets no advisory, so the training job could miss the advisory checkpoint. Seen on a kind cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their files. The example now starts the head with `num-cpus: "0"`, so the training workers run only in the opted-in worker Pods. With the fix, on a kind cluster both training workers ran in the worker Pods, checkpointed on the advisory, and acknowledged the checkpoint request.

- The controller kept every panel session until it expired, 12 hours after sign-in, with no bound on their number, and each sign-in walked all of them, so anyone with a valid sign-in could grow the controller's memory and the time of each sign-in by signing in again and again. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a test on their code. The controller now holds at most 16 sessions per user and sign-in method, 256 for all sessions opened with the static token together, and 4096 in all: a sign-in past 16, or past 256, ends the oldest of those sessions, and when 4096 sessions are open, a sign-in that would add one more is refused with `503` and `Retry-After` until a session ends or expires. Checked in unit tests; it has not run on a live cluster.

- In the panel's Incidents list, the help text "Clicking records your decision immediately…" was repeated in every row that waited for approval. At a window 1280 or 1440 px wide the table grew wider than the page, so the Acknowledge and Resolve buttons were cut off and reachable only by scrolling sideways. The help text now appears once above the table, and an incident's full ID shows when you hover over it. Present in v1.0.0-rc.2. This changes the layout only: the buttons and what they do are unchanged.

- The fault-location text of an incident ended "and no other node the same class"; words were missing. It now says that no other node has an open incident of the same class opened within 10 minutes. Present in v1.0.0-rc.1 and v1.0.0-rc.2. The rule itself is unchanged.

- The agent's message for a GPU without a PCI reset said that on a virtualized instance the hypervisor withholds the reset and no GPU reset can succeed. The agent checks only what the kernel exposes for the device; it does not know the cause. The message now says that the kernel exposes no PCI reset for the device, that the agent cannot reset this GPU and does not declare the reset capability. Present in v1.0.0-rc.1 and v1.0.0-rc.2. When the agent declares the capability and when it withholds it is unchanged. Checked in unit tests only.

- The product tour had a section "The operator console" with screenshots and a video whose banner called their content sample data from a real run on live EKS. They were captures of a mock, not of the shipped panel: no record of such a run is kept, part of the data was invented, and the mock showed a playbook editor that the product does not have. The section and its five files are removed. The tour now shows the Fleet view and the audit trail of the shipped panel, captured from the simulated fleet with generated sample data. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- The product tour described its sample data as "live, moving data" and showed pictures and a video of an earlier panel; three sentences about the sample incidents, the progress line in the drawer and the description of the pause notice did not match what the panel shows. The intro now says the pictures come from a simulated fleet with generated sample data, the pictures are captured from the shipped panel, the texts follow them, and the video is removed. The Grafana picture, whose source is not on record, is recaptured. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- The training reports guide said to give the worker the controller's "public CA bundle"; the worker must trust the CA of the Secret in `spec.tls.serverCASecretRef`. The guide's Python example now retries a failed connection, as its text asks. The observability guide said that the operator pushes its metrics to the Collector. The operator pushes only when you set the `OTEL_*` variables on its Deployment; the manifest, the chart and `install.sh` do not set them. Otherwise read its metrics from `/metrics`. It also said that each metric-alert rule was checked on synthetic series; it now says which rules were. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. The other corrections to the two pages change no behaviour. Read from the code; the Python example was run against a local TLS server, not on a cluster.

- The training report receiver answered HTTP 401 when it could not check the worker's token because the Kubernetes API did not answer; a worker then took a good token for a bad one and did not retry. It now answers HTTP 503, and 401 only when the check ran and refused the token. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- With `spec.observability` set to a Managed store and a Disabled Collector, the `KubeNeuron` said `AlertDetectionConfigured` `True`, although nothing writes metrics to the store and no metric alert can fire. It now says `False` with the reason `NoCollector` and what to change. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- `install.sh --uninstall` said that the kept metrics store holds up to 30 days of metrics, whatever its retention setting; it now says "the metrics of its retention period". Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked with an installer test against a stand-in for kubectl; it has not run on a live cluster.

- Hints that KubeNeuron prints now name commands and fields that exist: `spec.paused` of the GPUNodeConfig whose `spec.nodeName` is the node, instead of `paused: true` (v1.0.0-rc.2); and the `--root` option of the TLS rotation scripts, which their error named `--root-name` (v1.0.0-rc.1 and v1.0.0-rc.2). The help of `--resource-version` of `kubeneuronctl acknowledge` and `resolve` said the version comes from `incidents show`, which does not print it; it now says that `acknowledge` and `resolve` print it and `GET /api/v1/incidents/{id}` returns it (both releases). The releases are read from their code. A test now checks that every `kubeneuronctl` command the product prints exists; the other texts are read from the code. It has not run on a live cluster.

- The "Next steps" that `install.sh` prints at the end now name the API token Secret and key set in `spec.notifications.operatorAPIToken` of the KubeNeuron resource, and use `https` with `--ca-file` where `spec.tls.publicServerSecretRef` is set, with the command that writes the CA from that Secret's `ca.crt`, where the Secret has one. Before, they always named the Secret `<name>-operator-api-token`, key `token`, and `http`, also on a re-run over a resource with other values. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Where the resource does not set them, the lines are the same as before. Checked with an installer test against a stand-in for `kubectl`; it has not run on a live cluster.

- When the agent could neither send a fault to the controller nor store it in its spool, because the request to the controller failed, other than the controller refusing the event, and the write to the spool failed too, the running agent did not send that fault again, so while this lasted the controller got no event and no incident opened for the fault. The NVIDIA health poll and the AMD health poll took such a fault as sent: a fault that stayed present was not sent until it cleared and came back or changed, and an error counter not until it rose again. The NVIDIA health poll also wrote the fault to its state file as sent, so a restart of the agent in the same boot did not send it either. A fault read from `/dev/kmsg` was read again only when the agent reopened the kernel log or restarted. The two health polls now send such a fault again on their next poll, unless it has cleared or a newer reading has replaced it, and a fault from `/dev/kmsg` is sent again on the agent's next retry. The agent holds at most 256 such `/dev/kmsg` faults; past that it lets the oldest go with a warning, and a restart of the agent in the same boot can read that one again while the kernel log still holds it. When the agent has no boot record, a held fault that the agent also read again after it reopened the kernel log can arrive as two events if the two are sent more than two minutes apart. Faults from the kernel log read through the journal and AWS Neuron faults were already sent again. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- The controller now logs a refused panel password sign-in as `operator password sign-in failed` and a single sign-on that the callback refuses as `operator single sign-on refused`, with the source address and the status, as it logs a refused token. The single sign-on line also gives the reason as one of KubeNeuron's own sentences: a state that does not match a sign-in under way (`400`), a failed code exchange (`502`), an answer without an identity token or with claims that cannot be read (`502`), an identity token that fails verification (`401`) or an account that is not allowed (`403`). No line carries the user name, the email address, the state, the code, a token or the identity provider's error text. A refused single sign-on now counts towards the limit of 20 failed authentications in a minute from one address, as a refused token or password does: a source that reaches the limit gets `429` and no line for the rest of that minute, and the controller does not call the identity provider for it. Users behind one shared address, such as a proxy, share the limit. Before, these refusals wrote no line. A request whose credentials are accepted but which KubeNeuron itself refuses with `403`, for example because the identity lacks a role that KubeNeuron checks, still writes no line, and "Data and privacy" now says so. A refused password sign-in and a refused single sign-on write no line in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. These releases do not count a refused single sign-on towards the limit, read from their code. Checked in unit tests; it has not run on a live cluster.

- The agent's warnings `initial registration failed, will retry`, `controller registration never acknowledged` and `controller registration acknowledgment lost` now carry the reason the registration failed, as the line logged when registrations start to fail does, instead of the request's error, which named the controller's address when the controller could not be reached. A failed TLS handshake is now named without the certificate's error. v1.0.0-rc.1 and v1.0.0-rc.2 put the address in these three warnings when the controller could not be reached, read from their code. Checked in unit tests; it has not run on a live cluster.

- When a pool check before an incident failed at the cloud, `kubeneuronctl pools`, `GET /api/v1/pools` and the panel showed KubeNeuron's reason and the docs sent the reader to the controller log for the error itself, but the controller did not write that error to its log. It now logs it as `pool replacement check failed` or `pool add-first check failed`, with the pool, the cloud, the row's reason and the error, once for each change of the pool's reason rather than on every pass. A pool refused for its configuration is not logged: the row says all of it. The pool row, the API and the panel are unchanged. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- Before applying resources, `install.sh` now checks the Kubernetes API server's version against the minimum of 1.29. Previously it could compare the kubectl client's version instead. On an older cluster it reports the server version and the minimum. If it cannot read the version, it asks you to check the kubectl context and access to the API server. Checked in tests with a fake kubectl.

- After a restart, the agent sent a fault that was still present again as a new event from two sources: the AMD health poll, for thermal throttling and for an exhausted page-retirement budget, and the AWS Neuron source, for an unhealthy component. While the incident of the fault was open, the event joined it; after that incident had closed, the controller opened a second incident for the same unchanged fault. Neither source opens an incident unless you switched it on: the AMD poll with the agent flag `--amd-detection` together with `--amd-thermal-critical-c` or `--amd-bad-page-threshold`, the AWS Neuron source with `spec.safety.acceleratorHealth.awsNeuronSysfs.enabled: true`. The agent now keeps, for the current boot of the node, a record of the faults of these two sources that the controller accepted or that the agent stored in its spool: `amdhealth-sent.json` in the directory of its spool and `neuron-sent.json` in the directory of its action journal. After a restart in the same boot it does not send such a fault again while the fault is still present. A fault that clears and comes back is sent again, and after a reboot of the node a fault that is still present is sent once. When the agent cannot read or write the record, it logs a warning once and sends as before. When the agent cannot read the node's boot, it keeps no record and sends as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests and in a test of the agent with the controller and a SQLite store; it has not run on a live cluster.

- On GKE, if the controller cannot check its cloud permissions before a planned remove-first replacement, new incident audit entries now show the reason for the hold and the suggested action. Previously, the failed step, escalation and quarantine entries could also show Google Cloud's error text to incident readers. That text can name the project. Check the controller log for the full error. Earlier audit records and backups containing them retain their original text. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- On the audit event, runtime contract coverage and runtime qualification lists, `kubeneuronctl` now rejects an explicit `--limit` outside 1 to 500 before sending a request. Omitting the flag uses the controller default. Checked in CLI tests.

- A playbook with a GPU reset no longer cordons and drains a node whose runtime profile does not allow the reset. KubeNeuron refuses such a reset whatever the node's agent reports, unless that report says the GPU cannot be reset: then the ladder moves on as for any node without a GPU reset (see Changed). It refuses the reset when no `AcceleratorRuntimeProfile` selects the node, or the profile that selects it has no `reset-device` entry in `spec.allowedActions`, as in the example profile with `allowedActions: []`. Before, the playbook's cordon and drain ran, the reset step was held after them, and at the evidence deadline the incident went to a person (`NEEDS_HUMAN`) with the node still cordoned. Now the incident goes to a person before the first step, and the node is not cordoned or drained; the incident does not move on to the next playbook. The handover names the profile and says to add `reset-device` to its `spec.allowedActions`, or says that no profile selects the node and to create one that does, and says to bind the fault class to a playbook without a GPU reset step where no reset is wanted. When the profile changes after earlier steps ran, the reset step is not started and the incident goes to a person, also when the step was already approved; the handover says whether those steps cordoned and drained the node. Two profiles that select the same node, a node KubeNeuron cannot read, and dry-run incidents are handled as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, checked with a unit test on their code. Checked in unit tests, and on a kind cluster without NVIDIA GPUs with a profile that has `allowedActions: []` and with no profile; it has not run on a live cluster.

- On the panel's Readiness page, a GPU node whose runtime profile allows none of the actions that its agent reports showed `none` for its reasons, and the **observed only** card was in the warning colour of a node that needs attention. In readiness such a node was `ObservedOnly` with no reason code and no required action, and its summary said only "evidence is available for observation, but no action authority is configured". The usual case is a profile with an empty `allowedActions`, as in the example of [Accelerator runtime profiles](docs/accelerator-runtime-profiles.md), on a node whose GPUs can be reset. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. For an `observe` request, such a node is now `ObservedOnly` with the new reason `NoGPUActionAllowed` and required action `review_runtime_profile`. Its explanation names the profile and says that the profile allows none of the GPU actions that the agent reports on the node, so KubeNeuron runs no GPU reset there; where the agent reports `reset-device` and the profile does not list it, it also says to add `reset-device` to `spec.allowedActions` of the profile and where to read how. The panel shows the node in grey with **no GPU action allowed**, and `kubeneuronctl readiness` shows the code and the explanation. A client that checks reason codes against a closed list must accept `NoGPUActionAllowed`. Other requests are decided as before. Checked in unit tests. `ObservedOnly` with `NoGPUActionAllowed` for such a node was seen once on the panel's Readiness page, on an AKS cluster with one NVIDIA T4; the colour of the card was not.

- A candidate configuration upload larger than 1 MiB, the most one upload carries, was refused with 400 and the answer `reading candidate failed`, which did not say why. It is now refused with 413 and the answer `candidate is too large: one upload carries at most 1048576 bytes`, which `kubeneuronctl candidates upload` and the web panel show. A sign-in request whose JSON body is larger than 4 KiB is now likewise refused with 413, not with 400 and `bad request`. Present in v1.0.0-rc.1 and v1.0.0-rc.2: tested there. Checked in unit tests; it has not run on a live cluster.

- A PagerDuty `dedup_key` longer than 255 characters, the most PagerDuty takes, is now sent as `sha256:` and the key's SHA-256 digest. With the longest built-in fault class, a node name of 105 characters or more could make the key of a `node_kept` notice that long, and one of 221 or more the key of an incident. The key of a `successor_kept` notice, new in this release, which carries the incident ID twice, would get that long from a node name of 83 or 84 characters. A longer class name from a GPUSignalMapping lowers all three numbers. PagerDuty does not say what it does with a longer key. Present in v1.0.0-rc.1 for the key of an incident, and in v1.0.0-rc.2 for that and the `node_kept` key, read from their code. Checked in unit tests; it has not run on a live cluster.

- Documentation: two kinds of sentence said more than the code or the tests do, and now say what is there. The design document said that the PostgreSQL store passes the same conformance suite as SQLite, and the product tour said that an automated test covers the audit trail across a PostgreSQL leader failover; they now say which tests run on both stores and which on SQLite only, and which test covers the trail when a second controller takes over. Those sentences are in v1.0.0-rc.1 and v1.0.0-rc.2. On several pages a mark such as "checked in unit tests" or "on a kind cluster" stood for a whole paragraph; each mark now names the part that is checked, and the rest is marked as read from the code. No behaviour changed.

- On the command line, `kubeneuronctl approve` with `--round` and without `--impact-digest` no longer sends the approval when it cannot read the round's impact preview. The command reads the preview first. Before, when that read failed, for example because the controller did not answer or answered with a server error, the command sent the approval without a digest. The approval was then recorded as not bound to a preview, although the round could have had a computed preview that the person did not see; a controller that requires a digest for approvals refused it. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Now the command stops with a non-zero exit, says that the preview could not be read and sends nothing; read the preview with `kubeneuronctl incidents impact` and approve with its digest. The approval still goes out without a digest against a controller without the preview route and for a round without a computed preview, and the command now says so in one line. The help of `reject --impact-digest` now describes what the digest does on a rejection. Checked in unit tests; it has not run on a live cluster.

- In the web panel, Approve no longer sends the approval without an impact digest when the panel could not read the round's impact preview, and an Approve from the incident list no longer goes out before the round's preview has been shown. Before, when that read failed, for example because the controller did not answer or answered with a server error, the panel kept the round as having no preview and sent the approval without a digest; an Approve from the list sent no digest when the incident's drawer had not shown that round's preview. The approval was then recorded as not bound to a preview, although the round could have had a computed preview that the person did not see; a controller that requires a digest for approvals refused it. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Now the panel reads the preview before it sends an approval. If the read fails, it sends nothing: the incident's drawer opens, says that the preview could not be read and offers Retry. If the drawer has not shown the preview, it opens on it, and the next Approve binds its digest. The approval still goes out without a digest against a controller without the preview route and for a round without a computed preview, and the panel's message after the approval now says so. Reject is sent at once, as before. Checked in tests that run the panel's script under Node.js; it has not run in a browser against a live cluster.

- Documentation: the `kubeneuronctl` reference and the metrics reference described some commands and series wrongly or not at all, and now say what the code does. On the `kubeneuronctl` page, `report` was shown with `--since 30d` and a cost by problem class: the window is `7d` by default, and the cost equivalent is given for each accelerator resource and in total. Time to recover is the median, the 90th percentile and the mean, not the median alone, and the text of `kubeneuronctl report` shows each incident's degraded GPU-hours only for a window whose incidents are all of one GPU resource. `status` prints more than the nodes and incident counts the page named; a new section lists its lines in the order they are printed. The page left out the `completion` command, `--version`, and flags of `acknowledge`, `passwd`, `health-check`, `autonomy` and `audit-events`, and did not name the columns of `pools`, `nodes` and `incidents`. On the metrics page, `kubeneuron_incident_duration_seconds` is observed once when an incident ends, so an incident parked in `NEEDS_HUMAN` is not in it until then. Three agent series were listed with a `node` label that the agent does not set; the dependency profile's vmagent adds `node` when it scrapes an agent. `kubeneuron_auth_failures_total` does not count single sign-on refusals, and the page now says which requests are counted and how a source is throttled. Five series that the controller and the agent export were missing. The page said that no metric label carries an endpoint URL and that a test over every gathered label enforces it, while the operator also exports controller-runtime's `rest_client_requests_total`, whose `host` label is the address of the Kubernetes API server. Other rows now say more exactly what is counted. The `report` window and cost, the time to recover, the duration histogram, the `node` label of the agent series, the throttling sentence and the endpoint URL sentence are in v1.0.0-rc.1 and v1.0.0-rc.2; read from the code. The reference tests that compare the pages with the commands, flags, series and labels of the code no longer list any known difference. No behaviour changed.

- The help text that `/metrics` serves for `kubeneuron_incident_duration_seconds` said that the histogram measures the time to an incident's halting state, which reads as if an incident parked in `NEEDS_HUMAN` were in it. The histogram is observed only when an incident reaches its terminal state, and the help text now says so; the GPU metrics catalog and its reference page say the same. The text is in v1.0.0-rc.1 and v1.0.0-rc.2. The metric's name, labels and buckets did not change, so no query needs a change.

- When the controller restarted, or another controller took over, while a step ran through a node's agent, the incident went back a step and asked for approval again. The action already queued for the agent stayed in the queue. An agent that had not taken it yet was still given it while the new request was open. An agent that had taken it finished it, and its result was accepted whatever the answer to the new request. When that request was rejected, the incident said that KubeNeuron did not run the step, and the audit trail had no entry that the action ran. The controller now continues the step under the approval already given, and the step's time limit counts from when the step started. An action that no agent has taken yet is withdrawn when the incident leaves the step, and it is not continued after a restart when automation or the node is paused, dry-run is on for the installation or the policy, or the step no longer queues that action. Each withdrawal is recorded in the audit trail. An action an agent has already taken cannot be recalled: the audit trail and the handover message say that the step had started on the node, and its result is recorded when the agent reports it. A cordon, a drain or a node replacement, which the controller carries out itself, is still evaluated again after a restart, and asks again if it needs approval. When that request is rejected, the handover message now says that the step had started before the restart, or that the request had already been sent to the provider. During a rolling upgrade, a controller of an earlier release still gives out an action no agent has taken yet by the earlier rule until it is replaced. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. v1.0.0-rc.1 recorded the rejection as "approval rejected" and did not say whether the step ran. Checked in controller and store tests on SQLite and PostgreSQL; it has not run on a live cluster.

- The help texts that `/metrics` serves said for six series something the code does not do; for three of them the GPU metrics catalog and its reference page said the same. `kubeneuron_actions_pending` counts actions not yet claimed by an agent, not those not yet completed. `kubeneuron_degraded_gpus` counts GPUs, not every accelerator, and leaves out dry-run, `cloud-interruption` and `ecc-dbe-history` incidents. `kubeneuron_accelerator_health_ignored_nodes` has five reasons more than its help listed, those of a DRA device taint. `kubeneuron_agent_detections_total` also counts the detection source `aws-neuron-sysfs`. `kubeneuron_destructive_steps_deferred_total` also counts, as `checkpoint_wait`, a step that was held back to wait for checkpoints and not stopped. `kubeneuron_reconcile_seconds` times the successor sweeps and the walk over incidents in the states from `OPEN` to `VERIFYING`; an incident in `NEEDS_HUMAN` is not walked. Ten more help texts now say more exactly what is counted; the metrics reference says the same for `kubeneuron_gate_denials_total`, `kubeneuron_escalations_total` and three rows it described less exactly. The six texts are in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code; so are the ten others. No metric name, label or bucket changed, so no query needs a change.

- The agent's spool metrics now count the events that a replay of its spool delivered before it stopped. When the controller stopped answering partway through a replay batch, or the replay ran out of time, `kubeneuron_agent_events_posted_total` and `kubeneuron_agent_events_rejected_total` left out the events that batch had already delivered or dropped, and `kubeneuron_agent_spool_depth` kept its earlier value. An agent that started with events in its spool showed `kubeneuron_agent_spool_depth` as `0` until its first detection or a complete replay batch, even while the controller could not be reached. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Now these events count when the replay removes them from the spool, and the gauge is set after every replay and when the agent starts; events whose removal from the spool failed stay in it and count when they are sent again. When the spool file was replaced but the sync of its directory failed, the events count as posted or rejected, and the agent logs a warning. After a crash of the node they can come back, be sent and counted again; the controller drops an event it has already accepted by its event ID and refuses a rejected one again. An event that the agent stored while that sync failed counts as spooled and is no longer logged as a failed append. No metric name or label changed. Checked in unit tests; it has not run on a live cluster.

- When a step that runs through a node's agent ran out of time while the agent held its action and had not answered, the controller gave that action to an agent again once its lease ended, as long as the incident was open and not at `NEEDS_HUMAN`, also when it had gone on to another step or waited for an approval. An agent that had started the action, and still had its action journal, did not run it again and reported its outcome, or that the outcome was unknown; an agent that had not started it, because it stopped or the answer to its request was lost, ran it then. The result was stored, and the audit trail got no entry for it. While that action was held, the action of the current step waited behind it. An action of an incident is now given out only while the incident runs a step, and an action of an earlier step is withdrawn when an agent next asks for work, before the action of the current step is given out; the withdrawal is recorded in the audit trail. An answer that the agent sends while it still holds the lease is accepted and recorded in the audit trail as a late result. An answer after the withdrawal is refused, as for any action whose lease ended: the withdrawal entry is then the only record in the audit trail, and KubeNeuron keeps no record of what the action did on the node; the agent logs that it could not send the result and keeps it in its action journal on the node. During a rolling upgrade, a controller of an earlier release still gives out such an action by the earlier rule until it is replaced. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in controller and store tests on SQLite and PostgreSQL; it has not run on a live cluster.

- When the agent's spool already held its bound of 10,000 events and dropping the oldest ones failed, for example because the agent could not write to the spool's directory, the agent logged the new event as a failed spool append, although the event was written to the spool file and flushed to disk. The event did not count in `kubeneuron_agent_events_spooled_total`, and the same detection was stored in the spool again, each time as a new event: by a second source, and, while dropping the oldest events kept failing, by the same source on later reads when the agent read the kernel log from the journal or read AWS Neuron devices. A replay of the spool then sent the controller more than one event for one fault. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Now such an event counts as spooled and is stored once, and the agent logs a warning that the spool holds more events than its bound. The spool keeps the extra events until dropping the oldest ones works for a later event or a replay removes events. No metric name or label changed. Checked in unit tests; it has not run on a live cluster.

- A failed Amazon EKS node group update with the issue code `IpNotAvailable` now has the cause "no free network addresses for a new node", as `InsufficientFreeAddresses` has, so the incident gives the subnet advice. Before, its cause was "no capacity or quota for this machine type" and the incident gave the generic quota advice. Present in v1.0.0-rc.2, read from its code; v1.0.0-rc.1 names no cause for any code. `EniLimitReached`, the account's network interface limit, keeps that cause: check the account's network interface quota. Checked in unit tests; it has not run on a live cluster.

- On a fixed-size AKS pool, a remove-first replacement, which grows the pool before it deletes the old machine, now reads the pool again, until the step's time limit, while the pool has its new size but does not list the new machine. It goes on once the machine is listed. If the machine is not listed by then, the step stops and the incident needs an operator; its message says that the pool is one node larger than before and carries the `kubeneuron-replacing` tag, that the old machine was not deleted, and what to do: list the pool's machines, set the pool to the size you want and remove the tag. Before, the pool was read once, and the step failed as "replacement capacity unavailable" while the pool stayed grown and tagged. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked with a stand-in for the Azure API; it has not run on a live cluster.

- The XID catalog said what KubeNeuron does for five codes differently from the playbooks. XID 64 runs `rma`: cordon, drain, a bundle and a ticket, no GPU reset. XID 74 and XID 94 escalate when a step or the check after it fails, and go to a person when the fault comes back 3 times within 24 h, not by a count per week. XID 43 and XID 46 open the same observe incident as XID 13 and XID 31. The playbook guide's cloud policy example now names `fleet-cloud-replace`; the name it gave before is not a playbook the installer creates, and with a policy copied from the guide the operator refused the whole configuration: the `KubeNeuron` said `ConfigurationValid` `False` with `policy "<name>" references missing playbook "cloud-replace"`, and the controller and the agents kept the configuration they had. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. The other corrections to the playbook guide and the runtime profiles page change no behaviour. Read from the code.

- When an NVIDIA check through `nvidia-smi` failed on a node, the agent's accelerator report carried the error and the first line of `nvidia-smi`'s output. The controller stored the report and returned it to every operator reader of the API, panel sessions included. The report now names the check and a fixed reason; the error and the output stay in the agent's log. A report stored before the upgrade is read with the fixed reason, but the stored report keeps the text until the node's agent reports again or, for a node that is gone, until the controller deletes its report. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- When the agent could not classify an AMD GPU kernel fault line, it wrote the whole line to its log at the default level. It now writes the reason at that level and the line's text only at debug level, as [Data and privacy](docs/data-and-privacy.md) says. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- The controller kept the last accelerator report of a node, with the names and PIDs of the processes holding its GPUs, after the node was gone: the retention periods did not delete it, and no command did. It now deletes the report once the Node object is gone or a Node of the same name with another UID has taken its place. A report is kept while an incident on the node is not over, including one that waits for a person; it is deleted after the incident ends. A report stored by an earlier agent without the Node's UID is deleted when no Node has its name; while a Node of that name exists it stays until that node's agent reports again. A node that comes back reports again. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in the store tests on SQLite and PostgreSQL and in a controller test on SQLite; it has not run on a live cluster.

- After Kubernetes deleted the Node of a node whose agent had registered, the controller kept the node's record with no end: its name, UID, labels, boot ID, the time of the agent's last contact, device counts and GPUs (index, model and UUID). It now deletes the record once 24 hours have passed since the controller saw the Node gone, or the longest `nodeCooldown` of your Automatic policies if that is longer, and no Node of that name exists or the Node of that name has another UID. The record is kept while an incident on the node is not over, including one that waits for a person; while a closed incident on it is itself kept, for a replacement or repair in progress, a successor kept for an operator or an undelivered notice of one; and while an incident stored without its accelerator count remains, because the reports take that incident's GPU count from the record. With `spec.workflowStore.retention.incidents` unset, the default, such an incident is never deleted and the record stays; set the period to end that. The record of a node paused by a `GPUNodeConfig` with `paused: true` is not deleted. A new machine under the same name keeps its own record. A backup of the workflow store taken before the deletion keeps the record. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in the store tests on SQLite and PostgreSQL and in a controller test on SQLite; it has not run on a live cluster.

- After Kubernetes deleted a node's Node object, the operator API still answered requests about the node from its stored record. Readiness, evidence, topology, runtime contract, a health check and a simulation judged it as a node that was there and had no labels, and an incident could be created from an earlier simulation of the node. Once the controller has marked the node's record deleted, and while no Node of that name is back, these requests now answer `404` with `node "<name>" is gone: Kubernetes deleted its Node object`. `GET /api/v1/nodes/{node}` still returns the stored record, with `deleted_at` once the controller has marked it, until the controller deletes the record. A new machine registered under the same name is answered as before. An alert that named such a node, from vmalert or your own Alertmanager, was accepted as an alert for a known node; the controller now drops it, with the log line and the counter it uses for a node it does not know. Present in v1.0.0-rc.2, read from its code; v1.0.0-rc.1 did not mark a deleted node and answered for it as for a live one. Checked in unit tests on SQLite, four of the routes over HTTP; it has not run on a live cluster.

- When the controller could not read a node's device topology, the impact preview left the devices out and did not say so. The preview now carries the warning `TopologyUnavailable` and still lists the workloads. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.

- The API reference's list of impact-preview warnings left out `CheckpointReceiptsUnavailable` and the sentence the controller sends when it could not read the zone constraints of the pods on the node, "The replacement may join another zone of this pool. Zone constraints of the pods on this node could not be read." It now lists both. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2 for the warning and in v1.0.0-rc.2 for the sentence. This correction changes no behaviour. Read from the code.

- `docs/reference-metrics.md` corrected. The controller and every agent also serve the other process's label-less series at `0` (for example `kubeneuron_actions_pending` on every agent), so scope queries by `job`. With `spec.observability.collector` set to `Managed` (what `install.sh` writes on a new installation) or `External`, the operator turns OTLP export on for the controller and the agents; the page said export is off until you set an endpoint. `kubeneuron_events_duplicate_total` counts agent events that were acknowledged and ignored, not refused. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This correction changes no behaviour. Read from the code.

- Design pages corrected. These corrections change no behaviour. Read from the code.
  - `docs/workload-safe-recovery-design.md`: a topology refusal writes no audit row (the page named a `topology-classified` action that does not exist), and the audit actions it lists are rows of the incident audit trail, which is not hash-chained. The controller always holds `get` on `batch/jobs`, `jobset.x-k8s.io/jobsets` and `ray.io` `rayclusters` and `rayjobs`; the page called every RBAC addition conditional. In v1.0.0-rc.1 and v1.0.0-rc.2 the operator's own role also held, at all times, the read verbs on `resourceslices`, `batch/jobs`, the Kueue and Ray resources and `jobsets`, and `patch` on pods, so that it could grant them to the controller; in this release it holds none of them and can only read and bind the controller's roles. The eligibility function and its codes are now as in the code, and `impact_digest` is empty, not null, when no preview was bound. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2.
  - `docs/checkpoint-coordination-design.md`: with the advisory enabled the controller also writes the `kubeneuron.io/checkpoint-advisory*` annotations to the same Pod; the page said it writes only the five request keys. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2.
  - `docs/mig-decision.md`: targeted GPU-pod eviction matches any accelerator resource, including `nvidia.com/mig-*`; the page said it evicts nothing under the device plugin's mixed strategy. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2.

- `docs/reference-cli.md` and `docs/runbooks.md` corrected. These corrections change no behaviour. Read from the code.
  - `docs/reference-cli.md`: `kubeneuronctl nodes topology` prints a two-column list of labels and values, not a table with column headers. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. When the CLI and the controller report different versions, the line that says so links to a release only when the controller's version is a release, and a development build of the CLI, or a controller that reports no version, gets no such line. Wrong in v1.0.0-rc.2.
  - `docs/runbooks.md`: `kubeneuron_gpu_pcie_replays_per_second`, the ECC error rates and the row-remap state of a device are on the Health & Errors board, not on GPU Passport. `KubeNeuronCheckpointAdvisoryUnreachable` also fires when a notice could not be withdrawn after a round ended without its disruption. `KubeNeuronStackRestoreFailing` counts only restore attempts that failed; a restore held for an incident does not raise it, and the `grep` on the page did not match the lines of a failed restore. By hand, set back to `true` only the `nvidia.com/gpu.deploy.<component>` labels that the node annotation `kubeneuron.io/quiesced-accelerator-stack` lists; the page said to set every `nvidia.com/gpu.deploy.*` label, which can turn on a component the cluster had turned off. `GpuRemappedRowsHigh` opens a `row-remap-budget` incident, which the page did not say: the `cloud` policy pack only observes it, and the `bare-metal-alpha` pack runs the `rma` playbook, which cordons the node and asks for approval before the drain. After `KubeNeuronIncidentNeedsHuman` the node stays cordoned only if a step of the incident cordoned it; the page said it always stays cordoned. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2.

- `docs/data-and-privacy.md` named less than KubeNeuron stores, and is corrected. These corrections change no behaviour. Read from the code.
  - `docs/data-and-privacy.md`: an incident opened from an accelerator health profile also records the profile's version, the health source, the other components the Node shows are repairing it and the node's TPU slice. An incident opened from the TPU health metric also records the profile and its version, the signal key and those other components. Of each ResourceSlice the controller also reads `spec.nodeName`. Before a remove-first replacement deletes a node, the audit trail also records whether the node's agent had been seen and the accelerator counts expected per resource name. A `cloud-interruption` incident also records, for each notice, when it was seen, whether its source sends it only once, when the cloud sent it if the source says, and a key, which on AKS holds the time the `VMEventScheduled` condition last changed. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2.

- `hack/hw-e2e.sh`: when the sweep failed for one cluster, the reaper stopped and did not sweep the clusters after it. It now goes on to the next cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in an offline test against a scripted AWS CLI; it has not run against a cloud account.

- Pages and the README corrected where they disagreed with the code. These corrections change no behaviour. Read from the code, except the line marked otherwise.
  - `docs/operations.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: released controllers do have the `checkpointAdvisory` field; the notification summary is one line when no preview could be computed and two to four otherwise, not three; a diagnostic the agent does not support ends as `failed`, not as an `unsupported` result; `GpuExporterDown` reads the exporter's scrape `up` series, not one of the nine series (also in `deploy/kubernetes/dependencies/README.md`); a replacement incident closes only after the controller has verified the new node, not when the old Node object disappears; the `/lib64` mount goes to the first adapter that has `libDirs`, also when node-level actions are off; the page said the two observability phases of the hardware test had run on hardware — no v1.0.0 release candidate run called them (read from the run records).
  - `docs/reference-api.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: the tenant and cluster of a runtime contract qualification come from the node labels `kubeneuron.io/tenant` and `kubeneuron.io/cluster`, which KubeNeuron does not set or protect; the page called them controller-owned. An autonomy plan matches nodes by the same labels; the page called that a tenant/cluster boundary.
  - `docs/accelerator-health.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: a fault is left out only while an incident of the same node and class is open; a tree with more than 64 `neuron<N>` directories is not read at all.
  - `docs/reference-capabilities.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: AMD SMI is not read in an operator-managed installation; node inventory counts only the recognised vendor domains; the agent also posts an observation-only `aws` report and there are five built-in vendor names; five Grafana boards are generated and `kubeneuron-dashboard.json` is maintained by hand.
  - `docs/troubleshooting.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: a token that is not accepted gets `401`; a certificate valid for more than 100 days or with another installation's URI SAN gets `403`, and neither log says which check failed.
  - `docs/index.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: the agent does listen, on plain HTTP port 9402, for probes and metrics.
  - `README.md` and `docs/design.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: the labels that agent registration cannot overwrite are the ones read from the Kubernetes Node, `kubeneuron.io/tenant` and `kubeneuron.io/cluster` among them; the pages called them controller-owned.
  - `docs/product-tour.md` and `docs/developer-demo.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: the compiler forces approval for `Reboot`, `RecycleNode` and `ReplaceNode` (there is no `ResetDevice` action); an approval waits until `spec.approvals.ttl` runs out, 12 hours by default; the board has 35 panels; the demo runs the controller in-process with the sample playbooks in `configs/`; the agent runs on the nodes `spec.agent.nodeSelector` selects, every node when unset; the dry-run test parks at the drain step first.
  - `docs/hw-e2e-dispatch.md` and `docs/release-checklist.md`. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2: the scripts set no IAM permissions boundary, so a policy that requires one makes cluster creation fail; one repository variable arms both the reaper and the weekly run, and both are skipped while it is unset; the adapter contract modules are tagged at `v0.1.0` and required without `replace`.

- `docs/operations.md`, `docs/reference-api.md`, `docs/data-and-privacy.md` and `docs/hw-e2e-dispatch.md` named less than KubeNeuron does, and are corrected. These corrections change no behaviour. Read from the code.
  - `docs/operations.md`: without node-level actions no adapter `devices` are mounted (missing in v1.0.0-rc.1 and v1.0.0-rc.2), and `spec.agent.hostTooling` is not applied except its `dcgmEndpoint` (missing in v1.0.0-rc.1).
  - `docs/reference-api.md`: the development-only controller flag `-allow-insecure-webhook` turns off the webhook token; a password or SSO session lasts 12 hours; the impact-preview record also carries `affected_jobs` and `affected_jobs_unavailable`, and every caller with the operator `get` permission receives the whole record, including workload namespaces, Pod names and owner names; the fleet readiness `tenant` and `cluster` filters read node labels that KubeNeuron does not set or protect (missing in v1.0.0-rc.1 and v1.0.0-rc.2); the record's `zone_constraints` (missing in v1.0.0-rc.2).
  - `docs/data-and-privacy.md`: who can read the impact-preview record (missing in v1.0.0-rc.1 and v1.0.0-rc.2).
  - `docs/hw-e2e-dispatch.md`: the IAM role actions, the ECR permissions and the IAM OIDC provider the hardware test needs; the sweep does not delete a leftover OIDC provider (missing in v1.0.0-rc.1 and v1.0.0-rc.2).

- Accelerator health view: when the controller could not read the DRA ResourceSlices, the view had no row for the `dra` source; the failure was only logged and counted in `kubeneuron_dra_health_reads_total`, and only a device whose fault was already pending was marked `unknown`. `GET /api/v1/accelerator-health` and `kubeneuronctl health` now show one `dra` row with the state `unknown`, the time of the failed read and one of the reasons `forbidden`, `timeout`, `list-failed`, `bounds-exceeded` or `dynamic-client-unavailable`. The API server's error text is not shown. The row goes away after the next successful read. A cluster that serves no ResourceSlices gets no row. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in unit tests; it has not run on a live cluster.

- Statements about hardware runs of 0.x builds are removed from `docs/operations.md`, `docs/product-tour.md`, `docs/hw-e2e-dispatch.md`, `docs/reference-capabilities.md`, `docs/reference-api.md`, `docs/playbook-authoring.md`, `docs/bare-metal.md`, `docs/design.md`, the two design records and `docs/reference-gpu-metrics.md`. No record of those runs is kept. In the capability matrix no cell is marked "hardware-validated" any more: the cells that were (kernel-log detection, polled telemetry, XID catalog, accelerator inventory, Kubernetes GPU inventory, quiesce / restore, vendor diagnostics, cordon / drain) now say "hardware evidence limited", with what the runs under Live cloud evidence showed, or "not hardware-validated"; the notes on reset refusal, node reboot and uncordon cite those runs; the status definitions point to that section, which now lists what those runs showed. Sentences that said a GPU reset is impossible on every virtualized node now say where that was seen. The GPU metric catalog cell for field 230 on the Tesla T4 is `declared`, not `validated`. The statements are on the pages of v1.0.0-rc.1 and v1.0.0-rc.2. This changes no behaviour.

- Two diagrams of the pinned upstream-operator profile were incomplete or wrong. The diagram in the dependencies README showed only dcgm-exporter as a scrape target and sent every `KubeNeuron*` alert to the human receiver; the profile also scrapes the controller, the agents and the operator, and `KubeNeuronAgentDown` goes to the controller webhook together with the `Gpu*` alerts. The data-flow diagram in the design document listed node_exporter, which the profile does not scrape, and left out the controller and the operator. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- A released installer took the digests of the controller and agent images from the environment variables `CONTROLLER_DIGEST` and `AGENT_DIGEST` when they were set, in place of the digests stamped into it at release. The variables were not documented. A released installer now carries its digests as fixed values and does not read these variables; `--controller-image` and `--agent-image` remain the way to install another image. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in an installer test; it has not run in a release.

- `install.sh --manifest FILE --version latest`, run from an installer that is not a released one (a repository checkout), applied the CRDs and the operator and then stopped: it set the images to `controller:latest` and `agent:latest`, which the KubeNeuron CRD refuses. On a re-run this left the operator upgraded and the installation on its old images. The installer now refuses this combination before it applies anything. A released installer was not affected: it uses the digests stamped into it. Present in v1.0.0-rc.1 and v1.0.0-rc.2. Checked in an installer test.

- The Automatic-mode warning in the Helm chart's `values.yaml` spoke of node pools and fault classes "you list here" and of the policy "you set here", though the chart has no policy values and creates no policy. It now points to the GPURemediationPolicy. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes a comment only, no behaviour.

- The `agentAdapters` comment in the Helm chart's `values.yaml` and the chart README showed an `amd` entry without saying that the published agent image registers only the NVIDIA adapter. With that image a vendor without a registered adapter gets a not-ready report on every node; it is not skipped. Both places now say so. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- The data and privacy page said that the installer downloads the install manifest from GitHub Releases, and did not name the `--manifest` case. With `--manifest` the installer applies that file and does not contact GitHub, whether or not `--version` is given. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- The field descriptions of the custom resources, the text `kubectl explain` shows, said more than the product does in several places, and the pages that repeat them are corrected with them. `spec.safety.nodeLevelActions` takes effect only when the operator allows node-level actions, and `spec.agent.hostTooling` and the adapters' `devices` apply only while they are in effect. While impact previews are enabled, an approve whose impact digest is not that of the current preview is refused also without `requireForApproval`. The degraded-node taint is applied only with `executionMode: Enabled`. A policy's `mode: Automatic` authorises steps only for an incident whose playbook, or a playbook it escalates to, recycles or replaces the node, and never a node-level action. A runtime profile's `runtimeVersion` is compared by major and minor number. The runtime does not act on a `GPUAutonomyPlan` resource, and an autonomy plan created through the API runs as a simulation only. Wrong in v1.0.0-rc.1 and v1.0.0-rc.2. This changes the documentation only, no behaviour.

- A GPUPlaybook with a `RecycleNode` or `ReplaceNode` step whose approval was not `Required` was accepted when it was created. The configuration of the whole installation then failed to compile: the KubeNeuron resource showed ConfigurationValid=False and Ready=False, the previous configuration stayed in force, and the playbook never ran. Such a playbook is now refused when it is created or its spec is changed, with "Reboot, RecycleNode and ReplaceNode steps require approval Required". One that is already stored stays stored, and still fails the compile, until its approval is fixed. On Kubernetes 1.30 or newer it accepts changes of its metadata and status, and a change of its spec is refused unless it fixes the approval; seen on Kubernetes 1.33. On Kubernetes 1.29 every write to it is refused until its approval is fixed, including the operator's status updates, so its status no longer changes; it can still be corrected in one change or deleted; seen on Kubernetes 1.29. Checked against the API servers of kind clusters; it has not run on a live cluster. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- Under a remediation policy with `mode: Automatic`, a Drain or evict step that the playbook left without approval (`approval: None`, or no approval set) started at once, without the policy's checks: its node pools, qualified profiles, concurrency, unhealthy-node limit and cool-down, and before a Drain the checkpoint age, were not checked. On an incident the policy recovers automatically such a step now goes through those checks like a step with approval Required: it starts within the limits, waits at a limit, or goes to a person. A Cordon step is not held, and an incident whose playbook, with the playbooks it escalates to, neither recycles nor replaces the node is not affected. No playbook shipped with KubeNeuron has such a step. The cordon, drain, replace example under "GPU reset on cloud VMs: recycle or replace the instance" in docs/operations.md has a Drain without approval, and so does the recycle example that followed it in v1.0.0-rc.1 and v1.0.0-rc.2: a playbook copied from either could drain nodes outside the policy's node pools or past its limits. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- A GPUAutonomyPlan whose `evidence.maxAge` was zero written other than `0s`, such as `0m`, was accepted as valid. A value of zero now makes the plan Invalid however it is written. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- With `spec.agent.hostTooling.dcgmEndpoint` set and no DCGM client on the node, the health report listed DCGM as a source the agent could not read for the nine XID classes, with the reason `xid-field-unavailable`. That reason was wrong: without a client the agent does not read DCGM at all, and it said so at most in an Info log line. The agent now leaves those rows out of its report and logs a warning at start that names `dcgmEndpoint` and `dcgmiPath` and says DCGM is not read on this node. In `kubeneuronctl health` the XID classes keep their kernel-log rows, and `kubeneuron_agent_signal_source_unavailable{source="nvidia-dcgm"}` stays 1. Present in v1.0.0-rc.1 and v1.0.0-rc.2.

- The install page said that with `grafana.mode: External` you get "your own Grafana at `endpoint`", and the field's description did not say that nothing reads `spec.observability.grafana.endpoint`: it is required with External, and KubeNeuron does not call it or link to it. `spec.workflowStore.database` had no description: it selects nothing, and with Postgres the database is the one named in the DSN of `secretRef`. The two descriptions and the install page now say so. The install page sentence was wrong in v1.0.0-rc.1 and v1.0.0-rc.2; the descriptions were as described in both. This changes the documentation only, no behaviour.

- `kubeneuronctl remediate`, `POST /api/v1/incidents` and an incident created from a simulation now find the GPU by its UUID. Before, `--gpu` alone opened an incident for the whole node, not for that GPU. `--gpu-uuid` alone was sent with index 0, an incident created from a simulation had index 0 as well, and the API accepted any index with a UUID: the playbook steps that check or wait for an idle GPU read the GPU at that index, not the one named, so they could pass while the named GPU was busy, or wait on another GPU. The step that quiesces the accelerator host read the persistence mode of the GPU at that index and acted on the named GPU with it: the named GPU could end with persistence mode on when it was off before, or keep it on, so that the step failed because the GPU stayed held. Nothing was set on the GPU at that index. The reset step finds the GPU by its UUID, runs its own idle check on that GPU, and refuses to start when the index in the request is not that GPU's, so no other GPU was reset this way. Now the server takes the index of the GPU that the UUID names, as the node's agent last reported it; `--gpu` and `gpu_index` are optional and must be that index; `kubeneuronctl remediate` reads that index from the node before it sends the request, so the index is also right with a controller of an earlier version; and the steps that read a GPU by index refuse to start when the GPU with the UUID is not at that index on the node. The old behaviour was present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code; the new one is covered by tests, not run on a live cluster.

- Help and reference texts now say: agent `--amd-smi` is used only with `--amd-detection`; controller `-cloud-region` is read for AWS only; `--actor` is recorded only with the shared operator token; `audit-events --actor` matches the recorded name exactly, so events written with the shared token are found as `token:<name>`; and when more than one token source is set, `kubeneuronctl` uses `--token-file`, then `--token`, then `KUBENEURONCTL_TOKEN`. This changes help and documentation only, no behaviour.

- `kubeneuronctl health-check --device-id` and the `device_id` of `POST /api/v1/health-checks` do not narrow the diagnostic: it runs on the whole node, and the device is only recorded with the run. The flag's help said "optional physical device ID", and no page said what the field does. The help and the API and CLI references now say so, and `kubeneuronctl health-check` prints it when `--device-id` is set. The behaviour and the help were the same in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. No change to what the diagnostic does.

- An agent that found no NVIDIA tooling on its node ran on a stand-in driver that lists no GPU and answers "idle" to every idle question. With node-level actions on and no `spec.agent.hostTooling`, an `IdleCheck` or `WaitIdle` step for an incident that names a GPU therefore passed without the GPU having been checked, and the playbook went on to its next step, in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. The agent now runs without GPUs in that case: both steps are refused before they start, with `no NVIDIA GPU on this node` or `no usable NVIDIA driver tooling in the agent`, and the incident goes to a person (`NEEDS_HUMAN`). The stand-in driver is left only behind the agent's `-fake-gpu` flag, for development and the simulator. Covered by tests, not run on a live cluster.
- A verify step of a playbook (`VerifyNodeHealth`, `VerifyGPUHealth`) passed at once on the last heartbeat of the node's agent, also when the agent had sent it before the step before the verify step. An agent answers a `Reboot` step when it has issued the command, so the verify step after it could pass while the node was going down, and the `Uncordon` after that returned the node to service. The reboot playbook of the bare-metal-alpha pack has these steps in this order, and its drain-and-reset playbook has the same verify step after the GPU reset. A verify step waits for a heartbeat of the node's agent received after the step before it ended. After a `Reboot` in the same playbook run it also waits for a boot ID that is set and differs from the one the agent had when the reboot was sent. For an incident that names a GPU, `VerifyGPUHealth` also looks at the agent's accelerator report. It needs that report for an NVIDIA GPU on a node that an `AcceleratorRuntimeProfile` selects: the report must list the GPU and be stamped by the agent more than a minute after the step before it ended. On any other node the step passes on the heartbeat and the boot ID alone, and no GPU is looked at; if the agent has sent a report for that vendor in the last five minutes, the report must be from after the step before and list the GPU. No node has a runtime profile unless you created one. When KubeNeuron cannot tell whether a profile selects the node, the step does not pass. A report that lists the GPU is not a check of the GPU's health. At the step's timeout the step fails, its audit entry says what was missing, and the playbook's failure path runs; the `Uncordon` after it does not. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.
- `EvictGPUWorkload` missed pods that hold a GPU without requesting an accelerator resource, and ended while the evicted pods were still on the node. The step counted a pod only when one of its containers requested an accelerator resource, and it ended as soon as the API server had accepted the evictions, so the step after it could start while those pods were still running. Now a pod also counts when one of its volumes is a hostPath to `/dev` or to a device file under `/dev/nvidia`, `/dev/kfd`, `/dev/dri`, `/dev/accel` or `/dev/neuron`, or when one of its ResourceClaims has a device allocated by the `gpu.nvidia.com`, `gpu.amd.com` or `neuron.aws.com` DRA driver. A claim of any other driver does not count. DaemonSet and mirror pods are not counted through a volume or a claim, and a privileged container with no such volume is not counted. The step asks the same pods to checkpoint that it evicts; the impact preview, the approval-time checkpoint advisory and the dry-run count use the same rule. After the evictions the step waits until none of the evicted pods is left on the node. At its timeout it fails with `evicted pods still on <node>: <n> (<namespace/name>, …)` and the playbook's failure path runs. When a claim of a pod cannot be read, or has not been created yet, the step fails with `cannot tell whether pod <namespace>/<name> holds a GPU: its resource claim "<claim>" could not be read (<reason>); nothing was evicted`, before any pod is asked to checkpoint. The impact preview, the advisory and the dry-run count do not fail in that case: they count the pod as using a GPU. The preview marks it with `claim_unreadable: <reason>` and the warning `ResourceClaimUnreadable`. Such a pod is shown as using a GPU although it may not be. On a cluster that does not serve `resource.k8s.io/v1`, the reason for a pod that references a claim and is not counted in another way is `not-found`. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a live cluster.
- The agent's idle check no longer takes a GPU as idle when its process list from nvidia-smi has a line that is not a process ID. The check reads the list with `nvidia-smi --query-compute-apps=pid`: an empty list is idle, and a list of process IDs is not idle, both as before. A list with any other line, such as `[N/A]` or `[Insufficient Permissions]`, alone or next to a process ID, now fails the check with `cannot tell whether GPU <n> is idle: the process list had a line that is not a process ID`. Before, a list of only one `[N/A]` line counted as idle; any other list with a line that is not a process ID was a `not_idle` refusal. Now an idle check step fails with that text, a wait for an idle GPU keeps asking and fails at its timeout with that text, and a GPU reset is refused before it starts with that text, where it names the GPU by its UUID. This failure is not a `not_idle` refusal and is not counted under that reason of `kubeneuron_destructive_steps_deferred_total`; such a list was a `not_idle` refusal before, unless it was that one `[N/A]` line, and is not one now. The line that nvidia-smi printed goes to the agent's log only. On a node where nvidia-smi prints one `[N/A]` line for a GPU, an idle check step and a wait for an idle GPU now fail where they passed before, and a GPU reset is refused where before it went on to its check of the processes that hold the device; see docs/upgrade.md. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a node with a GPU.
- An incident in `VERIFYING` no longer takes an agent heartbeat or an accelerator report from before its last step ended as a sign that the node recovered. Before, the controller asked only that the heartbeat and the report be at most 5 minutes old when the quiet window had passed, so an incident could resolve on evidence from before the step ended; a node that the incident had cordoned is then uncordoned. With `spec.safety.verifyQuietWindow` of 5 minutes or less this could happen on any node; with a longer window, such as the default 10 minutes, only when the agent's clock is ahead of the controller's. Now the heartbeat counts only if the controller received it after the incident entered `VERIFYING`, and an accelerator report (the NVIDIA runtime report, or the observation-only report of another vendor) counts only if it is stamped by the agent more than a minute after that. An incident enters `VERIFYING` when its last step has ended, or later. A node that no runtime profile selects, and a vendor without an adapter, still pass on the heartbeat alone, which must also be received after that. Until such evidence comes the incident stays in `VERIFYING`, and a `verify-waiting` entry of its audit trail says `no agent heartbeat since the last step ended` or, for example, `no nvidia accelerator report since the last step ended`; with none by the evidence deadline it goes to a person, as before, and the hand-over's audit entry gives that as the cause. A report from before the step ended can still count when the agent's clock is more than a minute ahead of the controller's: the check goes by the agent's stamp and does not reject a stamp from the future. A controller restart does not change the rule: the time the incident entered `VERIFYING` is stored with it. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- The limits on concurrent remediations (`spec.safety.maxConcurrentRemediations`) and on concurrent reboots (`spec.safety.maxConcurrentReboots`) could admit more than configured after a controller started or took the lead. A controller that starts counts the remediations in progress from its workflow store. When that read failed, it logged a warning, did not try again, and went on with both counts at zero: a remediation already in progress did not count against the remediation limit until it ended, and a reboot or driver reinstall step running at that moment did not count against the reboot limit until it ended. New remediations and reboots could be admitted beside them. Now, until the count has succeeded, the controller admits no new remediation and no reboot or driver reinstall step; a remediation that already holds its slot goes on with its other steps. The count is tried again on every reconcile pass. An incident held back this way keeps its state and gets no audit entry. The controller log has the warning `counting the remediations in progress failed; no new remediation and no reboot-class step is admitted until they are counted, retried on each reconcile pass` once, and at each try `safety gate denied step, will retry` with the reason `the remediations already in progress are not counted yet: this controller could not read them from the workflow store when it took the lead`; the metric `kubeneuron_gate_denials_total` counts up. When the count succeeds, the log says `counted the remediations in progress; new remediations and reboot-class steps are admitted again`. A step that was running at the start and that the controller cannot resolve, for example because its playbook is no longer in the configuration, now counts against the reboot limit until it ends, and a reboot on another node can wait for it; before, it did not count against the reboot limit. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- Drain could report a node as drained while a pod with no controller, whose deletion had already been requested, was still running on it. Without `params.force`, Drain did not evict such a pod and did not count it while it waited for the node to empty; a long grace period or a finalizer can keep such a pod on the node. The playbook's next step, such as a GPU reset or a reboot, could then start while the pod still held the GPU. Now Drain waits until such a pod is gone, within the step's `timeout`. If it is still there at the timeout, the step fails, as it does for any other pod left. The error of a Drain that times out now names up to five of the pods left, for example `drain of <node> timed out with 2 pods remaining (<namespace>/<name>, <namespace>/<name>): context deadline exceeded`; it is in the detail of the step's entry in the incident's audit trail. DaemonSet pods, mirror pods and finished pods are not waited for, as before. With `params.force` such a pod is evicted again and waited for, as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- After a controller restart, a playbook step that had been changed in the configuration could be recorded as done with the result of the action that was at its place before. This happened when the action of an agent step was queued, the controller restarted or lost the lead before it recorded the step's end, and in the meantime the step at that place in the playbook was changed to another action or to other parameters. The step run again got the same action ID, which comes from the incident, the step's place and the attempt; the controller waited for the earlier action if the agent had not answered it yet, took its result and output as the step's own, never sent the step's own action to the node, and the playbook went on. Now the controller compares the stored action with the step's own, by type and by the parameters the step sets, apart from the four the controller fills in itself (`boot_id`, `orphaned_incident`, `gpu_uuid`, `gpu_index`). When they differ and no agent has taken the earlier action, the controller withdraws it and queues the step's own action under the same ID, under an `Approval` policy after a new approval. The withdrawal is recorded in the audit trail, or only in the controller log when an automation pause, its lifting, or a change of the installation's `spec.safety.executionMode` from or to `Enabled` cancelled the action. When an agent has taken the earlier action, the step fails and its own action is not sent to the node. Its audit entry says `FAILED: the action ID of this step already holds a different action, so this step's action was not sent to the node`, and notifications carry the same sentence. An earlier action that an agent has answered stays as it is. One that an agent holds under an unexpired lease is left to finish, and its result is recorded in the audit trail when it arrives. One whose lease ended without an answer is withdrawn and is not queued again. What follows a failed step is the same as for any other: the playbook named in `spec.onFailure.playbookRef` (`on_failure.escalate_to` in a playbook file) runs, or with none the incident goes to a person; the changed step itself is not run for that incident. A restarted step that was not changed in the configuration still ends with its own stored result, and no second action is sent. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests on SQLite; the case of an automation pause or a change of `executionMode` is read from the code; it has not run on a cluster.
- After a controller restart under dry-run, a step whose action the node's agent had already taken was recorded as simulated. This happened when the controller restarted while the action of an agent step was queued, and dry-run was switched on for the installation before the controller came back. The step was walked back and run again as a simulation, although the agent had taken the action, which ran or could have run on the node. The incident's audit trail then said `DRY-RUN: would execute <action> on <node>` and `step-outcome: simulating <action>`, and the recovery report did not count the step as a remediation: an incident with no other remediation step was reported as `closed without verified recovery` (`observed_only` in the API). Now, when the agent has answered the action or still holds it under an unexpired lease, the restarted controller resumes the step, waits for the result within the step's `timeout`, and records the step with its real result: `step-outcome: executing <action>` when the action succeeded, `step-outcome: unknown <action>` with a `FAILED:` entry when it failed or did not finish in time. An action that the agent has not taken is withdrawn and the step is simulated, as before; the steps that follow are simulated, as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster. Also in this change: wherever a restarted controller does not continue a step (automation or the node is paused, or dry-run is on for the installation or the policy) and an agent took the step's action and did not answer before its lease ended, the step fails once with `FAILED: the controller restarted while this step was held, and the agent that took its action did not answer before its lease ended; the action may have run on the node`. The step is not recorded as simulated, the action is withdrawn, the withdrawal is recorded in the audit trail, after the withdrawal no agent is given the action again, and no approval is asked for that step again. One limit: under a policy switched to `DryRun` after the incident opened, an agent that asks for work after the controller restarts and before its first pass (within about 10 seconds) can be given again an action whose lease had ended, and the action may run on the node a second time. The step then continues and is recorded with that action's result; nothing is withdrawn. Under an automation pause, a node pause or installation dry-run this cannot happen: the agent is given only `restore_accelerator_host`.
- Pausing a node did not stop an action already queued for its agent. A `GPUNodeConfig` with `paused: true` held only the steps that had not started: the agent could still be given the action of the step in progress and run it, and also a queued Quick or Extended health check. Now the agent of a paused node is given only `restore_accelerator_host`. When the pause comes while a step waits for its agent, an action that no agent holds is withdrawn and the incident goes back to `EVALUATING` and waits there: its audit trail says `the node was paused by a GPUNodeConfig before any agent took the step's action` and has a `withdraw-action` entry, and no step outcome is recorded, because the step did not run. After the pause is lifted, that step is evaluated again, and asks for approval again if it needs approval. An action that an agent holds under an unexpired lease is not stopped: it may be running, the controller waits for it, and its result is recorded as the step's result. If the lease ends without an answer, the step fails at once, while the node is still paused: the trail has `step-outcome: unknown <action>` and `FAILED: the node was paused by a GPUNodeConfig, and the agent that took the step's action did not answer before its lease ended; the action may have run on the node`, the action is withdrawn and is not given to an agent again, and no approval is asked for that step again. The incident then goes on as after any failed step: to the next playbook if one is configured, whose first step waits until the pause is lifted, or to `NEEDS_HUMAN`. A `GPUReset` step goes to `NEEDS_HUMAN` without trying the next playbook, because KubeNeuron cannot confirm whether the reset ran. A `Reboot` step does the same, unless the next playbook has no step that the node's agent runs (for example only `ReplaceNode` or `RecycleNode`) and the attempt limit is not used up: then the incident goes to that playbook, whose first step waits until the pause is lifted. Two limits remain. A step that the controller carries out itself (cordon, drain, eviction, recycling or replacing the node, and the GPU Operator half of `QuiesceAcceleratorStack`) and that has already started is not stopped by a node pause and runs to its end; the next step waits. And if the pause comes while a `QuiesceAcceleratorStack` step waits for its agent, the GPU Operator components that step switched off, GPU monitoring among them, stay off on that node for the whole pause. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- A playbook's cooldown or the flap history could be lost at a controller restart. KubeNeuron stores both and restores them at start, but it wrote them after it had recorded the incident as `RESOLVED` and did not try a failed write again, so they were lost when that write failed and the controller stopped or lost leadership before its next write, or when it stopped between the two. The same playbook could then run again on the same target (the GPU for a GPU incident, the node for a node incident) inside its cooldown, and an incident that would have gone to `NEEDS_HUMAN` as flapping (`flapCount` times within `flapWindow`, 3 and 24h by default) was remediated by automation again. Now, at start, the controller also reads the resolved incidents back from its store and rebuilds both from them. A cooldown is rebuilt from a resolution that followed the playbook's verification, counted from the time of that resolution with the cooldown the playbook has now; a longer cooldown the controller already holds is kept. No cooldown is rebuilt for a playbook that is no longer in the configuration or whose cooldown is 0, for a resolution recorded under dry-run (of the installation or the policy), or for an incident that would be simulated now. The flap history is rebuilt from the incidents opened and resolved within the flap window; resolutions under dry-run count there, as before. A resolution by a person (`kubeneuronctl resolve`) rebuilds neither. The check that admits no new remediation and no reboot-class step until the remediations in progress are counted now also waits for this read, and incidents in `OPEN` wait until it succeeds; incidents past `OPEN` otherwise go on. The only sign is in the controller's JSON log, once per failure period: a `WARN` line with the `msg` `counting the remediations in progress failed; no new remediation and no reboot-class step is admitted until they are counted, retried on each reconcile pass`; there is no audit entry, metric or condition. The read is tried again on each reconcile pass, and when it succeeds an `INFO` line has the `msg` `counted the remediations in progress; new remediations and reboot-class steps are admitted again`. If that line does not come, check that the controller can reach its store. No migration is needed. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- A `ReplaceNode` step that removes the node first ended before the cloud reported the machine as deleted. On AWS the step ended as soon as the terminate request was accepted, while the instance could still be in the `shutting-down` state; on Azure, and on GCP in a node pool with the autoscaler, it ended when the cloud's delete operation finished, without reading that the machine was gone. Nothing read the old machine afterwards: the verification that follows looks at the new node only. In v1.0.0-rc.2 on AWS and Azure the incident's audit trail got a `remove-first-delete-confirmed` entry at that moment; on GCP in a node pool with the autoscaler, and in v1.0.0-rc.1 on AWS and Azure as well, no removal was recorded and the step ended at the same point with the result `terminated the instance behind <node>; the autoscaler will replace it`. A GKE node pool of fixed size already waited until the instance left the pool, and that is unchanged. Now the step waits until the cloud reports the machine as deleted: on AWS the instance is in the `terminated` state; on GCP the node pool's instance group no longer has the machine and Compute Engine does not find it; on Azure the node pool no longer has the machine. Only then is `remove-first-delete-confirmed` recorded and the step ends. That the Node object has gone from the cluster is not enough. The replacement machine is not requested later because of this; only the step ends later. If the cloud has not reported the machine as deleted by the step's `timeout`, the step fails. Its audit entry says `FAILED: ` followed by the cause, and the notification and the hand-over carry the same cause, one of: `KubeNeuron sent the delete, and the cloud still listed the machine when the step timed out`; `KubeNeuron sent the delete, and the cloud was still deleting the machine when the step timed out`; `KubeNeuron sent the delete, and when the step timed out the cloud listed a machine by that name that KubeNeuron could not confirm as the original one`; `KubeNeuron sent the delete, and could not read whether the machine was deleted before the step timed out`. The timeout does not send the delete again. With the installer's cloud pack no playbook follows, and the incident goes to `NEEDS_HUMAN`. Where your configuration names a next playbook, it runs: its cordon and drain are not held back, and a `ReplaceNode` step in it fails with `platform.replace_node: check the recorded outcome of remove-first operation <op> before another delete` while the removal is not settled. The machine is still watched after the step failed, also when the incident is in `NEEDS_HUMAN`: when the cloud reports it as deleted, `remove-first-delete-confirmed` is recorded and the incident's state does not change; if that has not happened an hour after the removal started, a `remove-first-needs-operator` entry asks a person to check the machine and the size of the pool and then to run `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"`. An incident that is already in `NEEDS_HUMAN`, or already ended as `RESOLVED`, `SUPERSEDED` or `EXPIRED`, keeps its state and gets that entry in its audit trail only, with no new notification; `kubeneuronctl incidents show <id>` prints the command to run. After such a failed step, check in the cloud whether the machine is gone before you act on the node. While the removal is not confirmed, the hand-over and the notification now say `KubeNeuron has not confirmed that the removal of node <node> from pool <pool> completed: check the original machine and the size of the pool before you act on the node` and name `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"` instead of `kubeneuronctl resolve <id>`. That command is accepted also when the removal was confirmed after the hand-over: it then closes the incident with your reason. A plain `resolve` is not refused: it closes the incident and leaves the removal open; the removal is still watched, and `--cloud-operation-settled` still works while it is open. After a controller restart during the wait the incident waits in `EVALUATING` while the removal is not settled; when the machine is read as deleted, the step ends with the result `confirmed removal of the original machine`. The earlier rule for a restart is unchanged: under an `Automatic` policy, when the controller restarts while the step is still in progress and the machine is read as still the same one, the delete can be sent again; after the step has failed at its timeout it is not sent again, and under `Approval` it never is. Also in this change: on a GKE node pool of fixed size, a hand-over that comes while a removal already sent is not confirmed has the same sentence and the same command, and the command is accepted there also after the pool was read back at its size. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests. The wait until the cloud reports the machine as deleted also ran on a kind cluster with a simulated cloud API for AWS and for Azure, and once each on Amazon EKS, on AKS and on a GKE node pool under the cluster autoscaler, on clusters with NVIDIA T4 nodes. The step's timeout, the hand-over and the `--cloud-operation-settled` command after it are checked in unit tests only and have not run against a real cloud.
- The repair of a node could stay reserved for a closed incident for good. `kubeneuronctl resolve` closes an incident, in every open state except `EXECUTING`, also while its cloud operation is still open: the removal of the node, or the replacement node requested first. The repair of that node then stays reserved for the closed incident until the operation ends. When the operation ended without asking for a person, nothing released it: `kubeneuronctl resolve <id> --cloud-operation-settled` was refused with `Incident <id> has no open cloud operation to mark as settled.`, and the incident was already closed. Where a Node of that name was still in the cluster, the same machine or another one registered under the name, later incidents on it stayed in `EVALUATING` with one `wait-for-node-repair` audit entry, `node repair is owned by incident <id>`, and nothing after it. Where the Node was gone, they were closed as replaced. An operation could be open at such a close in both releases where the replacement node is requested first, on AWS, GCP and Azure; where the node is removed first, on a GKE node pool of fixed size in both releases and on AWS and Azure in v1.0.0-rc.2. Now the controller releases the repair on its next pass once the operation has ended: the closed incident gets a `release-node-repair` audit entry and each waiting incident a `node-repair-released` entry. A waiting incident then goes on as if the operation had ended before the close: where the node is still the same machine, it runs its own playbook, with its own approval under an `Approval` policy. An operation that asks for a person (`remove-first-needs-operator` or `successor-needs-operator` in the audit trail) keeps the repair reserved until `kubeneuronctl resolve <id> --cloud-operation-settled`. Incidents closed before the upgrade are released the same way after it. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests, the store query on SQLite and PostgreSQL as well; it has not run on a cluster.
- A change to the configuration files that failed to load did not take effect, and only the controller log said so. The controller re-reads its configuration files every 15 seconds. When a file did not parse or validate, it kept the whole configuration it had loaded before and went on starting steps under it: a maintenance window added in that change held nothing, and an automatic or an approved step could start inside it. The only sign was in the controller log, the line `runtime configuration reload failed; keeping previous configuration` on every poll; when a file could not be read, nothing was logged. Now, from the first failed poll, no step other than a `notify.*` step starts until the files load, and a file that cannot be read logs the same line. A step that is already running goes on. The configuration loaded before still stays in force until then. A single failed poll shows only the log line. When the next poll fails too, the incident's audit trail gets a `recovery-held` entry that ends with ``the controller has failed to load its configuration files and still runs the configuration it loaded before; the step is retried when the files load. To check, find `runtime configuration reload failed` in the controller log and correct what it reports``; a node pool that waits for a resize to be repeated gets a `remove-first-held` entry with the same cause; `GET /api/v1/runtime-config` returns `reload_failed_at`; `kubeneuronctl status` prints a line that begins `the controller has failed to load its configuration files since <time>`; and a `config_not_loaded` notice is sent, once per failing set of files (again after a controller restart or a change of leader). An approval given meanwhile stays recorded. In v1.0.0-rc.1 this was so in every installation. In v1.0.0-rc.2 an installation managed by the operator, which is what `install.sh` and the Helm chart set up, already held steps while the configuration the operator had published was not loaded; it was so only where the controller was deployed without the operator. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests; it has not run on a cluster.
- After a controller restart, a repeated cloud delete of a machine was sent with no record of the repeat and no pause. Where the node is removed first, on EKS and AKS, a controller that starts or becomes leader while a removal is in progress sends the delete again while the cloud still lists the machine. It sent it on every pass, every 10 seconds, and wrote nothing to the audit trail before a repeat: on AKS for as long as the deletion ran, on EKS until the instance began to shut down. Now each repeat first writes a `remove-first-delete-repeated` audit entry, `the cloud still listed machine <machine>; sending its delete again`, and goes out only after the machine has read unchanged for 1 minute. The wait doubles after each repeat: a removal the cloud is slow to start is asked for again after 1, 2, 4, 8 and 16 minutes of unchanged readings, so at most 5 repeats per controller start before the removal is handed to a person an hour after it started (`remove-first-needs-operator`); a restart starts the wait again at 1 minute. If the entry cannot be written, nothing is sent. As before, a pause, a paused node and a `DryRun` policy hold a repeat, and under an `Approval` policy it is not sent at all. On GKE this repeat does not exist. A GKE node pool of fixed size has its own resend of the delete, with the same request ID, in v1.0.0-rc.1 and v1.0.0-rc.2 as well; this change does not touch it. Present in v1.0.0-rc.2, read from its code. Checked in unit tests with a simulated platform; it has not run on a cluster.
- A node could stay cordoned after its incident was closed, with only the controller log saying so. When an incident is resolved, KubeNeuron releases a cordon the incident still holds on the node, and repeats that on a pass every 10 seconds until it goes through. When the API server refused that change, for example because an admission policy denied it, the node stayed cordoned and the pass was repeated; the only sign was the controller log line `releasing an abandoned remediation's hold on a node failed, will retry` on every pass. Now, after three refused passes in a row, the incident's audit trail gets an `uncordon-failed` entry, `node <node> could not be uncordoned after the incident closed and stays cordoned; KubeNeuron tries again on every pass`, and a `node_kept` notice is sent, once per controller start or change of leader. The API server's answer is in the controller log, in the `err` field of the line `node left cordoned by a resolved incident`. The line `releasing an abandoned remediation's hold on a node failed, will retry` is now written once, on the first failed pass, not on every pass. KubeNeuron goes on trying on every pass. A pass that fails in another way, for example with no answer from the API server, is not counted and does not reset the count. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests against a simulated API server; it has not run on a cluster.
- An uncordon step could end as done while the node stayed cordoned. This concerned only a cordon placed by a release up to v0.2.3 and still on the node. When the API server answered the release of such a cordon with 422, KubeNeuron took it for a cordon whose reason somebody had changed and left it: the step ended as done with `no cordon of this incident's left to release on <node>`. Where a person had taken such a cordon over with the `kubeneuron.io/cordon-handoff` annotation, a 422 or 409 on the removal of KubeNeuron's own annotations was dropped the same way, and the node went on looking cordoned by KubeNeuron. Now KubeNeuron reads the Node again and tries up to 4 times; a cordon whose reason was really changed is still left alone. If the change is still refused, the step fails with `the node could not be uncordoned and stays cordoned`; with a cordon a person has taken over this is so because the node is meant to stay cordoned, and KubeNeuron's annotations are still on it. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests against a simulated API server; it has not run on a cluster.
- When the API server refused KubeNeuron's change to the annotations of a Node, the cordon janitor could stay silent in two places. For a cordon kept because the store has no record of its incident, no notice was sent while the mark for it could not be written on the node; now, when the API server refuses the mark, a `node_kept` notice is sent once per controller start or change of leader and says that the mark could not be written. In that place and in the clean-up after an uncordon by hand, a refusal as a conflict or an invalid object (HTTP 409 or 422) was not logged; now the janitor reads the Node again and repeats the change, up to four attempts in a pass, and logs a refusal that remains. Present in v1.0.0-rc.2, read from its code. Checked in unit tests against a simulated API server; it has not run on a cluster.
- When the API server refused the mark of a held cordon as a conflict or an invalid object (HTTP 409 or 422), nothing was logged and the next pass tried again silently. Now the janitor reads the Node again and repeats the change, up to four attempts in a pass, and logs a refusal that remains as `recording a held cordon failed, will retry`. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests against a simulated API server; it has not run on a cluster.
- When the API server refused KubeNeuron's cordon of a Node or the release of that cordon, two background clean-ups reported it only in the controller log. For an abandoned add-first replacement, a refused cordon left the node in the pool, billed, and a refused release left it cordoned, and the hand-over to a person was not recorded. For a cloud interruption that had ended, a refused release left the node cordoned and the incident open. Now, after three refused passes in a row, a `node_kept` notice says what stays and what to check. KubeNeuron tries again on every pass, as before. Present in v1.0.0-rc.1 and v1.0.0-rc.2, read from their code. Checked in unit tests against a simulated API server; it has not run on a cluster.
- The bookkeeping of the degraded taint could stay silent when the API server refused KubeNeuron's change to the annotations of a Node. For a taint kept because the store has no record of an incident for it, no notice was sent while the mark for it could not be written on the node; now, when the API server refuses the mark, a `node_kept` notice is sent once per controller start or change of leader and says that the mark could not be written. A refusal as a conflict or an invalid object (HTTP 409 or 422) was not logged; now KubeNeuron reads the Node again and repeats the change, up to four attempts in a pass, and logs a refusal that remains. Present in v1.0.0-rc.2, read from its code. Checked in unit tests against a simulated API server; it has not run on a cluster.

## [v1.0.0-rc.2] - 2026-11-27

### Read before upgrading

- Agent authentication no longer asks the Kubernetes API on every request. The
  controller reuses a successful token review for up to 60 seconds and never
  past the token's expiry; after that it asks the Kubernetes API again. On
  every request it checks the Pod and ServiceAccount UIDs from the token
  against its cached view of the cluster, which follows the API through a
  watch. So an agent's access ends when the controller sees the Pod's deletion
  through the watch, or, if the watch lags, when the next token review is
  rejected by the Kubernetes API. When the check of the Pod and ServiceAccount
  fails, the controller discards the reused review and asks the Kubernetes API
  again, so a token whose Pod is gone is answered with 401, as in
  v1.0.0-rc.1.
- After a restore, the controller can pause automation on its own. It keeps
  a generation number in the workflow store and a copy in the annotation
  `kubeneuron.io/store-generation` on its Lease `<installation>-controller`,
  and compares them when it starts or becomes leader. When the store is older
  than the copy, for example after a restore of a copy made through the
  backup endpoint (the backup CronJob), the controller pauses automation,
  says so in `kubeneuronctl status` and the panel, and sends one
  `store_older` notice. Automation stays paused until you run
  `kubeneuronctl resume`. An existing pause is kept with its actor. A restore
  from `pg_dump` or a volume snapshot may not be detected; after any restore,
  check `kubeneuronctl status` as described in the restore section of
  `docs/operations.md`. With SQLite, where there is no leader election, the
  controller now creates the Lease itself. With no copy yet (a first
  installation, an upgrade from v1.0.0-rc.1) or a copy that cannot be read,
  the controller does not pause and logs one line.
- The operator grants the controller a Role with list and watch access to
  ServiceAccounts and DaemonSets in the installation namespace. Until the Role
  is available, the controller uses live API reads for these resources. It logs
  a warning when a cache has not synchronized and counts these reads in
  `kubeneuron_agent_auth_live_gets_total`.
- `install.sh --uninstall --delete-data` on the last installation now also empties the agent data directory `/var/lib/kube-neuron` on the nodes where this installation's agent Pods were running at the time of the uninstall, including the action journal and NVIDIA diagnostic bundles; it lists the nodes where this could not be confirmed. This cannot be undone: the action journal exists only on the node, so copy it first if you need the record.
- Helm chart: `helm uninstall` now runs a check and stops when a KubeNeuron installation still exists; `--no-hooks` skips the check.
- The workflow store is migrated from the v1.0.0-rc.1 schema (SQLite 0037,
  PostgreSQL 0028) to SQLite 0041, PostgreSQL 0032. v1.0.0-rc.1 refuses the
  migrated store; going back needs the pre-upgrade backup (see
  `docs/upgrade.md`). One of the migrations records which notification
  channels accepted an approval request: approval rounds that are waiting for
  a decision at the upgrade are requested once more on each configured
  channel.
- The scheduled-backup CronJob template and the restore helper changed. The
  CronJob runs as a non-root user with `fsGroup` set and downloads to a
  temporary name before it keeps a copy. If you applied an edited copy of the
  earlier template, apply the new one in its place; see Fixed.
- Release signatures have a new format. From v1.0.0-rc.2 the checksum file
  and the images are signed with Cosign 3 Sigstore bundles
  (`checksums-<tag>.txt.sigstore.json`); verify them with Cosign 3.1.4 or
  later as described in `docs/install.md`. v1.0.0-rc.1 keeps its detached
  signature and certificate.
- Integrations that read notices or command output: there is a new notice
  kind `node_kept` whose webhook payload has no `incident` object, and the
  texts of approval requests and of kubeneuronctl connection, authentication
  and TLS errors changed. See Changed.

### Hardware evidence

On Amazon EKS, in a node pool with real NVIDIA Tesla T4 GPUs, KubeNeuron replaced a node twice under an Automatic policy, with no manual approvals: add-first, then remove-first on the node that had replaced the first. Each fault was injected as an NVIDIA XID 79 line in the node's kernel log; the GPU itself was healthy. The test also reported each fault as a Node condition, in the form of the EKS node monitoring agent, which was not installed: `AcceleratedHardwareReady=False` with the reason `NvidiaXID79Error`, kept on the Node until the Node was deleted. KubeNeuron verified each new node by readiness, advertised capacity and the device inventory its agent reported, and the driver answered; device health was not checked. While each new node was verified, the condition on the Node of the removed machine and the KubeNeuronAgentDown alert for it were recorded in the audit trail of the incident that replaced the node: no other incident opened, and neither replacement needed a person. Separately from KubeNeuron, the run checked the GPU on each new node with nvidia-smi (Tesla T4, driver 580.178.04) and the CUDA vectorAdd sample, which passed. This was run once, on 25 November 2026, on images built from commit 3fe83723d270e0e3615a37f4d62d51383a67b297 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest).

On Google Kubernetes Engine, on CPU nodes that advertised a synthetic `nvidia.com/gpu` resource, the same two replacements were run once, on 25 November 2026, on images built from the same commit, with the same XID 79 line and a Node condition of the same form written by the test. The test wrote the condition once; in the remove-first replacement the Node was gone before the fault was reported again, so only the add-first replacement recorded it in the audit trail. Both resolved with no manual approvals and no other incident. No GPU was involved.

On Azure Kubernetes Service, on CPU nodes that advertised a synthetic `nvidia.com/gpu` resource, the same two replacements were run once, on 25 November 2026, on images built from the same commit. Each fault was reported only as a Node condition written by the test, `GPUMissing=True` in the form of the node problem detector, which was not installed; no XID line was written. A placeholder device plugin run by the test stood in for the vendor software on each node; without a recognised device plugin KubeNeuron asks for approval before it replaces a node for a lost GPU, as documented. After each old Node was deleted, the test sent a synthetic alert for it, which was recorded in the audit trail of the incident that replaced the node. Both resolved with no manual approvals, and no other incident opened while they ran. No GPU was involved.

On Azure Kubernetes Service, in a node pool with real NVIDIA Tesla T4 GPUs, the same two replacements were then run once, on 26 November 2026, on images built from the same commit: add-first, then remove-first on the node that had replaced the first, under an Automatic policy with no manual approvals. AKS installed the NVIDIA driver, and the run applied the NVIDIA device plugin as the AKS GPU guide describes. Each fault was reported only as a Node condition written by the test, `GPUMissing=True` in the form of the AKS node problem detector; the GPU stayed present and allocatable, and no XID line was written in these two replacements. KubeNeuron verified each new node by readiness, advertised capacity and the device inventory its agent reported, and the driver answered; device health was not checked. Each old Node was gone before verification began, and no signal for a removed node arrived by itself; after each old Node was deleted, the test sent a synthetic alert for it, which was recorded in the audit trail of the incident that replaced the node. No other incident opened while the two replacements ran, and neither needed a person. Separately from KubeNeuron, the run checked the GPU on the first node and on each new node with nvidia-smi (Tesla T4, driver 580.159.04) and the CUDA vectorAdd sample, which passed.

On Google Kubernetes Engine, on a node with a real NVIDIA Tesla T4 GPU, the remove-first replacement was then run once, on 27 November 2026, on images built from the same commit, under an Automatic policy with no manual approvals. The GPU node pool had one n1-standard-4 node with one Tesla T4, on Container-Optimized OS and GKE 1.35. GKE installed and ran the NVIDIA driver and its device plugin. The fault was one XID 79 line written into the node's kernel log by the test; the Tesla T4 stayed present and allocatable, and KubeNeuron opened the incident from that line. Its agent saw no GPU on Container-Optimized OS, as documented, so there was no device inventory: KubeNeuron verified the new node by readiness and advertised capacity, and device health was not checked. After the old Node was deleted, the test sent one synthetic alert for it, which was recorded in the audit trail of the incident. No other incident opened, and the replacement needed no person. Separately from KubeNeuron, the run checked the GPU on the first node and on the new node with nvidia-smi and the CUDA vectorAdd sample, which passed. Add-first was not run on accelerator hardware on GKE: the quota allowed one GPU, and add-first needs a second one until the old node is removed. On GKE, add-first was run on CPU nodes only.

### Security

- Updated the controller’s transitive OIDC dependency `github.com/go-jose/go-jose/v4` to v4.1.6 to address GHSA-mgcc-cww5-fp2q, GHSA-vvm8-gf78-28g4 and GHSA-4w3g-jfj2-cw2q.

### Added

- `spec.agent.runtimeClassName` runs the agent Pods with a RuntimeClass, for
  nodes where the NVIDIA container runtime is configured but is not the
  default, such as the NVIDIA GPU Operator 25.10 or later with CDI
  (`runtimeClassName: nvidia`). Optional and unset by default; nothing
  changes for existing installations. When no agent Pod can be created with
  it, or the Pods' sandbox does not start, `GPUVisibility` and
  `kubeneuronctl status` report `AgentRuntimeClassPodsNotCreated` or
  `AgentRuntimeClassNotStarting` instead of waiting for agents, also when
  setting the field stops the rollout of a running installation. Not yet
  exercised on real hardware. The table in docs/operations.md now says, per
  node image, whether the agent sees GPUs without node-level actions.

- **`kubeneuronctl status` says when the controller has not loaded a
  published configuration.** After five minutes it prints `configuration
  published <t> ago is not loaded by the controller`.
  `GET /api/v1/runtime-config` now also returns `published`: the
  `config_digest` the operator published and when (`published_at`), or the
  `error` reading it.

- **The agent reads NVIDIA GPUs without node-level actions.** By default
  (`spec.agent.deviceAccess: NvidiaRuntime`) it asks the NVIDIA container
  runtime for the node's GPUs and `nvidia-smi`, stays unprivileged with a
  read-only root filesystem, and adds no hostPath mount for GPU access. It reports each GPU's
  model and UUID and the driver version. Where the runtime exposes no GPU, the agent reports none
  and keeps watching the kernel log; `GPUVisibility` and `kubeneuronctl
  status` report `RuntimeDidNotExposeGPUs`. `deviceAccess: None` turns it
  off. The upgrade rolls every agent DaemonSet once. Not yet exercised on
  real hardware.

- Before an incident, `kubeneuronctl pools` explains when Automatic replacement would need approval because no profile selects a node, profiles overlap, or the selected profile is absent from the policy. The policy condition `QualifiedProfilesResolved` identifies missing profile references. During an incident the hold explains what to create or change.

- Add-first replacement can use any configured zone of a fixed-size EKS or AKS pool when the remediation policy selects `replacement.successorZone: AnyPoolZone`. The default is `SameZone`. Cross-zone placement was tested with simulated providers only.

- **`kubeneuronctl pools` shows whether a pool's nodes can be replaced at
  all.** A new REPLACEMENT column, before ADD-FIRST, reports `available`,
  `unavailable — <reason> — <action>` or `unknown — <reason>` from the same
  check an incident runs, for `RemoveFirst` pools too, within the existing
  background check budget. A reason that holds every replacement (EKS node
  auto repair, a permission, no cloud provider) moves from ADD-FIRST to
  REPLACEMENT, and ADD-FIRST shows `see REPLACEMENT`. `--json` adds
  `replacement_status`, `replacement_reason_code`, `replacement_reason` and
  `replacement_action`; the existing fields are unchanged.

- A remove-first replacement on a fixed-size GKE pool (zonal group of up to
  100 instances) or a fixed AKS pool (up to 100 instances) compares the pool's members before the first change and
  after the resize. When exactly one instance is new, the resolution names it
  (`replacement_correlation: resize-diff`, with `replacement_provider_id`),
  and a second incident on the same node takes it as evidence instead of
  going to an operator. Otherwise the node is found by the pool, as before.
  No new cloud permission or tag. Exercised with simulated providers only.

- kubeneuronctl --ca-file (or KUBENEURONCTL_CA_FILE) trusts a private CA for the controller's certificate in addition to the system roots.

- `kubeneuronctl status` shows the version of the controller that answered the request.

- For multi-zone EKS and AKS pools using `AnyPoolZone`, `kubeneuronctl pools`
  warns that a replacement may join another zone. The incident impact preview
  reports how many pods have zone constraints from persistent volumes or
  required scheduling rules. The resolution includes the counts when the
  successor joins a different zone.
- The controller now has cluster-wide `get` access to persistent volume
  claims and persistent volumes to inspect zone affinity. It reads Kubernetes
  object metadata and specs, without reading volume contents.
- A remove-first replacement on a fixed-size AKS or GKE pool records each pool resize before it is sent. After a controller restart, an AKS resize is compared with the record and never sent again. A GKE resize not yet sent is sent after the restart only if the policy would start the replace step now, and is held while remediation is paused, the policy is in DryRun or the configuration is not loaded. If the step is interrupted after the node is removed (for example by a controller restart), under a policy in Approval mode the incident needs an operator at once, since no approval can be requested for a node that is already gone. The incident, `kubeneuronctl status` and `kubeneuronctl pools` show the pool's node count and what the resize waits for. After a restart, a replace step whose GKE plan already ended restored moves on without checking the deleted node again, and the node that joined the pool is verified as its replacement. A plan whose cloud operation cannot be read ends on the pool's final state and says so. On AKS, the `kubeneuron-replacing` tag is now also removed when the delete is confirmed after a restart, including while remediation is paused, and the incident's audit trail records it. An AKS resize that the cloud accepts and then fails for lack of capacity fails the step as before; the pool is handed to an operator only if it was left changed. When the controller does not repeat a recorded delete or resize, its log says once which check held it. Tested with simulated providers only.

- After a controller restart, a remove-first replacement on EKS and AKS continues from the recorded target instead of stopping: the controller checks whether the original machine is gone and repeats the removal only for that machine. If an AKS machine with the same name cannot be confirmed as the original, the incident waits for the operator. Tested with simulated providers only.

- A retained Kubernetes agent registration now exposes `deleted_at` when a
  complete inventory observes its node missing. Recovery reports can still
  use the recorded GPU inventory after the node disappears.

### Changed

- When a reset playbook has no device ID, the incident now explains why the reset cannot run and asks the operator to check the device and resolve the incident. `kubeneuronctl incidents show` displays the reported vendor and PCI address when the GPU UUID is missing.

- `kubeneuronctl status` uses singular counts where appropriate and omits the unconfirmed reset notice when node-level actions are disabled. On NVIDIA nodes, `kubeneuronctl health` explains why Kubernetes GPU health conditions can be unknown. The JSON output retains the condition names.

- Node replacement holds now explain how to configure a cloud provider or check the node’s provider ID when an incident has no matching instance.

- Impact previews are enabled by default at approval rounds. Set `spec.safety.impactPreview.enabled: false` to opt out. Previews are advisory and workload-context resolvers remain opt-in.

- CRD field descriptions (`kubectl explain`), the `kubeneuronctl audit-events`
  help, the API's 503 for an unavailable operations service and the incident
  acknowledgement and resolution errors no longer name 0.x versions. Behaviour
  is unchanged.

- The release workflow's upgrade and rollback rehearsal now starts from
  `v1.0.0-rc.1` instead of skipping. On kind it upgrades both workflow stores
  to the new release, checks that rc.1 refuses the migrated store, restores
  the pre-upgrade snapshot and upgrades again.

- The restore guide now includes PostgreSQL restore steps and checks for automation pauses, approval rounds and node cordons after restoring either workflow store.

- The description of the `KubeNeuronNotificationsDropped` alert, its runbook entry and the help text of `kubeneuron_notifications_dropped_total` no longer name a full queue as the only cause. They now say to check the `kind` label: `dead_letter` means delivery attempts failed, `event` or `approval_request` means the channel queue was full.

- Notifications: the controller log lines for a failed delivery attempt, a dead-lettered notification or approval request, and a full queue now name the channel (`channel`), so with several channels the log says which channel it was.

- `kubeneuronctl status` says when the CLI and the controller are different versions and links to the release of the controller's version. It compares only what the controller returned; the CLI contacts nothing else.

- Panel: when an Approve or Reject arrives after the approval round was already decided, the panel now shows the recorded decision, who made it, through which channel and when, and offers to refresh the incident. The API answer for this case carries the decision in new `X-Approval-Actor`, `X-Approval-Channel` and `X-Approval-Decided-At` headers next to `X-Approval-Conflict` and `X-Approval-Decision`.

- kubeneuronctl connection, authentication and TLS errors now say what to do next and print the underlying error on a separate cause: line. If you parse these error texts, update your parser.

- Approval requests now say when they expire and what approving, rejecting or not deciding does, in Slack, webhook, PagerDuty, the panel and kubeneuronctl incidents show. Webhook and PagerDuty messages carry both the approve and the reject command. If an approval request expires after earlier steps already changed the node, the incident now waits for the operator instead of closing as expired. If you parse the text of these notifications, update your parser.

- Agents now space out action polls when the queue is empty or the controller is unavailable, and stagger registration heartbeats. On an idle node, the agent now waits up to 15 seconds between polls (previously about 5 seconds), so a newly queued action is picked up later than before.
- `install.sh --uninstall` now stops before removing anything when the operator is not installed and the stored data is to be kept, names the operator's namespace in its closing commands, and on the last installation removes the `karpenter.sh/do-not-disrupt` annotation that KubeNeuron itself had set.

- install.sh --uninstall stops when an incident has a cloud replacement in progress (override with --skip-open-incident-check), turns back on the NVIDIA GPU Operator components that KubeNeuron had turned off on a node, and lists nodes that still have a KubeNeuron cordon or taint with the commands to remove them. Uninstall now needs jq, curl and openssl on the machine that runs it.

- After the upgrade, a KubeNeuron cordon or degraded taint whose incident is no longer in the store is kept and reported to the operator instead of being removed. Check those nodes and remove the cordon or taint yourself.

- New notice kind `store_older` when the controller pauses automation because the workflow store is older than the one it last used. The webhook payload has only `version`, `kind` and `message`, no `incident` object. PagerDuty receives a `critical` event with `dedup_key` `store-older` that is not resolved automatically.

- New notice kind `node_kept` for a kept cordon or degraded taint. The webhook payload has no `incident` object, only `node` and, when recorded, `incident_id`. PagerDuty receives a `critical` event that is not resolved automatically. Consumers that expect an `incident` object in every notice need to handle it.

- `kubeneuronctl incidents impact` lists the workloads on the node by namespace and name, the first 12 as in the panel, and shows the reasons workloads cannot checkpoint and the checkpoint groups as readable text. `--json` output, the digest and webhook notices are unchanged.

- When automatic repair stops after repeated failures, an approval decision, or missing recovery evidence, the incident now tells the operator what to check and how to close it.

- When an add-first replacement node is kept because it runs a workload or its removal cannot be confirmed, the incident names the pool, explains the possible extra charge and gives the command to record the outcome.

- Replacement incidents use the cloud provider's error code to explain capacity failures and suggest an operator action. When the code does not distinguish capacity from quota, the incident asks the operator to check both. The classification follows provider documentation and has been tested with simulated errors. These failures have not been observed on live clusters.

- After installation, use the printed port-forward and status commands. The status command reads the API token from the installation's Kubernetes Secret. The installer no longer prints the token value.

- Release images and the checksum file use Cosign 3 Sigstore bundles. The installation guide includes verification commands for both the new format and the detached signatures used by v1.0.0-rc.1.

### Fixed

- **A step a person approved, a step that needs no approval, and a switch to
  DryRun wait until the controller has loaded a change.** An approved
  step, or a step that needs no approval such as cordon, could
  start under the configuration being replaced, and after a switch to DryRun
  still ran for real until the reload. Now no step starts, and no step is
  parked for approval, while the loaded configuration is not the published
  one: it is held with `<step> held: the controller has not yet loaded the
  published configuration` (`held by policy <name>` under an automatic
  policy), the approval stays recorded, and the decision is taken again under
  the loaded configuration. Notification steps are not held. The held row
  and `policy-authorised` record the configuration digests in their params.
  Present in v1.0.0-rc.1.

- On Kubernetes, the next inventory summary drops the heartbeat and GPU count
  of a deleted node, including when a new node reuses its name.

- The node list and Prometheus service discovery filter retained records by
  current Kubernetes node name and UID, dropping deleted nodes and old
  registrations for reused names.

- **The record of a node with a registered agent takes the node's current
  labels.** It kept the labels the node had when KubeNeuron first read it
  from Kubernetes, or none, for as long as the node existed. The inventory
  read now updates them while the node is the one the agent registered; a
  node recreated with the same name is updated once its agent registers.
  Decisions that select nodes by label already read the cluster; this keeps
  the recorded labels, as `GET /api/v1/nodes/{node}` shows them, current, and
  the last labels of a deleted node are those it had when it went. Present in
  v1.0.0-rc.1.

- **A node recreated with the same name no longer inherits the earlier
  node's journal label or observation profile.** The GPUs an agent had
  reported made a node of that name an accelerator node for
  `kubeneuron.io/journal-dir`, so a new CPU node could get the label, and a
  journal mount failure kept the label off the new node for an hour. Both now
  apply only to the node object (UID) they were seen on. The runtime profile
  an agent observes with is chosen for the node object it authenticated on:
  if the node by that name is now another object, or its UID cannot be read,
  the request fails and the agent sends no report until it succeeds. Verification of an
  incident without a current accelerator report asks the same about the
  incident's node and holds when it cannot tell. Present in v1.0.0-rc.1.

- Corrected the AMD documentation. The operator-managed agent detects matching kernel-log events and does not enable AMD telemetry polling.

- **An automatic step waits until the controller has loaded a policy
  change.** The operator publishes a change at once and the policy's
  conditions show it, but the controller loads it from its mounted copy,
  which the kubelet refreshed a minute or more later. Until then an
  Automatic policy authorised steps under the previous revision, also after
  the change turned Automatic off or removed a qualified profile. Now the
  controller compares the configuration it has loaded with the one published
  and, while they differ or the published one cannot be read, holds the step
  with `the controller has not yet loaded the published configuration` and
  retries it once that configuration is loaded. The operator grants the
  controller `get` on the `<name>-runtime` ConfigMap only. To stop automation at once, use
  `kubeneuronctl pause`; a cloud operation that has already started may still
  complete. Present in v1.0.0-rc.1.

- **Maintenance windows and destructive-scope checks read the node's current
  labels.** A window that selects nodes by label was matched against the labels
  recorded for the node, which were not updated after its agent registered: a node
  labelled into a window afterwards was not covered, and automation could act on
  it during the window; a node removed from a window a GPUAutonomyPlan refers to
  could still pass the plan's window check. Labels are now read from the
  Kubernetes node; if they cannot be read, automation holds. Present in
  v1.0.0-rc.1.

- **After an automatic replacement, the circuit breaker no longer counts the
  replaced node.** The breaker read its pool from the nodes KubeNeuron had
  recorded, which keep a node whose agent registered after the node is
  deleted, and keep the labels it first had. A later incident in the same pool
  counted the replaced node as unhealthy and stopped at approval with
  `circuit breaker: <k> of <n> nodes in the pool are unhealthy`; in a small
  pool, on the second incident, and the breaker then stayed tripped until the
  policy was edited. A node relabelled into the pool after its agent
  registered was not counted at all. The breaker and `maxConcurrentNodesPerPool`
  now read the pool from the cluster's nodes and their current labels; a node
  still joining, such as an add-first successor not yet accepted, is not
  counted. An open recovery counts toward the per-pool limit of the pool its
  step was authorised in until it ends, also after it removed its node; the
  `policy-authorised` audit row records that pool as `pool_label` and `pool`.
  Present in v1.0.0-rc.1.

- **A replacement whose new node lists its GPUs resolves without an attested
  runtime.** With the agent reading NVIDIA GPUs through the container runtime,
  a typical install (no DCGM available to the agent, no runtime profile, a GPU
  that cannot be reset on a virtualized instance) sent the old and the new
  node's devices as `degraded`, and verification went to `NEEDS_HUMAN` with
  `New node <node> reports no accelerator devices.` although the report listed
  them. The new node now needs at least as many devices as the old node's
  agent reported (recorded as `device_count` on `replaced-node-devices`), and
  a not-ready report or fewer devices go to a person with what they say. An
  agent whose GPUs cannot be reset now records the node health probe that
  passed through `nvidia-smi` on its devices, as it already did where reset is
  available. The resolution says what was observed, for example `Accelerator
  inventory and driver probe observed; DCGM not available to the agent, device
  health not checked.`: KubeNeuron verified the new node by readiness,
  advertised capacity and the device inventory its agent reported, and the
  driver answered; device health was not checked. An agent without `dcgmi`
  now says `DCGM is not available to the agent; device health is not checked`
  instead of the exec error.

- A replacement no longer waits for an accelerator report from the new node
  when the replaced node's agent never reported NVIDIA or AWS Neuron
  accelerators, for example because the container runtime did not expose the
  GPUs to it. The new node is then confirmed by its Kubernetes readiness,
  advertised accelerator capacity and a fresh agent heartbeat, and the
  resolution says `Verification used Kubernetes node readiness and advertised
  accelerator capacity.` If the new node reports its devices anyway, they are
  checked and the resolution says so. What the old node's agent had reported
  is recorded on a `replaced-node-devices` audit row before the replacement
  starts. A node whose agent had reported, even one whose report a fault
  later emptied, still needs the new node's report.

- An incident that opened before its node could be matched to a cloud instance no longer always waits for a manual resolve: the controller checks again every minute and continues once the same Kubernetes node (same UID) is matched. The late match is recorded in the audit trail as cloud-instance-matched. If the node was re-created, or the incident did not record the node's UID, it still needs kubeneuronctl resolve.

- The `VERIFYING` quiet window now starts from when a signal last joined the
  incident, stored as `last_signal_at` (schema migration SQLite 0038,
  PostgreSQL 0029; existing rows take their `updated_at`). In v1.0.0-rc.1 it
  read the incident's last update time, and each write that was not a signal
  had to avoid moving it. Now any write may update the incident, and only a
  recurring signal escalates. Going back to v1.0.0-rc.1 after this migration
  needs the pre-upgrade backup (see `docs/upgrade.md`).
- The `kubeneuronctl health` table has a `CLASS` column, the incident class
  a fault on the row opens. Rows of one rule that differ only by class no
  longer look like duplicates.
- `kubeneuronctl incidents show` names `incidents impact` in its `approval:`
  line only when the round has an impact preview; otherwise it says why there
  is none (previews are off, or the reason this round's preview could not be
  computed) instead of pointing at a command that answers 404.
- An incident closed because its node is not in the cluster, and KubeNeuron
  had no record of the node when the incident opened, is audited as
  `node-unknown` instead of `node-replaced`.

- While KubeNeuron replaced a node, a signal from the machine it had already removed (for example agent-down, when observability is enabled) opened a separate observation incident with its own notifications. Such a signal is now recorded in the audit trail of the incident that replaced the node.
- After KubeNeuron replaced a node, the same fault reported again from the machine it had already removed counted as a recurrence: the incident went to NEEDS_HUMAN with a notification, or ran the next playbook of its ladder, although the replacement had succeeded. Such a report is now recorded in the audit trail of the incident and does not count as a recurrence, until a new Node registers under the same name. Neither of these two fixes covers a remove-first replacement on a GKE node pool under the cluster autoscaler yet.
- Backups: the scheduled-backup CronJob template did not work as shipped. It named the controller of an installation called `fleet` but the token Secret of the default installation, so it made no backup for either without further edits. Its defaults now match the installer's defaults; for another installation, one documented `sed` command sets the name and the namespace together. The CronJob and the restore helper now set the fields the Pod Security `restricted` profile requires. The CronJob also sets fsGroup, so on volume types that apply it the Job's non-root user can write to a newly provisioned backup volume.
- Backups: an interrupted download in the scheduled-backup CronJob could leave a truncated file under a dated name, and retention counted it as a copy. The Job now downloads to a temporary name and keeps the copy only after checking its length against the response and against the SQLite header; otherwise the Job fails and the existing copies stay as they were. Retention counts only complete copies. An incomplete copy left by an earlier version of the template is reported in the Job log by name and is not removed. The download time limit and the number of retries are set in the template (`MAX_TIME`, `RETRIES`).

- Notifications: an approval request that a notification channel did not accept, for example during a channel outage longer than the delivery retries, was not sent again, so the round could expire without a request reaching that channel. The controller now records which channels accepted the request of the current round and sends it again with growing pauses to a channel that has not, also after a restart, until the round is decided or expires. A channel can receive the same request more than once: when it accepted the request but answered with an error or not in time, or when the controller did not record the delivery before it stopped. Each request sent again to a channel is counted in `kubeneuron_approval_request_redeliveries_total` and logged as a warning.

- PagerDuty: an alert summary that reaches the Events v2 length limit is now cut between characters, so it no longer ends in a broken character. The approve and reject commands stay complete in the alert's custom details.

- Store: timestamps with different fractional-second precision were compared as text. Within the same second, a queued action could occasionally be picked before an older one, and time filters and retention cutoffs could misplace a record. Ordering and comparisons of the affected timestamps are now chronological. Existing values are rewritten to a fixed width once, when the controller first starts after the upgrade; the schema version does not change. Records of the operational audit log are not modified.

- The KubeNeuron CRD now installs on Kubernetes 1.29, 1.30 and 1.31. Its validation rules for Secret references named the `namespace` field unescaped, which these versions refuse to compile, so the CRD was rejected there; the rules now write it as `__namespace__` and check the same thing.

- install.sh --uninstall no longer suggests deleting the full install manifest. That command also deleted the kube-neuron namespace, with any volume claims the uninstall had just kept there, and all KubeNeuron CRDs and custom resources. The script now prints commands that remove only the operator.

- The controller no longer removes a KubeNeuron cordon or degraded taint when its store has no record of the incident that placed it (after a reinstall with a new store, or after restoring an older backup). It keeps the cordon or taint and tells the operator once, naming the node and, when it is recorded, the incident.
- When a GKE remove-first replacement needs an operator, the incident explains how to check the pool and settle the cloud operation. If the pool has been removed, the incident no longer suggests resizing it.
- Add-first: a replacement node that KubeNeuron left in the pool — because it was already running a workload, or because its removal could not be confirmed — is no longer dropped from the incident's record when a later attempt plans its own replacement. The incident now waits for the operator and names the pool (and the node, when it was kept for a workload); `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"` then closes it. If the command is run while a later attempt is still in progress, it settles only the earlier node's record, and the incident stays open.

- The pools API and `kubeneuronctl pools` explain why add-first is unavailable on a multi-zone GKE pool and advise using a single-zone pool or selecting RemoveFirst.
- The optional AMD detection source reads `amd-smi metric --json` both as a
  device array (ROCm 6.4 and earlier) and as the object with a `gpu_data`
  array that amd-smi prints from ROCm 7.0. Before, the second form gave no
  readings and the agent fell back to rocm-smi. Any other output is logged
  as an unreadable amd-smi result, never read as zero devices. Not validated
  on AMD hardware.
- The optional AMD detection source reads only the amd-smi fields that the
  amd-smi CLI prints. From amd-smi the agent reads the device list (PCI
  address, UUID), ECC error counts and hotspot temperature. XGMI link errors,
  retired pages and thermal throttling are not read from amd-smi in this
  release. Not validated on AMD hardware. The PCI address and UUID come from
  `amd-smi list --json`; if that fails, events still report and say that the
  PCI address was not read. `--amd-xgmi-link-min-delta` and
  `--amd-bad-page-threshold` stay accepted; with amd-smi they have no effect
  in this release.
- The cert-manager example in `deploy/cert-manager` keeps each CA's key
  when cert-manager renews the CA certificate
  (`privateKey.rotationPolicy: Never`). Since v1.18 cert-manager
  [makes a new key](https://cert-manager.io/docs/releases/release-notes/release-notes-1.18/#the-default-value-of-certificatespecprivatekeyrotationpolicy-is-now-always)
  on renewal by default, so leaves issued after the first CA renewal, about
  16 months after installation, would not verify against the CA copies that
  `spec.tls` names, and the agents and the controller would stop trusting
  each other. The example's README now says when to replace the copies, what
  warns about it, and how. The example is not part of the images, the install
  manifest, the Helm chart or the files attached to the release.

## [v1.0.0-rc.1] - 2026-11-21

### Added

- **EKS: add-first replacement is enabled (experimental).** On a single-zone
  managed node group whose size is declared fixed
  (`kubeneuron.io/fixed-size=true`), the AWS provider now advertises add-first:
  the new node joins and is accepted before the old one is cordoned and
  removed. `kubeneuronctl pools` no longer reports EKS add-first as disabled.
  Evidence: yes, once, on pre-release builds: EKS add-first replacement
  completed on a live cluster (CPU nodes, synthetic accelerator capacity;
  verification depth: node readiness and advertised capacity). The controller
  was updated during the incident. Not repeated on v1.0.0-rc.1. It is not
  validated on accelerator hardware. When the
  old node's agent reported no devices, the `successor-ready` row now says the
  successor advertises the same accelerator capacity and that device health on
  it was not checked, instead of "Ready with its accelerators".

- **Kernel log from the node's journal, on by default (experimental).** With
  node-level actions disabled, the agent gets read-only access to one
  systemd journal directory of the node, `/var/log/journal` or
  `/run/log/journal`, and reads kernel fault records there instead of
  `/dev/kmsg`. The agent has read-only access to the node's systemd journal
  directories. It reads only kernel entries (`_TRANSPORT=kernel`), matches
  them against its fault patterns and sends only the classified event to the
  controller. It does not store, forward or log journal entries, and does not
  read entries of other transports. In every mode, including `DryRun`,
  KubeNeuron adds one label, `kubeneuron.io/journal-dir`, to accelerator
  nodes to choose the agent's journal mount. It runs no recovery action. Set
  `spec.agent.kernelLog.journal.enabled: false` to remove the label and the
  mount. The controller picks the directory from the node's OS image;
  `spec.agent.kernelLog.journal.nodeOverrides` sets it by node selector. The
  agent runs as `<name>-agent` on nodes without the label and as
  `<name>-agent-detect-journal-var` or `<name>-agent-detect-journal-run` on
  labelled ones; every agent DaemonSet carries `kubeneuron.io/agent=true`.
  `kubeneuronctl health` and the `KernelLogSource` condition say why a node
  has no kernel log (`disabled`, `os-image-not-recognized`,
  `journal-mount-failed`, `journal-unreadable`). Checked on kind; the read of
  journal files by an unprivileged Pod was checked on one EKS AL2023 node;
  other node images are from documentation, not checked. See
  [Kernel log from the node's journal](docs/install.md#kernel-log-from-the-nodes-journal).
- **An incident resolves after a cloud replacement.** After a replace step
  succeeds, the incident is verified on the node that took the target's
  place. Under add-first, that is the node the cloud operation named. Under
  remove-first, it is the only node whose UID was not in the pool before
  the delete. Where several nodes joined, the incident goes to a person and
  is not counted recovered. What is confirmed follows the accelerators the
  incident covered, and the resolution, the RESOLVED notification and
  `incidents show` name the new node. Without that evidence by the
  deadline, the incident goes to a person with what is missing. Before,
  every replacement ended in `NEEDS_HUMAN`. Tested with a simulated
  provider only. See
  [Verification after a replacement](docs/playbook-authoring.md#verification-after-a-replacement).
- **AWS Neuron faults from the agent, off by default (experimental).** The
  fault table maps three codes of vendor `aws` (`hbm-ecc-uncorrectable`,
  `sram-ecc-uncorrectable`, `unhealthy-component`) to the node's
  `accelerator-fault`, and a policy can scope a ladder to `vendor: aws`. A
  fault of the agent's AWS Neuron sysfs read opens an incident only with
  `spec.safety.acceleratorHealth.awsNeuronSysfs.enabled: true`; otherwise it
  is shown in `kubeneuronctl health` as not acted on for up to a day (read
  back from the event archive after a restart or a change of leader), and
  counted in `kubeneuron_accelerator_faults_not_acted_on_total{source,class}`,
  charted on the Health & Errors dashboard; see
  [Sources off by default](docs/accelerator-health.md#sources-off-by-default).
  A fault that came while an incident of its node was open is not read back
  as not acted on. Not validated against a live AWS Trainium or Inferentia
  node.
- **AWS Neuron device health read by the agent (experimental).** On a node
  with the AWS Neuron driver the agent reads each device's uncorrectable HBM
  and SRAM ECC counters and its failing components from the driver's sysfs
  tree, with no privilege and no AWS tool, and sends a rise or a component
  listed by two reads in a row as an AWS Neuron fault, with the device as
  `neuron<N>`. It reports the devices in an accelerator report of vendor
  `aws`, and an unreadable tree as an unavailable source. See
  [AWS Neuron device health from the driver's sysfs](docs/accelerator-health.md#aws-neuron-device-health-from-the-drivers-sysfs-incidents-opt-in).
  Not validated against a live AWS Trainium or Inferentia node.
- When add-first recovery is unavailable, the controller sends a notification with the reason at the start of each hold. A restart during dispatch can repeat the notification.

- **Recovery report per accelerator resource.** The report, its API and
  `kubeneuronctl report` count the window per accelerator resource, each in
  its own unit: GPU-hours for `nvidia.com/gpu` and `amd.com/gpu` apart, TPU
  chip-hours, AWS Neuron device-hours, from the device count each incident
  records when it opens; never summed across resources. Incidents with no
  recorded count are node-hours apart. `spec.recoveryCostRates` shows the
  saved hours as an estimated cost per resource; there are no default rates.
  Migrations sqlite 0036 / postgres 0027.
- **Degraded device-seconds per accelerator resource.**
  `kubeneuron_degraded_accelerator_seconds_total{class,outcome,resource}`
  counts each closed incident in its resource's own device, from the devices
  it recorded when it opened; incidents with no recorded count are not
  charged there but in node-seconds in
  `kubeneuron_degraded_node_seconds_device_count_unknown_total`. The overview
  dashboard shows each resource as its own series with its unit, unstacked,
  and the node-hours of incidents with no recorded count beside it. The
  report's classes count their hours per resource (`classes[].accelerator_groups`)
  and its incidents list what they recorded (`incident_details[].accelerators`).
- **Accelerator health view (experimental).** `kubeneuronctl health` and
  `GET /api/v1/accelerator-health` show what the leader last read from every
  accelerator health source, per node, source, rule and device, with the
  state, the reported reason and why: `no-signal` for a DRA device with no
  health taint, `not-read-this-term` for a source not read since this
  controller became leader, which holds the steps that take a node out of
  service. Read-only.
- **Accelerator health from Kubernetes nodes (experimental).** The controller
  reads the conditions and allocatable device counts that vendor and
  cloud components write to the Node of an accelerator node, through built-in
  profiles (`amd-instinct`, `aws-neuron`, `nvidia`, `google-tpu`), and opens
  an incident when a signal reports a fault on two consecutive reads, or, for
  fewer allocatable devices than capacity, for five minutes. New classes
  `accelerator-fault` and `accelerator-unallocatable`, bound in the shipped
  packs. A stale, unknown or missing signal is `unknown`, never healthy
  (`kubeneuron_accelerator_health_nodes`), and so is a condition with a
  reason its source does not document. Condition messages are not read.
  A node another repairer is acting on (`amd-gpu-unhealthy`,
  `karpenter.sh/disrupted`) is only observed, and one host of a multi-host
  TPU slice is never recycled or replaced alone. Signal names are taken from
  vendor documentation on 2026-11-18 and are not validated on real hardware.
  Accelerator nodes without kubeneuron-agent are now in the inventory, read
  from Kubernetes, with their labels and device counts.
- Training workers can report checkpoint completion, resume and progress over
  an opt-in HTTPS endpoint. Incident detail shows infrastructure readiness and
  subsequent training progress separately. An automatic drain policy can
  require a recent checkpoint report for each affected job. See the
  [training reports guide](docs/training-reports.md).

- **Device health from Kubernetes DRA device taints (experimental, opt-in).**
  With `spec.safety.acceleratorHealth.dra.enabled`, the controller lists the
  `resource.k8s.io/v1` ResourceSlices and reads the device taints of the
  NVIDIA (`gpu.nvidia.com`) and AWS Neuron (`neuron.aws.com`) DRA drivers as
  one more source of the accelerator health profiles. Only documented keys
  and values open a fault; other taints are counted as `ignored`, and a
  device without a taint is no signal, not health. Device taints are a
  Kubernetes beta feature in 1.36. The controller ClusterRole gains
  `resourceslices` get/list/watch only while it is on. Off by default; not
  run against a driver on hardware.

- **TPU health from Google Cloud Monitoring (experimental, opt-in).** With
  `spec.cloud.gcp.tpuInfraHealth.enabled`, the controller reads the Cloud
  Monitoring metric `compute.googleapis.com/instance/tpu/infra_health` for
  the instances of the cluster's TPU nodes, once a minute, as a second source
  of the `google-tpu` profile. `BAD_TPU_CHIP` or `BAD_SC_CHIP` on two
  consecutive samples opens `accelerator-fault`; `DEGRADED` and
  `NETWORKING_ISSUE` are counted as `ignored`; no sample, a stale sample or a
  failed read is `unknown`. Needs `monitoring.timeSeries.list`; off by
  default, and nothing is asked while the cluster has no TPU node
  (`kubeneuron_cloud_health_reads_total`). The metric is a Google Cloud Beta
  (pre-GA) feature that Google may change or withdraw. Not validated against
  a live GKE cluster; whether Google writes it for GKE nodes is not
  confirmed. Cloud Monitoring API read calls are billed to the project owner
  at Google Cloud rates.

- **Incident evidence.** Every incident now records, from the Kubernetes API
  only, an estimate of where the fault is (`this-node`, `shared` when the
  same class opens on several nodes within 10 minutes, grouped by incident
  ID, or `unknown`) with the rule that placed it, the vendor software state
  on the node (accelerator resource allocatable against capacity, device
  plugin and GPU Operator component pods) and whether the node advertises its
  high-performance network resource. A lost GPU while the device plugin is
  down is shown as a software state, not a hardware fault. Shown in the
  incident detail (`evidence`), `kubeneuronctl incident show`, the panel and
  `kubeneuron_incident_evidence_total`; an unread signal is `unknown`, never
  healthy. Evidence never starts or authorises a step.

- **Announced cloud interruptions (experimental, not validated against a live
  EKS, AKS or GKE cluster).** KubeNeuron reads interruption signals on nodes
  (GKE maintenance taint and label, the AKS `VMEventScheduled` condition, the
  AWS Node Termination Handler taints) and opens a `cloud-interruption`
  incident. Its playbook asks the node's opted-in jobs to checkpoint before
  the deadline the cloud announced (`CheckpointWarning`, no approval, not held
  by the breaker, limits or cooldowns) and then cordons the node (approval in
  `Approval` mode). It never drains or replaces the node. The steps start
  within `spec.interruption.lead` (default `10m`) of the deadline; a
  `rebalance` hint is only recorded. The incident ends when the node is gone
  or its notice is no longer present; a notice still present an hour after
  its deadline goes to a person with the cordon kept. An announced
  interruption is not counted as degraded capacity, in the report or the
  metrics, nor toward a repair policy's circuit breaker. A spot notice is about
  two minutes on AWS and shorter elsewhere, so a checkpoint is asked for, not
  guaranteed.
  The cloud pack adds the playbook and its policy. New metric
  `kubeneuron_cloud_interruptions_total`. See
  [Announced cloud interruptions](docs/cloud-interruptions.md).

- **AWS interruption queue (experimental, not validated against live AWS
  events).** With `spec.cloud.aws.interruptionQueueURL` set, the controller
  long-polls an SQS queue that EventBridge fills with the EC2 spot
  interruption warning, rebalance recommendation and instance state-change
  events and AWS Health scheduled changes, parsed from the AWS documentation
  examples (2026-11-18). A message is deleted only after its notice is
  written to the incident; an event for an instance outside the cluster is
  deleted and counted as `foreign`. The queue must be dedicated to one
  installation. A spot deadline is assumed to be the event's time plus two
  minutes. A queued notice is never ended by its absence: AWS Health
  closing that event, or the instance running again after a maintenance
  notice, ends it; a spot reclaim ends with the node. A moved Health
  deadline replaces the recorded one. Off by default; needs
  `sqs:ReceiveMessage` and `sqs:DeleteMessage` on the queue. See
  [The AWS interruption queue](docs/cloud-interruptions.md#the-aws-interruption-queue).

- **Add-first replacement contract.** A cloud provider can now prepare a
  replacement node before the affected node is cordoned
  (`cloud.SuccessorProvider`, `Capabilities.AddFirst`). Under
  `replacement.strategy: AddFirst`, the old node is drained only once the new
  node is Ready with at least the old node's accelerators and its agent has
  registered. `replacement.successorTimeout` (default `30m`, `5m`–`2h`)
  bounds the wait; on timeout an unused replacement is removed, and one that
  already runs work is kept and handed to an operator. The approval request
  says a temporary extra node will be created and billed. Progress is in the
  audit trail and `kubeneuronctl incident show`; the overlap is measured by
  `kubeneuron_replacement_overlap_seconds`. The Azure provider implements
  it for fixed-size AKS node pools and the GCP provider for fixed-size GKE
  Standard node pools in one zone (both experimental, not validated on
  accelerator hardware; start in DryRun; the live runs are described in the
  provider entries below); elsewhere `AddFirst` still holds before
  the cordon, and `RemoveFirst` is unchanged. See [Add-first replacement](docs/playbook-authoring.md#add-first-replacement).

- **Node conditions in incidents.** The panel and CLI show Kubernetes readiness and pressure at the last recorded transition. Each transition retains its observation in the audit trail.

- **Azure provider for AKS (experimental, not validated on accelerator
  hardware).** Once, on a pre-release build: AKS add-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity; device health on the new node was not checked). Not repeated on v1.0.0-rc.1. Once, on a pre-release build: AKS remove-first replacement on a fixed-size node pool completed on a live cluster (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). Not repeated on v1.0.0-rc.1.
  `spec.cloud.provider: azure` with `spec.cloud.azure` (subscription,
  resource group, cluster, the workload identity's client ID) replaces a
  GPU node by deleting its machine through the AKS agent pool API. A
  fixed-size pool is first grown by one, and the old machine is deleted
  only once AKS lists the new one, so missing quota or capacity fails
  before anything is deleted. An autoscaled pool keeps its size. Recycle
  is not available on AKS. Recovery runs only on Ready nodes with no
  recent AKS auto-repair event. Authentication is Azure Workload Identity
  only. The operator grants the controller `list` on events in `default`
  for this provider only, and itself now holds `list` there to grant it.
  See [Replacing GPU nodes on AKS](docs/cloud-azure.md) for the minimal
  role and what the step deletes.

- **GCP provider for GKE (experimental, not validated on accelerator
  hardware; start in DryRun).** Once, on a pre-release build: GKE Standard add-first replacement completed on a live cluster (fixed-size single-zone node pool, CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity; device health on the new node was not checked). Not repeated on v1.0.0-rc.1. Once, on a pre-release build: GKE Standard remove-first replacement on a fixed-size pool completed on a live cluster, with the pool's size restored (CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity). Not repeated on v1.0.0-rc.1. `spec.cloud.provider: gcp` with
  `spec.cloud.gcp` (project, location, cluster) replaces a GPU node on GKE
  Standard by deleting its instance from the node pool's managed instance
  group, a Compute Engine call GKE does not document for node pools.
  Remove-first on an autoscaled pool deletes the instance and leaves the
  size to the autoscaler. On a fixed-size pool, add-first grows a pool in
  one zone by one through GKE and deletes only named instances; a pool is
  never shrunk through GKE. Remove-first on a fixed-size pool, also across
  zones of equal size, deletes the instance and sets the pool back to its
  size through a plan recorded on the incident: after a restart the
  controller finishes it from the record, one plan is open per pool, no zone
  is ever lowered, and a pool it cannot set back safely ends as
  needs-operator with the `gcloud container clusters resize` command. New
  incident columns (SQLite migration 0035, PostgreSQL 0026).
  Recycle is not available. On pools with auto-repair, recovery runs only on
  Ready nodes with no auto-repair or other GKE operation running on the pool
  or cluster; Autopilot clusters are observe-only. Host maintenance is
  recorded and starts no step. Authentication is Application Default
  Credentials, on GKE Workload Identity Federation, only. See
  [Replacing GPU nodes on GKE](docs/cloud-gcp.md) for the roles and what the
  step deletes.

- **Cloud contract for a repair that cannot be turned off.** A provider can
  report `not-ready-only`: its cloud repairs only NotReady nodes, so
  recovery proceeds only while the node is Ready, before and after the
  provider's checks. A provider can ask for the node's recent events from
  named sources (reason and time, never the message; a failed or
  truncated read counts as unknown). A replacement that finds no capacity
  for a successor before deleting anything fails as "replacement capacity
  unavailable". A provider can refuse remove-first for a node
  (`cloud.RemoveFirstChecker`); the controller asks before the cordon and
  holds the step with the reason. AWS behaviour is unchanged.

- **Recovery estimates in Overview and the CLI.** Set
  `spec.manualRecoveryBaseline` to compare incident durations with your
  team's manual recovery time. Each estimate includes the baseline. DryRun
  results appear separately. Existing recovery report JSON fields remain
  available for API clients.

- **Cloud recovery pack on first install.** New installations use cloud policies
  in DryRun. Node-level policies require `--policy-pack bare-metal-alpha`
  (Alpha, not validated on real hardware). Repeat installs preserve existing policies.

- **Affected training jobs.** Incident details and approval previews show the
  accelerator workers observed on the node, grouped by verified Job, JobSet
  or RayJob. Workers with unknown owners remain visible. The incident retains
  its original map after the pods disappear. The controller receives `get` on Jobs, JobSets, RayClusters and RayJobs by default. Drain selection and impact previews now count positive accelerator requests as well as limits and ignore zero quantities.

- **The installer runs the metrics path.** `deploy/install.sh` writes
  `spec.observability` with the Collector, the metrics store and Grafana
  `Managed` for a new installation, after naming the third-party
  components it pulls; `--observability disabled` leaves them off. A
  re-run without `--observability` keeps an existing installation's
  block, External endpoints and Secret references included.
  `spec.observability.alertmanager` is now optional: absent means none. `--uninstall`
  keeps the metrics store's claim and prints how to erase it;
  `--uninstall --delete-data` deletes it too, only when it is labelled as
  this installation's. An installation without these blocks, including one
  upgraded from an earlier release, stays `Disabled` until you add them or
  re-run the installer with `--observability managed`. The sample runs the Managed stack. A new
  [Observability](docs/observability.md) page describes what each part
  promises, the combinations (an External Collector with the Managed store
  is not offered) and what happens when telemetry is lost.

- **Metric-alert detection with the Managed store.** The managed vmalert
  also evaluates `configs/vmalert/gpu-alert-rules.yaml` and sends what
  fires to the controller's new `/api/v1/webhooks/vmalert` endpoint (the
  Alertmanager API v2 body, the webhook bearer token): thermal, power,
  remapped-row budget, PCIe replays, a dead dcgm-exporter and a silent
  agent open incidents without an Alertmanager. The rules are plain PromQL
  and aggregate away the workload labels. The two liveness alerts fire
  only while the controller's own series still reaches the store, so a
  Collector outage opens no incident per node; `make test-alert-rules`
  checks both cases with vmalert-tool. `AlertDetectionConfigured`
  reports whether metric alerts reach the controller; with an External
  store it turns `True` when the controller accepts the first alert, which
  it records as `firstAlertAcceptedAt` in the inventory summary.

- **A kind smoke of the Managed metrics path.** The new
  `kind-integration-installer` CI job installs with the installer's
  defaults on synthetic DCGM input (CPU-only, no GPU) and checks that every
  Observability condition is `True`, the store runs with fsGroup 65532 on
  its claim, every dashboard series the components export reaches the
  store, no stored GPU series keeps a workload label, and vmalert's
  thermal-throttle alert reaches the controller while no liveness alert
  fires. Series that appear only on an event (incidents, steps, approvals)
  are listed, not required. The Managed pods now relabel a volume only
  when its root's group differs, so a large store starts without a full
  ownership pass.

- **Managed Grafana.** `spec.observability.grafana.mode: Managed` runs the
  official Grafana image (AGPL-3.0, unmodified, pinned by digest) with the
  store as a read-only datasource and the six dashboards provisioned,
  behind a NetworkPolicy that admits only the installation namespace, with
  anonymous access, sign-up, snapshots, public dashboards, the plugin
  catalogue and usage reporting off. The admin password is generated once
  into `<name>-grafana-admin`, which is deleted with the installation. With
  an External store `grafana.datasource` names the query address and an
  optional `Authorization` header Secret. `ObservabilityGrafanaReady`
  reports it. The legacy board's "Controller up" and "Agents down" panels
  also work on the OTLP path, which has no `up`.
- **Data and privacy page.** Documents agent privileges, operational data
  retention, monitoring destinations and the project security contact.

- **Recording rules with the Managed store.** A Managed store comes with a
  vmalert that evaluates `configs/vmalert/gpu-recording-rules.yaml` into
  it; the dashboards' `kubeneuron_gpu_*` series exist without a separate
  rule setup. `ObservabilityRulesReady` reports it. With an External store the
  rules are the user's to load.

- **GPU metrics from the existing dcgm-exporter.** A Managed collector
  scrapes the dcgm-exporter already in the cluster (the GPU Operator
  Service `nvidia-dcgm-exporter` by default, configurable in
  `spec.observability.collector.dcgmExporter`) and reports
  `ObservabilityGPUMetricsReady`. The workload labels `pod`, `namespace`,
  `container` and `pod_uid` are dropped unless `keepWorkloadLabels` is set.
  KubeNeuron does not install dcgm-exporter.

- **Managed metrics path.** `spec.observability.collector` and
  `spec.observability.store` take `Managed`, `External` or `Disabled` (the
  default when left out). Managed, the operator runs an OpenTelemetry
  Collector and a single-node VictoriaMetrics on a PersistentVolumeClaim
  that the operator never deletes (delete it by hand), both pinned by
  digest and behind NetworkPolicies, and reports
  `ObservabilityCollectorReady` and `ObservabilityStoreReady`; the
  controller and agents export OTLP with the node name as a resource
  attribute. External endpoints take their `Authorization` header from a
  Secret. `spec.observability.victoriaMetrics` is deprecated in favour of
  `store` and is not used as a metrics destination. The operator now needs
  NetworkPolicy access and delete on the Deployments, Services, ConfigMaps
  and ServiceAccounts it owns.

- **Recovery modes per policy: dry-run, approval and automatic.**
  `GPURemediationPolicy.spec.mode` selects who authorises a step that stops
  work: `DryRun` simulates the policy's incidents, `Approval` (the default for
  a policy without a mode, unchanged behaviour) waits for a named person, and
  `Automatic` runs the steps without a person within `spec.automatic`. An
  automatic policy must name its node pools and carries its limits (nodes at
  once, per pool, per-node cool-down, checkpoint wait, and a circuit breaker
  with an absolute floor that hands steps to a person when too much of a pool
  is unhealthy and stays tripped until the policy changes), who it declares
  enabled it and when, and the acknowledgement "I understand that automatic
  mode drains and replaces nodes without asking". `spec.replacement.strategy`
  (`AddFirst` by default, `RemoveFirst` only when named) and
  `spec.recycle.enabled` (off by default) bound how a node is replaced, in
  every mode: a replace step under `AddFirst` is held until the provider
  supports it, and a recycle the policy does not enable, or the provider does
  not allow, is skipped (`recycle skipped: …` in the audit trail) and the
  ladder continues with its next step or escalation. Both are checked before
  the first disruptive step: a replace under `AddFirst` anywhere on the path
  (with its escalations), or a recycle-only path without `recycle.enabled`,
  holds the incident before the node is cordoned or drained. A skip is not a
  failure or an escalation and does not count against the escalation cap; a
  recycle-only rung is skipped before its cordon. Automatic policies authorise only cloud recovery
  ladders.
  Every automatic step is audited as `policy:<name>` with the declared
  enabler, the policy generation and the time; `kubeneuronctl incident show`
  lists who approved or which policy authorised each executed step, and
  `kubectl get gpolicy` shows the mode and the effective mode. A step needing
  approval still cannot start without a person's decision or the live
  automatic policy, and a pool the provider has not confirmed is unavailable
  in every mode. Node-level actions (GPU reset, reboot, driver reload or
  reinstall, scripts) are alpha and are never authorised by an automatic
  policy; they always wait for a person. Automatic mode is never enabled by default, by the installer
  or by a sample.

  **Upgrade note:** a policy whose playbook replaces or restarts a node
  through the cloud API holds that incident before the cordon until it names
  `replacement.strategy: RemoveFirst` (until add-first replacement exists) or
  `recycle.enabled: true`.

- **Which kernel log a source reads.** An agent's available `nvidia-kmsg`
  and `amd-kmsg` signal sources carry an optional `via`, `journal` or
  `kmsg`, and `kubeneuronctl health` names it in the row's WHY. An older
  agent sends none and its row reads as before.

### Fixed

- The release install manifest keeps the operator's `root-events` Role and
  RoleBinding in `default`. The kustomize build moved them into
  `kube-neuron`, so an installation from the manifest with
  `spec.cloud.provider: azure` failed to reconcile (the operator could not
  grant the controller `list` on node events), and the operator could not
  record events on the KubeNeuron object. Installation from a repository
  checkout and the Helm chart were not affected. CI and the release workflow
  now check each object's namespace in the manifest.
- `kubeneuronctl approve` and `reject` print `approve: <id>` and `reject: <id>`
  instead of `/approve: <id>`.
- The dry-run section of `kubeneuronctl report` no longer says
  "closed with no policy bound to the class" for every resolved incident
  without a verified simulated repair. The row is now "closed unverified"
  and names the cases it counts: no policy, a playbook that only observes, or
  a ladder a person closed before it verified.
- `kubeneuronctl incidents show` prints the current approval round while an
  incident is `AWAITING_APPROVAL`, so `--round` can be used without a
  notification channel.
- An incident on a node KubeNeuron had no record of when it opened, such as
  the quickstart's `quickstart-demo`, is no longer closed "as replaced" once
  the controller sees the node is not in the cluster; the close reason says
  that KubeNeuron had no record of the node.
- On AKS and EKS too, a replacement held by its permission check names the
  missing permission, or the error code the cloud answered with, and what to
  do, instead of showing the cloud's error, which can carry the subscription
  and resource group (Azure) or the role's ARN (AWS); that error goes to the
  controller log. The three clouds now answer the operator the same way.
- On GKE, a replacement held by its permission check now says which Google
  API is disabled or which permission is missing, and what to do, instead of
  showing Google's error, which names the project; that error goes to the
  controller log. `kubeneuronctl pools` runs the same check, so a pool no
  longer shows as available while every replacement in it would hold. The
  GKE guide lists the APIs to enable, including Cloud Resource Manager, and
  the disks a deleted cluster leaves behind.
- A replacement whose cloud operation settles after the incident has entered
  `VERIFYING` (on GKE the pool's resize back to its size finishes there) no
  longer goes to `NEEDS_HUMAN` with "verification failed: signal recurred
  during quiet window". Closing the replacement plan, or an operator's
  acknowledgement, while the incident verifies is no longer read as a new
  signal; a signal that does recur still escalates.
- A remove-first replacement of a node whose agent does not inventory its
  vendor's devices (for example AMD without a device adapter) no longer goes to
  `NEEDS_HUMAN` with "The incident recorded no accelerators to compare new
  node … against": the accelerator resources the old node advertised are
  recorded with its pool, and the new node is compared with them, at the
  depth of node readiness and advertised capacity. A verification that waits
  now says why on a `verify-waiting` audit row in `incidents show`, instead of
  only in the controller's debug log.
- **EKS: a default node group no longer blocks replacement, and every hold says
  why.** A managed node group without `nodeRepairConfig`, which EKS reports
  for groups created without the setting, reads as node auto repair off, the
  EKS default; it used to hold every replacement. The settling check no longer
  uses the group's `modifiedAt`, which EKS moves without an update and which
  kept the 30-minute window from ever closing. It now uses the update history,
  and an update that only changed the group's size does not open the window.
  `kubeneuronctl incidents show`, the incident's audit and the pool's row in
  `kubeneuronctl pools` give the reason and what to do, or when the check
  passes; the controller log carries the AWS error with the incident ID. See
  [Add-first replacement on EKS](docs/cloud-aws.md#when-ekss-own-repair-holds-a-replacement).

- **EKS: add-first waits for the Auto Scaling group to start the launch.**
  The group starts the new instance some seconds after EKS reports the size
  update done. KubeNeuron used to read the empty activity history in that gap
  as an unconfirmed launch and stop the replacement for the operator, while
  the additional node was already on its way. It now waits up to five minutes
  for the launch activity before it hands the replacement over, and keeps
  waiting while the new instance is pending and its launch runs or has
  finished.

- **Add-first accepts a successor whose agent inventories no devices.** When
  the agent of the old node reported no accelerators, as for a vendor it does
  not inventory, the successor's agent was still asked for some, so the
  replacement never completed. The successor is now ready when it is Ready,
  has the old node's allocatable accelerator resources and its agent has
  registered since the request; the health of its devices is not checked in
  that case. `kubeneuronctl incidents show` says whether the wait is for the
  agent's registration or for its accelerators.

- **AKS and GKE: a fresh installation with a cloud provider becomes Ready.**
  The cloud policy pack ships an optional recycle ladder that no policy uses.
  The operator checked every playbook against the provider's capabilities,
  and only AWS can recycle a node in place, so on `azure` and `gcp` the whole
  configuration was rejected and the installation never became Ready. Only
  playbooks a policy reaches, directly or through `onFailure`, are checked
  now; a policy that reaches a recycle step is still rejected on those
  providers.

- List endpoints of the operator API answer an empty list as `[]` (or
  `"items": []`), not `null`.
- Concurrent live repair incidents on the same node share one repair owner. The
  controller identifies the node by its pinned cloud identity or the Kubernetes
  Node UID recorded when the incident opened. Waiting incidents show the owner ID before
  approval, drain or replacement. A GPU reset and a disruptive node step on the
  same node wait for each other to finish. SQLite migration 0037 and PostgreSQL
  migration 0028 persist ownership across controller restarts. After checking
  an unconfirmed replacement in the cloud provider, operators can record its
  completion or cancellation on the owning incident with
  `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you verified>"`.

- The recovery report's GPU-hour fields and `kubeneuron_degraded_gpu_seconds_total`
  count GPUs only (`nvidia.com/gpu`, `amd.com/gpu`): an incident on TPU chips
  or AWS Neuron devices is no longer charged there as one GPU; the new
  per-resource fields count it in its own unit.

- The recovery report's GPU-hour fields and
  `kubeneuron_degraded_gpu_seconds_total` count a node-scoped incident with
  the GPUs it recorded when it opened, not the node's inventory when the
  report or the metric is read, so they agree with `accelerator_groups` after
  a node's inventory changes. Incidents opened before the record existed are
  counted from the inventory as before.

- **Re-running the installer no longer replaces what an installation
  has.** `deploy/install.sh` on an existing installation used to generate a
  new operator API token, webhook token and panel password and re-apply the
  whole KubeNeuron, which locked out clients and the Alertmanager or
  vmalert holding the old tokens and reset edits such as the execution
  mode. It now keeps the three Secrets and the KubeNeuron's spec, updating
  only the component images and an explicit `--observability`, and its
  summary says the token and sign-in were kept instead of printing them as
  new. TLS material was already the operator's and is untouched.

- **A dead GPU exporter no longer starts recovery (behaviour change of the
  dependency profile).** `GpuExporterDown` used to open a `driver-hang`
  incident, which the baseline pack bound to the in-place reset ladder, so
  a stopped dcgm-exporter on a node with an idle GPU could end in a reset
  and, by escalation, a drain. It now opens `exporter-down`, a monitoring
  gap, at severity warning instead of critical (the alert is warning on
  both metric paths), bound to observe in every shipped pack. The
  controller never runs a step for `exporter-down` or `agent-down`, in any
  mode and whatever policy binds them, and says so in the incident, the CLI
  and the panel. Neither opens an incident for a node that is no longer in
  Kubernetes or was replaced under the same name.
  `driver-hang` remains the class of an amdgpu ring timeout.

- **kmsg watcher cancellation on macOS.** The kernel-log reader opens its
  source non-blocking, so cancelling the watcher wakes a reader parked on an
  empty FIFO on darwin as it already did on Linux; the FIFO test now passes
  on both.
- Cloud recovery checks provider eligibility before requesting approval or
  starting a ladder. Missing identity or repair evidence holds execution;
  incident details and the CLI show the last recorded eligibility assessment.
  Cloud verification does not treat an old-node heartbeat as replacement proof.

- Cloud recovery incidents are no longer resolved merely because the old node
  disappears. Cleanup preserves pending verification across playbook reloads
  using durable cloud-step history, and holds when that history is unavailable.

- Installer uninstall retains SQLite state and audit history by default, waits
  for operator acknowledgment, and permits reuse on reinstall. Deleting state
  requires `--delete-data` with confirmation (or `--yes`). Uninstall only removes
  policy/playbook objects that reference its own installation, including legacy
  objects without the new installation label. Upgrade the operator before using
  the new retention-aware installer; otherwise uninstall stops before deletion.

### Security

- **Supply chain: signatures checked, inputs pinned.** `hack/verify-release.sh`
  now requires cosign and verifies the checksum file's signature and every
  image digest in `images.txt` against the exact release-workflow identity
  for the tag (`.github/workflows/release.yaml@refs/tags/<tag>`), instead of
  any identity under the repository and instead of passing with "signature not
  checked" when cosign was missing. Every GitHub Action is pinned to a full
  commit SHA, and the Go builder, distroless bases, CI service and hw-e2e
  helper images to multi-arch digests; `hack/verify-pins.sh` (in `make lint`
  and CI) fails on an unpinned action or image tag. CI now runs shellcheck
  v0.11.0 (pinned by checksum) over `hack/*.sh`, matching local `make lint`.
  Images stay built without buildx provenance attestations, as before; no
  provenance is claimed. Every image now ships `/licenses/BASE-IMAGE-PACKAGES`:
  the Debian packages of its pinned distroless base (glibc under LGPL in the
  agent's), with versions, the licences their copyright files declare and
  their Debian source locations, regenerated by
  `hack/base-image-packages.py` and checked against the pinned digests in
  `make lint` and against the images in `make verify-image`. Pull requests
  must have every commit signed off by its author (DCO), checked by
  `hack/verify-dco.sh` in its own workflow, documentation-only pull requests
  included.
- **Licence gate in CI.** The licences of all Go dependencies are checked in
  CI. `make verify-licenses` (part of `make lint`) now records the SPDX
  identifiers that each Go dependency's legal files match in
  `third-party-inventory.json`, detected from the licence text itself, and
  fails, naming the module, unless every one is on the allowlist (Apache-2.0,
  BSD-2-Clause, BSD-3-Clause, MIT, ISC, 0BSD, Zlib, BSL-1.0, and the Go patent
  grant beside BSD-3-Clause). GPL, LGPL, AGPL, MPL, proprietary or
  unrecognised text stops the build, and so does a module with no licence
  text at all; the one reviewed exception is `modernc.org/memory`'s logo
  attribution file, bound to its exact content. The base images and the
  `nsenter` we build into the agent image are not covered by this gate. The
  Helm chart now declares `artifacthub.io/license: Apache-2.0`.

- **The agent image no longer ships BusyBox.** Its `nsenter` helper is
  toybox (0BSD), statically linked against musl (MIT). The Debian base image
  still provides glibc (LGPL) as before. `nsenter` (the one host tool the
  agent needs, to reach the host's init through PID 1's namespaces) is built
  in `build/Dockerfile` from a checksum-pinned source as a single static
  binary, natively for amd64 and arm64; the per-release BusyBox source archive
  is gone with it, and the agent image's licence label reads
  `Apache-2.0 AND 0BSD AND MIT`. `make verify-image`
  fails on any BusyBox or uClibc file and runs the real
  `nsenter -t 1 -m -u -i -n -p --` in the built image. The BusyBox and
  uClibc-ng sources for the 0.x agent images are kept and are available on
  request (open an issue in this repository).

- Cloud identity changes terminate the old incident as SUPERSEDED without
  claiming recovery. Open-incident indexes permit fresh signals to create a new
  incident; retained cordon ownership is preserved. Guarded recycle verifies a
  new Ready boot of the pinned target and atomically records its updated pin and
  audit before further cloud actions. GPU-hours reports separate superseded
  targets from recovered capacity.

- **A live file configuration must name the nodes destructive steps may run
  on, and file playbooks are decoded strictly.** With `dry_run: false`, an
  empty `destructive_execution_node_selector` used to mean "every node"; the
  controller now refuses to start with it, and a reload is rejected with the
  running configuration kept. Allowing every node takes an explicit
  `destructive_execution_all_nodes: true`. File playbooks now reject unknown
  keys and extra YAML documents, so a misspelt `approve: required` is an error
  instead of a step without approval.

  **Upgrade note:** a hand-written file config with `dry_run: false` and no
  selector stops the controller from starting; add the selector (or the
  explicit all-nodes entry). A file playbook with an unknown key no longer
  loads; fix the key. Operator-managed installations are unaffected.

- **PostgreSQL: one live lease per node, and two related races closed.**
  Two agents' claims for one node that picked different actions (a plain
  claim and the restorative claim, for example) could both win on
  PostgreSQL, because the "no lease is held on this node" check read the
  statement's snapshot. Claims for one node now run one at a time under a
  transaction-scoped advisory lock. Two first accelerator reports for a node
  arriving at once no longer fail with a duplicate-key error; the newer one
  wins. An idempotency key whose previous use has expired now starts a new
  request instead of replaying the old result. SQLite behaviour is unchanged.

- **Pause and approval decisions now hold in every case.** An approved step
  no longer starts while its node is paused: the pause is checked before every
  step, including one resumed from approval, and the approval stays recorded
  until the pause is lifted. If the pause state cannot be read, the incident
  holds instead of running. The first decision of an approval round is final:
  a second approve or reject is refused with `409`, and a later approve can
  never override a reject. A request older than the approval TTL can no longer
  be decided, and a decision recorded after the expiry is ignored.

- Cloud recycle and replace execution now require the incident's pinned node
  identity and a guarded provider mutation contract. Missing or incomplete
  identity blocks execution; the controller no longer resolves a replacement
  target from the current node name at dispatch. Providers without the repair
  evidence contract remain unavailable for these actions. Eligibility is checked
  again before step admission and after checkpoint coordination, before cloud
  disruption. A refusal holds the current step instead of escalating.

- **File playbooks can no longer restart or destroy a node without a human.**
  The controller now refuses, at start and on reload, a playbook step with
  `agent.reboot`, `platform.recycle_node` or `platform.replace_node` that does
  not set `approval: required`, the rule the operator's compiler already
  applied to CRD playbooks; at execution time such a step always parks for
  approval, whatever the playbook text says. The shipped file ladders in
  `configs/playbooks` now ask for approval at the same steps as the CRD pack:
  the drain in `drain-and-reset`, `reboot`, `rma`, `fell-off-bus` and
  `driver-reinstall`, the eviction in `workload-restart`, the reset in
  `gpu-reset` and `reset-when-idle`, and the reboot in `driver-reinstall`
  (previously unapproved). A test keeps the two sets in agreement.

  **Upgrade note:** a hand-written file playbook with an unapproved reboot,
  recycle or replace step now stops the controller from starting; add
  `approval: required`. Installations that ran the shipped file ladders with
  `dry_run: false` will now see approval requests where they did not before.

- **Notification delivery errors no longer carry the endpoint secret.** A
  failed Slack, webhook or PagerDuty delivery used to log the full endpoint
  URL on every retry and in the dead-letter record, and for Slack that URL is
  the credential. Errors now keep only the scheme and host; path, query,
  userinfo, the webhook bearer token and the PagerDuty routing key are
  removed. The asynchronous delivery worker redacts again before it logs, for
  notifiers that do not do it themselves.

- **Cookie-authenticated mutations must come from the panel's own origin.** A
  state-changing operator request authenticated by the session cookie, and
  `POST /api/v1/logout`, is refused with `403` when `Sec-Fetch-Site` is not
  `same-origin`, or when its `Origin` (or `Referer`) names another host,
  including a sibling origin of the same site that `SameSite=Lax` does not
  stop; a request with none of these headers is refused as well. Its body must
  be `application/json` (a YAML type for a candidate upload), so a
  `text/plain` or form body is refused with `415`. Bearer-token requests (CLI,
  service accounts) are unchanged. Behind a reverse proxy, `X-Forwarded-Host`
  counts as the request host when proxy headers are trusted.
- **The controller configuration fails closed.** A policies file that omits
  `safety.dry_run` now runs in dry-run; live execution needs an explicit
  `dry_run: false`. The policies file and the maintenance-window, signal-mapping
  and node-config files are decoded strictly: an unknown key (for example a
  misspelt `dryRun`) or a second YAML document is an error at start-up, and a
  reload that hits one is refused and keeps the running configuration. Absent
  flap settings take the CRD defaults (3 in 24h) instead of switching flap
  detection off, and a negative approval TTL, flap setting or verify quiet
  window is rejected.

  **Upgrade note:** hand-written configuration files with keys the controller
  does not know now stop the controller from starting; remove or correct them.
  Configuration compiled by the operator is unaffected.

### Fixed

- Grant the operator status permissions for maintenance windows and node
  configurations in both installation manifests and Helm, so these resources
  can reconcile and update the runtime configuration. Also allow deletion of
  the operator-owned legacy detect DaemonSet during reconciliation.
- **An agent action can no longer run past its lease.** The lease that
  authorizes an action is not renewed, so once it expires the controller may
  hand the action out again. The agent now runs the action under a deadline
  at the lease expiry minus the result-reporting grace, instead of the
  action's full timeout from the moment it starts. An action whose lease
  leaves less than 10 seconds, or a destructive action whose lease no longer
  covers its timeout (typically one recovered after an agent restart), is not
  started and is reported as not executed. A device reset, reboot, host
  service change or script is also refused when the deadline passes during
  its preflight, so a stalled check cannot be followed by a late side effect.
- **Operational mutations are atomic.** Every mutation of an operational record
  (candidate upload and revocation, policy preview, health-check request and
  cancellation, simulation, simulation-to-incident, and every autonomy plan
  lifecycle step: create, attach simulation, approve, pause, rollback, resume)
  now claims its idempotency key, changes the record and appends its audit
  event in one transaction, as runtime-contract qualifications already did. A
  failed mutation leaves no key behind, so a retry with the same key executes
  for real instead of answering as a replay of a change that never happened
  (an emergency pause or rollback could be reported as applied when it was
  not), and a change can no longer commit without its audit event. The
  reconciler's store-only transitions (plan moves, effect admission, dispatch
  claim, outcome and block, health-check completion) are one transaction
  each. A store that cannot commit atomically is refused for these writes.

### Changed

- Add-first on an AKS node pool configured with several availability zones is now refused before any incident step. Previously the new node could start in a different zone from the node it replaced. Use a single-zone node pool, or set `RemoveFirst` in the remediation policy that applies to these nodes. For GKE, the refusal now explains that add-first would add a node in every zone of the pool.

- When a recovery policy hold lifts, the audit records `recovery-available-again`. Existing `recovery-available` entries remain readable.

- In the `pkg/cloud` module, callers must persist `RequestedAt` before requesting a successor from a saved plan. A plan without this timestamp can be released without contacting the cloud.

- Agent reports from multiple GPUs can join one open node incident of the
  same class. The incident audit records the reporting GPU UUIDs.

- **The default rule pack is plain PromQL.** The recording rules and
  `gpu-rules.yaml` used MetricsQL functions (`bitmap_and`, `label_del`,
  `median`) that only vmalert and VictoriaMetrics accept, so Prometheus
  refused to load those files. The clock-event bits are now read with
  `floor(x / bit) % 2`, a fixed label is dropped with `label_replace`, and
  the fail-slow peer median is `quantile(0.5, ...)`; series names, labels
  and when an alert fires are unchanged. The dashboards were already plain
  PromQL and are now checked too. CI (`make check-rules`) loads every rule file and every panel
  expression with promtool (Prometheus v3.16.0) and with vmalert v1.147.0
  `-dryRun`, and runs one set of rule unit tests in both promtool and
  vmalert-tool. This is a check of the files, not a run against a live
  Prometheus. A Go test also fails on a MetricsQL-only function in the
  rules or the dashboards.

- Existing cloud agents with node-level actions disabled lose local kmsg access.
  Numeric NVIDIA XIDs require DCGM field 230, which the shipped exporter profile
  omits. Polling its last value can miss repeated XIDs and the `xid-app` threshold.
  Without DCGM, numeric XIDs are unavailable. AMD kernel ring timeouts and PCIe
  errors are unavailable. Accessible AMD SMI tooling still reports ECC and page retirement.

- `kubeneuron_incidents_recovered_total` now requires an audited live
  remediation followed by verified resolution. Dashboards and alerts using
  this counter may show fewer recoveries after upgrade because manual and
  observe-only closures are excluded.

- Existing bare-metal installations switch to observation on upgrade until the
  operator and the installation both enable alpha node-level actions.
- **Automatic replacement now needs `automatic.qualifiedProfiles`.** A
  policy in Automatic mode replaces a node without approval only when the
  node's accelerator runtime profile is listed in
  `automatic.qualifiedProfiles` and the fault is located on that node. With
  an empty list, an unlisted or unknown profile, or a fault that is shared or
  cannot be located, the replacement waits for approval and the incident
  states the reason. Existing Automatic policies stop replacing nodes on
  their own until profiles are listed.

- **AWS checks replacement permissions.** Replacement requires a successful
  permission probe for `ec2:TerminateInstances` on the pinned instance.
  Replacement on EKS has not yet been validated against a live cluster.
  Start in `DryRun` mode.
  Replacement calls `TerminateInstances` first. The Auto Scaling group then
  launches a successor. Adding a node before termination is not yet supported.
  Stop/start recycle stays disabled for managed groups. To inspect native repair for an EKS managed
  nodegroup, the controller role needs `eks:DescribeNodegroup`,
  `eks:ListUpdates`, `eks:DescribeUpdate`,
  `autoscaling:DescribeAutoScalingInstances`,
  `autoscaling:DescribeAutoScalingGroups`,
  `autoscaling:DescribeScalingActivities` and `ec2:DescribeInstanceStatus`.

- **DCGM is no longer bundled in the agent image.** Removed NVIDIA's packaged
  `dcgmi`, its libraries and added `libgcc_s` dependency after license review.
  The agent uses the narrower `nvidia-smi` health source unless a working client
  is supplied; missing runtime attestation keeps destructive actions blocked.

- CI now tests linux/arm64 with native race tests, kind integration, and
  image verification alongside linux/amd64.

- **Adapter contract in `pkg/`.** The accelerator adapter contract
  moves from `internal/accelerator` to `pkg/accelerator`, now its own Go
  module (standard library only, tagged `pkg/accelerator/vX.Y.Z`). The cloud
  provider contract moves from `internal/cloud` to `pkg/cloud`, also its own
  Go module (standard library only, tagged `pkg/cloud/vX.Y.Z`). The NVIDIA and
  AWS implementations stay in `internal/`. Every source file carries an
  `SPDX-License-Identifier: Apache-2.0` header, checked by
  `hack/verify-spdx.py` in `make lint` and CI.
- **The accelerator report protocol accepts any well-formed vendor id**:
  lowercase letters, digits, and hyphens, at most 32 characters
  (`types.AcceleratorVendor.Valid`, and the same rule for
  `accelerator.Vendor.Valid`, which previously accepted any non-blank string).
  The four vendor constants stay. An adapter for a vendor outside them (AWS
  Trainium is on the roadmap) now posts accelerator reports, and the
  controller verifies that vendor's device-scoped incidents against a current
  report instead of the heartbeat alone. The vendor lists in the
  `GPURemediationPolicy` `match.vendor` enum, the `AcceleratorRuntimeProfile`
  `vendor` enum, and the HTTP API readiness and runtime-contract filters are
  replaced by the same format check. A profile for a vendor other than NVIDIA
  still admits no action: it needs a ready report, which only the NVIDIA
  preflight produces, and physical reset stays withheld from adapters without
  a preflight.
- Toolchain: `go.mod` `toolchain`, the build image, and every workflow
  `go-version` move from go1.26.10 to go1.26.11, which fixes
  [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859) in `net/http`.
  `govulncheck` failed on it in CI. No Go source changed.
- **Only an authenticated agent names an incident's vendor.** A `vendor`
  annotation on an Alertmanager alert or a manual trigger is no longer read as
  the incident's vendor, and the controller rejects an agent event whose fault
  names a malformed vendor id (as a poison event, `invalid-vendor`).

### Added

- **OTLP metrics export from the controller, agent and operator.** Each
  process can push the series it serves on `/metrics` to an OpenTelemetry
  Collector over OTLP/HTTP (protobuf), through the Prometheus bridge
  from the same registry, so names and labels are identical and nothing is
  counted twice. Off unless `OTEL_EXPORTER_OTLP_ENDPOINT` (or the
  metrics-specific variable) is set; the standard `OTEL_*` variables
  configure it. A failed export is dropped and counted in
  `kubeneuron_telemetry_export_failures_total`, never blocks the process, and
  the final flush at shutdown is bounded to 5 s. A test fails the build if a
  metric label could carry a person's identity, a credential, a URL or a
  workload name (namespace, pod, job).

- **Accelerator adapter registry.** `accelerator.Register`, `Build`,
  `Registered`, and `Vendors`, modelled on the cloud provider registry.
  Built-in adapters are listed in one registration file,
  `internal/accelerator/adapters/adapters.go`.
- **The agent drives every enabled adapter.** The agent builds each
  registered adapter whose vendor is enabled (`-adapter=<vendor>`, options
  with `-adapter-option=<vendor>.<key>=<value>`; NVIDIA is still enabled by
  `-nvidia-observation` with its existing settings). For each adapter it
  posts one accelerator report per node and vendor from the adapter's
  inventory, capabilities, and health checks, and sends its polled and
  streamed detections as vendor-neutral fault events. NVIDIA preflight is
  an optional extra interface: an adapter without it is observation-only
  (its report is never ready and never declares a physical-device reset).
  An adapter that fails to build fails closed for its own vendor only: it
  posts a not-ready report and no longer stops the agent from starting.
- **`spec.agent.adapters` on the KubeNeuron CRD.** An installation enables
  registered accelerator adapters without operator changes: a list of
  `{vendor, options, hostTooling}`, one entry per vendor (duplicates and
  malformed vendor ids are rejected by the API server and the operator). The
  operator renders one `--adapter` per entry and one `--adapter-option` per
  option, in a stable order; `--nvidia-observation` is unchanged. Each
  adapter's `hostTooling` mounts its host binaries, libraries, and device
  nodes (for example `amd-smi` and `/dev/kfd`) read-only under
  `/host/adapters/<vendor>/`. The operator's new `--default-agent-adapters`
  flag, set by the Helm value `agentAdapters`, adds the same entries to every
  installation. See [operations](docs/operations.md#accelerator-adapters-in-the-agent).
- **`accelerator.ErrNotPresent`.** An adapter factory returns it when the
  node has none of its vendor's hardware or tooling. On a mixed fleet the
  agent then skips that vendor on that node quietly: one info line at
  start-up, no report, no warnings.
- **Tests for the `pkg/cloud` registry** (registration, duplicates, lookup of
  an unregistered provider), now that it is a public contract.

## Earlier releases

0.x releases are no longer published, and their notes are not kept in this file. Upgrading from 0.x is not supported; see [Moving from 0.x to v1.0](docs/upgrade.md#moving-from-0x-to-v10).
