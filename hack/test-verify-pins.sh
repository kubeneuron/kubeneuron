#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# hack/verify-pins.sh on a throwaway tree: every input pinned passes; an
# action without a commit SHA or an image without a digest fails, in a
# workflow and in a composite action under .github/actions.
set -euo pipefail
script=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/verify-pins.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() {
	echo "verify-pins test FAIL: $*" >&2
	exit 1
}
sha=0123456789abcdef0123456789abcdef01234567
digest=sha256:$(printf '%064d' 0)

# A pinned tree: a workflow that calls a local composite action, which runs
# a pinned action and a pinned image.
reset_tree() {
	rm -rf "$work/.github" "$work/build" "$work/hack"
	mkdir -p "$work/.github/workflows" "$work/.github/actions/setup" "$work/build" "$work/hack"
	cp "$script" "$work/hack/verify-pins.sh"
	printf 'FROM alpine:3.24@%s\n' "$digest" >"$work/build/Dockerfile"
	cat >"$work/.github/workflows/ci.yaml" <<EOF
jobs:
  test:
    steps:
      - uses: actions/checkout@$sha # v7.0.1
      - uses: ./.github/actions/setup
EOF
	cat >"$work/.github/actions/setup/action.yml" <<EOF
runs:
  using: composite
  steps:
    - uses: actions/setup-go@$sha # v7.1.0
    - shell: bash
      run: docker run --rm alpine:3.24@$digest true
EOF
}
check() {
	git -C "$work" add -A
	bash "$work/hack/verify-pins.sh"
}
# expect_fail <case> <file the report must name>
expect_fail() {
	local out
	if out=$(check 2>&1); then
		fail "$1 passes"
	fi
	grep -qF "$2" <<<"$out" || fail "$1: the report does not name $2: $out"
}

git -C "$work" init -q
reset_tree
check >/dev/null 2>&1 || fail "a tree with every input pinned is rejected"

reset_tree
sed -i.bak "s|actions/checkout@$sha|actions/checkout@v7|" "$work/.github/workflows/ci.yaml"
rm "$work/.github/workflows/ci.yaml.bak"
expect_fail "an action by tag in a workflow" .github/workflows/ci.yaml

reset_tree
sed -i.bak "s|actions/setup-go@$sha|actions/setup-go@v7|" "$work/.github/actions/setup/action.yml"
rm "$work/.github/actions/setup/action.yml.bak"
expect_fail "an action by tag in a composite action" .github/actions/setup/action.yml

reset_tree
mkdir -p "$work/.github/actions/cache/restore"
printf 'runs:\n  using: composite\n  steps:\n    - uses: actions/cache/restore@v4\n' >"$work/.github/actions/cache/restore/action.yaml"
expect_fail "an action by tag in a nested composite action" .github/actions/cache/restore/action.yaml

reset_tree
sed -i.bak "s|alpine:3.24@$digest|alpine:3.24|" "$work/.github/actions/setup/action.yml"
rm "$work/.github/actions/setup/action.yml.bak"
expect_fail "an image by tag in a composite action" .github/actions/setup/action.yml

reset_tree
printf '    - uses: ./.github/actions/other\n' >>"$work/.github/actions/setup/action.yml"
check >/dev/null 2>&1 || fail "a local action called from a composite action is rejected"

echo "verify-pins: OK (pinned tree passes; unpinned actions and images fail in workflows and composite actions)"
