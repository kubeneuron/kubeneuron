#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# verify-tls-scripts.sh — offline regression coverage for the optimistic
# concurrency path of hack/tls-rotate.sh and hack/tls-emergency-recover.sh.
#
# Both helpers record a phase with a resourceVersion-checked merge patch built
# from a root read taken before slow Secret/certificate validation. The operator
# writes root status on every reconcile, and each status write advances
# resourceVersion, so a live kind run lost that race:
#   Operation cannot be fulfilled on kubeneurons.kubeneuron.io "integration-smoke":
#   the object has been modified; please apply your changes to the latest
#   version and try again
# This harness drives the real scripts against a scripted kubectl that keeps a
# root object in a state directory, enforces the compare-and-swap exactly like
# the API server (a stale resourceVersion is a Conflict; a patch WITHOUT one is
# a harness failure, so a "fix" that drops the check cannot pass), and lets a
# scenario inject a concurrent writer on the first N patch attempts. It proves:
#   - a conflict caused by a status-only or unrelated-metadata write is retried
#     against the fresh resourceVersion and succeeds without clobbering the
#     unrelated change;
#   - a forward phase waits for the re-read root to be Ready before retrying,
#     a rollback phase does not;
#   - a root that already carries exactly the planned result is accepted as an
#     idempotent no-op without a second write;
#   - a foreign transaction, a plan lookalike with a different Secret UID, a
#     spec change, or a root that became Ready during emergency recovery fails
#     closed with an explicit drift diagnostic and no further patch;
#   - the retry bound and a non-conflict error are reported explicitly;
#   - a server-CA phase waits for the controller only where it mounts the
#     server CA (PostgreSQL), and a controller rollout completes with two
#     ready replicas;
#   - a failed read is repeated until the time limit and then stops the helper,
#     before the patch without a write; it is never taken for an absent root or
#     Secret, for a replaced Secret, for a controller without the server
#     CA, for an installation without other agent DaemonSets, for one without
#     agents, or for a rollout that did not finish; the same holds for a read
#     that prints something before it fails and for an answer that is not the
#     object that was asked for;
#   - activate-leaf confirms the heartbeats only of agents it has read, and of
#     as many as the DaemonSets run;
#   - only the answer of the API server that a root or a Secret does not exist
#     stops a helper at once;
#   - a CA reference moved to the default key loses its old key, and a resume
#     refuses a referenced Secret replaced under the same name;
#   - emergency recovery run again with the recorded recovery id only verifies
#     that recovery, and refuses other candidates under that id;
#   - emergency recovery names an openssl that lacks the options of its
#     certificate checks (the LibreSSL one of macOS) before it reads anything.
# No cluster, no network; a few minutes, mostly in waits that are meant to end
# at their time limit.
# shellcheck disable=SC2016 # Single-quoted jq programs expand jq, not shell.
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
rotate_script="$repo_root/hack/tls-rotate.sh"
emergency_script="$repo_root/hack/tls-emergency-recover.sh"
JQ_BIN=${JQ_BIN:-jq}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail=0
note() { printf 'verify-tls-scripts: %s\n' "$*"; }
bad() {
	printf 'verify-tls-scripts: FAIL: %s\n' "$*" >&2
	fail=1
}

for command in bash "$JQ_BIN" openssl base64 timeout; do
	command -v "$command" >/dev/null 2>&1 || {
		printf 'verify-tls-scripts: required command not found: %s\n' "$command" >&2
		exit 1
	}
done

# --- static ------------------------------------------------------------------
for script in "$rotate_script" "$emergency_script"; do
	bash -n "$script" || bad "bash -n failed for $script"
done
if command -v shellcheck >/dev/null 2>&1; then
	shellcheck "$rotate_script" "$emergency_script" || bad "shellcheck reported findings"
else
	echo "verify-tls-scripts: shellcheck not installed, skipped" >&2
fi
for script in "$rotate_script" "$emergency_script"; do
	grep -q 'PATCH_CONFLICT_RETRIES=\${PATCH_CONFLICT_RETRIES:-5}' "$script" ||
		bad "$script lacks the documented PATCH_CONFLICT_RETRIES default"
	grep -q 'metadata.resourceVersion = \$rv' "$script" ||
		bad "$script no longer sets metadata.resourceVersion on the phase patch (the compare-and-swap must stay)"
done

# --- fixtures ----------------------------------------------------------------
root_name=integration-smoke
namespace=kubeneuron-system
root_uid='root-uid-0001'

certs="$work/certs"
mkdir -p "$certs"
gen_ca() {
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
		-keyout "$certs/$1.key" -out "$certs/$1.crt" -subj "/CN=$1" -days 3 \
		-addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' >/dev/null 2>&1
}
gen_leaf() {
	local name=$1 ca=$2 san=$3 eku=$4
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
		-keyout "$certs/$name.key" -out "$certs/$name.csr" -subj "/CN=$name" >/dev/null 2>&1
	printf 'subjectAltName=%s\nextendedKeyUsage=%s\nkeyUsage=critical,digitalSignature\nbasicConstraints=CA:FALSE\n' \
		"$san" "$eku" >"$certs/$name.ext"
	openssl x509 -req -in "$certs/$name.csr" -CA "$certs/$ca.crt" -CAkey "$certs/$ca.key" \
		-CAcreateserial -out "$certs/$name.crt" -days 2 -extfile "$certs/$name.ext" >/dev/null 2>&1
}
gen_ca server-ca
gen_ca client-ca
gen_leaf server-leaf server-ca "DNS:${root_name}-controller.${namespace}.svc" serverAuth
gen_leaf client-leaf client-ca "URI:spiffe://kubeneuron.io/installation/${root_uid}/agent" clientAuth
b64() { base64 -w0 <"$1"; }
server_crt=$(b64 "$certs/server-leaf.crt")
server_key=$(b64 "$certs/server-leaf.key")
client_crt=$(b64 "$certs/client-leaf.crt")
client_key=$(b64 "$certs/client-leaf.key")
server_ca_pem=$(b64 "$certs/server-ca.crt")
client_ca_pem=$(b64 "$certs/client-ca.crt")

fixture="$work/fixture"
mkdir -p "$fixture/secrets"
# write_secret <name> <uid> <tls|ca> <immutable> <crt> <key-or-ca-pem>
write_secret() {
	local name=$1 uid=$2 kind=$3 immutable=$4 crt=$5 key=$6
	if [[ $kind == tls ]]; then
		$JQ_BIN -n --arg name "$name" --arg uid "$uid" --argjson immutable "$immutable" --arg crt "$crt" --arg key "$key" '
		  {apiVersion:"v1", kind:"Secret", type:"kubernetes.io/tls",
		   metadata:{name:$name, namespace:"kubeneuron-system", uid:$uid}, immutable:$immutable,
		   data:{"tls.crt":$crt, "tls.key":$key}}'
	else
		$JQ_BIN -n --arg name "$name" --arg uid "$uid" --argjson immutable "$immutable" --arg ca "$crt" '
		  {apiVersion:"v1", kind:"Secret", type:"Opaque",
		   metadata:{name:$name, namespace:"kubeneuron-system", uid:$uid}, immutable:$immutable,
		   data:{"ca.crt":$ca}}'
	fi >"$fixture/secrets/$name.json"
}
write_secret "$root_name-controller-tls" uid-old-server-leaf tls false "$server_crt" "$server_key"
write_secret "$root_name-controller-server-ca" uid-old-server-ca ca false "$server_ca_pem" ''
write_secret "$root_name-controller-tls-v2" uid-new-server-leaf tls true "$server_crt" "$server_key"
write_secret "$root_name-controller-server-ca-overlap-v2" uid-overlap-server-ca ca true "$server_ca_pem" ''
write_secret "$root_name-controller-server-ca-v2" uid-final-server-ca ca true "$server_ca_pem" ''
write_secret "$root_name-agent-tls" uid-old-client-leaf tls false "$client_crt" "$client_key"
write_secret "$root_name-agent-client-ca" uid-old-client-ca ca false "$client_ca_pem" ''
write_secret "$root_name-agent-tls-v2" uid-new-client-leaf tls true "$client_crt" "$client_key"
write_secret "$root_name-agent-client-ca-overlap-v2" uid-overlap-client-ca ca true "$client_ca_pem" ''
write_secret "$root_name-agent-client-ca-v2" uid-final-client-ca ca true "$client_ca_pem" ''
write_secret "$root_name-controller-tls-emergency-v2" uid-emergency-server-leaf tls true "$server_crt" "$server_key"
write_secret "$root_name-agent-tls-emergency-v2" uid-emergency-client-leaf tls true "$client_crt" "$client_key"

