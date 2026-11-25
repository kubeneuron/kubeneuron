#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Every build and test input that is fetched from outside must be immutable
# (audit #24, C4): a GitHub Action by full commit SHA, a container image by
# digest. A tag can be moved to different content after it was reviewed; a
# digest or a commit SHA cannot.
#
# Checked: .github/workflows/*, the composite actions under .github/actions
# (their steps run inside the workflows that call them), build/Dockerfile,
# hack/*.sh. Images this repository builds or releases itself (kubeneuron-*,
# ghcr.io/kubeneuron/*, local fixtures) and shell variables are not external
# inputs and are not checked. BusyBox is checked wherever the tree names it,
# the manifests, examples and docs a user applies included. Update procedure:
# docs/release-checklist.md, "Pinned inputs".
set -euo pipefail

cd "$(dirname "$0")/.."
fail=0
bad() {
	echo "verify-pins: $*" >&2
	fail=1
}

# The workflows and the composite actions they call.
workflows=(.github/workflows/*.y*ml)
while IFS= read -r f; do
	workflows+=("$f")
done < <(find .github/actions -type f -name 'action.y*ml' 2>/dev/null | sort)

# Actions: owner/repo[/path]@<40 hex> (a local ./ action or workflow is fine).
while IFS= read -r hit; do
	bad "unpinned action (use a full commit SHA with the version in a comment): $hit"
done < <(grep -HnE '^\s*-?\s*uses:\s*[^.[:space:]]' "${workflows[@]}" | grep -vE 'uses:\s*[^@[:space:]]+@[0-9a-f]{40}(\s|$)' || true)

# Images: image: / --image= / FROM / docker run|pull <ref> with a tag and no digest.
ref='[a-z0-9][a-z0-9._/-]*:[A-Za-z0-9._-]+'
while IFS= read -r hit; do
	line=${hit#*:*:}
	[[ $line =~ ^[[:space:]]*# ]] && continue
	bad "image without a digest (pin name:tag@sha256:...): $hit"
done < <(grep -HnE "(image:[[:space:]]*|--image[= ]|^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?|docker (run|pull) (--rm )?)${ref}([[:space:]\"']|$)" \
	"${workflows[@]}" build/Dockerfile hack/*.sh |
	grep -vE "${ref}@sha256:[0-9a-f]{64}" |
	grep -vE '(kubeneuron-[a-z]+|ghcr\.io/kubeneuron/|dcgm-fixture|kindest/node:[^@]*\$)' || true)

# BusyBox: only the Docker Hub official image, by version tag and digest,
# never a mirror, a tag alone or no tag at all. What a user applies names one
# image, so an update cannot miss a copy.
busybox_refs() {
	git grep -nIoE '[A-Za-z0-9._/-]*busybox[:@][A-Za-z0-9._:@-]+' -- "$@" ':!hack/verify-pins.sh' || true
}
while IFS= read -r hit; do
	bad "BusyBox not as the official image by tag and digest (busybox:<version>@sha256:<digest>): $hit"
done < <(busybox_refs . | grep -vE ':(docker\.io/library/)?busybox:[0-9][A-Za-z0-9._-]*@sha256:[0-9a-f]{64}$' || true)
while IFS= read -r hit; do
	bad "BusyBox without a tag and digest (busybox:<version>@sha256:<digest>): $hit"
done < <(git grep -nIE "(image:[[:space:]]*[\"']?|\"image\":[[:space:]]*\"|--image[= ]|^FROM[[:space:]]+|docker (run|pull) (--rm )?)[A-Za-z0-9._/-]*busybox([[:space:]\"']|\$)" -- . ':!hack/verify-pins.sh' || true)
shipped=$(busybox_refs README.md config configs deploy docs examples | sed 's/^[^:]*:[0-9]*://' | sort -u)
if (($(grep -c . <<<"$shipped" || true) > 1)); then
	bad "the manifests, examples and docs name more than one BusyBox image: $(tr '\n' ' ' <<<"$shipped")"
fi

if ((fail)); then
	echo "verify-pins: FAILED" >&2
	exit 1
fi
echo "verify-pins: OK (actions pinned by commit SHA, images and BusyBox by digest)"
