#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Sourced by run-scenarios.sh once the pool is ready, with TAG_SCENARIO set:
# on AKS, the simulator in the AKS order, the controller's remove-first
# deadline at a minute. The add-first replacement of the worker deletes its
# machine, and from then on every update of the pool's tags alone fails, as
# a lost update does: the kubeneuron-successor tag stays, and past the
# deadline the replacement is left for an operator. In successor-tag-left the
# tag holds the next replacement before its node is cordoned, until a person
# removes it. In successor-tag-removed the updates work again, and the
# controller removes the tag itself: the record of the delete and the pool
# show the operation finished.
: "${worker:?}" "${audit:?}" "${gate:?}" "${gate_host:?}" "${KUBENEURONCTL:?}"
k=(kubectl --context "kind-${CLUSTER_NAME:?}")
case $TAG_SCENARIO in
  successor-tag-left | successor-tag-removed) ;;
  *) echo "Unknown tag scenario" >&2; exit 2 ;;
esac
controller_log() { "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/tag-controller.log"; }
# The controller runs with the deadline of the scenario, not the hour.
controller_log
jq -sRe '[split("\n")[] | fromjson? | select(.msg=="rehearsal deadline")] | length==1 and first.remove_first_deadline=="1m0s"' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
successor=aks-gpu-12345678-vmss000001
final=aks-gpu-12345678-vmss000002
inject "$worker" 124c:3b:00
first=${id:?}
join_created "$successor"
wait_until audit_matches 'any(.audit[];.action=="successor-created")'
successor_id=$(jq -er '.incident.successor.provider_id' "$audit")
test "$successor_id" = "$(gate_read "created-$successor")"
wait_until gate_seen "deleted-$worker"
gate_set tags fail
remove_worker "$worker" "$INITIAL_ID"
gate_open "gone-$worker"
handed_over() {
  api "incidents/$first" >"$audit" &&
    jq -e '.incident.state=="NEEDS_HUMAN" and .incident.successor.outcome=="needs-operator" and (.incident.successor.delete_intent_at|strings|length)>0' "$audit" >/dev/null
}
wait_until handed_over
operation=$(jq -er '.incident.successor.operation' "$audit")
handover="The replacement failed after the old machine of node $worker was deleted. The new node $successor was kept, and pool gpu has the planned number of nodes. Check that the new node is Ready, then run kubeneuronctl resolve $first --cloud-operation-settled --reason \"<what you found>\""
jq -e --arg handover "$handover" '.incident.successor.reason==$handover and any(.audit[]; .to_state=="NEEDS_HUMAN") and all(.audit[]; .action!="successor-tag-removed" and .action!="successor-tag-absent")' "$audit" >/dev/null
gate_read pool.json >"$EVIDENCE_DIR/aks-pool-handed-over.json"
failed=$(jq -er '.tag_updates_failed' "$EVIDENCE_DIR/aks-pool-handed-over.json")
# The controller removes the tag when it next reads the pool's tags: the
# pools table reads the pool in its first pass after the hand-over and then
# every minute while the pool shows the tag, as the next replacement in the
# pool reads them.
tag_removed() {
  api "incidents/$first" >"$audit" &&
    jq -e --arg operation "$operation" 'any(.audit[]; .action=="successor-tag-removed" and .params.pool=="gpu" and .params.operation==$operation) and all(.audit[]; .action!="successor-tag-absent")' "$audit" >/dev/null
}
if [[ $TAG_SCENARIO == successor-tag-removed ]]; then
  # The updates work again, and no other replacement runs in the pool.
  docker exec "$gate_host" rm "$gate/tags"
  wait_until tag_removed
  jq -e '.incident.state=="NEEDS_HUMAN"' "$audit" >/dev/null
  pool_seen '(.tags|has("kubeneuron-successor")|not) and .tags_removed==0 and .refused==0 and .state=="Succeeded"'
  wait_until pool_ready AddFirst
  exit 0
