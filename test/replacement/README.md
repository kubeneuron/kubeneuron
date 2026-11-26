# Node replacement rehearsal

Run `make test-replacement-kind` with Docker, kind, kubectl, Go and jq.
Set `REPLACEMENT_PROVIDER` to `aws` (default), `gke` or `aks` to select the simulated cloud API.
The controller runs its provider logic against the simulator. The agent reports a synthetic Tesla T4.
Two injected journal faults exercise add-first and remove-first in one pool and workflow store.
After each replacement removes a machine, and before the runner deletes its Node, a `KubeNeuronAgentDown` alert for that node goes through the vmalert webhook: the replacing incident must record it, and no `agent-down` incident may open.
Each of the two faults is also written on its Node as the EKS node monitoring agent writes it: `AcceleratedHardwareReady=False` with reason `NvidiaXID79Error`.
The runner stops the removed machine and deletes its Node only after node health has reported the fault again while the incident verifies the replacement: the incident must record that report and must not count it as a recurrence.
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
The AKS scenario does not yet model a Node that goes before the delete call answers.
`make test-replacement-assertions` checks the reload assertion against recorded incidents without a cluster.
Live AWS, GKE and AKS behavior, physical GPU health and CUDA execution require separate validation.
The runner builds images locally, loads them into kind and never publishes them.
Local image tags default to the kind cluster name. Set `REPLACEMENT_IMAGE_TAG` to override them.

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
