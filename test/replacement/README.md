# Node replacement rehearsal

Run `make test-replacement-kind` with Docker, kind, kubectl, Go and jq.
Set `REPLACEMENT_PROVIDER` to `aws` (default), `gke` or `aks` to select the simulated cloud API.
The controller runs its provider logic against the simulator. The agent reports a synthetic Tesla T4.
Two injected journal faults exercise add-first and remove-first in one pool and workflow store.
The runner writes a fault into a node's journal only once the agent on that node says it reads that journal: a journal source starts at the tail, and a node that just joined runs the agent without a journal until the controller labels it.
After each replacement removes a machine, a `KubeNeuronAgentDown` alert for that node goes through the vmalert webhook, and no `agent-down` incident may open: on AWS and GKE it is sent before the runner deletes the Node, and the replacing incident must record it; on AKS it is sent once the delete answered, for a node that no longer exists, and the controller must ignore it.
Each of the two faults is also written on its Node as the EKS node monitoring agent writes it: `AcceleratedHardwareReady=False` with reason `NvidiaXID79Error`.
On AWS and GKE the runner stops the removed machine and deletes its Node only after node health has reported the fault again while the incident verifies the replacement: the incident must record that report and must not count it as a recurrence.
Before each replacement removes a machine, the fault is also written on its Node as the AKS Node Problem Detector writes it, `GPUMissing=True`, and opens a second incident, of class `gpu-lost`: once the replacing incident resolves, the second must end as SUPERSEDED by it, naming the new node, without a person. Each of the two must send a closing notification for the one it sent when it opened, and the recovery report must count one recovery for each replacement.
After the remove-first replacement, a `GpuNvlinkCrcErrors` alert for the node whose Node is deleted goes through the webhook, as an alert rule with a fifteen-minute window still sends it: the replacing incident must record it, and no `nvlink` incident may open.
In the AWS scenario, three more faults check policy qualification and configuration reload before drain, under Automatic and after a change to Approval.

The AWS scenario follows the order of a live EKS replacement.
In the simulated Auto Scaling group a terminated instance stays a member as `Terminating`, `Terminating:Wait` and `Terminating:Proceed`, and EC2 reports it `shutting-down` until it leaves; the termination activity is in progress until then.
A decrement lowers the desired capacity at once.
After a remove-first termination the group launches the final worker while the old member is still leaving: `Pending`, then `InService`.
`REHEARSAL_AWS_LEAVE` (default `45s`) and `REHEARSAL_AWS_LAUNCH` (default `15s`) set the two delays as Go durations; `0` changes the membership at once.
The removed machine's Node stays, unreachable, while the incident verifies the replacement and, after add-first, after it resolved; node health reads its condition in both states, and neither opens an incident. An incident opened on that machine before it was removed holds while the Node exists and ends as superseded once it is deleted.
In remove-first the final worker's Node joins before the old Node is deleted and advertises its GPU later, as a node does before its device plugin registers.
The GKE scenario keeps the GKE order: the old Node goes first and the final worker joins after.
The AKS scenario follows the order of the live AKS replacements.
The simulated pool answers a grow or a delete only once it has ended, as the SDK's poll does, and shows each step meanwhile: a grow shows the new size and tags at once with the pool `Scaling`, then the new machine; a delete keeps the pool `Updating` with the machine listed until it goes; an update of the tags alone keeps it `Updating` for a step.
The new machine's Node joins while the grow runs, and the old machine and then its Node go while the delete runs: the grow answers `REHEARSAL_AKS_GROW` (default `30s`) after the Node joined, and the delete `REHEARSAL_AKS_DELETE` (default `75s`) after the Node went, as on AKS, where it answered over a minute later.
Node health then has no condition of the old Node to read while the incident verifies, and an agent-down alert for the old node names a node that no longer exists.
In remove-first an agent-down alert for the old node is also sent once the delete is sent and before its machine goes: the incident removing it must record it, marked `removal: unconfirmed`, and no `agent-down` incident may open.
The simulator refuses a request sent while an operation runs on the pool, which no live run sent, and the rehearsal requires none.
The runner takes the cloud's part through files in `REHEARSAL_AKS_GATE`, `aks` on the controller's state volume: the simulator writes `created-<machine>`, the new machine's provider ID, and waits for `joined-<machine>`; it writes `deleted-<machine>` and waits for `gone-<machine>`; and it shows the pool in `pool.json`.
A file named `tags` that holds `fail` fails every update of the pool's tags alone, as a lost update does; one that holds `remove` removes the replacement tags once, as a person does.
The restart cases below keep the simulator answering at once.
`make test-replacement-assertions` checks the rehearsal's assertions against recorded incidents and agent logs without a cluster.
Live AWS, GKE and AKS behavior, physical GPU health and CUDA execution require separate validation.
The runner builds images locally, loads them into kind and never publishes them.
Local image tags default to the kind cluster name. Set `REPLACEMENT_IMAGE_TAG` to override them.
With `BUILD_IMAGES=0` it takes the operator, agent and rehearsal controller images from `OPERATOR_IMAGE`, `AGENT_IMAGE` and `REHEARSAL_CONTROLLER_IMAGE`, local images built before, as CI builds them once per run with `hack/kind-ci-images.sh`, and puts the scenario's settings and the synthetic `nvidia-smi` on top of them.

