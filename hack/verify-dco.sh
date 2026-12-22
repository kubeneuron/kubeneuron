#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Developer Certificate of Origin: every commit in <base>..<head> carries a
# "Signed-off-by: Name <email>" line for its own author. The line is the
# author's statement that they may contribute the change under Apache-2.0
# (https://developercertificate.org/); it is never added on an outside
# author's behalf.
#
# Usage: hack/verify-dco.sh <base> [head]   (head defaults to HEAD)
#        hack/verify-dco.sh --root [head]   (every commit reachable from head,
#                                            the root commit included)
set -euo pipefail

# Dependabot signs off with its support address. Check the event and GitHub's
# own signature on this exact commit before accepting that alternate address.
dependabot_signoff() {
	local oid=$1 bot='dependabot[bot]' repo=${GITHUB_REPOSITORY:-}
	[[ $author == "$bot <49699333+$bot@users.noreply.github.com>" &&
		${message##*$'\n'} == "Signed-off-by: $bot <support@github.com>" &&
		$base != --root && ${GITHUB_ACTIONS:-} == true &&
		${GITHUB_EVENT_NAME:-} == pull_request && ${GITHUB_ACTOR:-} == "$bot" &&
		$repo == */* && -n ${GH_TOKEN:-} && -f ${GITHUB_EVENT_PATH:-} ]] || return 1
	[[ $(git show -s --format='%cn <%ce>' "$oid") == 'GitHub <noreply@github.com>' ]] || return 1
	jq -e --arg bot "$bot" --arg repo "$repo" --arg base "$base" --arg head "$head" '
		.pull_request | .user.login == $bot and .user.id == 49699333 and
		.base.repo.full_name == $repo and .head.repo.full_name == $repo and
		.base.sha == $base and .head.sha == $head
	' "$GITHUB_EVENT_PATH" >/dev/null || return 1

	# shellcheck disable=SC2016 # The query uses GraphQL variables.
	gh api graphql -f owner="${repo%/*}" -f name="${repo#*/}" -f oid="$oid" -f query='
		query($owner: String!, $name: String!, $oid: GitObjectID!) {
			repository(owner: $owner, name: $name) {
				object(oid: $oid) {
					... on Commit { oid signature { isValid wasSignedByGitHub } }
				}
			}
		}' |
		jq -se --arg oid "$oid" '
			length == 1 and (.[0] | .errors == null and
			(.data.repository.object | .oid == $oid and
			.signature.isValid == true and .signature.wasSignedByGitHub == true))
		' >/dev/null
}

base=${1:?usage: verify-dco.sh <base>|--root [head]}
head=${2:-HEAD}
range="${base}..${head}"
[[ $base != --root ]] || range=$head
commits=$(git rev-list --no-merges "$range")
fail=0
count=0
while IFS= read -r commit; do
	[[ -n $commit ]] || continue
	count=$((count + 1))
	author=$(git show -s --format='%an <%ae>' "$commit")
	message=$(git show -s --format='%B' "$commit")
	if ! grep -qxF "Signed-off-by: ${author}" <<< "$message" && ! dependabot_signoff "$commit" 2>/dev/null; then
		if [[ $author == 'dependabot[bot] '* ]]; then
			echo "verify-dco: $commit has no matching author sign-off and the Dependabot exception could not be verified" >&2
		else
			echo "verify-dco: $(git show -s --format='%h %s' "$commit") has no 'Signed-off-by: ${author}' (commit with git commit -s)" >&2
		fi
		fail=1
	fi
done <<< "$commits"
if ((fail)); then
	echo "verify-dco: FAILED" >&2
	exit 1
fi
echo "verify-dco: OK (${count} commit(s) checked)"
