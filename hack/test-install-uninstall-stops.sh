#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Pins the lines deploy/install.sh --uninstall prints when it stops: each
# names the installation, the PVC or the object it was deleting and the next
# step, in every state it can print in, the line on the operator that
# the installations that remain leave without its affinity, and what it does
# with the checkpoint requests and notices on Pods. kubectl is a stub; the clock of the
# 120-second waits is advanced by a stubbed sleep.
#
#   hack/test-install-uninstall-stops.sh

set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"

# The cluster is described by these variables:
#   ROOT              live | deleting | empty for an installation that is gone
#                     never-served or no-longer-served for a cluster that does
#                     not serve the kind, as kubectl 1.34.1 answers there
#   KIND_GONE         the KubeNeurons can no longer be listed after the root DELETE
#   CRD               what the reads of the CRDs find: present | absent (the
#                     default with ROOT never-served or no-longer-served) |
#                     deleting | unreadable; back and lost are absent
#                     at the first read, then present or unreadable; pack is
#                     absent, while the playbooks and the policies have theirs;
#                     policies is only that of the policies present
#   PACK_CRDS         with ROOT never-served or no-longer-served, the playbooks and
#                     the policies are still served
#   PACK_GONE         only the playbooks and the policies are not served
#   ROOT_AFTER_MARK   moved (another namespace) | deleting after the retention mark
#   ROOT_STAYS        the installation is still there after its DELETE
#   PVC               owned | foreign | deleting | empty for no state PVC
#                     collected with the root or raced at DELETE (also METRICS)
#                     unreadable after the root DELETE (also METRICS)
#                     not-found-output | unversioned | other-name | other-namespace on first read
#   NAMESPACE_GONE    the namespace the API names as missing when an object in
#                     kube-neuron is read by name; with NAMESPACE_GONE_AT
#                     root-deleted only after the root DELETE, and with root
#                     when the installation is read
#   AFTER_RACE        present, replaced or unreadable after NotFound, or conflict on DELETE
#                     before-delete for a replacement already visible before the DELETE
#   OWNERS_STAY       the operator never releases the PVC for retention
#   PVC_AFTER_MARK    deleting when the operator releases the marked PVC
#                     or unreadable until the retention wait expires
#   OPERATOR_NS       the operator namespaces, separated by spaces
#   CONTROLLER_STAYS  the controller Deployment is still there
#   CONTROLLER_PODS   fail the Pod list before (fail) or after (fail-after-list) printing it
#   AGENT_NODES       the nodes where the agent runs, separated by spaces
#   OBJECTS           there is a playbook, a policy and a Secret to delete
#                     unreadable-playbook fails the last playbook read
#                     unreadable-secret fails the initial Secret scan
#                     secret-final-unreadable, -uid or -version affects the second read
#   OWN               there is a playbook and a policy without the labels of
#                     install.sh, and one of each with the labels of another
#                     installation; fail: their lists fail
#   METRICS           there is a Managed metrics store PVC; conflict: it changes at DELETE
#   REMAINING         the other installations, a line each, as name,
#                     installation namespace and spec.controller.allowGPUNodes,
#                     tab-separated; LIST_RC fails the list
#   JOURNAL           a labelled Node, with the race or error named below
#   JOINS_AT          the read of the installations, by its number, from which
#                     on there is one more, or pod, for the first one after
#                     a Pod was read; with JOINS_UNREAD that read fails
#   AFFINITY          the operator Deployment's affinity, empty for none;
#                     OPERATOR_READ_RC fails its read
#   FAIL_DELETE       a DELETE of an API path with this text fails
#   POD_USERS         Pods in the namespace that mount a PVC, separated by
#                     spaces, each POD:PVC[:COMPONENT[:PHASE[:INSTANCE[:MANAGER]]]];
#                     a COMPONENT makes it a Pod of the installation, labelled
#                     with INSTANCE (default kubeneuron) and managed by MANAGER
#                     (default kubeneuron-operator, - for no label). PVC may be
#                     several claims joined by +. fail: the list fails
#   REQUESTS          Pods that carry a checkpoint request, a notice or both,
#                     separated by spaces, each NAMESPACE/POD:INCIDENT[:STATE],
#                     where INCIDENT is ID for a request, /ID for a notice,
#                     ID/ID for both and /- for the withdrawal key alone; ID@MARK
#                     adds a mark, with ~ for its /, % in an ID is a line
#                     break, and + a space. STATE: forbidden
#                     refuses every patch, moved the first one, taken too, after
#                     which another installation has its request there, gone has no
#                     Pod any more, cleared no request any more, unreadable
#                     fails the read. fail: the list fails
# Every write is appended to $STATE/mutations.
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
T=$STATE
source "$STAND_IN"
s=$STATE
not_found() {
	printf 'Error from server (NotFound): %s "%s" not found\n' "$1" "$2" >&2
	exit 1
}
# Reads can suppress kubectl's stderr. Check this file after each run too.
unexpected() {
	echo "unexpected: kubectl $*" >>"$s/unexpected"
	exit 9
}
# kubectl 1.33.12 and 1.34.1 print this line, and exit with 1, for a PVC,
# Deployment, Secret or Pod in a namespace that does not exist.
if [[ -n ${NAMESPACE_GONE:-} ]]; then
	case "${NAMESPACE_GONE_AT:-}" in
	"") [[ "$1 $2 $3" != "-n kube-neuron get" || $5 == -* ]] || not_found namespaces "$NAMESPACE_GONE" ;;
	root-deleted) [[ "$1 $2 $3" != "-n kube-neuron get" || $5 == -* || ! -e $s/root-deleted ]] || not_found namespaces "$NAMESPACE_GONE" ;;
	root) [[ "$1 $2 $3" != "get kubeneuron kubeneuron" ]] || not_found namespaces "$NAMESPACE_GONE" ;;
	esac
fi
# not_served KIND: the answer for a kind whose CRD does not exist.
not_served() {
	case "$ROOT" in
	never-served) echo "error: the server doesn't have a resource type \"$1\"" >&2; exit 1 ;;
	no-longer-served) echo "Error from server (NotFound): the server could not find the requested resource (get $1.kubeneuron.io)" >&2; exit 1 ;;
	esac
}
case "$1 $2" in
"get kubeneuron" | "get kubeneurons") not_served "$2" ;;
"get gpuplaybooks" | "get gpuremediationpolicies")
	[[ -z ${PACK_GONE:-} ]] || { ROOT=never-served; not_served "$2"; }
	[[ -n ${PACK_CRDS:-} ]] || not_served "$2" ;;
esac
case " $* " in
" version ") ;;
" get crd "*".kubeneuron.io -o json ")
	echo "$3" >>"$s/crd-reads"
	crd=${CRD:-present}
	[[ -n ${CRD:-} || $ROOT != *-served ]] || crd=absent
	case $crd in
	back | lost) [[ $(grep -c . "$s/crd-reads") != 1 ]] || crd=absent ;;
	pack) [[ $3 != kubeneurons.* ]] || crd=absent ;;
	policies) [[ $3 == gpuremediationpolicies.* ]] || crd=absent ;;
	esac
	case $crd in
	absent) not_found customresourcedefinitions.apiextensions.k8s.io "$3" ;;
	unreadable | lost) echo "Error from server (Forbidden): customresourcedefinitions.apiextensions.k8s.io \"$3\" is forbidden" >&2; exit 1 ;;
	esac
	jq -n --arg name "$3" --arg crd "$crd" '{metadata:({name:$name,uid:"uid-crd",resourceVersion:"1"}
		+ (if $crd == "deleting" then {deletionTimestamp:"2026-01-01T00:00:00Z"} else {} end))}' ;;
*" get kubeneuron kubeneuron -o json "*)
	[[ -n $ROOT && ( ! -e $s/root-deleted || -n ${ROOT_STAYS:-} ) ]] || not_found kubeneurons.kubeneuron.io kubeneuron
	if [[ -e $s/annotated ]]; then ROOT=${ROOT_AFTER_MARK:-$ROOT}; fi
	jq -n --arg root "$ROOT" '{metadata:({name:"kubeneuron",uid:"uid-1",resourceVersion:"1"}
		+ (if $root == "deleting" then {deletionTimestamp:"2026-01-01T00:00:00Z"} else {} end)),
		spec:{namespace:(if $root == "moved" then "other" else "kube-neuron" end),agent:{image:"kubeneuron-agent:test"}}}' ;;
*" get kubeneuron -"*|*" get kubeneurons -o json "*)
	[[ -z ${KIND_GONE:-} || ! -e $s/root-deleted ]] || { ROOT=no-longer-served; not_served "$2"; }
	joined=""
	if [[ $2 == kubeneurons ]]; then
		[[ ${LIST_RC:-0} == 0 ]] || exit "$LIST_RC"
	else
		echo read >>"$s/installation-reads"
		if [[ -e $s/joined ]] || [[ ${JOINS_AT:-} == pod && -e $s/pod-read ]] ||
			[[ ${JOINS_AT:-} == [0-9]* && $(grep -c . "$s/installation-reads") -ge ${JOINS_AT:-} ]]; then
			[[ -z ${JOINS_UNREAD:-} ]] || { echo "Error from server (Forbidden): kubeneurons is forbidden" >&2; exit 1; }
			joined=second
		fi
	fi
	if [[ -z $joined && -z ${REMAINING:-} ]]; then echo '{"items":[]}'; exit 0; fi
	jq -n --arg rows "$joined"$'\n'"${REMAINING:-}" '{items:[$rows | splits("\n") | select(length > 0) | split("\t") |
		{metadata:{name:.[0],uid:("uid-" + .[0]),resourceVersion:"1"},
		spec:((if (.[1] // "") == "" then {} else {namespace:.[1]} end) +
			(if (.[2] // "") == "" then {} else {controller:{allowGPUNodes:(.[2] == "true")}} end))}]}' ;;
*" -n kube-neuron get deployment kubeneuron-operator -o json "*)
	[[ ${OPERATOR_READ_RC:-0} == 0 ]] || exit "$OPERATOR_READ_RC"
	jq -n --arg affinity "${AFFINITY-nodeAffinity}" '
		{metadata:{name:"kubeneuron-operator",namespace:"kube-neuron",uid:"op-kube-neuron",resourceVersion:"1"},
		spec:{template:{spec:(if $affinity == "" then {} else {affinity:{nodeAffinity:{}}} end)}}}' ;;
*" get deployments --all-namespaces "*)
	jq -n --arg ns "${OPERATOR_NS-kube-neuron}" '{items:[$ns | splits(" ") | select(length > 0) |
		{metadata:{name:"kubeneuron-operator",namespace:.,uid:("op-" + .),resourceVersion:"1"}}]}' ;;
*" pvc kubeneuron-metrics-store -o json "*)
	if [[ ${METRICS:-} == unreadable && -e $s/root-deleted ]]; then exit 1; fi
	if [[ ${METRICS:-} == collected && -e $s/root-deleted ]]; then not_found persistentvolumeclaims kubeneuron-metrics-store; fi
	[[ -n ${METRICS:-} && ! -e $s/metrics-deleted ]] || not_found persistentvolumeclaims kubeneuron-metrics-store
	echo '{"metadata":{"name":"kubeneuron-metrics-store","namespace":"kube-neuron","uid":"uid-m","resourceVersion":"1","labels":{"app.kubernetes.io/instance":"kubeneuron","app.kubernetes.io/component":"metrics-store","app.kubernetes.io/managed-by":"kubeneuron-operator"}}}' ;;
*" pvc kubeneuron-controller-state -o json "*)
	if [[ $PVC == unreadable && -e $s/root-deleted ]]; then exit 1; fi
	if [[ $PVC == collected && -e $s/root-deleted ]]; then not_found persistentvolumeclaims kubeneuron-controller-state; fi
	[[ -n $PVC && ! -e $s/pvc-deleted ]] || not_found persistentvolumeclaims kubeneuron-controller-state
	uid=uid-pvc
	if [[ $PVC == raced && ${AFTER_RACE:-} == before-delete && -e $s/root-deleted ]]; then uid=replacement; fi
	if [[ -e $s/pvc-raced ]]; then
		case ${AFTER_RACE:-} in
		unreadable) exit 1 ;;
		present) ;;
		replaced | conflict) uid=replacement ;;
		*) not_found persistentvolumeclaims kubeneuron-controller-state ;;
		esac
	fi
	owner=uid-1
	retained=""
	[[ $PVC != foreign ]] || owner=uid-other
	if [[ $PVC == retained* || -e $s/annotated ]]; then
		retained=kubeneuron
		[[ -n ${OWNERS_STAY:-} ]] || owner=""
	fi
	if [[ -e $s/annotated ]]; then
		PVC=${PVC_AFTER_MARK:-$PVC}
		if [[ $PVC == unreadable ]]; then
			echo read >>"$s/marked-reads"
			exit 1
		fi
	fi
	jq -n --arg uid "$uid" --arg pvc "$PVC" --arg owner "$owner" --arg retained "$retained" '
		{metadata:({name:"kubeneuron-controller-state",namespace:"kube-neuron",uid:$uid,resourceVersion:"1"}
		+ (if $pvc | endswith("deleting") then {deletionTimestamp:"2026-01-01T00:00:00Z"} else {} end)
		+ (if $owner == "" then {} else {ownerReferences:[{uid:$owner}]} end)
		+ (if $retained == "" then {} else {annotations:{"kubeneuron.io/retain-state-for":$retained,"kubeneuron.io/retain-state-uid":"uid-1"}} end))}
		| if $pvc == "unversioned" then del(.metadata.resourceVersion)
		  elif $pvc == "other-name" then .metadata.name = "other"
		  elif $pvc == "other-namespace" then .metadata.namespace = "other"
		  else . end'
	if [[ $PVC == not-found-output ]]; then not_found persistentvolumeclaims kubeneuron-controller-state; fi ;;
