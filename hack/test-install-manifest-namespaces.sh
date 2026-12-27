#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The install manifest keeps the namespace each source object names: the
# operator's root-events Role and RoleBinding stay in default, where the
# KubeNeuron object's events and the node events are, and everything else that
# is namespaced lands in kube-neuron.
#
#   hack/test-install-manifest-namespaces.sh            # renders config/default
#   hack/test-install-manifest-namespaces.sh FILE       # checks a built manifest
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [[ $# -gt 0 ]]; then
	cp "$1" "$tmp/manifest.yaml"
else
	kubectl kustomize config/default >"$tmp/manifest.yaml"
fi
yq -o=json -I=0 'select(.metadata.namespace != null) | {"kind": .kind, "name": .metadata.name, "namespace": .metadata.namespace}' \
	"$tmp/manifest.yaml" | jq -sS 'sort_by(.kind, .name)' >"$tmp/actual"

# Expected: the namespace a source file names, else kube-neuron.
for f in config/rbac/*.yaml config/default/operator_deployment.yaml; do
	case $f in */kustomization.yaml) continue ;; esac
	yq -o=json -I=0 'select(.kind != null) | {"kind": .kind, "name": .metadata.name, "namespace": (.metadata.namespace // "kube-neuron")}' "$f"
done | jq -s '[.[] | select(.kind | test("^Cluster") | not)]' | jq -S 'sort_by(.kind, .name)' >"$tmp/expected"
diff -u "$tmp/expected" "$tmp/actual"

for kind in Role RoleBinding; do
	got=$(jq -r --arg k "$kind" '.[] | select(.kind == $k and .name == "kubeneuron-operator-root-events") | .namespace' "$tmp/actual")
	[[ $got == default ]] || { echo "$kind kubeneuron-operator-root-events is in '${got:-<missing>}', want default" >&2; exit 1; }
done
echo "install manifest namespaces: OK"

# docs/install.md and docs/upgrade.md set the operator's namespace flags with
# a JSON patch that first tests the flag as the manifest sets it: each must
# apply to the operator Deployment of the manifest.
yq 'select(.kind == "Deployment" and .metadata.name == "kubeneuron-operator")' "$tmp/manifest.yaml" >"$tmp/operator.yaml"
awk -v q="'" '
	index($0, "patch deployment kubeneuron-operator --type=json -p " q "[") { patch = "["; next }
	patch != "" { patch = patch $0; if (substr($0, length($0)) == q) { print substr(patch, 1, length(patch) - 1); patch = "" } }
' docs/install.md docs/upgrade.md >"$tmp/patches"
[[ $(wc -l <"$tmp/patches") -eq 3 ]] || { echo "want 3 JSON patches of the operator Deployment in the docs, found $(wc -l <"$tmp/patches")" >&2; exit 1; }
while IFS= read -r patch; do
	kubectl patch --local -f "$tmp/operator.yaml" --type=json -p "$patch" -o name >/dev/null ||
		{ echo "a JSON patch in the docs does not apply to the install manifest: $patch" >&2; exit 1; }
done <"$tmp/patches"
echo "docs patches of the operator flags: OK"

# Exercise the actual uninstall output without connecting to a cluster.
mkdir "$tmp/bin"
export T=$tmp STAND_IN="$PWD/hack/install-stand-in.sh"
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
not_found() {
	printf 'Error from server (NotFound): %s "%s" not found\n' "$1" "$2" >&2
	exit 1
}
case " $* " in
*" get deployments --all-namespaces "*)
	jq -n --arg ns "${OPERATOR_NS-kube-neuron}" '{items:[$ns | select(length > 0) |
		{metadata:{name:"kubeneuron-operator",namespace:.,uid:"uid-operator",resourceVersion:"1"}}]}' ;;
" get validatingadmissionpolicy kubeneuron-operator-grants "*)
	case $GRANTS_POLICY in
	present) echo '{"metadata":{"name":"kubeneuron-operator-grants","uid":"policy-1","resourceVersion":"1"}}' ;;
	unserved|note|discovery-503|discovery-403)
		case $GRANTS_POLICY in
		note) echo private-plugin-note >&2 ;;
		discovery-503) echo "couldn't get resource list for admissionregistration.k8s.io/v1: the server is currently unable to handle the request" >&2 ;;
		discovery-403) echo "couldn't get resource list for admissionregistration.k8s.io/v1: forbidden" >&2 ;;
		esac
		echo "error: the server doesn't have a resource type \"validatingadmissionpolicy\"" >&2
		exit 1 ;;
	refused) echo "Error from server (Forbidden): validatingadmissionpolicies" >&2; exit 1 ;;
	*) not_found validatingadmissionpolicies.admissionregistration.k8s.io kubeneuron-operator-grants ;;
	esac ;;
*" get rolebindings --all-namespaces "*) echo '{"items":[]}' ;;
*" get kubeneuron kubeneuron "*) not_found kubeneurons.kubeneuron.io kubeneuron ;;
*" get pvc kubeneuron-metrics-store "*)
	[ -n "$METRICS_STORE" ] || not_found persistentvolumeclaims kubeneuron-metrics-store
	echo '{"metadata":{"name":"kubeneuron-metrics-store","namespace":"kube-neuron","uid":"uid-1","resourceVersion":"1","labels":{"app.kubernetes.io/instance":"kubeneuron","app.kubernetes.io/component":"metrics-store","app.kubernetes.io/managed-by":"kubeneuron-operator"}}}' ;;
*" get pvc kubeneuron-controller-state "*) not_found persistentvolumeclaims kubeneuron-controller-state ;;
*" get deployment kubeneuron-controller "*) not_found deployments.apps kubeneuron-controller ;;
*" -n kube-neuron get deployment kubeneuron-operator -o json "*)
	echo '{"metadata":{"name":"kubeneuron-operator","namespace":"kube-neuron","uid":"uid-operator","resourceVersion":"1"},"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{}}}}}}' ;;
*" get secret "*) not_found secrets "$5" ;;
*" get kubeneuron -"*|*" get nodes "*|*" get pods "*|*" get gpuplaybooks -l "*|*" get gpuremediationpolicies -l "*) echo '{"items":[]}' ;;
esac
MOCK
chmod +x "$tmp/bin/kubectl"
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/uninstall.log"
grep -Fq 'Agent data was left in /var/lib/kube-neuron on every node where the agent ran, control-plane nodes included' "$tmp/uninstall.log"
grep -Fq 'and no other KubeNeuron installation in the cluster uses it' "$tmp/uninstall.log"
grep -Fq 'Do not delete the full install manifest if you want to keep the data' "$tmp/uninstall.log"
if grep -Fq 'kubectl delete -f' "$tmp/uninstall.log"; then
	echo "uninstall suggests deleting a manifest" >&2
	exit 1
fi

yq -o=json -I=0 '.' "$tmp/manifest.yaml" |
	jq -r 'select(.kind != "Namespace" and .kind != "CustomResourceDefinition") |
		[(.metadata.namespace // "-"), ((.kind | ascii_downcase) + "/" + .metadata.name)] | @tsv' |
	LC_ALL=C sort >"$tmp/operator-objects"
awk '/^kubectl / {
	ns = "-"; i = 2
	if ($i == "-n") { ns = $(i+1); i += 2 }
	if ($i != "delete" || $NF != "--ignore-not-found") exit 1
	for (++i; i < NF; i++) print ns "\t" $i
}' "$tmp/uninstall.log" | LC_ALL=C sort >"$tmp/hinted-objects"
diff -u "$tmp/operator-objects" "$tmp/hinted-objects"

# The policy on what the operator binds is not in the manifest: its command is
# printed where the policy is, or where that could not be read.
policy_command='kubectl delete validatingadmissionpolicybinding/kubeneuron-operator-grants validatingadmissionpolicy/kubeneuron-operator-grants --ignore-not-found'
for state in absent unserved present refused discovery-503 discovery-403 note; do
	GRANTS_POLICY=$state PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/policy-$state" 2>"$tmp/policy-$state.err"
	want=0
	case $state in present|refused|discovery-*|note) want=1 ;; esac
	[[ $(grep -Fxc -- "$policy_command" "$tmp/policy-$state") == "$want" ]] ||
		{ echo "uninstall with the operator grants policy $state: want its command $want time(s)" >&2; exit 1; }
done

PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check --namespace training >"$tmp/custom-namespace.log"
grep -Fq "The volume claims retained by this uninstall are in namespace 'training', which the install manifest does not delete." "$tmp/custom-namespace.log"

