#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The installer run again on an existing installation adds the members its
# policy pack gained since the installation was created, says so, and records
# the pack revision on the root; a member the person deleted stays deleted,
# and a second run changes nothing. A first install, or one after an
# uninstall, creates its pack next to playbooks and policies of the user's own
# and stops at an object that is in the pack's way. Runs the installer against
# a kubectl stand-in, without a cluster.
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
# The objects of the installation's pack exist unless named in $T/absent;
# the root's pack is PACK and its revision is in $T/revision. With FRESH there
# is no root, and $T/ownership lists the playbooks and policies that name it.
ref() { awk '/^---$/ { n="" } /^kind: / { k=tolower($2) } /^  name: / && !n { n=$2; print k ".kubeneuron.io/" n }' "$1"; }
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
" get kubeneuron kubeneuron -o json ")
	[[ -z ${FRESH:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io "$3"
	root '.metadata.labels = {"kubeneuron.io/policy-pack": $pack} |
		.metadata.annotations = {"kubeneuron.io/policy-pack-revision": $revision}' \
		--arg pack "${PACK:-}" --arg revision "$(cat "$T/revision")" ;;
" get gpuplaybooks "*" -o json "|" get gpuremediationpolicies "*" -o json ")
	! grep -Fxq "$3" "$T/absent" || not_found "$2.kubeneuron.io" "$3"
	object "$3" "" '.spec.kubeNeuronRef = $owner | .metadata.labels["kubeneuron.io/policy-pack-version"] = "1"' --arg owner "${OWNER:-kubeneuron}" ;;
*" get gpuplaybooks,gpuremediationpolicies -o go-template="*) cat "$T/ownership" ;;
*" annotate kubeneuron kubeneuron --overwrite kubeneuron.io/policy-pack-revision="*) echo "${@: -1}" | cut -d= -f2 >"$T/revision" ;;
*" create --dry-run=client -f "*" -o name "*) ref "$4" ;;
*" create --dry-run=server "*) [[ -n ${FRESH:-} ]] || exit 1 ;;
*" create -f - "|*" replace -f - ") cat >/dev/null ;;
*" create -f "*)
	[[ -z ${CREATE_FAILS:-} ]] || exit 1
	r=$(ref "$3")
	echo "$r" >>"$T/created"
	[[ -z ${FRESH:-} ]] || exit 0
	grep -Fxv "${r##*/}" "$T/absent" >"$T/absent.new" || true
	mv "$T/absent.new" "$T/absent" ;;
*" get "*".kubeneuron.io/"*" --ignore-not-found -o "*)
	n=${2##*/}
	grep -Fxq "$n" "$T/absent" || { [[ $5 == name ]] && echo "$2" || echo spec; } ;;
*" apply -f - "*|*" create --save-config -f - "*) read_apply >/dev/null ;;
*" rollout status "*) ;;
*"range \$i,\$c := "*) printf 0 ;;
*" get nodes -o name "*) printf 'node/a\nnode/b\n' ;;
*" get nodes -l "*) echo node/b ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
export T=$tmp

