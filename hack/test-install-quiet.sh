#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The default installation is quiet. Installs with deploy/install.sh's
# defaults on a kind cluster whose second worker shows one synthetic NVIDIA
# GPU (the nvidia.com/gpu.present label and one nvidia.com/gpu in its
# status), and checks what a person sees through the API, kubeneuronctl and
# the panel's own script, in these phases:
#   a        the agent sees no GPU there, as on a node whose default
#            container runtime is not the NVIDIA one: Readiness, status and
#            Overview say so, and what to check;
#   A        the agent sees the GPU: test/integration/runtime-standin, the
#            worker's default container runtime for this test only, gives
#            its container test/replacement/smi as nvidia-smi. No profile
#            selects the node;
#   B        the profile of docs/accelerator-runtime-profiles.md, taken from
#            the page: the node is Blocked on its driver, as the page says;
#   C        the page's cleanup: the node is observed only again;
#   C-stale  C once the node's last report, from B, has gone stale. The agent
#            reports only while a profile selects its node, so this waits
#            about ten minutes after C; INSTALL_QUIET_STALE=0 skips it.
# In A, C and C-stale nothing in Overview, Fleet and Readiness is coloured as
# a warning or an error, no gauge of something that needs attention is above
# 0 and no counter of it grows. In every phase the root is Ready, vmalert
# fires nothing, and the preview of a candidate profile that selects no node
# is accepted, except in a, where it says why not. What is not quiet yet is
# in hack/test-install-quiet.allowlist with its reason; an entry that a phase
# it names does not show fails the test, so a fixed one goes.
# Uses an already provisioned kind cluster with two workers and the
# operator; called by kind-integration.sh with local candidate images.
# Synthetic GPU, no NVIDIA software: what a person sees, not hardware.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
: "${KUBECONFIG:?isolated test kubeconfig required}"
: "${CONTROLLER_IMAGE:?candidate controller image required}"
: "${AGENT_IMAGE:?candidate agent image required}"
: "${CLUSTER_NAME:?kind cluster name required}"
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
GO_BIN=${GO_BIN:-go}
JQ_BIN=${JQ_BIN:-jq}
NODE_BIN=${NODE_BIN:-node}
KUBENEURONCTL_BIN=${KUBENEURONCTL_BIN:-$REPO_ROOT/bin/kubeneuronctl}
INSTALL_QUIET_STALE=${INSTALL_QUIET_STALE:-1}
[[ $INSTALL_QUIET_STALE == [01] ]] || { echo "install quiet FAIL: INSTALL_QUIET_STALE is 0 or 1" >&2; exit 1; }
# The installer's defaults: the profile on the docs page names this root.
name=kubeneuron
namespace=kube-neuron
allowlist=$REPO_ROOT/hack/test-install-quiet.allowlist
page=$REPO_ROOT/docs/accelerator-runtime-profiles.md
phases='a A B C C-stale'
# Where the stand-in runtime and its nvidia-smi lie on the GPU node.
standin_dir=/opt/kubeneuron-quiet-test
export LC_ALL=C
work=$(mktemp -d)
chmod 700 "$work"
trap 'rm -rf "$work"' EXIT
fail() { echo "install quiet FAIL: $*" >&2; exit 1; }
note() { echo "install quiet: $*"; }
for command in "$KUBECTL_BIN" "$DOCKER_BIN" "$GO_BIN" "$JQ_BIN" "$NODE_BIN" awk base64 curl sed; do
	command -v "$command" >/dev/null 2>&1 || fail "required command not found: $command"
done
[[ -x $KUBENEURONCTL_BIN ]] || fail "missing CLI binary $KUBENEURONCTL_BIN; run 'make kubeneuronctl' first"
# The installer uses the standard command names, and so does this script
# for jq.
mkdir "$work/bin"
ln -s "$(command -v "$KUBECTL_BIN")" "$work/bin/kubectl"
ln -s "$(command -v "$JQ_BIN")" "$work/bin/jq"
export PATH="$work/bin:$PATH"

# What each phase must show beside what the allowlist allows: a GPU that its
# agent cannot see (a) and a profile whose driver differs (B) are not quiet.
declare -A want=(
	[a]='condition GPUVisibility=False/RuntimeDidNotExposeGPUs
panel fleet/nodeRows gpu-node style:warn "/ refused"
panel overview/gpuVisibility .notice "GPU inventory: Kubernetes advertises NVIDIA GPUs"
panel readiness/readinessRows gpu-node .state.Unknown "Unknown"
panel readiness/readinessStats .stat.bad "# unknown"'
	[B]='panel fleet/nodeRows gpu-node style:warn "/ refused"
panel readiness/readinessRows gpu-node .state.Blocked "Blocked"
panel readiness/readinessStats .stat.bad "# blocked"'
)
# Gauges and counters of something that needs attention. Of accelerator
# health only the nodes not healthy count, of topology only refusals.
attention_gauges='kubeneuron_accelerator_health_nodes kubeneuron_actions_pending kubeneuron_agent_spool_depth
kubeneuron_cordon_state_unreadable_nodes kubeneuron_incidents'
attention_counters='kubeneuron_accelerator_faults_not_acted_on_total kubeneuron_agent_auth_refusals_total
kubeneuron_agent_events_rejected_total kubeneuron_agent_journal_unreadable_entries_total
kubeneuron_approval_request_redeliveries_total kubeneuron_auth_failures_total kubeneuron_dead_lettered_total
kubeneuron_decision_stale_evidence_total kubeneuron_escalations_total kubeneuron_events_duplicate_total
kubeneuron_forced_unmanaged_evictions_total kubeneuron_gate_denials_total kubeneuron_incidents_opened_total
kubeneuron_notifications_dropped_total kubeneuron_signals_dropped_total kubeneuron_stack_restore_failures_total
kubeneuron_successor_notice_resends_total kubeneuron_telemetry_export_failures_total
kubeneuron_topology_classifications_total'
# Each is a metric of the code under test: a vector without a series is not
# in /metrics yet.
for metric in $attention_gauges $attention_counters; do
	grep -rqF --include='*.go' --exclude='*_test.go' "\"$metric\"" "$REPO_ROOT/internal" "$REPO_ROOT/cmd" ||
		fail "no metric $metric in the code: update the attention metrics of this test"
