#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# Performs one explicit phase of a routine KubeNeuron TLS rotation.
# Candidate Secrets are external, immutable, and versioned; this script never
# creates, mutates, prints, or deletes Secret data.
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq variables.
set -euo pipefail

KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
JQ_BIN=${JQ_BIN:-jq}
TIMEOUT_SECONDS=${TIMEOUT_SECONDS:-240}
KUBECONFIG_PATH=${KUBECONFIG_PATH:-${KUBECONFIG:-}}
# A phase patch is a resourceVersion compare-and-swap. The operator writes root
# status on every reconcile and each status write advances resourceVersion, so
# a patch built from a root read before the slow Secret validation can lose
# that race ("the object has been modified"). apply_phase then re-reads the
# root and retries at most this many times, and only while the TLS references
# and transaction annotations are exactly what this run validated.
PATCH_CONFLICT_RETRIES=${PATCH_CONFLICT_RETRIES:-5}

direction=
phase=
root_name=
rotation_id=
from_leaf_secret=
from_ca_secret=
from_ca_key=ca.crt
new_leaf_secret=
overlap_ca_secret=
overlap_ca_key=ca.crt
final_ca_secret=
final_ca_key=ca.crt
approve_retire=0
target_root_generation=

readonly annotation_id='kubeneuron.io/tls-rotation-id'
readonly annotation_direction='kubeneuron.io/tls-rotation-direction'
readonly annotation_phase='kubeneuron.io/tls-rotation-phase'
readonly annotation_from_leaf='kubeneuron.io/tls-rotation-from-leaf'
readonly annotation_from_leaf_uid='kubeneuron.io/tls-rotation-from-leaf-uid'
readonly annotation_from_ca='kubeneuron.io/tls-rotation-from-ca'
readonly annotation_from_ca_key='kubeneuron.io/tls-rotation-from-ca-key'
readonly annotation_from_ca_uid='kubeneuron.io/tls-rotation-from-ca-uid'
readonly annotation_new_leaf='kubeneuron.io/tls-rotation-new-leaf'
readonly annotation_new_leaf_uid='kubeneuron.io/tls-rotation-new-leaf-uid'
readonly annotation_overlap_ca='kubeneuron.io/tls-rotation-overlap-ca'
readonly annotation_overlap_ca_key='kubeneuron.io/tls-rotation-overlap-ca-key'
readonly annotation_overlap_ca_uid='kubeneuron.io/tls-rotation-overlap-ca-uid'
readonly annotation_final_ca='kubeneuron.io/tls-rotation-final-ca'
readonly annotation_final_ca_key='kubeneuron.io/tls-rotation-final-ca-key'
readonly annotation_final_ca_uid='kubeneuron.io/tls-rotation-final-ca-uid'

usage() {
	cat <<'EOF'
Usage:
  tls-rotate.sh <server|client> --phase <phase> --root NAME --rotation-id ID \
    --from-leaf-secret NAME --from-ca-secret NAME \
    --new-leaf-secret NAME --overlap-ca-secret NAME --final-ca-secret NAME \
    [--from-ca-key KEY] [--overlap-ca-key KEY] [--final-ca-key KEY] \
    [--approve-retire-old-trust] [--kubeconfig PATH] [--timeout-seconds N]

Routine phases (one invocation per phase):
  expand-trust      Roll the consumer onto an old+new CA bundle.
  activate-leaf     Roll the producer onto the new key pair.
  retire-old-trust  Roll the consumer onto the new-only CA bundle. Requires
                    --approve-retire-old-trust.
  rollback-retirement
                    After a failed trust contraction, restore overlap trust
                    while the new leaf remains active.
  rollback-leaf     Before trust retirement, restore the old key pair.
  rollback-trust    After the old leaf is active, restore the old CA bundle.

Server rotation maps CA changes to agents and leaf changes to the controller.
Client rotation maps CA changes to the controller and leaf changes to agents.
All three candidate Secrets must have unique names, immutable: true, and no
ownerReferences. The script never deletes old or candidate Secrets.

Each phase patch is checked against the root resourceVersion it validated.
When a concurrent status write wins that race the helper re-reads the root
and retries up to PATCH_CONFLICT_RETRIES times (default 5), but only while
spec.tls and every kubeneuron.io/tls-* annotation are unchanged; any other
concurrent change is refused with a diagnostic and the phase must be re-run.
EOF
}

die() {
	printf 'tls-rotate: %s\n' "$*" >&2
	exit 1
}

note() {
	printf 'tls-rotate: %s\n' "$*"
}

require_value() {
	local option=$1
	local value=${2:-}
	[[ -n $value ]] || die "$option requires a value"
}

while (($#)); do
	case $1 in
	server | client)
		[[ -z $direction ]] || die "direction was provided more than once"
		direction=$1
		shift
		;;
	--phase)
		require_value "$1" "${2:-}"
		phase=$2
		shift 2
		;;
	--root)
		require_value "$1" "${2:-}"
		root_name=$2
		shift 2
		;;
	--rotation-id)
		require_value "$1" "${2:-}"
		rotation_id=$2
		shift 2
		;;
	--from-leaf-secret)
		require_value "$1" "${2:-}"
		from_leaf_secret=$2
		shift 2
		;;
	--from-ca-secret)
		require_value "$1" "${2:-}"
		from_ca_secret=$2
		shift 2
		;;
	--from-ca-key)
		require_value "$1" "${2:-}"
		from_ca_key=$2
		shift 2
		;;
	--new-leaf-secret)
		require_value "$1" "${2:-}"
		new_leaf_secret=$2
		shift 2
		;;
	--overlap-ca-secret)
		require_value "$1" "${2:-}"
		overlap_ca_secret=$2
		shift 2
		;;
	--overlap-ca-key)
		require_value "$1" "${2:-}"
		overlap_ca_key=$2
		shift 2
		;;
	--final-ca-secret)
		require_value "$1" "${2:-}"
		final_ca_secret=$2
		shift 2
		;;
	--final-ca-key)
		require_value "$1" "${2:-}"
		final_ca_key=$2
		shift 2
		;;
	--approve-retire-old-trust)
		approve_retire=1
		shift
		;;
	--kubeconfig)
		require_value "$1" "${2:-}"
		KUBECONFIG_PATH=$2
		shift 2
		;;
	--timeout-seconds)
		require_value "$1" "${2:-}"
		TIMEOUT_SECONDS=$2
		shift 2
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		die "unknown argument: $1"
		;;
	esac
done

