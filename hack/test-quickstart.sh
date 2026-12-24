#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Runs the commands of docs/quickstart.md as a reader does: every ```sh block
# from "## Install in DryRun mode" through the end of "### Request your first
# health check", read from the page itself, in order, in one shell, on a
# cluster with no KubeNeuron installation. Asserts that each block exits 0,
# that the Quick health check is recorded blocked with HealthCheckDryRun, and
# that the Passive one is recorded completed. A block or heading that is
# added, removed or renamed fails the run until the list below is updated.
#
# The text runs as written, except for these four changes, each for the
# reason given:
#   1. curl on PATH serves the release's install.sh and install manifest
#      from local fixtures: the release URL names a published release, and
#      this test is about the candidate. The install line itself is not
#      changed. install.sh is this checkout's, the manifest is
#      config/default as the release builds it, with the operator image the
#      harness runs; the controller and agent images the installer resolves
#      for the version are the candidates, tagged with that name in the kind
#      cluster only.
#   2. The same curl serves the candidate CLI under the archive name and
#      checksum file of the page: built for this host, as no published
#      archive holds the candidate.
#   3. The port-forward block runs in the background: the page says to run
#      it in a second terminal and leave it running. Its block counts as
#      exiting 0 once it forwards.
#   4. node='<node>' names a node of this cluster: the page says to replace
#      <node> with a name from kubectl get nodes.
# Blocks that cannot run here would be listed in skip_blocks with a reason;
# none are.
# Uses an already provisioned kind cluster and operator; called by
# kind-integration.sh with local candidate images.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=hack/quiet-step.sh
source "$REPO_ROOT/hack/quiet-step.sh"
: "${KUBECONFIG:?isolated test kubeconfig required}"
: "${CONTROLLER_IMAGE:?candidate controller image required}"
: "${AGENT_IMAGE:?candidate agent image required}"
: "${OPERATOR_IMAGE:?the operator image the harness runs required}"
: "${CLUSTER_NAME:?kind cluster name required}"
KUBECTL_BIN=${KUBECTL_BIN:-kubectl}
KIND_BIN=${KIND_BIN:-kind}
DOCKER_BIN=${DOCKER_BIN:-docker}
JQ_BIN=${JQ_BIN:-jq}
KUBENEURONCTL_BIN=${KUBENEURONCTL_BIN:-$REPO_ROOT/bin/kubeneuronctl}
# Another page only for a run that shows this test failing.
page=${QUICKSTART_PAGE:-$REPO_ROOT/docs/quickstart.md}
# The headings of the part that runs and the number of sh blocks under each.
expected_sections='## Install in DryRun mode: 5
## Check GPU visibility: 1
## Open a first dry-run incident: 3
### Request your first health check: 2'
# <block number>:<reason>, for a block that cannot run here. None today.
skip_blocks=()
# The installer's default name, as the page's commands use it.
name=kubeneuron
export LC_ALL=C
work=$(mktemp -d)
chmod 700 "$work"
fail() { echo "quickstart FAIL: $*" >&2; exit 1; }
note() { echo "quickstart: $*"; }
# From here on: no image tag, background forward or directory is left.
tagged=()
forward_pid=''
# Set once the page's install line may have run: only then is the
# installation this test's own to remove.
ran=''
cleanup() {
	local status=$? ref
	if [[ -n $forward_pid ]]; then
		kill $(pgrep -P "$forward_pid" 2>/dev/null) "$forward_pid" 2>/dev/null || true
		wait "$forward_pid" 2>/dev/null || true
	fi
	if [[ -n $ran && -n $("$KUBECTL_BIN" get kubeneuron "$name" --ignore-not-found -o name 2>/dev/null) ]]; then
		bash "$REPO_ROOT/deploy/install.sh" --uninstall --delete-data --yes --skip-open-incident-check >/dev/null 2>&1 ||
			"$KUBECTL_BIN" delete kubeneuron "$name" --ignore-not-found --timeout=120s >/dev/null 2>&1 || true
	fi
	for ref in ${tagged[@]+"${tagged[@]}"}; do "$DOCKER_BIN" rmi "$ref" >/dev/null 2>&1 || true; done
	rm -rf "$work"
	exit "$status"
}
trap cleanup EXIT
for command in "$KUBECTL_BIN" "$KIND_BIN" "$DOCKER_BIN" "$JQ_BIN" awk curl sed tar; do
	command -v "$command" >/dev/null 2>&1 || fail "required command not found: $command"
