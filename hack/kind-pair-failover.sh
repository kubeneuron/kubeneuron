#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Failover of the PostgreSQL controller pair on kind: how long the operator
# API stays unreachable through the controller Service when the leader is
# killed (SIGKILL, no Lease release) and when its Pod is deleted (SIGTERM,
# Lease released). A probe Pod inside the cluster calls an authenticated API
# route through the Service every 200 ms, so neither a port-forward nor the
# host's network is on the measured path.
#
# CPU-only kind, a throwaway PostgreSQL in the cluster, DryRun execution: a
# measurement of routing and leader election, no hardware claim.
#
# Environment:
#   SOURCE_ROOT     tree the images are built from (default: this checkout)
#   ROUNDS          failovers of each kind (default: 3)
#   OUT_DIR         where probe.log and results.txt go (default: a temp dir)
#   CLUSTER_NAME    kind cluster (default: kubeneuron-pair-failover)
#   KEEP_CLUSTER=1  leave the cluster and images
#   LOAD_PLATFORM   platform of the images loaded into kind (default: the Docker server's)
#   KIND_BIN, KUBECTL_BIN, DOCKER_BIN, JQ_BIN

set -euo pipefail

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
SOURCE_ROOT=${SOURCE_ROOT:-$REPO_ROOT}
ROUNDS=${ROUNDS:-3}
CLUSTER_NAME=${CLUSTER_NAME:-kubeneuron-pair-failover}
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
JQ_BIN=${JQ_BIN:-jq}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-300}
LOAD_PLATFORM=${LOAD_PLATFORM:-linux/$("$DOCKER_BIN" version --format '{{.Server.Arch}}')}
RUN_ID=${RUN_ID:-$(date -u +%Y%m%d%H%M%S)-$$}
POSTGRES_IMAGE=${POSTGRES_IMAGE:-docker.io/library/postgres:16-alpine@sha256:f2f98726820d0342055351c6e9d36e705f5bfffb3dd53ff556325114b08afb6d}
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'
readonly OPERATOR_NS=kube-neuron
readonly NS=kubeneuron-pair
readonly ROOT=pair
readonly TOKEN=pair-failover-operator-token
readonly tag="pair-$RUN_ID"
readonly postgres_ref="kubeneuron-pair-postgres:$RUN_ID"

work_dir=$(mktemp -d)
OUT_DIR=${OUT_DIR:-$work_dir/out}
mkdir -p "$OUT_DIR"
created_cluster=0
built=0

note() { printf 'pair-failover: %s\n' "$*"; }
die() {
	note "FAIL: $*" >&2
	exit 1
}

cleanup() {
	local status=$?
	if [[ ${KEEP_CLUSTER:-0} != 1 ]]; then
		if ((created_cluster)); then
			"$KIND_BIN" delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
		fi
		if ((built)); then
			for target in operator controller agent; do
				"$DOCKER_BIN" rmi "kubeneuron-$target:$tag" >/dev/null 2>&1 || true
			done
			"$DOCKER_BIN" rmi "$postgres_ref" >/dev/null 2>&1 || true
		fi
	fi
	rm -rf -- "$work_dir/kubeconfig" "$work_dir/pki"
	exit "$status"
}
trap cleanup EXIT

load_image() {
	local archive="$work_dir/image.tar"
	"$DOCKER_BIN" save --platform "$LOAD_PLATFORM" -o "$archive" "$1" || die "cannot export $1"
	"$KIND_BIN" load image-archive "$archive" --name "$CLUSTER_NAME" >/dev/null || die "cannot load $1"
	rm -f "$archive"
}

# --- images and cluster ----------------------------------------------------------

note "building images from $(git -C "$SOURCE_ROOT" rev-parse --short HEAD)"
built=1
for target in operator controller agent; do
	"$DOCKER_BIN" build --platform "$LOAD_PLATFORM" --target "$target" --tag "kubeneuron-$target:$tag" \
		--file "$SOURCE_ROOT/build/Dockerfile" "$SOURCE_ROOT" >/dev/null || die "build $target"
