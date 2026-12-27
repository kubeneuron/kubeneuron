#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# --version latest against a fake GitHub API and cluster: a repository whose
# only releases are pre-releases answers 404, and the installer must say so.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
cat >"$work/bin/curl" <<'FAKE'
#!/usr/bin/env bash
out=''
while (($#)); do case $1 in -o) out=$2; shift 2 ;; -w) shift 2 ;; *) shift ;; esac; done
[[ -z $out ]] || printf '%s' "${FAKE_LATEST_BODY:-}" >"$out"
printf '%s' "$FAKE_LATEST_CODE"
FAKE
export STAND_IN=$REPO_ROOT/hack/install-stand-in.sh T=$work
cat >"$work/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
source "$STAND_IN"
case "$*" in
"get --raw=/version") echo '{"gitVersion":"v1.33.0"}' ;;
*) cluster_answer "$@" ;;
esac
FAKE
printf '#!/usr/bin/env bash\nexit 1\n' >"$work/bin/gh"
chmod +x "$work/bin/"*
fail() { echo "install --version latest FAIL: $*" >&2; exit 1; }
run() { # $1=HTTP code, $2=response body
	FAKE_LATEST_CODE=$1 FAKE_LATEST_BODY=${2:-} PATH="$work/bin:$PATH" \
		bash "$REPO_ROOT/deploy/install.sh" --version latest 2>&1 || true
}
run 404 | grep -q 'no stable release is published yet; pass --version vX.Y.Z' ||
	fail "404 does not say that no stable release exists"
out=$(run 000)
grep -qF 'could not find the latest release: GitHub gave no answer this script can use (this machine may have no network access, or GitHub may be limiting requests). Pass --version vX.Y.Z' <<<"$out" ||
	fail "a network failure is not reported as one: $out"
! grep -q 'no stable release' <<<"$out" || fail "a network failure is reported as a missing release"
run 200 '{"tag_name": "v1.0.0"}' | grep -q 'using release v1.0.0' || fail "the latest release tag is not used"
# The release page has no manifest for the version: the installer tries gh,
# and says what to check when gh is missing, fails or brings no file.
manifest() { # $1 = PATH: the installer's output for --version v9.9.9
	FAKE_LATEST_CODE=404 PATH=$1 bash "$REPO_ROOT/deploy/install.sh" --version v9.9.9 2>&1 || true
}
mkdir "$work/no-gh"
IFS=: read -ra dirs <<<"$PATH"
for dir in "${dirs[@]}"; do
	for tool in "$dir"/*; do
		name=${tool##*/}
		[[ $name == gh || -e $work/no-gh/$name || ! -x $tool ]] || ln -s "$tool" "$work/no-gh/$name"
	done
done
rm -f "$work/no-gh/curl" "$work/no-gh/kubectl"
cp "$work/bin/curl" "$work/bin/kubectl" "$work/no-gh/"
out=$(manifest "$work/no-gh")
grep -qF 'could not download the v9.9.9 install manifest from the release page, and the gh CLI is not installed to try with. Check that v9.9.9 is a published release and that this machine can reach github.com; for a private repository, install the gh CLI and sign in' <<<"$out" ||
	fail "a download without gh does not say what to check: $out"
gh_failed='could not download the v9.9.9 install manifest with the gh CLI either; any error from gh is above. Check that v9.9.9 is a published release and that gh is signed in to an account that can read the repository'
printf '#!/usr/bin/env bash\necho "release not found" >&2\nexit 1\n' >"$work/bin/gh"
out=$(manifest "$work/bin:$PATH")
grep -qF "release not found" <<<"$out" || fail "the error from gh is not printed: $out"
grep -qF "$gh_failed" <<<"$out" || fail "a failed gh download does not say what to check: $out"
printf '#!/usr/bin/env bash\nexit 0\n' >"$work/bin/gh"
out=$(manifest "$work/bin:$PATH")
grep -qF "$gh_failed" <<<"$out" || fail "a gh download with no file does not say what to check: $out"
printf '#!/usr/bin/env bash\nexit 1\n' >"$work/bin/gh"
# An invalid --name or --namespace names the value and the rule.
rule='use lowercase letters, digits and "-", at most 63 characters, beginning and ending with a letter or a digit'
out=$(PATH="$work/bin:$PATH" bash "$REPO_ROOT/deploy/install.sh" --name GPU_lab 2>&1) && fail "an invalid --name was accepted"
grep -qF "invalid installation name \"GPU_lab\": $rule" <<<"$out" || fail "an invalid --name does not name the rule: $out"
out=$(PATH="$work/bin:$PATH" bash "$REPO_ROOT/deploy/install.sh" --namespace -ml 2>&1) && fail "an invalid --namespace was accepted"
grep -qF "invalid namespace \"-ml\": $rule" <<<"$out" || fail "an invalid --namespace does not name the rule: $out"
# With --manifest, "latest" is refused before the installer calls kubectl.
printf '#!/usr/bin/env bash\necho "$*" >>"%s/kubectl.log"\n' "$work" >"$work/bin/kubectl"
out=$(PATH="$work/bin:$PATH" bash "$REPO_ROOT/deploy/install.sh" --manifest "$work/none.yaml" --version latest 2>&1) &&
	fail "--manifest with --version latest did not fail"
grep -q -- '--version latest cannot be used with --manifest' <<<"$out" ||
	fail "--manifest with --version latest is not refused: $out"
[[ ! -s $work/kubectl.log ]] || fail "kubectl ran before the refusal: $(cat "$work/kubectl.log")"
echo "install --version latest: OK (404 asks for --version, network failure, latest tag, manifest download without gh, with gh failing and with no file, invalid --name and --namespace, refused with --manifest)"
