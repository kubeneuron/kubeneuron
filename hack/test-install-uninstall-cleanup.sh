#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# A cleanup Pod may run only after the mount list is known. Only a single
# successful reading of that Pod on the intended node can clear the mark.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -eu
T=$run
source "$STAND_IN"
missing() {
	printf 'Error from server (NotFound): %s "%s" not found\n' "$1" "$2" >&2
	exit 1
}
pod() {
	printf '{"metadata":{"name":"kubeneuron-agent-cleanup-a","namespace":"kube-neuron","uid":"%s","resourceVersion":"2"},"spec":{"nodeName":"%s"},"status":{"phase":"%s"}}\n' "$1" "$2" "$3"
}
echo "$*" >>"$run/calls"
if [[ -e $run/deleted ]]; then
	case "$test_case:$*" in
	root-wait:'get kubeneuron kubeneuron '*|controller-wait:*'get deployment kubeneuron-controller '*|\
	agent-wait:*'get pods -l '*agent-detect*|journal:'get nodes -l '*|nodes:'get nodes -o json'|\
	objects:'get gpuplaybooks '*|pvc-wait:*'get pvc kubeneuron-controller-state '*)
		if [[ $test_case != pvc-wait || -e $run/pvc-deleted ]]; then
			echo private-read-error >&2
			exit 1
		fi ;;
	esac
fi
case "$*" in
version) ;;
'get kubeneuron kubeneuron -o json')
	[[ ! -e $run/deleted ]] || missing kubeneurons.kubeneuron.io kubeneuron
	if [[ $test_case == no-image ]]; then
		echo '{"metadata":{"name":"kubeneuron","uid":"u1","resourceVersion":"1"},"spec":{"namespace":"kube-neuron","agent":{}}}'
		exit 0
	fi
	echo '{"metadata":{"name":"kubeneuron","uid":"u1","resourceVersion":"1"},"spec":{"namespace":"kube-neuron","agent":{"image":"example.invalid/agent"}}}' ;;
'-n kube-neuron get pvc '*)
	if [[ $test_case == pvc-wait && $5 == kubeneuron-controller-state ]]; then
		echo '{"metadata":{"name":"kubeneuron-controller-state","namespace":"kube-neuron","uid":"pvc-1","resourceVersion":"1","ownerReferences":[{"uid":"u1"}]}}'
	else
		missing persistentvolumeclaims "$5"
	fi ;;
'delete --raw /api/v1/namespaces/kube-neuron/persistentvolumeclaims/kubeneuron-controller-state -f -')
	jq -e '.preconditions.uid == "pvc-1"' >/dev/null
	touch "$run/pvc-deleted" ;;
'-n kube-neuron get secret '*) missing secrets "$5" ;;
'-n kube-neuron get deployment '*) missing deployments.apps "$5" ;;
'get nodes -o json')
	nodes='{"metadata":{"name":"node-a","uid":"node-1","resourceVersion":"1","annotations":{"kubeneuron.io/agent-data-u1":"true"}}}'
	if [[ $test_case == create-many ]]; then
		nodes+=',{"metadata":{"name":"node-b","uid":"node-2","resourceVersion":"1","annotations":{"kubeneuron.io/agent-data-u1":"true"}}}'
	fi
	printf '{"items":[%s]}\n' "$nodes" ;;
'get pods -A --field-selector spec.nodeName=node-'[ab]' -o json')
	case $test_case in
	mount-object) echo '{"items":{}}' ;;
	mount-error) echo '{"items":[]}'; echo 'private-read-error' >&2; exit 1 ;;
	mount-null) echo null ;;
	mount-blank) ;;
	mount-truncated) echo '{"items":' ;;
	*) echo '{"items":[]}' ;;
	esac ;;
'delete --raw /apis/kubeneuron.io/v1alpha1/kubeneurons/kubeneuron -f -')
	jq -e '.preconditions.uid == "u1"' >/dev/null
	touch "$run/deleted" ;;
'-n kube-neuron create -f - -o json')
	if [[ $test_case == create-many ]]; then
		jq -er '.spec.nodeName' >>"$run/attempts"
		exit 1
	fi
	jq -e '.spec.nodeName == "node-a"' >/dev/null
	if [[ $test_case == create-error ]]; then echo private-write-error >&2; exit 1; fi
	if [[ $test_case == create-other-node ]]; then pod pod-1 node-b Pending; exit 0; fi
	if [[ $test_case == create-two ]]; then pod pod-1 node-a Pending; fi
	pod pod-1 node-a Pending ;;
'-n kube-neuron get pod kubeneuron-agent-cleanup-a '*)
	case $test_case in
	conflict) pod pod-1 node-a Failed; pod pod-1 node-a Succeeded ;;
	other-pod) pod pod-2 node-a Succeeded ;;
	other-node) pod pod-1 node-b Succeeded ;;
	recover)
		if [[ ! -e $run/retry ]]; then
			touch "$run/retry"
			pod pod-1 node-a Succeeded
			exit 1
		fi
		pod pod-1 node-a Succeeded ;;
	*) pod pod-1 node-a Succeeded ;;
	esac ;;
'delete --raw /api/v1/namespaces/kube-neuron/pods/kubeneuron-agent-cleanup-a -f -')
	jq -e '.preconditions.uid == "pod-1"' >/dev/null
	if [[ $test_case == delete-error ]]; then echo private-write-error >&2; exit 1; fi
	touch "$run/pod-deleted" ;;