*" annotate pvc "*) echo "annotate pvc" >>"$s/mutations"; touch "$s/annotated" ;;
*" get daemonsets -l "*) echo '{"items":[{"metadata":{"name":"kubeneuron-agent","namespace":"kube-neuron","uid":"agent-ds","resourceVersion":"1","ownerReferences":[{"controller":true,"uid":"uid-1"}]}}]}' ;;
*" get pods -l "*"component in "*" -o json "*)
	[[ ! -e $s/root-deleted ]] || { echo '{"items":[]}'; exit 0; }
	jq -n --arg nodes "${AGENT_NODES:-}" '{items:[$nodes | splits(" ") | select(length > 0) |
		{metadata:{name:("agent-" + .),uid:("uid-" + .),resourceVersion:"1",namespace:"kube-neuron",
			ownerReferences:[{controller:true,kind:"DaemonSet",uid:"agent-ds"}]}, spec:{nodeName:.}}]}' ;;
*" get pods -A -o json "*)
	[[ ${REQUESTS:-} != fail ]] || { echo "Error from server (Forbidden): pods is forbidden" >&2; exit 1; }
	[[ -n ${REQUESTS:-} ]] || { echo '{"items":[]}'; exit 0; }
	jq -n --arg requests "$REQUESTS" '{items:[$requests | splits(" ") | split(":") |
		(.[0] | split("/")) as $pod | (.[1] | split("/")) as $ids |
		{metadata:{name:$pod[1], namespace:$pod[0], uid:"uid-pod",resourceVersion:"1",
			annotations:((if $ids[0] == "" then {} else {"kubeneuron.io/checkpoint-incident":$ids[0]} end)
				+ (if $ids[1] == "-" then {"kubeneuron.io/checkpoint-advisory-withdrawn-at":"a time"}
					elif $ids[1] then {"kubeneuron.io/checkpoint-advisory-incident":$ids[1]} else {} end))},spec:{}}]}' ;;
*" get pod "*" -o json "*|*" patch pod "*" --type=json -p "*)
	for request in ${REQUESTS:-}; do
		IFS=: read -r pod incident state <<<"$request"
		[[ $pod != "$2/$5" ]] || break
	done
	[[ $pod == "$2/$5" ]] || unexpected "$@"
	[[ $state != taken || ! -e $s/patched-$5 ]] || incident=inc-8@uid-2~inc-8
	if [[ $3 == get ]]; then
		touch "$s/pod-read"
		case $state in
		gone) not_found pods "$5" ;;
		unreadable) echo "Error from server (InternalError): read failed" >&2; exit 1 ;;
		cleared) jq -n --arg ns "$2" --arg name "$5" '{metadata:{name:$name,namespace:$ns,uid:"uid-pod",resourceVersion:"2",annotations:{team:"ml"}},spec:{}}' ;;
		*) jq -n --arg ns "$2" --arg name "$5" --arg incident "$incident" --arg reads "$(cat "$s/patched-$5" 2>/dev/null)" '{spec:{}, metadata:{name:$name,namespace:$ns,uid:"uid-pod",resourceVersion:"1",annotations:({team:"ml",
			"kubeneuron.io/checkpoint":"true", "kubeneuron.io/checkpoint-state":"started:x"}
			+ ($incident | gsub("[+]"; " ") | split("/") | map(split("@")) |
				(if .[0] == [] then {} else {"kubeneuron.io/checkpoint-incident":(.[0][0] | sub("%"; "\n")), "kubeneuron.io/checkpoint-reason":("a \"quoted\" reason" + $reads)}
					+ (if .[0][1] then {"kubeneuron.io/checkpoint-installation":(.[0][1] | sub("~"; "/"))} else {} end) end)
				+ (if .[1] == ["-"] then {"kubeneuron.io/checkpoint-advisory-withdrawn-at":"a time"} elif .[1] then {"kubeneuron.io/checkpoint-advisory-incident":.[1][0], "kubeneuron.io/checkpoint-advisory-withdrawn-at":"a time"}
					+ (if .[1][1] then {"kubeneuron.io/checkpoint-advisory-installation":(.[1][1] | sub("~"; "/"))} else {} end) else {} end)))}}' ;;
		esac
	elif [[ $state == forbidden || ( ( $state == moved || $state == taken ) && ! -e $s/patched-$5 ) ]]; then
		printf ' of a later read' >"$s/patched-$5"
		echo "The request is invalid: the server rejected our request due to an error in our request" >&2
		exit 1
	else
		echo "patch $2/$5 $8" >>"$s/mutations"
		echo "pod/$5 patched"
	fi ;;
*" get pods -o json "*)
	[[ ${POD_USERS:-} != fail ]] || { echo "Error from server (Forbidden): pods is forbidden" >&2; exit 1; }
	jq -n --arg users "${POD_USERS:-}" '{items:[$users | splits(" ") | select(length > 0) | split(":") |
		{metadata:{name:.[0],namespace:"kube-neuron",uid:("uid-" + .[0]),resourceVersion:"1",labels:(if (.[2] // "") != "" then {"app.kubernetes.io/instance":((.[4] // "") | if . == "" then "kubeneuron" else . end),
			"app.kubernetes.io/component":.[2]} + (if .[5] == "-" then {} else {"app.kubernetes.io/managed-by":"kubeneuron-operator"} end)
			else {"app.kubernetes.io/component":"restore-helper"} end)},
		spec:{volumes:[.[1] | splits("[+]") | {name:"data", persistentVolumeClaim:{claimName:.}}]},
		status:{phase:((.[3] // "") | if . == "" then "Running" else . end)}}]}' ;;
*" get deployment kubeneuron-controller -o json "*)
	[[ -n ${CONTROLLER_STAYS:-} ]] || not_found deployments.apps kubeneuron-controller
	echo '{"metadata":{"name":"kubeneuron-controller","namespace":"kube-neuron","uid":"ctl","resourceVersion":"1"},"spec":{"template":{"spec":{}}}}' ;;
*" get pods -l app.kubernetes.io/instance=kubeneuron,app.kubernetes.io/component=controller,"*)
	if [[ -n ${CONTROLLER_PODS:-} ]]; then
		echo read >>"$s/controller-pod-reads"
		[[ $CONTROLLER_PODS != fail-after-list ]] || echo '{"items":[]}'
		exit 1
	fi
	echo '{"items":[]}' ;;
*" get gpuplaybooks "*|*" get gpuremediationpolicies "*)
	case "$2" in
	gpuplaybooks) name=kubeneuron-observe; uid=uid-p ;;
	gpuremediationpolicies) name=kubeneuron-xid; uid=uid-r ;;
	esac
	installation=kubeneuron
	if [[ $3 == -l ]]; then
		case "$4" in
		kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation=kubeneuron)
			[[ -n ${OBJECTS:-} ]] || { echo '{"items":[]}'; exit 0; } ;;
		kubeneuron.io/installed-by=install-sh,!kubeneuron.io/installation)
			echo '{"items":[]}'; exit 0 ;;
		kubeneuron.io/installed-by!=install-sh|kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation,kubeneuron.io/installation!=kubeneuron)
			[[ ${OWN:-} != fail ]] || { echo "Error from server (Forbidden): the list is forbidden" >&2; exit 1; }
			[[ -n ${OWN:-} ]] || { echo '{"items":[]}'; exit 0; }
			if [[ $4 == kubeneuron.io/installed-by!=install-sh ]]; then
				name="my-$2"; installation=""
			else
				name="other-$2"; installation=other
			fi
			uid="uid-$name" ;;
		*) unexpected "$@" ;;
		esac
	else
		[[ -n ${OBJECTS:-} && $3 == "$name" ]] || unexpected "$@"
		[[ $OBJECTS != unreadable-playbook || $2 != gpuplaybooks ]] || exit 1
	fi
	jq -n --arg name "$name" --arg uid "$uid" --arg inst "$installation" --arg mode "$3" '
		{metadata:{name:$name,uid:$uid,resourceVersion:"1",
			labels:(if $inst == "" then {} else {"kubeneuron.io/installed-by":"install-sh","kubeneuron.io/installation":$inst} end)},
		spec:{kubeNeuronRef:"kubeneuron"}} | if $mode == "-l" then {items:[.]} else . end' ;;
*" -n kube-neuron get secret "*" -o json "*)
	[[ $# == 7 ]] || unexpected "$@"
	[[ ${OBJECTS:-} != unreadable-secret || $5 != kubeneuron-webhook-token ]] || exit 1
	[[ -n ${OBJECTS:-} && $5 == kubeneuron-operator-api-token ]] || not_found secrets "$5"
	uid=uid-s
	rv=1
	if [[ -e $s/token-read ]]; then
		case $OBJECTS in
		secret-final-unreadable) exit 1 ;;
		secret-final-uid) uid=uid-new ;;
		secret-final-version) rv=2 ;;
		esac
	fi
	: >"$s/token-read"
	printf '{"metadata":{"name":"kubeneuron-operator-api-token","namespace":"kube-neuron","uid":"%s","resourceVersion":"%s","labels":{"kubeneuron.io/installed-by":"install-sh","kubeneuron.io/installation":"kubeneuron"}}}\n' "$uid" "$rv" ;;
