#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell, variables.
# Steps 2 and 3 of the "Upgrade order" section of the external dependency
# profile's README (deploy/kubernetes/dependencies), run as written on a kind
# cluster without an NVIDIA GPU: one control plane and one worker, no
# KubeNeuron. The cluster first gets the profile of BASE_REF (default
# v1.0.0-rc.2) by that README's own install commands, with the Alertmanager
# token Secret created first by this README's command for a cluster without
# KubeNeuron, as the README of v1.0.0-rc.2 has none. Then the upgrade
# program from this README runs twice. hack/depreadme turns the sections
# into programs and fails on a block it cannot place: -mode install-rc.2 for
# the install section of BASE_REF, -mode upgrade for the install section's
# download and VictoriaMetrics Operator blocks (step 2) and the upgrade
# section's step 3 blocks. Checks:
#
#   1. the install commands of BASE_REF run to their end, and the Pods of
#      the monitoring namespace then run the images of BASE_REF's lock. The
#      commands run with set -uo pipefail but without set -e: in v1.0.0-rc.2
#      some waits of the observability block can start before the operator
#      has made the object they wait for, and fail. Each failed command is
#      listed with its exit code and line, and the run goes on, as a reader
#      who waits and goes on would;
#   2. the upgrade program passes, with set -euo pipefail, and says that
#      vmalert serves the applied rules;
#   3. VMSingle, VMAgent, VMAlertmanager, VMAlert and the three VMRules report
#      operational, vmalert loads every group and rule of rules.yaml, none
#      with an error, and every container of the monitoring namespace runs an
#      image of this lock, or the config-reloader the VictoriaMetrics operator
#      adds from its own release, and is ready;
#   4. no Pod of the monitoring namespace from before the upgrade is left,
#      and the Alertmanager token Secret is the one made before it (same uid,
#      resourceVersion and token);
#   5. the upgrade program passes a second time with nothing changed, and
#      leaves the same Pods and the same Secret.
#
# Not run: step 1 (the backup), step 4 (the GPU Operator upgrade, which
# hack/depreadme knows but does not run) and step 5, and an upgrade with the
# Alertmanager token Secret missing. Not checked, as kind has no GPU: any GPU
# operand, DCGM series or GPU alert.
#
# kind nodes share the PCI bus of the machine that runs them. On a machine
# with an NVIDIA GPU the operator would deploy the driver container onto it,
# so the script stops before it installs.
#
# Needs docker, kind, kubectl v1.31 or newer, helm, jq, curl, sha256sum,
# openssl, git, tar, go and python3 with PyYAML, BASE_REF in the local
# repository (the optional job fetches its tag before it runs this), and
# network access to the chart, manifest and image registries both locks name.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=hack/quiet-step.sh
source "$REPO_ROOT/hack/quiet-step.sh"
PROFILE_DIR=deploy/kubernetes/dependencies
KIND_BIN=${KIND_BIN:-kind}
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
DOCKER_BIN=${DOCKER_BIN:-docker}
HELM_BIN=${HELM_BIN:-helm}
JQ_BIN=${JQ_BIN:-jq}
PYTHON_BIN=${PYTHON_BIN:-python3}
GO_BIN=${GO_BIN:-go}
BASE_REF=${BASE_REF:-v1.0.0-rc.2}
CLUSTER_NAME=${CLUSTER_NAME:-kn-dependencies-upgrade-$$}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-600}
# The same immutable node image hack/kind-integration.sh pins.
readonly NODE_IMAGE='kindest/node:v1.33.12@sha256:3f5c8443c620245e4d355cfe09e96a91ead32ceaa569d3f1ca9edf0cb2fe2ff4'
readonly GPU_NS=gpu-operator VM_NS=vm MON_NS=kubeneuron-monitoring
readonly TOKEN_SECRET=kubeneuron-alertmanager-webhook-token

