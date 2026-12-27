#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# A stamped (released) installer resolves the controller and agent images from
# the digests stamped into it; RELEASE_STAMPED, CONTROLLER_DIGEST and
# AGENT_DIGEST in the environment change nothing. Only --controller-image and
# --agent-image override them.
# shellcheck disable=SC2016 # Single-quoted snippets run in the inner shell.
set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"
REPO_ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "test-install-stamp FAIL: $*" >&2; exit 1; }

c=sha256:$(printf 'c%.0s' {1..64})
a=sha256:$(printf 'a%.0s' {1..64})
evil=sha256:$(printf 'e%.0s' {1..64})
bash "$REPO_ROOT/hack/stamp-installer.sh" v9.8.7 "$c" "$a" "$REPO_ROOT/deploy/install.sh" "$work/install.sh"
! grep -nE '\$\{(RELEASE_STAMPED|CONTROLLER_DIGEST|AGENT_DIGEST)' "$work/install.sh" ||
	fail "the stamped installer still reads a stamped value from the environment"

# The image resolution block of the stamped installer, from the stamped
# assignments to the check that both images are set.
awk '/^RELEASE_STAMPED=/,/could not resolve component images/' "$work/install.sh" >"$work/resolve.sh"
[[ $(grep -c . "$work/resolve.sh") -ge 10 ]] || fail "could not extract the image resolution block"
printf 'printf "%%s %%s\\n" "$controller_image" "$agent_image"\n' >>"$work/resolve.sh"
resolve() { # $@ = environment assignments; the flags are given as CONTROLLER_IMAGE / AGENT_IMAGE
	env -i PATH="$PATH" "$@" bash -c '
		set -euo pipefail
		die() { echo "die: $*"; exit 1; }
		VERSION=v9.8.7 repo_root="" image_repo=ghcr.io/kubeneuron/kubeneuron
		CONTROLLER_IMAGE=${CONTROLLER_IMAGE:-} AGENT_IMAGE=${AGENT_IMAGE:-}
		. "$0"' "$work/resolve.sh"
}
want="ghcr.io/kubeneuron/kubeneuron/controller@$c ghcr.io/kubeneuron/kubeneuron/agent@$a"
[[ $(resolve) == "$want" ]] || fail "plain run: $(resolve)"
got=$(resolve CONTROLLER_DIGEST="$evil" AGENT_DIGEST="$evil")
[[ $got == "$want" ]] || fail "digests from the environment were used: $got"
got=$(resolve RELEASE_STAMPED= CONTROLLER_DIGEST= AGENT_DIGEST=)
[[ $got == "$want" ]] || fail "empty variables in the environment changed the images: $got"
got=$(resolve CONTROLLER_IMAGE=example.test/c:1 AGENT_IMAGE=example.test/a:1)
[[ $got == "example.test/c:1 example.test/a:1" ]] || fail "--controller-image / --agent-image not applied: $got"
echo "test-install-stamp: OK"
