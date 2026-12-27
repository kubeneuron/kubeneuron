#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

# KubeNeuron one-command installer.
#
#   ./deploy/install.sh                             # from a repo checkout
#   ./install.sh --version vX.Y.Z                   # from a release asset
# See --help for the release download command. For a private release, use
# GitHub CLI to download the versioned installer asset first, then run it
# with Bash after the download succeeds.
#
# Installs CRDs and the operator, generates the operational secrets
# (operator API token, webhook token, optional panel admin password),
# applies a starter KubeNeuron whose TLS Secrets the operator issues
# (tls.issuer: Operator) with an observe-first playbook, and waits for Ready.
# Everything stays DryRun: nothing this script installs can touch a node
# destructively.
#
# Flags: see usage below, or run it with --help.
#
# Requirements: kubectl (>=1.29 server), openssl, jq. For uninstall: curl. For --version: curl, and gh when the plain download fails.
# For the panel password hash: htpasswd, or a kubeneuronctl binary.

NAME=kubeneuron
REQUESTED_PACK=""
NS=kube-neuron
VERSION=""
MANIFEST=""
ADMIN_USER="admin"
PROFILE=auto
UNINSTALL=0
DELETE_DATA=0
ASSUME_YES=0
SKIP_INCIDENT_CHECK=0
OBSERVABILITY=""
CONTROLLER_IMAGE=""
AGENT_IMAGE=""
ALLOW_GPU_NODES=0
GPU_NODES_ASKED=0
ALLOW_NODE_LEVEL=""

usage() {
	cat <<'USAGE'
KubeNeuron one-command installer.

  ./deploy/install.sh                    # from a repo checkout
  ./install.sh --version vX.Y.Z          # from a release asset
  In an empty directory, replace vX.Y.Z with the release tag:
  curl -fsSLO \
 https://github.com/kubeneuron/kubeneuron/releases/download/vX.Y.Z/install.sh &&
  bash install.sh --version vX.Y.Z
  This saves the installer as install.sh in the current directory and runs it.
  To read it first, run only the curl part.

Flags:
  --name NAME            root object name           (default: kubeneuron)
  --policy-pack PACK     cloud (new installation default) or bare-metal-alpha
                         --policy-pack bare-metal-alpha enables node-level
                         actions on the operator and on this installation
                         (Alpha, not validated on real hardware). These actions
                         can reboot hosts and reset GPUs.
  --namespace NS         runtime namespace          (default: kube-neuron)
  --version vX.Y.Z|latest  released install manifest (public curl, gh fallback)
  --manifest FILE        pre-downloaded install manifest
  --profile PROFILE      auto (default), host-al2023, gpu-operator-ubuntu,
                         or none
  --admin USER           panel username to create   (default: admin; "" skips)
  --controller-image I / --agent-image I   image overrides (air-gapped/dev)
  --observability MODE   managed: Collector, metrics store, alert rules and
                         Grafana in the namespace; disabled: none of them.
                         Omitted: managed for a new installation; an
                         existing one keeps its own
  --uninstall            remove this installation; retain SQLite state and
                         metrics by default
  --delete-data          with --uninstall: also delete the SQLite PVC with
                         the audit data and the Managed metrics store's PVC.
                         For the last installation, also clear
                         /var/lib/kube-neuron on nodes, including diagnostic
                         bundles. The action journal exists only on the node;
                         copy it first if you need the record.
                         Exit code 4: the uninstall finished, but it did not
                         confirm that it emptied the directory on a node
                         where the agent ran; it names each such node.
  --allow-gpu-nodes      for a cluster where every node has a GPU: let the
                         operator and the controller run on GPU nodes,
                         labelled nvidia.com/gpu.present=true,
                         nvidia.com/gpu=true, cloud.google.com/gke-accelerator,
                         eks.amazonaws.com/instance-gpu-count,
                         neuron.amazonaws.com/present=true
                         or karpenter.azure.com/sku-gpu-manufacturer
                         (spec.controller.allowGPUNodes). A re-run keeps it
  --allow-node-level-actions
                         allow node-level actions on the operator, for every
                         installation in this cluster; does not change this
                         installation
                  (docs/install.md#allow-node-level-actions-on-a-cloud-cluster).
                         A re-run without it keeps the permission
  --skip-open-incident-check
                         uninstall even with unfinished cloud replacements;
                         the check still runs and lists them as a warning
  --yes                  confirm --delete-data without an interactive prompt

Environment:
  KUBENEURON_REPO OWNER/REPO
                         GitHub repository where --version looks up and
                         downloads the release (default: kubeneuron/kubeneuron).
                         The images still come from
                         ghcr.io/kubeneuron/kubeneuron. No effect with
                         --manifest.
USAGE
}

while (($#)); do
	case $1 in
	--policy-pack) REQUESTED_PACK=${2:?missing policy pack}; shift 2 ;;
	--name) NAME=$2; shift 2 ;;
	--namespace) NS=$2; shift 2 ;;
	--version) VERSION=$2; shift 2 ;;
	--manifest) MANIFEST=$2; shift 2 ;;
	--profile) PROFILE=${2:?missing profile}; shift 2 ;;
	--admin) ADMIN_USER=$2; shift 2 ;;
	--controller-image) CONTROLLER_IMAGE=$2; shift 2 ;;
	--agent-image) AGENT_IMAGE=$2; shift 2 ;;
	--observability) OBSERVABILITY=${2:?missing observability mode}; shift 2 ;;
	--skip-open-incident-check) SKIP_INCIDENT_CHECK=1; shift ;;
	--allow-gpu-nodes) ALLOW_GPU_NODES=1; GPU_NODES_ASKED=1; shift ;;
	--allow-node-level-actions) ALLOW_NODE_LEVEL=true; shift ;;
	--allow-node-level-actions=*) ALLOW_NODE_LEVEL=${1#*=}; shift ;;
	--uninstall) UNINSTALL=1; shift ;;
	--delete-data) DELETE_DATA=1; shift ;;
	--yes) ASSUME_YES=1; shift ;;
	-h|--help) usage; exit 0 ;;
	*) echo "unknown flag: $1" >&2; exit 2 ;;
	esac
done

say() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31mERROR:\033[0m %s\n' "$*" >&2; exit 1; }
warn() { printf '\033[1;33mWARNING:\033[0m %s\n' "$*" >&2; }

((SKIP_INCIDENT_CHECK == 0 || UNINSTALL == 1)) || die "--skip-open-incident-check requires --uninstall"
((DELETE_DATA == 0 || UNINSTALL == 1)) || die "--delete-data requires --uninstall"
# --manifest is applied as given, so "latest" would never be resolved and the
# images would be set to the :latest tag the KubeNeuron CRD refuses — after the
# CRDs and the operator were already applied.
[[ -z $MANIFEST || $VERSION != latest ]] ||
	die "--version latest cannot be used with --manifest: pass --version vX.Y.Z, or leave --version out"
# The operator is shared by every installation in the cluster: the installer
# only adds its permission and never takes it back.
case $ALLOW_NODE_LEVEL in
''|true) ;;
false) die "--allow-node-level-actions=false is not supported: the operator is shared by every installation in this cluster. To take the permission back, see docs/install.md#take-the-operator-permission-back" ;;
*) die "--allow-node-level-actions takes no value, or =true" ;;
esac
[[ -z $ALLOW_NODE_LEVEL || $UNINSTALL == 0 ]] || die "--allow-node-level-actions cannot be used with --uninstall"
((ASSUME_YES == 0 || DELETE_DATA == 1)) || die "--yes requires --uninstall --delete-data"
[[ $NAME =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#NAME} -le 63 ]] || die "invalid installation name \"$NAME\": use lowercase letters, digits and \"-\", at most 63 characters, beginning and ending with a letter or a digit"
[[ $NS =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#NS} -le 63 ]] || die "invalid namespace \"$NS\": use lowercase letters, digits and \"-\", at most 63 characters, beginning and ending with a letter or a digit"

case $OBSERVABILITY in
''|managed|disabled) ;;
*) die "unknown --observability $OBSERVABILITY (managed or disabled; for your own Collector or store see docs/observability.md)" ;;
esac

case $PROFILE in
auto|host-al2023|gpu-operator-ubuntu|none) ;;
*) die "unknown --profile $PROFILE (see --help)" ;;
esac
case $REQUESTED_PACK in
""|cloud|bare-metal-alpha) ;;
*) die "--policy-pack must be cloud or bare-metal-alpha" ;;
esac

command -v kubectl >/dev/null || die "kubectl is required"
command -v openssl >/dev/null || die "openssl is required"
command -v jq >/dev/null || die "jq 1.6 or newer is required"
# jq 1.5 has no @base64d, which the checks of the Secrets need.
[[ $(jq -rn '"b2s=" | @base64d' 2>/dev/null) == ok ]] ||
	die "jq 1.6 or newer is required: a filter that needs it failed with the jq on this machine ($(jq --version 2>/dev/null || echo "version unknown"))"
if ((UNINSTALL)); then
	kubectl version >/dev/null 2>&1 || die "no reachable Kubernetes cluster (check KUBECONFIG)"
else
	version_hint="Could not read the Kubernetes server version. Check your kubectl context and access to the API server with 'kubectl get --raw=/version'."
	server_info=$(kubectl get --raw=/version) || die "$version_hint"
	version_pattern='"gitVersion"[[:space:]]*:[[:space:]]*"(v([0-9]+)\.([0-9]+)\.[0-9]+([-+][0-9A-Za-z.+-]+)?)"'
	[[ $server_info =~ $version_pattern ]] || die "$version_hint"
	server_version=${BASH_REMATCH[1]}
	server_major=$((10#${BASH_REMATCH[2]}))
	server_minor=$((10#${BASH_REMATCH[3]}))
	[[ $server_major -gt 1 || $server_major -eq 1 && $server_minor -ge 29 ]] ||
		die "The cluster runs Kubernetes $server_version. KubeNeuron requires Kubernetes 1.29 or later."
fi

# Piped execution (curl | bash) has no BASH_SOURCE file: the checkout
# path is then unavailable and --version/--manifest is required.
repo_root=""
if [[ -n ${BASH_SOURCE[0]:-} && -f ${BASH_SOURCE[0]:-} ]]; then
	script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
	candidate=$(cd -- "$script_dir/.." && pwd)
	[[ -d $candidate/config/crd && -f $candidate/go.mod ]] && repo_root=$candidate
fi

REPO_SLUG=${KUBENEURON_REPO:-kubeneuron/kubeneuron}
resolve_latest() {
	local tag='' code
	# Bounded: an install that hangs on a network black hole looks identical to
	# one that is merely slow, and there is a working fallback right below.
	code=$(curl -sL --connect-timeout 10 --max-time 30 -o "$work/latest.json" -w '%{http_code}' \
		"https://api.github.com/repos/$REPO_SLUG/releases/latest" 2>/dev/null) || true
	if [[ $code == 200 ]]; then
		tag=$(sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' "$work/latest.json" | head -1)
	fi
	if [[ -z $tag ]] && command -v gh >/dev/null; then
		tag=$(gh release view --repo "$REPO_SLUG" --json tagName -q .tagName 2>/dev/null || true)
	fi
	if [[ -z $tag ]]; then
		# A pre-release is never the latest release: until a stable one is
		# published, GitHub answers 404.
		[[ $code != 404 ]] || die "no stable release is published yet; pass --version vX.Y.Z"
		die "could not find the latest release: GitHub gave no answer this script can use (this machine may have no network access, or GitHub may be limiting requests). Pass --version vX.Y.Z"
	fi
	printf '%s' "$tag"
}

fetch_manifest() { # $1=version $2=dest
	local url="https://github.com/$REPO_SLUG/releases/download/$1/kubeneuron-install-$1.yaml"
	if curl -sfL --connect-timeout 10 --max-time 120 "$url" -o "$2" 2>/dev/null &&
		grep -q "kind: CustomResourceDefinition" "$2"; then
		return 0
	fi
	command -v gh >/dev/null ||
		die "could not download the $1 install manifest from the release page, and the gh CLI is not installed to try with. Check that $1 is a published release and that this machine can reach github.com; for a private repository, install the gh CLI and sign in"
	local gh_failed="could not download the $1 install manifest with the gh CLI either; any error from gh is above. Check that $1 is a published release and that gh is signed in to an account that can read the repository"
	gh release download "$1" --repo "$REPO_SLUG" -p "kubeneuron-install-$1.yaml" --dir "$(dirname "$2")" --clobber ||
		die "$gh_failed"
	mv "$(dirname "$2")/kubeneuron-install-$1.yaml" "$2" 2>/dev/null || true
	[[ -s $2 ]] || die "$gh_failed"
}

# cluster_read RESOURCE NAME NAMESPACE [get options]. An empty NAME requests
# a list. Success prints a single object or list. Only the API's NotFound for
# this object or for NAMESPACE (or the unserved advisory policy kind) succeeds
# without output.
# All other failures return nonzero without output, and so does a request that
# the server has not answered in 30 seconds. A read inside a wait passes a
# shorter limit, so that a server that hangs does not stretch the wait: the
# last one counts. Do not use --ignore-not-found because it also hides empty
# replies.
cluster_read() (
	{ set +x; } 2>/dev/null
	local resource=$1 name=$2 namespace=$3 plural dir reply last_error status=0
	shift 3
	local -a args=()
	[[ -z $namespace ]] || args+=(-n "$namespace")
	args+=(get "$resource")
	[[ -z $name ]] || args+=("$name")
	umask 077
	dir=$(mktemp -d) || return 1
	trap 'rm -rf "$dir"' EXIT
	reply=$(kubectl "${args[@]}" --request-timeout=30s "$@" -o json 2>"$dir/error") || status=$?
	if ((status != 0)); then
		[[ $status == 1 && -n $name && -z $reply ]] || return "$status"
		# A plugin may print a note before kubectl reports the error.
		# Accept only a matching absence on the final line.
		last_error=$(tail -n 1 "$dir/error") || return 1
		case "$resource" in
		kubeneuron) plural=kubeneurons.kubeneuron.io ;;
		pvc) plural=persistentvolumeclaims ;;
		deployment) plural=deployments.apps ;;
		secret|node|pod|namespace) plural=${resource}s ;;
		clusterrole|clusterrolebinding) plural=${resource}s.rbac.authorization.k8s.io ;;
		gpuplaybooks|gpuremediationpolicies) plural=$resource.kubeneuron.io ;;
		crd) plural=customresourcedefinitions.apiextensions.k8s.io ;;
		validatingadmissionpolicy)
			# A discovery failure can end with the same line as an
			# older server that does not serve this optional kind.
			if [[ $(<"$dir/error") == "error: the server doesn't have a resource type \"validatingadmissionpolicy\"" ]]; then
				return 0
			fi
			plural=validatingadmissionpolicies.admissionregistration.k8s.io ;;
		*) return 1 ;;
		esac
		# When the namespace itself is gone, the API names that instead.
		[[ $last_error == "Error from server (NotFound): $plural \"$name\" not found" ]] ||
			[[ -n $namespace && $last_error == "Error from server (NotFound): namespaces \"$namespace\" not found" ]] || return 1
		return 0
	fi

	# Validate before projecting any fields. In particular, an empty UID
	# must never look like a missing object or an empty set of owners.
	printf '%s' "$reply" | jq -ces --arg resource "$resource" --arg name "$name" --arg ns "$namespace" '
		def id: type == "string" and test("^[A-Za-z0-9_.:-]+$");
		def fields: . == null or (type == "object" and all(.[]; type == "string"));

		def object:
			type == "object" and (.metadata |
				(.name | id) and (.uid | id) and (.resourceVersion | id) and
				($name == "" or .name == $name) and ($ns == "" or .namespace == $ns) and
				(.deletionTimestamp == null or (.deletionTimestamp | type == "string" and length > 0)) and
				(.labels | fields) and (.annotations | fields) and
				(.ownerReferences == null or (.ownerReferences | type == "array" and all(.[]; .uid | id)))) and
			(if $resource == "pods" or $resource == "pod" then
				(.spec | type == "object") and (.spec.nodeName == null or (.spec.nodeName | id)) and
				(.spec.volumes == null or (.spec.volumes | type == "array" and all(.[];
					type == "object" and (.hostPath == null or (.hostPath.path | type == "string" and length > 0)) and
					(.persistentVolumeClaim == null or (.persistentVolumeClaim.claimName | id)))))
			elif $resource == "kubeneuron" and $name != "" then (.spec.namespace | id)
			elif $resource == "gpuplaybooks" or $resource == "gpuremediationpolicies" then
				(.spec | type == "object")
			else true end);
		if length == 1 and (.[0] | if $name == "" then
			(.items | type == "array" and all(.[]; object))
			else .items == null and object end)
		then .[0] else error("invalid cluster reply") end' 2>/dev/null
)

# The installer takes nothing for absent that it could not read.
install_read_failed() { # $1 = what, by kind and name
	die "Install stopped: could not read $1. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it, then run the same command again."
}

# pack_member prints the playbook or the policy that kubectl names $1, and
# nothing if it does not exist.
pack_member() {
	case $1 in
	gpuplaybook.kubeneuron.io/*) cluster_read gpuplaybooks "${1#*/}" "" ;;
	gpuremediationpolicy.kubeneuron.io/*) cluster_read gpuremediationpolicies "${1#*/}" "" ;;
	*) return 1 ;;
	esac
}

uninstall_read_failed() {
	local change="This run changed nothing." retry="Check that kubectl can read it, then run the same uninstall again."
	if ((uninstall_started)); then
		change="This run does not undo the steps it had already done, and it did not run this step or the steps after it."
	fi
	if ((past_root)); then
		retry="Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
	fi
	printf '\033[1;31mERROR:\033[0m Uninstall stopped: could not read %s. %s %s\n' "$1" "$change" "$retry" >&2
	exit "${2:-1}"
}

# crd_absent succeeds only when the API says that this CRD does not exist, not
# while it is being deleted and not when it cannot be read.
crd_absent() {
	local crd
	crd=$(cluster_read crd "$1.kubeneuron.io" "") && [[ -z $crd ]]
}

# kubeneuron_list lists the KubeNeurons, playbooks or policies. A list that
# failed is an empty one if the CRD of this kind is absent now: a kind without a
# CRD has no objects. For the KubeNeurons that holds only in an uninstall that
# began without their CRD.
no_crd=0
kubeneuron_list() { # RESOURCE [get options]
	cluster_read "$1" "" "" "${@:2}" && return
	[[ $1 != kubeneuron* ]] || ((no_crd)) || return
	crd_absent "${1%s}s" && echo '{"items":[]}'
}

installation_names() {
	kubeneuron_list kubeneuron "$@" | jq -r '.items[].metadata.name'
}