# The retained metrics claim is described by its retention, which the
# uninstall does not read, so it names no fixed period.
METRICS_STORE=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/metrics-store.log"
grep -Fq 'retained metrics store PVC kube-neuron/kubeneuron-metrics-store: the metrics of its retention period, including node names.' "$tmp/metrics-store.log"
if grep -Eq '[0-9]+ days' "$tmp/metrics-store.log"; then exit 1; fi

OPERATOR_NS=ops PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/ops"
grep -Fq 'kubectl -n ops delete deployment/kubeneuron-operator' "$tmp/ops"
OPERATOR_NS='' PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/absent"
if grep -Eq 'left in place: the operator|delete deployment/kubeneuron-operator' "$tmp/absent"; then exit 1; fi

# Run the preflight through the installer with a synthetic Service and Secret.
# Use the first stub for the resources that are still absent.
mv "$tmp/bin/kubectl" "$tmp/bin/kubectl-empty"
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
nodes() {
	if [[ -z ${NODE_LIST:-} ]]; then echo '{"items":[]}'; return; fi
	jq '.items[] |= (.metadata.uid //= ("uid-" + .metadata.name) | .metadata.resourceVersion //= "1" | .spec //= {})' "$NODE_LIST"
}
cleanup_pod() {
	local node=${1#kubeneuron-agent-cleanup-}
	[[ -e $CLEANUP_DIR/$node.json ]] || exit 1
	jq --arg node "$node" '.metadata += {name:("kubeneuron-agent-cleanup-" + $node),namespace:"kube-neuron",uid:("cleanup-" + $node),resourceVersion:"1"}
		| .status.phase = (if $node == "timeout" then "Failed" else "Succeeded" end)' "$CLEANUP_DIR/$node.json"
}
case " $* " in
*" get daemonsets -l "*)
	echo '{"items":[{"metadata":{"name":"kubeneuron-agent","namespace":"kube-neuron","uid":"agent-ds","resourceVersion":"1","ownerReferences":[{"controller":true,"uid":"uid-1"}]}}]}' ;;
*" get pods -l "*"component in "*" -o json "*)
	if [[ $REQUEST_TIMEOUT == 5s ]]; then
		if [[ ! -e $CLEANUP_DIR/terminating ]]; then
			touch "$CLEANUP_DIR/terminating"
			echo '{"items":[{"metadata":{"name":"terminating-agent","namespace":"kube-neuron","uid":"agent-1","resourceVersion":"1","deletionTimestamp":"2026-01-01T00:00:00Z"},"spec":{"nodeName":"ready"}}]}'
		else
			touch "$CLEANUP_DIR/agents-gone"
			echo '{"items":[]}'
		fi
		exit 0
	fi
	jq -n '{items:(["ready","busy","timeout","foreign"] | map(. as $node | {metadata:{name:("agent-" + $node),
		namespace:"kube-neuron",uid:("uid-agent-" + $node),resourceVersion:"1",ownerReferences:[
		{controller:true,kind:"DaemonSet",uid:(if $node == "foreign" then "another-ds" else "agent-ds" end)}]},
		spec:{nodeName:$node}}))}' ;;
*" get pods -A --field-selector spec.nodeName=busy "*) echo '{"items":[{"metadata":{"name":"in-use","namespace":"default","uid":"using","resourceVersion":"1"},"spec":{"nodeName":"busy","volumes":[{"hostPath":{"path":"/var/lib/kube-neuron"}}]}}]}' ;;
*" get pods -A --field-selector "*) echo '{"items":[]}' ;;
*" create -f - -o json "*)
	[[ -e $CLEANUP_DIR/agents-gone ]] || exit 1
	manifest=$(cat)
	node=$(jq -er '.spec.nodeName' <<<"$manifest") || exit 1
	printf '%s\n' "$manifest" >"$CLEANUP_DIR/$node.json"
	cleanup_pod "$node" ;;
*" get pod kubeneuron-agent-cleanup-"*" -o json "*)
	cleanup_pod "$5" ;;
*" delete --raw /api/v1/namespaces/kube-neuron/pods/kubeneuron-agent-cleanup-"*)
	jq -e --arg uid "cleanup-${3##*cleanup-}" '.preconditions.uid == $uid' >/dev/null || exit 1
	echo delete >>"$UNINSTALL_MUTATIONS" ;;
*" annotate node "*) printf '%s\n' "$*" >>"$UNINSTALL_MUTATIONS" ;;
*" patch node "*)
	printf '%s\n' "$*" >>"$UNINSTALL_MUTATIONS"
	if [[ -n ${HANDOFF_TEST:-} ]]; then
		[[ $(tail -1 "$T/limits") == "30s get node $3 -o json" ]] || echo stale >>"$UNINSTALL_MUTATIONS"
	fi
	[[ $3 != changed && $3 != unread-retry && $3 != last-claimed ]] || exit 1 ;;
*" get node "*" -o json "*)
	retry=""
	if grep -q "^patch node $3 " "$UNINSTALL_MUTATIONS"; then retry=1; fi
	reply=$(nodes | jq -e --arg node "$3" --arg retry "$retry" --arg restore "${CHANGED_RESTORE-do-not-disrupt}" '
		.items[] | select(.metadata.name == $node) |
		if $node == "changed" and $retry == "1" then .metadata.resourceVersion = "2" |
			.metadata.annotations["kubeneuron.io/cordon-restore"] = $restore
		else . end') || exit 1
	if [[ -n ${HANDOFF_TEST:-} ]]; then
		# The installation check can race the last read before a patch.
		if [[ $(grep -Fc "get node $3 -o json" "$T/limits") == 2 ]]; then
			case "$3" in
			taken) jq '.metadata.annotations["kubeneuron.io/cordon-handoff"] = ""' <<<"$reply"; exit ;;
			broken) echo '{'; exit ;;
			moved) jq '.metadata.resourceVersion = "2"' <<<"$reply"; exit ;;
			esac
		fi
		# This handoff arrives with the second conflict.
		if [[ $3 == last-claimed && $(grep -c "^patch node $3 " "$UNINSTALL_MUTATIONS") == 2 ]]; then
			jq '.metadata.annotations["kubeneuron.io/cordon-handoff"] = "private-handoff"' <<<"$reply"
			exit
		fi
		case "$3:$retry" in
		late:*|changed:1) jq '.metadata.annotations["kubeneuron.io/cordon-handoff"] = "private-handoff"' <<<"$reply"; exit ;;
		failed:*|unread-retry:1) echo "$reply"; exit 1 ;;
		twice:*) echo "$reply" ;;
		malformed:*) jq '.spec.taints = {}' <<<"$reply"; exit ;;
		reused:*) jq '.metadata.uid = "different"' <<<"$reply"; exit ;;
		deleting:*) jq '.metadata.deletionTimestamp = "2026-01-01T00:00:00Z"' <<<"$reply"; exit ;;
		gone:*) echo 'Error from server (NotFound): nodes "gone" not found' >&2; exit 1 ;;
		clear:*) jq '.metadata.annotations = {} | .spec = {}' <<<"$reply"; exit ;;
		ordinary:*) jq '.metadata.resourceVersion = "2"' <<<"$reply"; exit ;;
		esac
	fi
	echo "$reply" ;;
# JOINS_AT is the read, by its number, from which on another installation is
# there; with JOINS_UNREAD that read fails.
*" get kubeneurons -o json "*|*" get kubeneuron -"*)
	[[ $2 == kubeneurons ]] || echo read >>"$UNINSTALL_MUTATIONS.installations"
	joined=""
	if [[ -n ${JOINS_AT:-} && $(grep -c . "$UNINSTALL_MUTATIONS.installations") -ge $JOINS_AT ]]; then
		[[ -z ${JOINS_UNREAD:-} ]] || exit 1
		joined=joined
	fi
	jq -n --arg joined "$joined" --arg remaining "${REMAINING_ROOTS:-}" '{items:[$joined,($remaining | split("/") | last) |
		select(length > 0) | {metadata:{name:.,uid:("uid-" + .),resourceVersion:"1"}}]}' ;;
