#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# --allow-node-level-actions: it adds the permission to the operator, on a
# fresh install and on an existing installation, and changes nothing of the
# installation; a re-run without it keeps the permission; =false is refused
# with the page that says how to take it back; --policy-pack
# bare-metal-alpha still turns on both permissions; the summary says what
# the operator allows and what the installation asks for. Runs the installer
# against a kubectl stand-in, without a cluster.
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
case " $* " in
" get crd/"*".kubeneuron.io "*) echo True ;;
*" get --raw=/version "*) echo '{"gitVersion":"v1.33.0"}' ;;
# The installation's node-level actions: EXISTING's, or what the installer
# applied.
" get kubeneuron kubeneuron -o json ")
	[[ -n ${EXISTING:-} || -e $T/root ]] || not_found kubeneurons.kubeneuron.io kubeneuron
	asked=${EXISTING:-false}
	! grep -q '^    nodeLevelActions: true$' "$T/applied.yaml" || asked=true
	root '.spec.safety.nodeLevelActions = $asked' --argjson asked "$asked" ;;
# The operator's arguments: OPERATOR_ARGS until install.sh applies its
# Deployment, then the node-level actions flag of what it applied or added.
# OPERATOR_UNREAD: the read of them for the summary, after the API token's
# check of the installation, fails; HOW as refused, blank or cut.
*" get deployment kubeneuron-operator -o json ")
	echo read >>"$T/operator-reads"
	if [[ $(wc -l <"$T/operator-reads" | tr -d ' ') == "${OPERATOR_UNREAD:-}" ]]; then
		case $HOW in
		refused) echo "raw API failure" >&2; exit 1 ;;
		blank) exit 0 ;;
		cut) printf '{"metadata":{"name":"'; exit 0 ;;
		esac
	fi
	if grep -q '^  name: kubeneuron-operator$' "$T/applied.yaml"; then
		cat "$T/applied.yaml" "$T/operator-patches" | grep -o -- '--allow-node-level-actions[=a-z]*' || true
	else
		printf '%s\n' "${OPERATOR_ARGS:-}"
	fi | jq -Rs . >"$T/operator-args"
	deployment kubeneuron-operator kube-neuron '.spec.template.spec.containers[0].args = ($args[0] | split("\n"))' --slurpfile args "$T/operator-args" ;;
*" patch deployment kubeneuron-operator "*) echo "$*" >>"$T/operator-patches" ;;
*" patch kubeneuron "*) echo "$*" >>"$T/patches" ;;
*" get nodes -o name "*) printf 'node/a\nnode/b\n' ;;
*" get nodes -l "*) echo node/b ;;
*" apply -f - "*|*" create --save-config -f - "*) { read_apply; echo ---; } >>"$T/applied.yaml" ;;
*" apply -f "*) { cat "$3"; echo ---; } >>"$T/applied.yaml" ;;
*"range \$i,\$c := "*) printf 0 ;;
*) cluster_answer "$@" ;;
esac
exit 0
MOCK
chmod +x "$tmp/bin/kubectl"
export T=$tmp

install() { # $@ = flags; the environment sets the cluster
	rm -f "$tmp/applied.yaml" "$tmp/patches" "$tmp/operator-patches" "$tmp/operator-reads" "$tmp/root"
	touch "$tmp/applied.yaml" "$tmp/patches" "$tmp/operator-patches"
	PATH="$tmp/bin:$PATH" bash deploy/install.sh --admin "" "$@" >"$tmp/out" 2>&1
}
fail() { echo "$1" >&2; cat "$tmp/out" >&2; exit 1; }
# The checks read plain's output with grep ... <(plain): in a pipeline,
# grep -q would leave at its match, sed could still be writing and die of
# SIGPIPE, and pipefail would report that as the check's result.
plain() { sed $'s/\e\\[[0-9;]*m//g' "$tmp/out"; }
allowed() { grep -Fq -- '--allow-node-level-actions=true' "$tmp/operator-patches"; }
installation() { yq 'select(.kind == "KubeNeuron")' "$tmp/applied.yaml"; }
summary() { plain | grep -F '  Node-level actions  ' || true; }
docs="see docs/install.md#allow-node-level-actions-on-a-cloud-cluster"
warning="WARNING: --allow-node-level-actions allows node-level actions on the operator, for every installation in this cluster. An installation uses them only once its spec.safety.nodeLevelActions and spec.agent.hostTooling are set; then a recovery policy can reboot a node and reset its GPUs, and the agent runs privileged. This does not change this installation, and its execution mode stays as it is."