done
[[ -x $KUBENEURONCTL_BIN ]] || fail "missing CLI binary $KUBENEURONCTL_BIN; run 'make kubeneuronctl' first"
real_curl=$(command -v curl)

# The part that runs, as one block per file.
awk -v blocks="$work/block" '
	/^## Install in DryRun mode$/ { on = 1 }
	!on { next }
	/^#{2,3} / && !code {
		if (last) exit
		heading = $0; order[++h] = heading; count[heading] = 0
		if (heading == "### Request your first health check") last = 1
		next
	}
	/^```sh$/ && !code { code = 1; n++; count[heading]++; file = blocks "." n; printf "" >file; next }
	/^```$/ && code { code = 0; close(file); next }
	code { print >>file }
	END {
		for (i = 1; i <= h; i++) if (count[order[i]]) printf "%s: %d\n", order[i], count[order[i]] >(blocks ".sections")
		print n >(blocks ".count")
	}' "$page"
[[ -s $work/block.sections ]] || fail "no sh blocks from \"## Install in DryRun mode\" in ${page#"$REPO_ROOT/"}"
[[ $(<"$work/block.sections") == "$expected_sections" ]] ||
	fail "the headings and blocks of ${page#"$REPO_ROOT/"} changed; update expected_sections and the changes above. Now:
$(<"$work/block.sections")"
blocks=$(<"$work/block.count")
for entry in ${skip_blocks[@]+"${skip_blocks[@]}"}; do
	if ! [[ $entry =~ ^[0-9]+:.+ ]] || ((${entry%%:*} < 1 || ${entry%%:*} > blocks)); then
		fail "malformed skip_blocks entry: $entry"
	fi
done
skipped() { local entry; for entry in ${skip_blocks[@]+"${skip_blocks[@]}"}; do [[ ${entry%%:*} == "$1" ]] && return 0; done; return 1; }

# The blocks the four changes are about, found by their text.
install_re='^curl -fsSLO (https://github\.com/kubeneuron/kubeneuron/releases/download/(v[0-9A-Za-z.+-]+)/)install\.sh && bash install\.sh --version (v[0-9A-Za-z.+-]+)$'
[[ $(<"$work/block.1") =~ $install_re && ${BASH_REMATCH[2]} == "${BASH_REMATCH[3]}" ]] ||
	fail "the first block is not the single install line this test serves: curl -fsSLO <release>/install.sh && bash install.sh --version <tag>"
release_url=${BASH_REMATCH[1]}
version=${BASH_REMATCH[2]}
archive=$(grep -Eo "kubeneuronctl-$version-[a-z0-9]+-[a-z0-9]+\\.tar\\.gz" "$work/block.2" | sort -u || true)
[[ -n $archive && $archive != *$'\n'* ]] || fail "the second block does not download one CLI archive of $version"
grep -Fq "${release_url}checksums-$version.txt" "$work/block.2" || fail "the second block does not download checksums-$version.txt"
forward_block=''
for ((i = 1; i <= blocks; i++)); do
	if grep -Eq '^kubectl -n [a-z0-9-]+ port-forward service/[a-z0-9-]+ 8080:8080$' "$work/block.$i"; then
		[[ $(wc -l <"$work/block.$i") -eq 1 && -z $forward_block ]] || fail "the port-forward is not a block of its own"
		forward_block=$i
	fi