pod_names() {
	cluster_read pods "" "$NS" "$@" | jq -r '.items[].metadata.name'
}
# check_open_incidents reads the incident list through the controller API and
# prints, as JSON, "unfinished": the incidents whose cloud replacement is in
# progress or waits for the operator, with the kind and pool of each record;
# and "replaced": the machines an incident's replacement deleted, as the
# controller tells them, each with the identity its Node had. An incident ID
# it would print must be plain, and a pool name that is not is left out.
check_open_incidents() (
	umask 077
	# The token stays out of the trace under bash -x; the subshell keeps this
	# from the caller.
	{ set +x; } 2>/dev/null
	local dir pid="" root auth key tls port="" deadline host bearer
	local -a transport=()
	dir=$(mktemp -d) || return 1
	trap 'if [[ -n $pid ]]; then kill "$pid" 2>/dev/null || :; wait "$pid" 2>/dev/null || :; fi; rm -rf "$dir"' EXIT
	root=$(cluster_read kubeneuron "$NAME" "") && [[ -n $root ]] || return 1
	jq -e --arg uid "$root_uid" '.metadata.uid == $uid' <<<"$root" >/dev/null || return 1
	auth=$(jq -r '.spec.notifications.operatorAPIToken.name // empty' <<<"$root") || return 1
	[[ -n $auth ]] || return 20
	key=$(jq -r '.spec.notifications.operatorAPIToken.key // ""' <<<"$root") || return 1
	key=${key:-token}
	bearer=$(cluster_read secret "$auth" "$NS" | jq -er --arg k "$key" '.data[$k] | strings | @base64d' 2>/dev/null) || { printf '%s' "$auth"; return 21; }
	[[ -n $bearer && $bearer != *[[:cntrl:]]* ]] || { printf '%s' "$auth"; return 21; }
	tls=$(jq -r '.spec.tls.publicServerSecretRef.name // empty' <<<"$root") || return 1
	kubectl -n "$NS" port-forward --address=127.0.0.1 "service/$NAME-controller" :8080 >"$dir/forward" 2>&1 &
	pid=$!
	deadline=$((SECONDS + 15))
	while ((SECONDS < deadline)); do
		kill -0 "$pid" 2>/dev/null || return 22
		port=$(sed -n 's/^Forwarding from 127[.]0[.]0[.]1:\([0-9][0-9]*\) -> .*/\1/p' "$dir/forward")
		[[ -z $port ]] || break
		sleep 0.2
	done
	[[ -n $port ]] || return 22
	host="http://127.0.0.1:$port"
	if [[ -n $tls ]]; then
		host="https://$NAME-controller.$NS.svc:$port"
		cluster_read secret "$tls" "$NS" | jq -ers 'if length == 1 then .[0].data["ca.crt"] // "" else error("missing Secret") end' 2>/dev/null | openssl base64 -d -A >"$dir/ca" || return 1
		transport+=(--resolve "$NAME-controller.$NS.svc:$port:127.0.0.1")
		[[ ! -s $dir/ca ]] || transport+=(--cacert "$dir/ca")
	fi
	# removed_machine is the controller's removedMachine: the machine behind a
	# successor that took over, a confirmed targeted delete, or a GKE resize
	# plan past its delete.
	# The header reaches curl on its standard input from the builtin printf,
	# so the token is in no file and on no command line.
	printf 'Authorization: Bearer %s\n' "$bearer" |
		curl --disable --noproxy '*' -fs --max-time 30 ${transport[@]+"${transport[@]}"} -H @- "$host/api/v1/incidents" |
		jq -ces 'def plain: type == "string" and test("^[a-zA-Z0-9._-]+$");
			def unfinished: . != null and ((.outcome // "") == "" or .outcome == "needs-operator");
			def record(kind): {kind: kind, pool: (.pool | if plain then . else null end)};
			def removed_machine: .remove_first as $r |
				if .successor.outcome == "replaced" then .cloud_identity
				elif $r == null then null
				elif ($r.version // 0) == 1 then (if $r.outcome == "delete-confirmed" then $r.delete_target else null end)
				elif ($r.version // 0) == 0 and ($r.outcome == "restored" or (($r.outcome // "") == "" and ($r.phase == "resizing" or $r.phase == "done"))) and
					.cloud_identity.instance_id == $r.instance then .cloud_identity
				else null end;
			if length == 1 and (.[0] | type == "array" and all(.[]; type == "object"))
			then .[0] else error("invalid incident list") end |
			{unfinished: [.[] | select(any(.successor, .remove_first; unfinished)) |
				if .id | plain then . else error("invalid incident ID") end |
				{id, records: [(.successor | select(unfinished) | record("add-first")), (.remove_first | select(unfinished) | record("remove-first"))]}],
			 replaced: [.[] | select(.id | plain) | .id as $id | removed_machine |
				select(.node | plain) | select(all(.node_uid, .provider_id, .boot_id; type == "string" and . != "")) |
				{incident: $id, node, node_uid, provider_id, boot_id}]}' 2>/dev/null || return 1
)

restore_gpu_labels() {
	local snapshot=$1 node patch labels attempt
	node=$(jq -r '.metadata.name' <<<"$snapshot")
	for attempt in 1 2; do
		if another_installation; then
			say "NVIDIA GPU Operator labels were left in place on $node because another KubeNeuron installation may still be using them."
			return 0
		fi
		patch=$(jq -c '
			.metadata as $m | ($m.annotations["kubeneuron.io/quiesced-accelerator-stack"] // "") as $marker |
			select($marker != "") |
			{metadata: {resourceVersion: $m.resourceVersion,
				annotations: {"kubeneuron.io/quiesced-accelerator-stack": null},
				labels: ([$marker | split(",")[] |
					select(. == "dcgm" or . == "dcgm-exporter" or . == "device-plugin") |
					"nvidia.com/gpu.deploy." + . | select($m.labels[.] == "false") |
					{key: ., value: "true"}] | from_entries)}}' <<<"$snapshot")
		[[ -n $patch ]] || return 0
		labels=$(jq -r '.metadata.labels | keys[]' <<<"$patch")
		if kubectl patch node "$node" --type=merge -p "$patch" >/dev/null; then
			[[ -z $labels ]] || say "Turned NVIDIA GPU Operator components back on for: $node"
			return 0
		fi
		if ((attempt == 1)); then
			snapshot=$(cluster_read node "$node" "") && [[ -n $snapshot ]] || break
		fi
	done
	[[ -n $labels ]] || return 0
	say "Could not restore NVIDIA GPU Operator labels on $node. Check the node before applying these commands:"
	while IFS= read -r label; do
		[[ -z $label ]] || printf 'kubectl label node %s %s=true --overwrite\n' "$node" "$label"
	done <<<"$labels"
}

# Only the same live Node can supply a pin patch or release commands.
read_release_node() {
	cluster_read node "$1" "" | jq -ce --arg uid "$2" '
		select(.metadata.uid == $uid and .metadata.deletionTimestamp == null and
			(.kind == null or .kind == "Node") and (.spec | type == "object") and
			(.spec.unschedulable == null or (.spec.unschedulable | type == "boolean")) and
			(.spec.taints == null or (.spec.taints | type == "array" and all(.[]; .key | type == "string"))))'
}

# Keep handoffs and unverified reads out of both the pin fallback and
# the list of commands. A failed patch can mean a handoff just arrived.
check_node_holds() {
	local snapshot=$1 node uid patch step prior action
	node=$(jq -r '.metadata.name' <<<"$snapshot")
	uid=$(jq -r '.metadata.uid' <<<"$snapshot")
	action=$(jq -r "$node_marks"'pin_action' <<<"$snapshot")
	# Check installations after inspecting the Node, then confirm its
	# version immediately before each patch. After the second conflict
	# inspect once more for advice only.
	for step in inspect patch inspect patch inspect; do
		[[ $action != handoff ]] || break
		if [[ $step == patch ]]; then
			if another_installation; then break; fi
			prior=$(jq -r '.metadata.resourceVersion' <<<"$snapshot")
		fi
		if ! snapshot=$(read_release_node "$node" "$uid") || [[ -z $snapshot ]]; then
			say "Node $node could not be verified (for example the read failed, or the node was replaced or is being deleted). This uninstall makes no further attempt to remove karpenter.sh/do-not-disrupt from it and prints no commands to remove that annotation, a cordon or a taint from it. If the node has a kubeneuron.io/cordon-handoff annotation, check with whoever set it before you change the node."
			return 0
		fi
		action=$(jq -r "$node_marks"'pin_action' <<<"$snapshot")
		((restore_pins)) && [[ $action == remove ]] || break
		[[ $step == patch ]] || continue
		[[ $prior == "$(jq -r '.metadata.resourceVersion' <<<"$snapshot")" ]] || continue
		patch=$(jq -c '{metadata:{resourceVersion:.metadata.resourceVersion, annotations:{"karpenter.sh/do-not-disrupt":null}}}' <<<"$snapshot")
		if kubectl patch node "$node" --type=merge -p "$patch" >/dev/null; then
			say "Removed the KubeNeuron Karpenter annotation on $node."
			action=none
			break
		fi
	done
	if [[ $action == handoff ]]; then
		say "Node $node has a kubeneuron.io/cordon-handoff annotation. This uninstall prints no commands to remove karpenter.sh/do-not-disrupt, a cordon or a taint from it. Check with whoever set the hand-off annotation before you change the node."
		return 0
	fi
	if ((restore_pins)) && [[ $action != none ]]; then
		say "Check who owns the Karpenter annotation on $node. If it is safe to remove, run: kubectl annotate node $node karpenter.sh/do-not-disrupt-"
	fi
	checked_nodes+="$snapshot"$'\n'
}

create_cleanup_pod() {
	local node=$1 image=$2 pod
	[[ -n $image ]] || return 1
	pod=$(jq -n --arg node "$node" --arg image "$image" '{
		apiVersion:"v1", kind:"Pod", metadata:{generateName:"kubeneuron-agent-cleanup-"},
		spec:{nodeName:$node, restartPolicy:"Never", activeDeadlineSeconds:45,
			tolerations:[{operator:"Exists"}], automountServiceAccountToken:false, securityContext:{seccompProfile:{type:"RuntimeDefault"}},
			containers:[{name:"cleanup",image:$image,args:["--clean-agent-data"],
				securityContext:{allowPrivilegeEscalation:false,readOnlyRootFilesystem:true,capabilities:{drop:["ALL"]}},
				volumeMounts:[{name:"state",mountPath:"/cleanup-agent-data"}]}],
			volumes:[{name:"state",hostPath:{path:"/var/lib/kube-neuron",type:"Directory"}}]}}' |
		kubectl -n "$NS" create -f - -o json |
		jq -ser --arg node "$node" --arg ns "$NS" '
			select(length == 1) | .[0] |
			select(.metadata.namespace == $ns and .spec.nodeName == $node and
				(.metadata.name | test("^kubeneuron-agent-cleanup-[a-z0-9-]+$")) and
				(.metadata.uid | test("^[A-Za-z0-9-]+$"))) |
			[.metadata.name, .metadata.uid, $node] | @tsv' 2>/dev/null) || return 1
	[[ -n $pod ]] || return 1
	printf '%s\n' "$pod"
}

cleanup_phase() {
	local phase
	phase=$(cluster_read pod "$1" "$NS" --request-timeout=5s |
		jq -er --arg uid "$2" --arg node "$3" '
			select(.metadata.uid == $uid and .spec.nodeName == $node) | .status.phase | strings') || return 1
	[[ -n $phase ]] || return 1
	printf '%s\n' "$phase"
}

agent_nodes_before_uninstall() {
	local owners
	owners=$(cluster_read daemonsets "" "$NS" -l "$agent_selector" |
		jq -ce --arg uid "$root_uid" '[.items[] |
			select(any(.metadata.ownerReferences[]?; .controller == true and .uid == $uid)) |
			.metadata.uid | strings]') || return 1
	cluster_read pods "" "$NS" -l "$agent_selector" |
		jq -r --argjson owners "$owners" '[.items[] |
			select(any(.metadata.ownerReferences[]?; .controller == true and .kind == "DaemonSet" and
				(.uid as $id | $owners | index($id) != null))) |
			.spec.nodeName | strings | select(length > 0)] | unique[]'
}

# The nodes in the node list on stdin that carry an agent data mark, one per
# line: the node name, a tab, and the keys of its marks. The controller of an
# installation sets kubeneuron.io/agent-data-<installation UID> on each node
# where it saw an agent Pod of that installation.
agent_data_marks() {
	jq -r '.items[] | .metadata.name as $node |
		[.metadata.annotations // {} | keys[] | select(startswith("kubeneuron.io/agent-data-"))] |
		select(length > 0) | $node + "\t" + join(" ")'
}

# The nodes in the node list on stdin whose labels match the agent's node
# selector $1 (a JSON object), whose NoSchedule and NoExecute taints the
# agent's tolerations $2 (a JSON array) cover, and that are not in the list $3.
# The tolerations every DaemonSet Pod gets from Kubernetes for node conditions
# and cordoning, and the operator's kubeneuron.io/degraded toleration, count as
# the agent's too.
unknown_agent_nodes() {
	jq -r --argjson selector "$1" --argjson tolerations "$2" --arg known "$3" '($known | split("\n")) as $known |
		($tolerations + [{key: "kubeneuron.io/degraded", operator: "Exists"}] +
			([("not-ready", "unreachable", "disk-pressure", "memory-pressure", "pid-pressure", "unschedulable",
				"network-unavailable")] | map({key: ("node.kubernetes.io/" + .), operator: "Exists"}))) as $tolerations |
		def tolerated($taint): any($tolerations[];
			((.effect // "") == "" or .effect == $taint.effect) and
			if (.key // "") == "" then (.operator // "Equal") == "Exists"
			elif .key != $taint.key then false
			elif (.operator // "Equal") == "Equal" then (.value // "") == ($taint.value // "")
			else true end);
		.items[] |
		(.metadata.labels // {}) as $labels |
		select($selector | to_entries | all(.value == $labels[.key])) |
		select(all(.spec.taints[]? | select(.effect == "NoSchedule" or .effect == "NoExecute"); tolerated(.))) |
		.metadata.name | select(. as $node | $known | index($node) | not)'
}

operator_namespaces() {
	cluster_read deployments "" "" --all-namespaces -l 'app.kubernetes.io/name=kube-neuron,app.kubernetes.io/component=operator' --field-selector metadata.name=kubeneuron-operator |
		jq -r '.items[] | .metadata.namespace // error("missing namespace")'
}

# kubeneurons_on_gpu_nodes prints a line for each KubeNeuron: its name, the
# name with its installation namespace and spec.controller.allowGPUNodes,
# tab-separated. It fails if it cannot list them.
kubeneurons_on_gpu_nodes() {
	local list
	list=$(kubeneuron_list kubeneurons | jq -r '.items[] | [.metadata.name, .spec.namespace, .spec.controller.allowGPUNodes] | @tsv') || return 1
	awk -F '\t' '$1 != "" { print $1 "\t" $1 ($2 == "" ? "" : " (namespace " $2 ")") "\t" $3 }' <<<"$list"
}
# only_allowing keeps the lines of kubeneurons_on_gpu_nodes with the value true.
only_allowing() { awk -F '\t' '$3 == "true"' <<<"$1"; }
# operator_without_affinity prints the operator Deployment's name if it is in
# namespace kube-neuron and has no affinity. It fails if it cannot read it.
operator_without_affinity() {
	local operator
	operator=$(cluster_read deployment kubeneuron-operator kube-neuron |
		jq -r '[.metadata.name, (.spec.template.spec.affinity | if . == null then "" else "affinity" end)] | @tsv') || return 1
	[[ $operator != kubeneuron-operator$'\t' ]] || echo kubeneuron-operator
}

# The keys of a checkpoint request and of an advisory notice, as the controller
# writes them on a Pod.
checkpoint_keys=(kubeneuron.io/checkpoint-requested-at kubeneuron.io/checkpoint-deadline-at
	kubeneuron.io/checkpoint-incident kubeneuron.io/checkpoint-reason kubeneuron.io/checkpoint-next-action
	kubeneuron.io/checkpoint-installation kubeneuron.io/checkpoint-step
	kubeneuron.io/checkpoint-advisory kubeneuron.io/checkpoint-advisory-at kubeneuron.io/checkpoint-advisory-incident
	kubeneuron.io/checkpoint-advisory-round kubeneuron.io/checkpoint-advisory-reason
	kubeneuron.io/checkpoint-advisory-next-action kubeneuron.io/checkpoint-advisory-installation
	kubeneuron.io/checkpoint-advisory-withdrawn-at)
# Prints the namespace and the name of each Pod that carries one, and twice if
# it carries both.
checkpoint_pods='{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-incident)]}{.metadata.namespace} {.metadata.name}{"\n"}{end}{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident)]}{.metadata.namespace} {.metadata.name}{"\n"}{end}'
# Goes with every command that removes both from a Pod, whether or not another
# installation was found: the reader runs it later.
checkpoint_before_removal="A Pod can carry a request and a notice of two incidents, and one of them can belong to another KubeNeuron installation that still needs it. Before you run the command, read the Pod's annotations kubeneuron.io/checkpoint-incident and kubeneuron.io/checkpoint-advisory-incident as they are then, and check every incident they name with every KubeNeuron installation in the cluster: kubeneuronctl incidents show <incident>. Run it only if none of them has any of these incidents. If you cannot identify a record or cannot make every check, leave both."

# another_installation succeeds while another KubeNeuron installation is there,
# also one that came after the uninstall began, and when it cannot read them.
# Call it after the read of the object that is to be changed: what an
# installation wrote there before is then not taken for a leftover.
another_installation() {
	[[ -n $remaining_installations ]] ||
		remaining_installations=$(installation_names) ||
		remaining_installations="unknown"
	[[ -n $remaining_installations ]]
}

# The list gives candidates only. Check for other installations after each
# Node read and use that version so a label written later survives the patch.
remove_journal_labels() {
	local labelled_nodes node snapshot patch attempt prior=""
	labelled_nodes=$(cluster_read nodes "" "" -l kubeneuron.io/journal-dir | jq -r '.items[].metadata.name') ||
		uninstall_read_failed "the nodes with the journal label"
	while IFS= read -r node; do
		[[ -n $node ]] || continue
		node=${node#node/}
		for attempt in 1 2; do
			snapshot=$(cluster_read node "$node" "") || uninstall_read_failed "node/$node"
			[[ -n $snapshot ]] || break
			patch=$(jq -cer '
				.metadata | select(.resourceVersion | type == "string" and length > 0) |
				if .labels["kubeneuron.io/journal-dir"] == null then ""
				else {metadata: {resourceVersion, labels: {"kubeneuron.io/journal-dir": null}}}
				end' <<<"$snapshot")
			[[ -n $patch ]] || break
			if another_installation; then
				if [[ $remaining_installations == unknown ]]; then
					warn "Stopped removing the kubeneuron.io/journal-dir node label: could not read the KubeNeuron installations in the cluster.$prior Check with: kubectl get kubeneuron. Only if that command succeeds and lists no installation, and none is being installed, remove the label yourself: kubectl label nodes --all kubeneuron.io/journal-dir-"
				else
					say "Stopped removing the kubeneuron.io/journal-dir node label: another KubeNeuron installation was found.$prior"
				fi
				return 0
			fi
			if kubectl patch node "$node" --type=merge -p "$patch" >/dev/null; then
				prior=" This run already removed the label from one or more nodes."
				break
			fi
			((attempt == 1)) || die "Could not confirm removal of the kubeneuron.io/journal-dir node label from node $node after two attempts.$prior The uninstall stopped at this step and did not run the steps after it. Run the uninstall again: if its earlier steps succeed and no other installation remains, the new run tries this step again."
		done
	done <<<"$labelled_nodes"
	[[ -z $prior ]] || say "removed the kubeneuron.io/journal-dir node label"
}

# remove_checkpoint_stamps removes the checkpoint request and the advisory
# notice, also one that is withdrawn, from each Pod that carries one: no
# controller is left to do it. While another installation remains ($1 is not
# empty, or one is there once a Pod is read), it removes only those that carry
# the mark of the installation with the UID $2, <UID>/<incident>, as the others
# can be that one's. No release that writes the mark makes an incident ID that
# is not plain, so such a mark is somebody else's text and does not count. It
# prints each Pod where one is left, with the command that removes it; that
# stops no uninstall. The API server refuses the write when the Pod is another
# one or a key changed since it was read.
remove_checkpoint_stamps() {
	local others=$1 uid=$2 pods namespace pod snapshot stamp incident rest patch attempt removed=0 left="" failed="" command
	if ! pods=$(cluster_read pods "" "" -A | jq -r '[.items[].metadata |
		select(.annotations["kubeneuron.io/checkpoint-incident"] or .annotations["kubeneuron.io/checkpoint-advisory-incident"]) |
		[(.namespace // error("missing namespace")), .name] | join(" ")] | unique[]'); then
		say "Could not list the Pods in all namespaces, so a checkpoint request or notice can be left on some of them. The first command lists these Pods, the second removes both from one:"
		printf '  %s\n' "kubectl get pods -A -o jsonpath='$checkpoint_pods'" \
			"kubectl annotate pod -n <namespace> <pod> ${checkpoint_keys[*]/%/-}"
		say "$checkpoint_before_removal"
		return 0
	fi
	while read -r namespace pod; do
		[[ -n $pod ]] || continue
		incident="unknown"
		command="  kubectl annotate pod -n $namespace $pod ${checkpoint_keys[*]/%/-}"$'\n'
		for attempt in 1 2; do
			snapshot=$(cluster_read pod "$pod" "$namespace") || break
			if [[ -z $others ]] && another_installation; then others=yes; fi
			# Three lines: the incident, or the two if they differ, each if it
			# is plain; the same of what is not to be removed; and the patch
			# that removes the rest. The second and the third can be empty.
			# Nothing for a Pod that no longer carries a request or a notice.
			stamp=$(jq -r --arg others "${others:+yes}" --arg uid "$uid" --args '(.metadata.annotations // {}) as $a |
				[["kubeneuron.io/checkpoint", false], ["kubeneuron.io/checkpoint-advisory", true] |
					{notice: .[1], incident: $a[.[0] + "-incident"], mark: $a[.[0] + "-installation"]} |
					select(.incident != null)] as $stamps |
				select($stamps | length > 0) |
				def plain: .incident | test("\\A[a-zA-Z0-9._-]{1,326}\\z");
				def ours: $others == "" or ($uid != "" and plain and .mark == $uid + "/" + .incident);
				def incidents: map(if plain then .incident else "unknown" end) | unique | join(" and ");
				[$stamps[] | select(ours) | .notice] as $parts |
				[$ARGS.positional[] | select(. as $key | $a | has($key)) |
					select($others == "" or (startswith("kubeneuron.io/checkpoint-advisory") as $notice | any($parts[]; . == $notice)))] as $keys |
				def path: "/metadata/annotations/" + gsub("/"; "~1");
				($stamps | incidents), ([$stamps[] | select(ours | not)] | incidents),
				(if $keys == [] then "" else
					[{op: "test", path: "/metadata/uid", value: .metadata.uid}] +
					[$keys[] | {op: "test", path: path, value: $a[.]}] +
					[$keys[] | {op: "remove", path: path}] | tojson end)' "${checkpoint_keys[@]}" <<<"$snapshot") || break
			[[ -n $stamp ]] || continue 2
			{ read -r incident; read -r rest; read -r patch || patch=""; } <<<"$stamp"
			if [[ -n $patch ]]; then
				kubectl -n "$namespace" patch pod "$pod" --type=json -p "$patch" >/dev/null || continue
				removed=$((removed + 1))
			fi
			[[ -z $rest ]] || left+="  Pod $namespace/$pod, incident $rest:"$'\n'"$command"
			continue 2
		done
		failed+="  Pod $namespace/$pod, incident $incident:"$'\n'"$command"
	done <<<"$pods"
	case $removed in
	0) ;;
	1) say "Removed the checkpoint request or notice from 1 Pod." ;;
	*) say "Removed the checkpoint request or notice from $removed Pods." ;;
	esac
	if [[ -n $left ]]; then
		say "These Pods carry a checkpoint request or notice, and this uninstall left it on them. $checkpoint_before_removal The command under a Pod removes both from it:"
		printf '%s' "$left"
	fi
	if [[ -n $failed ]]; then
		say "Could not remove the checkpoint request or notice from these Pods. The controller of the uninstalled installation is gone and cannot do it. $checkpoint_before_removal The command under a Pod removes both from it:"
		printf '%s' "$failed"
	fi
}

report_interrupted_cleanup() {
	local status=$1 node remaining=""
	while IFS= read -r node; do
		[[ -n $node && $confirmed_nodes != *" $node "* ]] || continue
		remaining="${remaining:+$remaining, }$node"
	done <<<"$pending_nodes"
	if [[ -n $remaining ]]; then
		printf 'Uninstall stopped while %s. Cleanup of /var/lib/kube-neuron was not confirmed on: %s. Keep this list. A new run of the uninstall empties these nodes only while the installation still exists and is not being deleted. Once the installation is gone, no run empties them: after verifying no installation uses the directory, run on each of these nodes: sudo rm -rf -- /var/lib/kube-neuron\n' "$cleanup_step" "$remaining" >&2
	fi
	return "$status"
}

# An object is deleted only while it is the one that was read: the API server
# refuses the DELETE when the object has another uid, or another
# resourceVersion if one is given. Returns 0 when deleted, 1 when refused,
# 2 when the object is gone. Other failures stop the run, with $5 or else
# the text of the uninstall, except when removing a cleanup Pod. The response carries the object
# itself, the data of a Secret too, so it is written nowhere and kept in no
# variable that bash -x prints.
delete_if_unchanged() { # $1 = API path, $2 = uid, $3 = resourceVersion or "", $4 = kind/name for messages, $5 = text of the stop
	local preconditions="\"uid\":\"$2\"" err
	[[ -z $3 ]] || preconditions+=",\"resourceVersion\":\"$3\""
	if err=$(printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{%s}}' "$preconditions" |
		kubectl delete --raw "$1" -f - 2>&1 >/dev/null); then
		return 0
	fi
	# Cleanup Pods are best effort, as with --ignore-not-found. Keep
	# kubectl's write error and let the caller give the cleanup advice.
	if [[ $4 == pod/* ]]; then
		[[ $err == *"(NotFound)"* ]] && return 0
		printf '%s\n' "$err" >&2
		return 1
	fi
	case $err in
	*"(Conflict)"*) return 1 ;;
	*"(NotFound)"*) return 2 ;;
	esac
	printf '%s\n' "$err" >&2
	die "${5:-the uninstall stopped while deleting $4. Fix what kubectl reported above, then run the same uninstall again: it skips what is already deleted.}"
}

# As delete_if_unchanged; an object that changed is named and kept, one that
# is gone already is not mentioned.
changed_since_read=0
delete_as_read() { # $1 = kind/name for messages, $2 = API path, $3 = uid, $4 = resourceVersion or ""
	local status=0
	delete_if_unchanged "$2" "$3" "$4" "$1" || status=$?
	if ((status == 1)); then
		say "kept $1: changed since it was read"
		changed_since_read=1
	fi
	return "$status"
}

# Like kubectl delete --wait, waits for at most 120 seconds until the object
# with this uid is gone. A failed read counts as not gone yet.
wait_gone() { # $1 = uid, $2 = message if it is not, the rest = cluster_read arguments
	local uid=$1 message=$2 deadline=$((SECONDS + 120)) current
	shift 2
	while :; do
		if current=$(cluster_read "$@" --request-timeout=5s | jq -r '.metadata.uid'); then
			[[ $current == "$uid" ]] || return 0
			((SECONDS < deadline)) || die "$message"
		elif ((SECONDS >= deadline)); then
			if [[ $1 == kubeneuron ]]; then
				die "Could not confirm that installation $NAME is gone: the last read of kubeneuron/$NAME failed, 120 seconds after this run requested its delete. The uninstall stopped here and did not run the steps after it. Check with: kubectl get kubeneuron $NAME. Run the same uninstall again once it is gone; while it is still being deleted, a new run stops and changes nothing."
			fi
			die "Could not confirm that PVC $NS/$2 is gone: the last read of it failed, 120 seconds after this run requested its delete. The uninstall stopped here and did not run the steps after it. Check with: kubectl -n $NS get pvc $2. A PVC stays while a Pod uses it. Run the same uninstall again once it is gone."
		fi
		sleep 2
	done
}

# A claim stays while a Pod uses it.
delete_claim() { # $1 = name, $2 = uid, $3 = resourceVersion or ""; returns as delete_as_read
	local status=0 current
	delete_as_read "pvc/$1" "/api/v1/namespaces/$NS/persistentvolumeclaims/$1" "$2" "$3" || status=$?
	if ((status == 2)); then
		# A NotFound anywhere in the DELETE diagnostic is not proof that
		# this claim disappeared. Confirm it by name without deleting again.
		current=$(cluster_read pvc "$1" "$NS" | jq -r '.metadata.uid') || uninstall_read_failed "pvc/$NS/$1"
		[[ -n $current ]] || return 2
		[[ $current != "$2" ]] || die "Uninstall stopped: could not confirm that PVC $NS/$1 is gone: kubectl's answer to the delete had a NotFound error, but a read after it still shows this PVC. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl -n $NS get pvc $1. If the PVC is being deleted, wait until it is gone. Otherwise check its owners and the Pods that use it before you run the same uninstall again."
		say "kept pvc/$1: changed since it was read"
		changed_since_read=1
		return 1
	fi
	((status == 0)) || return "$status"
	wait_gone "$2" "PVC $NS/$1 is still there 120 seconds after it was deleted. Check which Pod still uses it, then run the uninstall again." pvc "$1" "$NS"
}

metrics_claim_labels() {
	cluster_read pvc "$metrics_claim" "$NS" | jq -r '.metadata |
		[.uid, .resourceVersion, .labels["app.kubernetes.io/instance"], .labels["app.kubernetes.io/component"],
		.labels["app.kubernetes.io/managed-by"]] | join("/")'
}

# Only metadata leaves the pipeline, including when the installer runs with -x.
secret_identity() {
	cluster_read secret "$1" "$NS" | jq -r '.metadata |
		[.name, .uid, .resourceVersion,
		([.labels["kubeneuron.io/installed-by"], .labels["kubeneuron.io/installation"]] | join("/")),
		([.labels["kubeneuron.io/managed-pki"], (.ownerReferences[]? | select(.controller == true) | .kind, .name)] | join("/"))] | @tsv'
}

installer_objects() {
	jq -r --arg name "$NAME" '
		(if .items then .items[] else . end) |
		select(.spec.kubeNeuronRef == $name and
			.metadata.labels["kubeneuron.io/installed-by"] == "install-sh" and
			(.metadata.labels["kubeneuron.io/installation"] // $name) == $name) |
		[.metadata.name, .metadata.uid, .metadata.resourceVersion] | @tsv'
}

other_objects() {
	kubeneuron_list "$1" -l "$2" | jq -r --arg name "$NAME" '
		.items[] | select(.spec.kubeNeuronRef == $name) | .metadata.name'
}

if ((UNINSTALL)); then
	uninstall_started=0
	past_root=0
	command -v curl >/dev/null || die "curl is required for uninstall"
	claim="$NAME-controller-state"
	# The Managed metrics store's claim outlives the installation (the
	# operator never deletes it). Only a claim labelled as this
	# installation's store is ever touched; an External store is not ours.
	metrics_claim="$NAME-metrics-store"
	metrics_uid=""
	metrics_labels=$(metrics_claim_labels) || uninstall_read_failed "pvc/$NS/$metrics_claim"
	if [[ $metrics_labels == */"$NAME"/metrics-store/kubeneuron-operator ]]; then
		metrics_uid=${metrics_labels%%/*}
	fi
	# Without the CRD this read fails too, and there can be no installation.
	if ! root=$(cluster_read kubeneuron "$NAME" ""); then
		crd_absent kubeneurons || die "Uninstall stopped: could not read kubeneuron/$NAME. This run changed nothing. Check with: kubectl get kubeneuron $NAME and kubectl get crd kubeneurons.kubeneuron.io. If the CRD is being deleted, wait until it is gone. Then run the same uninstall again."
		no_crd=1
		say "The CRD kubeneurons.kubeneuron.io is not in this cluster, so there is no KubeNeuron installation object to remove. This run goes on with what is left of installation $NAME."
	fi
	root_uid=$(jq -r '.metadata.uid' <<<"$root") || uninstall_read_failed "kubeneuron/$NAME"
	if [[ -n $root_uid ]]; then
		actual_ns=$(jq -r '.spec.namespace' <<<"$root") || uninstall_read_failed "kubeneuron/$NAME"
		[[ $actual_ns == "$NS" ]] || die "installation is in namespace $actual_ns; pass --namespace $actual_ns"
		deleting=$(jq -r '.metadata.deletionTimestamp // empty' <<<"$root") || uninstall_read_failed "kubeneuron/$NAME"
		if [[ -n $deleting ]]; then
			((DELETE_DATA)) && die "installation $NAME is already being deleted, so this run changed nothing. To see its finalizers: kubectl get kubeneuron $NAME -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone."
			die "installation $NAME is already being deleted, so this run changed nothing and cannot make sure its data is kept. To see its finalizers: kubectl get kubeneuron $NAME -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone."
		fi
	fi
	if [[ -n $root_uid ]] && ((DELETE_DATA == 0)); then
		operator_names=$(operator_namespaces) || die "Uninstall stopped: could not check for the operator Deployment. Check that your kubectl account can list Deployments across namespaces."
		[[ -n $operator_names ]] || die "Uninstall stopped: the KubeNeuron operator is not installed, so it cannot confirm that the stored data is kept. Nothing was removed. Install the operator again (release manifest or Helm chart) and repeat the uninstall, or, to delete the installation and its managed volume claims, repeat with --delete-data"
	fi
	# What the check found; without it, nothing is known.
	incident_check='{"unfinished":[],"replaced":[]}'
	if [[ -n $root_uid ]]; then
		# This snapshot cannot prevent new repairs before the controller stops.
		# With --skip-open-incident-check it still runs, and only warns.
		if check_output=$(check_open_incidents 2>/dev/null); then
			incident_check=$check_output
		else
			check_status=$?
			if ((SKIP_INCIDENT_CHECK)); then
				case $check_status in
				20) reason="this installation has no operator API token" ;;
				21) reason="the API token Secret '$check_output' in namespace '$NS' could not be read" ;;
				22) reason="no connection to Service '$NAME-controller' in namespace '$NS' could be opened" ;;
				*) reason="the controller API did not return the incident list" ;;
				esac
				warn "Open incidents were not checked: $reason. If a node replacement is in progress, this uninstall leaves its cloud changes without a record. Check with your cloud provider, as described in step 1 of \"Remove an installation and keep its data\" in docs/uninstall.md."
			else
				case $check_status in
				20) die "Uninstall stopped: this installation has no operator API token, so open incidents cannot be checked. Check with your cloud provider that no node replacement is in progress for this cluster, then repeat with --skip-open-incident-check" ;;
				21) secret_name=$check_output
					die "Uninstall stopped: KubeNeuron could not check for open incidents: the API token Secret '$secret_name' in namespace '$NS' could not be read. Check that your kubectl account can read it and try again, or repeat with --skip-open-incident-check" ;;
				22) die "Uninstall stopped: KubeNeuron could not check for open incidents: no connection to Service '$NAME-controller' in namespace '$NS' could be opened. Check that the controller Pod is running and try again, or repeat with --skip-open-incident-check" ;;
				*) die "Uninstall stopped: KubeNeuron could not check for open incidents: the controller API did not return the incident list. Check the controller's logs and try again, or repeat with --skip-open-incident-check" ;;
				esac
			fi
		fi
		risky_incidents=$(jq -r '[.unfinished[].id] | join(", ")' <<<"$incident_check")
		if [[ -n $risky_incidents ]]; then
			((SKIP_INCIDENT_CHECK)) || die "Uninstall stopped: these incidents have a cloud replacement in progress or waiting for the operator: $risky_incidents. Uninstalling now leaves their cloud changes (for example a resized pool or tags) without a record. Wait for a replacement in progress to finish. For one that waits for the operator, check the pool and run kubeneuronctl resolve <id> --cloud-operation-settled --reason \"<what you found>\". Then repeat the uninstall, or skip this check with --skip-open-incident-check"
			warn "$(jq -r '[.unfinished[] | .id + " (" + ([.records[] | .kind + (if .pool then ", pool " + .pool else "" end)] | join("; ")) + ")"] as $list |
				[.unfinished[].records[].kind] as $kinds |
				"These incidents have a cloud replacement in progress or waiting for the operator: " + ($list | join(", ")) +
				". This uninstall leaves their cloud changes without a record." +
				(if any($kinds[]; . == "add-first") then " After add-first the pool can still have the successor, an extra node that is billed, and on AKS the kubeneuron-successor tag. On AWS and GKE the old machine can also still exist and be billed when its group no longer lists it." else "" end) +
				(if any($kinds[]; . == "remove-first") then " After remove-first the pool can be a node larger or smaller than before, and on AKS keep the kubeneuron-replacing tag. On GKE the old machine can also still exist and be billed when its group no longer lists it." else "" end) +
				" Check each of these pools with your cloud provider, as described in step 1 of \"Remove an installation and keep its data\" in docs/uninstall.md."' <<<"$incident_check")"
		fi
	fi
	claim_record=$(cluster_read pvc "$claim" "$NS") || uninstall_read_failed "pvc/$NS/$claim"
	claim_uid=$(jq -r '.metadata.uid' <<<"$claim_record") || uninstall_read_failed "pvc/$NS/$claim"
	if [[ -n $claim_uid ]]; then
		# A run that deletes the data has nothing to keep: while the
		# installation is there, it deletes the claim after the controller
		# that uses it is gone, as for any other. With the installation
		# gone, such a run stops here too.
		deleting=$(jq -r '.metadata.deletionTimestamp // empty' <<<"$claim_record") || uninstall_read_failed "pvc/$NS/$claim"
		if ! { ((DELETE_DATA)) && [[ -n $root_uid ]]; } && [[ -n $deleting ]]; then
			((DELETE_DATA == 0)) || die "PVC $NS/$claim is already being deleted and there is no installation $NAME, so this run changed nothing. The PVC stays while a Pod uses it, and while it is there with no installation, every run stops here. Once the PVC is gone, run the uninstall again."
			die "PVC $NS/$claim is already being deleted, so this run changed nothing and cannot keep its data. The PVC stays while a Pod uses it, and a run that keeps the data stops here every time while the PVC is there. Once the PVC is gone, a new run goes on with nothing to retain."
		fi
		owners=$(jq -r '[.metadata.ownerReferences[]?.uid] | join(" ")' <<<"$claim_record") || uninstall_read_failed "pvc/$NS/$claim"
		retained_name=$(jq -r '.metadata.annotations["kubeneuron.io/retain-state-for"] // empty' <<<"$claim_record") || uninstall_read_failed "pvc/$NS/$claim"
		[[ ( -n $root_uid && $owners == "$root_uid" ) || ( -z $owners && $retained_name == "$NAME" ) ]] || die "PVC $NS/$claim is not owned by or retained for installation $NAME; this run changed nothing. To see its owners and annotations: kubectl -n $NS get pvc $claim -o jsonpath='{.metadata.ownerReferences}{\"\\n\"}{.metadata.annotations}'"
	fi
	# A PVC stays while a Pod that mounts it exists, even one that has
	# finished, so such a Pod, for example the restore helper, would stop a
	# run that deletes the PVC at that PVC, after everything else is gone. The
	# installation's own Pods go with it. A run that keeps the data deletes no
	# PVC.
	used_state="" used_metrics=""
	if ((DELETE_DATA)); then
		[[ -z $claim_uid ]] || used_state=$claim
		[[ -z $metrics_uid ]] || used_metrics=$metrics_claim
	fi
	if [[ -n $used_state$used_metrics ]]; then
		claim_users=$(cluster_read pods "" "$NS" | jq -r --arg ns "$NS" --arg name "$NAME" --arg own "${root_uid:+1}" \
			--arg state "$used_state" --arg metrics "$used_metrics" '
			.items[] | (.metadata.labels // {}) as $l |
			select($own == "" or (($l["app.kubernetes.io/instance"] == $name and
				$l["app.kubernetes.io/managed-by"] == "kubeneuron-operator" and
				($l["app.kubernetes.io/component"] == "controller" or $l["app.kubernetes.io/component"] == "metrics-store")) | not)) |
			.metadata.name as $pod |
			[.spec.volumes[]?.persistentVolumeClaim.claimName // empty | select(length > 0 and (. == $state or . == $metrics))] | unique[] |
			"Pod \($ns)/\($pod) uses PVC \($ns)/\(.)"') ||
			die "Uninstall stopped: could not list the Pods in namespace $NS to check which of them use the PVCs this run deletes. This run changed nothing. Check that your kubectl account can list Pods in $NS, then run the uninstall again."
		[[ -z $claim_users ]] || die "Uninstall stopped: ${claim_users//$'\n'/; }. This run changed nothing. Kubernetes can keep a PVC while a Pod that mounts it exists, also after the Pod has finished. Delete each of these Pods, for example the restore helper, or wait for one that is already being deleted to go, then run the uninstall again."
	fi
	if ((DELETE_DATA)); then
		say "PERMANENT DATA REMOVAL: SQLite PVC $NS/$claim, including incidents and audit history. External PostgreSQL is not deleted."
		[[ -z $metrics_uid ]] || say "PERMANENT DATA REMOVAL: metrics store PVC $NS/$metrics_claim. An External metrics store is not deleted."
		say "For the last installation this also permanently removes agent data in /var/lib/kube-neuron on nodes, including the event queue, action journal, read positions, state files and NVIDIA diagnostic bundles."
		say "The action journal exists only on the node; copy it first if you need the record."
		if ((ASSUME_YES == 0)); then
			[[ -t 0 ]] || die "use --yes to confirm --delete-data in non-interactive execution"
			read -r -p "Type '$NAME' to confirm: " confirmation
			[[ $confirmation == "$NAME" ]] || die "data deletion cancelled"
		fi
	elif [[ -n $root_uid && -n $claim_uid ]]; then
		# The operator observes this UID-bound request, removes its owner, and
		# keeps the marker. A stale reconcile therefore cannot reattach the PVC.
		claim_version=$(jq -r '.metadata.resourceVersion' <<<"$claim_record") || uninstall_read_failed "pvc/$NS/$claim"
		uninstall_started=1
		kubectl -n "$NS" annotate pvc "$claim" --resource-version="$claim_version" \
			"kubeneuron.io/retain-state-for=$NAME" "kubeneuron.io/retain-state-uid=$root_uid" --overwrite >/dev/null ||
			die "Uninstall stopped: could not confirm that PVC $NS/$claim was marked to be kept for installation $NAME. Installation $NAME was not removed and nothing was deleted. The mark can be on the PVC all the same. Check that your kubectl account can annotate PVCs in $NS, then run the same uninstall again: it reads the PVC again."
		deadline=$((SECONDS + 120))
		owners=pending
		while ((SECONDS < deadline)); do
			if ! observed=$(cluster_read pvc "$claim" "$NS" --request-timeout=5s); then
				owners=unknown
			elif [[ -n $observed ]] && jq -e --arg uid "$claim_uid" --arg root "$root_uid" --arg name "$NAME" '
				.metadata | .uid == $uid and .deletionTimestamp == null and (.ownerReferences | length == 0) and
				.annotations["kubeneuron.io/retain-state-for"] == $name and .annotations["kubeneuron.io/retain-state-uid"] == $root' <<<"$observed" >/dev/null; then
				owners=""
				break
			else
				owners=pending
			fi
			sleep 2
		done
		[[ $owners != unknown ]] || uninstall_read_failed "pvc/$NS/$claim"
		[[ -z $owners ]] || die "the operator did not release PVC $NS/$claim for retention within 120 seconds; installation $NAME was NOT removed and nothing was deleted. Check the installation's conditions: kubectl get kubeneuron $NAME -o jsonpath='{.status.conditions}', and the operator log: kubectl -n <namespace> logs deploy/kubeneuron-operator (operator namespace: ${operator_names//$'\n'/, }). Then run the uninstall again."
	fi
	cleanup_image=""
	agent_nodes=""
	agent_node_selector=""
	agent_tolerations=""
	unknown_nodes=""
	# 4 when the uninstall finished but did not confirm that it emptied
	# /var/lib/kube-neuron on a node where the agent ran.
	data_status=0
	pending_nodes=""
	confirmed_nodes=" "
	agent_selector="app.kubernetes.io/instance=$NAME,app.kubernetes.io/component in (agent,agent-detect,agent-detect-journal-var,agent-detect-journal-run)"
	if ((DELETE_DATA)) && [[ -n $root_uid ]]; then
		agent_nodes=$(agent_nodes_before_uninstall) || die "Uninstall stopped: could not list the nodes where this installation's agent runs. Nothing was removed. Check that your kubectl account can read DaemonSets and Pods in $NS and retry."
		other_roots=$(installation_names --field-selector "metadata.name!=$NAME") || die "Uninstall stopped: could not check for other KubeNeuron installations. Nothing was removed. Check that your kubectl account can list KubeNeuron objects and retry."
		root_agent=$(jq -ce '.spec.agent // {}' <<<"$root") || uninstall_read_failed "kubeneuron/$NAME"
		cleanup_image=$(jq -r '.image | strings' <<<"$root_agent") || uninstall_read_failed "kubeneuron/$NAME"
		agent_node_selector=$(jq -c '.nodeSelector // {}' <<<"$root_agent") || uninstall_read_failed "kubeneuron/$NAME"
		agent_tolerations=$(jq -c '.tolerations // []' <<<"$root_agent") || uninstall_read_failed "kubeneuron/$NAME"
		if [[ -z $other_roots ]]; then
			# A node whose agent Pod is gone still carries the mark.
			nodes_before=$(cluster_read nodes "" "") || die "Uninstall stopped: could not read the node list to find the nodes where this installation's agent ran. Nothing was removed. Check that your kubectl account can list Nodes and retry."
			marked_nodes=$(agent_data_marks <<<"$nodes_before" | cut -f1) || uninstall_read_failed "the node list"
			agent_nodes=$(printf '%s\n%s\n' "$agent_nodes" "$marked_nodes" | sed '/^$/d' | LC_ALL=C sort -u) || uninstall_read_failed "the node list"
			[[ -z $agent_node_selector ]] || unknown_nodes=$(unknown_agent_nodes "$agent_node_selector" "$agent_tolerations" "$agent_nodes" <<<"$nodes_before") || uninstall_read_failed "the node list"
			[[ -z $agent_nodes ]] || say "Agent data in /var/lib/kube-neuron will be emptied on these nodes: ${agent_nodes//$'\n'/, }. Keep this list: if the uninstall is interrupted, it is needed to finish the cleanup by hand."
			pending_nodes=$agent_nodes
			cleanup_step="preparing to remove the installation"
			trap 'report_interrupted_cleanup "$?"' EXIT
			trap 'exit 130' INT
			trap 'exit 143' TERM
		fi
	fi
	say "removing KubeNeuron installation '$NAME' (namespace $NS)"
	cleanup_step="removing the installation"
	# Only the installation checked above, by its uid alone: the operator
	# keeps changing its status. One that replaced it since stops the
	# uninstall before anything else is deleted.
	if [[ -n $root_uid ]]; then
		root_status=0
		if ! current=$(cluster_read kubeneuron "$NAME" ""); then
			uninstall_read_failed "kubeneuron/$NAME"
		elif [[ -z $current ]]; then
			root_status=2
		elif ! jq -e --arg uid "$root_uid" --arg ns "$NS" '
			.metadata.uid == $uid and .metadata.deletionTimestamp == null and .spec.namespace == $ns' <<<"$current" >/dev/null; then
			root_status=1
		else
			uninstall_started=1
			delete_if_unchanged "/apis/kubeneuron.io/v1alpha1/kubeneurons/$NAME" "$root_uid" "" "kubeneuron/$NAME" || root_status=$?
		fi
		if ((root_status == 1)); then
			# Nothing was done on the nodes either: no cleanup is left to report.
			pending_nodes=""
			die "Installation $NAME changed since this uninstall read it. Nothing was deleted. Check that it is the installation you mean, then run the uninstall again."
		fi
		if ((root_status == 0)); then
			wait_gone "$root_uid" "Installation $NAME is still there 120 seconds after it was deleted. To see its finalizers: kubectl get kubeneuron $NAME -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone; until then a new run stops and changes nothing." kubeneuron "$NAME" ""
			say "deleted kubeneuron/$NAME"
		fi
	fi
	# Stop every controller replica before restoring node labels. Deleting
	# the root returns before Kubernetes finishes deleting its dependants.
	past_root=1
	cleanup_step="waiting for the controller to stop"
	controller_selector="app.kubernetes.io/instance=$NAME,app.kubernetes.io/component=controller,app.kubernetes.io/managed-by=kubeneuron-operator"
	deadline=$((SECONDS + 120))
	while :; do
		if controller_deployment=$(cluster_read deployment "$NAME-controller" "$NS" --request-timeout=5s) &&
			controller_pods=$(pod_names -l "$controller_selector" --request-timeout=5s); then
			[[ -z $controller_deployment && -z $controller_pods ]] && break
		elif ((SECONDS >= deadline)); then
			uninstall_read_failed "the controller Deployment and Pods in namespace $NS"
		fi
		if ((SECONDS >= deadline)); then
			if ((DELETE_DATA)); then
				remaining="the checkpoint requests and notices on Pods; on the nodes, the journal directory label, the agent data, the NVIDIA GPU Operator components, the Karpenter do-not-disrupt annotation and the list of uncordon and taint commands; then the installation's playbooks, policies and Secrets, and the PVCs"
			else
				remaining="the checkpoint requests and notices on Pods; on the nodes, the journal directory label, the NVIDIA GPU Operator components, the Karpenter do-not-disrupt annotation and the list of uncordon and taint commands; then the installation's playbooks, policies and Secrets"
			fi
			die "installation $NAME is removed, but its controller is still present in namespace $NS after 120 seconds, so the uninstall stopped before its remaining steps: $remaining. Check: kubectl -n $NS get deployment $NAME-controller and kubectl -n $NS get pods -l $controller_selector. Run the uninstall again once they are gone."
		fi
		sleep 2
	done
	cleanup_step="waiting for the agents to stop"
	# Garbage collection can leave terminating agents on their host mounts.
	# After the deadline each remaining mount is checked before cleanup.
	if ((DELETE_DATA)) && [[ -n $agent_nodes ]]; then
		deadline=$((SECONDS + 120))
		while :; do
			if agent_pods=$(pod_names -l "$agent_selector" --request-timeout=5s); then
				if [[ -z $agent_pods ]] || ((SECONDS >= deadline)); then break; fi
			elif ((SECONDS >= deadline)); then
				uninstall_read_failed "the agent Pods in namespace $NS"
			fi
			sleep 2
		done
	fi
	# Another installation keeps using the shared journal label.
	cleanup_step="checking for other installations"
	remaining_installations=$(installation_names) || uninstall_read_failed "the KubeNeuron installations"
	# Cleanup from here on can write even if the root was already absent.
	uninstall_started=1
	if [[ -z $remaining_installations ]]; then
		cleanup_step="removing the journal directory label"
		remove_journal_labels
	else
		say "left the kubeneuron.io/journal-dir node label: another KubeNeuron installation uses it"
		# The operator, which the installations share, runs without its affinity
		# while one of them allows GPU nodes; once none of those that remain
		# does, it keeps running where it runs until install.sh runs again.
		if ! operator_affinity=$(operator_without_affinity) || ! others=$(kubeneurons_on_gpu_nodes); then
			say "Could not check whether the operator Deployment, which the remaining installations share, has no affinity while none of them allows GPU nodes. Check with:"
			printf '  %s\n' "kubectl get kubeneurons -o custom-columns=NAME:.metadata.name,ALLOW-GPU-NODES:.spec.controller.allowGPUNodes" \
				"kubectl -n kube-neuron get deployment kubeneuron-operator -o jsonpath='{.spec.template.spec.affinity}'"
			say "If no row of the first command shows true and the second command prints nothing, run install.sh for one of the remaining installations."
		elif [[ -n $operator_affinity && -z $(only_allowing "$others") ]]; then
			remaining_names=$(cut -f2 <<<"$others")
			say "The operator Deployment, which the remaining installations share, has no affinity, so the operator can run on a GPU node: no remaining KubeNeuron has spec.controller.allowGPUNodes: true. To apply the operator with its affinity, run install.sh for one of them, with --namespace where a namespace is named: ${remaining_names//$'\n'/, }"
		fi
	fi
	cleanup_step="removing the checkpoint requests and notices from Pods"
	remove_checkpoint_stamps "$remaining_installations" "$root_uid"
	cleanup_step="reading the node list"
	nodes=$(cluster_read nodes "" "") || uninstall_read_failed "the node list" "$?"
	if ((DELETE_DATA)) && another_installation; then
		pending_nodes=""
		say "Agent data in /var/lib/kube-neuron was retained because another KubeNeuron installation may use the same directory."
	elif ((DELETE_DATA)); then
		cleanup_step="checking mounts and cleaning agent data"
		cleanup_pods=()
		check_cleanup_pods=0
		unconfirmed=""
		emptied=0
		# With no installation left every mark is stale: also one the
		# controller set after the first read, and one an installation
		# removed earlier left behind.
		node_marks=$(agent_data_marks <<<"$nodes")
		marked_nodes=$(cut -f1 <<<"$node_marks" | sed '/^$/d')
		if [[ -n $root_uid ]]; then
			agent_nodes=$(printf '%s\n%s\n' "$agent_nodes" "$marked_nodes" | sed '/^$/d' | LC_ALL=C sort -u)
			pending_nodes=$agent_nodes
		fi
		if [[ -z $root_uid ]]; then
			if [[ -z $marked_nodes ]]; then
				say "The installation was already removed before this run, so this run does not know the nodes where its agent ran and did not empty /var/lib/kube-neuron. On a node where an earlier run of this uninstall emptied the directory, nothing is left to do. On each other node where the agent ran, after verifying no installation uses the directory, run: sudo rm -rf -- /var/lib/kube-neuron"
			else
				unconfirmed=${marked_nodes//$'\n'/, }
				say "The installation was already removed before this run, so this run did not empty /var/lib/kube-neuron. These nodes carry the mark of a KubeNeuron agent that ran there, which the uninstall removes only from a node it emptied: $unconfirmed. On each of them, after verifying no installation uses the directory, run: sudo rm -rf -- /var/lib/kube-neuron"
			fi
		elif [[ -z $agent_nodes ]]; then
			say "Emptied /var/lib/kube-neuron on 0 nodes."
		elif [[ -z $cleanup_image ]]; then
			unconfirmed=${agent_nodes//$'\n'/, }
			say "Node cleanup was skipped: the installation's agent image could not be determined. /var/lib/kube-neuron was not emptied on: $unconfirmed. After verifying no installation uses the directory, run on each of these nodes: sudo rm -rf -- /var/lib/kube-neuron"
		else
			while IFS= read -r node; do
				[[ -n $node ]] || continue
				if active_mounts=$(cluster_read pods "" "" -A --field-selector "spec.nodeName=$node" |
					jq -er '[.items[] | select(.status.phase != "Succeeded" and .status.phase != "Failed")
						| .spec.volumes[]? | select(.hostPath.path == "/var/lib/kube-neuron")] | length') &&
					[[ $active_mounts == 0 ]] && ! another_installation; then
					if pod=$(create_cleanup_pod "$node" "$cleanup_image"); then
						cleanup_pods+=("$pod")
						continue
					fi
					check_cleanup_pods=1
				fi
				unconfirmed="${unconfirmed:+$unconfirmed, }$node"
			done <<<"$agent_nodes"
			if ((${#cleanup_pods[@]})); then
				deadline=$((SECONDS + 50))
				for pod in "${cleanup_pods[@]}"; do
					IFS=$'\t' read -r pod_name pod_uid node <<<"$pod"
					while :; do
						phase=$(cleanup_phase "$pod_name" "$pod_uid" "$node") || phase=""
						[[ $phase != Succeeded && $phase != Failed ]] || break
						((SECONDS < deadline)) || break
						sleep 1
					done
					if [[ $phase == Succeeded ]]; then
						emptied=$((emptied + 1))
						confirmed_nodes+="$node "
					else
						unconfirmed="${unconfirmed:+$unconfirmed, }$node"
					fi
					if ! cleanup_phase "$pod_name" "$pod_uid" "$node" >/dev/null ||
						! delete_if_unchanged "/api/v1/namespaces/$NS/pods/$pod_name" "$pod_uid" "" "pod/$pod_name"; then
						check_cleanup_pods=1
					fi
				done
			fi
			if ((check_cleanup_pods)); then
				say "Check for remaining cleanup Pods in $NS."
			fi
			if [[ $emptied == 1 ]]; then
				say "Emptied /var/lib/kube-neuron on 1 node."
			else
				say "Emptied /var/lib/kube-neuron on $emptied nodes."
			fi
			[[ -z $unconfirmed ]] || say "Cleanup of /var/lib/kube-neuron was not confirmed on: $unconfirmed. After verifying no installation uses the directory, run on each of these nodes: sudo rm -rf -- /var/lib/kube-neuron"
		fi
		[[ -z $unconfirmed ]] || data_status=4
		# The mark goes only from a node this run emptied. On any other it
		# stays, with the command that removes it once the node is emptied.
		kept_marks=""
		while IFS=$'\t' read -r node keys; do
			[[ -n $node ]] || continue
			read -ra mark_keys <<<"$keys"
			removal="kubectl annotate node $node ${mark_keys[*]/%/-}"
			if [[ $confirmed_nodes == *" $node "* ]]; then
				kubectl annotate node "$node" "${mark_keys[@]/%/-}" >/dev/null ||
					say "Could not remove the agent data mark from node $node, which this run emptied. Remove it with: $removal"
			else
				kept_marks+="$removal"$'\n'
			fi
		done <<<"$node_marks"
		if [[ -n $kept_marks ]]; then
			say "The agent data mark was kept on each node this run did not empty. Once /var/lib/kube-neuron is empty on such a node, remove its mark with its command:"
			printf '%s' "$kept_marks"
		fi
		not_known=""
		while IFS= read -r node; do
			[[ -n $node && $'\n'$agent_nodes$'\n'$marked_nodes$'\n' != *$'\n'$node$'\n'* ]] || continue
			not_known="${not_known:+$not_known, }$node"
		done <<<"$unknown_nodes"
		[[ -z $not_known ]] || say "It is not known whether the agent ran on these nodes: they have neither an agent Pod nor the agent data mark, and the agent's node selector and tolerations match them now, so /var/lib/kube-neuron was not emptied on them: $not_known. Check each of them; where the directory exists and no installation uses it, run: sudo rm -rf -- /var/lib/kube-neuron"
		if [[ -n $agent_node_selector ]]; then
			say "A node where the agent ran only while no controller was running, or only under a controller of an earlier version, and that the agent's node selector or tolerations no longer match, such as a node tainted later, is not named here. Empty the directory on such a node the same way."
		else
			say "A node where the agent ran only while no controller was running, or only under a controller of an earlier version, is not named here: the agent's node selector could not be read. Empty the directory on such a node the same way."
		fi
	fi
	pending_nodes=""
	snapshots=$(jq -c '.items[] | select(.metadata.annotations["kubeneuron.io/quiesced-accelerator-stack"] != null)' <<<"$nodes") || uninstall_read_failed "the node list"
	while IFS= read -r node_snapshot; do
		[[ -n $node_snapshot ]] || continue
		restore_gpu_labels "$node_snapshot"
	done <<<"$snapshots"
	# A Node with the whole identity of a machine an incident's replacement
	# deleted is still that machine's: it goes with the machine and gets no
	# command to return it to service.
	# shellcheck disable=SC2016 # $node and $machines are jq variables
	node_marks='def handed_off: .metadata.annotations | has("kubeneuron.io/cordon-handoff");
		def pinned: .metadata.annotations | .["karpenter.sh/do-not-disrupt"] == "true" and
			(has("kubeneuron.io/cordon-restore") or has("kubeneuron.io/cordon-owners") or has("kubeneuron.io/cordon-reason"));
		def pin_action:
			if handed_off then "handoff"
			elif pinned then .metadata.annotations["kubeneuron.io/cordon-restore"] |
				if . == "" or . == "unschedulable" then "remove"
				elif . == "do-not-disrupt" or . == "unschedulable,do-not-disrupt" then "none"
				else "review" end
			else "none" end;
		def cordoned: .spec.unschedulable and (.metadata.annotations["kubeneuron.io/cordon-owners"] or .metadata.annotations["kubeneuron.io/cordon-reason"]);
		def tainted: any(.spec.taints[]?; .key == "kubeneuron.io/degraded");
		def replaced_by($machines): . as $node | first($machines[] | select(.node == $node.metadata.name and .node_uid == $node.metadata.uid and
			.provider_id == $node.spec.providerID and .boot_id == $node.status.nodeInfo.bootID)) // null;'
	restore_pins=1
	if another_installation; then restore_pins=0; fi
	checked_nodes=""
	snapshots=$(jq -c "$node_marks"'.items[] | select(handed_off or pinned or cordoned or tainted)' <<<"$nodes") || uninstall_read_failed "the node list"
	while IFS= read -r node_snapshot; do
		[[ -n $node_snapshot ]] || continue
		check_node_holds "$node_snapshot"
	done <<<"$snapshots"
	nodes=$(jq -sc '{items:.}' <<<"$checked_nodes")
	replaced_machines=$(jq -c '.replaced' <<<"$incident_check")
	node_commands=$(jq -r --argjson machines "$replaced_machines" "$node_marks"'
		def clear($key): .metadata as $m | select($m.annotations[$key] != null) |
			"kubectl annotate node " + $m.name + " " + $key + "-";
		.items[] | select(replaced_by($machines) == null) | .metadata.name as $n |
		(if cordoned then "kubectl uncordon " + $n,
			clear("kubeneuron.io/cordon-owners"), clear("kubeneuron.io/cordon-reason"), clear("kubeneuron.io/cordon-restore"),
			clear("kubeneuron.io/cordon-held"), clear("kubeneuron.io/cordon-held-owners"),
			clear("kubeneuron.io/cordon-unknown-owners"), clear("kubeneuron.io/cordon-unknown-pending") else empty end),
		(if tainted then "kubectl taint nodes " + $n + " kubeneuron.io/degraded-",
			clear("kubeneuron.io/degraded-owners"),
			clear("kubeneuron.io/degraded-unknown"), clear("kubeneuron.io/degraded-unknown-pending") else empty end)' <<<"$nodes")
	if [[ -n $node_commands ]]; then
		say "These nodes still have a KubeNeuron cordon or taint. Wait until the last KubeNeuron installation is gone, and check each node before returning it to service. Run only the commands for a cordon or taint you decide to remove, together with the annotation commands directly below it."
		printf '%s\n' "$node_commands"
	fi
	replaced_nodes=$(jq -r --argjson machines "$replaced_machines" "$node_marks"'
		[.items[] | select(cordoned or tainted) | .metadata.name as $n | replaced_by($machines) | select(. != null) |
		 $n + " (incident " + .incident + ")"] | join(", ")' <<<"$nodes")
	[[ -z $replaced_nodes ]] || say "These nodes still have a KubeNeuron cordon or taint, but an incident's replacement deleted their machines, so their Nodes should disappear on their own: $replaced_nodes. If one of them stays, check its machine with your cloud provider before returning it to service."
	# Include legacy objects without the new installation label, but never
	# delete one unless its actual reference names this installation.
	for resource in gpuplaybooks gpuremediationpolicies; do
		case $resource in
		gpuplaybooks) kind=gpuplaybook ;;
		gpuremediationpolicies) kind=gpuremediationpolicy ;;
		esac
		objects=$(
			for selector in "kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation=$NAME" "kubeneuron.io/installed-by=install-sh,!kubeneuron.io/installation"; do
				kubeneuron_list "$resource" -l "$selector" | installer_objects || exit 1
			done
		) || uninstall_read_failed "the $resource for installation $NAME"
		while IFS=$'\t' read -r object object_uid object_version; do
			[[ -n $object ]] || continue
			current=$(cluster_read "$resource" "$object" "") || uninstall_read_failed "$kind/$object"
			[[ -n $current ]] || continue
			current=$(installer_objects <<<"$current") || uninstall_read_failed "$kind/$object"
			if [[ $current != "$object"$'\t'"$object_uid"$'\t'"$object_version" ]]; then
				say "kept $kind/$object: changed since it was read"
				changed_since_read=1
				continue
			fi
			if delete_as_read "$kind/$object" "/apis/kubeneuron.io/v1alpha1/$resource/$object" "$object_uid" "$object_version"; then
				say "deleted $kind/$object"
			fi
		done <<<"$objects"
		# Every other one that names this installation is kept: one of the
		# user's own, and one labeled for another installation. Name each.
		objects=$(other_objects "$resource" 'kubeneuron.io/installed-by!=install-sh') ||
			say "could not check for $resource of installation $NAME that do not have the labels of install.sh; to see all of them: kubectl get $resource"
		while read -r object; do
			[[ -z $object ]] || say "kept $kind/$object: it does not have the labels of install.sh. If you do not need it, delete it with: kubectl delete $kind $object"
		done <<<"$objects"
		objects=$(other_objects "$resource" "kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation,kubeneuron.io/installation!=$NAME") ||
			say "could not check for $resource that name installation $NAME and have the labels of another one; to see all of them: kubectl get $resource --show-labels"
		while read -r object; do
			[[ -z $object ]] || say "kept $kind/$object: it names installation $NAME, but its labels say that install.sh created it for another one. If you do not need it, delete it with: kubectl delete $kind $object"
		done <<<"$objects"
	done
	# Only the Secrets this installation made are deleted, with or without
	# --delete-data: the ones install.sh created carry its labels, the TLS
	# material the operator issued its managed-pki label and this installation
	# as owner. Any other Secret under these names is kept: one somebody else
	# put there, one an install.sh from v1.0.0-rc.2 or earlier created without
	# labels, and one replaced without them. Nothing tells these apart.
	uninstall_secrets=("$NAME-operator-api-token" "$NAME-webhook-token" "$NAME-panel-users" "$NAME-panel-admin"
		"$NAME-controller-tls" "$NAME-controller-server-ca" "$NAME-agent-tls" "$NAME-agent-client-ca")
	secrets=$(
		for secret in "${uninstall_secrets[@]}"; do
			secret_identity "$secret" || exit 1
		done
	) ||
		die "Uninstall stopped: could not read the Secrets of installation '$NAME' in $NS, so none of them was deleted. Check that your kubectl account can read Secrets in $NS and run the uninstall again."
	kept_secrets=0
	while IFS=$'\t' read -r secret secret_uid secret_version installer issuer; do
		[[ -n $secret ]] || continue
		if [[ $installer == "install-sh/$NAME" || $issuer == "true/KubeNeuron/$NAME" ]]; then
			current=$(secret_identity "$secret") || uninstall_read_failed "secret/$NS/$secret"
			[[ -n $current ]] || continue
			if [[ $current != "$secret"$'\t'"$secret_uid"$'\t'"$secret_version"$'\t'"$installer"$'\t'"$issuer" ]]; then
				say "kept secret/$secret: changed since it was read"
				changed_since_read=1
				continue
			fi
			if delete_as_read "secret/$secret" "/api/v1/namespaces/$NS/secrets/$secret" "$secret_uid" "$secret_version"; then
				say "deleted secret/$secret"
			fi
		else
			say "kept secret/$secret: no install.sh label"
			kept_secrets=1
		fi
	done <<<"$secrets"
	((kept_secrets == 0)) || say "A Secret without the install.sh label may be someone else's, may come from an install.sh of v1.0.0-rc.2 or earlier, or may have lost the label when it was replaced. Delete one you no longer need with: kubectl -n $NS delete secret <name>"
	if ((DELETE_DATA)); then
		# Only the claim checked above. Deleting the root has already marked
		# it for deletion if the installation owned it, which changes its
		# resourceVersion, so only its uid is compared. If it is already
		# gone the installer cannot tell what removed it.
		if [[ -n $claim_uid ]]; then
			sqlite_gone="SQLite PVC $NS/$claim is gone; physical volume disposal follows its reclaim policy"
			current=$(cluster_read pvc "$claim" "$NS" | jq -r '.metadata.uid') || uninstall_read_failed "pvc/$NS/$claim"
			if [[ $current == "$claim_uid" ]]; then
				if delete_claim "$claim" "$claim_uid" ""; then
					say "deleted SQLite PVC $NS/$claim; physical volume disposal follows its reclaim policy"
				elif [[ $? == 2 ]]; then
					say "$sqlite_gone"
				fi
			elif [[ -n $current ]]; then
				say "kept pvc/$claim: changed since it was read"
				changed_since_read=1
			else
				say "$sqlite_gone"
			fi
		fi
		if [[ -n $metrics_uid ]]; then
			# Only the claim checked above, while it still has the labels of
			# this installation's store: one replaced or relabelled since is kept.
			metrics_gone="metrics store PVC $NS/$metrics_claim is gone"
			metrics_labels=$(metrics_claim_labels) || uninstall_read_failed "pvc/$NS/$metrics_claim"
			if [[ $metrics_labels == "$metrics_uid"/*/"$NAME"/metrics-store/kubeneuron-operator ]]; then
				metrics_version=${metrics_labels#*/}
				if delete_claim "$metrics_claim" "$metrics_uid" "${metrics_version%%/*}"; then
					say "deleted metrics store PVC $NS/$metrics_claim"
				elif [[ $? == 2 ]]; then
					say "$metrics_gone"
				fi
			elif [[ -n $metrics_labels ]]; then
				say "kept pvc/$metrics_claim: changed since it was read"
				changed_since_read=1
			else
				say "$metrics_gone"
			fi
		fi
	else
		say "Agent data was left in /var/lib/kube-neuron on every node where the agent ran, control-plane nodes included: the event queue, the action journal, read positions and state files, and any NVIDIA diagnostic bundles collected there. Delete this directory on each node if you no longer need it and no other KubeNeuron installation in the cluster uses it."
		say "retained SQLite PVC $NS/$claim and its data (if present); reinstall with the same name, namespace and storage settings"
		[[ -z $metrics_uid ]] || say "retained metrics store PVC $NS/$metrics_claim: the metrics of its retention period, including node names. Erase them with: kubectl delete pvc $metrics_claim -n $NS"
	fi
	((changed_since_read == 0)) || say "An object that changed after the uninstall read it was kept. Run the uninstall again; it checks the object once more."
	say "This script leaves CRDs, the installation namespace and any external database untouched."
	say "Do not delete the full install manifest if you want to keep the data: it deletes the kube-neuron namespace, including any retained volume claims in it, and all KubeNeuron CRDs and custom resources in the cluster."
	if [[ $NS != kube-neuron ]] && ((DELETE_DATA == 0)); then
		say "The volume claims retained by this uninstall are in namespace '$NS', which the install manifest does not delete."
	fi
	if ! operator_ns=$(operator_namespaces); then
		say "Could not check which operator Deployments remain. Inspect the Deployments before removing operator resources."
		exit "$data_status"
	fi
	[[ -n $operator_ns ]] || exit "$data_status"
	if [[ $operator_ns == *$'\n'* ]]; then
		say "Multiple operator Deployments remain. Check which installations use each operator before removing it."
		exit "$data_status"
	fi
	say "If no other KubeNeuron installation needs this operator, remove only the operator and its permissions:"
	cat <<COMMANDS
kubectl -n $operator_ns delete deployment/kubeneuron-operator serviceaccount/kubeneuron-operator role/kubeneuron-operator-leader-election rolebinding/kubeneuron-operator-leader-election rolebinding/kubeneuron-operator-namespace --ignore-not-found
kubectl -n default delete role/kubeneuron-operator-root-events rolebinding/kubeneuron-operator-root-events role/kubeneuron-operator-node-events rolebinding/kubeneuron-operator-node-events --ignore-not-found
kubectl -n kube-system delete role/kubeneuron-operator-autoscaler-status rolebinding/kubeneuron-operator-autoscaler-status --ignore-not-found
kubectl delete clusterrole/kubeneuron-operator clusterrole/kubeneuron-operator-namespace clusterrole/kubeneuron-operator-dcgm-exporter clusterrole/kubeneuron-controller-base clusterrole/kubeneuron-controller-checkpoint clusterrole/kubeneuron-controller-dra clusterrole/kubeneuron-controller-context-batch clusterrole/kubeneuron-controller-context-kueue clusterrole/kubeneuron-controller-context-ray clusterrole/kubeneuron-role-diagnostics-extended clusterrole/kubeneuron-role-disruption-budget-approver clusterrolebinding/kubeneuron-operator --ignore-not-found
COMMANDS
	# Kubernetes 1.29 does not serve the kind, and the manifest alone does not
	# make the policy. A read that failed for another reason prints the command.
	policy=$(cluster_read validatingadmissionpolicy kubeneuron-operator-grants "") || policy=unknown
	case $policy in
	'') ;;
	*) echo "kubectl delete validatingadmissionpolicybinding/kubeneuron-operator-grants validatingadmissionpolicy/kubeneuron-operator-grants --ignore-not-found" ;;
	esac
	# The bindings install.sh made in the other installation namespaces and
	# where dcgm-exporter runs.
	bindings=$(cluster_read rolebindings "" "" --all-namespaces -l app.kubernetes.io/name=kube-neuron,app.kubernetes.io/component=operator |
		jq -r '.items[] | [.metadata.namespace, .metadata.name] | @tsv') || bindings=""
	while read -r namespace binding; do
		case "$namespace/$binding" in
		"$operator_ns/kubeneuron-operator-namespace") ;;
		*/kubeneuron-operator-namespace|*/kubeneuron-operator-dcgm-exporter)
			echo "kubectl -n $namespace delete rolebinding/$binding --ignore-not-found" ;;
		esac
	done <<<"$bindings"
	exit "$data_status"
fi

work=$(mktemp -d); trap 'rm -rf "$work"' EXIT

say "preflight"
# A missing CRD prints nothing. An existing, unmarked CRD prints its name.
release_line=$(kubectl get crd kubeneurons.kubeneuron.io --ignore-not-found \
	-o jsonpath='{.metadata.name}{"/"}{.metadata.annotations.kubeneuron\.io/release-line}') || die "could not read the KubeNeuron CRD"
case "$release_line" in
	""|kubeneurons.kubeneuron.io/v1) ;;
	*) die "Upgrading from 0.x releases is not supported. Uninstall the 0.x installation, then install v1.0." ;;
esac
if ! default_class=$(cluster_read storageclasses "" "" |
	jq 'any(.items[]; .metadata.annotations["storageclass.kubernetes.io/is-default-class"] == "true")'); then
	echo "  WARNING: could not read the StorageClasses, so this run does not know whether there is a default one. Without a default StorageClass the SQLite and metrics store PVCs stay Pending. Check with: kubectl get storageclass" >&2
elif [[ $default_class != true ]]; then
	echo "  WARNING: no default StorageClass — the SQLite and metrics store PVCs will stay Pending until one exists" >&2
fi

# The Deployment is shared by installations. Preserve its permission across
# manifest upgrades, including upgrades requested by another installation.
operator_args() {
 cluster_read deployment kubeneuron-operator kube-neuron |
   jq -r '.spec.template.spec.containers[] | select(.name == "operator") | .args[]?'
}
operator_permission() {
 local arg value=false
 while IFS= read -r arg; do
   case "$arg" in
     --allow-node-level-actions|--allow-node-level-actions=true) value=true ;;
     --allow-node-level-actions=false) value=false ;;
   esac
 done
 echo "$value"
}
previous_args=$(operator_args) ||
	die "Install stopped: could not read Deployment kube-neuron/kubeneuron-operator. This run changed nothing. Check that kubectl can read it, then run the same command again."
previous_permission=$(operator_permission <<<"$previous_args")

# The operator and the controller stay off GPU nodes, labelled
# nvidia.com/gpu.present=true, nvidia.com/gpu=true (NVIDIA's guide for Oracle
# Kubernetes Engine), cloud.google.com/gke-accelerator,
# eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true
# (the Neuron device plugin) or karpenter.azure.com/sku-gpu-manufacturer: the
# kubelet of a node can get the token of the Pods on it. --allow-gpu-nodes is
# for a cluster where every node has a GPU; a KubeNeuron with
# spec.controller.allowGPUNodes is how a re-run remembers it. off_gpu_labels
# selects the nodes without these labels, as the operator's affinity does,
# for every check of GPU nodes below.
off_gpu_labels='nvidia.com/gpu.present!=true,!cloud.google.com/gke-accelerator,!eks.amazonaws.com/instance-gpu-count,!karpenter.azure.com/sku-gpu-manufacturer,nvidia.com/gpu!=true,neuron.amazonaws.com/present!=true'
# The same without the Neuron label, for the NVIDIA host tooling line:
# a Neuron node is not a GPU node there.
off_nvidia_gpu_labels='nvidia.com/gpu.present!=true,!cloud.google.com/gke-accelerator,!eks.amazonaws.com/instance-gpu-count,!karpenter.azure.com/sku-gpu-manufacturer,nvidia.com/gpu!=true'
# gpu_node_count prints how many nodes have a GPU: one of these labels or, on
# a node without them, a label of AKS GPU nodes (kubernetes.azure.com/accelerator,
# or karpenter.azure.com/sku-gpu-name with node auto-provisioning) or the
# resource nvidia.com/gpu, which the NVIDIA device plugin advertises, at any
# count; the line of a node with none of these is empty. It fails if it
# cannot read the nodes.
gpu_node_count() {
	local all others
	all=$(kubectl get nodes -o name | wc -l) &&
		others=$(kubectl get nodes -l "$off_nvidia_gpu_labels" \
			-o jsonpath='{range .items[*]}{.metadata.labels.kubernetes\.azure\.com/accelerator}{.metadata.labels.karpenter\.azure\.com/sku-gpu-name}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' |
			awk '$0 == "" { n++ } END { print n + 0 }') ||
		return 1
	echo $((all - others))
}
gpu_nodes_advice="Add a node without a GPU, or allow GPU nodes: run install.sh again with --allow-gpu-nodes"
# A re-run keeps GPU nodes allowed for the controller only where the
# installation it updates allows them: another KubeNeuron's setting is that
# one's own. The operator is shared by the installations of the cluster, so
# it stays allowed on GPU nodes while any of them allows them. A read that
# fails stops the run: taken as "not allowed", it would move the operator.
OPERATOR_ON_GPU_NODES=$ALLOW_GPU_NODES
crd_kubeneurons=$(kubectl get crd kubeneurons.kubeneuron.io --ignore-not-found -o name) ||
	die "could not check whether the KubeNeuron resource type exists, so this run changed nothing. Check that your kubectl account can read CustomResourceDefinitions and retry."
# An installation stays in its spec.namespace, which cannot change. A re-run
# with another --namespace, or without it, would write Secrets into the wrong
# namespace and wait for a controller that is not there.
if [[ -n $crd_kubeneurons ]]; then
	installed_ns=$(kubectl get kubeneuron "$NAME" --ignore-not-found -o jsonpath='{.spec.namespace}') ||
		die "could not read KubeNeuron $NAME to check its namespace, so this run changed nothing. Check that your kubectl account can read KubeNeuron objects and retry."
	[[ -z $installed_ns || $installed_ns == "$NS" ]] ||
		die "KubeNeuron $NAME is in namespace $installed_ns, not $NS, so this run changed nothing. To update it, run install.sh again with --namespace $installed_ns"
fi
if [[ -n $crd_kubeneurons ]] && ((ALLOW_GPU_NODES == 0)); then
	allowing=$(kubeneurons_on_gpu_nodes) ||
		die "could not read the KubeNeuron resources of the cluster to see whether one allows GPU nodes, so this run changed nothing. Check that your kubectl account can list KubeNeuron objects and retry."
	allowing=$(only_allowing "$allowing")
	if grep -Fxq -- "$NAME" < <(cut -f1 <<<"$allowing"); then
		say "GPU nodes stay allowed for the operator and the controller: KubeNeuron $NAME has spec.controller.allowGPUNodes: true"
		ALLOW_GPU_NODES=1 OPERATOR_ON_GPU_NODES=1
	elif [[ -n $allowing ]]; then
		others_allowing=$(cut -f2 <<<"$allowing")
		others_allowing=${others_allowing//$'\n'/, }
		OPERATOR_ON_GPU_NODES=1
	fi
fi
# This run gives an operator that runs without an affinity its affinity: say so.
operator_affinity=""
if ((OPERATOR_ON_GPU_NODES == 0)); then
	operator_affinity=$(operator_without_affinity) ||
		die "could not read the operator Deployment in namespace kube-neuron, so this run changed nothing. Check that your kubectl account can read Deployments there and retry."
fi
if ((ALLOW_GPU_NODES == 0)); then
	all_nodes=$(kubectl get nodes -o name | wc -l)
	off_gpu_nodes=$(kubectl get nodes -l "$off_gpu_labels" -o name | wc -l)
	if ((all_nodes > 0 && off_gpu_nodes == 0)); then
		# The setting of another KubeNeuron is that one's own: say so, as a
		# run for it went on where this one stops.
		[[ -z ${others_allowing:-} ]] ||
			die "Every node of this cluster has a GPU, and the controller of $NAME does not run on GPU nodes: spec.controller.allowGPUNodes of another KubeNeuron does not apply to it. $gpu_nodes_advice"
		die "Every node of this cluster has a GPU, and the operator and the controller do not run on GPU nodes by default. $gpu_nodes_advice"
	fi
	# Said once the run goes on: it applies the operator as these lines say.
	if [[ -n ${others_allowing:-} ]]; then
		say "The operator, which the installations of this cluster share, is applied without its affinity and can run on GPU nodes: spec.controller.allowGPUNodes is true on KubeNeuron $others_allowing. The controller of $NAME is still kept off GPU nodes."
	elif [[ -n $operator_affinity ]]; then
		say "The operator, which the installations of this cluster share, is applied with its affinity: no KubeNeuron has spec.controller.allowGPUNodes: true."
	fi
	# The label AKS puts on the GPU nodes of its node pools is not in the
	# operator's affinity, and AKS does not taint these nodes itself. The GPU
	# nodes that AKS node auto-provisioning made had neither that label nor a
	# taint, but karpenter.azure.com/sku-gpu-name and the maker of their GPUs,
	# which the affinity excludes; one without the maker is listed by its
	# NodePool, in karpenter.sh/nodepool. A NoSchedule or NoExecute taint keeps
	# the Pods off, unless it goes away again: one that Kubernetes or Karpenter
	# set itself, as on a cordoned node or one that is starting, or
	# node.cilium.io/agent-not-ready, which a node has until Cilium runs on it.
	untainted_aks_gpu_nodes=$(for gpu_label in kubernetes.azure.com/accelerator karpenter.azure.com/sku-gpu-name; do
		kubectl get nodes -l "$gpu_label,$off_gpu_labels" \
			-o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels.kubernetes\.azure\.com/agentpool}{"\t"}{.metadata.labels.karpenter\.sh/nodepool}{"\t"}{range .spec.taints[*]}{.key}:{.effect} {end}{"\n"}{end}'
	done |
		awk -F '\t' '
			$1 in seen { next }
			{
				seen[$1] = 1
				tainted = 0
				n = split($4, taints, " ")
				for (i = 1; i <= n; i++) {
					split(taints[i], taint, ":")
					if (taint[1] ~ /^(node\.(cloudprovider\.)?kubernetes\.io|karpenter\.sh)\// || taint[1] == "node.cilium.io/agent-not-ready") continue
					if (taint[2] == "NoSchedule" || taint[2] == "NoExecute") tainted = 1
				}
				if (tainted) next
				if ($3 != "") group = "NodePool " $3
				else if ($2 != "") group = "pool " $2
				else { lines[++count] = "  node " $1; next }
				if (!(group in nodes)) groups[group] = ++count
				nodes[group]++
			}
			END {
				for (group in groups) lines[groups[group]] = "  " group ": " nodes[group] " node(s)"
				for (i = 1; i <= count; i++) print lines[i]
			}
		')
	if [[ -n $untainted_aks_gpu_nodes ]]; then
		# Each kind of line gets its own advice: a NodePool of node
		# auto-provisioning takes the taint in its template, a pool of AKS by
		# az. Node auto-provisioning is named only when a NodePool is listed.
		listed=$'\n'$untainted_aks_gpu_nodes
		header="AKS GPU nodes (label kubernetes.azure.com/accelerator) without a NoSchedule or NoExecute taint:"
		taint_on="each pool" toleration_in="in the pool"
		node_pool_advice="For a NodePool of node auto-provisioning, add the taint in its spec.template.spec.taints; the nodes it creates from then on get it:"$'\n'"  kubectl edit nodepool <name>"
		advice="Microsoft documents this command for an existing pool, with sku=gpu:NoSchedule as an example:"$'\n'"  az aks nodepool update --resource-group <group> --cluster-name <cluster> --name <pool> --node-taints sku=gpu:NoSchedule"
		if [[ $listed == *$'\n  NodePool '* ]]; then
			header="AKS GPU nodes without a NoSchedule or NoExecute taint (label kubernetes.azure.com/accelerator, or karpenter.azure.com/sku-gpu-name on nodes of node auto-provisioning):"
			if [[ $listed == *$'\n  pool '* || $listed == *$'\n  node '* ]]; then
				taint_on="each pool and NodePool" toleration_in="in the pool or NodePool" advice="$node_pool_advice"$'\n'"For a pool, $advice"
			else
				taint_on="each NodePool" toleration_in="in the NodePool" advice=$node_pool_advice
			fi
		fi
		warn "$(printf '%s\n' \
			"$header" \
			"$untainted_aks_gpu_nodes" \
			"The operator, the controller and the observability Pods can be scheduled on these nodes: KubeNeuron keeps them only off nodes labelled nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer, and these nodes have none of those labels. Taints that Kubernetes or Karpenter set themselves, as on a cordoned node, and node.cilium.io/agent-not-ready, which a node has until Cilium runs on it, do not count. The kubelet of a node can read the Secrets of the Pods on it. To keep these Pods off, put a taint on $taint_on above. GPU workloads $toleration_in then need a toleration for it; the agents installed by install.sh already tolerate every taint. install.sh sees only the nodes that exist now. A GPU pool that has no nodes at the moment needs the taint too, and a pool you add later needs it when you create it. Look at the taints the pool already has before you change them. $advice")"
	fi
fi
# Applies a manifest file: where GPU nodes are allowed for the operator, its
# Deployment loses its affinity before it is applied, so no Pod that cannot be
# scheduled is rolled out first, and the next apply removes nothing.
apply_operator_manifest() { # $1 = file
	if ((OPERATOR_ON_GPU_NODES == 0)); then
		kubectl apply -f "$1" >/dev/null
		return
	fi
	awk '
		/^---/ { deployment = 0; operator = 0; skip = -1 }
		/^kind: Deployment$/ { deployment = 1 }
		/^  name: kubeneuron-operator$/ { operator = 1 }
		skip >= 0 {
			if ($0 ~ /^[[:space:]]*$/) next
			match($0, /^ */)
			if (RLENGTH > skip) next
			skip = -1
		}
		deployment && operator && /^ *affinity:$/ { match($0, /^ */); skip = RLENGTH; next }
		{ print }
	' "$1" | kubectl apply -f - >/dev/null
}

# What the operator's ServiceAccount may bind, on Kubernetes 1.30 or later. It
# is a COPY of config/admission/operator_grants_policy.yaml, whose comment says
# what the API server refuses with it and what it does not cover: the release
# installer has no checkout to read it from, and the release manifest leaves
# it out, because Kubernetes 1.29 does not serve the kind.
# internal/operator/grants_policy_test.go pins the two together.
operator_grants_policy() {
	cat <<'POLICY'
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: kubeneuron-operator-grants
  labels:
    app.kubernetes.io/name: kube-neuron
    app.kubernetes.io/component: operator
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["rbac.authorization.k8s.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE"]
        resources: ["clusterrolebindings", "rolebindings"]
      - apiGroups: [""]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE"]
        resources: ["secrets"]
  matchConditions:
    - name: operator
      expression: request.userInfo.username == "system:serviceaccount:kube-neuron:kubeneuron-operator"
  variables:
    # The one subject of a binding, when it is a controller ServiceAccount in
    # an installation namespace.
    - name: controllerSubject
      expression: >-
        has(object.subjects) && size(object.subjects) == 1 &&
        object.subjects[0].kind == "ServiceAccount" &&
        object.subjects[0].name.endsWith("-controller") &&
        authorizer.group("").resource("serviceaccounts").namespace(object.subjects[0].namespace).check("create").allowed()
  validations:
    - expression: request.resource.resource != "secrets" || object.type != "kubernetes.io/service-account-token"
      message: the KubeNeuron operator does not make ServiceAccount token Secrets
    - expression: >-
        request.resource.resource != "clusterrolebindings" ||
        object.roleRef.name.startsWith("kubeneuron-controller-")
      message: the KubeNeuron operator binds no ClusterRole other than kubeneuron-controller-<role>
    - expression: >-
        request.resource.resource != "clusterrolebindings" ||
        !has(object.subjects) || size(object.subjects) == 0 ||
        (variables.controllerSubject &&
        object.metadata.name == object.subjects[0].name + object.roleRef.name.replace("kubeneuron-controller", "", 1))
      message: >-
        the KubeNeuron operator binds a controller ClusterRole only to the ServiceAccount <name>-controller
        in an installation namespace, in the ClusterRoleBinding <name>-controller-<role>
    - expression: >-
        request.resource.resource != "rolebindings" ||
        (object.roleRef.kind == "Role" && variables.controllerSubject)
      message: >-
        the KubeNeuron operator binds a Role only to the ServiceAccount <name>-controller
        in an installation namespace, and no ClusterRole in a RoleBinding
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: kubeneuron-operator-grants
  labels:
    app.kubernetes.io/name: kube-neuron
    app.kubernetes.io/component: operator
spec:
  policyName: kubeneuron-operator-grants
  validationActions: ["Deny"]
POLICY
}

# kubectl wait can fail while a new CRD's conditions are still null.
# This installer also runs on its own, without the helpers in hack/.
wait_for_crd() {
	local crd=$1 deadline=$((SECONDS + 60)) state remaining
	while :; do
		remaining=$((deadline - SECONDS))
		((remaining > 0)) || die "timed out waiting for $crd to become Established"
		state=$(kubectl get "$crd" --request-timeout="${remaining}s" \
			-o 'go-template={{range .status.conditions}}{{if eq .type "Established"}}{{.status}}{{end}}{{end}}' 2>/dev/null) ||
			die "could not read $crd while waiting for Established"
		[[ $state == True ]] && return 0
		sleep 1
	done
}

say "installing CRDs and the operator"
if [[ -n $MANIFEST ]]; then
	apply_operator_manifest "$MANIFEST"
elif [[ -n $VERSION ]]; then
	[[ $VERSION == latest ]] && VERSION=$(resolve_latest)
	say "using release $VERSION"
	fetch_manifest "$VERSION" "$work/install.yaml"
	apply_operator_manifest "$work/install.yaml"
elif [[ -n $repo_root ]]; then
	kubectl apply -k "$repo_root/config/crd" >/dev/null
	kubectl apply -f "$repo_root/config/default/namespace.yaml" >/dev/null
	kubectl apply -k "$repo_root/config/rbac" >/dev/null
	apply_operator_manifest "$repo_root/config/default/operator_deployment.yaml"
else
	die "not in a repo checkout — pass --version vX.Y.Z (or latest), or --manifest FILE"
fi
namespace_found=$(cluster_read namespace "$NS" "") || install_read_failed "namespace $NS"
[[ -n $namespace_found ]] || kubectl create namespace "$NS" >/dev/null
for crd in kubeneurons gpuplaybooks gpuremediationpolicies; do
	wait_for_crd "crd/$crd.kubeneuron.io"
done

# A re-run changes nothing an installation already has: its tokens (clients
# and the Alertmanager or vmalert holding them keep working), its panel
# users and its KubeNeuron, of which only the images and an explicit
# --observability are updated.
existing_root=$(cluster_read kubeneuron "$NAME" "") || install_read_failed "KubeNeuron $NAME"
existing_cr=""
[[ -z $existing_root ]] || existing_cr=kubeneuron.kubeneuron.io/$NAME
if [[ -z $existing_cr && $REQUESTED_PACK == bare-metal-alpha ]]; then
 say "--policy-pack bare-metal-alpha enables node-level actions on the operator and on this installation (Alpha, not validated on real hardware). These actions can reboot hosts and reset GPUs."
 previous_permission=true
fi
# Only the operator's permission: this installation's spec, policy pack and
# execution mode stay as they are.
if [[ $ALLOW_NODE_LEVEL == true ]]; then
 warn "--allow-node-level-actions allows node-level actions on the operator, for every installation in this cluster. An installation uses them only once its spec.safety.nodeLevelActions and spec.agent.hostTooling are set; then a recovery policy can reboot a node and reset its GPUs, and the agent runs privileged. This does not change this installation, and its execution mode stays as it is."
 previous_permission=true
fi
current_args=$(operator_args) || install_read_failed "Deployment kube-neuron/kubeneuron-operator"
# One JSON patch of the operator container, which it checks by name first.
# The Go template owns $i and $c.
# shellcheck disable=SC2016
operator_index=$(kubectl -n kube-neuron get deployment kubeneuron-operator \
  -o 'go-template={{range $i,$c := .spec.template.spec.containers}}{{if eq $c.name "operator"}}{{$i}}{{end}}{{end}}')
[[ $operator_index =~ ^[0-9]+$ ]] || die "operator container missing from deployment"
path="/spec/template/spec/containers/$operator_index"
patch=""
if [[ $previous_permission == true && $(operator_permission <<<"$current_args") != true ]]; then
 patch+=",{\"op\":\"add\",\"path\":\"$path/args/-\",\"value\":\"--allow-node-level-actions=true\"}"
fi

# The operator manages installations in the namespaces of its
# --installation-namespaces and looks for dcgm-exporter in those of
# --dcgm-exporter-namespaces, with a RoleBinding in each. A re-run keeps the
# namespaces it had and adds this installation's, the namespace of every
# KubeNeuron in the cluster, as after an upgrade from a release whose operator
# worked in all of them, and each namespace where a dcgm-exporter Service
# runs. An installation namespace that no longer exists is left out. A
# dcgm-exporter namespace is kept, for a GPU Operator installed later; a
# re-run makes its RoleBinding once it exists. An operator without these
# flags is of an earlier release, which works in every namespace.
flag_values() { # $1 = flag: its comma-separated values in the arguments on stdin, one per line
 local arg
 while IFS= read -r arg; do
   if [[ $arg == "$1="* ]]; then
     tr ',' '\n' <<<"${arg#"$1="}"
   fi
 done
}
replace_flag() { # $1 = flag, $2 = value: JSON patch operations that set every argument of the flag
 local arg index=0
 while IFS= read -r arg; do
   if [[ $arg == "$1="* ]]; then
     printf ',{"op":"test","path":"%s/args/%d","value":"%s"},{"op":"replace","path":"%s/args/%d","value":"%s=%s"}' \
       "$path" "$index" "$arg" "$path" "$index" "$1" "$2"
   fi
   index=$((index + 1))
 done <<<"$current_args"
}
kubeneuron_fields() { # $1 = jq path of a field: its value in every KubeNeuron that has one, one per line
 cluster_read kubeneurons "" "" | jq -r ".items[] | $1 // empty"
}
namespace_list() { # names on stdin, each once, sorted, comma-separated; "existing" keeps those that exist
 local name
 sort -u | while IFS= read -r name; do
   if [[ -n $name ]] && { [[ ${1:-} != existing ]] || grep -Fxq -- "$name" <<<"$cluster_namespaces"; }; then
     printf '%s\n' "$name"
   fi
 done | paste -sd, -
}
operator_rolebinding() { # $1 = name of the ClusterRole and of the RoleBinding, $2 = namespace
 kubectl -n "$2" create rolebinding "$1" --clusterrole="$1" --serviceaccount=kube-neuron:kubeneuron-operator --dry-run=client -o yaml |
   kubectl label --local -f - app.kubernetes.io/name=kube-neuron app.kubernetes.io/component=operator -o yaml |
   kubectl apply -f - >/dev/null
}
if grep -q -- '^--installation-namespaces=' <<<"$current_args"; then
 # A list without this installation's own namespace is not the whole list.
 if ! cluster_namespaces=$(cluster_read namespaces "" "" | jq -r '.items[].metadata.name'); then
   die "could not list the namespaces of the cluster. This step needs a kubectl account that may list namespaces"
 fi
 grep -Fxq -- "$NS" <<<"$cluster_namespaces" ||
   die "Install stopped: the list of namespaces that kubectl returned does not contain $NS, the namespace of this installation, so this run did not use the list. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl get namespace $NS. If the namespace is there, run the same command again. If it is not, it was removed while this run was going; the same command creates it again."
 installation_namespaces=$({
   flag_values --installation-namespaces <<<"$previous_args"
   flag_values --installation-namespaces <<<"$current_args"
   echo "$NS"
   kubeneuron_fields .spec.namespace
 } | namespace_list existing) || die "could not read the namespaces of the KubeNeuron installations. This step needs a kubectl account that may list kubeneurons"
 dcgm_services=$({ echo nvidia-dcgm-exporter; kubeneuron_fields .spec.observability.collector.dcgmExporter.serviceName; } | sort -u) ||
   die "could not read the dcgm-exporter Service names of the KubeNeuron installations. This step needs a kubectl account that may list kubeneurons"
 # The group's status is that of its last command only, so each read ends
 # it: a read that failed must not leave a shorter list.
 dcgm_namespaces=$({
   flag_values --dcgm-exporter-namespaces <<<"$previous_args"
   flag_values --dcgm-exporter-namespaces <<<"$current_args"
   kubeneuron_fields .spec.observability.collector.dcgmExporter.namespace || exit 1
   while IFS= read -r service; do
     if [[ -n $service ]]; then
       cluster_read services "" "" --all-namespaces --field-selector "metadata.name=$service" |
         jq -r '.items[] | .metadata.namespace // error("missing namespace")' || exit 1
     fi
   done <<<"$dcgm_services"
 } | namespace_list) || die "could not look for dcgm-exporter Services. This step needs a kubectl account that may list kubeneurons and may list services in all namespaces"
 # Split on the commas: namespace names have no spaces or wildcards, and an
 # empty list, unlike an empty array in bash 3.2 as on macOS, is no error.
 # shellcheck disable=SC2086
 for namespace in ${installation_namespaces//,/ }; do
   # The manifest has the binding in kube-neuron.
   if [[ $namespace != kube-neuron ]]; then
     operator_rolebinding kubeneuron-operator-namespace "$namespace"
   fi
 done
 # shellcheck disable=SC2086
 for namespace in ${dcgm_namespaces//,/ }; do
   if grep -Fxq -- "$namespace" <<<"$cluster_namespaces"; then
     operator_rolebinding kubeneuron-operator-dcgm-exporter "$namespace"
   fi
 done
 # Only for an operator with these flags: one of an earlier release makes a
 # ClusterRole for each installation and binds that, which the policy refuses.
 if ((server_major > 1 || server_minor >= 30)); then
   operator_grants_policy | kubectl apply -f - >/dev/null ||
     die "could not apply the ValidatingAdmissionPolicy kubeneuron-operator-grants. This step needs a kubectl account that may get, create and patch validatingadmissionpolicies and validatingadmissionpolicybindings"
   say "the API server checks what the operator binds: ValidatingAdmissionPolicy kubeneuron-operator-grants"
 else
   say "Kubernetes $server_version has no ValidatingAdmissionPolicy, so the API server does not check to whom the operator binds the controller's roles; run install.sh again after an upgrade to 1.30 or later"
 fi
 patch+=$(replace_flag --installation-namespaces "$installation_namespaces")
 patch+=$(replace_flag --dcgm-exporter-namespaces "$dcgm_namespaces")
 dcgm_shown=${dcgm_namespaces//,/, }
 say "the operator manages installations in: ${installation_namespaces//,/, }"
 say "it looks for dcgm-exporter in: ${dcgm_shown:-no namespace}"
fi
if [[ -n $patch ]]; then
 kubectl -n kube-neuron patch deployment kubeneuron-operator --type=json \
   -p "[{\"op\":\"test\",\"path\":\"$path/name\",\"value\":\"operator\"}$patch]" >/dev/null
fi

# The longest message of a condition or of the scheduler that the installer
# prints, in characters, or in bytes in a locale such as C or POSIX where bash
# counts bytes; a longer one is cut at the end of a character and ends in "…".
# Messages of the operator and of the scheduler are usually shorter.
message_limit=1000

# A message that kubectl printed with the go-template function urlquery, as
# one line of plain text. urlquery writes a space as + and every byte other
# than a letter, a digit or -_.~ as %XX, so that the message holds no line
# break and no | until it is printed. Here line breaks and runs of white space
# become one space, and the other control characters, ESC among them, are left
# out, so that none reaches the terminal: those of C0, DEL, and those of C1,
# which UTF-8 writes as C2 80 to C2 9F.
plain_message() {
	local message
	message=$(printf '%s\n' "$1" | sed -e 's/%0[9ABCD]/+/g' -e 's/%[01].//g' -e 's/%7F//g' -e 's/%C2%[89].//g' \
		-e 's/+/ /g' -e 's/  */ /g' -e 's/^ //' -e 's/ $//' -e 's/%/\\x/g')
	# Not printf -v: in bash 3.2 it leaves the variable unset or with an older
	# value when the result is empty.
	message=$(printf '%b' "$message")
	if ((${#message} > message_limit)); then
		message=${message:0:message_limit-1}
		# Where bash counts bytes, as in the C locale, the cut can end inside
		# a character of UTF-8: after its first byte (C0 to FF), after the
		# first two of one of three or four bytes (E0 to FF and a continuation
		# byte, 80 to BF), or after the first three of one of four (F0 to FF
		# and two). Those bytes are left out. They are compared in the C
		# locale, since in another locale bash 3.2 orders a range as that
		# locale sorts.
		local LC_ALL=C
		message=${message%[$'\xc0'-$'\xff']}
		message=${message%[$'\xe0'-$'\xff'][$'\x80'-$'\xbf']}
		message=${message%[$'\xf0'-$'\xff'][$'\x80'-$'\xbf'][$'\x80'-$'\xbf']}
		message="${message% }…"
	fi
	printf '%s\n' "$message"
}

if ! kubectl -n kube-neuron rollout status deployment/kubeneuron-operator --timeout=180s >/dev/null; then
	unschedulable=$(kubectl -n kube-neuron get pods -l app.kubernetes.io/name=kube-neuron,app.kubernetes.io/component=operator \
		-o 'go-template={{range .items}}{{range .status.conditions}}{{if and (eq .reason "Unschedulable") .message}}{{urlquery .message}}{{"\n"}}{{end}}{{end}}{{end}}') ||
		unschedulable=""
	if [[ -n $unschedulable ]]; then
		unschedulable=$(plain_message "${unschedulable%%$'\n'*}")
		die "The operator Pod cannot be scheduled: ${unschedulable%.}. By default the operator runs only on nodes without a GPU label (nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer), and no such node accepts it, for example because of taints. Add a node without a GPU that accepts the Pod, or allow GPU nodes: run install.sh again with --allow-gpu-nodes"
	fi
	die "the operator did not become ready within 180s; see kubectl -n kube-neuron describe deployment kubeneuron-operator"
fi
say "generating operational secrets"
# The generated credentials stay out of the terminal and out of CI logs, also
# under bash -x: tracing is off while they are made and stored.
xtrace=${-//[^x]/}
{ set +x; } 2>/dev/null
# A Secret this script creates carries its labels from the start, so an
# uninstall deletes it and keeps one somebody else put under the same name.
# It is only created, never replaced, and never applied: kubectl apply would
# keep a second copy of its data in the
# kubectl.kubernetes.io/last-applied-configuration annotation. The manifest is
# made whole, with a value that is not blank, before kubectl gets any of it.
# Every value reaches jq and kubectl on stdin, never on a command line.
secret_steps_kept="This run does not undo the steps it had already done."
write_generic_secret() { # the Secret's name and key, and more text for an unconfirmed create; the value on stdin
	local manifest error
	manifest=$(jq -Rse --arg name "$1" --arg key "$2" --arg ns "$NS" --arg installation "$NAME" '
		if test("\\S") then {
			apiVersion: "v1", kind: "Secret", type: "Opaque",
			metadata: {name: $name, namespace: $ns, labels: {
				"kubeneuron.io/installed-by": "install-sh", "kubeneuron.io/installation": $installation}},
			data: {($key): @base64}
		} else error("blank") end' 2>/dev/null) || secret_value_failed "$1"
	if error=$(printf '%s' "$manifest" | kubectl -n "$NS" create -f - 2>&1 >/dev/null); then
		return 0
	fi
	print_without_values "$manifest" "$error"
	[[ ${error##*$'\n'} != "Error from server (AlreadyExists): "*"secrets \"$1\" already exists" ]] || secret_changed "$1"
	die "Install stopped: could not confirm that Secret $NS/$1 was created: the create call failed, and the Secret can be there all the same. $secret_steps_kept Check with: kubectl -n $NS get secret $1. Then run the same command again: it reads the Secret again.${3:-}"
}
# Prints kubectl's error for a write, without the values that were written: a
# server can repeat part of a request in its answer.
print_without_values() { # $1 = the JSON that was sent, $2 = the error
	{
		printf '%s' "$1"
		printf '%s' "$2" | jq -Rs .
	} | jq -rs '.[1] as $error | reduce (.[0].data[] | (., @base64d)) as $value ($error; split($value) | join("<value>"))' >&2 || :
}
secret_value_failed() { # the Secret's name
	die "Install stopped: could not prepare the content of Secret $NS/$1, so this run did not write it. $secret_steps_kept Check that openssl and jq work, then run the same command again."
}
secret_changed() { # the Secret's name
	die "Install stopped: Secret $NS/$1 was created or changed after this run read it, so this run did not write it. $secret_steps_kept Check it with: kubectl -n $NS get secret $1. Then run the same command again: it reads the Secret again."
}
# What the Secret in the JSON on stdin says of key $1, never the value: filled,
# blank or missing, then the first label of this script it lacks for this
# installation, its uid and its resourceVersion, separated by |. Nothing for no
# Secret.
secret_state() {
	jq -r --arg key "$1" --arg installation "$NAME" '
		(.data // {}) as $data | (.metadata.labels // {}) as $labels |
		[(if $data | has($key) | not then "missing"
			elif $data[$key] | @base64d | test("\\S") then "filled" else "blank" end),
		([("kubeneuron.io/installed-by=install-sh", "kubeneuron.io/installation=\($installation)") |
			select(split("=") as [$name, $value] | $labels[$name] != $value)][0] // ""),
		.metadata.uid, .metadata.resourceVersion] | join("|")' 2>/dev/null
}

# Keeps the token in Secret $1, fills an empty one, or creates the Secret. An
# installation that is there can name another key of it in the reference $2 of
# spec.notifications, or another Secret: this one is then not its token, and
# stays as it is if it is there.
write_token_secret() {
	local secret=$1 used key state token_key foreign_label secret_uid secret_version patch error value
	if ! used=$(jq -r --arg reference "$2" '.spec.notifications[$reference].name // ""' <<<"$existing_root") ||
		! key=$(jq -r --arg reference "$2" '.spec.notifications[$reference].key // ""' <<<"$existing_root"); then
		install_read_failed "KubeNeuron $NAME"
	fi
	used=${used:-$secret}
	[[ $used == "$secret" ]] || key=""
	key=${key:-token}
	state=$(cluster_read secret "$secret" "$NS" | secret_state "$key") || install_read_failed "Secret $NS/$secret"
	[[ -z $state || $used == "$secret" ]] || return 0
	IFS='|' read -r token_key foreign_label secret_uid secret_version <<<"$state"
	if [[ $token_key == blank && -z $foreign_label ]]; then
		# An interrupted run of an earlier installer can leave the token empty.
		# Only that key is filled, and only in the Secret that was read.
		patch=$(openssl rand -hex 32 | jq -Rse --arg uid "$secret_uid" --arg version "$secret_version" --arg key "$key" '
			sub("\n$"; "") | if test("\\S") then
				{metadata: {uid: $uid, resourceVersion: $version}, data: {($key): @base64}}
			else error("blank") end' 2>/dev/null) || secret_value_failed "$secret"
		if ! error=$(printf '%s' "$patch" | kubectl -n "$NS" patch secret "$secret" --type merge --patch-file /dev/stdin 2>&1 >/dev/null); then
			print_without_values "$patch" "$error"
			case ${error##*$'\n'} in
			"Error from server (Conflict): "* | "Error from server (NotFound): "*) secret_changed "$secret" ;;
			esac
			die "Install stopped: could not confirm that the empty token in Secret $NS/$secret was filled: the update call failed, and the token can be there all the same. $secret_steps_kept Check with: kubectl -n $NS get secret $secret. Then run the same command again: it reads the Secret again."
		fi
	elif [[ -n $state && $token_key != filled ]]; then
		die "Install stopped: Secret $NS/$secret is there, but its key \"$key\" is empty or missing. This run did not change it and does not undo the steps it had already done. If nothing uses this Secret, delete it and run the same command again, which then creates a new token: kubectl -n $NS delete secret $secret. Otherwise put the token into that key first."
	elif [[ -z $state ]]; then
		value=$(openssl rand -hex 32) || secret_value_failed "$secret"
		printf '%s' "$value" | write_generic_secret "$secret" "$key"
	fi
}
write_token_secret "$NAME-operator-api-token" operatorAPIToken
write_token_secret "$NAME-webhook-token" webhookToken

auth_block=""
panel_users_kept=0
panel_admin_written=0
hasher=()
if command -v htpasswd >/dev/null; then
	hasher=(htpasswd)
elif command -v kubeneuronctl >/dev/null; then
	hasher=(kubeneuronctl passwd)
elif [[ -n $repo_root && -x $repo_root/bin/kubeneuronctl ]]; then
	hasher=("$repo_root/bin/kubeneuronctl" passwd)
fi
# Writes the panel's account from the password on stdin.
write_panel_users() {
	local hash
	if [[ ${hasher[0]} == htpasswd ]]; then
		hash=$(htpasswd -inBC 12 "" | tr -d ':\n') || hash=""
	else
		hash=$("${hasher[@]}") || hash=""
	fi
	[[ $hash == *[![:space:]]* ]] ||
		die "Install stopped: could not make the password hash for Secret $NS/$NAME-panel-users: ${hasher[*]##*/} failed. This run did not change Secret $NS/$NAME-panel-admin and does not undo the steps it had already done. Check that ${hasher[*]##*/} works, then run the same command again."
	printf '%s' "$hash" | write_generic_secret "$NAME-panel-users" "$ADMIN_USER" \
		" Secret $NS/$NAME-panel-admin stays. If Secret $NS/$NAME-panel-users is still missing, a new run of the same command uses the password in $NAME-panel-admin to create it."
}
state=$(cluster_read secret "$NAME-panel-users" "$NS" | secret_state "$ADMIN_USER") || install_read_failed "Secret $NS/$NAME-panel-users"
if [[ -n $state ]]; then
	panel_users_kept=1
elif [[ -n $ADMIN_USER && -z $existing_cr ]]; then
	# The generated password in clear text, for the person who signs in to
	# read once; KubeNeuron does not use it. It is written before the account,
	# so an account made here always has it, and a run that stopped between the
	# two leaves it alone: the next run makes the account from it.
	secret=$NAME-panel-admin
	value=$(cluster_read secret "$secret" "$NS") || install_read_failed "Secret $NS/$secret"
	state=$(printf '%s' "$value" | secret_state password) || install_read_failed "Secret $NS/$secret"
	IFS='|' read -r password_key foreign_label secret_uid secret_version <<<"$state"
	if [[ -n $state ]]; then
		[[ -z $foreign_label ]] ||
			die "Install stopped: Secret $NS/$secret is there without the label $foreign_label, and Secret $NS/$NAME-panel-users is not there. This run used neither and wrote neither, and it does not undo the steps it had already done. If the password in $secret is not needed, delete it and run the same command again, which then creates both: kubectl -n $NS delete secret $secret."
		[[ $password_key == filled ]] ||
			die "Install stopped: Secret $NS/$secret was made by install.sh, but its key \"password\" is empty or missing, so this run could not create Secret $NS/$NAME-panel-users from it. This run did not change $secret and does not undo the steps it had already done. Delete it and run the same command again, which then creates both with a new password: kubectl -n $NS delete secret $secret."
		((${#hasher[@]})) ||
			die "Install stopped: Secret $NS/$secret from an earlier run is there, but neither htpasswd nor kubeneuronctl was found, so this run could not create Secret $NS/$NAME-panel-users from it. This run did not change $secret and does not undo the steps it had already done. Install htpasswd or put kubeneuronctl on PATH or build it in this repository's bin/, then run the same command again. To install without panel password sign-in instead, delete the Secret first: kubectl -n $NS delete secret $secret."
		printf '%s' "$value" | jq -j '.data.password | @base64d' | write_panel_users
		panel_admin_written=1
	elif ((${#hasher[@]})); then
		value=$(openssl rand -base64 15) || secret_value_failed "$secret"
		printf '%s' "$value" | write_generic_secret "$secret" password
		printf '%s' "$value" | write_panel_users
		panel_admin_written=1
	else
		echo "  NOTE: neither htpasswd nor kubeneuronctl found — panel password sign-in skipped" >&2
		echo "        (add it later: kubeneuronctl passwd + a $NAME-panel-users Secret + spec.auth.users)" >&2
	fi
fi
((panel_users_kept + panel_admin_written == 0)) || auth_block=$'  auth:\n    users:\n      name: '"$NAME-panel-users"
unset value state
# An install.sh of v1.0.0-rc.2 or earlier wrote these Secrets with kubectl
# apply, which keeps a copy of their data in the last-applied annotation; a
# Secret kept above still carries it. The annotation is removed here and the
# keys stay. Only whether the annotation is there is read, never its value. A
# Secret whose annotation could not be checked or removed is named again at the
# end of the run, with the command that removes it.
annotation_left=()
for secret in "$NAME-operator-api-token" "$NAME-webhook-token" "$NAME-panel-users" "$NAME-panel-admin"; do
	if ! applied=$(kubectl -n "$NS" get secret "$secret" --ignore-not-found \
		-o 'go-template={{with .metadata.annotations}}{{if index . "kubectl.kubernetes.io/last-applied-configuration"}}yes{{end}}{{end}}'); then
		warn "could not check Secret $NS/$secret for the annotation kubectl.kubernetes.io/last-applied-configuration"
		annotation_left+=("$secret")
		continue
	fi
	[[ $applied == yes ]] || continue
	if kubectl -n "$NS" annotate secret "$secret" kubectl.kubernetes.io/last-applied-configuration- >/dev/null; then
		echo "  removed the annotation kubectl.kubernetes.io/last-applied-configuration from Secret $NS/$secret; its keys are unchanged"
	else
		warn "could not remove the annotation kubectl.kubernetes.io/last-applied-configuration from Secret $NS/$secret"
		annotation_left+=("$secret")
	fi
done
[[ -z $xtrace ]] || set -x

say "applying the starter configuration and root object"
image_repo=ghcr.io/kubeneuron/kubeneuron
# The release pipeline rewrites these two lines with the digests it published,
# so a downloaded installer deploys exactly the images the release names. Left
# as-is when this script runs from a source checkout, where there is no release
# to pin to. A digest here is what makes the install actually immutable: the
# operator manifest was already digest-pinned, but the controller and the agent
# — the two components that run the fleet — were resolved as MOVEABLE TAGS, so
# the supply-chain guarantee stopped exactly where it started to matter.
# RELEASE_STAMPED is set to the tag by the release pipeline at the same moment
# it writes the two digests below. Its presence is what tells this script it is
# a RELEASE artifact: without it, a stamping step that half-succeeded would be
# indistinguishable from a plain source checkout, and both digests would fall
# silently back to moveable tags — the precise failure this stamping exists to
# prevent, reappearing quietly. hack/stamp-installer.sh writes all three as
# literals: none of them is read from the environment, so only
# --controller-image and --agent-image can change the images of a release.
RELEASE_STAMPED=
CONTROLLER_DIGEST=
AGENT_DIGEST=
if [[ -n $RELEASE_STAMPED ]]; then
	[[ $CONTROLLER_DIGEST == sha256:* && $AGENT_DIGEST == sha256:* ]] ||
		die "this installer was published for $RELEASE_STAMPED but carries no image digests; refusing to fall back to moveable tags"
fi
if [[ -z $VERSION && -n $repo_root && -f $repo_root/config/samples/kubeneuron_v1alpha1_kubeneuron.yaml ]]; then
	controller_image=$(sed -n 's/.*image: *\(.*controller.*\)/\1/p' "$repo_root/config/samples/kubeneuron_v1alpha1_kubeneuron.yaml" | head -1)
	agent_image=$(sed -n 's/.*image: *\(.*\/agent.*\)/\1/p' "$repo_root/config/samples/kubeneuron_v1alpha1_kubeneuron.yaml" | head -1)
elif [[ $CONTROLLER_DIGEST == sha256:* && $AGENT_DIGEST == sha256:* ]]; then
	controller_image=$image_repo/controller@$CONTROLLER_DIGEST
	agent_image=$image_repo/agent@$AGENT_DIGEST
else
	controller_image=$image_repo/controller:$VERSION
	agent_image=$image_repo/agent:$VERSION
fi
[[ -n $CONTROLLER_IMAGE ]] && controller_image=$CONTROLLER_IMAGE
[[ -n $AGENT_IMAGE ]] && agent_image=$AGENT_IMAGE
[[ -n $controller_image && -n $agent_image ]] || die "could not resolve component images"

# The agent has a single set of host paths for its entire DaemonSet. Only
# auto-select a layout when every GPU-labelled node matches that profile.
gpu_selector='nvidia.com/gpu.present=true'
profile_note=''
# A new bare-metal-alpha installation turns node-level actions on, and with
# them the agent reads NVIDIA GPUs only through host tooling: without it, the
# installer says what the operator's GPUVisibility condition says
# (HostToolingNotConfigured), in the same words. A re-run changes neither
# spec.agent.hostTooling nor spec.safety, and the operator keeps its
# permission (see above): unless the cluster has no GPU node, its line is
# about the host tooling of the existing installation.
node_actions=false
[[ -n $existing_cr || $REQUESTED_PACK != bare-metal-alpha ]] || node_actions=true
host_tooling_hint="Node-level actions are on (spec.safety.nodeLevelActions). With them the agent reads NVIDIA GPUs only through the host tooling named in spec.agent.hostTooling, which is not set, so agents running with this setting report no NVIDIA GPUs. Set spec.agent.hostTooling for the node image (see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset). If its binDir or libDirs exist only on the nodes with NVIDIA GPUs, first keep agents off the other nodes with spec.agent.nodeSelector: an agent Pod does not start on a node that lacks a directory it mounts, and the installation stops being Ready. If you do not need node-level actions, turn them off instead."
runtime_note="By default the agent reads the GPUs through the NVIDIA container runtime; see docs/quickstart.md#check-gpu-visibility"
nodes_unread=false
if [[ $PROFILE == auto ]]; then
    PROFILE=none
    if gpu_nodes=$(kubectl get nodes -l "$gpu_selector" -o 'go-template={{range .items}}{{.status.nodeInfo.architecture}}|{{.status.nodeInfo.osImage}}|{{index .metadata.labels "nvidia.com/gpu.deploy.driver"}}{{"\n"}}{{end}}'); then
        if [[ -z $gpu_nodes ]]; then
            # The profiles are for nodes with this label, but GPU nodes can
            # lack it, as on GKE with the NVIDIA driver that GKE installs,
            # where the agent does not see the GPUs through the container
            # runtime. If the nodes cannot be read, the line claims neither.
            if ! gpu_node_total=$(gpu_node_count); then
                nodes_unread=true
            elif ((gpu_node_total == 0)); then
                profile_note="NVIDIA host tooling: not needed, no node has a GPU label or advertises nvidia.com/gpu. This is not an error: KubeNeuron runs without GPU nodes."
            else
                [[ -z $(kubectl get nodes -l cloud.google.com/gke-accelerator -o name) ]] ||
                    runtime_note="On GKE with the NVIDIA driver that GKE installs, the agent does not see the GPUs through the container runtime. To see them, set host tooling and allow node-level actions; see docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset"
                unlabelled="NVIDIA host tooling: not set, the installer selects it only for GPU nodes labelled $gpu_selector, and the GPU nodes of this cluster do not have that label."
                if [[ -n $existing_cr ]]; then
                    : # a re-run: see below
                elif [[ $node_actions == true ]]; then
                    profile_note="$unlabelled $host_tooling_hint"
                else
                    profile_note="$unlabelled $runtime_note"
                fi
            fi
        elif [[ -n $existing_cr ]]; then
            : # a re-run selects no layout: see below
        elif ! grep -Evq '^amd64\|Amazon Linux 2023[^|]*\|(false|<no value>)$' <<<"$gpu_nodes"; then
            PROFILE='host-al2023'
        elif ! grep -Evq '^amd64\|Ubuntu [^|]*\|true$' <<<"$gpu_nodes"; then
            PROFILE=gpu-operator-ubuntu
        else
            # GPU nodes that differ in architecture, OS image or driver label
            # have mixed layouts; GPU nodes that do not, one that is not
            # recognised.
            layouts='mixed layouts'
            [[ $(LC_ALL=C sort -u <<<"$gpu_nodes") == *$'\n'* ]] || layouts='a layout the installer does not recognise'
            if [[ $node_actions == true ]]; then
                profile_note="NVIDIA host tooling: not set, the GPU nodes have $layouts. $host_tooling_hint"
            else
                profile_note="NVIDIA host tooling: not set, the GPU nodes have $layouts. $runtime_note"
            fi
        fi
    else
        nodes_unread=true
    fi
    # A new installation on nodes the installer cannot read: the line names
    # the label it looks for and what the user can set instead.
    if [[ $nodes_unread == true && -z $existing_cr ]]; then
        unread="NVIDIA host tooling: not set. The installer could not read the cluster's nodes, so it did not look for GPU nodes with the label $gpu_selector."
        if [[ $node_actions == true ]]; then
            profile_note="$unread $host_tooling_hint"
        else
            profile_note="$unread If the cluster has NVIDIA GPU nodes and the agent does not see their GPUs, set host tooling for their node image and allow node-level actions: docs/operations.md#nvidia-host-tooling-in-the-agent-daemonset"
        fi
    fi
fi
if [[ -n $existing_cr && -z $profile_note ]]; then
    # The operator permits node-level actions after this run if it did before,
    # as the patch above keeps that, or if its new arguments do.
    operator_allows=$previous_permission
    [[ $(operator_permission <<<"$current_args") != true ]] || operator_allows=true
    existing_tooling="NVIDIA host tooling of the existing installation, which a re-run does not change:"
    if ! existing_spec=$(kubectl get "$existing_cr" -o 'jsonpath={.spec.safety.nodeLevelActions}|{.spec.agent.hostTooling}'); then
        profile_note="$existing_tooling it could not be read. See the GPUVisibility condition of the installation: docs/quickstart.md#check-gpu-visibility"
    elif [[ -n ${existing_spec#*|} ]]; then
        profile_note="$existing_tooling set in spec.agent.hostTooling (see docs/quickstart.md#check-gpu-visibility)"
    elif [[ ${existing_spec%%|*} == true && $operator_allows == true ]]; then
        profile_note="$existing_tooling not set. $host_tooling_hint"
    else
        profile_note="$existing_tooling not set. $runtime_note"
    fi
elif [[ -z $profile_note && $PROFILE == none && $node_actions == true ]]; then
    profile_note="NVIDIA host tooling profile: none. $host_tooling_hint"
fi
[[ -n $profile_note ]] || profile_note="NVIDIA host tooling profile: $PROFILE (see docs/quickstart.md)"
agent_profile_yaml=''
if [[ $PROFILE != none ]]; then
    driver_bin=/usr/bin
    driver_libs=/usr/lib64
    if [[ $PROFILE == gpu-operator-ubuntu ]]; then
        driver_bin=/run/nvidia/driver/usr/bin
        driver_libs='/usr/lib/x86_64-linux-gnu, /run/nvidia/driver/usr/lib/x86_64-linux-gnu'
    fi
    agent_profile_yaml="    nodeSelector:
      nvidia.com/gpu.present: \"true\"
      kubernetes.io/arch: amd64
    hostTooling:
      binDir: $driver_bin
      libDirs: [$driver_libs]"
fi
say "$profile_note"
# cloud_setup_note names the page that sets up the provider of this cluster's
# nodes, by the scheme of their provider IDs, one line each. Where no node
# names one of the three, it says so and, when the installation has no
# provider set, what KubeNeuron does without one. Nodes that name more than
# one, or that cannot be read, get all three pages.
cloud_setup_note() {
  local ids clouds provider
  if ! ids=$(kubectl get nodes -o jsonpath='{.items[*].spec.providerID}' 2>/dev/null); then
    echo "To configure a provider, see docs/cloud-aws.md, docs/cloud-azure.md or docs/cloud-gcp.md."
    return
  fi
  clouds=$(tr ' ' '\n' <<<"$ids" | awk -F:// 'NF > 1 {print $1}' | sort -u)
  case $clouds in
  aws) echo "To configure it on EKS, follow docs/cloud-aws.md, section Give the controller an AWS role." ;;
  azure) echo "To configure it on AKS, follow docs/cloud-azure.md, section Setup." ;;
  gce) echo "To configure it on GKE, follow docs/cloud-gcp.md, section Setup." ;;
  *$'\n'*) echo "To configure a provider, see docs/cloud-aws.md, docs/cloud-azure.md or docs/cloud-gcp.md." ;;
  *)
    echo "No node of this cluster names AWS, Azure or Google Cloud in its provider ID; KubeNeuron has a cloud provider only for these three."
    if provider=$(kubectl get kubeneuron "$NAME" --ignore-not-found -o jsonpath='{.spec.cloud.provider}' 2>/dev/null) && [[ -z $provider ]]; then
      echo "This installation has no cloud provider set: KubeNeuron detects faults and opens incidents, and an incident whose recovery replaces or restarts the node waits with the reason \`provider-not-configured\`."
    fi
    ;;
  esac
}
# Render the standalone installer copy of config/cloud-policies for this installation.
render_cloud_pack() {
  cat <<EOF
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-observe
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: cloud, kubeneuron.io/policy-pack-version: "1"}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  steps:
    - name: observe
      action: Observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-cloud-replace
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: cloud, kubeneuron.io/policy-pack-version: "1"}
spec:
  kubeNeuronRef: $NAME
  target: Node
  cooldown: 6h
  steps:
    - name: cordon
      action: Cordon
    - name: drain
      action: Drain
      approval: Required
      timeout: 30m
    - name: replace
      action: ReplaceNode
      approval: Required
      timeout: 20m
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-cloud-recycle
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: cloud, kubeneuron.io/policy-pack-version: "1"}
spec:
  kubeNeuronRef: $NAME
  target: Node
  cooldown: 6h
  steps:
    - name: cordon
      action: Cordon
    - name: drain
      action: Drain
      approval: Required
      timeout: 30m
    - name: recycle
      action: RecycleNode
      approval: Required
      timeout: 20m
  onFailure:
    playbookRef: $NAME-cloud-replace
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-cloud-interruption
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: cloud, kubeneuron.io/policy-pack-version: "1"}
spec:
  kubeNeuronRef: $NAME
  target: Node
  steps:
    - name: checkpoint-warning
      action: CheckpointWarning
    - name: cordon
      action: Cordon
      approval: Required
EOF
  local class ladder
  for class in xid-app ecc-sbe-rate thermal power pcie agent-down exporter-down ecc-dbe-history ecc-contained row-remap-ok gsp-error driver-hang row-remap-failure row-remap-budget ecc-dbe nvlink fell-off-bus gpu-lost cloud-interruption accelerator-fault accelerator-unallocatable; do
    case $class in
      ecc-dbe|nvlink|fell-off-bus|gpu-lost|accelerator-fault) ladder=$NAME-cloud-replace ;;
      cloud-interruption) ladder=$NAME-cloud-interruption ;;
      *) ladder=$NAME-observe ;;
    esac
    cat <<EOF
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-cloud-$class
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: cloud, kubeneuron.io/policy-pack-version: "1"}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  mode: Approval
  match: {class: $class}
  playbookRef: $ladder
EOF
    if [[ $class == cloud-interruption ]]; then
      echo "  interruption: {lead: 10m}"
    else
      printf '  replacement: {strategy: AddFirst}\n  recycle: {enabled: false}\n'
    fi
  done
}

# Compare only pack-owned fields, with the keys of a spec in order. A member
# that could not be read is named as such: it is neither missing nor changed.
# The bundled spec is read back from a server-side dry run, under a name no
# object has, so it carries the defaults the API server added to the installed
# one. Without a dry run only the version label is compared: a client-side
# rendering lacks those defaults and would name every policy as changed.
report_cloud_pack_changes() {
  local dir="$work/cloud-pack-review" file ref expected observed version
  mkdir -p "$dir"
  render_cloud_pack | awk -v dir="$dir" '
    BEGIN { n=1 }
    /^---$/ { close(path); n++; next }
    { path=dir "/" n ".yaml"; print >path }
  '
  for file in "$dir"/*.yaml; do
    ref=$(kubectl create --dry-run=client -f "$file" -o name)
    if ! observed=$(pack_member "$ref"); then
      say "Could not read $ref, so this run does not know whether it was changed or deleted. This run did not change it and goes on with the rest of the pack. Check with: kubectl get $ref"
      continue
    fi
    if [[ -z $observed ]]; then
      say "Missing $ref (pack version 1); preserving deletion."
      continue
    fi
    expected=$(awk '!done && /^  name: / { print "  name: kubeneuron-install-review"; done=1; next } { print }' "$file" |
      kubectl create --dry-run=server -f - -o json 2>/dev/null | jq -ceS '.spec | objects') || expected=""
    version=$(jq -r '.metadata.labels["kubeneuron.io/policy-pack-version"] // ""' <<<"$observed")
    observed=$(jq -cS .spec <<<"$observed")
    [[ -n $expected ]] || expected=$observed
    if [[ $expected != "$observed" || $version != 1 ]]; then
      say "Preserving changed $ref (installed label: ${version:-missing}; bundled version: 1)."
    fi
  done
}

# Recover from a partial create without taking ownership of existing resources.
# A playbook or policy of the user's own stays when the installation is removed
# and can also be there before the first install: it is kept, unless it has the
# name of a member of the pack.
create_pack() {
  local manifest=$1 pack=$2 ref installed_by installation label file member owner resuming=""
  local dir="$work/pack-parts" missing="$work/missing.yaml"
  mkdir -p "$dir"
  kubectl get gpuplaybooks,gpuremediationpolicies -o go-template='{{range .items}}{{if eq .spec.kubeNeuronRef "'"$NAME"'"}}{{.kind}}/{{.metadata.name}} {{with .metadata.labels}}{{index . "kubeneuron.io/installed-by"}} {{index . "kubeneuron.io/installation"}} {{index . "kubeneuron.io/policy-pack"}}{{else}}- - -{{end}}{{"\n"}}{{end}}{{end}}' > "$dir/ownership"
  awk '/^---$/ { named=0 } /^kind: / { kind=$2 } /^  name: / && !named { print kind "/" $2; named=1 }' "$manifest" > "$dir/members"
  while read -r ref installed_by installation label; do
    if [[ $installed_by == install-sh ]]; then
      [[ $installation == "$NAME" && $label == "$pack" ]] ||
        die "Conflicting recovery object $ref: its labels say that install.sh created it for another installation or another policy pack. This run created nothing of the $pack pack. See the labels with: kubectl get $ref --show-labels. If you do not need the object, delete it with: kubectl delete $ref. Then run install.sh again."
      resuming=yes
    elif grep -Fxq -- "$ref" "$dir/members"; then
      die "Conflicting recovery object $ref: the $pack pack has an object of this name, and this one does not have the labels of install.sh. This run created nothing of the $pack pack. Save the object if you need it, delete it with: kubectl delete $ref. Then run install.sh again."
    else
      say "Keeping $ref: it does not have the labels of install.sh and no object of the $pack pack has its name."
    fi
  done < "$dir/ownership"
  if [[ -n $resuming ]]; then
    say "Resuming interrupted installation of $pack for $NAME; preserving existing recovery objects."
    awk -v dir="$dir" '/^---$/ {close(path); n++; next} {path=dir "/" (n+1) ".yaml"; print >path}' "$manifest"
    : > "$missing"
    for file in "$dir"/*.yaml; do
      ref=$(kubectl create --dry-run=client -f "$file" -o name)
      member=$(pack_member "$ref") || install_read_failed "$ref"
      if [[ -n $member ]]; then
        # A name collision can also refer to a different root, outside the list above.
        owner=$(jq -r '.spec.kubeNeuronRef // ""' <<<"$member")
        [[ $owner == "$NAME" ]] || die "Conflicting recovery object $ref belongs to $owner."
        continue
      fi
      printf '%s\n' '---' >> "$missing"
      cat "$file" >> "$missing"
    done
    [[ -s $missing ]] || return 0
    manifest=$missing
  fi
  kubectl create --dry-run=server -f "$manifest" >/dev/null
  kubectl create -f "$manifest" >/dev/null
}

# The baseline policy pack: one binding for every problem class the shipped
# detectors can emit.
#
# This used to be a single observe-only binding for xid-app, and that was not
# merely thin coverage. A class with no policy bound to it opens an incident,
# observes, and quiet-resolves without remediating — and nothing about that
# reads as a gap: it does not error, it does not alert, and until the recovery
# report learned to count it separately it was reported as capacity KubeNeuron
# returned to service, unattended, because an incident nothing acted on never
# asks anybody's permission. A pilot installing this script got a product that
# detected faults and measured recoveries it had not performed.
#
# It is a COPY of config/policies/. The release installer runs without a
# checkout to read the pack from, and the release manifest is
# `kustomize build config/default` —
# CRDs and the operator, no policies. internal/operator/policy_pack_test.go
# pins the two together on the thing that must never differ: which class gets
# which ladder.
#
# NOTHING HERE IS ARMED. The ladders cordon, verify and close on their own and
# stop for a human before they cost anybody a job: the first step that ends
# running work — drain, targeted eviction, device reset — carries approval:
# Required, and the controller asks before every step on the node (idle check,
# device reset, bundle collection, reboot), whatever its approval says. That
# holds after executionMode is switched away from DryRun, which is the point:
# dry-run is a phase, the approval gates are the design. See
# config/policies/playbooks.yaml for the reasoning per ladder and
# config/policies/policies.yaml for the reasoning per class.
render_baseline_pack() {
  cat <<EOF
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-observe
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  cooldown: 30m
  steps:
    - name: record
      action: Observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-workload-restart
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  cooldown: 15m
  steps:
    - name: evict-workload
      action: EvictGPUWorkload
      approval: Required
      timeout: 10m
    - name: verify
      action: VerifyGPUHealth
  onFailure:
    playbookRef: $NAME-drain-and-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-reset-when-idle
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  cooldown: 6h
  steps:
    - name: wait-for-idle
      action: WaitIdle
      timeout: 12h
    - name: reset
      action: GPUReset
      approval: Required
      timeout: 5m
    - name: verify
      action: VerifyGPUHealth
  onFailure:
    playbookRef: $NAME-drain-and-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-gpu-reset
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  cooldown: 30m
  steps:
    - name: idle-check
      action: IdleCheck
      timeout: 2m
    - name: reset
      action: GPUReset
      approval: Required
      timeout: 5m
    - name: verify
      action: VerifyGPUHealth
  onFailure:
    playbookRef: $NAME-drain-and-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-drain-and-reset
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: GPU
  effects: [nodeScheduling]
  cooldown: 1h
  steps:
    - name: cordon
      action: Cordon
    - name: drain
      action: Drain
      approval: Required
      timeout: 30m
    - name: reset
      action: GPUReset
      timeout: 5m
    - name: verify
      action: VerifyGPUHealth
    - name: uncordon
      action: Uncordon
  onFailure:
    playbookRef: $NAME-reboot
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-reboot
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: Node
  cooldown: 6h
  steps:
    - name: cordon
      action: Cordon
    - name: drain
      action: Drain
      approval: Required
      timeout: 30m
    - name: collect-bundle
      action: CollectBundle
      timeout: 15m
    - name: reboot
      action: Reboot
      approval: Required
      timeout: 20m
    - name: verify
      action: VerifyNodeHealth
    - name: uncordon
      action: Uncordon
  onFailure:
    playbookRef: $NAME-rma
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $NAME-rma
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  target: Node
  cooldown: 24h
  steps:
    - name: cordon
      action: Cordon
    - name: drain
      action: Drain
      approval: Required
      timeout: 60m
    - name: collect-bundle
      action: CollectBundle
      timeout: 30m
    - name: open-ticket
      action: OpenTicket
      approval: Required
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-xid-app
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: xid-app}
  playbookRef: $NAME-observe
  parameters:
    threshold: "3"
    window: "1h"
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-ecc-sbe-rate
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: ecc-sbe-rate}
  playbookRef: $NAME-observe
  parameters:
    threshold: "3"
    window: "24h"
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-thermal
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: thermal}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-power
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: power}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-pcie
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: pcie}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-agent-down
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: agent-down}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-exporter-down
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: exporter-down}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-ecc-dbe-history
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: ecc-dbe-history}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-accelerator-fault
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: accelerator-fault}
  playbookRef: $NAME-rma
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-accelerator-unallocatable
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: accelerator-unallocatable}
  playbookRef: $NAME-observe
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-ecc-contained
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: ecc-contained}
  playbookRef: $NAME-workload-restart
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-row-remap-ok
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: row-remap-ok}
  playbookRef: $NAME-reset-when-idle
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-gsp-error
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: gsp-error}
  playbookRef: $NAME-gpu-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-driver-hang
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: driver-hang}
  playbookRef: $NAME-gpu-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-ecc-dbe
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: ecc-dbe}
  playbookRef: $NAME-drain-and-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-nvlink
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: nvlink}
  playbookRef: $NAME-drain-and-reset
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-fell-off-bus
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: fell-off-bus}
  playbookRef: $NAME-reboot
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-gpu-lost
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: gpu-lost}
  playbookRef: $NAME-reboot
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-row-remap-failure
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: row-remap-failure}
  playbookRef: $NAME-rma
---
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $NAME-row-remap-budget
  labels: {kubeneuron.io/installed-by: install-sh, kubeneuron.io/installation: $NAME, kubeneuron.io/policy-pack: baseline}
spec:
  kubeNeuronRef: $NAME
  priority: 900
  match: {class: row-remap-budget}
  playbookRef: $NAME-rma
EOF
}

# The members each pack gained, by the pack revision that added them. The
# root records the revision its pack is at in
# kubeneuron.io/policy-pack-revision; a root without it is at revision 1, as
# every installation of v1.0.0-rc.1 and v1.0.0-rc.2 is. A member missing
# from an installation at an earlier revision is new to it and is added; one
# missing from an installation at this revision was deleted by a person and
# stays deleted.
PACK_REVISION=2
pack_members_added() { # $1 = pack, $2 = the installation's revision
  (($2 < 2)) || return 0
  case $1 in
  cloud) echo "gpuremediationpolicy.kubeneuron.io/$NAME-cloud-ecc-dbe-history" ;;
  baseline) echo "gpuremediationpolicy.kubeneuron.io/$NAME-ecc-dbe-history" ;;
  esac
}

# add_new_pack_members PACK TITLE RENDER creates the members of PACK newer
# than the installation's revision that it does not have, then records the
# revision: only once all of them exist, so that a failed run is repeated.
add_new_pack_members() {
  local pack=$1 title=$2 render=$3 revision added file ref member owner
  local dir="$work/pack-new-$pack"
  revision=$(jq -r '.metadata.annotations["kubeneuron.io/policy-pack-revision"] // ""' <<<"$root")
  revision=${revision:-1}
  [[ $revision =~ ^[0-9]+$ ]] || die "KubeNeuron $NAME has kubeneuron.io/policy-pack-revision $revision; expected a number."
  ((revision < PACK_REVISION)) || return 0
  added=$(pack_members_added "$pack" "$revision")
  mkdir -p "$dir"
  "$render" | awk -v dir="$dir" '/^---$/ {close(path); n++; next} {path=dir "/" (n+1) ".yaml"; print >path}'
  for file in "$dir"/*.yaml; do
    ref=$(kubectl create --dry-run=client -f "$file" -o name)
    grep -Fxq -- "$ref" <<<"$added" || continue
    member=$(pack_member "$ref") || install_read_failed "$ref"
    if [[ -n $member ]]; then
      owner=$(jq -r '.spec.kubeNeuronRef // ""' <<<"$member")
      [[ $owner == "$NAME" ]] || die "Conflicting recovery object $ref belongs to $owner."
      continue
    fi
    kubectl create -f "$file" >/dev/null
    say "Added $ref: new in the $title since this installation was created."
  done
  kubectl annotate kubeneuron "$NAME" --overwrite "kubeneuron.io/policy-pack-revision=$PACK_REVISION" >/dev/null
}

root=$(cluster_read kubeneuron "$NAME" "") || install_read_failed "KubeNeuron $NAME"
node_level_actions=false
pack_label=""
if [[ -n $root ]]; then
  selected=$(jq -r '.metadata.labels["kubeneuron.io/policy-pack"] // ""' <<<"$root")
  if [[ $selected == cloud ]]; then
    pack_label="  labels: {kubeneuron.io/policy-pack: cloud}"
    add_new_pack_members cloud "cloud pack" render_cloud_pack
    report_cloud_pack_changes
  elif [[ $selected == bare-metal-alpha ]]; then
    add_new_pack_members baseline "bare-metal-alpha pack" render_baseline_pack
  fi
  # Existing installations may have edited or intentionally removed any binding.
  # A normal installer rerun must preserve those choices, including an empty pack.
  [[ -z $REQUESTED_PACK ]] || say "Existing installation: preserving its policy objects; --policy-pack selects policies on first install."
  say "Preserving recovery policies for existing installation $NAME."
else
  # A root may be absent after an interrupted install or a manual uninstall.
  # Check spec.kubeNeuronRef even for objects without installer labels.
  if [[ ${REQUESTED_PACK:-cloud} == cloud ]]; then
    pack_label="  labels: {kubeneuron.io/policy-pack: cloud}"
    pack_label+=$'\n'"  annotations: {kubeneuron.io/policy-pack-revision: \"$PACK_REVISION\"}"
    render_cloud_pack > "$work/cloud-pack.yaml"
    create_pack "$work/cloud-pack.yaml" cloud
    say "Cloud recovery supports observation and dry-run. Live replacement requires a configured provider with add-first support."
    while IFS= read -r line; do say "$line"; done < <(cloud_setup_note)
  else
    node_level_actions=true
    pack_label="  labels: {kubeneuron.io/policy-pack: bare-metal-alpha}"
    pack_label+=$'\n'"  annotations: {kubeneuron.io/policy-pack-revision: \"$PACK_REVISION\"}"
    say "Node-level recovery: Alpha, not validated on real hardware."
    render_baseline_pack > "$work/bare-metal-pack.yaml"
    create_pack "$work/bare-metal-pack.yaml" baseline
  fi
fi

# Managed: the operator runs the Collector, the metrics store with its alert
# rules, and Grafana. Detection from the agents and recovery never depend on
# them. Your own Collector or store: set spec.observability by hand
# (docs/observability.md). A re-run without --observability leaves an
# existing installation's block, or its lack of one, as it is: only a new
# installation defaults to Managed.
[[ -n $OBSERVABILITY || -n $existing_cr ]] || OBSERVABILITY=managed
observability_mode=""
case $OBSERVABILITY in
managed) observability_mode=Managed ;;
disabled)
	observability_mode=Disabled
	echo "  WARNING: --observability disabled: no metrics store, no dashboards, and no detection of the faults that reach KubeNeuron only as metric alerts (docs/observability.md)" >&2
	;;
esac
observability_yaml=""
[[ -z $observability_mode ]] || observability_yaml="  observability:
    collector: {mode: $observability_mode}
    store: {mode: $observability_mode}
    grafana: {mode: $observability_mode}"
if [[ $observability_mode == Managed ]]; then
	say "Installing third-party components, unmodified, pulled from their publishers: OpenTelemetry Collector, VictoriaMetrics, vmalert (Apache-2.0) and Grafana (AGPL-3.0). Use --observability disabled to skip them."
fi

allow_gpu_json="" allow_gpu_yaml=""
if ((ALLOW_GPU_NODES)); then
	allow_gpu_json=',"allowGPUNodes":true'
	allow_gpu_yaml=$'\n    allowGPUNodes: true'
fi
retained_claim_uid=""
if [[ -n $existing_cr ]]; then
	changes="updating the images of the existing installation $NAME"
	gpu_nodes_change="setting spec.controller.allowGPUNodes to true, as --allow-gpu-nodes asks"
	observability_change="replacing its spec.observability with mode $observability_mode for the collector, the store and Grafana: settings that were in that block, such as endpoints, are removed"
	if ((GPU_NODES_ASKED)) && [[ -n $observability_mode ]]; then
		changes+=", $gpu_nodes_change, and $observability_change"
	elif ((GPU_NODES_ASKED)); then
		changes+=" and $gpu_nodes_change"
	elif [[ -n $observability_mode ]]; then
		changes+=" and $observability_change"
	fi
	say "$changes; the rest of its spec is kept"
	kubectl patch kubeneuron "$NAME" --type merge >/dev/null \
		-p "{\"spec\":{\"controller\":{\"image\":\"$controller_image\"$allow_gpu_json},\"agent\":{\"image\":\"$agent_image\"}}}"
	if [[ -n $observability_mode ]]; then
		# The whole block: a mode change drops the endpoints of the old one.
		kubectl patch kubeneuron "$NAME" --type json >/dev/null \
			-p "[{\"op\":\"add\",\"path\":\"/spec/observability\",\"value\":{\"collector\":{\"mode\":\"$observability_mode\"},\"store\":{\"mode\":\"$observability_mode\"},\"grafana\":{\"mode\":\"$observability_mode\"}}}]"
	fi
else
# A SQLite claim that an uninstall retained for this name: the operator gives
# it to the new installation. Whether it did is read after Ready, by its uid.
retained_claim=$(kubectl -n "$NS" get pvc "$NAME-controller-state" --ignore-not-found \
	-o jsonpath='{.metadata.uid}|{.metadata.annotations.kubeneuron\.io/retain-state-for}|{.metadata.annotations.kubeneuron\.io/retain-state-uid}|{.metadata.ownerReferences[*].uid}' 2>/dev/null) || retained_claim=""
IFS='|' read -r claim_uid_read retained_for retained_from claim_owners <<<"$retained_claim" || :
[[ -z $claim_uid_read || $retained_for != "$NAME" || -z $retained_from || -n $claim_owners ]] || retained_claim_uid=$claim_uid_read
# A create, which the server refuses if the installation exists by now: an
# apply would write over one that somebody made after this run looked for it.
# --save-config records the same annotation as an apply.
kubectl create --save-config -f - >/dev/null <<EOF ||
apiVersion: kubeneuron.io/v1alpha1
kind: KubeNeuron
metadata:
  name: $NAME
$pack_label
spec:
  namespace: $NS
  controller:
    image: $controller_image$allow_gpu_yaml
  agent:
    image: $agent_image
$agent_profile_yaml
    tolerations:
      - operator: Exists
$auth_block
  safety:
    nodeLevelActions: $node_level_actions
    executionMode: DryRun
  notifications:
    operatorAPIToken:
      name: $NAME-operator-api-token
    webhookToken:
      name: $NAME-webhook-token
  workflowStore:
    type: SQLite
    sqlite:
      size: 5Gi
$observability_yaml
  tls:
    issuer: Operator
    serverSecretRef: {name: $NAME-controller-tls}
    serverCASecretRef: {name: $NAME-controller-server-ca}
    clientSecretRef: {name: $NAME-agent-tls}
    clientCASecretRef: {name: $NAME-agent-client-ca}
EOF
	die "Install stopped: could not create KubeNeuron $NAME; the error of kubectl is above. If it says that $NAME already exists, it was created after this run looked for it, and this run did not change it. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl get kubeneuron $NAME. If it is there, run the same command again. For any other error, correct what the error names before you run the command again."
fi

# TLS material is issued by the operator, not here.
#
# It used to be generated with openssl at install time, which meant nothing ever
# renewed it: an installation stopped being able to authenticate roughly a year
# after it was created, silently. The operator now issues a long-lived authority
# and short-lived certificates and replaces those well before they expire.
#
# Supplying your own material still works — cert-manager, a corporate CA,
# anything. Create the four Secrets before this runs and the operator will leave
# them alone, reporting their expiry rather than replacing them.

# Whether a Deployment has rolled out its current spec: every replica updated
# and available, and none of the replaced ones left. Returns 0 if it has, 1 if
# it has not or does not exist, 2 if it could not be read.
rolled_out() { # $1 = namespace, $2 = name
	local state
	state=$(cluster_read deployment "$2" "$1" --request-timeout=5s | jq -r '
		if (.metadata.generation | type) != "number" or (.spec.replicas | type) != "number" then error("incomplete") else
			.spec.replicas as $want | .metadata.generation == .status.observedGeneration and
			([.status.replicas, .status.updatedReplicas, .status.availableReplicas] | all(. == $want)) end' 2>/dev/null) || return 2
	[[ $state == true ]]
}

# A component of the installation, by the label app.kubernetes.io/component
# of its Pods, in the words of the documentation.
component_name() {
	case $1 in
	agent*) echo agent ;;
	otel-collector) echo "OTel Collector" ;;
	metrics-store) echo "metrics store" ;;
	metrics-rules) echo "metrics rules" ;;
	grafana) echo Grafana ;;
	*) echo "$1" ;;
	esac
}

# The Pods of the installation that the scheduler cannot place, found by the
# labels the operator gives them: a line each with the component, the Pod and
# the scheduler's message, the one of its FailedScheduling event, separated
# by |. The message is as urlquery writes it, for plain_message.
unscheduled_pods() {
	local pods
	# shellcheck disable=SC2016 # $pod is a variable of the template
	pods=$(kubectl -n "$NS" get pods -l "app.kubernetes.io/name=kube-neuron,app.kubernetes.io/instance=$NAME" --request-timeout=30s \
		-o 'go-template={{range .items}}{{$pod := .}}{{range .status.conditions}}{{if and (eq .reason "Unschedulable") .message}}{{index $pod.metadata.labels "app.kubernetes.io/component"}}|{{$pod.metadata.name}}|{{urlquery .message}}{{"\n"}}{{end}}{{end}}{{end}}' 2>/dev/null) ||
		return 0
	printf '%s\n' "$pods"
}

# The first Pod of the lines of unscheduled_pods.
first_pod() {
	local line=${1%%$'\n'*}
	line=${line#*|}
	echo "${line%%|*}"
}

pod_limit_hint='"Too many pods" means that a node the scheduler considered has reached its Pod limit. See "The operator upgrade stalls or observability Pods stay Pending" in docs/troubleshooting.md.'

# Only a Ready the operator wrote for the current spec counts. On an upgrade
# the installation still carries the Ready of the operator it replaced until
# the new one has reconciled the images patched above, which raised the
# generation. A new operator can also change the controller's Deployment
# without a change to the installation, so the Ready counts only once the
# operator and the controller have rolled out.
# conditions_not_true prints the conditions of the installation that are not
# True, then the message of Ready, which says why the installation is not
# Ready. The operator sets Ready from the controller, its volume, the agents and
# errors in the spec, never from another condition, so the others do not block
# it. Ready's message ends with the command to run, so the command ends the
# output. It fails, and prints nothing, if they could not be read.
conditions_not_true() {
	local conditions type message ready="" others=()
	conditions=$(cluster_read kubeneuron "$NAME" "" | jq -ser '
		if length != 1 then error("absent") else .[0].status.conditions // [] |
			map(select(.status != "True") | "\(.type)|\(.message // "" | @uri | gsub("%20"; "+"))") | join("\n") end' 2>/dev/null) || return 1
	while IFS='|' read -r type message; do
		[[ -n $type ]] || continue
		message=$(plain_message "$message")
		if [[ $type == Ready ]]; then
			ready=$message
		else
			others+=("$type${message:+: $message}")
		fi
	done <<<"$conditions"
	if ((${#others[@]})); then
		echo "Other conditions that are not True (they do not block Ready):"
		printf '  %s\n' "${others[@]}"
	fi
	if [[ -n $ready ]]; then
		echo "Not Ready because:"
		printf '  %s\n' "$ready"
	fi
}

# print_conditions prints them and leaves in conditions_said what a message
# after them may say. With nothing printed, conditions_printed is 0.
print_conditions() {
	local printed
	conditions_printed=0
	if ! printed=$(conditions_not_true); then
		conditions_said="The conditions of the installation could not be read."
	elif [[ -z $printed ]]; then
		conditions_said="The installation reports no condition that is not True."
	else
		conditions_printed=1
		conditions_said="The conditions of the installation that are not True are printed above."
		printf '%s\n' "$printed"
	fi
}

say "waiting for the installation to become Ready"
deadline=$((SECONDS + 300))
ready="" generation="" observed="" pending="" unread=""
while ((SECONDS < deadline)); do
	pending="" unread=""
	if state=$(cluster_read kubeneuron "$NAME" "" --request-timeout=5s | jq -r '
		([.status.conditions[]? | select(.type == "Ready")][0] // {}) as $ready |
		"\(.metadata.generation // "") \($ready.observedGeneration // "none") \($ready.status // "")"' 2>/dev/null); then
		read -r generation observed ready <<<"$state"
	else
		unread="KubeNeuron $NAME"
	fi
	if [[ -z $unread && $ready == True && -n $generation && $observed == "$generation" ]]; then
		for target in kube-neuron/kubeneuron-operator "$NS/$NAME-controller"; do
			status=0
			rolled_out "${target%/*}" "${target#*/}" || status=$?
			((status != 1)) || pending="${target%/*} deployment/${target#*/}"
			((status < 2)) || unread="Deployment $target"
			((status == 0)) || break
		done
		[[ -n $pending$unread ]] || break
	fi
	sleep 5
done
[[ $observed != none ]] || observed=""
if [[ -n $unread ]]; then
	unconfirmed="Could not confirm that KubeNeuron $NAME is Ready:"
	[[ $unread != Deployment* ]] || unconfirmed="Could not confirm that deployment/${target#*/} in ${target%/*} finished rolling out:"
	die "$unconfirmed the last read of $unread failed at the end of this run's 5-minute wait. The installation was submitted, and this run did not run the steps after this wait. Check with: kubectl get kubeneuron $NAME. To wait again, run the same command again: it makes its checks again, applies the manifests again and sets the images of installation $NAME again."
fi
if [[ $ready != True || -z $generation || $observed != "$generation" || -n $pending ]]; then
	unscheduled=$(unscheduled_pods)
	if [[ -z $pending && $ready != True && -z $unscheduled ]]; then
		printf '\033[1;31mERROR:\033[0m %s\n' "KubeNeuron did not become Ready in 5 minutes." >&2
		print_conditions >&2
		((conditions_printed)) || echo "$conditions_said To see the installation's conditions, run kubectl get kubeneuron $NAME -o yaml" >&2
		exit 1
	fi
	print_conditions >&2
	if [[ -n $unscheduled ]]; then
		echo "Pods of KubeNeuron $NAME that cannot be scheduled:"
		shown=0 reasons=""
		while IFS='|' read -r component pod message; do
			message=$(plain_message "$message")
			reasons+="$message"$'\n'
			((++shown <= 10)) || continue
			printf '  %s Pod %s: %s\n' "$(component_name "$component")" "$pod" "$message"
		done <<<"$unscheduled"
		((shown <= 10)) || echo "  and $((shown - 10)) more"
		[[ $reasons != *"Too many pods"* ]] || echo "$pod_limit_hint"
	fi >&2
	if [[ -n $pending ]]; then
		die "The installation is Ready, but ${pending#* } has not finished rolling out in 5 minutes. $conditions_said To see what the rollout waits for, run kubectl -n ${pending%% *} rollout status ${pending#* }"
	fi
	if [[ $ready == True ]]; then
		die "The operator has not reconciled the latest change to the installation in 5 minutes: its Ready condition is for generation ${observed:-unknown}, and the installation is at generation ${generation:-unknown}. $conditions_said To see what the operator is doing, run kubectl -n kube-neuron logs deployment/kubeneuron-operator --tail=50"
	fi
	above="Its conditions and the Pods that cannot be scheduled are printed above."
	((conditions_printed)) || above="The Pods that cannot be scheduled are printed above. $conditions_said"
	[[ -z $unscheduled ]] ||
		die "The installation did not become Ready in 5 minutes. $above To see why a Pod waits, run kubectl -n $NS describe pod $(first_pod "$unscheduled")"
fi

# The installation's uid, for the claim and the earlier cluster roles below.
ready_root=$(cluster_read kubeneuron "$NAME" "") && root_uid=$(jq -r '.metadata.uid // ""' <<<"$ready_root") && [[ -n $root_uid ]] ||
	die "Install stopped: could not read KubeNeuron $NAME after it became Ready: the read failed, or the object is no longer there. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl get kubeneuron $NAME. Then run the same command again."

# Only a claim that the new installation now owns, with the uid read before it
# was created: one the operator refused to take keeps the installation from
# Ready, and a claim made since has another uid.
retained_claim_used=0
if [[ -n $retained_claim_uid ]]; then
	claim_now=$(kubectl -n "$NS" get pvc "$NAME-controller-state" --ignore-not-found \
		-o jsonpath='{.metadata.uid}|{.metadata.ownerReferences[*].uid}' 2>/dev/null) || claim_now=""
	if [[ -n $root_uid && $claim_now == "$retained_claim_uid|$root_uid" ]]; then
		retained_claim_used=1
		say "this installation uses the SQLite PVC $NAME-controller-state that an earlier uninstall retained"
	fi
fi

# Before this release, the operator made the cluster role <name>-controller
# for the controller of each installation, with a binding of the same name.
# They still give the controller the rights of that release, and this
# operator may neither change nor delete them: they are deleted here once the
# operator's condition LegacyControllerRole says so, which it sets only after
# it has bound the controller to the cluster roles of the install manifest
# and found that they exist. Only the two the operator made for this
# installation are.
earlier_grant() { # $1 = kind: the uid and the resourceVersion, "other" if this installation does not own it, nothing if it is absent
	cluster_read "$1" "$NAME-controller" "" | jq -r --arg owner "$root_uid" '
		if any(.metadata.ownerReferences[]?; .controller == true and .uid == $owner)
		then "\(.metadata.uid) \(.metadata.resourceVersion)" else "other" end'
}
earlier_grant_unread() { # $1 = kind and name
	die "Install stopped: could not read $1, so this run did not delete it. This run does not undo the steps it had already done, and it did not run the steps after this one. Check that kubectl can read it, then run the same command again."
}
earlier=()
for kind in clusterrolebinding clusterrole; do
	grant=$(earlier_grant "$kind") || earlier_grant_unread "$kind $NAME-controller"
	[[ -z $grant || $grant == other ]] || earlier+=("$kind/$NAME-controller")
done
if ((${#earlier[@]} > 0)); then
	deadline=$((SECONDS + 120))
	legacy="" unread=0
	while ((SECONDS < deadline)); do
		unread=0
		legacy=$(cluster_read kubeneuron "$NAME" "" --request-timeout=5s | jq -r '
			[.status.conditions[]? | select(.type == "LegacyControllerRole") | .reason][0] // ""' 2>/dev/null) || unread=1
		((unread == 0)) || legacy=""
		[[ $legacy != EarlierReleaseBinding ]] || break
		sleep 5
	done
	if [[ $legacy == EarlierReleaseBinding ]]; then
		for ref in "${earlier[@]}"; do
			# Each is read again right before its delete, and the delete is
			# for what that read showed. One that changed in between is read
			# once more, a few times at most.
			status=1
			for ((try = 0; try < 3 && status == 1; try++)); do
				grant=$(earlier_grant "${ref%%/*}") || earlier_grant_unread "${ref/\// }"
				[[ -n $grant ]] || { status=2; break; }
				if [[ $grant == other ]]; then
					say "kept $ref: its owner changed after this run read it, so this run did not delete it. See who owns it now before you delete it: kubectl get ${ref/\// } -o jsonpath='{.metadata.ownerReferences}'"
					status=2
					break
				fi
				status=0
				delete_if_unchanged "/apis/rbac.authorization.k8s.io/v1/${ref%%/*}s/${ref#*/}" "${grant% *}" "${grant#* }" "$ref" \
					"Install stopped: could not confirm that $ref was deleted: the delete call failed, and the error of kubectl is above. $secret_steps_kept Check with: kubectl get ${ref/\// }. Correct what the error names, then run the same command again." || status=$?
			done
			((status != 1)) ||
				die "Install stopped: $ref was changed between this run's read of it and its delete, 3 times in a row, so this run did not delete it. $secret_steps_kept Run the same command again. If it stops here again, see what keeps changing it: kubectl get ${ref/\// } -o yaml --show-managed-fields"
			((status != 0)) || say "deleted $ref, which an earlier release of the operator made for the controller"
		done
	elif ((unread)); then
		say "kept ${earlier[*]}, which an earlier release of the operator made for the controller: the last read of the LegacyControllerRole condition of KubeNeuron $NAME failed, 120 seconds after this run started to wait for it. Check with: kubectl get kubeneuron $NAME, then run install.sh again."
	else
		say "kept ${earlier[*]}, which an earlier release of the operator made for the controller: the operator has not bound the controller to the cluster roles of this release yet, or one of them does not exist. Run install.sh again later; the conditions Ready and LegacyControllerRole of KubeNeuron $NAME say what is left."
	fi
fi

# The OTel Collector, the metrics store with its rules and Grafana, where the
# operator runs them, do not count for Ready: detection by the agents and
# recovery do not depend on them. Their images may still be pulling, so they
# get observability_wait seconds more. Those that do not run by then are named
# at the end of the output, and the exit status stays 0.
observability_wait=120

# The observability components that the operator runs and that are not
# available at the installation's generation, from the KubeNeuron on stdin: a
# line each with the label app.kubernetes.io/component of their Pods and the
# message of their condition, separated by |. The message is as urlquery writes
# it, for plain_message. A condition written for an earlier spec is not
# counted.
observability_pending() {
	jq -r '
		.metadata.generation as $generation | [.status.conditions[]?] as $conditions |
		(.spec.observability // {}) as $spec |
		(["ObservabilityGrafanaReady", "grafana", $spec.grafana.mode],
			["ObservabilityStoreReady", "metrics-store", $spec.store.mode],
			["ObservabilityRulesReady", "metrics-rules", $spec.store.mode],
			["ObservabilityCollectorReady", "otel-collector", $spec.collector.mode]) as [$type, $component, $mode] |
		select($mode == "Managed") |
		([$conditions[] | select(.type == $type and .observedGeneration == $generation)] | last) as $condition |
		select($condition.status != "True") |
		(if $condition then $condition.message // "" else "the operator has not reported on it yet" end) as $message |
		"\($component)|\($message | @uri | gsub("%20"; "+"))"'
}

# The components that start the lines of observability_pending, joined by
# commas.
component_names() {
	local component rest names=""
	while IFS='|' read -r component rest; do
		names+="${names:+, }$(component_name "$component")"
	done <<<"$1"
	echo "$names"
}

# A failed read leaves what the last one that succeeded said, and is told
# apart from it: observability_unread is 1. The spec is known from the read
# above.
observability="" observability_root=$ready_root observability_unread=0
read_observability() {
	local root now
	observability_unread=1
	root=$(cluster_read kubeneuron "$NAME" "" --request-timeout=5s) && [[ -n $root ]] || return 0
	now=$(observability_pending <<<"$root" 2>/dev/null) || return 0
	observability=$now observability_root=$root observability_unread=0
}
read_observability
if [[ -n $observability || $observability_unread == 1 ]]; then
	waiting_for=$(component_names "$observability")
	say "waiting up to $observability_wait seconds for: ${waiting_for:-a read of the state of the observability components (the first read failed)}"
	deadline=$((SECONDS + observability_wait))
	while [[ -n $observability || $observability_unread == 1 ]] && ((SECONDS < deadline)); do
		sleep 5
		read_observability
	done
fi

# Whether an External store accepts the metrics of the Managed Collector: the
# status and the reason of ObservabilityStoreReady, separated by |, with the
# status Unreported if the operator has not written it for the current spec.
# Nothing where the operator does not check it. Only a reason that the operator
# writes is passed on. From the KubeNeuron on stdin.
store_delivery() {
	jq -r '
		.metadata.generation as $generation |
		select(.spec.observability.collector.mode == "Managed" and .spec.observability.store.mode == "External") |
		([.status.conditions[]? | select(.type == "ObservabilityStoreReady" and .observedGeneration == $generation)] | last) as $condition |
		"\($condition.status // "Unreported")|\($condition.reason // "" |
			if IN("Delivering", "DeliveringWithRefusals", "NotDelivering", "NothingToDeliver", "DeliveryUnknown") then . else "" end)"'
}
# The store is the user's and an answer can take minutes: this neither waits
# for one nor fails without one.
IFS='|' read -r store_status store_reason < <(store_delivery <<<"$observability_root") || :
[[ $observability_unread == 0 || -z $store_status ]] || store_status=Unread
if ((observability_unread)); then
	headline=$(printf '\033[1;33mKubeNeuron is Ready; the state of the observability components was not confirmed.\033[0m')
elif [[ -z $observability && $store_status == False ]]; then
	headline=$(printf '\033[1;33mKubeNeuron is Ready; condition ObservabilityStoreReady is False%s.\033[0m' "${store_reason:+, reason $store_reason}")
elif [[ -z $observability ]]; then
	headline=$(printf '\033[1;32m✓ KubeNeuron is Ready.\033[0m')
elif [[ $observability == "otel-collector|"* && $observability != *$'\n'* ]]; then
	# Only the Collector: the store, its rules and Grafana are available, or
	# not the operator's to run.
	headline=$(printf '\033[1;33mKubeNeuron is Ready; the OTel Collector is not.\033[0m')
else
	headline=$(printf '\033[1;33mKubeNeuron is Ready; metrics are not: %s.\033[0m' "$(component_names "$observability")")
fi

# The API token and the controller's https, as the installation names them:
# a re-run keeps the spec of an existing installation, which may name others
# than a new one. Only the names are read, never what the Secrets hold. This
# and what follows about the spec is from the last read of the installation
# that succeeded, not from another one that can fail.
spec_field() { # $1 = path in the spec, separated by dots; nothing if it is not set
	jq -r --arg path "$1" '.spec | getpath($path | split(".")) // "" | tostring' <<<"$observability_root"
}
api_token_secret=$(spec_field notifications.operatorAPIToken.name)
api_token_key=$(spec_field notifications.operatorAPIToken.key)
api_tls_secret=$(spec_field tls.publicServerSecretRef.name)
api_token_secret=${api_token_secret:-$NAME-operator-api-token}
api_token_key=${api_token_key:-token}
api_server="--server http://127.0.0.1:8080"
[[ -z $api_tls_secret ]] || api_server="--server https://127.0.0.1:8080 --ca-file kubeneuron-ca.crt"
cat <<EOF

$headline

EOF
if [[ -n $api_tls_secret ]]; then
	echo '  Panel / API   https://127.0.0.1:8080 once the port-forward under Next steps is running'
else
	echo '  Panel / API   http://127.0.0.1:8080 once the port-forward under Next steps is running'
fi
if ((panel_admin_written)); then
	cat <<EOF
  Sign in       $ADMIN_USER; the generated password is in Secret $NAME-panel-admin:
                kubectl -n $NS get secret $NAME-panel-admin -o jsonpath='{.data.password}' | base64 -d
                KubeNeuron does not use this Secret. After your first sign-in, change the password (see docs/install.md#change-a-panel-password), then delete this Secret.
EOF
elif ((panel_users_kept)); then
	cat <<EOF
  Sign in       unchanged: the $NAME-panel-users Secret was kept
EOF
fi
if [[ $api_token_key == token ]]; then
	printf '  API token     stored in Secret %s; the status command below loads it.\n' "$api_token_secret"
else
	printf '  API token     stored in Secret %s, key %s; the status command below loads it.\n' "$api_token_secret" "$api_token_key"
fi
execution_mode=$(spec_field safety.executionMode)
if [[ $execution_mode == DryRun ]]; then
	echo "  Mode          DryRun — detection, workflows, approvals, audit; no node action is performed."
else
	echo "  Mode          $execution_mode (kept from the existing installation)"
fi
# Node-level actions need both permissions: the operator's and the installation's.
node_level_docs="see docs/install.md#allow-node-level-actions-on-a-cloud-cluster"
node_level_asked=$(spec_field safety.nodeLevelActions)
if ! final_args=$(operator_args); then
	node_level_said="not turned on"
	[[ $node_level_asked != true ]] || node_level_said="turned on"
	echo "  Node-level actions  $node_level_said for this installation (spec.safety.nodeLevelActions); this run could not read whether the operator allows them: $node_level_docs"
elif [[ $(operator_permission <<<"$final_args") == true ]]; then
	if [[ $node_level_asked == true ]]; then
		echo "  Node-level actions  allowed by the operator and turned on for this installation"
	else
		echo "  Node-level actions  allowed by the operator; not turned on for this installation (spec.safety.nodeLevelActions): $node_level_docs"
	fi
elif [[ $node_level_asked == true ]]; then
	echo "  Node-level actions  not allowed by the operator; this installation asks for them (spec.safety.nodeLevelActions): $node_level_docs"
else
	echo "  Node-level actions  not allowed by the operator"
fi
if [[ $(spec_field observability.grafana.mode) == Managed ]]; then
	cat <<EOF
  Dashboards    kubectl -n $NS port-forward service/$NAME-grafana 3000:3000
                → http://127.0.0.1:3000 (user admin; password:
                kubectl -n $NS get secret $NAME-grafana-admin -o jsonpath='{.data.admin-password}' | base64 -d)
  Metrics       the state of the store, Grafana and metric-alert detection
                is in the conditions ObservabilityStoreReady,
                ObservabilityGrafanaReady and AlertDetectionConfigured:
                kubectl get kubeneuron $NAME -o jsonpath='{.status.conditions}'
EOF
fi
store_condition='{.status.conditions[?(@.type=="ObservabilityStoreReady")]'
case $store_status in
	False)
		cat <<EOF
  Metrics store external. The condition ObservabilityStoreReady is False${store_reason:+, reason $store_reason}.
                Its message says what the operator saw:
                kubectl get kubeneuron $NAME -o jsonpath='$store_condition.message}'
EOF
		;;
	Unknown)
		cat <<EOF
  Metrics store external. The operator does not know at this moment whether the store accepts
                the metrics: condition ObservabilityStoreReady is Unknown${store_reason:+, reason $store_reason}.
                Read it again later:
                kubectl get kubeneuron $NAME -o jsonpath='$store_condition.status}{" "}$store_condition.reason}{" "}$store_condition.message}'
EOF
		;;
	Unreported)
		cat <<EOF
  Metrics store external. The operator has not reported yet whether the store accepts
                the metrics. Read the condition ObservabilityStoreReady later:
                kubectl get kubeneuron $NAME -o jsonpath='$store_condition.status}{" "}$store_condition.reason}{" "}$store_condition.message}'
EOF
		;;
esac
cat <<EOF

  TLS           issued and renewed by the operator; to bring your own,
                follow docs/install.md §3 or deploy/cert-manager/.

Next steps
EOF
((retained_claim_used == 0)) ||
	echo '  If automation was paused before the uninstall, it is still paused: check kubeneuronctl status. Start the port-forward and load the token again with the commands below.'

release_page="https://github.com/kubeneuron/kubeneuron/releases"
case $(uname -s) in
	Linux) cli_os=linux; checksum='sha256sum -c' ;;
	Darwin) cli_os=darwin; checksum='shasum -a 256 -c' ;;
	*) cli_os='' ;;
esac
case $(uname -m) in
	x86_64|amd64) cli_arch=amd64 ;;
	arm64|aarch64) cli_arch=arm64 ;;
	*) cli_arch='' ;;
esac
# Shell variables in the printed commands are expanded in the operator's terminal.
# shellcheck disable=SC2016
if [[ -z $cli_os || -z $cli_arch || -z $VERSION || $VERSION == latest || $REPO_SLUG != kubeneuron/kubeneuron ]]; then
	printf '  CLI downloads: %s\n' "$release_page"
else
	bundle="kubeneuronctl-$VERSION-$cli_os-$cli_arch"
	archive="$bundle.tar.gz"
	base="$release_page/download/$VERSION"
	echo '  In this terminal, download the CLI for the installed release and verify its checksum.'
	printf '  cli_dir=$(mktemp -d) && (cd "$cli_dir" && curl -fsSLO %q && curl -fsSLO %q && awk -v file=%q '\''$2 == file {print; found++} END {exit found != 1}'\'' %q > cli.sha256 && %s cli.sha256 && tar -xzf %q %q && mv %q kubeneuronctl)\n' "$base/$archive" "$base/checksums-$VERSION.txt" "$archive" "checksums-$VERSION.txt" "$checksum" "$archive" "$bundle" "$bundle"
	echo '  Put the CLI on your PATH for this terminal session, so that the commands KubeNeuron prints work as they are.'
	echo '  export PATH="$cli_dir:$PATH"'
fi
echo '  In a second terminal, start port forwarding to the controller and leave it running.'
printf '  kubectl -n %q port-forward service/%q-controller 8080:8080\n' "$NS" "$NAME"
if [[ -n $api_tls_secret ]]; then
	printf '  The controller serves https with the certificate in Secret %s. Back in the first terminal, save its CA: the command below writes it from the Secret'\''s ca.crt. If the Secret has no ca.crt, the file is empty: get the CA certificate from whoever issued the certificate and save it as kubeneuron-ca.crt. The commands below reach the controller as 127.0.0.1, so the certificate must name 127.0.0.1; if it does not, put a name it carries that leads to 127.0.0.1 in --server.\n' "$api_tls_secret"
	# shellcheck disable=SC2016
	printf '  kubectl -n %q get secret %q -o jsonpath='\''{.data.ca\\.crt}'\'' | base64 -d > kubeneuron-ca.crt\n' "$NS" "$api_tls_secret"
	echo "  Then load the API token from the Kubernetes Secret and check the controller's status."
else
	echo "  Back in the first terminal, load the API token from the Kubernetes Secret and check the controller's status."
fi
# shellcheck disable=SC2016
printf '  KUBENEURONCTL_TOKEN=$(kubectl -n %q get secret %q -o jsonpath='\''{.data.%s}'\'' | base64 -d) && export KUBENEURONCTL_TOKEN && kubeneuronctl %s status\n' "$NS" "$api_token_secret" "${api_token_key//./\\.}" "$api_server"
if [[ $execution_mode == DryRun ]]; then
	echo '  In the first terminal, open a DryRun incident for a node of this cluster: put a name from kubectl get nodes in place of <node>.'
	echo "  kubeneuronctl $api_server remediate <node> --class xid-app"
	echo '  KubeNeuron puts the incident under the observe playbook. In DryRun it performs no node actions.'
fi

if ((${#annotation_left[@]})); then
	echo
	printf '\033[1;33mWARNING:\033[0m An earlier kubectl apply may have kept a copy of the data of these Secrets in the annotation kubectl.kubernetes.io/last-applied-configuration, and this run did not remove it:\n'
	for secret in "${annotation_left[@]}"; do
		echo "  kubectl -n $NS annotate secret $secret kubectl.kubernetes.io/last-applied-configuration-"
	done
	echo '  Run each command with a user who may update Secrets in this namespace. It removes only the annotation; the keys stay.'
fi
# Last, what does not run of what the installer put on the cluster.
# shellcheck disable=SC2016
check_again=$(printf '  To check them again later, run kubectl get kubeneuron %s -o jsonpath='\''{range .status.conditions[*]}{.type}{"="}{.status}{" "}{.reason}{"\\n"}{end}'\''' "$NAME")
if ((observability_unread)); then
	echo
	if [[ -n $observability ]]; then
		printf '\033[1;33mWARNING:\033[0m could not confirm the current state of the observability components: the last read of KubeNeuron %s failed. At the last read that succeeded, these were not running yet: %s.\n' "$NAME" "$(component_names "$observability")"
	else
		printf '\033[1;33mWARNING:\033[0m could not read the state of the observability components of KubeNeuron %s, so this run does not know whether they run.\n' "$NAME"
	fi
	[[ $store_status != Unread ]] ||
		printf '\033[1;33mWARNING:\033[0m could not read condition ObservabilityStoreReady of KubeNeuron %s, so this run does not know whether the store accepts the metrics.\n' "$NAME"
	printf '%s\n' "$check_again"
elif [[ -n $observability ]]; then
	unscheduled=$(unscheduled_pods)
	described="" reasons=""
	echo
	printf '\033[1;33mWARNING:\033[0m These observability components are not running yet:\n'
	while IFS='|' read -r component message; do
		reason=""
		while IFS='|' read -r c p m; do
			[[ $c != "$component" || -n $reason ]] || { reason=$m; described=${described:-$p}; }
		done <<<"$unscheduled"
		if [[ -n $reason ]]; then
			reason=$(plain_message "$reason")
			printf '  %-16s cannot be scheduled: %s\n' "$(component_name "$component")" "$reason"
			reasons+="$reason"$'\n'
		else
			printf '  %-16s not available yet: %s\n' "$(component_name "$component")" "$(plain_message "$message")"
		fi
	done <<<"$observability"
	echo '  Detection by the agents and recovery work without them. Until they run, the dashboards and metric alerts that need them are not available.'
	[[ $reasons != *"Too many pods"* ]] || echo "  $pod_limit_hint"
	[[ -z $described ]] || echo "  To see why a Pod is not scheduled, run kubectl -n $NS describe pod $described"
	printf '%s\n' "$check_again"
fi
