# Announced cloud interruptions (experimental)

A cloud can announce that it will take a node: a spot instance is reclaimed, or
the host goes into maintenance. KubeNeuron reads these announcements from the
node, opens a `cloud-interruption` incident, asks the node's opted-in jobs to
checkpoint before the deadline the cloud announced, and cordons the node.

This is experimental: it is not validated against a live EKS, AKS or GKE
cluster. Start in DryRun.

KubeNeuron asks the job to checkpoint before the deadline the cloud announced.
It does not save the job's state itself and cannot guarantee that a checkpoint
finishes in time. A spot notice on AWS comes about two minutes before the
instance stops, and other clouds can give less. The signal reaches the node
with its own delay, and KubeNeuron reads nodes every 10 seconds by default
(the controller's reconcile interval), so up to 10 seconds more of the notice
are gone before the incident opens. Its first step starts on a later pass of
the controller's walk, which also runs every 10 seconds, so 10 to 20 seconds
more go by before the job is asked. A job that cannot write a
checkpoint in well under a minute will usually not finish one.

## What KubeNeuron reads

KubeNeuron reads signals that a provider or its documented tooling puts on
the Node object and, on AWS when configured, an
[event queue](#the-aws-interruption-queue). It reads no interruption notice
from an instance metadata endpoint. The cloud SDKs can still use the metadata
service to obtain credentials, for example Application Default Credentials on
GKE or an instance role on AWS.

| Cloud | Signal on the node | Set by | Kind | Deadline |
|---|---|---|---|---|
| GKE | taint `cloud.google.com/impending-node-termination` | GKE, ahead of host maintenance | `host-maintenance` | none given; assumed 30 seconds |
| GKE | label `cloud.google.com/scheduled-maintenance-time` | GKE, for scheduled maintenance | `scheduled-maintenance` | the label's time |
| AKS | condition `VMEventScheduled` `True` | the AKS node problem detector | `scheduled-maintenance` | none given; assumed 30 seconds |
| EKS | taint `aws-node-termination-handler/spot-itn` | AWS Node Termination Handler with `--taint-node` | `spot-reclaim` | none given; assumed 2 minutes |
| EKS | taint `aws-node-termination-handler/rebalance-recommendation` | AWS Node Termination Handler with `--taint-node` | `rebalance` | none |
| EKS | taint `aws-node-termination-handler/scheduled-maintenance` | AWS Node Termination Handler with `--taint-node` | `scheduled-maintenance` | none given; assumed 30 seconds |

EKS managed node groups set no signal of their own. On EKS, configure the
[AWS interruption queue](#the-aws-interruption-queue), or install the AWS
Node Termination Handler in its IMDS mode with `--taint-node`. KubeNeuron does not install, copy or configure the
handler. GKE sets no documented node signal for spot reclaim; a GKE spot
node is not covered.

A signal without a time is assumed due a fixed time after KubeNeuron first
read it, the shortest notice documented for its source, or a stated
assumption where the source documents none:

- AWS spot: 2 minutes. AWS sends the notice two minutes before the instance
  stops, and the handler taints the node when it receives it. The real
  deadline is earlier than assumed by the time the notice took to reach the
  node.
- AKS `VMEventScheduled`: 30 seconds. The condition does not say which
  Azure event is scheduled, and a preempted VM gets at least 30 seconds.
- GKE `impending-node-termination`: 30 seconds. GKE documents no time
  between the taint and the termination; 30 seconds is its default pod grace
  period.
- The handler's `scheduled-maintenance` taint: 30 seconds. The handler
  drains the node as soon as it sets the taint.

When the assumed time leaves no room for the 30-second margin, the jobs are
still asked, with the assumed deadline itself.

## The AWS interruption queue

This is experimental: it is not validated against live AWS events. The event
formats are parsed from the examples in the AWS documentation, read on
2026-11-18.

Amazon EventBridge can deliver the account's EC2 interruption events to an
Amazon SQS queue. KubeNeuron reads that queue when
`spec.cloud.aws.interruptionQueueURL` is set; it is off by default.

```yaml
spec:
  cloud:
    provider: aws
    aws:
      region: us-east-1
      clusterName: training
      interruptionQueueURL: https://sqs.us-east-1.amazonaws.com/123456789012/kubeneuron-interruptions
```

Set up, in the controller's region:

- A standard SQS queue, **dedicated to this KubeNeuron installation**.
  KubeNeuron deletes the messages it reads, including those about instances
  that are not nodes of this cluster. Do not point it at a queue the AWS Node
  Termination Handler, Karpenter or another installation reads: they would
  lose those messages, and KubeNeuron would lose theirs.
- A queue policy that allows `sqs:SendMessage` to the principal
  `events.amazonaws.com`.
- EventBridge rules that send these events to the queue (the same rules the
  AWS Node Termination Handler documents for its queue mode):

  | Event source | Detail type | Kind | Deadline |
  |---|---|---|---|
  | `aws.ec2` | `EC2 Spot Instance Interruption Warning` | `spot-reclaim` | the event's `time` plus 2 minutes (assumed) |
  | `aws.ec2` | `EC2 Instance Rebalance Recommendation` | `rebalance` | none |
  | `aws.health` | `AWS Health Event`, service `EC2`, category `scheduledChange` | `scheduled-maintenance` | the event's `startTime` |
  | `aws.ec2` | `EC2 Instance State-change Notification` | see below | |

- For the controller's role, `sqs:ReceiveMessage` and `sqs:DeleteMessage` on
  this queue only.

The spot event documents no deadline: AWS sends it two minutes before the
instance is interrupted. KubeNeuron assumes the event's `time` plus two
minutes; the real deadline may be earlier.

An instance state change opens no incident. `running` says the instance is
back: it ends the instance's maintenance notices that AWS sent before it.
The queue does not keep order, so an older `running` ends nothing newer, and
it never ends a spot reclaim or a rebalance hint: those end when the node is
removed. The other states are left to the node's removal. A state change
that ends no notice is deleted without a record.

An AWS Health update of an event already read is the same notice. When it
moves `startTime`, the new deadline replaces the recorded one, and the
incident's steps and its hand-over to a person follow the new time; a
warning already sent is not sent again. `statusCode: closed` ends that
event's notice only.

How a message is handled:

- A notice is acknowledged, and its message deleted, only after the notice is
  written to the incident. A message whose notice could not be written comes
  back after five minutes (the visibility timeout used) and is recognised by
  its event ID, or for AWS Health by the event ARN and instance.
- A notice for an instance that is not a node of this cluster is deleted and
  counted as `outcome="foreign"`; it opens nothing. A notice for a node of
  the cluster that KubeNeuron does not manage is deleted without a count. This includes an
  instance that has not joined the cluster as a node yet, such as one that
  receives a rebalance recommendation in its first minute.
- A message that is not one of the events above, or cannot be read, is
  deleted and counted as `kind="unknown"`, `outcome="unrecognised"`.

The controller that leads long-polls the queue (20 seconds per request) and
records a notice as soon as it arrives. If a notice cannot be recorded, or a
recorded one cannot be deleted from the queue, KubeNeuron tries again on later
passes for two minutes after the first try and about once a minute after that,
or less often when other calls that failed are waiting too. When several
notices wait to be recorded or deleted, the one with the least time left goes
first during those two minutes, and the others can be tried later, when the
limited time of a pass is used up. The checkpoint warning then starts on a
following reconcile. The controller reconciles every 10 seconds by default,
and other work in the same pass can delay the warning. EventBridge adds its
own delivery time, and AWS states none. The total time from the event to the
warning has not been measured.

The only change KubeNeuron makes in AWS for this is deleting the messages it
has read from this queue. The long poll runs without pause while the
controller leads; the SQS requests are billed to the account owner at AWS
rates.

## What happens

The cloud pack installs the `kubeneuron-cloud-interruption` playbook and a
policy for the `cloud-interruption` class. The playbook has two steps and no
others.

On an existing installation, rerunning the installer reports missing policy objects. To enable interruption handling, create the missing `GPUPlaybook` and `GPURemediationPolicy` from `config/cloud-policies/` with names and references appropriate to your installation. Until both are present, the incident is observed without requesting checkpoints or cordoning the node.

1. **Checkpoint warning** (`CheckpointWarning`). Every opted-in job on the node
   that checkpoint coordination would ask before a drain is asked to
   checkpoint, with a deadline 30 seconds before the cloud's. The step only
   stamps the request; it does not wait. KubeNeuron then records, by the
   deadline, how many of the asked jobs reported a checkpoint or finished.
   The warning needs [checkpoint coordination](operations.md#checkpoint-coordination-opt-in)
   to be enabled; otherwise the step records that no job was asked.
2. **Cordon**. The node takes no new pods.

KubeNeuron never drains or replaces the node for an interruption: the cloud
takes the instance, and the node group's own scaling replaces it. A
`cloud-interruption` policy whose playbook, or a playbook it escalates to,
has any step other than these two is rejected when the policies load, in
every mode.
On an accelerator node that another repairer is already taking, such as a
node with the `karpenter.sh/disrupted` taint, the cordon is held and recorded
(see [Accelerator health](accelerator-health.md#when-kubeneuron-only-observes));
the checkpoint warning is still sent.

| Mode | Checkpoint warning | Cordon |
|---|---|---|
| `DryRun` | recorded as "would warn" | recorded as "would cordon" |
| `Approval` | sent without approval | waits for a person |
| `Automatic` | sent without approval | runs within `spec.automatic` |

The warning is the one step that runs without approval in `Approval` mode. It
writes annotations on opted-in pods and stops nothing. The circuit breaker,
the concurrency limits and the cooldowns do not hold it, so a mass reclaim
warns every node; they apply to the cordon. A global pause, a per-node pause
and an active maintenance window hold both.
The cordon of a cloud interruption is not held by `qualifiedProfiles`;
pauses, maintenance windows, the circuit breaker, limits and cooldowns hold
it.

An announced interruption is not a fault. It does not count toward the
circuit breaker of a repair policy, so a mass spot reclaim does not stop the
automatic repair of broken nodes. The breaker of the interruption's own cordon
counts only interruptions.

### When it happens

The incident and its notification are created as soon as the notice is read.
The steps start when the deadline is within the policy's lead:

```yaml
spec:
  interruption:
    lead: 10m   # default; from 1m to 60m
```

A spot notice has no time and starts at once. A maintenance window announced
for next week waits until ten minutes before it. A step that waits for the lead
gets a `recovery-held` entry with the deadline, or the deadline assumed for a
notice that gave none, and the time before which the step is not started.

A `rebalance` hint is only recorded: no job is asked and the node is not
cordoned, unless a notice that takes the node follows. The incident's step gets
a `recovery-held` entry that says so.

### Other incidents on the node

When the node already has an open incident, the notice is added to that
incident's audit trail. The checkpoint warning is still sent, but the
interruption does not cordon the node while that incident is open, and does
not touch a replacement that incident is running. The cordon step gets a
`recovery-held` entry that names that incident. If the notice is still
there when that incident closes, the interruption cordons the node.

A notice is handled in another way when that incident is a remove-first
replacement that has recorded the start of the deletion of the node's
machine. This holds for a notice read from the Node and for a notice from
the AWS interruption queue. While the cloud provider has not confirmed the
deletion and the Node is still that machine's, the replacement incident
records the signal and, if no interruption incident for the machine is
already open, the controller opens a `cloud-interruption` incident for
the machine. Further notices for the same machine, from
either source, join this incident and open no other. This incident handles
the interruption only. Its checkpoint warning runs under the same policy,
pause, lead time and opt-in rules as for any other interruption; in
`DryRun`, or with no policy, no job is asked. It runs no repair. It does
not cordon the node, does not remove another incident's cordon and does
not take the cordon over when the replacement ends: removing the machine
is not part of this incident. A step of its playbook other than the
checkpoint warning does not start. When the interruption rule holds that
step, the reason is
`This response opened alongside replacement incident <id>. Only the checkpoint warning can run here.`
Its `opened` notification names the replacement incident as it was when
this incident opened:
`The cloud announced an interruption on <node>. Incident <id> handles removal of the machine. This incident handles the interruption only and runs no repair.`
The replacement incident sends no `action_taken` notification for the same
interruption. Delivery can be retried, so a notification can arrive more
than once. A warning or a checkpoint before the cloud's deadline is not
guaranteed. When KubeNeuron cannot read which machine the Node belongs to,
it decides on a later pass.

When the replacement is handed to a person (`NEEDS_HUMAN`), when a person
resolves it, or when its record is deleted under retention, while the
notice still applies, the cloud provider has not confirmed the deletion
and the Node is still that machine's, this incident stays open, and its
checkpoint warning can still run under the rules above. It still runs no
repair and does not cordon or drain the node or remove a cordon. None of
these events names the interruption again, and no second `opened` or
`action_taken` notification is sent for the same notice. A notice for the
machine from the other source joins this incident, also after the
replacement was resolved. When another replacement of the same machine
starts later, no other interruption incident is opened for the machine
while this one is open. When the AWS queue delivers the notice again with
another deadline while the incident is open, KubeNeuron records the new
deadline for that notice and opens no other incident; a job that was
already asked is not asked again. A job can still get no warning, for
example when the machine is gone before the lead time of the warning
begins.

For each notice it records, the controller also writes an entry about the
interruption, naming this incident, to the audit trail of every other open
incident of the Node that is not an interruption incident; an open
replacement incident that takes the notice keeps its own entry of the
signal. No entry is added to a replacement incident that was resolved or
whose record is gone. When this extra write fails,
the controller logs that and the entry is missing; the interruption
incident stays as it is.

The incident can be closed, once none of its steps is in flight, when the
controller sees that the deletion of that machine was confirmed, the old Node
is gone, or the Node of that name is another machine's. When the old Node is
gone, KubeNeuron's check for incidents whose Node is missing can reach the
incident first and apply its rules for an incident on a machine that another
incident replaced. That check can end the incident as `SUPERSEDED` when the
replacement has been verified, can hand it to a person (`NEEDS_HUMAN`) when
the replacement incident ended without a confirmed replacement, and can leave
it open while the replacement is unfinished. An incident that was handed to a
person or left open in this way can still be closed as described here. A later
replacement of the same machine can give this confirmation. A hand-over of the
replacement to a person, its resolution by a person and the deletion of its
record under retention do not close it. When the controller closes the
incident this way, the audit entry says
`The interruption response ended. It opened alongside replacement incident <id> and ran no repair.`
This sentence does not say that the machine was deleted, and it does not
say that the named incident is still open. An end of the notice itself, such as an AWS Health event
`closed`, closes the incident as described under [Closing](#closing).

Once the cloud provider has confirmed the deletion, a notice for that
machine opens no incident and sends no notification while the replacement
incident takes the machine's signals. After the replacement has ended or
was handed to a person, this holds for at most two hours more, and only
while no Node of that name exists, or the Node still has the old UID and
either its `Ready` condition is not `True` or it has a deletion
timestamp. For a notice from the
AWS queue, the audit trail of the replacement incident gets an
`interruption-taken-over` entry:
`The replacement took this queued interruption notice. KubeNeuron did not start a separate interruption response.`
The same holds for a notice from the AWS queue when the old Node was gone
after the notice was mapped to that Node, while the deletion was not
confirmed; the replacement
incident can then still queue its one `action_taken` notification about a
signal recorded without confirmation.

A notice that arrives before the replacement records the start of the
deletion opens a `cloud-interruption` incident as this page describes, and
a later replacement does not change that incident: it stays an ordinary
incident and can take later notices for the machine. A playbook can go to
the replacement without a cordon or drain step before it, so the workloads
on the machine may not have been warned when the start of the deletion is
recorded.

When a notice arrives for a machine that has taken the Node name while an
ordinary `cloud-interruption` incident of the previous machine is open,
and that incident has the previous machine's identity on record, it is
closed with
`A different machine now has the Node name. The interruption of the previous machine is closed.`
An incident opened next to a replacement is closed with the sentence
above that names the replacement incident. KubeNeuron does not remove the
closed incident's cordon from the new machine's Node. The notice on the
new machine opens its own incident.

Some signals carry no event ID and no time, such as the GKE taint
`cloud.google.com/impending-node-termination` and an AKS
`VMEventScheduled` condition without a transition time. KubeNeuron cannot
tell one such warning from the next. While the controller runs, a warning
of this kind that stays on the machine after its incident was closed in
the way described above opens no new incident until KubeNeuron has read
the Node without it. After a controller restart KubeNeuron does not know
whether the warning was gone in between. It can then open one
`cloud-interruption` incident for a warning that is still there, once
after each restart, so that a new interruption is not missed. This is an
ordinary incident under the rules of this section: it does not cordon
while another incident of the node that is not an interruption is open, a
replacement in `NEEDS_HUMAN` among them. When the earlier record for the
machine is still in the audit trail, the new incident's audit trail says
`Incident <id> closed earlier on this machine. This may be the same warning.`
Its notification has the usual wording. After a restart, a signal with an
event ID or a time does not open an incident again for the same event
when an incident opened next to a replacement recorded that event for the
machine and that record is still in the audit trail.

### Closing

- The node is deleted: when no other rule for a missing Node applies, the
  incident is closed as `RESOLVED` with the audit action `node-gone`, or
  `node-unknown` when the incident has no recorded Node UID. Neither action
  says that a replacement node exists. An incident that opened alongside a
  replacement incident can be held or end in another way, as described above.
- The notice is no longer present and the node is still there: the
  incident is closed as ended. A notice from the AWS queue is delivered once,
  so its absence does not close the incident. It is closed as ended once
  each of its queued notices is over: an AWS Health event `closed`, a
  maintenance notice followed by `running`, or a rebalance hint that no
  notice taking the node followed within an hour. In every case only the
  cordon this incident placed is removed. KubeNeuron cannot tell a cancelled notice from maintenance that was
  completed in place (a reboot, a frozen VM, a VM restarted under the same
  node), so it does not say which.
- The node and the notice are both still there an hour after the deadline,
  and the incident's steps have run: the incident goes to a person
  (`NEEDS_HUMAN`), and the cordon is kept. The signal may be stuck. In
  `Approval` mode, an incident whose cordon waits for a person is not handed
  over this way: when its approval expires (`spec.approvals.ttl`) without a
  decision, the incident is closed as `EXPIRED`.

## What is recorded

The incident records the kind, the deadline and the source of each notice.
It does not record the cloud's message text. From the AWS queue, KubeNeuron
reads the event's source, detail type, ID and time, the instance ID and state,
and for AWS Health the event ARN, service, category, `startTime`,
`statusCode` and the affected instance IDs. The message body, the Health
`eventDescription` and the event's account ID are not stored or logged. The node is not counted
as degraded: the incident is left out of `kubeneuron_degraded_gpus`,
`kubeneuron_degraded_gpu_seconds_total` and
`kubeneuron_incidents_recovered_total`, and `kubeneuronctl report` counts
announced interruptions apart, with no GPU-hours. When the workloads cannot
be read at the deadline, the outcome is recorded as unknown, not as missed.
The metric
`kubeneuron_cloud_interruptions_total` counts notices and warning outcomes by
`provider`, `kind` and `outcome`; it carries no node, pool or instance type.
