#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Real-API smoke of the Managed metrics path the installer writes: the
# operator's Collector, store, vmalert and Grafana on a kind cluster, fed by
# hack/dcgmfixture (synthetic DCGM exposition, CPU-only) behind a Service
# named like the NVIDIA one. Uses an already provisioned kind cluster and
# operator; called by kind-integration.sh with local candidate images.
#
# Asserts:
#   * every Observability* condition and AlertDetectionConfigured is True;
#   * the store pod runs with fsGroup 65532 on its claim;
#   * every series the six dashboards query is in the store, except the
#     ones listed in expected_absent below with the reason they are absent;
#   * no stored DCGM series carries a workload label;
#   * the fixture's throttled GPU fires GpuThermalThrottle in vmalert, which
#     the controller accepts (firstAlertAcceptedAt in the inventory summary);
#   * with an External store (hack/alertsink, which records the header) the
#     Collector and Grafana send the credential of a Secret made from a file as
#     written, less the line break at its end; the Collector takes a changed
#     Secret without a restart; no credential is in a log, an event, the status
#     or a ConfigMap;
#   * ObservabilityStoreReady of that store follows what the store does: False,
#     and never True before, while it refuses the credential; True once it
#     accepts the data; False again for a credential that cannot be sent, for a
#     store that goes away and for an endpoint where nothing listens;
#   * the page with the Collector's counters holds the series the operator reads
#     and no address of the store, whether it refuses or accepts the data, and a
#     pod other than the operator's cannot read it;
#   * after `kubectl rollout restart`, Grafana and the agents run in new pods,
#     and Grafana uses the credential and the password that changed before it.
# Synthetic values, no GPU: wiring, names and delivery, not hardware.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
: "${KUBECONFIG:?isolated test kubeconfig required}"
: "${CONTROLLER_IMAGE:?candidate controller image required}"
: "${AGENT_IMAGE:?candidate agent image required}"
: "${CLUSTER_NAME:?kind cluster name required}"
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
KIND_BIN=${KIND_BIN:-kind}
DOCKER_BIN=${DOCKER_BIN:-docker}
GO_BIN=${GO_BIN:-go}
JQ_BIN=${JQ_BIN:-jq}
name=${MANAGED_TEST_NAME:-integration-managed}
namespace=$name
fixture_namespace=$name-gpu
fixture_image=dcgm-fixture:$name-$$
# One throttled A10G per node (device 1): the input for GpuThermalThrottle.
fixture_spec='NVIDIA A10G:2:1'
work=$(mktemp -d)
chmod 700 "$work"
pf_pid=''
watch_pid=''
cleanup() {
	[[ -z $watch_pid ]] || { kill "$watch_pid" 2>/dev/null || true; wait "$watch_pid" 2>/dev/null || true; }
	[[ -z $pf_pid ]] || { kill "$pf_pid" 2>/dev/null || true; wait "$pf_pid" 2>/dev/null || true; }
	"$KUBECTL_BIN" delete kubeneuron "$name" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete gpuplaybooks,gpuremediationpolicies -l "kubeneuron.io/installation=$name" --ignore-not-found >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete namespace "$namespace" "$fixture_namespace" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	"$DOCKER_BIN" image rm -f "$fixture_image" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
mkdir "$work/bin"
ln -s "$(command -v "$KUBECTL_BIN")" "$work/bin/kubectl"
export PATH="$work/bin:$PATH"
fail() { echo "managed observability FAIL: $*" >&2; exit 1; }
note() { echo "managed observability: $*"; }

# Dashboard series that the smoke cannot produce, each with its reason. A
# name listed here that no board queries any more is an error too.
declare -A expected_absent=(
	# Fixture omits these DCGM sources on purpose (hack/dcgmfixture).
	[kubeneuron_gpu_row_remap_failed]="fixture omits DCGM field 395"
	[kubeneuron_gpu_row_remap_pending]="fixture omits DCGM field 396"
	[kubeneuron_gpu_nvlink_errors_per_second]="fixture omits the NVLink fields"
)

# Fixture image: FROM scratch, statically linked on the host.
case $("$DOCKER_BIN" info --format '{{.Architecture}}') in
amd64 | x86_64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) fail "unsupported container engine architecture" ;;
esac
mkdir "$work/image"
(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -ldflags='-s -w' -o "$work/image/dcgmfixture" ./hack/dcgmfixture)
(cd "$REPO_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=$arch "$GO_BIN" build -trimpath -ldflags='-s -w' -o "$work/image/alertsink" ./hack/alertsink)
# The image runs as 65532 and the harness's umask may leave the binaries
# owner-only.
chmod 0755 "$work/image/dcgmfixture" "$work/image/alertsink"
cp "$REPO_ROOT/test/integration/gpu-observability/Dockerfile" "$work/image/"
"$DOCKER_BIN" build --quiet --pull=false -t "$fixture_image" "$work/image" >/dev/null
"$KIND_BIN" load docker-image --name "$CLUSTER_NAME" "$fixture_image" >/dev/null

# The exporter stand-in first, so its series and the throttle alert's hold
# run while the stack comes up.
"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $fixture_namespace
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: nvidia-dcgm-exporter
  namespace: $fixture_namespace
spec:
  selector:
    matchLabels: {app: nvidia-dcgm-exporter}
  template:
    metadata:
      labels: {app: nvidia-dcgm-exporter}
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: exporter
          image: $fixture_image
          imagePullPolicy: Never
          args: ["-listen=:9400", "-spec=$fixture_spec"]
          env:
            - name: NODE_NAME
              valueFrom: {fieldRef: {fieldPath: spec.nodeName}}
          ports:
            - {name: metrics, containerPort: 9400}
          readinessProbe:
            httpGet: {path: /metrics, port: metrics}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
---
apiVersion: v1
kind: Service
metadata:
  name: nvidia-dcgm-exporter
  namespace: $fixture_namespace
spec:
  selector: {app: nvidia-dcgm-exporter}
  ports:
    - {name: gpu-metrics, port: 9400, targetPort: metrics}
YAML
"$KUBECTL_BIN" -n "$fixture_namespace" rollout status daemonset/nvidia-dcgm-exporter --timeout=180s >/dev/null ||
	fail "fixture exporter did not become ready"

# CRDs/operator are installed by the parent harness; reapplying only its
# namespace keeps its candidate Deployment.
bash "$REPO_ROOT/deploy/install.sh" --name "$name" --namespace "$namespace" \
	--manifest "$REPO_ROOT/config/default/namespace.yaml" --admin '' \
	--controller-image "$CONTROLLER_IMAGE" --agent-image "$AGENT_IMAGE" >"$work/install.log" 2>&1 || {
	# The installer log holds generated credentials: do not print it.
	"$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.status.conditions}' >&2 || true
	fail "installation failed (credential-bearing log withheld)"
}
grep -Fq 'Installing third-party components, unmodified, pulled from their publishers:' "$work/install.log" ||
	fail "installer did not name the third-party components"

for condition in ObservabilityCollectorReady ObservabilityStoreReady ObservabilityRulesReady \
	ObservabilityGrafanaReady ObservabilityGPUMetricsReady AlertDetectionConfigured; do
	"$KUBECTL_BIN" wait --for="condition=$condition=True" "kubeneuron/$name" --timeout=300s >/dev/null || {
		"$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.status.conditions}' >&2 || true
		fail "$condition is not True"
	}
done

# The store writes to its claim as 65532: fsGroup makes a root-owned CSI
# volume writable. kind's local-path volume is world-writable and would hide
# a missing fsGroup, so the pod spec is checked too.
store_pod=$("$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name,app.kubernetes.io/component=metrics-store" -o jsonpath='{.items[0].metadata.name}')
[[ -n $store_pod ]] || fail "no metrics store pod"
[[ $("$KUBECTL_BIN" -n "$namespace" get pod "$store_pod" -o jsonpath='{.spec.securityContext.fsGroup}/{.spec.securityContext.runAsUser}/{.spec.volumes[?(@.name=="storage")].persistentVolumeClaim.claimName}') == "65532/65532/$name-metrics-store" ]] ||
	fail "metrics store pod does not run as 65532 with fsGroup 65532 on its claim"

# The loop below can read the log before the port-forward has opened it; the
# later port-forwards get their logs first for the same reason.
: >"$work/forward.log"
"$KUBECTL_BIN" -n "$namespace" port-forward "pod/$store_pod" :8428 >"$work/forward.log" 2>&1 &
pf_pid=$!
port=''
deadline=$((SECONDS + 60))
while ((SECONDS < deadline)); do
	port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> 8428.*/\1/p' "$work/forward.log" | head -1)
	[[ -n $port ]] && break
	sleep 1
done
[[ -n $port ]] || fail "port-forward to the store did not start"
# count of series with that name, 0 when there is none
series_count() {
	curl --silent --show-error --fail --noproxy '*' --connect-timeout 5 --max-time 30 \
		--get --data-urlencode "query=count({__name__=\"$1\"}) or on() vector(0)" \
		"http://127.0.0.1:$port/api/v1/query" | "$JQ_BIN" -r '.data.result[0].value[1] // "0"'
}

mapfile -t dashboard_series < <(python3 -I "$REPO_ROOT/hack/dashboard-series.py")
((${#dashboard_series[@]} > 0)) || fail "no dashboard series"
for series in "${!expected_absent[@]}"; do
	# grep reads the list through <(...): in a pipeline, grep -q would leave
	# at its match, printf could still be writing and die of SIGPIPE, and
	# pipefail would report that as a series no dashboard queries.
	grep -qxF "$series" <(printf '%s\n' "${dashboard_series[@]}") ||
		fail "expected_absent lists $series, which no dashboard queries"
done
# Recording rules run every 30s and the agents push every 30s; give the
# path five minutes to fill, then name what is still missing.
missing=()
deadline=$((SECONDS + 300))
while :; do
	missing=()
	for series in "${dashboard_series[@]}"; do
		[[ -n ${expected_absent[$series]:-} ]] && continue
		[[ $(series_count "$series") != 0 ]] || missing+=("$series")
	done
	((${#missing[@]} == 0 || SECONDS >= deadline)) && break
	sleep 15
done
# A series still missing must not be one the components already export:
# that would be the path losing it. The rest are vectors that appear on the
# first event of their kind (an incident, a step, an approval), which this
# run does not cause; internal/metrics/dashboard_test.go checks their names.
exported="$work/exported"
: >"$exported"
mapfile -t sources < <("$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name" \
	-o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.labels.app\.kubernetes\.io/component}{"\n"}{end}' |
	awk '$2 == "controller" {print $1 " 8080"} $2 == "agent" {print $1 " 9402"}')
((${#sources[@]} > 1)) || fail "no controller and agent pods to read /metrics from"
for source in "${sources[@]}"; do
	read -r pod remote <<<"$source"
	: >"$work/forward-$pod.log"
	"$KUBECTL_BIN" -n "$namespace" port-forward "pod/$pod" ":$remote" >"$work/forward-$pod.log" 2>&1 &
	source_pid=$!
	local_port=''
	deadline=$((SECONDS + 30))
	while ((SECONDS < deadline)); do
		local_port=$(sed -n "s/.*127.0.0.1:\([0-9]*\) -> $remote.*/\1/p" "$work/forward-$pod.log" | head -1)
		[[ -n $local_port ]] && break
		sleep 1
	done
	[[ -n $local_port ]] || fail "port-forward to $pod did not start"
	curl --silent --show-error --fail --noproxy '*' --max-time 30 "http://127.0.0.1:$local_port/metrics" |
		awk '!/^#/ && NF {sub(/[{ ].*/, ""); print}' >>"$exported" || fail "could not read /metrics of $pod"
	kill "$source_pid" 2>/dev/null || true
	wait "$source_pid" 2>/dev/null || true
done
grep -q '^kubeneuron_' "$exported" || fail "the components export no kubeneuron_* series on /metrics"
lost=()
not_emitted=()
for series in "${missing[@]}"; do
	if grep -qxF "$series" "$exported"; then lost+=("$series"); else not_emitted+=("$series"); fi
done
((${#lost[@]} == 0)) || fail "exported on /metrics but missing from the Managed store: ${lost[*]}"
((${#not_emitted[@]} == 0)) || note "not emitted in this run (no event of their kind): ${not_emitted[*]}"
present=()
for series in "${!expected_absent[@]}"; do
	[[ $(series_count "$series") == 0 ]] || present+=("$series")
done
((${#present[@]} == 0)) || fail "in the store, so drop them from expected_absent: ${present[*]}"
note "$((${#dashboard_series[@]} - ${#expected_absent[@]} - ${#not_emitted[@]})) of ${#dashboard_series[@]} dashboard series in the store; ${#expected_absent[@]} the fixture cannot produce, ${#not_emitted[@]} not emitted yet"

# The fixture serves pod/namespace/container for busy devices; the Managed
# Collector drops them before the store.
leaked=$(curl --silent --show-error --fail --noproxy '*' --max-time 30 --get \
	--data-urlencode 'query=count({__name__=~"DCGM_FI_.*", pod!=""} or {__name__=~"DCGM_FI_.*", namespace!=""} or {__name__=~"DCGM_FI_.*", container!=""} or {__name__=~"DCGM_FI_.*", pod_uid!=""}) or on() vector(0)' \
	"http://127.0.0.1:$port/api/v1/query" | "$JQ_BIN" -r '.data.result[0].value[1] // "0"')
[[ $leaked == 0 ]] || fail "$leaked stored DCGM series carry a workload label"

# GpuThermalThrottle holds for 10m from the fixture's start; the controller
# notes the first alert it accepts.
deadline=$((SECONDS + 900))
accepted=''
while ((SECONDS < deadline)); do
	accepted=$("$KUBECTL_BIN" -n "$namespace" get configmap "$name-inventory-summary" -o jsonpath='{.data.firstAlertAcceptedAt}' 2>/dev/null || true)
	[[ -n $accepted ]] && break
	sleep 15
done
[[ -n $accepted ]] || fail "the controller accepted no metric alert from the managed vmalert"
# Which alerts: vmalert's own view. The throttled GPUs fire, one per node;
# the liveness alerts do not, since every node and the controller report.
rules_pod=$("$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name,app.kubernetes.io/component=metrics-rules" -o jsonpath='{.items[0].metadata.name}')
[[ -n $rules_pod ]] || fail "no vmalert pod"
: >"$work/forward-rules.log"
"$KUBECTL_BIN" -n "$namespace" port-forward "pod/$rules_pod" :8880 >"$work/forward-rules.log" 2>&1 &
rules_pid=$!
rules_port=''
deadline=$((SECONDS + 30))
while ((SECONDS < deadline)); do
	rules_port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> 8880.*/\1/p' "$work/forward-rules.log" | head -1)
	[[ -n $rules_port ]] && break
	sleep 1
done
[[ -n $rules_port ]] || fail "port-forward to vmalert did not start"
# The two hold from about the same start; give the second its evaluation.
throttled=0
deadline=$((SECONDS + 180))
while :; do
	curl --silent --show-error --fail --noproxy '*' --max-time 30 "http://127.0.0.1:$rules_port/api/v1/alerts" >"$work/alerts.json" ||
		fail "could not read vmalert's alerts"
	throttled=$("$JQ_BIN" '[.data.alerts[] | select(.name == "GpuThermalThrottle" and .state == "firing")] | length' "$work/alerts.json")
	((throttled >= 2 || SECONDS >= deadline)) && break
	sleep 15
done
kill "$rules_pid" 2>/dev/null || true
wait "$rules_pid" 2>/dev/null || true
[[ $throttled == 2 ]] || fail "GpuThermalThrottle firing for $throttled GPUs, want the 2 throttled ones: $("$JQ_BIN" -c '[.data.alerts[] | {name, state, node: .labels.node, gpu: .labels.gpu}]' "$work/alerts.json")"
liveness=$("$JQ_BIN" -r '[.data.alerts[] | select(.name == "GpuExporterDown" or .name == "KubeNeuronAgentDown") | .name] | join(" ")' "$work/alerts.json")
[[ -z $liveness ]] || fail "liveness alerts fire with every node reporting: $liveness"
note "controller accepted its first metric alert at $accepted; vmalert fires GpuThermalThrottle for both throttled GPUs and no liveness alert"
kill "$pf_pid" 2>/dev/null || true
wait "$pf_pid" 2>/dev/null || true
pf_pid=''

# An External store with a credential. The values are dummies; every one has
# the word canary, so logs and objects can be searched for it.
"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: external-store
  namespace: $fixture_namespace
spec:
  selector:
    matchLabels: {app: external-store}
  template:
    metadata:
      labels: {app: external-store}
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: recorder
          image: $fixture_image
          imagePullPolicy: Never
          command: ["/alertsink"]
          args: ["-listen=:8080", "-max-body-bytes=1", "-refuse-authorization=refused"]
          ports:
            - {name: http, containerPort: 8080}
          readinessProbe:
            httpGet: {path: /healthz, port: http}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
---
apiVersion: v1
kind: Service
metadata:
  name: external-store
  namespace: $fixture_namespace
spec:
  selector: {app: external-store}
  ports:
    - {name: http, port: 8080, targetPort: http}
YAML
"$KUBECTL_BIN" -n "$fixture_namespace" rollout status deployment/external-store --timeout=180s >/dev/null ||
	fail "the recorder that stands in for an external store did not become ready"
# The bytes of $work/authorization become the Secret's value.
apply_credential() {
	"$KUBECTL_BIN" -n "$namespace" create secret generic external-store \
		--from-file=authorization="$work/authorization" --dry-run=client -o yaml |
		"$KUBECTL_BIN" apply -f - >/dev/null
}
# received PATH-PREFIX HEADER SECONDS: a request under that path carried
# exactly that header.
# shellcheck disable=SC2016 # the dollar signs are jq's
received() {
	local until=$((SECONDS + $3))
	while :; do
		if "$KUBECTL_BIN" get --raw "/api/v1/namespaces/$fixture_namespace/services/http:external-store:8080/proxy/requests" >"$work/requests.json" 2>/dev/null &&
			"$JQ_BIN" -e --arg path "$1" --arg header "$2" \
				'any(.requests[]; (.path | startswith($path)) and .authorization == $header)' "$work/requests.json" >/dev/null; then
			return 0
		fi
		((SECONDS < until)) || return 1
		sleep 5
	done
}
# Every state of the store condition, one line each: the generation it speaks
# of, its status and its reason. jq picks them: kubectl was seen to end a
# watch that prints a jsonpath range early, without an error.
"$KUBECTL_BIN" get kubeneuron "$name" --watch -o json 2>/dev/null \
	> >("$JQ_BIN" --unbuffered -r '.status.conditions[]? | select(.type == "ObservabilityStoreReady") |
		"\(.observedGeneration) \(.status) \(.reason)"' >"$work/store-states") &
watch_pid=$!
# store_condition STATUS REASON SECONDS [MESSAGE ...]: when given messages,
# match exactly one of them in the same condition of the present generation.
# shellcheck disable=SC2016 # the dollar signs are jq's
store_condition() {
	local until=$((SECONDS + $3)) sample state='' message='' expected matches
	while ((SECONDS < until)); do
		sample=$("$KUBECTL_BIN" get kubeneuron "$name" -o json |
			"$JQ_BIN" -r '.metadata.generation as $g | .status.conditions[] |
				select(.type == "ObservabilityStoreReady" and .observedGeneration == $g) |
				[.status + " " + .reason, .message // ""] | @tsv') || sample=''
		if [[ -n $sample && $sample != *$'\n'* ]]; then
			IFS=$'\t' read -r state message <<<"$sample"
			if [[ $state == "$1 $2" ]]; then
				(( $# == 3 )) && return 0
				matches=0
				for expected in "${@:4}"; do
					[[ $message == "$expected" ]] && (( matches += 1 ))
				done
				(( matches == 1 )) && return 0
			fi
		fi
		sleep 5
	done
	note "ObservabilityStoreReady last seen: ${state:-not there}, want $1 $2" >&2
	note "Last message: ${message:-<none>}" >&2
	return 1
}
# never_true GENERATION: the watch saw that generation, and never as True.
never_true() {
	kill -0 "$watch_pid" 2>/dev/null || fail "the watch on the store condition ended early"
	local until=$((SECONDS + 15))
	until grep -q "^$1 False NotDelivering$" "$work/store-states"; do
		((SECONDS < until)) || return 1
		sleep 1
	done
	! grep -q "^$1 True " "$work/store-states"
}
# pods COMPONENT: the UIDs of its pods that are not on their way out.
pods() {
	"$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name,app.kubernetes.io/component=$1" -o json |
		"$JQ_BIN" -r '.items[] | select(.metadata.deletionTimestamp == null) | .metadata.uid' | sort
}
# restart KIND NAME COMPONENT: kubectl rollout restart, and every pod is a new
# one. The rollout also ends well when the operator takes the restart back, and
# the earlier pods then stay: they have to be gone.
restart() {
	local earlier now until
	earlier=$(pods "$3")
	[[ -n $earlier ]] || fail "no pod of $1/$2 before the restart"
	"$KUBECTL_BIN" -n "$namespace" rollout restart "$1/$2" >/dev/null
	"$KUBECTL_BIN" -n "$namespace" rollout status "$1/$2" --timeout=300s >/dev/null ||
		fail "$1/$2 did not start again after the restart"
	until=$((SECONDS + 60))
	while :; do
		now=$(pods "$3")
		[[ $(wc -l <<<"$now") -eq $(wc -l <<<"$earlier") && -z $(comm -12 <(echo "$earlier") <(echo "$now")) ]] && break
		((SECONDS < until)) || fail "the restart of $1/$2 did not replace every pod: before $(xargs <<<"$earlier"), after $(xargs <<<"$now")"
		sleep 2
	done
	note "a restart of $1/$2 replaces its pods: before $(xargs <<<"$earlier"), after $(xargs <<<"$now")"
}
# counters_page STATE: what the Collector serves on its counters port, printed
# without the comments. It is read through the kubelet, which the NetworkPolicy
# does not stop. Nothing but the series the operator reads, the description of
# the process and the counters of the page itself, and no label that names the
# store.
counters_page() {
	local port='' until=$((SECONDS + 30)) other
	: >"$work/forward-counters.log"
	"$KUBECTL_BIN" -n "$namespace" port-forward "deployment/$name-otel-collector" :8888 >"$work/forward-counters.log" 2>&1 &
	pf_pid=$!
	while ((SECONDS < until)); do
		port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> .*/\1/p' "$work/forward-counters.log" | head -1)
		[[ -n $port ]] && break
		sleep 1
	done
	[[ -n $port ]] || fail "port-forward to the Collector's counters did not start"
	curl --silent --show-error --fail --noproxy '*' --max-time 30 "http://127.0.0.1:$port/metrics" >"$work/counters.page" ||
		fail "the Collector's counters could not be read"
	kill "$pf_pid" 2>/dev/null || true
	wait "$pf_pid" 2>/dev/null || true
	pf_pid=''
	grep -v '^#' "$work/counters.page" | sed "s/^/counters, $1: /"
	grep -Eq '^otelcol_exporter_sent_metric_points(_total)?\{exporter="otlp_http/store"\} ' "$work/counters.page" ||
		fail "the Collector's counters do not say what it sent to the store"
	other=$(grep -v '^#' "$work/counters.page" | grep -Ev \
		-e '^otelcol_exporter_(sent_metric_points|send_failed_metric_points)(_total)?\{exporter="[a-z_/]+"\} ' \
		-e '^otelcol_exporter_queue_size\{exporter="[a-z_/]+"\} ' \
		-e '^otelcol_process_uptime(_seconds)?(_total)? ' \
		-e '^target_info\{service_instance_id="[0-9a-f-]{36}",service_name="[a-z0-9-]+",service_version="[0-9.]+"\} ' \
		-e '^promhttp_metric_handler_errors_total\{cause="[a-z]+"\} ' || true)
	[[ -z $other ]] || fail "the Collector's counters hold more than the operator reads: $other"
	! grep -q -e external-store -e canary -e /write "$work/counters.page" || fail "the Collector's counters name the store"
}
generation() { "$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.metadata.generation}'; }
# shellcheck disable=SC2016 # the dollar signs are part of the value
credential='Bearer canary$$a${HOME}$b,c%2F%ZZ='
printf 'Bearer canary-refused' >"$work/authorization"
apply_credential
store_url=http://external-store.$fixture_namespace.svc:8080
# shellcheck disable=SC2016 # the dollar signs are jq's
"$JQ_BIN" -n --arg url "$store_url" '
	{name: "external-store", key: "authorization"} as $ref |
	{spec: {observability: {
		store: {mode: "External", endpoint: ($url + "/write"), managed: null, authorizationSecretRef: $ref},
		grafana: {mode: "Managed", datasource: {url: ($url + "/query"), authorizationSecretRef: $ref}}}}}' >"$work/external.json"
"$KUBECTL_BIN" patch kubeneuron "$name" --type=merge --patch-file "$work/external.json" >/dev/null
received /write/ 'Bearer canary-refused' 300 || fail "the Collector did not send the credential the store refuses"
store_condition False NotDelivering 300 || fail "ObservabilityStoreReady does not say that the store refuses the data"
never_true "$(generation)" || fail "ObservabilityStoreReady was True for a store that refuses the data"
note "a store that refuses the credential: ObservabilityStoreReady is False and was never True"
counters_page "store refuses"
# Grafana runs with the refused credential before it changes.
mounted=''
deadline=$((SECONDS + 300))
while ((SECONDS < deadline)); do
	mounted=$("$KUBECTL_BIN" -n "$namespace" get deployment "$name-grafana" \
		-o jsonpath='{.spec.template.spec.volumes[?(@.name=="datasource-authorization")].secret.secretName}')
	[[ $mounted == external-store ]] && break
	sleep 5
done
[[ $mounted == external-store ]] || fail "the Grafana Deployment does not mount the data source credential"
"$KUBECTL_BIN" -n "$namespace" rollout status "deployment/$name-grafana" --timeout=300s >/dev/null ||
	fail "Grafana did not start with the data source credential"
printf '%s\n' "$credential" >"$work/authorization"
apply_credential
received /write/ "$credential" 300 || fail "the Collector did not send the external store's credential as written"
store_condition True Delivering 300 || fail "ObservabilityStoreReady does not say that the store accepts the data"
note "a store that accepts the credential: ObservabilityStoreReady is True"
counters_page "store accepts"
# The operator just read the counters, so the port serves them; a pod that is
# not the operator's gets no answer from it.
collector_ip=$("$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name,app.kubernetes.io/component=otel-collector" -o json |
	"$JQ_BIN" -r '[.items[] | select(.metadata.deletionTimestamp == null)][0].status.podIP')
[[ -n $collector_ip && $collector_ip != null ]] || fail "the Collector pod has no address"
if printf '{}' | "$KUBECTL_BIN" -n "$fixture_namespace" exec -i deployment/external-store -- \
	/alertsink -post "http://$collector_ip:8888/metrics" >"$work/counters.out" 2>"$work/counters.err"; then
	fail "a pod that is not the operator's read the Collector's counters"
fi
grep -Eq 'deadline exceeded|Client.Timeout' "$work/counters.err" ||
	fail "the read from another pod did not end in a timeout: $(head -c 300 "$work/counters.err")"
note "the Collector's counters do not answer a pod that is not the operator's"

# Grafana started with the refused credential, and reads it only then: restart
# it, as docs/install.md says for a changed Secret and a changed password.
printf '{"stringData":{"admin-password":"canary-password"}}' >"$work/password.json"
"$KUBECTL_BIN" -n "$namespace" patch secret "$name-grafana-admin" --type=merge --patch-file "$work/password.json" >/dev/null
restart deployment "$name-grafana" grafana
: >"$work/forward-grafana.log"
"$KUBECTL_BIN" -n "$namespace" port-forward "service/$name-grafana" :3000 >"$work/forward-grafana.log" 2>&1 &
pf_pid=$!
grafana_port=''
deadline=$((SECONDS + 30))
while ((SECONDS < deadline)); do
	grafana_port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> .*/\1/p' "$work/forward-grafana.log" | head -1)
	[[ -n $grafana_port ]] && break
	sleep 1
done
[[ -n $grafana_port ]] || fail "port-forward to Grafana did not start"
# The login goes through a file: other users can read a command line.
"$KUBECTL_BIN" -n "$namespace" get secret "$name-grafana-admin" -o json |
	"$JQ_BIN" -r '"user = " + ((.data["admin-user"] | @base64d) + ":" + (.data["admin-password"] | @base64d) | @json)' >"$work/grafana.curlrc"
curl --silent --show-error --fail --noproxy '*' --max-time 30 --output /dev/null --config "$work/grafana.curlrc" \
	"http://127.0.0.1:$grafana_port/api/datasources/proxy/uid/kubeneuron-metrics/api/v1/query?query=up" ||
	fail "Grafana could not query the external store"
received /query/ "$credential" 30 || fail "Grafana did not send the data source credential as written"
kill "$pf_pid" 2>/dev/null || true
wait "$pf_pid" 2>/dev/null || true
pf_pid=''

# The Collector's pods that are not on their way out, with their restarts.
collector_pods() {
	"$KUBECTL_BIN" -n "$namespace" get pod -l "app.kubernetes.io/instance=$name,app.kubernetes.io/component=otel-collector" -o json |
		"$JQ_BIN" -c '[.items[] | select(.metadata.deletionTimestamp == null) | [.metadata.name, .status.containerStatuses[0].restartCount]] | sort'
}
"$KUBECTL_BIN" -n "$namespace" rollout status "deployment/$name-otel-collector" --timeout=120s >/dev/null ||
	fail "the Collector did not settle on the external store"
before=$(collector_pods)
[[ $before != '[]' ]] || fail "no Collector pod"
# The kubelet refreshes a mounted Secret in its own time, a minute or two.
printf 'Bearer canary-changed' >"$work/authorization"
apply_credential
received /write/ 'Bearer canary-changed' 300 || fail "the Collector did not take the changed credential"
# A line break inside the value cannot be sent. The Collector's log is where
# that shows, and it must not show the value.
printf 'Bearer canary-one\nBearer canary-two' >"$work/authorization"
apply_credential
refused=''
deadline=$((SECONDS + 300))
while ((SECONDS < deadline)); do
	"$KUBECTL_BIN" -n "$namespace" logs "deployment/$name-otel-collector" >"$work/collector.log"
	if grep -q 'invalid header field value' "$work/collector.log"; then
		refused=1
		break
	fi
	sleep 10
done
[[ -n $refused ]] || fail "the Collector's log does not name a credential it cannot send"
store_condition False NotDelivering 420 || fail "ObservabilityStoreReady does not say that nothing reaches the store"
[[ $(collector_pods) == "$before" ]] || fail "the Collector was replaced or restarted for a changed credential"
"$KUBECTL_BIN" -n "$namespace" logs "deployment/$name-grafana" >"$work/grafana.log"
"$KUBECTL_BIN" -n "$namespace" get events -o json >"$work/events.json"
"$KUBECTL_BIN" get kubeneuron "$name" -o json >"$work/kubeneuron.json"
"$KUBECTL_BIN" -n "$namespace" get configmap -o json >"$work/configmaps.json"
for file in collector.log grafana.log events.json kubeneuron.json configmaps.json; do
	[[ -s $work/$file ]] || fail "$file is empty, so it proves nothing"
	! grep -q canary "$work/$file" || fail "$file holds the external store's credential"
done
# A store that accepted the data and goes away.
printf '%s\n' "$credential" >"$work/authorization"
apply_credential
store_condition True Delivering 600 || fail "ObservabilityStoreReady does not say that the store accepts the data again"
"$KUBECTL_BIN" -n "$fixture_namespace" scale deployment/external-store --replicas=0 >/dev/null
# The Collector may still be retrying or may have given up a batch.
store_condition False NotDelivering 480 \
	"the store has accepted no metrics from the collector for 3 minutes. The collector keeps retrying. Check the store's endpoint and credential, and that the collector can reach it. The collector's log says why" \
	"the store accepts no metrics from the collector: what it sent was refused or given up and is lost. Check the store's endpoint and credential. The collector's log says why" ||
	fail "ObservabilityStoreReady does not report retries or lost data after the store went away"
note "a store that goes away: ObservabilityStoreReady is False"
# An endpoint where nothing listens, from the start: the Collector counts a
# failure only when it gives up on a batch, after about five minutes.
"$KUBECTL_BIN" patch kubeneuron "$name" --type=merge \
	-p "{\"spec\":{\"observability\":{\"store\":{\"endpoint\":\"http://external-store.$fixture_namespace.svc:8081/write\"}}}}" >/dev/null
store_condition False NotDelivering 720 || fail "ObservabilityStoreReady does not say that the store cannot be reached"
never_true "$(generation)" || fail "ObservabilityStoreReady was True for a store that cannot be reached"
kill "$watch_pid" 2>/dev/null || true
wait "$watch_pid" 2>/dev/null || true
watch_pid=''
# The agents, each on its node.
"$KUBECTL_BIN" -n "$namespace" get daemonset -l "app.kubernetes.io/instance=$name" -o json |
	"$JQ_BIN" -r '.items[] | select(.status.desiredNumberScheduled > 0) | .metadata.name + " " + .spec.template.metadata.labels["app.kubernetes.io/component"]' >"$work/agents"
[[ -s $work/agents ]] || fail "no agent DaemonSet with a pod"
while read -r agent component <&3; do restart daemonset "$agent" "$component"; done 3<"$work/agents"
note "external store: the Collector and Grafana send the credential as written; the Collector takes a changed one without a restart; none is in a log, an event, the status or a ConfigMap"
echo 'managed observability PASS: conditions, store fsGroup, dashboard series, workload labels dropped, alert delivered to the controller, external store credential and condition, restarts'
