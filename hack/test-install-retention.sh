#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Real-API installer lifecycle regression. Uses an already provisioned kind
# cluster/operator; called by kind-integration.sh with local candidate images.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
: "${KUBECONFIG:?isolated test kubeconfig required}"
: "${CONTROLLER_IMAGE:?candidate controller image required}"
: "${AGENT_IMAGE:?candidate agent image required}"
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
name=${INSTALL_TEST_NAME:-integration-retention}
namespace=$name
work=$(mktemp -d)
chmod 700 "$work"
pf_pid=''
cleanup() {
	[[ -z $pf_pid ]] || { kill "$pf_pid" 2>/dev/null || true; wait "$pf_pid" 2>/dev/null || true; }
	"$KUBECTL_BIN" delete kubeneuron "$name" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete gpuplaybooks,gpuremediationpolicies -l "kubeneuron.io/installation=$name" --ignore-not-found >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete gpuplaybook "$name-legacy" "$name-other" "$name-mislabeled" "$name-own" --ignore-not-found >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete namespace "$namespace" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	"$KUBECTL_BIN" delete clusterrolebinding,clusterrole "$name-controller" --ignore-not-found >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
# Installer deliberately uses the standard kubectl name (including curl|bash).
mkdir "$work/bin"
ln -s "$(command -v "$KUBECTL_BIN")" "$work/bin/kubectl"
export PATH="$work/bin:$PATH"
fail() { echo "installer retention FAIL: $*" >&2; exit 1; }
install() {
	# CRDs/operator are installed by the parent harness. Reapplying only its
	# namespace avoids replacing its candidate Deployment with a release tag.
	# There is no panel account unless panel_admin names one; install_trace
	# runs the installer under bash -x.
	bash ${install_trace:+-x} "$REPO_ROOT/deploy/install.sh" --name "$name" --namespace "$namespace" \
		--manifest "${installer_manifest:-$REPO_ROOT/config/default/namespace.yaml}" "$@" --admin "${panel_admin-}" \
		--controller-image "$CONTROLLER_IMAGE" --agent-image "$AGENT_IMAGE" >"$work/install.log" 2>&1 || {
		# Installer log contains generated credentials: do not print it.
		"$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.status.conditions}' >&2 || true
		fail "installation failed (credential-bearing log withheld)"
	}
}
uninstall() { bash "$REPO_ROOT/deploy/install.sh" --name "$name" --namespace "$namespace" --uninstall "$@"; }
connect_api() {
	if [[ -n $pf_pid ]]; then kill "$pf_pid" 2>/dev/null || true; wait "$pf_pid" 2>/dev/null || true; fi
	# The loop below can read the log before the port-forward has opened it, and
	# must not take the port of an earlier one.
	: >"$work/forward.log"
	"$KUBECTL_BIN" -n "$namespace" port-forward "service/$name-controller" :8080 >"$work/forward.log" 2>&1 & pf_pid=$!
	local deadline=$((SECONDS+60))
	port=''
	while ((SECONDS<deadline)); do
		port=$(sed -n 's/.*127.0.0.1:\([0-9]*\) -> 8080.*/\1/p' "$work/forward.log" | head -1)
		[[ -n $port ]] && break
		sleep 1
	done
	[[ -n $port ]] || fail "port-forward did not start"
	printf 'Authorization: Bearer %s\n' "$("$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" -o jsonpath='{.data.token}' | base64 --decode)" >"$work/header"
}
api() { curl --silent --show-error --fail --noproxy '*' --connect-timeout 5 --max-time 30 -H "@$work/header" "$@"; }
# Simulate the CRD left by a 0.x uninstall in this isolated kind cluster.
crd=kubeneurons.kubeneuron.io
"$KUBECTL_BIN" annotate crd "$crd" kubeneuron.io/release-line- >/dev/null
crd_revision=$("$KUBECTL_BIN" get crd "$crd" -o jsonpath='{.metadata.resourceVersion}')
deployment_generation() {
	"$KUBECTL_BIN" -n kube-neuron get deploy kubeneuron-operator -o jsonpath='{.metadata.generation}'
}
operator_before=$(deployment_generation)
if (install) >/dev/null 2>&1; then fail "installer accepted an unmarked CRD"; fi
grep -Fq 'Upgrading from 0.x releases is not supported. Uninstall the 0.x installation, then install v1.0.' "$work/install.log" || fail "missing 0.x diagnostic"
[[ $("$KUBECTL_BIN" get crd "$crd" -o jsonpath='{.metadata.resourceVersion}') == "$crd_revision" ]] || fail "installer modified the existing CRD"
[[ $(deployment_generation) == "$operator_before" ]] || fail "installer modified the operator"
"$KUBECTL_BIN" annotate crd "$crd" kubeneuron.io/release-line=v1 >/dev/null

# An interrupted first install can leave a user-edited pack object before the root exists.
"$KUBECTL_BIN" create -f - >/dev/null <<YAML
apiVersion: kubeneuron.io/v1alpha1
kind: GPURemediationPolicy
metadata:
  name: $name-cloud-xid-app
spec:
  kubeNeuronRef: $name
  priority: 891
  match: {class: xid-app}
  playbookRef: $name-observe
YAML
if (install) >/dev/null 2>&1; then
	fail "installer accepted an unlabelled recovery object"
fi
grep -Fq "Conflicting recovery object GPURemediationPolicy/$name-cloud-xid-app" "$work/install.log" || fail "missing ownership conflict diagnostic"
"$KUBECTL_BIN" label gpuremediationpolicy "$name-cloud-xid-app" kubeneuron.io/installed-by=install-sh "kubeneuron.io/installation=$name" kubeneuron.io/policy-pack=cloud >/dev/null
install --version v0.0.0-fixture
[[ $("$KUBECTL_BIN" get gpuremediationpolicy "$name-cloud-xid-app" -o jsonpath='{.spec.priority}') == 891 ]] || fail "resume overwrote the existing policy"
operator_args() {
	"$KUBECTL_BIN" -n kube-neuron get deployment kubeneuron-operator -o json |
		jq -r '.spec.template.spec.containers[] | select(.name == "operator") | .args[]'
}
# Run the four printed commands. Only the two candidate download URLs are
# redirected to a local release-shaped fixture; the CLI and API are real.
(
	fixture_version=v0.0.0-fixture
	platform=$(go env GOHOSTOS)-$(go env GOHOSTARCH)
	bundle=kubeneuronctl-$fixture_version-$platform
	mkdir -p "$work/release" "$work/clean-home" "$work/downloads"
	cp "$REPO_ROOT/bin/kubeneuronctl" "$work/release/$bundle"
	(
		cd "$work/release"
		tar -czf "$bundle.tar.gz" "$bundle" -C "$REPO_ROOT" NOTICE THIRD_PARTY_LICENSES LICENSE
		shasum -a 256 "$bundle.tar.gz" > "checksums-$fixture_version.txt"
	)
	printf 'Installer CLI check: serving candidate archive and checksums from local fixtures for %s\n' "$fixture_version"
	# Called by the printed download command sourced below.
	# shellcheck disable=SC2329
	curl() {
		if [[ $# == 2 && $1 == -fsSLO ]]; then
			case $2 in
			"https://github.com/kubeneuron/kubeneuron/releases/download/$fixture_version/$bundle.tar.gz"|"https://github.com/kubeneuron/kubeneuron/releases/download/$fixture_version/checksums-$fixture_version.txt")
				command curl "$1" "file://$work/release/${2##*/}"
				return ;;
			esac
			fail "unexpected release asset URL"
		fi
		command curl "$@"
	}
	printed() {
		awk -v prefix="  $1" 'index($0,prefix)==1 {print substr($0,3); n++} END {exit n!=1}' "$work/install.log"
	}
	printed 'cli_dir=' > "$work/download"
	# shellcheck disable=SC2016
	printed 'export PATH="$cli_dir:$PATH"' > "$work/path"
	# The steps come under their own heading, after a blank line.
	awk '/^Next steps$/ {found = 1; ok = previous == "" && n == 0; exit} {previous = $0} /^  (CLI downloads|In this terminal)/ {n++} END {exit !(found && ok)}' "$work/install.log" ||
		fail "steps without the Next steps heading"
	awk '/^  kubectl -n .* port-forward service\/.*-controller 8080:8080$/ {print substr($0,3); n++} END {exit n!=1}' "$work/install.log" > "$work/forward-command"
	printed 'KUBENEURONCTL_TOKEN=' > "$work/status-command"
	printed 'kubeneuronctl --server http://127.0.0.1:8080 remediate <node> ' > "$work/node-command"
	unset KUBENEURONCTL_TOKEN
	export HOME="$work/clean-home" TMPDIR="$work/downloads"
	cd "$HOME"
	# shellcheck disable=SC1091
	source "$work/download"
	# shellcheck disable=SC1091
	source "$work/path"
	bash "$work/forward-command" >"$work/forward-command.log" 2>&1 &
	forward_pid=$!
	trap 'kill "$forward_pid" 2>/dev/null || true; wait "$forward_pid" 2>/dev/null || true' EXIT
	for ((i=0; i<60; i++)); do
		grep -q 'Forwarding from 127.0.0.1:8080' "$work/forward-command.log" && break
		kill -0 "$forward_pid" || fail "printed port-forward failed"
		sleep 1
	done
	# shellcheck disable=SC1091
	source "$work/status-command" > "$work/first-status"
	grep -Fxq 'automation paused: false' "$work/first-status" || fail "unexpected first status"
	# Run the rest of the documented demo recipe using the same CLI.
	awk '/^<!-- first-run-recipe -->$/ {found=1; next} found && /^```sh$/ {copy=1; next} copy && /^```$/ {exit} copy {print}' \
		"$REPO_ROOT/docs/quickstart.md" >"$work/demo-recipe"
	# The recipe names the node in its first line and then runs the command
	# the installer printed for it; here the node is one of this cluster's.
	[[ $(sed -n 1p "$work/demo-recipe") == "node='<node>'" ]] || fail "Quickstart demo does not start with the node"
	# shellcheck disable=SC2016 # the recipe names the variable, not its value
	sed -n 2p "$work/demo-recipe" | cmp - <(sed 's/ <node> / "$node" /' "$work/node-command") ||
		fail "Quickstart demo differs from installer"
	node=$("$KUBECTL_BIN" get nodes -o jsonpath='{.items[0].metadata.name}')
	tail -n +2 "$work/demo-recipe" >"$work/show-demo"
	# shellcheck disable=SC1091
	source "$work/show-demo" >"$work/first-run.out"
)
cloud_args=$(operator_args)
if grep -Eq '^--allow-node-level-actions(=true)?$' <<<"$cloud_args"; then
	fail "fresh cloud install enabled node-level actions"
fi
claim_uid=$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.uid}')
retained_line="this installation uses the SQLite PVC $name-controller-state that an earlier uninstall retained"
if grep -Fq -e "$retained_line" -e "still paused" "$work/install.log"; then fail "a fresh install said it uses a retained claim"; fi
token_versions() { "$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" "$name-webhook-token" -o jsonpath='{.items[*].metadata.resourceVersion}'; }
tokens=$(token_versions)
# The Secrets the installer creates carry its labels: an uninstall deletes
# only those.
secret_labels() { "$KUBECTL_BIN" -n "$namespace" get secret "$@" -o jsonpath='{range .items[*]}{.metadata.labels.kubeneuron\.io/installed-by}/{.metadata.labels.kubeneuron\.io/installation} {end}'; }
[[ $(secret_labels "$name-operator-api-token" "$name-webhook-token") == "install-sh/$name install-sh/$name " ]] ||
	fail "the installer created a token Secret without its labels"
secret_uid() { "$KUBECTL_BIN" -n "$namespace" get secret "$1" --ignore-not-found -o jsonpath='{.metadata.uid}'; }
# The installer writes the Managed stack; the operator makes the metrics
# store's claim, which outlives the installation.
[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.observability.store.mode}') == Managed ]] || fail "installer did not write a Managed store"
"$KUBECTL_BIN" -n "$namespace" wait --for=create "pvc/$name-metrics-store" --timeout=120s >/dev/null || fail "operator made no metrics store claim"
metrics_uid=$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-metrics-store" -o jsonpath='{.metadata.uid}')
# Another installation's store in the same namespace: never touched.
"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $name-b-metrics-store
  namespace: $namespace
  labels:
    app.kubernetes.io/name: kube-neuron
    app.kubernetes.io/instance: $name-b
    app.kubernetes.io/component: metrics-store
    app.kubernetes.io/managed-by: kubeneuron-operator
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Gi}}
YAML
other_metrics_uid=$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-b-metrics-store" -o jsonpath='{.metadata.uid}')
# An earlier operator bound the controller with the cluster role binding
# <name>-controller, which the installation owns: the operator says so in
# LegacyControllerRole, and a re-run deletes the binding once the controller
# is bound to the cluster roles of the install manifest. The cluster role of
# that name here is not the installation's, so the re-run keeps it.
root_uid=$("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.metadata.uid}')
"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: $name-controller
rules:
  - {apiGroups: [""], resources: [nodes], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: $name-controller
  ownerReferences: [{apiVersion: kubeneuron.io/v1alpha1, kind: KubeNeuron, name: $name, uid: $root_uid, controller: true, blockOwnerDeletion: true}]
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: $name-controller}
subjects: [{kind: ServiceAccount, name: $name-controller, namespace: $namespace}]
YAML
legacy_reason() { # waits, for at most 90 s, until LegacyControllerRole has reason $1, or none for ''
	local deadline=$((SECONDS + 90)) got=''
	while ((SECONDS < deadline)); do
		# Any change of the root makes the operator reconcile it.
		"$KUBECTL_BIN" annotate kubeneuron "$name" --overwrite "kind-test/reconcile=$SECONDS" >/dev/null
		got=$("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.status.conditions[?(@.type=="LegacyControllerRole")].reason}')
		[[ $got == "$1" ]] && return 0
		sleep 5
	done
	fail "LegacyControllerRole reason is '$got', want '$1'"
}
legacy_reason EarlierReleaseBinding
install
[[ -z $("$KUBECTL_BIN" get clusterrolebinding "$name-controller" --ignore-not-found -o name) ]] ||
	fail "a re-run kept the cluster role binding $name-controller of an earlier operator"
grep -Fq " deleted clusterrolebinding/$name-controller, which an earlier release of the operator made for the controller" "$work/install.log" ||
	fail "the installer did not say what it deleted"
[[ -n $("$KUBECTL_BIN" get clusterrole "$name-controller" --ignore-not-found -o name) ]] ||
	fail "a re-run deleted a cluster role that is not the installation's"
[[ $("$KUBECTL_BIN" get clusterrolebinding "$name-controller-base" -o jsonpath='{.roleRef.name} {.subjects[0].namespace}/{.subjects[0].name}') == "kubeneuron-controller-base $namespace/$name-controller" ]] ||
	fail "the controller is not bound to kubeneuron-controller-base"
legacy_reason ''
"$KUBECTL_BIN" delete clusterrole "$name-controller" >/dev/null
"$KUBECTL_BIN" annotate kubeneuron "$name" kind-test/reconcile- >/dev/null
# A re-run without --observability keeps the user's metrics path: here an
# External store, which must not turn back into Managed.
# The user's own edits elsewhere in the spec stay too: here Paused.
"$KUBECTL_BIN" patch kubeneuron "$name" --type merge \
	-p '{"spec":{"safety":{"executionMode":"Paused"},"observability":{"store":{"mode":"External","endpoint":"http://metrics.example.invalid:8428/opentelemetry"},"grafana":{"mode":"Disabled"}}}}' >/dev/null
install
[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.safety.executionMode}') == Paused ]] ||
	fail "a re-run reset the installation's execution mode"
grep -Fxq "  kubectl -n $namespace port-forward service/$name-controller 8080:8080" "$work/install.log" || fail "missing fallback port-forward"
grep -Fxq "  KUBENEURONCTL_TOKEN=\$(kubectl -n $namespace get secret $name-operator-api-token -o jsonpath='{.data.token}' | base64 -d) && export KUBENEURONCTL_TOKEN && kubeneuronctl --server http://127.0.0.1:8080 status" "$work/install.log" || fail "missing fallback status command"
if grep -Fq 'remediate <node>' "$work/install.log"; then fail "paused installation printed a DryRun command"; fi
if grep -Fq -f <("$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" -o jsonpath='{.data.token}' | base64 -d) "$work/install.log"; then
	fail "installer printed the API token"
fi
grep -Fxq "  API token     stored in Secret $name-operator-api-token; the status command below loads it." "$work/install.log" || fail "missing token Secret location"
"$KUBECTL_BIN" patch kubeneuron "$name" --type merge -p '{"spec":{"safety":{"executionMode":"DryRun"}}}' >/dev/null
[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.observability.store.mode}/{.spec.observability.store.endpoint}/{.spec.observability.grafana.mode}') == External/http://metrics.example.invalid:8428/opentelemetry/Disabled ]] ||
	fail "a re-run without --observability changed the installation's metrics path"
[[ -z $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.observability.alertmanager}') ]] || fail "installer wrote an Alertmanager"
# An existing installation without the block (one from before the metrics
# path existed) gets none from a re-run: Managed is only the default of a
# new one.
"$KUBECTL_BIN" patch kubeneuron "$name" --type json -p '[{"op":"remove","path":"/spec/observability"}]' >/dev/null
install
[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.observability.collector.mode}/{.spec.observability.store.mode}/{.spec.observability.grafana.mode}') != *Managed* ]] ||
	fail "a re-run without --observability turned on the metrics path of an installation that had none"
[[ $(token_versions) == "$tokens" ]] || fail "a re-run replaced the API or webhook token of an existing installation"
connect_api
"$KUBECTL_BIN" wait "kubeneuron/$name" --for='jsonpath={.status.conditions[?(@.type=="GPUVisibility")].reason}=NoGPUResource' --timeout=180s
[[ -z $("$KUBECTL_BIN" get kubeneuron "$name" -o 'jsonpath={.status.conditions[?(@.type=="ResetAvailable")].type}') ]] || fail "reset condition present with node actions disabled"
export PATH="$REPO_ROOT/bin:$PATH"
grep -Fxq 'Mode at open · dry run' "$work/first-run.out" || fail "first-run incident was not dry-run"
grep -Fq "$name-observe (step " "$work/first-run.out" || fail "first-run incident lacks observe playbook"
incident=$(awk '$1 == "id:" {print $2}' "$work/first-run.out")
[[ -n $incident ]] || fail "first-run incident lacks ID"
# Exercise the same dry-run path against a real Node so its UID and Ready
# status can be checked against the API rather than the synthetic demo name:
# the command the installer printed for a node of the cluster, with this node
# and this test's port-forward. It opens a DryRun incident that the observe
# playbook keeps in OBSERVING, as the quickstart says.
node=$("$KUBECTL_BIN" get nodes -o jsonpath='{.items[0].metadata.name}')
node_uid=$("$KUBECTL_BIN" get node "$node" -o jsonpath='{.metadata.uid}')
ready=$("$KUBECTL_BIN" get node "$node" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
(
	export KUBENEURONCTL_TOKEN
	KUBENEURONCTL_TOKEN=$(sed 's/^Authorization: Bearer //' "$work/header")
	ctl=(kubeneuronctl --server "http://127.0.0.1:$port")
	sed -e "s|<node>|$node|" -e "s|http://127.0.0.1:8080 |http://127.0.0.1:$port |" "$work/node-command" > "$work/node-demo"
	# shellcheck disable=SC1091
	source "$work/node-demo" >/dev/null
	deadline=$((SECONDS+90))
	until ((SECONDS >= deadline)); do
		# awk reads the whole table: had it left at the match, kubeneuronctl,
		# writing the table cell by cell, could die of SIGPIPE on the rows after.
		id=$("${ctl[@]}" incidents | awk -v node="$node" '!found && $3=="xid-app" && $4==node {print $1; found = 1}')
		if [[ -n $id ]] && api "http://127.0.0.1:$port/api/v1/incidents/$id" |
			jq -e --arg uid "$node_uid" --arg ready "$ready" --arg playbook "$name-observe" '
				def matches_node: .node_uid == $uid and (.conditions | any(.type == "Ready" and .status == $ready));
				.incident.dry_run == true and .incident.playbook == $playbook and .incident.state == "OBSERVING" and
				(.node_conditions | matches_node) and
				(.audit | any(.action == "node-context" and (.params.node_conditions | fromjson | matches_node)))' >/dev/null; then
			exit 0
		fi
		sleep 2
	done
	fail "the incident for a node of the cluster is not a DryRun incident in OBSERVING under the observe playbook with the node's UID and readiness"
)
# The quickstart closes its incident with resolve.
(
	KUBENEURONCTL_TOKEN=$(sed 's/^Authorization: Bearer //' "$work/header")
	export KUBENEURONCTL_TOKEN
	ctl=(kubeneuronctl --server "http://127.0.0.1:$port")
	"${ctl[@]}" resolve "$incident" >"$work/resolve.out" || fail "resolve of the quickstart incident failed"
	grep -q "^resolved: $incident " "$work/resolve.out" || fail "resolve did not name the quickstart incident"
	"${ctl[@]}" incidents show "$incident" >"$work/resolved.out"
	grep -Fxq 'state:     RESOLVED' "$work/resolved.out" || fail "the quickstart incident is not RESOLVED after resolve"
	grep -Eq '^[^ ]+ +OBSERVING +RESOLVED +token:[^ ]+ +manual-resolve +manually resolved$' "$work/resolved.out" ||
		fail "the quickstart incident's audit trail lacks the manual resolve from OBSERVING"
)
# Legacy objects lack the new installation label. Foreign and mislabeled
# objects both carry the old global label; neither may be deleted.
for suffix in legacy other mislabeled; do
	ref=$name
	[[ $suffix == legacy ]] || ref="$name-other"
	"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $name-$suffix
  labels:
    kubeneuron.io/installed-by: install-sh
spec:
  kubeNeuronRef: $ref
  target: GPU
  steps: [{name: record, action: Observe}]
YAML
done
"$KUBECTL_BIN" label gpuplaybook "$name-mislabeled" "kubeneuron.io/installation=$name" >/dev/null
# A playbook of the user's own names the installation and has no installer
# labels: it stays, and does not stop a reinstall.
"$KUBECTL_BIN" apply -f - >/dev/null <<YAML
apiVersion: kubeneuron.io/v1alpha1
kind: GPUPlaybook
metadata:
  name: $name-own
spec:
  kubeNeuronRef: $name
  target: GPU
  steps: [{name: record, action: Observe}]
YAML
own_uid=$("$KUBECTL_BIN" get gpuplaybook "$name-own" -o jsonpath='{.metadata.uid}')
# Deletion must be confirmed BEFORE touching root, PVC or other objects.
if uninstall --delete-data </dev/null >"$work/refused.log" 2>&1; then fail "unconfirmed data deletion succeeded"; fi
"$KUBECTL_BIN" get kubeneuron "$name" >/dev/null
"$KUBECTL_BIN" label nodes --all kubeneuron.io/journal-dir=run --overwrite >/dev/null
# A panel account the user made under the name the installer uses: every
# uninstall keeps it, and a reinstall signs in with it again.
user_hash=$(printf '%s' "$(openssl rand -base64 15)" | "$REPO_ROOT/bin/kubeneuronctl" passwd)
"$KUBECTL_BIN" -n "$namespace" create secret generic "$name-panel-users" --from-literal="operator=$user_hash" >/dev/null
users_uid=$(secret_uid "$name-panel-users")
for secret in "$name-operator-api-token" "$name-webhook-token"; do
	"$KUBECTL_BIN" -n "$namespace" get secret "$secret" -o jsonpath='{.data.token}' | base64 --decode
	echo
done >"$work/token"
# Another client replaces the installation itself between the uninstall's
# read of it and its DELETE, as an uninstall and a reinstall would. The
# uninstall stops and deletes nothing; the new installation takes over the
# retained claim and runs on.
mkdir "$work/replacing-bin"
cat >"$work/replacing-bin/kubectl" <<SH
#!/usr/bin/env bash
kubectl=$(printf '%q' "$(command -v "$KUBECTL_BIN")")
if [[ "\${1-} \${2-} \${3-}" == "delete --raw /apis/kubeneuron.io/v1alpha1/kubeneurons/$name" ]]; then
	"\$kubectl" get kubeneuron $name -o json |
		jq 'del(.metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp, .metadata.generation, .metadata.managedFields, .status)' >"$work/root.json" || exit 1
	"\$kubectl" delete kubeneuron $name >/dev/null || exit 1
	# Like an uninstall, until the controller and the agents have stopped.
	# kubectl wait fails when none is left, which is fine.
	"\$kubectl" -n $namespace wait --for=delete pod --timeout=180s \\
		-l 'app.kubernetes.io/instance=$name,app.kubernetes.io/component in (controller,agent,agent-detect,agent-detect-journal-var,agent-detect-journal-run)' >/dev/null 2>&1 || :
	"\$kubectl" create -f "$work/root.json" >/dev/null || exit 1
	: >"$work/root-replaced"
fi
exec "\$kubectl" "\$@"
SH
chmod +x "$work/replacing-bin/kubectl"
uninstall_targets() { # what an uninstall deletes after the installation itself
	"$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" "$name-webhook-token" -o jsonpath='{range .items[*]}{.metadata.uid} {end}'
	"$KUBECTL_BIN" get gpuplaybook "$name-legacy" -o jsonpath='{.metadata.uid} '
	"$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" "$name-metrics-store" -o jsonpath='{range .items[*]}{.metadata.uid} {end}'
}
first_root_uid=$("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.metadata.uid}')
targets=$(uninstall_targets)
if PATH="$work/replacing-bin:$PATH" uninstall >"$work/uninstall-replaced.log" 2>&1; then fail "uninstall went on after the installation was replaced"; fi
[[ -e $work/root-replaced ]] || fail "the test could not replace the installation during the uninstall"
grep -Fq "Installation $name changed since this uninstall read it." "$work/uninstall-replaced.log" ||
	fail "uninstall did not say that the installation changed"
second_root_uid=$("$KUBECTL_BIN" get kubeneuron "$name" --ignore-not-found -o jsonpath='{.metadata.uid}')
[[ -n $second_root_uid && $second_root_uid != "$first_root_uid" ]] || fail "uninstall deleted the installation that replaced the one it read"
[[ $(uninstall_targets) == "$targets" ]] || fail "uninstall deleted objects after the installation was replaced"
if grep -Fq -e "$user_hash" -f "$work/token" "$work/uninstall-replaced.log"; then fail "uninstall printed the content of a Secret"; fi
"$KUBECTL_BIN" wait "kubeneuron/$name" --for=condition=Ready --timeout=300s >/dev/null || fail "the installation that replaced the first one did not become Ready"
"$KUBECTL_BIN" -n "$namespace" rollout status "deployment/$name-controller" --timeout=180s >/dev/null
# Another client changes the webhook token, replaces the legacy playbook
# and, under --delete-data, changes the metrics claim, each between the
# uninstall's read of it and its DELETE. The uninstall keeps them and says
# so; run again, it deletes them. The controller takes the journal-dir
# label off nodes without an accelerator, so the nodes are labelled again
# just before the uninstall reads which of them carry it.
mkdir "$work/racing-bin"
cat >"$work/racing-bin/kubectl" <<SH
#!/usr/bin/env bash
kubectl=$(printf '%q' "$(command -v "$KUBECTL_BIN")")
if [[ "\${1-} \${2-}" == "get nodes" && " \$* " == *" -l kubeneuron.io/journal-dir "* ]]; then
	"\$kubectl" label nodes --all kubeneuron.io/journal-dir=run --overwrite >/dev/null
fi
case "\${1-} \${2-} \${3-}" in
"delete --raw /api/v1/namespaces/$namespace/secrets/$name-webhook-token")
	"\$kubectl" -n $namespace label secret $name-webhook-token kind-test/race=changed >/dev/null ;;
"delete --raw /apis/kubeneuron.io/v1alpha1/gpuplaybooks/$name-legacy")
	"\$kubectl" get gpuplaybook $name-legacy -o json |
		jq 'del(.metadata.uid, .metadata.resourceVersion, .metadata.creationTimestamp, .metadata.generation, .metadata.managedFields)' >"$work/legacy.json"
	"\$kubectl" delete gpuplaybook $name-legacy >/dev/null
	"\$kubectl" create -f "$work/legacy.json" >/dev/null ;;
"delete --raw /api/v1/namespaces/$namespace/persistentvolumeclaims/$name-metrics-store")
	"\$kubectl" -n $namespace label pvc $name-metrics-store kind-test/race=changed >/dev/null ;;
esac
exec "\$kubectl" "\$@"
SH
chmod +x "$work/racing-bin/kubectl"
rerun_hint="An object that changed after the uninstall read it was kept. Run the uninstall again; it checks the object once more."
webhook_uid=$(secret_uid "$name-webhook-token")
legacy_uid=$("$KUBECTL_BIN" get gpuplaybook "$name-legacy" -o jsonpath='{.metadata.uid}')
PATH="$work/racing-bin:$PATH" uninstall >"$work/uninstall.log"
[[ $(secret_uid "$name-panel-users") == "$users_uid" ]] || fail "uninstall deleted a panel account the installer did not create"
grep -Fq "kept secret/$name-panel-users: no install.sh label" "$work/uninstall.log" || fail "uninstall did not name the panel account it kept"
[[ -z $(secret_uid "$name-operator-api-token") ]] || fail "uninstall left the API token Secret the installer created"
[[ $(secret_uid "$name-webhook-token") == "$webhook_uid" ]] || fail "uninstall deleted a Secret that changed after it was read"
legacy_now=$("$KUBECTL_BIN" get gpuplaybook "$name-legacy" --ignore-not-found -o jsonpath='{.metadata.uid}')
[[ -n $legacy_now && $legacy_now != "$legacy_uid" ]] || fail "uninstall deleted a playbook replaced after it was read"
for object in "secret/$name-webhook-token" "gpuplaybook/$name-legacy"; do
	grep -Fq "kept $object: changed since it was read" "$work/uninstall.log" || fail "uninstall did not name $object as changed"
done
grep -Fq "$rerun_hint" "$work/uninstall.log" || fail "uninstall did not say to run it again"
uninstall >"$work/uninstall-again.log"
for object in "secret/$name-webhook-token" "gpuplaybook/$name-legacy"; do
	grep -Fq "deleted $object" "$work/uninstall-again.log" || fail "a second uninstall did not delete $object"
done
[[ -z $(secret_uid "$name-webhook-token") ]] || fail "a second uninstall left the token Secret the installer created"
if grep -Fq "$rerun_hint" "$work/uninstall-again.log"; then fail "a second uninstall said to run it again"; fi
for log in uninstall uninstall-again; do
	if grep -Fq -e "$user_hash" -f "$work/token" "$work/$log.log"; then fail "uninstall printed the content of a Secret"; fi
done
[[ -z $("$KUBECTL_BIN" get nodes -l kubeneuron.io/journal-dir -o name) ]] || fail "uninstall left the journal-dir node label"
# The nodes carried the label at the first uninstall only.
grep -Fq "removed the kubeneuron.io/journal-dir node label" "$work/uninstall.log" || fail "uninstall did not say it removed the journal-dir node label"
if grep -Fq journal-dir "$work/uninstall-again.log"; then fail "a second uninstall spoke of a journal-dir node label no node carried"; fi
[[ $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.uid}') == "$claim_uid" ]] || fail "PVC identity changed on uninstall"
[[ $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-metrics-store" -o jsonpath='{.metadata.uid}') == "$metrics_uid" ]] || fail "uninstall without --delete-data removed the metrics claim"
grep -Fq "kubectl delete pvc $name-metrics-store -n $namespace" "$work/uninstall.log" || fail "uninstall did not say how to erase the retained metrics"
[[ -z $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.ownerReferences[*].uid}') ]] || fail "retained PVC is still owned"
"$KUBECTL_BIN" get gpuplaybook "$name-other" "$name-mislabeled" >/dev/null
[[ -z $("$KUBECTL_BIN" get gpuplaybook "$name-legacy" --ignore-not-found -o name) ]] || fail "own legacy playbook survived"
[[ $("$KUBECTL_BIN" get gpuplaybook "$name-own" -o jsonpath='{.metadata.uid}') == "$own_uid" ]] || fail "uninstall did not keep the user's own playbook"
grep -Fq "kept gpuplaybook/$name-own: it does not have the labels of install.sh." "$work/uninstall.log" || fail "uninstall did not name the user's own playbook as kept"
install
grep -Fq "Keeping GPUPlaybook/$name-own: " "$work/install.log" || fail "a reinstall did not name the user's own playbook as kept"
"$KUBECTL_BIN" get gpuremediationpolicy "$name-cloud-xid-app" >/dev/null || fail "a reinstall next to the user's own playbook did not create the policy pack"
[[ $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.uid}') == "$claim_uid" ]] || fail "reinstall replaced PVC"
if ! grep -Fq "$retained_line" "$work/install.log" || ! grep -Fq "If automation was paused before the uninstall, it is still paused" "$work/install.log"; then
	fail "a reinstall did not say it uses the retained claim"
fi
grep -Fxq "  Sign in       unchanged: the $name-panel-users Secret was kept" "$work/install.log" &&
	[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.auth.users.name}') == "$name-panel-users" ]] ||
	fail "a reinstall did not sign in with the kept panel account"
connect_api
api "http://127.0.0.1:$port/api/v1/incidents/$incident" | jq -e --arg id "$incident" '.incident.id == $id and (.audit | length) > 0' >/dev/null || fail "reinstall lost incident or audit history"
# The token Secrets of an installation made by install.sh v1.0.0-rc.2 or
# earlier carry no labels. An uninstall keeps them, and a reinstall signs in
# with the same tokens rather than making new ones.
"$KUBECTL_BIN" -n "$namespace" label secret "$name-operator-api-token" "$name-webhook-token" kubeneuron.io/installed-by- kubeneuron.io/installation- >/dev/null
token_identity() { "$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" "$name-webhook-token" -o jsonpath='{range .items[*]}{.metadata.uid}/{.metadata.resourceVersion} {end}'; }
old_tokens=$(token_identity)
"$KUBECTL_BIN" -n "$namespace" get secret "$name-operator-api-token" -o jsonpath='{.data.token}' | base64 --decode >"$work/token"
uninstall >"$work/uninstall-old.log"
[[ $(token_identity) == "$old_tokens" ]] || fail "uninstall deleted or rewrote the token Secrets of an installation without labels"
for secret in "$name-operator-api-token" "$name-webhook-token" "$name-panel-users"; do
	grep -Fq "kept secret/$secret: no install.sh label" "$work/uninstall-old.log" || fail "uninstall did not name $secret as kept"
done
grep -Fq "Delete one you no longer need with: kubectl -n $namespace delete secret <name>" "$work/uninstall-old.log" || fail "uninstall did not say how to delete a kept Secret"
if grep -Fq -e "$user_hash" -f "$work/token" "$work/uninstall-old.log"; then fail "uninstall printed the content of a Secret"; fi
install
[[ $(token_identity) == "$old_tokens" ]] || fail "a reinstall replaced the token Secrets an installation without labels left"
connect_api
api "http://127.0.0.1:$port/api/v1/incidents/$incident" >/dev/null || fail "the kept API token does not sign in after a reinstall"
# --delete-data keeps them as well: the panel account, the tokens without
# labels and a controller certificate that cert-manager or the user's own CA
# supplies, which the operator neither labels nor owns.
"$KUBECTL_BIN" -n "$namespace" label secret "$name-controller-tls" kubeneuron.io/managed-pki- >/dev/null
"$KUBECTL_BIN" -n "$namespace" patch secret "$name-controller-tls" --type json -p '[{"op":"remove","path":"/metadata/ownerReferences"}]' >/dev/null
kept=("$name-panel-users" "$name-operator-api-token" "$name-webhook-token" "$name-controller-tls")
kept_uids=$(for secret in "${kept[@]}"; do secret_uid "$secret"; done)
metrics_uid=$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-metrics-store" -o jsonpath='{.metadata.uid}')
PATH="$work/racing-bin:$PATH" uninstall --delete-data --yes >"$work/uninstall-data.log"
[[ $(for secret in "${kept[@]}"; do secret_uid "$secret"; done) == "$kept_uids" ]] || fail "uninstall --delete-data deleted a Secret the installation did not create"
for secret in "${kept[@]}"; do
	grep -Fq "kept secret/$secret: no install.sh label" "$work/uninstall-data.log" || fail "uninstall --delete-data did not name $secret as kept"
done
for secret in "$name-controller-server-ca" "$name-agent-tls" "$name-agent-client-ca"; do
	[[ -z $(secret_uid "$secret") ]] || fail "uninstall --delete-data left $secret, which the installation created"
done
"$KUBECTL_BIN" -n "$namespace" delete secret "${kept[@]}" >/dev/null
[[ -z $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" --ignore-not-found -o name) ]] || fail "explicit delete left PVC"
[[ $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-metrics-store" --ignore-not-found -o jsonpath='{.metadata.uid}') == "$metrics_uid" ]] ||
	fail "uninstall --delete-data deleted a metrics claim that changed after it was read"
grep -Fq "kept pvc/$name-metrics-store: changed since it was read" "$work/uninstall-data.log" || fail "uninstall --delete-data did not name the changed metrics claim"
grep -Fq "$rerun_hint" "$work/uninstall-data.log" || fail "uninstall --delete-data did not say to run it again"
uninstall --delete-data --yes >"$work/uninstall-data-again.log"
grep -Fq "deleted metrics store PVC $namespace/$name-metrics-store" "$work/uninstall-data-again.log" || fail "a second uninstall --delete-data did not delete the metrics claim"
[[ -z $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-metrics-store" --ignore-not-found -o name) ]] || fail "explicit delete left the metrics claim"
[[ $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-b-metrics-store" -o jsonpath='{.metadata.uid}') == "$other_metrics_uid" ]] || fail "explicit delete touched another installation's metrics claim"
"$KUBECTL_BIN" get gpuplaybook "$name-other" "$name-mislabeled" >/dev/null
# Reapply the candidate Deployment with an explicit false flag. A rerun must
# preserve the administrator's effective permission across that manifest apply.
installer_manifest="$work/operator.json"
"$KUBECTL_BIN" -n kube-neuron get deployment kubeneuron-operator -o json |
	jq '{apiVersion,kind,metadata:{name:.metadata.name,namespace:.metadata.namespace},spec}
		| (.spec.template.spec.containers[] | select(.name=="operator").args) += ["--allow-node-level-actions=false"]' >"$installer_manifest"
install --policy-pack bare-metal-alpha
assert_alpha_allowed() {
	local args
	args=$(operator_args)
	[[ $(grep '^--allow-node-level-actions' <<<"$args" | tail -1) == --allow-node-level-actions=true ]] || fail "bare-metal operator permission lost"
	"$KUBECTL_BIN" get kubeneuron "$name" -o json |
		jq -e '.spec.safety.nodeLevelActions == true and
			([.status.conditions[]? | select(.type == "NodeLevelActionsAllowed" and .status == "False")] | length == 0)' >/dev/null || fail "bare-metal installation permission denied"
}
assert_alpha_allowed
install
assert_alpha_allowed
# The restore helper, applied as docs/operations.md says, stops an uninstall
# that deletes the data before it removes anything, also once its command has
# finished: Kubernetes keeps a PVC while a Pod that mounts it exists. With the
# Pod deleted, the uninstall goes through.
helper_yaml="$work/restore-helper.yaml"
sed "/# <name>/s/kubeneuron/$name/" "$REPO_ROOT/deploy/kubernetes/backup/restore-helper.yaml" >"$helper_yaml"
"$KUBECTL_BIN" -n "$namespace" apply -f "$helper_yaml" >/dev/null
"$KUBECTL_BIN" -n "$namespace" wait --for=condition=Ready pod/kubeneuron-restore-helper --timeout=120s >/dev/null
helper_claim_uid=$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.uid}')
helper_root_uid=$("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.metadata.uid}')
helper_stops() { # <log> <state>
	if uninstall --delete-data --yes >"$work/$1.log" 2>&1; then fail "uninstall --delete-data went on while a $2 restore helper mounted the state claim"; fi
	grep -Fq "Uninstall stopped: Pod $namespace/kubeneuron-restore-helper uses PVC $namespace/$name-controller-state. This run changed nothing." "$work/$1.log" ||
		{ tail -5 "$work/$1.log" >&2; fail "uninstall --delete-data did not name the $2 restore helper"; }
	if grep -Fq 'PERMANENT DATA REMOVAL' "$work/$1.log"; then fail "the $2 restore helper stopped the uninstall after the confirmation"; fi
	[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.metadata.uid}') == "$helper_root_uid" &&
		$("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" -o jsonpath='{.metadata.uid}/{.metadata.deletionTimestamp}') == "$helper_claim_uid/" ]] ||
		fail "the uninstall stopped by the $2 restore helper removed something"
}
helper_stops uninstall-helper running
"$KUBECTL_BIN" -n "$namespace" delete pod kubeneuron-restore-helper --wait=true >/dev/null
sed 's/"sleep 3600"/"true"/' "$helper_yaml" | "$KUBECTL_BIN" -n "$namespace" apply -f - >/dev/null
"$KUBECTL_BIN" -n "$namespace" wait --for=jsonpath='{.status.phase}'=Succeeded pod/kubeneuron-restore-helper --timeout=120s >/dev/null
helper_stops uninstall-helper-done finished
"$KUBECTL_BIN" -n "$namespace" delete pod kubeneuron-restore-helper --wait=true >/dev/null
uninstall --delete-data --yes >"$work/uninstall-helper-gone.log"
[[ -z $("$KUBECTL_BIN" -n "$namespace" get pvc "$name-controller-state" --ignore-not-found -o name) ]] || fail "uninstall --delete-data left the state claim after the restore helper was deleted"
"$KUBECTL_BIN" apply -f "$installer_manifest" >/dev/null
"$KUBECTL_BIN" -n kube-neuron rollout status deployment/kubeneuron-operator --timeout=180s >/dev/null
unset installer_manifest

# The generated panel password goes to a Secret for the person who signs in,
# never to the installer's output: not under bash -x, not when the
# installation fails, not on a re-run.
umask 077
panel_admin='admin'
install_trace=1
panel_password() {
	"$KUBECTL_BIN" -n "$namespace" get secret "$name-panel-admin" -o jsonpath='{.data.password}' | base64 --decode >"$work/panel-password"
	[[ -s $work/panel-password ]] || fail "no generated password in Secret $name-panel-admin"
}
not_printed() {
	if grep -Fq -f "$work/panel-password" "$work/install.log"; then fail "installer printed the panel password $1"; fi
}
mkdir "$work/failing-bin"
cat >"$work/failing-bin/kubectl" <<SH
#!/usr/bin/env bash
# The panel account is not written, as when the API connection drops. The
# installer sends the Secret on stdin, so its name is read there.
kubectl=$(printf '%q' "$(command -v "$KUBECTL_BIN")")
if [[ " \$* " == *" create -f - "* ]]; then
	manifest=\$(cat)
	if printf '%s' "\$manifest" | jq -e '.kind == "Secret" and .metadata.name == "$name-panel-users"' >/dev/null 2>&1; then
		echo "simulated failure: $name-panel-users not written" >&2
		exit 1
	fi
	printf '%s\n' "\$manifest" | "\$kubectl" "\$@"
	exit
fi
exec "\$kubectl" "\$@"
SH
chmod +x "$work/failing-bin/kubectl"
# Every command the installer starts by name writes its command line to a
# log first, so a generated secret on a command line, where other users of
# the machine can read it, shows up there. Only commands that are there get
# a recorder, so the installer takes the same hashing route as without one.
mkdir "$work/argv-bin"
for command in kubectl openssl htpasswd kubeneuronctl tr base64; do
	command -v "$command" >/dev/null || continue
	cat >"$work/argv-bin/$command" <<SH
#!/usr/bin/env bash
line="$command\$(printf ' %s' "\$@")"
printf '%s\n' "\$line" >>$(printf '%q' "$work/argv.log")
PATH=\${PATH#$(printf '%q' "$work/argv-bin"):} exec $command "\$@"
SH
	chmod +x "$work/argv-bin/$command"
done
: >"$work/argv.log"
argv_path="$work/argv-bin:$PATH"
annotate_path="$work/annotate-bin:$PATH"
check_path="$work/check-bin:$PATH"
if (export PATH="$work/argv-bin:$work/failing-bin:$PATH"; install) >/dev/null 2>&1; then fail "installation passed without the panel account"; fi
[[ -z $("$KUBECTL_BIN" -n "$namespace" get secret "$name-panel-users" --ignore-not-found -o name) ]] || fail "the failing write made the panel account"
panel_password
not_printed "when the installation failed"
cp "$work/panel-password" "$work/failed-panel-password"
# The Secret as an earlier installer left it, with a copy of its data in the
# annotation kubectl apply writes: the next run keeps the Secret and drops
# that copy.
"$KUBECTL_BIN" -n "$namespace" get secret "$name-panel-admin" -o json |
	jq '{metadata: {annotations: {"kubectl.kubernetes.io/last-applied-configuration": ({apiVersion, kind, data, metadata: {name: .metadata.name, namespace: .metadata.namespace}} | tojson)}}}' |
	"$KUBECTL_BIN" -n "$namespace" patch secret "$name-panel-admin" --type=merge --patch-file=/dev/stdin >/dev/null
PATH=$argv_path install
panel_password
not_printed "under bash -x"
no_last_applied() {
	local secret
	for secret in "$name-operator-api-token" "$name-webhook-token" "$name-panel-admin" "$name-panel-users"; do
		[[ -z $("$KUBECTL_BIN" -n "$namespace" get secret "$secret" -o jsonpath='{.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}') ]] ||
			fail "Secret $secret keeps a copy of its data in a last-applied annotation $1"
	done
}
no_last_applied "after an installation"
secret_value() { "$KUBECTL_BIN" -n "$namespace" get secret "$1" -o jsonpath="{.data.$2}" | base64 --decode; }
# The two generated passwords, the account's hash and the two tokens, one per line.
printf '%s\n' "$(cat "$work/failed-panel-password")" "$(cat "$work/panel-password")" "$(secret_value "$name-panel-users" admin)" \
	"$(secret_value "$name-operator-api-token" token)" "$(secret_value "$name-webhook-token" token)" >"$work/secret-values"
[[ $(grep -c . "$work/secret-values") == 5 && $(wc -l <"$work/secret-values") -eq 5 ]] || fail "a generated secret value is missing"
grep -q '^kubectl ' "$work/argv.log" || fail "no command line was logged"
if grep -Fq -f "$work/secret-values" "$work/argv.log"; then fail "the installer put a generated secret on a command line (log withheld)"; fi
[[ $(secret_labels "$name-panel-users" "$name-panel-admin") == "install-sh/$name install-sh/$name " ]] ||
	fail "the installer created the panel account or its password Secret without its labels"
grep -Fxq "  Sign in       admin; the generated password is in Secret $name-panel-admin:" "$work/install.log" || fail "missing panel sign-in line"
grep -Fxq "                KubeNeuron does not use this Secret. After your first sign-in, change the password (see docs/install.md#change-a-panel-password), then delete this Secret." "$work/install.log" ||
	fail "missing advice on the panel password Secret"
awk -v command="                kubectl -n $namespace get secret $name-panel-admin -o jsonpath='{.data.password}' | base64 -d" \
	'$0 == command {print substr($0, 17); n++} END {exit n != 1}' "$work/install.log" >"$work/panel-command" || fail "missing panel password command"
bash "$work/panel-command" | cmp -s - "$work/panel-password" || fail "the printed command does not read the generated password"
connect_api
# Run the documented pipeline with this test installation's namespace and names.
awk -v test_ns="$namespace" '/^### Change a panel password$/{section=1} section && /^kubeneuronctl passwd [|]/{copy=1} copy && /^```$/{exit} copy{sub(/-n kube-neuron /, "-n " test_ns " "); print}' \
	"$REPO_ROOT/docs/install.md" >"$work/change-password"
[[ -s "$work/change-password" ]] || fail "panel password command missing from install.md"
rotate_panel_user() {
	users_secret="$name-panel-users" panel_user="$1" bash -eo pipefail "$work/change-password" <"$2" >/dev/null
}
panel_login_status() {
	jq -n --arg user "$1" --rawfile password "$2" '{username:$user,password:($password|rtrimstr("\n"))}' |
		curl --silent --show-error --noproxy '*' --max-time 10 --cookie-jar "$3" -o /dev/null -w '%{http_code}' \
			-H 'Content-Type: application/json' --data-binary @- "http://127.0.0.1:$port/api/v1/login"
}
wait_for_password() {
	local deadline=$((SECONDS+180))
	until [[ $(panel_login_status "$1" "$2" "$3") == 200 ]]; do
		((SECONDS<deadline)) || fail "mounted panel password did not become usable"
		sleep 5
	done
}
openssl rand -hex 24 >"$work/other-password"
openssl rand -hex 24 >"$work/new-password"
rotate_panel_user other "$work/other-password"
wait_for_password other "$work/other-password" "$work/other-cookie"
[[ $(panel_login_status admin "$work/panel-password" "$work/old-cookie") == 200 ]] || fail "generated password did not sign in"
rotate_panel_user admin "$work/new-password"
wait_for_password admin "$work/new-password" "$work/new-cookie"
[[ $(panel_login_status admin "$work/panel-password" "$work/refused-cookie") == 401 ]] || fail "previous password accepted"
for user in old other; do
	expected=401
	[[ $user != other ]] || expected=200
	code=$(curl --silent --show-error --noproxy '*' --max-time 10 --cookie "$work/$user-cookie" -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/api/v1/incidents")
	[[ $code == "$expected" ]] || fail "unexpected session status for $user user"
done
# The kept Secrets as an install.sh of v1.0.0-rc.2 or earlier left them, with
# the copy of their data that kubectl apply kept in the last-applied
# annotation: a re-run removes the annotation and keeps the keys. A removal
# that fails is named, with its command, and is not said to be done.
plant_last_applied() {
	"$KUBECTL_BIN" -n "$namespace" get secret "$1" -o json |
		jq '{metadata: {annotations: {"kubectl.kubernetes.io/last-applied-configuration": ({apiVersion, kind, data, metadata: {name: .metadata.name, namespace: .metadata.namespace}} | tojson)}}}' |
		"$KUBECTL_BIN" -n "$namespace" patch secret "$1" --type=merge --patch-file=/dev/stdin >/dev/null
}
secret_keys() { "$KUBECTL_BIN" -n "$namespace" get secret "$1" -o json | jq -S .data; }
removed_line() { echo "  removed the annotation kubectl.kubernetes.io/last-applied-configuration from Secret $namespace/$1; its keys are unchanged"; }
kept_secrets=("$name-operator-api-token" "$name-webhook-token" "$name-panel-users" "$name-panel-admin")
for secret in "${kept_secrets[@]}"; do
	plant_last_applied "$secret"
	secret_keys "$secret" >"$work/$secret.before"
done
mkdir "$work/annotate-bin"
cat >"$work/annotate-bin/kubectl" <<SH
#!/usr/bin/env bash
# The annotation of one Secret cannot be removed, as without the right to update it.
if [[ " \$* " == *" annotate secret $name-webhook-token "* ]]; then
	echo "simulated failure: $name-webhook-token not updated" >&2
	exit 1
fi
exec $(printf '%q' "$(command -v "$KUBECTL_BIN")") "\$@"
SH
chmod +x "$work/annotate-bin/kubectl"
PATH=$annotate_path install
grep -Fq "could not remove the annotation kubectl.kubernetes.io/last-applied-configuration from Secret $namespace/$name-webhook-token" "$work/install.log" ||
	fail "a re-run did not say that it could not remove the last-applied annotation of Secret $name-webhook-token"
grep -Fxq "  kubectl -n $namespace annotate secret $name-webhook-token kubectl.kubernetes.io/last-applied-configuration-" "$work/install.log" ||
	fail "a re-run did not name, at its end, the command that removes the last-applied annotation it left"
grep -Fxq "$(removed_line "$name-webhook-token")" "$work/install.log" && fail "a re-run said it removed an annotation it did not remove"
[[ -n $("$KUBECTL_BIN" -n "$namespace" get secret "$name-webhook-token" -o jsonpath='{.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}') ]] ||
	fail "the simulated failure did not keep the last-applied annotation of Secret $name-webhook-token"
[[ $(grep -c '^  removed the annotation kubectl.kubernetes.io/last-applied-configuration from Secret' "$work/install.log") == 3 ]] ||
	fail "a re-run with one failed removal did not name the three other Secrets once each"
# The annotation of one Secret cannot be checked: the run names it with its
# command and leaves it as it is.
mkdir "$work/check-bin"
cat >"$work/check-bin/kubectl" <<SH
#!/usr/bin/env bash
if [[ " \$* " == *" get secret $name-webhook-token "* && " \$* " == *"go-template="* ]]; then
	echo "simulated failure: $name-webhook-token not read" >&2
	exit 1
fi
exec $(printf '%q' "$(command -v "$KUBECTL_BIN")") "\$@"
SH
chmod +x "$work/check-bin/kubectl"
PATH=$check_path install
grep -Fq "could not check Secret $namespace/$name-webhook-token for the annotation kubectl.kubernetes.io/last-applied-configuration" "$work/install.log" ||
	fail "a re-run did not say that it could not check Secret $name-webhook-token for the last-applied annotation"
grep -Fxq "  kubectl -n $namespace annotate secret $name-webhook-token kubectl.kubernetes.io/last-applied-configuration-" "$work/install.log" ||
	fail "a re-run did not name, at its end, the command for a Secret it could not check"
grep -Fxq "$(removed_line "$name-webhook-token")" "$work/install.log" && fail "a re-run said it removed an annotation it could not check"
[[ -n $("$KUBECTL_BIN" -n "$namespace" get secret "$name-webhook-token" -o jsonpath='{.metadata.annotations.kubectl\.kubernetes\.io/last-applied-configuration}') ]] ||
	fail "the simulated check failure did not keep the last-applied annotation of Secret $name-webhook-token"
[[ $(grep -c '^  removed the annotation' "$work/install.log") == 0 ]] || fail "a re-run with one unreadable Secret named another Secret"
for secret in "$name-operator-api-token" "$name-panel-users" "$name-panel-admin"; do
	"$KUBECTL_BIN" -n "$namespace" get secret "$secret" -o jsonpath='{.metadata.resourceVersion}' >"$work/$secret.version"
done
install
for secret in "${kept_secrets[@]}"; do
	secret_keys "$secret" | cmp -s - "$work/$secret.before" || fail "a re-run changed the keys of Secret $secret"
done
# Only the Secret that still carried the annotation is written.
for secret in "$name-operator-api-token" "$name-panel-users" "$name-panel-admin"; do
	[[ $("$KUBECTL_BIN" -n "$namespace" get secret "$secret" -o jsonpath='{.metadata.resourceVersion}') == "$(<"$work/$secret.version")" ]] ||
		fail "a re-run wrote Secret $secret, which carried no last-applied annotation"
done
grep -Fxq "$(removed_line "$name-webhook-token")" "$work/install.log" ||
	fail "a re-run did not say that it removed the last-applied annotation of Secret $name-webhook-token"
[[ $(grep -c '^  removed the annotation' "$work/install.log") == 1 ]] || fail "a re-run named a Secret without a last-applied annotation"
grep -Fq 'this run did not remove it' "$work/install.log" && fail "a re-run that removed every annotation still warned about one"
[[ $(secret_labels "${kept_secrets[@]}") == "install-sh/$name install-sh/$name install-sh/$name install-sh/$name " ]] ||
	fail "a re-run dropped the install.sh labels of a Secret whose last-applied annotation it removed"
grep -Fxq "  Sign in       unchanged: the $name-panel-users Secret was kept" "$work/install.log" || fail "a re-run did not keep the panel account"
panel_admin_lines=$(grep -F "$name-panel-admin" "$work/install.log" || true)
if [[ -n $panel_admin_lines ]] && grep -Fxvq "$(removed_line "$name-panel-admin")" <<<"$panel_admin_lines"; then
	fail "a re-run named the panel password Secret"
fi
not_printed "on a re-run"
no_last_applied "after a re-run"
# No service account of the installation can read the Secret, through a
# wildcard or otherwise, and no Pod mounts it. The operator, in its own
# namespace, is the known exception: its ClusterRole reads Secrets in every
# namespace (docs/data-and-privacy.md), which is to be narrowed separately.
accounts=$("$KUBECTL_BIN" -n "$namespace" get serviceaccounts -o jsonpath='{.items[*].metadata.name}')
[[ " $accounts " == *" $name-controller "* && " $accounts " == *" $name-agent "* ]] || fail "missing installation service accounts: $accounts"
for account in $accounts; do
	as=(-n "$namespace" --as="system:serviceaccount:$namespace:$account")
	for check in "get secret/$name-panel-admin" "list secrets" "watch secrets"; do
		# shellcheck disable=SC2086 # verb and resource are two words
		[[ $("$KUBECTL_BIN" auth can-i $check "${as[@]}" 2>/dev/null) == no* ]] || fail "service account $account can $check"
	done
done
"$KUBECTL_BIN" get pods --all-namespaces -o json | jq -e --arg secret "$name-panel-admin" '
	[.items[].spec | (.volumes[]? | .secret.secretName, (.projected.sources[]? | .secret.name)),
		((.containers + (.initContainers // []) + (.ephemeralContainers // []))[] | (.env[]? | .valueFrom.secretKeyRef.name), (.envFrom[]? | .secretRef.name))]
	| all(. != $secret)' >/dev/null || fail "a Pod mounts the panel password Secret"
uninstall --delete-data --yes
[[ -z $("$KUBECTL_BIN" -n "$namespace" get secret "$name-panel-admin" --ignore-not-found -o name) ]] || fail "uninstall left the panel password Secret"
[[ -z $(secret_uid "$name-panel-users") ]] || fail "uninstall left the panel account the installer created"

# A first installation into a namespace the user made, with a webhook-token
# Secret the user made, as the dependency profile's README has them made
# before KubeNeuron: the installer takes that token as it is, does not print
# it, still under bash -x, and its uninstall keeps the Secret and says so.
unset panel_admin
"$KUBECTL_BIN" delete namespace "$namespace" --wait --timeout=180s >/dev/null
"$KUBECTL_BIN" create namespace "$namespace" >/dev/null
openssl rand -hex 32 | tr -d '\n' >"$work/webhook-token"
"$KUBECTL_BIN" -n "$namespace" create secret generic "$name-webhook-token" --from-file=token="$work/webhook-token" >/dev/null
webhook_uid=$(secret_uid "$name-webhook-token")
install
[[ $(secret_uid "$name-webhook-token") == "$webhook_uid" ]] || fail "a first installation replaced the webhook-token Secret the user made"
"$KUBECTL_BIN" -n "$namespace" get secret "$name-webhook-token" -o jsonpath='{.data.token}' | base64 --decode | cmp -s - "$work/webhook-token" ||
	fail "a first installation changed the token in the webhook-token Secret the user made"
labels=$("$KUBECTL_BIN" -n "$namespace" get secret "$name-webhook-token" -o jsonpath='{.metadata.labels}') ||
	fail "cannot read the labels of the webhook-token Secret the user made"
[[ $labels != *'"kubeneuron.io/installed-by"'* && $labels != *'"kubeneuron.io/installation"'* ]] ||
	fail "a first installation put its labels on the webhook-token Secret the user made"
[[ $("$KUBECTL_BIN" get kubeneuron "$name" -o jsonpath='{.spec.notifications.webhookToken.name}') == "$name-webhook-token" ]] ||
	fail "the installation does not use the webhook-token Secret the user made"
if grep -Fq -f "$work/webhook-token" "$work/install.log"; then fail "the installer printed the token of the webhook-token Secret the user made"; fi
uninstall --delete-data --yes >"$work/uninstall-user-token.log" 2>&1 || fail "uninstall over the webhook-token Secret the user made failed (log withheld)"
[[ $(secret_uid "$name-webhook-token") == "$webhook_uid" ]] || fail "uninstall deleted the webhook-token Secret the user made"
grep -Fq "kept secret/$name-webhook-token: no install.sh label" "$work/uninstall-user-token.log" || fail "uninstall did not name the webhook-token Secret the user made as kept"
if grep -Fq -f "$work/webhook-token" "$work/uninstall-user-token.log"; then fail "uninstall printed the token of the webhook-token Secret the user made"; fi
"$KUBECTL_BIN" -n "$namespace" delete secret "$name-webhook-token" >/dev/null
echo 'installer retention PASS: confirmation, state/PVC identity, reinstall, legacy scoping, foreign resources, metrics claim scoping, explicit deletion, the Secrets kept and deleted, objects that changed after the uninstall read them, the installation itself among them, a reinstall over Secrets without labels, the panel password Secret, and a first installation over a webhook-token Secret the user made'