# A fresh install with the flag: the operator gets the permission, with the
# warning; the installation is the one a plain install creates.
install || fail "a fresh install without the flag failed"
installation >"$tmp/plain-installation"
! allowed || fail "a fresh install without the flag allowed node-level actions"
# A fresh install records the revision of its pack (test-install-pack-revision.sh).
[[ $(installation | yq '.metadata.annotations["kubeneuron.io/policy-pack-revision"]') == 2 ]] || fail "a fresh cloud install did not record its pack revision"
[[ $(summary) == "  Node-level actions  not allowed by the operator" ]] || fail "wrong summary without the flag: $(summary)"
for flag in --allow-node-level-actions --allow-node-level-actions=true; do
	install "$flag" || fail "a fresh install with $flag failed"
	allowed || fail "$flag did not allow node-level actions on the operator"
	grep -Fxq "$warning" <(plain) || fail "no warning for $flag"
	installation | diff "$tmp/plain-installation" - >/dev/null || fail "$flag changed the installation it created"
	[[ $(summary) == "  Node-level actions  allowed by the operator; not turned on for this installation (spec.safety.nodeLevelActions): $docs" ]] ||
		fail "wrong summary with $flag: $(summary)"
done

# An existing installation with the flag: the operator gets the permission;
# the installation gets only its images.
EXISTING=false install --allow-node-level-actions || fail "the flag on an existing installation failed"
allowed || fail "the flag did not allow node-level actions on an existing installation"
! grep -q 'safety\|nodeLevelActions\|executionMode\|hostTooling' "$tmp/patches" || fail "the flag changed the existing installation: $(cat "$tmp/patches")"
EXISTING=true install --allow-node-level-actions || fail "the flag on an installation that asks for node-level actions failed"
[[ $(summary) == "  Node-level actions  allowed by the operator and turned on for this installation" ]] || fail "wrong summary for both permissions: $(summary)"

# A re-run without the flag keeps the permission and takes nothing away;
# one where the operator has none says what the installation asks for.
EXISTING=false OPERATOR_ARGS=--allow-node-level-actions=true install || fail "a re-run without the flag failed"
allowed || fail "a re-run without the flag took the operator's permission away"
! grep -Fq -- "$warning" <(plain) || fail "a re-run without the flag warned"
EXISTING=true install || fail "a re-run on an installation that asks for node-level actions failed"
[[ $(summary) == "  Node-level actions  not allowed by the operator; this installation asks for them (spec.safety.nodeLevelActions): $docs" ]] ||
	fail "wrong summary when only the installation asks: $(summary)"

# The operator's arguments are read again for the summary. When that read
# fails, the summary says so, and what the installation asks for: it does not
# say what the operator allows.
for asked in false true; do
	EXISTING=$asked install --allow-node-level-actions || fail "the flag on an existing installation failed"
	last=$(wc -l <"$tmp/operator-reads" | tr -d ' ')
	turned="turned on"
	[[ $asked == true ]] || turned="not turned on"
	for how in refused blank cut; do
		EXISTING=$asked OPERATOR_UNREAD=$last HOW=$how install --allow-node-level-actions || fail "the summary's read of the operator ($how) ended the installer"
		[[ $(summary) == "  Node-level actions  $turned for this installation (spec.safety.nodeLevelActions); this run could not read whether the operator allows them: $docs" ]] ||
			fail "wrong summary when the operator could not be read ($how, $asked): $(summary)"
		if grep -Fq "raw API failure" "$tmp/out"; then fail "kubectl's error is printed ($how)"; fi
	done
done

# =false and any other value stop the installer before it applies anything.
if install --allow-node-level-actions=false; then fail "--allow-node-level-actions=false was accepted"; fi
grep -Fq "ERROR: --allow-node-level-actions=false is not supported: the operator is shared by every installation in this cluster. To take the permission back, see docs/install.md#take-the-operator-permission-back" <(plain) ||
	fail "no explanation for --allow-node-level-actions=false"
[[ ! -s $tmp/applied.yaml ]] || fail "the installer applied objects before refusing =false"
if install --allow-node-level-actions=yes; then fail "--allow-node-level-actions=yes was accepted"; fi
if install --uninstall --allow-node-level-actions; then fail "--allow-node-level-actions was accepted with --uninstall"; fi

# --policy-pack bare-metal-alpha on a fresh install still turns on both.
install --policy-pack bare-metal-alpha || fail "a fresh bare-metal-alpha install failed"
allowed || fail "bare-metal-alpha did not allow node-level actions on the operator"
[[ $(installation | yq '.spec.safety.nodeLevelActions') == true ]] || fail "bare-metal-alpha did not turn on node-level actions for the installation"
[[ $(installation | yq '.metadata.annotations["kubeneuron.io/policy-pack-revision"]') == 2 ]] || fail "a fresh bare-metal-alpha install did not record its pack revision"
! grep -Fq -- "$warning" <(plain) || fail "bare-metal-alpha printed the flag's warning"
[[ $(summary) == "  Node-level actions  allowed by the operator and turned on for this installation" ]] || fail "wrong summary for bare-metal-alpha: $(summary)"

# The page the messages name has both sections.
for anchor in allow-node-level-actions-on-a-cloud-cluster take-the-operator-permission-back; do
	grep -E '^#+ ' docs/install.md | sed -E 's/^#+ //' | tr '[:upper:]' '[:lower:]' | tr ' ' - | tr -cd 'a-z0-9-\n' | grep -Fxq "$anchor" ||
		{ echo "docs/install.md has no section #$anchor" >&2; exit 1; }
done

echo "install --allow-node-level-actions: ok"
