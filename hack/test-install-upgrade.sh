#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer run again on an existing installation: it reports Ready only
# once the operator has reported on the installation's current spec, not the
# Ready the replaced operator left, and it names a policy of the cloud pack as
# changed only when someone changed it, not for the defaults the API server
# added. Runs the installer against a kubectl stand-in, without a cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
export STAND_IN=$PWD/hack/install-stand-in.sh
cat >"$tmp/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
source "$STAND_IN"
# The kind and name of a manifest in a file, and a digest of its spec on stdin
# or in a file.
ref() { awk '/^kind: / { k=tolower($2) } /^  name: / && !n { n=$2 } END { print k ".kubeneuron.io/" n }' "$1"; }
spec() { sed -n '/^spec:/,$p' "${1:-/dev/stdin}" | cksum | cut -d' ' -f1; }
[[ $1 != apply ]] || touch "$T/applied"
case " $* " in
" version -o json ")
	printf '{\n"clientVersion":{"minor":"%s"},\n"serverVersion":{"minor":"%s"}\n}\n' "${CLIENT_MINOR:-33}" "${SERVER_MINOR:-33}" ;;
" get crd/"*".kubeneuron.io "*)
	echo "$2" >>"$T/crds"
	case ${CRD_READ:-} in
	denied) echo "raw API failure" >&2; exit 1 ;;
	pending)
		case $(wc -l <"$T/crds" | tr -d ' ') in
		1) exit 0 ;;
		2) echo False; exit 0 ;;
		esac ;;
	esac
	echo True ;;
" get --raw=/version ")
	printf '{"gitVersion":"v1.%s.0%s"}\n' "${SERVER_MINOR:-33}" "${SERVER_SUFFIX:-}"
	exit "${SERVER_VERSION_RC:-0}" ;;
*" get nodes -o name "*) printf 'node/a\nnode/b\n' ;;
*" get nodes -l "*) echo node/b ;;
*" create --dry-run=client -f "*" -o name "*)
	# The installed object: the bundled spec as the API server stored it.
	r=$(ref "$4")
	spec "$4" >"$T/spec-${r##*/}"
	echo "$r" ;;
# The API server adds the CRD's defaults; a client-side rendering has none.
*" create --dry-run=server -f - -o jsonpath={.spec} "*)
	[[ -z ${NO_DRY_RUN:-} ]] || exit 1
	echo "$(spec) defaults" ;;
*" create --dry-run=client -f "*" -o jsonpath={.spec} "*) spec "$4" ;;
*" get "*".kubeneuron.io/"*" --ignore-not-found -o jsonpath={.spec} "*)
	n=${2##*/}
	if [[ $n == "${CHANGED:-}" ]]; then echo edited; else echo "$(cat "$T/spec-$n") defaults"; fi ;;
*" get "*".kubeneuron.io/"*"policy-pack-version"*) echo 1 ;;
*" apply -f - "*) cat >/dev/null ;;
*" patch kubeneuron "*) touch "$T/patched" ;;
*" rollout status "*) ;;
*"range \$i,\$c := "*) printf 0 ;;
" get kubeneuron kubeneuron -o json ")
	# Before the update, then the replaced operator's Ready, then the new
	# operator's; not counted once the controller's rollout is read.
	polls=$(cat "$T/polls" 2>/dev/null || echo 0)
	if [[ -e $T/patched && ! -e $T/rollouts ]]; then
		polls=$((polls + 1))
		echo "$polls" >"$T/polls"
	fi
	seen=2
	((polls >= 2)) || [[ -n ${SAME_GENERATION:-} ]] || seen=1
	root '.metadata.labels = {"kubeneuron.io/policy-pack": "cloud"} |
		.metadata.annotations = {"kubeneuron.io/policy-pack-revision": "2"} |
		.status.conditions[0].observedGeneration = $seen' --argjson seen "$seen" ;;
*" get deployment kubeneuron-controller -o json ")
	# A new operator that changed only the controller's Deployment: its
	# rollout, then the rolled-out Deployment.
	rollouts=$(($(cat "$T/rollouts" 2>/dev/null || echo 0) + 1))
	echo "$rollouts" >"$T/rollouts"
	if ((rollouts < 2)) && [[ -n ${SAME_GENERATION:-} ]]; then deployment "$5" "$2" '.status.replicas = 2'; else deployment "$5" "$2"; fi ;;
