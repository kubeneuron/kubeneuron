# SPDX-License-Identifier: Apache-2.0
# An incident whose node someone else deleted, the machine with it, before a
# replace step of its own started. $node is its node, $pool the node's pool
# and $from the state it waited in. A live read that found no Node is
# recorded once, and a read at least a minute later ends the incident
# superseded, without a person, with a text that says KubeNeuron did not
# remove the node. The incident no longer holds its remediation slot. Under
# Approval, .refusal is the answer to an approve sent for its round after it
# ended.
def entries($action): [.audit[] | select(.action == $action)];
def seconds: sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601;
("Node " + $node + " no longer exists and KubeNeuron did not remove it; the cluster autoscaler, the cloud provider or a person may have. This incident ends without a recovery"
  + (if $from == "AWAITING_APPROVAL" then ", and its approval request no longer applies" else "" end)
  + "; KubeNeuron did not replace the node, so check that pool " + $pool + " has the capacity you need") as $ended
| entries("node-not-found") as $first
| entries("node-removed-outside") as $end
| .incident.state == "SUPERSEDED"
and (.incident.remediation_slot_held // false) == false
and ($first | length) == 1 and ($end | length) == 1
and $first[0].result == ("KubeNeuron found no Node " + $node + ". If it is still missing a minute from now, this incident ends: the node was removed outside KubeNeuron")
and $first[0].params.pool == $pool
and $end[0].id > $first[0].id
and ($end[0].time | seconds) - ($first[0].time | seconds) >= 60
and $end[0].actor == "system" and $end[0].from_state == $from and $end[0].to_state == "SUPERSEDED"
and $end[0].result == $ended and $end[0].params.pool == $pool
and all(.audit[]; .to_state != "NEEDS_HUMAN" and .action != "node-found")
# Nothing of its own reached the cloud: no replace step started, no
# remove-first plan was made.
and all(.audit[]; .action != "replace" or ((.result // "") | startswith("step-start: ") | not))
and (entries("remove-first-planned") | length) == 0
# The approval request no longer applies: the approve is refused, and no
# decision is recorded once the Node was found missing.
and (if $from == "AWAITING_APPROVAL" then
  .refusal == {status: 409, body: ("incident " + .incident.id + " is in state SUPERSEDED, not awaiting approval\n")}
  and all(entries("approval-approved")[]; .id < $first[0].id)
else true end)