done
"$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$POSTGRES_IMAGE" >/dev/null || die "pull $POSTGRES_IMAGE"
"$DOCKER_BIN" tag "$POSTGRES_IMAGE" "$postgres_ref"

grep -Fxq "$CLUSTER_NAME" <("$KIND_BIN" get clusters 2>/dev/null) && die "cluster $CLUSTER_NAME already exists"
printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n  image: %s\n- role: worker\n  image: %s\n- role: worker\n  image: %s\n' \
	"$NODE_IMAGE" "$NODE_IMAGE" "$NODE_IMAGE" >"$work_dir/kind.yaml"
"$KIND_BIN" create cluster --name "$CLUSTER_NAME" --config "$work_dir/kind.yaml" \
	--wait "${TIMEOUT_SECONDS}s" --kubeconfig "$work_dir/kubeconfig" >/dev/null || die "kind create"
created_cluster=1
export KUBECONFIG="$work_dir/kubeconfig"
"$KUBECTL_BIN" -n kube-system set resources daemonset/kindnet --limits=memory=256Mi --requests=memory=50Mi >/dev/null
for target in operator controller agent; do
	load_image "kubeneuron-$target:$tag"
done
load_image "$postgres_ref"

# --- operator, PostgreSQL, installation --------------------------------------------

"$KUBECTL_BIN" apply -k "$SOURCE_ROOT/config/crd" >/dev/null
"$KUBECTL_BIN" apply -f "$SOURCE_ROOT/config/default/namespace.yaml" >/dev/null
"$KUBECTL_BIN" apply -k "$SOURCE_ROOT/config/rbac" >/dev/null
sed -E -e "s|image: ghcr\.io/kubeneuron/kubeneuron/operator[:@][A-Za-z0-9._:-]+|image: kubeneuron-operator:$tag|" \
	-e "s|--installation-namespaces=kube-neuron\$|--installation-namespaces=kube-neuron,$NS|" \
	"$SOURCE_ROOT/config/default/operator_deployment.yaml" >"$work_dir/operator.yaml"
grep -Fq "image: kubeneuron-operator:$tag" "$work_dir/operator.yaml" || die "operator image substitution"
# An operator with --installation-namespaces manages installations only in
# them, with its RoleBinding in each, there when it starts; an earlier one
# works in every namespace.
"$KUBECTL_BIN" create namespace "$NS" >/dev/null
if grep -Fq -- '--installation-namespaces=' "$work_dir/operator.yaml"; then
	grep -Fq -- "--installation-namespaces=kube-neuron,$NS" "$work_dir/operator.yaml" || die "operator namespace substitution"
	"$KUBECTL_BIN" -n "$NS" create rolebinding kubeneuron-operator-namespace \
		--clusterrole=kubeneuron-operator-namespace --serviceaccount="$OPERATOR_NS:kubeneuron-operator" >/dev/null
fi
"$KUBECTL_BIN" apply -f "$work_dir/operator.yaml" >/dev/null
"$KUBECTL_BIN" -n "$OPERATOR_NS" patch deployment kubeneuron-operator --type=strategic \
	-p '{"spec":{"template":{"spec":{"containers":[{"name":"operator","imagePullPolicy":"Never"}]}}}}' >/dev/null
"$KUBECTL_BIN" -n "$OPERATOR_NS" rollout status deployment/kubeneuron-operator --timeout="${TIMEOUT_SECONDS}s" >/dev/null

