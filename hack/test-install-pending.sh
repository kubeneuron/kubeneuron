#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer's summary says what does not run of what it put on the
# cluster. "✓ KubeNeuron is Ready." comes only when the OTel Collector, the
# metrics store, its rules and Grafana run as well, where the operator runs
# them; it waits 120 seconds for them and no longer. The components that do
# not run by then are named in the headline and in a last block, with the
# scheduler's message for a Pod it cannot place, and the exit status stays 0.
# The same goes for a re-run. Observability that the operator does not run is
# not waited for and not mentioned, but where the operator runs the Collector
# and the store is External, the summary says so if the store is not known to
# accept the metrics. An installation that is not Ready names
# its Pods that cannot be scheduled and fails. A message of a condition or of
# the scheduler is one line of plain text, whatever it holds, and a long one
# is cut at the end of a character, also in the C locale. Runs the installer
# against a kubectl stand-in, without a cluster.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
export STAND_IN=$PWD/hack/install-stand-in.sh
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
# The installation is at generation 2. MODES: the modes of the Collector, the
# store and Grafana, |-separated. NOT_RUNNING: the observability components,
# by the label app.kubernetes.io/component of their Pods, that are not
# available, until the poll RUNNING_AT; EARLIER: those whose condition is
# for the generation before; MESSAGE: the message of the condition of those
# that are not available. UNSCHEDULED: the Pods that the scheduler cannot
# place, a line each as the installer's query prints them. NOT_READY: the
# installation is not Ready. DELIVERY: the status, generation and reason of
# ObservabilityStoreReady of an External store, |-separated; none without it.
# NOT_ROLLED: the jq filter that makes the controller's Deployment, at its
# generation 3, one that has not rolled out. BEHIND: the
# installation has a change that the operator has not reconciled.
condition() { # $1 = type, $2 = status, $3 = generation, $4 = reason, $5 = message: a condition in the status
	jq -n '{type: $ARGS.positional[0], status: $ARGS.positional[1], observedGeneration: ($ARGS.positional[2] | tonumber),
		reason: $ARGS.positional[3], message: $ARGS.positional[4]}' --args "$1" "$2" "$3" "$4" "$5"
}
component() { # $1 = type, $2 = component, $3 = what the operator calls it
	if [[ " ${EARLIER:-} " == *" $2 "* ]]; then
		condition "$1" True 1 Available "the $3 is available"
	elif [[ " ${NOT_RUNNING:-} " == *" $2 "* ]] && ((polls < ${RUNNING_AT:-1000})); then
		condition "$1" False 2 Unavailable "${MESSAGE:-the $3 deployment is not available at its current generation}"
	else
		condition "$1" True 2 Available "the $3 is available"
	fi
}
modes=${MODES-Managed|Managed|Managed}
case " $* " in
" get crd/"*".kubeneuron.io "*) if [[ -z ${CRD_PENDING:-} ]]; then echo True; fi ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
*" get nodes -o name "*) echo node/a ;;
*" get nodes -l "*" -o name "*) echo node/a ;;
*" apply -f - "*|*" create --save-config -f - "*) read_apply >/dev/null ;;
*" rollout status "*) ;;
*"range \$i,\$c := "*) printf 0 ;;
" -n kube-neuron get deployment kubeneuron-controller -o json ")
	# The last read before the installation counts as Ready. After it comes
	# the read of its uid, then the polls for observability.
	[[ -e $T/polls ]] || echo -1 >"$T/polls"
	deployment kubeneuron-controller kube-neuron "${NOT_ROLLED:-.}" ;;
" get kubeneuron kubeneuron -o json ")
	[[ -n ${EXISTING:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io kubeneuron
	polls=0
	if [[ -e $T/polls ]]; then
		polls=$(($(cat "$T/polls") + 1))
		echo "$polls" >"$T/polls"
	fi
	[[ " ${UNREAD_POLLS:-} " != *" $polls "* || ! -e $T/polls ]] || { echo "raw API failure" >&2; exit 1; }
	# CONDITIONS: how the read of the conditions ends that comes after the wait
	# and after the read of the Pods: refused, blank, cut, or absent for an
	# installation that is gone; none for one that has no conditions.
	if [[ -n ${CONDITIONS:-} && -e $T/pods-read ]]; then
		case $CONDITIONS in
		refused) echo "raw API failure" >&2; exit 1 ;;
		blank) exit 0 ;;
		cut) printf '{"metadata":{"name":"'; exit 0 ;;
		absent) not_found kubeneurons.kubeneuron.io kubeneuron ;;
		none) root 'del(.status)'; exit 0 ;;
		esac
	fi
	{
		if [[ -z ${NOT_READY:-} ]]; then
			condition Ready True 2 "" ""
		else
			condition Ready False 2 "" "${READY_MESSAGE:-the agent on node a keeps restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-x7k2p --previous}"
			condition GPUVisibility False 2 "" $'Agents report zero GPUs.\n  See docs/quickstart.md#check-gpu-visibility.'
			condition NotificationChannelsConfigured False 2 "" ""
		fi
		if [[ $modes != *"|External|"* ]]; then
			component ObservabilityStoreReady metrics-store "metrics store"
		elif [[ -n ${DELIVERY:-} ]]; then
			IFS='|' read -r status generation reason <<<"$DELIVERY"
			condition ObservabilityStoreReady "$status" "$generation" "$reason" "what the operator saw"
		fi
		component ObservabilityRulesReady metrics-rules "recording rules evaluator"
		component ObservabilityCollectorReady otel-collector collector
		component ObservabilityGrafanaReady grafana grafana
		condition AlertDetectionConfigured True 2 Configured "the managed vmalert evaluates the alerting rules and sends them to the controller"
	} >"$T/conditions"
	root 'if $behind == "" then . else .metadata.generation = 3 end | .status.conditions = $conditions | ($modes | split("|")) as [$collector, $store, $grafana] |
		.spec.observability = {collector: {mode: $collector}, store: {mode: $store}, grafana: {mode: $grafana}}' \
		--slurpfile conditions "$T/conditions" --arg modes "$modes" --arg behind "${BEHIND:-}" ;;
