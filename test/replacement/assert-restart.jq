# SPDX-License-Identifier: Apache-2.0
def entries($action): [.audit[] | select(.action == $action)];
.incident.id as $id
| ($scenario == "add-first-delete") as $addfirst
| (if $scenario == "lost-grow" then entries("remove-first-grow-intent")
   elif $scenario == "lost-resize" then entries("remove-first-planned")
   elif $addfirst then entries("add-first-delete-intent")
   else entries("remove-first-delete-intent") end) as $intent
| entries(if $addfirst then "successor-replaced" else "remove-first-delete-confirmed" end) as $confirmed
| entries(if $addfirst then "recover-confirmed-replacement" else "recover-confirmed-delete" end) as $recovered
| entries(if $addfirst then "successor-handed-over" else "remove-first-needs-operator" end) as $held
| (if $scenario == "identity-changed" then $held
   elif $scenario == "lost-resize" then entries("remove-first-restored")
   else $confirmed end) as $end
| ($intent | length) == 1 and ($end | length) == 1
  and ($intent[0].params.operation | type == "string" and length > 0)
  and $end[0].params.operation == $intent[0].params.operation
  and $end[0].id > $intent[0].id
  and all(.audit[]; .action != "approval-approved")
  and (if $scenario == "identity-changed" then
    .incident.state == "NEEDS_HUMAN" and ($confirmed | length) == 0 and ($recovered | length) == 0
    and (.incident.id | type == "string" and length > 0)
    and ($end[0].result | contains("cannot confirm that it is the original one, so the removal was not repeated."))
    and ($end[0].result | contains("kubeneuronctl resolve " + $id + " --cloud-operation-settled --reason"))
  elif $scenario == "lost-resize" then
    .incident.state == "RESOLVED" and ($held | length) == 0
    and ($end[0].result | endswith(": confirmed by the pool's final state, not by the cloud operation"))
  else ($scenario == "resolved" or $scenario == "lost-grow" or $scenario == "lost-delete" or $addfirst) and .incident.state == "RESOLVED" and ($held | length) == 0
    and ($scenario != "lost-grow" or (entries("remove-first-delete-intent") | length) == 0)
    and (($addfirst or $scenario == "lost-delete" | not) or all(.audit[]; .to_state != "NEEDS_HUMAN"))
    and ($recovered | length) == 1 and $recovered[0].id > $confirmed[0].id
    and $recovered[0].actor == "system" and $recovered[0].to_state == "VERIFYING"
  end)
