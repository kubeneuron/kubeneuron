# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash disable=SC2154 # k comes from run-scenarios.sh
# rehearsal_state prints, to stderr, what a failed wait needs to name its
# cause without the job's artifacts: the incidents the controller holds and
# the last 30 lines of the controller and of each agent, with its node.
# Sourced by run-scenarios.sh; needs k and api from there.
rehearsal_state() {
  {
    echo "--- incidents"
    api incidents | jq -r '.[] | "\(.id) \(.state) \(.class) \(.target.node // "-")"' || echo "(the incident list could not be read)"
    echo "--- controller, last 30 lines"
    "${k[@]}" -n rehearsal logs deploy/rehearsal-controller --all-containers --tail=30 || true
    local pod node
    while read -r pod node; do
      echo "--- agent $pod on $node, last 30 lines"
      "${k[@]}" -n rehearsal logs "$pod" --all-containers --tail=30 || true
    done < <("${k[@]}" -n rehearsal get pods -l kubeneuron.io/agent=true -o jsonpath='{range .items[*]}{.metadata.name} {.spec.nodeName}{"\n"}{end}' || true)
    echo "---"
  } >&2
}