# Three roots. "fresh": Ready, no transaction, the start of a server rotation.
# "client-leaf-activated": a client rotation at LeafActivated whose root is NOT
# Ready, the state rollback-leaf exists for. "unready": a Ready=False root with
# no transaction, the state emergency recovery exists for.
base_root=$($JQ_BIN -n --arg name "$root_name" --arg ns "$namespace" --arg uid "$root_uid" '
  {apiVersion:"kubeneuron.io/v1alpha1", kind:"KubeNeuron",
   metadata:{name:$name, uid:$uid, generation:3, resourceVersion:"100",
     labels:{team:"a"}, annotations:{"unrelated.example/owner":"team-a"}},
   spec:{namespace:$ns, tls:{
     serverSecretRef:{name:($name+"-controller-tls")},
     serverCASecretRef:{name:($name+"-controller-server-ca")},
     clientSecretRef:{name:($name+"-agent-tls")},
     clientCASecretRef:{name:($name+"-agent-client-ca")}}},
   status:{observedGeneration:3, conditions:[
     {type:"Ready", status:"True", reason:"RuntimeAvailable", observedGeneration:3, message:"runtime available"}]}}')
printf '%s\n' "$base_root" >"$fixture/root-fresh.json"
$JQ_BIN '.status.conditions[0] |= (.status="False" | .reason="RuntimeUnavailable" | .message="leaf expired")' \
	<<<"$base_root" >"$fixture/root-unready.json"
client_plan_annotations=$($JQ_BIN -n --arg name "$root_name" '
  {"kubeneuron.io/tls-rotation-id":"client-routine-v2",
   "kubeneuron.io/tls-rotation-direction":"client",
   "kubeneuron.io/tls-rotation-phase":"LeafActivated",
   "kubeneuron.io/tls-rotation-from-leaf":($name+"-agent-tls"),
   "kubeneuron.io/tls-rotation-from-leaf-uid":"uid-old-client-leaf",
   "kubeneuron.io/tls-rotation-from-ca":($name+"-agent-client-ca"),
   "kubeneuron.io/tls-rotation-from-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-from-ca-uid":"uid-old-client-ca",
   "kubeneuron.io/tls-rotation-new-leaf":($name+"-agent-tls-v2"),
   "kubeneuron.io/tls-rotation-new-leaf-uid":"uid-new-client-leaf",
   "kubeneuron.io/tls-rotation-overlap-ca":($name+"-agent-client-ca-overlap-v2"),
   "kubeneuron.io/tls-rotation-overlap-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-overlap-ca-uid":"uid-overlap-client-ca",
   "kubeneuron.io/tls-rotation-final-ca":($name+"-agent-client-ca-v2"),
   "kubeneuron.io/tls-rotation-final-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-final-ca-uid":"uid-final-client-ca"}')
$JQ_BIN --argjson plan "$client_plan_annotations" --arg name "$root_name" '
  .metadata.annotations += $plan
  | .spec.tls.clientSecretRef = {name:($name+"-agent-tls-v2")}
  | .spec.tls.clientCASecretRef = {name:($name+"-agent-client-ca-overlap-v2")}
  | .status.conditions[0] |= (.status="False" | .reason="RuntimeUnavailable" | .message="new leaf rejected")' \
	<<<"$base_root" >"$fixture/root-client-leaf-activated.json"

# The exact annotations hack/tls-rotate.sh writes for `server expand-trust
# --rotation-id server-routine-v2` against these fixtures, and the exact ones
# hack/tls-emergency-recover.sh writes for `--recovery-id emergency-v2`. They
# let a scenario stage "a concurrent identical invocation already won".
server_expand_annotations=$($JQ_BIN -n --arg name "$root_name" '
  {"kubeneuron.io/tls-rotation-id":"server-routine-v2",
   "kubeneuron.io/tls-rotation-direction":"server",
   "kubeneuron.io/tls-rotation-phase":"TrustExpanded",
   "kubeneuron.io/tls-rotation-from-leaf":($name+"-controller-tls"),
   "kubeneuron.io/tls-rotation-from-leaf-uid":"uid-old-server-leaf",
   "kubeneuron.io/tls-rotation-from-ca":($name+"-controller-server-ca"),
   "kubeneuron.io/tls-rotation-from-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-from-ca-uid":"uid-old-server-ca",
   "kubeneuron.io/tls-rotation-new-leaf":($name+"-controller-tls-v2"),
   "kubeneuron.io/tls-rotation-new-leaf-uid":"uid-new-server-leaf",
   "kubeneuron.io/tls-rotation-overlap-ca":($name+"-controller-server-ca-overlap-v2"),
   "kubeneuron.io/tls-rotation-overlap-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-overlap-ca-uid":"uid-overlap-server-ca",
   "kubeneuron.io/tls-rotation-final-ca":($name+"-controller-server-ca-v2"),
   "kubeneuron.io/tls-rotation-final-ca-key":"ca.crt",
   "kubeneuron.io/tls-rotation-final-ca-uid":"uid-final-server-ca"}')
emergency_annotations=$($JQ_BIN -n --arg name "$root_name" '
  {"kubeneuron.io/tls-emergency-recovery-id":"emergency-v2",
   "kubeneuron.io/tls-emergency-recovery-server-leaf":($name+"-controller-tls-emergency-v2"),
   "kubeneuron.io/tls-emergency-recovery-server-leaf-uid":"uid-emergency-server-leaf",
   "kubeneuron.io/tls-emergency-recovery-client-leaf":($name+"-agent-tls-emergency-v2"),
   "kubeneuron.io/tls-emergency-recovery-client-leaf-uid":"uid-emergency-client-leaf",
   "kubeneuron.io/tls-emergency-recovery-previous-server-leaf":($name+"-controller-tls"),
   "kubeneuron.io/tls-emergency-recovery-previous-client-leaf":($name+"-agent-tls")}')

# --- the scripted kubectl ----------------------------------------------------
# State lives in $FAKE_STATE: root.json, secrets/<name>.json, and the knobs
# conflicts_remaining (patch attempts to reject while running on_conflict.jq
# against the root as the concurrent writer), unready_gets (root reads to
# report Ready=False before serving the stored root), fail_mode (one
# non-conflict patch failure), failing_reads (the reads to fail, one per line)
# with failing_reads_remaining (how many times), failing_reads_after (how many
# succeed first), and failing_read_answered (the failed read prints the object
# all the same) or failing_read_text (the read ends well and prints this text),
# journal_variant (a second agent DaemonSet; its content is the server CA Secret
# it mounts, empty for the current one) with variant_lists_remaining (lists until
# it is gone) or variant_deleted (it is being deleted), no_agents
# (no node runs an agent) with agents_unobserved (lists until the status of the
# agent DaemonSet is current) or agent_pods_left (lists until its last Pod is
# gone), no_agent_daemonsets, and rollout_open (the workload
# whose rollout does not finish) with rollout_open_remaining (for how many
# calls of rollout status) and rollout_stuck (its progress deadline is over).
# Every patch attempt is appended to patch.log; every applied one to
# patch.success.log. A successful patch acts as an instant
# operator: resourceVersion advances, generation advances when spec changed,
# and status is Ready at the new generation.
fakebin="$work/bin"
mkdir -p "$fakebin"
cat >"$fakebin/kubectl" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
state=${FAKE_STATE:?FAKE_STATE must point at the scenario state directory}
root="$state/root.json"
conflict_message='Error from server (Conflict): Operation cannot be fulfilled on kubeneurons.kubeneuron.io "integration-smoke": the object has been modified; please apply your changes to the latest version and try again'
counter() {
	local file="$state/$1" value
	value=$(cat "$file" 2>/dev/null || echo 0)
	printf '%s' "$value"
}
decrement() {
	local file="$state/$1" value
	value=$(counter "$1")
	printf '%s\n' "$((value - 1))" >"$file"
}
printf '%s\n' "$*" >>"$state/calls.log"
args=()
patch=''
output=''
while (($#)); do
	case $1 in
	-n | --kubeconfig) shift 2 ;;
	-o)
		output=$2
		shift 2
		;;
	-p)
		patch=$2
		shift 2
		;;
	--*=*) shift ;;
	*)
		args+=("$1")
		shift
		;;
	esac
done
if [[ -e $state/failing_reads ]] && (($(counter failing_reads_remaining) > 0)) &&
	grep -qxF -- "${args[*]}" "$state/failing_reads"; then
	if (($(counter failing_reads_after) > 0)); then
		decrement failing_reads_after
	else
		decrement failing_reads_remaining
		if [[ -e $state/failing_read_text ]]; then
			cat "$state/failing_read_text"
			exit 0
		fi
		echo 'Unable to connect to the server: injected read failure' >&2
		[[ -e $state/failing_read_answered ]] || exit 1
		trap 'exit 1' EXIT
	fi
fi
case "${args[*]}" in
"get kubeneuron integration-smoke")
	if [[ ! -e $root ]]; then
		echo 'Error from server (NotFound): kubeneurons.kubeneuron.io "integration-smoke" not found' >&2
		exit 1
	elif (($(counter unready_gets) > 0)); then
		decrement unready_gets
		jq '.status.conditions |= map(if .type == "Ready" then .status = "False" | .reason = "RuntimeUnavailable" else . end)' "$root"
	else
		cat "$root"
	fi
	;;
"get secret "*)
	name=${args[2]}
	if [[ -r $state/secrets/$name.json ]]; then
		cat "$state/secrets/$name.json"
	else
		printf 'Error from server (NotFound): secrets "%s" not found\n' "$name" >&2
		exit 1
	fi
	;;
"get daemonset "* | "get deployment "*)
	# What resources.go mounts: the controller serves and verifies agents,
	# and with a PostgreSQL store also trusts the server CA for its pair
	# connection; the agents present their leaf and trust the server CA.
	postgres=false
	[[ ! -e $state/postgres ]] || postgres=true
	open=false
	if [[ $(cat "$state/rollout_open" 2>/dev/null || true) == "${args[1]}/${args[2]}" ]] &&
		(($(counter rollout_open_remaining) > 0)); then
		open=true
	fi
	stuck=false
	[[ ! -e $state/rollout_stuck ]] || stuck=true
	jq --arg kind "${args[1]}" --arg name "${args[2]}" --argjson postgres "$postgres" \
		--argjson open "$open" --argjson stuck "$stuck" '
	  {name:"server-tls", secret:{secretName:.spec.tls.serverSecretRef.name}} as $server_tls |
	  {name:"server-ca", secret:{secretName:.spec.tls.serverCASecretRef.name}} as $server_ca |
	  {name:"client-tls", secret:{secretName:.spec.tls.clientSecretRef.name}} as $client_tls |
	  {name:"client-ca", secret:{secretName:.spec.tls.clientCASecretRef.name}} as $client_ca |
	  (if $open then 0 else 1 end) as $done |
	  {apiVersion:"apps/v1", kind:$kind, metadata:{name:$name, generation:1},
	   status:((if $kind == "deployment" then {replicas:1, updatedReplicas:1, availableReplicas:$done}
	      else {desiredNumberScheduled:1, updatedNumberScheduled:$done, numberAvailable:1} end) +
	     {observedGeneration:1, conditions:(if $stuck then
	       [{type:"Progressing", status:"False", reason:"ProgressDeadlineExceeded"}] else [] end)}),
	   spec:{template:{spec:{volumes:(
	     if $kind == "deployment" then [$server_tls, $client_ca] + (if $postgres then [$server_ca] else [] end)
	     else [$client_tls, $server_ca] end)}}}}' "$root"
	;;
"get pods -l app.kubernetes.io/instance=integration-smoke,app.kubernetes.io/component=controller")
	# Two ready replicas with a PostgreSQL store, one with SQLite.
	replicas=1
	[[ ! -e $state/postgres ]] || replicas=2
	jq -n --argjson replicas "$replicas" '
	  {items:[range($replicas) as $i | {metadata:{name:"integration-smoke-controller-\($i)"},
	    status:{startTime:"2026-11-30T10:0\($i):00Z", conditions:[{type:"Ready", status:"True"}]}}]}'
	;;
"get daemonsets -l app.kubernetes.io/instance=integration-smoke,kubeneuron.io/agent=true")
	variant=false
	if [[ -e $state/journal_variant ]]; then
		variant=true
		if [[ -e $state/variant_lists_remaining ]]; then
			if (($(counter variant_lists_remaining) > 0)); then
				decrement variant_lists_remaining
			else
				variant=false
			fi
		fi
	fi
	if [[ -e $state/no_agent_daemonsets ]]; then
		[[ $output != json ]] || echo '{"items":[]}'
	elif [[ $output == json ]]; then
		desired=1
		[[ ! -e $state/no_agents ]] || desired=0
		observed=1
		if (($(counter agents_unobserved) > 0)); then
			decrement agents_unobserved
			observed=0
		fi
		jq --argjson variant "$variant" --argjson desired "$desired" --argjson observed "$observed" \
			--argjson deleted "$([[ -e $state/variant_deleted ]] && echo true || echo false)" \
			--arg variant_ca "$(cat "$state/journal_variant" 2>/dev/null || true)" '
		  .spec.tls as $tls |
		  def mounts($ca): {template:{spec:{volumes:[
		    {name:"client-tls", secret:{secretName:$tls.clientSecretRef.name}},
		    {name:"server-ca", secret:{secretName:$ca}}]}}};
		  {items:([{metadata:{name:"integration-smoke-agent", uid:"ds-uid", generation:1},
		      spec:mounts($tls.serverCASecretRef.name),
		      status:{desiredNumberScheduled:$desired, observedGeneration:$observed}}] +
		    (if $variant then [{metadata:({name:"integration-smoke-agent-journal", uid:"ds-journal-uid", generation:1} +
		        if $deleted then {deletionTimestamp:"2026-11-30T10:00:00Z"} else {} end),
		      spec:mounts(if $variant_ca == "" then $tls.serverCASecretRef.name else $variant_ca end),
		      status:{desiredNumberScheduled:0, observedGeneration:1}}] else [] end))}' "$root"
	else
		printf 'integration-smoke-agent\n'
		[[ $variant == false ]] || printf 'integration-smoke-agent-journal\n'
	fi
	;;
"get pods -l app.kubernetes.io/instance=integration-smoke,kubeneuron.io/agent=true")
	if (($(counter agent_pods_left) > 0)); then
		decrement agent_pods_left
	elif [[ -e $state/no_agents || -e $state/no_agent_daemonsets ]]; then
		echo '{"items":[]}'
		exit 0
	fi
	jq -n '{items:[{metadata:{name:"integration-smoke-agent-0", uid:"agent-pod-uid",
	  ownerReferences:[{controller:true, kind:"DaemonSet", name:"integration-smoke-agent", uid:"ds-uid"}]}}]}'
	;;
"get --raw /api/v1/namespaces/kubeneuron-system/pods/integration-smoke-agent-0:9402/proxy/readyz")
	# Each read finds one more durable acknowledgment.
	acks=$(($(counter acks) + 1))
	printf '%s\n' "$acks" >"$state/acks"
	printf 'ok\nack_sequence=%s\n' "$acks"
	;;