*" get nodes -l kubeneuron.io/journal-dir -o json "*)
	[[ -n ${JOURNAL:-} ]] || { echo '{"items":[]}'; exit 0; }
	[[ $JOURNAL != list ]] || touch "$s/joined"
	nodes=gpu-a
	[[ $JOURNAL != second && $JOURNAL != denied-second ]] || nodes="gpu-a gpu-b"
	jq -n --arg nodes "$nodes" '{items:[$nodes | splits(" ") |
		{metadata:{name:.,uid:("uid-" + .),resourceVersion:"31",labels:{"kubeneuron.io/journal-dir":"var"}},spec:{}}]}' ;;
*" get node gpu-"*" -o json "*)
	[[ $3 != gpu-b || $JOURNAL != second ]] || touch "$s/joined"
	[[ $JOURNAL != gone ]] || not_found nodes "$3"
	rv=31
	label=var
	[[ $JOURNAL != unversioned ]] || rv=""
	if [[ -e $s/conflict ]]; then
		rv=32
		[[ $JOURNAL != retry ]] || touch "$s/joined"
		[[ $JOURNAL != late ]] || label=run
		[[ $JOURNAL != cleared ]] || label=""
	fi
	jq -n --arg name "$3" --arg rv "$rv" --arg journal "$label" '
		{metadata:{name:$name,uid:("uid-" + $name),resourceVersion:$rv,
		labels:({other:"keep"} + (if $journal == "" then {} else {"kubeneuron.io/journal-dir":$journal} end))},spec:{}}' ;;
*" patch node gpu-"*" --type=merge -p "*)
	echo "attempt $3" >>"$s/mutations"
	rv=31
	[[ ! -e $s/conflict ]] || rv=32
	jq -e --arg rv "$rv" '. == {metadata:{resourceVersion:$rv,labels:{"kubeneuron.io/journal-dir":null}}}' <<<"$6" >/dev/null ||
		unexpected "$@"
	# A new installation changes the label after the last check. The
	# request above names version 31, but the Node is now at version 32.
	if [[ $JOURNAL == late && $rv == 31 ]]; then
		touch "$s/joined" "$s/conflict"
		exit 1
	fi
	[[ $JOURNAL != denied && ( $JOURNAL != denied-second || $3 != gpu-b ) ]] || exit 1
	if [[ ( $JOURNAL == cleared || $JOURNAL == retry || $JOURNAL == conflict ) && $rv == 31 ]]; then
		touch "$s/conflict"
		exit 1
	fi
	echo "removed $3 $rv" >>"$s/mutations" ;;
*" label nodes --all "*) echo "bulk removal" >>"$s/mutations" ;;
*" get nodes -o json "*)
	[[ -z ${NODES_UNREADABLE:-} ]] || { echo "Error from server (Forbidden): nodes is forbidden" >&2; exit 1; }
	jq -n --arg nodes "${MARKED_NODES:-}" '{items:[$nodes | splits(" ") | select(length > 0) |
		{metadata:{name:.,uid:("uid-" + .),resourceVersion:"1",annotations:{"kubeneuron.io/agent-data-uid-1":"true"}},spec:{}}]}' ;;
*" get validatingadmissionpolicy kubeneuron-operator-grants -o json "*)
	not_found validatingadmissionpolicies.admissionregistration.k8s.io kubeneuron-operator-grants ;;
*" get rolebindings --all-namespaces "*) echo '{"items":[]}' ;;
*" delete --raw "*)
	cat >/dev/null
	if [[ $PVC == raced && $3 == */persistentvolumeclaims/kubeneuron-controller-state ]]; then
		[[ ! -e $s/pvc-raced ]] || unexpected "$@"
		touch "$s/pvc-raced"
		if [[ ${AFTER_RACE:-} == conflict ]]; then
			echo 'Error from server (Conflict): PVC UID changed' >&2
			exit 1
		fi
		not_found persistentvolumeclaims kubeneuron-controller-state
	fi
	if [[ ${METRICS:-} == conflict && $3 == */persistentvolumeclaims/kubeneuron-metrics-store ]]; then
		[[ ! -e $s/metrics-conflict ]] || unexpected "$@"
		touch "$s/metrics-conflict"
		echo 'Error from server (Conflict): PVC resourceVersion changed' >&2
		exit 1
	fi
	if [[ ${METRICS:-} == raced && $3 == */persistentvolumeclaims/kubeneuron-metrics-store ]]; then
		touch "$s/metrics-deleted"
		not_found persistentvolumeclaims kubeneuron-metrics-store
	fi
	if [[ -n ${FAIL_DELETE:-} && $3 == *"$FAIL_DELETE"* ]]; then
		echo "Error from server (Forbidden): the server does not allow this method on the requested resource" >&2
		exit 1
	fi
	echo "delete $3" >>"$s/mutations"
	case $3 in
	*/kubeneurons/*) touch "$s/root-deleted" ;;
	*/kubeneuron-controller-state) touch "$s/pvc-deleted" ;;
	*/kubeneuron-metrics-store) touch "$s/metrics-deleted" ;;
	esac ;;
*) unexpected "$@" ;;
esac
MOCK
chmod +x "$tmp/bin/kubectl"

# The waits count SECONDS; a stubbed sleep moves it on instead of waiting.
sleep() { SECONDS=$((SECONDS + $1)); }
export -f sleep
export STAND_IN="$PWD/hack/install-stand-in.sh"

fail() { echo "uninstall stop lines FAIL: $*" >&2; exit 1; }

# run NAME [install.sh flags]: runs the uninstall in a fresh cluster state;
# its stderr without colours is in $tmp/NAME.err, its status in $status.
run() {
	local name=$1
	shift
	export STATE="$tmp/$name"
	mkdir "$STATE"
	: >"$STATE/mutations"
	status=0
	PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall "$@" >"$tmp/$name.out" 2>"$tmp/$name.raw" || status=$?
	sed $'s/\033\\[[0-9;]*m//g' "$tmp/$name.raw" >"$tmp/$name.err"
	if [[ -s $STATE/unexpected ]]; then cat "$STATE/unexpected" >&2; fail "$name: the stub was asked something it does not know"; fi
	# With no labelled Node and no other installation there is no label message.
	if [[ -z ${JOURNAL:-} && -z ${REMAINING:-} ]] && grep -F 'journal-dir' "$tmp/$name.out" "$tmp/$name.err" >&2; then fail "$name: printed a journal label line"; fi
}

# expect_stop NAME LINE: the run stopped with this ERROR line.
expect_stop() {
	[[ $status == 1 ]] || fail "$1: exit status $status, want 1"
	grep -Fxq "ERROR: $2" "$tmp/$1.err" || { cat "$tmp/$1.err" >&2; fail "$1: missing the line: ERROR: $2"; }
}

# expect_mutations NAME [WRITE...]: the run wrote exactly these, in order.
expect_mutations() {
	local name=$1
	shift
	printf '%s\n' "$@" | sed '/^$/d' | diff -u - "$tmp/$name/mutations" >&2 || fail "$name: unexpected writes"
}

root_deleting="installation kubeneuron is already being deleted, so this run changed nothing and cannot make sure its data is kept. To see its finalizers: kubectl get kubeneuron kubeneuron -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone."
root_deleting_data="installation kubeneuron is already being deleted, so this run changed nothing. To see its finalizers: kubectl get kubeneuron kubeneuron -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone."
pvc_deleting="PVC kube-neuron/kubeneuron-controller-state is already being deleted, so this run changed nothing and cannot keep its data. The PVC stays while a Pod uses it, and a run that keeps the data stops here every time while the PVC is there. Once the PVC is gone, a new run goes on with nothing to retain."
pvc_deleting_no_root="PVC kube-neuron/kubeneuron-controller-state is already being deleted and there is no installation kubeneuron, so this run changed nothing. The PVC stays while a Pod uses it, and while it is there with no installation, every run stops here. Once the PVC is gone, run the uninstall again."
pvc_not_ours="PVC kube-neuron/kubeneuron-controller-state is not owned by or retained for installation kubeneuron; this run changed nothing. To see its owners and annotations: kubectl -n kube-neuron get pvc kubeneuron-controller-state -o jsonpath='{.metadata.ownerReferences}{\"\\n\"}{.metadata.annotations}'"
root_stays="Installation kubeneuron is still there 120 seconds after it was deleted. To see its finalizers: kubectl get kubeneuron kubeneuron -o jsonpath='{.metadata.finalizers}'. Run the uninstall again once it is gone; until then a new run stops and changes nothing."
controller_stays="installation kubeneuron is removed, but its controller is still present in namespace kube-neuron after 120 seconds, so the uninstall stopped before its remaining steps: the checkpoint requests and notices on Pods; on the nodes, the journal directory label, the NVIDIA GPU Operator components, the Karpenter do-not-disrupt annotation and the list of uncordon and taint commands; then the installation's playbooks, policies and Secrets. Check: kubectl -n kube-neuron get deployment kubeneuron-controller and kubectl -n kube-neuron get pods -l app.kubernetes.io/instance=kubeneuron,app.kubernetes.io/component=controller,app.kubernetes.io/managed-by=kubeneuron-operator. Run the uninstall again once they are gone."
controller_stays_data="installation kubeneuron is removed, but its controller is still present in namespace kube-neuron after 120 seconds, so the uninstall stopped before its remaining steps: the checkpoint requests and notices on Pods; on the nodes, the journal directory label, the agent data, the NVIDIA GPU Operator components, the Karpenter do-not-disrupt annotation and the list of uncordon and taint commands; then the installation's playbooks, policies and Secrets, and the PVCs. Check: kubectl -n kube-neuron get deployment kubeneuron-controller and kubectl -n kube-neuron get pods -l app.kubernetes.io/instance=kubeneuron,app.kubernetes.io/component=controller,app.kubernetes.io/managed-by=kubeneuron-operator. Run the uninstall again once they are gone."
# not_released OPERATOR_NAMESPACES
not_released() {
	echo "the operator did not release PVC kube-neuron/kubeneuron-controller-state for retention within 120 seconds; installation kubeneuron was NOT removed and nothing was deleted. Check the installation's conditions: kubectl get kubeneuron kubeneuron -o jsonpath='{.status.conditions}', and the operator log: kubectl -n <namespace> logs deploy/kubeneuron-operator (operator namespace: $1). Then run the uninstall again."
}
# delete_failed KIND/OBJECT
delete_failed() {
	echo "the uninstall stopped while deleting $1. Fix what kubectl reported above, then run the same uninstall again: it skips what is already deleted."
}
# interrupted STEP NODES
interrupted() {
	echo "Uninstall stopped while $1. Cleanup of /var/lib/kube-neuron was not confirmed on: $2. Keep this list. A new run of the uninstall empties these nodes only while the installation still exists and is not being deleted. Once the installation is gone, no run empties them: after verifying no installation uses the directory, run on each of these nodes: sudo rm -rf -- /var/lib/kube-neuron"
}
export ROOT PVC

plain_out() { sed $'s/\033\\[[0-9;]*m//g' "$tmp/$1.out"; } # NAME: the run's stdout without colours