*" get storageclass "*) echo '"storageclass.kubernetes.io/is-default-class": "true"' ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
export T=$tmp

upgrade() {
	rm -f "$tmp/crds" "$tmp/polls" "$tmp/rollouts" "$tmp/applied" "$tmp/patched"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }

# A new client cannot make an old cluster eligible.
if CLIENT_MINOR=35 SERVER_MINOR=28 upgrade; then fail "accepted Kubernetes 1.28"; fi
[[ ! -e $tmp/applied ]] || fail "applied resources on an unsupported cluster"
grep -Fq 'v1.28.0' "$tmp/out" || fail "missing server version"
grep -Fq '1.29' "$tmp/out" || fail "missing minimum version"

# A failed request and an unusable version both stop before applying resources.
check_unreadable_version() {
	if upgrade; then fail "accepted unreadable server version ($1)"; fi
	[[ ! -e $tmp/applied ]] || fail "applied resources after version check failed ($1)"
	for expected in 'Kubernetes server version' 'context' 'access'; do
		grep -Fq "$expected" "$tmp/out" || fail "missing '$expected' in diagnostic ($1)"
	done
}
SERVER_VERSION_RC=1 check_unreadable_version "failed request"
SERVER_MINOR=unknown check_unreadable_version "malformed version"

# A failed read stops the install instead of polling or echoing the API error.
if CRD_READ=denied upgrade; then fail "accepted an unreadable CRD"; fi
[[ $(cat "$tmp/crds") == crd/kubeneurons.kubeneuron.io ]] || fail "retried a failed CRD read"
grep -Fq 'could not read crd/kubeneurons.kubeneuron.io while waiting for Established' "$tmp/out" || fail "missing CRD diagnostic"
if grep -Fq 'raw API failure' "$tmp/out"; then fail "printed the API error"; fi

# An older client and a vendor suffix do not prevent installation at the minimum.
CRD_READ=pending CLIENT_MINOR=28 SERVER_MINOR=29 SERVER_SUFFIX=-gke.100 upgrade || fail "refused a supported server with an old client"
[[ $(cat "$tmp/crds") == 'crd/kubeneurons.kubeneuron.io
crd/kubeneurons.kubeneuron.io
crd/kubeneurons.kubeneuron.io
crd/gpuplaybooks.kubeneuron.io
crd/gpuremediationpolicies.kubeneuron.io' ]] || fail "did not wait for each CRD to be established"
[[ -e $tmp/applied ]] || fail "did not apply resources on a supported cluster"
[[ $(cat "$tmp/polls") == 2 ]] || fail "Ready was taken from the replaced operator, after $(cat "$tmp/polls") read(s)"
grep -Fq "KubeNeuron is Ready" "$tmp/out" || fail "no Ready after the new operator reported"
if grep -q "Preserving changed" "$tmp/out"; then fail "a policy nobody changed is named as changed"; fi

CHANGED=kubeneuron-cloud-ecc-dbe upgrade || fail "the upgrade with a changed policy failed"
grep -Fq "Preserving changed gpuremediationpolicy.kubeneuron.io/kubeneuron-cloud-ecc-dbe (installed label: 1; bundled version: 1)." "$tmp/out" ||
	fail "the changed policy is not named"
[[ $(grep -c "Preserving changed" "$tmp/out") == 1 ]] || fail "policies nobody changed are named as changed"

# Without a server-side dry run a policy is named only for its version label.
NO_DRY_RUN=1 upgrade || fail "the upgrade without a server-side dry run failed"
if grep -q "Preserving changed" "$tmp/out"; then fail "a policy is named as changed without a dry run to compare with"; fi

# The installation's generation stays, the controller's Deployment rolls out.
SAME_GENERATION=1 upgrade || fail "the upgrade that rolls out only the controller failed"
[[ $(cat "$tmp/rollouts") == 2 ]] || fail "Ready was reported while the controller rolled out, after $(cat "$tmp/rollouts") read(s)"
grep -Fq "KubeNeuron is Ready" "$tmp/out" || fail "no Ready after the controller rolled out"
echo "install upgrade: OK"
