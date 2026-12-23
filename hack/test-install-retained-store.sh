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
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
# Every call goes to $T/calls, with what it applies. CLAIM: the claim's
# uid|retain-state-for|retain-state-uid|owner uids before the install;
# CLAIM_NOW: its uid|owner uids after Ready; ROOT_UID: the new
# installation's uid. CLAIM_FAILS, NOW_FAILS: that read of the claim fails
# with an error on stderr. LABELLED: the nodes that carry the
# journal-dir label at the uninstall. EXISTING: the installation exists.
echo "kubectl $*" >>"$T/calls"
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
*" get kubeneuron kubeneuron --ignore-not-found -o name "*) [[ -z ${EXISTING:-} ]] || echo kubeneuron.kubeneuron.io/kubeneuron ;;
*" get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid}|{.metadata.annotations.kubeneuron\.io/retain-state-for}|"*)
	[[ -z ${CLAIM_FAILS:-} ]] || { echo "Error from server (Forbidden): read-error-claim" >&2; exit 1; }
	printf '%s' "${CLAIM:-}" ;;
*" get pvc kubeneuron-controller-state --ignore-not-found -o jsonpath={.metadata.uid}|{.metadata.ownerReferences[*].uid} "*)
	[[ -z ${NOW_FAILS:-} ]] || { echo "Error from server (Forbidden): read-error-now" >&2; exit 1; }
	printf '%s' "${CLAIM_NOW:-}" ;;
*" get kubeneuron kubeneuron -o jsonpath={.metadata.uid} "*)
	printf '%s' "${ROOT_UID-root-new}" ;;
*" get nodes -l kubeneuron.io/journal-dir -o name "*) [[ -z ${LABELLED:-} ]] || echo "$LABELLED" ;;
*" get node "*" --ignore-not-found -o json "*) echo '{"metadata":{"resourceVersion":"7","labels":{"kubeneuron.io/journal-dir":"run"}}}' ;;
*" get nodes -o json "*) echo '{"items":[]}' ;;
*" get nodes -o name "*) echo node/a ;;
*" get nodes -l "*" -o name "*) echo node/a ;;
*" apply -f - "*) cat >>"$T/calls" ;;
*"range \$i,\$c := "*) printf 0 ;;
*" get storageclass "*) echo '"storageclass.kubernetes.io/is-default-class": "true"' ;;
*'(@.type=="Ready")'*) echo "2 2 True" ;;
*"{.status.availableReplicas}"*) echo '1 1 1 1 1 1' ;;
*" get kubeneuron kubeneuron -o go-template={{.metadata.generation}}|{{.spec.observability.collector.mode}}|"*)
	echo "2|Managed|Managed|Managed"
	echo "Ready|True|2|"
	for c in ObservabilityStoreReady ObservabilityRulesReady ObservabilityCollectorReady ObservabilityGrafanaReady AlertDetectionConfigured; do
		echo "$c|True|2|available"
	done ;;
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
	rm -f "$tmp/calls"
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
ROOT_UID="" CLAIM="claim-1|kubeneuron|root-old|" CLAIM_NOW="claim-1|" install || fail "the install failed where the installation's uid could not be read"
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
