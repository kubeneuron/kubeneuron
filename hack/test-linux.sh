#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Run self-contained Go tests on Linux, with Node.js for the panel.
# Usage: hack/test-linux.sh [./web ./hack/kindgroups ...]
set -euo pipefail
cd -P "$(dirname "$0")/.."

if [[ $# == 0 ]]; then
	set -- ./web
fi
go=${GO:-go}
limit=$(command -v gtimeout || command -v timeout) || {
	echo 'test-linux needs timeout or gtimeout (brew install coreutils)' >&2
	exit 1
}
image=docker.io/library/node:22-bookworm-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e
arch=$("$limit" -k 5 30 docker version --format '{{.Server.Arch}}') || {
	echo 'test-linux needs the docker CLI and a running Docker engine' >&2
	exit 1
}
export GOOS=linux GOARCH="$arch" CGO_ENABLED=0

# Keep the binaries on the same shared mount as the checkout. The Docker
# VM may not share the host's temporary directory.
mkdir -p bin
work=$(mktemp -d bin/test-linux.XXXXXXXX)
remove_container() {
	# A timed-out Docker client may have left a running container.
	if [[ -s $work/cid ]]; then
		"$limit" -k 5 15 docker rm -f "$(<"$work/cid")" >/dev/null 2>&1 || true
	fi
	rm -f "$work/cid"
}
trap 'remove_container; rm -rf "$work"' EXIT

run_package() {
	local pkg=$1
	rm -f "$work/unit.test" || return 1
	"$go" test -c -o "$work/unit.test" "$pkg" || return 1
	# With no test files Go reports the skip and writes no binary.
	[[ -f $work/unit.test ]] || return 0
	"$limit" -k 10 720 docker run --rm --init --cidfile "$work/cid" \
		--platform "linux/$arch" --user "$(id -u):$(id -g)" \
		--network none --read-only --tmpfs /tmp \
		--mount "type=bind,src=$PWD,dst=/src,readonly" --workdir "/src/$pkg" \
		--env KUBENEURON_TEST_REQUIRE_NODE=1 --entrypoint "/src/$work/unit.test" \
		"$image" -test.timeout=10m || return 1
	rm -f "$work/cid" || return 1
	printf 'PASS %s\n' "$pkg"
}

status=0
for pattern in "$@"; do
	if ! dirs=$("$go" list -f '{{.Dir}}' -- "$pattern") || [[ -z $dirs ]]; then
		printf 'FAIL %s\n' "$pattern" >&2
		status=1
		continue
	fi
	while IFS= read -r dir; do
		case "$dir" in
			"$PWD") pkg=. ;;
			"$PWD"/*) pkg=.${dir#"$PWD"} ;;
			*) echo "FAIL $dir is outside the checkout" >&2; status=1; continue ;;
		esac
		if ! run_package "$pkg"; then
			remove_container
			printf 'FAIL %s\n' "$pkg" >&2
			status=1
		fi
	done <<< "$dirs"
done
exit "$status"