# Compare every journal label line on both streams, including the count.
expect_journal_stop() {
	local name=$1 node=$2 prior="" out="" err=""
	if grep -q '^removed ' "$STATE/mutations"; then
		prior=" This run already removed the label from one or more nodes."
	fi
	if [[ -n $node ]]; then
		[[ $status == 1 ]] || fail "$name: exit status $status, want 1"
		err="ERROR: Could not confirm removal of the kubeneuron.io/journal-dir node label from node $node after two attempts.$prior The uninstall stopped at this step and did not run the steps after it. Run the uninstall again: if its earlier steps succeed and no other installation remains, the new run tries this step again."
	elif [[ -n ${JOINS_UNREAD:-} ]]; then
		err="WARNING: Stopped removing the kubeneuron.io/journal-dir node label: could not read the KubeNeuron installations in the cluster.$prior Check with: kubectl get kubeneuron. Only if that command succeeds and lists no installation, and none is being installed, remove the label yourself: kubectl label nodes --all kubeneuron.io/journal-dir-"
	else
		out="==> Stopped removing the kubeneuron.io/journal-dir node label: another KubeNeuron installation was found.$prior"
	fi
	diff -u <(echo "$out" | sed '/^$/d') <(plain_out "$name" | grep -F 'kubeneuron.io/journal-dir') >&2 || fail "$name: label stdout"
	diff -u <(echo "$err" | sed '/^$/d') <(grep -F 'kubeneuron.io/journal-dir' "$tmp/$name.err") >&2 || fail "$name: label stderr"
}

# A new installation may start during the list, between Nodes or on retry.
# Its label stays, including when the repeat installation read fails.
journal() {
	local scenario=$1 name="journal-$1${JOINS_UNREAD:-}"
	shift
	ROOT=live PVC='' JOURNAL=$scenario run "$name" --skip-open-incident-check
	[[ $status == 0 ]] || { cat "$tmp/$name.err" >&2; fail "$name: exit $status"; }
	expect_mutations "$name" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" "$@"
	case "$scenario" in
	list | second | retry | late) expect_journal_stop "$name" "" ;;
	esac
	if ! grep -q '^removed ' "$STATE/mutations" && grep -Fq 'removed the kubeneuron.io/journal-dir' "$tmp/$name.out"; then
		fail "$name: reported removal without a successful write"
	fi
}
for unread in "" 1; do
	JOINS_UNREAD=$unread journal list
	JOINS_UNREAD=$unread journal second "attempt gpu-a" "removed gpu-a 31"
	JOINS_UNREAD=$unread journal retry "attempt gpu-a"
	JOINS_UNREAD=$unread journal late "attempt gpu-a"
done
journal single "attempt gpu-a" "removed gpu-a 31"
journal conflict "attempt gpu-a" "attempt gpu-a" "removed gpu-a 32"
journal gone
journal cleared "attempt gpu-a"
ROOT='' PVC='' JOURNAL=unversioned run journal-unversioned
[[ $status != 0 ]] || fail "uninstall accepted an empty Node version"
expect_mutations journal-unversioned
ROOT='' PVC='' JOURNAL=denied run journal-denied
expect_journal_stop journal-denied gpu-a
expect_mutations journal-denied "attempt gpu-a" "attempt gpu-a"
ROOT='' PVC='' JOURNAL=denied-second run journal-denied-second
expect_journal_stop journal-denied-second gpu-b
expect_mutations journal-denied-second "attempt gpu-a" "removed gpu-a 31" "attempt gpu-b" "attempt gpu-b"

# An installation already being deleted: nothing is written, in either mode.
ROOT=deleting PVC=owned run root-deleting
expect_stop root-deleting "$root_deleting"
expect_mutations root-deleting
ROOT=deleting PVC=owned run root-deleting-data --delete-data --yes
expect_stop root-deleting-data "$root_deleting_data"
expect_mutations root-deleting-data

# kubectl answers a read by name in a namespace that is gone with the NotFound
# of the namespace. The uninstall then removes what is left outside it. The
# NotFound of another namespace, or of any namespace for the installation,
# which has none, is no answer to the read.
unread_root="Uninstall stopped: could not read kubeneuron/kubeneuron. This run changed nothing. Check with: kubectl get kubeneuron kubeneuron and kubectl get crd kubeneurons.kubeneuron.io. If the CRD is being deleted, wait until it is gone. Then run the same uninstall again."
no_crd="==> The CRD kubeneurons.kubeneuron.io is not in this cluster, so there is no KubeNeuron installation object to remove. This run goes on with what is left of installation kubeneuron."
unread_installations="Uninstall stopped: could not read the KubeNeuron installations. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
token="delete /api/v1/namespaces/kube-neuron/secrets/kubeneuron-operator-api-token"
# no_kubectl_text NAME: what kubectl said about the missing kind is not printed.
no_kubectl_text() {
	if grep -E "have a resource type|could not find the requested|is forbidden" "$tmp/$1.err" "$tmp/$1.out" >&2; then fail "$1: kubectl's answer is printed"; fi
}
for data in "" -data; do
	args=(--skip-open-incident-check)
	[[ -z $data ]] || args+=(--delete-data --yes)
	scenario=namespace-gone$data
	ROOT=live PVC='' NAMESPACE_GONE=kube-neuron OBJECTS=1 OPERATOR_NS=ops run "$scenario" "${args[@]}"
	[[ $status == 0 ]] || { cat "$tmp/$scenario.err" >&2; fail "$scenario: exit status $status, want 0"; }
	expect_mutations "$scenario" \
		"delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" \
		"delete /apis/kubeneuron.io/v1alpha1/gpuplaybooks/kubeneuron-observe" \
		"delete /apis/kubeneuron.io/v1alpha1/gpuremediationpolicies/kubeneuron-xid"
	scenario=namespace-and-root-gone$data
	ROOT='' PVC='' NAMESPACE_GONE=kube-neuron OBJECTS=1 OPERATOR_NS='' run "$scenario" "${args[@]}"
	[[ $status == 0 ]] || { cat "$tmp/$scenario.err" >&2; fail "$scenario: exit status $status, want 0"; }
	expect_mutations "$scenario" \
		"delete /apis/kubeneuron.io/v1alpha1/gpuplaybooks/kubeneuron-observe" \
		"delete /apis/kubeneuron.io/v1alpha1/gpuremediationpolicies/kubeneuron-xid"
	scenario=other-namespace-gone$data
	ROOT=live PVC='' NAMESPACE_GONE=other run "$scenario" "${args[@]}"
	expect_stop "$scenario" "Uninstall stopped: could not read pvc/kube-neuron/kubeneuron-metrics-store. This run changed nothing. Check that kubectl can read it, then run the same uninstall again."
	expect_mutations "$scenario"
	scenario=namespace-for-root$data
	ROOT=live PVC='' NAMESPACE_GONE=kube-neuron NAMESPACE_GONE_AT=root CRD=present run "$scenario" "${args[@]}"
	expect_stop "$scenario" "$unread_root"
	expect_mutations "$scenario"
	# A read that fails because the cluster does not serve the kind looks at
	# the CRD: only without it the run goes on, as for an installation that is
	# gone, and what it lists later without its CRD is empty.
	claim=""
	[[ -z $data ]] || claim="delete /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-controller-state"
	for answer in never-served no-longer-served; do
		scenario=$answer$data
		ROOT=$answer PVC=retained OBJECTS=1 OWN=1 JOURNAL=single run "$scenario" "${args[@]}"
		[[ $status == 0 ]] || { cat "$tmp/$scenario.err" >&2; fail "$scenario: exit status $status, want 0"; }
		plain_out "$scenario" | grep -Fxq "$no_crd" || fail "$scenario: missing the line: $no_crd"
		if grep -F 'could not check' "$tmp/$scenario.out" "$tmp/$scenario.err" >&2; then fail "$scenario: a list without its CRD is not empty"; fi
		no_kubectl_text "$scenario"
		expect_mutations "$scenario" "attempt gpu-a" "removed gpu-a 31" "$token" "$claim"
		scenario=$answer-pack$data
		ROOT=$answer PVC='' OBJECTS=1 PACK_CRDS=1 run "$scenario" "${args[@]}"
		[[ $status == 0 ]] || { cat "$tmp/$scenario.err" >&2; fail "$scenario: exit status $status, want 0"; }
		expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/gpuplaybooks/kubeneuron-observe" \
			"delete /apis/kubeneuron.io/v1alpha1/gpuremediationpolicies/kubeneuron-xid" "$token"
		for crd in present deleting unreadable; do
			scenario=$answer-crd-$crd$data
			ROOT=$answer PVC=retained OBJECTS=1 JOURNAL=single CRD=$crd run "$scenario" "${args[@]}"
			expect_stop "$scenario" "$unread_root"
			no_kubectl_text "$scenario"
			expect_mutations "$scenario"
		done
		# After the first read somebody creates the CRD again, or it can no
		# longer be read.
		for crd in back lost; do
			scenario=$answer-crd-$crd$data
			ROOT=$answer PVC=retained OBJECTS=1 JOURNAL=single CRD=$crd run "$scenario" "${args[@]}"
			expect_stop "$scenario" "${unread_installations/This run does not undo*after it./This run changed nothing.}"
			no_kubectl_text "$scenario"
			expect_mutations "$scenario"
		done
		# Each list looks at the CRD of its own kind.
		scenario=$answer-crd-pack$data
		ROOT=$answer PVC='' OBJECTS=1 JOURNAL=single CRD=pack run "$scenario" "${args[@]}"
		expect_stop "$scenario" "${unread_installations/the KubeNeuron installations/the gpuplaybooks for installation kubeneuron}"
		no_kubectl_text "$scenario"
		expect_mutations "$scenario" "attempt gpu-a" "removed gpu-a 31"
	done
	# A run that read the installation does not take a later failed list for
	# an empty one, also without the CRD.
	scenario=kind-gone-later$data
	ROOT=live PVC='' OBJECTS=1 JOURNAL=single KIND_GONE=1 CRD=absent run "$scenario" "${args[@]}"
	expect_stop "$scenario" "$unread_installations"
	no_kubectl_text "$scenario"
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	# The playbooks and the policies are read after the installation is deleted.
	# Without their CRDs there are none, in every run: a stop would come back
	# in each new run. A CRD that is there or cannot be read stops the run.
	scenario=pack-kinds-gone$data
	ROOT=live PVC='' OBJECTS=1 JOURNAL=single PACK_GONE=1 CRD=absent run "$scenario" "${args[@]}"
	[[ $status == 0 ]] || { cat "$tmp/$scenario.err" >&2; fail "$scenario: exit status $status, want 0"; }
	no_kubectl_text "$scenario"
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" "attempt gpu-a" "removed gpu-a 31" "$token"
	for crd in present deleting unreadable policies; do
		scenario=pack-kinds-gone-$crd$data
		unread=gpuplaybooks
		[[ $crd != policies ]] || unread=gpuremediationpolicies
		ROOT=live PVC='' OBJECTS=1 JOURNAL=single PACK_GONE=1 CRD=$crd run "$scenario" "${args[@]}"
		expect_stop "$scenario" "${unread_installations/the KubeNeuron installations/the $unread for installation kubeneuron}"
		no_kubectl_text "$scenario"
		expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" "attempt gpu-a" "removed gpu-a 31"
	done
done
# Claims that go with their namespace during the run are reported as gone and
# not deleted.
ROOT=live PVC=owned METRICS=1 NAMESPACE_GONE=kube-neuron NAMESPACE_GONE_AT=root-deleted run namespace-gone-later --delete-data --yes --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/namespace-gone-later.err" >&2; fail "namespace-gone-later: exit status $status, want 0"; }
expect_mutations namespace-gone-later "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
for line in 'SQLite PVC kube-neuron/kubeneuron-controller-state is gone' 'metrics store PVC kube-neuron/kubeneuron-metrics-store is gone'; do
	grep -Fq "$line" "$tmp/namespace-gone-later.out" || fail "namespace-gone-later: missing: $line"
