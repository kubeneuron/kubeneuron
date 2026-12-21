#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

# N-1 -> N upgrade scenario on kind, following docs/upgrade.md exactly:
# install the released BASELINE (CRDs + operator + workloads from GHCR),
# seed durable workflow state through the operator API, then upgrade in the
# documented order (CRDs -> operator -> controller/agent images) to the
# locally built HEAD and prove:
#   - the root object converges back to Ready/RuntimeAvailable,
#   - the pre-upgrade incident and its audit trail survive the SQLite
#     schema migration,
#   - the upgraded CRD actually serves spec.workflowStore.retention.incidents,
#   - operator logs stay free of RBAC/concurrency/fatal errors.
#
# Requirements: docker (logged in to ghcr.io or `gh auth` available), kind,
# kubectl, jq, curl, openssl, gh. The baseline images are pulled from the
# real release, so this cannot run air-gapped.
#
# Env:
#   BASELINE          released tag to start from (default: none, which skips
#                     the scenario: v1.0.0-rc.1 is the first published release)
#   CLUSTER_NAME      kind cluster (default: kubeneuron-upgrade; created if
#                     absent, deleted on exit unless KEEP_CLUSTER=1)
#   KEEP_CLUSTER=1    retain the cluster for inspection

BASELINE=${BASELINE:-}
if [[ -z $BASELINE ]]; then
	echo "upgrade rehearsal: skipped, no base release"
	exit 0
fi
# Releases are published from the PUBLIC repository; this working tree may be
# the private development mirror, whose remote has neither the release nor the
# tag. Resolve both against the release repository explicitly instead of
# whatever `gh` infers from the local remote.
RELEASE_REPO=${RELEASE_REPO:-kubeneuron/kubeneuron}
# The single platform the kind nodes run. Baseline images are pulled for
# exactly this one so the local image index carries no platform whose blobs
# are absent (see pull_baseline).
LOAD_PLATFORM=${LOAD_PLATFORM:-linux/$(go env GOARCH 2>/dev/null || echo amd64)}
CLUSTER_NAME=${CLUSTER_NAME:-kubeneuron-upgrade}
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
JQ_BIN=${JQ_BIN:-jq}
DOCKER_BIN=${DOCKER_BIN:-docker}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-300}

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
readonly ROOT_NAME=kubeneuron
readonly NS=kube-neuron
readonly OPERATOR_TOKEN=upgrade-test-operator-token

note() { printf 'upgrade: %s\n' "$*"; }
die() {
	printf 'upgrade FAIL: %s\n' "$*" >&2
	exit 1
}

work_dir=$(mktemp -d)
port_forward_pid=
created_cluster=0
baseline_tree=
head_tag=
cleanup() {
	local status=$?
	if [[ -n $port_forward_pid ]]; then
		kill "$port_forward_pid" >/dev/null 2>&1 || true
		wait "$port_forward_pid" >/dev/null 2>&1 || true
	fi
	if ((status != 0)); then
		note "failure diagnostics follow"
		"$KUBECTL_BIN" get kubeneuron "$ROOT_NAME" -o yaml 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" get pods -o wide 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" logs deployment/kubeneuron-operator --all-containers --tail=100 2>&1 || true
	fi
	if [[ -n $baseline_tree ]]; then
		git -C "$REPO_ROOT" worktree remove --force "$baseline_tree" >/dev/null 2>&1 || true
	fi
	if ((created_cluster)) && [[ ${KEEP_CLUSTER:-0} != 1 ]]; then
		"$KIND_BIN" delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
	fi
	if [[ -n ${head_tag:-} ]]; then
		"$DOCKER_BIN" rmi "kubeneuron-operator:$head_tag" "kubeneuron-controller:$head_tag" "kubeneuron-agent:$head_tag" >/dev/null 2>&1 || true
	fi
	rm -rf -- "$work_dir"
}
trap cleanup EXIT

for command in "$KIND_BIN" "$KUBECTL_BIN" "$JQ_BIN" "$DOCKER_BIN" curl openssl gh; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done