[[ $direction == server || $direction == client ]] || {
	usage >&2
	die "direction must be server or client"
}
case $phase in
expand-trust | activate-leaf | retire-old-trust | rollback-retirement | rollback-leaf | rollback-trust) ;;
*) die "unsupported phase: ${phase:-empty}" ;;
esac
for required in root_name rotation_id from_leaf_secret from_ca_secret new_leaf_secret overlap_ca_secret final_ca_secret; do
	option=${required//_/-}
	[[ $option != root-name ]] || option=root
	[[ -n ${!required} ]] || die "missing required option --$option"
done
[[ $TIMEOUT_SECONDS =~ ^[1-9][0-9]*$ ]] || die "timeout-seconds must be a positive integer"
[[ $PATCH_CONFLICT_RETRIES =~ ^[0-9]+$ ]] || die "PATCH_CONFLICT_RETRIES must be a non-negative integer"
[[ $rotation_id =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$ ]] || die "rotation-id is not a safe identifier"
for value in "$root_name" "$from_leaf_secret" "$from_ca_secret" "$new_leaf_secret" "$overlap_ca_secret" "$final_ca_secret"; do
	[[ $value =~ ^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$ ]] || die "unsafe Kubernetes name: $value"
done
for value in "$from_ca_key" "$overlap_ca_key" "$final_ca_key"; do
	[[ $value =~ ^[-._a-zA-Z0-9]+$ ]] || die "unsafe Secret key: $value"
done
declare -A secret_name_roles=()
for role_and_name in \
	"old leaf=$from_leaf_secret" \
	"old CA=$from_ca_secret" \
	"new leaf=$new_leaf_secret" \
	"overlap CA=$overlap_ca_secret" \
	"final CA=$final_ca_secret"; do
	role=${role_and_name%%=*}
	name=${role_and_name#*=}
	[[ -z ${secret_name_roles[$name]:-} ]] || \
		die "$role and ${secret_name_roles[$name]} must use distinct Secret names"
	secret_name_roles[$name]=$role
done

for command in "$KUBECTL_BIN" "$JQ_BIN" sed grep mktemp; do
	command -v "$command" >/dev/null 2>&1 || die "required command not found: $command"
done

# kubectl's stderr from the phase patch is kept apart from its JSON output so
# a conflict can be told from any other failure.
patch_stderr=$(mktemp) || die "could not create a temporary file for patch diagnostics"
trap 'rm -f "$patch_stderr"' EXIT
read_stderr=$(mktemp) || die "could not create a temporary file for read diagnostics"
trap 'rm -f "$patch_stderr" "$read_stderr"' EXIT

kubectl_command=("$KUBECTL_BIN")
if [[ -n $KUBECONFIG_PATH ]]; then
	[[ -r $KUBECONFIG_PATH ]] || die "kubeconfig is not readable: $KUBECONFIG_PATH"
	kubectl_command+=(--kubeconfig "$KUBECONFIG_PATH")
fi

kubectl_run() {
	"${kubectl_command[@]}" "$@"
}

# The root is cluster-scoped and is read before its namespace is known.
namespace=

# read_json <kind> <name> prints an object, read_json <kind> -l <selector> a
# list. It fails when kubectl fails or prints anything else than that object,
# with the fields this script relies on, or a list; the error of kubectl is left
# in $read_stderr. A failed read says nothing about the object: a caller must
# never take it for an absent object or an empty list. The request timeout keeps
# one unanswered read from outlasting the time limit of the wait.
read_json() {
	local json
	json=$(kubectl_run --request-timeout=10s -n "$namespace" get "$@" -o json 2>"$read_stderr") || return 1
	: >"$read_stderr"
	$JQ_BIN -se --arg kind "$1" --arg name "$2" '
	  length == 1 and (.[0] |
	    if $name == "-l" then
	      (.items | type) == "array" and all(.items[]; (.metadata.name | type) == "string")
	    elif .metadata.name != $name then false
	    elif $kind == "secret" then (.metadata.uid | type) == "string" and .metadata.uid != ""
	    elif $kind == "kubeneuron" then
	      (.metadata.generation | type) == "number" and (.spec | type) == "object"
	    else
	      (.metadata.generation | type) == "number" and (.spec.template.spec.volumes | type) == "array"
	    end)
	' <<<"$json" >/dev/null 2>&1 || return 1
	printf '%s\n' "$json"
}

report_root_status() {
	local json
	json=$(read_json kubeneuron "$root_name") || return 0
	$JQ_BIN -r '
      "generation=\(.metadata.generation) observed=\(.status.observedGeneration // 0)",
      (.status.conditions[]? | select(.type == "Ready") |
        "Ready=\(.status)/\(.reason): \(.message)")
    ' <<<"$json" >&2 || true
}

# die_unread stops a phase whose wait ended on a failed read.
die_unread() {
	report_root_status
	die "the last read of $1 failed and the time limit of ${TIMEOUT_SECONDS}s is over, so this phase is not verified; check that kubectl can read $1, then run this phase again with the same arguments"
}

# read_or_stop <what> <get arguments...> repeats a failed read until the time
# limit is over, then stops. Only the answer of the API server that a root or a
# Secret does not exist ends the wait at once. The error of kubectl is not
# printed.
read_or_stop() {
	local what=$1 deadline=$((SECONDS + TIMEOUT_SECONDS)) failure
	shift
	until read_json "$@"; do
		failure=$(<"$read_stderr")
		case "$1 $failure" in
		"kubeneuron Error from server (NotFound): kubeneurons.kubeneuron.io \"$2\" not found" | \
			"secret Error from server (NotFound): secrets \"$2\" not found")
			die "$what does not exist"
			;;
		esac
		((SECONDS < deadline)) || die_unread "$what"
		sleep 2
	done
}

# Every agent DaemonSet of the installation and its Pods carry this label.
agent_selector="app.kubernetes.io/instance=${root_name},kubeneuron.io/agent=true"

if [[ $direction == server ]]; then
	leaf_field=serverSecretRef
	ca_field=serverCASecretRef
	consumer_kind=daemonset
	consumer_name="${root_name}-agent"
	producer_kind=deployment
	producer_name="${root_name}-controller"
else
	leaf_field=clientSecretRef
	ca_field=clientCASecretRef
	consumer_kind=deployment
	consumer_name="${root_name}-controller"
	producer_kind=daemonset
	producer_name="${root_name}-agent"
fi

canonical_ca_key() {
	local key=$1
	if [[ -z $key ]]; then
		printf 'ca.crt'
	else
		printf '%s' "$key"
	fi
}

read_annotation() {
	local key=$1
	$JQ_BIN -r --arg key "$key" '.metadata.annotations[$key] // empty' <<<"$root_json"
}

# load_root reads the root and derives every value the phase preconditions
# check from that one snapshot. Every refresh goes through here so a precondition
# can never be judged against an older read than the patch is built from.
load_root() {
	root_json=$(read_or_stop "KubeNeuron $root_name" kubeneuron "$root_name")
	current_leaf=$($JQ_BIN -r --arg field "$leaf_field" '.spec.tls[$field].name // empty' <<<"$root_json")
	current_ca=$($JQ_BIN -r --arg field "$ca_field" '.spec.tls[$field].name // empty' <<<"$root_json")
	current_ca_key=$($JQ_BIN -r --arg field "$ca_field" '.spec.tls[$field].key // "ca.crt"' <<<"$root_json")
	current_ca_key=$(canonical_ca_key "$current_ca_key")
	active_id=$(read_annotation "$annotation_id")
	active_direction=$(read_annotation "$annotation_direction")
	active_phase=$(read_annotation "$annotation_phase")
	recorded_from_leaf=$(read_annotation "$annotation_from_leaf")
	recorded_from_leaf_uid=$(read_annotation "$annotation_from_leaf_uid")
	recorded_from_ca=$(read_annotation "$annotation_from_ca")
	recorded_from_ca_key=$(read_annotation "$annotation_from_ca_key")
	recorded_from_ca_uid=$(read_annotation "$annotation_from_ca_uid")
	recorded_new_leaf=$(read_annotation "$annotation_new_leaf")
	recorded_new_leaf_uid=$(read_annotation "$annotation_new_leaf_uid")
	recorded_overlap_ca=$(read_annotation "$annotation_overlap_ca")
	recorded_overlap_ca_key=$(read_annotation "$annotation_overlap_ca_key")
	recorded_overlap_ca_uid=$(read_annotation "$annotation_overlap_ca_uid")
	recorded_final_ca=$(read_annotation "$annotation_final_ca")
	recorded_final_ca_key=$(read_annotation "$annotation_final_ca_key")
	recorded_final_ca_uid=$(read_annotation "$annotation_final_ca_uid")
}

load_root
namespace=$($JQ_BIN -r '.spec.namespace // empty' <<<"$root_json")
[[ -n $namespace ]] || die "KubeNeuron $root_name has no spec.namespace"

require_key_pair_secret() {
	local name=$1
	local immutable=$2
	local json
	json=$(read_or_stop "Secret $namespace/$name" secret "$name") || exit 1
	$JQ_BIN -e '
      .type == "kubernetes.io/tls" and
      .data["tls.crt"] != null and .data["tls.crt"] != "" and
      .data["tls.key"] != null and .data["tls.key"] != "" and
      ((.metadata.ownerReferences // []) | length) == 0
    ' <<<"$json" >/dev/null || die "Secret $namespace/$name is not an unowned TLS key-pair Secret"
	if [[ $immutable == true ]]; then
		$JQ_BIN -e '.immutable == true' <<<"$json" >/dev/null || \
			die "candidate Secret $namespace/$name must set immutable: true"
	fi
	$JQ_BIN -r '.metadata.uid' <<<"$json"
}

require_ca_secret() {
	local name=$1
	local key=$2
	local immutable=$3
	local json
	json=$(read_or_stop "Secret $namespace/$name" secret "$name") || exit 1
	$JQ_BIN -e --arg key "$key" '
      .data[$key] != null and .data[$key] != "" and
      ((.metadata.ownerReferences // []) | length) == 0
    ' <<<"$json" >/dev/null || die "Secret $namespace/$name lacks unowned CA bundle key $key"
	if [[ $immutable == true ]]; then
		$JQ_BIN -e '.immutable == true' <<<"$json" >/dev/null || \
			die "candidate Secret $namespace/$name must set immutable: true"
	fi
	$JQ_BIN -r '.metadata.uid' <<<"$json"
}

# require_uid <label> <recorded UID> <check> <arguments...> runs the check of a
# Secret and compares the UID it prints with the recorded one. A check that
# fails has said why.
require_uid() {
	local label=$1 expected=$2 actual
	shift 2
	[[ -n $expected ]] || die "active transaction has no recorded UID for $label"
	actual=$("$@") || exit 1
	[[ $actual == "$expected" ]] || \
		die "$label Secret UID changed from $expected to $actual; versioned Secret names may not be reused"
}

require_bound_plan() {
	[[ $recorded_from_leaf == "$from_leaf_secret" ]] || die "rotation plan old leaf is ${recorded_from_leaf:-missing}, want $from_leaf_secret"
	[[ $recorded_from_ca == "$from_ca_secret" ]] || die "rotation plan old CA is ${recorded_from_ca:-missing}, want $from_ca_secret"
	[[ $recorded_from_ca_key == "$from_ca_key" ]] || die "rotation plan old CA key is ${recorded_from_ca_key:-missing}, want $from_ca_key"
	[[ $recorded_new_leaf == "$new_leaf_secret" ]] || die "rotation plan new leaf is ${recorded_new_leaf:-missing}, want $new_leaf_secret"
	[[ $recorded_overlap_ca == "$overlap_ca_secret" ]] || die "rotation plan overlap CA is ${recorded_overlap_ca:-missing}, want $overlap_ca_secret"
	[[ $recorded_overlap_ca_key == "$overlap_ca_key" ]] || die "rotation plan overlap CA key is ${recorded_overlap_ca_key:-missing}, want $overlap_ca_key"
	[[ $recorded_final_ca == "$final_ca_secret" ]] || die "rotation plan final CA is ${recorded_final_ca:-missing}, want $final_ca_secret"
	[[ $recorded_final_ca_key == "$final_ca_key" ]] || die "rotation plan final CA key is ${recorded_final_ca_key:-missing}, want $final_ca_key"
	for uid in \
		"$recorded_from_leaf_uid" "$recorded_from_ca_uid" "$recorded_new_leaf_uid" \
		"$recorded_overlap_ca_uid" "$recorded_final_ca_uid"; do
		[[ -n $uid ]] || die "active transaction is missing its Secret UID binding"
	done
}

# require_phase_uids checks, for a phase already recorded, that the Secrets the
# root references in that phase are still the ones the plan bound.
require_phase_uids() {
	local recorded_phase=$1
	case $recorded_phase in
	TrustExpanded)
		require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
		;;
	LeafActivated)
		require_uid "new leaf" "$recorded_new_leaf_uid" require_key_pair_secret "$new_leaf_secret" true
		require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
		;;
	OldTrustRetired)
		require_uid "new leaf" "$recorded_new_leaf_uid" require_key_pair_secret "$new_leaf_secret" true
		require_uid "final CA" "$recorded_final_ca_uid" require_ca_secret "$final_ca_secret" "$final_ca_key" true
		;;
	LeafRolledBack)
		require_uid "old leaf" "$recorded_from_leaf_uid" require_key_pair_secret "$from_leaf_secret" false
		require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
		;;
	RolledBack)
		require_uid "old leaf" "$recorded_from_leaf_uid" require_key_pair_secret "$from_leaf_secret" false
		require_uid "old CA" "$recorded_from_ca_uid" require_ca_secret "$from_ca_secret" "$from_ca_key" false
		;;
	*) die "cannot verify unknown recorded phase $recorded_phase" ;;
	esac
}

