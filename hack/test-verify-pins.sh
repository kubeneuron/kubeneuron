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

# An image this repository builds is told by the reference, not by the rest
# of the line: a path under another owner or a word in a comment skips
# nothing; a bare local name passes.
foreign=docker.io/someone/kubeneuron-agent:v1
reset_tree
printf 'spec:\n  image: %s\n' "$foreign" >"$work/deploy/x.yaml"
expect_fail "an image of this repository's name under another owner" deploy/x.yaml:2

reset_tree
printf 'spec:\n  image: %s # kubeneuron-agent\n' "$registry" >"$work/deploy/x.yaml"
expect_fail "an image by tag with kubeneuron- in a comment" deploy/x.yaml:2

local_image=kubeneuron-build-check:ci
reset_tree
printf '    - shell: bash\n      run: docker run --rm %s\n' "$local_image" >>"$work/.github/actions/setup/action.yml"
check >/dev/null 2>&1 || fail "a local image this repository builds is rejected"

kind_image=kindest/node:v1.35.0
reset_tree
printf 'docker pull %s\n' "$kind_image" >"$work/hack/kind.sh"
expect_fail "a kind node image by tag in hack/" hack/kind.sh:1

reset_tree
printf 'spec:\n  image: kubeneuron-mirror.example.com/%s\n' "$registry" >"$work/deploy/x.yaml"
expect_fail "an image by tag from a registry whose name starts with kubeneuron-" deploy/x.yaml:2

reset_tree
printf '    - shell: bash\n      run: docker run --rm -v kubeneuron-cache:data %s\n' "$registry" >>"$work/.github/actions/setup/action.yml"
expect_fail "an image by tag after a volume named kubeneuron-" .github/actions/setup/action.yml:8

# The repository form: a tag before its repository, the flow form, more than
# one space after a list dash; a key of the next list item is not the
# image's; a Helm chart source is not an image.
reset_tree
printf 'other:\n  tag: "16"\n  repository: docker.io/library/postgres\n' >>"$work/deploy/values.yaml"
expect_fail "a tag before its repository in deploy/" deploy/values.yaml:14

reset_tree
printf 'other: {repository: docker.io/library/postgres, tag: "16"}\n' >>"$work/deploy/values.yaml"
expect_fail "an image by tag in the flow form in deploy/" deploy/values.yaml:13

reset_tree
printf 'other: {repository: docker.io/library/postgres, tag: "16@%s"}\n' "$digest" >>"$work/deploy/values.yaml"
check >/dev/null 2>&1 || fail "an image by digest in the flow form is rejected"

reset_tree
printf 'items:\n  -   repository: docker.io/library/postgres\n      tag: "16"\n' >>"$work/deploy/values.yaml"
expect_fail "an image by tag after a list dash and spaces in deploy/" deploy/values.yaml:15

reset_tree
printf 'items:\n  - repository: docker.io/library/postgres\n    tag: "16@%s"\n  - name: other\n    tag: v1\n' "$digest" >>"$work/deploy/values.yaml"
check >/dev/null 2>&1 || fail "a tag in the next list item is taken for the image's"

reset_tree
printf 'dependencies:\n  - name: chart\n    version: 1.2.3\n    repository: https://charts.example.com\n' >>"$work/deploy/values.yaml"
check >/dev/null 2>&1 || fail "a Helm chart source is taken for an image"

# An image with no tag at all, unless a repository key beside it makes the
# name a split one (as the NVIDIA values above).
reset_tree
printf 'spec:\n  image: postgres\nnext: 1\n' >"$work/deploy/x.yaml"
expect_fail "an image with no tag in deploy/" deploy/x.yaml:2

reset_tree
printf 'items:\n  - image: postgres\n  - name: other\n' >"$work/deploy/x.yaml"
expect_fail "an image with no tag in a list item in deploy/" deploy/x.yaml:2

reset_tree
printf 'spec:\n  image: postgres\n' >"$work/deploy/x.yaml"
expect_fail "an image with no tag on the last line in deploy/" deploy/x.yaml:2

reset_tree
printf 'spec:\n  image: postgres\n  repository: docker.io/library\n  tag: "16@%s"\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "a split image name with a repository key is rejected"