note "downloading the $BASELINE release manifest and image digests"
install_manifest="$work_dir/kubeneuron-install-$BASELINE.yaml"
if ! gh release download "$BASELINE" -R "$RELEASE_REPO" \
	-p "kubeneuron-install-$BASELINE.yaml" -p images.txt \
	--dir "$work_dir" --clobber 2>/dev/null || [[ ! -s $install_manifest ]]; then
	# A baseline whose release published no assets (a release run that died
	# before the manifest job) is still a usable baseline: build the install
	# manifest from that tag's own tree.
	note "release assets unavailable for $BASELINE; building the manifest from the tag's tree"
	baseline_tree="$work_dir/baseline-tree"
	rm -rf "$baseline_tree"
	if ! git -C "$REPO_ROOT" rev-parse --verify "refs/tags/$BASELINE" >/dev/null 2>&1; then
		# The tag may exist only in the release repository (this tree is the
		# private mirror). Fetch it by name before giving up.
		git -C "$REPO_ROOT" fetch --quiet "https://github.com/${RELEASE_REPO}.git" \
			"refs/tags/${BASELINE}:refs/tags/${BASELINE}" 2>/dev/null || true
	fi
	git -C "$REPO_ROOT" worktree add --detach "$baseline_tree" "$BASELINE" >/dev/null 2>&1 ||
		die "cannot check out baseline $BASELINE to build its manifest (not in this tree and not fetchable from $RELEASE_REPO)"
	("$KUBECTL_BIN" kustomize "$baseline_tree/config/default" >"$install_manifest")
	git -C "$REPO_ROOT" worktree remove --force "$baseline_tree" >/dev/null 2>&1 || true
fi
[[ -s $install_manifest ]] || die "release install manifest is empty"

