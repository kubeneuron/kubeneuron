# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Sourced by run-scenarios.sh with its Kubernetes and incident helpers.
: "${worker:?}" "${audit:?}" "${initial_uid:?}" "${KUBENEURONCTL:?}"
ctl=("$KUBENEURONCTL" --server "${API_URL%/api/v1}")
token=$(sed -n 's/^Authorization: Bearer //p' "$API_HEADER")
inject "$worker" 124c:3b:00
# Called indirectly by wait_until.
# shellcheck disable=SC2329
handed_over() {
  api "incidents/$id" >"$audit" && jq -e '.incident.state=="NEEDS_HUMAN"' "$audit" >/dev/null
}
# shellcheck disable=SC2329
notified() {
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/quota-controller.log" &&
    jq -sRe --arg id "$id" 'any(split("\n")[] | fromjson?; .msg=="incident notification" and .incident==$id and .kind=="needs_human")' \
      "$EVIDENCE_DIR/quota-controller.log" >/dev/null
}
# The refused request raised the size GKE has on record. KubeNeuron sets it back
# in passes after the handover, and until then incidents show has another line.
# shellcheck disable=SC2329
pool_size_settled() {
  api "incidents/$id" >"$audit" && jq -e '.incident.successor.pool_size.state | . != "pending" and . != "sending"' "$audit" >/dev/null
}
wait_until handed_over
wait_until notified
wait_until pool_size_settled
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" incidents show "$id" >"$EVIDENCE_DIR/quota-show.txt"
"${k[@]}" get node "$worker" -o json >"$EVIDENCE_DIR/quota-node.json"
api "incidents/$id" >"$audit"
api "incidents/$id/diagnostics" >"$EVIDENCE_DIR/quota-diagnostics.json"
jq -ne --arg uid "$initial_uid" --slurpfile detail "$audit" --slurpfile diagnostics "$EVIDENCE_DIR/quota-diagnostics.json" \
  --slurpfile node "$EVIDENCE_DIR/quota-node.json" \
  --rawfile log "$EVIDENCE_DIR/quota-controller.log" --rawfile show "$EVIDENCE_DIR/quota-show.txt" \
  '{detail:$detail[0],diagnostics:$diagnostics[0],node:$node[0],log:$log,show:$show,uid:$uid}' >"$EVIDENCE_DIR/quota-assert-input.json"
jq -e -f assert-quota-refused.jq "$EVIDENCE_DIR/quota-assert-input.json" >/dev/null
# The command the handover ends with closes the incident.
KUBENEURONCTL_TOKEN=$token "${ctl[@]}" resolve "$id" >"$EVIDENCE_DIR/quota-resolve.txt"
grep -Fq "resolved: $id (resource version " "$EVIDENCE_DIR/quota-resolve.txt"
api "incidents/$id" | jq -e '.incident.state=="RESOLVED"' >/dev/null
# A later fault on the node opens a new incident, and the policy holds its
# attempt until its nodeCooldown after the refused one has passed. It is
# reported for another GPU address: the agent drops a repeat of the same
# fault within minutes.
first=$id
audit="$EVIDENCE_DIR/A-later.json"
./inject-xid.sh "$worker" 124e:3b:00
wait_until incident_opened "$worker" 124e:3b:00
test "$id" != "$first"
wait_until audit_matches 'any(.audit[]; .action=="recovery-held" and .result=="cordon held by policy rehearsal-cloud-fell-off-bus: this policy started a recovery of the node less than 6h0m0s ago")'
audit_matches '.incident.state=="EVALUATING" and all(.audit[]; .action!="successor-requesting" and .action!="cordon")'
"${k[@]}" get node "$worker" -o json | jq -e --arg uid "$initial_uid" '.metadata.uid==$uid and (.spec.unschedulable // false)==false' >/dev/null