*" get kubeneuron kubeneuron -o json "*)
	# The first read after the DELETE finds the root gone.
	if [[ -e $UNINSTALL_MUTATIONS.root-deleted || -n ${ROOT_GONE:-} ]]; then
		rm -f "$UNINSTALL_MUTATIONS.root-deleted"
		exec "$(dirname "$0")/kubectl-empty" "$@"
	fi
	jq -n --argjson selector "${AGENT_SELECTOR:-null}" --argjson tolerations "${AGENT_TOLERATIONS:-null}" --arg fail "${FAIL_AT:-}" '
		{metadata:{name:"kubeneuron",uid:"uid-1",resourceVersion:"1"},
			spec:{namespace:"kube-neuron",agent:{image:"kubeneuron-agent:test",nodeSelector:$selector,tolerations:$tolerations}}}
		| if $fail == "token" then . else .spec.notifications.operatorAPIToken.name = "operator-test" end' ;;
*" get deployments --all-namespaces "*)
	case ${FAIL_AT:-} in
	operator-absent) echo '{"items":[]}' ;;
	operator-forbidden) exit 1 ;;
	*) exec "$(dirname "$0")/kubectl-empty" "$@" ;;
	esac ;;
*" port-forward "*) [[ ${FAIL_AT:-} != tunnel ]] || exit 1; echo 'Forwarding from 127.0.0.1:43210 -> 8080'; exec sleep 30 ;;
*" get secret operator-test -o json "*) [[ ${FAIL_AT:-} != secret ]] || exit 1
	echo '{"metadata":{"name":"operator-test","namespace":"kube-neuron","uid":"secret-1","resourceVersion":"1"},"data":{"token":"dGVzdA=="}}' ;;
*" get nodes -o json "*)
	# node-list fails the second read, the one after the installation is gone.
	case ${FAIL_AT:-} in
	node-list-first) exit 17 ;;
	node-list) if [[ -e $CLEANUP_DIR/nodes-read ]]; then rm "$CLEANUP_DIR/nodes-read"; exit 17; fi; touch "$CLEANUP_DIR/nodes-read" ;;
	esac
	nodes ;;
*" delete --raw /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron -f - "*)
	# Only the root that was read.
	jq -e '.preconditions.uid == "uid-1"' >/dev/null || exit 1
	echo delete >>"$UNINSTALL_MUTATIONS"
	: >"$UNINSTALL_MUTATIONS.root-deleted" ;;
*" delete "*) echo delete >>"$UNINSTALL_MUTATIONS" ;;
*) exec "$(dirname "$0")/kubectl-empty" "$@" ;;
esac
MOCK
chmod +x "$tmp/bin/kubectl"
cat >"$tmp/bin/curl" <<'MOCK'
#!/bin/sh
cat "$INCIDENT_LIST"
MOCK
chmod +x "$tmp/bin/curl"
export INCIDENT_LIST="$tmp/incidents" UNINSTALL_MUTATIONS="$tmp/mutations"
for stage in operator-absent operator-forbidden; do
	if FAIL_AT=$stage PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/error" 2>&1; then
		echo "uninstall continued after $stage" >&2
		exit 1
	fi
	case "$stage" in
	operator-absent) grep -Fq 'operator is not installed' "$tmp/error" ;;
	operator-forbidden) grep -Fq 'could not check for the operator Deployment' "$tmp/error" ;;
	esac
	[[ ! -e $UNINSTALL_MUTATIONS ]]
done
for payload in '{"invalid":"response"}' '[{"id":"inc-42","remove_first":{"outcome":"needs-operator"}}]' '[{"id":"inc-42","successor":{}}]'; do
	printf '%s\n' "$payload" >"$INCIDENT_LIST"
	if PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/preflight" 2>&1; then
		echo "uninstall continued after a failed incident check" >&2
		exit 1
	fi
	case "$payload" in
	'{'*) grep -Fq 'could not check for open incidents' "$tmp/preflight" ;;
	*) grep -Fq 'waiting for the operator: inc-42.' "$tmp/preflight" ;;
	esac
	[[ ! -e $UNINSTALL_MUTATIONS ]]
done
echo '[{"id":"inc-42","successor":{"outcome":"settled-by-operator"}}]' >"$INCIDENT_LIST"
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/preflight"
[[ -s $UNINSTALL_MUTATIONS ]]

# After the root was removed, cleanup can resume without an available API.
echo invalid >"$INCIDENT_LIST"
ROOT_GONE=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/retry"
grep -Fq 'remove only the operator' "$tmp/retry"

ROOT_GONE=1 REMAINING_ROOTS=kubeneuron/other PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/shared-data"
grep -Fq 'Agent data in /var/lib/kube-neuron was retained because another KubeNeuron installation may use the same directory.' "$tmp/shared-data"

for stage in token secret tunnel; do
	if FAIL_AT=$stage PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/error" 2>&1; then exit 1; fi
	case "$stage" in
	token) grep -Fq 'this installation has no operator API token' "$tmp/error" ;;
	secret) grep -Fq "API token Secret 'operator-test' in namespace 'kube-neuron' could not be read" "$tmp/error" ;;
	tunnel) grep -Fq "no connection to Service 'kubeneuron-controller' in namespace 'kube-neuron' could be opened" "$tmp/error" ;;
	esac
done

# With --skip-open-incident-check the check still runs: what it finds, or that
# it could not run, is one warning, and the uninstall goes on.
for stage in token secret tunnel list; do
	: >"$UNINSTALL_MUTATIONS"
	FAIL_AT=$stage PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/skipped" 2>"$tmp/skipped.err"
	[[ -s $UNINSTALL_MUTATIONS && $(grep -c 'WARNING' "$tmp/skipped.err") == 1 ]]
	grep -Fq 'this uninstall leaves its cloud changes without a record. Check with your cloud provider, as described in step 1 of "Remove an installation and keep its data" in docs/uninstall.md.' "$tmp/skipped.err"
	case "$stage" in
	token) grep -Fq 'Open incidents were not checked: this installation has no operator API token.' "$tmp/skipped.err" ;;
	secret) grep -Fq "Open incidents were not checked: the API token Secret 'operator-test' in namespace 'kube-neuron' could not be read." "$tmp/skipped.err" ;;
	tunnel) grep -Fq "Open incidents were not checked: no connection to Service 'kubeneuron-controller' in namespace 'kube-neuron' could be opened." "$tmp/skipped.err" ;;
	list) grep -Fq 'Open incidents were not checked: the controller API did not return the incident list.' "$tmp/skipped.err" ;;
	esac
	if grep -Fq 'Uninstall stopped' "$tmp/skipped.err"; then exit 1; fi
done
jq -n '[{id:"inc-42", successor:{pool:"gpu", phase:"requested", provider_id:"azure:///subscriptions/sub-1/resourceGroups/rg/vm-1"}},
	{id:"inc-43", remove_first:{pool:"gpu-b", outcome:"needs-operator", restore:"az aks nodepool scale --subscription sub-1",
		delete_target:{node:"old", provider_id:"azure:///subscriptions/sub-1/resourceGroups/rg/vm-2"}}},
	{id:"inc-44", successor:{pool:"gpu b; rm -rf /"}}, {id:"inc-45", successor:{outcome:"replaced"}}]' >"$INCIDENT_LIST"
: >"$UNINSTALL_MUTATIONS"
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/skipped" 2>"$tmp/skipped.err"
[[ -s $UNINSTALL_MUTATIONS && $(grep -c 'WARNING' "$tmp/skipped.err") == 1 ]]
grep -Fq 'waiting for the operator: inc-42 (add-first, pool gpu), inc-43 (remove-first, pool gpu-b), inc-44 (add-first). This uninstall leaves their cloud changes without a record.' "$tmp/skipped.err"
grep -Fq 'the successor, an extra node that is billed, and on AKS the kubeneuron-successor tag.' "$tmp/skipped.err"
grep -Fq 'on AKS keep the kubeneuron-replacing tag. On GKE the old machine can also still exist and be billed when its group no longer lists it. Check each of these pools with your cloud provider, as described in step 1 of "Remove an installation and keep its data" in docs/uninstall.md.' "$tmp/skipped.err"
if grep -Eq 'sub-1|rm -rf|az aks|inc-45' "$tmp/skipped" "$tmp/skipped.err"; then exit 1; fi
echo '[{"id":"inc-43","remove_first":{"pool":"gpu-b"}}]' >"$INCIDENT_LIST"
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/skipped" 2>"$tmp/skipped.err"
grep -Fq 'waiting for the operator: inc-43 (remove-first, pool gpu-b).' "$tmp/skipped.err"
grep -Fq 'On GKE the old machine can also still exist and be billed when its group no longer lists it.' "$tmp/skipped.err"
if grep -Eq 'kubeneuron-successor|On AWS and GKE' "$tmp/skipped.err"; then exit 1; fi