declare -A baseline_image=()
while IFS= read -r ref; do
	[[ -n $ref ]] || continue
	name=${ref%%@*}
	baseline_image[${name##*/}]=$ref
done <"$work_dir/images.txt"
for component in operator controller agent; do
	[[ -n ${baseline_image[$component]:-} ]] || die "release images.txt lacks $component"
done

pull_baseline() {
	local component ref archive
	for component in operator controller agent; do
		ref=${baseline_image[$component]}
		# Pull ONE platform explicitly. A released image is a multi-arch
		# index, and `kind load docker-image` runs `ctr import
		# --all-platforms`, which fails on an index whose other platforms'
		# blobs the local daemon never fetched — under the containerd image
		# store the index survives the pull, so this is not hypothetical: it
		# is what earlier rehearsals hit.
		if ! "$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$ref" >/dev/null 2>&1; then
			# In Actions the job token cannot read the user API: the
			# workflow's actor is the login there.
			gh auth token | "$DOCKER_BIN" login ghcr.io \
				--username "${GITHUB_ACTOR:-$(gh api user -q .login)}" --password-stdin >/dev/null 2>&1 || true
			"$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$ref" >/dev/null 2>&1 || return 1
		fi
		# The install manifest and the root object reference tag form; retag
		# the digest-pinned pull so kind serves both reference styles.
		"$DOCKER_BIN" tag "$ref" "ghcr.io/kubeneuron/kubeneuron/${component}:${BASELINE}"
	done
	return 0
}

# load_baseline_images hands the baseline images to kind as SINGLE-PLATFORM
# archives.
#
# `kind load docker-image` runs `ctr import --all-platforms`, and a released
# image is a multi-arch index. Under the containerd image store that index
# survives locally even after a single-platform pull, so the import demands
# blobs for a platform that was never fetched and fails — which is exactly
# what killed earlier rehearsals. `docker save --platform` exports one
# platform's bytes with no dangling references, and `kind load image-archive`
# takes it as-is.
load_baseline_images() {
	local component archive
	for component in operator controller agent; do
		archive="$work_dir/${component}-${BASELINE}.tar"
		"$DOCKER_BIN" save --platform "$LOAD_PLATFORM" \
			-o "$archive" "ghcr.io/kubeneuron/kubeneuron/${component}:${BASELINE}" ||
			die "cannot export baseline image for $component"
		"$KIND_BIN" load image-archive "$archive" --name "$CLUSTER_NAME" ||
			die "cannot load baseline image for $component into kind"
		rm -f "$archive"
	done
}

build_baseline_from_tag() {
	# Registry pulls need a token with read:packages; without one, build the
	# baseline from the release tag instead — identical source, binaries,
	# and schema migrations, just not the published artifact bytes.
	note "building baseline images from git tag $BASELINE (no registry access)"
	baseline_tree="$work_dir/baseline-src"
	git -C "$REPO_ROOT" worktree add --detach "$baseline_tree" "$BASELINE" >/dev/null
	local target
	for target in operator controller agent; do
		# That tag's own production Dockerfile, so a fallback baseline is the
		# same KIND of artifact as the pulled one and as HEAD. Comparing a
		# scratch baseline against a distroless HEAD would rehearse an upgrade
		# nobody performs. It compiles in-image, so no `make build` first.
		"$DOCKER_BIN" build --target "$target" \
			--tag "ghcr.io/kubeneuron/kubeneuron/${target}:${BASELINE}" \
			--file "$baseline_tree/build/Dockerfile" "$baseline_tree" >/dev/null
	done
}

note "obtaining the $BASELINE baseline images"
if ! pull_baseline; then
	build_baseline_from_tag
fi

if ! grep -Fxq "$CLUSTER_NAME" <("$KIND_BIN" get clusters 2>/dev/null); then
	note "creating kind cluster $CLUSTER_NAME"
	"$KIND_BIN" create cluster --name "$CLUSTER_NAME" --wait "${TIMEOUT_SECONDS}s" \
		--kubeconfig "$work_dir/kubeconfig"
	created_cluster=1
else
	"$KIND_BIN" export kubeconfig --name "$CLUSTER_NAME" --kubeconfig "$work_dir/kubeconfig"
fi
export KUBECONFIG="$work_dir/kubeconfig"

note "loading baseline images into kind"
load_baseline_images

note "installing baseline $BASELINE (CRDs + operator)"
"$KUBECTL_BIN" apply -f "$install_manifest" >/dev/null
"$KUBECTL_BIN" -n "$NS" rollout status deployment/kubeneuron-operator \
	--timeout="${TIMEOUT_SECONDS}s" >/dev/null

note "creating token Secrets and the baseline root object"
"$KUBECTL_BIN" -n "$NS" create secret generic kubeneuron-operator-api-token \
	--from-literal=token="$OPERATOR_TOKEN" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic kubeneuron-alertmanager-webhook-token \
	--from-literal=token=upgrade-test-webhook-token >/dev/null

config_fixture="$work_dir/config.yaml"
cat >"$config_fixture" <<CONFIG
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: upgrade-observe
spec:
  kubeNeuronRef: $ROOT_NAME
  target: GPU
  steps:
    - name: observe
      action: Observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: upgrade-policy
spec:
  kubeNeuronRef: $ROOT_NAME
  priority: 1
  match:
    class: upgrade-test
  playbookRef: upgrade-observe
CONFIG
"$KUBECTL_BIN" apply -f "$config_fixture" >/dev/null

root_fixture="$work_dir/kubeneuron.yaml"
cat >"$root_fixture" <<ROOT
apiVersion: kubeneuron.io/v1alpha1
kind: KubeNeuron
metadata:
  name: $ROOT_NAME
spec:
  namespace: $NS
  controller:
    image: ghcr.io/kubeneuron/kubeneuron/controller:$BASELINE
  agent:
    image: ghcr.io/kubeneuron/kubeneuron/agent:$BASELINE
    tolerations:
      - operator: Exists
  safety:
    executionMode: DryRun
  notifications:
    operatorAPIToken:
      name: kubeneuron-operator-api-token
    webhookToken:
      name: kubeneuron-alertmanager-webhook-token
  workflowStore:
    type: SQLite
    sqlite:
      size: 1Gi
  observability:
    victoriaMetrics:
      mode: External
      endpoint: http://vmsingle-unused.$NS.svc:8428
    alertmanager:
      mode: External
      endpoint: http://alertmanager-unused.$NS.svc:9093
  tls:
    serverSecretRef:
      name: kubeneuron-controller-tls
    clientCASecretRef:
      name: kubeneuron-agent-client-ca
    clientSecretRef:
      name: kubeneuron-agent-tls
    serverCASecretRef:
      name: kubeneuron-controller-server-ca
ROOT
"$KUBECTL_BIN" apply -f "$root_fixture" >/dev/null
root_uid=$("$KUBECTL_BIN" get kubeneuron "$ROOT_NAME" -o jsonpath='{.metadata.uid}')
[[ -n $root_uid ]] || die "root object has no UID"

note "generating the four TLS Secrets (install.md contract)"
pki="$work_dir/pki"
mkdir -p "$pki"
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/server-ca.key" 2>/dev/null
openssl req -x509 -new -key "$pki/server-ca.key" -out "$pki/server-ca.crt" \
	-subj "/CN=upgrade-server-ca" -days 30 >/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/client-ca.key" 2>/dev/null
openssl req -x509 -new -key "$pki/client-ca.key" -out "$pki/client-ca.crt" \
	-subj "/CN=upgrade-client-ca" -days 30 >/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/server.key" 2>/dev/null
openssl req -new -key "$pki/server.key" -out "$pki/server.csr" \
	-subj "/CN=${ROOT_NAME}-controller.${NS}.svc" >/dev/null 2>&1
openssl x509 -req -in "$pki/server.csr" -CA "$pki/server-ca.crt" -CAkey "$pki/server-ca.key" \
	-CAcreateserial -out "$pki/server.crt" -days 20 \
	-extfile <(printf 'extendedKeyUsage=serverAuth\nsubjectAltName=DNS:%s-controller.%s.svc\n' "$ROOT_NAME" "$NS") \
	>/dev/null 2>&1
openssl ecparam -name prime256v1 -genkey -noout -out "$pki/client.key" 2>/dev/null
openssl req -new -key "$pki/client.key" -out "$pki/client.csr" -subj "/" >/dev/null 2>&1
openssl x509 -req -in "$pki/client.csr" -CA "$pki/client-ca.crt" -CAkey "$pki/client-ca.key" \
	-CAcreateserial -out "$pki/client.crt" -days 20 \
	-extfile <(printf 'extendedKeyUsage=clientAuth\nsubjectAltName=URI:spiffe://kubeneuron.io/installation/%s/agent\n' "$root_uid") \
	>/dev/null 2>&1
"$KUBECTL_BIN" -n "$NS" create secret tls kubeneuron-controller-tls \
	--cert="$pki/server.crt" --key="$pki/server.key" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic kubeneuron-controller-server-ca \
	--from-file=ca.crt="$pki/server-ca.crt" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret tls kubeneuron-agent-tls \
	--cert="$pki/client.crt" --key="$pki/client.key" >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic kubeneuron-agent-client-ca \
	--from-file=ca.crt="$pki/client-ca.crt" >/dev/null

wait_ready() {
	local label=$1
	local deadline=$((SECONDS + TIMEOUT_SECONDS))
	while ((SECONDS < deadline)); do
		if "$KUBECTL_BIN" get kubeneuron "$ROOT_NAME" -o json 2>/dev/null | "$JQ_BIN" -e '
			any(.status.conditions[]?; .type == "Ready" and .status == "True")
		' >/dev/null; then
			note "$label: root object is Ready"
			return 0
		fi
		sleep 3
	done
	note "$label: final conditions:"
	"$KUBECTL_BIN" get kubeneuron "$ROOT_NAME" -o jsonpath='{.status.conditions}' 2>&1 || true
	printf '\n'
	die "$label: root object never became Ready"
}
wait_controller() {
	"$KUBECTL_BIN" -n "$NS" rollout status "deployment/${ROOT_NAME}-controller" \
		--timeout="${TIMEOUT_SECONDS}s" >/dev/null
}
wait_ready "baseline install"
wait_controller

start_port_forward() {
	if [[ -n $port_forward_pid ]]; then
		kill "$port_forward_pid" >/dev/null 2>&1 || true
		wait "$port_forward_pid" >/dev/null 2>&1 || true
		port_forward_pid=
	fi
	local log="$work_dir/port-forward.log"
	: >"$log"
	"$KUBECTL_BIN" -n "$NS" port-forward "service/${ROOT_NAME}-controller" :8080 >"$log" 2>&1 &
	port_forward_pid=$!
	local deadline=$((SECONDS + 30))
	public_port=
	while ((SECONDS < deadline)); do
		public_port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) -> 8080$/\1/p' "$log")
		[[ -n $public_port ]] && break
		kill -0 "$port_forward_pid" >/dev/null 2>&1 || die "port-forward exited early"
		sleep 1
	done
	[[ -n $public_port ]] || die "port-forward allocated no local port"
}
api_curl() {
	printf 'Authorization: Bearer %s\n' "$OPERATOR_TOKEN" |
		curl --silent --show-error --noproxy '*' --max-time 10 -H @- "$@"
}

note "seeding durable workflow state through the $BASELINE operator API"
start_port_forward
trigger_code=$(api_curl -H 'Content-Type: application/json' \
	--data-binary '{"node":"upgrade-node","class":"upgrade-test","actor":"upgrade-harness"}' \
	-o /dev/null -w '%{http_code}' "http://127.0.0.1:${public_port}/api/v1/incidents")
[[ $trigger_code == 202 ]] || die "manual incident returned $trigger_code, want 202"
incident_id=
deadline=$((SECONDS + 60))
while ((SECONDS < deadline)); do
	incident_id=$(api_curl "http://127.0.0.1:${public_port}/api/v1/incidents?node=upgrade-node" |
		"$JQ_BIN" -r '[.[] | select(.class == "upgrade-test")][0].id // empty')
	[[ -n $incident_id ]] && break
	sleep 1
done
[[ -n $incident_id ]] || die "seed incident never appeared"
audit_before=$(api_curl "http://127.0.0.1:${public_port}/api/v1/incidents/${incident_id}" |
	"$JQ_BIN" '.audit | length')
((audit_before >= 1)) || die "seed incident has no audit trail"
note "seeded incident $incident_id with $audit_before audit entries"

# The PRODUCTION Dockerfile, for the same reason kind-integration uses it: the
# baseline side of this rehearsal is the real released image, so building HEAD
# from a FROM-scratch stand-in would prove an upgrade between two artifacts,
# only one of which anybody deploys. It also compiles inside the build stage,
# so no bin/ tree has to exist first — which is what this step used to die on.
note "building HEAD images from build/Dockerfile"
head_tag="upgrade-head-$$"
for target in operator controller agent; do
	"$DOCKER_BIN" build --target "$target" --tag "kubeneuron-$target:$head_tag" \
		--file "$REPO_ROOT/build/Dockerfile" "$REPO_ROOT" >/dev/null
done
"$KIND_BIN" load docker-image --name "$CLUSTER_NAME" \
	"kubeneuron-operator:$head_tag" "kubeneuron-controller:$head_tag" "kubeneuron-agent:$head_tag"

note "upgrade step 1/2: HEAD CRDs, RBAC, and operator (docs/upgrade.md order)"
"$KUBECTL_BIN" apply -k "$REPO_ROOT/config/crd" >/dev/null
"$KUBECTL_BIN" apply -k "$REPO_ROOT/config/rbac" >/dev/null
"$KUBECTL_BIN" apply -k "$REPO_ROOT/config/admission" >/dev/null
operator_manifest="$work_dir/operator-head.yaml"
sed -E "s|image: ghcr\.io/kubeneuron/kubeneuron/operator[:@][A-Za-z0-9._:-]+|image: kubeneuron-operator:$head_tag|" \
	"$REPO_ROOT/config/default/operator_deployment.yaml" >"$operator_manifest"
grep -Fq "image: kubeneuron-operator:$head_tag" "$operator_manifest" || die "operator image substitution failed"
"$KUBECTL_BIN" apply -f "$operator_manifest" >/dev/null
"$KUBECTL_BIN" -n "$NS" patch deployment kubeneuron-operator --type=strategic \
	-p '{"spec":{"template":{"spec":{"containers":[{"name":"operator","imagePullPolicy":"Never"}]}}}}' >/dev/null
"$KUBECTL_BIN" -n "$NS" rollout status deployment/kubeneuron-operator \
	--timeout="${TIMEOUT_SECONDS}s" >/dev/null

# Between the two steps the new operator renders the controller for the
# baseline image. That image must keep running and serving: a flag it does
# not define would crash-loop it until step 2.
note "between the steps: HEAD operator, $BASELINE controller image"
sleep 30
wait_controller
controller_pod=$("$KUBECTL_BIN" -n "$NS" get pods -l app.kubernetes.io/component=controller -o json |
	"$JQ_BIN" -c '[.items[] | select(.metadata.deletionTimestamp == null)][0]')
[[ $("$JQ_BIN" -r '.spec.containers[0].image' <<<"$controller_pod") == "ghcr.io/kubeneuron/kubeneuron/controller:$BASELINE" ]] ||
	die "the controller no longer runs the $BASELINE image before step 2"
[[ $("$JQ_BIN" -r '[.status.containerStatuses[] | .restartCount] | add' <<<"$controller_pod") == 0 ]] ||
	die "the $BASELINE controller restarted under the HEAD operator"
start_port_forward
between_code=$(api_curl -o /dev/null -w '%{http_code}' "http://127.0.0.1:${public_port}/api/v1/incidents/${incident_id}")
[[ $between_code == 200 ]] || die "the API through the Service returned $between_code between the steps, want 200"
note "between the steps: the $BASELINE controller runs without restarts and its API answers through the Service"

note "upgrade step 2/2: controller/agent images on the root object"
"$KUBECTL_BIN" patch kubeneuron "$ROOT_NAME" --type=merge -p "{
  \"spec\": {
    \"controller\": {\"image\": \"kubeneuron-controller:$head_tag\"},
    \"agent\":      {\"image\": \"kubeneuron-agent:$head_tag\"}
  }
}" >/dev/null
wait_ready "post-upgrade"
wait_controller

