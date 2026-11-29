#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# hack/kind-pod-logs.sh and rehearsal_state (state.sh) against a fake
# kubectl and API: the file per Pod and the previous run of a restarted one,
# a cluster that cannot be read, and the state a timed-out wait prints.
# No cluster; a second.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf "${work:?}"' EXIT
fail() { echo "diagnostics test FAIL: $*" >&2; exit 1; }
cat >"$work/kubectl" <<'FAKE'
#!/usr/bin/env bash
args=" $* "
case $args in
  *" get pods --all-namespaces "*)
    [[ -z ${FAKE_DOWN:-} ]] || { echo "connection refused" >&2; exit 1; }
    echo '{"items":[
      {"metadata":{"namespace":"rehearsal","name":"rehearsal-controller-1"},"status":{"containerStatuses":[{"restartCount":0},{"restartCount":2}]}},
      {"metadata":{"namespace":"other","name":"other-agent-a"},"status":{"containerStatuses":[{"restartCount":0}]}},
      {"metadata":{"namespace":"other","name":"other-agent-b"},"status":{}}]}' ;;
  *" get pods -l kubeneuron.io/agent=true "*) printf 'rehearsal-agent-a node-1\nrehearsal-agent-b node-2\n' ;;
  *" --prefix --previous "*) echo "previous run of $4" ;;
  *" --prefix "*) echo "log of $4" ;;
  *" -n rehearsal logs deploy/rehearsal-controller "*) echo "controller tail" ;;
  *" -n rehearsal logs "*) echo "tail of $6" ;;
  *) echo "unexpected kubectl $*" >&2; exit 1 ;;
esac
FAKE
chmod +x "$work/kubectl"

KUBECTL="$work/kubectl" bash ../../hack/kind-pod-logs.sh "$work/out"
[[ $(cat "$work/out/logs/rehearsal/rehearsal-controller-1.log") == "log of rehearsal-controller-1" ]] || fail "the controller log is missing"
[[ $(cat "$work/out/logs/rehearsal/rehearsal-controller-1.previous.log") == "previous run of rehearsal-controller-1" ]] || fail "the previous run of a restarted Pod is missing"
[[ -f $work/out/logs/other/other-agent-a.log && -f $work/out/logs/other/other-agent-b.log ]] || fail "not every agent Pod has its own file"
[[ ! -e $work/out/logs/other/other-agent-a.previous.log ]] || fail "a Pod that did not restart has a previous log"
FAKE_DOWN=1 KUBECTL="$work/kubectl" bash ../../hack/kind-pod-logs.sh "$work/down" || fail "an unreadable cluster fails the caller"
grep -q "connection refused" "$work/down/logs/error.txt" || fail "an unreadable cluster leaves no reason"

k=("$work/kubectl" --context kind-test)
api() { [[ $1 == incidents ]] && echo '[{"id":"inc-1","state":"VERIFYING","class":"fell-off-bus","target":{"node":"node-1"}},{"id":"inc-2","state":"OPEN","class":"gpu-missing","target":{}}]'; }
# shellcheck source=test/replacement/state.sh
source ./state.sh
got=$(rehearsal_state 2>&1 >/dev/null)
want='--- incidents
inc-1 VERIFYING fell-off-bus node-1
inc-2 OPEN gpu-missing -
--- controller, last 30 lines
controller tail
--- agent rehearsal-agent-a on node-1, last 30 lines
tail of rehearsal-agent-a
--- agent rehearsal-agent-b on node-2, last 30 lines
tail of rehearsal-agent-b
---'
[[ $got == "$want" ]] || fail "rehearsal_state printed:
$got"
api() { return 22; }
got=$(rehearsal_state 2>&1)
grep -q "the incident list could not be read" <<<"$got" || fail "an unreadable incident list stops the state"
echo "diagnostics: OK (a file per Pod, the previous run, an unreadable cluster, the state of a timed-out wait)"
