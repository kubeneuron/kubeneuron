#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
# The external dependency profile (deploy/kubernetes/dependencies) installed
# on a kind cluster without an NVIDIA GPU, in the order and with the files of
# its README, from the artifacts its lock pins: one control plane and one
# worker, no KubeNeuron. Checks:
#
#   1. the GPU Operator chart and the VictoriaMetrics operator manifest are
#      downloaded from the addresses in versions.lock.yaml and match its
#      sha256;
#   2. the GPU Operator release installs with gpu-operator/values.yaml (helm
#      --wait); the operator, Node Feature Discovery (NFD) master and gc run,
#      the NFD worker runs on every node, and ClusterPolicy cluster-policy
#      reaches state ready;
#   3. the operator found no GPU node and created none of its operand
#      DaemonSets, the nvidia-dcgm-exporter Service has no endpoint, and NFD
#      labelled no node with an NVIDIA PCI device;
#   4. every operand image ClusterPolicy names for the profile's operands
#      equals the lock, and the dcgm-exporter metrics ConfigMap carries
#      exactly the values' metrics list;
#   5. the VictoriaMetrics operator installs by server-side apply, its CRDs are
#      Established and it rolls out;
#   6. VMSingle (its PVC Bound), VMAgent, VMAlertmanager and VMAlert roll out
#      and report operational, and the three VMRules are applied: vmalert
#      loads every group and rule of rules.yaml, none with an error;
#   7. vmagent has no active scrape target, as there is no dcgm-exporter
#      endpoint and no KubeNeuron;
#   8. KubeNeuronControllerDown, which fires when the controller has no scrape
#      target, fires in vmalert, reaches Alertmanager on the human-default
#      receiver and is stored as an ALERTS series in VMSingle;
#   9. every container in the profile's namespaces runs a lock image, or the
#      config-reloader the VictoriaMetrics operator adds from its own release,
#      and none restarted.
#
# Not checked, as kind has no GPU: the driver, the container toolkit, the
# device plugin, GPU Feature Discovery, dcgm-exporter and the MIG manager
# never run, so no DCGM series is scraped and no GPU alert can fire. Not
# checked, as no KubeNeuron is installed: delivery on the kubeneuron webhook
# receiver. The VMAlertmanager mounts the webhook-token Secret that
# docs/install.md copies from a KubeNeuron installation; this script creates
# it with a random token. Not checked either: the README's upgrade and
# removal steps.
#
# Waits differ from the README's step 3 commands where those cannot pass on a
# fresh cluster: the PVC and the Deployments only exist once the
# VictoriaMetrics operator has created them, and the Alertmanager StatefulSet
# has updateStrategy OnDelete, which kubectl rollout status does not support.
#
# kind nodes share the PCI bus of the machine that runs them. On a machine
# with an NVIDIA GPU the operator would deploy the driver container onto it,
# so the script stops before it installs; CI runners have no NVIDIA GPU.
#
# Needs docker, kind, kubectl, helm, jq, curl and python3 with PyYAML, and
# network access to the chart, manifest and image registries the lock names.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
PROFILE=$REPO_ROOT/deploy/kubernetes/dependencies
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
HELM_BIN=${HELM_BIN:-helm}
JQ_BIN=${JQ_BIN:-jq}
PYTHON_BIN=${PYTHON_BIN:-python3}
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

for command in "$KIND_BIN" "$KUBECTL_BIN" "$DOCKER_BIN" "$HELM_BIN" "$JQ_BIN" "$PYTHON_BIN" curl; do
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
lock() { "$JQ_BIN" -er "$1" "$work/lock.json"; }

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}
# fetch <lock artifact key> <file>: download from the lock's URL, check the
# lock's sha256.
fetch() {
	local key=$1 file=$2 url want got
	url=$(lock ".artifacts.$key.url")
	want=$(lock ".artifacts.$key.sha256")
	curl --fail --silent --show-error --location --retry 3 --output "$file" "$url" ||
		die "download of artifacts.$key failed: $url"
	got=$(sha256_of "$file")
	[[ $got == "$want" ]] || die "artifacts.$key: sha256 $got, the lock pins $want ($url)"
	note "artifacts.$key: $url matches the lock's sha256"
}
GPU_CHART=$work/gpu-operator-$(lock .artifacts.nvidiaGpuOperatorChart.version).tgz
VM_OPERATOR_MANIFEST=$work/vm-operator-$(lock .artifacts.victoriaMetricsOperatorManifest.version)-no-webhook.yaml
fetch nvidiaGpuOperatorChart "$GPU_CHART"
fetch victoriaMetricsOperatorManifest "$VM_OPERATOR_MANIFEST"

printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n- role: worker\n' >"$work/kind.yaml"
kubeconfig=${KIND_KUBECONFIG:-$work/kubeconfig}
export KUBECONFIG=$kubeconfig
# Set only once the create succeeded: a create that fails on an existing
# cluster of the same name must not delete it.
"$KIND_BIN" create cluster --name "$CLUSTER_NAME" --image "$NODE_IMAGE" --config "$work/kind.yaml" \
	--kubeconfig "$kubeconfig" --wait "${TIMEOUT_SECONDS}s" >/dev/null 2>&1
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
# exists <namespace> <kind/name>: the object exists.
exists() { "$KUBECTL_BIN" -n "$1" get "$2" -o name; }
# proxy <service>:<port> <path>: GET through the API server's service proxy.
proxy() { "$KUBECTL_BIN" get --raw "/api/v1/namespaces/$MON_NS/services/http:$1/proxy$2"; }

# --- 1. NVIDIA GPU Operator ----------------------------------------------------
note "installing GPU Operator $(lock .charts.nvidiaGpuOperator.version) with gpu-operator/values.yaml"
"$KUBECTL_BIN" apply -k "$PROFILE/gpu-operator" >/dev/null
"$HELM_BIN" upgrade --install gpu-operator "$GPU_CHART" --namespace "$GPU_NS" \
	--values "$PROFILE/gpu-operator/values.yaml" --wait --timeout "${TIMEOUT_SECONDS}s" >"$work/helm.log" 2>&1 ||
	{ cat "$work/helm.log" >&2; die "helm upgrade --install gpu-operator failed"; }
wait_for "ClusterPolicy cluster-policy state ready" \
	"$KUBECTL_BIN" wait --for=jsonpath='{.status.state}'=ready clusterpolicy/cluster-policy --timeout=10s
for deployment in gpu-operator gpu-operator-node-feature-discovery-master gpu-operator-node-feature-discovery-gc; do
	"$KUBECTL_BIN" -n "$GPU_NS" rollout status "deployment/$deployment" --timeout="${TIMEOUT_SECONDS}s" >/dev/null
done
"$KUBECTL_BIN" -n "$GPU_NS" rollout status "daemonset/$NFD_WORKER" --timeout="${TIMEOUT_SECONDS}s" >/dev/null
nfd_ready=$("$KUBECTL_BIN" -n "$GPU_NS" get daemonset "$NFD_WORKER" -o jsonpath='{.status.numberReady}')
[[ $nfd_ready == "${#node_list[@]}" ]] || die "NFD worker is ready on $nfd_ready of ${#node_list[@]} nodes"
note "GPU Operator, NFD master and gc run, the NFD worker runs on all ${#node_list[@]} nodes, cluster-policy is ready"

# --- 2. No GPU, so no operand ----------------------------------------------------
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

# --- 3. Operand pins -------------------------------------------------------------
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

# --- 4. VictoriaMetrics operator ---------------------------------------------------
note "installing the VictoriaMetrics operator $(lock .artifacts.victoriaMetricsOperatorManifest.version)"
"$KUBECTL_BIN" apply --server-side --field-manager=kubeneuron-dependencies -f "$VM_OPERATOR_MANIFEST" >/dev/null
"$KUBECTL_BIN" wait --for=condition=Established --timeout="${TIMEOUT_SECONDS}s" \
	crd/vmsingles.operator.victoriametrics.com crd/vmagents.operator.victoriametrics.com \
	crd/vmalertmanagers.operator.victoriametrics.com crd/vmalerts.operator.victoriametrics.com \
	crd/vmrules.operator.victoriametrics.com >/dev/null