load_initial_plan() {
	recorded_from_leaf_uid=$(require_key_pair_secret "$from_leaf_secret" false)
	recorded_from_ca_uid=$(require_ca_secret "$from_ca_secret" "$from_ca_key" false)
	recorded_new_leaf_uid=$(require_key_pair_secret "$new_leaf_secret" true)
	recorded_overlap_ca_uid=$(require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true)
	recorded_final_ca_uid=$(require_ca_secret "$final_ca_secret" "$final_ca_key" true)
	recorded_from_leaf=$from_leaf_secret
	recorded_from_ca=$from_ca_secret
	recorded_from_ca_key=$from_ca_key
	recorded_new_leaf=$new_leaf_secret
	recorded_overlap_ca=$overlap_ca_secret
	recorded_overlap_ca_key=$overlap_ca_key
	recorded_final_ca=$final_ca_secret
	recorded_final_ca_key=$final_ca_key
}

root_ready() {
	local json=$1
	$JQ_BIN -e '
      .metadata.generation as $generation |
      .status.observedGeneration == $generation and
      any(.status.conditions[]?;
        .type == "Ready" and .status == "True" and .reason == "RuntimeAvailable" and
        .observedGeneration == $generation)
    ' <<<"$json" >/dev/null
}

require_stable_root() {
	local deadline=$((SECONDS + TIMEOUT_SECONDS))
	while ((SECONDS < deadline)); do
		load_root
		if root_ready "$root_json"; then
			return
		fi
		sleep 2
	done
	report_root_status
	die "refusing a forward phase while KubeNeuron $root_name did not become Ready before timeout"
}

require_transaction() {
	local expected_phase=$1
	[[ $active_id == "$rotation_id" ]] || die "active rotation id is ${active_id:-none}, want $rotation_id"
	[[ $active_direction == "$direction" ]] || die "active rotation direction is ${active_direction:-none}, want $direction"
	[[ $active_phase == "$expected_phase" ]] || \
		die "active rotation phase is ${active_phase:-none}, want $expected_phase"
	require_bound_plan
}

# ca_ref_json is the merge patch value of a CA reference. For the default key
# it sends key: null, which removes a key the reference had: a merge patch of
# the name alone would keep a reference on another key there.
ca_ref_json() {
	local name=$1
	local key=$2
	if [[ $key == ca.crt ]]; then
		$JQ_BIN -cn --arg name "$name" '{name:$name,key:null}'
	else
		$JQ_BIN -cn --arg name "$name" --arg key "$key" '{name:$name,key:$key}'
	fi
}