"$KUBECTL_BIN" -n "$NS" create secret generic "$ROOT-operator-api-token" --from-literal=token="$TOKEN" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic "$ROOT-webhook-token" --from-literal=token=pair-failover-webhook >/dev/null
cat >"$work_dir/postgres.yaml" <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: pair-postgres}}
  template:
    metadata: {labels: {app: pair-postgres}}
    spec:
      containers:
      - name: postgres
        image: $postgres_ref
        imagePullPolicy: Never
        env:
        - {name: POSTGRES_USER, value: kubeneuron}
        - {name: POSTGRES_DB, value: kubeneuron}
        - {name: POSTGRES_HOST_AUTH_METHOD, value: trust}
        ports: [{containerPort: 5432}]
        readinessProbe: {exec: {command: [pg_isready, -U, kubeneuron]}, periodSeconds: 3}
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec: {selector: {app: pair-postgres}, ports: [{port: 5432}]}
EOF
"$KUBECTL_BIN" -n "$NS" apply -f "$work_dir/postgres.yaml" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic pair-postgres-dsn \
	--from-literal=dsn="postgres://kubeneuron@postgres.$NS.svc:5432/kubeneuron?sslmode=disable" >/dev/null
"$KUBECTL_BIN" -n "$NS" rollout status deployment/postgres --timeout="${TIMEOUT_SECONDS}s" >/dev/null

cat >"$work_dir/root.yaml" <<EOF
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata: {name: $ROOT-observe}
spec:
  kubeNeuronRef: $ROOT
  target: GPU
  steps: [{name: observe, action: Observe}]
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata: {name: $ROOT-policy}
spec:
  kubeNeuronRef: $ROOT
  priority: 1
  match: {class: pair-failover-test}
  playbookRef: $ROOT-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: KubeNeuron
metadata: {name: $ROOT}
spec:
  namespace: $NS
  controller: {image: "kubeneuron-controller:$tag"}
  agent:
    image: "kubeneuron-agent:$tag"
    tolerations: [{operator: Exists}]
  safety: {executionMode: DryRun}
  notifications:
    operatorAPIToken: {name: $ROOT-operator-api-token}
    webhookToken: {name: $ROOT-webhook-token}
  workflowStore:
    type: Postgres
    secretRef: {name: pair-postgres-dsn}
  observability:
    victoriaMetrics: {mode: External, endpoint: "http://vmsingle-unused.$NS.svc:8428"}
    alertmanager: {mode: External, endpoint: "http://alertmanager-unused.$NS.svc:9093"}
  tls:
    serverSecretRef: {name: $ROOT-controller-tls}
    clientCASecretRef: {name: $ROOT-agent-client-ca}
    clientSecretRef: {name: $ROOT-agent-tls}
    serverCASecretRef: {name: $ROOT-controller-server-ca}
EOF
"$KUBECTL_BIN" apply -f "$work_dir/root.yaml" >/dev/null
root_uid=$("$KUBECTL_BIN" get kubeneuron "$ROOT" -o jsonpath='{.metadata.uid}')
[[ -n $root_uid ]] || die "root object has no UID"

pki="$work_dir/pki"
mkdir -m 0700 "$pki"
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/server-ca.key" 2>/dev/null
openssl req -x509 -new -key "$pki/server-ca.key" -out "$pki/server-ca.crt" -subj "/CN=pair-server-ca" -days 7 >/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/client-ca.key" 2>/dev/null
openssl req -x509 -new -key "$pki/client-ca.key" -out "$pki/client-ca.crt" -subj "/CN=pair-client-ca" -days 7 >/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/server.key" 2>/dev/null
openssl req -new -key "$pki/server.key" -out "$pki/server.csr" -subj "/CN=$ROOT-controller.$NS.svc" >/dev/null 2>&1
openssl x509 -req -in "$pki/server.csr" -CA "$pki/server-ca.crt" -CAkey "$pki/server-ca.key" -CAcreateserial \
	-out "$pki/server.crt" -days 6 \
	-extfile <(printf 'extendedKeyUsage=serverAuth\nsubjectAltName=DNS:%s-controller,DNS:%s-controller.%s,DNS:%s-controller.%s.svc,DNS:%s-controller.%s.svc.cluster.local\n' \
		"$ROOT" "$ROOT" "$NS" "$ROOT" "$NS" "$ROOT" "$NS") >/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/client.key" 2>/dev/null