done

# A matching NotFound with output, a missing version or a different object
# cannot establish the identity or absence of the state claim.
for reply in not-found-output unversioned other-name other-namespace; do
	scenario=pvc-$reply
	ROOT=live PVC=$reply run "$scenario" --delete-data --yes --skip-open-incident-check
	expect_stop "$scenario" "Uninstall stopped: could not read pvc/kube-neuron/kubeneuron-controller-state. This run changed nothing. Check that kubectl can read it, then run the same uninstall again."
	expect_mutations "$scenario"
done

# A state PVC already being deleted stops every run that keeps data while it
# is there, whether the installation still exists or not; once it is gone, a
# run goes on.
ROOT=live PVC=deleting run pvc-deleting --skip-open-incident-check
expect_stop pvc-deleting "$pvc_deleting"
expect_mutations pvc-deleting
ROOT='' PVC=deleting run pvc-deleting-root-gone
expect_stop pvc-deleting-root-gone "$pvc_deleting"
expect_mutations pvc-deleting-root-gone
ROOT=live PVC='' run pvc-gone --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/pvc-gone.err" >&2; fail "pvc-gone: exit status $status, want 0"; }
if grep -Fq 'already being deleted' "$tmp/pvc-gone.err"; then fail "pvc-gone: printed the line of a PVC being deleted"; fi
expect_mutations pvc-gone "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
# A run that deletes the data does not stop for it: it deletes the claim
# last, after the controller is gone.
ROOT=live PVC=deleting run pvc-deleting-data --delete-data --yes --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/pvc-deleting-data.err" >&2; fail "pvc-deleting-data: exit status $status, want 0"; }
if grep -Fq 'already being deleted' "$tmp/pvc-deleting-data.err"; then fail "pvc-deleting-data: printed the line of a PVC being deleted"; fi
grep -Fq 'deleted SQLite PVC kube-neuron/kubeneuron-controller-state; physical volume disposal follows its reclaim policy' "$tmp/pvc-deleting-data.out" ||
	{ cat "$tmp/pvc-deleting-data.out" >&2; fail "pvc-deleting-data: missing the line of the deleted PVC"; }
expect_mutations pvc-deleting-data "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" \
	"delete /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-controller-state"
# No deletion report for a claim absent from the start, collected with
# the installation, or already gone when the guarded delete reached it.
for claim in '' collected raced; do
	scenario=pvc-${claim:-absent}-data
	ROOT=live PVC=$claim run "$scenario" --delete-data --yes --skip-open-incident-check
	[[ $status == 0 ]] || fail "$scenario: exit status $status, want 0"
	if grep -Fq 'deleted SQLite PVC' "$tmp/$scenario.out"; then fail "$scenario: reported a deletion"; fi
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	if [[ -n $claim ]]; then
		grep -Fq 'SQLite PVC kube-neuron/kubeneuron-controller-state is gone; physical volume disposal follows its reclaim policy' "$tmp/$scenario.out" ||
			fail "$scenario: missing the line for a vanished claim"
	elif grep -Fq 'SQLite PVC kube-neuron/kubeneuron-controller-state is gone' "$tmp/$scenario.out"; then
		fail "$scenario: unexpected vanished claim"
	fi
	if [[ $claim == raced && ! -e $STATE/pvc-raced ]]; then fail "missing raced delete"; fi
done
# A failed read just before a claim's DELETE does not show that it is gone.
for claim in kubeneuron-controller-state kubeneuron-metrics-store; do
	scenario=unreadable-$claim
	if [[ $claim == kubeneuron-controller-state ]]; then
		ROOT=live PVC=unreadable METRICS='' run "$scenario" --delete-data --yes --skip-open-incident-check
	else
		ROOT=live PVC='' METRICS=unreadable run "$scenario" --delete-data --yes --skip-open-incident-check
	fi
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	if grep -Fq -e "PVC kube-neuron/$claim is gone" -e 'deleted SQLite PVC' -e 'deleted metrics store PVC' "$tmp/$scenario.out"; then
		fail "$scenario: reported a deletion or absence"
	fi
	expect_stop "$scenario" "Uninstall stopped: could not read pvc/kube-neuron/$claim. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
done
# A changed UID before DELETE or after NotFound, or a Conflict, keeps the PVC.
# Do not report a deletion if the confirming GET fails or contradicts NotFound.
for after in before-delete present replaced conflict unreadable; do
	scenario=pvc-raced-$after
	ROOT=live PVC=raced AFTER_RACE=$after run "$scenario" --delete-data --yes --skip-open-incident-check
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	if [[ $after == before-delete ]]; then
		[[ ! -e $STATE/pvc-raced ]] || fail "$scenario: attempted to delete the replacement"
	else
		[[ -e $STATE/pvc-raced ]] || fail "$scenario: missing raced delete"
	fi
	if grep -Fq 'deleted SQLite PVC' "$tmp/$scenario.out"; then fail "$scenario: reported a deletion"; fi
	if grep -Fq 'SQLite PVC kube-neuron/kubeneuron-controller-state is gone' "$tmp/$scenario.out"; then fail "$scenario: false absence"; fi
	case $after in
	present)
		expect_stop "$scenario" "Uninstall stopped: could not confirm that PVC kube-neuron/kubeneuron-controller-state is gone: kubectl's answer to the delete had a NotFound error, but a read after it still shows this PVC. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl -n kube-neuron get pvc kubeneuron-controller-state. If the PVC is being deleted, wait until it is gone. Otherwise check its owners and the Pods that use it before you run the same uninstall again." ;;
	before-delete | replaced | conflict)
		[[ $status == 0 ]] || fail "$scenario: exit status $status, want 0"
		grep -Fq 'kept pvc/kubeneuron-controller-state: changed since it was read' "$tmp/$scenario.out" ||
			fail "$scenario: did not report the replacement"
		grep -Fq 'An object that changed after the uninstall read it was kept. Run the uninstall again; it checks the object once more.' "$tmp/$scenario.out" ||
			fail "$scenario: missing the summary for a changed object" ;;
	unreadable)
		[[ $status == 1 ]] || fail "$scenario: exit status $status, want 1"
		grep -Fq 'could not read pvc/kube-neuron/kubeneuron-controller-state' "$tmp/$scenario.err" ||
			fail "$scenario: did not stop on a failed confirmation" ;;
	esac
done
for metrics in '' collected raced conflict; do
	scenario=metrics-${metrics:-absent}-data
	ROOT=live PVC='' METRICS=$metrics run "$scenario" --delete-data --yes --skip-open-incident-check
	[[ $status == 0 ]] || fail "$scenario: exit status $status, want 0"
	expect_mutations "$scenario" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	if grep -Fq 'deleted metrics store PVC' "$tmp/$scenario.out"; then fail "$scenario: reported a deletion"; fi
	if [[ $metrics == collected || $metrics == raced ]]; then
		grep -Fq 'metrics store PVC kube-neuron/kubeneuron-metrics-store is gone' "$tmp/$scenario.out" ||
			fail "$scenario: missing the line for a vanished metrics claim"
	elif grep -Fq 'metrics store PVC kube-neuron/kubeneuron-metrics-store is gone' "$tmp/$scenario.out"; then
		fail "$scenario: unexpected vanished metrics claim"
	fi
	if [[ $metrics == raced && ! -e $STATE/metrics-deleted ]]; then fail "missing raced metrics delete"; fi
	if [[ $metrics == conflict ]]; then
		[[ -e $STATE/metrics-conflict ]] || fail "$scenario: missing metrics delete attempt"
		grep -Fq 'kept pvc/kubeneuron-metrics-store: changed since it was read' "$tmp/$scenario.out" ||
			fail "$scenario: did not report the changed metrics claim"
		grep -Fq 'An object that changed after the uninstall read it was kept. Run the uninstall again; it checks the object once more.' "$tmp/$scenario.out" ||
			fail "$scenario: missing the summary for a changed object"
	fi
done
# Once the installation is gone, a run that deletes the data stops as a
# run that keeps it does and changes nothing, whether the claim still names
# the installation as owner or an earlier uninstall retained it.
ROOT='' PVC=deleting run pvc-deleting-root-gone-data --delete-data --yes
expect_stop pvc-deleting-root-gone-data "$pvc_deleting_no_root"
expect_mutations pvc-deleting-root-gone-data
ROOT='' PVC=retained-deleting run retained-deleting-root-gone-data --delete-data --yes
expect_stop retained-deleting-root-gone-data "$pvc_deleting_no_root"
expect_mutations retained-deleting-root-gone-data

# A Pod that mounts a PVC a run that deletes the data deletes, such as the
# restore helper, stops it before the confirmation, with the installation or
# without it, and nothing is written, also when the Pod has finished. The
# installation's own Pods do not; a run that keeps the data is not stopped.
pods_use() {
	echo "Uninstall stopped: $1. This run changed nothing. Kubernetes can keep a PVC while a Pod that mounts it exists, also after the Pod has finished. Delete each of these Pods, for example the restore helper, or wait for one that is already being deleted to go, then run the uninstall again."
}
helper="Pod kube-neuron/kubeneuron-restore-helper uses PVC kube-neuron/kubeneuron-controller-state"
data=(--delete-data --yes --skip-open-incident-check)
ROOT=live PVC=owned METRICS=1 POD_USERS=kubeneuron-restore-helper:kubeneuron-controller-state run helper-data "${data[@]}"
expect_stop helper-data "$(pods_use "$helper")"
expect_mutations helper-data
if grep -F 'PERMANENT DATA REMOVAL' "$tmp/helper-data.out" >&2; then fail "helper-data: stopped after the confirmation"; fi
ROOT=live PVC=owned METRICS=1 POD_USERS='kubeneuron-restore-helper:kubeneuron-controller-state sqlite:kubeneuron-metrics-store' run helper-both "${data[@]}"
expect_stop helper-both "$(pods_use "$helper; Pod kube-neuron/sqlite uses PVC kube-neuron/kubeneuron-metrics-store")"
expect_mutations helper-both
ROOT='' PVC=retained METRICS=1 POD_USERS=kubeneuron-restore-helper:kubeneuron-controller-state run helper-root-gone-data --delete-data --yes
expect_stop helper-root-gone-data "$(pods_use "$helper")"
expect_mutations helper-root-gone-data
# With the installation gone, a Pod with its labels is not one it removes.
ROOT='' PVC=retained POD_USERS=kubeneuron-controller-1:kubeneuron-controller-state:controller run own-pod-root-gone-data --delete-data --yes
expect_stop own-pod-root-gone-data "$(pods_use "Pod kube-neuron/kubeneuron-controller-1 uses PVC kube-neuron/kubeneuron-controller-state")"
expect_mutations own-pod-root-gone-data
ROOT=live PVC=owned POD_USERS=fail run pods-unlisted "${data[@]}"
expect_stop pods-unlisted "Uninstall stopped: could not list the Pods in namespace kube-neuron to check which of them use the PVCs this run deletes. This run changed nothing. Check that your kubectl account can list Pods in kube-neuron, then run the uninstall again."
expect_mutations pods-unlisted
for phase in Succeeded Failed; do
	ROOT=live PVC=owned POD_USERS="kubeneuron-restore-helper:kubeneuron-controller-state::$phase" run "helper-$phase-data" "${data[@]}"
	expect_stop "helper-$phase-data" "$(pods_use "$helper")"
	expect_mutations "helper-$phase-data"