# rotation_view projects a root onto the subset a phase patch reasons about:
# object identity, spec generation, every spec.tls reference (CA key
# canonicalised), and every kubeneuron.io/tls-* transaction annotation, routine
# or emergency. Status is deliberately absent: the operator's status writes are
# the concurrent change a conflict retry exists to tolerate. Keys are sorted so
# two views compare as strings.
rotation_view() {
	$JQ_BIN -cS '
	  {
	    uid: .metadata.uid,
	    generation: .metadata.generation,
	    tls: ((.spec.tls // {}) | with_entries(
	      if (.value | type) == "object" then .value += {key: (.value.key // "ca.crt")} else . end)),
	    annotations: ((.metadata.annotations // {}) |
	      with_entries(select(.key | startswith("kubeneuron.io/tls-"))))
	  }'
}

# describe_view_drift prints every TLS-relevant difference between the root this
# run validated and the root re-read after a patch conflict.
describe_view_drift() {
	local validated=$1
	local fresh=$2
	printf 'tls-rotate: KubeNeuron %s changed after validation:\n' "$root_name" >&2
	$JQ_BIN -rn --argjson a "$validated" --argjson b "$fresh" '
	  def drift(what; x; y):
	    if x != y then "tls-rotate:   \(what): validated \(x | tojson), now \(y | tojson)" else empty end;
	  drift("metadata.uid (root recreated)"; $a.uid; $b.uid),
	  drift("metadata.generation (spec changed)"; $a.generation; $b.generation),
	  ((($a.tls | keys) + ($b.tls | keys)) | unique[] | drift("spec.tls.\(.)"; $a.tls[.]; $b.tls[.])),
	  ((($a.annotations | keys) + ($b.annotations | keys)) | unique[] |
	    drift("annotation \(.)"; $a.annotations[.]; $b.annotations[.]))
	' >&2
}

# apply_phase records one phase with a resourceVersion-checked merge patch.
# On a conflict it re-reads the root and continues in exactly one of three
# ways: the re-read root is TLS-identical to the validated one (only status or
# unrelated metadata moved), so the same patch is retried against the new
# resourceVersion; the re-read root already carries precisely this patch's
# result (a concurrent identical invocation won), so the phase is treated as
# recorded and only the convergence checks run; or anything TLS-relevant
# differs, and the phase fails closed without writing. Forward phases
# (require_ready=1) additionally wait, within TIMEOUT_SECONDS, for the re-read
# root to be Ready again before retrying, mirroring require_stable_root.
apply_phase() {
	local field=$1
	local ref_json=$2
	local recorded_phase=$3
	local require_ready=$4
	local desired_patch validated_view expected_view resource_version patch generation patched_json
	local fresh_json fresh_view deadline conflicts=0
	desired_patch=$($JQ_BIN -cn \
		--arg id_key "$annotation_id" --arg id "$rotation_id" \
		--arg direction_key "$annotation_direction" --arg direction "$direction" \
		--arg phase_key "$annotation_phase" --arg phase "$recorded_phase" \
		--arg from_leaf_key "$annotation_from_leaf" --arg from_leaf "$recorded_from_leaf" \
		--arg from_leaf_uid_key "$annotation_from_leaf_uid" --arg from_leaf_uid "$recorded_from_leaf_uid" \
		--arg from_ca_key_name "$annotation_from_ca" --arg from_ca "$recorded_from_ca" \
		--arg from_ca_key_key "$annotation_from_ca_key" --arg from_ca_key "$recorded_from_ca_key" \
		--arg from_ca_uid_key "$annotation_from_ca_uid" --arg from_ca_uid "$recorded_from_ca_uid" \
		--arg new_leaf_key "$annotation_new_leaf" --arg new_leaf "$recorded_new_leaf" \
		--arg new_leaf_uid_key "$annotation_new_leaf_uid" --arg new_leaf_uid "$recorded_new_leaf_uid" \
		--arg overlap_ca_key_name "$annotation_overlap_ca" --arg overlap_ca "$recorded_overlap_ca" \
		--arg overlap_ca_key_key "$annotation_overlap_ca_key" --arg overlap_ca_key "$recorded_overlap_ca_key" \
		--arg overlap_ca_uid_key "$annotation_overlap_ca_uid" --arg overlap_ca_uid "$recorded_overlap_ca_uid" \
		--arg final_ca_key_name "$annotation_final_ca" --arg final_ca "$recorded_final_ca" \
		--arg final_ca_key_key "$annotation_final_ca_key" --arg final_ca_key "$recorded_final_ca_key" \
		--arg final_ca_uid_key "$annotation_final_ca_uid" --arg final_ca_uid "$recorded_final_ca_uid" \
		--arg field "$field" --argjson ref "$ref_json" '
      {
        metadata: {
          annotations: {
	            ($id_key): $id,
	            ($direction_key): $direction,
	            ($phase_key): $phase,
	            ($from_leaf_key): $from_leaf,
	            ($from_leaf_uid_key): $from_leaf_uid,
	            ($from_ca_key_name): $from_ca,
	            ($from_ca_key_key): $from_ca_key,
	            ($from_ca_uid_key): $from_ca_uid,
	            ($new_leaf_key): $new_leaf,
	            ($new_leaf_uid_key): $new_leaf_uid,
	            ($overlap_ca_key_name): $overlap_ca,
	            ($overlap_ca_key_key): $overlap_ca_key,
	            ($overlap_ca_uid_key): $overlap_ca_uid,
	            ($final_ca_key_name): $final_ca,
	            ($final_ca_key_key): $final_ca_key,
	            ($final_ca_uid_key): $final_ca_uid
          }
        },
        spec: {tls: {($field): $ref}}
      }
    ')
	validated_view=$(rotation_view <<<"$root_json")
	# The root as it must look if this exact patch has already landed: the
	# validated root with the patch merged the way a JSON merge patch merges
	# (objects recursively; a null key reads as the default ca.crt in the
	# view), without the generation the server assigns to that write.
	expected_view=$($JQ_BIN -c --argjson patch "$desired_patch" '. * $patch' <<<"$root_json" |
		rotation_view | $JQ_BIN -cS 'del(.generation)')
	deadline=$((SECONDS + TIMEOUT_SECONDS))
	while :; do
		resource_version=$($JQ_BIN -r '.metadata.resourceVersion // empty' <<<"$root_json")
		[[ -n $resource_version ]] || die "KubeNeuron $root_name has no metadata.resourceVersion to compare against"
		patch=$($JQ_BIN -c --arg rv "$resource_version" '.metadata.resourceVersion = $rv' <<<"$desired_patch")
		if patched_json=$(kubectl_run patch kubeneuron "$root_name" --type=merge -p "$patch" -o json 2>"$patch_stderr"); then
			[[ ! -s $patch_stderr ]] || cat "$patch_stderr" >&2
			generation=$($JQ_BIN -r '.metadata.generation' <<<"$patched_json")
			[[ $generation =~ ^[1-9][0-9]*$ ]] || die "phase patch returned an invalid root generation"
			target_root_generation=$generation
			root_json=$patched_json
			if ((conflicts > 0)); then
				note "$direction rotation $rotation_id recorded phase $recorded_phase at generation $generation after $conflicts conflict retry(ies)"
			else
				note "$direction rotation $rotation_id recorded phase $recorded_phase at generation $generation"
			fi
			return 0
		fi
		if ! grep -q -e '(Conflict)' -e 'the object has been modified' "$patch_stderr"; then
			cat "$patch_stderr" >&2
			die "phase $recorded_phase patch failed with a non-conflict error; nothing was retried"
		fi
		conflicts=$((conflicts + 1))
		if ((conflicts > PATCH_CONFLICT_RETRIES)); then
			cat "$patch_stderr" >&2
			die "phase $recorded_phase patch still conflicted after $PATCH_CONFLICT_RETRIES retry(ies); KubeNeuron $root_name resourceVersion kept moving, re-run this phase"
		fi
		note "phase $recorded_phase patch conflicted at resourceVersion $resource_version (retry $conflicts of $PATCH_CONFLICT_RETRIES); re-reading KubeNeuron $root_name"
		while :; do
			fresh_json=$(read_or_stop "KubeNeuron $root_name" kubeneuron "$root_name")
			fresh_view=$(rotation_view <<<"$fresh_json")
			if [[ $($JQ_BIN -cS 'del(.generation)' <<<"$fresh_view") == "$expected_view" ]]; then
				generation=$($JQ_BIN -r '.metadata.generation' <<<"$fresh_json")
				[[ $generation =~ ^[1-9][0-9]*$ ]] || die "re-read KubeNeuron $root_name has an invalid generation"
				target_root_generation=$generation
				root_json=$fresh_json
				note "$direction rotation $rotation_id phase $recorded_phase is already recorded exactly as planned at generation $generation (a concurrent identical invocation won the patch); continuing with convergence checks only"
				return 0
			fi
			if [[ $fresh_view != "$validated_view" ]]; then
				describe_view_drift "$validated_view" "$fresh_view"
				die "refusing to retry phase $recorded_phase: KubeNeuron $root_name changed in a TLS-relevant way after validation; nothing was written, re-run this phase so it is validated against the current root"
			fi
			if ((require_ready)) && ! root_ready "$fresh_json"; then
				if ((SECONDS >= deadline)); then
					report_root_status
					die "refusing to retry phase $recorded_phase: KubeNeuron $root_name did not return to Ready before timeout after the patch conflict; nothing was written"
				fi
				sleep 2
				continue
			fi
			root_json=$fresh_json
			break
		done
		note "KubeNeuron $root_name re-read at resourceVersion $($JQ_BIN -r '.metadata.resourceVersion' <<<"$root_json") with unchanged TLS references and transaction annotations; retrying the phase patch"
	done
}

root_has_bound_plan() {
	local json=$1
	$JQ_BIN -e \
		--arg from_leaf_key "$annotation_from_leaf" --arg from_leaf "$recorded_from_leaf" \
		--arg from_leaf_uid_key "$annotation_from_leaf_uid" --arg from_leaf_uid "$recorded_from_leaf_uid" \
		--arg from_ca_key_name "$annotation_from_ca" --arg from_ca "$recorded_from_ca" \
		--arg from_ca_key_key "$annotation_from_ca_key" --arg from_ca_key "$recorded_from_ca_key" \
		--arg from_ca_uid_key "$annotation_from_ca_uid" --arg from_ca_uid "$recorded_from_ca_uid" \
		--arg new_leaf_key "$annotation_new_leaf" --arg new_leaf "$recorded_new_leaf" \
		--arg new_leaf_uid_key "$annotation_new_leaf_uid" --arg new_leaf_uid "$recorded_new_leaf_uid" \
		--arg overlap_ca_key_name "$annotation_overlap_ca" --arg overlap_ca "$recorded_overlap_ca" \
		--arg overlap_ca_key_key "$annotation_overlap_ca_key" --arg overlap_ca_key "$recorded_overlap_ca_key" \
		--arg overlap_ca_uid_key "$annotation_overlap_ca_uid" --arg overlap_ca_uid "$recorded_overlap_ca_uid" \
		--arg final_ca_key_name "$annotation_final_ca" --arg final_ca "$recorded_final_ca" \
		--arg final_ca_key_key "$annotation_final_ca_key" --arg final_ca_key "$recorded_final_ca_key" \
		--arg final_ca_uid_key "$annotation_final_ca_uid" --arg final_ca_uid "$recorded_final_ca_uid" '
	  .metadata.annotations[$from_leaf_key] == $from_leaf and
	  .metadata.annotations[$from_leaf_uid_key] == $from_leaf_uid and
	  .metadata.annotations[$from_ca_key_name] == $from_ca and
	  .metadata.annotations[$from_ca_key_key] == $from_ca_key and
	  .metadata.annotations[$from_ca_uid_key] == $from_ca_uid and
	  .metadata.annotations[$new_leaf_key] == $new_leaf and
	  .metadata.annotations[$new_leaf_uid_key] == $new_leaf_uid and
	  .metadata.annotations[$overlap_ca_key_name] == $overlap_ca and
	  .metadata.annotations[$overlap_ca_key_key] == $overlap_ca_key and
	  .metadata.annotations[$overlap_ca_uid_key] == $overlap_ca_uid and
	  .metadata.annotations[$final_ca_key_name] == $final_ca and
	  .metadata.annotations[$final_ca_key_key] == $final_ca_key and
	  .metadata.annotations[$final_ca_uid_key] == $final_ca_uid
	' <<<"$json" >/dev/null
}

root_has_phase_refs() {
	local json=$1
	local recorded_phase=$2
	local expected_leaf expected_ca expected_ca_key
	case $recorded_phase in
	TrustExpanded)
		expected_leaf=$from_leaf_secret
		expected_ca=$overlap_ca_secret
		expected_ca_key=$overlap_ca_key
		;;
	LeafActivated)
		expected_leaf=$new_leaf_secret
		expected_ca=$overlap_ca_secret
		expected_ca_key=$overlap_ca_key
		;;
	OldTrustRetired)
		expected_leaf=$new_leaf_secret
		expected_ca=$final_ca_secret
		expected_ca_key=$final_ca_key
		;;
	LeafRolledBack)
		expected_leaf=$from_leaf_secret
		expected_ca=$overlap_ca_secret
		expected_ca_key=$overlap_ca_key
		;;
	RolledBack)
		expected_leaf=$from_leaf_secret
		expected_ca=$from_ca_secret
		expected_ca_key=$from_ca_key
		;;
	*) die "cannot verify unknown recorded phase $recorded_phase" ;;
	esac
	$JQ_BIN -e \
		--arg leaf_field "$leaf_field" --arg leaf "$expected_leaf" \
		--arg ca_field "$ca_field" --arg ca "$expected_ca" --arg ca_key "$expected_ca_key" '
	  .spec.tls[$leaf_field].name == $leaf and
	  .spec.tls[$ca_field].name == $ca and
	  (.spec.tls[$ca_field].key // "ca.crt") == $ca_key
	' <<<"$json" >/dev/null
}

volume_name_for_field() {
	local field=$1
	case $field in
	serverSecretRef) printf 'server-tls' ;;
	clientCASecretRef) printf 'client-ca' ;;
	clientSecretRef) printf 'client-tls' ;;
	serverCASecretRef) printf 'server-ca' ;;
	*) die "cannot map TLS field $field to a workload volume" ;;
	esac
}

