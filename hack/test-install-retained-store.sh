#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# A reinstall that keeps the data. A fresh install reads the SQLite claim
# <name>-controller-state before it creates the installation; it says that it
# uses the claim an earlier uninstall retained, and that a pause made before
# the uninstall is still in force, only when that claim, with the uid read
# then, belongs to the new installation after Ready. A claim retained for
# another name, one that has an owner or lost its uid annotation, one the
# operator did not take, one made since, a read that fails and an existing
# installation give neither line. The uninstall says that it removed the
# kubeneuron.io/journal-dir node label only when a node carried it. Runs the
# installer against a kubectl stand-in, without a cluster.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
export STAND_IN=$PWD/hack/install-stand-in.sh
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
# Every call goes to $T/calls, with what it applies. CLAIM: the claim's
# uid|retain-state-for|retain-state-uid|owner uids before the install;
# CLAIM_NOW: its uid|owner uids after Ready; ROOT_UID: the new
# installation's uid. CLAIM_FAILS, NOW_FAILS: that read of the claim fails
# with an error on stderr. LABELLED: the nodes that carry the
# journal-dir label at the uninstall. EXISTING: the installation exists.
echo "kubectl $*" >>"$T/calls"
labelled_node() {
	jq -n --arg name "${1#node/}" '{metadata:{name:$name,uid:("uid-"+$name),resourceVersion:"7",labels:{"kubeneuron.io/journal-dir":"run"}}}'
}
# A live installation and its SQLite claim. The separate jsonpath reads
# reproduce the same failures if the installer goes back to those reads.
if [[ -n ${UNINSTALL_READ:-} ]]; then
	case " $* " in
	" get kubeneuron kubeneuron --ignore-not-found -o jsonpath={.metadata.uid} ")
		grep -Fq ' delete --raw ' "$T/calls" || echo root-old
		exit 0 ;;
	" get kubeneuron kubeneuron -o jsonpath={.spec.namespace} "|" get deployments "*" -o jsonpath="*) echo kube-neuron; exit 0 ;;
	" get kubeneuron kubeneuron -o jsonpath={.metadata.deletionTimestamp} ") [[ $UNINSTALL_READ != root-failed ]]; exit ;;
	" -n kube-neuron get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid} ")
		case $UNINSTALL_READ in
		claim-empty|claim-no-uid|claim-absent) exit 0 ;;
		claim-other) not_found persistentvolumeclaims other ;;
		esac
		echo claim-1
		[[ $UNINSTALL_READ != claim-output-failed ]]; exit ;;
	" -n kube-neuron get pvc kubeneuron-controller-state -o jsonpath={.metadata.deletionTimestamp} ") [[ $UNINSTALL_READ != claim-failed ]]; exit ;;
	" -n kube-neuron get pvc kubeneuron-controller-state -o jsonpath={.metadata.ownerReferences[*].uid} ")
		grep -Fq ' annotate pvc ' "$T/calls" || echo root-old
		exit 0 ;;
	" get kubeneuron kubeneuron -o json ")
		grep -Fq ' delete --raw ' "$T/calls" && not_found kubeneurons.kubeneuron.io "$3"
		[[ $UNINSTALL_READ != root-failed ]] || exit 1
		echo '{"metadata":{"name":"kubeneuron","uid":"root-old","resourceVersion":"7"},"spec":{"namespace":"kube-neuron"}}'
		exit 0 ;;
	" get deployments "*" -o json ")
		echo '{"items":[{"metadata":{"name":"kubeneuron-operator","namespace":"kube-neuron","uid":"op","resourceVersion":"8"}}]}'
		exit 0 ;;
	" -n kube-neuron annotate pvc kubeneuron-controller-state "*)
		if [[ $UNINSTALL_READ == mark-failed ]]; then echo private-write-error >&2; exit 1; fi
		exit 0 ;;
	" -n kube-neuron get pvc kubeneuron-controller-state -o json ")
		if [[ $UNINSTALL_READ == retry-retained ]] || grep -Fq ' annotate pvc ' "$T/calls"; then
			echo '{"metadata":{"name":"kubeneuron-controller-state","namespace":"kube-neuron","uid":"claim-1","resourceVersion":"10","annotations":{"kubeneuron.io/retain-state-for":"kubeneuron","kubeneuron.io/retain-state-uid":"root-old"}}}'
			exit 0
		fi
		uid=claim-1
		case $UNINSTALL_READ in
		claim-failed) exit 1 ;;
		claim-empty) exit 0 ;;
		claim-no-uid) uid="" ;;
		claim-absent) not_found persistentvolumeclaims "$5" ;;
		claim-note-absent) echo private-plugin-note >&2; not_found persistentvolumeclaims "$5" ;;
	claim-note-present) echo private-plugin-note >&2 ;;
	claim-trailing)
		printf 'Error from server (NotFound): persistentvolumeclaims "%s" not found\nprivate-trailing-error\n' "$5" >&2
		exit 1 ;;
	claim-other) not_found persistentvolumeclaims other ;;
		esac
		jq -n --arg uid "$uid" '{metadata:{name:"kubeneuron-controller-state",namespace:"kube-neuron",uid:$uid,resourceVersion:"9",ownerReferences:[{uid:"root-old"}]}}'
		[[ $UNINSTALL_READ != claim-output-failed ]]; exit ;;
	" -n kube-neuron get pods -o json ")
		case $UNINSTALL_READ in
		pods-empty) ;;
		pods-wrong-type) echo '{"items":{}}' ;;
		pods-no-spec) echo '{"items":[{"metadata":{"name":"restore","namespace":"kube-neuron","uid":"restore","resourceVersion":"3"}}]}' ;;
		pods-two) printf '%s\n' '{"items":[]}' '{"items":[]}' ;;
		pods-failed) exit 1 ;;
		*) echo '{"items":[]}' ;;
		esac
		exit 0 ;;
	" -n kube-neuron get daemonsets "*" -o json "|" get kubeneuron --field-selector "*" -o json ") echo '{"items":[]}'; exit 0 ;;
	" delete --raw "*) cat >/dev/null; exit 0 ;;
	esac
