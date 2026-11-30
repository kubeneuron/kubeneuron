#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# This commit's images for the kind jobs of CI, built once per run and
# architecture instead of in every job.
#
#   hack/kind-ci-images.sh save <dir> <target>...
#     builds each target as kubeneuron-<target>:ci-<commit>, the way the kind
#     scripts build it: operator, controller and agent from build/Dockerfile,
#     rehearsal-controller from test/replacement/Dockerfile. It saves them
#     to <dir>/images.tar and their image IDs to <dir>/images.txt.
#
#   hack/kind-ci-images.sh load <dir>
#     loads them and checks each against the commit checked out here, by
#     its tag, against the image ID that save recorded and against the
#     architecture of this runner. Once every image passes, it writes
#     BUILD_IMAGES=0 and <TARGET>_IMAGE for each image to $GITHUB_ENV, for
#     the kind scripts that the later steps of the job run.
set -euo pipefail
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
DOCKER_BIN=${DOCKER_BIN:-docker}

die() { printf 'kind-ci-images FAIL: %s\n' "$*" >&2; exit 1; }

save() {
	local dir=$1 tag target file image id
	local images=()
	shift
	tag=ci-$(git -C "$REPO_ROOT" rev-parse HEAD)
	mkdir -p "$dir"
	for target in "$@"; do
		case $target in
		operator | controller | agent) file=build/Dockerfile ;;
		rehearsal-controller) file=test/replacement/Dockerfile ;;
		*) die "unknown target: $target" ;;
		esac
		image=kubeneuron-$target:$tag
		"$DOCKER_BIN" build --target "$target" --tag "$image" --file "$REPO_ROOT/$file" "$REPO_ROOT"
		images+=("$image")
	done
	: >"$dir/images.txt"
	for image in "${images[@]}"; do
		id=$("$DOCKER_BIN" image inspect --format '{{.Id}}' "$image")
		echo "$image $id" | tee -a "$dir/images.txt"
	done
	"$DOCKER_BIN" save --output "$dir/images.tar" "${images[@]}"
}

load() {
	local dir=$1 tag arch image id loaded target name
	local names=()
	: "${GITHUB_ENV:?load writes the image names to GITHUB_ENV, as in a GitHub Actions step}"
	tag=ci-$(git -C "$REPO_ROOT" rev-parse HEAD)
	arch=$("$DOCKER_BIN" version --format '{{.Server.Arch}}')
	"$DOCKER_BIN" load --input "$dir/images.tar"
	while read -r image id; do
		target=${image%%:*}
		target=${target#kubeneuron-}
		case $target in
		operator | controller | agent | rehearsal-controller) ;;
		*) die "not an image of the kind jobs: $image" ;;
		esac
		[[ $image == "kubeneuron-$target:$tag" ]] || die "$image is not tagged for this commit, $tag"
		loaded=$("$DOCKER_BIN" image inspect --format '{{.Id}}' "$image") || die "$image did not load"
		[[ $loaded == "$id" ]] || die "$image loaded as $loaded, but the run built $id"
		[[ $("$DOCKER_BIN" image inspect --format '{{.Architecture}}' "$image") == "$arch" ]] ||
			die "$image is not for $arch, the architecture of this runner"
		name=${target^^}
		names+=("${name//-/_}_IMAGE=$image")
		echo "$image $id"
	done <"$dir/images.txt"
	((${#names[@]})) || die "no images in $dir/images.txt"
	printf '%s\n' "${names[@]}" BUILD_IMAGES=0 >>"$GITHUB_ENV"
}

case ${1:-} in
save) (($# >= 3)) || die "usage: $0 save <dir> <target>..."; shift; save "$@" ;;
load) (($# == 2)) || die "usage: $0 load <dir>"; load "$2" ;;
*) die "usage: $0 save <dir> <target>... | load <dir>" ;;
esac
