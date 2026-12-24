#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
# Agents with node-level actions and host tooling on nodes without an NVIDIA
# GPU, on a real kind cluster: one control plane and two workers, installed
# with --policy-pack bare-metal-alpha, with spec.agent.hostTooling and no
# spec.agent.nodeSelector, so the agent runs on every node with
# --require-real-driver, and with executionMode Enabled and a
# destructiveExecution nodeSelector that selects all three nodes. Every node
# has binDir and libDirs. Only the first worker has the synthetic nvidia-smi
# of test/replacement/smi in binDir and advertises nvidia.com/gpu; the second
# worker and the control plane have no nvidia-smi and no NVIDIA GPU on their
# PCI bus. Checks:
#
#   1. a Ready agent with --require-real-driver runs on each of the three
#      nodes, and the installation is Ready;
#   2. the agents on the second worker and on the control plane have not
#      restarted and said once in their log that they run without GPUs; the
#      agent on the first worker did not say it;
#   3. readiness shows the second worker as NotApplicable with
#      NoAccelerators;
#   4. the agent on the first worker registers the synthetic GPU and is
#      armed; the agents on the second worker and on the control plane
#      register no GPU and stay unarmed, and though the controller serves
#      them an armed answer at every registration, each said once that its
#      node is selected for destructive actions; no agent logged the error
#      of a driver that is not real.
#
# kind nodes share the PCI bus of the machine that runs them. On a machine
# with an NVIDIA GPU, such as a developer's, the agents on the second worker
# and on the control plane find that GPU and exit with status 78, so the
# script stops before it installs; CI runners have no NVIDIA GPU. The exit
# on a node with an NVIDIA GPU is checked by unit tests only.
#
# Needs docker, kind, kubectl, jq, curl, git and go.
#
# BUILD_IMAGES=0 takes this tree's images from OPERATOR_IMAGE,
# CONTROLLER_IMAGE and AGENT_IMAGE, local images built before from
# build/Dockerfile, as CI builds them once per run; by default it builds them.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=hack/quiet-step.sh
source "$REPO_ROOT/hack/quiet-step.sh"
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
JQ_BIN=${JQ_BIN:-jq}
GO_BIN=${GO_BIN:-go}
BUILD_IMAGES=${BUILD_IMAGES:-1}
CLUSTER_NAME=${CLUSTER_NAME:-kn-agent-without-gpu-$$}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-300}
# The same immutable node image hack/kind-integration.sh pins.
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'
readonly NAME=nogpu NS=kubeneuron-nogpu
readonly AGENTS="app.kubernetes.io/instance=$NAME,app.kubernetes.io/component in (agent,agent-detect-journal-var,agent-detect-journal-run)"
readonly TOOLS=/opt/kubeneuron-agent-without-gpu
readonly NODE_LABEL=kubeneuron.io/agent-without-gpu
# What the agent logs, once, when it starts without GPUs.
readonly IDLE='; no NVIDIA GPU on the PCI bus. The agent runs without GPUs'
# What an agent without GPUs logs once when the controller serves it an armed
# answer, and what an agent on a driver that is not real logs at every such
# answer instead.
readonly SELECTED='this node is selected for destructive actions (spec.safety.destructiveExecution.nodeSelector), but the agent found no NVIDIA GPU on it, so it stays unarmed'
readonly NOT_REAL='controller served an armed answer but this agent runs a non-real GPU driver; staying unarmed'
tag=agent-without-gpu-$$

