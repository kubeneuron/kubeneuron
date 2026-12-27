# Replacing GPU nodes on AKS

**Experimental.** Three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): AKS add-first replacement completed on a live cluster (CPU nodes, synthetic accelerator capacity; in the last two runs under an Automatic policy, without manual approvals, on AKS 1.36, Ubuntu 24.04, Standard_D2s_v3 nodes in a fixed-size single-zone user node pool; verification depth: node readiness and advertised capacity; no GPU was present and device health on the new node was not checked).
Three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): AKS remove-first replacement on a fixed-size node pool completed on a live cluster (CPU nodes, synthetic accelerator capacity; in the last two runs under an Automatic policy, without manual approvals, and, as documented for a fixed-size pool, the pool grew by one node before the machine was deleted; verification depth: node readiness and advertised capacity; no GPU was present and device health was not checked).
The live runs used a single-zone node pool; add-first across zones (AnyPoolZone) was tested with a simulated AKS provider only, until the successor is created: its zone, its readiness and the removal of the old machine are not checked.
On accelerator hardware it was run once, on 26 November 2026, on images built from the same commit: add-first and remove-first on a Tesla T4 node pool (Standard_NC4as_T4_v3, NVIDIA driver installed by AKS, NVIDIA device plugin) completed under an Automatic policy, without manual approvals. The test reported each fault only as a `GPUMissing=True` Node condition while the GPU was present, and device health was not checked. Start in
KubeNeuron's `DryRun` mode and move a narrow node selector to live recovery
only after you have watched it decide on your own cluster; see
[Before the first replacement](#before-the-first-replacement).

!!! warning "Replacement deletes a billed instance"
    A `ReplaceNode` step deletes the virtual machine behind the node from its
    AKS node pool. The deletion cannot be undone, and a replacement may not
    appear: the region can run out of capacity or your subscription out of
    quota. On a fixed-size pool KubeNeuron first grows the pool by one node,
    which Azure bills while it exists. If the operation is abandoned
    part-way, that extra node can remain until a person removes it. In a node
    pool with scale-down mode `Deallocate`, a delete request can leave the
    machine in the pool, and it may still exist and be billed; KubeNeuron
    starts no replacement in such a pool (see
    [Pools with scale-down mode Deallocate](#pools-with-scale-down-mode-deallocate)). You, the
    operator, are responsible for the instances this step deletes and for the
    capacity it leaves.

When a replacement fails for lack of capacity, check the incident for the provider's reported cause and a suggested action. If the error code leaves capacity and quota ambiguous, check the account quota for the machine type, then the provider's status for the zone.

## What KubeNeuron does on AKS

AKS has no supported way to restart a single node: rebooting, deallocating or
reimaging a scale set instance directly leaves the cluster unsupported. So on
AKS:

- `RecycleNode` is never available. A ladder goes straight to replacement.
- With the default `replacement.strategy: AddFirst`, on a **fixed-size
  pool**, the new node comes up before the old one is cordoned; see
  [Add-first on AKS](#add-first-on-aks). On a pool under the cluster
  autoscaler, add-first is unavailable and the incident is held, with the
  reason, before the step it has reached, normally the cordon.
- With `RemoveFirst`, `ReplaceNode` changes the pool only through the AKS
  agent pool API; it also reads the cluster and the controller's permissions
  on the pool. AKS
  neither cordons nor drains the node. The shipped playbooks cordon and drain
  it before the replacement; a custom playbook must do so itself.
    - On a **fixed-size pool**, KubeNeuron grows the pool by one and waits
      for the resize to finish. It then reads the pool and its machines,
      and deletes the node's machine only if the pool has settled at the
      grown size and lists the new machine. A pool settled at the grown size
      that does not list the new machine yet is read again every 15 seconds
      until the step's time limit; if the machine is still not listed then,
      the step stops with a message that the pool is one node larger and
      carries the `kubeneuron-replacing` tag, nothing is deleted, and the
      incident needs an operator (see
      [When a pool needs an operator](#when-a-pool-needs-an-operator)). This
      was checked with a stand-in for the Azure API; it has not run on a live
      cluster. Otherwise, as when there is no capacity or quota for the new
      machine, the step fails as "replacement capacity unavailable" and
      nothing is deleted. Capacity is added
      before the old instance is deleted, but after the drain: workloads are
      already evicted while the new node comes up.

      If Azure refuses the removal after the pool was grown, KubeNeuron does
      not shrink the pool back, because a smaller size can remove a different
      machine; the added node may still be running and billed until you remove
      it or the pool is resized. After KubeNeuron records a definite refusal,
      it holds the pool: it sends no further delete or resize for this
      replacement and starts no new remove-first replacement in the pool.

      `kubeneuronctl status` shows a line that begins `pool <pool>: Pool
      <pool> grew by one node. For incident <id>, the cloud provider then
      refused to delete the old machine.`, `kubeneuronctl pools` adds the same
      text, without `pool <pool>: `, to the REPLACEMENT column of the pool's
      row, and one `needs_human` notification with the text KubeNeuron saved
      for that hold is queued for each held replacement; delivery can be
      retried, so it can arrive more than once. When the incident goes on to
      another playbook that replaces the node, the pool can be grown again; if
      that removal is refused too, it is a new hold with a notification of its
      own, and its text can name a different added node.

      The text says what KubeNeuron read right after the refusal and is not
      updated later. When KubeNeuron could not confirm the pool size, the text
      says so and names no node. Otherwise it names the added node when
      KubeNeuron could identify it, and says that it could not when it could
      not. Do not take that name as the machine to delete: list the pool's
      machines with `az aks machine list` first.

      The hold ends when a later check confirms that the old machine is gone
      and finishes the replacement on the pool; an extra node in the pool, a
      pool busy with another operation or a failed clean-up can keep the hold.
      While no deletion is confirmed, the hold also ends when a later check
      confirms that the old machine is still in the pool's machine list and
      reads the pool at its node count from before the growth; the replacement
      is then recorded as not started. Neither of the two resolves the
      incident. The node count alone does not end the hold, and a machine that
      matches the recorded one only in part, or that is listed in a pool with
      scale-down mode `Deallocate`, does not count as still listed. While no
      deletion is confirmed and a check cannot confirm that the old machine is
      still listed, or cannot compare the node counts, the hold stays; at the
      first such check that is decided more than an hour after the replacement
      was planned, the replacement is left to an operator. When the machine
      list gave no confirmation, the text is `After one hour KubeNeuron could
      not confirm that the old machine left the AKS pool. The machine may
      still exist and be billed.` When the list had the old machine and the
      pool's node count could not be read or was not a positive number, or the
      record has no usable node count from before the growth, the text is
      `More than an hour has passed since the replacement was planned. AKS
      still listed the old machine at the last check, and KubeNeuron could not
      compare the size of the pool with its size before the growth. The
      machine may still exist and be billed.` When the old machine is listed
      and the pool has another positive node count, also a smaller one, the
      hold and its warning stay, also after the hour, and KubeNeuron does not
      change the size of the pool. Once a deletion is confirmed, the pool's
      node count alone no longer ends the hold, and the clean-up can go on
      after the hour. The checks are made at the replacement's turn for a
      check with the cloud provider: about once a minute, or later when checks
      for other incidents and replacements come first.

      After you have checked the pool, you can end the hold with
      `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what
      you found>"`: this records your conclusion, does not check or change the
      pool, and can resolve the incident. Checked in unit tests with a
      simulated provider; it has not run on AKS.

      If the pool has up to 100 machines and exactly one machine is new
      after the growth, the resolution names it (`replacement_correlation:
      resize-diff`). The machine list from before the growth is saved with the incident, no
      tag is written for it. After a controller restart between the growth and
      the delete KubeNeuron compares the pool with the saved list to find the
      added machine; the resolution can then name the new node as the only one
      that joined the pool (`pool`). It has been exercised with simulated
      providers only.
    - On a pool under the **cluster autoscaler**, KubeNeuron deletes the
      machine and does not grow the pool. The pool has one node fewer until
      the autoscaler adds one, and the autoscaler decides whether it does.
- One replacement runs per pool at a time. KubeNeuron marks a pool it has
  grown with the `kubeneuron-replacing` tag. A retry continues the same
  replacement and never grows the pool twice. Before the resize is sent, the
  incident records the pool's node count, the target count and the tag the
  resize writes. After a controller restart, the pool is compared with that
  record; the resize is never sent again from it. A pool at the target with
  the tag and the new machine moves on to the delete, which is decided again
  like any other change. A pool whose last update succeeded, without the tag
  and still at its count at least two minutes after the record, has the
  replacement recorded as not started: KubeNeuron did not delete the machine.
  It does not
  uncordon the node, which earlier steps of the playbook may have cordoned
  and drained, and the incident can still go to an operator. A pool whose
  last update has neither succeeded nor failed, or that is at the target with
  the tag while its machine list does not yet have the new machine, is checked
  again at later turns of the replacement, and needs an operator if it is
  still so at the first check that comes more than an hour after the
  replacement was planned; a check after the hour that finds the pool in order
  still counts. Any
  other pool needs an operator. Azure does not report the resize operation
  itself, so the result rests on the pool's final state. Once the pool's machine list no longer has the machine, the tag is
  removed if the pool is back at its count and its machines agree with
  those saved for the replacement; otherwise the incident needs an
  operator (see
  [Checks against the machines saved at the start](#checks-against-the-machines-saved-at-the-start)).
  Tested with simulated providers only. A pool left a node larger, or
  a tag left behind, is reported as needing an operator and is never shrunk
  automatically: shrinking would delete a node AKS chooses.
- Under `RemoveFirst`, the ready-and-no-auto-repair check runs before the
  step starts, not again between growing the pool and deleting the machine.
  Growing a pool takes minutes; if the node turns NotReady in that time, AKS
  auto-repair can act on it while KubeNeuron deletes it. Under `AddFirst` the
  check runs again before the pool is grown and before the old machine is
  deleted.
- Each write to the pool carries its version (`If-Match`), so it does not
  overwrite a change of the pool object made after KubeNeuron read the
  pool. The machine list is a separate read; see
  [Checks against the machines saved at the start](#checks-against-the-machines-saved-at-the-start).
- A node is recognized only if it is a machine of an agent pool of the
  configured cluster: its scale set instance must be in the cluster's node
  resource group and listed by AKS in that pool. Anything else is refused.

### Pools with scale-down mode Deallocate

KubeNeuron starts no replacement, add-first or remove-first, in a node
pool whose scale-down mode is `Deallocate`: on a pool under the cluster
autoscaler too, and for a step that needs an approval as well as for an
automatic one. In such a pool a delete request can leave the old machine
listed in the pool, and a later scale-up can start the same machine
again. This was seen in one run without KubeNeuron, on one AKS cluster in
one region, on a CPU node pool with the autoscaler off, AKS API version
2026-09-01; nothing was observed about the machine's disks or billing.
The replacement is refused at the step the incident has reached, which is
normally before the node is cordoned, and the
incident's audit trail has a `recovery-unavailable` entry with the reason
`This AKS pool has scale-down mode Deallocate. A removal can leave the old machine in the pool, and a later scale-up can start it again.`
One `needs_human` notification is queued as well, for add-first and for
remove-first; a controller restart does not queue it again, and delivery
can be retried, so it can arrive more than once. It says
`recovery unavailable: This AKS pool has scale-down mode Deallocate. A removal can leave the old machine in the pool, and a later scale-up can start it again. KubeNeuron does not start this step. Check the pool configuration.`
At a replace step the text has `Nothing is removed.` in place of
`KubeNeuron does not start this step.`
While the pool has this mode, the incident waits and KubeNeuron does not
start the step the incident has reached. When the mode is found before the
first step, the node is not cordoned or drained by this incident. KubeNeuron
can use a recent read of the pool for this, and the mode can change
after the read. When KubeNeuron finds the mode only when it is about to
grow the pool, the replacement step fails and the pool is not grown.

After a delete request, in every pool, KubeNeuron takes the old machine
as removed only when the pool's machine list no longer has it, by name or
by resource path. The pool's node count alone does not count, and a list
that could not be read in full is a failed read, repeated on later
passes. KubeNeuron does not read the power state of the virtual machine.
When the list has a machine with the old machine's name at another
resource path, KubeNeuron does not take it as the old machine, leaves the
new node alone and leaves the replacement to an operator.

When the list still has the same old machine and the pool's mode is
`Deallocate`, KubeNeuron sends no further delete and leaves the
replacement to an operator with the outcome `needs-operator`. While the
incident waits for this replacement, one `needs_human` notification is
queued; delivery can be retried, so it can arrive more than once. It says
`AKS still lists the old machine in a pool with scale-down mode Deallocate. The machine may still exist and be billed. A later scale-up can start it again.`
When a check is still inconclusive after one hour, the replacement is
left to an operator in the same way, with
`After one hour KubeNeuron could not confirm that the old machine left the AKS pool. The machine may still exist and be billed.`
The hour runs from the recorded delete for add-first and from the plan of
the replacement for remove-first, and a controller restart does not start
it again. For add-first both texts end with
`KubeNeuron did not remove the new node.`
Check the machine and the size of the pool in Azure, then run the
`kubeneuronctl resolve <id> --cloud-operation-settled` command that the
hand-over prints: it records your conclusion and does not check or change
the pool.

For these reads KubeNeuron uses the pool read and the machine list
(`Microsoft.ContainerService/managedClusters/agentPools/read` and
`Microsoft.ContainerService/managedClusters/agentPools/machines/read`),
rights that the role in step 2 of [Setup](#setup) already lists; it reads
nothing from Azure Compute for them. This was checked with a stand-in for
the Azure API, not on AKS under that role.

Checked in unit tests with a stand-in for the Azure API; this has not run
on AKS.

### Checks against the machines saved at the start

When a replacement starts on AKS, add-first or remove-first, KubeNeuron
saves the name and the Azure resource ID of every machine of the pool
with the incident (see [Data and privacy](data-and-privacy.md)).
KubeNeuron checks the pool and the machine list before it grows the
pool, deletes a machine or removes its tag, and sends the request only
when the check passes. The first check can use the read that supplied
the saved list. On later checks, including after a controller restart,
KubeNeuron compares what it reads with what it saved.

If KubeNeuron reads the pool and its machine list successfully, the pool
does not use Deallocate and KubeNeuron cannot match the original machine
to a single machine of the pool before cordoning the node, the
remove-first replacement is refused with a `recovery-unavailable` entry
and the reason
`KubeNeuron could not match the original machine to a single machine in the AKS pool.`
The `needs_human` notification says
`recovery unavailable: KubeNeuron could not match the original machine to a single machine in the AKS pool. KubeNeuron does not start this step. Check the pool configuration.`

The three texts that follow belong to remove-first replacements. When
the check before a removal request shows machines or tags that do not
agree with this replacement, KubeNeuron does not send the request and
leaves the replacement to an operator with the first text; a read that
fails can be repeated on a later pass instead. The first text is
`KubeNeuron could not verify the machines and tags in the AKS pool against this replacement. It did not send this removal request. The pool may have an extra node that can be billed.`
When the old machine is gone and the check of the pool after the removal
fails (another size, other machines or other tags than this replacement
expects), KubeNeuron changes nothing in the pool and leaves the
replacement to an operator with
`After the removal, KubeNeuron could not verify the machines, size and tags of the AKS pool against this replacement.`
When that check passed and KubeNeuron cannot confirm that its request to
remove the `kubeneuron-replacing` tag took effect, later passes read the
pool again; they can find the tag already gone or send the request
again. If this still fails at the first check that comes more than one hour
after the plan of the replacement, the replacement is left to an operator with
the text below; during a
hold after a refused deletion the hour does not apply and KubeNeuron
keeps reading. When Azure's answer is one that KubeNeuron does not
retry, the replacement is left to an operator at once, during such a
hold as well. The text is
`After the removal, KubeNeuron could not confirm that it cleared the kubeneuron-replacing tag of the AKS pool.`
The pool may or may not still carry the tag. A controller restart does
not start the hour again. Each of the three texts is followed by
`Check the machine and the size of the pool, then run` and the
`kubeneuronctl resolve <id> --cloud-operation-settled` command; the
outcome is `needs-operator`, and an incident that was still active goes
to `NEEDS_HUMAN`. These texts do not print the saved list or the value of
a tag.

On a pool under the cluster autoscaler, where KubeNeuron writes no tag
and does not resize, the same check runs after the old machine has left
the machine list: the pool is still autoscaled and `Succeeded`, its node
count is the number of machines listed, the other saved machines are
there and the pool carries neither KubeNeuron tag. If it does not hold,
or the machine list cannot be read, the replacement is left to an
operator with the second text above. If the pool itself cannot be read,
KubeNeuron reads again at later turns of the replacement and leaves the
replacement to an operator when that still fails at the first check that comes
more than one hour after the plan.

The pool read, the machine list and the write are separate requests to
Azure. A change that someone else makes to the pool's machines after
KubeNeuron's read and before its request is not seen by this check.

Checked in unit tests with a stand-in for the Azure API and a SQLite
store; this has not run on AKS.

### Add-first on AKS

On pools configured with multiple availability zones, AKS chooses the zone of a new machine. With the default `SameZone` policy, KubeNeuron refuses add-first before requesting growth. Use a single-zone node pool, set RemoveFirst in the remediation policy that applies to these nodes, or set replacement.successorZone: AnyPoolZone if workloads on these nodes do not need the original zone.

For multi-zone add-first with `AnyPoolZone`, the controller counts zone restrictions on bound persistent volumes and required pod scheduling rules. The impact preview shows the counts when at least one pod on the node is tied to its zone, and says so when they could not be read. If the successor joins another zone, the resolution includes the saved counts. The warning is advisory in both Approval and Automatic mode. The ADD-FIRST column in `kubeneuronctl pools` shows a general warning without inspecting workloads. Pods that need the original zone (zonal volumes, zone node affinity) will not schedule on the new node. Use `AnyPoolZone` only for workloads without such requirements.

With no availability zones configured, AKS places regional instances throughout the region without guaranteeing that they share a zone. KubeNeuron does not check machine placement for these pools. [Microsoft Learn](https://learn.microsoft.com/en-us/azure/aks/reliability-availability-zones-configure#regional-node-pools)

The phases are those of [Add-first replacement](playbook-authoring.md#add-first-replacement):

1. **Plan.** KubeNeuron reads the pool: its node count and machines. Nothing
   changes in Azure.
2. **Request.** If the pool is still as planned, KubeNeuron writes the count
   plus one and the `kubeneuron-successor` tag (`<token>:<count>`) in one
   request. If the answer is lost, the tag shows the request reached AKS, and
   a retry never grows the pool again.
3. **Created.** Once the pool is `Succeeded` at the grown count with exactly
   one machine that was not there at the plan, that machine is the
   successor. A `Failed` pool with no new machine is a lack of capacity: the
   step fails, and what happens to the pool is described below. Any other
   result needs an operator.
4. **Replace.** After the successor's node is ready and the old node is
   drained, KubeNeuron deletes only the old machine, checks that the pool's machine
   list no longer has it, that the pool is back to its count and that its
   machines agree with those saved for the replacement, and removes the
   tag. The drain is the playbook's: the shipped
   playbooks cordon and drain before the replacement; a custom playbook must
   do so itself.

When the replacement is abandoned, KubeNeuron deletes only the successor
machine (if nothing but DaemonSet pods runs on it). If no machine came,
it does not write the count back: it removes its tag only when a new
read shows the pool `Succeeded` at its count from before the growth with
exactly the machines saved at the start. When the pool is still
`Failed`, or is at the grown count with no added machine, it changes
nothing in the pool, and the replacement is left to
an operator; the hand-over says that KubeNeuron could not confirm that
the replacement node was removed and that a node more than planned can
be billed. It deletes nothing while the pool is
still scaling, or when the pool holds machines it cannot account for: that
needs an operator. A delete whose result is unknown also needs an
operator. The successor counts as removed only when the
pool's machine list no longer has it. When AKS accepted its removal and
the list still has it or cannot be read, and when the pool's mode is
`Deallocate` by then, so that KubeNeuron sends no delete for it, the
replacement is left to an operator at once with the same hand-over, and
KubeNeuron does not remove its tag. The one-hour limit for the old machine
does not apply to the successor. The clean-up has a limit of its own. When
KubeNeuron retries a failed read during the clean-up, for example of the
successor's Node or of its pods, it saves the time of the first such failure,
and another such failure an hour or more after it leaves the replacement to an
operator. A retry that succeeds after the hour can still finish the clean-up.
The reads before KubeNeuron clears its tag on the pool can call for an
operator at once. A change of the cordon on the successor's Node that the API
server refuses or does not answer is tried again and does not count towards
the hour. When the read before the release of that cordon fails an hour or
more after the first saved failure, and before a hand-over is saved, the
hand-over also says that KubeNeuron could not read the replacement Node to
release its hold and that the Node can still be cordoned.

Add-first and remove-first replacements never run in the same pool at the
same time.

If the pool changes between the plan and the request, for instance while the
step waits a long time for approval, KubeNeuron does not grow it: the step
ends as add-first unavailable, and the replacement is planned again on the
next attempt.

### AKS node auto-repair

AKS node auto-repair cannot be turned off. It acts on nodes that are
NotReady. A GPU fault on a node that stays Ready is not something it repairs.
KubeNeuron therefore runs in the `not-ready-only` mode, shown on the
KubeNeuron resource's `CloudRecoveryAvailable` condition (reason
`NotReadyOnlyRepair`). Recovery runs only when the node is Ready before and
after every check, no `aks-auto-repair` event on the node in the last hour
has been seen, the node's events could be read in full and the pool has no
operation running. Otherwise recovery holds. KubeNeuron does not use AKS
system labels, taints or annotations to keep auto-repair away from a node.

These checks hold an incident whose ladder, from its current playbook on, has
a `ReplaceNode` or `RecycleNode` step, also before its steps on the node. An
incident of a ladder without such a step runs its steps on the node, such as
a GPU reset or a reboot, without them. Its cordon, drain and eviction of GPU
workloads wait for them if KubeNeuron matched the node to its machine when the
incident opened.

This rests on the AKS documentation and still has to be shown on a live
cluster.

## Node pool requirements

- A Virtual Machine Scale Sets pool, which `az aks nodepool add` creates by
  default. KubeNeuron refuses nodes of a VirtualMachines pool or of an
  availability set.
- For add-first, the cluster autoscaler off on the pool.
- Quota in the region for one more VM of the pool's size, and capacity in
  the pool's zone: on a fixed-size pool, both orders grow the pool by one
  node first.
- One zone or none, for the default `SameZone` placement; see
  [Add-first on AKS](#add-first-on-aks).
- A `NoSchedule` taint on a GPU pool (`--node-taints` of
  `az aks nodepool add`); see
  [Nodes without GPUs for the operator and the controller](install.md#nodes-without-gpus-for-the-operator-and-the-controller).
- The NVIDIA driver and device plugin on every node the pool creates. A new
  node is accepted only when it is Ready and schedulable, its agent has
  registered, and it has at least as many allocatable GPUs as the node it
  replaces had in capacity or allocatable, or as its agent reported.
- In policies and node selectors, name the pool by its
  `kubernetes.azure.com/agentpool` label, which is also the `poolLabel` for
  `spec.automatic`.

## Setup

1. Create a user-assigned managed identity and federate it with the
   controller's ServiceAccount (`<installation>-controller` in the
   installation namespace) through
   [Azure Workload Identity](https://learn.microsoft.com/azure/aks/workload-identity-overview).
   The cluster needs the OIDC issuer and workload identity enabled. Without
   them the controller still runs, but refuses every replacement. The
   incident gives the reason `native-repair policy unavailable`, the pool's
   row says the pool configuration could not be read, and the controller log
   names the missing workload identity. The node that runs the controller holds its cloud role: the kubelet of that node can get a token for the controller's ServiceAccount. Run the controller in a node pool for system workloads; see [Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run).

    Create the cluster with `--enable-oidc-issuer --enable-workload-identity`
    on `az aks create`. Then create the identity, read the cluster's issuer
    and the identity's IDs, and federate the identity with the controller's
    ServiceAccount:

    ```sh
    az identity create -g <cluster-resource-group> -n <identity>
    az aks show -g <cluster-resource-group> -n <cluster> --query oidcIssuerProfile.issuerUrl -o tsv
    az identity show -g <cluster-resource-group> -n <identity> --query clientId -o tsv
    az identity show -g <cluster-resource-group> -n <identity> --query principalId -o tsv
    az identity federated-credential create -g <cluster-resource-group> --identity-name <identity> -n <installation>-controller \
      --issuer <issuer> --subject "system:serviceaccount:<namespace>:<installation>-controller" --audiences api://AzureADTokenExchange
    ```
2. Create a custom role with exactly these actions and assign it to the
   identity, scoped to the AKS cluster resource:

    ```json
    {
      "Name": "KubeNeuron AKS node replacement",
      "IsCustom": true,
      "Actions": [
        "Microsoft.ContainerService/managedClusters/read",
        "Microsoft.ContainerService/managedClusters/agentPools/read",
        "Microsoft.ContainerService/managedClusters/agentPools/write",
        "Microsoft.ContainerService/managedClusters/agentPools/deleteMachines/action",
        "Microsoft.ContainerService/managedClusters/agentPools/machines/read"
      ],
      "AssignableScopes": ["/subscriptions/<subscription-id>/resourceGroups/<cluster-resource-group>"]
    }
    ```

    `agentPools/write` changes a pool's size and tags. Nothing is granted on
    the scale sets or virtual machines themselves.

    Create the role from that file, read the cluster's resource ID, and
    assign the role to the identity's principal at that scope:

    ```sh
    az role definition create --role-definition @<role-file>
    az aks show -g <cluster-resource-group> -n <cluster> --query id -o tsv
    az role assignment create --assignee-object-id <principal-id> --assignee-principal-type ServicePrincipal \
      --role "KubeNeuron AKS node replacement" --scope <cluster-resource-id>
    ```

    A new role may not be assignable at once; if the assignment fails, retry
    it. No role on the node resource group or the
    subscription is needed.

3. Configure the KubeNeuron resource:

    ```yaml
    spec:
      cloud:
        provider: azure
        azure:
          subscriptionID: 11111111-2222-3333-4444-555555555555
          resourceGroup: ml            # the cluster resource's group, not MC_...
          clusterName: training
          clientID: 66666666-7777-8888-9999-000000000000   # the managed identity
          # tenantID: only when the identity is in another tenant
    ```

    Or set it with a patch, and wait until the resource is Ready:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"cloud":{"provider":"azure","azure":{"subscriptionID":"<subscription-id>","resourceGroup":"<cluster-resource-group>","clusterName":"<cluster>","clientID":"<client-id>"}}}}'
    kubectl wait kubeneuron/<installation> --for=condition=Ready --timeout=10m
    ```

    The operator puts the client ID on the controller ServiceAccount
    (`azure.workload.identity/client-id`) and labels the controller pod for
    the workload identity webhook. No secret is read: the controller
    authenticates only with the projected workload identity token.

4. The operator grants the controller `list` on events in the `default`
   namespace, where Kubernetes records node events, and only for the Azure
   provider. The controller reads the source, reason and time of the node's
   events, never their message. The operator makes this grant with its own
   Role and RoleBinding `kubeneuron-operator-node-events` in `default`,
   which come with the install manifest and the Helm chart. Without these it
   grants nothing there, recovery holds on every node, and the
   installation's `CloudRecoveryAvailable` condition is False with reason
   `NamespaceNotPermitted`; its message says how to get them back.

## Before the first replacement

The installation starts with `spec.safety.executionMode: DryRun`: nothing
executes. The cloud policy pack's policies are in `Approval` mode. Those for
`ecc-dbe`, `nvlink`, `fell-off-bus`, `gpu-lost` and `accelerator-fault` run
the `<installation>-cloud-replace` playbook, whose drain and replace steps
each wait for a person. Replacement needs no node-level actions.

1. Check `kubeneuronctl pools`. With the default `AddFirst` strategy, the
   pool's REPLACEMENT and ADD-FIRST both show `available`; with `RemoveFirst`,
   ADD-FIRST shows `not required`. Otherwise the cell gives the reason and
   what to do.
2. Enable execution for this installation and restrict destructive actions
   to nodes in this pool. `executionMode` applies to the whole
   installation; the node selector names the pool by its
   `kubernetes.azure.com/agentpool` label:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"safety":{"executionMode":"Enabled","destructiveExecution":{"nodeSelector":{"kubernetes.azure.com/agentpool":"<pool>"},"acknowledgement":"I understand these nodes may be reset, rebooted, or destroyed"}}}}'
    ```

3. When an incident waits for approval, list incidents with
   `kubeneuronctl incidents` and open one with `kubeneuronctl incidents show
   <incident-id>`. Read the step that waits and its impact, then run the
   approve or reject command that `incidents show` prints. For the next step,
   run `incidents show` again.

To turn execution off again:

```sh
kubectl patch kubeneuron <installation> --type=merge \
  -p '{"spec":{"safety":{"executionMode":"DryRun","destructiveExecution":null}}}'
```

See [Burn in](install.md#7-burn-in) for what `Enabled` requires, and
[Recovery modes](playbook-authoring.md#recovery-modes) for running a policy
in `Automatic` mode.

## When a pool needs an operator

KubeNeuron stops and reports "needs an operator" rather than guess. For an
add-first operation, the incident (`kubeneuronctl incidents show <id>`) names
the successor node, its pool, the KubeNeuron operation and that it was handed
to an operator; the provider's message is in the controller log, in the
`replacement handed to operator` line with the incident ID. The pool
carries the `kubeneuron-successor` tag `<token>:<count>`, with the pool's count before it
was grown. The token is `kn-` and the first 16 hex digits of the SHA-256 of
the operation, so the tag names no node:
`printf %s <operation> | sha256sum | cut -c1-16`. Bring the pool to the size you want as below, deleting the
successor or the old machine as needed
(`az aks machine list` shows which machines the pool runs), then remove the
tag and record what you found with `kubeneuronctl resolve <id>
--cloud-operation-settled --reason "<what you found>"`.

For a remove-first replacement, the
`kubeneuron-replacing` tag on the pool has the form `<machine>:<count>`: the
machine being replaced and the pool's node count before it was grown. While
the tag is there, KubeNeuron starts no other replacement in that pool. Remove
it only after the pool is in the state you want; a tag removed earlier lets
the next replacement grow the pool again. If the step stopped because AKS did
not list the new machine in time, the pool is one node larger than before and
the old machine is still there: list the pool's machines with
`az aks machine list`, set the pool to the size you want, then remove the tag.
When the replacement was left for an operator, removing the tag is not enough:
KubeNeuron holds a new remove-first replacement in the pool, before its node is
cordoned, until you record the outcome with `kubeneuronctl resolve <id>
--cloud-operation-settled --reason "<what you found>"`, and `kubeneuronctl
status` lists the pool until then.

While either tag is there and no open replacement owns it, `kubeneuronctl pools`
shows the pool as unavailable and names the operation and incident that left it,
or says that no matching replacement is on record for this pool. A replacement of another node in
that pool waits before the step it has reached, normally the cordon, sends one
notification and continues once the tag is removed. When the pool also has a replacement left for
an operator whose outcome is not recorded, a remove-first replacement continues
only once that outcome is recorded too; when the tag is removed first, it sends
a second notification, which names the incident whose outcome is to be recorded.
While KubeNeuron cannot read from its workflow store whether a remove-first
replacement in the pool is left for an operator, or, when one is, whether this
replacement has already started to take its node out of service, it does not
start the cordon, drain, GPU workload eviction or `ReplaceNode` step of a
remove-first replacement, also after the node was cordoned; when the hold is
recorded it reads `recovery unavailable: whether the node can be replaced by
removing it first could not be read:` and the reason. The failed read sends no
notification; the notification and the refusal described here come only after
a successful read, if the pool still waits for an operator. When the pool
comes to wait for an operator only after this replacement has cordoned or
drained its node, the replace step is refused instead, once those reads
succeed: the incident goes to `NEEDS_HUMAN` and the node stays cordoned.

`kubeneuronctl pools` shows each pool as of its last check (`checked_at` in
JSON). While it shows such a tag, the leader checks the pool again a minute
after its last check, or ten minutes after a check that could not read the
pool. It checks a pool at its next pass after a replacement there ends, and
when a replacement there finds a tag the table does not show or no longer
finds one it shows. A pass starts every ten seconds and checks at most four
pools; a pool beyond those four waits for a later pass. If a check could not
read the pool's tags, REPLACEMENT shows `tags: unknown` and why, until the
next check. In JSON the row then has `tags_read: false`, and
`tags_unread_reason` is `read-failed` when the check could not read the tags
from Azure, or `node-machine-unknown` when it could not find the cloud machine
of the pool's node, through which it reads them. If the mark stays after the
next check, the controller's log has the error:
`kubectl -n <ns> logs deploy/<name>-controller`

KubeNeuron removes a `kubeneuron-successor` tag it left in one case only:
the replacement was handed over; its record names this pool and the
tag's token and holds the names and resource IDs of the pool's machines
and the pool's node count from before the growth; the incident recorded
its intent to delete the old machine; and a new read shows a fixed-size
pool, `Succeeded`, at that node count, with exactly the saved machines
and the successor in place of the old machine, with that same
`kubeneuron-successor` tag and no `kubeneuron-replacing` tag. It
changes neither the pool's size nor its machines and leaves the
incident's state as it is. The incident's audit trail gets a
`successor-tag-removed` entry. When KubeNeuron saw the tag on the pool
and that last read shows the pool in the same state with neither tag,
it writes nothing to the pool and the entry is `successor-tag-absent`;
when the tag was already gone at the read before, there is no entry. A
tag with the same value on another pool is not removed and gets no
entry; KubeNeuron starts no replacement in that pool while it carries
the tag.

While remediation is paused, KubeNeuron still removes its own
`kubeneuron-replacing` tag from an AKS pool when a replacement that had
already removed its machine is confirmed finished. It does not change the
pool's size or its machines. The incident's audit trail records the removal.

Read the pool first:

```sh
az aks nodepool show -g <cluster-resource-group> --cluster-name <cluster> -n <pool> \
  --query "{state: provisioningState, count: count, autoscaler: enableAutoScaling, tags: tags}"
```

- **The pool failed while grown** (`state Failed`): the scale-up or the
  delete of the old machine did not finish. The count is the grown one and
  the tag is set; `az aks machine list` shows whether the old machine is
  still there. Fix the cause the pool's error names (quota, capacity), then
  bring the pool back to `Succeeded` at the size you want, either the grown
  size or the `<count>` from the tag:
  `az aks nodepool scale -g <cluster-resource-group> --cluster-name <cluster> -n <pool> --node-count <count>`.
  Scaling down lets AKS choose which node goes.
- **The pool did not return to its size** after the machine was deleted: the
  old machine is gone but the count is not `<count>`. Check which nodes the
  pool now runs (`kubectl get nodes -l kubernetes.azure.com/agentpool=<pool>`) and scale it to the
  size you want, as above.
- **The pool became autoscaled** while it carried the tag: the cluster
  autoscaler now owns the size. Check whether the machine in the tag still
  exists (`az aks machine list -g <cluster-resource-group> --cluster-name <cluster> --nodepool-name <pool> -o table`)
  and leave the size to the autoscaler.

Then remove the tag. `--tags` replaces all of the pool's tags, so repeat any
others the pool has, or pass `""` when it has none:

```sh
az aks nodepool update -g <cluster-resource-group> --cluster-name <cluster> -n <pool> --tags team=ml
```

Run the KubeNeuron step again afterwards if the node still needs replacing.

## Limits of the checks

Before any change, KubeNeuron reads the controller's effective permissions on
the node's pool and requires every action above but
`Microsoft.ContainerService/managedClusters/read`, honouring wildcards and
`notActions`. Without that read the replacement fails earlier, when it reads
the cluster. That API does not show deny assignments, so a deny assignment
can still refuse a call after the pool has been grown.

`kubeneuronctl pools` runs the same check. When it fails, the incident and
the pool row name the missing actions, or the error code Azure answered with,
and what to do; the Azure error itself goes to the controller log only, as
its request URL names the subscription and resource group. When Azure refuses
the permissions read itself (HTTP 401 or 403), grant `Microsoft.Authorization/permissions/read`
to the identity KubeNeuron uses, or check that it is the identity you expect.

## What needs a live AKS cluster

The live runs (see the top of this page) completed add-first and remove-first
replacement on a fixed-size single-zone node pool. They did not examine the
points below one by one, so they stay open:

- whether AKS lists the new machine of a grown pool by the time the pool is
  `Succeeded` (add-first waits for both, and needs an operator if the pool
  settles without it; remove-first reads the pool again until the step's time
  limit, then needs an operator);
- whether deleting a machine lowers the pool's node count (the AKS documentation
  does not say; KubeNeuron fails as "needs an operator" if it does not);
- that a machine AKS lists after the pool grows is a node ready for work
  (the stable Machines API reports no state for a machine);
- the `aks-auto-repair` event source and reasons, and that auto-repair leaves
  Ready nodes alone;
- the ARM error codes AKS returns for quota and capacity failures on a scale;
- that the permissions read and the poll of the AKS operation status work
  with the custom role alone;
- the AKS VMSS providerID format and the agent pool name derived from the
  scale set name.