done
[[ -n $forward_block ]] || fail "no port-forward block"
recipe_block=$(awk '/^## Install in DryRun mode$/ { on = 1 } on && /^```sh$/ { n++ } on && /^<!-- first-run-recipe -->$/ { print n + 1; exit }' "$page")
[[ -n $recipe_block && $(sed -n 1p "$work/block.$recipe_block") == "node='<node>'" ]] ||
	fail "the first-run recipe does not start with node='<node>'"
quick_block=$(grep -l -- '--profile Quick' "$work"/block.[0-9]* | sed 's/.*\.//' || true)
passive_block=$(grep -l -- '--profile Passive' "$work"/block.[0-9]* | sed 's/.*\.//' || true)
[[ $quick_block =~ ^[0-9]+$ && $passive_block =~ ^[0-9]+$ ]] || fail "not one Quick and one Passive health-check block"
# A jsonpath that names a field the installation no longer has prints
# nothing and exits 0, so this block's output is checked too.
conditions_block=$(grep -lF '.status.conditions[*]}' "$work"/block.[0-9]* | sed 's/.*\.//' || true)
[[ $conditions_block =~ ^[0-9]+$ ]] || fail "not one block that prints the installation's conditions"
# Blocks whose output can hold credentials: the installer's and any that
# reads the API token. Their output is not shown when they fail.
quiet_blocks=" 1 $(grep -lE 'get secret|_TOKEN=' "$work"/block.[0-9]* | sed 's/.*\.//' | tr '\n' ' ' || true)"

# One installation at a time.
deadline=$((SECONDS + 180))
until [[ -z $("$KUBECTL_BIN" get kubeneurons -o name) ]]; do
	((SECONDS < deadline)) || fail "another KubeNeuron installation is on the cluster"
	sleep 5
done
# The page's port, which other jobs on a shared host can hold for a while.
deadline=$((SECONDS + 180))
while (exec 3<>/dev/tcp/127.0.0.1/8080) 2>/dev/null; do
	((SECONDS < deadline)) ||
		fail "port 8080 of this host is in use; the page forwards to it: $(lsof -nP -iTCP:8080 -sTCP:LISTEN -Fc 2>/dev/null | sed -n 's/^c//p' | sort -u | paste -sd, -)"
	sleep 5
done
node=$("$KUBECTL_BIN" get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[0].metadata.name}')
[[ $node =~ ^[a-z0-9.-]+$ ]] || fail "no worker node"

# 1: the release-shaped fixtures, and the images the installer resolves.
release=$work/release
mkdir -p "$release" "$work/bin" "$work/home" "$work/downloads" "$work/out"
cp "$REPO_ROOT/deploy/install.sh" "$release/install.sh"
# As the release builds the manifest, with the operator the harness runs and
# the namespaces it has now: the installer's runs before this one keep or
# drop namespaces as it documents, and the fixture does not undo that.
operator_jsonpath='{.spec.template.spec.containers[?(@.name=="operator")]'
installation_namespaces=$("$KUBECTL_BIN" -n kube-neuron get deployment kubeneuron-operator \
	-o jsonpath='{range .spec.template.spec.containers[?(@.name=="operator")].args[*]}{@}{"\n"}{end}' |
	sed -n 's/^--installation-namespaces=//p')
[[ $installation_namespaces =~ ^[a-z0-9,-]+$ ]] || fail "the harness's operator has no --installation-namespaces"
"$KUBECTL_BIN" kustomize "$REPO_ROOT/config/default" |
	sed -E -e "s|image: [A-Za-z0-9._/-]+/operator:[A-Za-z0-9._-]+(@sha256:[a-f0-9]+)?|image: $OPERATOR_IMAGE|" \
		-e "s|--installation-namespaces=kube-neuron\$|--installation-namespaces=$installation_namespaces|" \
		>"$release/kubeneuron-install-$version.yaml"
{ grep -Fq "image: $OPERATOR_IMAGE" "$release/kubeneuron-install-$version.yaml" &&
	grep -Fq -- "--installation-namespaces=$installation_namespaces" "$release/kubeneuron-install-$version.yaml"; } ||
	fail "the install manifest fixture does not run the harness's operator"
