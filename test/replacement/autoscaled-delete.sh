# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
# Sourced by run-scenarios.sh with RESTART_SCENARIO=lost-delete on the GKE
# simulator. Its pool is under the cluster autoscaler: KubeNeuron replaces a
# node there remove-first, by deleting its instance, and the simulated
# autoscaler adds one instance after each delete. The first delete finds the
# worker's instance already gone, as when its group removed it after the
# controller's checks: the replacement ends without a person. The second, of
# the node that took its place, is applied and its answer lost, and
# restart-controller.sh replaces the controller.
: "${worker:?}" "${successor:?}" "${final:?}" "${audit:?}"
"${k[@]}" patch gpuremediationpolicy rehearsal-cloud-fell-off-bus --type merge -p '{"spec":{"replacement":{"strategy":"RemoveFirst"}}}'
wait_until pool_ready mixed
wait_until policy_loaded "strategy: remove-first"
inject "$worker" 124c:3b:00
# KubeNeuron sent no delete that took, so the step says the instance was
# already gone, not that it terminated it.
wait_until diagnostics_matches 'any(.audit[]; .action=="remove-first-delete-confirmed") and any(.audit[]; .action=="replace" and (.params["kubeneuron.detail"]//""|startswith("the instance behind ") and contains(" is already gone and KubeNeuron did not delete it")))'
remove_worker "$worker" "$INITIAL_ID"
successor_id="${INITIAL_ID%/*}/$successor"
./join-worker.sh "$successor" "$successor_id"
wait_until report_ready "$successor"
resolved "$successor" pool
jq -e 'all(.audit[]; .to_state != "NEEDS_HUMAN") and ([.audit[] | select(.action=="remove-first-delete-intent")] | length)==1' "$audit" >/dev/null
audit="$EVIDENCE_DIR/B.json"
second_audit="$EVIDENCE_DIR/B-second.json"
inject "$successor" 124d:3b:00
# shellcheck source=test/replacement/restart-controller.sh
source ./restart-controller.sh