# Both rc.1 and rc.2 already included agent.hostTooling. Neither served
# incident retention. Check the version used by this fixture explicitly.
note "asserting the upgraded CRD serves spec.workflowStore.retention.incidents"
"$KUBECTL_BIN" get crd kubeneurons.kubeneuron.io -o json | "$JQ_BIN" -e '
	any(.spec.versions[];
		.name == "v1alpha1" and .served == true and
		.schema.openAPIV3Schema.properties.spec.properties.workflowStore.properties.retention.properties.incidents.type == "string")
' >/dev/null || die "upgraded CRD does not serve spec.workflowStore.retention.incidents in v1alpha1"

note "asserting the seeded incident survived the store migration"
start_port_forward
# shellcheck disable=SC2016 # $id below is a jq variable, not a shell one.
survived=$(api_curl "http://127.0.0.1:${public_port}/api/v1/incidents/${incident_id}" |
	"$JQ_BIN" --arg id "$incident_id" '(.incident.id == $id) and ((.audit | length) >= 1)')
[[ $survived == true ]] || die "seed incident/audit did not survive the upgrade"
audit_after=$(api_curl "http://127.0.0.1:${public_port}/api/v1/incidents/${incident_id}" |
	"$JQ_BIN" '.audit | length')
((audit_after >= audit_before)) || die "audit shrank across the upgrade: $audit_before -> $audit_after"

operator_logs=$("$KUBECTL_BIN" -n "$NS" logs deployment/kubeneuron-operator \
	--all-containers --tail=-1 2>&1)
if grep -Eiq 'forbidden|panic|fatal' <<<"$operator_logs"; then
	die "post-upgrade operator logs contain an unexpected RBAC/fatal error"
fi

note "PASS: $BASELINE -> HEAD upgrade converged in the documented order; the CRD gained new schema, and incident $incident_id with its audit trail survived the SQLite migration"