operator_image() { "$KUBECTL_BIN" -n kube-neuron get deployment kubeneuron-operator -o jsonpath="$operator_jsonpath.image}"; }
for component in controller agent; do
	image=CONTROLLER_IMAGE
	[[ $component == agent ]] && image=AGENT_IMAGE
	ref=ghcr.io/kubeneuron/kubeneuron/$component:$version
	# Never over a published image on this host.
	! "$DOCKER_BIN" image inspect "$ref" >/dev/null 2>&1 || fail "this host already has $ref"
	"$DOCKER_BIN" tag "${!image}" "$ref"
	tagged+=("$ref")
done
# 2: the candidate CLI under the page's archive name.
bundle=${archive%.tar.gz}
cp "$KUBENEURONCTL_BIN" "$release/$bundle"
(
	cd "$release"
	tar -czf "$archive" "$bundle" -C "$REPO_ROOT" NOTICE THIRD_PARTY_LICENSES LICENSE
	rm "$bundle"
	if command -v sha256sum >/dev/null; then sha256sum "$archive"; else shasum -a 256 "$archive"; fi >"checksums-$version.txt"
)
cat >"$work/bin/curl" <<SH
#!/usr/bin/env bash
# The release assets of $version from local fixtures; the controller API on
# this host from the real curl; nothing else.
set -euo pipefail
url='' out='' remote_name=0 args=("\$@")
while ((\$#)); do
	case \$1 in
	-o) out=\$2; shift 2 ;;
	--connect-timeout | --max-time) shift 2 ;;
	-[A-Za-z]*O*) remote_name=1; shift ;;
	-*) shift ;;
	*) url=\$1; shift ;;
	esac
