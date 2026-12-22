#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# hack/verify-dco.sh on a throwaway repository: a range, and --root on a
# repository whose only commit is its root.
set -euo pipefail
unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL reply
script=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/verify-dco.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "verify-dco test FAIL: $*" >&2; exit 1; }
workflow=$(dirname "$script")/../.github/workflows/dco.yaml
grep -Eq '^[[:space:]]+persist-credentials:[[:space:]]+false[[:space:]]*$' "$workflow" ||
	fail "DCO checkout must disable credential persistence"
# shellcheck disable=SC2016 # Match the literal workflow command.
grep -Fq 'git show "$BASE_SHA:hack/verify-dco.sh" > "$RUNNER_TEMP/verify-dco.sh"' "$workflow" ||
	fail "workflow must read the verifier from the base commit"
# shellcheck disable=SC2016 # Match the literal workflow command.
grep -Fq 'bash "$RUNNER_TEMP/verify-dco.sh" "$BASE_SHA" "$HEAD_SHA"' "$workflow" ||
	fail "workflow must run the base verifier on this range"
git -C "$work" init -q
g() { git -C "$work" -c user.name=Tester -c user.email=tester@example.com -c commit.gpgsign=false "$@"; }
g commit -q --allow-empty -s -m "root"
(cd "$work" && bash "$script" --root) | grep -q 'OK (1 commit' || fail "a signed-off root commit is rejected"
root=$(g rev-parse HEAD)
(cd "$work" && bash "$script" "$root") | grep -q 'OK (0 commit' || fail "empty range rejected"
! (cd "$work" && bash "$script" missing-base) >/dev/null 2>&1 || fail "invalid range passes"
# Skip the unsigned merge itself, but check the commits it brings in.
g commit -q --allow-empty -s -m "signed change"
signed=$(g rev-parse HEAD)
g checkout -q --detach "$root"
g merge -q --no-ff -m "merge signed change" "$signed"
(cd "$work" && bash "$script" "$root") | grep -q 'OK (1 commit' || fail "expected only the signed change to be checked"
g checkout -q --detach "$root"
g commit -q --allow-empty -m "unsigned"
! (cd "$work" && bash "$script" "$root") >/dev/null 2>&1 || fail "an unsigned commit in the range passes"
! (cd "$work" && bash "$script" --root) >/dev/null 2>&1 || fail "an unsigned commit after the root passes"
unsigned=$(g rev-parse HEAD)
g checkout -q --detach "$signed"
g merge -q --no-ff -m "merge unsigned change" "$unsigned"
! (cd "$work" && bash "$script" "$root") >/dev/null 2>&1 || fail "an unsigned change brought in by a merge passes"
git -C "$work" checkout -q --orphan unsigned-root
g commit -q --allow-empty -m "unsigned root"
! (cd "$work" && bash "$script" --root) >/dev/null 2>&1 || fail "an unsigned root commit passes"
echo "verify-dco: OK (range, signed root, unsigned root and unsigned successor)"

# Simulate the Actions event and GraphQL response without any network calls.
mkdir "$work/bin"
cat > "$work/bin/gh" <<'MOCK'
#!/usr/bin/env bash
set -eu
[[ $1 == api && $2 == graphql && $* == *'owner=org '* && $* == *'name=repo '* &&
	$* == *'isValid wasSignedByGitHub'* ]]
for arg; do
	if [[ $arg == oid=* ]]; then oid=${arg#oid=}; fi
done
echo "$oid" >> calls
valid=true signed=true
case ${reply:-ok} in
	empty) exit 0 ;;
	rate) echo "api-body $GH_TOKEN" >&2; exit 1 ;;
	wrong) oid=other ;;
	partial) printf '{"errors":[{}],"data":{"repository":{"object":{"oid":"%s","signature":{"isValid":true,"wasSignedByGitHub":true}}}}}' "$oid"; exit ;;
	unsigned) echo '{"data":{"repository":{"object":null}}}'; exit ;;
	missing) printf '{"data":{"repository":{"object":{"oid":"%s","signature":null}}}}' "$oid"; exit ;;
	invalid) valid=false ;;
	other-key) signed=false ;;
	malformed) echo '{'; exit ;;