## Controller restart after remove-first

Run the cases separately, one at a time, with simulated providers only. CI
runs every case in this section and in the next one on every pull request,
next to the three providers' main rehearsal.

```sh
REPLACEMENT_PROVIDER=aws make test-replacement-restart-kind
REPLACEMENT_PROVIDER=aks make test-replacement-restart-kind
REPLACEMENT_PROVIDER=aks RESTART_SCENARIO=identity-changed make test-replacement-restart-kind
REPLACEMENT_PROVIDER=aks RESTART_SCENARIO=lost-grow make test-replacement-restart-kind
REPLACEMENT_PROVIDER=gke RESTART_SCENARIO=lost-resize make test-replacement-restart-kind
REPLACEMENT_PROVIDER=gke RESTART_SCENARIO=lost-delete make test-replacement-restart-kind
```

During remove-first, the simulator records the accepted delete on the rehearsal
volume before the controller receives a response. The runner replaces the
controller pod, reconnects to its API and checks the incident audit against the
original operation. The resolved cases require one delete call, one deletion
and release of the incident's remediation ownership. The AKS identity-change
case reuses the machine name with a different provider ID and requires
NEEDS_HUMAN with the settlement command for that incident.
On AKS, the resolved cases also require one grow, the pool back at its node
count before the grow and no `kubeneuron-replacing` tag. In `lost-grow` the
grow is applied and its answer lost; only the new controller deletes the
machine. In `lost-resize` the GKE resize that sets the pool back is applied
and its answer lost; the new controller sends no second resize and ends the
plan on the pool's final state.
In `lost-delete` the GKE pool is under the cluster autoscaler, which the
simulator plays by adding one instance after each delete (only the rehearsal
build reads `REHEARSAL_GKE_AUTOSCALER`). The first delete finds the worker's
instance already gone, as when its group removed it after the controller's
checks, and is refused: the incident must resolve on the next node without a
person. The delete of that node is applied and its answer lost; the new
controller must read the instance deleted from its group and from Compute
Engine, send no second delete and resolve on the node the autoscaler added.
Set `KIND_ARTIFACTS_DIR` to retain the simulator snapshot and incident audit.

## Controller restart during the add-first delete

```sh
REPLACEMENT_PROVIDER=aks RESTART_SCENARIO=add-first-delete make test-replacement-restart-kind
REPLACEMENT_PROVIDER=aws RESTART_SCENARIO=terminating make test-replacement-restart-kind
```

Once the add-first successor has joined, the simulator applies the delete of
the old machine and never answers it. The runner replaces the controller pod,
then removes the old machine and its Node. The new controller must read from
the pool that the delete was applied, with no second delete and no person:
the incident resolves on the successor, the pool is back at its node count
before the grow, without the `kubeneuron-successor` tag, and the second
incident, which waited for the replacement, ends superseded by it.

In `terminating`, on EKS, the decrement that removes the old instance from its
Auto Scaling group is applied and its answer lost, and the runner replaces the
controller while that instance is still terminating in the group
(`REHEARSAL_AWS_LEAVE` defaults to `2m` here); its Node stays, unreachable. The
new controller must wait until the group shows the instance gone, with no
second decrement and no person: the incident resolves on the successor, and
once the old Node is deleted the second incident ends superseded by it.

## Node deleted by someone else

```sh
REMOVED_OUTSIDE=1 make test-replacement-kind
```

With the AWS simulator only, and an installation that allows one remediation
at a time. The runner deletes a worker's machine and Node, as the cluster
autoscaler or a person would, before a replace step of the incident's own
started. Under Automatic, with remove-first, a disruption budget holds the
drain meanwhile; once Kubernetes collects the pod of the deleted node, the
drain ends and the replace step cannot start. Under Approval, the drain is
approved and the replace step waits for approval. In both cases the incident
records the first read that found no Node, ends as SUPERSEDED at least a
minute later without a person, sends one closing notification and frees its
remediation slot: only then does the first step of the next incident start.
An approve sent for the ended incident's round is refused with HTTP 409. The
recovery report counts both incidents as superseded and none as recovered.
CI runs this case on every pull request, next to the three providers' main
rehearsal.