"$KUBECTL_BIN" -n "$VM_NS" rollout status deployment/vm-operator --timeout="${TIMEOUT_SECONDS}s" >/dev/null

# --- 5. Observability resources ----------------------------------------------------
"$KUBECTL_BIN" apply -f "$PROFILE/observability/namespace.yaml" >/dev/null
# Without KubeNeuron there is no Secret to copy (docs/install.md): a stand-in
# with a random token, so the Alertmanager Pod can mount it.
token=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
"$KUBECTL_BIN" -n "$MON_NS" create secret generic kubeneuron-alertmanager-webhook-token \
	--from-literal=token="$token" >/dev/null
unset token

note "applying VMSingle, VMAgent, VMAlertmanager and VMAlert"
"$KUBECTL_BIN" apply -f "$PROFILE/observability/vmsingle.yaml" >/dev/null
wait_for "PVC vmsingle-kubeneuron" exists "$MON_NS" pvc/vmsingle-kubeneuron
"$KUBECTL_BIN" -n "$MON_NS" wait --for=jsonpath='{.status.phase}'=Bound --timeout="${TIMEOUT_SECONDS}s" pvc/vmsingle-kubeneuron >/dev/null
wait_for "Deployment vmsingle-kubeneuron" exists "$MON_NS" deployment/vmsingle-kubeneuron
"$KUBECTL_BIN" -n "$MON_NS" rollout status deployment/vmsingle-kubeneuron --timeout="${TIMEOUT_SECONDS}s" >/dev/null

"$KUBECTL_BIN" apply -f "$PROFILE/observability/vmagent.yaml" >/dev/null
wait_for "Deployment vmagent-kubeneuron" exists "$MON_NS" deployment/vmagent-kubeneuron
"$KUBECTL_BIN" -n "$MON_NS" rollout status deployment/vmagent-kubeneuron --timeout="${TIMEOUT_SECONDS}s" >/dev/null

"$KUBECTL_BIN" apply -f "$PROFILE/observability/vmalertmanager.yaml" >/dev/null
wait_for "StatefulSet vmalertmanager-kubeneuron" exists "$MON_NS" statefulset/vmalertmanager-kubeneuron
# updateStrategy OnDelete: kubectl rollout status refuses it.
wait_for "Alertmanager Pod Ready" \
	"$KUBECTL_BIN" -n "$MON_NS" wait --for=condition=Ready pod/vmalertmanager-kubeneuron-0 --timeout=10s

"$KUBECTL_BIN" apply -f "$PROFILE/observability/vmalert.yaml" >/dev/null
wait_for "Deployment vmalert-kubeneuron" exists "$MON_NS" deployment/vmalert-kubeneuron
"$KUBECTL_BIN" -n "$MON_NS" rollout status deployment/vmalert-kubeneuron --timeout="${TIMEOUT_SECONDS}s" >/dev/null

note "applying the VMRules"
"$KUBECTL_BIN" apply -f "$PROFILE/observability/rules.yaml" >/dev/null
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

# --- 6. Scrape and alert path --------------------------------------------------------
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
	proxy vmsingle-kubeneuron:8428 '/api/v1/query?query=ALERTS%7Balertname%3D%22KubeNeuronControllerDown%22%2Calertstate%3D%22firing%22%7D' |
		"$JQ_BIN" -e '.data.result | length == 1'
}
wait_for "the firing KubeNeuronControllerDown ALERTS series in VMSingle" controller_down_stored
note "KubeNeuronControllerDown fires in vmalert, is active in Alertmanager on human-default and stored in VMSingle"

# --- 7. Images and restarts --------------------------------------------------------
# Docker Hub references with and without docker.io/ name the same image.
allowed=$("$JQ_BIN" -c '[.images[] | "\(.repository):\(.tag // empty)" | sub("^docker\\.io/"; "")]
	+ ["\(.images.victoriaMetricsOperator.repository | sub("^docker\\.io/"; "")):config-reloader-\(.images.victoriaMetricsOperator.tag)"]' "$work/lock.json")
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
note "not run, as kind has no GPU: driver, container toolkit, device plugin, GPU Feature Discovery, dcgm-exporter, MIG manager"
note "PASS"
