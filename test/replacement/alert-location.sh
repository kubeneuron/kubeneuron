# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Sourced by run-scenarios.sh with its Kubernetes and incident helpers.
#
# A metric alert alone does not let an Automatic policy replace a node.
#  A: an alert opens the incident and the replacement waits for approval;
#     the agent then reports the same fault, the request is withdrawn and the
#     policy replaces the node without a person (add-first).
#  B: the agent reports first and the alert joins: no approval is asked and
#     the policy replaces the node (remove-first).
#  C: an alert that nothing confirms keeps the step waiting for a person.
uuid=GPU-00000000-0000-4000-8000-000000000124
pci=0000:00:1e # the bus address the rehearsal's nvidia-smi reports
park_text="Automatic replacement did not run: only a metric alert reported this fault"
withdrawn_text="is withdrawn: the agent confirmed the fault on node"
ecc=gpuremediationpolicy/rehearsal-cloud-ecc-dbe

loaded_digest() { "${k[@]}" -n rehearsal get cm rehearsal-runtime -o json | jq -er '.data["config-digest"]'; }
# Called indirectly by wait_until.
# shellcheck disable=SC2329
loaded_since() {
  local now
  now=$(loaded_digest) && [[ $now != "$1" ]] && api runtime-config | jq -e --arg digest "$now" '.source_digest==$digest' >/dev/null
}
# The ecc-dbe policy, which metric alerts report, under the rehearsal's
# Automatic settings with replacement strategy $1.
automatic_ecc() {
  local before patch
  before=$(loaded_digest)
  patch=$("${k[@]}" get gpuremediationpolicy/rehearsal-cloud-fell-off-bus -o json |
    jq -c --arg strategy "$1" '{spec: {mode: "Automatic", automatic: .spec.automatic, replacement: {strategy: $strategy}}}')
  "${k[@]}" patch "$ecc" --type=merge -p "$patch"
  wait_until loaded_since "$before"
}
# A double-bit ECC alert for GPU 0 of node $1, sent as vmalert sends it.
send_alert() {
  jq -nc --arg node "$1" --arg uuid "$uuid" '[{labels: {alertname: "GpuDoubleBitEccVolatile", severity: "critical", node: $node, UUID: $uuid, gpu: "0"},
    annotations: {summary: ("Double-bit ECC error on " + $node + " GPU 0")}, startsAt: (now | todate)}]' |
    curl -fsS --max-time 5 -H "@$WEBHOOK_HEADER" -H 'Content-Type: application/json' -d @- "$API_URL/webhooks/vmalert/api/v2/alerts" >/dev/null
}
# The agent reports XID 48, a double-bit ECC error, for the GPU of node $1.
agent_reports() {
  wait_until report_ready "$1"
  wait_until journal_open "$1"
  docker exec "$1" sh -ec 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq; apt-get install -y --no-install-recommends systemd-journal-remote' >/dev/null
  ./inject-xid.sh "$1" "$pci" 48
}
# Called indirectly by wait_until.
# shellcheck disable=SC2329
ecc_incident() {
  api incidents >"$EVIDENCE_DIR/incidents.json" || return 1
  id=$(jq -er --arg node "$1" '[.[]|select(.target.node==$node and .class=="ecc-dbe")] | select(length==1) | first.id' "$EVIDENCE_DIR/incidents.json")
}
# The incident's detail matches $1; NEEDS_HUMAN fails the rehearsal, and so
# does AWAITING_APPROVAL unless $2 is "may-wait".
matches() {
  api "incidents/$id" >"$audit" || return 1
  if jq -e '.incident.state=="NEEDS_HUMAN"' "$audit" >/dev/null ||
    { [[ ${2:-} != may-wait ]] && jq -e '.incident.state=="AWAITING_APPROVAL"' "$audit" >/dev/null; }; then
    echo "Unexpected hold for $id; see $audit" >&2; exit 1
  fi
  jq -e "$1" "$audit" >/dev/null
}
# Called indirectly by wait_until.
# shellcheck disable=SC2329
parked_unconfirmed() {
  matches '.incident.state=="AWAITING_APPROVAL" and any(.audit[]; (.result//"")|contains("'"$park_text"'"))' may-wait
}
# The notifications the controller logged for incident $1.
notifications() {
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller --tail=-1 |
    jq -cR --arg incident "$1" 'fromjson? | select(.incident==$incident and (.msg=="incident notification" or .msg=="approval required"))'
}

automatic_ecc AddFirst

