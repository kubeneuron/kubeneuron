#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# hack/verify-pins.sh on a throwaway tree: every input pinned passes; an
# action without a commit SHA or an image without a digest fails, in a
# workflow, in a composite action under .github/actions and in deploy/.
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
	rm -rf "$work/.github" "$work/build" "$work/hack" "$work/deploy"
	mkdir -p "$work/.github/workflows" "$work/.github/actions/setup" "$work/build" "$work/hack" "$work/deploy"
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
	# deploy/: an image inline, in a custom resource and in Helm values, each
	# by tag and digest; an NVIDIA image and this repository's own by tag.
	cat >"$work/deploy/sample.yaml" <<EOF
spec:
  containers:
    - name: backup
      image: "curlimages/curl:8.14.1@$digest"
  image:
    repository: victoriametrics/vmagent
    tag: v1.157.0@$digest
    pullPolicy: IfNotPresent
EOF
	cat >"$work/deploy/values.yaml" <<EOF
operator:
  repository: nvcr.io/nvidia
  image: gpu-operator
  version: v26.3.3
image:
  repository: ghcr.io/kubeneuron/kubeneuron/operator
  tag: v1.0.0-rc.3
nfd:
  image:
    repository: registry.k8s.io/nfd/node-feature-discovery
    # a comment between the keys
    tag: "v0.18.3@$digest"
EOF
	# Keys the rule must not take for an image's tag: one nested deeper, one
	# after the repository's mapping ended, and a pinned tag with a comment
	# after it.
	cat >"$work/deploy/other.yaml" <<EOF
agent:
  repository: victoriametrics/vmagent
  tag: v1.157.0@$digest # comment
  chart:
    version: 1.2.3
docs:
  tag: v1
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

# The image goes in through %s so that this file does not name it unpinned.
registry=registry:2
reset_tree
printf '    - shell: bash\n      run: docker run -d --name registry -p 5000:5000 %s\n' "$registry" >>"$work/.github/actions/setup/action.yml"
expect_fail "an image by tag after docker run options" .github/actions/setup/action.yml:8

reset_tree
printf '    - shell: bash\n      run: docker run -d --name registry -p 5000:5000 %s@%s\n' "$registry" "$digest" >>"$work/.github/actions/setup/action.yml"
check >/dev/null 2>&1 || fail "an image by digest after docker run options is rejected"

reset_tree
printf '    - shell: bash\n      run: docker run -d -p 5000:5000 registry\n' >>"$work/.github/actions/setup/action.yml"
check >/dev/null 2>&1 || fail "a port mapping after docker run is taken for an image"

reset_tree
sed -i.bak "s|curl:8.14.1@$digest|curl:8.14.1|" "$work/deploy/sample.yaml"
rm "$work/deploy/sample.yaml.bak"
expect_fail "a quoted image by tag in deploy/" deploy/sample.yaml:4

reset_tree
sed -i.bak "s|tag: v1.157.0@$digest|tag: v1.157.0|" "$work/deploy/sample.yaml"
rm "$work/deploy/sample.yaml.bak"
expect_fail "a custom resource image by tag in deploy/" deploy/sample.yaml:7

reset_tree
sed -i.bak "s|v0.18.3@$digest|v0.18.3|" "$work/deploy/values.yaml"
rm "$work/deploy/values.yaml.bak"
expect_fail "a Helm values image by tag in deploy/" deploy/values.yaml:12

reset_tree
printf 'other:\n  repository: docker.io/library/postgres\n  version: "16"\n' >>"$work/deploy/values.yaml"
expect_fail "an image by version in deploy/" deploy/values.yaml:15

reset_tree
printf 'other:\n  repository: docker.io/library/postgres\n\n# a comment\n  tag: "16@sha256:%063d"\n' 0 >>"$work/deploy/values.yaml"
expect_fail "a short digest after a blank line and a comment in deploy/" deploy/values.yaml:17

reset_tree
printf 'spec:\n  image: %s\n' "$registry" >"$work/deploy/kubeneuron-x.yaml"
expect_fail "an image by tag in a file whose name holds kubeneuron-" deploy/kubeneuron-x.yaml:2

reset_tree
printf 'spec:\n  image: ghcr.io/kubeneuron/kubeneuron-operator:v1\n' >"$work/deploy/kubeneuron-x.yaml"
check >/dev/null 2>&1 || fail "an image this repository builds is rejected"

reset_tree
printf '    - uses: ./.github/actions/other\n' >>"$work/.github/actions/setup/action.yml"
check >/dev/null 2>&1 || fail "a local action called from a composite action is rejected"

echo "verify-pins: OK (pinned tree passes; unpinned actions and images fail in workflows, composite actions and deploy/)"