'annotate node node-a kubeneuron.io/agent-data-u1-') touch "$run/cleared" ;;
*'get '*' -o json') echo '{"items":[]}' ;;
*) echo "$*" >>"$run/unexpected"; exit 9 ;;
esac
MOCK
chmod +x "$tmp/kubectl"
# Advance the shell's clock between reads. A first retry still fits inside
# the real deadline, even if calls take longer on a busy runner.
cat >"$tmp/clock" <<'CLOCK'
sleep() { echo wait >>"$run/waits"; SECONDS=$((SECONDS + 30)); }
CLOCK

export test_case run STAND_IN="$PWD/hack/install-stand-in.sh"
for test_case in root-wait controller-wait agent-wait journal nodes objects pvc-wait ok recover create-two create-other-node create-error create-many no-image delete-error mount-object mount-error mount-blank mount-null mount-truncated conflict other-pod other-node; do
	run=$tmp/$test_case
	mkdir "$run"
	status=0
	PATH="$tmp:$PATH" BASH_ENV="$tmp/clock" "$BASH" deploy/install.sh --uninstall --delete-data --yes \
		--skip-open-incident-check >"$run/out" 2>&1 || status=$?
	fail() { echo "FAIL: $test_case (status $status)" >&2; cat "$run/calls" "$run/out" >&2; exit 1; }
	[[ -f $run/deleted && ! -s $run/unexpected ]] || fail
	if grep -q private-read-error "$run/out"; then fail; fi
	case $test_case in
	root-wait|controller-wait|agent-wait|journal|nodes|objects|pvc-wait)
		[[ $status == 1 ]] || fail
		case $test_case in
		root-wait) grep -Fq 'Could not confirm that installation kubeneuron is gone:' "$run/out" || fail ;;
		pvc-wait)
			if grep -Fq 'deleted SQLite PVC' "$run/out"; then fail; fi
			grep -Fq 'Could not confirm that PVC kube-neuron/kubeneuron-controller-state is gone:' "$run/out" || fail ;;
		*) grep -Fq 'Once the installation and any PVC that is being deleted are gone, run the same uninstall again.' "$run/out" || fail ;;
		esac
		if [[ $test_case == objects || $test_case == pvc-wait ]]; then
			[[ -e $run/cleared ]] || fail
		else
			grep -Fq 'was not confirmed on: node-a' "$run/out" || fail
			if grep -q ' create ' "$run/calls" || grep -Fq 'Check for remaining cleanup Pods' "$run/out"; then fail; fi
		fi
		continue ;;
	esac
	if [[ $test_case == no-image ]]; then
		[[ $status == 4 ]] || fail
		grep -Fq 'agent image could not be determined' "$run/out" || fail
		if grep -Fq ' create ' "$run/calls" || grep -Fq 'Check for remaining cleanup Pods' "$run/out"; then fail; fi
		continue
	fi
	grep -Fq 'get pods -A --field-selector spec.nodeName=node-a' "$run/calls" || fail
	case $test_case in
	create-error|create-two|create-other-node|create-many)
		grep -Fq ' create -f - -o json' "$run/calls" || fail
		grep -Fq 'Emptied /var/lib/kube-neuron on 0 nodes.' "$run/out" || fail
		if [[ $test_case == create-many ]]; then
			[[ $(sort "$run/attempts") == $'node-a\nnode-b' ]] || fail
			grep -Fq 'was not confirmed on: node-a, node-b' "$run/out" || fail
		fi
		[[ $status == 4 && ! -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		if [[ $test_case == create-error ]]; then grep -Fq private-write-error "$run/out" || fail; fi
		if grep -Fq 'get pod kubeneuron-agent-cleanup-a' "$run/calls"; then fail; fi
		[[ $(grep -Fc 'Check for remaining cleanup Pods in kube-neuron.' "$run/out") == 1 ]] || fail
		grep -Fq 'was not confirmed on: node-a' "$run/out" || fail ;;
	delete-error)
		[[ $status == 0 && -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		grep -Fq private-write-error "$run/out" || fail
		[[ $(grep -Fc 'Check for remaining cleanup Pods in kube-neuron.' "$run/out") == 1 ]] || fail ;;
	ok|recover)
		if grep -Fq "Check for remaining cleanup Pods" "$run/out"; then fail; fi
		[[ $status == 0 && -e $run/cleared && -e $run/pod-deleted ]] || fail
		grep -Fq 'Emptied /var/lib/kube-neuron on 1 node.' "$run/out" || fail
		# A read inside a wait has the shorter limit.
		for read in 'get kubeneuron kubeneuron' 'get deployment kubeneuron-controller' 'get pods -l .*component=controller,.*' \
			'get pods -l .*agent-detect.*' 'get pod kubeneuron-agent-cleanup-a'; do
			grep -Eq "^5s (-n kube-neuron )?$read -o json\$" "$run/limits" || { cat "$run/limits" >&2; echo "no limit of 5 seconds: $read" >&2; fail; }
		done
		if grep -E '^30s .*(component=controller,|cleanup-a)' "$run/limits" >&2; then fail; fi
		if [[ $test_case == recover ]]; then
			[[ -e $run/retry && -s $run/waits ]] || fail
			[[ $(grep -c 'get pod kubeneuron-agent-cleanup-a' "$run/calls") == 3 ]] || fail
		fi ;;
	*)
		[[ $status == 4 && ! -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		grep -Fq 'was not confirmed on: node-a' "$run/out" || fail
		if [[ $test_case == mount-* ]]; then
			if grep -q ' create ' "$run/calls" || grep -Fq 'Check for remaining cleanup Pods' "$run/out"; then fail; fi
		else
			[[ -s $run/waits ]] || fail
		fi ;;
	esac
done
echo 'uninstall cleanup reads: ok'