# A: alert, then the agent.
audit="$EVIDENCE_DIR/alert-A.json"
send_alert "$worker"
wait_until ecc_incident "$worker"
a_id=$id
wait_until parked_unconfirmed
cp "$audit" "$EVIDENCE_DIR/alert-A-parked.json"
jq -e 'all(.audit[]; .action!="policy-authorised" and .action!="successor-created") and .decision==null' "$audit" >/dev/null
agent_reports "$worker"
wait_until matches 'any(.audit[]; .action=="approval-withdrawn") and .decision=="withdrawn"' may-wait
cp "$audit" "$EVIDENCE_DIR/alert-A-withdrawn.json"
wait_until matches 'any(.audit[]; .action=="successor-created")' may-wait
successor_id=$(jq -er '.incident.successor.provider_id' "$audit")
test "$successor_id" = aws:///az/i-new
./join-worker.sh "$successor" "$successor_id"
wait_until matches 'any(.audit[]; .action=="successor-replaced")' may-wait
remove_worker "$worker" "$INITIAL_ID"
wait_until matches '.incident.state=="RESOLVED"' may-wait
jq -e --arg text "$withdrawn_text" '
  ([.audit[] | select(.action=="approval-withdrawn")] | length)==1 and
  any(.audit[]; .action=="policy-authorised") and
  all(.audit[]; .action!="approval-approved" and .action!="approval-rejected") and
  (.evidence.fault_location.location=="this-node")' "$audit" >/dev/null
notifications "$a_id" >"$EVIDENCE_DIR/alert-A-notifications.jsonl"
jq -se --arg text "$withdrawn_text" '([.[] | select(.msg=="approval required")] | length)>=1 and
  ([.[] | select((.message//"")|contains($text))] | length)==1' "$EVIDENCE_DIR/alert-A-notifications.jsonl" >/dev/null

# B: the agent, then the alert, under remove-first.
automatic_ecc RemoveFirst
audit="$EVIDENCE_DIR/alert-B.json"
agent_reports "$successor"
wait_until ecc_incident "$successor"
b_id=$id
send_alert "$successor"
wait_until matches '.incident.signals_seen>=2'
wait_until matches 'any(.audit[];.action=="replace" and (.result//""|startswith("terminated the instance behind ")))'
final_id=aws:///az/i-final
JOIN_ADVERTISE=0 ./join-worker.sh "$final" "$final_id"
wait_until matches '.incident.remove_first.phase=="done"'
remove_machine "$successor" "$successor_id"
node_unreachable "$successor"
advertise "$final"
wait_until report_ready "$final"
wait_until matches '.incident.state=="RESOLVED"'
"${k[@]}" delete node "$successor"
api incidents | jq -e --arg node "$successor" '[.[] | select(.target.node==$node and .class=="ecc-dbe")] | length==1' >/dev/null
jq -e 'all(.audit[]; .to_state!="AWAITING_APPROVAL" and .action!="approval-withdrawn") and .decision==null and
  any(.audit[]; .action=="policy-authorised") and .evidence.fault_location.location=="this-node"' "$audit" >/dev/null
notifications "$b_id" >"$EVIDENCE_DIR/alert-B-notifications.jsonl"
jq -se 'all(.[]; .msg!="approval required")' "$EVIDENCE_DIR/alert-B-notifications.jsonl" >/dev/null

# C: an alert alone, for several minutes of reconcile passes.
audit="$EVIDENCE_DIR/alert-C.json"
send_alert "$final"
wait_until ecc_incident "$final"
c_id=$id
wait_until parked_unconfirmed
round=$(jq -er '.incident.approval_epoch' "$audit")
held_until=$((SECONDS + 180))
while ((SECONDS < held_until)); do
  matches '.incident.state=="AWAITING_APPROVAL"' may-wait
  sleep 15
done
matches '.incident.state=="AWAITING_APPROVAL"' may-wait
jq -e --argjson round "$round" '.incident.approval_epoch==$round and .decision==null and .incident.successor==null and .incident.remove_first==null and
  all(.audit[]; .action!="policy-authorised" and .action!="approval-withdrawn" and .action!="node-confirmed")' "$audit" >/dev/null
notifications "$c_id" >"$EVIDENCE_DIR/alert-C-notifications.jsonl"
jq -se --arg text "$withdrawn_text" '([.[] | select(.msg=="approval required")] | length)>=1 and
  all(.[]; (.message//"")|contains($text)|not)' "$EVIDENCE_DIR/alert-C-notifications.jsonl" >/dev/null
echo "alert-location: A, B and C passed"