# A Node with the whole identity of a machine an incident's replacement
# deleted gets no command to return it to service; one that changed does.
jq -n '[{id:"inc-50", remove_first:{version:1, outcome:"delete-confirmed", delete_target:{node:"gone", node_uid:"u-gone", provider_id:"p-gone", instance_id:"i-gone", boot_id:"b-gone"}}},
	{id:"inc-51", remove_first:{version:1, outcome:"delete-confirmed", delete_target:{node:"rejoined", node_uid:"u-old", provider_id:"p-rejoined", instance_id:"i-rejoined", boot_id:"b-rejoined"}}},
	{id:"inc-52", remove_first:{version:1, outcome:"delete-confirmed", delete_target:{node:"rebooted", node_uid:"u-rebooted", provider_id:"p-rebooted", instance_id:"i-rebooted", boot_id:"b-old"}}},
	{id:"inc-53", cloud_identity:{node:"drained", node_uid:"u-drained", provider_id:"p-drained", instance_id:"i-drained", boot_id:"b-drained"}, successor:{outcome:"replaced"}},
	{id:"inc-54", cloud_identity:{node:"resized", node_uid:"u-resized", provider_id:"p-resized", instance_id:"i-resized", boot_id:"b-resized"}, remove_first:{instance:"i-resized", outcome:"restored"}},
	{id:"inc-55", remove_first:{version:1, outcome:"restored", delete_target:{node:"restored", node_uid:"u-restored", provider_id:"p-restored", instance_id:"i-restored", boot_id:"b-restored"}}}]' >"$INCIDENT_LIST"
jq -n '{items: ([["gone","u-gone","b-gone"], ["rejoined","u-new","b-rejoined"], ["rebooted","u-rebooted","b-new"], ["drained","u-drained","b-drained"],
	["resized","u-resized","b-resized"], ["restored","u-restored","b-restored"]] | map({metadata:{name:.[0], uid:.[1], annotations:{"kubeneuron.io/cordon-owners":"incident",
	"kubeneuron.io/cordon-reason":"private-note","kubeneuron.io/cordon-restore":"","kubeneuron.io/cordon-held":"true",
	"kubeneuron.io/cordon-held-owners":(["incident"]|tojson),"kubeneuron.io/degraded-owners":(["incident"]|tojson),
	"kubeneuron.io/cordon-unknown-owners":(["legacy-reason:private-note"]|tojson),"kubeneuron.io/cordon-unknown-pending":({"legacy-reason:private-note":"private-token"}|tojson),
	"kubeneuron.io/degraded-unknown":"true","kubeneuron.io/degraded-unknown-pending":"private-token"}},
	spec:{unschedulable:true, providerID:("p-" + .[0]), taints:[{key:"kubeneuron.io/degraded", effect:"NoSchedule"}]}, status:{nodeInfo:{bootID:.[2]}}}))}' >"$tmp/replaced-nodes"
NODE_LIST="$tmp/replaced-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/replaced"
if grep -Eq 'kubeneuron.io/(cordon|degraded)-' "$UNINSTALL_MUTATIONS"; then exit 1; fi
grep -Fq 'replacement deleted their machines, so their Nodes should disappear on their own: gone (incident inc-50), drained (incident inc-53), resized (incident inc-54). If one of them stays, check its machine with your cloud provider before returning it to service.' "$tmp/replaced"
hold_commands() {
	grep -E '^kubectl (uncordon |taint nodes |annotate node .* kubeneuron.io/(cordon|degraded)-)' "$1"
}
if grep -Eq 'private-note|private-token' "$tmp/replaced"; then exit 1; fi
warning='Wait until the last KubeNeuron installation is gone, and check each node before returning it to service. Run only the commands for a cordon or taint you decide to remove, together with the annotation commands directly below it.'
grep -Fq "$warning" "$tmp/replaced"
for node in rejoined rebooted restored; do
	cat <<COMMANDS
kubectl uncordon $node
kubectl annotate node $node kubeneuron.io/cordon-owners-
kubectl annotate node $node kubeneuron.io/cordon-reason-
kubectl annotate node $node kubeneuron.io/cordon-restore-
kubectl annotate node $node kubeneuron.io/cordon-held-
kubectl annotate node $node kubeneuron.io/cordon-held-owners-
kubectl annotate node $node kubeneuron.io/cordon-unknown-owners-
kubectl annotate node $node kubeneuron.io/cordon-unknown-pending-
kubectl taint nodes $node kubeneuron.io/degraded-
kubectl annotate node $node kubeneuron.io/degraded-owners-
kubectl annotate node $node kubeneuron.io/degraded-unknown-
kubectl annotate node $node kubeneuron.io/degraded-unknown-pending-
COMMANDS
done >"$tmp/expected-holds"
hold_commands "$tmp/replaced" >"$tmp/holds"
diff -u "$tmp/expected-holds" "$tmp/holds"
# Resuming the uninstall with another installation still there. Each command
# stays with its own hold, even if marks for the other one remain.
jq '.items |= map(select(.metadata.name == "rejoined" or .metadata.name == "restored") |
	if .metadata.name == "rejoined" then del(.spec.taints) |
		.metadata.annotations |= with_entries(select(.key | startswith("kubeneuron.io/cordon-") | not)) |
		.metadata.annotations["kubeneuron.io/cordon-reason"] = "private-note"
	else del(.spec.unschedulable, .metadata.annotations["kubeneuron.io/degraded-unknown"]) end)' "$tmp/replaced-nodes" >"$tmp/mixed-nodes"
ROOT_GONE=1 REMAINING_ROOTS=kubeneuron/other NODE_LIST="$tmp/mixed-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/mixed"
grep -Fq "$warning" "$tmp/mixed"
[[ $(hold_commands "$tmp/mixed") == "kubectl uncordon rejoined
kubectl annotate node rejoined kubeneuron.io/cordon-reason-
kubectl taint nodes restored kubeneuron.io/degraded-
kubectl annotate node restored kubeneuron.io/degraded-owners-
kubectl annotate node restored kubeneuron.io/degraded-unknown-pending-" ]]
if grep -Eq 'kubeneuron.io/(cordon|degraded)-' "$UNINSTALL_MUTATIONS"; then exit 1; fi
# A replacement left to the operator is not one that deleted its machine: the
# uninstall stops for it, and past the check it names the incident and prints
# the commands for the Node.
jq '. + [{id:"inc-56", cloud_identity:{node:"detached", node_uid:"u-detached", provider_id:"p-detached", instance_id:"i-detached", boot_id:"b-detached"}, successor:{pool:"gpu", outcome:"needs-operator"}}]' "$INCIDENT_LIST" >"$tmp/detached-incidents"
jq '.items += [.items[] | select(.metadata.name == "drained") | .metadata.name = "detached" | .metadata.uid = "u-detached" | .spec.providerID = "p-detached" | .status.nodeInfo.bootID = "b-detached"]' "$tmp/replaced-nodes" >"$tmp/detached-nodes"
if INCIDENT_LIST="$tmp/detached-incidents" NODE_LIST="$tmp/detached-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/detached" 2>&1; then exit 1; fi
grep -Fq 'waiting for the operator: inc-56.' "$tmp/detached"
INCIDENT_LIST="$tmp/detached-incidents" NODE_LIST="$tmp/detached-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/detached" 2>"$tmp/detached.err"
grep -Fq 'waiting for the operator: inc-56 (add-first, pool gpu).' "$tmp/detached.err"
grep -Fq 'On AWS and GKE the old machine can also still exist and be billed when its group no longer lists it.' "$tmp/detached.err"
if grep -Fq 'After remove-first' "$tmp/detached.err"; then exit 1; fi
grep -Fq 'on their own: gone (incident inc-50), drained (incident inc-53), resized (incident inc-54). If' "$tmp/detached"
sed -n '/ rejoined/s/rejoined/detached/p' "$tmp/expected-holds" >"$tmp/expected-detached"
hold_commands "$tmp/detached" | grep ' detached' >"$tmp/last-hold"
diff -u "$tmp/expected-detached" "$tmp/last-hold"

# The runs below find no open incident.
echo '[]' >"$INCIDENT_LIST"

# Use the list only to find candidates. A handoff may be empty, appear
# before the first patch or arrive after a conflict. Never echo its value.
jq -n '{items: (["claimed","empty","late","taken","broken","changed","unread-retry","failed","twice","malformed","reused","deleting","gone","clear","ordinary","unarmed","last-claimed","moved","only-handoff","only-cordon","only-taint"] |
	map(. as $name | {metadata:{name:$name, annotations:{
		"karpenter.sh/do-not-disrupt":"true", "kubeneuron.io/cordon-owners":"incident", "kubeneuron.io/cordon-restore":""
	}},spec:{unschedulable:true, taints:[{key:"kubeneuron.io/degraded", effect:"NoSchedule"}]}} |
	if $name == "claimed" or $name == "unarmed" then .metadata.annotations["kubeneuron.io/cordon-handoff"] = "private-handoff"
	elif $name == "empty" then .metadata.annotations["kubeneuron.io/cordon-handoff"] = "" else . end |
	if $name == "unarmed" then del(.metadata.annotations["karpenter.sh/do-not-disrupt"]) else . end |
	if $name == "only-handoff" then .metadata.annotations = {"kubeneuron.io/cordon-handoff":""} | .spec = {}
	elif $name == "only-cordon" then .metadata.annotations = {"kubeneuron.io/cordon-owners":"incident"} | del(.spec.taints)
	elif $name == "only-taint" then .metadata.annotations = {} | del(.spec.unschedulable) else . end))}' >"$tmp/handoff-nodes"