"rollout status "*)
	if [[ $(cat "$state/rollout_open" 2>/dev/null || true) == "${args[2]}" ]] &&
		(($(counter rollout_open_remaining) > 0)); then
		decrement rollout_open_remaining
		echo 'error: timed out waiting for the condition' >&2
		exit 1
	fi
	;;
"patch kubeneuron integration-smoke")
	[[ -n $patch ]] || { echo "fake kubectl: patch without -p" >&2; exit 2; }
	printf '%s\n' "$patch" >>"$state/patch.log"
	fail_mode=$(cat "$state/fail_mode" 2>/dev/null || true)
	if [[ -n $fail_mode ]]; then
		rm -f "$state/fail_mode"
		printf 'Error from server (Forbidden): kubeneurons.kubeneuron.io "integration-smoke" is forbidden: injected %s\n' "$fail_mode" >&2
		exit 1
	fi
	if (($(counter conflicts_remaining) > 0)); then
		decrement conflicts_remaining
		# The concurrent writer lands first and advances resourceVersion.
		jq -f "$state/on_conflict.jq" "$root" |
			jq '.metadata.resourceVersion |= ((tonumber + 1) | tostring)' >"$root.next"
		mv "$root.next" "$root"
		printf '%s\n' "$conflict_message" >&2
		exit 1
	fi
	want=$(jq -r '.metadata.resourceVersion // empty' <<<"$patch")
	# A patch without a resourceVersion is a harness failure, not a Conflict:
	# the compare-and-swap is the property under test and must never be dropped.
	[[ -n $want ]] || { echo "fake kubectl: patch carries no metadata.resourceVersion" >&2; exit 2; }
	have=$(jq -r '.metadata.resourceVersion' "$root")
	if [[ $want != "$have" ]]; then
		printf '%s\n' "$conflict_message" >&2
		exit 1
	fi
	jq --argjson patch "$patch" '
	  .spec as $before
	  | . * ($patch | del(.metadata.resourceVersion))
	  | .spec.tls |= with_entries(.value |= if type == "object" then with_entries(select(.value != null)) else . end)
	  | .metadata.resourceVersion |= ((tonumber + 1) | tostring)
	  | if .spec != $before then .metadata.generation += 1 else . end
	  | .status.observedGeneration = .metadata.generation
	  | .status.conditions = [{type:"Ready", status:"True", reason:"RuntimeAvailable",
	      observedGeneration:.metadata.generation, message:"runtime available"}]' "$root" >"$root.next"
	mv "$root.next" "$root"
	printf '%s\n' "$patch" >>"$state/patch.success.log"
	cat "$root"
	;;
*)
	echo "fake kubectl: unexpected invocation: ${args[*]}" >&2
	exit 2
	;;
esac
FAKE
chmod +x "$fakebin/kubectl"

# --- harness self-check: the fake enforces what the scripts rely on ----------
# Per the house rule, make the harness fail on purpose first.
self="$work/self"
mkdir -p "$self"
cp "$fixture/root-fresh.json" "$self/root.json"
set +e
FAKE_STATE="$self" "$fakebin/kubectl" patch kubeneuron integration-smoke --type=merge \
	-p '{"metadata":{"resourceVersion":"1","annotations":{"x":"y"}}}' -o json >/dev/null 2>"$self/stale.err"
rc=$?
set -e
if [[ $rc -ne 1 ]] || ! grep -q 'the object has been modified' "$self/stale.err"; then
	bad "self-check: the fake accepted a stale resourceVersion (rc=$rc)"
fi
set +e
FAKE_STATE="$self" "$fakebin/kubectl" patch kubeneuron integration-smoke --type=merge \
	-p '{"metadata":{"annotations":{"x":"y"}}}' -o json >/dev/null 2>"$self/norv.err"
rc=$?
set -e
if [[ $rc -ne 2 ]] || ! grep -q 'carries no metadata.resourceVersion' "$self/norv.err"; then
	bad "self-check: the fake accepted a patch without a resourceVersion (rc=$rc)"
fi
set +e
FAKE_STATE="$self" "$fakebin/kubectl" patch kubeneuron integration-smoke --type=merge \
	-p '{"metadata":{"resourceVersion":"100","annotations":{"x":"y"}}}' -o json >"$self/ok.json" 2>&1
rc=$?
set -e
if [[ $rc -ne 0 ]] || [[ $($JQ_BIN -r '.metadata.resourceVersion, .metadata.generation' "$self/ok.json" | paste -sd, -) != "101,3" ]]; then
	bad "self-check: the fake rejected a current resourceVersion or advanced generation on a metadata-only patch"
fi
[[ $($JQ_BIN -r '.metadata.annotations["unrelated.example/owner"]' "$self/root.json") == team-a ]] ||
	bad "self-check: the fake's merge dropped an unrelated annotation"
[[ $(wc -l <"$self/patch.log") -eq 3 && $(wc -l <"$self/patch.success.log") -eq 1 ]] ||
	bad "self-check: the fake miscounted patch attempts"

# The helpers wait two seconds between two reads. A shorter pause leaves more
# room for the reads themselves within the time limits of the scenarios.
real_sleep=$(command -v sleep)
printf '#!/usr/bin/env bash\nexec "%s" 0.2\n' "$real_sleep" >"$fakebin/sleep"
# rows-jq is jq, except that it fails to list the agent Pods whose heartbeats
# are read: failing_rows_remaining times, after failing_rows_after good lists.
cat >"$work/rows-jq" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
if [[ $* == *'[.metadata.name, .metadata.uid] | @tsv'* ]]; then
	after=$(cat "$FAKE_STATE/failing_rows_after")
	remaining=$(cat "$FAKE_STATE/failing_rows_remaining")
	if ((after > 0)); then
		printf '%s\n' "$((after - 1))" >"$FAKE_STATE/failing_rows_after"
	elif ((remaining > 0)); then
		printf '%s\n' "$((remaining - 1))" >"$FAKE_STATE/failing_rows_remaining"
		exit 5
	fi
fi
exec "$REAL_JQ" "$@"
FAKE
chmod +x "$fakebin/sleep" "$work/rows-jq"

# --- scenario plumbing -------------------------------------------------------
# stage <label> <root-fixture> <conflicts> <on_conflict.jq program or ->
state=''
stage() {
	local label=$1 root=$2 conflicts=$3 program=$4
	state="$work/state.$label"
	rm -rf "$state"
	mkdir -p "$state"
	cp -r "$fixture/secrets" "$state/secrets"
	cp "$fixture/$root" "$state/root.json"
	printf '%s\n' "$conflicts" >"$state/conflicts_remaining"
	if [[ $program == - ]]; then
		printf '.\n' >"$state/on_conflict.jq"
	else
		printf '%s\n' "$program" >"$state/on_conflict.jq"
	fi
	: >"$state/patch.log"
	: >"$state/patch.success.log"
}
attempts() { wc -l <"$state/patch.log"; }
successes() { wc -l <"$state/patch.success.log"; }
root_field() { $JQ_BIN -r "$1" "$state/root.json"; }