*" -n kube-neuron get pods -l app.kubernetes.io/name=kube-neuron,app.kubernetes.io/instance=kubeneuron "*)
	[[ " $* " == *" --request-timeout=30s "* ]] || { echo "the read of the Pods has no limit" >>"$T/no-limit"; exit 1; }
	touch "$T/pods-read"
	[[ -z ${UNSCHEDULED:-} ]] || echo "$UNSCHEDULED" ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
# The tokens and passwords that the installer generates carry a mark, so that
# its output can be searched for them.
real_openssl=$(command -v openssl)
cat >"$tmp/bin/openssl" <<MOCK
#!/usr/bin/env bash
[[ \$1 != rand ]] || { echo "generated-secret-\$RANDOM"; exit 0; }
exec "$real_openssl" "\$@"
MOCK
chmod +x "$tmp/bin/openssl"
export T=$tmp

# A message as kubectl's go-template function urlquery prints it: a letter, a
# digit and -_.~ as they are, a space as +, and every other byte as %XX.
urlquery() {
	local LC_ALL=C s=$1 c i n out=""
	for ((i = 0; i < ${#s}; i++)); do
		c=${s:i:1}
		case $c in
		[a-zA-Z0-9_.~-]) out+=$c ;;
		' ') out+=+ ;;
		*) printf -v n %d "'$c"; printf -v c %%%02X $((n & 255)); out+=$c ;;
		esac
	done
	printf '%s' "$out"
}
export -f urlquery

# The installer's sleep moves its clock on instead of waiting: a wait runs its
# whole course at once, and each pause is counted. Once unset, SECONDS no longer
# counts by itself, so a slow machine does not shorten a wait.
sleep() {
	echo "$1" >>"$T/sleeps"
	local seconds=${1%%.*} now=$SECONDS
	unset SECONDS
	SECONDS=$((now + (seconds > 0 ? seconds : 1)))
}
export -f sleep

