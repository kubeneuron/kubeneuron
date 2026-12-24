#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# A cleanup Pod may run only after the mount list is known. Only a single
# successful reading of that Pod on the intended node can clear the mark.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cat >"$tmp/kubectl" <<'MOCK'
#!/usr/bin/env bash
set -eu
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
	echo '{"items":[{"metadata":{"name":"node-a","uid":"node-1","resourceVersion":"1","annotations":{"kubeneuron.io/agent-data-u1":"true"}}}]}' ;;
'get pods -A --field-selector spec.nodeName=node-a -o json')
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
	jq -e '.spec.nodeName == "node-a"' >/dev/null
	if [[ $test_case == create-error ]]; then echo private-write-error >&2; exit 1; fi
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

export test_case run
for test_case in root-wait controller-wait agent-wait journal nodes objects pvc-wait ok recover create-error delete-error mount-object mount-error mount-blank mount-null mount-truncated conflict other-pod other-node; do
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
		pvc-wait) grep -Fq 'Could not confirm that PVC kube-neuron/kubeneuron-controller-state is gone:' "$run/out" || fail ;;
		*) grep -Fq 'Once the installation and any PVC that is being deleted are gone, run the same uninstall again.' "$run/out" || fail ;;
		esac
		if [[ $test_case == objects || $test_case == pvc-wait ]]; then
			[[ -e $run/cleared ]] || fail
		else
			grep -Fq 'was not confirmed on: node-a' "$run/out" || fail
			if grep -q ' create ' "$run/calls"; then fail; fi
		fi
		continue ;;
	esac
	grep -Fq 'get pods -A --field-selector spec.nodeName=node-a' "$run/calls" || fail
	case $test_case in
	create-error)
		[[ $status == 4 && ! -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		grep -Fq private-write-error "$run/out" || fail
		grep -Fq 'was not confirmed on: node-a' "$run/out" || fail ;;
	delete-error)
		[[ $status == 0 && -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		grep -Fq private-write-error "$run/out" || fail
		grep -Fq 'Check for remaining cleanup Pods in kube-neuron.' "$run/out" || fail ;;
	ok|recover)
		[[ $status == 0 && -e $run/cleared && -e $run/pod-deleted ]] || fail
		grep -Fq 'Emptied /var/lib/kube-neuron on 1 node.' "$run/out" || fail
		if [[ $test_case == recover ]]; then
			[[ -e $run/retry && -s $run/waits ]] || fail
			[[ $(grep -c 'get pod kubeneuron-agent-cleanup-a' "$run/calls") == 3 ]] || fail
		fi ;;
	*)
		[[ $status == 4 && ! -e $run/cleared && ! -e $run/pod-deleted ]] || fail
		grep -Fq 'was not confirmed on: node-a' "$run/out" || fail
		if [[ $test_case == mount-* ]]; then
			if grep -q ' create ' "$run/calls"; then fail; fi
		else
			[[ -s $run/waits ]] || fail
		fi ;;
	esac
done
echo 'uninstall cleanup reads: ok'
