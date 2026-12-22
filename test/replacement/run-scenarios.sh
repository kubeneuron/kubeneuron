#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -Eeuo pipefail
# A check that does not hold ends the run; say which one.
trap 'echo "run-scenarios: ${BASH_SOURCE[0]##*/}:$LINENO failed: $BASH_COMMAND" >&2' ERR
: "${CLUSTER_NAME:?}" "${KUBECONFIG:?}" "${AGENT_IMAGE:?}" "${API_URL:?}" "${API_HEADER:?}" "${WEBHOOK_HEADER:?}" "${EVIDENCE_DIR:?}"
cd "$(dirname "$0")"
mkdir -p "$EVIDENCE_DIR"
k=(kubectl --context "kind-$CLUSTER_NAME")
api() { curl -fsS --max-time 5 -H "@$API_HEADER" "$API_URL/$1"; }
# shellcheck source=test/replacement/state.sh
source ./state.sh
wait_until() {
  local deadline=$((SECONDS + 240))
  until "$@"; do
    if (( SECONDS >= deadline )); then echo "Timed out waiting for $*" >&2; rehearsal_state; return 1; fi
    sleep 2
  done
}
pool_ready() {
  api pools | jq -e --arg order "$1" 'any(.pools[]; .pool=="gpu" and .accelerator_nodes==1 and .replacement_policy==$order and .replacement_status=="available")' >/dev/null
}
report_ready() {
  api "nodes/$1/accelerators" >"$EVIDENCE_DIR/$1-report.json" &&
    jq -e 'any(.[]; .vendor=="nvidia" and .readiness=="degraded" and (.devices|length)==1 and (.devices[0].driver_healthy_at|strings|length)>0)' "$EVIDENCE_DIR/$1-report.json" >/dev/null
}
# journal_open passes once the agent on node $1 reads the journal that
# inject-xid.sh writes to. A node that just joined first runs the agent
# without a journal, which reports all the same; the journal agent replaces
# it once the controller labels the node. A journal source starts at the
# tail and never reads an entry written before it opened.
journal_open() {
  local pod
  pod=$("${k[@]}" -n rehearsal get pods -l app.kubernetes.io/component=agent-detect-journal-run \
    --field-selector "spec.nodeName=$1,status.phase=Running" -o name) &&
    [[ $pod == pod/* && $pod != *$'\n'* ]] &&
    "${k[@]}" -n rehearsal logs "$pod" | jq -Rne -f journal-open.jq >/dev/null
}
incident_opened() {
  id=$(api incidents | jq -er --arg node "$1" --arg pci "$2" '[.[]|select(.target.node==$node and .class=="fell-off-bus" and .target.pci_addr==$pci)] | select(length==1) | first.id')
}
audit_matches() {
  api "incidents/$id" >"$audit" || return 1
  if jq -e '.incident.state=="NEEDS_HUMAN" or .incident.state=="AWAITING_APPROVAL"' "$audit" >/dev/null; then
    echo "Unexpected hold for $id; see $audit" >&2; exit 1
  fi
  jq -e "$@" "$audit" >/dev/null
}
# The replace step terminated the instance behind the node. What a step
# answered stays in its record's detail, which only the diagnostics route
# shows.
replace_answered='any(.audit[]; .action=="replace" and (.params["kubeneuron.detail"]//""|startswith("terminated the instance behind ")))'
# diagnostics_matches is audit_matches on the incident as the diagnostics
# route shows it.
diagnostics_matches() {
  audit_matches true || return 1
  api "incidents/$id/diagnostics" >"${audit%.json}-diagnostics.json" || return 1
  jq -e "$1" "${audit%.json}-diagnostics.json" >/dev/null
}
# The ordinary incident read precedes the diagnostics read. The delete can
# finish between them, so wait for the instance on the route we read it from.
wait_for_aks_instance() {
  # shellcheck disable=SC2016 # $old is a jq variable
  local instance='.audit[] | select(.action=="replacement-instance" and .params.node==$old) | .params.provider_id'
  wait_until audit_matches --arg old "$1" "$instance"
  final_id=$(jq -er --arg old "$1" "$instance" "$audit")
  test "$final_id" = "${INITIAL_ID%/*}/2"
}
inject() {
  wait_until report_ready "$1"
  wait_until journal_open "$1"
  docker exec "$1" sh -ec 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq; apt-get install -y --no-install-recommends systemd-journal-remote'
  ./inject-xid.sh "$1" "$2"
  wait_until incident_opened "$1" "$2"
}
remove_machine() {
  test "$("${k[@]}" get node "$1" -o jsonpath='{.spec.providerID}')" = "$2"
  test "$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$1")" = "$CLUSTER_NAME"
  docker rm -f -v "$1"
}
remove_worker() {
  remove_machine "$1" "$2"
  "${k[@]}" delete node "$1"
}
resolved() {
  wait_until audit_matches '.incident.state=="RESOLVED"'
  jq -e --arg node "$1" --arg correlation "$2" -f assert-resolution.jq "$audit"
}
# The machine behind node $1 is removed, and vmalert reports its agent down.
# On AWS and GKE its Node is not deleted yet, as the cloud can take minutes,
# and the alert, sent as vmalert does, is recorded on the incident that
# removed the machine. On AKS the Node is gone before the delete answers; the
# managed rule, an agent seen in the last hour and not since, still fires for
# it, and the controller ignores an alert for a node that no longer exists.
removed_machine_alert() {
  if aks_order; then agent_down_alert "$1"; else agent_down_alert "$1" pause; fi
  if aks_order; then
    wait_until agent_down_ignored "$1"
    audit_matches 'all(.audit[]; .params.signal_class != "agent-down" or .params.removal == "unconfirmed")'
  else
    wait_until audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .params.signal_class=="agent-down" and .params.alertname=="KubeNeuronAgentDown")'
  fi
}
# vmalert reports the agent on node $1 down. The rule fires minutes after the
# agent's last registration, and the controller ignores an agent-down alert
# for a node whose agent registered after the alert started. So with $2 set to
# pause, a machine that is still there is paused first, and the alert starts
# more than a second later, after any registration sent before the pause. The
# caller removes the machine after the alert: a pause takes no time, and the
# alert has to reach the incident before its quiet window ends.
agent_down_alert() {
  if [[ ${2:-} == pause ]]; then
    local paused
    docker pause "$1" >/dev/null
    paused=$(date +%s)
    until (( $(date +%s) >= paused + 2 )); do sleep 0.2; done
  fi
  jq -nc --arg node "$1" '[{labels: {alertname: "KubeNeuronAgentDown", severity: "warning", job: "kubeneuron-agent", node: $node},
    annotations: {summary: ("kubeneuron-agent down on " + $node)}, startsAt: (now | todate)}]' |
    curl -fsS --max-time 5 -H "@$WEBHOOK_HEADER" -H 'Content-Type: application/json' -d @- "$API_URL/webhooks/vmalert/api/v2/alerts" >/dev/null
}
# The delete of the machine behind node $1 is sent and the cloud has not
# confirmed it: the machine still runs, and its agent is reported down as it
# goes. The incident removing it records the alert, marked as recorded before
# the confirmation, and no incident opens for it.
unconfirmed_delete_alert() {
  agent_down_alert "$1" pause
  wait_until audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .params.signal_class=="agent-down" and .params.removal=="unconfirmed")'
  audit_matches '.incident.remove_first.phase=="deleting" and (.incident.remove_first.outcome // "")==""'
  api incidents | jq -e --arg node "$1" 'all(.[]; .target.node != $node or .class != "agent-down")' >/dev/null
}
agent_down_ignored() {
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/agent-down-controller.log" &&
    jq -sRe --arg node "$1" '[split("\n")[] | fromjson? | select(.msg=="ignoring an observe-only signal for a node that no longer exists" and .class=="agent-down" and .node==$node)] | length>0' \
      "$EVIDENCE_DIR/agent-down-controller.log" >/dev/null
}
# An alert rule that looks back over a window, NVLink errors of the last
# fifteen minutes for one, still fires for node $1 after its Node is deleted.
# The incident that removed the machine records the alert, while it replaces
# the node and for a while after it ended, and no incident opens for it.
deleted_node_alert() {
  test -z "$("${k[@]}" get node "$1" --ignore-not-found -o name)"
  jq -nc --arg node "$1" '[{labels: {alertname: "GpuNvlinkCrcErrors", severity: "warning", node: $node, gpu: "0"},
    annotations: {summary: ("NVLink CRC errors on " + $node + " GPU 0")}, startsAt: (now | todate)}]' |
    curl -fsS --max-time 5 -H "@$WEBHOOK_HEADER" -H 'Content-Type: application/json' -d @- "$API_URL/webhooks/vmalert/api/v2/alerts" >/dev/null
  wait_until nvlink_taken
  jq -e 'all(.[]; .class != "nvlink")' "$EVIDENCE_DIR/deleted-node-incidents.json" >/dev/null
  audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .params.signal_class=="nvlink" and .params.signal_node=="deleted")'
}
# The controller took the NVLink alert: recorded it, or opened an incident.
nvlink_taken() {
  api incidents >"$EVIDENCE_DIR/deleted-node-incidents.json" || return 1
  jq -e 'any(.[]; .class=="nvlink")' "$EVIDENCE_DIR/deleted-node-incidents.json" >/dev/null ||
    audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .params.signal_class=="nvlink")'
}
# The EKS node monitoring agent writes the injected fault on node $1 as a
# condition. The Node keeps it after the machine is gone, fresh for ten
# minutes after its last heartbeat, until the cloud deletes the Node.
fault_condition() {
  local now
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  "${k[@]}" patch node "$1" --subresource=status --type=strategic -p "$(jq -nc --arg now "$now" '{status: {conditions: [{type: "AcceleratedHardwareReady",
    status: "False", reason: "NvidiaXID79Error", lastHeartbeatTime: $now, lastTransitionTime: $now}]}}')" >/dev/null
}
# On EKS a removed machine's Node stays for minutes: the node lifecycle
# controller marks it unreachable once its kubelet stops reporting, and the
# Node goes only when the cloud deletes it. Mark it at once instead of waiting
# for the grace period.
node_unreachable() {
  local now
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  "${k[@]}" patch node "$1" --subresource=status --type=strategic -p "$(jq -nc --arg now "$now" '{status: {conditions: [{type: "Ready",
    status: "Unknown", reason: "NodeStatusUnknown", message: "Kubelet stopped posting node status.", lastHeartbeatTime: $now, lastTransitionTime: $now}]}}')" >/dev/null
}
# The node's device plugin registers its GPU.
advertise() {
  "${k[@]}" patch node "$1" --subresource=status --type=merge -p '{"status":{"capacity":{"nvidia.com/gpu":"1"},"allocatable":{"nvidia.com/gpu":"1"}}}'
}
eks_order() { [[ ${REPLACEMENT_PROVIDER:-aws} == aws ]]; }
# On AKS, outside the restart cases, the simulated pool answers in the order
# the live AKS runs showed (run.sh sets AKS_ORDER=1). It shows each change in
# the gate directory on the controller's state volume and waits there for the
# runner: for the Node of a machine it created to join, for the Node of one it
# deleted to go. See README.md.
aks_order() { [[ ${AKS_ORDER:-0} == 1 ]]; }
gate_locate() {
  local selector pod claim pv
  selector=$("${k[@]}" -n rehearsal get deploy rehearsal-controller -o json |
    jq -er '.spec.selector.matchLabels | to_entries | map(.key + "=" + .value) | join(",")')
  pod=$("${k[@]}" -n rehearsal get pod -l "$selector" -o json | jq -er '.items | select(length==1) | first')
  gate_host=$(jq -er '.spec.nodeName' <<<"$pod")
  claim=$(jq -er '.spec.volumes[]|select(.name=="state").persistentVolumeClaim.claimName' <<<"$pod")
  pv=$("${k[@]}" -n rehearsal get pvc "$claim" -o jsonpath='{.spec.volumeName}')
  gate=$("${k[@]}" get pv "$pv" -o json | jq -er '.spec.hostPath.path // .spec.local.path')/aks
}
gate_seen() { docker exec "$gate_host" test -e "$gate/$1"; }
gate_read() { docker exec "$gate_host" cat "$gate/$1"; }
gate_open() { docker exec "$gate_host" touch "$gate/$1"; }
# The simulator reads the file named $1 on every call; it is replaced whole.
gate_set() { docker exec "$gate_host" sh -c 'printf %s "$2" >"$1.new" && mv "$1.new" "$1"' sh "$gate/$1" "$2"; }
pool_seen() { gate_read pool.json >"$EVIDENCE_DIR/aks-pool.json" && jq -e "$@" "$EVIDENCE_DIR/aks-pool.json" >/dev/null; }
# The pool lists the machine it grows by, and its Node $1 joins while the grow
# runs: the grow answers only later.
join_created() {
  wait_until gate_seen "created-$1"
  ./join-worker.sh "$1" "$(gate_read "created-$1")"
  gate_open "joined-$1"
}
# The machine behind Node $1, provider ID $2, goes and then its Node, while the
# delete runs: the incident, as the diagnostics route shows it, must not
# record the jq condition $3, the delete's answer, before the Node is gone.
# With $4 set to alert, its agent is reported down first.
delete_gone() {
  wait_until gate_seen "deleted-$1"
  if [[ ${4:-} == alert ]]; then unconfirmed_delete_alert "$1"; fi
  remove_worker "$1" "$2"
  local diagnostics=${audit%.json}-diagnostics.json
  api "incidents/$id/diagnostics" >"$diagnostics"
  if jq -e "$3" "$diagnostics" >/dev/null; then echo "The delete of $1 answered before its Node went; see $diagnostics" >&2; exit 1; fi
  gate_open "gone-$1"
}
# Node health reads the condition again while the incident verifies the
# replacement. The replacing incident records it, and it is no recurrence.
removed_machine_fault() {
  wait_until audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .from_state=="VERIFYING" and .params.signal_source=="node-health" and .params.signal_class=="fell-off-bus")'
}
# The fault is also reported as a lost GPU, as the AKS Node Problem Detector
# writes it on node $1: a second incident, of another class, opens on the node
# the first one replaces.
gpu_missing() {
  local now
  now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  "${k[@]}" patch node "$1" --subresource=status --type=strategic -p "$(jq -nc --arg now "$now" '{status: {conditions: [{type: "GPUMissing",
    status: "True", reason: "GPUMissing", lastHeartbeatTime: $now, lastTransitionTime: $now}]}}')" >/dev/null
  wait_until second_opened "$1"
}
second_opened() {
  second=$(api incidents | jq -er --arg node "$1" '[.[]|select(.target.node==$node and .class=="gpu-lost")] | select(length==1) | first.id')
}
# The second incident never holds for a person. $owner is the incident that
# replaces its node.
second_matches() {
  api "incidents/$second" >"$second_audit" || return 1
  if jq -e '.incident.state=="NEEDS_HUMAN" or .incident.state=="AWAITING_APPROVAL"' "$second_audit" >/dev/null; then
    echo "Unexpected hold for $second; see $second_audit" >&2; exit 1
  fi
  jq -e --arg owner "$id" "$1" "$second_audit" >/dev/null
}
# Once the incident that replaced its machine resolved, the second incident
# ends superseded by it and names node $1, the node that took its place. Each
# of the two closes the notification it sent when it opened, and the report
# counts one recovery for each of the $2 replacements so far.
superseded() {
  wait_until second_matches '.incident.state=="SUPERSEDED"'
  jq -e --arg owner "$id" --arg node "$1" 'any(.audit[]; .action=="machine-replaced-by-incident" and .params.owner_id==$owner and .params.replacement_node==$node)' "$second_audit" >/dev/null
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/notifications-$2.log"
  jq -sRe --arg owner "$id" --arg second "$second" '[split("\n")[] | fromjson? | select(.msg=="incident notification")] as $sent |
    all($owner, $second; . as $incident | [$sent[] | select(.incident==$incident) | .kind] | any(.=="opened") and any(.=="resolved"))' "$EVIDENCE_DIR/notifications-$2.log" >/dev/null
  api "report/recovery?window=6h" >"$EVIDENCE_DIR/report-$2.json"
  jq -e --argjson n "$2" '.incidents==2*$n and .recovered==$n and .superseded==$n' "$EVIDENCE_DIR/report-$2.json" >/dev/null
}
policy_loaded() {
  digest=$("${k[@]}" -n rehearsal get cm rehearsal-runtime -o json |
    jq -er --arg marker "$1" 'select(.data["policies.yaml"]|contains($marker)) | .data["config-digest"]') || return 1
  api runtime-config | jq -e --arg digest "$digest" '.source_digest==$digest' >/dev/null
}
worker="$CLUSTER_NAME-worker"
successor="$CLUSTER_NAME-successor"
final="$CLUSTER_NAME-final"
audit="$EVIDENCE_DIR/A.json"
if [[ ${RESTART_SCENARIO:-} == lost-delete ]]; then
  # shellcheck source=test/replacement/autoscaled-delete.sh
  source ./autoscaled-delete.sh
  exit 0
fi
wait_until pool_ready AddFirst
wait_until policy_loaded kind-nvidia
initial_uid=$("${k[@]}" get node "$worker" -o jsonpath='{.metadata.uid}')
if [[ -n ${REMOVED_OUTSIDE:-} ]]; then
  # shellcheck source=test/replacement/removed-outside.sh
  source ./removed-outside.sh
  exit 0
fi
if [[ ${CAPACITY_SCENARIO:-} == quota-refused ]]; then
  # shellcheck source=test/replacement/quota-refused.sh
  source ./quota-refused.sh
  exit 0
fi
if aks_order; then gate_locate; fi
if [[ ${TAG_SCENARIO:-} == replacing-tag-left ]]; then
  # shellcheck source=test/replacement/replacing-tag.sh
  source ./replacing-tag.sh
  exit 0
fi
if [[ -n ${TAG_SCENARIO:-} ]]; then
  # shellcheck source=test/replacement/successor-tag.sh
  source ./successor-tag.sh
  exit 0
fi
if [[ ${ALERT_SCENARIO:-} == alert-location ]]; then
  # shellcheck source=test/replacement/alert-location.sh
  source ./alert-location.sh
  exit 0
fi
if [[ ${ZONE_SCENARIO:-} == AnyPoolZone ]]; then
  # shellcheck source=test/replacement/any-pool-zone.sh
  source ./any-pool-zone.sh
  exit 0
fi
if [[ ${ZONE_SCENARIO:-} == SameZone ]]; then
  inject "$worker" 124c:3b:00
  # Called indirectly by wait_until.
  # shellcheck disable=SC2329
  refusal_recorded() {
    api "incidents/$id" >"$audit" &&
      jq -e 'any(.audit[]; (.result // "") | contains("EKS chooses the zone of a new node in this pool"))' "$audit" >/dev/null
  }
  wait_until refusal_recorded
  api pools >"$EVIDENCE_DIR/same-zone-pools.json"
  "${k[@]}" get node "$worker" -o json >"$EVIDENCE_DIR/same-zone-node.json"
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/same-zone-controller.log"
  jq -ne --arg uid "$initial_uid" --slurpfile pool "$EVIDENCE_DIR/same-zone-pools.json" \
    --slurpfile original "$EVIDENCE_DIR/same-zone-node.json" --rawfile log "$EVIDENCE_DIR/same-zone-controller.log" \
    '{pools:$pool[0].pools,node:$original[0],log:$log,uid:$uid}' |
    jq -e -f assert-same-zone.jq
  exit 0
fi
inject "$worker" 124c:3b:00
fault_condition "$worker"
successor_created='(.incident.successor.provider_id | strings | length)>0 and any(.audit[];.action=="successor-created")'
if aks_order; then wait_until gate_seen created-aks-gpu-12345678-vmss000001; else wait_until audit_matches "$successor_created"; fi
second_audit="$EVIDENCE_DIR/A-second.json"
gpu_missing "$worker"
# It waits for the repair the first incident owns: one replacement for both.
# shellcheck disable=SC2016 # $owner is a jq variable
wait_until second_matches 'any(.audit[]; .action=="wait-for-node-repair" and .params.owner_id==$owner)'
if aks_order; then
  # The successor's Node joins while the grow runs, before it answers.
  join_created aks-gpu-12345678-vmss000001
  wait_until audit_matches "$successor_created"
fi
successor_id=$(jq -er '.incident.successor.provider_id' "$audit")
case ${REPLACEMENT_PROVIDER:-aws} in
  aws) test "$successor_id" = aws:///az/i-new ;;
  aks) test "${successor_id##*/}" = 1; successor=aks-gpu-12345678-vmss000001 ;;
  gke) successor=${successor_id##*/} ;;
esac
if aks_order; then
  test "$("${k[@]}" get node "$successor" -o jsonpath='{.spec.providerID}')" = "$successor_id"
else
  ./join-worker.sh "$successor" "$successor_id"
fi
if [[ ${RESTART_SCENARIO:-} == add-first-delete || ${RESTART_SCENARIO:-} == terminating ]]; then
  # shellcheck source=test/replacement/restart-controller.sh
  source ./restart-controller.sh
  exit 0
fi
if aks_order; then delete_gone "$worker" "$INITIAL_ID" 'any(.audit[];.action=="successor-replaced")'; fi
wait_until audit_matches 'any(.audit[];.action=="successor-replaced")'
removed_machine_alert "$worker"
if eks_order; then
  remove_machine "$worker" "$INITIAL_ID"
  # The old Node stays, unreachable, while the incident verifies and after
  # it resolved; node health reads its condition again in both states.
  # The second incident holds while that Node exists and ends with the
  # first once it is deleted.
  node_unreachable "$worker"
  removed_machine_fault
  resolved "$successor" successor
  fault_condition "$worker"
  wait_until audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .from_state=="RESOLVED" and .params.signal_source=="node-health" and .params.signal_class=="fell-off-bus")'
  api incidents | jq -e --arg node "$worker" --arg id "$id" --arg second "$second" 'all(.[]; .target.node != $node or .id == $id or .id == $second)' >/dev/null
  second_matches '.incident.state=="EVALUATING"'
  "${k[@]}" delete node "$worker"
  superseded "$successor" 1
elif aks_order; then
  # The old Node went before the delete answered: node health has no
  # condition of it to read while the incident verifies.
  resolved "$successor" successor
  superseded "$successor" 1
else
  remove_machine "$worker" "$INITIAL_ID"
  removed_machine_fault
  "${k[@]}" delete node "$worker"
  resolved "$successor" successor
  superseded "$successor" 1
fi
deleted_node_alert "$worker"
audit_matches 'any(.audit[]; .action=="replaced-node-signal" and .params.signal_class=="nvlink" and .from_state=="RESOLVED")'
"${k[@]}" patch gpuremediationpolicy rehearsal-cloud-fell-off-bus --type merge -p '{"spec":{"replacement":{"strategy":"RemoveFirst"}}}'
audit="$EVIDENCE_DIR/B.json"
wait_until pool_ready mixed
wait_until policy_loaded "strategy: remove-first"
inject "$successor" 124d:3b:00
if [[ -n ${RESTART_SCENARIO:-} ]]; then
  # shellcheck source=test/replacement/restart-controller.sh
  source ./restart-controller.sh
  exit 0
fi
fault_condition "$successor"
second_audit="$EVIDENCE_DIR/B-second.json"
wait_until audit_matches 'any(.audit[]; .action=="cordon")'
gpu_missing "$successor"
if aks_order; then
  # The pool grows first: the final Node joins before the delete is sent,
  # and the successor's Node goes before the delete answers.
  join_created aks-gpu-12345678-vmss000002
  delete_gone "$successor" "$successor_id" "$replace_answered" alert
fi
if [[ ${REPLACEMENT_PROVIDER:-aws} == gke ]]; then
  wait_until audit_matches '.incident.remove_first.phase=="done" and .incident.remove_first.state.size=="1" and (.incident.remove_first.state.resize_diff|strings|length)>0 and any(.audit[];.action=="remove-first-planned")'
  final_id=$(jq -er '.incident.remove_first.state.resize_diff' "$audit")
  final=${final_id##*/}
  test "$final" = "$worker"
  correlation=resize-diff
else
  wait_until diagnostics_matches "$replace_answered"
  if [[ ${REPLACEMENT_PROVIDER:-aws} == aks ]]; then
    wait_for_aks_instance "$successor"
    final=aks-gpu-12345678-vmss000002
    correlation=resize-diff
  else
    final_id=aws:///az/i-final
    correlation=pool
  fi
fi
if eks_order; then
  # On EKS the group launches the final worker while the old one is still
  # terminating, and its Node joins before the old Node is deleted. It
  # advertises its GPU only later, so the incident verifies meanwhile.
  JOIN_ADVERTISE=0 ./join-worker.sh "$final" "$final_id"
fi
wait_until audit_matches '.incident.remove_first.phase=="done"'
removed_machine_alert "$successor"
if eks_order; then
  remove_machine "$successor" "$successor_id"
  node_unreachable "$successor"
  removed_machine_fault
  advertise "$final"
  wait_until report_ready "$final"
  resolved "$final" "$correlation"
  second_matches '.incident.state=="EVALUATING"'
  "${k[@]}" delete node "$successor"
  superseded "$final" 2
  deleted_node_alert "$successor"
elif aks_order; then
  deleted_node_alert "$successor"
  wait_until report_ready "$final"
  resolved "$final" "$correlation"
  superseded "$final" 2
else
  remove_machine "$successor" "$successor_id"
  removed_machine_fault
  "${k[@]}" delete node "$successor"
  deleted_node_alert "$successor"
  ./join-worker.sh "$final" "$final_id"
  wait_until report_ready "$final"
  resolved "$final" "$correlation"
  superseded "$final" 2
fi
# Each replacement is one incident: no alert opened one of its own.
api incidents | jq -e 'all(.[]; .class != "agent-down" and .class != "nvlink")' >/dev/null
if [[ ${REPLACEMENT_PROVIDER:-aws} == gke ]]; then
  final_uid=$("${k[@]}" get node "$final" -o jsonpath='{.metadata.uid}')
  test "$final_uid" != "$initial_uid"
  jq -e --arg uid "$final_uid" 'any(.audit[];.action=="resolve" and .params.replacement_node_uid==$uid)' "$audit"
  exit 0
fi

if [[ ${REPLACEMENT_PROVIDER:-aws} == aks ]]; then
  audit="$EVIDENCE_DIR/arm-hold.json"
  inject "$final" 124e:3b:00
  wait_until audit_matches 'any(.audit[]; .action=="provider-recovery-unavailable" and (.result|contains("AuthorizationFailed")))'
  jq -e '[.audit[] | select(.action=="provider-recovery-unavailable") | .result] |
    all(.[]; (contains("management.azure.com") or contains("/subscriptions/")) | not)' "$audit"
  jq -e 'all(.audit[]; .action!="policy-authorised" and .action!="approval-approved")' "$audit"
  # No request reached the pool while an operation ran on it, and the tags
  # were never touched from outside.
  if aks_order; then pool_seen '.refused==0 and .tag_updates_failed==0 and .tags_removed==0'; fi
  exit 0
fi

# A policy that names a missing profile must park a real incident before acting.
policy=gpuremediationpolicy/rehearsal-cloud-fell-off-bus
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"automatic":{"qualifiedProfiles":["kind-missing"]}}}'
"${k[@]}" wait --for=condition=QualifiedProfilesResolved=False "$policy" --timeout=60s
# Policy conditions are published before kubelet projects the new ConfigMap.
# Wait until the controller identifies the exact compilation under test.
wait_until policy_loaded kind-missing
audit="$EVIDENCE_DIR/missing-profile.json"
inject "$final" 124e:3b:00
missing_profile_hold() {
  api "incidents/$id" >"$audit" &&
    jq -e '.incident.state=="AWAITING_APPROVAL" and any(.audit[]; (.result//""|contains("node profile kind-nvidia is not listed in the policy"))) and all(.audit[]; .action!="policy-authorised" and .action!="approval-approved")' "$audit" >/dev/null
}
wait_until missing_profile_hold