reset_tree
printf 'a:\n  image: postgres\n  repository: docker.io/library\nb:\n  repository: docker.io/library\n  image: postgres\n' >"$work/deploy/x.yaml"
# Both fail for the repository: key with no tag; neither for the image: key.
expect_fail "a repository: key with no tag beside an image: key" "deploy/x.yaml:3: docker.io/library"
expect_fail "a repository: key with no tag before an image: key" "deploy/x.yaml:5: docker.io/library"
! grep -qF ": postgres" <<<"$(check 2>&1)" || fail "an image: key beside a repository: key is taken for an image with no tag"

# An option value shaped like name:tag in front of the image is not the
# image: the image after it is judged, by digest or by tag.
# The commands are put together here, so this file names no image itself.
run='docker run --rm'
pull='docker pull'
for opt in '--add-host host.docker.internal:host-gateway' '--security-opt label:disable'; do
	reset_tree
	printf '%s %s alpine:3.24@%s true\n' "$run" "$opt" "$digest" >"$work/hack/x.sh"
	check >/dev/null 2>&1 || fail "a pinned image after the option $opt is rejected"
	reset_tree
	printf '%s %s alpine:3.24 true\n' "$run" "$opt" >"$work/hack/x.sh"
	expect_fail "an image by tag after the option $opt" hack/x.sh:1
done

reset_tree
# shellcheck disable=SC2016 # the variable reference is written as is
printf '%s alpine@%s\n%s alpine:3.24@${ALPINE_DIGEST} true\n' "$pull" "$digest" "$run" >"$work/hack/x.sh"
check >/dev/null 2>&1 || fail "an image by digest alone or by a digest in a variable is rejected"

reset_tree
printf '%s --add-host h:host-gateway alpine:3.24@sha256:0123 true\n' "$run" >"$work/hack/x.sh"
expect_fail "an image with a short digest after an option" hack/x.sh:1

# A command's output is not a digest that a variable holds.
reset_tree
# shellcheck disable=SC2016 # the command substitution is written as is
printf '%s alpine@$(cat digest.txt)\n' "$pull" >"$work/hack/x.sh"
expect_fail "an image by a digest a command prints" hack/x.sh:1

# An image: key with a tag: or digest: key beside it and no repository: key
# is a split name: the tag must carry the digest, or the digest: key hold it.
reset_tree
printf 'grafana:\n  image: grafana/grafana\n  tag: 11.0.0@%s\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an image: key with a pinned tag: key is rejected"

reset_tree
printf 'grafana:\n  image: grafana/grafana\n  digest: %s\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an image: key with a digest: key is rejected"

reset_tree
printf 'grafana:\n  tag: 11.0.0\n  digest: %s\n  image: grafana/grafana\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an image: key with a tag: and a digest: key is rejected"

reset_tree
printf 'grafana:\n  repository: grafana/grafana\n  tag: 11.0.0\n  digest: %s\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "a repository: key with a tag: and a digest: key is rejected"

reset_tree
printf 'grafana:\n  image: grafana/grafana\n  tag: 11.0.0\n' >"$work/deploy/x.yaml"
expect_fail "an image: key with a tag: key without a digest" "deploy/x.yaml:3: grafana/grafana 11.0.0"

reset_tree
printf 'grafana:\n  image: grafana/grafana\n  digest: sha256:0123\n' >"$work/deploy/x.yaml"
expect_fail "an image: key with a short digest: key" "deploy/x.yaml:2: grafana/grafana"

reset_tree
printf 'grafana:\n  repository: grafana/grafana\n  tag: 11.0.0\n  digest: latest\n' >"$work/deploy/x.yaml"
expect_fail "a repository: key with a digest: key that holds no digest" "deploy/x.yaml:3: grafana/grafana 11.0.0"

reset_tree
printf 'grafana: {image: grafana/grafana, tag: 11.0.0}\n' >"$work/deploy/x.yaml"
expect_fail "an image: key with a tag: key in the flow form" "deploy/x.yaml:1: grafana/grafana 11.0.0"

reset_tree
printf 'grafana: {image: grafana/grafana, tag: 11.0.0, digest: %s}\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "the flow form with a digest: key is rejected"

