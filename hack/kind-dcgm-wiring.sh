#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
# The wiring of the DCGM diagnostic on a real kind cluster with node-level
# actions: one control plane and one worker, installed with --policy-pack
# bare-metal-alpha and run with executionMode Enabled. Our test double of the
# dcgmi client, test/dcgm-wiring/kubeneuron-test-dcgmi, and the synthetic
# nvidia-smi of test/replacement/smi are in the worker's
# spec.agent.hostTooling.binDir, and dcgmiPath points at the double. Checks:
#
#   1. the privileged agent attests the double: the worker's NVIDIA report
#      names the double's version and gives no DCGM reason, and the double
#      recorded discovery with the endpoint; the report gives the GPU's
#      persistence mode as the double's dmon gives it, on, off or none,
#      and the worker's readiness has the persistence mode hint only for
#      off;
#   2. `kubeneuronctl health-check --profile Quick` asks the double for its
#      diag help, runs it as `diag --host <dcgmEndpoint> -r 1 -j` and
#      completes with the outcome that the diagnostic's tests passed,
#      although the synthetic GPU cannot be reset. DryRun and pause block
#      Quick with their own reasons and allow Passive. Pause also cancels a
#      queued Quick before the agent receives it, and a Quick completes after
#      returning to Enabled. A memory failure takes one run. A sole software
#      failure with code 29 takes two: a passing retry records the exclusion,
#      and a rejected parameter preserves the first failure. Both cases leave
#      persistence mode off. When help does not list --json, the agent
#      runs it without -j and the Quick completes as before -j, and when it
#      then fails, the Quick says that its result could not be read, or,
#      while the worker's report says persistence mode is off, that the
#      report says so;
#   3. a RunDiag step, once approved, runs the double as
#      `diag --host <dcgmEndpoint> -r 1 -j`, passes with its output, and the
#      incident goes on to verify; the serial number in the double's output
#      is in neither the incident's diagnostics nor the agent's journal;
#   4. when the double fails the diagnostic, the step fails and the incident
#      escalates to the playbook its onFailure names;
#   5. with the double removed from binDir while the node's last NVIDIA report
#      still attests it, the agent refuses the step with no_dcgm_client, and
#      the incident goes to NEEDS_HUMAN without escalating;
#   6. once a fresh report says DCGM does not answer, the incident goes to
#      NEEDS_HUMAN before the step is sent, without escalating;
#   7. with the double back in binDir but no dcgmiPath, the agent has no
#      client, and a Quick health check is blocked with nothing queued,
#      as RuntimeNotReady for the missing client;
#   8. an uninstall with --delete-data leaves no file in the agent's state
#      directory on the worker, the double's record included.
#
# CPU-only: no DCGM runs and no GPU is tested; this checks the wiring, not
# DCGM. Needs docker, kind, kubectl, jq, curl, openssl, git and go.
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
CLUSTER_NAME=${CLUSTER_NAME:-kn-dcgm-wiring-$$}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-300}
# The same immutable node image hack/kind-integration.sh pins.
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'
readonly NAME=dcgm NS=kubeneuron-dcgm
readonly AGENTS="app.kubernetes.io/instance=$NAME,app.kubernetes.io/component in (agent,agent-detect-journal-var,agent-detect-journal-run)"
# The worker carries NODE_LABEL for the agent and destructive execution, and
# PROFILE_LABEL for the AcceleratorRuntimeProfile, which check 4 takes off.
readonly NODE_LABEL=kubeneuron.io/dcgm-wiring PROFILE_LABEL=kubeneuron.io/dcgm-wiring-profile
# On the worker: the host tooling, and the double's record in the agent's
# state directory, which is the same host path in the agent's container.
readonly TOOLS=/opt/kubeneuron-dcgm-wiring STATE_DIR=/var/lib/kube-neuron DOUBLE=kubeneuron-test-dcgmi
readonly RECORD=$STATE_DIR/$DOUBLE ENDPOINT=127.0.0.1:5555
# The made-up serial number the double gives its GPU (Serial in its main.go).
readonly DOUBLE_SERIAL=KNTEST-DOUBLE-SERIAL-0001
# The outcomes of a Quick health check, as internal/operations writes them.
readonly QUICK_COMPLETED="diagnostic ended without an error, but KubeNeuron has no passing reading of its result. This outcome does not say that any DCGM test passed. No KubeNeuron command shows the raw output; the agent writes it to its action journal on the node, /var/lib/kube-neuron/actions.jsonl, in the record with this health check's ID"
readonly QUICK_PASSED="diagnostic completed; the DCGM tests that ran passed"
readonly QUICK_EXCLUDED="diagnostic completed on a second run without DCGM's persistence-mode requirement; the DCGM tests that ran passed. In the first run DCGM's software test failed: DCGM reported that persistence mode is disabled for a GPU on the node. See docs/operations.md#gpu-persistence-mode-and-dcgms-software-test. This outcome does not say that persistence mode is on"
readonly QUICK_FAILED_MEMORY="DCGM's memory test failed"
readonly QUICK_UNREAD_NOJSON="diagnostic failed and its result could not be read: the DCGM client on this node has no JSON output for diagnostics. KubeNeuron could not identify the failed test. This outcome does not say that the GPU is faulty. Use a DCGM version whose dcgmi diag accepts --json, then run the check again"
# The double's one GPU has index 0.
readonly QUICK_UNREAD_PERSISTENCE="diagnostic failed and its result could not be read; the agent's latest report shows DCGM reading persistence mode off on GPU 0. KubeNeuron could not identify the failed test. DCGM's software test can fail a GPU with persistence mode off: see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test. This outcome does not say that the GPU is faulty"
readonly QUICK_PERSISTENCE="DCGM's software test failed: DCGM reported that persistence mode is disabled for a GPU on the node. Whether persistence mode is on depends on how the driver was installed on the node: see docs/operations.md#gpu-persistence-mode-and-dcgms-software-test"
# The double's Version as the agent normalizes it, and the synthetic driver.
readonly RUNTIME_VERSION=dcgm-0.0.1-kubeneuron-test DRIVER_VERSION=580.178.04
readonly ACTOR=kind-dcgm-wiring
tag=dcgm-wiring-$$