# Close the parked fixture incident before exercising a second policy revision.
curl -fsS -H "@$API_HEADER" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: resolve-$id" \
  -d '{"actor":"rehearsal","reason":"Completed the missing-profile assertion"}' \
  "$API_URL/incidents/$id/resolve" >/dev/null
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"automatic":{"qualifiedProfiles":["kind-nvidia","kind-warmup"]}}}'
wait_until policy_loaded kind-warmup
before=$digest
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"automatic":{"qualifiedProfiles":["kind-early-missing"]}}}'
./inject-xid.sh "$final" 124f:3b:00
wait_until incident_opened "$final" 124f:3b:00
audit="$EVIDENCE_DIR/early-xid.json"
wait_until missing_profile_hold
# Held until the reload, then parked for approval: see assert-early-hold.jq.
wait_until policy_loaded kind-early-missing
jq -e --arg before "$before" --arg after "$digest" --arg revision profile -f assert-early-hold.jq "$audit"

# The same early fault after the policy leaves Automatic for Approval with a
# qualified profile: drain waits for a person because the mode says so.
curl -fsS -H "@$API_HEADER" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: resolve-$id" \
  -d '{"actor":"rehearsal","reason":"Completed the early fault assertion"}' \
  "$API_URL/incidents/$id/resolve" >/dev/null
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"automatic":{"qualifiedProfiles":["kind-nvidia","kind-approval"]}}}'
wait_until policy_loaded kind-approval
before=$digest
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"mode":"Approval","automatic":null}}'
./inject-xid.sh "$final" 1250:3b:00
wait_until incident_opened "$final" 1250:3b:00
audit="$EVIDENCE_DIR/early-approval.json"
parked() { api "incidents/$id" >"$audit" && jq -e '.incident.state=="AWAITING_APPROVAL"' "$audit" >/dev/null; }
wait_until parked
published_since() {
  digest=$("${k[@]}" -n rehearsal get cm rehearsal-runtime -o json | jq -er '.data["config-digest"]') &&
    [[ $digest != "$1" ]] && api runtime-config | jq -e --arg digest "$digest" '.source_digest==$digest' >/dev/null
}
wait_until published_since "$before"
# The loaded revision no longer carries the automatic settings.
"${k[@]}" -n rehearsal get cm rehearsal-runtime -o json | jq -e '.data["policies.yaml"] | contains("kind-approval") | not' >/dev/null
jq -e --arg before "$before" --arg after "$digest" --arg revision approval -f assert-early-hold.jq "$audit"