openssl req -new -key "$pki/client.key" -out "$pki/client.csr" -subj "/" >/dev/null 2>&1
openssl x509 -req -in "$pki/client.csr" -CA "$pki/client-ca.crt" -CAkey "$pki/client-ca.key" -CAcreateserial \
	-out "$pki/client.crt" -days 6 \
	-extfile <(printf 'extendedKeyUsage=clientAuth\nsubjectAltName=URI:spiffe://kubeneuron.io/installation/%s/agent\n' "$root_uid") >/dev/null 2>&1
"$KUBECTL_BIN" -n "$NS" create secret tls "$ROOT-controller-tls" --cert="$pki/server.crt" --key="$pki/server.key" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic "$ROOT-controller-server-ca" --from-file=ca.crt="$pki/server-ca.crt" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret tls "$ROOT-agent-tls" --cert="$pki/client.crt" --key="$pki/client.key" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic "$ROOT-agent-client-ca" --from-file=ca.crt="$pki/client-ca.crt" >/dev/null
rm -rf -- "$pki"

controller_pods() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$ROOT,app.kubernetes.io/component=controller" -o json
}
# The leader is the Lease holder: with a PostgreSQL store both Pods are Ready.
leader_pod() {
	"$KUBECTL_BIN" -n "$NS" get lease "$ROOT-controller" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true
}
# settled: two running, Ready controller Pods, none terminating, one of them
# holding the Lease.
settled() {
	local leader
	leader=$(leader_pod)
	[[ -n $leader ]] || return 1
	# shellcheck disable=SC2016 # $p is a jq variable
	controller_pods | "$JQ_BIN" -e --arg leader "$leader" '[.items[] | select(.metadata.deletionTimestamp == null)] as $p
		| ($p | length) == 2
		and ([$p[] | select(.status.phase == "Running")] | length) == 2
		and ([$p[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length) == 2
		and any($p[]; .metadata.name == $leader)' >/dev/null
}
wait_settled() {
	local deadline=$((SECONDS + TIMEOUT_SECONDS))
	until settled; do
		((SECONDS < deadline)) || die "controller pair did not settle: $(controller_pods | "$JQ_BIN" -c '[.items[] | {n: .metadata.name, phase: .status.phase, ready: ([.status.conditions[]? | select(.type == "Ready")][0].status)}]')"
		sleep 2
	done
}

note "waiting for the controller pair"
"$KUBECTL_BIN" -n "$NS" wait --for=create "deployment/$ROOT-controller" --timeout=120s >/dev/null
wait_settled

# --- probe ---------------------------------------------------------------------------

# One line per attempt: <seconds since boot> ok|fail. /proc/uptime is the
# kernel clock every kind node and Pod shares, so the probe and the failover
# events below are timed on one clock with 10 ms resolution. busybox wget
# exits non-zero on a refused connection, a timeout and any non-2xx answer.
cat >"$work_dir/probe.yaml" <<EOF
apiVersion: v1
kind: Pod
metadata: {name: probe}
spec:
  restartPolicy: Never
  containers:
  - name: probe
    image: $postgres_ref
    imagePullPolicy: Never
    env:
    - name: TOKEN
      valueFrom: {secretKeyRef: {name: $ROOT-operator-api-token, key: token}}
    command: [/bin/sh, -c]
    args:
    - |
      url=http://$ROOT-controller.$NS.svc:8080/api/v1/incidents
      while true; do
        if wget -q -T 1 -O /dev/null --header "Authorization: Bearer \$TOKEN" "\$url" 2>/dev/null; then r=ok; else r=fail; fi
        echo "\$(cut -d' ' -f1 /proc/uptime) \$r"
        sleep 0.2
      done
EOF
"$KUBECTL_BIN" -n "$NS" apply -f "$work_dir/probe.yaml" >/dev/null
"$KUBECTL_BIN" -n "$NS" wait --for=condition=Ready pod/probe --timeout=120s >/dev/null
# The API can take a while to answer after the pair settles.
deadline=$((SECONDS + 120))
until "$KUBECTL_BIN" -n "$NS" logs probe --tail=5 | grep -q ' ok$'; do
	((SECONDS < deadline)) || die "probe never reached the API before any failover: $("$KUBECTL_BIN" -n "$NS" logs probe --tail=3)"
	sleep 2
done

# --- failovers -------------------------------------------------------------------------

events="$OUT_DIR/events.txt"
probe_clock() { "$KUBECTL_BIN" -n "$NS" exec probe -- cut -d" " -f1 /proc/uptime; }
: >"$events"
crash_leader() {
	local pod node container
	pod=$(leader_pod)
	node=$("$KUBECTL_BIN" -n "$NS" get pod "$pod" -o jsonpath='{.spec.nodeName}')
	container=$("$DOCKER_BIN" exec "$node" crictl ps -q --name controller --label "io.kubernetes.pod.name=$pod" | head -1)
	[[ -n $container ]] || die "no controller container for $pod on $node"
	echo "$(probe_clock) crash $pod" >>"$events"
	"$DOCKER_BIN" exec "$node" crictl stop --timeout 0 "$container" >/dev/null
}
delete_leader() {
	local pod
	pod=$(leader_pod)
	echo "$(probe_clock) delete $pod" >>"$events"
	"$KUBECTL_BIN" -n "$NS" delete pod "$pod" --wait=false >/dev/null
}

for kind in crash delete; do
	for round in $(seq 1 "$ROUNDS"); do
		wait_settled
		sleep 20
		note "$kind round $round: leader $(leader_pod)"
		"${kind}_leader"
		sleep 45
	done
done
wait_settled
sleep 10
"$KUBECTL_BIN" -n "$NS" logs probe >"$OUT_DIR/probe.log"

# --- results -----------------------------------------------------------------------------

# Measure the first outage starting within 40 s of each event. Require a
# sample in that window and a final success before the next event or EOF.
# Recovery can take longer than 40 s, and a first success can be transient.
awk -v events="$events" '
	BEGIN { while ((getline line < events) > 0) { split(line, f, " "); n++; et[n] = f[1]; ek[n] = f[2] } }
	NF == 2 && $1 ~ /^[0-9]+([.][0-9]+)?$/ && ($2 == "ok" || $2 == "fail") {
		samples++; t[samples] = $1; r[samples] = $2
	}
	END {
		if (!n) { print "no failover events"; exit 1 }
		for (i = 1; i <= n; i++) {
			seen = 0; fails = 0; back = 0
			for (j = 1; j <= samples; j++) {
				if (t[j] < et[i]) continue
				if (i < n && t[j] >= et[i+1]) break
				last = r[j]
				if (t[j] <= et[i] + 40) seen = 1
				if (back || (!fails && t[j] > et[i] + 40)) continue
				if (last == "fail") {
					if (!fails) first = t[j]
					fails++
				} else if (fails) back = t[j]
			}
			if (!seen) {
				printf "%s %d: no probe samples within 40 s\n", ek[i], i
				failed = 1
			} else if (last != "ok") {
				printf "%s %d: no recovery before end of capture\n", ek[i], i
				failed = 1
			} else if (!fails) printf "%s %d: no failed request\n", ek[i], i
			else printf "%s %d: unavailable %.1f s (%d failed requests)\n", ek[i], i, back - first, fails
		}
		exit failed
	}' "$OUT_DIR/probe.log" | tee "$OUT_DIR/results.txt"
note "results in $OUT_DIR (source $(git -C "$SOURCE_ROOT" rev-parse --short HEAD))"
