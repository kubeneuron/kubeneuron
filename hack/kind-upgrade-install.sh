#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
set -Eeuo pipefail

# BASELINE -> HEAD upgrade rehearsal on kind through the installer a user
# runs: the BASELINE release's own install.sh installs it, and HEAD's
# deploy/install.sh upgrades it in one call, with no manual step in between.
# hack/kind-upgrade-rollback.sh covers the manifest path, the rollback and the
# runtime contract lifecycle; this script covers what a user of install.sh
# keeps across the upgrade:
#
#   1. install BASELINE with its install.sh (its install manifest and the
#      digest-pinned images of images.txt, loaded into kind) as the root
#      kubeneuron in kube-neuron, agents on both nodes. The operator API
#      token and the panel users Secret are created first, by this script,
#      so the installer keeps them and prints no credential. With STORE=postgres
#      the root object is then made again with a PostgreSQL workflow store
#      (the type cannot change in place and BASELINE's installer has no store
#      option), as an HA user writes the object;
#   2. seed, on BASELINE: one manual incident with its audit, a password user
#      and the static token, both answering 200; on the worker an agent action
#      journal written by BASELINE's own journal code with one step finished
#      and reported and one GPU reset claimed and running (the node or agent
#      went down mid-step); on the control-plane node a journal whose third
#      line holds a running record cut short by a failed append followed by
#      that record again, as BASELINE's code writes it, which the BASELINE
#      agent refuses to start on ("opening action journal");
#   3. run HEAD's deploy/install.sh once (the HEAD install manifest and
#      images built from build/Dockerfile) and require it to succeed;
#   4. assert: the root is Ready, every controller and agent Pod is Ready on
#      HEAD images with no restart, the incident is served with the same audit
#      actions, the token and the password sign-in answer 200, automation is
#      not paused, the cluster role BASELINE's operator made for the
#      controller is gone, and on both nodes the HEAD agent started on the
#      journal, recovered the damaged line, and recorded each interrupted step
#      as outcome unknown without running it again.
#
# CPU-only. No kind node has a GPU, so no real step can run: the journals are
# written by BASELINE's journal package on the runner, not by a live step.
#
# Requirements: docker, kind, kubectl, jq, curl, openssl, gh, git, go.
# The baseline images are pulled from the real release.
#
# Env:
#   BASELINE          released tag to start from, v1.0.0-rc.1 or later
#                     (default: none, which skips the rehearsal)
#   STORE             sqlite (default) or postgres
#   CLUSTER_NAME      kind cluster (default: kubeneuron-upgrade-install;
#                     created, and deleted on exit unless KEEP_CLUSTER=1)
#   TIMEOUT_SECONDS   per-wait timeout (default: 300)
#   POSTGRES_IMAGE    throwaway database image (default: the
#                     hack/kind-upgrade-rollback.sh pin)
#   KIND_BIN, KUBECTL_BIN, DOCKER_BIN, JQ_BIN, GO_BIN  command paths

BASELINE=${BASELINE-}
if [[ -z $BASELINE ]]; then
	message="install.sh upgrade rehearsal: skipped, no base release"
	echo "$message"
	if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
		echo "$message" >> "$GITHUB_STEP_SUMMARY"
	fi
	exit 0
fi
RELEASE_REPO=${RELEASE_REPO:-kubeneuron/kubeneuron}
LOAD_PLATFORM=${LOAD_PLATFORM:-}
CLUSTER_NAME=${CLUSTER_NAME:-kubeneuron-upgrade-install}
STORE=${STORE:-sqlite}
POSTGRES_IMAGE=${POSTGRES_IMAGE:-docker.io/library/postgres:16-alpine@sha256:f2f98726820d0342055351c6e9d36e705f5bfffb3dd53ff556325114b08afb6d}
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
JQ_BIN=${JQ_BIN:-jq}
DOCKER_BIN=${DOCKER_BIN:-docker}
GO_BIN=${GO_BIN:-go}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-300}
RUN_ID=${RUN_ID:-$(date -u +%Y%m%d%H%M%S)-$$}
# The same immutable node image hack/kind-integration.sh pins.
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'

REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
readonly NAME=kubeneuron NS=kube-neuron
readonly BASELINE_REGISTRY=ghcr.io/kubeneuron/kubeneuron
readonly controllerPort=8080
readonly JOURNAL=/var/lib/kube-neuron/actions.jsonl
readonly PROBE_USER=upgrade-probe
readonly INTERRUPTED_ACTION=act-upgrade-running DAMAGED_ACTION=act-upgrade-damaged

note() { printf 'upgrade-install[%s]: %s\n' "$STORE" "$*"; }
die() {
	printf 'upgrade-install[%s] FAIL: %s\n' "$STORE" "$*" >&2
	exit 1
}
[[ $STORE == sqlite || $STORE == postgres ]] || die "STORE must be sqlite or postgres (got $STORE)"