workload_uses_secret() {
	local json=$1
	local volume=$2
	local secret=$3
	$JQ_BIN -e --arg volume "$volume" --arg secret "$secret" '
	  any(.spec.template.spec.volumes[]?;
	    .name == $volume and .secret.secretName == $secret)
	' <<<"$json" >/dev/null
}

root_matches_target() {
	local json=$1
	local field=$2
	local secret=$3
	local key=$4
	local recorded_phase=$5
	$JQ_BIN -e \
		--argjson generation "$target_root_generation" \
		--arg id_key "$annotation_id" --arg id "$rotation_id" \
		--arg direction_key "$annotation_direction" --arg direction "$direction" \
		--arg phase_key "$annotation_phase" --arg phase "$recorded_phase" \
		--arg field "$field" --arg secret "$secret" --arg key "$key" '
	  .metadata.generation == $generation and
	  .status.observedGeneration == $generation and
	  .metadata.annotations[$id_key] == $id and
	  .metadata.annotations[$direction_key] == $direction and
	  .metadata.annotations[$phase_key] == $phase and
	  .spec.tls[$field].name == $secret and
	  ($key == "" or (.spec.tls[$field].key // "ca.crt") == $key)
	' <<<"$json" >/dev/null && \
		root_has_bound_plan "$json" && root_has_phase_refs "$json" "$recorded_phase"
}

# agent_pod_rows prints the name and the UID of every agent Pod of a list that is
# not being deleted.
agent_pod_rows() {
	$JQ_BIN -r '.items[] | select(.metadata.deletionTimestamp == null) |
	  [.metadata.name, .metadata.uid] | @tsv' <<<"$1"
}

# read_acknowledgment prints the acknowledgment sequence of an agent Pod, and
# fails when the read fails or returns none.
read_acknowledgment() {
	local response sequence
	response=$(kubectl_run --request-timeout=5s get --raw \
		"/api/v1/namespaces/${namespace}/pods/$1:9402/proxy/readyz" 2>/dev/null) || return 1
	sequence=$(sed -n 's/^ack_sequence=\([1-9][0-9]*\)$/\1/p' <<<"$response")
	[[ $sequence =~ ^[1-9][0-9]*$ ]] || return 1
	printf '%s\n' "$sequence"
}

# wait_fresh_agent_acknowledgments sets agents_expected to 0 when no node runs
# an agent, so that there is no heartbeat to wait for.
agents_expected=1
wait_fresh_agent_acknowledgments() {
	local controller_json controller_started_at
	controller_json=$(read_or_stop "the controller Pods in namespace $namespace" pods \
		-l "app.kubernetes.io/instance=${root_name},app.kubernetes.io/component=controller")
	# One ready replica with SQLite, two with PostgreSQL; after the rollout
	# every ready one is a replacement, and the last of them to start is the
	# one the baseline must follow.
	controller_started_at=$($JQ_BIN -r '
	  [.items[] | select(
	    .metadata.deletionTimestamp == null and
	    any(.status.conditions[]?; .type == "Ready" and .status == "True")
	  ) | .status.startTime] | max // empty
	' <<<"$controller_json")
	[[ -n $controller_started_at ]] || die "could not identify a ready controller Pod after rollout"

	local deadline=$((SECONDS + TIMEOUT_SECONDS))
	local daemonset_json daemonset_uid agent_owners='{}' desired=0 pods_json pod_rows pod_name pod_uid sequence all_fresh
	local baseline_taken=0
	local -A baseline_uids=()
	local -A baseline_sequences=()
	local -A fresh_uids=()
	# Take the baseline only after the replacement controller is Ready. A later
	# increment must therefore have been acknowledged by that controller; this
	# avoids comparing clocks on different Kubernetes nodes.
	while ((SECONDS < deadline)); do
		if ! daemonset_json=$(read_json daemonsets -l "$agent_selector") ||
			! pods_json=$(read_json pods -l "$agent_selector"); then
			sleep 2
			continue
		fi
		# Every agent DaemonSet: "-agent" and the journal variants.
		agent_owners=$($JQ_BIN -c '
		  [.items[] | select(.metadata.deletionTimestamp == null)]
		  | map({key: .metadata.name, value: {uid: .metadata.uid, desired: (.status.desiredNumberScheduled // 0)}})
		  | from_entries' <<<"$daemonset_json")
		desired=$($JQ_BIN -r '[.[].desired] | add // 0' <<<"$agent_owners")
		daemonset_uid=$($JQ_BIN -r --arg root "$root_name" '.[$root + "-agent"].uid // empty' <<<"$agent_owners")
		# No node runs an agent: the counts are those of the current DaemonSets,
		# and there is no agent Pod.
		if [[ $desired == 0 && -n $daemonset_uid ]] &&
			$JQ_BIN -e 'all(.items[]; .metadata.generation == .status.observedGeneration)' <<<"$daemonset_json" >/dev/null &&
			$JQ_BIN -e 'all(.items[]; .metadata.deletionTimestamp != null)' <<<"$pods_json" >/dev/null; then
			note "no agent Pods are expected in namespace $namespace, so no registration heartbeat was checked"
			agents_expected=0
			return 0
		fi
		if [[ $desired =~ ^[1-9][0-9]*$ ]] && \
			[[ -n $daemonset_uid ]] && \
			$JQ_BIN -e --argjson desired "$desired" --argjson owners "$agent_owners" '
			  [.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
			  ($pods | length) == $desired and
			  all($pods[];
			    any(.metadata.ownerReferences[]?;
			      .controller == true and .kind == "DaemonSet" and
			      $owners[.name].uid == .uid))
			' <<<"$pods_json" >/dev/null; then
			all_fresh=1
			baseline_uids=()
			baseline_sequences=()
			pod_rows=$(agent_pod_rows "$pods_json") || pod_rows=''
			while IFS=$'\t' read -r pod_name pod_uid; do
				[[ -n $pod_name && -n $pod_uid ]] || continue
				if ! sequence=$(read_acknowledgment "$pod_name"); then
					all_fresh=0
					break
				fi
				baseline_uids["$pod_name"]=$pod_uid
				baseline_sequences["$pod_name"]=$sequence
			done <<<"$pod_rows"
			if ((all_fresh && ${#baseline_uids[@]} == desired)); then
				baseline_taken=1
				break
			fi
		fi
		sleep 2
	done
	((baseline_taken)) || \
		die "could not read a current acknowledgment sequence from every managed agent"

	deadline=$((SECONDS + TIMEOUT_SECONDS))
	while ((SECONDS < deadline)); do
		if ! pods_json=$(read_json pods -l "$agent_selector"); then
			sleep 2
			continue
		fi
		if $JQ_BIN -e --argjson desired "$desired" --argjson owners "$agent_owners" '
		  [.items[] | select(.metadata.deletionTimestamp == null)] as $pods |
		  ($pods | length) == $desired and
		  all($pods[];
		    any(.metadata.ownerReferences[]?;
		      .controller == true and .kind == "DaemonSet" and
		      $owners[.name].uid == .uid))
		' <<<"$pods_json" >/dev/null; then
			all_fresh=1
			fresh_uids=()
			pod_rows=$(agent_pod_rows "$pods_json") || pod_rows=''
			while IFS=$'\t' read -r pod_name pod_uid; do
				[[ -n $pod_name && -n $pod_uid ]] || continue
				if ! sequence=$(read_acknowledgment "$pod_name"); then
					all_fresh=0
					break
				fi
				if [[ ${baseline_uids[$pod_name]:-} == "$pod_uid" ]] && \
					((sequence <= ${baseline_sequences[$pod_name]:-0})); then
					all_fresh=0
					break
				fi
				fresh_uids["$pod_name"]=$pod_uid
			done <<<"$pod_rows"
			if ((all_fresh && ${#fresh_uids[@]} == desired)); then
				note "every managed agent completed a durable registration heartbeat after replacement controller $controller_started_at was Ready"
				return 0
			fi
		fi
		sleep 2
	done
	[[ -n $pods_json ]] || die_unread "the agent Pods in namespace $namespace"
	die "not every managed agent showed a later registration acknowledgment within ${TIMEOUT_SECONDS}s after controller replacement"
}

# rolled_out says whether the status of a workload shows a complete rollout, by
# the rules of kubectl rollout status.
rolled_out() {
	$JQ_BIN -e --arg kind "$1" '
	  (.status // {}) as $status |
	  .metadata.generation == $status.observedGeneration and
	  if $kind == "daemonset" then
	    ($status.desiredNumberScheduled // 0) as $desired |
	    ($status.updatedNumberScheduled // 0) >= $desired and ($status.numberAvailable // 0) >= $desired
	  else
	    ($status.updatedReplicas // 0) as $updated |
	    $updated >= (.spec.replicas // 1) and ($status.replicas // 0) <= $updated and
	    ($status.availableReplicas // 0) >= $updated
	  end
	' <<<"$2" >/dev/null
}

# rollout_stuck says whether the Deployment controller gave the rollout up.
rollout_stuck() {
	$JQ_BIN -e '
	  .metadata.generation == .status.observedGeneration and
	  any(.status.conditions[]?; .type == "Progressing" and .reason == "ProgressDeadlineExceeded")
	' <<<"$1" >/dev/null
}

# wait_rolled_out waits until the rollout of a workload is complete. kubectl
# rollout status also fails when it cannot reach the API server, so its failure
# alone does not say that the rollout did not finish: a read of the workload does.
wait_rolled_out() {
	local kind=$1 name=$2 deadline=$((SECONDS + TIMEOUT_SECONDS)) left failure workload_json
	while :; do
		left=$((deadline - SECONDS))
		((left > 0)) || left=1
		if failure=$(kubectl_run -n "$namespace" rollout status "$kind/$name" --timeout="${left}s" 2>&1 >/dev/null); then
			return 0
		fi
		workload_json=$(read_json "$kind" "$name" || true)
		if [[ -n $workload_json ]] && rolled_out "$kind" "$workload_json"; then
			return 0
		fi
		if ((SECONDS >= deadline)) || rollout_stuck "$workload_json"; then
			[[ -n $workload_json ]] || die_unread "$kind/$namespace/$name"
			[[ -z $failure ]] || printf '%s\n' "$failure" >&2
			report_root_status
			die "$kind/$namespace/$name did not complete its rollout; run the matching rollback phase"
		fi
		sleep 2
	done
}

# wait_workload_rollout waits until a workload mounts the Secret in the volume
# and its rollout is complete.
wait_workload_rollout() {
	local kind=$1
	local name=$2
	local field=$3
	local volume=$4
	local secret=$5
	local deadline workload_json=''
	deadline=$((SECONDS + TIMEOUT_SECONDS))
	while ((SECONDS < deadline)); do
		workload_json=$(read_json "$kind" "$name" || true)
		if [[ -n $workload_json ]] && workload_uses_secret "$workload_json" "$volume" "$secret"; then
			break
		fi
		sleep 2
	done
	[[ -n $workload_json ]] || die_unread "$kind/$namespace/$name"
	if ! workload_uses_secret "$workload_json" "$volume" "$secret"; then
		report_root_status
		die "$kind/$namespace/$name did not reconcile TLS field $field to Secret $secret"
	fi
	wait_rolled_out "$kind" "$name"
}

wait_rollout_and_ready() {
	local kind=$1
	local name=$2
	local field=$3
	local secret=$4
	local key=$5
	local recorded_phase=$6
	local volume deadline workload_json mounts_ca
	local -a workloads=("$kind/$name")
	volume=$(volume_name_for_field "$field")
	wait_workload_rollout "$kind" "$name" "$field" "$volume" "$secret"
	# With a PostgreSQL store the controller mounts the server CA as well,
	# for the standby's connection to the leader, and rolls with it. Only a
	# read that succeeds can say that it does not: the operator keeps this
	# Deployment with either store, so "not found" is a failed read too.
	if [[ $field == serverCASecretRef ]]; then
		workload_json=$(read_or_stop "deployment/$namespace/${root_name}-controller" deployment "${root_name}-controller")
		mounts_ca=$($JQ_BIN --arg volume "$volume" '
		  any(.spec.template.spec.volumes[]; .name == $volume)' <<<"$workload_json") ||
			die "could not tell whether deployment/$namespace/${root_name}-controller mounts the server CA, so this phase is not verified; run this phase again with the same arguments"
		if [[ $mounts_ca == true ]]; then
			wait_workload_rollout deployment "${root_name}-controller" "$field" "$volume" "$secret"
			workloads+=("deployment/${root_name}-controller")
		fi
	fi
	if [[ $kind == daemonset && $name == "${root_name}-agent" ]]; then
		# Every other agent DaemonSet mounts the same Secrets. Each round lists
		# them again, because the operator removes a journal variant that the
		# configuration no longer runs.
		local agents_json variant variants
		deadline=$((SECONDS + TIMEOUT_SECONDS))
		while :; do
			agents_json=$(read_or_stop "the agent DaemonSets in namespace $namespace" daemonsets -l "$agent_selector")
			variant=$($JQ_BIN -r --arg name "$name" --arg volume "$volume" --arg secret "$secret" '
			  [.items[] | select(.metadata.deletionTimestamp == null and .metadata.name != $name) |
			    select(any(.spec.template.spec.volumes[]?;
			      .name == $volume and .secret.secretName == $secret) | not) |
			    .metadata.name] | first // empty' <<<"$agents_json")
			[[ -n $variant ]] || break
			if ((SECONDS >= deadline)); then
				report_root_status
				die "daemonset/$namespace/$variant did not reconcile TLS field $field to Secret $secret"
			fi
			sleep 2
		done
		variants=$($JQ_BIN -r --arg name "$name" '
		  .items[] | select(.metadata.deletionTimestamp == null and .metadata.name != $name) |
		  .metadata.name' <<<"$agents_json")
		for variant in $variants; do
			wait_rolled_out daemonset "$variant"
		done
	fi
	deadline=$((SECONDS + TIMEOUT_SECONDS))
	local json unread=''
	while ((SECONDS < deadline)); do
		unread=''
		if ! json=$(read_json kubeneuron "$root_name"); then
			unread="KubeNeuron $root_name"
			sleep 2
			continue
		fi
		if root_ready "$json" && root_matches_target "$json" "$field" "$secret" "$key" "$recorded_phase"; then
			local settled=1 workload
			for workload in "${workloads[@]}"; do
				if ! workload_json=$(read_json "${workload%%/*}" "${workload#*/}"); then
					unread="${workload%%/*}/$namespace/${workload#*/}"
					settled=0
					break
				fi
				if ! $JQ_BIN -e '.metadata.generation == .status.observedGeneration' <<<"$workload_json" >/dev/null; then
					settled=0
					break
				fi
				workload_uses_secret "$workload_json" "$volume" "$secret" || \
					die "${workload%%/*}/$namespace/${workload#*/} changed away from expected Secret $secret"
			done
			if ((!settled)); then
				sleep 2
				continue
			fi
			for workload in "${workloads[@]}"; do
				if [[ $workload == "deployment/${root_name}-controller" ]]; then
					wait_fresh_agent_acknowledgments
				fi
				note "${workload%%/*}/$namespace/${workload#*/} is rolled out and KubeNeuron $root_name is Ready"
			done
			return 0
		fi
		sleep 2
	done
	[[ -z $unread ]] || die_unread "$unread"
	report_root_status
	die "KubeNeuron $root_name did not become Ready; run the matching rollback phase"
}

case $phase in
expand-trust)
	if [[ $current_leaf == "$from_leaf_secret" && $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == TrustExpanded ]]; then
		require_bound_plan
		require_phase_uids TrustExpanded
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id trust target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$overlap_ca_secret" "$overlap_ca_key" TrustExpanded
		exit 0
	fi
	require_stable_root
	if [[ -n $active_id || -n $active_direction || -n $active_phase ]]; then
		if [[ $active_phase != OldTrustRetired && $active_phase != RolledBack ]]; then
			die "rotation ${active_id:-unknown}/${active_direction:-unknown} is still at ${active_phase:-unknown}; only one direction may rotate at a time"
		fi
		[[ $active_id != "$rotation_id" ]] || \
			die "rotation id $rotation_id is already terminal at $active_phase; choose a new globally unique id"
	fi
	[[ $current_leaf == "$from_leaf_secret" ]] || die "current $leaf_field is $current_leaf, want old leaf $from_leaf_secret"
	[[ $current_ca == "$from_ca_secret" && $current_ca_key == "$from_ca_key" ]] || \
		die "current $ca_field is $current_ca:$current_ca_key, want $from_ca_secret:$from_ca_key"
	load_initial_plan
	apply_phase "$ca_field" "$(ca_ref_json "$overlap_ca_secret" "$overlap_ca_key")" TrustExpanded 1
	wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$overlap_ca_secret" "$overlap_ca_key" TrustExpanded
	;;
activate-leaf)
	if [[ $current_leaf == "$new_leaf_secret" && $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == LeafActivated ]]; then
		require_bound_plan
		require_phase_uids LeafActivated
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id leaf target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$producer_kind" "$producer_name" "$leaf_field" "$new_leaf_secret" '' LeafActivated
		exit 0
	fi
	require_stable_root
	require_transaction TrustExpanded
	require_uid "new leaf" "$recorded_new_leaf_uid" require_key_pair_secret "$new_leaf_secret" true
	require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
	[[ $current_leaf == "$from_leaf_secret" ]] || die "current $leaf_field is $current_leaf, want old leaf $from_leaf_secret"
	[[ $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" ]] || \
		die "trust is not on the declared overlap CA Secret"
	apply_phase "$leaf_field" "$($JQ_BIN -cn --arg name "$new_leaf_secret" '{name:$name}')" LeafActivated 1
	wait_rollout_and_ready "$producer_kind" "$producer_name" "$leaf_field" "$new_leaf_secret" '' LeafActivated
	;;
retire-old-trust)
	((approve_retire == 1)) || die "retire-old-trust requires --approve-retire-old-trust"
	if [[ $current_leaf == "$new_leaf_secret" && $current_ca == "$final_ca_secret" && $current_ca_key == "$final_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == OldTrustRetired ]]; then
		require_bound_plan
		require_phase_uids OldTrustRetired
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id retirement target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$final_ca_secret" "$final_ca_key" OldTrustRetired
		exit 0
	fi
	require_stable_root
	require_transaction LeafActivated
	require_uid "new leaf" "$recorded_new_leaf_uid" require_key_pair_secret "$new_leaf_secret" true
	require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
	require_uid "final CA" "$recorded_final_ca_uid" require_ca_secret "$final_ca_secret" "$final_ca_key" true
	[[ $current_leaf == "$new_leaf_secret" ]] || die "new leaf is not active"
	[[ $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" ]] || \
		die "trust is not on the declared overlap CA Secret"
	apply_phase "$ca_field" "$(ca_ref_json "$final_ca_secret" "$final_ca_key")" OldTrustRetired 1
	wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$final_ca_secret" "$final_ca_key" OldTrustRetired
	;;
	rollback-retirement)
	if [[ $current_leaf == "$new_leaf_secret" && $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == LeafActivated ]]; then
		require_bound_plan
		require_phase_uids LeafActivated
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id overlap target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$overlap_ca_secret" "$overlap_ca_key" LeafActivated
		exit 0
	fi
	require_transaction OldTrustRetired
	require_uid "overlap CA" "$recorded_overlap_ca_uid" require_ca_secret "$overlap_ca_secret" "$overlap_ca_key" true
	[[ $current_leaf == "$new_leaf_secret" ]] || die "current leaf is not the declared new leaf"
	[[ $current_ca == "$final_ca_secret" && $current_ca_key == "$final_ca_key" ]] || \
		die "rollback-retirement requires the declared final CA reference"
	apply_phase "$ca_field" "$(ca_ref_json "$overlap_ca_secret" "$overlap_ca_key")" LeafActivated 0
	wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$overlap_ca_secret" "$overlap_ca_key" LeafActivated
	;;
	rollback-leaf)
	if [[ $current_leaf == "$from_leaf_secret" && $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == LeafRolledBack ]]; then
		require_bound_plan
		require_phase_uids LeafRolledBack
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id old leaf target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$producer_kind" "$producer_name" "$leaf_field" "$from_leaf_secret" '' LeafRolledBack
		exit 0
	fi
	require_transaction LeafActivated
	require_uid "old leaf" "$recorded_from_leaf_uid" require_key_pair_secret "$from_leaf_secret" false
	[[ $current_leaf == "$new_leaf_secret" ]] || die "current leaf is not the declared new leaf"
	[[ $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" ]] || \
		die "rollback-leaf is safe only while overlap trust remains active"
	apply_phase "$leaf_field" "$($JQ_BIN -cn --arg name "$from_leaf_secret" '{name:$name}')" LeafRolledBack 0
	wait_rollout_and_ready "$producer_kind" "$producer_name" "$leaf_field" "$from_leaf_secret" '' LeafRolledBack
	;;
rollback-trust)
	if [[ $current_leaf == "$from_leaf_secret" && $current_ca == "$from_ca_secret" && $current_ca_key == "$from_ca_key" && \
		$active_id == "$rotation_id" && $active_direction == "$direction" && $active_phase == RolledBack ]]; then
		require_bound_plan
		require_phase_uids RolledBack
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id old trust target is already recorded; verifying rollout and readiness"
		wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$from_ca_secret" "$from_ca_key" RolledBack
		exit 0
	fi
	[[ $active_id == "$rotation_id" && $active_direction == "$direction" ]] || \
		die "active rotation does not match $rotation_id/$direction"
	require_bound_plan
	[[ $active_phase == TrustExpanded || $active_phase == LeafRolledBack ]] || \
		die "rollback-trust requires TrustExpanded or LeafRolledBack, got ${active_phase:-none}"
	[[ $current_leaf == "$from_leaf_secret" ]] || die "restore the old leaf before retiring overlap trust"
	[[ $current_ca == "$overlap_ca_secret" && $current_ca_key == "$overlap_ca_key" ]] || \
		die "current trust is not the declared overlap CA"
	if [[ $active_phase == LeafRolledBack ]]; then
		target_root_generation=$($JQ_BIN -r '.metadata.generation' <<<"$root_json")
		note "$direction rotation $rotation_id is verifying the old leaf rollout before contracting overlap trust"
		wait_rollout_and_ready "$producer_kind" "$producer_name" "$leaf_field" "$from_leaf_secret" '' LeafRolledBack
	fi
	require_uid "old CA" "$recorded_from_ca_uid" require_ca_secret "$from_ca_secret" "$from_ca_key" false
	apply_phase "$ca_field" "$(ca_ref_json "$from_ca_secret" "$from_ca_key")" RolledBack 0
	wait_rollout_and_ready "$consumer_kind" "$consumer_name" "$ca_field" "$from_ca_secret" "$from_ca_key" RolledBack
	;;
esac

if [[ $phase == activate-leaf && $producer_kind == deployment ]]; then
	if ((agents_expected)); then
		note "the single Recreate controller caused a real ingress outage; fresh post-start agent acknowledgments were verified, but an operator-chosen soak interval still precedes trust retirement"
	else
		note "the single Recreate controller caused a real ingress outage; an operator-chosen soak interval still precedes trust retirement"
	fi
fi
if [[ $phase == retire-old-trust ]]; then
	note "old trust is retired only after the old consumer process was replaced; keep all external Secrets until the rollback window closes"
fi