rotate_rc=0
rotate_args=()
# run_rotate <direction> <phase> <rotation-id> [ENV=value ...]; rotate_args
# holds further arguments of the script.
run_rotate() {
	local direction=$1 phase=$2 rotation_id=$3
	shift 3
	local -a material
	if [[ $direction == server ]]; then
		material=(
			--from-leaf-secret "$root_name-controller-tls" --from-ca-secret "$root_name-controller-server-ca"
			--new-leaf-secret "$root_name-controller-tls-v2" --overlap-ca-secret "$root_name-controller-server-ca-overlap-v2"
			--final-ca-secret "$root_name-controller-server-ca-v2")
	else
		material=(
			--from-leaf-secret "$root_name-agent-tls" --from-ca-secret "$root_name-agent-client-ca"
			--new-leaf-secret "$root_name-agent-tls-v2" --overlap-ca-secret "$root_name-agent-client-ca-overlap-v2"
			--final-ca-secret "$root_name-agent-client-ca-v2")
	fi
	set +e
	env PATH="$fakebin:$PATH" FAKE_STATE="$state" JQ_BIN="$JQ_BIN" "$@" \
		timeout 90 bash "$rotate_script" "$direction" --phase "$phase" --root "$root_name" \
		--rotation-id "$rotation_id" "${material[@]}" --timeout-seconds 20 "${rotate_args[@]}" \
		>"$state/stdout" 2>"$state/stderr"
	rotate_rc=$?
	set -e
	rotate_args=()
}
emergency_timeout=20
run_emergency() {
	set +e
	env PATH="$fakebin:$PATH" FAKE_STATE="$state" JQ_BIN="$JQ_BIN" "$@" \
		timeout 90 bash "$emergency_script" --root "$root_name" --recovery-id emergency-v2 \
		--server-leaf-secret "$root_name-controller-tls-emergency-v2" \
		--client-leaf-secret "$root_name-agent-tls-emergency-v2" \
		--approve-emergency-leaf-recovery --timeout-seconds "$emergency_timeout" \
		>"$state/stdout" 2>"$state/stderr"
	rotate_rc=$?
	set -e
}
expect_rc() {
	local label=$1 want=$2
	[[ $rotate_rc -eq $want ]] || bad "$label: exit $rotate_rc, want $want: $(tr '\n' ' ' <"$state/stderr")"
}
expect_attempts() {
	local label=$1 want_attempts=$2 want_successes=$3
	[[ $(attempts) -eq $want_attempts ]] || bad "$label: $(attempts) patch attempt(s), want $want_attempts"
	[[ $(successes) -eq $want_successes ]] || bad "$label: $(successes) applied patch(es), want $want_successes"
}
expect_out() {
	local label=$1 stream=$2 needle=$3
	grep -qF -- "$needle" "$state/$stream" || bad "$label: $stream lacks '$needle': $(tr '\n' ' ' <"$state/$stream")"
}
expect_no_out() {
	local label=$1 stream=$2 needle=$3
	! grep -qF -- "$needle" "$state/$stream" || bad "$label: $stream has '$needle': $(tr '\n' ' ' <"$state/$stream")"
}
# fail_reads <times> <read>... makes these reads of the scripted kubectl fail.
fail_reads() {
	printf '%s\n' "$1" >"$state/failing_reads_remaining"
	shift
	printf '%s\n' "$@" >"$state/failing_reads"
}
# open_rollout <times> <workload> keeps the rollout of a workload unfinished.
open_rollout() {
	printf '%s\n' "$1" >"$state/rollout_open_remaining"
	printf '%s\n' "$2" >"$state/rollout_open"
}
# fail_rows <times> <after> makes the list of agent Pods to read unusable.
fail_rows() {
	printf '%s\n' "$1" >"$state/failing_rows_remaining"
	printf '%s\n' "$2" >"$state/failing_rows_after"
}
# expect_unread <label> <what>: the helper stopped on a read that kept failing.
# How often it was repeated depends on the speed of the machine; the scenarios
# where the read recovers show that it is repeated.
expect_unread() {
	local label=$1 what=$2
	expect_rc "$label" 1
	expect_last "$label" "the last read of $what failed and the time limit of 5s is over"
	expect_out "$label" stderr "check that kubectl can read $what, then run this"
	expect_no_out "$label" stderr 'injected read failure'
	expect_no_out "$label" stderr 'does not exist'
	expect_no_out "$label" stderr 'did not complete'
	expect_no_out "$label" stdout 'is rolled out and KubeNeuron'
}
# expect_last <label> <text>: the last line the helper printed says why it stopped.
expect_last() {
	local label=$1 needle=$2
	[[ $(tail -n 1 "$state/stderr") == *"$needle"* ]] || bad "$label: the last line lacks '$needle': $(tr '\n' ' ' <"$state/stderr")"
}
# expect_reads <label> <times> <read>
expect_reads() {
	local label=$1 want=$2 read=$3 have
	have=$(grep -cF -- "$read -o json" "$state/calls.log" || true)
	[[ $have -eq $want ]] || bad "$label: '$read' ran $have time(s), want $want"
}
expect_server_trust_expanded() {
	local label=$1
	[[ $(root_field '.spec.tls.serverCASecretRef.name') == "$root_name-controller-server-ca-overlap-v2" ]] ||
		bad "$label: root did not end on the overlap server CA"
	[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-phase"]') == TrustExpanded ]] ||
		bad "$label: root did not record TrustExpanded"
	[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-new-leaf-uid"]') == uid-new-server-leaf ]] ||
		bad "$label: root did not bind the new leaf UID"
}
expect_server_untouched() {
	local label=$1
	[[ $(root_field '.spec.tls.serverCASecretRef.name') == "$root_name-controller-server-ca" ]] ||
		bad "$label: root serverCASecretRef was written despite the refusal"
	[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-phase"] // "none"') != TrustExpanded ]] ||
		bad "$label: TrustExpanded was recorded despite the refusal"
}

# --- tls-rotate.sh: expand-trust ---------------------------------------------
note "rotate: baseline without a conflict patches once"
stage baseline root-fresh.json 0 -
run_rotate server expand-trust server-routine-v2
expect_rc baseline 0
expect_attempts baseline 1 1
expect_server_trust_expanded baseline
[[ $($JQ_BIN -r '.metadata.resourceVersion' "$state/patch.log") == 100 ]] ||
	bad "baseline: the patch did not carry the validated resourceVersion 100"

note "rotate: a status-only write wins the race, the retry succeeds at the fresh resourceVersion"
stage status-race root-fresh.json 1 '.status.agents = {registered: 3, acknowledged: 3}'
run_rotate server expand-trust server-routine-v2
expect_rc status-race 0
expect_attempts status-race 2 1
expect_out status-race stdout 'patch conflicted at resourceVersion 100 (retry 1 of 5)'
expect_out status-race stdout 're-read at resourceVersion 101 with unchanged TLS references and transaction annotations; retrying'
expect_out status-race stdout 'recorded phase TrustExpanded at generation 4 after 1 conflict retry'
[[ $($JQ_BIN -r '.metadata.resourceVersion' "$state/patch.log" | paste -sd, -) == "100,101" ]] ||
	bad "status-race: patch attempts did not carry resourceVersions 100 then 101: $($JQ_BIN -r '.metadata.resourceVersion' "$state/patch.log" | paste -sd, -)"
expect_server_trust_expanded status-race
[[ $(root_field '.status.agents.registered') == 3 ]] || bad "status-race: the retry clobbered the concurrent status write"

note "rotate: an unrelated label/annotation write is retried through and preserved"
stage unrelated-metadata root-fresh.json 1 '.metadata.labels.team = "b" | .metadata.annotations["unrelated.example/owner"] = "team-b"'
run_rotate server expand-trust server-routine-v2
expect_rc unrelated-metadata 0
expect_attempts unrelated-metadata 2 1
expect_server_trust_expanded unrelated-metadata
[[ $(root_field '.metadata.labels.team') == b && $(root_field '.metadata.annotations["unrelated.example/owner"]') == team-b ]] ||
	bad "unrelated-metadata: the retry overwrote an unrelated concurrent metadata change"

note "rotate: two conflicts in a row are both retried"
stage two-conflicts root-fresh.json 2 '.status.heartbeat = (.status.heartbeat // 0) + 1'
run_rotate server expand-trust server-routine-v2
expect_rc two-conflicts 0
expect_attempts two-conflicts 3 1
expect_out two-conflicts stdout 'retry 2 of 5'
expect_out two-conflicts stdout 'after 2 conflict retry'

note "rotate: a forward phase waits for the re-read root to be Ready before retrying"
stage unready-retry root-fresh.json 1 '.status.heartbeat = 1'
printf '1\n' >"$state/unready_gets"
run_rotate server expand-trust server-routine-v2
expect_rc unready-retry 0
expect_attempts unready-retry 2 1
[[ $(cat "$state/unready_gets") -eq 0 ]] || bad "unready-retry: the script never re-read the root after the conflict"
expect_server_trust_expanded unready-retry

note "rotate: the retry bound is enforced and reported"
stage exhausted root-fresh.json 3 '.status.heartbeat = (.status.heartbeat // 0) + 1'
run_rotate server expand-trust server-routine-v2 PATCH_CONFLICT_RETRIES=2
expect_rc exhausted 1
expect_attempts exhausted 3 0
expect_out exhausted stderr 'still conflicted after 2 retry(ies)'
expect_out exhausted stderr 'the object has been modified'
expect_server_untouched exhausted

note "rotate: zero retries means the first conflict is fatal"
stage no-retries root-fresh.json 1 '.status.heartbeat = 1'
run_rotate server expand-trust server-routine-v2 PATCH_CONFLICT_RETRIES=0
expect_rc no-retries 1
expect_attempts no-retries 1 0
expect_out no-retries stderr 'still conflicted after 0 retry(ies)'

note "rotate: a non-conflict error is fatal without a retry"
stage forbidden root-fresh.json 0 -
printf 'rbac-probe\n' >"$state/fail_mode"
run_rotate server expand-trust server-routine-v2
expect_rc forbidden 1
expect_attempts forbidden 1 0
expect_out forbidden stderr 'Forbidden'
expect_out forbidden stderr 'failed with a non-conflict error; nothing was retried'
expect_server_untouched forbidden

note "rotate: a concurrent identical invocation that already recorded the phase is accepted without a second write"
stage already-applied root-fresh.json 1 "$(printf '.metadata.annotations += %s | .spec.tls.serverCASecretRef = {name: "%s"} | .metadata.generation += 1 | .status.observedGeneration = .metadata.generation | .status.conditions[0].observedGeneration = .metadata.generation' "$server_expand_annotations" "$root_name-controller-server-ca-overlap-v2")"
run_rotate server expand-trust server-routine-v2
expect_rc already-applied 0
expect_attempts already-applied 1 0
expect_out already-applied stdout 'already recorded exactly as planned at generation 4'
expect_out already-applied stdout 'is rolled out and KubeNeuron integration-smoke is Ready'
expect_server_trust_expanded already-applied

note "rotate: a lookalike plan bound to a different new-leaf UID fails closed"
stage uid-lookalike root-fresh.json 1 "$(printf '.metadata.annotations += (%s | .["kubeneuron.io/tls-rotation-new-leaf-uid"] = "uid-impostor-leaf") | .spec.tls.serverCASecretRef = {name: "%s"} | .metadata.generation += 1 | .status.observedGeneration = .metadata.generation | .status.conditions[0].observedGeneration = .metadata.generation' "$server_expand_annotations" "$root_name-controller-server-ca-overlap-v2")"
run_rotate server expand-trust server-routine-v2
expect_rc uid-lookalike 1
expect_attempts uid-lookalike 1 0
expect_out uid-lookalike stderr 'refusing to retry phase TrustExpanded'
expect_out uid-lookalike stderr 'annotation kubeneuron.io/tls-rotation-new-leaf-uid: validated null, now "uid-impostor-leaf"'
[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-new-leaf-uid"]') == uid-impostor-leaf ]] ||
	bad "uid-lookalike: the refusal still wrote over the foreign plan"

note "rotate: a foreign transaction that claimed the root during the race fails closed"
stage foreign-transaction root-fresh.json 1 '.metadata.annotations += {"kubeneuron.io/tls-rotation-id":"someone-else","kubeneuron.io/tls-rotation-direction":"client","kubeneuron.io/tls-rotation-phase":"TrustExpanded"}'
run_rotate server expand-trust server-routine-v2
expect_rc foreign-transaction 1
expect_attempts foreign-transaction 1 0
expect_out foreign-transaction stderr 'KubeNeuron integration-smoke changed after validation:'
expect_out foreign-transaction stderr 'annotation kubeneuron.io/tls-rotation-id: validated null, now "someone-else"'
expect_out foreign-transaction stderr 'nothing was written, re-run this phase'
[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-id"]') == someone-else ]] ||
	bad "foreign-transaction: the refusal overwrote the other transaction"
[[ $(root_field '.spec.tls.serverCASecretRef.name') == "$root_name-controller-server-ca" ]] ||
	bad "foreign-transaction: root serverCASecretRef was written despite the refusal"

note "rotate: a concurrent spec change (new generation) fails closed"
stage spec-change root-fresh.json 1 '.spec.replicas = 2 | .metadata.generation += 1'
run_rotate server expand-trust server-routine-v2
expect_rc spec-change 1
expect_attempts spec-change 1 0
expect_out spec-change stderr 'metadata.generation (spec changed): validated 3, now 4'
expect_server_untouched spec-change

note "rotate: a concurrent change to the other direction's TLS reference fails closed"
stage other-direction-ref root-fresh.json 1 '.spec.tls.clientSecretRef = {name: "integration-smoke-agent-tls-v2"} | .metadata.generation += 1'
run_rotate server expand-trust server-routine-v2
expect_rc other-direction-ref 1
expect_attempts other-direction-ref 1 0
expect_out other-direction-ref stderr 'spec.tls.clientSecretRef: validated {"key":"ca.crt","name":"integration-smoke-agent-tls"}, now {"key":"ca.crt","name":"integration-smoke-agent-tls-v2"}'
expect_server_untouched other-direction-ref

# --- tls-rotate.sh: the stores and the CA key -------------------------------
note "rotate: with SQLite, server expand-trust rolls the agents and not the controller"
stage sqlite-scope root-fresh.json 0 -
run_rotate server expand-trust server-routine-v2
expect_rc sqlite-scope 0
expect_out sqlite-scope stdout 'daemonset/kubeneuron-system/integration-smoke-agent is rolled out'
if grep -qF 'integration-smoke-controller is rolled out' "$state/stdout"; then
	bad "sqlite-scope: the helper waited for the controller, which does not mount the server CA"
fi

note "rotate: with PostgreSQL, server expand-trust also waits for both controller replicas and fresh agent acknowledgments"
stage postgres-scope root-fresh.json 0 -
: >"$state/postgres"
run_rotate server expand-trust server-routine-v2
expect_rc postgres-scope 0
expect_out postgres-scope stdout 'every managed agent completed a durable registration heartbeat after replacement controller 2026-11-30T10:01:00Z'
expect_out postgres-scope stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'
expect_out postgres-scope stdout 'daemonset/kubeneuron-system/integration-smoke-agent is rolled out'
expect_server_trust_expanded postgres-scope

note "rotate: with PostgreSQL, server activate-leaf completes with two ready controller replicas"
stage postgres-activate root-fresh.json 0 -
$JQ_BIN --argjson plan "$server_expand_annotations" --arg name "$root_name" '
  .metadata.annotations += $plan
  | .spec.tls.serverCASecretRef = {name:($name+"-controller-server-ca-overlap-v2")}' \
	"$fixture/root-fresh.json" >"$state/root.json"
: >"$state/postgres"
run_rotate server activate-leaf server-routine-v2
expect_rc postgres-activate 0
expect_attempts postgres-activate 1 1
expect_out postgres-activate stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'
[[ $(root_field '.spec.tls.serverSecretRef.name') == "$root_name-controller-tls-v2" ]] ||
	bad "postgres-activate: root did not end on the new server leaf"

# The reads of the scripted kubectl that the next scenarios fail.
controller_read="get deployment $root_name-controller"
agents_read="get daemonsets -l app.kubernetes.io/instance=$root_name,kubeneuron.io/agent=true"
agent_pods_read="get pods -l app.kubernetes.io/instance=$root_name,kubeneuron.io/agent=true"
controller_pods_read="get pods -l app.kubernetes.io/instance=$root_name,app.kubernetes.io/component=controller"
root_read="get kubeneuron $root_name"
heartbeat_read="get --raw /api/v1/namespaces/$namespace/pods/$root_name-agent-0:9402/proxy/readyz"
# Answers that are not the workload that was asked for.
unusable_workloads=(
	''
	null
	'{}'
	'{"metadata":{"name":"integration-smoke-controller","gen'
	'{"metadata":{"name":"another","generation":1},"spec":{"template":{"spec":{"volumes":[]}}}}'
	'{"metadata":{"name":"integration-smoke-controller"},"spec":{"template":{"spec":{"volumes":[]}}}}'
	'{"metadata":{"name":"integration-smoke-controller","generation":1}}'
	'{"metadata":{"name":"integration-smoke-controller","generation":1},"spec":{"template":{"spec":{"volumes":[]}}}} {}'
)
# Answers that are not a list of workloads.
unusable_lists=('' null '{}' '{"items":{}}' '{"items":[' '{"items":null}' '{"items":[{}]}' '{"items":[]} {"items":[]}')
# Answers that are not the root.
unusable_roots=(
	''
	null
	'{}'
	'{"metadata":{"name":"integration-smoke","gen'
	'{"metadata":{"name":"another","generation":3},"spec":{}}'
	'{"metadata":{"name":"integration-smoke"},"spec":{}}'
	'{"metadata":{"name":"integration-smoke","generation":3}}'
	'{"metadata":{"name":"integration-smoke","generation":3},"spec":{}} {}'
)
# unusable_secrets <name> sets answers that are not the Secret of that name.
unusable_secrets() {
	unusable=(
		''
		null
		'{}'
		'{"metadata":{"name":"'"$1"'","ui'
		'{"metadata":{"name":"another","uid":"uid-another"}}'
		'{"metadata":{"name":"'"$1"'"}}'
		'{"metadata":{"name":"'"$1"'","uid":""}}'
		'{"metadata":{"name":"'"$1"'","uid":"uid-any"}} {}'
	)
}

note "rotate: with PostgreSQL, a failed read of the controller is repeated and the controller is waited for"
stage controller-read-recovers root-fresh.json 0 -
: >"$state/postgres"
fail_reads 2 "$controller_read"
run_rotate server expand-trust server-routine-v2
expect_rc controller-read-recovers 0
expect_out controller-read-recovers stdout 'every managed agent completed a durable registration heartbeat'
expect_out controller-read-recovers stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'
grep -F "get deployment $root_name-controller" "$state/calls.log" | grep -qF -- '--request-timeout=' ||
	bad "controller-read-recovers: the read of the controller has no request timeout"

note "rotate: with PostgreSQL, an answer that is not the controller is a failed read"
for answer in "${unusable_workloads[@]}"; do
	stage controller-unusable root-fresh.json 0 -
	: >"$state/postgres"
	fail_reads 1 "$controller_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_rotate server expand-trust server-routine-v2
	expect_rc "controller-unusable '$answer'" 0
	expect_out "controller-unusable '$answer'" stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'
done

note "rotate: volumes of the controller that cannot be compared stop the phase, and a second run completes it"
stage controller-volumes root-fresh.json 0 -
: >"$state/postgres"
fail_reads 1 "$controller_read"
printf '{"metadata":{"name":"%s-controller","generation":1},"spec":{"template":{"spec":{"volumes":["any"]}}}}' "$root_name" \
	>"$state/failing_read_text"
run_rotate server expand-trust server-routine-v2
expect_rc controller-volumes 1
expect_out controller-volumes stderr "could not tell whether deployment/$namespace/$root_name-controller mounts the server CA, so this phase is not verified; run this phase again with the same arguments"
expect_no_out controller-volumes stdout 'is rolled out and KubeNeuron'
run_rotate server expand-trust server-routine-v2
expect_rc controller-volumes-again 0
expect_out controller-volumes-again stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'
expect_server_trust_expanded controller-volumes-again

note "rotate: a read of the controller that keeps failing stops the phase, and a second run completes it"
stage controller-read-fails root-fresh.json 0 -
: >"$state/postgres"
fail_reads 100 "$controller_read"
: >"$state/failing_read_answered"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread controller-read-fails "deployment/$namespace/$root_name-controller"
expect_attempts controller-read-fails 1 1
expect_server_trust_expanded controller-read-fails
rm "$state/failing_reads"
run_rotate server expand-trust server-routine-v2
expect_rc controller-read-fails 0
expect_attempts controller-read-fails 1 1
expect_out controller-read-fails stdout 'trust target is already recorded; verifying rollout and readiness'
expect_out controller-read-fails stdout 'deployment/kubeneuron-system/integration-smoke-controller is rolled out'

note "rotate: a read of the leaf's own workload that keeps failing is reported as a failed read"
stage producer-read-fails root-client-leaf-activated.json 0 -
fail_reads 100 "get daemonset $root_name-agent"
rotate_args=(--timeout-seconds 5)
run_rotate client rollback-leaf client-routine-v2
expect_unread producer-read-fails "daemonset/$namespace/$root_name-agent"

note "rotate: a failed read of the leaf's own workload is repeated"
stage producer-read-recovers root-client-leaf-activated.json 0 -
fail_reads 2 "get daemonset $root_name-agent"
run_rotate client rollback-leaf client-routine-v2
expect_rc producer-read-recovers 0
expect_out producer-read-recovers stdout "daemonset/$namespace/$root_name-agent is rolled out"

note "rotate: the last read of a rolled out workload is repeated when it fails"
stage last-read-recovers root-client-leaf-activated.json 0 -
fail_reads 2 "get daemonset $root_name-agent"
printf '1\n' >"$state/failing_reads_after"
run_rotate client rollback-leaf client-routine-v2
expect_rc last-read-recovers 0
expect_out last-read-recovers stdout "daemonset/$namespace/$root_name-agent is rolled out"

note "rotate: the last read of a rolled out workload that keeps failing stops the phase"
stage last-read-fails root-client-leaf-activated.json 0 -
fail_reads 100 "get daemonset $root_name-agent"
printf '1\n' >"$state/failing_reads_after"
rotate_args=(--timeout-seconds 5)
run_rotate client rollback-leaf client-routine-v2
expect_unread last-read-fails "daemonset/$namespace/$root_name-agent"

note "rotate: a Secret that cannot be read stops the phase before the patch and is not reported as absent"
for name in "$root_name-controller-tls-v2" "$root_name-controller-server-ca-v2"; do
	stage secret-unread root-fresh.json 0 -
	fail_reads 100 "get secret $name"
	rotate_args=(--timeout-seconds 5)
	run_rotate server expand-trust server-routine-v2
	expect_unread "secret-unread $name" "Secret $namespace/$name"
	expect_attempts "secret-unread $name" 0 0
	stage secret-recovers root-fresh.json 0 -
	fail_reads 2 "get secret $name"
	run_rotate server expand-trust server-routine-v2
	expect_rc "secret-recovers $name" 0
	expect_server_trust_expanded "secret-recovers $name"
done

note "rotate: an answer that is not the Secret is a failed read"
unusable_secrets "$root_name-controller-tls-v2"
for answer in "${unusable[@]}"; do
	stage secret-unusable root-fresh.json 0 -
	fail_reads 1 "get secret $root_name-controller-tls-v2"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_rotate server expand-trust server-routine-v2
	expect_rc "secret-unusable '$answer'" 0
	expect_server_trust_expanded "secret-unusable '$answer'"
done

note "rotate: a Secret that does not exist is reported at once"
for name in "$root_name-controller-tls-v2" "$root_name-controller-server-ca-v2"; do
	stage secret-absent root-fresh.json 0 -
	rm "$state/secrets/$name.json"
	run_rotate server expand-trust server-routine-v2
	expect_rc "secret-absent $name" 1
	expect_attempts "secret-absent $name" 0 0
	expect_last "secret-absent $name" "Secret $namespace/$name does not exist"
	expect_reads "secret-absent $name" 1 "get secret $name"
done

note "rotate: a root that cannot be read stops the phase before the patch"
stage root-unread root-fresh.json 0 -
fail_reads 100 "$root_read"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread root-unread "KubeNeuron $root_name"
expect_attempts root-unread 0 0

note "rotate: a failed read of the root is repeated, before the patch and after it"
for after in 0 1 2; do
	stage "root-recovers-$after" root-fresh.json 0 -
	fail_reads 2 "$root_read"
	printf '%s\n' "$after" >"$state/failing_reads_after"
	run_rotate server expand-trust server-routine-v2
	expect_rc "root-recovers-$after" 0
	expect_attempts "root-recovers-$after" 1 1
	expect_server_trust_expanded "root-recovers-$after"
done

note "rotate: an answer that is not the root is a failed read"
for answer in "${unusable_roots[@]}"; do
	stage root-unusable root-fresh.json 0 -
	fail_reads 1 "$root_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_rotate server expand-trust server-routine-v2
	expect_rc "root-unusable '$answer'" 0
	expect_server_trust_expanded "root-unusable '$answer'"
done

note "rotate: a root that does not exist is reported at once"
stage root-absent root-fresh.json 0 -
rm "$state/root.json"
run_rotate server expand-trust server-routine-v2
expect_rc root-absent 1
expect_attempts root-absent 0 0
expect_last root-absent "KubeNeuron $root_name does not exist"
expect_reads root-absent 1 "$root_read"

note "rotate: a failed read of the root after a conflict is repeated, and stops the phase without a second patch when it keeps failing"
stage conflict-read-recovers root-fresh.json 1 '.status.heartbeat = 1'
fail_reads 2 "$root_read"
printf '2\n' >"$state/failing_reads_after"
run_rotate server expand-trust server-routine-v2
expect_rc conflict-read-recovers 0
expect_attempts conflict-read-recovers 2 1
stage conflict-read-fails root-fresh.json 1 '.status.heartbeat = 1'
fail_reads 100 "$root_read"
printf '2\n' >"$state/failing_reads_after"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread conflict-read-fails "KubeNeuron $root_name"
expect_attempts conflict-read-fails 1 0
expect_server_untouched conflict-read-fails

note "rotate: a root that cannot be read after the rollout does not complete the phase"
stage final-read-fails root-fresh.json 0 -
fail_reads 100 "$root_read"
printf '2\n' >"$state/failing_reads_after"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread final-read-fails "KubeNeuron $root_name"
expect_attempts final-read-fails 1 1

# stage_activate stages a root at TrustExpanded, ready for activate-leaf, whose
# only waits are the controller and the acknowledgments of the agents.
stage_activate() {
	stage "$1" root-fresh.json 0 -
	$JQ_BIN --argjson plan "$server_expand_annotations" --arg name "$root_name" '
	  .metadata.annotations += $plan
	  | .spec.tls.serverCASecretRef = {name:($name+"-controller-server-ca-overlap-v2")}' \
		"$fixture/root-fresh.json" >"$state/root.json"
}

note "rotate: a Secret of the recorded plan that cannot be read is not reported as replaced"
stage_activate bound-secret-unread
fail_reads 100 "get secret $root_name-controller-server-ca-overlap-v2"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread bound-secret-unread "Secret $namespace/$root_name-controller-server-ca-overlap-v2"
expect_attempts bound-secret-unread 0 0
expect_no_out bound-secret-unread stderr 'UID changed'

note "rotate: the controller Pods that cannot be read stop the phase"
stage_activate controller-pods-unread
fail_reads 100 "$controller_pods_read"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_unread controller-pods-unread "the controller Pods in namespace $namespace"
expect_no_out controller-pods-unread stdout 'every managed agent completed'

note "rotate: a failed read of the controller Pods is repeated"
stage_activate controller-pods-recover
fail_reads 2 "$controller_pods_read"
run_rotate server activate-leaf server-routine-v2
expect_rc controller-pods-recover 0
expect_out controller-pods-recover stdout 'every managed agent completed a durable registration heartbeat'
for answer in "${unusable_lists[@]}"; do
	stage_activate controller-pods-unusable
	fail_reads 1 "$controller_pods_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_rotate server activate-leaf server-routine-v2
	expect_rc "controller-pods-unusable '$answer'" 0
	expect_out "controller-pods-unusable '$answer'" stdout 'every managed agent completed a durable registration heartbeat'
done

note "rotate: a rollout that kubectl cannot follow is read from the workload"
stage rollout-status-lost root-client-leaf-activated.json 0 -
fail_reads 100 "rollout status daemonset/$root_name-agent"
run_rotate client rollback-leaf client-routine-v2
expect_rc rollout-status-lost 0

note "rotate: a rollout that can be neither followed nor read is reported as a failed read"
stage rollout-read-fails root-client-leaf-activated.json 0 -
fail_reads 100 "get daemonset $root_name-agent" "rollout status daemonset/$root_name-agent"
printf '1\n' >"$state/failing_reads_after"
rotate_args=(--timeout-seconds 5)
run_rotate client rollback-leaf client-routine-v2
expect_unread rollout-read-fails "daemonset/$namespace/$root_name-agent"

note "rotate: a rollout that finishes within the time limit is waited for"
stage rollout-finishes root-client-leaf-activated.json 0 -
open_rollout 2 "daemonset/$root_name-agent"
run_rotate client rollback-leaf client-routine-v2
expect_rc rollout-finishes 0
[[ $(grep -cF "rollout status daemonset/$root_name-agent" "$state/calls.log") -eq 2 ]] ||
	bad "rollout-finishes: the rollout was not asked for again"

note "rotate: a rollout that does not finish is reported with the rollback advice"
stage rollout-open root-client-leaf-activated.json 0 -
open_rollout 100 "daemonset/$root_name-agent"
rotate_args=(--timeout-seconds 5)
run_rotate client rollback-leaf client-routine-v2
expect_rc rollout-open 1
expect_out rollout-open stderr 'error: timed out waiting for the condition'
expect_out rollout-open stderr "daemonset/$namespace/$root_name-agent did not complete its rollout; run the matching rollback phase"

note "rotate: a controller rollout past its progress deadline is reported at once"
stage_activate rollout-stuck
open_rollout 100 "deployment/$root_name-controller"
: >"$state/rollout_stuck"
run_rotate server activate-leaf server-routine-v2
expect_rc rollout-stuck 1
expect_out rollout-stuck stderr "deployment/$namespace/$root_name-controller did not complete its rollout; run the matching rollback phase"
[[ $(grep -cF "rollout status deployment/$root_name-controller" "$state/calls.log") -eq 1 ]] ||
	bad "rollout-stuck: the rollout was asked for again"

note "rotate: a second agent DaemonSet whose rollout does not finish stops the phase"
stage variant-open root-fresh.json 0 -
: >"$state/journal_variant"
open_rollout 100 "daemonset/$root_name-agent-journal"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_rc variant-open 1
expect_out variant-open stderr "daemonset/$namespace/$root_name-agent-journal did not complete its rollout; run the matching rollback phase"

note "rotate: a failed list of the agent DaemonSets does not hide one on the old server CA"
stage variant-list-recovers root-fresh.json 0 -
printf '%s\n' "$root_name-controller-server-ca" >"$state/journal_variant"
printf '2\n' >"$state/variant_lists_remaining"
fail_reads 1 "$agents_read"
run_rotate server expand-trust server-routine-v2
expect_rc variant-list-recovers 0
[[ $(cat "$state/variant_lists_remaining") -eq 0 ]] ||
	bad "variant-list-recovers: the DaemonSet on the old server CA was not waited for"

note "rotate: an answer that is not a list of DaemonSets does not hide one on the old server CA"
for answer in "${unusable_lists[@]}"; do
	stage variant-list-unusable root-fresh.json 0 -
	printf '%s\n' "$root_name-controller-server-ca" >"$state/journal_variant"
	printf '2\n' >"$state/variant_lists_remaining"
	fail_reads 1 "$agents_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_rotate server expand-trust server-routine-v2
	expect_rc "variant-list-unusable '$answer'" 0
	[[ $(cat "$state/variant_lists_remaining") -eq 0 ]] ||
		bad "variant-list-unusable '$answer': the DaemonSet on the old server CA was not waited for"
done

note "rotate: an agent DaemonSet on the old server CA stops the phase at the time limit"
stage variant-old root-fresh.json 0 -
printf '%s\n' "$root_name-controller-server-ca" >"$state/journal_variant"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_rc variant-old 1
expect_out variant-old stderr "daemonset/$namespace/$root_name-agent-journal did not reconcile TLS field serverCASecretRef"

note "rotate: an agent DaemonSet that is being deleted is not waited for"
stage variant-deleted root-fresh.json 0 -
printf '%s\n' "$root_name-controller-server-ca" >"$state/journal_variant"
: >"$state/variant_deleted"
run_rotate server expand-trust server-routine-v2
expect_rc variant-deleted 0

note "rotate: a list of the agent DaemonSets that keeps failing stops the phase"
stage variant-list-fails root-fresh.json 0 -
fail_reads 100 "$agents_read"
rotate_args=(--timeout-seconds 5)
run_rotate server expand-trust server-routine-v2
expect_unread variant-list-fails "the agent DaemonSets in namespace $namespace"

note "rotate: a second agent DaemonSet on the new server CA has its rollout waited for"
stage variant-current root-fresh.json 0 -
: >"$state/journal_variant"
run_rotate server expand-trust server-routine-v2
expect_rc variant-current 0
grep -qF "rollout status daemonset/$root_name-agent-journal" "$state/calls.log" ||
	bad "variant-current: the rollout of the second agent DaemonSet was not waited for"

note "rotate: an agent DaemonSet that the operator removes during the wait is not waited for"
stage variant-removed root-fresh.json 0 -
printf '%s\n' "$root_name-controller-server-ca" >"$state/journal_variant"
printf '1\n' >"$state/variant_lists_remaining"
run_rotate server expand-trust server-routine-v2
expect_rc variant-removed 0

note "rotate: failed reads of the agents are not an installation without agents"
stage_activate agents-unread
fail_reads 100 "$agents_read" "$agent_pods_read"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_rc agents-unread 1
expect_out agents-unread stderr 'could not read a current acknowledgment sequence from every managed agent'
expect_no_out agents-unread stdout 'every managed agent completed'
expect_no_out agents-unread stdout 'no agent Pods are expected'

note "rotate: reads of the agent Pods that fail after the first acknowledgments stop the phase"
stage_activate agent-pods-unread
fail_reads 100 "$agent_pods_read"
printf '1\n' >"$state/failing_reads_after"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_unread agent-pods-unread "the agent Pods in namespace $namespace"

note "rotate: reads of the agent Pods that fail after the first acknowledgments are repeated"
stage_activate agent-pods-recover
fail_reads 2 "$agent_pods_read"
printf '1\n' >"$state/failing_reads_after"
run_rotate server activate-leaf server-routine-v2
expect_rc agent-pods-recover 0
expect_out agent-pods-recover stdout 'every managed agent completed a durable registration heartbeat'

note "rotate: a heartbeat whose read failed is not used, whatever the read printed"
stage_activate heartbeat-fails
fail_reads 100 "$heartbeat_read"
: >"$state/failing_read_answered"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_rc heartbeat-fails 1
expect_out heartbeat-fails stderr 'could not read a current acknowledgment sequence from every managed agent'
expect_no_out heartbeat-fails stdout 'every managed agent completed'

note "rotate: a later heartbeat whose read failed is not used either"
stage_activate later-heartbeat-fails
fail_reads 100 "$heartbeat_read"
printf '1\n' >"$state/failing_reads_after"
: >"$state/failing_read_answered"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_rc later-heartbeat-fails 1
expect_out later-heartbeat-fails stderr 'not every managed agent showed a later registration acknowledgment within 5s after controller replacement'
expect_no_out later-heartbeat-fails stdout 'every managed agent completed'

note "rotate: no heartbeat is confirmed when the agents to read cannot be listed"
for after in 0 1; do
	stage_activate "rows-fail-$after"
	fail_rows 1000 "$after"
	rotate_args=(--timeout-seconds 5)
	run_rotate server activate-leaf server-routine-v2 JQ_BIN="$work/rows-jq" REAL_JQ="$(command -v "$JQ_BIN")"
	expect_rc "rows-fail-$after" 1
	expect_no_out "rows-fail-$after" stdout 'every managed agent completed'
	[[ $(cat "$state/acks" 2>/dev/null || echo 0) -eq $after ]] ||
		bad "rows-fail-$after: the number of heartbeats read is not $after"
	stage_activate "rows-recover-$after"
	fail_rows 1 "$after"
	run_rotate server activate-leaf server-routine-v2 JQ_BIN="$work/rows-jq" REAL_JQ="$(command -v "$JQ_BIN")"
	expect_rc "rows-recover-$after" 0
	expect_out "rows-recover-$after" stdout 'every managed agent completed a durable registration heartbeat'
	[[ $(cat "$state/acks") -eq 2 ]] || bad "rows-recover-$after: the number of heartbeats read is not 2"
done

note "rotate: failed reads of the agents that recover end in fresh acknowledgments"
stage_activate agents-read-recovers
fail_reads 3 "$agents_read" "$agent_pods_read"
run_rotate server activate-leaf server-routine-v2
expect_rc agents-read-recovers 0
expect_out agents-read-recovers stdout 'every managed agent completed a durable registration heartbeat'

note "rotate: activate-leaf says that an installation without agents has no heartbeat to check"
stage_activate no-agents
: >"$state/no_agents"
run_rotate server activate-leaf server-routine-v2
expect_rc no-agents 0
expect_out no-agents stdout "no agent Pods are expected in namespace $namespace, so no registration heartbeat was checked"
expect_out no-agents stdout 'the single Recreate controller caused a real ingress outage; an operator-chosen soak interval still precedes trust retirement'
expect_no_out no-agents stdout 'every managed agent completed'
expect_no_out no-agents stdout 'acknowledgments were verified'
[[ $(grep -cF "$agent_pods_read" "$state/calls.log") -eq 1 ]] ||
	bad "no-agents: the phase waited for agents that are not expected"

note "rotate: an outdated count of agents is not an installation without agents"
stage_activate agents-unobserved
: >"$state/no_agents"
printf '1\n' >"$state/agents_unobserved"
run_rotate server activate-leaf server-routine-v2
expect_rc agents-unobserved 0
[[ $(grep -cF "$agent_pods_read" "$state/calls.log") -eq 2 ]] ||
	bad "agents-unobserved: the agent DaemonSet was not read again"

note "rotate: an agent Pod that is still there is not an installation without agents"
stage_activate agent-pod-left
: >"$state/no_agents"
printf '1\n' >"$state/agent_pods_left"
run_rotate server activate-leaf server-routine-v2
expect_rc agent-pod-left 0
[[ $(grep -cF "$agent_pods_read" "$state/calls.log") -eq 2 ]] ||
	bad "agent-pod-left: the agent Pods were not read again"

note "rotate: an installation whose agent DaemonSet is missing does not complete activate-leaf"
stage_activate no-agent-daemonsets
: >"$state/no_agent_daemonsets"
rotate_args=(--timeout-seconds 5)
run_rotate server activate-leaf server-routine-v2
expect_rc no-agent-daemonsets 1
expect_no_out no-agent-daemonsets stdout 'no agent Pods are expected'
expect_out no-agent-daemonsets stderr 'could not read a current acknowledgment sequence from every managed agent'

note "rotate: moving a CA reference from another key to ca.crt removes the old key"
stage ca-key-move root-fresh.json 0 -
$JQ_BIN '.data = {"bundle.pem": .data["ca.crt"]}' "$fixture/secrets/$root_name-controller-server-ca.json" \
	>"$state/secrets/$root_name-controller-server-ca.json"
$JQ_BIN --arg name "$root_name" '.spec.tls.serverCASecretRef = {name:($name+"-controller-server-ca"), key:"bundle.pem"}' \
	"$fixture/root-fresh.json" >"$state/root.json"
rotate_args=(--from-ca-key bundle.pem)
run_rotate server expand-trust server-routine-v2
expect_rc ca-key-move 0
expect_attempts ca-key-move 1 1
[[ $(root_field '.spec.tls.serverCASecretRef | keys | join(",")') == name ]] ||
	bad "ca-key-move: the root kept a key on the overlap CA reference: $(root_field '.spec.tls.serverCASecretRef')"
[[ $($JQ_BIN -c '.spec.tls.serverCASecretRef' "$state/patch.log") == '{"name":"integration-smoke-controller-server-ca-overlap-v2","key":null}' ]] ||
	bad "ca-key-move: the patch did not remove the key: $($JQ_BIN -c '.spec.tls.serverCASecretRef' "$state/patch.log")"

note "rotate: a resume of a recorded phase refuses a referenced Secret that was replaced under the same name"
stage resume-uid root-fresh.json 0 -
$JQ_BIN --argjson plan "$server_expand_annotations" --arg name "$root_name" '
  .metadata.annotations += $plan
  | .spec.tls.serverCASecretRef = {name:($name+"-controller-server-ca-overlap-v2")}' \
	"$fixture/root-fresh.json" >"$state/root.json"
$JQ_BIN '.metadata.uid = "uid-replaced-overlap"' "$fixture/secrets/$root_name-controller-server-ca-overlap-v2.json" \
	>"$state/secrets/$root_name-controller-server-ca-overlap-v2.json"
run_rotate server expand-trust server-routine-v2
expect_rc resume-uid 1
expect_attempts resume-uid 0 0
expect_out resume-uid stderr 'overlap CA Secret UID changed from uid-overlap-server-ca to uid-replaced-overlap'

# --- tls-rotate.sh: a rollback phase does not wait for Ready -----------------
note "rotate: rollback-leaf on an unready root retries a status-race conflict without waiting for Ready"
stage rollback-race root-client-leaf-activated.json 1 '.status.conditions[0].message = "still failing"'
run_rotate client rollback-leaf client-routine-v2
expect_rc rollback-race 0
expect_attempts rollback-race 2 1
expect_out rollback-race stdout 'recorded phase LeafRolledBack at generation 4 after 1 conflict retry'
[[ $(root_field '.spec.tls.clientSecretRef.name') == "$root_name-agent-tls" ]] ||
	bad "rollback-race: root did not return to the old client leaf"
[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-rotation-phase"]') == LeafRolledBack ]] ||
	bad "rollback-race: root did not record LeafRolledBack"

note "rotate: rollback-leaf refuses when the active transaction changed hands during the race"
stage rollback-foreign root-client-leaf-activated.json 1 '.metadata.annotations["kubeneuron.io/tls-rotation-id"] = "client-routine-v3"'
run_rotate client rollback-leaf client-routine-v2
expect_rc rollback-foreign 1
expect_attempts rollback-foreign 1 0
expect_out rollback-foreign stderr 'annotation kubeneuron.io/tls-rotation-id: validated "client-routine-v2", now "client-routine-v3"'
[[ $(root_field '.spec.tls.clientSecretRef.name') == "$root_name-agent-tls-v2" ]] ||
	bad "rollback-foreign: the refusal still rolled the leaf back"

# --- tls-emergency-recover.sh ------------------------------------------------
# The openssl of macOS (LibreSSL 3.3.6): -help is an unknown option that prints
# the usage, exit 1, and the usage has no verify -verify_hostname and no x509
# -ext, only x509 -extensions and -extfile. The kubectl beside it only records
# that it was called.
libressl="$work/libressl"
mkdir -p "$libressl"
cat >"$libressl/openssl" <<'FAKE'
#!/usr/bin/env bash
case $1 in
version) echo 'LibreSSL 3.3.6' ;;
verify)
	printf 'usage: verify [-CAfile file] [-CApath directory] [-check_ss_sig]\n    [-purpose purpose] [-x509_strict] [cert1 cert2 ...]\n' >&2
	exit 1
	;;
x509)
	printf 'unknown option -help\nusage: x509 [-C] [-CA file] [-checkend arg]\n -extensions section\n -extfile file      Configuration file with X509V3 extensions to add\n' >&2
	exit 1
	;;
*)
	echo "fake openssl: unexpected invocation: $*" >&2
	exit 2
	;;
esac
FAKE
cat >"$libressl/kubectl" <<'FAKE'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${FAKE_STATE:?}/kubectl.calls"
exit 1
FAKE
chmod +x "$libressl/openssl" "$libressl/kubectl"

note "emergency: an openssl without verify -verify_hostname and x509 -ext is named before anything is read"
stage emergency-libressl root-unready.json 0 -
run_emergency PATH="$libressl:$fakebin:$PATH"
expect_rc emergency-libressl 1
expect_attempts emergency-libressl 0 0
expect_out emergency-libressl stderr 'the certificate checks need OpenSSL 1.1.1 or later (openssl verify -verify_hostname and openssl x509 -ext), which LibreSSL 3.3.6 lacks; put OpenSSL first on PATH'
[[ ! -e $state/kubectl.calls ]] ||
	bad "emergency-libressl: kubectl ran before the openssl check: $(tr '\n' ' ' <"$state/kubectl.calls")"

note "emergency: a Ready root is refused before any patch"
stage emergency-ready-root root-fresh.json 0 -
run_emergency
expect_rc emergency-ready-root 1
expect_attempts emergency-ready-root 0 0
expect_out emergency-ready-root stderr 'is currently Ready; routine rotation is required instead of emergency recovery'

# stage_recorded <label> [jq filter] stages a root on which emergency-v2 is
# recorded, as after a run that stopped while it waited for a workload.
stage_recorded() {
	stage "$1" root-unready.json 0 -
	$JQ_BIN --argjson recorded "$emergency_annotations" --arg name "$root_name" '
	  .metadata.annotations += $recorded
	  | .spec.tls.serverSecretRef = {name:($name+"-controller-tls-emergency-v2")}
	  | .spec.tls.clientSecretRef = {name:($name+"-agent-tls-emergency-v2")}
	  | .status.conditions[0] |= (.status = "True" | .reason = "RuntimeAvailable")
	  | '"${2:-.}" "$fixture/root-unready.json" >"$state/root.json"
}

note "emergency: a second run with the recorded recovery id completes the recovery without a patch"
stage_recorded emergency-resume
printf '1\n' >"$state/unready_gets"
run_emergency
expect_rc emergency-resume 0
expect_attempts emergency-resume 0 0
expect_out emergency-resume stdout 'emergency recovery emergency-v2 is already recorded; verifying rollout and readiness'
expect_out emergency-resume stdout "KubeNeuron $root_name is Ready"

note "emergency: a second run with the recorded recovery id also verifies a root that is Ready by then"
stage_recorded emergency-resume-ready
run_emergency
expect_rc emergency-resume-ready 0
expect_attempts emergency-resume-ready 0 0
expect_out emergency-resume-ready stdout "KubeNeuron $root_name is Ready"

note "emergency: the recorded recovery id with a replaced candidate is refused"
stage_recorded emergency-resume-other-plan '.metadata.annotations["kubeneuron.io/tls-emergency-recovery-client-leaf-uid"] = "uid-other"'
run_emergency
expect_rc emergency-resume-other-plan 1
expect_attempts emergency-resume-other-plan 0 0
expect_out emergency-resume-other-plan stderr 'recorded emergency client leaf plan does not match this candidate'

note "emergency: the recorded recovery id is refused when the root no longer refers to its leaves"
stage_recorded emergency-resume-moved '.spec.tls.clientSecretRef = {name:($name+"-agent-tls")}'
run_emergency
expect_rc emergency-resume-moved 1
expect_attempts emergency-resume-moved 0 0
expect_out emergency-resume-moved stderr 'recorded emergency recovery does not match current leaf references'

note "emergency: current leaves are refused as candidates of another recovery"
stage_recorded emergency-current-leaf '.metadata.annotations["kubeneuron.io/tls-emergency-recovery-id"] = "emergency-v1"'
run_emergency
expect_rc emergency-current-leaf 1
expect_attempts emergency-current-leaf 0 0
expect_out emergency-current-leaf stderr 'server candidate is already the current leaf'

note "emergency: baseline without a conflict patches once"
stage emergency-baseline root-unready.json 0 -
run_emergency
expect_rc emergency-baseline 0
expect_attempts emergency-baseline 1 1
[[ $(root_field '.spec.tls.serverSecretRef.name') == "$root_name-controller-tls-emergency-v2" ]] ||
	bad "emergency-baseline: server leaf was not replaced"
[[ $(root_field '.metadata.annotations["kubeneuron.io/tls-emergency-recovery-previous-client-leaf"]') == "$root_name-agent-tls" ]] ||
	bad "emergency-baseline: previous client leaf was not recorded"

note "emergency: a failed list of the agent DaemonSets that keeps failing stops the recovery"
stage emergency-list-fails root-unready.json 0 -
fail_reads 100 "$agents_read"
emergency_timeout=5
run_emergency
emergency_timeout=20
expect_unread emergency-list-fails "the agent DaemonSets in namespace $namespace"
expect_attempts emergency-list-fails 1 1
rm "$state/failing_reads"
run_emergency
expect_rc emergency-list-fails 0
expect_attempts emergency-list-fails 1 1

note "emergency: an answer that is not a list of DaemonSets does not hide one of them"
for answer in "${unusable_lists[@]}"; do
	stage emergency-list-unusable root-unready.json 0 -
	: >"$state/journal_variant"
	fail_reads 1 "$agents_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_emergency
	expect_rc "emergency-list-unusable '$answer'" 0
	grep -qF "rollout status daemonset/$root_name-agent-journal" "$state/calls.log" ||
		bad "emergency-list-unusable '$answer': the rollout of the second agent DaemonSet was not waited for"
done

note "emergency: an agent DaemonSet that is being deleted is not waited for"
stage emergency-variant-deleted root-unready.json 0 -
: >"$state/journal_variant"
: >"$state/variant_deleted"
run_emergency
expect_rc emergency-variant-deleted 0
if grep -qF "daemonset/$root_name-agent-journal" "$state/calls.log"; then
	bad "emergency-variant-deleted: the DaemonSet that is being deleted was waited for"
fi

note "emergency: a Secret that cannot be read stops the recovery before the patch and is not reported as absent"
stage emergency-secret-unread root-unready.json 0 -
fail_reads 100 "get secret $root_name-agent-tls-emergency-v2"
emergency_timeout=5
run_emergency
expect_unread emergency-secret-unread "candidate Secret $namespace/$root_name-agent-tls-emergency-v2"
expect_out emergency-secret-unread stderr 'so this run has written nothing; '
expect_attempts emergency-secret-unread 0 0
stage emergency-data-unread root-unready.json 0 -
fail_reads 100 "get secret $root_name-controller-tls-emergency-v2"
printf '1\n' >"$state/failing_reads_after"
run_emergency
expect_unread emergency-data-unread "Secret $namespace/$root_name-controller-tls-emergency-v2"
expect_out emergency-data-unread stderr 'so this run has written nothing; '
expect_attempts emergency-data-unread 0 0
stage_recorded emergency-resume-unread
fail_reads 100 "get secret $root_name-agent-tls-emergency-v2"
run_emergency
expect_unread emergency-resume-unread "candidate Secret $namespace/$root_name-agent-tls-emergency-v2"
expect_out emergency-resume-unread stderr 'so this run has written nothing; '
emergency_timeout=20

note "emergency: a failed read of a Secret is repeated"
for after in 0 1; do
	stage "emergency-secret-recovers-$after" root-unready.json 0 -
	fail_reads 2 "get secret $root_name-controller-tls-emergency-v2"
	printf '%s\n' "$after" >"$state/failing_reads_after"
	run_emergency
	expect_rc "emergency-secret-recovers-$after" 0
	expect_attempts "emergency-secret-recovers-$after" 1 1
done
unusable_secrets "$root_name-controller-tls-emergency-v2"
for answer in "${unusable[@]}"; do
	stage emergency-secret-unusable root-unready.json 0 -
	fail_reads 1 "get secret $root_name-controller-tls-emergency-v2"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_emergency
	expect_rc "emergency-secret-unusable '$answer'" 0
	expect_attempts "emergency-secret-unusable '$answer'" 1 1
done

note "emergency: a Secret that does not exist is reported at once"
stage emergency-secret-absent root-unready.json 0 -
rm "$state/secrets/$root_name-agent-tls-emergency-v2.json"
run_emergency
expect_rc emergency-secret-absent 1
expect_attempts emergency-secret-absent 0 0
expect_last emergency-secret-absent "candidate Secret $namespace/$root_name-agent-tls-emergency-v2 does not exist"
expect_reads emergency-secret-absent 1 "get secret $root_name-agent-tls-emergency-v2"
stage emergency-ca-absent root-unready.json 0 -
rm "$state/secrets/$root_name-agent-client-ca.json"
run_emergency
expect_rc emergency-ca-absent 1
expect_attempts emergency-ca-absent 0 0
expect_last emergency-ca-absent "Secret $namespace/$root_name-agent-client-ca does not exist"
expect_reads emergency-ca-absent 1 "get secret $root_name-agent-client-ca"

note "emergency: a root that cannot be read stops the recovery, and the line says whether the recovery is recorded"
emergency_timeout=5
stage emergency-root-unread root-unready.json 0 -
fail_reads 100 "$root_read"
run_emergency
expect_unread emergency-root-unread "KubeNeuron $root_name"
expect_out emergency-root-unread stderr 'so this run has written nothing; '
expect_attempts emergency-root-unread 0 0
stage emergency-conflict-read-fails root-unready.json 1 '.status.heartbeat = 1'
fail_reads 100 "$root_read"
printf '1\n' >"$state/failing_reads_after"
run_emergency
expect_unread emergency-conflict-read-fails "KubeNeuron $root_name"
expect_out emergency-conflict-read-fails stderr 'so this run has written nothing; '
expect_attempts emergency-conflict-read-fails 1 0
stage emergency-final-read-fails root-unready.json 0 -
fail_reads 100 "$root_read"
printf '1\n' >"$state/failing_reads_after"
run_emergency
expect_unread emergency-final-read-fails "KubeNeuron $root_name"
expect_out emergency-final-read-fails stderr 'so the recovery is recorded but not verified; '
expect_no_out emergency-final-read-fails stdout 'is Ready'
expect_attempts emergency-final-read-fails 1 1
emergency_timeout=20

note "emergency: a failed read of the root is repeated"
for after in 0 1; do
	stage "emergency-root-recovers-$after" root-unready.json 0 -
	fail_reads 2 "$root_read"
	printf '%s\n' "$after" >"$state/failing_reads_after"
	run_emergency
	expect_rc "emergency-root-recovers-$after" 0
	expect_attempts "emergency-root-recovers-$after" 1 1
done
stage emergency-conflict-read-recovers root-unready.json 1 '.status.heartbeat = 1'
fail_reads 2 "$root_read"
printf '1\n' >"$state/failing_reads_after"
run_emergency
expect_rc emergency-conflict-read-recovers 0
expect_attempts emergency-conflict-read-recovers 2 1
for answer in "${unusable_roots[@]}"; do
	stage emergency-root-unusable root-unready.json 0 -
	fail_reads 1 "$root_read"
	printf '%s' "$answer" >"$state/failing_read_text"
	run_emergency
	expect_rc "emergency-root-unusable '$answer'" 0
	expect_attempts "emergency-root-unusable '$answer'" 1 1
done

note "emergency: a root that does not exist is reported at once"
stage emergency-root-absent root-unready.json 0 -
rm "$state/root.json"
run_emergency
expect_rc emergency-root-absent 1
expect_attempts emergency-root-absent 0 0
expect_last emergency-root-absent "KubeNeuron $root_name does not exist"
expect_reads emergency-root-absent 1 "$root_read"

note "emergency: a failed read of a workload is repeated"
stage emergency-read-recovers root-unready.json 0 -
fail_reads 2 "$controller_read"
run_emergency
expect_rc emergency-read-recovers 0

note "emergency: a workload that cannot be read is reported as a failed read, whatever the read printed"
stage emergency-read-fails root-unready.json 0 -
fail_reads 100 "$controller_read"
: >"$state/failing_read_answered"
emergency_timeout=5
run_emergency
emergency_timeout=20
expect_unread emergency-read-fails "deployment/$namespace/$root_name-controller"

note "emergency: a rollout that can be neither followed nor read is reported as a failed read"
stage emergency-rollout-read-fails root-unready.json 0 -
fail_reads 100 "get daemonset $root_name-agent" "rollout status daemonset/$root_name-agent"
printf '1\n' >"$state/failing_reads_after"
emergency_timeout=5
run_emergency
emergency_timeout=20
expect_unread emergency-rollout-read-fails "daemonset/$namespace/$root_name-agent"

note "emergency: an answer that is not the workload does not complete its rollout"
for answer in "${unusable_workloads[@]}"; do
	stage emergency-rollout-unusable root-unready.json 0 -
	fail_reads 100 "$controller_read"
	printf '1\n' >"$state/failing_reads_after"
	printf '%s' "$answer" >"$state/failing_read_text"
	open_rollout 100 "deployment/$root_name-controller"
	emergency_timeout=1
	run_emergency
	emergency_timeout=20
	expect_rc "emergency-rollout-unusable '$answer'" 1
	expect_out "emergency-rollout-unusable '$answer'" stderr "the last read of deployment/$namespace/$root_name-controller failed"
done

note "emergency: a rollout that kubectl cannot follow is read from the workload"
stage emergency-rollout-lost root-unready.json 0 -
fail_reads 100 "rollout status deployment/$root_name-controller"
run_emergency
expect_rc emergency-rollout-lost 0

note "emergency: a rollout that finishes within the time limit is waited for"
stage emergency-rollout-finishes root-unready.json 0 -
open_rollout 2 "deployment/$root_name-controller"
run_emergency
expect_rc emergency-rollout-finishes 0
[[ $(grep -cF "rollout status deployment/$root_name-controller" "$state/calls.log") -eq 2 ]] ||
	bad "emergency-rollout-finishes: the rollout was not asked for again"

note "emergency: a controller rollout past its progress deadline is reported at once"
stage emergency-rollout-stuck root-unready.json 0 -
open_rollout 100 "deployment/$root_name-controller"
: >"$state/rollout_stuck"
run_emergency
expect_rc emergency-rollout-stuck 1
expect_out emergency-rollout-stuck stderr "deployment/$namespace/$root_name-controller did not complete emergency leaf rollout"
[[ $(grep -cF "rollout status deployment/$root_name-controller" "$state/calls.log") -eq 1 ]] ||
	bad "emergency-rollout-stuck: the rollout was asked for again"

note "emergency: a rollout that does not finish is reported as such"
stage emergency-rollout-open root-unready.json 0 -
open_rollout 100 "deployment/$root_name-controller"
emergency_timeout=5
run_emergency
emergency_timeout=20
expect_rc emergency-rollout-open 1
expect_out emergency-rollout-open stderr 'error: timed out waiting for the condition'
expect_out emergency-rollout-open stderr "deployment/$namespace/$root_name-controller did not complete emergency leaf rollout"

note "emergency: a failed list of the agent DaemonSets that recovers is repeated"
stage emergency-list-recovers root-unready.json 0 -
: >"$state/journal_variant"
fail_reads 1 "$agents_read"
run_emergency
expect_rc emergency-list-recovers 0
grep -qF "rollout status daemonset/$root_name-agent-journal" "$state/calls.log" ||
	bad "emergency-list-recovers: the rollout of the second agent DaemonSet was not waited for"

note "emergency: a status-only write wins the race, the retry succeeds"
stage emergency-status-race root-unready.json 1 '.status.conditions[0].message = "leaf expired (rechecked)"'
run_emergency
expect_rc emergency-status-race 0
expect_attempts emergency-status-race 2 1
expect_out emergency-status-race stdout 'emergency patch conflicted at resourceVersion 100 (retry 1 of 5)'
expect_out emergency-status-race stdout 'still unready with unchanged TLS references and transaction annotations; retrying'
expect_out emergency-status-race stdout 'recorded at root generation 4 after 1 conflict retry'
[[ $($JQ_BIN -r '.metadata.resourceVersion' "$state/patch.log" | paste -sd, -) == "100,101" ]] ||
	bad "emergency-status-race: patch attempts did not carry resourceVersions 100 then 101"
[[ $(root_field '.spec.tls.clientSecretRef.name') == "$root_name-agent-tls-emergency-v2" ]] ||
	bad "emergency-status-race: client leaf was not replaced"

note "emergency: a root that became Ready during the race is refused"
stage emergency-became-ready root-unready.json 1 '.status.conditions[0] |= (.status = "True" | .reason = "RuntimeAvailable")'
run_emergency
expect_rc emergency-became-ready 1
expect_attempts emergency-became-ready 1 0
expect_out emergency-became-ready stderr 'became Ready at the validated generation; emergency recovery no longer applies'
[[ $(root_field '.spec.tls.serverSecretRef.name') == "$root_name-controller-tls" ]] ||
	bad "emergency-became-ready: the refusal still replaced the server leaf"

note "emergency: a routine rotation that started during the race is refused"
stage emergency-routine-started root-unready.json 1 '.metadata.annotations += {"kubeneuron.io/tls-rotation-id":"server-routine-v3","kubeneuron.io/tls-rotation-direction":"server","kubeneuron.io/tls-rotation-phase":"TrustExpanded"}'
run_emergency
expect_rc emergency-routine-started 1
expect_attempts emergency-routine-started 1 0
expect_out emergency-routine-started stderr 'annotation kubeneuron.io/tls-rotation-id: validated null, now "server-routine-v3"'
expect_out emergency-routine-started stderr 'nothing was written, rerun so the current root is validated'

note "emergency: a different recovery id that won the race is refused, not adopted"
stage emergency-other-id root-unready.json 1 "$(printf '.metadata.annotations += (%s | .["kubeneuron.io/tls-emergency-recovery-id"] = "emergency-v3") | .spec.tls.serverSecretRef = {name: "%s"} | .spec.tls.clientSecretRef = {name: "%s"} | .metadata.generation += 1' "$emergency_annotations" "$root_name-controller-tls-emergency-v2" "$root_name-agent-tls-emergency-v2")"
run_emergency
expect_rc emergency-other-id 1
expect_attempts emergency-other-id 1 0
expect_out emergency-other-id stderr 'annotation kubeneuron.io/tls-emergency-recovery-id: validated null, now "emergency-v3"'

note "emergency: a concurrent identical invocation that already recorded the recovery is accepted without a second write"
stage emergency-already-applied root-unready.json 1 "$(printf '.metadata.annotations += %s | .spec.tls.serverSecretRef = {name: "%s"} | .spec.tls.clientSecretRef = {name: "%s"} | .metadata.generation += 1 | .status.observedGeneration = .metadata.generation | .status.conditions[0] |= (.status = "True" | .reason = "RuntimeAvailable" | .observedGeneration = 4)' "$emergency_annotations" "$root_name-controller-tls-emergency-v2" "$root_name-agent-tls-emergency-v2")"
run_emergency
expect_rc emergency-already-applied 0
expect_attempts emergency-already-applied 1 0
expect_out emergency-already-applied stdout 'already recorded exactly as planned at root generation 4'
expect_out emergency-already-applied stdout 'KubeNeuron integration-smoke is Ready'

note "emergency: the retry bound is enforced and reported"
stage emergency-exhausted root-unready.json 2 '.status.heartbeat = (.status.heartbeat // 0) + 1'
run_emergency PATCH_CONFLICT_RETRIES=1
expect_rc emergency-exhausted 1
expect_attempts emergency-exhausted 2 0
expect_out emergency-exhausted stderr 'still conflicted after 1 retry(ies)'

if ((fail)); then
	echo "verify-tls-scripts: FAILED" >&2
	exit 1
fi
note "OK: both TLS helpers retry only status/unrelated-metadata conflicts, accept exact already-applied state, and fail closed on every TLS-relevant drift"
