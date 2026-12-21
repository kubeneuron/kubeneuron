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
# A reference with a digest ends a match too, at its @: otherwise an option
# value shaped like name:tag in front of it (--add-host h:host-gateway) would
# be the longest match and taken for the image.
ref='[a-z0-9._/-]*[a-z][a-z0-9._/-]*:[A-Za-z0-9._-]+'
inline="(image:[[:space:]]*[\"']?|--image[= ]|^FROM[[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?|docker (run|pull)([[:space:]]+-[^[:space:]]+([[:space:]]+[^-[:space:]][^[:space:]]*)?)*[[:space:]]+)(${ref}([[:space:]\"']|\$)|[a-z0-9._/:-]*[a-z][a-z0-9._/:-]*@)"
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
		# By digest: a full one, or one a shell variable holds.
		if [[ $m == *@ ]]; then
			[[ ${line#*"$m"} =~ ^(sha256:[0-9a-f]{64}([^0-9a-f]|$)|\$\{?[A-Za-z_]) ]] && continue
			bad "image without a digest (pin name:tag@sha256:...): $hit"
			break
		fi
		[[ $m =~ $at_end ]] || continue
		[[ ${BASH_REMATCH[1]} =~ $own ]] && continue
		bad "image without a digest (pin name:tag@sha256:...): $hit"
		break
	done < <(grep -oE "$inline" <<<"$line" || true)
done < <(grep -HnIE "$inline" "${workflows[@]}" build/Dockerfile hack/*.sh ${deploy[@]+"${deploy[@]}"} || true)

# Images in deploy/ as Helm values and custom resources name them: a
# repository: key and a tag: (or version:) key in the same mapping, in either
# order, in block or flow form ({repository: ..., tag: ...}); the tag must
# carry the digest (tag: vX.Y.Z@sha256:...), unless a digest: key in the
# mapping holds a full one (digest: sha256:...). An image: key that names an
# image with no tag (image: name) is a split name the same way when there is no
# repository: key: its tag: or version: key must carry the digest, or a
# digest: key hold it; with neither, it fails as an image with no tag at all.
# Beside a repository: key, the image: key is part of the name, and so is a
# registry: key (registry: nvcr.io, repository: nvidia/...), which is also
# put in front of a bare image: key. A repository: key
# with no tag key, or with a tag key that has no value, fails as an image with
# no tag, unless a digest: key holds a full digest; so does the flow form with
# no tag. An empty tag (tag: "") fails, in block and flow form: Helm puts the
# chart version in its place. A new YAML document (---) starts over. Not checked: the NVIDIA images, which stay tag only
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
		# A Helm chart source (https://, oci://, a repository alias @name or
		# alias:name) is not an image.
		function exempt(r) {
			return r ~ /^nvcr\.io\/nvidia(\/|$)/ || r ~ /^ghcr\.io\/kubeneuron\// || r ~ /:\/\// || r ~ /^(@|alias:)/
		}
		# The length is tested apart: older mawk has no {n} intervals.
		function pinned(v) {
			return v ~ /@sha256:[0-9a-f]+$/ && length(v) - index(v, "@sha256:") - 7 == 64
		}
		function digest(v) {
			return v ~ /^sha256:[0-9a-f]+$/ && length(v) == 71
		}
		function check(r, v, dg, n) {
			if (!pinned(v) && !digest(dg) && !exempt(r))
				print "tag\t" f ":" n ": " r " " v
		}
		# An image named with no tag and no digest.
		function untagged(r, dg, n) {
			if (!digest(dg) && !exempt(r))
				print "untagged\t" f ":" n ": " r
		}
		# Leaving the mapping at indent i: its name (repository: or a bare
		# image:) with its tag and digest keys is checked, and an image named
		# with no tag and no digest is reported.
		function leave(i) {
			if (G[i] != "" && R[i] != "")
				R[i] = G[i] "/" R[i]
			else if (G[i] != "" && I[i] != "")
				I[i] = G[i] "/" I[i]
			if (R[i] != "" && T[i] != "")
				check(R[i], T[i], D[i], TN[i])
			else if (I[i] != "" && T[i] != "")
				check(I[i], T[i], D[i], TN[i])
			else if (R[i] != "")
				untagged(R[i], D[i], RN[i])
			else if (I[i] != "")
				untagged(I[i], D[i], IN[i])
			G[i] = ""; R[i] = ""; T[i] = ""; I[i] = ""; D[i] = ""
		}
		# A tag value: an empty quoted tag ("") is a tag too, as Helm puts
		# the chart version in only for a missing one.
		function tagval(v) {
			sub(/[[:space:]]+#.*/, "", v)
			if (v ~ /^(""|\047\047)[[:space:]]*$/)
				return "\"\""
			return clean(v)
		}
		function own(v) {
			return v ~ /^ghcr\.io\/kubeneuron\// || v ~ /^(kubeneuron-[a-z][a-z0-9-]*|dcgm-fixture)$/ || v ~ /^nvcr\.io\/nvidia\//
		}
		function leave_above(d,   i) {
			for (i = d + 1; i <= top; i++)
				leave(i)
			if (top > d)
				top = d
		}
		/^[[:space:]]*(#|$)/ { next }
		/^(---|\.\.\.)([[:space:]]|$)/ { leave_above(-1); next }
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
				g = ""; r = ""; im = ""; v = ""; dg = ""
				for (k = 1; k <= n; k++) {
					sub(/^[[:space:]]+/, "", e[k])
					if (e[k] ~ /^["\047]?repository["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); r = clean(e[k])
					} else if (e[k] ~ /^["\047]?image["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); im = clean(e[k])
					} else if (e[k] ~ /^["\047]?(tag|version)["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); v = tagval(e[k])
					} else if (e[k] ~ /^["\047]?registry["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); g = clean(e[k])
					} else if (e[k] ~ /^["\047]?digest["\047]?[[:space:]]*:/) {
						sub(/^[^:]*:[[:space:]]*/, "", e[k]); dg = clean(e[k])
					}
				}
				if (r == "" && im ~ /^[a-z0-9][a-z0-9._\/-]*$/ && im !~ /^(null|true|false)$/ && !own(im))
					r = im
				if (r != "" && g != "")
					r = g "/" r
				if (r ~ /^[{[]/ || r !~ /^[^[:space:]]+$/)
					continue
				if (v != "")
					check(r, v, dg, NR)
				else
					untagged(r, dg, NR)
			}
			if (match(kv, /^repository:[[:space:]]*/)) {
				r = clean(substr(kv, RLENGTH + 1))
				if (r == "" || r ~ /^[{[]/)
					next
				R[d] = r; RN[d] = NR
			} else if (match(kv, /^(tag|version):[[:space:]]*/)) {
				v = tagval(substr(kv, RLENGTH + 1))
				if (v == "" || v ~ /^[{[]/)
					next
				T[d] = v; TN[d] = NR
			} else if (match(kv, /^registry:[[:space:]]*/)) {
				G[d] = clean(substr(kv, RLENGTH + 1))
			} else if (match(kv, /^digest:[[:space:]]*/)) {
				D[d] = clean(substr(kv, RLENGTH + 1))
			} else if (match(kv, /^image:[[:space:]]*/)) {
				v = clean(substr(kv, RLENGTH + 1))
				# A bare name only: no tag, digest, template or variable.
				if (v !~ /^[a-z0-9][a-z0-9._\/-]*$/ || v ~ /^(null|true|false)$/)
					next
				if (own(v))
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
