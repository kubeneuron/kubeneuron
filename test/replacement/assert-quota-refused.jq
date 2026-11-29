# SPDX-License-Identifier: Apache-2.0
# An add-first replacement whose new node the GKE pool refused for GPU quota
# (quota-refused.sh): the request was withdrawn once, the node is as it was,
# and the incident, its notification and incidents show say what the cloud
# refused.
"The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider." as $why
| .detail.incident as $inc
| .detail.audit as $audit
| "none, the cloud refused a new node in pool gpu (capacity-denied, operation \($inc.successor.operation))" as $successor
| ("Nothing was changed: node \($inc.target.node) still runs and is not cordoned, and KubeNeuron withdrew its request for a new node in pool gpu."
  + " The cloud refused the new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up."
  + " KubeNeuron does not try again for this incident."
  + " Check whether the node needs repair meanwhile, and request an increase of this quota from the cloud provider."
  + " After this incident is closed, a later signal for the node opens a new incident and a new attempt under its policy."
  + " An Automatic policy starts that attempt no sooner than its nodeCooldown after this one."
  + " To close this incident, run: kubeneuronctl resolve \($inc.id)") as $handover
| [.log | split("\n")[] | fromjson? | select(.msg == "incident notification" and .incident == $inc.id and .kind == "needs_human")] as $sent
| $inc.state == "NEEDS_HUMAN"
and $inc.successor.outcome == "capacity-denied"
and $inc.successor.reason == $why
and .detail.successor_facts == [{label: "successor", text: $successor}, {label: "why", text: $why}]
and ([$audit[] | select(.action == "successor-requesting")] | length) == 1
and any($audit[]; .action == "cordon" and .result == "step-outcome: not started platform.cordon")
and all($audit[]; .result // "" | startswith("step-outcome: unknown ") | not)
and any($audit[]; .action == "quarantine" and .to_state == "NEEDS_HUMAN" and .result == $handover
  and (.params.cause // "" | contains("replacement capacity unavailable")))
and ($sent | length > 0 and all(.[]; .message == $handover))
and (.show | contains("\nsuccessor: \($successor)\n") and contains("\nwhy:       \($why)\n"))
and (.uid | type == "string" and length > 0)
and .node.metadata.uid == .uid
and (.node.spec.unschedulable // false) == false
