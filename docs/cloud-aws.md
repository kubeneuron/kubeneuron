# Add-first replacement on EKS

**Experimental.** Yes, once, on pre-release builds: EKS add-first replacement
completed on a live cluster (CPU nodes, synthetic accelerator capacity;
verification depth: node readiness and advertised capacity). The controller
was updated during the incident. Not repeated on v1.0.0-rc.1. On accelerator
hardware it was run on a Tesla T4 node pool, with an injected fault on a
healthy GPU; see the [live cloud evidence table](reference-capabilities.md#live-cloud-evidence). The live run used a single-zone group; add-first across zones (AnyPoolZone) was tested with a simulated EKS provider only.

When a replacement fails for lack of capacity, check the incident for a suggested action. The incident names the provider's reported cause only when the EKS node group update returned one: `InsufficientFreeAddresses` and `IpNotAvailable` are shown as no free network addresses for a new node. A node group update that fails with `EniLimitReached`, the account's network interface limit, is shown as no capacity or quota for this machine type: check the account's network interface quota. A failed launch by the Auto Scaling group names no cause and gets the advice for an ambiguous code. If the error code leaves capacity and quota ambiguous, check the account quota for the machine type, then the provider's status for the zone.

## Check Pod capacity on system nodes

On EKS with the Amazon VPC CNI, the Pod limit on each node depends on
its EC2 instance type and networking configuration. On smaller instances,
the default KubeNeuron installation, GPU Operator and EKS system Pods can
fill the available Pod slots even when CPU and memory remain. Check
`kubectl describe node <system-node>` for the allocatable Pod count and the
Pods already assigned there. Include space for the extra operator Pod during
a rolling update. See [Amazon EKS Pod density guidance](https://docs.aws.amazon.com/eks/latest/best-practices/vpc-cni.html).

## Declare who controls the group size

Before configuring add-first, confirm that no autoscaler or other automation
manages the group's desired size. If another component manages it, use
`RemoveFirst`. For a group whose size you control, set `CLUSTER` and
`NODEGROUP` to the EKS cluster and managed node group names, then tag the group:

```sh
GROUP_ARN=$(aws eks describe-nodegroup --cluster-name "$CLUSTER" --nodegroup-name "$NODEGROUP" --query 'nodegroup.nodegroupArn' --output text) &&
  aws eks tag-resource --resource-arn "$GROUP_ARN" --tags 'kubeneuron.io/fixed-size=true'
```

With eksctl you can set the tag when you create the group, in its entry under
`managedNodeGroups`: `tags: {kubeneuron.io/fixed-size: "true"}`.

The controller reads this declaration from the EKS managed node group with
`eks:DescribeNodegroup` during planning and again before increasing capacity.
Only the exact value `true` qualifies. The identity applying the tag needs
`eks:TagResource`; the controller only reads the tag. Remove the declaration
before handing control of desired size to an autoscaler.

The tag is the operator's declaration. KubeNeuron cannot independently verify
that no other tool changes the group's size. It recognizes Cluster Autoscaler
when a running status report in `kube-system/cluster-autoscaler-status` names
the backing Auto Scaling group and its last health probe is at most five minutes
old. That group is treated as autoscaled regardless of its tag. If the ConfigMap
is absent, the declaration is still required. A status ConfigMap in another
namespace or with a different name is invisible to this check. A stale, incomplete or unreadable
status blocks add-first. Other tools that change the group's size are outside
this check.

Before accepting a successor, KubeNeuron compares observed capacity and group
membership with the saved plan. An unexpected desired size or a missing original
member at that check requires operator inspection before KubeNeuron can terminate
the old instance.

## How the provider identifies the extra instance

The plan records the managed node group's ARN, its backing Auto Scaling group's
ARN, the availability zone, the original desired capacity and the EC2 instance
IDs. Planning requires room below the group's maximum size. The default placement policy, `SameZone`, also requires one zone. With `replacement.successorZone: AnyPoolZone`, EKS chooses the zone. In a
multi-zone group the new instance could land outside the zone required by a
training job's volume or its scheduling constraints.

For multi-zone add-first with `AnyPoolZone`, the controller counts zone restrictions on bound persistent volumes and required pod scheduling rules. The impact preview shows the counts when at least one pod on the node is tied to its zone, and says so when they could not be read. If the successor joins another zone, the resolution includes the saved counts. The warning is advisory in both Approval and Automatic mode. The ADD-FIRST column in `kubeneuronctl pools` shows a general warning without inspecting workloads. Pods that need the original zone (zonal volumes, zone node affinity) will not schedule on the new node. Use `AnyPoolZone` only for workloads without such requirements.

| Planning refusal | Operator action |
| --- | --- |
| EKS chooses the zone of a new node in this pool | Use a single-zone node pool, set RemoveFirst in the remediation policy that applies to these nodes, or set replacement.successorZone: AnyPoolZone if workloads on these nodes do not need the original zone. |
| node group is managed by Cluster Autoscaler | Use a single-zone group outside Cluster Autoscaler management, or set RemoveFirst in the remediation policy that applies to these nodes. |
| EKS does not say whether an autoscaler manages this node group | Tag the managed node group with `kubeneuron.io/fixed-size=true` if nothing else changes its size, or select `RemoveFirst` in its remediation policy. |
| Cluster Autoscaler publishes a legacy text status report | Upgrade Cluster Autoscaler to a version that publishes YAML or use RemoveFirst. |
| Could not confirm Cluster Autoscaler status | Check the controller's access to the status ConfigMap and the freshness and completeness of the YAML report. The pool assessment shows `unknown` if the read fails. |
| no room below maxSize | Provide room for one more node, or set RemoveFirst in the remediation policy that applies to these nodes. |


The scaling request sets desired capacity to the recorded value plus one and
uses a client token derived from the operation ID. Before accepting a successor,
the provider checks the EKS update, the group's membership and its scaling
activities. All original instances must still be present. Exactly one additional
instance must be in service, with a matching successful launch in the activity
history. The Auto Scaling group starts the launch some seconds after EKS reports
the size update done, and lists the new instance as pending until it is in
service: KubeNeuron reads the group again in both cases. It hands the
replacement to an operator when no launch activity appears within five minutes
of the request, or when the activity does not match the request.

The controller then accepts the new node when it is Ready and schedulable, has at
least the old node's allocatable accelerator resources and its KubeNeuron agent
has registered since the request. When the old node's agent reported its
devices, the new node's agent must report at least as many. When it reported
none, as on a vendor the agent does not inventory, the health of the new node's
devices is not checked.

Add-first runs one more instance of the group's instance type until the old
one is terminated. The account's EC2 quota for that instance type must cover
it.

Right before the terminate call for the old instance KubeNeuron reads the
node group and the node group's update history again. It sends the call only
when the node group is `ACTIVE`, when it and its Auto Scaling group are
still the ones of the plan, and when the update history shows no update in
progress; an update that has ended does not stop the call. When one of these
does not hold, or when KubeNeuron cannot read or interpret one of the
answers, it sends no terminate call on that pass, for the old instance or
the new one. Unless an earlier pass had already recorded a delete of this
instance, the replacement then ends with the outcome `needs-operator`: the
incident and, where a channel is set up, its notification say that
KubeNeuron could not confirm that the node pool was ready for the delete of
the old machine and that it sent no delete, and the failed step's result is
`step failed: the node pool could not be confirmed ready for the delete of
the old machine, and no delete was sent`. The controller log says why. The
reads and the terminate call are separate requests: an update that starts
between them is not seen. This check was run in unit tests with a stand-in
for AWS, not on a cluster or on AWS.

When the Auto Scaling group no longer lists the old instance and KubeNeuron has sent no terminate call for it, the step result says so and says that KubeNeuron did not terminate it. When Amazon EC2 Auto Scaling denies the terminate call and the group then no longer lists the instance, the result says that. These two results are written only when the step itself ends the replacement. When the replacement ends on a later pass or is left to an operator because of the old instance, the step has no such result. It is held with `the removal of the original machine is not confirmed yet`, unless the controller stopped before it could write that. While the workflow store refuses to save a hand-over to an operator, it can be held with `the hand-over of the replacement to an operator is not saved yet` instead. Check that the controller's role allows `autoscaling:TerminateInstanceInAutoScalingGroup`. An instance that was detached from the Auto Scaling group can still run and be billed. When the group no longer lists the old instance, KubeNeuron reads the instance from EC2 before it ends the replacement. It ends the replacement as replaced without this read only right after Amazon EC2 Auto Scaling accepted KubeNeuron's terminate call for the instance. When EC2 shows the instance as shutting down or terminated, or answers that it has no instance with that ID, the replacement ends as replaced. In any other state the replacement is left to an operator with the outcome `needs-operator`. When KubeNeuron cannot read the instance from EC2, it tries again, and after it has tried for up to an hour the replacement is left to an operator the same way. The hand-over says that the old machine may still be running and billed and that the new node was kept. When a replacement is cancelled after the new node was added, the hand-over says that the old machine was deleted only after KubeNeuron has read the instance from EC2 once and EC2 showed it as shutting down or terminated, or answered that it has no instance with that ID. When that read shows any other state, or fails, the hand-over says that instead, at once and without the tries of up to an hour. `kubeneuronctl incidents show`, the panel and, where a channel is set up, the notification carry the hand-over. KubeNeuron does not terminate the old instance. Find it in EC2, terminate it if nothing needs it, and then run the command the hand-over prints. After a terminate call that ended with an error, when the group has the planned members right after the call and EC2 then shows the old instance as shutting down or terminated, or answers that it has no instance with that ID, the result says `removed the instance behind <node>` only when KubeNeuron has on record that Amazon EC2 Auto Scaling accepted a terminate call for the instance. Otherwise it says `the instance behind <node> is gone from its pool, and KubeNeuron has no confirmation that its own delete removed it`.

## Give the controller an AWS role

The controller calls AWS with an IAM role for service accounts. Its
ServiceAccount is `<installation>-controller` in the installation's namespace;
with the default install, `kubeneuron-controller` in `kube-neuron`.

1. Associate an IAM OIDC provider with the cluster and create a role that
   trusts that ServiceAccount, with the actions of the table under
   [Permissions and preflight](#permissions-and-preflight). With eksctl, both
   come from one file:

    ```yaml
    apiVersion: eksctl.io/v1alpha5
    kind: ClusterConfig
    metadata: {name: <cluster>, region: <region>}
    iam:
      withOIDC: true
      serviceAccounts:
      - metadata: {name: <installation>-controller, namespace: <namespace>}
        roleOnly: true
        roleName: <role-name>
        attachPolicy:
          Version: "2012-10-17"
          Statement:
          - {Effect: Allow, Action: ["eks:DescribeNodegroup", "eks:UpdateNodegroupConfig"], Resource: "<nodegroup-arn>"}
          - {Effect: Allow, Action: ["eks:ListUpdates", "eks:DescribeUpdate"], Resource: ["<nodegroup-arn>", "<cluster-arn>"]}
          - {Effect: Allow, Action: ["autoscaling:DescribeAutoScalingInstances", "autoscaling:DescribeAutoScalingGroups", "autoscaling:DescribeScalingActivities", "ec2:DescribeInstances", "ec2:DescribeInstanceStatus"], Resource: "*"}
          - {Effect: Allow, Action: "autoscaling:TerminateInstanceInAutoScalingGroup", Resource: "<auto-scaling-group-arn>"}
          - Effect: Allow
            Action: ec2:TerminateInstances
            Resource: "*"
            Condition:
              StringEquals: {"ec2:ResourceTag/eks:cluster-name": "<cluster>", "ec2:ResourceTag/eks:nodegroup-name": "<nodegroup>"}
    ```

    ```sh
    eksctl create iamserviceaccount -f <file> --approve
    ```

    `roleOnly: true` creates the role and its trust, not the ServiceAccount:
    the operator manages the ServiceAccount. The cluster needs an IAM OIDC
    provider; `withOIDC: true` sets it when eksctl creates the cluster from
    this file. For an existing cluster, see AWS's
    [IAM roles for service accounts](https://docs.aws.amazon.com/eks/latest/userguide/enable-iam-roles-for-service-accounts.html).

2. Set the region, the cluster name and the role's ARN on the KubeNeuron
   resource, and wait until it is Ready:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"cloud":{"provider":"aws","aws":{"region":"<region>","clusterName":"<cluster>","iamRoleARN":"<role-arn>"}}}}'
    kubectl wait kubeneuron/<installation> --for=condition=Ready --timeout=10m
    ```

    The operator writes the role's ARN to the ServiceAccount's
    `eks.amazonaws.com/role-arn` annotation. Without `clusterName`, cloud
    recovery stays unavailable.

## Permissions and preflight

The node that runs the controller holds its cloud role: the kubelet of that node can get a token for the controller's ServiceAccount. Run the controller in a node pool for system workloads; see [Where KubeNeuron's Pods run](data-and-privacy.md#where-kubeneurons-pods-run).

The read-only preflight checks the managed node group and its backing Auto Scaling group. Write permissions are first exercised when requesting growth and terminating an instance.

For AWS installations the operator creates a Role and RoleBinding in
`kube-system` that let the controller read the `cluster-autoscaler-status`
ConfigMap (`get` only). When the AWS provider is turned off, the operator
empties the Role, so that it grants nothing; the Role and its binding are
deleted with the KubeNeuron resource. The operator makes them with its own
Role and RoleBinding `kubeneuron-operator-autoscaler-status` in
`kube-system`, which come with the install manifest and the Helm chart.
Without these it changes nothing in `kube-system`, add-first replacement on
EKS is unavailable, and the installation's `CloudRecoveryAvailable`
condition is Unknown with reason `NamespaceNotPermitted`; its message says
how to get them back.

| Actions | IAM resource |
| --- | --- |
| `eks:DescribeNodegroup`, `eks:UpdateNodegroupConfig` | Managed node group ARN |
| `eks:ListUpdates`, `eks:DescribeUpdate` for the node group's updates | Cluster ARN and managed node group ARN |
| `autoscaling:DescribeAutoScalingInstances`, `autoscaling:DescribeAutoScalingGroups`, `autoscaling:DescribeScalingActivities` | `*` |
| `ec2:DescribeInstances`, `ec2:DescribeInstanceStatus` | `*` |
| `autoscaling:TerminateInstanceInAutoScalingGroup` | Backing Auto Scaling group ARN |
| `ec2:TerminateInstances` (also probed with a DryRun before any change) | The node group's instances, for example `*` with a condition on the `eks:cluster-name` and `eks:nodegroup-name` resource tags |

Reading an interruption queue also needs `sqs:ReceiveMessage` and
`sqs:DeleteMessage` on that queue; see
[The AWS interruption queue](cloud-interruptions.md#the-aws-interruption-queue).

See the AWS authorization references for [EKS](https://docs.aws.amazon.com/service-authorization/latest/reference/list_eks.html) and [EC2 Auto Scaling](https://docs.aws.amazon.com/service-authorization/latest/reference/list_autoscaling.html).

After replacement, the last desired size requested through EKS is the original size plus one. Termination decrements the backing group's desired capacity to the original size. EKS can temporarily show the higher value. When updating the node group's scaling configuration, explicitly setting the intended desired size reconciles the two.

## Before the first replacement

The installation starts with `spec.safety.executionMode: DryRun`: nothing
executes. The cloud policy pack's policies are in `Approval` mode. Those for
`ecc-dbe`, `nvlink`, `fell-off-bus`, `gpu-lost` and `accelerator-fault` run
the `<installation>-cloud-replace` playbook, whose drain and replace steps
each wait for a person. Replacement needs no node-level actions.

1. Check `kubeneuronctl pools`. With the default `AddFirst` strategy, the
   group's REPLACEMENT and ADD-FIRST both show `available`; with `RemoveFirst`,
   ADD-FIRST shows `not required`. Otherwise the cell gives the reason and
   what to do.
2. Enable execution for this installation and restrict destructive actions
   to nodes in this group. `executionMode` applies to the whole
   installation; the node selector names the group by its
   `eks.amazonaws.com/nodegroup` label:

    ```sh
    kubectl patch kubeneuron <installation> --type=merge \
      -p '{"spec":{"safety":{"executionMode":"Enabled","destructiveExecution":{"nodeSelector":{"eks.amazonaws.com/nodegroup":"<nodegroup>"},"acknowledgement":"I understand these nodes may be reset, rebooted, or destroyed"}}}}'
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

## When EKS's own repair holds a replacement

While EKS node auto repair is enabled for a node group, KubeNeuron opens
incidents for the group's nodes but does not replace them. An incident whose
ladder, from its current playbook on, has a `ReplaceNode` or `RecycleNode`
step waits, also before its steps on the node. An incident of a ladder
without such a step runs its steps on the node, such as a GPU reset or a
reboot, while EKS can repair the same node. Its cordon, drain and eviction of
GPU workloads wait if KubeNeuron matched the node to its EC2 instance when the
incident opened. Turning auto repair off is your decision: EKS then
stops repairing nodes in that group, including for conditions KubeNeuron does
not detect. KubeNeuron does not change this setting.

Before replacing a node, and in the background for `kubeneuronctl pools`, the
controller reads the node group's repair setting. A group created without
`nodeRepairConfig` needs no step: the
[EKS API reference](https://docs.aws.amazon.com/eks/latest/APIReference/API_NodeRepairConfig.html)
states that "Node auto repair is disabled by default.", and KubeNeuron reads
the absent setting as off.

With auto repair off, a replacement also waits until the node group is
settled: its EKS update history shows no unfinished update and no update in
the last 30 minutes, its Auto Scaling group has no unfinished activity, and
the pinned instance is running without scheduled events. An update that
changed only the group's size (desired, minimum or maximum) does not open the
30-minute window, so a replacement's own scale-out does not hold the next
replacement in the pool. The group's `modifiedAt` is not used: EKS moves it
without an update.

`kubeneuronctl incidents show` prints the current reason a replacement is
held at the top, and the incident's audit records each new reason. Times are
in UTC, for example `2026-11-29T15:04:05Z`. A pool's row in
`kubeneuronctl pools` shows a hold that needs an operator in its REPLACEMENT
column, for `AddFirst` and `RemoveFirst` pools alike; a hold that clears on
its own does not change the pool's status. The controller log carries the
AWS error with the incident ID; the incident and the pool row name only the
IAM action.

| Reason code | Meaning | What to do |
| --- | --- | --- |
| `native-repair-on` | Node auto repair is enabled for the group. | Leave repairs of this group to EKS, or turn node auto repair off for the group. The message gives the command. |
| `pool-changed-recently` | An update other than a size change was created less than 30 minutes ago. | Nothing; the message gives the time the check passes. |
| `pool-update-running` | An EKS update of the group is unfinished. | Nothing; KubeNeuron checks again. |
| `pool-activity-running` | The group's Auto Scaling group has an unfinished activity. | Nothing; KubeNeuron checks again. |
| `pool-changed-during-check` | The repair setting, backing group, launch template, version or update history changed while the controller checked. | Nothing; KubeNeuron checks again. |
| `read-failed` | An AWS read was denied or failed, or the `ec2:TerminateInstances` dry run failed; the message names the IAM action. Or the check did not finish within 30 seconds; the message then names no action. | If denied, allow that action in the controller's IAM role. If the check did not finish in time: nothing at first, KubeNeuron checks again; if it lasts, check the controller's access to the provider's API. |
| `permission-missing` | The `ec2:TerminateInstances` dry run was denied. | Allow that action in the controller's IAM role. |
| `repair-unconfirmed` | The answers did not establish that EKS is not repairing the node, for example the instance is not a healthy member of the group. | Inspect the node group and the instance. |

The incident is checked again in about a minute, or later when checks for
other incidents come first. A pool's row in
`kubeneuronctl pools` is read again after ten minutes, sooner when a
replacement left its tag on the pool, so the row can show a hold, with the
incident's "checks again in about a minute" text, for up to ten minutes
after it cleared.

## When cleanup needs an operator

AWS bills the additional instance while it exists. If the operation is
abandoned after the successor was created, KubeNeuron confirms the successor
and terminates it itself. Before that terminate call it reads the node group
and the node group's update history again. When one of these reads fails or is
throttled, when the node group is `UPDATING`, or when an update is in progress,
it sends no terminate call on that pass and reads again on a later one. When
the node group is in any other status that is not `ACTIVE`, when it or its Auto
Scaling group is no longer the one of the plan, or when KubeNeuron cannot
interpret the update history (an update status it does not know, a list it
cannot use, an update with no creation time or with one in the future), it
sends no terminate call and hands the replacement to an operator at once.
Otherwise, for example when the launch failed, the termination was denied or
the old instance is already gone or terminating, the group can retain the extra
capacity until an operator intervenes. A failed launch can also leave desired
capacity elevated, allowing a later launch when capacity becomes available.
When KubeNeuron read a single refused launch for its request and the desired
size still one above the size before it, the hand-over names the group and its
size before the request, and says to check the group for a launched or pending
machine before the desired size is set back. In other cases the hand-over says
that KubeNeuron could not confirm that the replacement node was removed.
KubeNeuron does not lower the desired size itself.

An instance can leave its Auto Scaling group and keep running, for example
when it is detached. When the group is back at its planned members and size
and no longer lists the instance KubeNeuron added, and the ID KubeNeuron
saved for that instance is one it can use, KubeNeuron reads the instance in
Amazon EC2. When EC2 answers that it has no instance with that ID, or shows
it as shutting down or terminated, the clean-up is done. When EC2 shows it
in any other state, or the read fails, KubeNeuron terminates nothing and
hands the replacement to an operator at once: the hand-over says that the
new machine is leaving the pool or has left it, that KubeNeuron could not
confirm that it is deleted, and that it may still be running and billed.
When the saved ID is not an instance ID KubeNeuron can use, or is the ID of
one of the planned instances, KubeNeuron reads nothing in EC2 and hands the
replacement over with the text that says it could not confirm that the
replacement node was removed. When KubeNeuron never identified a new
instance, there is no instance ID to read. While the scaling update that
KubeNeuron requested is still in progress, KubeNeuron waits and reads again.
When that update has succeeded or failed and the group is back at its
planned members and size, the hand-over says that KubeNeuron planned to add
a replacement machine but could not identify one, that the pool is back at
its planned size, and that a machine outside the pool can still be running
and billed. Look in Amazon EC2 for an instance that was launched for this
group and is not in it, terminate it if nothing needs it, and then run the
command the hand-over prints. The same hand-over can come when no instance
was launched, for example after a lack of capacity.

When KubeNeuron retries a failed read during the clean-up, for example of the
node group, of its update history, of the successor's Node or of its pods, it
saves the time of the first such failure. It retries in the same way while the
node group is `UPDATING` or an update of it is in progress. Another such
failure an hour or more after the first saved one hands the replacement to an
operator; a retry that succeeds after the hour can still finish the clean-up.
That hand-over says that KubeNeuron could not confirm that the replacement
node was removed and that a node more than planned can be billed. When the
successor's Node runs work, KubeNeuron tries to release its hold first; the
hand-over then says what is running and that KubeNeuron did not remove the
Node. A change of the cordon on the successor's Node that the API server
refuses or does not answer is tried again and does not count towards the hour.
When the read before the release of that cordon fails an hour or more after
the first saved failure, and before a hand-over is saved, the hand-over also
says that KubeNeuron could not read the replacement Node to release its hold
and that the Node can still be cordoned.

When cleanup requests operator attention, inspect the saved group identities,
the EKS update and the Auto Scaling activity history. Compare current membership
and desired capacity with the saved plan. Check workloads on any candidate node
before deciding whether to remove its EC2 instance. Reducing desired capacity
alone lets Auto Scaling choose the instance to terminate.

While a remove-first replacement is left for an operator, KubeNeuron holds a new
remove-first replacement in the same managed node group, before its node is
cordoned, until you record the outcome with `kubeneuronctl resolve <id>
--cloud-operation-settled --reason "<what you found>"`; `kubeneuronctl status`
lists the managed node group until then. The held incident sends one
notification that names the incident to settle, and continues by itself once the
outcome is recorded. While KubeNeuron cannot read from its workflow store
whether a remove-first replacement in the managed node group is left for an
operator, or, when one is, whether this replacement has already started to
take its node out of service, it does not start the cordon, drain, GPU
workload eviction or `ReplaceNode` step of a remove-first replacement, also
after the node was cordoned; when the hold is recorded it reads `recovery
unavailable: whether the node can be replaced by removing it first could not
be read:` and the reason. The failed read sends no notification; the
notification and the refusal described here come only after a successful read,
if the managed node group still waits for an operator. When the node group
comes to wait for an operator only after a replacement has cordoned or drained
its node, that replacement's `ReplaceNode` step is refused instead, once those
reads succeed: the incident goes to a person and the node stays cordoned.
KubeNeuron takes the node group's name from the node's
`eks.amazonaws.com/nodegroup` label. A node without that label is not
replaced (see [Operations](operations.md)). When KubeNeuron cannot
identify the node group at the moment it is about to delete the old
machine, it sends no delete and the `ReplaceNode` step fails with `the node
pool could not be identified, so KubeNeuron did not send the delete. Check
the node's pool membership and pool label before trying another
replacement`.

For the deployed replacement path and its IAM permissions, see
[Operations](operations.md).

The [EKS UpdateNodegroupConfig API reference](https://docs.aws.amazon.com/eks/latest/APIReference/API_UpdateNodegroupConfig.html)
documents idempotency for a client request token and gives no retention period
for this operation. When the original answer is lost and the pinned group already
shows the requested size, the provider reuses the saved token and absolute size.
It requires the returned update to predate or coincide with the retry and to
report the requested desired size. A conflicting update requires inspection.