note() { printf 'kind-agent-without-gpu: %s\n' "$*"; }
die() { printf 'kind-agent-without-gpu FAIL: %s\n' "$*" >&2; exit 1; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/kubeneuron-agent-without-gpu.XXXXXX")
pf_pid=
created=0
# collect_diagnostics: on a failed run, save what the CI artifact step would
# otherwise miss, since the cluster is deleted before that step runs.
collect_diagnostics() {
	local dir=${KIND_ARTIFACTS_DIR:-} pod
	[[ -n $dir ]] || return 0
	mkdir -p "$dir" || return 0
	"$KUBECTL_BIN" get nodes -o wide --show-labels >"$dir/agent-without-gpu-nodes.txt" 2>&1 || true
	"$KUBECTL_BIN" -n "$NS" get deployments,daemonsets,pods -o wide >"$dir/agent-without-gpu-resources.txt" 2>&1 || true
	"$KUBECTL_BIN" get kubeneurons -o yaml >"$dir/agent-without-gpu-objects.yaml" 2>&1 || true
	"$KUBECTL_BIN" get events --all-namespaces --sort-by=.lastTimestamp >"$dir/agent-without-gpu-events.txt" 2>&1 || true
	for pod in $("$KUBECTL_BIN" -n "$NS" get pods -o name 2>/dev/null); do
		"$KUBECTL_BIN" -n "$NS" logs "$pod" --all-containers --tail=-1 >"$dir/agent-without-gpu-${pod#pod/}.log" 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" logs "$pod" --all-containers --tail=-1 --previous >"$dir/agent-without-gpu-${pod#pod/}-previous.log" 2>&1 || true
	done
}
cleanup() {
	local status=$?
	[[ -z $pf_pid ]] || { kill "$pf_pid" 2>/dev/null || true; wait "$pf_pid" 2>/dev/null || true; }
	if ((status != 0 && created)); then
		"$KUBECTL_BIN" -n "$NS" get daemonsets,pods -o wide 2>&1 || true
		collect_diagnostics
	fi
	if ((created)) && [[ ${KEEP_CLUSTER:-0} != 1 ]]; then
		"$KIND_BIN" delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
	fi
	"$DOCKER_BIN" rmi "kubeneuron-operator:$tag" "kubeneuron-controller:$tag" "kubeneuron-agent:$tag" >/dev/null 2>&1 || true
	rm -rf -- "$work"
}
trap cleanup EXIT

for command in "$KIND_BIN" "$KUBECTL_BIN" "$DOCKER_BIN" "$JQ_BIN" "$GO_BIN" curl git; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done
[[ $CLUSTER_NAME =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || die "unsafe CLUSTER_NAME: $CLUSTER_NAME"
[[ $BUILD_IMAGES == 0 || $BUILD_IMAGES == 1 ]] || die "BUILD_IMAGES must be 0 or 1"

if ((BUILD_IMAGES)); then
	note "building this tree's images and the synthetic nvidia-smi"
	for target in operator controller agent; do
		"$DOCKER_BIN" build --quiet --target "$target" --tag "kubeneuron-$target:$tag" \
			--file "$REPO_ROOT/build/Dockerfile" "$REPO_ROOT" >/dev/null
	done
else
	note "using this tree's images built before; building the synthetic nvidia-smi"
	for target_and_image in "operator=${OPERATOR_IMAGE:-}" "controller=${CONTROLLER_IMAGE:-}" "agent=${AGENT_IMAGE:-}"; do
		target=${target_and_image%%=*}
		image=${target_and_image#*=}
		"$DOCKER_BIN" image inspect "$image" >/dev/null 2>&1 ||
			die "BUILD_IMAGES=0 but the local $target image is absent: '$image'"
		"$DOCKER_BIN" tag "$image" "kubeneuron-$target:$tag"
	done
fi
# The synthetic nvidia-smi runs in the agent's distroless container, which has
# no shell: a static binary for the architecture the kind node runs on.
arch=$("$DOCKER_BIN" version --format '{{.Server.Arch}}')
[[ $arch == amd64 || $arch == arm64 ]] || die "unsupported node architecture: $arch"
(cd "$REPO_ROOT" &&
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -o "$work/nvidia-smi" ./test/replacement/smi)

printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n- role: worker\n- role: worker\n' >"$work/kind.yaml"
export KUBECONFIG="$work/kubeconfig"
# Set only once the create succeeded: a create that fails on an existing
# cluster of the same name must not delete it.
quiet_step "kind create cluster" "$KIND_BIN" create cluster --name "$CLUSTER_NAME" --image "$NODE_IMAGE" --config "$work/kind.yaml" \
	--kubeconfig "$work/kubeconfig" --wait "${TIMEOUT_SECONDS}s"
created=1
quiet_step "kind load docker-image" "$KIND_BIN" load docker-image --name "$CLUSTER_NAME" \
	"kubeneuron-operator:$tag" "kubeneuron-controller:$tag" "kubeneuron-agent:$tag"
control_plane=$("$KUBECTL_BIN" get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[*].metadata.name}')
read -r gpu_worker cpu_worker extra < <("$KUBECTL_BIN" get nodes -l '!node-role.kubernetes.io/control-plane' \
	-o jsonpath='{.items[*].metadata.name}') || true
[[ $control_plane =~ ^[a-z0-9.-]+$ && $gpu_worker =~ ^[a-z0-9.-]+$ && $cpu_worker =~ ^[a-z0-9.-]+$ && -z ${extra:-} ]] ||
	die "want one control plane and two workers, got '$control_plane' and '$gpu_worker $cpu_worker ${extra:-}'"
# An NVIDIA display or 3D controller on the PCI bus the nodes share, found as
# the agent finds it, would stop the agents without nvidia-smi.
host_gpu=$("$DOCKER_BIN" exec "$cpu_worker" sh -c 'for d in /sys/bus/pci/devices/*; do
	[ -r "$d/vendor" ] && [ "$(cat "$d/vendor")" = 0x10de ] && case $(cat "$d/class" 2>/dev/null) in 0x03*) echo "${d##*/}" ;; esac
done; true')
[[ -z $host_gpu ]] || die "this machine has an NVIDIA GPU on its PCI bus ($(tr '\n' ' ' <<<"$host_gpu")), which the kind nodes share: the agents without nvidia-smi exit with status 78 here, as they should. Run this check on a machine without one, as CI does"
"$KUBECTL_BIN" patch node "$gpu_worker" --subresource=status --type=json \
	-p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]' >/dev/null
# binDir and libDirs must exist on every node before the agent Pods mount
# them. libDirs[0] is also mounted at /lib64: an empty directory, as the agent
# and the synthetic nvidia-smi are static. The label is the one the
# destructiveExecution nodeSelector selects.
for node in "$control_plane" "$gpu_worker" "$cpu_worker"; do
	"$DOCKER_BIN" exec "$node" mkdir -p "$TOOLS/bin" "$TOOLS/lib"
	"$KUBECTL_BIN" label node "$node" "$NODE_LABEL=true" >/dev/null
done
"$DOCKER_BIN" cp "$work/nvidia-smi" "$gpu_worker:$TOOLS/bin/nvidia-smi" >/dev/null
"$DOCKER_BIN" exec "$gpu_worker" chmod 0755 "$TOOLS/bin/nvidia-smi"

# The operator with this tree's image, managing installations in $NS, as
# hack/kind-dcgm-wiring.sh deploys it.
"$KUBECTL_BIN" apply -k "$REPO_ROOT/config/crd" >/dev/null
"$KUBECTL_BIN" apply -f "$REPO_ROOT/config/default/namespace.yaml" >/dev/null
"$KUBECTL_BIN" apply -k "$REPO_ROOT/config/rbac" >/dev/null
sed -E -e "s|image: [A-Za-z0-9._/-]+/operator:[A-Za-z0-9._-]+(@sha256:[a-f0-9]+)?|image: kubeneuron-operator:$tag|" \
	-e "s|--installation-namespaces=kube-neuron\$|--installation-namespaces=kube-neuron,$NS|" \
	"$REPO_ROOT/config/default/operator_deployment.yaml" >"$work/operator.yaml"
grep -Fq "image: kubeneuron-operator:$tag" "$work/operator.yaml" || die "operator image substitution failed"
grep -Fq -- "--installation-namespaces=kube-neuron,$NS" "$work/operator.yaml" || die "operator namespace substitution failed"
"$KUBECTL_BIN" create namespace "$NS" --dry-run=client -o yaml | "$KUBECTL_BIN" apply -f - >/dev/null
"$KUBECTL_BIN" -n "$NS" create rolebinding kubeneuron-operator-namespace \
	--clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator \
	--dry-run=client -o yaml | "$KUBECTL_BIN" apply -f - >/dev/null
"$KUBECTL_BIN" apply -f "$work/operator.yaml" >/dev/null
"$KUBECTL_BIN" -n kube-neuron patch deployment kubeneuron-operator --type=strategic \
	-p '{"spec":{"template":{"spec":{"containers":[{"name":"operator","imagePullPolicy":"Never"}]}}}}' >/dev/null
"$KUBECTL_BIN" -n kube-neuron rollout status deployment/kubeneuron-operator --timeout="${TIMEOUT_SECONDS}s" >/dev/null

note "installing with --policy-pack bare-metal-alpha"
# Install log carries generated credentials: never print it.
(cd "$work" && bash "$REPO_ROOT/deploy/install.sh" --name "$NAME" --namespace "$NS" \
	--manifest "$REPO_ROOT/config/default/namespace.yaml" --admin '' --policy-pack bare-metal-alpha \
	--controller-image "kubeneuron-controller:$tag" --agent-image "kubeneuron-agent:$tag") \
	>"$work/install.log" 2>&1 || die "install.sh failed (credential-bearing log withheld)"
[[ $("$KUBECTL_BIN" get kubeneuron "$NAME" -o jsonpath='{.spec.safety.nodeLevelActions}') == true ]] ||
	die "install.sh did not turn on node-level actions for the installation"
# Host tooling on every node and no agent nodeSelector. Enabled, with a
# destructiveExecution nodeSelector that selects every node, so that the
# controller serves every agent an armed answer. The journal variants are
# hack/kind-journal.sh's subject: without them one DaemonSet keeps the agent
# Pods.
"$KUBECTL_BIN" patch kubeneuron "$NAME" --type=merge -p "$("$JQ_BIN" -nc \
	--arg label "$NODE_LABEL" --arg tools "$TOOLS" '{spec: {
	  safety: {executionMode: "Enabled", destructiveExecution: {nodeSelector: {($label): "true"},
	    acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}},
	  agent: {nodeSelector: null, kernelLog: {journal: {enabled: false}},
	    hostTooling: {binDir: "\($tools)/bin", libDirs: ["\($tools)/lib"]}}}}')" >/dev/null

# wait_for runs a check until it passes; on timeout it shows the check's
# last error output.
wait_for() {
	local what=$1 deadline=$((SECONDS + TIMEOUT_SECONDS))
	shift
	until "$@" 2>"$work/check.err"; do
		if ((SECONDS >= deadline)); then
			[[ -s $work/check.err ]] && sed 's/^/  check: /' "$work/check.err" | tail -20 >&2
			die "timed out waiting for $what"
		fi
		sleep 2
	done
}
# agents_ready: one Ready agent Pod on each node, each given
# --require-real-driver, and no other agent Pod.
agents_ready() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "$AGENTS" -o json >"$work/agents.json" &&
		"$JQ_BIN" -e --arg a "$control_plane" --arg b "$gpu_worker" --arg c "$cpu_worker" '
	  [.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
	  ([$pods[].spec.nodeName] | sort) == ([$a, $b, $c] | sort) and
	  all($pods[]; any(.status.conditions[]?; .type == "Ready" and .status == "True") and
	    any(.spec.containers[]; .name == "agent" and any(.args[]; . == "--require-real-driver")))' \
			"$work/agents.json" >/dev/null
}
wait_for "a Ready agent with --require-real-driver on each node" agents_ready
installation_ready() {
	"$KUBECTL_BIN" get kubeneuron "$NAME" -o json | "$JQ_BIN" -e '.metadata.generation as $generation |
	  any(.status.conditions[]?; .type == "Ready" and .status == "True" and .observedGeneration == $generation)' >/dev/null
}
wait_for "the installation to be Ready" installation_ready
note "PASS: a Ready agent with --require-real-driver runs on each node, and the installation is Ready"

"$KUBECTL_BIN" -n "$NS" port-forward "service/$NAME-controller" :8080 >"$work/forward.log" 2>&1 &
pf_pid=$!
forwarded() {
	port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> 8080.*/\1/p' "$work/forward.log" | head -1)
	[[ -n $port ]]
}
wait_for "the controller port-forward" forwarded
"$KUBECTL_BIN" -n "$NS" get secret "$NAME-operator-api-token" -o jsonpath='{.data.token}' | base64 --decode >"$work/token"
printf 'Authorization: Bearer %s\n' "$(<"$work/token")" >"$work/header"
# api <path>: the controller API's answer.
api() { curl --silent --show-error --fail --noproxy '*' --max-time 10 -H "@$work/header" "http://127.0.0.1:$port/api/v1/$1"; }

not_applicable() {
	api "nodes/$cpu_worker/readiness" >"$work/readiness.json" &&
		"$JQ_BIN" -e '.decision.state == "NotApplicable" and .decision.reason_codes == ["NoAccelerators"]' "$work/readiness.json" >/dev/null
}
wait_for "readiness to show $cpu_worker as NotApplicable with NoAccelerators" not_applicable
note "PASS: readiness shows $cpu_worker as NotApplicable with NoAccelerators"

# armed: the controller's inventory row of the first worker, which its agent
# registered, lists one GPU and shows the agent armed.
armed() {
	api "nodes/$gpu_worker" >"$work/node.json" &&
		"$JQ_BIN" -e '.inventory_source == "agent" and (.gpus | length) == 1 and .agent_arming == "armed"' "$work/node.json" >/dev/null
}
wait_for "the agent on $gpu_worker to register one GPU and be armed" armed
note "PASS: the agent on $gpu_worker registers the synthetic GPU and is armed"
# agent_pod <node>: the name of the agent Pod on the node.
agent_pod() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "$AGENTS" -o json | "$JQ_BIN" -r --arg node "$1" \
		'.items[] | select(.metadata.deletionTimestamp == null and .spec.nodeName == $node) | .metadata.name'
}
# selected <node>: the node's agent registered no GPU and is unarmed, and it
# said that the node is selected for destructive actions: the same selector
# selects every node.
selected() {
	api "nodes/$1" >"$work/node.json" &&
		"$JQ_BIN" -e '.inventory_source == "agent" and (.gpus // [] | length) == 0 and .agent_arming == "unarmed"' "$work/node.json" >/dev/null &&
		"$KUBECTL_BIN" -n "$NS" logs "$(agent_pod "$1")" -c agent --tail=-1 >"$work/selected.log" &&
		grep -qF -- "$SELECTED" "$work/selected.log"
}
# registered_again <node>: the controller registered the node's agent again,
# with another armed answer, after the agent said so; compared in whole
# seconds.
registered_again() {
	local said
	"$KUBECTL_BIN" -n "$NS" logs "$(agent_pod "$1")" -c agent --tail=-1 >"$work/selected.log" &&
		said=$("$JQ_BIN" -nrR --arg selected "$SELECTED" '[inputs | fromjson? |
		  select(.msg? | type == "string" and contains($selected)) | .time] | first // empty' "$work/selected.log") &&
		[[ -n $said ]] && api "nodes/$1" >"$work/node.json" &&
		"$JQ_BIN" -e --arg said "$said" 'def seconds: sub("\\.[0-9]+"; "") | sub("\\+00:00$"; "Z") | fromdateiso8601;
		  (.agent_last_seen | seconds) > ($said | seconds)' "$work/node.json" >/dev/null
}
for node in "$cpu_worker" "$control_plane"; do
	wait_for "the agent on $node to register no GPU and say that it stays unarmed" selected "$node"
	wait_for "another registration of the agent on $node" registered_again "$node"
done
note "PASS: the agents on $cpu_worker and $control_plane register no GPU and stay unarmed, though the controller serves them an armed answer"

# Checked last, after the waits above, so that an agent that restarts soon
# after it starts is caught.
"$KUBECTL_BIN" -n "$NS" get pods -l "$AGENTS" -o json >"$work/agents.json"
for node in "$control_plane" "$gpu_worker" "$cpu_worker"; do
	pod=$("$JQ_BIN" -r --arg node "$node" '.items[] | select(.metadata.deletionTimestamp == null and .spec.nodeName == $node) | .metadata.name' "$work/agents.json")
	restarts=$("$JQ_BIN" -r --arg pod "$pod" '.items[] | select(.metadata.name == $pod) | [.status.containerStatuses[] | select(.name == "agent") | .restartCount] | add' "$work/agents.json")
	[[ $restarts == 0 ]] || die "the agent on $node restarted $restarts times"
	"$KUBECTL_BIN" -n "$NS" logs "$pod" -c agent --tail=-1 >"$work/agent-$node.log"
	said=$(grep -cF -- "$IDLE" "$work/agent-$node.log" || true)
	want=1
	[[ $node != "$gpu_worker" ]] || want=0
	[[ $said == "$want" ]] || die "the agent on $node said $said times, not $want, that it runs without GPUs"
	said=$(grep -cF -- "$SELECTED" "$work/agent-$node.log" || true)
	[[ $said == "$want" ]] || die "the agent on $node said $said times, not $want, that its node is selected for destructive actions but has no NVIDIA GPU"
	! grep -qF -- "$NOT_REAL" "$work/agent-$node.log" || die "the agent on $node logged the error of a driver that is not real"
done
for line in "$IDLE" "$SELECTED"; do
	note "the agent on $cpu_worker said: $("$JQ_BIN" -rR --arg line "$line" 'fromjson? | .msg? // "" | select(type == "string" and contains($line))' "$work/agent-$cpu_worker.log")"
done
note "PASS: the agents without nvidia-smi on $cpu_worker and $control_plane did not restart, and each said once that it runs without GPUs and once that its node is selected for destructive actions; the agent on $gpu_worker said neither, and no agent logged the error of a driver that is not real"
