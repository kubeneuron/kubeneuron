#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
# The external dependency profile (deploy/kubernetes/dependencies) installed
# on a kind cluster without an NVIDIA GPU by the commands of its README's
# "Install in dependency order" section, run as written: one control plane
# and one worker, no KubeNeuron. hack/depreadme turns the section into one
# bash program and fails on a block it cannot place; it drops only the
# dcgm-exporter rollout wait, which needs a GPU node. Checks:
#
#   1. the README's commands pass, with set -euo pipefail: the downloads match
#      their sha256 (the unit tests hold the README's addresses and sums to
#      the lock), the GPU Operator release installs with
#      gpu-operator/values.yaml and ClusterPolicy cluster-policy reaches state
#      ready, the VictoriaMetrics operator's CRDs are Established and it rolls
#      out, and every observability object it creates exists and becomes
#      ready, after the README's webhook-token steps for a cluster without
#      KubeNeuron; the copy for an installed KubeNeuron runs last, over the
#      Alertmanager Secret step 3 made, which holds the same token;
#   2. the two token Secrets hold the same 64-hex-digit token;
#   3. the GPU Operator, Node Feature Discovery (NFD) master and gc run, and
#      the NFD worker runs on every node;
#   4. the operator found no GPU node and created none of its operand
#      DaemonSets, the nvidia-dcgm-exporter Service has no endpoint, and NFD
#      labelled no node with an NVIDIA PCI device;
#   5. every operand image ClusterPolicy names for the profile's operands
#      equals the lock, and the dcgm-exporter metrics ConfigMap carries
#      exactly the values' metrics list;
#   6. VMSingle, VMAgent, VMAlertmanager, VMAlert and the three VMRules report
#      operational, and vmalert loads every group and rule of rules.yaml, none
#      with an error;
#   7. vmagent has no active scrape target, as there is no dcgm-exporter
#      endpoint and no KubeNeuron;
#   8. KubeNeuronControllerDown, which fires when the controller has no scrape
#      target, fires in vmalert, reaches Alertmanager on the human-default
#      receiver and is stored as an ALERTS series in VMSingle;
#   9. every container in the profile's namespaces runs a lock image (by tag
#      and digest where the lock records one), or the config-reloader the
#      VictoriaMetrics operator adds from its own release, and none
#      restarted; Alertmanager runs with utf8-strict-mode, which the operator
#      does not set for a tag with a digest.
#
# Not checked, as kind has no GPU: the driver, the container toolkit, the
# device plugin, GPU Feature Discovery, dcgm-exporter and the MIG manager
# never run, so no DCGM series is scraped and no GPU alert can fire. Not
# checked, as no KubeNeuron is installed: delivery on the kubeneuron webhook
# receiver; the README's step 4 creates the kube-neuron namespace and its
# token Secret, and the copy for an installed KubeNeuron reads that Secret.
# That copy finds the Alertmanager Secret already holding the same token, so
# the path where it creates that Secret, as after a KubeNeuron installed
# first, is not run. Not checked either: the README's port-forward checks,
# upgrade and removal steps.
#
# kind nodes share the PCI bus of the machine that runs them. On a machine
# with an NVIDIA GPU the operator would deploy the driver container onto it,
# so the script stops before it installs; CI runners have no NVIDIA GPU.
#
# Needs docker, kind, kubectl v1.31 or newer, helm, jq, curl, sha256sum,
# openssl, go and python3 with PyYAML, and network access to the chart,
# manifest and image registries the lock names.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=hack/quiet-step.sh
source "$REPO_ROOT/hack/quiet-step.sh"
PROFILE=$REPO_ROOT/deploy/kubernetes/dependencies
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
HELM_BIN=${HELM_BIN:-helm}
JQ_BIN=${JQ_BIN:-jq}
PYTHON_BIN=${PYTHON_BIN:-python3}
GO_BIN=${GO_BIN:-go}
CLUSTER_NAME=${CLUSTER_NAME:-kn-dependencies-profile-$$}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-600}
# The same immutable node image hack/kind-integration.sh pins.
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'
readonly GPU_NS=gpu-operator VM_NS=vm MON_NS=kubeneuron-monitoring
readonly NFD_WORKER=gpu-operator-node-feature-discovery-worker
# What GPU Operator logs, per operand, when no node has an NVIDIA GPU.
readonly NO_GPU_NODE='No GPU node in the cluster, do not create DaemonSets'

