# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Sourced by run-scenarios.sh with REMOVED_OUTSIDE set: someone else deletes
# the node an incident is about, its machine with it, before a replace step of
# the incident's own started. Under Automatic the incident waits in
# EVALUATING once its drain ended, and under Approval for the approval of its
# replace step. Each must end superseded without a person, send one closing
# notification and free its remediation slot. The installation allows one
# remediation at a time, so the first step of the next incident starts only
# once the incident before it ended. The simulated group keeps the instance,
# so each next node joins on it again.

# incident_is passes when the detail of incident $id, saved to $audit,
# matches the jq filter $1. Waiting for approval is no failure here.
incident_is() {
  api "incidents/$id" >"$audit" || return 1
  if jq -e '.incident.state=="NEEDS_HUMAN"' "$audit" >/dev/null; then
    echo "Unexpected hold for a person: $id; see $audit" >&2; exit 1
  fi
  jq -e "$1" "$audit" >/dev/null
}
step_started() {
  incident_is "any(.audit[]; .action==\"$1\" and ((.result // \"\") | startswith(\"step-start: \")))"
}
parked_at() {
  incident_is ".incident.state==\"AWAITING_APPROVAL\" and any(.audit[]; .action==\"$1\" and .to_state==\"AWAITING_APPROVAL\")"
}
# decide sends decision $1 for approval round $2 of incident $id, writes the
# body of the answer to $3 and prints its HTTP status.
decide() {
  jq -nc --argjson epoch "$2" '{actor: "rehearsal", reason: "the rehearsal decides the parked step", park_epoch: $epoch}' |
    curl -sS --max-time 5 -o "$3" -w '%{http_code}' -H "@$API_HEADER" -H 'Content-Type: application/json' \
      -d @- "$API_URL/incidents/$id/$1"
}
# ended_outside waits until incident $id on node $1 ended. The controller
# must have sent one closing notification for it, and none for a person.
ended_outside() {
  local deadline=$((SECONDS + 360))
  until incident_is '.incident.state=="SUPERSEDED"'; do
    if (( SECONDS >= deadline )); then echo "Timed out waiting for $id to end; see $audit" >&2; return 1; fi
    sleep 2
  done
  "${k[@]}" -n rehearsal logs deploy/rehearsal-controller >"$EVIDENCE_DIR/notifications-$1.log"
  jq -sRe --arg incident "$id" '[split("\n")[] | fromjson? | select(.msg=="incident notification" and .incident==$incident) | .kind] |
    any(.=="opened") and (map(select(.=="resolved")) | length)==1 and all(.!="needs_human")' "$EVIDENCE_DIR/notifications-$1.log" >/dev/null
}
# removed_outside passes when incident $id on node $1, which waited in state
# $2, ended as one whose node someone else deleted.
removed_outside() {
  jq -e --arg node "$1" --arg pool gpu --arg from "$2" -f assert-removed-outside.jq "$audit" >/dev/null
}
policy_published_since() {
  digest=$("${k[@]}" -n rehearsal get cm rehearsal-runtime -o json | jq -er '.data["config-digest"]') &&
    [[ $digest != "$1" ]] && api runtime-config | jq -e --arg digest "$digest" '.source_digest==$digest' >/dev/null
}
# held_evicted passes once the drain of node $1 evicted one of its two held
# pods: the budget holds the other.
held_evicted() {
  "${k[@]}" -n rehearsal get pods -l app=held -o json |
    jq -e --arg node "$1" '[.items[] | select(.spec.nodeName==$node and .metadata.deletionTimestamp==null)] | length==1' >/dev/null
}
policy=gpuremediationpolicy/rehearsal-cloud-fell-off-bus

# Automatic: a disruption budget holds the drain of the worker while its
# machine and Node are deleted. Once the pod of the deleted node is
# collected, the drain ends, and the replace step cannot read the node.
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"replacement":{"strategy":"RemoveFirst"}}}'
wait_until pool_ready mixed
wait_until policy_loaded "strategy: remove-first"
pause=$(docker exec "$worker" crictl images -o json | jq -er '[.images[].repoTags[]? | select(test("/pause:"))] | first')
"${k[@]}" apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: held, namespace: rehearsal}
spec:
  replicas: 2
  selector: {matchLabels: {app: held}}
  template:
    metadata: {labels: {app: held}}
    spec:
      nodeSelector: {kubernetes.io/hostname: $worker}
      containers: [{name: pause, image: "$pause", imagePullPolicy: Never}]
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata: {name: held, namespace: rehearsal}
spec:
  minAvailable: 1
  selector: {matchLabels: {app: held}}
EOF
"${k[@]}" -n rehearsal rollout status deploy/held --timeout=2m
audit="$EVIDENCE_DIR/outside-automatic.json"
inject "$worker" 124c:3b:00
wait_until step_started drain
wait_until held_evicted "$worker"
remove_worker "$worker" "$INITIAL_ID"
ended_outside "$worker"
removed_outside "$worker" EVALUATING

# Approval: the drained node waits for the approval of its replace step.
before=$digest
"${k[@]}" patch "$policy" --type merge -p '{"spec":{"mode":"Approval","automatic":null}}'
wait_until policy_published_since "$before"
second="$CLUSTER_NAME-second"
./join-worker.sh "$second" "$INITIAL_ID"
audit="$EVIDENCE_DIR/outside-approval.json"
inject "$second" 124d:3b:00
wait_until step_started cordon
wait_until parked_at drain
test "$(decide approve "$(jq -er '.incident.approval_epoch' "$audit")" /dev/null)" = 204
wait_until parked_at replace
epoch=$(jq -er '.incident.approval_epoch' "$audit")
incident_is 'any(.audit[]; .action=="drain" and ((.result // "") | startswith("step-outcome: ")))'
remove_worker "$second" "$INITIAL_ID"
ended_outside "$second"
# The approval request no longer applies: an approve sent for its round is
# refused and records nothing.
answer="$EVIDENCE_DIR/outside-approve-after-end.txt"
status=$(decide approve "$epoch" "$answer")
api "incidents/$id" | jq --argjson status "$status" --rawfile body "$answer" '. + {refusal: {status: $status, body: $body}}' >"$audit"
removed_outside "$second" AWAITING_APPROVAL

# The next incident starts its first step: the second one freed its slot.
third="$CLUSTER_NAME-third"
./join-worker.sh "$third" "$INITIAL_ID"
audit="$EVIDENCE_DIR/outside-next.json"
inject "$third" 124e:3b:00
wait_until step_started cordon
api "report/recovery?window=6h" >"$EVIDENCE_DIR/outside-report.json"
jq -e '.superseded==2 and .recovered==0' "$EVIDENCE_DIR/outside-report.json" >/dev/null