umask 077
work_dir=$(mktemp -d "${TMPDIR:-/tmp}/kubeneuron-upgrade-install.XXXXXX")
port_forward_pid=
created_cluster=0
baseline_tree=
head_tag="upgrade-install-head-$RUN_ID"
postgres_ref="kubeneuron-upgrade-postgres:$RUN_ID"
postgres_tagged=0
head_images_built=0
stop_port_forward() {
	if [[ -n $port_forward_pid ]]; then
		kill "$port_forward_pid" >/dev/null 2>&1 || true
		wait "$port_forward_pid" >/dev/null 2>&1 || true
		port_forward_pid=
	fi
}
cleanup() {
	local status=$?
	stop_port_forward
	if ((status != 0)) && ((created_cluster)) && [[ ${KUBECONFIG:-} == "$work_dir/kubeconfig" && -s $KUBECONFIG ]]; then
		note "failure diagnostics follow"
		"$KUBECTL_BIN" get kubeneuron "$NAME" -o yaml 2>&1 | sed -n '/^status:/,$p' || true
		"$KUBECTL_BIN" -n "$NS" get pods -o wide 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" logs "deployment/$NAME-controller" --all-containers --tail=60 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" logs -l app.kubernetes.io/component=agent --all-containers --prefix --tail=20 2>&1 || true
		"$KUBECTL_BIN" -n "$NS" logs deployment/kubeneuron-operator --all-containers --tail=60 2>&1 || true
	fi
	if [[ -n $baseline_tree ]]; then
		git -C "$REPO_ROOT" worktree remove --force "$baseline_tree" >/dev/null 2>&1 || true
	fi
	if ((created_cluster)) && [[ ${KEEP_CLUSTER:-0} != 1 ]]; then
		"$KIND_BIN" delete cluster --name "$CLUSTER_NAME" >/dev/null 2>&1 || true
	fi
	if ((head_images_built)); then
		"$DOCKER_BIN" rmi "kubeneuron-operator:$head_tag" "kubeneuron-controller:$head_tag" \
			"kubeneuron-agent:$head_tag" >/dev/null 2>&1 || true
	fi
	if ((postgres_tagged)); then
		"$DOCKER_BIN" rmi "$postgres_ref" >/dev/null 2>&1 || true
	fi
	rm -rf -- "$work_dir"
}
trap cleanup EXIT

for command in "$KIND_BIN" "$KUBECTL_BIN" "$JQ_BIN" "$DOCKER_BIN" "$GO_BIN" curl openssl gh git sed grep; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done
if ! docker_version=$("$DOCKER_BIN" info --format '{{.ServerVersion}}' 2>&1); then
	die "Docker is unavailable: $docker_version"
fi
[[ -n $LOAD_PLATFORM ]] || LOAD_PLATFORM=linux/$("$DOCKER_BIN" version --format '{{.Server.Arch}}')
started=$SECONDS
phase_started=$SECONDS
phase() {
	note "$1 took $((SECONDS - phase_started))s"
	phase_started=$SECONDS
}
note "run $RUN_ID: baseline $BASELINE, Docker $docker_version, kind $("$KIND_BIN" version | awk 'NR == 1 {print $2}')"

# Credentials this run makes. On GitHub Actions they are masked before any
# command can print them.
operator_token=$(openssl rand -hex 32)
probe_password=$(openssl rand -hex 16)
if [[ ${GITHUB_ACTIONS:-} == true ]]; then
	echo "::add-mask::$operator_token"
	echo "::add-mask::$probe_password"
fi

# --- baseline artifacts and its journal writer ------------------------------------

note "checking out $BASELINE (its install.sh fallback and its journal package)"
if ! git -C "$REPO_ROOT" rev-parse --verify "refs/tags/$BASELINE" >/dev/null 2>&1; then
	git -C "$REPO_ROOT" fetch --quiet "https://github.com/${RELEASE_REPO}.git" \
		"refs/tags/${BASELINE}:refs/tags/${BASELINE}" 2>/dev/null || true
fi
baseline_tree="$work_dir/baseline-tree"
git -C "$REPO_ROOT" worktree add --detach "$baseline_tree" "$BASELINE" >/dev/null 2>&1 ||
	die "cannot check out baseline $BASELINE"

note "downloading the $BASELINE install.sh, install manifest and image digests"
install_manifest="$work_dir/kubeneuron-install-$BASELINE.yaml"
baseline_installer="$work_dir/install.sh"
if ! gh release download "$BASELINE" -R "$RELEASE_REPO" \
	-p "kubeneuron-install-$BASELINE.yaml" -p images.txt -p install.sh \
	--dir "$work_dir" --clobber 2>/dev/null || [[ ! -s $install_manifest || ! -s $baseline_installer ]]; then
	note "release assets unavailable for $BASELINE; using the tag's tree"
	"$KUBECTL_BIN" kustomize "$baseline_tree/config/default" >"$install_manifest"
	cp "$baseline_tree/deploy/install.sh" "$baseline_installer"
	: >"$work_dir/images.txt"
fi
[[ -s $install_manifest ]] || die "release install manifest is empty"