done

awk -F ' [|] ' -v phases="$phases" '
	BEGIN { n = split(phases, p, " "); for (i = 1; i <= n; i++) known[p[i]] = 1 }
	/^[[:space:]]*(#|$)/ { next }
	{
		ok = NF == 3 && $2 ~ /^(condition|metric|panel) / && $3 ~ /[^[:space:]]/
		n = split($1, l, " "); if (!n) ok = 0
		for (i = 1; i <= n; i++) if (!(l[i] in known)) ok = 0
		if (!ok) { printf "%s:%d: want <phases> | <condition, metric or panel item> | <why>\n", FILENAME, FNR; bad = 1 }
	}
	END { exit bad }' "$allowlist" >&2 || fail "malformed allowlist"
# allowed <phase>: the allowlist's items for the phase.
allowed() {
	awk -F ' [|] ' -v phase="$1" '!/^[[:space:]]*(#|$)/ { n = split($1, p, " "); for (i = 1; i <= n; i++) if (p[i] == phase) print $2 }' "$allowlist"
}

# The page's profile and the commands around it, so the page and the test do
# not part.
profile=$(awk '/^kubectl apply -f - <<.EOF_PROFILE.$/ { f = 1; next } /^EOF_PROFILE$/ { f = 0 } f' "$page")
{ grep -qx '  name: kind-profile-demo' <<<"$profile" && grep -qx "  kubeNeuronRef: $name" <<<"$profile"; } ||
	fail "$page has no profile kind-profile-demo for the installation $name"
page_driver=$(sed -n 's/^  driverVersion: "\(.*\)"$/\1/p' <<<"$profile")
[[ -n $page_driver ]] || fail "the profile on $page names no driverVersion"
# shellcheck disable=SC2016 # the page's commands, verbatim
for line in 'kubectl label node "$worker" kubeneuron.io/profile-demo=true' \
	'kubectl delete acceleratorruntimeprofile kind-profile-demo' \
	'kubectl label node "$worker" kubeneuron.io/profile-demo-'; do
	grep -Fxq -- "$line" "$page" || fail "$page no longer has: $line"
done
# The candidate for the previews: the page's profile under another name, for
# a label no node has.
sed -e 's/^  name: kind-profile-demo$/  name: quiet-test-noop/' \
	-e 's|^      kubeneuron.io/profile-demo: "true"$|      kubeneuron.io/quiet-test-noop: "true"|' <<<"$profile" >"$work/noop.yaml"
{ grep -qx '  name: quiet-test-noop' "$work/noop.yaml" && grep -q 'kubeneuron.io/quiet-test-noop: "true"$' "$work/noop.yaml"; } ||
	fail "the profile on $page is not named kind-profile-demo or has no matchLabels kubeneuron.io/profile-demo"

# One installation at a time: one that another test deleted may still be
# going.
deadline=$((SECONDS + 180))
until [[ -z $("$KUBECTL_BIN" get kubeneurons -o name) ]]; do
	((SECONDS < deadline)) || fail "another KubeNeuron installation is on the cluster"
	sleep 5
done
control_plane=$("$KUBECTL_BIN" get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].metadata.name}')
mapfile -t workers < <("$KUBECTL_BIN" get nodes -l '!node-role.kubernetes.io/control-plane' \
	-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort)