fi
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
" get crd "*".kubeneuron.io -o json ") jq -n --arg name "$3" '{metadata:{name:$name,uid:"uid-crd",resourceVersion:"1"}}' ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
*" get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid}|{.metadata.annotations.kubeneuron\.io/retain-state-for}|"*)
	[[ -z ${CLAIM_FAILS:-} ]] || { echo "Error from server (Forbidden): read-error-claim" >&2; exit 1; }
	printf '%s' "${CLAIM:-}" ;;
*" get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid}|{.metadata.ownerReferences[*].uid} "*)
	[[ -z ${NOW_FAILS:-} ]] || { echo "Error from server (Forbidden): read-error-now" >&2; exit 1; }
	printf '%s' "${CLAIM_NOW:-}" ;;
# The uninstall finds only the nodes with the journal label.
" get kubeneuron kubeneuron -o json ")
	[[ -n ${EXISTING:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io "$3"
	root '.metadata.uid = $uid' --arg uid "${ROOT_UID-root-new}" ;;
" -n kube-neuron get pvc "*" -o json ") not_found persistentvolumeclaims "$5" ;;
" -n kube-neuron get deployment kubeneuron-controller -o json ")
	[[ -n ${EXISTING:-} || -e $T/root ]] || not_found deployments.apps "$5"
	deployment "$5" kube-neuron ;;
" -n kube-neuron get secret "*" -o json ") not_found secrets "$5" ;;
" get nodes -l kubeneuron.io/journal-dir -o json ")
	while IFS= read -r node; do
		[[ -z $node ]] || labelled_node "$node"
	done <<<"${LABELLED:-}" | jq -s '{items:.}' ;;
" get node "*" -o json ") labelled_node "$3" ;;
" -n kube-neuron get deployment "*" -o json ") deployment "$5" kube-neuron ;;
" get kubeneuron -o json "|" get nodes -o json "|*" get pods "*" -o json "|" get deployments "*" -o json "|\
" get gpuplaybooks "*" -o json "|" get gpuremediationpolicies "*" -o json ") echo '{"items":[]}' ;;
*" get nodes -o name "*) echo node/a ;;
*" get nodes -l "*" -o name "*) echo node/a ;;
*" apply -f - "*|*" create --save-config -f - "*) read_apply >>"$T/calls" ;;
*"range \$i,\$c := "*) printf 0 ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
# The tokens and passwords that the installer generates carry a mark, so that
# its output can be searched for them.
real_openssl=$(command -v openssl)
cat >"$tmp/bin/openssl" <<MOCK
#!/usr/bin/env bash
[[ \$1 != rand ]] || { echo "generated-secret-\$RANDOM"; exit 0; }
exec "$real_openssl" "\$@"
MOCK
chmod +x "$tmp/bin/openssl"
export T=$tmp

# The installer's sleep moves its clock on instead of waiting.
sleep() {
	local seconds=${1%%.*}
	SECONDS=$((SECONDS + (seconds > 0 ? seconds : 1)))
}
export -f sleep