done
ROOT=live PVC=owned METRICS=1 POD_USERS='kubeneuron-controller-1:kubeneuron-controller-state:controller kubeneuron-metrics-store-1:kubeneuron-metrics-store:metrics-store' \
	run own-pods-data "${data[@]}"
[[ $status == 0 ]] || { cat "$tmp/own-pods-data.err" >&2; fail "own-pods-data: exit status $status, want 0"; }
expect_mutations own-pods-data "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" \
	"delete /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-controller-state" \
	"delete /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-metrics-store"
# A controller Pod of another instance, or one no operator manages, is not the
# installation's own; a Pod that mounts the claim twice is named once.
ROOT=live PVC=owned POD_USERS=other-controller-1:kubeneuron-controller-state:controller::other run other-instance-data "${data[@]}"
expect_stop other-instance-data "$(pods_use "Pod kube-neuron/other-controller-1 uses PVC kube-neuron/kubeneuron-controller-state")"
expect_mutations other-instance-data
ROOT=live PVC=owned POD_USERS=kubeneuron-controller-1:kubeneuron-controller-state:controller:::- run unmanaged-data "${data[@]}"
expect_stop unmanaged-data "$(pods_use "Pod kube-neuron/kubeneuron-controller-1 uses PVC kube-neuron/kubeneuron-controller-state")"
expect_mutations unmanaged-data
ROOT=live PVC=owned POD_USERS=kubeneuron-restore-helper:kubeneuron-controller-state+kubeneuron-controller-state run helper-twice-data "${data[@]}"
expect_stop helper-twice-data "$(pods_use "$helper")"
expect_mutations helper-twice-data
ROOT=live PVC=owned METRICS=1 POD_USERS=kubeneuron-restore-helper:kubeneuron-controller-state run helper-keep --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/helper-keep.err" >&2; fail "helper-keep: exit status $status, want 0"; }
expect_mutations helper-keep "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"

# A PVC owned by another object, or still by an installation that is gone.
ROOT=live PVC=foreign run pvc-foreign --skip-open-incident-check
expect_stop pvc-foreign "$pvc_not_ours"
expect_mutations pvc-foreign
ROOT='' PVC=owned run pvc-owner-gone
expect_stop pvc-owner-gone "$pvc_not_ours"
expect_mutations pvc-owner-gone

# The operator does not release the PVC: only the retention annotations were
# written. The operator namespaces are listed as the script found them.
ROOT=live PVC=owned OWNERS_STAY=1 run not-released --skip-open-incident-check
expect_stop not-released "$(not_released kube-neuron)"
expect_mutations not-released "annotate pvc"
ROOT=live PVC=owned OWNERS_STAY=1 OPERATOR_NS='kube-neuron ops' run not-released-two --skip-open-incident-check
expect_stop not-released-two "$(not_released 'kube-neuron, ops')"
expect_mutations not-released-two "annotate pvc"

# Losing read access after the mark does not prove that the operator
# failed to release the claim. The wait must retry and report the read.
ROOT=live PVC=owned PVC_AFTER_MARK=unreadable run release-unreadable --skip-open-incident-check
expect_stop release-unreadable "Uninstall stopped: could not read pvc/kube-neuron/kubeneuron-controller-state. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it, then run the same uninstall again."
expect_mutations release-unreadable "annotate pvc"
[[ $(wc -l <"$STATE/marked-reads") -gt 1 ]] || fail "release-unreadable: did not retry the marked claim"

# The list succeeded but the read just before the playbook DELETE failed.
ROOT=live PVC='' OBJECTS=unreadable-playbook run playbook-unreadable --skip-open-incident-check
expect_stop playbook-unreadable "Uninstall stopped: could not read gpuplaybook/kubeneuron-observe. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
expect_mutations playbook-unreadable "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"

# The operator token was eligible for deletion before the webhook token
# read failed. No Secret may be deleted on an incomplete first scan.
before_secret=("delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
	"delete /apis/kubeneuron.io/v1alpha1/gpuplaybooks/kubeneuron-observe"
	"delete /apis/kubeneuron.io/v1alpha1/gpuremediationpolicies/kubeneuron-xid")
ROOT=live PVC='' OBJECTS=unreadable-secret run secret-scan-unreadable --skip-open-incident-check
expect_stop secret-scan-unreadable "Uninstall stopped: could not read the Secrets of installation 'kubeneuron' in kube-neuron, so none of them was deleted. Check that your kubectl account can read Secrets in kube-neuron and run the uninstall again."
expect_mutations secret-scan-unreadable "${before_secret[@]}"

# The scan succeeded. Only the last read of the operator token fails or
# changes one field. A changed Secret is kept before any DELETE is sent.
for change in unreadable uid version; do
	scenario=secret-final-$change
	ROOT=live PVC='' OBJECTS=$scenario run "$scenario" --skip-open-incident-check
	expect_mutations "$scenario" "${before_secret[@]}"
	if [[ $change == unreadable ]]; then
		expect_stop "$scenario" "Uninstall stopped: could not read secret/kube-neuron/kubeneuron-operator-api-token. This run does not undo the steps it had already done, and it did not run this step or the steps after it. Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
	else
		[[ $status == 0 ]] || fail "$scenario: exit status $status, want 0"
		grep -Fq 'kept secret/kubeneuron-operator-api-token: changed since it was read' "$tmp/$scenario.out" ||
			fail "$scenario: missing the line for a changed Secret"
		grep -Fq 'An object that changed after the uninstall read it was kept. Run the uninstall again; it checks the object once more.' "$tmp/$scenario.out" ||
			fail "$scenario: missing the summary for a changed object"
	fi
	if grep -Fq 'deleted secret/kubeneuron-operator-api-token' "$tmp/$scenario.out"; then fail "$scenario: reported a deletion"; fi
done

# Even with the right mark and no owner, a PVC being deleted cannot be kept.
ROOT=live PVC=owned PVC_AFTER_MARK=deleting run release-deleting --skip-open-incident-check
expect_stop release-deleting "$(not_released kube-neuron)"
expect_mutations release-deleting "annotate pvc"

# The installation still has its original UID, but it changed while the PVC
# was being released. Neither the installation nor the PVC may be deleted.
for change in moved deleting; do
	scenario="root-$change-after-mark"
	ROOT=live PVC=owned ROOT_AFTER_MARK=$change run "$scenario" --skip-open-incident-check
	expect_stop "$scenario" "Installation kubeneuron changed since this uninstall read it. Nothing was deleted. Check that it is the installation you mean, then run the uninstall again."
	expect_mutations "$scenario" "annotate pvc"
done

# A DELETE that fails for another reason than Conflict or NotFound, at each
# place the uninstall deletes: kubectl's text, then the object.
for case in \
	"root|/kubeneurons/kubeneuron|kubeneuron/kubeneuron|" \
	"playbook|/gpuplaybooks/|gpuplaybook/kubeneuron-observe|" \
	"policy|/gpuremediationpolicies/|gpuremediationpolicy/kubeneuron-xid|" \
	"secret|/secrets/|secret/kubeneuron-operator-api-token|" \
	"state-pvc|/kubeneuron-controller-state|pvc/kubeneuron-controller-state|data" \
	"metrics-pvc|/kubeneuron-metrics-store|pvc/kubeneuron-metrics-store|data"; do
	IFS='|' read -r name path object data <<<"$case"
	flags=(--skip-open-incident-check)
	[[ -z $data ]] || flags+=(--delete-data --yes)
	ROOT=live PVC=owned OBJECTS=1 METRICS=1 FAIL_DELETE=$path run "delete-$name" "${flags[@]}"
	expect_stop "delete-$name" "$(delete_failed "$object")"
	[[ $(grep -B1 -Fx "ERROR: $(delete_failed "$object")" "$tmp/delete-$name.err" | head -1) == "Error from server (Forbidden): "* ]] ||
		fail "delete-$name: kubectl's text is not the line before"
	if grep -F "$path" "$tmp/delete-$name/mutations" >&2; then fail "delete-$name: the failed DELETE was counted"; fi
done

# The installation is still there after its DELETE: the run stops with the
# line that says a new run stops and changes nothing until it is gone.
ROOT=live PVC=owned ROOT_STAYS=1 run root-stays --skip-open-incident-check
expect_stop root-stays "$root_stays"
expect_mutations root-stays "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"

# The controller is still there, after this run deleted the installation or
# after an earlier one did.
ROOT=live PVC=owned CONTROLLER_STAYS=1 run controller-stays --skip-open-incident-check
expect_stop controller-stays "$controller_stays"
expect_mutations controller-stays "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
ROOT='' PVC='' CONTROLLER_STAYS=1 run controller-stays-root-gone
expect_stop controller-stays-root-gone "$controller_stays"
expect_mutations controller-stays-root-gone

# The reads of a wait have a limit of 5 seconds, the others one of 30 seconds:
# kubectl waits without end for a server that does not answer.
limited() { # $1 = run, $2 = limit, $3 = arguments of the read
	grep -Fxq -- "$2 $3 -o json" "$tmp/$1/limits" || { cat "$tmp/$1/limits" >&2; fail "$1: no read with the limit $2: $3"; }
}
for read in "get kubeneuron kubeneuron" "-n kube-neuron get deployment kubeneuron-controller" \
	"-n kube-neuron get pvc kubeneuron-controller-state"; do limited controller-stays 5s "$read"; done
limited root-stays 5s "get kubeneuron kubeneuron"
limited root-stays 30s "get kubeneuron kubeneuron"

# A missing Deployment does not prove its Pods have stopped. Even a
# complete empty list is inconclusive when kubectl failed.
for reply in fail fail-after-list; do
	scenario=controller-pods-$reply
	ROOT='' PVC='' JOURNAL=single CONTROLLER_PODS=$reply run "$scenario"
	expect_stop "$scenario" "Uninstall stopped: could not read the controller Deployment and Pods in namespace kube-neuron. This run changed nothing. Check that kubectl can read it. Once the installation and any PVC that is being deleted are gone, run the same uninstall again."
	expect_mutations "$scenario"
	[[ $(wc -l <"$STATE/controller-pod-reads") -gt 1 ]] || fail "$scenario: did not retry the controller Pod list"
done

# With --delete-data and nodes to empty, the interrupted node cleanup is
# reported next to the stop: before the installation is deleted, after it,
# and when it is still there after its DELETE.
nodes=(--delete-data --yes --skip-open-incident-check)
ROOT=live PVC=owned AGENT_NODES='gpu-a gpu-b' FAIL_DELETE=/kubeneurons/ run cleanup-before-root "${nodes[@]}"
expect_stop cleanup-before-root "$(delete_failed kubeneuron/kubeneuron)"
grep -Fxq "$(interrupted 'removing the installation' 'gpu-a, gpu-b')" "$tmp/cleanup-before-root.err" || fail "cleanup-before-root: no node list"
ROOT=live PVC=owned AGENT_NODES='gpu-a gpu-b' CONTROLLER_STAYS=1 run cleanup-after-root "${nodes[@]}"
expect_stop cleanup-after-root "$controller_stays_data"
grep -Fxq "$(interrupted 'waiting for the controller to stop' 'gpu-a, gpu-b')" "$tmp/cleanup-after-root.err" || fail "cleanup-after-root: no node list"
ROOT=live PVC=owned AGENT_NODES=gpu-a ROOT_STAYS=1 run cleanup-root-stays "${nodes[@]}"
expect_stop cleanup-root-stays "$root_stays"
grep -Fxq "$(interrupted 'removing the installation' gpu-a)" "$tmp/cleanup-root-stays.err" || fail "cleanup-root-stays: no node list"

