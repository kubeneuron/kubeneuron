# SPDX-License-Identifier: Apache-2.0
# An add-first replacement whose new node the GKE pool refused for GPU quota
# (quota-refused.sh): the request was withdrawn once, no step acted on the
# node, and the incident, its notification and incidents show say what the cloud
# refused. The request had raised the size GKE has on record, and KubeNeuron had
# GKE set it back to the pool's own size with one write. The incident route leaves the handover's cause out; the
# diagnostics route (.diagnostics) has it. Where a check does not hold, the
# names of those that failed go to stderr.
"The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider." as $why
| .detail.incident as $inc
| .detail.audit as $audit
| "none, the cloud refused a new node in pool gpu (capacity-denied, operation \($inc.successor.operation))" as $successor
| ("No step of this incident cordoned, drained or otherwise changed node \($inc.target.node). KubeNeuron withdrew its request for a new node in pool gpu."
  + " The refused request can leave the size GKE has on record for the node pool above the pool's size. What KubeNeuron does about it is in the pool size line of kubeneuronctl incidents show \($inc.id); the line is not shown when the check found the size already right."
  + " The cloud refused the new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up."
  + " KubeNeuron does not try again for this incident."
  + " Check whether the node needs repair meanwhile, and request an increase of this quota from the cloud provider."
  + " After this incident is closed, a later signal for the node opens a new incident and a new attempt under its policy."
  + " An Automatic policy starts that attempt no sooner than its nodeCooldown after this one."
  + " To close this incident, run: kubeneuronctl resolve \($inc.id)") as $handover
| "recorded with GKE: 1 node per zone" as $size
| [.log | split("\n")[] | fromjson? | select(.msg == "incident notification" and .incident == $inc.id and .kind == "needs_human")] as $sent
| [(.diagnostics.audit // [])[] | select(.action == "quarantine")] as $withCause
| [
  ["state", ($inc.state == "NEEDS_HUMAN")],
  ["outcome", ($inc.successor.outcome == "capacity-denied")],
  ["reason", ($inc.successor.reason == $why)],
  ["successor facts", (.detail.successor_facts == [{label: "successor", text: $successor}, {label: "why", text: $why}, {label: "pool size", text: $size}])],
  ["one request", (([$audit[] | select(.action == "successor-requesting")] | length) == 1)],
  ["one write of the pool size", (([$audit[] | select(.action | startswith("successor-size-")) | .action] | sort) == ["successor-size-intent", "successor-size-set"])],
  ["cordon not started", (any($audit[]; .action == "cordon" and .result == "step-outcome: not started platform.cordon"))],
  ["no unknown outcome", (all($audit[]; .result // "" | startswith("step-outcome: unknown ") | not))],
  ["handover", (any($audit[]; .action == "quarantine" and .to_state == "NEEDS_HUMAN" and .result == $handover))],
  ["cause withheld", (all($audit[]; .action != "quarantine" or (.params.cause == null)))],
  ["cause in the diagnostics", (any($withCause[]; .result == $handover
    and (.params.cause // "" | contains("replacement capacity unavailable"))))],
  ["notification", ($sent | length > 0 and all(.[]; .message == $handover))],
  ["incidents show", (.show | contains("\nsuccessor: \($successor)\n") and contains("\nwhy:       \($why)\n")
    and contains("\npool size: \($size)\n"))],
  ["node uid", ((.uid | type == "string" and length > 0) and .node.metadata.uid == .uid)],
  ["node schedulable", ((.node.spec.unschedulable // false) == false)]
]
| [.[] | select(.[1] != true) | .[0]] as $failed
| if $failed == [] then true else ($failed | "assert-quota-refused.jq: failed: \(join(", "))\n" | stderr) | false end