# A chart dependency from a repository alias is not an image.
reset_tree
printf 'dependencies:\n  - name: a\n    version: 1.2.3\n    repository: "@stable"\n  - name: b\n    repository: alias:stable\n    version: 1.2.3\n' >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "a chart dependency from a repository alias is taken for an image"

# A new YAML document starts over: keys of the one before are not paired.
reset_tree
printf 'repository: docker.io/library/postgres\n---\ntag: v1\n...\nimage: postgres\n---\ndigest: %s\n' "$digest" >"$work/deploy/x.yaml"
expect_fail "an image with no tag before a new document" "deploy/x.yaml:5: postgres"

reset_tree
printf 'repository: docker.io/library/postgres\n---\ntag: v1\n' >"$work/deploy/x.yaml"
expect_fail "a tag: key paired with a repository: key of the document before" "deploy/x.yaml:1: docker.io/library/postgres"

# A registry: key is part of the name; an empty tag is a tag without a digest.
reset_tree
printf 'gpu:\n  registry: nvcr.io\n  repository: nvidia/gpu-operator\n  tag: v26.3.3\n' >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an NVIDIA image named with a registry: key is rejected"

reset_tree
printf 'db:\n  registry: docker.io\n  repository: library/postgres\n  tag: "16"\n' >"$work/deploy/x.yaml"
expect_fail "an image by tag named with a registry: key" "deploy/x.yaml:4: docker.io/library/postgres 16"

reset_tree
printf 'a:\n  registry: nvcr.io\n  image: nvidia/k8s-device-plugin\n  version: v0.18.0\nb: {registry: nvcr.io, image: nvidia/dcgm, tag: v4}\n' >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an NVIDIA image named with a registry: and an image: key is rejected"

reset_tree
printf 'db:\n  registry: docker.io\n  image: library/postgres\n  tag: "16"\n' >"$work/deploy/x.yaml"
expect_fail "an image by tag named with a registry: and an image: key" "deploy/x.yaml:4: docker.io/library/postgres 16"

reset_tree
printf 'db: {registry: docker.io, image: library/postgres}\n' >"$work/deploy/x.yaml"
expect_fail "an image with no tag named with a registry: key in the flow form" "deploy/x.yaml:1: docker.io/library/postgres"

reset_tree
printf 'db:\n  repository: docker.io/library/postgres\n  tag: "" # the chart version\n' >"$work/deploy/x.yaml"
expect_fail "an image with an empty tag" "deploy/x.yaml:3: docker.io/library/postgres \"\""

# A repository: key with no tag, or a tag key with no value, names an image
# with no tag; so does the flow form with an empty tag or none.
reset_tree
printf 'db:\n  repository: docker.io/library/postgres\n  pullPolicy: Always\n' >"$work/deploy/x.yaml"
expect_fail "a repository: key with no tag" "deploy/x.yaml:2: docker.io/library/postgres"

reset_tree
printf 'db:\n  repository: docker.io/library/postgres\n  tag:\n' >"$work/deploy/x.yaml"
expect_fail "a tag: key with no value" "deploy/x.yaml:2: docker.io/library/postgres"

reset_tree
printf 'db:\n  repository: docker.io/library/postgres\n  digest: %s\n' "$digest" >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "a repository: key with a digest: key and no tag is rejected"

reset_tree
printf 'deps:\n  - repository: https://charts.example.com\n  - repository: "@stable"\ngpu:\n  repository: nvcr.io/nvidia/gpu-operator\n' >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "a chart source or an NVIDIA image with no tag is rejected"

reset_tree
printf 'db: {repository: docker.io/library/postgres, tag: ""}\n' >"$work/deploy/x.yaml"
expect_fail "an empty tag in the flow form" "deploy/x.yaml:1: docker.io/library/postgres \"\""

reset_tree
printf 'db: {image: postgres, pullPolicy: Always}\n' >"$work/deploy/x.yaml"
expect_fail "an image with no tag in the flow form" "deploy/x.yaml:1: postgres"

reset_tree
printf 'a: {image: kubeneuron-agent, tag: dev}\nb: {image: "{{ .Values.image }}"}\n' >"$work/deploy/x.yaml"
check >/dev/null 2>&1 || fail "an own image or a template in the flow form is rejected"

echo "verify-pins: OK (pinned tree passes; unpinned actions and images fail in workflows, composite actions and deploy/)"