# The seed program is built from BASELINE's tree, so the journals are written
# by BASELINE's own journal code and the password hash by the bcrypt that
# BASELINE's kubeneuronctl uses. It lives only in the throwaway worktree.
mkdir -p "$baseline_tree/cmd/upgrade-seed"
cat >"$baseline_tree/cmd/upgrade-seed/main.go" <<'EOF'
// Seed data for hack/kind-upgrade-install.sh, built from the baseline tree.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func must[T any](v T, err error) T {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return v
}

// running receives, claims and starts one GPU reset.
func running(j *actionjournal.Journal, id string) {
	a := types.Action{ID: id, Type: types.ActionGPUReset, Params: map[string]string{"gpu_index": "1"}}
	must(j.RecordReceived(a))
	must(j.SetClaim(id, "lease-"+id, time.Now().Add(2*time.Minute)))
	must(j.MarkRunning(id))
}

func main() {
	switch os.Args[1] {
	case "passwd":
		password := must(io.ReadAll(os.Stdin))
		fmt.Println(string(must(bcrypt.GenerateFromPassword(bytes.TrimSpace(password), bcrypt.DefaultCost))))
	case "interrupted":
		j := must(actionjournal.Open(os.Args[2]))
		done := types.Action{ID: "act-upgrade-done", Type: types.ActionGPUReset, Params: map[string]string{"gpu_index": "0"}}
		must(j.RecordReceived(done))
		must(j.SetClaim(done.ID, "lease-done", time.Now().Add(2*time.Minute)))
		must(j.MarkRunning(done.ID))
		must(j.RecordOutcome(done.ID, types.ActionResult{ActionID: done.ID, OK: true, Output: "reset done",
			StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now()}))
		must(j.MarkReported(done.ID))
		running(j, os.Args[3])
	case "damaged":
		// The running marker (line 3) is cut after 40 bytes by a failed
		// append and written again on the same line, as the baseline's
		// append does after a cut.
		j := must(actionjournal.Open(os.Args[2]))
		running(j, os.Args[3])
		lines := bytes.SplitAfter(must(os.ReadFile(os.Args[2])), []byte("\n"))
		if len(lines) < 3 || len(lines[2]) <= 40 {
			fmt.Fprintln(os.Stderr, "unexpected journal layout")
			os.Exit(1)
		}
		lines[2] = append(append([]byte{}, lines[2][:40]...), lines[2]...)
		if err := os.WriteFile(os.Args[2], bytes.Join(lines, nil), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: upgrade-seed passwd|interrupted PATH ID|damaged PATH ID")
		os.Exit(2)
	}
}
EOF
note "building the seed program from $BASELINE"
(cd "$baseline_tree" && "$GO_BIN" build -o "$work_dir/upgrade-seed" ./cmd/upgrade-seed) ||
	die "cannot build the seed program from $BASELINE"
"$work_dir/upgrade-seed" interrupted "$work_dir/journal-interrupted.jsonl" "$INTERRUPTED_ACTION" ||
	die "cannot write the interrupted journal"
"$work_dir/upgrade-seed" damaged "$work_dir/journal-damaged.jsonl" "$DAMAGED_ACTION" ||
	die "cannot write the damaged journal"
probe_hash=$(printf '%s' "$probe_password" | "$work_dir/upgrade-seed" passwd) || die "cannot hash the probe password"

declare -A baseline_image=()
while IFS= read -r ref; do
	[[ -n $ref ]] || continue
	name=${ref%%@*}
	baseline_image[${name##*/}]=$ref
done <"$work_dir/images.txt"

pull_baseline() {
	local component ref
	for component in operator controller agent; do
		ref=${baseline_image[$component]:-}
		[[ -n $ref ]] || return 1
		# ONE platform, explicitly: see hack/kind-upgrade.sh pull_baseline.
		if ! "$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$ref" >/dev/null 2>&1; then
			gh auth token | "$DOCKER_BIN" login ghcr.io \
				--username "$(gh api user -q .login)" --password-stdin >/dev/null 2>&1 || true
			"$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$ref" >/dev/null 2>&1 || return 1
		fi
		"$DOCKER_BIN" tag "$ref" "${BASELINE_REGISTRY}/${component}:${BASELINE}"
	done
}
build_baseline_from_tag() {
	note "building baseline images from git tag $BASELINE (no registry access)"
	local target
	for target in operator controller agent; do
		"$DOCKER_BIN" build --quiet --target "$target" \
			--tag "${BASELINE_REGISTRY}/${target}:${BASELINE}" \
			--file "$baseline_tree/build/Dockerfile" "$baseline_tree" >/dev/null
	done
}
load_image() {
	local ref=$1 archive="$work_dir/image-load.tar"
	"$DOCKER_BIN" save --platform "$LOAD_PLATFORM" -o "$archive" "$ref" || die "cannot export image $ref"
	"$KIND_BIN" load image-archive "$archive" --name "$CLUSTER_NAME" >/dev/null || die "cannot load image $ref into kind"
	rm -f "$archive"
}
rewrite_operator_image() {
	local source=$1 image=$2 target=$3
	sed -E "s|image: ghcr\.io/kubeneuron/kubeneuron/operator[:@][A-Za-z0-9._:-]+|image: $image|" "$source" >"$target"
	grep -Fq "image: $image" "$target" || die "operator image substitution failed for $image"
}

note "obtaining the $BASELINE baseline images"
pull_baseline || build_baseline_from_tag
if [[ $STORE == postgres ]]; then
	"$DOCKER_BIN" pull --quiet --platform "$LOAD_PLATFORM" "$POSTGRES_IMAGE" >/dev/null ||
		die "cannot pull $POSTGRES_IMAGE"
	"$DOCKER_BIN" tag "$POSTGRES_IMAGE" "$postgres_ref"
	postgres_tagged=1
fi
note "building HEAD images from build/Dockerfile"
for target in operator controller agent; do
	"$DOCKER_BIN" build --quiet --target "$target" --tag "kubeneuron-$target:$head_tag" \
		--file "$REPO_ROOT/build/Dockerfile" "$REPO_ROOT" >/dev/null
done
head_images_built=1
phase "artifacts, seed program and images"

# --- cluster -------------------------------------------------------------------

if grep -Fxq "$CLUSTER_NAME" <("$KIND_BIN" get clusters 2>/dev/null); then
	die "cluster $CLUSTER_NAME already exists; delete it or choose another CLUSTER_NAME"
fi
note "creating kind cluster $CLUSTER_NAME (control-plane + one worker; agents run on both)"
printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n  image: %s\n- role: worker\n  image: %s\n' \
	"$NODE_IMAGE" "$NODE_IMAGE" >"$work_dir/kind.yaml"
"$KIND_BIN" create cluster --name "$CLUSTER_NAME" --config "$work_dir/kind.yaml" \
	--wait "${TIMEOUT_SECONDS}s" --kubeconfig "$work_dir/kubeconfig" >/dev/null
created_cluster=1
export KUBECONFIG="$work_dir/kubeconfig"
# Same kindnetd page-cache guard as hack/kind-integration.sh.
"$KUBECTL_BIN" -n kube-system set resources daemonset/kindnet \
	--limits=memory=256Mi --requests=memory=50Mi >/dev/null
"$KUBECTL_BIN" -n kube-system rollout status daemonset/kindnet --timeout="${TIMEOUT_SECONDS}s" >/dev/null
worker_node="$CLUSTER_NAME-worker"
control_node="$CLUSTER_NAME-control-plane"
for component in operator controller agent; do
	load_image "${BASELINE_REGISTRY}/${component}:${BASELINE}"
	load_image "kubeneuron-$component:$head_tag"
done
[[ $STORE == postgres ]] && load_image "$postgres_ref"
phase "cluster and image load"

# --- helpers --------------------------------------------------------------------

# leader_pod prints the controller Pod to talk to: under SQLite the Ready Pod;
# under PostgreSQL the Ready Pod that holds the controller Lease (a BASELINE
# standby is not Ready, a HEAD standby is).
leader_pod() {
	local holder='' pod deadline=$((SECONDS + 60))
	while :; do
		if [[ $STORE == postgres ]]; then
			holder=$("$KUBECTL_BIN" -n "$NS" get lease "$NAME-controller" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)
		fi
		pod=$("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=controller" -o json |
			"$JQ_BIN" -r --arg holder "$holder" --arg store "$STORE" '[.items[]
				| select(.metadata.deletionTimestamp == null)
				| select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
				| select($store != "postgres" or .metadata.name == $holder)][0].metadata.name // ""')
		if [[ -n $pod ]] || ((SECONDS >= deadline)); then
			printf '%s\n' "$pod"
			return 0
		fi
		sleep 2
	done
}
public_port=
start_port_forward() {
	local pod log="$work_dir/port-forward.log" deadline
	stop_port_forward
	pod=$(leader_pod)
	[[ -n $pod ]] || die "no Ready controller Pod to port-forward to"
	: >"$log"
	"$KUBECTL_BIN" -n "$NS" port-forward "pod/$pod" ":${controllerPort}" >"$log" 2>&1 &
	port_forward_pid=$!
	deadline=$((SECONDS + 30))
	public_port=''
	while ((SECONDS < deadline)); do
		public_port=$(sed -n "s/^Forwarding from 127\\.0\\.0\\.1:\\([0-9][0-9]*\\) -> ${controllerPort}$/\\1/p" "$log")
		[[ -n $public_port ]] && return 0
		kill -0 "$port_forward_pid" >/dev/null 2>&1 || die "port-forward to $pod exited early"
		sleep 1
	done
	die "port-forward to $pod allocated no local port"
}
base_url() { printf 'http://127.0.0.1:%s' "$public_port"; }
api() {
	printf 'Authorization: Bearer %s\n' "$operator_token" |
		curl --silent --show-error --noproxy '*' --max-time 10 -H @- "$@"
}
api_code() {
	local out=$1
	shift
	api -o "$out" -w '%{http_code}' "$@"
}

# password_sign_in waits up to two minutes (the kubelet refreshes a mounted
# Secret within about a minute) for the probe user's sign-in to answer 200,
# then requires the session it set to name that user.
password_sign_in() {
	local label=$1 jar="$work_dir/cookies" code='' session deadline=$((SECONDS + 120))
	while ((SECONDS < deadline)); do
		rm -f "$jar"
		code=$(printf '{"username":"%s","password":"%s"}' "$PROBE_USER" "$probe_password" |
			curl --silent --noproxy '*' --max-time 10 -c "$jar" -o /dev/null -w '%{http_code}' \
			-H 'Content-Type: application/json' -H "Origin: $(base_url)" \
			--data-binary @- "$(base_url)/api/v1/login" || true)
		[[ $code == 200 ]] && break
		sleep 5
	done
	[[ $code == 200 ]] || die "$label: password sign-in answered ${code:-nothing}, want 200"
	session=$(curl --silent --noproxy '*' --max-time 10 -b "$jar" "$(base_url)/api/v1/session")
	"$JQ_BIN" -e --arg actor "user:$PROBE_USER" '.authenticated == true and .actor == $actor' <<<"$session" >/dev/null ||
		die "$label: the password session is $("$JQ_BIN" -c '{authenticated, method, actor}' <<<"$session"), want user:$PROBE_USER"
	code=$(curl --silent --noproxy '*' --max-time 10 -b "$jar" -o /dev/null -w '%{http_code}' "$(base_url)/api/v1/incidents")
	[[ $code == 200 ]] || die "$label: the incident list with the password session answered $code, want 200"
	rm -f "$jar"
}
token_sign_in() {
	local label=$1 code
	code=$(api_code /dev/null "$(base_url)/api/v1/incidents")
	[[ $code == 200 ]] || die "$label: the incident list with the operator API token answered $code, want 200"
}

# agent_pod NODE prints the agent Pod on NODE.
agent_pod() {
	"$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=agent" \
		--field-selector "spec.nodeName=$1" -o jsonpath='{.items[0].metadata.name}'
}
node_journal() { "$DOCKER_BIN" exec "$1" cat "$JOURNAL"; }
# put_journal NODE FILE replaces the agent journal on NODE.
put_journal() {
	"$DOCKER_BIN" exec -i "$1" sh -c "cat >'$JOURNAL' && chmod 600 '$JOURNAL'" <"$2" ||
		die "cannot write the journal on $1"
}
# journal_state FILE ID prints the last state the journal holds for ID, or
# "unreadable" when a line does not parse.
journal_state() {
	"$JQ_BIN" -R -r -s --arg id "$2" '
		[split("\n")[] | select(length > 0) | (try fromjson catch "bad")] as $records |
		if any($records[]; . == "bad") then "unreadable"
		else ([$records[] | .entry | select(.action.id == $id) | .state] | last // "absent") end' "$1"
}
# journal_count FILE ID STATE counts the records for ID in STATE.
journal_count() {
	"$JQ_BIN" -R -s --arg id "$2" --arg state "$3" '
		[split("\n")[] | select(length > 0) | (try fromjson catch null) | .entry? |
			select(.action.id == $id and .state == $state)] | length' "$1"
}

# --- 1. baseline install ------------------------------------------------------------

note "installing $BASELINE with its install.sh"
"$KUBECTL_BIN" create namespace "$NS" >/dev/null
printf '%s' "$operator_token" | "$KUBECTL_BIN" -n "$NS" create secret generic "$NAME-operator-api-token" \
	--from-file=token=/dev/stdin >/dev/null
"$KUBECTL_BIN" -n "$NS" create secret generic "$NAME-panel-users" \
	--from-literal="$PROBE_USER=$probe_hash" >/dev/null
rewrite_operator_image "$install_manifest" "${BASELINE_REGISTRY}/operator:${BASELINE}" "$work_dir/install-baseline.yaml"
if ! (cd "$work_dir" && bash "$baseline_installer" --manifest "$work_dir/install-baseline.yaml" \
	--controller-image "${BASELINE_REGISTRY}/controller:${BASELINE}" \
	--agent-image "${BASELINE_REGISTRY}/agent:${BASELINE}" \
	--observability disabled) >"$work_dir/install-baseline.log" 2>&1; then
	# A BASELINE PostgreSQL pair never reports Ready, but this install is on
	# SQLite, so its installer must succeed.
	sed -n '$p' "$work_dir/install-baseline.log" >&2
	die "$BASELINE install.sh failed"
fi
grep -qFf <(printf '%s\n' "$operator_token" "$probe_password") "$work_dir/install-baseline.log" &&
	die "$BASELINE install.sh printed a credential this run made"
note "$BASELINE install.sh: $(grep -c . "$work_dir/install-baseline.log") lines of output, exit 0"

# wait_baseline waits for the BASELINE controller (the leader alone under
# PostgreSQL) and for an agent on each node.
wait_baseline() {
	local deadline=$((SECONDS + TIMEOUT_SECONDS)) ready agents
	while ((SECONDS < deadline)); do
		ready=$("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=controller" -o json |
			"$JQ_BIN" '[.items[] | select(.metadata.deletionTimestamp == null) | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length')
		agents=$("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=agent" -o json |
			"$JQ_BIN" '[.items[] | select(.metadata.deletionTimestamp == null) | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length')
		((ready >= 1 && agents == 2)) && return 0
		sleep 3
	done
	"$KUBECTL_BIN" -n "$NS" get pods -o wide >&2 || true
	die "$1: the $BASELINE controller and two agents never became Ready"
}

if [[ $STORE == postgres ]]; then
	note "making the $BASELINE root again with a PostgreSQL workflow store"
	db_ns=kubeneuron-upgrade-db
	db_password=$(openssl rand -hex 16)
	[[ ${GITHUB_ACTIONS:-} == true ]] && echo "::add-mask::$db_password"
	"$KUBECTL_BIN" create namespace "$db_ns" >/dev/null
	printf '%s' "$db_password" | "$KUBECTL_BIN" -n "$db_ns" create secret generic postgres --from-file=password=/dev/stdin >/dev/null
	"$KUBECTL_BIN" apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres, namespace: $db_ns}
spec:
  replicas: 1
  selector: {matchLabels: {app: upgrade-postgres}}
  template:
    metadata: {labels: {app: upgrade-postgres}}
    spec:
      containers:
        - name: postgres
          image: $postgres_ref
          imagePullPolicy: Never
          env:
            - {name: POSTGRES_USER, value: kubeneuron}
            - {name: POSTGRES_DB, value: kubeneuron}
            - name: POSTGRES_PASSWORD
              valueFrom: {secretKeyRef: {name: postgres, key: password}}
          readinessProbe:
            exec: {command: [pg_isready, -U, kubeneuron, -d, kubeneuron]}
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata: {name: postgres, namespace: $db_ns}
spec:
  selector: {app: upgrade-postgres}
  ports: [{port: 5432}]
EOF
	"$KUBECTL_BIN" -n "$db_ns" rollout status deployment/postgres --timeout="${TIMEOUT_SECONDS}s" >/dev/null
	printf 'postgres://kubeneuron:%s@postgres.%s.svc:5432/kubeneuron?sslmode=disable' "$db_password" "$db_ns" |
		"$KUBECTL_BIN" -n "$NS" create secret generic "$NAME-postgres-dsn" --from-file=dsn=/dev/stdin >/dev/null
	"$KUBECTL_BIN" get kubeneuron "$NAME" -o json | "$JQ_BIN" --arg dsn "$NAME-postgres-dsn" '
		{apiVersion, kind, metadata: {name: .metadata.name}, spec: (.spec | .workflowStore = {type: "Postgres", secretRef: {name: $dsn}})}' \
		>"$work_dir/root-postgres.json"
	"$KUBECTL_BIN" delete kubeneuron "$NAME" --wait=true --timeout="${TIMEOUT_SECONDS}s" >/dev/null
	deadline=$((SECONDS + TIMEOUT_SECONDS))
	while [[ -n $("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o name) ]]; do
		((SECONDS < deadline)) || die "the SQLite installation's Pods never went away"
		sleep 2
	done
	"$KUBECTL_BIN" apply -f "$work_dir/root-postgres.json" >/dev/null
fi
wait_baseline "baseline install"
phase "baseline install"

# --- 2. seed on the baseline -----------------------------------------------------------

start_port_forward
code=$(api_code /dev/null -H 'Content-Type: application/json' \
	--data-binary "{\"node\":\"$worker_node\",\"class\":\"upgrade-test\",\"actor\":\"upgrade-harness\"}" \
	"$(base_url)/api/v1/incidents")
[[ $code == 202 ]] || die "manual incident on $BASELINE answered $code, want 202"
incident_id=''
deadline=$((SECONDS + 60))
while ((SECONDS < deadline)); do
	incident_id=$(api "$(base_url)/api/v1/incidents" | "$JQ_BIN" -r '[.[] | select(.class == "upgrade-test")][0].id // empty')
	[[ -n $incident_id ]] && break
	sleep 1
done
[[ -n $incident_id ]] || die "the seeded incident never appeared"
# The incident settles (policy binding, first observation) within seconds;
# compare against a reading that has stopped changing.
before=''
deadline=$((SECONDS + 60))
while ((SECONDS < deadline)); do
	sleep 5
	now=$(api "$(base_url)/api/v1/incidents/$incident_id" | "$JQ_BIN" -c '{state: .incident.state, audit: [.audit[].action]}')
	[[ -n $before && $now == "$before" ]] && break
	before=$now
done
[[ $("$JQ_BIN" '.audit | length' <<<"$before") -ge 1 ]] || die "the seeded incident has no audit"
token_sign_in "$BASELINE"
password_sign_in "$BASELINE"
pause_before=$(api "$(base_url)/api/v1/pause" | "$JQ_BIN" -c '.paused')
note "seeded incident $incident_id ($before); token and password sign-in answer 200 on $BASELINE"
stop_port_forward

# The worker's journal is written under the running BASELINE agent, which has
# nothing in its journal and does not read it again: the HEAD agent is the
# first to start on it, as after a node that went down mid-step.
put_journal "$worker_node" "$work_dir/journal-interrupted.jsonl"
# The control-plane BASELINE agent is restarted on the damaged journal and
# must refuse it, or the seed is not the damage it stands for.
put_journal "$control_node" "$work_dir/journal-damaged.jsonl"
"$KUBECTL_BIN" -n "$NS" delete pod "$(agent_pod "$control_node")" --wait=true >/dev/null
refused=''
deadline=$((SECONDS + TIMEOUT_SECONDS))
while ((SECONDS < deadline)); do
	pod=$(agent_pod "$control_node")
	# Read the logs whole before grep: grep -q on a pipe can end the pipe
	# early, and pipefail then reports the writer's SIGPIPE as no match.
	logs=$( [[ -z $pod ]] || { "$KUBECTL_BIN" -n "$NS" logs "$pod" --previous 2>/dev/null; "$KUBECTL_BIN" -n "$NS" logs "$pod" 2>/dev/null; } || true)
	if grep -q 'opening action journal: decode action journal record 3' <<<"$logs"; then
		refused=1
		break
	fi
	sleep 3
done
[[ -n $refused ]] || die "the $BASELINE agent did not refuse the damaged journal"
for node in "$worker_node" "$control_node"; do
	node_journal "$node" >"$work_dir/journal-before-$node.jsonl"
done
[[ $(journal_state "$work_dir/journal-before-$worker_node.jsonl" "$INTERRUPTED_ACTION") == running ]] ||
	die "the worker journal does not hold the running step before the upgrade"
note "seeded the journals: $INTERRUPTED_ACTION running on $worker_node; $BASELINE agent on $control_node refuses its damaged journal (line 3)"
phase "seed"

# --- 3. upgrade with HEAD's install.sh -------------------------------------------------------

# The Secrets the installer keeps: an install.sh of v1.0.0-rc.2 or earlier
# wrote the ones it made with kubectl apply, which kept a copy of their data in
# the last-applied annotation. Only whether the annotation is there is read.
kept_secrets=("$NAME-operator-api-token" "$NAME-webhook-token" "$NAME-panel-users" "$NAME-panel-admin")
last_applied() {
	local secret applied
	for secret in "${kept_secrets[@]}"; do
		applied=$("$KUBECTL_BIN" -n "$NS" get secret "$secret" --ignore-not-found \
			-o 'go-template={{with .metadata.annotations}}{{if index . "kubectl.kubernetes.io/last-applied-configuration"}}yes{{end}}{{end}}') ||
			die "could not read the annotations of Secret $secret"
		[[ $applied != yes ]] || echo "$secret"
	done
}
applied_before=$(last_applied) || exit 1
note "Secrets with a last-applied copy of their data before the upgrade: ${applied_before:-none}"
# The $BASELINE install.sh wrote the webhook token with kubectl apply; without
# its annotation here the check after the upgrade would prove nothing.
grep -Fxq "$NAME-webhook-token" <<<"$applied_before" ||
	die "the $BASELINE installation left no last-applied annotation on Secret $NAME-webhook-token"
"$KUBECTL_BIN" kustomize "$REPO_ROOT/config/default" >"$work_dir/install-head-source.yaml"
rewrite_operator_image "$work_dir/install-head-source.yaml" "kubeneuron-operator:$head_tag" "$work_dir/install-head.yaml"
note "upgrading with HEAD deploy/install.sh"
upgrade_started=$SECONDS
if ! bash "$REPO_ROOT/deploy/install.sh" --manifest "$work_dir/install-head.yaml" \
	--controller-image "kubeneuron-controller:$head_tag" \
	--agent-image "kubeneuron-agent:$head_tag" >"$work_dir/install-head.log" 2>&1; then
	sed -n '/ERROR/,$p' "$work_dir/install-head.log" >&2
	die "HEAD install.sh failed on the $BASELINE installation"
fi
grep -qFf <(printf '%s\n' "$operator_token" "$probe_password") "$work_dir/install-head.log" &&
	die "HEAD install.sh printed a credential this run made"
grep -q 'is Ready' "$work_dir/install-head.log" || die "HEAD install.sh did not report the installation Ready"
applied_after=$(last_applied) || exit 1
[[ -z $applied_after ]] || die "HEAD install.sh left a last-applied copy of the data of Secret ${applied_after%%$'\n'*}"
while read -r secret; do
	[[ -n $secret ]] || continue
	grep -Fxq "  removed the annotation kubectl.kubernetes.io/last-applied-configuration from Secret $NS/$secret; its keys are unchanged" "$work_dir/install-head.log" ||
		die "HEAD install.sh did not say that it removed the last-applied annotation of Secret $secret"
done <<<"$applied_before"
note "HEAD install.sh upgraded the $BASELINE installation in one call in $((SECONDS - upgrade_started))s"
phase "upgrade"

# --- 4. after the upgrade -----------------------------------------------------------------

deadline=$((SECONDS + TIMEOUT_SECONDS))
ok=false
while ((SECONDS < deadline)); do
	root_json=$("$KUBECTL_BIN" get kubeneuron "$NAME" -o json)
	pods_json=$("$KUBECTL_BIN" -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o json)
	ok=$("$JQ_BIN" -n --argjson root "$root_json" --argjson pods "$pods_json" \
		--arg controller "kubeneuron-controller:$head_tag" --arg agent "kubeneuron-agent:$head_tag" '
		def ready: any(.status.conditions[]?; .type == "Ready" and .status == "True");
		($root | any(.status.conditions[]?; .type == "Ready" and .status == "True" and .observedGeneration == $root.metadata.generation)) and
		([$pods.items[] | select(.metadata.deletionTimestamp == null)] as $live |
			([$live[] | select(.metadata.labels["app.kubernetes.io/component"] == "controller")] as $c |
				($c | length) >= 1 and all($c[]; .spec.containers[0].image == $controller and ready)) and
			([$live[] | select(.metadata.labels["app.kubernetes.io/component"] == "agent")] as $a |
				($a | length) == 2 and all($a[]; .spec.containers[0].image == $agent and ready)) and
			all($live[]; all(.status.containerStatuses[]?; .restartCount == 0)))')
	[[ $ok == true ]] && break
	sleep 3
done
if [[ $ok != true ]]; then
	"$KUBECTL_BIN" -n "$NS" get pods -o wide >&2 || true
	die "after the upgrade the root is not Ready, or a controller or agent Pod is not Ready on HEAD or has restarted"
fi
store_type=$("$KUBECTL_BIN" get kubeneuron "$NAME" -o jsonpath='{.spec.workflowStore.type}')
[[ ${store_type,,} == "$STORE" ]] || die "the upgrade changed the workflow store type to $store_type"
if "$KUBECTL_BIN" get clusterrole "$NAME-controller" >/dev/null 2>&1; then
	die "the cluster role $NAME-controller that $BASELINE's operator made is still there after install.sh"
fi
note "Ready on HEAD: every controller and agent Pod Ready with no restart; store $STORE kept"

start_port_forward
after=$(api "$(base_url)/api/v1/incidents/$incident_id" | "$JQ_BIN" -c '{state: .incident.state, audit: [.audit[].action]}')
[[ $after == "$before" ]] || die "incident $incident_id changed across the upgrade: before $before, after $after"
token_sign_in HEAD
password_sign_in HEAD
pause_after=$(api "$(base_url)/api/v1/pause" | "$JQ_BIN" -c '.paused')
[[ $pause_before == false && $pause_after == false ]] || die "automation pause before/after the upgrade: $pause_before/$pause_after, want false/false"
stop_port_forward
note "incident $incident_id and its audit kept; token and password sign-in answer 200 on HEAD; not paused"

# Each interrupted step ends as outcome unknown, recorded by the HEAD agent,
# and is never run again: no outcome-known record and no second running record.
check_journal() {
	local node=$1 id=$2 file="$work_dir/journal-after-$1.jsonl" state='' deadline=$((SECONDS + 120))
	while ((SECONDS < deadline)); do
		node_journal "$node" >"$file"
		state=$(journal_state "$file" "$id")
		[[ $state == outcome-unknown || $state == reported ]] && break
		sleep 3
	done
	[[ $state == outcome-unknown || $state == reported ]] ||
		die "$node: the HEAD agent left $id in state '$state', want outcome-unknown"
	[[ $(journal_count "$file" "$id" outcome-unknown) -ge 1 ]] || die "$node: $id has no outcome-unknown record"
	[[ $(journal_count "$file" "$id" outcome-known) -eq 0 ]] || die "$node: $id was run again (an outcome-known record)"
	[[ $(journal_count "$file" "$id" running) -eq 1 ]] || die "$node: $id has $(journal_count "$file" "$id" running) running records, want the seeded one"
}
check_journal "$worker_node" "$INTERRUPTED_ACTION"
[[ $(journal_state "$work_dir/journal-after-$worker_node.jsonl" act-upgrade-done) == reported ]] ||
	die "$worker_node: the finished step is no longer reported"
check_journal "$control_node" "$DAMAGED_ACTION"
logs=$("$KUBECTL_BIN" -n "$NS" logs "$(agent_pod "$control_node")")
grep -q 'recovered action journal lines' <<<"$logs" ||
	die "$control_node: the HEAD agent did not log the recovered journal line"
note "agent journals: $INTERRUPTED_ACTION on $worker_node and $DAMAGED_ACTION on $control_node recorded as outcome unknown and not run again; the damaged line was recovered"

phase "checks"
note "PASS: $BASELINE (its install.sh, $STORE) -> HEAD (deploy/install.sh, one call, no manual step) in $((SECONDS - started))s: incident and audit, password and token sign-in, agent journals with an interrupted step and a damaged line kept or recovered (CPU-only kind; journals written by $BASELINE's journal code, not by a live step)"