handoff() {
	local node
	: >"$T/limits"
	: >"$UNINSTALL_MUTATIONS"
	ROOT_GONE=1 REMAINING_ROOTS=$1 CHANGED_RESTORE="" HANDOFF_TEST=1 NODE_LIST="$tmp/handoff-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/handoff" 2>&1
	if grep -Fq 'private-handoff' "$tmp/handoff"; then exit 1; fi
	sed -n 's/^.*==>[^ ]* Node /Node /p' "$tmp/handoff" >"$tmp/warnings"
	for node in claimed empty late unarmed only-handoff "${@:2}"; do
		[[ $(grep -Fxc "Node $node has a kubeneuron.io/cordon-handoff annotation. This uninstall prints no commands to remove karpenter.sh/do-not-disrupt, a cordon or a taint from it. Check with whoever set the hand-off annotation before you change the node." "$tmp/warnings") == 1 ]]
	done
	for node in failed twice malformed reused deleting gone; do
		[[ $(grep -Fxc "Node $node could not be verified (for example the read failed, or the node was replaced or is being deleted). This uninstall makes no further attempt to remove karpenter.sh/do-not-disrupt from it and prints no commands to remove that annotation, a cordon or a taint from it. If the node has a kubeneuron.io/cordon-handoff annotation, check with whoever set it before you change the node." "$tmp/warnings") == 1 ]]
	done
}
handoff "" last-claimed
heading="These nodes still have a KubeNeuron cordon or taint"
grep -Fq "$heading" "$tmp/handoff"
if grep -Fxq stale "$UNINSTALL_MUTATIONS"; then exit 1; fi
grep -Fq 'Node taken has a kubeneuron.io/cordon-handoff annotation' "$tmp/handoff"
grep -Fq 'Node broken could not be verified' "$tmp/handoff"
[[ $(grep '^patch node ' "$UNINSTALL_MUTATIONS" | cut -d' ' -f3) == $'changed\nunread-retry\nordinary\nlast-claimed\nlast-claimed\nmoved' ]]
# A Node that changed after the first read is inspected again before the patch.
[[ $(grep -Fc 'get node moved -o json' "$T/limits") == 4 ]]
grep -Fq 'patch node ordinary --type=merge -p {"metadata":{"resourceVersion":"2","annotations":{"karpenter.sh/do-not-disrupt":null}}}' "$UNINSTALL_MUTATIONS"
grep -Fq 'Removed the KubeNeuron Karpenter annotation on ordinary.' "$tmp/handoff"
grep -Fq 'Node unread-retry could not be verified' "$tmp/handoff"
grep -Fq 'Node changed has a kubeneuron.io/cordon-handoff annotation' "$tmp/handoff"
[[ $(grep -E 'kubectl (annotate node|uncordon|taint nodes) ' "$tmp/handoff") == "kubectl uncordon ordinary
kubectl annotate node ordinary kubeneuron.io/cordon-owners-
kubectl annotate node ordinary kubeneuron.io/cordon-restore-
kubectl taint nodes ordinary kubeneuron.io/degraded-
kubectl uncordon moved
kubectl annotate node moved kubeneuron.io/cordon-owners-
kubectl annotate node moved kubeneuron.io/cordon-restore-
kubectl taint nodes moved kubeneuron.io/degraded-
kubectl uncordon only-cordon
kubectl annotate node only-cordon kubeneuron.io/cordon-owners-
kubectl taint nodes only-taint kubeneuron.io/degraded-" ]]
handoff "other"
if grep -q '^patch node ' "$UNINSTALL_MUTATIONS" || grep -Eq 'kubectl (annotate node|uncordon|taint nodes) (claimed|empty|late|unarmed)' "$tmp/handoff"; then exit 1; fi
grep -Fxq 'kubectl uncordon ordinary' "$tmp/handoff"
# No release heading when every node is under review.
jq '.items |= map(select(.metadata.name == "empty" or .metadata.name == "failed"))' "$tmp/handoff-nodes" >"$tmp/review-nodes"
ROOT_GONE=1 HANDOFF_TEST=1 NODE_LIST="$tmp/review-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/review"
grep -Fq 'Node empty has a kubeneuron.io/cordon-handoff annotation' "$tmp/review"
grep -Fq 'Node failed could not be verified' "$tmp/review"
if grep -Fq "$heading" "$tmp/review" || grep -Eq 'kubectl (annotate node|uncordon|taint nodes) ' "$tmp/review"; then exit 1; fi

export NODE_LIST="$tmp/nodes"
jq -n '{items: (["ours", "prior", "unknown", "changed"] | map(. as $name |
	{metadata: {name: $name, resourceVersion: "1", annotations: ({
		"karpenter.sh/do-not-disrupt":"true", "kubeneuron.io/cordon-reason":"incident"
	} + (if $name == "unknown" then {} else {"kubeneuron.io/cordon-restore":
		(if $name == "prior" then "do-not-disrupt" else "" end)} end))}}))}' >"$NODE_LIST"
: >"$UNINSTALL_MUTATIONS"
ROOT_GONE=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall >"$tmp/pins"
[[ $(grep -c '^patch node ' "$UNINSTALL_MUTATIONS") == 2 ]]
grep -Fq 'patch node ours --type=merge -p {"metadata":{"resourceVersion":"1","annotations":{"karpenter.sh/do-not-disrupt":null}}}' "$UNINSTALL_MUTATIONS"
grep -Fq 'patch node changed ' "$UNINSTALL_MUTATIONS"
grep -Fq 'kubectl annotate node unknown karpenter.sh/do-not-disrupt-' "$tmp/pins"

# Another installation can come while the uninstall runs, and what a Node
# carries can then be its own: from there on nothing is changed. The same goes
# for a list of the installations that cannot be read.
joins() {
	: >"$UNINSTALL_MUTATIONS"
	rm -f "$UNINSTALL_MUTATIONS.installations"
	JOINS_AT=$1 JOINS_UNREAD=$2 CHANGED_RESTORE="" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check "${@:3}" >"$tmp/joins"
}
for unread in "" 1; do
	joins "" "$unread"
	[[ $(grep -c '^patch node ' "$UNINSTALL_MUTATIONS") == 3 && $(grep -c '^patch node changed ' "$UNINSTALL_MUTATIONS") == 2 ]]
	joins 2 "$unread"
	if grep -q '^patch node ' "$UNINSTALL_MUTATIONS" || grep -Fq 'Karpenter annotation' "$tmp/joins"; then exit 1; fi
	joins 3 "$unread"
	if grep -q '^patch node ' "$UNINSTALL_MUTATIONS"; then exit 1; fi
	[[ $(grep -c 'kubectl annotate node [a-z]* karpenter.sh/do-not-disrupt-' "$tmp/joins") == 3 ]]
	if grep -Fq 'annotate node prior' "$tmp/joins"; then exit 1; fi
	joins 5 "$unread"
	[[ $(grep '^patch node ' "$UNINSTALL_MUTATIONS" | cut -d' ' -f3 | tr '\n' ' ') == "ours changed " ]]
	grep -Fq 'kubectl annotate node changed karpenter.sh/do-not-disrupt-' "$tmp/joins"
done
jq -n '{items: (["quiet", "changed"] | map({metadata: {name: ., resourceVersion: "1",
	labels: {"nvidia.com/gpu.deploy.dcgm":"false"}, annotations: {"kubeneuron.io/quiesced-accelerator-stack":"dcgm"}}}))}' >"$tmp/quiesced-nodes"