done
case \$url in
http://127.0.0.1:* | http://localhost:*) exec $(printf %q "$real_curl") "\${args[@]}" ;;
$(printf %q "$release_url")*) file=\${url#$(printf %q "$release_url")} ;;
*) echo "quickstart curl: no fixture for \$url" >&2; exit 22 ;;
esac
[[ \$file != */* && -f $(printf %q "$release")/\$file ]] || { echo "quickstart curl: no fixture for \$url" >&2; exit 22; }
if [[ -n \$out ]]; then cp $(printf %q "$release")/"\$file" "\$out"
elif ((remote_name)); then cp $(printf %q "$release")/"\$file" "./\$file"
else cat $(printf %q "$release")/"\$file"; fi
SH
chmod 755 "$work/bin/curl"
ln -s "$(command -v "$KUBECTL_BIN")" "$work/bin/kubectl"

quiet_step "kind load docker-image" "$KIND_BIN" load docker-image --name "$CLUSTER_NAME" "${tagged[@]}" || fail "could not load the candidate images as $version"

# The blocks in one shell, each with its own output and exit status. The
# output stays here: the installer's holds generated credentials. Each
# command of a block counts, not only its last: under errexit a failing
# command ends the run and the trap records its block; a failing && or ||
# list, which errexit passes over, is the block's status after it.
runner=$work/runner.sh
status=$work/out/status
# shellcheck disable=SC2016 # the runner's own variables
{
	echo 'set -e'
	printf 'block=; trap '"'"'code=$?; [ -z "$block" ] || echo "$block $code" >>%q'"'"' EXIT\n' "$status"
	echo 'cd "$HOME"'
	for ((i = 1; i <= blocks; i++)); do
		if skipped "$i"; then
			echo "echo '$i skipped' >>$(printf %q "$status")"
			continue
		fi
		if ((i == forward_block)); then
			# 3: in the background, as in a second terminal.
			echo '{'
			cat "$work/block.$i"
			printf '} >%q 2>&1 &\n' "$work/out/$i.out"
			printf 'forward_pid=$!; echo "$forward_pid" >%q\n' "$work/out/forward.pid"
			printf 'for _ in $(seq 60); do grep -q "Forwarding from 127.0.0.1:8080" %q && break; kill -0 "$forward_pid" 2>/dev/null || break; sleep 1; done\n' "$work/out/$i.out"
			printf 'if grep -q "Forwarding from 127.0.0.1:8080" %q; then echo "%d 0"; else echo "%d 1"; fi >>%q\n' "$work/out/$i.out" "$i" "$i" "$status"
			continue
		fi
		echo "block=$i"
		echo '{'
		if ((i == recipe_block)); then
			# 4: a node of this cluster.
			echo "node='$node'"
			tail -n +2 "$work/block.$i"
		else
			cat "$work/block.$i"
		fi
		printf '} >%q 2>%q\n' "$work/out/$i.out" "$work/out/$i.err"
		printf 'echo "%d $?" >>%q; block=\n' "$i" "$status"
	done
} >"$runner"

ran=1
note "running the $blocks blocks of ${page#"$REPO_ROOT/"} for $version on a fresh default installation"
env -u KUBENEURONCTL_TOKEN -u CONTROLLER_IMAGE -u AGENT_IMAGE PATH="$work/bin:$PATH" \
	HOME="$work/home" TMPDIR="$work/downloads" bash "$runner" </dev/null >/dev/null 2>&1 || true
[[ -s $work/out/forward.pid ]] && forward_pid=$(<"$work/out/forward.pid")

problems=''
for ((i = 1; i <= blocks; i++)); do
	got=$(awk -v n="$i" '$1 == n { print $2 }' "$status" 2>/dev/null)
	if skipped "$i"; then continue; fi
	[[ $got == 0 ]] && continue
	problems+=$'\n'"block $i exited ${got:-(did not finish)}: $(head -n 1 "$work/block.$i")"
	if [[ -s $work/out/$i.err && $quiet_blocks != *" $i "* ]]; then
		problems+=$'\n'"$(tail -n 5 "$work/out/$i.err" | sed 's/^/  /')"
	fi
done
[[ -z $problems ]] || fail "a quickstart block failed:$problems"
grep -Eq '^[A-Za-z]+=(True|False|Unknown)( |$)' "$work/out/$conditions_block.out" ||
	fail "block $conditions_block printed no installation condition (Type=Status)"

# The installer may set the operator's namespace flags, and the manifest's
# apply drops the pull policy the harness patched in, which needs no pull as
# the image is on the nodes; the operator is still the harness's.
[[ $(operator_image) == "$OPERATOR_IMAGE" ]] ||
	fail "the operator Deployment no longer runs the harness's image: $(operator_image)"
"$JQ_BIN" -e '.state == "blocked" and ((.decision.reason_codes // []) | index("HealthCheckDryRun"))' "$work/out/$quick_block.out" >/dev/null ||
	fail "the Quick health check is not recorded blocked with HealthCheckDryRun: $("$JQ_BIN" -c '{state, reason_codes: .decision.reason_codes}' "$work/out/$quick_block.out" 2>&1)"
"$JQ_BIN" -e '.state == "completed"' "$work/out/$passive_block.out" >/dev/null ||
	fail "the Passive health check is not recorded completed: $("$JQ_BIN" -c '{state}' "$work/out/$passive_block.out" 2>&1)"

kill $(pgrep -P "$forward_pid" 2>/dev/null) "$forward_pid" 2>/dev/null || true
wait "$forward_pid" 2>/dev/null || true
forward_pid=''
bash "$REPO_ROOT/deploy/install.sh" --uninstall --delete-data --yes >"$work/uninstall.log" 2>&1 ||
	fail "the uninstall failed: $(tail -n 5 "$work/uninstall.log")"
echo "quickstart PASS: $blocks blocks of ${page#"$REPO_ROOT/"} exited 0 for $version; Quick blocked with HealthCheckDryRun, Passive completed"
