# Replacing GPU nodes on GKE

**Experimental; start in DryRun.** Three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): GKE Standard add-first replacement completed on a live cluster (fixed-size single-zone node pool, CPU nodes; in the last two runs under an Automatic policy, without manual approvals; synthetic accelerator capacity; verification depth: node readiness and advertised capacity; no GPU was present and device health on the new node was not checked).
Three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): GKE Standard remove-first replacement on a fixed-size pool completed on a live cluster, with the pool's size restored (in the last two runs under an Automatic policy, without manual approvals; CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity; no GPU was present and device health was not checked).
On accelerator hardware, remove-first was run once, on 27 November 2026, on images built from the same commit: on a node with one Tesla T4 (n1-standard-4, Container-Optimized OS, NVIDIA driver and device plugin installed by GKE) it completed under an Automatic policy, without manual approvals. The test reported the fault as one XID 79 kernel-log line while the GPU was present. The agent saw no GPU on Container-Optimized OS, so the new node was verified by readiness and advertised capacity, and device health was not checked. Add-first was run once on accelerator hardware, in November 2026 on v1.0.0-rc.2, and did not complete: the resize was refused for GPU quota (see [Live cloud evidence](reference-capabilities.md#live-cloud-evidence)).
Remove-first on an autoscaled pool was run once on a GKE cluster with one NVIDIA T4 node, on a pre-release build and with a synthetic GPU fault signal; see [Remove-first on an autoscaled pool](#remove-first-on-an-autoscaled-pool).
Multi-zone pools and Autopilot (observation-only) have been tested only
against a simulated GKE and Compute Engine API. Apart from these remove-first runs on a Tesla T4, nothing here is validated on accelerator hardware. Start in KubeNeuron's `DryRun` mode and move a narrow node
selector to live recovery only after you have watched it decide on your own
cluster; see [Before the first replacement](#before-the-first-replacement).

!!! warning "Replacement deletes a billed instance"
    A `ReplaceNode` step deletes the virtual machine behind the node from its
    GKE node pool. The deletion cannot be undone, and a replacement may not
    appear: the zone can run out of capacity or your project out of quota.
    With add-first, KubeNeuron first grows the pool by one node, which Google
    Cloud bills while it exists. If the operation is abandoned part-way, that
    extra node can remain until a person removes it. You, the operator, are
    responsible for the instances this step deletes and for the capacity it
    leaves.

!!! note "A Compute Engine call GKE does not document for nodes"
    KubeNeuron deletes a node's VM with the Compute Engine
    `instanceGroupManagers.deleteInstances` call on the node pool's managed
    instance group. The call is documented by Compute Engine, but GKE does not
    document using it on the instance group of a node pool. The call also
    lowers the pool's size by the deleted node. Every other change to a pool's
    size, such as adding a node or setting the size back, goes through the GKE
    API.

Before KubeNeuron sends a delete in a node replacement, add-first or remove-first, it checks the instance saved in the replacement's plan against the node pool's managed instance group: the instance's project and zone must be the group's, and where the plan holds the names of the group's original members, the name of the original machine must be among them. Where Compute Engine gives an instance URL for a member of the group, KubeNeuron reads the group once more for the group's own URL and compares each member URL with it: the project must be written the same way in both, as an ID or as a number, and the zone and the name must agree. When they do not agree, or the two cannot be compared, KubeNeuron does not use that member list. The extra read uses `compute.instanceGroupManagers.get`, a permission this page already lists; it was not run under that role on GKE. When a check fails for a replacement that is at its delete step, KubeNeuron does not send a delete on that mismatch and the replacement's cloud operation goes to `needs-operator`; an incident that is still active goes to `NEEDS_HUMAN`. The hand-over asks you to check the machines and the size of the node pool and gives the `kubeneuronctl resolve` command with `--cloud-operation-settled`. An earlier request of the same replacement may already have reached Google Cloud. A check that fails at another point can be reported differently: a read before the step starts can hold the step, and a cancelled replacement gets the hand-over for a removal that is not confirmed. The checks and the delete are separate requests, and the checks do not tell apart a machine that was created again under the same project, zone and name. Checked in unit tests with a simulated GKE; not run on GKE, and which form of URL Compute Engine returns there was not checked.

When a replacement fails for lack of capacity, check the incident for the provider's reported cause and a suggested action. When Compute Engine names the quota it refused, such as `PREEMPTIBLE_NVIDIA_T4_GPUS`, while it creates an add-first successor, the incident names that quota and its region. A refused GKE resize request, a failed GKE resize operation and a failed remove-first resize name no quota. If the error code leaves capacity and quota ambiguous, check the account quota for the machine type, then the provider's status for the zone.

## What KubeNeuron does on GKE

GKE documents no restart of a single node, so on GKE:

- `RecycleNode` is never available. A ladder goes straight to replacement.
- **Autopilot** clusters are observe-only: GKE manages their nodes, and
  KubeNeuron detects and reports but never replaces a node. It does not
  cordon, drain or evict GPU workloads from a node it matched to its instance
  when the incident opened. A ladder without a replacement step still runs its
  steps on the node, such as a GPU reset, and its cordon and drain on a node
  that was not matched.
- With the default `replacement.strategy: AddFirst`, on a **fixed-size node
  pool in one zone**, the new node comes up before the old one is cordoned;
  see [Add-first on GKE](#add-first-on-gke). On a pool under the cluster
  autoscaler, or one that spans several zones, add-first is unavailable and
  the incident is held, with the reason, before the step it has reached, normally the cordon: GKE sets
  a size in every zone of a pool at once.
  Multi-zone GKE Standard pools require `RemoveFirst`. Set it in the remediation
  policy that applies to these nodes. With an AddFirst policy, the pools API and the ADD-FIRST
  column of `kubeneuronctl pools` show the restriction before an incident.
  On GKE, `AnyPoolZone` behaves like `SameZone`: add-first works on a fixed-size
  single-zone pool, and a multi-zone pool requires remove-first.
- Under `RemoveFirst`, on a pool under the **cluster autoscaler**, the
  playbook has already cordoned and drained the node, since GKE does
  neither; KubeNeuron deletes the node's instance from the pool's instance
  group and the autoscaler decides whether a new one comes; see
  [Remove-first on an autoscaled pool](#remove-first-on-an-autoscaled-pool).
- Under `RemoveFirst`, on a **fixed-size pool**, KubeNeuron deletes the
  instance and then sets the pool back to its size through a recorded plan;
  see [Remove-first on a fixed-size pool](#remove-first-on-a-fixed-size-pool).
  A fixed-size pool across several zones is replaced this way only while
  every zone has the same size; otherwise recovery is unavailable, with the reason, before the step the
  incident has reached, normally the cordon. It is also unavailable, with the reason,
  while the pool has fewer nodes per zone than GKE has on record for it, or
  while GKE has no node count on record for it; see
  [The node count GKE has on record](#the-node-count-gke-has-on-record).
- KubeNeuron never lowers a pool's size through GKE: GKE would choose which
  node goes. Only a named instance is ever deleted.
- No replacement starts while the pool has a GKE operation running (an
  upgrade, a resize, an auto-repair), or while the pool's instance group is
  acting on the node's instance, for example deleting or recreating it. The
  replacement waits, and the incident's audit trail gives the reason
  (`provider-recovery-unavailable`), for example
  `cloud repair is active, changed the target, or cannot be excluded: node pool <pool>: its instance group is acting on instance <instance> (DELETING)`.
  Once neither is the case, the audit trail records
  `provider-recovery-available` and the replacement goes on.
- A node is recognized only if its VM carries the GKE labels of the
  configured cluster and is a member of the managed instance group that GKE
  lists for that node pool. Anything else is refused.

### Add-first on GKE

Add-first runs one more node in the pool until the old one is deleted. The
project's quota in the pool's zone must cover it.

The phases are those of [Add-first replacement](playbook-authoring.md#add-first-replacement):

1. **Plan.** KubeNeuron reads the pool's instance group: its size, members,
   and the resize operations GKE already lists for the pool. Nothing changes
   in Google Cloud.
2. **Request.** If the pool is still as planned and has no operation
   running, KubeNeuron sets its size to one more through GKE and records the
   GKE operation's name in the incident. If the answer is lost, the retry
   finds the resize the plan had not seen and does not send another. That
   resize is taken for KubeNeuron's only if it started after the request
   went out (allowing a minute for the clocks) and grew the pool by exactly
   one; a resize someone else made in the meantime ends the step as
   add-first unavailable. Two such resizes cannot be told apart and need an
   operator.
3. **Created.** Once the instance group lists exactly one member that was
   not there at the plan, and it is running, that member is the successor.
   A member that fails to come up for lack of capacity or quota ends the step
   as "replacement capacity unavailable". More than one new member needs an
   operator.
4. **Replace.** After the successor's node is ready and the old node is
   drained, KubeNeuron deletes only the old instance, which brings the pool
   back to its size. Right before this delete KubeNeuron reads the instance
   group again. While the group still lists the old machine, KubeNeuron sends
   the delete only when the group lists every machine it had at the plan and
   none of them is being deleted or abandoned; when it lists the new machine as
   running, and the group does nothing to it other than create or verify it;
   and when the group's size is above the planned size. A pool that someone
   made larger in the meantime does not stop the delete. When one of these does
   not hold, KubeNeuron sends no delete, for the old machine or the new one,
   and does not change the size: the replacement ends with the outcome
   `needs-operator`, and KubeNeuron does not try it again. The same holds when
   the instance group of the plan is no longer in the node pool. The incident
   and, where a channel is set up, its notification say that the node pool was
   not as KubeNeuron planned this replacement right before the delete of the
   old machine and that KubeNeuron sent no delete, and they print the command
   that records the outcome. They do not say which machine or size did not fit;
   the controller log does. The failed step's result is
   `step failed: the node pool was not as planned right before the delete of the old machine, and no delete was sent`.
   KubeNeuron then leaves the incident to a person: no later step of the
   playbook runs and no other playbook starts. When KubeNeuron cannot save this
   outcome, the replacement stays open, no other playbook starts, and
   KubeNeuron reads the group again on later passes. It can then send the
   delete, when the pool is as planned. If the replacement is still not
   confirmed an hour after KubeNeuron first recorded the delete, it hands the
   replacement to an operator. A machine that stays in the pool can be billed.
   One case differs: when an earlier pass had already recorded a delete of this
   machine, KubeNeuron can keep reading the group instead of ending the
   replacement. It can then send the delete on a later pass, when the pool is
   as planned. If the replacement is still not confirmed an hour after that
   delete was first recorded, KubeNeuron hands it to an operator. That
   hand-over says that KubeNeuron asked the cloud to delete the old machine
   only when KubeNeuron has on record that the cloud accepted a delete request.
   Otherwise it says that KubeNeuron was about to ask, and that it has no
   confirmation that the cloud accepted a delete request. KubeNeuron has no
   such record for a delete request that the cloud accepted before the upgrade.
   When an earlier pass had already recorded a delete of this machine, the
   incident does not say that the pool had changed. When the read of the group
   before the delete fails, KubeNeuron sends no delete on that pass. After the
   group KubeNeuron reads the operations that GKE lists. An operation that is
   done, or that belongs to another cluster or another node pool, does not
   stop the delete. An unfinished operation that can change this node pool
   does: a resize, a repair or an upgrade of the node pool, for example, or an
   operation on the whole cluster. So does a list that KubeNeuron cannot read,
   and an unfinished operation in it that KubeNeuron cannot interpret.
   KubeNeuron then sends no delete on that pass, for the old machine or the
   new one. Unless an earlier pass had already recorded a delete of this
   machine, the replacement then ends with the outcome `needs-operator`: the
   incident and, where a channel is set up, its notification say that
   KubeNeuron could not confirm that the node pool was ready for the delete of
   the old machine and that it sent no delete, and the failed step's result is
   `step failed: the node pool could not be confirmed ready for the delete of
   the old machine, and no delete was sent`. They do not say that the pool had
   changed; the controller log says why. The read
   and the delete are separate requests: a change between them can still leave
   the pool a node short. This check was run in unit tests with a simulated
   Google Cloud, not on a cluster or on Google Cloud. When the instance group
   no longer lists the old instance, KubeNeuron reads the instance from Compute
   Engine before it ends the replacement. It ends the replacement as replaced
   without this read only right after Compute Engine accepted KubeNeuron's own
   delete of the instance. An instance that was abandoned by its group is no
   longer listed and can still run and be billed. Only the answer that Compute
   Engine finds no such instance counts as deleted: the replacement then ends
   as replaced. When Compute Engine shows the instance as running, as being
   created, as stopped (`TERMINATED` in Compute Engine means stopped, and its
   disks can still be billed) or in a state KubeNeuron does not know, the
   replacement is left to an operator with the outcome `needs-operator`. While
   Compute Engine shows the instance as being stopped or deleted, and while
   KubeNeuron cannot read it, KubeNeuron reads again, and after an hour it
   leaves the replacement to an operator in the same way. The hand-over says
   what KubeNeuron found and that the new node was kept. While the incident
   waits for this replacement, the incident goes to an operator, and
   `kubeneuronctl incidents show`, the panel and, where a channel is set up,
   the notification carry the hand-over. When the incident has already ended or
   has gone on to another attempt, the incident does not change: the record of
   the replacement gets the outcome, and the text is sent as a notification of
   its own. When a replacement is cancelled after the new node was added, the
   hand-over says that the old machine was deleted only after KubeNeuron has
   read the instance from Compute Engine once and Compute Engine found no such
   instance. When that read shows the instance, or fails, the hand-over says
   that instead, at once and without the hour of reads. KubeNeuron does not
   delete the old instance on this path. Find it in Compute Engine, delete it
   if nothing needs it, and then run the command the hand-over prints. The read
   is by the instance's name: a different instance with the same name in the
   same zone counts as the old one, and the replacement is left to an operator.

When the replacement is abandoned, KubeNeuron deletes only the successor (if
nothing but DaemonSet and static (mirror) pods runs on it), by name, whether
it runs or is still being created: a zone out of GPUs keeps retrying the new
member until it is deleted. When the pool holds members it cannot account for,
it changes nothing: that needs an operator. With no new member listed yet
while the resize is still running, it changes nothing either. When it has the
ID of that resize on record and GKE shows it as a running resize of this pool
with a start time, it reads again on a later pass; when the read of that
resize fails, it reads again as well. When GKE shows it as running without a
start time, that needs an operator. When it has no ID on record and only now
finds a running resize that did not begin more than a minute before its
recorded request, it cannot tell whose resize that is, and that needs an
operator. A delete whose result is unknown also needs an operator,
and the successor is kept.

Before the delete of the successor KubeNeuron reads the pool in full on each
pass: the instance group's members, its size and the operations GKE lists. It
sends the delete only when the group lists every machine it had at the plan,
none of them being deleted or abandoned, and the successor as the one machine
more, at the planned size plus one. GKE must also list no other unfinished
operation that can change this node pool, such as a resize, a repair or an
upgrade. There is one exception: KubeNeuron's own resize can still be running
while KubeNeuron deletes a successor that is still being created and has never
run, and only when GKE returned the ID of that resize in its answer to
KubeNeuron's request and KubeNeuron has not already recorded that machine as
created or as leaving. When the successor has a Node, KubeNeuron
first cordons it and reads its pods; when a pod other than a DaemonSet pod, a
static (mirror) pod or a finished pod is on it, KubeNeuron sends no delete, tries to
release its own cordon and hands the replacement to an operator. A successor
that is still being created is deleted without this look. When a read shows the
pool otherwise than planned, for example a planned machine missing or leaving,
another size, or a new machine other than the recorded one, KubeNeuron deletes
nothing and hands the replacement to an operator at once. It does the same
when, before the delete of the successor, GKE lists an unfinished operation
that KubeNeuron cannot place in another cluster or node pool and that has no
name, type, target or start time, a start time more than a minute ahead of
KubeNeuron's clock, or a status that KubeNeuron does not know, and when the
resize it has on record is not a resize of this node pool. When a read of the
pool, of the successor's Node or of its pods fails, or when the pool is as the
delete requires and GKE lists another operation that is running, pending or
aborting and can change this node pool, KubeNeuron deletes nothing on that
pass and reads again on the next ones. When the group is already deleting or
abandoning the
successor, KubeNeuron sends no delete and reads again. These repeats have a
limit of one hour: the hour starts at the first such pass that KubeNeuron
saved (a read that failed, such an operation found, or the successor found
leaving), a pass that succeeds in between does not start it again, and the
first such pass an hour or more after it hands the replacement to an operator;
a pass that succeeds after the hour can still finish the clean-up. A read of
the original Node or of the successor's Node that fails before KubeNeuron sets
its cordon, or before it releases it, counts towards the hour like the other
reads. A change of the cordon that the API server refuses or does not answer
is tried again and does not count towards the hour. When the read before the
release of the cordon fails an hour or more after the first saved failure, and
before a hand-over is saved, KubeNeuron hands the replacement over without
that release, and the hand-over also says that KubeNeuron could not read the
replacement Node to release its hold, that the Node can still be cordoned, and
that you should check which holds remain before you uncordon it. When the
cloud provider's answer calls for an operator at once, KubeNeuron saves the
hand-over first. If KubeNeuron took a hold on the successor's Node on that
pass and the first save succeeds, it then tries to release that hold. A
failure there does not change the saved hand-over; KubeNeuron logs the first
such failure. If the workflow store refuses that save, the same controller
tries the release before each new try of the save until the release succeeds.
When the release before the save that succeeds fails, the hand-over saved then
also says that KubeNeuron could not confirm that it released its hold on the
replacement node, that the node can still be cordoned, and that you should
check which holds remain before you uncordon it. When the
successor has left its group, KubeNeuron reads the machine in Compute Engine:
when it is not found, the clean-up is done; when it is stopping, or the read
fails, KubeNeuron reads again within the same hour; in any other state the
replacement is handed to an operator at once. That hand-over, and the one after
the hour for a successor that is still leaving its group, or that has left it
and is stopping or could not be read, says that the new machine is leaving the
pool or has left it, that KubeNeuron could not confirm that it is deleted, and
that it may still be running and billed. Find it in Compute Engine, delete it
if nothing needs it, and then run the command the hand-over prints. When
KubeNeuron recorded a request for a new machine and has no saved name of one,
there is no name to look for. With no resize ID on record either, it looks at
the resizes of the pool that GKE lists and that were not there at the plan.
When there is exactly one and it began more than a minute before the recorded
request (the minute allows for the clocks), KubeNeuron takes that resize as
not its own, and the clean-up ends as done; more than one needs an operator.
When the pool is back at its planned size with exactly the planned machines,
there are cases in which KubeNeuron cannot tell whether a machine was created
and then abandoned by the group: the resize it has on record is done or is no
longer listed by GKE, also while another resize runs; or it has no resize ID
on record and finds no new resize, or the one it finds has no start time.
KubeNeuron then sends no delete and hands the clean-up to an operator. That
hand-over says that KubeNeuron planned to add a replacement machine but could
not identify one, that the pool is back at its planned size, and that a
machine outside the pool can still be running and billed. Look in Compute
Engine for a machine that was created for this pool and is not in it, delete
it if nothing needs it, and then run the command the hand-over prints. The
same hand-over can come when no machine is running outside the pool: for
example after a lack of capacity, after a request whose answer did not arrive,
or when the controller stopped before it sent the request or right after it
deleted a new machine that had never run. The reads and the delete are
separate requests: a change between them can
still leave the pool a node short. This clean-up was run in unit tests with a
simulated Google Cloud, not on a cluster or on Google Cloud.

KubeNeuron writes nothing into Google Cloud to mark its operation: no label,
description or metadata. A delete carries a request ID derived from the
operation, so a resent request is the same request.

If the pool changes between the plan and the request, for instance while the
step waits a long time for approval, KubeNeuron does not grow it: the step
ends as add-first unavailable, and the replacement is planned again on the
next attempt.

### Remove-first on an autoscaled pool

On a pool under the cluster autoscaler, KubeNeuron checks the node and the
pool once more after the drain, records the node's instance on the incident,
and then deletes the instance by name. The pool's size is left to the
autoscaler. A report from the deleted machine afterwards can be recorded in the
incident's audit trail as `replaced-node-signal`, as on the other pools; see
[Verification after a replacement](playbook-authoring.md#verification-after-a-replacement).
Remove-first on an autoscaled pool was run once on a GKE cluster with one
NVIDIA T4 node, on a pre-release build and with a synthetic GPU fault
signal.
KubeNeuron terminated the instance and did not resize the pool, and the pool
created a replacement. KubeNeuron checked the new node's readiness and
advertised accelerator capacity; device health was not checked.

If the machine and its Node are deleted while the replacement waits, for
example by the cluster autoscaler, KubeNeuron records and deletes nothing,
and the incident ends without a recovery; see
[When two incidents need to repair the same node](operations.md#when-two-incidents-need-to-repair-the-same-node).

If the controller stops before the delete is answered, the delete is not sent
again. If the first check that comes more than an hour after the replacement
was planned still cannot confirm the removal, the incident goes to
`NEEDS_HUMAN` and says that the removal of the machine could not be confirmed.
Check in the
cloud whether the machine is gone and what size the pool has, then run the
command the incident gives:

```sh
kubeneuronctl resolve <incident-id> --cloud-operation-settled --reason "<what you found>"
```

If the cluster autoscaler has already deleted the machine when KubeNeuron
checks it, KubeNeuron sends no delete and records nothing; a fault that
machine still reports afterwards counts as new, so a fault of the same class is treated as a recurrence, and the incident runs the
next playbook of its ladder, or goes to `NEEDS_HUMAN` when there is none. If
the autoscaler is still deleting the machine, the step waits.

### Remove-first on a fixed-size pool

Experimental. Three times. Twice on pre-release builds, and once on 25 November 2026, on images built from commit 3fe83723 — the code released as v1.0.0-rc.2 (the commit after it changes only the changelog, the documentation and the cert-manager example manifest): GKE Standard remove-first replacement on a fixed-size pool completed on a live cluster, with the pool's size restored (in the last two runs under an Automatic policy, without manual approvals; CPU nodes, synthetic accelerator capacity; verification depth: node readiness and advertised capacity; no GPU was present and device health was not checked). On a fixed-size
pool, deleting a node's instance leaves the pool one node short until its
size is set back, which takes a second call. KubeNeuron keeps a plan of the
replacement on the incident, so a controller that stops between the two
calls, or a call whose answer is lost, still ends with the size set back, or with the plan as needs-operator and the command to run:

1. **Planned.** KubeNeuron reads the pool: the node count of every zone, which
   must be the same in all of them, and the node count GKE has on record for
   the pool. When the pool has more nodes per zone than the record, the size
   the pool has now is planned. When it has fewer, or GKE has no count on
   record, nothing is planned and nothing is deleted (see
   [The node count GKE has on record](#the-node-count-gke-has-on-record)). The
   plan, with that count, is recorded on the incident before anything is
   changed. No plan starts while the pool has a GKE operation running, and only
   one plan is open per pool: a second incident on the same pool waits in its
   replace step until the first one has set the pool back.
2. **Deleting.** KubeNeuron checks the node and reads every zone of the pool
   once more. It sends the delete only when that read shows the pool as
   planned; otherwise it waits or hands the replacement to an operator (see
   [Before the delete is sent](#before-the-delete-is-sent)). It records that
   the delete is about to be sent, and deletes the instance by name. A resent
   delete carries the same request ID, so Compute Engine runs it once.
3. **Resizing.** Once the instance group no longer lists the instance and
   Compute Engine finds no instance of that name, KubeNeuron records that the
   resize is about to be sent, then sets the pool's node count back to the
   planned count through GKE (`setSize`), only while the node's zone is
   below it, every other zone is at it, and no other GKE operation runs on
   the pool. The count is absolute, so a resent resize is the same resize,
   and no zone is ever lowered. The name and location of the GKE operation
   are recorded on the incident. A recorded resize is never sent again: if
   its operation ended with an error, or finished with the pool still short,
   the plan ends as needs-operator.
   Setting the size back asks Google Cloud for a new instance; it does not guarantee one. If the zone has no capacity or quota for the machine type, the pool stays a node short until Google Cloud can create it. Add-first avoids deleting a node before its replacement exists.
4. **Done.** The plan ends when every zone is back at its count. If the
   recorded operation could not be read, or its name was never received,
   the plan ends on the zone sizes alone, and the audit trail says
   `confirmed by the pool's final state, not by the cloud operation`.

Each time the instance group no longer lists the old instance, KubeNeuron
reads the instance from Compute Engine, before the size is set back and
again before the plan ends. Only the answer that Compute Engine finds no
such instance counts as deleted. When Compute Engine shows the instance as
running, as being created, as stopped (`TERMINATED` in Compute Engine means
stopped, and its disks can still be billed) or in a state KubeNeuron does
not know, the plan ends as needs-operator. While Compute Engine shows the
instance as being stopped or deleted, and while KubeNeuron cannot read it,
KubeNeuron reads again, a running step on its own and afterwards at later
turns of the replacement; when the first read that comes more than an hour
after the plan was made still fails or still shows the instance as being
stopped or deleted, the plan ends as needs-operator in the same way. When this
happens before the resize, KubeNeuron does not set
the size back, and the pool can stay one node short until an operator acts;
the hand-over says so. While the incident waits for this plan, the incident
goes to an operator, and `kubeneuronctl incidents show`, the panel and,
where a channel is set up, the notification carry the hand-over. When the
incident has already ended, the incident does not change: the record of the
plan gets the outcome, the audit trail holds the text, and KubeNeuron sends the
text as a `remove_first_handover` notification of its own (see
[When two incidents need to repair the same node](operations.md#when-two-incidents-need-to-repair-the-same-node)).
KubeNeuron does
not delete the old instance on this path. Find it in Compute Engine, delete
it if nothing needs it, check the size of the pool, and then run the command
the hand-over prints. The read is by the instance's name: a different
instance with the same name in the same zone counts as the old one, and the
plan ends as needs-operator.

When the node's zonal group has up to 100 instances, the plan also records
them before the delete. If exactly one instance is new once the
resize is done, the resolution names it (`replacement_correlation:
resize-diff`); otherwise the new node is found as the only one that joined
the pool (`pool`). This uses the `listManagedInstances` read KubeNeuron
already makes, so no new permission is needed. It has been exercised with
simulated providers only.

The replace step ends once the resize is sent; the controller finishes the
plan on its own, also after a restart or a change of leader, from what the
plan recorded. A resize not yet sent when the controller stopped is a new
change: the controller sends it only if the policy would start the replace
step now. While remediation is paused, the policy is in DryRun, or the
published configuration is not loaded, nothing is sent. The incident's audit
trail, `kubeneuronctl status` and `kubeneuronctl pools` show the pool's node
count, read from GKE, and what the resize waits for, for example:

```text
pool gpu: 3 of 4 nodes — replacement of gke-training-gpu-a-0001 is waiting for remediation to be resumed (incident inc-1)
```

A hold that has no line of its own prints `waiting for KubeNeuron's checks to
allow the replacement`. When the pool's size could not be read, the line gives
no counts and ends with `the pool's size could not be read`. While a failed
reload of the configuration files is not confirmed yet and is what holds
the resize, the line says that the replacement is waiting for
`a successful configuration reload`, and the resize is still held. A
confirmed failure prints its own reason.

If the step is interrupted after the node is removed (for example by a
controller restart), the replace step is not started again and no approval
can be requested for it. Under a policy in Approval mode, KubeNeuron reads
the pool's size first. If the pool is short of its planned size, the incident
goes to an operator: set the size of the
pool back, then run `kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you verified>"`.
In the first hour after the replacement was planned, a pause, or the check of
the configuration that KubeNeuron makes before that hand-over, can hold the
hand-over. After that hour a pause does not hold it; a change of the published
configuration during the check can still delay the hand-over.
If the pool's size cannot be read in the first hour after the replacement was
planned, the replacement waits and KubeNeuron reads the size again on a later
pass. If it cannot be read after that hour, the incident goes to an operator,
even if remediation is paused.
`kubeneuronctl status` and `kubeneuronctl pools` show, for example:

```text
pool gpu: 3 of 4 nodes — replacement of gke-training-gpu-a-0001 needs the operator (incident inc-1)
```

If someone sets the size back in that time, KubeNeuron checks the zones and
any recorded resize operation, and the plan ends when the check finds it
finished. After an hour, the check at the replacement's next turn decides in
the same way: when it finds the plan finished, the plan ends; otherwise the
incident needs an operator. That turn can come later than the hour when checks
for other incidents and replacements come first. For a plan that stopped
before
the delete, KubeNeuron sent neither a resize nor a delete to the cloud, and the
plan is made again. If the pool changed in a way KubeNeuron cannot set back
safely (its zones now differ in size, it was put under the autoscaler, its
zones changed), or the plan has not finished at the first check that comes
more than an hour after it was made, also while nothing fails, the plan ends
as needs-operator. The audit trail explains what to check.
If the pool no longer exists, check the cluster. If the original machine cannot
be identified, check the machine and the size of the pool. Restore the planned
size if the pool is one node short, unless the pool is now autoscaled; then
only check its size. To set the size back, for example:

```sh
gcloud container clusters resize <cluster> --node-pool <pool> --num-nodes <count> --location <location> --project <project>
```

The incident gives the total for the pool; for a multi-zone pool divide it by the number of zones.

After checking the outcome, record what you found:

```sh
kubeneuronctl resolve <id> --cloud-operation-settled --reason "<what you found>"
```

Until you record the outcome, KubeNeuron holds a new remove-first replacement in that pool before its node is cordoned: the incident gets a `recovery-unavailable` entry and one notification that say `node pool <pool> waits for an operator after incident <id>` and name this command, and `kubeneuronctl status` lists the pool. A plain `kubeneuronctl resolve <id>` closes the incident and does not end the hold. After you record the outcome, the held incident continues by itself. While KubeNeuron cannot read from its workflow store whether a remove-first replacement in the pool is left for an operator, or, when one is, whether this replacement has already started to take its node out of service, it does not start the cordon, drain, GPU workload eviction or `ReplaceNode` step of a remove-first replacement, also after the node was cordoned; when the hold is recorded it reads `recovery unavailable: whether the node can be replaced by removing it first could not be read:` and the reason. The failed read sends no notification; the notification and the refusal described here come only after a successful read, if the pool still waits for an operator. On GKE the same holds while KubeNeuron cannot read from its workflow store whether the check of the size GKE has on record after an add-first replacement is still pending; this read comes after the one about the operator, so it does not delay that notification, and it can delay the refusal. When the pool comes to wait for an operator only after a replacement has cordoned or drained its node, the `ReplaceNode` step of that replacement fails, once those reads succeed, with an error that says the pool waits for an operator. With the shipped playbook, that incident stays open for an operator with its node cordoned, and nothing starts the refused repair again by itself: after you record the outcome, resolve the refused incident, and the next fault signal or `kubeneuronctl remediate <node> --class <class>` opens a new one. Set the pool back to its size before you record the outcome. On a GKE node pool of fixed size in one zone, a repair that starts while the pool is still one node short is refused when the pool then has fewer nodes than GKE has on record, or when GKE has no count on record. When the pool has at least the count on record and the other checks of the plan pass, the repair takes the size it reads then as the pool's size: it removes one instance and sets the pool back to that smaller size. The next section describes these checks. A pool in several zones with one zone short is not touched: the plan is refused with a message that begins `node pool <pool> has zones of different sizes`.

### The node count GKE has on record

GKE keeps a node count per zone for a node pool; this page calls it the count
on record. A delete of an instance through the pool's instance group, which is
how KubeNeuron removes a node, can leave that count as it was, and a resize of
the pool through GKE can raise it. So the pool and the count on record can
differ after a replacement. KubeNeuron never raises a pool to the count on
record by itself.

**Remove-first on a fixed-size pool.** Before the node is cordoned, KubeNeuron
compares the pool's nodes per zone with the count on record. When they are
equal, the replacement goes on as described above. When the pool has more, the
size the pool has now is planned and restored. When the pool has fewer, the
replacement is refused before anything is deleted: the reason says that the
pool has fewer nodes per zone than GKE has on record, so KubeNeuron cannot tell
its planned size, and prints two `gcloud container clusters resize` commands,
one that keeps the size the pool has now and one that goes back to the count on
record, which adds nodes that the cloud provider can bill. When GKE has no
count on record, the replacement is refused with one command that records the
size the pool has now. A refusal that KubeNeuron finds at its check before
a step is in the `recovery-unavailable` entry of the incident's audit trail, which
`kubeneuronctl incidents show` and the panel display with the commands, and in
the controller log; no notification is sent for it, and the incident waits.
That check is normally the one before the cordon; when the pool changed after
the cordon, it is the one before the drain, before the eviction of GPU workloads
or before the replacement step. Run the command you choose, and the next attempt
can go on. When the refusal comes only inside the replacement step, the step
fails with `the node's pool cannot replace the node by removing it first`. That is the result of the step,
and the escalation message and the hand-over at the end of the ladder carry the
same text. The step's detail in the incident's audit trail is `remove-first
replacement is not available for this node:` followed by KubeNeuron's reason
and, for a pool that is below its count on record or has none, the commands. No
reason names an instance or an instance group. `kubeneuronctl incidents show
<id> --details` shows the detail to a reader who may read audit details; see
[Details in the audit trail](reference-api.md#details-in-the-audit-trail). The
controller log has the reason too, and can name an instance or an instance
group there. KubeNeuron makes the same comparison again right before it deletes
the instance, with the other reads described under [Before the delete is
sent](#before-the-delete-is-sent). A pool in more than one zone that is below
its count on record cannot be replaced by either order. In one zone, add-first
still works on such a pool: it keeps the pool at the size it had and ends with
the notice described below, with both commands. A pool that was under the
cluster autoscaler and no longer is can have an old count on record, with the
same results.

**Add-first on a fixed-size pool in one zone.** After the operation has ended,
with the node replaced or with the new node withdrawn (also after a quota
refusal), KubeNeuron has GKE set the pool to the size it already has. That
changes the count on record and adds or removes no node; it is the resize call
KubeNeuron already used, under the same permission. The outcome of the
replacement does not depend on it. KubeNeuron sends nothing when the count on
record equals the pool's size or is below it, when the pool is under the
cluster autoscaler or on Autopilot, when the pool is gone, or when the
replacement was handed to an operator; after a hand-over the next remove-first
on the pool can be refused as above.

The write is recorded on the incident and in the audit trail
(`successor-size-intent`) before it is sent, and a controller restart goes on
from that record. Right before the write KubeNeuron reads the pool again and
lists its GKE operations. It sends nothing when the pool no longer needs the
write, when an operation runs on it or when it cannot be read; the audit trail
then has a `successor-size-not-sent` entry and that try does not count. What
this read shows is handled as the first read would be, the one-hour limit
included. KubeNeuron sends the write once. Only when GKE answers that it
refused the write does KubeNeuron send it again: at least a minute later, up to
three times in all, and not after the one-hour limit. When the call times out,
the connection is lost or GKE answers with a server error, the write may have
arrived: it is not sent again, and only a later read of GKE ends it
(`successor-size-set`). A pool that cannot be read or keeps changing is waited
for up to an hour. A pause of automation does not hold this write: it completes
an operation that already ran and adds or removes no machine. While it is open,
other replacements in the same pool wait, with
`node pool <pool> waits for the check of the size GKE has on record after the replacement of incident <id>`:
remove-first before the cordon, before the drain, before the eviction of GPU
workloads and again at the replacement step, add-first before it asks for a
node.

GKE takes no size precondition with this call. A change that someone else makes
to the pool after KubeNeuron's last read and before its write is overwritten,
unless it is a GKE operation that still runs when KubeNeuron lists the
operations for the last time; the same holds for the cluster autoscaler turned
on in that time. After the write KubeNeuron reads the pool once more. The size
counts as recorded only when GKE shows both the pool at the size KubeNeuron
sent and that size on record. When GKE then has a count on record that is not
above the pool's size, and the pool's size or that count is not the size
KubeNeuron sent, or when the pool is under the cluster autoscaler, a notice
says so and asks you to check the pool; when KubeNeuron's write is the one that
stays, nothing says so. When the pool then has another size than the one
KubeNeuron sent and GKE has a larger count on record or none, the notice says
that the size was not recorded. When the pool cannot be read back or is still
changing, or when the pool still has the size sent and GKE shows no size or
still shows the larger count on record a minute after the write, the notice
says that the pool's size could not be confirmed with GKE: the write may have
arrived. If the controller stops between recording the write and sending it,
the write counts as sent and is not sent again, and such a notice can say that
KubeNeuron sent GKE a size when nothing was sent.

When the size is not recorded, KubeNeuron sends one notice of the kind
`pool_size_not_recorded` and writes one audit entry
(`successor-size-not-recorded`). The notice says why and names no machine. When
the size was not recorded or could not be confirmed, the notice also says that
until GKE has the size on record KubeNeuron may refuse to replace a node of
this pool by removing it first, and, where one is known, prints the command
that records the size the pool has now. After a write that counts as sent and
that GKE did not refuse, the notice is another one in two cases: GKE has a
count on record that is not above the pool's size, and the pool's size or that
count is not the size KubeNeuron sent; or the pool is now under the cluster
autoscaler. That notice says instead that something else may have changed the
pool at about the same time and asks you to check that the pool has the size,
or the settings, you want; it prints no command. For a pool that is under the
cluster autoscaler when no such write was sent, and for a pool that no longer
exists after such a write, there is the audit entry and no notice. GKE's own
error text is only in the controller log. `kubeneuronctl incidents show` and
the panel have a `pool size` line:
`to be checked with GKE, and recorded there if needed` while KubeNeuron has sent
no write, `being recorded with GKE` once it has started one,
`recorded with GKE: <N> nodes per zone`, `not recorded with GKE: <why>`,
`could not be confirmed with GKE: <why>`, or
`not recorded: the pool is under the cluster autoscaler, which owns its size`.
See [Notification delivery](operations.md#notification-delivery) for how the
notice is sent.

Checked in unit tests with a simulated GKE. The write after a refused request
for a node is also checked in a kind cluster with a simulated GKE. This has not
run on GKE.

### Before the delete is sent

Right before a remove-first delete on a fixed-size pool, KubeNeuron reads the
whole pool again. It sends the delete only when that read shows all of this:
every zone of the pool is set to its planned size; that size is not below the
count GKE has on record; every zone's instance group lists as many machines as
planned and says it is stable; where the plan has the names of a zone's
machines, the listed machines are those; no other GKE operation runs on the
pool; and the replacement was planned no more than one hour ago. A machine
counts as listed when Compute Engine names it as a member of the group,
whatever state it is in.

The plan has the names of a zone's machines when the zone had up to 100
machines at the time KubeNeuron saved them. When a zone listed more or fewer
machines than its size at that time, or none, KubeNeuron cannot tell which
machines belong there and sends no delete; this holds for a larger zone too. In
a zone whose names the plan does not have, which is a zone with more than 100
machines that listed exactly its size, or a plan saved by an earlier version,
the number of listed machines decides: a machine that was exchanged for another
before the delete is then not noticed when the number is right.

What the read shows decides what follows:

- A zone is set to another size than planned (the zone of the machine at
  exactly one below is the case further down), a zone lists fewer machines than
  planned, the pool's zones changed or the pool is now under the cluster
  autoscaler, or the pool is below the count on record and no delete of this
  replacement was accepted yet: KubeNeuron sends no delete and hands the
  replacement to an operator at once. The hand-over says `Pool <pool> changed
  while the machine that KubeNeuron was replacing was still in it. KubeNeuron
  sends no further request to delete that machine and does not change the size
  of the pool.`, or, for a pool that is now autoscaled or whose zones changed,
  that it did not set the size back for that reason; it asks to check the
  original machine and the size of the pool (for a pool that is now autoscaled,
  only the size of the pool) and gives the settlement command. An earlier
  request of the same replacement to delete the machine may already have
  reached Google Cloud. The hand-over names the node pool, no machine and no
  instance group; the sizes that were read are in the controller log only,
  where the line can name an instance and an instance group.
- No zone lists fewer, but a zone is still changing, lists more machines than
  planned or lists another machine than a planned one, or another GKE operation
  runs on the pool: KubeNeuron sends no delete and reads the whole pool again
  at later turns of the replacement. The incident's audit trail gets a
  `remove-first-held`
  entry that says the pool is still changing or does not list exactly the
  planned machines, and `kubeneuronctl pools`, `kubeneuronctl status` and the
  panel show
  `replacement of <node> is waiting for the pool to stop changing and to list exactly the planned machines (incident <id>)`.
  No notification is sent for the wait.
- A list cannot be read: no delete is sent. If the hour has not passed,
  KubeNeuron reads again at a later turn of the replacement; if it has, what
  is said below about the hour applies.
- The zone of the machine is one below its plan while the machine is still
  listed: KubeNeuron sends no delete, neither a first one nor a repeated one.
  This can be the plan's own delete that the group does not show yet, or a
  change that someone else made, and KubeNeuron cannot tell which; the wait
  above can be shown, or shown again, in this state. When the machine is gone
  from the list, the replacement goes on.
- The machine to replace is already being deleted: KubeNeuron sends nothing and
  waits for that delete, without reading the lists of the other zones.

When the pool has not settled at the first check that comes more than one hour
after the replacement was planned, KubeNeuron sends no delete and hands the
replacement to an operator with
`Replacement of node <node> in pool <pool> started more than an hour ago, and KubeNeuron could not confirm that the machine was removed.`
The same sentence is used when a delete was sent and the machine is still there
after the hour, so it does not tell whether a delete was sent. The check is
made at the replacement's turn, and that turn can come later than the hour
when checks for other incidents and replacements come first. A delete that
KubeNeuron had recorded and not yet sent, for example because the controller
stopped, can be sent at the replacement's turn only if the pool still passes
the checks described above and no more than an hour has passed since the
replacement was planned. After the hour no delete is sent: when the pool has
not settled or the group still lists the machine, the replacement is handed
over with the sentence above, and a pool that has changed can be handed over
with its own reason. A check after the hour that finds the machine gone and
the plan in order can still let the replacement finish. A controller restart
does not extend the hour. The hour also ends a replacement whose delete
GKE accepted: when the machine is gone and the pool is not back at its size,
KubeNeuron hands the replacement to an operator, and it may not have sent the
resize.

The waiting line is removed when the delete is sent, also when the answer to it
is lost, and when the replacement ends or is handed over. When the controller
is being stopped at that moment, or cannot save it, the line can stay until a
later pass.

A change of the pool after these reads is not seen. The sizes and the lists are
separate reads, one after the other, so a change between them can be missed
too. The reads make the time in which a delete can meet a changed pool shorter;
they do not close it.

Checked in unit tests with a simulated GKE; this has not run on a cluster or on
GKE.

### GKE node auto-repair and host maintenance

On GKE Standard, node auto-repair acts on a node that is NotReady, reports no
status, or has run out of boot disk space, each for some minutes; GKE
documents no trigger for a GPU fault on a node that stays Ready
([node auto-repair](https://cloud.google.com/kubernetes-engine/docs/how-to/node-auto-repair)).
On a pool with auto-repair, KubeNeuron runs in the `not-ready-only` mode.
The KubeNeuron resource's `CloudRecoveryAvailable` condition shows the reason
`NotReadyOnlyRepair` on every GKE install, whatever the pools' auto-repair
setting. Recovery runs only when the node is Ready before and after every check and no auto-repair (`AUTO_REPAIR_NODES`) is running on its
pool or cluster. Any other GKE operation holds recovery only when it runs on
the node's pool or one of its nodes; one on the cluster does not. A pool with
auto-repair turned off has the same checks, but the node's Ready state is
not read again after them.

These checks hold an incident whose ladder, from its current playbook on, has
a `ReplaceNode` or `RecycleNode` step, also before its steps on the node. An
incident of a ladder without such a step runs its steps on the node, such as
a GPU reset or a reboot, without them. Its cordon, drain and eviction of GPU
workloads wait for them if KubeNeuron matched the node to its instance when the
incident opened.

While the node's host is under or due for maintenance (the
`cloud.google.com/active-node-maintenance` label, or upcoming maintenance on
the VM), the incident records it and no recovery step starts.

## Setup

1. Enable
   [Workload Identity Federation for GKE](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity)
   on the cluster and the controller's node pool. The controller uses
   Application Default Credentials only, which on GKE are its federated
   token from the metadata server. Do not give it a service account key.
   Without credentials the controller still runs, but refuses every
   replacement and names the cause. The node that runs the controller holds
   its cloud role: the kubelet of that node can get a token for the
   controller's ServiceAccount. Run the controller in a node pool for system
   workloads; see [Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run).

    Create the cluster with
    `--workload-pool <project>.svc.id.goog --workload-metadata GKE_METADATA`
    on `gcloud container clusters create`, and give each node pool you add
    `--workload-metadata GKE_METADATA` on `gcloud container node-pools create`.

    Keep the controller and the metrics store off every pool that KubeNeuron
    replaces. By default they stay off GPU nodes only (the labels
    `nvidia.com/gpu.present=true` and `cloud.google.com/gke-accelerator`). If
    KubeNeuron replaces nodes of a CPU pool, give that pool a `NoSchedule`
    taint (`--node-taints` on `gcloud container node-pools create`). The
    agent that install.sh deploys tolerates every taint.
2. Enable, in the cluster's project, the Google APIs the controller calls:

    ```sh
    gcloud services enable container.googleapis.com compute.googleapis.com \
      cloudresourcemanager.googleapis.com --project=<project>
    ```

    A new project has the Cloud Resource Manager API off. KubeNeuron needs it
    to check its permissions before it changes anything; while it is off,
    every replacement holds and names the API to enable.

3. Create a custom role with these permissions and grant it, on the
   project, to the controller's ServiceAccount (`<installation>-controller`
   in the installation namespace) as a Workload Identity Federation
   principal:

    ```yaml
    title: KubeNeuron GKE node replacement
    includedPermissions:
      - container.clusters.get
      - container.clusters.update        # set a fixed-size pool's size (add-first, remove-first)
      - container.operations.list
      - container.operations.get
      - compute.instances.get
      - compute.instanceGroupManagers.get
      - compute.instanceGroupManagers.update
    ```

    ```sh
    gcloud iam roles create kubeneuronGkeReplacement --project=<project> --file=role.yaml
    gcloud projects add-iam-policy-binding <project> \
      --role=projects/<project>/roles/kubeneuronGkeReplacement \
      --member="principal://iam.googleapis.com/projects/<project-number>/locations/global/workloadIdentityPools/<project>.svc.id.goog/subject/ns/<namespace>/sa/<installation>-controller"
    ```

    The principal is the Kubernetes ServiceAccount itself: no Google service
    account and no ServiceAccount annotation are needed.

    If KubeNeuron only replaces nodes of pools under the cluster autoscaler,
    leave out `container.clusters.update`: those pools' sizes are never set.
    Any fixed-size pool needs it, with either strategy.

4. Configure the KubeNeuron resource:

    ```yaml
    spec:
      cloud:
        provider: gcp
        gcp:
          project: ml-project
          location: us-central1      # the cluster's region or zone
          clusterName: training
    ```

    Or set it with a patch, and wait until the resource is Ready:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"cloud":{"provider":"gcp","gcp":{"project":"<project>","location":"<location>","clusterName":"<cluster>"}}}}'
    kubectl wait kubeneuron/<installation> --for=condition=Ready --timeout=10m
    ```

5. Optionally, to read TPU health from Google Cloud Monitoring
   ([what is read](accelerator-health.md#tpu-health-from-google-cloud-monitoring-opt-in);
   experimental, the metric is a Google Cloud Beta feature), set
   `tpuInfraHealth: {enabled: true}` under `gcp`, and grant the controller's
   principal, in each project of the TPU nodes, a custom role with the one
   permission `monitoring.timeSeries.list`. `roles/monitoring.viewer` also
   works, but it is wider: it gives read access to every metric of the
   project. Enable the Cloud Monitoring API (`monitoring.googleapis.com`) in
   those projects too. Without the permission or the API the TPU nodes stay
   unknown and nothing opens. Cloud Monitoring API read calls are billed to the project owner at
   Google Cloud rates.

On GKE with the NVIDIA driver that GKE installs, the GPU node in our runs did
not have the label `nvidia.com/gpu.present`, and the agent did not see its GPU
through the container runtime. Seen on a GKE cluster with one NVIDIA T4. The
installer selects host tooling only for nodes with
`nvidia.com/gpu.present=true`. On a cluster whose GPU nodes have
`cloud.google.com/gke-accelerator` instead, its summary says that host
tooling is not set and why, and asks you to set host tooling and allow
node-level actions; see
[NVIDIA host tooling](operations.md#nvidia-host-tooling-in-the-agent-daemonset).
Checked with installer tests against a stand-in for kubectl.

## Before the first replacement

The installation starts with `spec.safety.executionMode: DryRun`: nothing
executes. The cloud policy pack's policies are in `Approval` mode. Those for
`ecc-dbe`, `nvlink`, `fell-off-bus`, `gpu-lost` and `accelerator-fault` run
the `<installation>-cloud-replace` playbook, whose drain and replace steps
each wait for a person. Replacement needs no node-level actions.

1. On a pool under the cluster autoscaler, or one that spans several zones,
   add-first is unavailable. A fixed-size pool in several zones gets
   remove-first only while its zones have the same number of nodes; otherwise
   `kubeneuronctl pools` shows why neither runs. Set `RemoveFirst` in each of
   the pack's policies that replace a node: `<installation>-cloud-ecc-dbe`,
   `<installation>-cloud-nvlink`, `<installation>-cloud-fell-off-bus`,
   `<installation>-cloud-gpu-lost` and `<installation>-cloud-accelerator-fault`.
   For example:

    ```sh
    kubectl patch gpuremediationpolicy <installation>-cloud-fell-off-bus --type=merge \
      -p '{"spec":{"replacement":{"strategy":"RemoveFirst"}}}'
    ```

2. Check `kubeneuronctl pools`. The pool's REPLACEMENT shows `available`;
   with `RemoveFirst`, ADD-FIRST shows `not required`, and with `AddFirst`
   it shows `available` too. Otherwise the cell gives the reason and what to
   do.
3. Enable execution for this installation and restrict destructive actions
   to nodes in this pool. `executionMode` applies to the whole
   installation; the node selector names the pool by its
   `cloud.google.com/gke-nodepool` label:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"safety":{"executionMode":"Enabled","destructiveExecution":{"nodeSelector":{"cloud.google.com/gke-nodepool":"<pool>"},"acknowledgement":"I understand these nodes may be reset, rebooted, or destroyed"}}}}'
    ```

4. When an incident waits for approval, list incidents with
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
in `Automatic` mode. In `spec.automatic`, the `poolLabel` for a GKE pool is
`cloud.google.com/gke-nodepool`.

## When a pool needs an operator

KubeNeuron stops and reports "needs an operator" rather than guess. The
incident (`kubeneuronctl incidents show <id>`) names the successor node, its
pool, the KubeNeuron operation and that it was handed to an operator. The
provider's message is in the controller log, in the `replacement handed to
operator` line with the incident ID. Read the pool:

```sh
gcloud container node-pools describe <pool> --cluster <cluster> --location <location> \
  --format="value(instanceGroupUrls)"
gcloud compute instance-groups managed list-instances <group> --zone <zone>
gcloud container operations list --location <location> \
  --filter="targetLink~nodePools/<pool> AND status!=DONE"
```

Wait for any running operation to finish. Delete the successor or the old
instance as needed (`gcloud compute instance-groups managed delete-instances
<group> --zone <zone> --instances <name>`), or set the pool to the size you
want (`gcloud container clusters resize <cluster> --node-pool <pool>
--num-nodes <n> --location <location>`; lowering it lets GKE choose which node
goes). Then record what you found with `kubeneuronctl resolve <id>
--cloud-operation-settled --reason "<what you found>"`, and run the KubeNeuron
step again if the node still needs replacing.

## Limits of the checks

Before any change, KubeNeuron asks Cloud Resource Manager
(`projects.testIamPermissions`) which of the permissions above the controller
holds on the project. Grants on narrower resources, and deny policies, are
not seen there: a call can still be refused after the pool has been grown.

`kubeneuronctl pools` runs the same check, so a GKE pool shows as available
only once these permissions are confirmed. A pool whose check failed shows
the disabled API or the missing permission, and what to do; the Google
error itself goes to the controller log only, as it names the project.

## Deleting the cluster

Deleting a GKE cluster does not delete the persistent disks behind
KubeNeuron's volume claims (the SQLite state and the metrics store).
Uninstall with `--uninstall --delete-data` first, or list the leftover disks
afterwards (`gcloud compute disks list --filter="name~^pvc-"`) and delete
them.

## What needs a live GKE cluster

One live run completed add-first and remove-first replacement on a fixed-size
single-zone Standard node pool (see the top of this page). That run did not
examine the points below one by one, so they stay open, as do remove-first
on autoscaled pools and multi-zone pools:

- that deleting a member of a node pool's instance group is accepted by GKE
  and lowers the pool by one, without GKE restoring it;
- when the instance group lists the new member of a grown pool, and the
  error codes of a member that cannot be created for lack of capacity;
- the `targetLink` forms of node pool and auto-repair operations;
- that auto-repair leaves Ready nodes with a GPU fault alone;
- the node label and VM field of host maintenance;
- that the three APIs accept the controller's Workload Identity Federation
  principal with the custom role alone.