((${#workers[@]} >= 2)) || fail "needs two workers, the cluster has ${#workers[@]}"
gpu_node=${workers[1]}
all_nodes=("$control_plane" "${workers[@]}")
cpu_nodes=()
for node in "${all_nodes[@]}"; do [[ $node == "$gpu_node" ]] || cpu_nodes+=("$node"); done
[[ $("$DOCKER_BIN" inspect --format '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$gpu_node") == "$CLUSTER_NAME" ]] ||
	fail "$gpu_node is not a node of the kind cluster $CLUSTER_NAME"
[[ -z $("$KUBECTL_BIN" get node "$gpu_node" -o jsonpath='{.metadata.labels.nvidia\.com/gpu\.present}{.status.capacity.nvidia\.com/gpu}') ]] ||
	fail "$gpu_node already shows an NVIDIA GPU"
# The panel names nodes; the items name their roles.
jq -n --arg gpu "$gpu_node" --arg cp "$control_plane" \
	'[$ARGS.positional[] | {(.): (if . == $gpu then "gpu-node" elif . == $cp then "control-plane" else "cpu-node" end)}] | add' \
	--args "${all_nodes[@]}" >"$work/roles.json"

pf_pids=()
labelled=0
standin=0
standin_at=''
ready_before=''
restarts_before=''
node_ready() {
	"$KUBECTL_BIN" get node "$gpu_node" \
		-o jsonpath='{.status.conditions[?(@.type=="Ready")].status} since {.status.conditions[?(@.type=="Ready")].lastTransitionTime}'
}
system_restarts() {
	"$KUBECTL_BIN" -n kube-system get pods --field-selector "spec.nodeName=$gpu_node" \
		-o jsonpath='{range .items[*]}{.metadata.name}{range .status.containerStatuses[*]} {.restartCount}{end}{"\n"}{end}'
}
# A containerd restart leaves the running containers alone: the node stays
# Ready all along and no kube-system container restarts.
steady() {
	local deadline=$((SECONDS + 60)) now
	until "$DOCKER_BIN" exec "$gpu_node" crictl info >/dev/null 2>&1; do
		((SECONDS < deadline)) || { echo "install quiet: containerd on $gpu_node did not come back" >&2; return 1; }
		sleep 1
	done
	# The kubelet reports the node every 10 seconds.
	sleep 15
	now=$(node_ready)
	[[ $now == "$ready_before" ]] || {
		echo "install quiet: a containerd restart changed the Ready condition of $gpu_node: $ready_before, then $now" >&2
		return 1
	}
	[[ $(system_restarts) == "$restarts_before" ]] || {
		echo "install quiet: a containerd restart restarted kube-system containers on $gpu_node" >&2
		return 1
	}
}
# The GPU node's containerd config goes back once no pod made with the
# stand-in is left there: containerd runs such a pod only while its config
# names the stand-in.
restore_containerd() {
	local deadline=$((SECONDS + 180)) left
	while :; do
		left=$("$KUBECTL_BIN" get pods -A --field-selector "spec.nodeName=$gpu_node" -o json |
			jq -r --arg t "$standin_at" \
				'[.items[] | select(.metadata.creationTimestamp >= $t) | .metadata.namespace + "/" + .metadata.name] | join(", ")') ||
			left='(the pods could not be read)'
		[[ -z $left ]] && break
		((SECONDS < deadline)) || {
			echo "install quiet: containerd config of $gpu_node not restored, pods made with the stand-in are left: $left" >&2
			return 1
		}
		sleep 3
	done
	"$DOCKER_BIN" exec -i "$gpu_node" sh -eu -s -- "$standin_dir" <<-'SH' || return 1
		cfg=/etc/containerd/config.toml
		if [ -e "$cfg.before-quiet-test" ]; then
			mv "$cfg.before-quiet-test" "$cfg"
			systemctl restart containerd
		fi
		rm -rf "$1"
	SH
	steady
}
unlabel_gpu_node() {
	local ops='' field
	"$KUBECTL_BIN" label node "$gpu_node" nvidia.com/gpu.present- kubeneuron.io/profile-demo- >/dev/null || return 1
	for field in capacity allocatable; do
		[[ -z $("$KUBECTL_BIN" get node "$gpu_node" -o jsonpath="{.status.$field.nvidia\.com/gpu}") ]] ||
			ops+="${ops:+,}{\"op\":\"remove\",\"path\":\"/status/$field/nvidia.com~1gpu\"}"
	done
	[[ -z $ops ]] || "$KUBECTL_BIN" patch node "$gpu_node" --subresource=status --type=json -p "[$ops]" >/dev/null
}
cleanup() {
	local status=$? pid
	for pid in "${pf_pids[@]}"; do kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; done
	"$KUBECTL_BIN" delete acceleratorruntimeprofile kind-profile-demo --ignore-not-found >/dev/null 2>&1 || true
	if [[ -n $("$KUBECTL_BIN" get kubeneuron "$name" --ignore-not-found -o name 2>/dev/null) ]]; then
		bash "$REPO_ROOT/deploy/install.sh" --uninstall --delete-data --yes --skip-open-incident-check >/dev/null 2>&1 ||
			"$KUBECTL_BIN" delete kubeneuron "$name" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	fi
	if ((standin)); then restore_containerd || status=1; fi
	if ((labelled)); then unlabel_gpu_node || status=1; fi
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT

# forward <target> <port>: a port-forward to it, its local port in fwd_port.
forward() {
	local log=$work/forward-${#pf_pids[@]}.log deadline=$((SECONDS + 60))
	"$KUBECTL_BIN" -n "$namespace" port-forward "$1" ":$2" >"$log" 2>&1 &
	pf_pids+=($!)
	fwd_port=''
	while ((SECONDS < deadline)); do
		fwd_port=$(sed -n "s/.*127.0.0.1:\([0-9]*\) -> $2.*/\1/p" "$log" | head -1)
		[[ -n $fwd_port ]] && return
		sleep 1
	done
	fail "port-forward to $1 did not start"
}
api() { curl --silent --show-error --fail --noproxy '*' --connect-timeout 5 --max-time 30 -H "@$work/header" "http://127.0.0.1:$port$1"; }
ctl() { KUBENEURONCTL_TOKEN=$(<"$work/token") "$KUBENEURONCTL_BIN" --server "http://127.0.0.1:$port" "$@"; }
epoch() { jq -rn --arg t "$1" '$t | sub("\\.[0-9]+"; "") | fromdateiso8601'; }
readiness() { api '/api/v1/readiness?limit=500' >"$work/readiness.json"; }
# decision <node>: state/reasons/actions/profile selection of the node, from
# the last readiness read.
decision() {
	jq -r --arg node "$1" '.items[] | select(.node == $node) |
		[.decision.state, (.decision.reason_codes // [] | join(",")), (.decision.required_actions // [] | join(",")),
		 (.snapshot.profile_selection // "")] | join("/")' "$work/readiness.json"
}
gpu_field() { jq -r --arg node "$gpu_node" ".items[] | select(.node == \$node) | $1 // \"\"" "$work/readiness.json"; }
# wait_gpu <seconds> <decision>: until the GPU node's decision is that one.
wait_gpu() {
	local deadline=$((SECONDS + $1))
	until readiness && [[ $(decision "$gpu_node") == "$2" ]]; do
		((SECONDS < deadline)) || fail "$gpu_node is $(decision "$gpu_node" 2>/dev/null), not $2 within $1s"
		sleep 5
	done
}
root_condition() { "$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath="{.status.conditions[?(@.type==\"$1\")].status}/{.status.conditions[?(@.type==\"$1\")].reason}"; }
# conditions <root JSON>: all conditions of the root, for a failure message.
conditions() { jq -r '[.status.conditions[]? | "\(.type)=\(.status)/\(.reason): \(.message)"] | join("; ")' "$1"; }
wait_condition() { # <type> <status/reason>
	local deadline=$((SECONDS + 300))
	until [[ $(root_condition "$1") == "$2" ]]; do
		((SECONDS < deadline)) || fail "$1 is $(root_condition "$1"), not $2 within 300s"
		sleep 5
	done
}
# attention <metrics before> <metrics after>: the attention gauges above 0
# and the attention counters that grew.
attention() {
	awk -v gauges="${attention_gauges//$'\n'/ }" -v counters="${attention_counters//$'\n'/ }" '
		BEGIN {
			n = split(gauges, g, /[[:space:]]+/); for (i = 1; i <= n; i++) G[g[i]] = 1
			n = split(counters, c, /[[:space:]]+/); for (i = 1; i <= n; i++) C[c[i]] = 1
		}
		/^#/ || NF < 2 { next }
		{ value = $NF; series = substr($0, 1, length($0) - length($NF) - 1); metric = series; sub(/\{.*/, "", metric) }
		metric == "kubeneuron_accelerator_health_nodes" && series ~ /state="healthy"/ { next }
		metric == "kubeneuron_topology_classifications_total" && series !~ /result="refused"/ { next }
		FNR == NR { if (metric in C) before[series] = value; next }
		(metric in G && value + 0 > 0) || (metric in C && value + 0 > before[series] + 0) { print "metric " series }
	' "$1" "$2"
}
# compare <phase>: each item seen is wanted in the phase or allowed for it,
# and each wanted or allowed item is seen.
compare() {
	local phase=$1 seen=$work/seen-$1 problems='' unexpected missing unseen
	sort -u -o "$seen" "$seen"
	printf '%s\n' "${want[$phase]:-}" | sed '/^$/d' | sort -u >"$work/want"
	allowed "$phase" | sort -u >"$work/allowed"
	unexpected=$(sort -u "$work/want" "$work/allowed" | comm -23 "$seen" -)
	missing=$(comm -13 "$seen" "$work/want")
	unseen=$(comm -13 "$seen" "$work/allowed")
	[[ -z $unexpected ]] || problems+=$'\n'"not quiet:"$'\n'"$unexpected"
	[[ -z $missing ]] || problems+=$'\n'"expected, not seen:"$'\n'"$missing"
	[[ -z $unseen ]] || problems+=$'\n'"allowed for $phase in ${allowlist#"$REPO_ROOT/"}, not seen; drop $phase from its line:"$'\n'"$unseen"
	[[ -z $problems ]] || fail "phase $phase:$problems"
}

# check <phase> <decision of the GPU node>: what a person sees in the phase.
check() {
	local phase=$1 gpu_want=$2 quiet=1 start=$SECONDS seen=$work/seen-$1 node state reason text rows firing expected got
	[[ $phase != a && $phase != B ]] || quiet=0
	IFS=/ read -r state reason _ <<<"$gpu_want"
	: >"$seen"
	((quiet == 0)) || api /metrics >"$work/metrics-start"

	readiness
	[[ $(decision "$gpu_node") == "$gpu_want" ]] || fail "phase $phase: $gpu_node is $(decision "$gpu_node"), not $gpu_want"
	for node in "${cpu_nodes[@]}"; do
		[[ $(decision "$node") == NotApplicable/NoAccelerators// ]] ||
			fail "phase $phase: $node is $(decision "$node"), not NotApplicable/NoAccelerators"
	done
	text=$(gpu_field .decision.explanation)
	case $phase in
	a) [[ $text == *"its agent registered none"* ]] || fail "phase a: Readiness does not say that the agent sees no GPU: $text" ;;
	B)
		[[ $(gpu_field .snapshot.profile.name) == kind-profile-demo ]] || fail "phase B: Readiness names no profile kind-profile-demo"
		[[ $text == *"driver $(gpu_field .snapshot.report.driver_version) on this node"* && $text == *"names driver $page_driver."* ]] ||
			fail "phase B: Readiness does not name the reported driver and the profile's: $text"
		# The field it says to set is the one the page's profile sets.
		[[ $text == *"set spec.driverVersion of the profile"* ]] || fail "phase B: Readiness does not say which field of the profile to set: $text"
		;;
	esac

	ctl status >"$work/status.txt" || fail "phase $phase: kubeneuronctl status failed"
	if [[ $phase == a ]]; then
		grep -Fq 'GPU inventory: Kubernetes advertises NVIDIA GPUs on 1 node, but the agents see none.' "$work/status.txt" ||
			fail "phase a: kubeneuronctl status does not say that the agents see no GPU"
	else
		grep -Fxq "GPU inventory: 1 GPU across ${#all_nodes[@]} reporting nodes" "$work/status.txt" ||
			fail "phase $phase: kubeneuronctl status says: $(grep '^GPU inventory' "$work/status.txt")"
	fi
	ctl readiness >"$work/readiness.txt" || fail "phase $phase: kubeneuronctl readiness failed"
	# The table starts with the node and its state and ends with its reasons.
	awk -v n="$gpu_node" -v s="$state" -v r="$reason" '$1 == n && $2 == s && $NF == r { found = 1 } END { exit !found }' "$work/readiness.txt" ||
		fail "phase $phase: kubeneuronctl readiness does not list $gpu_node as $state $reason"

	if [[ $phase == a ]]; then
		! ctl preview "$candidate" --actor install-quiet-test >/dev/null 2>"$work/preview.err" ||
			fail "phase a: the preview went ahead without evidence from $gpu_node"
		grep -Fq "has no current evidence, so the preview cannot say what the candidate changes on it. Readiness of the node says:" "$work/preview.err" ||
			fail "phase a: the preview's refusal does not say why: $(head -c 400 "$work/preview.err")"
	else
		ctl preview "$candidate" --actor install-quiet-test >"$work/preview.json" 2>"$work/preview.err" ||
			fail "phase $phase: the preview was refused: $(head -c 400 "$work/preview.err")"
		# A candidate replaces the profile set: in B it drops the page's profile.
		expected=$(for node in "${all_nodes[@]}"; do
			if [[ $phase == B && $node == "$gpu_node" ]]; then echo "$node:changed_observed_only"; else echo "$node:unchanged"; fi
		done | sort | paste -sd ' ' -)
		got=$(jq -r '[to_entries[] | select(.value | type == "array") | .key as $group | .value[] |
			select(type == "object" and has("node")) | "\(.node):\($group)"] | sort | join(" ")' "$work/preview.json")
		[[ $got == "$expected" ]] || fail "phase $phase: the preview says $got, not $expected"
	fi

	"$NODE_BIN" "$work/panel.mjs" "$REPO_ROOT/web/dist/index.html" "http://127.0.0.1:$port" "$work/token" \
		"$work/roles.json" "$work/panel.json" >>"$seen" || fail "phase $phase: the panel's script did not render its views"
	text=$(jq -r '."readiness/readinessNoGPUs" // ""' "$work/panel.json")
	for node in "${cpu_nodes[@]}"; do
		[[ $text == *"$node"* ]] || fail "phase $phase: Readiness does not list $node among the nodes with no GPUs"
	done
	rows=$(jq -r '."readiness/readinessRows" // ""' "$work/panel.json")
	case $phase in
	a) expected=(check_agent_gpu_access) ;;
	B) expected=(kind-profile-demo review_runtime_profile) ;;
	*) expected=('no runtime profile' review_runtime_profile) ;;
	esac
	for text in "$gpu_node" "${expected[@]}"; do
		[[ $rows == *"$text"* ]] || fail "phase $phase: the Readiness row of $gpu_node lacks \"$text\""
	done
	[[ $phase == B || $rows != *kind-profile-demo* ]] || fail "phase $phase: Readiness still names the profile kind-profile-demo"

	# In A the agent Pod of the GPU node is new: it turns Ready at its next
	# readiness probe, up to 10 seconds after the report that Readiness
	# shows, and the root after the agent DaemonSet.
	"$KUBECTL_BIN" wait --for=condition=Ready "kubeneuron/$name" --timeout=120s >/dev/null 2>&1 || true
	"$KUBECTL_BIN" get kubeneuron "$name" -o json >"$work/root.json"
	[[ $(jq -r '.status.conditions[] | select(.type == "Ready") | .status' "$work/root.json") == True ]] ||
		fail "phase $phase: the installation is not Ready within 120s: $(conditions "$work/root.json")"
	jq -r '.status.conditions[] | select(.status != "True") | "condition \(.type)=\(.status)/\(.reason)"' "$work/root.json" >>"$seen"
	firing=$(curl --silent --show-error --fail --noproxy '*' --max-time 30 "http://127.0.0.1:$rules_port/api/v1/alerts" |
		jq -r '[.data.alerts[] | select(.state == "firing") | .name] | unique | join(", ")') ||
		fail "phase $phase: could not read vmalert's alerts"
	[[ -z $firing ]] || fail "phase $phase: vmalert fires $firing"

	if ((quiet)); then
		# The counters over a minute at least, the reads above included.
		((SECONDS - start >= 60)) || sleep $((60 - (SECONDS - start)))
		api /metrics >"$work/metrics-end"
		attention "$work/metrics-start" "$work/metrics-end" >>"$seen"
	fi
	compare "$phase"
	note "phase $phase: as expected"
}

note "$gpu_node shows one synthetic NVIDIA GPU; installing with the installer's defaults"
"$KUBECTL_BIN" label node "$gpu_node" nvidia.com/gpu.present=true >/dev/null
labelled=1
"$KUBECTL_BIN" patch node "$gpu_node" --subresource=status --type=json \
	-p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]' >/dev/null
# The parent harness installed the CRDs and its candidate operator:
# reapplying only the namespace keeps that Deployment. The images are the
# local candidates; everything else is the installer's default.
bash "$REPO_ROOT/deploy/install.sh" --manifest "$REPO_ROOT/config/default/namespace.yaml" \
	--controller-image "$CONTROLLER_IMAGE" --agent-image "$AGENT_IMAGE" >"$work/install.log" 2>&1 || {
	# The installer log holds generated credentials: do not print it.
	"$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.status.conditions}' >&2 || true
	fail "installation failed (credential-bearing log withheld)"
}
"$KUBECTL_BIN" wait --for=condition=Ready "kubeneuron/$name" --timeout=300s >/dev/null || {
	"$KUBECTL_BIN" get kubeneuron "$name" -o json >"$work/root.json"
	fail "the installation is not Ready: $(conditions "$work/root.json")"
}
forward "service/$name-controller" 8080
port=$fwd_port
"$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" -o jsonpath='{.data.token}' | base64 --decode >"$work/token"
printf 'Authorization: Bearer %s\n' "$(<"$work/token")" >"$work/header"
forward "deployment/$name-metrics-rules" 8880
rules_port=$fwd_port
deadline=$((SECONDS + 60))
until api /metrics >/dev/null 2>&1; do
	((SECONDS < deadline)) || fail "the controller API does not answer"
	sleep 2
done
candidate=$(ctl candidates upload "$work/noop.yaml" --actor install-quiet-test | jq -r '.id // empty')
[[ -n $candidate ]] || fail "the candidate profile was not uploaded"
cat >"$work/panel.mjs" <<'JS'
// Renders Overview, Fleet and Readiness with the panel's own script against
// the live API, GET only, and prints one line for each element that the
// page's own CSS colours as a warning or an error:
//   panel <view>/<element id>[ <node role>] <rule> "<text>"
// with node names replaced by their roles and digits by #. Writes the text
// of every shown element to <texts.json> for checks of what they say.
//   node panel.mjs <index.html> <API base URL> <token file> <roles.json> <texts.json>
import fs from "node:fs";
import vm from "node:vm";

const [, , pagePath, base, tokenPath, rolesPath, textsPath] = process.argv;
const page = fs.readFileSync(pagePath, "utf8");
const token = fs.readFileSync(tokenPath, "utf8").trim();
const roles = JSON.parse(fs.readFileSync(rolesPath, "utf8"));

// Enough of an HTML reader for the panel's markup: elements with their
// attributes, children and text.
const VOID = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr"]);
const ENTITY = { amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'", nbsp: " " };
function parse(html) {
  const root = { tag: "", attrs: {}, children: [], parent: null };
  let cur = root;
  for (const m of html.matchAll(/<!--[\s\S]*?-->|<(\/?)([a-zA-Z][\w-]*)((?:[^>"']|"[^"]*"|'[^']*')*)>|([^<]+)|</g)) {
    if (m[4] !== undefined) {
      cur.children.push({ text: m[4].replace(/&(#?\w+);/g, (e, n) => ENTITY[n] ?? e) });
      continue;
    }
    if (!m[2]) continue;
    const tag = m[2].toLowerCase();
    if (m[1]) {
      for (let n = cur; n !== root; n = n.parent) {
        if (n.tag === tag) {
          cur = n.parent;
          break;
        }
      }
      continue;
    }
    const attrs = {};
    for (const a of m[3].matchAll(/([^\s=/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g)) {
      attrs[a[1].toLowerCase()] = a[2] ?? a[3] ?? a[4] ?? "";
    }
    const el = { tag, attrs, children: [], parent: cur };
    cur.children.push(el);
    if (!VOID.has(tag) && !m[3].trim().endsWith("/")) cur = el;
  }
  return root;
}
const textOf = (n) => (n.text ?? n.children.map(textOf).join(" ")).replace(/\s+/g, " ").trim();
function* walk(n) {
  for (const c of n.children ?? []) {
    if (c.tag) {
      yield c;
      yield* walk(c);
    }
  }
}

// The page's markup without its script and style: where each id is.
const markup = parse(page.replace(/<(script|style)\b[\s\S]*?<\/\1>/g, ""));
const byId = new Map();
for (const el of walk(markup)) if (el.attrs.id) byId.set(el.attrs.id, el);
const idsIn = (el) => (el ? [...walk(el)].map((e) => e.attrs.id).filter(Boolean) : []);
const VIEWS = ["overview", "fleet", "readiness"];
const viewIds = Object.fromEntries(VIEWS.map((v) => [v, idsIn(byId.get("view-" + v))]));
// The side bar shows on every view: the pause chip and the counters.
viewIds.header = idsIn([...walk(markup)].find((e) => e.tag === "aside"));
function idAncestors(id) {
  const out = [];
  for (let p = byId.get(id)?.parent; p; p = p.parent) if (p.attrs?.id) out.push(p.attrs.id);
  return out;
}

// The page's CSS rules that colour with var(--warn) or var(--bad), each as
// the classes and ids its subject carries, and the rules that take a colour
// back to a calm one, such as .state.ObservedOnly.unprofiled.
const css = [...page.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/g)].map((m) => m[1]).join("\n").replace(/\/\*[\s\S]*?\*\//g, "");
const signal = [];
const calm = [];
for (const [, selectors, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
  const tone = /var\(--(warn|bad)\)/.test(body) ? "signal" : /(^|;)\s*color\s*:/.test(body) ? "calm" : "";
  if (!tone) continue;
  for (const selector of selectors.split(",")) {
    // Not a colour at rest, or not a state: the variables, hover and focus,
    // and buttons, which are controls.
    if (/^\s*:root|:hover|:focus|:active|\.btn\b/.test(selector)) continue;
    const key = keyOf(selector);
    if (key) (tone === "signal" ? signal : calm).push(key);
  }
}
// The compound selector with the most classes and ids: .stat.attn in
// ".stat.attn .n", .count.hot in ".nav a .count.hot".
function keyOf(selector) {
  let key = null;
  for (const compound of selector.replace(/::?[\w-]+(\([^)]*\))?/g, "").trim().split(/\s*[\s>+~]\s*/)) {
    const tokens = compound.match(/[.#][\w-]+/g) ?? [];
    if (tokens.length && (!key || tokens.length >= key.length)) key = tokens;
  }
  return key;
}
const carries = (key, tag) => key.every((t) => (t[0] === "." ? tag.classes.has(t.slice(1)) : tag.id === t.slice(1)));
function rulesOf(tag) {
  const out = new Set();
  for (const key of signal) {
    if (!carries(key, tag)) continue;
    if (calm.some((c) => c.length > key.length && key.every((t) => c.includes(t)) && carries(c, tag))) continue;
    out.add(key.join(""));
  }
  for (const tone of ["warn", "bad"]) if (tag.style.includes(`var(--${tone})`)) out.add("style:" + tone);
  return out;
}

// The browser, as far as the panel uses it: elements by id with the class,
// style and value of their markup, and fetch with GET only.
const classes = (e) => (e.className || "").split(/\s+/).filter(Boolean);
function initialValue(el) {
  if (el?.tag !== "select") return el?.attrs.value ?? "";
  const options = [...walk(el)].filter((o) => o.tag === "option");
  const chosen = options.find((o) => "selected" in o.attrs) ?? options[0];
  return chosen ? (chosen.attrs.value ?? textOf(chosen)) : "";
}
const els = new Map();
function element(id) {
  if (els.has(id)) return els.get(id);
  const m = byId.get(id);
  const e = {
    id, innerHTML: "", textContent: "", value: initialValue(m), className: m?.attrs.class ?? "", dataset: {},
    style: { display: /display\s*:\s*none/.test(m?.attrs.style ?? "") ? "none" : "" },
    checked: false, disabled: false,
    addEventListener() {}, removeEventListener() {}, setAttribute() {}, removeAttribute() {}, getAttribute: () => null,
    focus() {}, blur() {}, click() {}, appendChild() {}, remove() {},
    querySelector: () => element(""), querySelectorAll: () => [],
  };
  e.classList = {
    add: (...c) => { e.className = [...new Set([...classes(e), ...c])].join(" "); },
    remove: (...c) => { e.className = classes(e).filter((x) => !c.includes(x)).join(" "); },
    toggle: (c, force) => {
      const on = force ?? !classes(e).includes(c);
      if (on) e.classList.add(c);
      else e.classList.remove(c);
      return on;
    },
    contains: (c) => classes(e).includes(c),
  };
  if (id) els.set(id, e);
  return e;
}
const define = (name, value) => Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
// The page keeps no token: it reads with the session that the token sign-in
// sets as a cookie, as a person's browser does after signing in.
const signIn = await fetch(new URL("/api/v1/session/token", base), {
  method: "POST", headers: { "Content-Type": "application/json", Origin: new URL(base).origin }, body: JSON.stringify({ token }),
});
if (!signIn.ok) throw new Error(`token sign-in: ${signIn.status} ${(await signIn.text()).trim()}`);
const cookie = signIn.headers.getSetCookie().map((c) => c.split(";")[0]).join("; ");
const storage = { getItem: () => null, setItem() {}, removeItem() {} };
define("window", globalThis);
define("document", {
  getElementById: element, querySelector: () => element(""), querySelectorAll: () => [],
  createElement: () => element(""), addEventListener() {}, body: element(""),
});
define("location", { hash: "#/overview", origin: base, pathname: "/", search: "", reload() {} });
define("sessionStorage", storage);
define("localStorage", storage);
define("addEventListener", () => {});
define("setInterval", () => 0);
define("confirm", () => false);
define("alert", () => {});
const realFetch = globalThis.fetch;
const refused = [];
let inflight = 0;
define("fetch", async (path, opts = {}) => {
  const method = (opts.method ?? "GET").toUpperCase();
  if (method !== "GET") throw new Error(`this check only reads, not ${method} ${path}`);
  inflight++;
  try {
    const resp = await realFetch(new URL(path, base), { headers: { ...(opts.headers ?? {}), Cookie: cookie } });
    const body = await resp.text();
    if (resp.status >= 400) refused.push(`${resp.status} ${String(path).split("?")[0]}`);
    return { status: resp.status, ok: resp.ok, headers: resp.headers, text: async () => body, json: async () => JSON.parse(body) };
  } finally {
    inflight--;
  }
});
const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function settled() {
  for (let quiet = 0; quiet < 3; quiet = inflight ? 0 : quiet + 1) await pause(100);
}

const script = [...page.matchAll(/<script>([\s\S]*?)<\/script>/g)].at(-1)?.[1];
if (!script) throw new Error(`no panel script in ${pagePath}`);
vm.runInThisContext(script, { filename: pagePath });
await settled();

const names = Object.keys(roles).sort((a, b) => b.length - a.length);
const nameRe = new RegExp(`(?<![\\w.-])(${names.map((n) => n.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|")})(?![\\w.-])`, "g");
const normal = (s) => s.replace(nameRe, (n) => `<${roles[n]}>`).replace(/\d+/g, "#").slice(0, 48).trim();
// The role of the one node the nearest row or card around the tag names.
function roleOf(tag) {
  for (let n = tag; n?.tag; n = n.parent) {
    const found = new Set(textOf(n).match(nameRe) ?? []);
    if (found.size) return found.size === 1 ? roles[[...found][0]] : "";
  }
  return "";
}
const shown = (id) => [id, ...idAncestors(id)].every((a) => element(a).style.display !== "none");
const items = new Set();
const texts = {};
function report(view, id) {
  const e = element(id);
  if (!shown(id)) return;
  const tree = parse(e.innerHTML || e.textContent.replace(/</g, "&lt;"));
  const where = `${view}/${id}`;
  texts[where] = textOf(tree);
  const add = (role, rule, tag) => items.add(`panel ${where}${role ? " " + role : ""} ${rule} "${normal(textOf(tag))}"`);
  const style = [byId.get(id)?.attrs.style ?? "", ...Object.entries(e.style).map(([k, v]) => `${k}:${v}`)].join(";");
  for (const rule of rulesOf({ classes: new Set(classes(e)), id, style })) add("", rule, tree);
  for (const tag of walk(tree)) {
    const t = { classes: new Set((tag.attrs.class ?? "").split(/\s+/).filter(Boolean)), id: tag.attrs.id ?? "", style: tag.attrs.style ?? "" };
    for (const rule of rulesOf(t)) add(roleOf(tag), rule, tag);
  }
}
for (const view of VIEWS) {
  location.hash = "#/" + view;
  vm.runInThisContext("route(); tick();");
  await settled();
  for (const id of viewIds[view]) if (!id.startsWith("view-")) report(view, id);
}
for (const id of viewIds.header) report("header", id);

fs.writeFileSync(textsPath, JSON.stringify(texts, null, 1) + "\n");
const missing = names.filter((n) => !(texts["fleet/nodeRows"] ?? "").includes(n));
if (refused.length || missing.length) {
  console.error(`the panel did not render: ${[...refused, ...missing.map((n) => "Fleet has no " + n)].join(", ")}`);
  process.exit(2);
}
process.stdout.write([...items].sort().map((i) => i + "\n").join(""));
process.exit(0);
JS

note "phase a: the agent of $gpu_node sees no GPU"
wait_condition GPUVisibility False/RuntimeDidNotExposeGPUs
wait_gpu 300 Unknown/EvidenceStale/check_agent_gpu_access/
check a Unknown/EvidenceStale/check_agent_gpu_access/

note "phase A: the agent sees the GPU through the stand-in runtime; no profile"
case $("$DOCKER_BIN" info --format '{{.Architecture}}') in
amd64 | x86_64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) fail "unsupported container engine architecture" ;;
esac
mkdir "$work/standin"
(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -ldflags='-s -w' \
	-o "$work/standin/runtime-standin" ./test/integration/runtime-standin)
(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -ldflags='-s -w' \
	-o "$work/standin/nvidia-smi" ./test/replacement/smi)
"$DOCKER_BIN" exec "$gpu_node" mkdir -p "$standin_dir"
"$DOCKER_BIN" cp "$work/standin/runtime-standin" "$gpu_node:$standin_dir/runtime-standin" >/dev/null
"$DOCKER_BIN" cp "$work/standin/nvidia-smi" "$gpu_node:$standin_dir/nvidia-smi" >/dev/null
ready_before=$(node_ready)
restarts_before=$(system_restarts)
standin_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
standin=1
"$DOCKER_BIN" exec -i "$gpu_node" sh -eu -s -- "$standin_dir" <<-'SH' || fail "could not make the stand-in the default runtime of $gpu_node"
	chown -R 0:0 "$1"
	chmod 0755 "$1" "$1/runtime-standin" "$1/nvidia-smi"
	cfg=/etc/containerd/config.toml
	grep -qx '  default_runtime_name = "runc"' "$cfg"
	cp -p "$cfg" "$cfg.before-quiet-test"
	sed -i 's/^  default_runtime_name = "runc"$/  default_runtime_name = "standin"/' "$cfg"
	cat >>"$cfg" <<TOML

	# hack/test-install-quiet.sh: a stand-in for the NVIDIA container runtime.
	[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.standin]
	  runtime_type = "io.containerd.runc.v2"
	  base_runtime_spec = "/etc/containerd/cri-base.json"
	  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.standin.options]
	    SystemdCgroup = true
	    BinaryName = "$1/runtime-standin"
	TOML
	systemctl restart containerd
SH
steady || fail "$gpu_node was not steady after containerd took the stand-in"
# The agent's container, made again, gets the GPU. Only the agent: the
# port-forwards stay with their pods.
"$KUBECTL_BIN" -n "$namespace" delete pods -l "app.kubernetes.io/instance=$name,kubeneuron.io/agent=true" \
	--field-selector "spec.nodeName=$gpu_node" --wait=false >/dev/null
wait_condition GPUVisibility True/InventoryReported
wait_gpu 300 ObservedOnly/ProfileMismatch/review_runtime_profile/none
check A ObservedOnly/ProfileMismatch/review_runtime_profile/none

note "phase B: the profile of ${page#"$REPO_ROOT/"}"
"$KUBECTL_BIN" label node "$gpu_node" kubeneuron.io/profile-demo=true >/dev/null
"$KUBECTL_BIN" apply -f - <<<"$profile" >/dev/null
"$KUBECTL_BIN" wait --for=condition=Ready acceleratorruntimeprofile/kind-profile-demo --timeout=120s >/dev/null ||
	fail "the profile of the page did not compile"
wait_gpu 300 Blocked/DriverUnsupported/review_runtime_profile/
check B Blocked/DriverUnsupported/review_runtime_profile/

note "phase C: the page's cleanup"
"$KUBECTL_BIN" delete acceleratorruntimeprofile kind-profile-demo >/dev/null
"$KUBECTL_BIN" label node "$gpu_node" kubeneuron.io/profile-demo- >/dev/null
wait_gpu 300 ObservedOnly/ProfileMismatch/review_runtime_profile/none
check C ObservedOnly/ProfileMismatch/review_runtime_profile/none

ran='a A B C'
if ((INSTALL_QUIET_STALE)); then
	# How long a decision takes the last report as fresh, from the API. The
	# last report is from B: no profile selects the node since.
	[[ -n $(gpu_field .decision.expires_at) && -n $(gpu_field .snapshot.report.observed_at) ]] ||
		fail "phase C: Readiness gives no report time and expiry for $gpu_node"
	max_age=$(($(epoch "$(gpu_field .decision.expires_at)") - $(epoch "$(gpu_field .snapshot.report.observed_at)")))
	note "phase C-stale: waiting until the last report of $gpu_node is older than ${max_age}s"
	deadline=$((SECONDS + max_age + 300))
	until readiness && (($(epoch "$(gpu_field .snapshot.evaluated_at)") - $(epoch "$(gpu_field .snapshot.report.observed_at)") > max_age + 10)); do
		((SECONDS < deadline)) || fail "the last report of $gpu_node did not go stale"
		sleep 20
	done
	check C-stale ObservedOnly/ProfileMismatch/review_runtime_profile/none
	ran+=' C-stale'
fi

for pid in "${pf_pids[@]}"; do kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; done
pf_pids=()
bash "$REPO_ROOT/deploy/install.sh" --uninstall --delete-data --yes >"$work/uninstall.log" 2>&1 ||
	fail "the uninstall failed: $(tail -n 5 "$work/uninstall.log")"
restore_containerd || fail "the containerd config of $gpu_node was not restored"
standin=0
unlabel_gpu_node || fail "the synthetic GPU of $gpu_node was not removed"
labelled=0
echo "install quiet PASS: phases $ran; Readiness, status, preview, panel, conditions, metrics and alerts as expected"