# upgrade REVISION ABSENT...: a run on an installation at REVISION ("" for
# none) that lacks the named objects.
upgrade() {
	printf '%s' "$1" >"$tmp/revision"
	shift
	printf '%s\n' "$@" >"$tmp/absent"
	rm -f "$tmp/created" "$tmp/root"
	touch "$tmp/created"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
created() { paste -sd' ' "$tmp/created"; }
cloud=gpuremediationpolicy.kubeneuron.io/kubeneuron-cloud-ecc-dbe-history
baseline=gpuremediationpolicy.kubeneuron.io/kubeneuron-ecc-dbe-history

# From v1.0.0-rc.2: the cloud pack's new member is added and announced, the
# revision recorded; a member of rc.2's pack that the person deleted stays
# deleted.
export PACK=cloud
upgrade "" kubeneuron-cloud-ecc-dbe-history kubeneuron-cloud-thermal || fail "the upgrade from rc.2 failed"
[[ $(created) == "$cloud" ]] || fail "created [$(created)], want only $cloud"
grep -Fq "Added $cloud: new in the cloud pack since this installation was created." "$tmp/out" || fail "the added policy is not announced"
grep -Fq "Missing gpuremediationpolicy.kubeneuron.io/kubeneuron-cloud-thermal (pack version 1); preserving deletion." "$tmp/out" ||
	fail "the deleted rc.2 policy is not reported as kept deleted"
! grep -Fq "Missing $cloud" "$tmp/out" || fail "the added policy is reported as deleted"
[[ $(cat "$tmp/revision") == 2 ]] || fail "the revision is $(cat "$tmp/revision"), want 2"

# Again: nothing to add, nothing announced.
upgrade 2 kubeneuron-cloud-thermal || fail "the second run failed"
[[ -z $(created) ]] || fail "the second run created $(created)"
! grep -q '^Added ' "$tmp/out" || fail "the second run announced an addition"

# The person deletes the new member after the upgrade: it stays deleted.
upgrade 2 kubeneuron-cloud-ecc-dbe-history || fail "the run after the person deleted the new policy failed"
[[ -z $(created) ]] || fail "the policy the person deleted was created again: $(created)"
grep -Fq "Missing $cloud (pack version 1); preserving deletion." "$tmp/out" || fail "the deleted new policy is not reported as kept deleted"

# Installed from main before the revision was recorded: the member is there,
# only the revision is recorded.
upgrade "" || fail "the run on an installation without a revision that has the member failed"
[[ -z $(created) ]] || fail "created $(created) on an installation that has it"
[[ $(cat "$tmp/revision") == 2 ]] || fail "the revision was not recorded"

# A member of the same name owned by another installation stops the run.
if OWNER=other upgrade "" || [[ -n $(created) ]]; then fail "a policy of another installation was taken over"; fi
grep -Fq "Conflicting recovery object $cloud belongs to other." "$tmp/out" || fail "no conflict message"

# A failed creation leaves the revision, so that the next run tries again.
if CREATE_FAILS=1 upgrade "" kubeneuron-cloud-ecc-dbe-history; then fail "a failed creation was not reported"; fi
[[ -z $(cat "$tmp/revision") ]] || fail "the revision was recorded although the creation failed"

# The bare-metal-alpha pack: the same, with its own member.
PACK=bare-metal-alpha upgrade "" kubeneuron-ecc-dbe-history || fail "the bare-metal-alpha upgrade failed"
[[ $(created) == "$baseline" ]] || fail "bare-metal-alpha: created [$(created)], want only $baseline"
grep -Fq "Added $baseline: new in the bare-metal-alpha pack since this installation was created." "$tmp/out" ||
	fail "bare-metal-alpha: the added policy is not announced"
[[ $(cat "$tmp/revision") == 2 ]] || fail "bare-metal-alpha: the revision was not recorded"
PACK=bare-metal-alpha upgrade 2 kubeneuron-ecc-dbe-history || fail "the bare-metal-alpha re-run failed"
[[ -z $(created) ]] || fail "bare-metal-alpha: the policy the person deleted was created again"

# An installation whose policies the installer does not keep gets nothing.
PACK="" upgrade "" kubeneuron-cloud-ecc-dbe-history kubeneuron-ecc-dbe-history || fail "the run without a pack failed"
[[ -z $(created) ]] || fail "created $(created) for an installation without a pack"
[[ -z $(cat "$tmp/revision") ]] || fail "recorded a revision for an installation without a pack"

# fresh OWNERSHIP [FLAG...]: a run without a root, on a cluster where the
# playbooks and policies of OWNERSHIP name the installation. Each line is
# KIND/NAME and the labels installed-by, installation and policy-pack.
fresh() {
	printf '%s' "$1" >"$tmp/ownership"
	shift
	sed -E 's|^[^/]*/([^ ]*) .*|\1|' "$tmp/ownership" >"$tmp/there"
	sed 's|.*/||' "$tmp/pack" | grep -Fxvf "$tmp/there" >"$tmp/absent" || true
	rm -f "$tmp/created" "$tmp/root"
	touch "$tmp/created"
	FRESH=1 PATH="$tmp/bin:$PATH" bash deploy/install.sh --admin "" "$@" >"$tmp/out" 2>&1
}
none="<no value> <no value> <no value>"
own="GPUPlaybook/my-drain - - -
GPURemediationPolicy/my-policy $none
"
printf '\n' >"$tmp/pack"

for option in cloud bare-metal-alpha; do
	pack=$option member=GPURemediationPolicy/kubeneuron-cloud-xid-app
	[[ $option == cloud ]] || pack=baseline member=GPURemediationPolicy/kubeneuron-xid-app
	other=baseline
	[[ $pack == cloud ]] || other=cloud

	# Nothing there: the whole pack is created.
	fresh "" --policy-pack "$option" || fail "$option: the first install failed"
	cp "$tmp/created" "$tmp/pack"
	grep -Fxq "gpuremediationpolicy.kubeneuron.io/${member##*/}" "$tmp/pack" || fail "$option: the first install did not create $member"
	! grep -Eq 'Keeping|Resuming interrupted' "$tmp/out" || fail "$option: the first install spoke of objects that were there"

	# A playbook and a policy of the user's own: the same, and both are named.
	fresh "$own" --policy-pack "$option" || fail "$option: the install next to the user's own objects failed"
	diff "$tmp/pack" "$tmp/created" || fail "$option: not the whole pack was created next to the user's own objects"
	for object in GPUPlaybook/my-drain GPURemediationPolicy/my-policy; do
		grep -Fq "Keeping $object: " "$tmp/out" || fail "$option: $object is not named as kept"
	done
	! grep -Fq 'Resuming interrupted' "$tmp/out" || fail "$option: the user's own objects were taken for an interrupted install"

	# An interrupted install left a member: the others are created.
	fresh "$own$member install-sh kubeneuron $pack
" --policy-pack "$option" || fail "$option: resuming an interrupted install failed"
	diff <(grep -Fxv "gpuremediationpolicy.kubeneuron.io/${member##*/}" "$tmp/pack" | sort) <(sort "$tmp/created") || fail "$option: resuming did not create the other members"
	grep -Fq "Resuming interrupted installation of $pack for kubeneuron" "$tmp/out" || fail "$option: resuming is not announced"

	# In the way: an object with a member's name and without the labels of
	# install.sh, one of the same labels for another pack, one for another
	# installation, one without the installation's label. Nothing of the pack
	# is created.
	while IFS='|' read -r line message; do
		if fresh "$own$line
" --policy-pack "$option"; then fail "$option: the install went on although $line was there"; fi
		[[ -z $(created) ]] || fail "$option: created $(created) although $line was there"
		grep -Fq "Conflicting recovery object ${line%% *}: $message" "$tmp/out" || fail "$option: no conflict message for $line"
		grep -Fq "delete it with: kubectl delete ${line%% *}. Then run install.sh again." "$tmp/out" || fail "$option: no next step for $line"
	done <<-CASES
		$member $none|the $pack pack has an object of this name
		$member - - -|the $pack pack has an object of this name
		GPUPlaybook/kubeneuron-left install-sh kubeneuron $other|its labels say
		GPUPlaybook/left install-sh other $pack|its labels say
		GPUPlaybook/left install-sh <no value> $pack|its labels say
	CASES
done

echo "install pack revision: OK"
