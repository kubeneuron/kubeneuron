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
# hack/*.sh, and what deploy/ ships, the repository/tag form of Helm values
# and custom resources included. Images this repository builds or releases
# itself (kubeneuron-*, ghcr.io/kubeneuron/*, local fixtures) and shell
# variables are not external inputs and are not checked; nor, for now, are
# the NVIDIA images in deploy/, which stay tag only. BusyBox is checked wherever the tree names it,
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

# What deploy/ ships: the manifests, values, samples and scripts a user
# applies or runs.
deploy=()
while IFS= read -r f; do
	deploy+=("$f")
done < <(git ls-files -- deploy)

# Images: image: / --image= / FROM / docker run|pull <ref> with a tag and no digest.
# The name holds a letter, so a port mapping (-p 5000:5000) is not taken for one.
ref='[a-z0-9._/-]*[a-z][a-z0-9._/-]*:[A-Za-z0-9._-]+'
inline="(image:[[:space:]]*[\"']?|--image[= ]|^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?|docker (run|pull)([[:space:]]+-[^[:space:]]+([[:space:]]+[^-[:space:]][^[:space:]]*)?)*[[:space:]]+)${ref}([[:space:]\"']|\$)"
# Comment lines are skipped. An image this repository builds is skipped by
# the reference itself, not by the rest of the line: one released under
# ghcr.io/kubeneuron/, or a local name (kubeneuron-*, dcgm-fixture) with no
# registry or path in front of it.
own='^(ghcr\.io/kubeneuron/|(kubeneuron-[a-z][a-z0-9-]*|dcgm-fixture):)'
at_end="(${ref})[[:space:]\"']?\$"
while IFS= read -r hit; do
	line=${hit#*:*:}
	[[ $line =~ ^[[:space:]]*# ]] && continue
	while IFS= read -r m; do
		[[ $m =~ $at_end ]] || continue
		[[ ${BASH_REMATCH[1]} =~ $own ]] && continue
		bad "image without a digest (pin name:tag@sha256:...): $hit"
		break
	done < <(grep -oE "$inline" <<<"$line" || true)
done < <(grep -HnIE "$inline" "${workflows[@]}" build/Dockerfile hack/*.sh ${deploy[@]+"${deploy[@]}"} || true)

# Images in deploy/ as Helm values and custom resources name them: a
# repository: key and a tag: (or version:) key in the same mapping, in either
# order, in block or flow form ({repository: ..., tag: ...}); the tag must
# carry the digest (tag: vX.Y.Z@sha256:...). An image: key that names an
# image with no tag at all fails too, unless a repository: key beside it makes
# it part of a split name. Not checked: the NVIDIA images, which stay tag only
# for now; this repository's own images; and the lock, which keeps the digest
# in a key of its own and which internal/depprofile/pins_test.go ties to the
# manifests.
while IFS=$'\t' read -r kind hit; do
	case $kind in
	tag) bad "image without a digest (pin tag: <tag>@sha256:...): $hit" ;;
	*) bad "image without a tag and digest (pin name:tag@sha256:...): $hit" ;;
	esac
done < <(for f in ${deploy[@]+"${deploy[@]}"}; do
	case $f in
	*.yaml | *.yml) ;;
	*) continue ;;
	esac
	[[ $f == deploy/kubernetes/dependencies/versions.lock.yaml ]] && continue
	awk -v f="$f" '
		function clean(v) {
			sub(/[[:space:]]+#.*/, "", v); gsub(/["\047]/, "", v); sub(/[[:space:]]+$/, "", v)
			return v
		}
		# A Helm chart source (https://, oci://) is not an image.
		function exempt(r) {
			return r ~ /^nvcr\.io\/nvidia(\/|$)/ || r ~ /^ghcr\.io\/kubeneuron\// || r ~ /:\/\//
		}
		function check(r, v, n,   pinned) {
			# The length is tested apart: older mawk has no {n} intervals.
			pinned = v ~ /@sha256:[0-9a-f]+$/ && length(v) - index(v, "@sha256:") - 7 == 64
			if (!pinned && !exempt(r))
				print "tag\t" f ":" n ": " r " " v
		}
		# Leaving the mapping at indent i: an image named without a tag and
		# with no repository key beside it is reported.
		function leave(i) {
			if (I[i] != "")
				print "untagged\t" f ":" IN[i] ": " I[i]
			R[i] = ""; T[i] = ""; I[i] = ""
		}
		function leave_above(d,   i) {
			for (i = d + 1; i <= top; i++)
				leave(i)
			if (top > d)
				top = d
		}
		/^[[:space:]]*(#|$)/ { next }
		{
			match($0, /^[[:space:]]*(-[[:space:]]+)?/); d = RLENGTH; kv = substr($0, d + 1)
			leave_above(d)
			# A list item starts a new mapping at its own indent.
			if ($0 ~ /^[[:space:]]*-[[:space:]]/)
				leave(d)
			if (d > top)
				top = d
			# Flow form: {repository: ..., tag: ...} anywhere on the line.
			s = $0; sub(/[[:space:]]+#.*/, "", s)
			while (match(s, /\{[^{}]*\}/)) {
				n = split(substr(s, RSTART + 1, RLENGTH - 2), e, ","); s = substr(s, RSTART + RLENGTH)
				r = ""; v = ""
				for (k = 1; k <= n; k++) {
					sub(/^[[:space:]]+/, "", e[k])
					if (e[k] ~ /^["\047]?repository["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); r = clean(e[k])
					} else if (e[k] ~ /^["\047]?(tag|version)["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); v = clean(e[k])
					}
				}
				if (r != "" && v != "")
					check(r, v, NR)
			}
			if (match(kv, /^repository:[[:space:]]*/)) {
				r = clean(substr(kv, RLENGTH + 1))
				if (r == "" || r ~ /^[{[]/)
					next
				R[d] = r; I[d] = ""
				if (T[d] != "")
					check(r, T[d], TN[d])
				T[d] = ""
			} else if (match(kv, /^(tag|version):[[:space:]]*/)) {
				v = clean(substr(kv, RLENGTH + 1))
				if (v == "" || v ~ /^[{[]/)
					next
				if (R[d] != "")
					check(R[d], v, NR)
				else {
					T[d] = v; TN[d] = NR
				}
			} else if (match(kv, /^image:[[:space:]]*/)) {
				v = clean(substr(kv, RLENGTH + 1))
				# A bare name only: no tag, digest, template or variable.
				if (v !~ /^[a-z0-9][a-z0-9._\/-]*$/ || v ~ /^(null|true|false)$/ || R[d] != "")
					next
				if (v ~ /^ghcr\.io\/kubeneuron\// || v ~ /^(kubeneuron-[a-z][a-z0-9-]*|dcgm-fixture)$/ || v ~ /^nvcr\.io\/nvidia\//)
					next
				I[d] = v; IN[d] = NR
			}
		}
		END { leave_above(-1) }' "$f"
done)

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