gpu_labels_left() { grep -c 'NVIDIA GPU Operator labels were left in place on .* because another KubeNeuron installation may still be using them.' "$tmp/joins"; }
for unread in "" 1; do
	NODE_LIST="$tmp/quiesced-nodes" joins "" "$unread"
	[[ $(grep -c '^patch node ' "$UNINSTALL_MUTATIONS") == 3 && $(gpu_labels_left) == 0 ]]
	NODE_LIST="$tmp/quiesced-nodes" joins 2 "$unread"
	if grep -q '^patch node ' "$UNINSTALL_MUTATIONS"; then exit 1; fi
	[[ $(gpu_labels_left) == 2 ]]
	NODE_LIST="$tmp/quiesced-nodes" joins 4 "$unread"
	[[ $(grep '^patch node ' "$UNINSTALL_MUTATIONS" | cut -d' ' -f3 | tr '\n' ' ') == "quiet changed " && $(gpu_labels_left) == 1 ]]
	grep -Fq 'left in place on changed because' "$tmp/joins"
done

export CLEANUP_DIR="$tmp/cleanup-pods"
mkdir "$CLEANUP_DIR"
# ready and busy carry this installation's agent data mark; left carries the
# mark of an installation removed earlier and has no agent Pod; foreign and
# cpu carry neither, and cpu has no gpu label.
jq -n '{items:(["ready","busy","timeout","foreign","cpu","left"] | map({metadata:{name:.,
	labels:(if . == "cpu" then {} else {gpu:"true"} end),
	annotations:({"example.com/keep":"x"} + (if . == "ready" or . == "busy" then {"kubeneuron.io/agent-data-uid-1":"true"}
		elif . == "left" then {"kubeneuron.io/agent-data-uid-0":"true"} else {} end))}}))}' >"$NODE_LIST"
: >"$UNINSTALL_MUTATIONS"
status=0
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/cleanup-output" || status=$?
[[ $status == 4 ]]
grep -Fq 'Agent data in /var/lib/kube-neuron will be emptied on these nodes: busy, left, ready, timeout.' "$tmp/cleanup-output"
grep -Fq 'Emptied /var/lib/kube-neuron on 2 nodes.' "$tmp/cleanup-output"
grep -Fq 'was not confirmed on: busy, timeout.' "$tmp/cleanup-output"
[[ ! -e $CLEANUP_DIR/busy.json && ! -e $CLEANUP_DIR/foreign.json && ! -e $CLEANUP_DIR/cpu.json ]]
for node in ready timeout left; do
	jq -e '.spec | .automountServiceAccountToken == false and
		.volumes == [{name:"state",hostPath:{path:"/var/lib/kube-neuron",type:"Directory"}}] and
		(.containers | length == 1) and
		(.containers[0] | .image == "kubeneuron-agent:test" and .args == ["--clean-agent-data"] and
			.securityContext.capabilities.drop == ["ALL"])' "$CLEANUP_DIR/$node.json" >/dev/null