note() { printf 'kind-dependencies-profile: %s\n' "$*"; }
die() { printf 'kind-dependencies-profile FAIL: %s\n' "$*" >&2; exit 1; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/kubeneuron-dependencies-profile.XXXXXX")
created=0
# collect_diagnostics: on a failed run, save what the CI artifact step would
# otherwise miss.
collect_diagnostics() {
	local dir=${KIND_ARTIFACTS_DIR:-} ns pod
	[[ -n $dir ]] || return 0
	mkdir -p "$dir" || return 0
	"$KUBECTL_BIN" get nodes -o wide --show-labels >"$dir/dependencies-profile-nodes.txt" 2>&1 || true
	"$KUBECTL_BIN" get clusterpolicy -o yaml >"$dir/dependencies-profile-clusterpolicy.yaml" 2>&1 || true
	"$KUBECTL_BIN" -n "$MON_NS" get vmsingle,vmagent,vmalertmanager,vmalert,vmrule -o yaml \
		>"$dir/dependencies-profile-vm-objects.yaml" 2>&1 || true
	cp "$work/readme.log" "$dir/dependencies-profile-readme.log" 2>/dev/null || true
	"$KUBECTL_BIN" get events --all-namespaces --sort-by=.lastTimestamp >"$dir/dependencies-profile-events.txt" 2>&1 || true
	for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do
		"$KUBECTL_BIN" -n "$ns" get all,pvc -o wide >"$dir/dependencies-profile-$ns.txt" 2>&1 || true
		for pod in $("$KUBECTL_BIN" -n "$ns" get pods -o name 2>/dev/null); do
			"$KUBECTL_BIN" -n "$ns" logs "$pod" --all-containers --tail=-1 >"$dir/dependencies-profile-${pod#pod/}.log" 2>&1 || true
		done
	done
}
cleanup() {
	local status=$? ns
	if ((status != 0 && created)); then
		for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do
			"$KUBECTL_BIN" -n "$ns" get pods -o wide 2>&1 || true
		done
		collect_diagnostics
	fi
	if ((created)) && [[ ${KEEP_CLUSTER:-0} != 1 ]]; then
		"$KIND_BIN" delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
	fi
	rm -rf -- "$work"
}
trap cleanup EXIT

for command in "$KIND_BIN" "$KUBECTL_BIN" "$DOCKER_BIN" "$HELM_BIN" "$JQ_BIN" "$PYTHON_BIN" "$GO_BIN" curl sha256sum openssl; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done
[[ $CLUSTER_NAME =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || die "unsafe CLUSTER_NAME: $CLUSTER_NAME"
[[ $TIMEOUT_SECONDS =~ ^[1-9][0-9]*$ ]] || die "TIMEOUT_SECONDS must be a positive integer"

# The lock, the values and the rules as JSON, so jq reads them.
to_json() {
	"$PYTHON_BIN" -I -c 'import json, sys, yaml
json.dump([d for d in yaml.safe_load_all(open(sys.argv[1], encoding="utf-8")) if d], sys.stdout)' "$1"
}
to_json "$PROFILE/versions.lock.yaml" | "$JQ_BIN" '.[0]' >"$work/lock.json"
to_json "$PROFILE/gpu-operator/values.yaml" | "$JQ_BIN" '.[0]' >"$work/values.json"
to_json "$PROFILE/observability/rules.yaml" >"$work/rules.json"

# The README's commands, before any cluster exists: a section the generator
# cannot place fails here.
(cd "$REPO_ROOT" && "$GO_BIN" run ./hack/depreadme) >"$work/readme.sh" ||
	die "hack/depreadme cannot turn the README's install section into a program"

printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n- role: worker\n' >"$work/kind.yaml"
kubeconfig=${KIND_KUBECONFIG:-$work/kubeconfig}
export KUBECONFIG=$kubeconfig
# Set only once the create succeeded: a create that fails on an existing
# cluster of the same name must not delete it.
quiet_step "kind create cluster" "$KIND_BIN" create cluster --name "$CLUSTER_NAME" --image "$NODE_IMAGE" --config "$work/kind.yaml" \
	--kubeconfig "$kubeconfig" --wait "${TIMEOUT_SECONDS}s"
created=1
nodes=$("$KUBECTL_BIN" get nodes -o jsonpath='{.items[*].metadata.name}')
read -r -a node_list <<<"$nodes"
((${#node_list[@]} == 2)) || die "want two nodes, got '$nodes'"
# An NVIDIA display or 3D controller on the PCI bus the nodes share.
host_gpu=$("$DOCKER_BIN" exec "${node_list[0]}" sh -c 'for d in /sys/bus/pci/devices/*; do
	[ -r "$d/vendor" ] && [ "$(cat "$d/vendor")" = 0x10de ] && case $(cat "$d/class" 2>/dev/null) in 0x03*) echo "${d##*/}" ;; esac
done; true')
[[ -z $host_gpu ]] || die "this machine has an NVIDIA GPU on its PCI bus ($(tr '\n' ' ' <<<"$host_gpu")), which the kind nodes share: GPU Operator would deploy its driver container onto it. Run this check on a machine without one, as CI does"

# wait_for runs a check until it passes; on timeout it shows the check's
# last error output.
wait_for() {
	local what=$1 deadline=$((SECONDS + TIMEOUT_SECONDS))
	shift
	until "$@" >/dev/null 2>"$work/check.err"; do
		if ((SECONDS >= deadline)); then
			[[ -s $work/check.err ]] && sed 's/^/  check: /' "$work/check.err" | tail -20 >&2
			die "timed out waiting for $what"
		fi
		sleep 5
	done
}
# proxy <service>:<port> <path>: GET through the API server's service proxy.
proxy() { "$KUBECTL_BIN" get --raw "/api/v1/namespaces/$MON_NS/services/http:$1/proxy$2"; }

# --- 1. The README's commands ---------------------------------------------------
# From the repository root, as the README says, with kubectl, helm and jq
# resolved to the binaries this script uses. TMPDIR puts the README's
# ARTIFACT_DIR and its downloads under $work.
mkdir "$work/bin"
for tool in kubectl:"$KUBECTL_BIN" helm:"$HELM_BIN" jq:"$JQ_BIN"; do
	target=$(command -v "${tool#*:}")
	[[ $target == /* ]] || target=$PWD/$target
	ln -s "$target" "$work/bin/${tool%%:*}"
done
note "running the README's install commands ($(grep -c '^printf .README block ' "$work/readme.sh") blocks)"
(cd "$REPO_ROOT" && PATH="$work/bin:$PATH" TMPDIR="$work" bash -euo pipefail "$work/readme.sh") \
	>"$work/readme.log" 2>&1 || {
	tail -40 "$work/readme.log" >&2
	die "a README command failed (the last \"README block\" line above names its block)"
}
note "the README's install commands passed: $(grep '^README block ' "$work/readme.log" | cut -d' ' -f3 | paste -sd, -)"

# --- 2. The webhook token ---------------------------------------------------------
# Compared, never printed.
{
	"$KUBECTL_BIN" -n kube-neuron get secret kubeneuron-webhook-token -o json
	"$KUBECTL_BIN" -n "$MON_NS" get secret kubeneuron-alertmanager-webhook-token -o json
} | "$JQ_BIN" -s -e '[.[].data.token] | length == 2 and .[0] == .[1] and (.[0] | @base64d | test("^[0-9a-f]{64}$"))' >/dev/null ||
	die "the two webhook-token Secrets do not hold the same 64-hex-digit token"
note "kube-neuron/kubeneuron-webhook-token and $MON_NS/kubeneuron-alertmanager-webhook-token hold the same token"

# --- 3. GPU Operator and NFD --------------------------------------------------------
for deployment in gpu-operator gpu-operator-node-feature-discovery-master gpu-operator-node-feature-discovery-gc; do
	"$KUBECTL_BIN" -n "$GPU_NS" rollout status "deployment/$deployment" --timeout="${TIMEOUT_SECONDS}s" >/dev/null
done
"$KUBECTL_BIN" -n "$GPU_NS" rollout status "daemonset/$NFD_WORKER" --timeout="${TIMEOUT_SECONDS}s" >/dev/null
nfd_ready=$("$KUBECTL_BIN" -n "$GPU_NS" get daemonset "$NFD_WORKER" -o jsonpath='{.status.numberReady}')
[[ $nfd_ready == "${#node_list[@]}" ]] || die "NFD worker is ready on $nfd_ready of ${#node_list[@]} nodes"
note "GPU Operator, NFD master and gc run, the NFD worker runs on all ${#node_list[@]} nodes"

# --- 4. No GPU, so no operand ----------------------------------------------------
# NFD labels nodes once its worker ran; the operator decides on those labels.
nfd_labelled() {
	"$KUBECTL_BIN" get nodes -o json |
		"$JQ_BIN" -e 'all(.items[]; .metadata.labels | keys | any(startswith("feature.node.kubernetes.io/")))'
}
wait_for "NFD labels on every node" nfd_labelled
gpu_labelled=$("$KUBECTL_BIN" get nodes -l 'feature.node.kubernetes.io/pci-10de.present=true' -o name)
[[ -z $gpu_labelled ]] || die "NFD labelled nodes with an NVIDIA PCI device: $gpu_labelled"
daemonsets=$("$KUBECTL_BIN" -n "$GPU_NS" get daemonsets -o jsonpath='{.items[*].metadata.name}')
[[ $daemonsets == "$NFD_WORKER" ]] || die "want only the NFD worker DaemonSet in $GPU_NS, got '$daemonsets'"
"$KUBECTL_BIN" -n "$GPU_NS" logs deployment/gpu-operator --tail=-1 >"$work/gpu-operator.log"
grep -Fq "$NO_GPU_NODE" "$work/gpu-operator.log" ||
	die "the GPU Operator did not log '$NO_GPU_NODE'"
"$KUBECTL_BIN" -n "$GPU_NS" get service nvidia-dcgm-exporter -o json |
	"$JQ_BIN" -e '[.spec.ports[] | select(.name == "gpu-metrics" and .port == 9400)] | length == 1' >/dev/null ||
	die "Service nvidia-dcgm-exporter has no gpu-metrics port 9400"
endpoints=$("$KUBECTL_BIN" -n "$GPU_NS" get endpointslices -l kubernetes.io/service-name=nvidia-dcgm-exporter -o json |
	"$JQ_BIN" '[.items[].endpoints // [] | .[]] | length')
[[ $endpoints == 0 ]] || die "Service nvidia-dcgm-exporter has $endpoints endpoints on a cluster without a GPU"
note "no NVIDIA PCI label, no operand DaemonSet, the dcgm-exporter Service has no endpoint"

# --- 5. Operand pins -------------------------------------------------------------
# ClusterPolicy field -> lock image, for the operands the profile pins.
"$KUBECTL_BIN" get clusterpolicy cluster-policy -o json >"$work/clusterpolicy.json"
"$JQ_BIN" -er --slurpfile lock "$work/lock.json" '
	$lock[0].images as $i |
	def ref(r; im; v): "\(r)/\(im):\(v)";
	def lockref(k): "\($i[k].repository):\($i[k].tag // $i[k].version)";
	.spec as $s |
	[ ["dcgmExporter", ref($s.dcgmExporter.repository; $s.dcgmExporter.image; $s.dcgmExporter.version), lockref("nvidiaDcgmExporter")],
	  ["dcgm", ref($s.dcgm.repository; $s.dcgm.image; $s.dcgm.version), lockref("nvidiaDcgm")],
	  ["devicePlugin", ref($s.devicePlugin.repository; $s.devicePlugin.image; $s.devicePlugin.version), lockref("nvidiaDevicePluginAndGfd")],
	  ["gfd", ref($s.gfd.repository; $s.gfd.image; $s.gfd.version), lockref("nvidiaDevicePluginAndGfd")],
	  ["driver", ref($s.driver.repository; $s.driver.image; $s.driver.version), lockref("nvidiaDriver")],
	  ["driver.manager", ref($s.driver.manager.repository; $s.driver.manager.image; $s.driver.manager.version), lockref("nvidiaDriverManager")],
	  ["toolkit", ref($s.toolkit.repository; $s.toolkit.image; $s.toolkit.version), lockref("nvidiaContainerToolkit")],
	  ["migManager", ref($s.migManager.repository; $s.migManager.image; $s.migManager.version), lockref("nvidiaMigManager")],
	  ["validator", ref($s.validator.repository; $s.validator.image; $s.validator.version), lockref("nvidiaGpuOperator")]
	] | map(select(.[1] != .[2]) | "ClusterPolicy .spec.\(.[0]) names \(.[1]), the lock pins \(.[2])") |
	if length == 0 then "ok" else error(join("; ")) end' "$work/clusterpolicy.json" >/dev/null ||
	die "ClusterPolicy operand images differ from the lock"
# The chart writes the values text as a "|" block, which adds one final newline.
"$KUBECTL_BIN" -n "$GPU_NS" get configmap kubeneuron-dcgm-metrics -o json |
	"$JQ_BIN" -e --slurpfile values "$work/values.json" \
		'.data["dcgm-metrics.csv"] == $values[0].dcgmExporter.config.data + "\n"' >/dev/null ||
	die "ConfigMap kubeneuron-dcgm-metrics differs from dcgmExporter.config.data in values.yaml"
note "ClusterPolicy names the lock's driver, driver manager, toolkit, device plugin, GFD, DCGM, dcgm-exporter, MIG manager and validator images; the metrics ConfigMap equals the values"

# --- 6. Observability resources ----------------------------------------------------
# operational: every custom resource is reconciled; the VMRules are parsed
# and applied.
all_operational() {
	"$KUBECTL_BIN" -n "$MON_NS" get vmsingle,vmagent,vmalertmanager,vmalert,vmrule -o json |
		"$JQ_BIN" -e '.items | length == 7 and all(.status.updateStatus == "operational")'
}
wait_for "the observability resources to be operational" all_operational
# vmalert reloads after the rules change; then it must hold every group and
# rule of rules.yaml, none with an error.
want_rules=$("$JQ_BIN" -c '[.[].spec.groups[] | {name, rules: (.rules | length)}] | sort_by(.name)' "$work/rules.json")
rules_loaded() {
	proxy vmalert-kubeneuron:8080 /api/v1/rules |
		"$JQ_BIN" -e --argjson want "$want_rules" \
			'([.data.groups[] | {name, rules: (.rules | length)}] | sort_by(.name)) == $want
			 and ([.data.groups[].rules[] | select((.lastError // "") != "")] | length == 0)'
}
wait_for "vmalert to load every rule of rules.yaml without an error" rules_loaded
note "vmalert loaded $("$JQ_BIN" length <<<"$want_rules") groups and $("$JQ_BIN" '[.[].rules] | add' <<<"$want_rules") rules, none with an error"

# --- 7. Scrape and alert path --------------------------------------------------------
targets=$(proxy vmagent-kubeneuron:8429 /api/v1/targets | "$JQ_BIN" '.data.activeTargets | length')
[[ $targets == 0 ]] || die "vmagent has $targets active targets on a cluster without dcgm-exporter and KubeNeuron"
note "vmagent has no active scrape target"

note "waiting for KubeNeuronControllerDown (for: 3m)"
controller_down_firing() {
	proxy vmalert-kubeneuron:8080 /api/v1/alerts |
		"$JQ_BIN" -e '[.data.alerts[] | select(.name == "KubeNeuronControllerDown" and .state == "firing")] | length == 1'
}
wait_for "KubeNeuronControllerDown to fire in vmalert" controller_down_firing
controller_down_routed() {
	proxy vmalertmanager-kubeneuron:9093 /api/v2/alerts |
		"$JQ_BIN" -e '[.[] | select(.labels.alertname == "KubeNeuronControllerDown" and .status.state == "active")
			| [.receivers[].name]] == [["human-default"]]'
}
wait_for "KubeNeuronControllerDown in Alertmanager on human-default" controller_down_routed
controller_down_stored() {
	proxy vmsingle-kubeneuron:8429 '/api/v1/query?query=ALERTS%7Balertname%3D%22KubeNeuronControllerDown%22%2Calertstate%3D%22firing%22%7D' |
		"$JQ_BIN" -e '.data.result | length == 1'
}
wait_for "the firing KubeNeuronControllerDown ALERTS series in VMSingle" controller_down_stored
note "KubeNeuronControllerDown fires in vmalert, is active in Alertmanager on human-default and stored in VMSingle"

# --- 8. Images and restarts --------------------------------------------------------
# Docker Hub references with and without docker.io/ name the same image. An
# image the lock records with a digest runs by tag and that digest, except the
# VictoriaMetrics operator, which runs as its release manifest names it, by tag.
allowed=$("$JQ_BIN" -c '[.images[] | "\(.repository):\(.tag // empty)\(if .digest then "@\(.digest)" else "" end)" | sub("^docker\\.io/"; "")]
	+ (.images.victoriaMetricsOperator | ["\(.repository):\(.tag)", "\(.repository):config-reloader-\(.tag)"] | map(sub("^docker\\.io/"; "")))' "$work/lock.json")
for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do
	"$KUBECTL_BIN" -n "$ns" get pods -o json
done | "$JQ_BIN" -s -e -r --argjson allowed "$allowed" '
	[.[].items[] | .metadata.namespace as $ns | .metadata.name as $pod |
	  ((.spec.initContainers // []) + .spec.containers)[] | {ns: $ns, pod: $pod, image: (.image | sub("^docker\\.io/"; ""))}
	  | select(.image as $i | $allowed | index($i) | not)
	  | "\(.ns)/\(.pod) runs \(.image)"] |
	if length == 0 then "ok" else error(join("; ")) end' >/dev/null ||
	die "a container runs an image that is not in the lock"
restarts=$(for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do "$KUBECTL_BIN" -n "$ns" get pods -o json; done |
	"$JQ_BIN" -s -r '[.[].items[] | .metadata.namespace as $ns | .metadata.name as $pod
	  | .status.containerStatuses[]? | select(.restartCount > 0) | "\($ns)/\($pod) \(.name) restarted \(.restartCount)×"] | join("; ")')
[[ -z $restarts ]] || die "containers restarted: $restarts"
note "every container runs a lock image or the VictoriaMetrics operator's config-reloader, none restarted"
# The operator starts its config-reloader next to vmagent, vmalert and
# Alertmanager, and not next to VMSingle, which this profile runs ingest-only.
reloader=$("$JQ_BIN" -r '.images.victoriaMetricsOperator | "\(.repository):config-reloader-\(.tag)" | sub("^docker\\.io/"; "")' "$work/lock.json")
reloader_owners=$(for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do "$KUBECTL_BIN" -n "$ns" get pods -o json; done |
	"$JQ_BIN" -s -r --arg image "$reloader" '
	[.[].items[] | select(((.spec.initContainers // []) + .spec.containers)
	  | any(.image | sub("^docker\\.io/"; "") == $image))
	  | .metadata.labels["app.kubernetes.io/name"] // .metadata.name] | unique | join(" ")')
[[ $reloader_owners == "vmagent vmalert vmalertmanager" ]] ||
	die "the config-reloader runs next to: ${reloader_owners:-nothing}; want vmagent vmalert vmalertmanager"
note "the config-reloader runs next to vmagent, vmalert and Alertmanager only"
"$KUBECTL_BIN" -n "$MON_NS" get statefulset vmalertmanager-kubeneuron -o json |
	"$JQ_BIN" -e '[.spec.template.spec.containers[] | select(.name == "alertmanager") | .args[]
		| select(startswith("--enable-feature"))] == ["--enable-feature=utf8-strict-mode"]' >/dev/null ||
	die "Alertmanager does not run with --enable-feature=utf8-strict-mode"
note "Alertmanager runs with --enable-feature=utf8-strict-mode"
note "not run, as kind has no GPU: driver, container toolkit, device plugin, GPU Feature Discovery, dcgm-exporter, MIG manager"
note "PASS"