fi
# The next replacement in the pool reads its tags. The controller tries to
# remove the tag and fails: the pool counts the failed update, the log says
# so, and the tag stays. The replacement holds before its node is cordoned
# and tells a person once; KubeNeuron checks again in about a minute, or later when checks for other incidents come first.
audit="$EVIDENCE_DIR/tag-held.json"
inject "$successor" 124d:3b:00
held_id=${id:?}
held() {
  api "incidents/$held_id" >"$audit" &&
    jq -e '(.incident.state|IN("NEEDS_HUMAN", "AWAITING_APPROVAL", "RESOLVED")|not) and all(.audit[]; .action!="cordon") and
      any(.audit[]; .action=="recovery-unavailable" and (.result//""|contains("carries the kubeneuron-successor tag")))' "$audit" >/dev/null
}
wait_until held
# shellcheck disable=SC2016 # $failed is a jq variable
wait_until pool_seen --argjson failed "$failed" '.tag_updates_failed>$failed and .tags["kubeneuron-successor"]!=null'
controller_log
jq -sRe --arg id "$first" '[split("\n")[] | fromjson? | select(.msg=="the tag of a handed-over add-first replacement stays on its pool" and .incident==$id)] | length>0' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
sleep 75
held
tag_left() {
  api pools >"$EVIDENCE_DIR/tag-pools.json" &&
    jq -e 'any(.pools[]; .pool=="gpu" and .replacement_status=="unavailable" and .replacement_reason_code=="successor-tag-left")' "$EVIDENCE_DIR/tag-pools.json" >/dev/null
}
wait_until tag_left
ctl=("$KUBENEURONCTL" --server "${API_URL%/api/v1}")
token=$(sed -n 's/^Authorization: Bearer //p' "$API_HEADER")
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" pools --json >"$EVIDENCE_DIR/tag-pools-cli.json"
jq -e 'any(.pools[]; .pool=="gpu" and .replacement_status=="unavailable" and .replacement_reason_code=="successor-tag-left")' "$EVIDENCE_DIR/tag-pools-cli.json" >/dev/null
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" pools >"$EVIDENCE_DIR/tag-pools-cli.txt"
grep -E '^gpu .*unavailable.*carries the kubeneuron-successor tag' "$EVIDENCE_DIR/tag-pools-cli.txt" >/dev/null
held
test "$("${k[@]}" get node "$successor" -o jsonpath='{.spec.unschedulable}')" != true
controller_log
jq -sRe --arg id "$held_id" '[split("\n")[] | fromjson? | select(.msg=="incident notification" and .incident==$id and .kind=="needs_human")] |
  length==1 and (first.message | contains("carries the kubeneuron-successor tag") and contains("This replacement continues once the tag is gone"))' "$EVIDENCE_DIR/tag-controller.log" >/dev/null
pool_seen '.tags["kubeneuron-successor"]!=null and .tags_removed==0'
left_tag=$(jq -er '.tags["kubeneuron-successor"]' "$EVIDENCE_DIR/aks-pool.json")
api "incidents/$first" | jq -e '.incident.state=="NEEDS_HUMAN" and all(.audit[]; .action!="successor-tag-removed" and .action!="successor-tag-absent")' >/dev/null
# A person removes the tag, and the replacement goes on: its grow can tag the
# pool again before the runner reads it.
gate_set tags remove
# shellcheck disable=SC2016 # $left is a jq variable
wait_until pool_seen --arg left "$left_tag" '.tags_removed==1 and .tags["kubeneuron-successor"]!=$left'
join_created "$final"
wait_until audit_matches 'any(.audit[];.action=="successor-created")'
# The pools table no longer shows the tag the person removed.
tag_gone() {
  api pools >"$EVIDENCE_DIR/tag-pools-after.json" &&
    jq -e 'any(.pools[]; .pool=="gpu" and .replacement_reason_code!="successor-tag-left")' "$EVIDENCE_DIR/tag-pools-after.json" >/dev/null
}
wait_until tag_gone
delete_gone "$successor" "$successor_id" 'any(.audit[];.action=="successor-replaced")'
wait_until audit_matches 'any(.audit[];.action=="successor-replaced")'
resolved "$final" successor
pool_seen '.refused==0 and .tags_removed==1 and (.tags|has("kubeneuron-successor")|not)'
# The final check can see the tag already gone if it races the manual clear.
# Only a removal attributed to the controller would be wrong here.
api "incidents/$first" | jq -e '.incident.state=="NEEDS_HUMAN" and all(.audit[]; .action!="successor-tag-removed")' >/dev/null