done
# The mark goes from the nodes emptied only; the one on busy stays with its
# command, and timeout has none to keep.
[[ $(grep '^annotate node ' "$UNINSTALL_MUTATIONS") == "annotate node ready kubeneuron.io/agent-data-uid-1-
annotate node left kubeneuron.io/agent-data-uid-0-" ]]
[[ $(grep '^kubectl annotate node ' "$tmp/cleanup-output") == "kubectl annotate node busy kubeneuron.io/agent-data-uid-1-" ]]
grep -Fq 'The agent data mark was kept on each node this run did not empty.' "$tmp/cleanup-output"
if grep -Fq 'Could not remove the agent data mark' "$tmp/cleanup-output"; then exit 1; fi
# With no node selector every node is the agent's.
grep -Fq "It is not known whether the agent ran on these nodes: they have neither an agent Pod nor the agent data mark, and the agent's node selector and tolerations match them now, so /var/lib/kube-neuron was not emptied on them: foreign, cpu." "$tmp/cleanup-output"
grep -Fq "or only under a controller of an earlier version, and that the agent's node selector or tolerations no longer match, such as a node tainted later, is not named here." "$tmp/cleanup-output"

# Another installation comes, or cannot be ruled out, before the first node is
# emptied and between two of them: no node is emptied from there on.
for unread in "" 1; do
	rm -f "$CLEANUP_DIR"/*.json
	joins 3 "$unread" --delete-data --yes
	grep -Fq 'Agent data in /var/lib/kube-neuron was retained because another KubeNeuron installation may use the same directory.' "$tmp/joins"
	if [[ -n $(find "$CLEANUP_DIR" -name '*.json') ]] || grep -q '^annotate node ' "$UNINSTALL_MUTATIONS"; then exit 1; fi
	status=0
	joins 5 "$unread" --delete-data --yes || status=$?
	[[ $status == 4 && $(cd "$CLEANUP_DIR" && echo *.json) == left.json ]]
	grep -Fq 'Emptied /var/lib/kube-neuron on 1 node.' "$tmp/joins"
	grep -Fq 'was not confirmed on: busy, ready, timeout.' "$tmp/joins"
	[[ $(grep '^annotate node ' "$UNINSTALL_MUTATIONS") == "annotate node left kubeneuron.io/agent-data-uid-0-" ]]
done

# Only the nodes the agent's node selector takes are not known.
rm "$CLEANUP_DIR"/*.json
status=0
AGENT_SELECTOR='{"gpu":"true"}' PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/selected" || status=$?
[[ $status == 4 ]]
grep -Fq 'so /var/lib/kube-neuron was not emptied on them: foreign.' "$tmp/selected"

# A NoSchedule or NoExecute taint the agent does not tolerate takes a node
# without a mark off the list; a cordoned node stays on it, and a marked node
# is emptied whatever its taints.
rm "$CLEANUP_DIR"/*.json
jq '.items |= map(if .metadata.name == "foreign" or .metadata.name == "ready" then
		.spec.taints = [{key:"dedicated", value:"db", effect:"NoSchedule"}, {key:"spot", effect:"PreferNoSchedule"}]
	elif .metadata.name == "cpu" then .spec.taints = [{key:"node.kubernetes.io/unschedulable", effect:"NoSchedule"}]
	else . end)' "$NODE_LIST" >"$tmp/tainted-nodes"
status=0
NODE_LIST="$tmp/tainted-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/tainted" || status=$?
[[ $status == 4 ]]
grep -Fq 'so /var/lib/kube-neuron was not emptied on them: cpu.' "$tmp/tainted"
[[ -e $CLEANUP_DIR/ready.json ]]
rm "$CLEANUP_DIR"/*.json
status=0
AGENT_TOLERATIONS='[{"key":"dedicated","operator":"Equal","value":"db","effect":"NoSchedule"}]' NODE_LIST="$tmp/tainted-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/tolerated" || status=$?
[[ $status == 4 ]]
grep -Fq 'so /var/lib/kube-neuron was not emptied on them: foreign, cpu.' "$tmp/tolerated"
status=0
AGENT_TOLERATIONS='[{"key":"dedicated","operator":"Equal","value":"web"}]' NODE_LIST="$tmp/tainted-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/other-value" || status=$?
[[ $status == 4 ]]
grep -Fq 'so /var/lib/kube-neuron was not emptied on them: cpu.' "$tmp/other-value"
status=0
AGENT_TOLERATIONS='[{"key":"dedicated","operator":"Exists","effect":"NoExecute"}]' NODE_LIST="$tmp/tainted-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/other-effect" || status=$?
[[ $status == 4 ]]
grep -Fq 'so /var/lib/kube-neuron was not emptied on them: cpu.' "$tmp/other-effect"

# A failed cleanup Pod on a node without a mark is the only one left: still 4.
rm "$CLEANUP_DIR"/*.json
jq '.items |= map(.metadata.annotations = {})' "$NODE_LIST" >"$tmp/unmarked-nodes"
status=0
NODE_LIST="$tmp/unmarked-nodes" PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/unmarked" || status=$?
[[ $status == 4 ]]
grep -Fq 'was not confirmed on: busy, timeout.' "$tmp/unmarked"
if grep -q 'annotate node' "$tmp/unmarked"; then exit 1; fi

# Without --delete-data, or with another installation left, the marks stay
# and the run ends with 0.
: >"$UNINSTALL_MUTATIONS"
PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --skip-open-incident-check >"$tmp/kept"
ROOT_GONE=1 REMAINING_ROOTS=kubeneuron/other PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/shared-marks"
if grep -q '^annotate node ' "$UNINSTALL_MUTATIONS"; then exit 1; fi
if grep -q 'annotate node\|is not named here' "$tmp/kept" "$tmp/shared-marks"; then exit 1; fi

# Once the installation is gone, the marked nodes are named as not emptied.
status=0
ROOT_GONE=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/retry" || status=$?
[[ $status == 4 ]]
grep -Fq 'The installation was already removed before this run, so this run did not empty /var/lib/kube-neuron. These nodes carry the mark of a KubeNeuron agent that ran there, which the uninstall removes only from a node it emptied: ready, busy, left. On each of them, after verifying no installation uses the directory, run: sudo rm -rf -- /var/lib/kube-neuron' "$tmp/retry"
[[ $(grep '^kubectl annotate node ' "$tmp/retry") == "kubectl annotate node ready kubeneuron.io/agent-data-uid-1-
kubectl annotate node busy kubeneuron.io/agent-data-uid-1-
kubectl annotate node left kubeneuron.io/agent-data-uid-0-" ]]
grep -Fq "is not named here: the agent's node selector could not be read." "$tmp/retry"
if grep -Fq 'Emptied /var/lib/kube-neuron' "$tmp/retry"; then exit 1; fi
if grep -q '^annotate node ' "$UNINSTALL_MUTATIONS"; then exit 1; fi
NODE_LIST="$tmp/unmarked-nodes" ROOT_GONE=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes >"$tmp/retry"
grep -Fq 'this run does not know the nodes where its agent ran' "$tmp/retry"
grep -Fq 'run: sudo rm -rf -- /var/lib/kube-neuron' "$tmp/retry"

# A node list that cannot be read stops the uninstall before it removes anything.
: >"$UNINSTALL_MUTATIONS"
status=0
FAIL_AT=node-list-first PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >/dev/null 2>"$tmp/first.err" || status=$?
[[ $status == 1 ]]
grep -Fq 'could not read the node list to find the nodes where this installation' "$tmp/first.err"
[[ ! -s $UNINSTALL_MUTATIONS ]]

status=0
FAIL_AT=node-list PATH="$tmp/bin:$PATH" bash deploy/install.sh --uninstall --delete-data --yes --skip-open-incident-check >"$tmp/interrupted.out" 2>"$tmp/interrupted.err" || status=$?
[[ $status == 17 ]]
grep -Fq 'Agent data in /var/lib/kube-neuron will be emptied on these nodes: busy, left, ready, timeout. Keep this list:' "$tmp/interrupted.out"
grep -Fq 'while reading the node list' "$tmp/interrupted.err"
grep -Fq 'not confirmed on: busy, left, ready, timeout.' "$tmp/interrupted.err"
grep -Fq 'Keep this list. A new run of the uninstall empties these nodes only while the installation still exists and is not being deleted. Once the installation is gone, no run empties them: after verifying no installation uses the directory, run on each of these nodes: sudo rm -rf -- /var/lib/kube-neuron' "$tmp/interrupted.err"

# The operator's namespaces: install.sh merges what the operator had, the
# manifest's, --namespace, the namespace of every KubeNeuron and where
# dcgm-exporter runs, makes the RoleBindings, and sets both flags in one
# patch. A re-run with the same namespaces sets the same values.
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
s=$NS_STATE
# refused READ: the read fails as the API server's refusal does while the
# file refuse-READ exists.
refused() {
	[[ ! -e $s/refuse-$1 ]] || { echo "Error from server (Forbidden): $1" >&2; exit 1; }
}
case " $* " in
" version ") ;;
" get crd/"*".kubeneuron.io "*) echo True ;;
" get --raw=/version ") printf '{"gitVersion":"%s"}\n' "${SERVER_VERSION:-v1.33.0}" ;;
*" get crd kubeneurons.kubeneuron.io "*) echo kubeneurons.kubeneuron.io/v1 ;;
*"{.spec.controller.allowGPUNodes}"*) ;;
" get nodes -o name "|" get nodes -l "*) echo node/system ;;
# The operator has its affinity.
" -n kube-neuron get deployment kubeneuron-operator -o json ")
	args=$s/previous-args
	[[ ! -e $s/applied ]] || args=$s/manifest-args
	deployment kubeneuron-operator kube-neuron '.spec.template.spec |= (.affinity.nodeAffinity = {} |
		.containers[0].args = ($args | rtrimstr("\n") | split("\n")))' --rawfile args "$args" ;;
*" get deployment kubeneuron-operator "*'range $i,$c'*) echo 0 ;;
*" apply -f - "*|*" create --save-config -f - "*)
	object=$(cat)
	if [[ $object == *"kind: ValidatingAdmissionPolicy"* ]]; then
		refused policy
		printf '%s\n' "$object" >"$s/policy"
	else
		printf '%s\n' "$object" >>"$s/rolebindings"
	fi ;;
*" apply -f "*) touch "$s/applied" ;;
" get namespace "*)
	grep -Fxq -- "$3" "$s/namespaces" || not_found namespaces "$3"
	object "$3" "" ;;
" create namespace "*) echo "$3" >>"$s/namespaces" ;;
" wait "*) ;;
" get kubeneuron kubeneuron -o json ") root '.spec.namespace = $own' --rawfile own "$s/own-namespace" ;;
# While empty-namespaces exists the list holds what that file has.
" get namespaces -o json ")
	refused namespaces
	listed=$s/namespaces
	[[ ! -e $s/empty-namespaces ]] || listed=$s/empty-namespaces
	while IFS= read -r name; do object "$name" ""; done <"$listed" | list ;;
# The installation this run updates, in the run's own namespace.
" get kubeneuron kubeneuron --ignore-not-found -o jsonpath={.spec.namespace} ") cat "$s/own-namespace" ;;
# Every KubeNeuron, a line of the three cr-* files each. The first read, for
# the GPU nodes, is before the operator is applied; the next three are for
# the namespaces, the Service names and the Services' namespaces.
" get kubeneurons -o json ")
	if [[ -e $s/applied ]]; then
		echo read >>"$s/cr-reads"
		case $(wc -l <"$s/cr-reads" | tr -d ' ') in
		1) refused cr-namespaces ;;
		2) refused cr-services ;;
		3) refused cr-dcgm-namespaces ;;
		esac
	fi
	number=0
	paste -d '|' "$s/cr-namespaces" "$s/cr-services" "$s/cr-dcgm-namespaces" | while IFS='|' read -r namespace service dcgm; do
		number=$((number + 1))
		object "installation-$number" "" '(if $own == "" then . else .spec.namespace = $own end) |
			(if $service == "" then . else .spec.observability.collector.dcgmExporter.serviceName = $service end) |
			if $dcgm == "" then . else .spec.observability.collector.dcgmExporter.namespace = $dcgm end' \
			--arg own "$namespace" --arg service "$service" --arg dcgm "$dcgm"
	done | list ;;
" get services --all-namespaces --field-selector "*)
	service=${5#metadata.name=}
	refused "services-$service"
	if [[ -e $s/services-$service ]]; then
		while IFS= read -r namespace; do object "$service" "$namespace"; done <"$s/services-$service"
	fi | list ;;
*" create rolebinding "*) printf '%s %s\n' "$2" "$5" ;;
" label --local "*) cat ;;
*" patch deployment kubeneuron-operator "*) printf '%s\n' "${*: -1}" >>"$s/patches" ;;
*" rollout status "*) ;;
*" get secret "*) exit 3 ;;
" get storageclasses "*) cluster_answer "$@" ;;
*) echo "unexpected: kubectl $*" >&2; exit 9 ;;
esac
MOCK
export NS_STATE="$tmp/namespaces-state"
manifest_args=$'--health-probe-bind-address=:8081\n--installation-namespaces=kube-neuron\n--dcgm-exporter-namespaces=gpu-operator'
# install_with PREVIOUS_ARGS [install.sh flags]: the patch, then the
# RoleBindings, as "namespace name" lines.
install_with() {
	local previous=$1
	shift
	rm -f "$NS_STATE/applied" "$NS_STATE/patches" "$NS_STATE/rolebindings" "$NS_STATE/policy" "$NS_STATE/cr-reads"
	printf '%s\n' "$previous" >"$NS_STATE/previous-args"
	printf '%s' "${2:-kube-neuron}" >"$NS_STATE/own-namespace" # $1 is --namespace, if given
	if PATH="$tmp/bin:$PATH" bash deploy/install.sh --manifest "$tmp/manifest.yaml" "$@" >"$tmp/install.out" 2>"$tmp/install.err"; then
		echo "the installer went on past the secrets the mock refuses" >&2
		exit 1
	fi
	if grep -F 'unexpected: kubectl' "$tmp/install.err" >&2; then exit 1; fi
	cat "$NS_STATE/patches" 2>/dev/null || true
	LC_ALL=C sort "$NS_STATE/rolebindings" 2>/dev/null || true
}
mkdir "$NS_STATE"
printf '%s\n' "$manifest_args" >"$NS_STATE/manifest-args"
printf '%s\n' default gpu-operator kube-neuron kube-system monitoring research >"$NS_STATE/namespaces"
printf '%s\n' kube-neuron research >"$NS_STATE/cr-namespaces"
printf '%s\n' "" custom-dcgm >"$NS_STATE/cr-services"
printf '%s\n' "" not-yet >"$NS_STATE/cr-dcgm-namespaces"
echo gpu-operator >"$NS_STATE/services-nvidia-dcgm-exporter"
echo monitoring >"$NS_STATE/services-custom-dcgm"

# An upgrade from an operator that worked in every namespace, with an
# installation in research, and a new one in training.
rc2_args=$'--health-probe-bind-address=:8081\n--leader-elect'
merged='[{"op":"test","path":"/spec/template/spec/containers/0/name","value":"operator"},'\
'{"op":"test","path":"/spec/template/spec/containers/0/args/1","value":"--installation-namespaces=kube-neuron"},'\
'{"op":"replace","path":"/spec/template/spec/containers/0/args/1","value":"--installation-namespaces=kube-neuron,research,training"},'\
'{"op":"test","path":"/spec/template/spec/containers/0/args/2","value":"--dcgm-exporter-namespaces=gpu-operator"},'\
'{"op":"replace","path":"/spec/template/spec/containers/0/args/2","value":"--dcgm-exporter-namespaces=gpu-operator,monitoring,not-yet"}]'
bindings=$'gpu-operator kubeneuron-operator-dcgm-exporter\nmonitoring kubeneuron-operator-dcgm-exporter\nresearch kubeneuron-operator-namespace\ntraining kubeneuron-operator-namespace'
diff -u <(printf '%s\n%s\n' "$merged" "$bindings") <(install_with "$rc2_args" --namespace training)
grep -Fq 'the operator manages installations in: kube-neuron, research, training' "$tmp/install.out"
grep -Fq 'it looks for dcgm-exporter in: gpu-operator, monitoring, not-yet' "$tmp/install.out"

# The re-run: the operator has the merged values, the manifest its own.
merged_args=$'--health-probe-bind-address=:8081\n--installation-namespaces=kube-neuron,research,training\n--dcgm-exporter-namespaces=gpu-operator,monitoring,not-yet'
diff -u <(printf '%s\n%s\n' "$merged" "$bindings") <(install_with "$merged_args" --namespace training)

# The policy on what the operator binds is applied as config/admission has it,
# except on Kubernetes 1.29, which does not serve the kind.
diff -u <(sed -n '/^apiVersion:/,$p' config/admission/operator_grants_policy.yaml) "$NS_STATE/policy"
grep -Fq 'ValidatingAdmissionPolicy kubeneuron-operator-grants' "$tmp/install.out"
SERVER_VERSION=v1.30.0-gke.100 install_with "$merged_args" >/dev/null
[[ -s $NS_STATE/policy ]] || { echo "no operator grants policy on Kubernetes 1.30" >&2; exit 1; }
diff -u <(printf '%s\n%s\n' "$merged" "$bindings") <(SERVER_VERSION=v1.29.9 install_with "$merged_args" --namespace training)
[[ ! -e $NS_STATE/policy ]] || { echo "the operator grants policy was applied on Kubernetes 1.29" >&2; exit 1; }
grep -Fq 'Kubernetes v1.29.9 has no ValidatingAdmissionPolicy' "$tmp/install.out"

# research was deleted with its installation: it is left out.
printf '%s\n' default gpu-operator kube-neuron kube-system monitoring training >"$NS_STATE/namespaces"
echo kube-neuron >"$NS_STATE/cr-namespaces"
got=$(install_with "$merged_args")
grep -Fq '"value":"--installation-namespaces=kube-neuron,training"' <<<"$got" || { echo "a deleted namespace was kept: $got" >&2; exit 1; }

# A read that fails stops the installer before the patch, with the line that
# names the right the step needs; a failed read of a KubeNeuron field or of a
# dcgm-exporter Service other than the last one checked does too.
refuse_and_expect() { # $1 = read the mock refuses, $2 = the installer's line
	touch "$NS_STATE/refuse-$1"
	got=$(install_with "$merged_args" --namespace training)
	rm "$NS_STATE/refuse-$1"
	[[ -z $got ]] || { echo "the installer went on after a failed read of $1: $got" >&2; exit 1; }
	if grep -F 'Error from server' "$tmp/install.err" >&2; then echo "kubectl's own error for $1 is printed" >&2; exit 1; fi
	grep -Fq "$2" "$tmp/install.err" || { echo "a failed read of $1 does not say: $2" >&2; cat "$tmp/install.err" >&2; exit 1; }
}
refuse_and_expect namespaces 'could not list the namespaces of the cluster. This step needs a kubectl account that may list namespaces'
# A list without the run's own namespace is not the list of a cluster: it must
# not take the other namespaces from the operator. It was read, so the line does
# not call it a failed read.
for listed in "" $'default\ngpu-operator'; do
	touch "$NS_STATE/empty-namespaces"
	[[ -z $listed ]] || printf '%s\n' "$listed" >"$NS_STATE/empty-namespaces"
	got=$(install_with "$merged_args" --namespace training)
	rm "$NS_STATE/empty-namespaces"
	[[ -z $got ]] || { echo "the installer went on with a namespace list without its own ($listed): $got" >&2; exit 1; }
	grep -Fxq "ERROR: Install stopped: the list of namespaces that kubectl returned does not contain training, the namespace of this installation, so this run did not use the list. This run does not undo the steps it had already done, and it did not run the steps after this one. Check with: kubectl get namespace training. If the namespace is there, run the same command again. If it is not, it was removed while this run was going; the same command creates it again." \
		<(sed $'s/\033\\[[0-9;]*m//g' "$tmp/install.err") ||
		{ echo "a namespace list without the installation's own ($listed) is not named" >&2; cat "$tmp/install.err" >&2; exit 1; }
	if grep -F 'could not list the namespaces' "$tmp/install.err" >&2; then echo "a namespace list that was read ($listed) is called a failed read" >&2; exit 1; fi
done
refuse_and_expect cr-namespaces 'could not read the namespaces of the KubeNeuron installations. This step needs a kubectl account that may list kubeneurons'
refuse_and_expect cr-services 'could not read the dcgm-exporter Service names of the KubeNeuron installations. This step needs a kubectl account that may list kubeneurons'
services_line='could not look for dcgm-exporter Services. This step needs a kubectl account that may list kubeneurons and may list services in all namespaces'
refuse_and_expect cr-dcgm-namespaces "$services_line"
refuse_and_expect services-custom-dcgm "$services_line"
refuse_and_expect services-nvidia-dcgm-exporter "$services_line"

# Without the policy on what the operator binds, the installer stops before it
# gives the operator its namespaces; the RoleBindings are made by then.
touch "$NS_STATE/refuse-policy"
got=$(install_with "$merged_args" --namespace training)
rm "$NS_STATE/refuse-policy"
[[ $got != *'"op"'* ]] || { echo "the operator was patched after its grants policy was refused: $got" >&2; exit 1; }
grep -Fq 'could not apply the ValidatingAdmissionPolicy kubeneuron-operator-grants. This step needs a kubectl account that may get, create and patch validatingadmissionpolicies' "$tmp/install.err" ||
	{ echo "a refused operator grants policy is not named" >&2; cat "$tmp/install.err" >&2; exit 1; }

# The manifest of an earlier release has neither flag: the arguments and the
# bindings are left as they are.
printf '%s\n' "$rc2_args" >"$NS_STATE/manifest-args"
got=$(install_with "$merged_args" --namespace training)
[[ -z $got ]] || { echo "an operator of an earlier release was changed: $got" >&2; exit 1; }
[[ ! -e $NS_STATE/policy ]] || { echo "an operator of an earlier release got the grants policy" >&2; exit 1; }
echo "install.sh operator namespaces: OK"