install() { # the environment sets the cluster
	local status=0
	rm -f "$tmp/polls" "$tmp/sleeps" "$tmp/root" "$tmp/pods-read"
	touch "$tmp/sleeps"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh >"$tmp/out" 2>&1 || status=$?
	[[ ! -e $tmp/no-limit ]] || { cat "$tmp/no-limit" >&2; exit 1; }
	return "$status"
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
# The checks read plain's output with grep ... <(plain): in a pipeline,
# grep -q would leave at its match, sed could still be writing and die of
# SIGPIPE, and pipefail would report that as the check's result.
plain() { sed $'s/\e\\[[0-9;]*m//g' "$tmp/out"; }
pauses() { wc -l <"$tmp/sleeps" | tr -d ' '; }
no_secret() { if grep -Fq generated-secret "$tmp/out"; then fail "the installer printed a generated token or password ($1)"; fi; }

# The lines of the installer's query for the Pods, given as component:name,
# that the scheduler cannot place with the message $1.
unscheduled() {
	local message=$1 pod
	shift
	for pod; do echo "${pod%%:*}|${pod#*:}|$(urlquery "$message")"; done
}
scheduler="0/2 nodes are available: 2 Too many pods. preemption: 0/2 nodes are available: 2 No preemption victims found for incoming pod."
pod_limit='  "Too many pods" means that a node the scheduler considered has reached its Pod limit. See "The operator upgrade stalls or observability Pods stay Pending" in docs/troubleshooting.md.'
meaning="  Detection by the agents and recovery work without them. Until they run, the dashboards and metric alerts that need them are not available."
# shellcheck disable=SC2016
check_later='  To check them again later, run kubectl get kubeneuron kubeneuron -o jsonpath='\''{range .status.conditions[*]}{.type}{"="}{.status}{" "}{.reason}{"\n"}{end}'\'''

# The CRD still has no conditions when its minute is up.
if CRD_PENDING=1 install; then fail "continued without an established CRD"; fi
grep -Fq 'timed out waiting for crd/kubeneurons.kubeneuron.io to become Established' "$tmp/out" || fail "missing CRD timeout"
(( $(pauses) > 0 )) || fail "gave up at the first empty CRD read"

# Everything runs: the summary says Ready, and nothing more is waited for.
install || fail "the installation where everything runs failed"
grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready where everything runs"
if grep -Fq -e WARNING -e "waiting up to" "$tmp/out"; then fail "the installation where everything runs has a warning or a wait"; fi
[[ $(pauses) == 0 ]] || fail "the installer paused $(pauses) times where everything runs"
grep -Fq "  Metrics       the state of the store, Grafana and metric-alert detection" "$tmp/out" || fail "no state of the metrics in the summary"
no_secret "everything runs"

# The observability components that run late are waited for, at most 120
# seconds, polled every 5.
RUNNING_AT=3 NOT_RUNNING="grafana metrics-store" install || fail "the installation where observability runs late failed"
grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready once observability runs"
grep -Fq "waiting up to 120 seconds for: Grafana, metrics store" "$tmp/out" || fail "the wait for observability is not said"
[[ $(sort -u "$tmp/sleeps") == 5 && $(pauses) == 2 ]] || fail "the installer paused $(pauses) times, not twice for 5 seconds, for observability that runs at the third poll"
if grep -Fq WARNING "$tmp/out"; then fail "a warning for observability that runs"; fi

# Grafana and the metrics store cannot be scheduled: the summary says Ready
# for the core only, and the last block says what does not run and why, with
# the scheduler's message, and ends with the command to check them again.
pending() {
	NOT_RUNNING="grafana metrics-store" UNSCHEDULED=$(unscheduled "$scheduler" \
		grafana:kubeneuron-grafana-5d8f7c9b4-abcde metrics-store:kubeneuron-metrics-store-6c9d8-fghij) install
}
pending || fail "the installation where observability cannot be scheduled ended with an error"
grep -Fqx "KubeNeuron is Ready; metrics are not: Grafana, metrics store." <(plain) || fail "the headline does not name what does not run"
if grep -Fq "✓" "$tmp/out"; then fail "a check mark where observability does not run"; fi
[[ $(pauses) == 24 && $(sort -u "$tmp/sleeps") == 5 ]] || fail "the installer paused $(pauses) times, not 24 times for 5 seconds"
block="WARNING: These observability components are not running yet:
  Grafana          cannot be scheduled: $scheduler
  metrics store    cannot be scheduled: $scheduler
$meaning
$pod_limit
  To see why a Pod is not scheduled, run kubectl -n kube-neuron describe pod kubeneuron-grafana-5d8f7c9b4-abcde
$check_later"
[[ $(plain | tail -n 7) == "$block" ]] || fail "the last block is not, as it should be:
$block"
no_secret "observability cannot be scheduled"

# Two Pods of Grafana cannot be scheduled, for different reasons: the line
# gives the first one's, and the command names that Pod.
NOT_RUNNING=grafana UNSCHEDULED="$(unscheduled "$scheduler" grafana:kubeneuron-grafana-5d8f7c9b4-abcde)
$(unscheduled "0/2 nodes are available: 2 Insufficient memory." grafana:kubeneuron-grafana-6e9a0d1c5-fghij)" install ||
	fail "the installation with two Pods of Grafana that cannot be scheduled ended with an error"
grep -Fqx "  Grafana          cannot be scheduled: $scheduler" <(plain) || fail "the line for Grafana does not give its first Pod's reason"
grep -Fqx "  To see why a Pod is not scheduled, run kubectl -n kube-neuron describe pod kubeneuron-grafana-5d8f7c9b4-abcde" <(plain) ||
	fail "the command does not name the first Pod of Grafana"

# The same on a re-run of the installer.
EXISTING=1 pending || fail "the re-run where observability cannot be scheduled ended with an error"
grep -Fqx "KubeNeuron is Ready; metrics are not: Grafana, metrics store." <(plain) || fail "the re-run's headline does not name what does not run"
[[ $(plain | tail -n 7) == "$block" ]] || fail "the re-run's last block is not, as it should be:
$block"
grep -Fq "updating the images of the existing installation kubeneuron" "$tmp/out" || fail "the re-run did not take the path of an existing installation"
no_secret "re-run"

# Only the Collector is not available, and the scheduler placed its Pod: the
# headline names it alone, and the line gives the condition's message.
NOT_RUNNING=otel-collector install || fail "the installation where the Collector is not available ended with an error"
grep -Fqx "KubeNeuron is Ready; the OTel Collector is not." <(plain) || fail "the headline does not name the Collector"
block="WARNING: These observability components are not running yet:
  OTel Collector   not available yet: the collector deployment is not available at its current generation
$meaning
$check_later"
[[ $(plain | tail -n 4) == "$block" ]] || fail "the last block for the Collector is not, as it should be:
$block"
if grep -Fq -e "describe pod" -e "Too many pods" "$tmp/out"; then fail "a Pod or the Pod limit is named for a Collector that was scheduled"; fi

# A condition for the spec before the current one does not count.
EARLIER=otel-collector install || fail "the installation with a condition for an earlier spec ended with an error"
grep -Fqx "  OTel Collector   not available yet: the operator has not reported on it yet" <(plain) ||
	fail "a condition for an earlier spec counted"

# Only what the operator runs is named: here the store and its rules.
MODES="Disabled|Managed|Disabled" NOT_RUNNING="otel-collector metrics-store metrics-rules grafana" install ||
	fail "the installation with only a Managed store ended with an error"
grep -Fqx "KubeNeuron is Ready; metrics are not: metrics store, metrics rules." <(plain) ||
	fail "the headline does not name just the store and its rules"

# Observability that the operator does not run is neither waited for nor
# mentioned, even if it would not run.
for modes in "Disabled|Disabled|Disabled" "External|External|Disabled" "||"; do
	MODES=$modes NOT_RUNNING="grafana metrics-store metrics-rules otel-collector" install ||
		fail "the installation with observability $modes failed"
	grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready with observability $modes"
	if grep -Fq -e WARNING -e "waiting up to" "$tmp/out"; then fail "a wait or a warning for observability $modes"; fi
	[[ $(pauses) == 0 ]] || fail "the installer paused $(pauses) times with observability $modes"
done

# An External store that the operator's Collector delivers to: the summary says
# when the condition is False, in the headline as well, and when nothing is
# known, and says nothing when it is True. It waits for none of them, and the
# exit status is 0. A condition for an earlier spec does not count, and a
# reason that the operator does not write is not printed.
external() { # $1 = DELIVERY
	MODES="Managed|External|Disabled" NOT_RUNNING="metrics-store metrics-rules grafana ${2:-}" DELIVERY=$1 install ||
		fail "the installation with an External store and the condition '$1' ended with an error"
	[[ -n ${2:-} || $(pauses) == 0 ]] || fail "the installer paused $(pauses) times for an External store with the condition '$1'"
}
lines() { # the lines under "Metrics store", without the next entry
	plain | sed -n '/^  Metrics store /,/^$/p' | sed '/^$/d'
}
condition='{.status.conditions[?(@.type=="ObservabilityStoreReady")]'
read_message="                kubectl get kubeneuron kubeneuron -o jsonpath='$condition.message}'"
read_all="                kubectl get kubeneuron kubeneuron -o jsonpath='$condition.status}{\" \"}$condition.reason}{\" \"}$condition.message}'"
for reason in NotDelivering "https://store.example/tenant"; do
	named=", reason $reason"
	[[ $reason == NotDelivering ]] || named=""
	external "False|2|$reason"
	grep -Fqx "KubeNeuron is Ready; condition ObservabilityStoreReady is False$named." <(plain) || fail "the headline does not say that the store's condition is False ($reason)"
	if grep -Fq "✓" "$tmp/out"; then fail "a check mark where the store's condition is False"; fi
	block="  Metrics store external. The condition ObservabilityStoreReady is False$named.
                Its message says what the operator saw:
$read_message"
	[[ $(lines) == "$block" ]] || fail "the lines for a store whose condition is False are not, as they should be:
$block"
done
if grep -Fq store.example "$tmp/out"; then fail "a reason that the operator does not write is printed"; fi
for reason in DeliveryUnknown NothingToDeliver; do
	external "Unknown|2|$reason"
	grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready where the store's condition is Unknown"
	block="  Metrics store external. The operator does not know at this moment whether the store accepts
                the metrics: condition ObservabilityStoreReady is Unknown, reason $reason.
                Read it again later:
$read_all"
	[[ $(lines) == "$block" ]] || fail "the lines for a store whose condition is Unknown are not, as they should be:
$block"
done
for delivery in "" "False|1|NotDelivering"; do
	external "$delivery"
	grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready where the store's condition is not reported ('$delivery')"
	block="  Metrics store external. The operator has not reported yet whether the store accepts
                the metrics. Read the condition ObservabilityStoreReady later:
$read_all"
	[[ $(lines) == "$block" ]] || fail "the lines for a store without a condition ('$delivery') are not, as they should be:
$block"
done
for reason in Delivering DeliveringWithRefusals; do
	external "True|2|$reason"
	grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready where the store's condition is True"
	[[ -z $(lines) ]] || fail "a line about an External store that accepts the metrics"
done
# The Collector does not run and the condition is False: the headline names the
# Collector, and the lines about the store stay.
external "False|2|NotDelivering" otel-collector
grep -Fqx "KubeNeuron is Ready; the OTel Collector is not." <(plain) || fail "the headline does not name the Collector beside an External store"
grep -Fqx "  Metrics store external. The condition ObservabilityStoreReady is False, reason NotDelivering." <(plain) || fail "no line about the store beside a Collector that does not run"
# Without the operator's Collector or with its own store, it is not read.
for modes in "External|External|Disabled" "Managed|Managed|Managed"; do
	MODES=$modes DELIVERY="False|2|NotDelivering" install || fail "the installation with observability $modes failed"
	grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready with observability $modes"
	[[ -z $(lines) ]] || fail "a line about an External store with observability $modes"
done

# A read of the installation that fails in the wait for observability shows
# nothing: neither that all runs nor that what did not run now does. The wait
# goes on, and what the last read showed is not forgotten.
UNREAD_POLLS="1 2" install || fail "a poll that failed for a while ended the install"
grep -Fq "waiting up to 120 seconds for: a read of the state of the observability components (the first read failed)" "$tmp/out" ||
	fail "the wait does not say that the first read failed"
grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready after a poll that failed for a while"
[[ $(pauses) == 2 ]] || fail "the installer paused $(pauses) times, not twice, for two polls that failed"
if grep -Fq WARNING "$tmp/out"; then fail "a warning for a poll that failed for a while"; fi
NOT_RUNNING=grafana RUNNING_AT=4 UNREAD_POLLS="2 3" install || fail "a later poll that failed for a while ended the install"
grep -Fqx "✓ KubeNeuron is Ready." <(plain) || fail "no Ready after a later poll that failed for a while"
[[ $(pauses) == 3 ]] || fail "the installer paused $(pauses) times, not three times, for Grafana that runs at the fourth poll"
unread="KubeNeuron is Ready; the state of the observability components was not confirmed."
all_polls=$(seq -s ' ' 1 40)
UNREAD_POLLS=$all_polls install || fail "polls that failed to the end ended the install"
grep -Fqx "$unread" <(plain) || fail "the headline does not say that the state is not confirmed"
if grep -Fq -e "✓" -e "are not running yet" "$tmp/out"; then fail "a claim about components that no read showed"; fi
[[ $(pauses) == 24 ]] || fail "the installer paused $(pauses) times, not 24, for polls that failed to the end"
block="WARNING: could not read the state of the observability components of KubeNeuron kubeneuron, so this run does not know whether they run.
$check_later"
[[ $(plain | tail -n 2) == "$block" ]] || fail "the last block for polls that failed to the end is not, as it should be:
$block"
NOT_RUNNING="grafana metrics-store" UNREAD_POLLS=${all_polls#1 } install || fail "polls that failed after the first ended the install"
grep -Fqx "$unread" <(plain) || fail "the headline does not say that the state is not confirmed after a poll that showed it"
block="WARNING: could not confirm the current state of the observability components: the last read of KubeNeuron kubeneuron failed. At the last read that succeeded, these were not running yet: Grafana, metrics store.
$check_later"
[[ $(plain | tail -n 2) == "$block" ]] || fail "the last block for polls that failed after the first is not, as it should be:
$block"
# The same for the condition of an External store: no line says what it was.
MODES="Managed|External|Disabled" DELIVERY="True|2|Delivering" UNREAD_POLLS=$all_polls install ||
	fail "polls that failed to the end ended the install with an External store"
grep -Fqx "$unread" <(plain) || fail "the headline does not say that the state is not confirmed beside an External store"
[[ -z $(lines) ]] || fail "a line about the condition of an External store that was not read"
block="WARNING: could not read the state of the observability components of KubeNeuron kubeneuron, so this run does not know whether they run.
WARNING: could not read condition ObservabilityStoreReady of KubeNeuron kubeneuron, so this run does not know whether the store accepts the metrics.
$check_later"
[[ $(plain | tail -n 3) == "$block" ]] || fail "the last block for an External store that was not read is not, as it should be:
$block"

# The installation does not become Ready in 5 minutes because an agent Pod
# cannot be scheduled: the installer names the Pods, fails, and ends with the
# command that says why.
if NOT_READY=1 UNSCHEDULED=$(unscheduled "$scheduler" agent-detect:kubeneuron-agent-detect-x7k2p grafana:kubeneuron-grafana-5d8f7c9b4-abcde) install; then
	fail "the installer went on with an installation that is not Ready"
fi
[[ $(pauses) == 60 ]] || fail "the installer paused $(pauses) times for Ready, not 60"
block="Pods of KubeNeuron kubeneuron that cannot be scheduled:
  agent Pod kubeneuron-agent-detect-x7k2p: $scheduler
  Grafana Pod kubeneuron-grafana-5d8f7c9b4-abcde: $scheduler
${pod_limit#  }
ERROR: The installation did not become Ready in 5 minutes. Its conditions and the Pods that cannot be scheduled are printed above. To see why a Pod waits, run kubectl -n kube-neuron describe pod kubeneuron-agent-detect-x7k2p"
[[ $(plain | tail -n 5) == "$block" ]] || fail "the end of the output is not, as it should be:
$block"
if grep -Fq "KubeNeuron is Ready" "$tmp/out"; then fail "Ready for an installation that is not"; fi

# More than ten such Pods: ten are listed.
agents=()
for i in $(seq 12); do agents+=("agent:kubeneuron-agent-$i"); done
if NOT_READY=1 UNSCHEDULED=$(unscheduled "0/12 nodes are available: 1 Too many pods." "${agents[@]}") install; then
	fail "the installer went on with an installation that is not Ready"
fi
[[ $(grep -c "^  agent Pod kubeneuron-agent-" "$tmp/out") == 10 ]] || fail "not ten Pods listed of twelve"
grep -Fqx "  and 2 more" "$tmp/out" || fail "the Pods not listed are not counted"

# Without Pods that cannot be scheduled, the error comes first, then each
# condition that is not True as one plain line, Ready last: its message ends
# with the command to run.
if NOT_READY=1 install; then fail "the installer went on with an installation that is not Ready"; fi
want="ERROR: KubeNeuron did not become Ready in 5 minutes.
Other conditions that are not True (they do not block Ready):
  GPUVisibility: Agents report zero GPUs. See docs/quickstart.md#check-gpu-visibility.
  NotificationChannelsConfigured
Not Ready because:
  the agent on node a keeps restarting. To see why: kubectl -n kube-neuron logs kubeneuron-agent-x7k2p --previous"
[[ $(plain | tail -n 6) == "$want" ]] || fail "the end for an installation that is not Ready is not, as it should be:
$want"
if grep -Fq "cannot be scheduled" "$tmp/out"; then fail "Pods named as not scheduled where none is"; fi
if grep -Fq '"lastTransitionTime"' "$tmp/out"; then fail "the conditions printed as JSON"; fi

# A message of a condition or of the scheduler is one line of plain text
# whatever it holds: its line breaks and runs of white space become one
# space, a | in it is part of it, its control characters are left out, and a
# message of more than 1000 characters is cut and ends in "…".
NOT_RUNNING=otel-collector MESSAGE=$'the collector deployment is not available:\n  0/1 replicas available,\r\n\tsee its Pods\n' install ||
	fail "the installation with a condition message of several lines ended with an error"
grep -Fqx "KubeNeuron is Ready; the OTel Collector is not." <(plain) || fail "a condition message of several lines changed the headline"
block="WARNING: These observability components are not running yet:
  OTel Collector   not available yet: the collector deployment is not available: 0/1 replicas available, see its Pods
$meaning
$check_later"
[[ $(plain | tail -n 4) == "$block" ]] || fail "the last block for a condition message of several lines is not, as it should be:
$block"

lines=$'0/2 nodes are available: 2 Too many pods.\npreemption: 0/2 nodes are available:\n  2 No preemption victims found for incoming pod.\n'
NOT_RUNNING="grafana metrics-store" UNSCHEDULED=$(unscheduled "$lines" \
	grafana:kubeneuron-grafana-5d8f7c9b4-abcde metrics-store:kubeneuron-metrics-store-6c9d8-fghij) install ||
	fail "the installation with a scheduler message of several lines ended with an error"
grep -Fqx "KubeNeuron is Ready; metrics are not: Grafana, metrics store." <(plain) || fail "a scheduler message of several lines changed the headline"
block="WARNING: These observability components are not running yet:
  Grafana          cannot be scheduled: $scheduler
  metrics store    cannot be scheduled: $scheduler
$meaning
$pod_limit
  To see why a Pod is not scheduled, run kubectl -n kube-neuron describe pod kubeneuron-grafana-5d8f7c9b4-abcde
$check_later"
[[ $(plain | tail -n 7) == "$block" ]] || fail "the last block for a scheduler message of several lines is not, as it should be:
$block"
if NOT_READY=1 UNSCHEDULED=$(unscheduled "$lines" agent-detect:kubeneuron-agent-detect-x7k2p grafana:kubeneuron-grafana-5d8f7c9b4-abcde) install; then
	fail "the installer went on with an installation that is not Ready"
fi
block="Pods of KubeNeuron kubeneuron that cannot be scheduled:
  agent Pod kubeneuron-agent-detect-x7k2p: $scheduler
  Grafana Pod kubeneuron-grafana-5d8f7c9b4-abcde: $scheduler
${pod_limit#  }
ERROR: The installation did not become Ready in 5 minutes. Its conditions and the Pods that cannot be scheduled are printed above. To see why a Pod waits, run kubectl -n kube-neuron describe pod kubeneuron-agent-detect-x7k2p"
[[ $(plain | tail -n 5) == "$block" ]] || fail "the end of the output for a scheduler message of several lines is not, as it should be:
$block"

piped="0/2 nodes are available: 2 node(s) had untolerated taint {dedicated: gpu|system}. preemption: 0/2 nodes are available: 2 Preemption is not helpful for scheduling."
NOT_RUNNING="grafana otel-collector" MESSAGE="the collector deployment|metrics-store|kubeneuron-metrics-store-0|Too many pods|" \
	UNSCHEDULED=$(unscheduled "$piped" grafana:kubeneuron-grafana-5d8f7c9b4-abcde) install ||
	fail "the installation with messages that hold | ended with an error"
grep -Fqx "KubeNeuron is Ready; metrics are not: Grafana, OTel Collector." <(plain) || fail "a message with | changed the headline"
block="WARNING: These observability components are not running yet:
  Grafana          cannot be scheduled: $piped
  OTel Collector   not available yet: the collector deployment|metrics-store|kubeneuron-metrics-store-0|Too many pods|
$meaning
  To see why a Pod is not scheduled, run kubectl -n kube-neuron describe pod kubeneuron-grafana-5d8f7c9b4-abcde
$check_later"
[[ $(plain | tail -n 6) == "$block" ]] || fail "the last block for messages that hold | is not, as it should be:
$block"

NOT_RUNNING=otel-collector MESSAGE=$'the collector deployment\e]0;owned\a is not available:\e[2J \e[1;31mred\e[0m\x7f, bell\a, C1 \xc2\x9b2J\x01 end' install ||
	fail "the installation with control characters in a condition message ended with an error"
grep -Fqx "  OTel Collector   not available yet: the collector deployment]0;owned is not available:[2J [1;31mred[0m, bell, C1 2J end" <(plain) ||
	fail "the control characters of a condition message were not left out"
if LC_ALL=C grep -q -e $'[\x01-\x08\x0b-\x1f\x7f]' -e $'\xc2[\x80-\x9f]' <(plain); then
	fail "a control character of a message reached the terminal"
fi

long="0/100 nodes are available:$(printf ' 1 node(s) had untolerated taint {pool-%03d: true},' $(seq 100))"
NOT_RUNNING=grafana UNSCHEDULED=$(unscheduled "$long" grafana:kubeneuron-grafana-5d8f7c9b4-abcde) install ||
	fail "the installation with a very long scheduler message ended with an error"
cut=${long:0:999}
grep -Fqx "  Grafana          cannot be scheduled: ${cut% }…" <(plain) || fail "a scheduler message of ${#long} characters is not cut to 1000 with …"

# A long message of characters outside ASCII is cut at the end of a
# character, also in the C locale, where bash counts bytes: there after the
# last whole character in its first 999 bytes, in a UTF-8 locale after 999
# characters. Its characters here have four bytes (𝄞), three (→) and two (ї),
# and the 999th byte is the third, the second and the first byte of one. The
# same as in C in a locale of ISO 8859-1, where the system has one, as macOS
# does: bash counts bytes there too, and bash 3.2 orders a range of bytes as
# that locale sorts.
repeat() { # $1, $2 times
	local out="" i
	for ((i = 0; i < $2; i++)); do out+=$1; done
	printf '%s' "$out"
}
clefs=$(repeat 𝄞 1100) arrows="nodes: $(repeat → 1100)" yi=$(repeat ї 1200)
utf8=""
for locale in C.UTF-8 en_US.UTF-8; do
	# shellcheck disable=SC2016 # the bash in that locale counts the characters
	[[ $(LC_ALL=$locale bash -c 'printf %s "${#1}"' _ ї 2>/dev/null) != 1 ]] || { utf8=$locale; break; }
done
[[ -n $utf8 ]] || fail "bash has no UTF-8 locale here, neither C.UTF-8 nor en_US.UTF-8"
latin1=$(locale -a 2>/dev/null | grep -x -e en_US.ISO8859-1 -e en_US.iso88591) || latin1=""
latin1=${latin1%%$'\n'*}
for locale in C "$utf8" ${latin1:+"$latin1"}; do
	LC_ALL=$locale NOT_RUNNING="grafana metrics-store otel-collector" MESSAGE=$yi UNSCHEDULED="$(unscheduled "$clefs" grafana:kubeneuron-grafana-5d8f7c9b4-abcde)
$(unscheduled "$arrows" metrics-store:kubeneuron-metrics-store-6c9d8-fghij)" install ||
		fail "the installation with long messages outside ASCII in the locale $locale ended with an error"
	if [[ $locale != "$utf8" ]]; then
		lines="  Grafana          cannot be scheduled: $(repeat 𝄞 249)…
  metrics store    cannot be scheduled: nodes: $(repeat → 330)…
  OTel Collector   not available yet: $(repeat ї 499)…"
	else
		lines="  Grafana          cannot be scheduled: $(repeat 𝄞 999)…
  metrics store    cannot be scheduled: nodes: $(repeat → 992)…
  OTel Collector   not available yet: $(repeat ї 999)…"
	fi
	block="WARNING: These observability components are not running yet:
$lines
$meaning
  To see why a Pod is not scheduled, run kubectl -n kube-neuron describe pod kubeneuron-grafana-5d8f7c9b4-abcde
$check_later"
	[[ $(plain | tail -n 7) == "$block" ]] || fail "the long messages outside ASCII in the locale $locale are not cut at the end of a character with …"
done

# The four ends of the wait say that conditions are printed above only when they
# are. The read of them that fails, or finds the installation gone, is named as
# that, and an installation whose conditions are all True, or that has none yet,
# as that; what kubectl says of a failed read is not printed.
ended_at() { # $1 = case, $2 = the last line of the output, or the last two
	[[ $(plain | tail -n "$(printf '%s\n' "$2" | wc -l | tr -d ' ')") == "$2" ]] || fail "$1: the output does not end with: $2"
	if grep -Fq "raw API failure" "$tmp/out"; then fail "$1: kubectl's error is printed"; fi
	if grep -q -e "^Not Ready because:" -e "^Other conditions" "$tmp/out"; then fail "$1: conditions are printed that were not read"; fi
	if grep -Fq "Its conditions and" "$tmp/out"; then fail "$1: says that conditions are printed"; fi
}
see_rollout="To see what the rollout waits for, run kubectl -n kube-neuron rollout status deployment/kubeneuron-controller"
see_operator="To see what the operator is doing, run kubectl -n kube-neuron logs deployment/kubeneuron-operator --tail=50"
not_rolled="ERROR: The installation is Ready, but deployment/kubeneuron-controller has not finished rolling out in 5 minutes."
behind="ERROR: The operator has not reconciled the latest change to the installation in 5 minutes: its Ready condition is for generation 2, and the installation is at generation 3."
pod=$(unscheduled "$scheduler" agent-detect:kubeneuron-agent-detect-x7k2p)
for how in refused blank cut absent none; do
	said="The conditions of the installation could not be read."
	[[ $how != none ]] || said="The installation reports no condition that is not True."
	if NOT_READY=1 CONDITIONS=$how install; then fail "conditions $how: the installer went on with an installation that is not Ready"; fi
	ended_at "not Ready, conditions $how" "ERROR: KubeNeuron did not become Ready in 5 minutes.
$said To see the installation's conditions, run kubectl get kubeneuron kubeneuron -o yaml"
	if NOT_READY=1 CONDITIONS=$how UNSCHEDULED=$pod install; then fail "conditions $how: the installer went on with a Pod that cannot be scheduled"; fi
	ended_at "a Pod not scheduled, conditions $how" "ERROR: The installation did not become Ready in 5 minutes. The Pods that cannot be scheduled are printed above. $said To see why a Pod waits, run kubectl -n kube-neuron describe pod kubeneuron-agent-detect-x7k2p"
	grep -Fqx "Pods of KubeNeuron kubeneuron that cannot be scheduled:" <(plain) || fail "conditions $how: the Pods are not printed"
	if NOT_ROLLED=".status.updatedReplicas = 0" CONDITIONS=$how install; then fail "conditions $how: the installer went on with a pending rollout"; fi
	ended_at "a pending rollout, conditions $how" "$not_rolled $said $see_rollout"
	if BEHIND=1 CONDITIONS=$how install; then fail "conditions $how: the installer went on with a change that is not reconciled"; fi
	ended_at "a change not reconciled, conditions $how" "$behind $said $see_operator"
done

# Ready is True for both of the last two: with every condition True there is
# nothing to print, and with one that is not True it is printed.
# The status of the Deployment can be from before its latest change, with every
# replica of the earlier one ready, and a replaced replica can still be there.
for state in ".status.observedGeneration = 2" ".status.updatedReplicas = 0" ".status.availableReplicas = 0" ".status.replicas = 2" "del(.status)"; do
	if NOT_ROLLED=$state install; then fail "the installer went on with a pending rollout: $state"; fi
	ended_at "a pending rollout: $state" "$not_rolled The installation reports no condition that is not True. $see_rollout"
done
if BEHIND=1 install; then fail "the installer went on with a change that is not reconciled"; fi
ended_at "a change not reconciled" "$behind The installation reports no condition that is not True. $see_operator"
printed="Other conditions that are not True (they do not block Ready):
  ObservabilityGrafanaReady: the grafana deployment is not available at its current generation"
if NOT_ROLLED=".status.updatedReplicas = 0" NOT_RUNNING=grafana install; then fail "the installer went on with a pending rollout"; fi
[[ $(plain | tail -n 3) == "$printed
$not_rolled The conditions of the installation that are not True are printed above. $see_rollout" ]] || fail "wrong end for a pending rollout with a condition that is not True"
if BEHIND=1 NOT_RUNNING=grafana install; then fail "the installer went on with a change that is not reconciled"; fi
[[ $(plain | tail -n 3) == "$printed
$behind The conditions of the installation that are not True are printed above. $see_operator" ]] || fail "wrong end for a change that is not reconciled with a condition that is not True"

# In bash 3.2, the bash of macOS, printf -v leaves the variable unset or with
# an older value when the result is empty, as for a condition without a message.
# A newer bash does not show that, so the installer must not use it.
! grep -nE '^[^#]*printf[[:space:]]+-v' deploy/install.sh || fail "deploy/install.sh uses printf -v"
echo "install pending: OK"