# A node with the agent data mark is one to empty too, its agent Pod gone or
# not; a node list that cannot be read stops the run before it changes anything.
ROOT=live PVC=owned AGENT_NODES='gpu-a gpu-b' MARKED_NODES='gpu-b gpu-c' FAIL_DELETE=/kubeneurons/ run cleanup-marked "${nodes[@]}"
expect_stop cleanup-marked "$(delete_failed kubeneuron/kubeneuron)"
grep -Fxq "$(interrupted 'removing the installation' 'gpu-a, gpu-b, gpu-c')" "$tmp/cleanup-marked.err" || fail "cleanup-marked: no node list"
ROOT=live PVC=owned AGENT_NODES=gpu-a NODES_UNREADABLE=1 run nodes-unreadable "${nodes[@]}"
expect_stop nodes-unreadable "Uninstall stopped: could not read the node list to find the nodes where this installation's agent ran. Nothing was removed. Check that your kubectl account can list Nodes and retry."
expect_mutations nodes-unreadable
# The installations that remain share the operator. Where it runs without its
# affinity and none of them allows GPU nodes, the uninstall says so and which
# installations to run install.sh for, with their namespaces; where one allows them, or the
# operator has its affinity, it says nothing; where it cannot read either, it
# says what to check, and the uninstall still ends.
affinity_left="==> The operator Deployment, which the remaining installations share, has no affinity, so the operator can run on a GPU node: no remaining KubeNeuron has spec.controller.allowGPUNodes: true. To apply the operator with its affinity, run install.sh for one of them, with --namespace where a namespace is named: training (namespace ml), inference"
not_checked="==> Could not check whether the operator Deployment, which the remaining installations share, has no affinity while none of them allows GPU nodes. Check with:
  kubectl get kubeneurons -o custom-columns=NAME:.metadata.name,ALLOW-GPU-NODES:.spec.controller.allowGPUNodes
  kubectl -n kube-neuron get deployment kubeneuron-operator -o jsonpath='{.spec.template.spec.affinity}'
==> If no row of the first command shows true and the second command prints nothing, run install.sh for one of the remaining installations."
remaining=$'training\tml\tfalse\ninference\t\t'
uninstall_with_others() { # NAME: an uninstall that keeps data while REMAINING are left; it ends
	ROOT=live PVC=owned run "$1" --skip-open-incident-check
	[[ $status == 0 ]] || { cat "$tmp/$1.err" >&2; fail "$1: exit status $status, want 0"; }
	grep -Fxq "==> left the kubeneuron.io/journal-dir node label: another KubeNeuron installation uses it" <(plain_out "$1") || fail "$1: no line on the label the others use"
}
REMAINING=$remaining AFFINITY='' uninstall_with_others operator-left
grep -Fxq "$affinity_left" <(plain_out operator-left) || { cat "$tmp/operator-left.out" >&2; fail "operator-left: no line on the operator without its affinity"; }
REMAINING=$'training\tml\ttrue\ninference\t\t' AFFINITY='' uninstall_with_others operator-allowed
REMAINING=$remaining uninstall_with_others operator-affinity
for name in operator-allowed operator-affinity; do
	if grep -Fq -e "has no affinity" -e "Could not check" "$tmp/$name.out"; then fail "$name: a line on the operator's affinity where it is as it should be"; fi
done
for read in LIST_RC OPERATOR_READ_RC; do
	(export "$read=1"; REMAINING=$remaining AFFINITY='' uninstall_with_others "operator-$read")
	# Four lines, one command on each, to copy as they are.
	[[ $(plain_out "operator-$read" | grep -Fx -A3 -- "${not_checked%%$'\n'*}") == "$not_checked" ]] || { cat "$tmp/operator-$read.out" >&2; fail "operator-$read: no line on what to check"; }
done

# Playbooks and policies without the labels of install.sh, and those with the
# labels of another installation, stay, and each is named with the command that
# deletes it; the uninstall also goes through when it cannot list them.
ROOT=live PVC=owned OBJECTS=1 OWN=1 run own-objects --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/own-objects.err" >&2; fail "own-objects: exit status $status, want 0"; }
for object in gpuplaybook/my-gpuplaybooks gpuremediationpolicy/my-gpuremediationpolicies; do
	grep -Fq "kept $object: it does not have the labels of install.sh. If you do not need it, delete it with: kubectl delete ${object/\// }" <(cat "$tmp/own-objects.out" "$tmp/own-objects.err") ||
		fail "own-objects: $object is not named as kept"
done
for object in gpuplaybook/other-gpuplaybooks gpuremediationpolicy/other-gpuremediationpolicies; do
	grep -Fq "kept $object: it names installation kubeneuron, but its labels say that install.sh created it for another one. If you do not need it, delete it with: kubectl delete ${object/\// }" <(cat "$tmp/own-objects.out" "$tmp/own-objects.err") ||
		fail "own-objects: $object is not named as kept"
done
if grep -e my- -e other- "$tmp/own-objects/mutations" >&2; then fail "own-objects: deleted an object that is not of this installation"; fi
grep -Fq /gpuplaybooks/kubeneuron-observe "$tmp/own-objects/mutations" || fail "own-objects: the installer's playbook was not deleted"
ROOT=live PVC=owned OBJECTS=1 OWN=fail run own-objects-unread --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/own-objects-unread.err" >&2; fail "own-objects-unread: exit status $status, want 0"; }
for resource in gpuplaybooks gpuremediationpolicies; do
	grep -Fq "could not check for $resource of installation kubeneuron that do not have the labels of install.sh; to see all of them: kubectl get $resource" <(cat "$tmp/own-objects-unread.out" "$tmp/own-objects-unread.err") ||
		fail "own-objects-unread: does not say that $resource were not checked"
	grep -Fq "could not check for $resource that name installation kubeneuron and have the labels of another one; to see all of them: kubectl get $resource --show-labels" <(cat "$tmp/own-objects-unread.out" "$tmp/own-objects-unread.err") ||
		fail "own-objects-unread: does not say that $resource with the labels of another installation were not checked"
done

# The controller that removes a checkpoint request and withdraws a notice when
# their incident ends is gone. The last installation's uninstall removes both,
# each as it was read; what it could not remove it prints with the command, and it still
# ends. While another installation remains, it removes only what carries the mark
# of the uninstalled one.
keys="kubeneuron.io/checkpoint-requested-at- kubeneuron.io/checkpoint-deadline-at- kubeneuron.io/checkpoint-incident- kubeneuron.io/checkpoint-reason- kubeneuron.io/checkpoint-next-action- kubeneuron.io/checkpoint-installation- kubeneuron.io/checkpoint-step- kubeneuron.io/checkpoint-advisory- kubeneuron.io/checkpoint-advisory-at- kubeneuron.io/checkpoint-advisory-incident- kubeneuron.io/checkpoint-advisory-round- kubeneuron.io/checkpoint-advisory-reason- kubeneuron.io/checkpoint-advisory-next-action- kubeneuron.io/checkpoint-advisory-installation- kubeneuron.io/checkpoint-advisory-withdrawn-at-"
before_removal="A Pod can carry a request and a notice of two incidents, and one of them can belong to another KubeNeuron installation that still needs it. Before you run the command, read the Pod's annotations kubeneuron.io/checkpoint-incident and kubeneuron.io/checkpoint-advisory-incident as they are then, and check every incident they name with every KubeNeuron installation in the cluster: kubeneuronctl incidents show <incident>. Run it only if none of them has any of these incidents. If you cannot identify a record or cannot make every check, leave both."
root_writes=("annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron")
# patch_of NAMESPACE/POD INCIDENT [REASON END]: the write that removes a request
patch_of() {
	printf 'patch %s [{"op":"test","path":"/metadata/uid","value":"uid-pod"},{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-incident","value":"%s"},{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-reason","value":"a \\"quoted\\" reason%s"},{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-incident"},{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-reason"}]' "$1" "$2" "${3:-}"
}
# requests NAME: an uninstall that keeps the data; it ends
requests() {
	ROOT=live PVC=owned run "$1" --skip-open-incident-check
	[[ $status == 0 ]] || { cat "$tmp/$1.err" >&2; fail "$1: exit status $status, want 0"; }
}
# expect_lines NAME TEXT: the run printed these lines, one after the other
expect_lines() {
	[[ $(plain_out "$1") == *$'\n'"$2"$'\n'* ]] || { cat "$tmp/$1.out" >&2; fail "$1: missing: $2"; }
}
requests no-requests
if grep -F -e 'checkpoint request' -e notice "$tmp/no-requests.out" "$tmp/no-requests.err" >&2; then fail "no-requests: a line on checkpoint requests"; fi
REQUESTS='ml/train-0:inc-1' requests one-request
expect_mutations one-request "${root_writes[@]}" "$(patch_of ml/train-0 inc-1)"
expect_lines one-request "==> Removed the checkpoint request or notice from 1 Pod."
if grep -F 'pod/train-0' "$tmp/one-request.out" "$tmp/one-request.err" >&2; then fail "one-request: the output of kubectl patch is shown"; fi
# One that changed after it was read is read again. One that is gone by then,
# with its Pod or without it, is not mentioned.
REQUESTS='ml/train-0:inc-1 ml/moved:inc-2:moved ml/gone:inc-3:gone ml/cleared:inc-4:cleared' requests requests-removed
expect_mutations requests-removed "${root_writes[@]}" "$(patch_of ml/moved inc-2 ' of a later read')" "$(patch_of ml/train-0 inc-1)"
expect_lines requests-removed "==> Removed the checkpoint request or notice from 2 Pods."
if grep -F -e 'ml/' -e 'Could not' "$tmp/requests-removed.out" >&2; then fail "requests-removed: named a Pod with no request left"; fi
# An incident that is not a plain ID is text somebody else wrote: not printed.
REQUESTS='ml/denied:inc-1:forbidden ml/train-0:inc-2 ops/unread:inc-3:unreadable ops/odd:a;id:forbidden' requests requests-left
expect_mutations requests-left "${root_writes[@]}" "$(patch_of ml/train-0 inc-2)"
expect_lines requests-left "==> Removed the checkpoint request or notice from 1 Pod.
==> Could not remove the checkpoint request or notice from these Pods. The controller of the uninstalled installation is gone and cannot do it. $before_removal The command under a Pod removes both from it:
  Pod ml/denied, incident inc-1:
  kubectl annotate pod -n ml denied $keys
  Pod ops/odd, incident unknown:
  kubectl annotate pod -n ops odd $keys
  Pod ops/unread, incident unknown:
  kubectl annotate pod -n ops unread $keys"
REMAINING=$remaining REQUESTS='ml/train-0:inc-1 ml/gone:inc-2:gone' requests requests-of-others
expect_mutations requests-of-others "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
expect_lines requests-of-others "==> These Pods carry a checkpoint request or notice, and this uninstall left it on them. $before_removal The command under a Pod removes both from it:
  Pod ml/train-0, incident inc-1:
  kubectl annotate pod -n ml train-0 $keys"
if grep -F 'ml/gone' "$tmp/requests-of-others.out" >&2; then fail "requests-of-others: named a Pod that is gone"; fi
unlisted="==> Could not list the Pods in all namespaces, so a checkpoint request or notice can be left on some of them. The first command lists these Pods, the second removes both from one:
  kubectl get pods -A -o jsonpath='{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-incident)]}{.metadata.namespace} {.metadata.name}{\"\\n\"}{end}{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident)]}{.metadata.namespace} {.metadata.name}{\"\\n\"}{end}'
  kubectl annotate pod -n <namespace> <pod> $keys