esac
printf '{"data":{"repository":{"object":{"oid":"%s","signature":{"isValid":%s,"wasSignedByGitHub":%s}}}}}\n' "$oid" "$valid" "$signed"
[[ ${reply:-ok} != unavailable ]]
MOCK
chmod +x "$work/bin/gh"
export PATH="$work/bin:$PATH"
bot='dependabot[bot]'
author="$bot <49699333+$bot@users.noreply.github.com>"
line="Signed-off-by: $bot <support@github.com>"
bot_commit() {
	GIT_COMMITTER_NAME=GitHub GIT_COMMITTER_EMAIL=noreply@github.com \
		g commit -q --allow-empty --author="$1" -m 'Bump dependency' -m "$2"
}
event() {
	head=$(g rev-parse HEAD)
	printf '{"pull_request":{"user":{"login":"%s","id":%s},"base":{"sha":"%s","repo":{"full_name":"org/repo"}},"head":{"sha":"%s","repo":{"full_name":"%s"}}}}\n' \
		"${1:-$bot}" "${3:-49699333}" "$root" "$head" "${2:-org/repo}" > "$GITHUB_EVENT_PATH"
}
verify() { (cd "$work" && bash "$script" "$root" "$head"); }
reject() {
	if verify >"$work/result" 2>&1; then fail "$* passed"; fi
}
git -C "$work" checkout -q --detach "$root"
bot_commit "$author" "$line"
first=$(g rev-parse HEAD)
export GITHUB_EVENT_PATH="$work/event" GITHUB_REPOSITORY=org/repo GITHUB_EVENT_NAME=pull_request
export GITHUB_ACTOR="$bot" GITHUB_ACTIONS=true GH_TOKEN=fixture
event
GITHUB_ACTIONS=false reject "local bot-shaped commit"
GITHUB_ACTOR=contributor reject "different actor"
GITHUB_RUN_ATTEMPT=2 GITHUB_ACTOR=contributor GITHUB_TRIGGERING_ACTOR="$bot" reject "bot re-run of a human run"
GITHUB_EVENT_NAME=push reject "push"
GH_TOKEN='' reject "missing token"
event contributor
reject "different opener"
event "$bot" org/repo 1
reject "different account ID"
event "$bot" fork/repo
reject "fork"
[[ ! -e "$work/calls" ]] || fail "API called outside a bot pull request"
event
for response in empty rate wrong partial unsigned missing invalid other-key malformed unavailable; do
	reply=$response reject "$response"
	grep -q 'exception could not be verified' "$work/result" || fail "missing failure reason"
	! grep -Eq 'api-body|fixture' "$work/result" || fail "API diagnostics escaped"
done
verify || fail "verified bot"
GITHUB_RUN_ATTEMPT=2 GITHUB_TRIGGERING_ACTOR=contributor verify || fail "human re-run of a verified bot run"
g commit -q --allow-empty -s -m 'Signed human change'
head=$(g rev-parse HEAD)
reject "different event head"
bot_commit "$author" "$line"
event
: > "$work/calls"
verify || fail "two verified bot commits with signed human change"
[[ $(cat "$work/calls") == "$head"$'\n'"$first" ]] || fail "per-commit verification"
tip=$head
g commit -q --allow-empty -m 'Unsigned human change'
event
reject "unsigned human in bot pull request"
for trailer in '' "$line"$'\nextra'; do
	g checkout -q --detach "$tip"
	bot_commit "$author" "$trailer"
	event
	reject "absent or misplaced sign-off"
done
g checkout -q --detach "$tip"
bot_commit "$bot <other@example.com>" "$line"
event
reject "wrong bot address"
g checkout -q --detach "$tip"
g commit -q --allow-empty --author="$author" -m Bump -m "$line"
event
reject "wrong committer"
echo "verify-dco: OK (bot context, per-commit signatures and mixed pull requests)"
