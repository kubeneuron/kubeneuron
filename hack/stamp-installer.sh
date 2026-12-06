#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Writes the release copy of deploy/install.sh: the tag and the controller and
# agent image digests replace the empty RELEASE_STAMPED, CONTROLLER_DIGEST and
# AGENT_DIGEST assignments. The values are written as literals, so nothing in
# the caller's environment can change them; --controller-image and
# --agent-image stay the only way to install other images.
#
#   hack/stamp-installer.sh VERSION CONTROLLER_DIGEST AGENT_DIGEST SRC DST

set -euo pipefail

(($# == 5)) || { echo "usage: $0 VERSION CONTROLLER_DIGEST AGENT_DIGEST SRC DST" >&2; exit 2; }
version=$1 controller_digest=$2 agent_digest=$3 src=$4 dst=$5
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "stamp-installer: bad version $version" >&2; exit 1; }
for d in "$controller_digest" "$agent_digest"; do
	[[ $d =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "stamp-installer: bad digest $d" >&2; exit 1; }
done
for v in RELEASE_STAMPED CONTROLLER_DIGEST AGENT_DIGEST; do
	[[ $(grep -c "^$v=" "$src") == 1 ]] || { echo "stamp-installer: $src has no single $v= line" >&2; exit 1; }
done
sed -E \
	-e "s|^RELEASE_STAMPED=.*|RELEASE_STAMPED=${version}|" \
	-e "s|^CONTROLLER_DIGEST=.*|CONTROLLER_DIGEST=${controller_digest}|" \
	-e "s|^AGENT_DIGEST=.*|AGENT_DIGEST=${agent_digest}|" \
	"$src" >"$dst"
grep -qx "RELEASE_STAMPED=${version}" "$dst"
grep -qx "CONTROLLER_DIGEST=${controller_digest}" "$dst"
grep -qx "AGENT_DIGEST=${agent_digest}" "$dst"
bash -n "$dst"