==> $before_removal"
REQUESTS=fail requests requests-unlisted
expect_lines requests-unlisted "$unlisted"
REMAINING=$remaining REQUESTS=fail requests requests-unlisted-others
expect_lines requests-unlisted-others "$unlisted"
# A notice goes the same way, withdrawn or not, alone or with the request of
# another incident. A Pod that has both is written and named once.
notice_test='{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-incident","value":"inc-9"},{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-withdrawn-at","value":"a time"}'
notice_removal='{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-incident"},{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-withdrawn-at"}'
both=$(patch_of ml/both inc-1)
both=${both/',{"op":"remove"'/",$notice_test,{\"op\":\"remove\""}
both="${both%]},$notice_removal]"
REQUESTS='ml/both:inc-1/inc-9 ml/notice:/inc-9' requests notices-removed
expect_mutations notices-removed "${root_writes[@]}" "$both" \
	"patch ml/notice [{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"uid-pod\"},$notice_test,$notice_removal]"
expect_lines notices-removed "==> Removed the checkpoint request or notice from 2 Pods."
REMAINING=$remaining REQUESTS='ml/both:inc-1/inc-9 ml/notice:/inc-9 ml/odd:inc-1/a;id ml/same:inc-9/inc-9' requests notices-of-others
expect_mutations notices-of-others "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron"
expect_lines notices-of-others "  Pod ml/both, incident inc-1 and inc-9:
  kubectl annotate pod -n ml both $keys
  Pod ml/notice, incident inc-9:
  kubectl annotate pod -n ml notice $keys
  Pod ml/odd, incident inc-1 and unknown:
  kubectl annotate pod -n ml odd $keys
  Pod ml/same, incident inc-9:
  kubectl annotate pod -n ml same $keys"
if [[ $(grep -Fc 'Pod ml/both' "$tmp/notices-of-others.out") != 1 ]]; then fail "notices-of-others: a Pod with both is named twice"; fi
# Beside another installation, a request or a notice is removed by its own mark:
# <UID>/<incident>. One Pod can carry the request of one installation and the
# notice of the other. A mark that names another incident is an old one, which
# says nothing of the request it stands beside. An incident that ends with a line
# break is not a plain one.
mark='{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-installation","value":"uid-1/inc-1"}'
mark_removal='{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-installation"}'
marked=$(patch_of ml/own inc-1)
marked=${marked/',{"op":"remove"'/",$mark,{\"op\":\"remove\""}
marked="${marked%]},$mark_removal]"
notice_mark='{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-installation","value":"uid-1/inc-9"}'
notice_mark_removal='{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-installation"}'
own_notice='[{"op":"test","path":"/metadata/uid","value":"uid-pod"}'
own_notice+=,${notice_test/',{'/",$notice_mark,{"}
own_notice+=,${notice_removal/',{'/",$notice_mark_removal,{"}]
own_request=${marked/own/request}
REMAINING=$remaining REQUESTS='ml/own:inc-1@uid-1~inc-1 ml/other:inc-1@uid-2~inc-1 ml/stale:inc-1@uid-1~inc-0 ml/bare:inc-1@uid-1 ml/line:inc-1% ml/notice:inc-1@uid-2~inc-1/inc-9@uid-1~inc-9 ml/request:inc-1@uid-1~inc-1/inc-9 ml/denied:inc-1@uid-1~inc-1:forbidden' requests marks
expect_mutations marks "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" \
	"patch ml/notice $own_notice" "$marked" "$own_request"
expect_lines marks "==> Removed the checkpoint request or notice from 3 Pods.
==> These Pods carry a checkpoint request or notice, and this uninstall left it on them. $before_removal The command under a Pod removes both from it:
  Pod ml/bare, incident inc-1:
  kubectl annotate pod -n ml bare $keys
  Pod ml/line, incident unknown:
  kubectl annotate pod -n ml line $keys
  Pod ml/notice, incident inc-1:
  kubectl annotate pod -n ml notice $keys
  Pod ml/other, incident inc-1:
  kubectl annotate pod -n ml other $keys
  Pod ml/request, incident inc-9:
  kubectl annotate pod -n ml request $keys
  Pod ml/stale, incident inc-1:
  kubectl annotate pod -n ml stale $keys
==> Could not remove the checkpoint request or notice from these Pods. The controller of the uninstalled installation is gone and cannot do it. $before_removal The command under a Pod removes both from it:
  Pod ml/denied, incident inc-1:
  kubectl annotate pod -n ml denied $keys"
if grep -F 'Pod ml/own' "$tmp/marks.out" >&2; then fail "marks: named a Pod with nothing left on it"; fi
# Releases without the mark took any text as a fault class, so an incident of
# theirs can have a space in its ID. With no other installation its request and
# notice go like any other. Beside one they stay, and so does what carries a mark
# for such an ID or for one that is too long: the text is not printed, and the
# reader is told to look it up.
odd="my class-n1-0a1b2c3d" long=$(printf 'a%.0s' {1..327}) longest=$(printf 'b%.0s' {1..326})
REQUESTS="ml/bare:${odd/ /+} ml/marked:${odd/ /+}@uid-1~${odd/ /+}:moved" requests odd-incident-last
[[ $(grep -Fc "\"value\":\"$odd\"" "$tmp/odd-incident-last/mutations") == 2 ]] || { cat "$tmp/odd-incident-last/mutations" >&2; fail "odd-incident-last: did not remove both requests"; }
expect_lines odd-incident-last "==> Removed the checkpoint request or notice from 2 Pods."
REMAINING=$remaining REQUESTS="ml/bare:${odd/ /+} ml/long:$long@uid-1~$long ml/longest:$longest@uid-1~$longest ml/marked:${odd/ /+}@uid-1~${odd/ /+} ml/notice:/${odd/ /+}@uid-1~${odd/ /+} ml/own:inc-1@uid-1~inc-1" requests odd-incident-of-others
[[ $(grep -F patch "$tmp/odd-incident-of-others/mutations" | cut -d' ' -f1,2) == $'patch ml/longest\npatch ml/own' ]] ||
	{ cat "$tmp/odd-incident-of-others/mutations" >&2; fail "odd-incident-of-others: did not remove only the two of the uninstalled installation"; }
expect_lines odd-incident-of-others "==> Removed the checkpoint request or notice from 2 Pods.
==> These Pods carry a checkpoint request or notice, and this uninstall left it on them. $before_removal The command under a Pod removes both from it:
  Pod ml/bare, incident unknown:
  kubectl annotate pod -n ml bare $keys
  Pod ml/long, incident unknown:
  kubectl annotate pod -n ml long $keys
  Pod ml/marked, incident unknown:
  kubectl annotate pod -n ml marked $keys
  Pod ml/notice, incident unknown:
  kubectl annotate pod -n ml notice $keys"
for name in odd-incident-last odd-incident-of-others; do
	if grep -F -e "$odd" -e "$long" "$tmp/$name.out" "$tmp/$name.err" >&2; then fail "$name: printed an incident that is not plain"; fi
done
# An installation that comes while the uninstall runs is seen before each
# write: after the Pod was read, and again after a write that was refused. From
# then on, and when the installations cannot be read, only what carries the mark
# of the uninstalled one is removed.
for unread in "" 1; do
	JOINS_AT=2 JOINS_UNREAD=$unread REQUESTS='ml/new:inc-8@uid-2~inc-8 ml/own:inc-1@uid-1~inc-1' requests "joined-before$unread"
	expect_mutations "joined-before$unread" "${root_writes[@]}" "$marked"
	expect_lines "joined-before$unread" "==> Removed the checkpoint request or notice from 1 Pod.
==> These Pods carry a checkpoint request or notice, and this uninstall left it on them. $before_removal The command under a Pod removes both from it:
  Pod ml/new, incident inc-8:
  kubectl annotate pod -n ml new $keys"
	JOINS_AT=pod JOINS_UNREAD=$unread REQUESTS='ml/new:inc-8@uid-2~inc-8' requests "joined-with-pod$unread"
	expect_mutations "joined-with-pod$unread" "${root_writes[@]}"
	JOINS_AT=3 JOINS_UNREAD=$unread REQUESTS='ml/bare:inc-1:taken ml/own:inc-1@uid-1~inc-1' requests "joined-between$unread"
	expect_mutations "joined-between$unread" "${root_writes[@]}" "$marked"
	expect_lines "joined-between$unread" "==> Removed the checkpoint request or notice from 1 Pod.
==> These Pods carry a checkpoint request or notice, and this uninstall left it on them. $before_removal The command under a Pod removes both from it:
  Pod ml/bare, incident inc-8:
  kubectl annotate pod -n ml bare $keys"
done
# With no other installation left, whatever mark there is goes too.
REQUESTS='ml/own:inc-1@uid-1~inc-1' requests marks-last
expect_mutations marks-last "${root_writes[@]}" "$marked"
# So does a key of a notice that lost the name of its incident. Beside another
# installation nothing says whose that key is, so it stays.
orphan='{"op":"test","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-withdrawn-at","value":"a time"}'
orphan_removal='{"op":"remove","path":"/metadata/annotations/kubeneuron.io~1checkpoint-advisory-withdrawn-at"}'
orphaned=${marked/',{"op":"remove"'/",$orphan,{\"op\":\"remove\""}
orphaned="${orphaned%]},$orphan_removal]"
REQUESTS='ml/own:inc-1@uid-1~inc-1/-' requests orphan-last
expect_mutations orphan-last "${root_writes[@]}" "$orphaned"
REMAINING=$remaining REQUESTS='ml/own:inc-1@uid-1~inc-1/-' requests orphan-of-others
expect_mutations orphan-of-others "annotate pvc" "delete /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron" "$marked"
# Once the installation is gone, its UID cannot be read any more.
ROOT='' PVC='' REMAINING=$remaining REQUESTS='ml/own:inc-1@uid-1~inc-1 ml/empty:inc-1@~inc-1' run marks-root-gone
[[ $status == 0 ]] || fail "marks-root-gone: exit status $status, want 0"
if grep -F patch "$tmp/marks-root-gone/mutations" >&2; then fail "marks-root-gone: removed a mark it could not compare"; fi
expect_lines marks-root-gone "  Pod ml/empty, incident inc-1:
  kubectl annotate pod -n ml empty $keys
  Pod ml/own, incident inc-1:
  kubectl annotate pod -n ml own $keys"
# A run after the installation is gone removes them too, as one that deletes
# the data does; a run that stops before the controller is gone removes none.
ROOT='' PVC='' REQUESTS='ml/train-0:inc-1' run requests-root-gone
[[ $status == 0 ]] || fail "requests-root-gone: exit status $status, want 0"
expect_mutations requests-root-gone "$(patch_of ml/train-0 inc-1)"
ROOT=live PVC=owned REQUESTS='ml/train-0:inc-1' run requests-data --delete-data --yes --skip-open-incident-check
[[ $status == 0 ]] || { cat "$tmp/requests-data.err" >&2; fail "requests-data: exit status $status, want 0"; }
expect_mutations requests-data "${root_writes[@]:1}" "$(patch_of ml/train-0 inc-1)" \
	"delete /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-controller-state"
ROOT=live PVC=owned REQUESTS='ml/train-0:inc-1' CONTROLLER_STAYS=1 run requests-controller-stays --skip-open-incident-check
expect_stop requests-controller-stays "$controller_stays"
expect_mutations requests-controller-stays "${root_writes[@]:0:2}"

echo "install.sh uninstall stop lines: OK"