## A pool tag left by a handed-over add-first

```sh
REPLACEMENT_PROVIDER=aks TAG_SCENARIO=successor-tag-left make test-replacement-kind
REPLACEMENT_PROVIDER=aks TAG_SCENARIO=successor-tag-removed make test-replacement-kind
```

The controller's remove-first deadline is a minute here, and the pool's delays
default to `10s` and `20s`: only the rehearsal build reads
`REHEARSAL_REMOVE_FIRST_DEADLINE`, and it logs the deadline it runs with; the
runner checks that line. The add-first replacement of the worker deletes its
machine, and from then on every update of the pool's tags alone fails: the
`kubeneuron-successor` tag stays, and past the deadline the replacement is left
for an operator, with the successor kept. The controller removes such a tag
when it next reads the pool's tags: for the pools table, in the API and in
`kubeneuronctl pools`, which reads them again ten minutes after it last did, or
for the next replacement in the pool. While the updates fail the tag stays.
In `successor-tag-left` the next replacement in the pool holds before its node
is cordoned and sends one notification, and from its next read the pools table
shows replacement unavailable with `successor-tag-left`. Once a person removes
the tag, the held replacement goes on and resolves. In `successor-tag-removed`
the updates work again and no other replacement runs: at the pools table's next
read the controller removes the tag itself, as the record of the delete and the
pool show the operation finished. The audit trail of the handed-over incident
records `successor-tag-removed`, the incident stays with the operator, and the
pools table shows the pool available again. CI runs both cases on every pull
request, next to the three providers' main rehearsal.

## A pool tag left by a remove-first

```sh
REPLACEMENT_PROVIDER=aks TAG_SCENARIO=replacing-tag-left make test-replacement-kind
```

With the deadline and delays of the cases above, the policy is RemoveFirst from
the start. The remove-first replacement of the worker grows the pool with the
`kubeneuron-replacing` tag and deletes the worker's machine, and from then on
every update of the pool's tags alone fails: the replacement ends with the
machine replaced and the tag not cleared, the tag stays, and the replacement is
left for an operator. The next replacement in the
pool, of the node the grow added, holds before its node is cordoned and sends
one notification, and the pools table, in the API and in `kubeneuronctl pools`,
shows replacement unavailable with `replacing-tag-left`. The controller never
removes this tag itself. The notification names both the tag and the first
incident. A person then removes the tag: the next replacement stays held, its
node not cordoned, because the outcome of the first replacement is not
recorded, and it sends one more notification, naming the first incident. The
person records that outcome with
`kubeneuronctl resolve <id> --cloud-operation-settled`, which resolves the
first incident. The held replacement then goes on by itself, grows the pool
with a tag of its own, deletes the machine and resolves. CI runs this case on
every pull request.

## A new node refused for quota

```sh
REPLACEMENT_PROVIDER=gke CAPACITY_SCENARIO=quota-refused make test-replacement-kind
```

With the GKE simulator only. Every new member of the pool fails as the new node
of the live GKE add-first did: `QUOTA_EXCEEDED`, with the message that names
quota `PREEMPTIBLE_NVIDIA_T4_GPUS` in region `us-central1`; only the rehearsal
build reads `REHEARSAL_GKE_REFUSE`. The add-first replacement of the worker
must withdraw its one request and hand the incident to a person, with the node
neither cordoned nor replaced. The reason names the quota and its region,
`incidents show` and `successor_facts` say that the cloud refused a new node,
the audit records the step as `not started`, and the handover and its
notification say that no step of the incident changed the node and that
KubeNeuron withdrew its request. The refused request leaves GKE's record of the
pool's size one above the pool: the case waits until KubeNeuron has had it set
back, once, and requires the `pool size` line that says so. The command the
handover ends with resolves the incident. A second fault on the node then opens
a new incident, and the policy holds its first step for its `nodeCooldown`
after the refused attempt. CI runs this case on every pull request.

## A metric alert alone

```sh
ALERT_SCENARIO=alert-location make test-replacement-kind
```

The `ecc-dbe` policy runs under the rehearsal's Automatic settings, and a
double-bit ECC alert is sent as vmalert sends it. First the alert opens the
incident and the replacement waits for approval with the reason; the agent
then reports XID 48 for the same GPU, the request is withdrawn with one notice
and the policy replaces the node by add-first, without a person. Then, under
remove-first, the agent reports first and the alert joins its incident: no
approval is asked and the policy replaces the node. Last, an alert that
nothing confirms keeps the step waiting for a person for three minutes, with
no replacement.
