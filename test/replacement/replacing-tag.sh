#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Sourced by run-scenarios.sh once the pool is ready, with TAG_SCENARIO set to
# replacing-tag-left: on AKS, the simulator in the AKS order, the controller's
# remove-first deadline at a minute. The remove-first replacement of the
# worker grows the pool, with the kubeneuron-replacing tag, and deletes the
# worker's machine. From then on every update of the pool's tags alone fails,
# as a lost update does: the replacement fails on clearing the tag, the tag
# stays, and the replacement is left for an operator. The tag holds the next replacement in the pool
# before its node is cordoned, and so does the replacement left for an
# operator until its outcome is recorded. A person removes the tag: the next
# replacement stays held, its node not cordoned. The person then records the
# outcome, and the held replacement goes on by itself and resolves.
: "${worker:?}" "${gate:?}" "${gate_host:?}" "${KUBENEURONCTL:?}" "${replace_answered:?}"
k=(kubectl --context "kind-${CLUSTER_NAME:?}")
controller_log() { "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/tag-controller.log"; }
# The controller runs with the deadline of the scenario, not the hour.
controller_log
jq -sRe '[split("\n")[] | fromjson? | select(.msg=="rehearsal deadline")] | length==1 and first.remove_first_deadline=="1m0s"' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
"${k[@]}" patch gpuremediationpolicy rehearsal-cloud-fell-off-bus --type merge -p '{"spec":{"replacement":{"strategy":"RemoveFirst"}}}'
wait_until pool_ready mixed
wait_until policy_loaded "strategy: remove-first"
grown=aks-gpu-12345678-vmss000001
final=aks-gpu-12345678-vmss000002
audit="$EVIDENCE_DIR/replacing-first.json"
inject "$worker" 124c:3b:00
first=${id:?}
wait_until audit_matches 'any(.audit[]; .action=="cordon")'
# The pool grows first, with the tag; the new Node joins while the grow runs.
join_created "$grown"
grown_id=$(gate_read "created-$grown")
wait_until pool_seen '.tags["kubeneuron-replacing"]!=null'
replacing=$(jq -er '.tags["kubeneuron-replacing"]' "$EVIDENCE_DIR/aks-pool.json")
# The delete of the worker's machine runs; the tag update after it is lost.
wait_until gate_seen "deleted-$worker"
gate_set tags fail
remove_worker "$worker" "$INITIAL_ID"
gate_open "gone-$worker"
handed_over() {
  api "incidents/$first" >"$audit" &&
    jq -e '.incident.state=="NEEDS_HUMAN" and .incident.remove_first.outcome=="needs-operator" and
      any(.audit[]; .action=="remove-first-needs-operator" and (.result//""|contains("could not confirm that it cleared the kubeneuron-replacing tag")))' "$audit" >/dev/null
}
wait_until handed_over
gate_read pool.json >"$EVIDENCE_DIR/aks-pool-handed-over.json"
# shellcheck disable=SC2016 # $tag is a jq variable
jq -e --arg tag "$replacing" '.tags["kubeneuron-replacing"]==$tag and .tag_updates_failed>0 and .count==1' "$EVIDENCE_DIR/aks-pool-handed-over.json" >/dev/null
failed=$(jq -er '.tag_updates_failed' "$EVIDENCE_DIR/aks-pool-handed-over.json")
# The next replacement in the pool reads its tags. The tag is the remove-first
# replacement's that ended without removing it, and that replacement waits for
# an operator: the next one holds before its node is cordoned and tells a
# person once that it continues once the tag is gone and the outcome is
# recorded; KubeNeuron checks again every minute.
audit="$EVIDENCE_DIR/replacing-held.json"
inject "$grown" 124d:3b:00
held_id=${id:?}
held() {
  api "incidents/$held_id" >"$audit" &&
    jq -e '(.incident.state|IN("NEEDS_HUMAN", "AWAITING_APPROVAL", "RESOLVED")|not) and all(.audit[]; .action!="cordon") and
      any(.audit[]; .action=="recovery-unavailable" and (.result//""|contains("carries the kubeneuron-replacing tag")))' "$audit" >/dev/null
}
wait_until held
tag_left() {
  api pools >"$EVIDENCE_DIR/tag-pools.json" &&
    jq -e 'any(.pools[]; .pool=="gpu" and .replacement_status=="unavailable" and .replacement_reason_code=="replacing-tag-left")' "$EVIDENCE_DIR/tag-pools.json" >/dev/null
}
wait_until tag_left
sleep 75
held
ctl=("$KUBENEURONCTL" --server "${API_URL%/api/v1}")
token=$(sed -n 's/^Authorization: Bearer //p' "$API_HEADER")
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" pools --json >"$EVIDENCE_DIR/tag-pools-cli.json"
jq -e 'any(.pools[]; .pool=="gpu" and .replacement_status=="unavailable" and .replacement_reason_code=="replacing-tag-left")' "$EVIDENCE_DIR/tag-pools-cli.json" >/dev/null
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" pools >"$EVIDENCE_DIR/tag-pools-cli.txt"
grep -E '^gpu .*unavailable.*carries the kubeneuron-replacing tag' "$EVIDENCE_DIR/tag-pools-cli.txt" >/dev/null
test "$("${k[@]}" get node "$grown" -o jsonpath='{.spec.unschedulable}')" != true
controller_log
# shellcheck disable=SC2016 # $id and $first are jq variables
jq -sRe --arg id "$held_id" --arg first "$first" '[split("\n")[] | fromjson? | select(.msg=="incident notification" and .incident==$id and .kind=="needs_human")] |
  length==1 and (first.message | contains("carries the kubeneuron-replacing tag") and
    contains("This replacement continues once the tag is gone and the outcome of incident \($first) is recorded with kubeneuronctl resolve"))' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
# shellcheck disable=SC2016 # $tag and $failed are jq variables
pool_seen --arg tag "$replacing" --argjson failed "$failed" '.tags["kubeneuron-replacing"]==$tag and .tags_removed==0 and .tag_updates_failed>=$failed'
api "incidents/$first" | jq -e '.incident.state=="NEEDS_HUMAN"' >/dev/null
# A person removes the tag. The replacement left for an operator has no
# recorded outcome, so the next replacement stays held before its node is
# cordoned, now on the pool waiting for an operator, and tells a person once
# more, naming the incident to record.
gate_set tags remove
wait_until pool_seen '.tags_removed==1'
held_by_record() {
  api "incidents/$held_id" >"$audit" &&
    jq -e --arg first "$first" '(.incident.state|IN("NEEDS_HUMAN", "AWAITING_APPROVAL", "RESOLVED")|not) and all(.audit[]; .action!="cordon") and
      any(.audit[]; .action=="recovery-unavailable" and (.result//""|contains("node pool gpu waits for an operator after incident \($first)")))' "$audit" >/dev/null
}
wait_until held_by_record
sleep 75
held_by_record
test "$("${k[@]}" get node "$grown" -o jsonpath='{.spec.unschedulable}')" != true
controller_log
# shellcheck disable=SC2016 # $id and $first are jq variables
jq -sRe --arg id "$held_id" --arg first "$first" '[split("\n")[] | fromjson? | select(.msg=="incident notification" and .incident==$id and .kind=="needs_human")] |
  length==2 and (last.message | contains("node pool gpu waits for an operator after incident \($first)") and
    contains("This replacement continues once that outcome is recorded; KubeNeuron checks again every minute"))' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
# The person records the outcome of the replacement left for an operator, as
# the text asks; the record resolves the first incident. The held replacement
# goes on by itself: it cordons the node, grows the pool with a tag of its own
# and deletes the machine.
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" resolve "$first" --cloud-operation-settled --reason "the machine is gone and pool gpu is back to its size" >"$EVIDENCE_DIR/tag-settled-cli.txt"
api "incidents/$first" | jq -e '.incident.state=="RESOLVED" and .incident.remove_first.outcome=="settled-by-operator"' >/dev/null
wait_until audit_matches 'any(.audit[]; .action=="cordon")'
join_created "$final"
delete_gone "$grown" "$grown_id" "$replace_answered"
wait_until diagnostics_matches "$replace_answered"
test "$(jq -er --arg old "$grown" '.audit[] | select(.action=="replacement-instance" and .params.node==$old) | .params.provider_id' "$audit")" = "${INITIAL_ID%/*}/2"
# The pools table no longer shows the tag the person removed.
tag_gone() {
  api pools >"$EVIDENCE_DIR/tag-pools-after.json" &&
    jq -e 'any(.pools[]; .pool=="gpu" and .replacement_reason_code!="replacing-tag-left")' "$EVIDENCE_DIR/tag-pools-after.json" >/dev/null
}
wait_until tag_gone
wait_until report_ready "$final"
resolved "$final" resize-diff
pool_seen '.refused==0 and .tags_removed==1 and (.tags|has("kubeneuron-replacing")|not)'
api "incidents/$first" | jq -e '.incident.state=="RESOLVED" and .incident.remove_first.outcome=="settled-by-operator"' >/dev/null
