# shellcheck shell=bash
# SPDX-License-Identifier: Apache-2.0
# What the kubectl stand-ins of the test-install-*.sh suites share: the JSON
# objects that install.sh reads, and the answer of a cluster for the reads a
# suite does not care about. A stand-in sources this file, answers the calls
# of its own cases and passes the rest to cluster_answer. $T is the suite's
# directory; $T/root exists once the installation does.

# install.sh gives the reads as JSON a limit. The last one counts, as with
# kubectl: REQUEST_TIMEOUT holds it, $T/limits lists it with the arguments, and
# the stand-in goes on without it. Sourced without arguments of its own, this
# file changes those of the stand-in.
REQUEST_TIMEOUT=""
if [[ $# -gt 2 && ${*: -2} == "-o json" ]]; then
	other_arguments=()
	for argument; do
		if [[ $argument == --request-timeout=* ]]; then REQUEST_TIMEOUT=${argument#*=}; else other_arguments+=("$argument"); fi
	done
	set -- "${other_arguments[@]}"
	printf '%s %s\n' "${REQUEST_TIMEOUT:-none}" "$*" >>"$T/limits"
fi

# object prints an object with a name, a uid and a resourceVersion.
object() { # $1 = name, $2 = namespace or "", $3 = jq filter that completes it, then jq arguments
	jq -n --arg name "$1" --arg namespace "$2" "${@:4}" '
		{metadata: ({name: $name, uid: ("uid-" + $name), resourceVersion: "7"} +
			if $namespace == "" then {} else {namespace: $namespace} end)} | '"${3:-.}"
}
list() { jq -s '{items: .}'; } # the objects on stdin as a list
not_found() { # $1 = the resource as kubectl names it, $2 = name
	printf 'Error from server (NotFound): %s "%s" not found\n' "$1" "$2" >&2
	exit 1
}
# root prints the installation, Ready for its generation 2.
# shellcheck disable=SC2119,SC2120 # the stand-ins pass the arguments
root() { # $1 = jq filter that changes it, then jq arguments
	object kubeneuron "" '.metadata.generation = 2 | .spec = {namespace: "kube-neuron", safety: {executionMode: "DryRun"}} |
		.status.conditions = [{type: "Ready", status: "True", observedGeneration: 2}] | '"${1:-.}" "${@:2}"
}
# deployment prints a Deployment that has rolled out its generation 3.
deployment() { # $1 = name, $2 = namespace, $3 = jq filter that changes it, then jq arguments
	object "$1" "$2" '.metadata.generation = 3 | .spec = {replicas: 1, template: {spec: {containers: [{name: "operator"}]}}} |
		.status = {observedGeneration: 3, replicas: 1, updatedReplicas: 1, availableReplicas: 1} | '"${3:-.}" "${@:4}"
}
# read_apply passes on the manifest on stdin and keeps the installation in it.
read_apply() {
	local manifest
	manifest=$(cat)
	[[ $'\n'$manifest$'\n' != *$'\nkind: KubeNeuron\n'* ]] || printf '%s\n' "$manifest" >"$T/root"
	printf '%s\n' "$manifest"
}
# cluster_answer answers kubectl's arguments if they are a read as JSON: the
# namespaces of NAMESPACES exist, the Deployments have rolled out, the
# installation exists with EXISTING or $T/root, one StorageClass is the default,
# and there is nothing else.
# While $T/no-namespace exists, the namespace of the installation does not, and
# the API server names that namespace for every object in it. The apply of a
# file with a Namespace ends that.
cluster_answer() {
	local namespace=""
	[[ $1 != -n ]] || { namespace=$2; shift 2; }
	if [[ $1 == apply && -f ${3:-} ]] && grep -Fxq 'kind: Namespace' "$3"; then rm -f "$T/no-namespace"; fi
	[[ $1 == get && ${*: -2} == "-o json" ]] || return 0
	[[ -z $namespace || ! -e $T/no-namespace ]] || not_found namespaces "${MISSING_NAMESPACE:-$namespace}"
	case "$2 $3" in
	"namespaces -o") for name in ${NAMESPACES:-kube-neuron}; do object "$name" ""; done | list ;;
	"kubeneurons -o") if [[ -n ${EXISTING:-} ]]; then root; fi | list ;;
	"storageclasses -o") object standard "" '.metadata.annotations["storageclass.kubernetes.io/is-default-class"] = "true"' | list ;;
	"services "*) echo '{"items":[]}' ;;
	"namespace "*) object "$3" "" ;;
	"deployment "*) deployment "$3" "$namespace" ;;
	"kubeneuron kubeneuron")
		[[ -n ${EXISTING:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io "$3"
		root ;;
	"secret "*) not_found secrets "$3" ;;
	"clusterrole "*|"clusterrolebinding "*) not_found "$2s.rbac.authorization.k8s.io" "$3" ;;
	esac
}