note() { printf 'kind-dcgm-wiring: %s\n' "$*"; }
die() { printf 'kind-dcgm-wiring FAIL: %s\n' "$*" >&2; exit 1; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/kubeneuron-dcgm-wiring.XXXXXX")
pf_pid=
created=0
worker=
# The agent process on the worker while the pause check holds it stopped.
stopped_pid=
# collect_diagnostics: on a failed run, save what the CI artifact step would
# otherwise miss, since the cluster is deleted before that step runs.
collect_diagnostics() {
	local dir=${KIND_ARTIFACTS_DIR:-} pod
	[[ -n $dir ]] || return 0
	mkdir -p "$dir" || return 0
	"$KUBECTL_BIN" get nodes -o wide --show-labels >"$dir/dcgm-wiring-nodes.txt" 2>&1 || true
	"$KUBECTL_BIN" -n "$NS" get deployments,daemonsets,pods -o wide >"$dir/dcgm-wiring-resources.txt" 2>&1 || true
	"$KUBECTL_BIN" get kubeneurons,acceleratorruntimeprofiles,gpuplaybooks,gpuremediationpolicies -o yaml >"$dir/dcgm-wiring-objects.yaml" 2>&1 || true
	"$KUBECTL_BIN" -n "$NS" get daemonsets -o yaml >"$dir/dcgm-wiring-daemonsets.yaml" 2>&1 || true
	"$KUBECTL_BIN" get events --all-namespaces --sort-by=.lastTimestamp >"$dir/dcgm-wiring-events.txt" 2>&1 || true
	for pod in $("$KUBECTL_BIN" -n "$NS" get pods -o name 2>/dev/null); do
		"$KUBECTL_BIN" -n "$NS" logs "$pod" --all-containers --tail=-1 >"$dir/dcgm-wiring-${pod#pod/}.log" 2>&1 || true
	done
	if [[ -n $worker ]]; then
		"$DOCKER_BIN" exec "$worker" sh -c "ls -la $TOOLS/bin $RECORD; cat $RECORD/calls" >"$dir/dcgm-wiring-double.txt" 2>&1 || true
	fi
	cp "$work"/incident-*.json "$work"/health-*.json "$work"/report.json "$dir/" 2>/dev/null || true
}
cleanup() {
	local status=$?
	# A run that fails while the agent is stopped resumes it first: the
	# diagnostics would otherwise show an agent that this script froze, and
	# a stopped process can hold up the deletion of the cluster.
	[[ -z $stopped_pid ]] || "$DOCKER_BIN" exec "$worker" kill -CONT "$stopped_pid" >/dev/null 2>&1 || true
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

for command in "$KIND_BIN" "$KUBECTL_BIN" "$DOCKER_BIN" "$JQ_BIN" "$GO_BIN" curl openssl git; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done
[[ $CLUSTER_NAME =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || die "unsafe CLUSTER_NAME: $CLUSTER_NAME"
[[ $BUILD_IMAGES == 0 || $BUILD_IMAGES == 1 ]] || die "BUILD_IMAGES must be 0 or 1"

if ((BUILD_IMAGES)); then
	note "building this tree's images and kubeneuronctl, the double and the synthetic nvidia-smi"
	for target in operator controller agent; do
		"$DOCKER_BIN" build --quiet --target "$target" --tag "kubeneuron-$target:$tag" \
			--file "$REPO_ROOT/build/Dockerfile" "$REPO_ROOT" >/dev/null
	done
else
	note "using this tree's images built before; building kubeneuronctl, the double and the synthetic nvidia-smi"
	for target_and_image in "operator=${OPERATOR_IMAGE:-}" "controller=${CONTROLLER_IMAGE:-}" "agent=${AGENT_IMAGE:-}"; do
		target=${target_and_image%%=*}
		image=${target_and_image#*=}
		"$DOCKER_BIN" image inspect "$image" >/dev/null 2>&1 ||
			die "BUILD_IMAGES=0 but the local $target image is absent: '$image'"
		"$DOCKER_BIN" tag "$image" "kubeneuron-$target:$tag"
	done
fi
# The double and the synthetic nvidia-smi run in the agent's distroless
# container, which has no shell: static binaries for the architecture the kind
# node runs on. kubeneuronctl runs here.
arch=$("$DOCKER_BIN" version --format '{{.Server.Arch}}')
[[ $arch == amd64 || $arch == arm64 ]] || die "unsupported node architecture: $arch"
(cd "$REPO_ROOT" &&
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -o "$work/$DOUBLE" ./test/dcgm-wiring/kubeneuron-test-dcgmi &&
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -o "$work/nvidia-smi" ./test/replacement/smi &&
	"$GO_BIN" build -trimpath -o "$work/kubeneuronctl" ./cmd/kubeneuronctl)

printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n- role: worker\n' >"$work/kind.yaml"
export KUBECONFIG="$work/kubeconfig"
# Set only once the create succeeded: a create that fails on an existing
# cluster of the same name must not delete it.
quiet_step "kind create cluster" "$KIND_BIN" create cluster --name "$CLUSTER_NAME" --image "$NODE_IMAGE" --config "$work/kind.yaml" \
	--kubeconfig "$work/kubeconfig" --wait "${TIMEOUT_SECONDS}s"
created=1
quiet_step "kind load docker-image" "$KIND_BIN" load docker-image --name "$CLUSTER_NAME" \
	"kubeneuron-operator:$tag" "kubeneuron-controller:$tag" "kubeneuron-agent:$tag"
worker=$("$KUBECTL_BIN" get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[*].metadata.name}')
[[ $worker =~ ^[a-z0-9.-]+$ ]] || die "want one worker, got '$worker'"
"$KUBECTL_BIN" patch node "$worker" --subresource=status --type=json \
	-p '[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"1"}]' >/dev/null
"$KUBECTL_BIN" label node "$worker" "$NODE_LABEL=true" "$PROFILE_LABEL=true" >/dev/null
# binDir and libDirs must exist before the agent Pod mounts them. libDirs[0]
# is also mounted at /lib64: an empty directory, as the agent, the double and
# the synthetic nvidia-smi are static.
"$DOCKER_BIN" exec "$worker" mkdir -p "$TOOLS/bin" "$TOOLS/lib"
"$DOCKER_BIN" cp "$work/$DOUBLE" "$worker:$TOOLS/bin/$DOUBLE" >/dev/null
"$DOCKER_BIN" cp "$work/nvidia-smi" "$worker:$TOOLS/bin/nvidia-smi" >/dev/null
"$DOCKER_BIN" exec "$worker" chmod 0755 "$TOOLS/bin/$DOUBLE" "$TOOLS/bin/nvidia-smi"

# The operator with this tree's image, managing installations in $NS, as
# hack/kind-journal.sh deploys it.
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
"$KUBECTL_BIN" -n kube-neuron get deployment kubeneuron-operator -o json |
	"$JQ_BIN" -e 'any(.spec.template.spec.containers[] | select(.name == "operator") | .args[]?; . == "--allow-node-level-actions=true")' >/dev/null ||
	die "install.sh did not let the operator allow node-level actions"
[[ $("$KUBECTL_BIN" get kubeneuron "$NAME" -o jsonpath='{.spec.safety.nodeLevelActions}') == true ]] ||
	die "install.sh did not turn on node-level actions for the installation"
# Enabled, so the step runs on the node rather than as a dry run; the agent on
# the worker only, with the double as its client. The journal variants are
# hack/kind-journal.sh's subject: without them one DaemonSet keeps the agent
# Pod in place.
"$KUBECTL_BIN" patch kubeneuron "$NAME" --type=merge -p "$("$JQ_BIN" -nc \
	--arg label "$NODE_LABEL" --arg tools "$TOOLS" --arg double "$DOUBLE" --arg endpoint "$ENDPOINT" '{spec: {
	  safety: {executionMode: "Enabled", destructiveExecution: {nodeSelector: {($label): "true"},
	    acknowledgement: "I understand these nodes may be reset, rebooted, or destroyed"}},
	  agent: {nodeSelector: {($label): "true"}, kernelLog: {journal: {enabled: false}},
	    hostTooling: {binDir: "\($tools)/bin", libDirs: ["\($tools)/lib"], dcgmEndpoint: $endpoint,
	      dcgmiPath: "\($tools)/bin/\($double)"}}}}')" >/dev/null
# The profile pins the double's version. Each check opens an incident of its
# own class, so no incident takes over another's: an incident of a class goes
# to RunDiag at level 1, with approval, and a failure escalates to a playbook
# whose step waits for an approval that never comes.
"$KUBECTL_BIN" apply -f - >/dev/null <<EOF
apiVersion: kubeneuron.io/v1alpha1
kind: AcceleratorRuntimeProfile
metadata: {name: dcgm-wiring}
spec:
  kubeNeuronRef: $NAME
  vendor: nvidia
  nodeSelector:
    matchLabels: {$PROFILE_LABEL: "true"}
  profileDigest: sha256:731685d65d0fdccc884c9f1efe72062c9c5d766adffdce06d583367ad67b7d72
  driverVersion: "$DRIVER_VERSION"
  runtimeVersion: "$RUNTIME_VERSION"
  maxReportAge: 5m
  allowedActions: []
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata: {name: dcgm-wiring-diag}
spec:
  kubeNeuronRef: $NAME
  target: Node
  steps:
    - name: diag
      action: RunDiag
      approval: Required
      timeout: 2m
      params: {diag_level: "1"}
  onFailure: {playbookRef: dcgm-wiring-after}
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata: {name: dcgm-wiring-after}
spec:
  kubeNeuronRef: $NAME
  target: Node
  steps:
    - name: after
      action: RunDiag
      approval: Required
      timeout: 2m
      params: {diag_level: "1"}
EOF
for class in pass fail refused unavailable; do
	"$KUBECTL_BIN" apply -f - >/dev/null <<EOF
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata: {name: dcgm-wiring-$class}
spec:
  kubeNeuronRef: $NAME
  priority: 1000
  mode: Approval
  match: {class: dcgm-wiring-$class}
  playbookRef: dcgm-wiring-diag
EOF
done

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
# agent_ready: one Ready agent Pod, on the worker, privileged, with the double
# as its client.
agent_ready() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "$AGENTS" -o json | "$JQ_BIN" -e --arg node "$worker" \
		--arg client "--nvidia-dcgmi=/host/nvidia/bin/$DOUBLE" --arg endpoint "--nvidia-dcgm-endpoint=$ENDPOINT" '
	  [.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
	  ($pods | length) == 1 and ($pods[0] | .spec.nodeName == $node and
	    any(.status.conditions[]?; .type == "Ready" and .status == "True") and
	    any(.spec.containers[]; .name == "agent" and .securityContext.privileged == true and
	      any(.args[]; . == $client) and any(.args[]; . == $endpoint)))' >/dev/null
}
wait_for "the privileged agent with the double on $worker" agent_ready
note "PASS: the agent on $worker runs privileged, with the double as its DCGM client"

forwarded() {
	port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> 8080.*/\1/p' "$work/forward.log" | head -1)
	[[ -n $port ]]
}
forward_controller() {
	if [[ -n $pf_pid ]]; then
		kill "$pf_pid" 2>/dev/null || true
		wait "$pf_pid" 2>/dev/null || true
	fi
	: >"$work/forward.log"
	"$KUBECTL_BIN" -n "$NS" port-forward "$1" :8080 >"$work/forward.log" 2>&1 &
	pf_pid=$!
	wait_for "the controller port-forward" forwarded
}
forward_controller "service/$NAME-controller"
"$KUBECTL_BIN" -n "$NS" get secret "$NAME-operator-api-token" -o jsonpath='{.data.token}' | base64 --decode >"$work/token"
printf 'Authorization: Bearer %s\n' "$(<"$work/token")" >"$work/header"
# api <path> [curl arguments]: the controller API's answer.
api() {
	local path=$1
	shift
	curl --silent --show-error --fail --noproxy '*' --max-time 10 -H "@$work/header" "$@" "http://127.0.0.1:$port/api/v1/$path"
}
# post <path> <JSON> [curl arguments]
post() {
	local path=$1 body=$2
	shift 2
	api "$path" -X POST -H 'Content-Type: application/json' -d "$body" "$@" >/dev/null
}
# ctl <arguments>: this tree's kubeneuronctl against the controller.
ctl() { "$work/kubeneuronctl" --server "http://127.0.0.1:$port" --token-file "$work/token" "$@"; }
calls() { "$DOCKER_BIN" exec "$worker" cat "$RECORD/calls"; }
# diag_calls: the diagnostics the double ran; its help is not one.
diag_calls() { calls | grep -c '^diag --host ' || true; }
# one_diag <before> <what> [<arguments>]: the double recorded one diag call
# more than <before>, with its help as the diag call before it, and it was
# `diag --host <dcgmEndpoint> <arguments>`, by default `-r 1 -j`. The
# agent's other calls, such as dmon, can come between the two.
one_diag() {
	local want="diag --host $ENDPOINT ${3:--r 1 -j}"
	calls >"$work/calls"
	[[ $(grep -c '^diag --host ' "$work/calls") == $(($1 + 1)) && $(grep '^diag --host ' "$work/calls" | tail -1) == "$want" &&
		$(grep '^diag ' "$work/calls" | tail -2 | head -1) == "diag --help" ]] ||
		die "the double did not record its help and one $want for $2: $(grep '^diag ' "$work/calls" | tr '\n' ';')"
}
# report: the worker's NVIDIA report, also kept in report.json.
report() {
	api "nodes/$worker/accelerators" | "$JQ_BIN" -e -c '[.[] | select(.vendor == "nvidia")] | select(length == 1) | .[0]' >"$work/report.json"
}
dcgm_reasons() { "$JQ_BIN" -r '[.readiness_reasons[]? | select(test("DCGM"))] | join("; ")' "$work/report.json"; }
attested() {
	report && "$JQ_BIN" -e --arg version "$RUNTIME_VERSION" --arg driver "$DRIVER_VERSION" \
		'.runtime_version == $version and .driver_version == $driver' "$work/report.json" >/dev/null &&
		[[ -z $(dcgm_reasons) ]]
}

wait_for "a report from $worker that attests the double" attested
calls >"$work/calls"
if ! grep -Fxq -- --version "$work/calls" || ! grep -Fxq -- "discovery --host $ENDPOINT -l" "$work/calls"; then
	die "the double did not record the agent's version and discovery probes: $(sort -u "$work/calls" | tr '\n' ';')"
fi
note "PASS: the report from $worker attests $RUNTIME_VERSION with no DCGM reason, from the double's answers"

# quick <file>: requests a Quick health check of the worker, with the answer
# in <file>.
quick() {
	ctl health-check "$worker" --profile Quick --actor "$ACTOR" --reason "checked by hack/kind-dcgm-wiring.sh" >"$1" ||
		die "kubeneuronctl health-check --profile Quick failed"
}
# health_check <id> <jq condition> [jq arguments]: the health check meets
# the condition.
health_check() {
	local id=$1 condition=$2
	shift 2
	ctl health-check show "$id" >"$work/$id.json" && "$JQ_BIN" -e "$@" "$condition" "$work/$id.json" >/dev/null
}
# The synthetic GPU has no PCI reset, so the report is degraded for that
# alone, which a diagnostic does not need.
"$JQ_BIN" -e '.readiness == "degraded" and .topology_safety == "verified-unpartitioned" and
  (.readiness_reasons | length > 0) and all(.readiness_reasons[]; startswith("physical-device reset unavailable: "))' \
	"$work/report.json" >/dev/null ||
	die "the report from $worker is not degraded only for the missing reset: $("$JQ_BIN" -c '{readiness, topology_safety, readiness_reasons}' "$work/report.json")"
# persistence_state <mode> <hint>: the worker's report gives the GPU's
# persistence mode as <mode>, empty for none, and its readiness has the
# persistence mode hint when <hint> is true and none when it is false.
persistence_state() {
	report && "$JQ_BIN" -e --arg mode "$1" '(.devices[0].attributes["nvidia.com/persistence-mode"] // "") == $mode' \
		"$work/report.json" >/dev/null &&
		api "nodes/$worker/readiness" >"$work/readiness.json" &&
		"$JQ_BIN" -e --argjson hint "$2" '([.hints[]? | select(.code == "PersistenceModeOff")] | length > 0) == $hint' \
			"$work/readiness.json" >/dev/null
}
# persistence_in_mode <words> <mode> <hint> [keep]: with the double in
# <words>, the report and the readiness meet persistence_state <mode> <hint>.
# With keep the double stays in <words>.
persistence_in_mode() {
	"$DOCKER_BIN" exec "$worker" sh -c "printf '%s\n' '$1' >$RECORD/mode"
	wait_for "persistence mode '$2' and hint $3 on $worker with the double in mode '$1'" persistence_state "$2" "$3"
	[ "${4:-}" = keep ] || "$DOCKER_BIN" exec "$worker" rm -f "$RECORD/mode"
	note "PASS: with the double in mode '$1', the report gives persistence mode '$2' and the readiness hint is $3"
}
# The synthetic nvidia-smi answers no persistence mode query, as the agent's
# container can say off where the host says on: the mode is DCGM's.
persistence_in_mode '' enabled false
grep -Fxq -- "dmon --host $ENDPOINT -e 66 -c 3" <(calls) ||
	die "the double did not record the agent's persistence mode probe: $(calls | sort -u | tr '\n' ';')"
persistence_in_mode pmoff disabled true
persistence_in_mode pmna '' false
# Freeze the agent in its container while its attestation is fresh. It cannot
# claim the queued check until the pause has taken effect.
before_stop=$(diag_calls)
agent_container=$("$DOCKER_BIN" exec "$worker" crictl ps --name '^agent$' -q)
agent_pid=$("$DOCKER_BIN" exec "$worker" crictl inspect "$agent_container" | "$JQ_BIN" -er '.info.pid | select(. > 1)')
stopped_pid=$agent_pid
"$DOCKER_BIN" exec "$worker" kill -STOP "$agent_pid"
quick "$work/before-pause.json"
queued_check=$("$JQ_BIN" -er 'select(.state == "queued" and .action_id != null) | .id' "$work/before-pause.json")
ctl pause --actor "$ACTOR"
"$DOCKER_BIN" exec "$worker" kill -CONT "$agent_pid"
stopped_pid=

stopped_checks() {
	local reason=$1 advice=$2
	quick "$work/stopped.json"
	"$JQ_BIN" -e --arg reason "$reason" --arg advice "$advice" '
	  .state == "blocked" and (.action_id // "") == "" and
	  .decision.reason_codes == [$reason] and (.outcome | contains($advice))' "$work/stopped.json" >/dev/null
	ctl health-check "$worker" --profile Passive --actor "$ACTOR" --reason "capture existing evidence" |
		"$JQ_BIN" -e '.state == "completed" and (.action_id // "") == ""' >/dev/null
	note "PASS: Quick blocked with $reason and no action; Passive completed"
}
stopped_checks HealthCheckPaused "kubeneuronctl resume"
wait_for "the queued Quick to be cancelled" health_check "$queued_check" '.state == "cancelled"'
"$JQ_BIN" -e --slurpfile blocked "$work/stopped.json" '
  .outcome == ("This check was cancelled before the agent received it: " + $blocked[0].decision.explanation)' "$work/$queued_check.json" >/dev/null ||
	die "queued Quick ended with: $("$JQ_BIN" -r .outcome "$work/$queued_check.json")"
ctl resume --actor "$ACTOR"
note "PASS: the queued Quick was cancelled with the pause explanation"

mode_loaded() {
	api runtime-config | "$JQ_BIN" -e --arg mode "$1" '.execution_mode == $mode' >/dev/null
}
set_mode() {
	"$KUBECTL_BIN" patch kubeneuron "$NAME" --type=merge -p "{\"spec\":{\"safety\":{\"executionMode\":\"$1\"}}}" >/dev/null
	wait_for "the controller to load $1" mode_loaded "$2"
}
set_mode DryRun dry-run
stopped_checks HealthCheckDryRun "spec.safety.executionMode to Enabled"
[[ $(diag_calls) == "$before_stop" ]] || die "the double ran a diagnostic during the stop checks"
set_mode Enabled enabled
wait_for "the agent to attest the double after enabling execution" attested
before=$(diag_calls)
quick "$work/health-quick.json"
health=$("$JQ_BIN" -e -r 'select(.state == "queued") | .id | select(test("^health-[0-9a-f-]+$"))' "$work/health-quick.json") ||
	die "the Quick health check was not queued: $("$JQ_BIN" -c '{state, outcome}' "$work/health-quick.json")"
wait_for "health check $health to finish" health_check "$health" '.state != "queued"'
health_check "$health" '.state == "completed"' ||
	die "health check $health ended $("$JQ_BIN" -c '{state, outcome}' "$work/$health.json")"
one_diag "$before" "health check $health"
"$JQ_BIN" -e --arg outcome "$QUICK_PASSED" '.outcome == $outcome and .diag_runs == 1 and .diag_reading == null' "$work/$health.json" >/dev/null ||
	die "health check $health completed with: $("$JQ_BIN" -r .outcome "$work/$health.json")"
note "PASS: kubeneuronctl health-check --profile Quick ran the double as diag --host $ENDPOINT -r 1 -j and completed: $QUICK_PASSED"

# quick_in_mode <mode> <state> <outcome> [<arguments> [<runs>]]: with the double in
# <mode>, a Quick health check ends in <state> with <outcome>, and the double
# ran `diag --host <dcgmEndpoint> <arguments>`.
quick_in_mode() {
	local mode=$1 state=$2 outcome=$3 args=${4:--r 1 -j} runs=${5:-1} reading=''
	[[ $outcome != "$QUICK_EXCLUDED" ]] || reading=persistence-mode-excluded
	"$DOCKER_BIN" exec "$worker" sh -c "printf '%s\n' '$mode' >$RECORD/mode"
	before=$(diag_calls)
	quick "$work/health-$mode.json"
	health=$("$JQ_BIN" -e -r 'select(.state == "queued") | .id' "$work/health-$mode.json") ||
		die "the Quick health check in mode $mode was not queued: $("$JQ_BIN" -c '{state, outcome}' "$work/health-$mode.json")"
	wait_for "health check $health to finish" health_check "$health" '.state != "queued"'
	health_check "$health" '.state == $state and .outcome == $outcome and .diag_runs == $runs and (.diag_reading // "") == $reading' \
		--arg state "$state" --arg outcome "$outcome" --argjson runs "$runs" --arg reading "$reading" ||
		die "health check $health in mode $mode ended $("$JQ_BIN" -c '{state, outcome}' "$work/$health.json")"
	if [[ $runs == 2 ]]; then
		local stock="diag --host $ENDPOINT $args"
		calls >"$work/calls"
		[[ $(grep -c '^diag --host ' "$work/calls") == $((before + 2)) &&
			$(grep '^diag ' "$work/calls" | tail -3) == "$(printf '%s\n' 'diag --help' "$stock" "$stock -p software.require_persistence_mode=false")" ]] ||
			die "expected stock and parameterized diagnostics for $health"
		persistence_state disabled true || die "expected mode off and its readiness hint after $health"
	else
		one_diag "$before" "health check $health in mode $mode" "$args"
	fi
	"$DOCKER_BIN" exec "$worker" rm -f "$RECORD/mode"
	note "PASS: with the double in mode $mode, a Quick health check ran diag --host $ENDPOINT $args and ended $state: $outcome"
}
quick_in_mode fail failed "$QUICK_FAILED_MEMORY"
persistence_in_mode 'persistence pmoff' disabled true keep
quick_in_mode 'persistence pmoff' completed "$QUICK_EXCLUDED" "-r 1 -j" 2
persistence_in_mode 'helpexit persistence pmoff rejectparam' disabled true keep
quick_in_mode 'helpexit persistence pmoff rejectparam' failed "$QUICK_PERSISTENCE" "-r 1 -j" 2
quick_in_mode nojson completed "$QUICK_COMPLETED" "-r 1"
# Wait for a mode-on report before checking the no-JSON outcome. The
# preceding retry cases left a fresh mode-off report in the controller.
persistence_in_mode 'nojson fail' enabled false keep
quick_in_mode 'nojson fail' failed "$QUICK_UNREAD_NOJSON" "-r 1"
# The mode stays pmoff from the report to the check's end, so the report the
# controller reads when the result arrives is fresh and says off.
persistence_in_mode 'nojson fail pmoff' disabled true keep
quick_in_mode 'nojson fail pmoff' failed "$QUICK_UNREAD_PERSISTENCE" "-r 1"

# incident_of <class>: sets id to the worker's one incident of the class.
incident_of() {
	id=$(api "incidents?node=$worker" | "$JQ_BIN" -e -r --arg class "$1" '
	  if . == null then [] elif type == "array" then . else .incidents end |
	  [.[] | select(.class == $class)] | select(length == 1) | .[0].id')
}
# The diagnostics route, which the operator API token may read: the step's
# output and a handover's cause are left out of the ordinary incident route.
detail() { api "incidents/$1/diagnostics" >"$work/incident-$1.json"; }
# incident <id> <jq condition> [jq arguments]: the incident's detail meets
# the condition.
incident() {
	local id=$1 condition=$2
	shift 2
	detail "$id" && "$JQ_BIN" -e "$@" "$condition" "$work/incident-$id.json" >/dev/null
}
# open_incident <class>: opens a manual incident of class dcgm-wiring-<class>
# on the worker, approves its RunDiag step once it waits for approval, and
# sets id.
open_incident() {
	local class=dcgm-wiring-$1
	post incidents "$("$JQ_BIN" -nc --arg node "$worker" --arg class "$class" --arg actor "$ACTOR" \
		'{node: $node, class: $class, actor: $actor}')"
	wait_for "the $class incident on $worker" incident_of "$class"
	wait_for "step diag of incident $id to wait for approval" incident "$id" \
		'.incident.state == "AWAITING_APPROVAL" and .approval_step == "diag" and (.incident.playbook | endswith("dcgm-wiring-diag"))'
	post "incidents/$id/approve" "$("$JQ_BIN" -nc --arg actor "$ACTOR" '{actor: $actor}')"
}
resolve() {
	post "incidents/$1/resolve" "$("$JQ_BIN" -nc --arg actor "$ACTOR" '{actor: $actor, reason: "checked by hack/kind-dcgm-wiring.sh"}')" \
		-H "Idempotency-Key: $ACTOR-$1"
	wait_for "incident $1 to resolve" incident "$1" '.incident.state == "RESOLVED"'
}
# handed_over <id> <cause>: the incident is with a person for that cause,
# with its playbook unchanged and no escalation.
handed_over() {
	incident "$1" '.incident.state == "NEEDS_HUMAN" and (.incident.playbook | endswith("dcgm-wiring-diag")) and
	  all(.audit[]; .action != "escalate") and any(.audit[]; .to_state == "NEEDS_HUMAN" and .params.cause == $cause)' \
		--arg cause "$2"
}

before=$(diag_calls)
open_incident pass
wait_for "step diag of incident $id to pass" incident "$id" \
	'any(.audit[]; .action == "diag" and .to_state == "VERIFYING" and (.params["kubeneuron.detail"] // "" | contains("kubeneuron-test-dcgmi: level 1, no GPU was tested")))'
one_diag "$before" "incident $id"
! grep -q "$DOUBLE_SERIAL" "$work/incident-$id.json" ||
	die "the diagnostics of incident $id hold the double's serial number"
! "$DOCKER_BIN" exec "$worker" grep -q "$DOUBLE_SERIAL" "$STATE_DIR/actions.jsonl" ||
	die "the agent's journal on $worker holds the double's serial number"
resolve "$id"
note "PASS: RunDiag ran the double as diag --host $ENDPOINT -r 1 -j and passed with its output, without the serial number"

"$DOCKER_BIN" exec "$worker" sh -c "printf 'fail\n' >$RECORD/mode"
before=$(diag_calls)
open_incident fail
wait_for "incident $id to escalate after its diag step failed" incident "$id" '
  .incident.state == "AWAITING_APPROVAL" and .approval_step == "after" and (.incident.playbook | endswith("dcgm-wiring-after")) and
  any(.audit[]; .action == "diag" and (.result // "" | startswith("FAILED: "))) and
  any(.audit[]; .action == "escalate" and (.result | test("dcgm-wiring-diag -> [^ ]*dcgm-wiring-after")))'
[[ $(diag_calls) == $((before + 1)) ]] || die "the double did not record the failed diag of incident $id"
"$DOCKER_BIN" exec "$worker" rm -f "$RECORD/mode"
resolve "$id"
note "PASS: a failed diagnostic failed the step and escalated to dcgm-wiring-after"

# With no profile for the node the agent holds its NVIDIA reports, so the
# last one, which attests the double, stays the node's report while the
# client is removed. Held: unchanged for more than two report intervals
# (30 s, 10 % jitter).
"$KUBECTL_BIN" label node "$worker" "$PROFILE_LABEL-" >/dev/null
last=''
held_since=$SECONDS
held() {
	local at
	report && at=$("$JQ_BIN" -r .observed_at "$work/report.json") || return 1
	[[ $at == "$last" ]] || { last=$at; held_since=$SECONDS; }
	((SECONDS - held_since >= 75))
}
wait_for "the agent on $worker to hold its NVIDIA reports" held
"$DOCKER_BIN" exec "$worker" rm "$TOOLS/bin/$DOUBLE"
attested || die "the node's report changed after the client was removed: $(dcgm_reasons)"
before=$(diag_calls)
open_incident refused
wait_for "incident $id to go to a person after the agent refused" \
	handed_over "$id" "the agent refused run_diag: no_dcgm_client"
[[ $(diag_calls) == "$before" ]] || die "a diag was recorded with no client in binDir"
resolve "$id"
note "PASS: with no client, the agent refused RunDiag with no_dcgm_client and the incident went to NEEDS_HUMAN without escalating"

"$KUBECTL_BIN" label node "$worker" "$PROFILE_LABEL=true" >/dev/null
unanswered() { report && [[ -n $(dcgm_reasons) ]]; }
wait_for "a report from $worker that says DCGM does not answer" unanswered
note "the report from $worker now says: $(dcgm_reasons)"
open_incident unavailable
wait_for "incident $id to go to a person before its step is sent" \
	handed_over "$id" "a fresh NVIDIA report from the node says DCGM does not answer the agent"
resolve "$id"
note "PASS: with a fresh report that DCGM does not answer, the incident went to NEEDS_HUMAN before the step, without escalating"

# The double goes back into binDir and dcgmiPath comes off. The agent then has
# no client: its image carries none, and without dcgmiPath it runs nothing
# from binDir as one. The path change also replaces the controller Pod.
"$DOCKER_BIN" cp "$work/$DOUBLE" "$worker:$TOOLS/bin/$DOUBLE" >/dev/null
"$DOCKER_BIN" exec "$worker" chmod 0755 "$TOOLS/bin/$DOUBLE"
wait_for "a report from $worker that attests the double again" attested
"$KUBECTL_BIN" patch kubeneuron "$NAME" --type=merge -p '{"spec":{"agent":{"hostTooling":{"dcgmiPath":null}}}}' >/dev/null
# no_client: one Ready agent Pod, on the worker, given no DCGM client.
no_client() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "$AGENTS" -o json | "$JQ_BIN" -e --arg node "$worker" '
	  [.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
	  ($pods | length) == 1 and ($pods[0] | .spec.nodeName == $node and
	    any(.status.conditions[]?; .type == "Ready" and .status == "True") and
	    any(.spec.containers[]; .name == "agent" and all(.args[]?; (startswith("--nvidia-dcgmi=") | not))))' >/dev/null
}
wait_for "the agent on $worker without dcgmiPath" no_client
controller_without_path() {
	controller_pod=$("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=controller" -o json |
		"$JQ_BIN" -er 'first(.items[] | select(.metadata.deletionTimestamp == null and
			any(.status.conditions[]?; .type == "Ready" and .status == "True") and
			any(.spec.containers[]; .name == "controller" and all(.env[]?; .name != "KUBENEURON_DCGMI_PATH_SET"))) | .metadata.name)')
}
wait_for "the ready controller without dcgmiPath" controller_without_path
forward_controller "pod/$controller_pod"
# Once the double attested again, only the new agent says DCGM does not answer.
wait_for "a report from $worker that says DCGM does not answer" unanswered
quick "$work/health-blocked.json"
# With no client the agent attests no DCGM version. The decision names the
# runtime, not the profile, and says that the agent has no DCGM client.
"$JQ_BIN" -e '.state == "blocked" and (.action_id // "") == "" and .decision.reason_codes == ["RuntimeNotReady"] and
	(.outcome | contains("the DCGM diagnostic cannot run on this node: the agent has no DCGM client"))' \
	"$work/health-blocked.json" >/dev/null ||
	die "the Quick health check without dcgmiPath was not blocked for the missing client: $("$JQ_BIN" -c '{state, action_id, reason_codes: .decision.reason_codes, outcome}' "$work/health-blocked.json")"
note "PASS: without dcgmiPath a Quick health check was blocked with nothing queued: $("$JQ_BIN" -r .outcome "$work/health-blocked.json")"

kill "$pf_pid" 2>/dev/null || true
wait "$pf_pid" 2>/dev/null || true
pf_pid=
note "uninstalling with --delete-data"
(cd "$work" && bash "$REPO_ROOT/deploy/install.sh" --name "$NAME" --namespace "$NS" --uninstall --delete-data --yes) \
	>"$work/uninstall.log" 2>&1 || { tail -20 "$work/uninstall.log" >&2; die "install.sh --uninstall --delete-data failed"; }
# Only the worker: --delete-data empties the directory on the nodes where the
# installation's agent Pods run before it is removed and on the nodes the
# controller marked (docs/uninstall.md). The agent also ran on the control
# plane until the patch above moved it to the worker; whether the controller
# marked that node first depends on timing, so it is not checked.
left=$("$DOCKER_BIN" exec "$worker" sh -c "[ ! -d $STATE_DIR ] || find $STATE_DIR -mindepth 1")
[[ -z $left ]] || die "the uninstall left files in $STATE_DIR on $worker: $(tr '\n' ' ' <<<"$left")"
"$DOCKER_BIN" exec "$worker" rm -rf "$TOOLS"
note "PASS: the uninstall left no file in $STATE_DIR on $worker"
