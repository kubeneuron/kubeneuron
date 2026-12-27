#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Uninstall reads both the installer and legacy selectors before deleting
# anything of that kind. Neither partial output nor a successful second
# list makes a failed list usable. Exercise the full script with a stub.
#
#   hack/test-install-uninstall-selectors.sh

set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
export STAND_IN="$PWD/hack/install-stand-in.sh"

cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -eu
T=$STATE
source "$STAND_IN"
not_found() {
	printf 'Error from server (NotFound): %s "%s" not found\n' "$1" "$2" >&2
	exit 1
}
unexpected() {
	echo "$*" >>"$STATE/unexpected"
	exit 9
}
# The installation is gone. One object of each label generation remains.
item() {
	jq -nc --arg name "$1" --arg uid "$2" --arg version "$3" '
		{metadata:{name:$name, uid:$uid, resourceVersion:$version,
			labels:({"kubeneuron.io/installed-by":"install-sh"} +
				(if $name == "current" then {"kubeneuron.io/installation":"kubeneuron"} else {} end))},
		 spec:{kubeNeuronRef:"kubeneuron"}}'
}
case "$*" in
version) ;;
"get kubeneuron kubeneuron -o json") not_found kubeneurons.kubeneuron.io kubeneuron ;;
"-n kube-neuron get pvc "*) not_found persistentvolumeclaims "$5" ;;
"-n kube-neuron get secret "*) not_found secrets "$5" ;;
"-n kube-neuron get deployment "*) not_found deployments.apps "$5" ;;
# A failed list is an error here, not a kind that this cluster does not have.
"get crd $RESOURCE.kubeneuron.io -o json")
	jq -nc --arg name "$3" '{metadata:{name:$name}}' ;;
"get kubeneuron -"*|"get pods "*|"get nodes "*|"-n kube-neuron get pods "*|"get deployments --all-namespaces "*)
	echo '{"items":[]}' ;;
"get gpuplaybooks -l "*|"get gpuremediationpolicies -l "*)
	if [[ $2 != "$RESOURCE" ]]; then echo '{"items":[]}'; exit 0; fi
	case "$4" in
	kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation=kubeneuron) name=current ;;
	kubeneuron.io/installed-by=install-sh,!kubeneuron.io/installation) name=legacy ;;
	kubeneuron.io/installed-by!=install-sh|kubeneuron.io/installed-by=install-sh,kubeneuron.io/installation,kubeneuron.io/installation!=kubeneuron)
		echo '{"items":[]}'; exit 0 ;;
	*) unexpected "$@" ;;
	esac
	echo "list $name" >>"$STATE/events"
	[[ $CASE != "$name-fail" ]] || exit 1
	printf '{"items":[%s]}\n' "$(item "$name" "uid-$name" 7)"
	[[ $CASE != "$name-output-fail" ]] || exit 1 ;;
"get $RESOURCE current -o json"|"get $RESOURCE legacy -o json")
	echo "read $3" >>"$STATE/events"
	uid=uid-$3
	version=7
	case "$CASE/$3" in
	gone/current) not_found "$RESOURCE.kubeneuron.io" "$3" ;;
	relabeled/current) item "$3" "$uid" "$version" | jq 'del(.metadata.labels["kubeneuron.io/installed-by"])'; exit ;;
	stale-uid/current) uid=another ;;
	stale-version/legacy) version=8 ;;
	esac
	item "$3" "$uid" "$version" ;;
"delete --raw /apis/kubeneuron.io/v1alpha1/$RESOURCE/"*" -f -")
	echo "delete $3" >>"$STATE/events"
	jq -er '.preconditions | "match \(.uid) \(.resourceVersion)"' >>"$STATE/events" ;;
*) unexpected "$@" ;;
esac
MOCK
chmod +x "$tmp/bin/kubectl"
ln -s kubectl "$tmp/bin/curl"

fail() {
	echo "FAIL $resource $testcase: $*" >&2
	cat "$tmp/output" "$tmp/events" >&2
	exit 1
}

for resource in gpuplaybooks gpuremediationpolicies; do
	for testcase in current-fail current-output-fail legacy-fail legacy-output-fail success stale-uid stale-version gone relabeled; do
		: >"$tmp/events"
		status=0
		PATH="$tmp/bin:$PATH" STATE=$tmp RESOURCE=$resource CASE=$testcase \
			bash deploy/install.sh --uninstall </dev/null >"$tmp/output" 2>&1 || status=$?
		[[ ! -s $tmp/unexpected ]] || fail "unexpected command: $(cat "$tmp/unexpected")"
		case $testcase in
		*-fail)
			[[ $status == 1 ]] || fail "expected exit 1, got $status"
			grep -Fq "Uninstall stopped: could not read the $resource" "$tmp/output" || fail "missing stop line"
			grep -Fxq "list ${testcase%%-*}" "$tmp/events" || fail "failed selector was never read"
			if grep -q '^delete ' "$tmp/events"; then fail "delete after a failed selector"; fi ;;
		*)
			[[ $status == 0 ]] || fail "expected exit 0, got $status"
			{
				echo 'list current'
				echo 'list legacy'
				for name in current legacy; do
					echo "read $name"
					case "$testcase/$name" in
					gone/current)
						if grep -Eq '/current|An object that changed' "$tmp/output"; then fail "reported a vanished object"; fi ;;
					relabeled/current|stale-uid/current|stale-version/legacy)
						grep -Fq "/$name: changed since it was read" "$tmp/output" || fail "missing change notice" ;;
					*)
						echo "delete /apis/kubeneuron.io/v1alpha1/$resource/$name"
						echo "match uid-$name 7" ;;
					esac
				done
			} >"$tmp/expected"
			diff -u "$tmp/expected" "$tmp/events" || fail "unexpected reads or delete preconditions" ;;
		esac
	done
done
echo "uninstall selectors: ok"