note() { printf 'kind-dependencies-upgrade: %s\n' "$*"; }
die() { printf 'kind-dependencies-upgrade FAIL: %s\n' "$*" >&2; exit 1; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/kubeneuron-dependencies-upgrade.XXXXXX")
created=0
# collect_diagnostics: on a failed run with KIND_ARTIFACTS_DIR set, save the
# objects, logs and events there, as the cluster is deleted on exit.
collect_diagnostics() {
	local dir=${KIND_ARTIFACTS_DIR:-} ns pod log
	[[ -n $dir ]] || return 0
	mkdir -p "$dir" || return 0
	"$KUBECTL_BIN" -n "$MON_NS" get vmsingle,vmagent,vmalertmanager,vmalert,vmrule -o yaml \
		>"$dir/dependencies-upgrade-vm-objects.yaml" 2>&1 || true
	for log in base upgrade-1 upgrade-2; do
		cp "$work/$log.log" "$dir/dependencies-upgrade-$log.log" 2>/dev/null || true
	done
	"$KUBECTL_BIN" get events --all-namespaces --sort-by=.lastTimestamp >"$dir/dependencies-upgrade-events.txt" 2>&1 || true
	for ns in "$GPU_NS" "$VM_NS" "$MON_NS"; do
		"$KUBECTL_BIN" -n "$ns" get all,pvc -o wide >"$dir/dependencies-upgrade-$ns.txt" 2>&1 || true
		for pod in $("$KUBECTL_BIN" -n "$ns" get pods -o name 2>/dev/null); do
			"$KUBECTL_BIN" -n "$ns" logs "$pod" --all-containers --tail=-1 >"$dir/dependencies-upgrade-${pod#pod/}.log" 2>&1 || true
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

for command in "$KIND_BIN" "$KUBECTL_BIN" "$DOCKER_BIN" "$HELM_BIN" "$JQ_BIN" "$PYTHON_BIN" "$GO_BIN" curl sha256sum openssl git tar; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done
[[ $CLUSTER_NAME =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || die "unsafe CLUSTER_NAME: $CLUSTER_NAME"
[[ $TIMEOUT_SECONDS =~ ^[1-9][0-9]*$ ]] || die "TIMEOUT_SECONDS must be a positive integer"

# The profile of BASE_REF, in a tree of its own: its install commands read
# their files relative to the repository root.
base_commit=$(git -C "$REPO_ROOT" rev-parse --verify --quiet "$BASE_REF^{commit}") ||
	die "BASE_REF $BASE_REF is not a commit of this repository"
mkdir "$work/base"
git -C "$REPO_ROOT" archive "$base_commit" "$PROFILE_DIR" | tar -x -C "$work/base"

# The lock, the values and the rules as JSON, so jq reads them.
to_json() {
	"$PYTHON_BIN" -I -c 'import json, sys, yaml
json.dump([d for d in yaml.safe_load_all(open(sys.argv[1], encoding="utf-8")) if d], sys.stdout)' "$1"
}
to_json "$REPO_ROOT/$PROFILE_DIR/versions.lock.yaml" | "$JQ_BIN" '.[0]' >"$work/lock.json"
to_json "$work/base/$PROFILE_DIR/versions.lock.yaml" | "$JQ_BIN" '.[0]' >"$work/base-lock.json"
to_json "$REPO_ROOT/$PROFILE_DIR/observability/rules.yaml" >"$work/rules.json"

# The README's commands, before any cluster exists: a section the generator
# cannot place fails here.
depreadme() { (cd "$REPO_ROOT" && "$GO_BIN" run ./hack/depreadme "$@"); }
depreadme -mode install-rc.2 -readme "$work/base/$PROFILE_DIR/README.md" >"$work/base.sh" ||
	die "hack/depreadme cannot turn the install section of $BASE_REF into a program"
depreadme -mode install -block token-new >"$work/token-new.sh" ||
	die "hack/depreadme has no token-new block in the README's install section"
depreadme -mode upgrade >"$work/upgrade.sh" ||
	die "hack/depreadme cannot turn the README's upgrade section into a program"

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
[[ -z $host_gpu ]] || die "this machine has an NVIDIA GPU on its PCI bus ($(tr '\n' ' ' <<<"$host_gpu")), which the kind nodes share: GPU Operator would deploy its driver container onto it. Run this check on a machine without one"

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

# kubectl, helm and jq resolved to the binaries this script uses. TMPDIR
# puts the README's ARTIFACT_DIR and its downloads under $work.
mkdir "$work/bin"
for tool in kubectl:"$KUBECTL_BIN" helm:"$HELM_BIN" jq:"$JQ_BIN"; do
	target=$(command -v "${tool#*:}")
	[[ $target == /* ]] || target=$PWD/$target
	ln -s "$target" "$work/bin/${tool%%:*}"
done
# readme_run <log> <dir> <program>: runs a README program from dir.
readme_run() {
	(cd "$2" && PATH="$work/bin:$PATH" TMPDIR="$work" bash -euo pipefail "$3") >"$work/$1.log" 2>&1 || {
		tail -40 "$work/$1.log" >&2
		die "a README command failed in $1 (the last \"README block\" line above names its block)"
	}
	note "$1 passed: $(grep '^README block ' "$work/$1.log" | cut -d' ' -f3 | paste -sd, -)"
}
# base_run <program>: the install commands of BASE_REF from the base tree,
# without set -e; an ERR trap lists every command that failed.
base_run() {
	(cd "$work/base" && PATH="$work/bin:$PATH" TMPDIR="$work" bash -uo pipefail -c \
		'trap '\''printf "README command failed: rc=%d line %d\n" "$?" "$LINENO" >&2'\'' ERR; . "$1"; exit 0' base-run "$1") \
		>"$work/base.log" 2>&1 || {
		tail -40 "$work/base.log" >&2
		die "the install commands of $BASE_REF did not run to their end"
	}
	note "base ran: $(grep '^README block ' "$work/base.log" | cut -d' ' -f3 | paste -sd, -)"
	if grep -q '^README command failed: ' "$work/base.log"; then
		note "base: $(grep -c '^README command failed: ' "$work/base.log") commands failed and the run went on: $(grep '^README command failed: ' "$work/base.log" | cut -d' ' -f4- | paste -sd';' -)"
	else
		note "base: no command failed"
	fi
}

# images_of <lock.json> [tag]: the images a lock allows in the monitoring
# namespace, with the operator's config-reloader. An image the lock records
# with a digest is allowed by tag and that digest; with "tag", by its tag
# alone too, as the manifests of a lock from before the digest pins name it.
# Docker Hub references with and without docker.io/ name the same image.
images_of() {
	"$JQ_BIN" -c --arg form "${2:-}" '[.images[] | "\(.repository):\(.tag // empty)" as $t
		| if .digest then "\($t)@\(.digest)", (select($form == "tag") | $t) else $t end | sub("^docker\\.io/"; "")]
		+ ["\(.images.victoriaMetricsOperator.repository | sub("^docker\\.io/"; "")):config-reloader-\(.images.victoriaMetricsOperator.tag)"]' "$1"
}
# mon_pods_run <allowed>: every container of the monitoring namespace runs an
# allowed image and is ready, and each of the four components has a Pod.
mon_pods_run() {
	"$KUBECTL_BIN" -n "$MON_NS" get pods -o json | "$JQ_BIN" -e --argjson allowed "$1" '
		[.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
		($pods | length) >= 4 and
		([$pods[] | .metadata.name | select(test("^(vmsingle|vmagent|vmalert|vmalertmanager)-kubeneuron"))] | length) == ($pods | length) and
		all($pods[]; ((.spec.initContainers // []) + .spec.containers | all(.image | sub("^docker\\.io/"; "") as $i | $allowed | index($i)))
			and all(.status.containerStatuses[]?; .ready) and ((.status.containerStatuses // []) | length) > 0)'
}
pod_uids() { "$KUBECTL_BIN" -n "$MON_NS" get pods -o json | "$JQ_BIN" -c '[.items[].metadata.uid] | sort'; }
# The token Secret's identity and a digest of its token; the token itself is
# never printed.
secret_state() {
	"$KUBECTL_BIN" -n "$MON_NS" get secret "$TOKEN_SECRET" -o json |
		"$JQ_BIN" -r '"\(.metadata.uid) \(.metadata.resourceVersion) \(.data.token // "")"' | sha256sum | cut -d' ' -f1
}
all_operational() {
	"$KUBECTL_BIN" -n "$MON_NS" get vmsingle,vmagent,vmalertmanager,vmalert,vmrule -o json |
		"$JQ_BIN" -e '.items | length == 7 and all(.status.updateStatus == "operational")'
}
want_rules=$("$JQ_BIN" -c '[.[].spec.groups[] | {name, rules: (.rules | length)}] | sort_by(.name)' "$work/rules.json")
rules_loaded() {
	proxy vmalert-kubeneuron:8080 /api/v1/rules |
		"$JQ_BIN" -e --argjson want "$want_rules" \
			'([.data.groups[] | {name, rules: (.rules | length)}] | sort_by(.name)) == $want
			 and ([.data.groups[].rules[] | select((.lastError // "") != "")] | length == 0)'
}

# --- 1. The profile of BASE_REF --------------------------------------------------
"$KUBECTL_BIN" apply -f "$work/base/$PROFILE_DIR/observability/namespace.yaml" >/dev/null
(cd "$REPO_ROOT" && PATH="$work/bin:$PATH" bash -euo pipefail "$work/token-new.sh") >/dev/null 2>"$work/token.err" || {
	cat "$work/token.err" >&2
	die "the README's command for a new Alertmanager token failed"
}
note "created $MON_NS/$TOKEN_SECRET with the README's command for a cluster without KubeNeuron"
base_run "$work/base.sh"
wait_for "the Pods of $MON_NS to run the images of $BASE_REF" mon_pods_run "$(images_of "$work/base-lock.json" tag)"
note "the Pods of $MON_NS run the images of the lock of $BASE_REF"
before_pods=$(pod_uids)
token_before=$(secret_state)

# --- 2. The upgrade program --------------------------------------------------------
readme_run upgrade-1 "$REPO_ROOT" "$work/upgrade.sh"
grep -qx 'vmalert serves the applied rules' "$work/upgrade-1.log" ||
	die "the upgrade program passed without saying that vmalert serves the applied rules"

# --- 3. The upgraded profile -------------------------------------------------------
wait_for "the observability resources to be operational" all_operational
wait_for "vmalert to load every rule of rules.yaml without an error" rules_loaded
allowed=$(images_of "$work/lock.json")
mon_pods_run "$allowed" >/dev/null ||
	die "a container of $MON_NS is not ready or runs an image that is not in the lock, right after the upgrade program"
note "the observability resources are operational, vmalert loaded $("$JQ_BIN" length <<<"$want_rules") groups, and every container of $MON_NS is ready on a lock image"

# --- 4. Nothing left from before ---------------------------------------------------
after_pods=$(pod_uids)
left=$("$JQ_BIN" -n -c --argjson a "$before_pods" --argjson b "$after_pods" '$a - ($a - $b)')
[[ $left == '[]' ]] || die "Pods of $MON_NS from before the upgrade are left: $left"
[[ $(secret_state) == "$token_before" ]] || die "the upgrade changed $MON_NS/$TOKEN_SECRET"
note "no Pod of $MON_NS from before the upgrade is left; $TOKEN_SECRET is unchanged"

# --- 5. Once more, nothing changed -------------------------------------------------
readme_run upgrade-2 "$REPO_ROOT" "$work/upgrade.sh"
grep -qx 'vmalert serves the applied rules' "$work/upgrade-2.log" ||
	die "the second upgrade run passed without saying that vmalert serves the applied rules"
mon_pods_run "$allowed" >/dev/null || die "a container of $MON_NS is not ready after the second upgrade run"
[[ $(pod_uids) == "$after_pods" ]] || die "the second upgrade run, with nothing changed, replaced Pods of $MON_NS"
[[ $(secret_state) == "$token_before" ]] || die "the second upgrade run changed $MON_NS/$TOKEN_SECRET"
note "the second run passed with the same Pods and the same $TOKEN_SECRET"
note "not run: upgrade steps 1, 4 and 5, and an upgrade with $TOKEN_SECRET missing"
note "PASS"