install() { # $@ = flags; the environment sets the cluster
	rm -f "$tmp/calls" "$tmp/root"
	touch "$tmp/calls"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh "$@" >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
# The checks read plain's output with grep ... <(plain): in a pipeline,
# grep -q would leave at its match, sed could still be writing and die of
# SIGPIPE, and pipefail would report that as the check's result.
plain() { sed $'s/\e\\[[0-9;]*m//g' "$tmp/out"; }
no_secret() { if grep -Fq generated-secret "$tmp/out"; then fail "the installer printed a generated token or password ($1)"; fi; }
used="==> this installation uses the SQLite PVC kubeneuron-controller-state that an earlier uninstall retained"
paused="  If automation was paused before the uninstall, it is still paused: check kubeneuronctl status. Start the port-forward and load the token again with the commands below."
claim_read=" get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid}|{.metadata.annotations"
says_used() { grep -Fxq "$used" <(plain) && grep -Fxq "$paused" <(plain); }
says_nothing() { # $1 = the case
	if grep -Fq -e "SQLite PVC" -e "still paused" <(plain); then fail "the installer says it uses a retained claim: $1"; fi
}

# The claim an uninstall retained for this name is taken by the new
# installation: the installer says so after Ready, and the pause under Next
# steps, before the commands it names. It read the claim before it applied the
# installation.
CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|root-new" install || fail "the reinstall on a retained claim failed"
says_used || fail "the reinstall on a retained claim does not say that it uses it"
read_at=$(grep -m 1 -nF -- "$claim_read" "$tmp/calls" | cut -d: -f1)
root_at=$(grep -m 1 -nx 'kind: KubeNeuron' "$tmp/calls" | cut -d: -f1)
if [[ -z $read_at || -z $root_at ]] || ((read_at > root_at)); then fail "the claim was not read before the installation was applied (lines ${read_at:-none} and ${root_at:-none})"; fi
[[ $(plain | grep -Fx -A 1 "Next steps") == "Next steps"$'\n'"$paused" ]] || fail "the pause is not the first line under Next steps"
grep -Fxq "✓ KubeNeuron is Ready." <(plain) || fail "no Ready on a retained claim"
no_secret "retained claim"

# No claim: nothing is said, and the claim is not read again after Ready.
install || fail "a fresh install without a claim failed"
says_nothing "no claim"
if grep -Fq -- "{.metadata.uid}|{.metadata.ownerReferences" "$tmp/calls"; then fail "the claim was read after Ready though none was retained"; fi
no_secret "no claim"

# A claim is there, but the new installation does not use the one an
# uninstall retained for it.
while IFS=';' read -r claim now why; do
	CLAIM=$claim CLAIM_NOW=$now install || fail "the install failed: $why"
	says_nothing "$why"
done <<'CASES'
claim-1|other|root-old|;claim-1|root-new;the claim was retained for another installation
claim-1|kubeneuron||;claim-1|root-new;the claim has no retain-state-uid
claim-1|kubeneuron|root-old|root-old;claim-1|root-new;the claim had an owner before the install
claim-1|kubeneuron|root-old|;claim-1|;the operator did not take the claim
claim-1|kubeneuron|root-old|;claim-1|root-other;another object owns the claim
claim-1|kubeneuron|root-old|;claim-1|root-new root-other;the claim has two owners
claim-1|kubeneuron|root-old|;claim-2|root-new;the claim was made again since
claim-1|kubeneuron|root-old|;;the claim is gone
CASES
if ROOT_UID="" CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|" install; then fail "the install went on where the installation's uid could not be read"; fi
grep -Fq "Could not confirm that KubeNeuron kubeneuron is Ready" "$tmp/out" || fail "no word on an installation without a uid"
says_nothing "the installation's uid could not be read"
# A read of the claim that fails drops the lines, not the install, and its
# error text does not reach the screen.
failed_read() { # $1 = the read
	says_nothing "the $1 read failed"
	grep -Fxq "✓ KubeNeuron is Ready." <(plain) || fail "no Ready where the $1 read failed"
	if grep -Fq "read-error" "$tmp/out"; then fail "the error of the failed $1 read reached the output"; fi
}
CLAIM_FAILS=1 CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|root-new" install || fail "the install failed where the claim could not be read"
failed_read "claim"
NOW_FAILS=1 CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|root-new" install || fail "the install failed where the claim could not be read after Ready"
failed_read "claim-after-Ready"

# An existing installation keeps its own claim: it is not read.
EXISTING=1 CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|root-new" install || fail "the re-run failed"
grep -Fq "updating the images of the existing installation kubeneuron" "$tmp/out" || fail "the re-run did not take the path of an existing installation"
says_nothing "existing installation"
if grep -Fq -- "$claim_read" "$tmp/calls"; then fail "the re-run read the claim"; fi
no_secret "re-run"

# An unreadable root or claim must stop before requesting retention. A run
# that deletes the claim must first know which Pods mount it.
pre_delete_stop() {
	local scenario=$1 expected=$2 status=0
	shift 2
	UNINSTALL_READ=$scenario install --uninstall --skip-open-incident-check "$@" || status=$?
	if grep -Eq ' (annotate|delete|patch|create|apply) ' "$tmp/calls"; then fail "uninstall wrote after a bad read: $scenario"; fi
	[[ $status == 1 ]] || fail "uninstall exited $status instead of 1: $scenario"
	grep -Fxq "ERROR: $expected" <(plain) || fail "wrong uninstall stop: $scenario"
}
for scenario in root-failed claim-failed claim-output-failed claim-empty claim-no-uid claim-other claim-trailing; do
	expected="Uninstall stopped: could not read pvc/kube-neuron/kubeneuron-controller-state. This run changed nothing. Check that kubectl can read it, then run the same uninstall again."
	[[ $scenario != root-failed ]] || expected="Uninstall stopped: could not read kubeneuron/kubeneuron. This run changed nothing. Check with: kubectl get kubeneuron kubeneuron and kubectl get crd kubeneurons.kubeneuron.io. If the CRD is being deleted, wait until it is gone. Then run the same uninstall again."
	pre_delete_stop "$scenario" "$expected"
	if grep -Fq private-trailing-error "$tmp/out"; then fail "read error printed"; fi
done
for scenario in pods-failed pods-empty pods-wrong-type pods-no-spec pods-two; do
	pre_delete_stop "$scenario" "Uninstall stopped: could not list the Pods in namespace kube-neuron to check which of them use the PVCs this run deletes. This run changed nothing. Check that your kubectl account can list Pods in kube-neuron, then run the uninstall again." --delete-data --yes
done
# Only the exact NotFound for this claim lets uninstall skip retention.
for scenario in claim-absent claim-note-absent; do
	UNINSTALL_READ=$scenario install --uninstall --skip-open-incident-check || fail "uninstall stopped on the absent claim ($scenario)"
	if grep -Fq ' annotate pvc ' "$tmp/calls"; then fail "uninstall tried to retain an absent claim"; fi
	grep -Fq ' delete --raw /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron ' "$tmp/calls" || fail "uninstall left the installation with no claim"
	if grep -Fq private-plugin-note "$tmp/out"; then fail "plugin note printed"; fi
done

# A failed annotation can still have reached the API. A new run reads the
# claim again, whether the operator has released it yet or not.
if UNINSTALL_READ=mark-failed install --uninstall --skip-open-incident-check; then fail "unconfirmed retention succeeded"; fi
grep -Fq 'could not confirm that PVC kube-neuron/kubeneuron-controller-state was marked to be kept' "$tmp/out" || fail "missing retention failure"
grep -Fq private-write-error "$tmp/out" || fail "kubectl write error hidden"
if grep -Fq ' delete ' "$tmp/calls"; then fail "retention failure deleted an object"; fi
for scenario in retry-original retry-retained claim-note-present; do
	UNINSTALL_READ=$scenario install --uninstall --skip-open-incident-check || fail "uninstall failed on an existing claim ($scenario)"
	if grep -Fq private-plugin-note "$tmp/out"; then fail "plugin note printed"; fi
	grep -Fq ' annotate pvc kubeneuron-controller-state --resource-version=' "$tmp/calls" || fail "missing claim version ($scenario)"
	grep -Fq ' delete --raw /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron ' "$tmp/calls" || fail "installation kept after release ($scenario)"
done

# The uninstall says it removed the journal-dir label only where a node
# carried it. Only those nodes get a patch.
label="==> removed the kubeneuron.io/journal-dir node label"
for nodes in node/b $'node/a\nnode/b' ""; do
	LABELLED=$nodes install --uninstall || fail "the uninstall failed with labelled nodes '$nodes'"
	[[ $(awk '$2 == "patch" && $3 == "node" {print "node/" $4}' "$tmp/calls") == "$nodes" ]] ||
		fail "the uninstall did not patch exactly the labelled nodes '$nodes'"
	if [[ -n $nodes ]]; then
		if [[ $(plain | grep -Fc "journal-dir") != 1 ]] || ! grep -Fxq "$label" <(plain); then
			fail "the uninstall does not say once that it removed the label from '$nodes'"
		fi
	elif grep -Fq "journal-dir" "$tmp/out"; then
		fail "the uninstall speaks of the journal-dir label though no node carried it"
	fi
	no_secret "uninstall"
done

echo "install on a retained store, uninstall's journal label: ok"
