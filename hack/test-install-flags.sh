#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Pins the flags of deploy/install.sh: every flag its parser accepts is in
# its --help text and named somewhere under docs/, and --help names no flag
# the parser does not accept.
#
#   hack/test-install-flags.sh

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL_SH="$REPO_ROOT/deploy/install.sh"

parser=$(awk '/^while \(\(\$#\)\); do$/,/^done$/' "$INSTALL_SH" |
	grep -oE '^[[:space:]]+(-h\|)?--[a-z-]+(=\*)?\)' |
	grep -oE -- '--[a-z-]+' | grep -vx -- '--help' | sort -u)
usage=$(awk "/^\tcat <<'USAGE'\$/,/^USAGE\$/" "$INSTALL_SH" |
	grep -E '^  --' | grep -oE -- '--[a-z-]+' | sort -u)

[[ $(wc -l <<<"$parser") -ge 15 ]] || {
	echo "test-install-flags: found only $(wc -l <<<"$parser") parser flags; the extraction is broken" >&2
	exit 1
}

fail=0
if [[ $parser != "$usage" ]]; then
	echo "test-install-flags: the parser and --help differ (< parser only, > --help only):" >&2
	diff <(echo "$parser") <(echo "$usage") | grep '^[<>]' >&2 || true
	fail=1
fi
while read -r flag; do
	if ! grep -rqF -- "$flag" "$REPO_ROOT/docs"; then
		echo "test-install-flags: install.sh $flag is not named under docs/" >&2
		fail=1
	fi
done <<<"$parser"
((fail == 0)) || exit 1
echo "test-install-flags: OK ($(wc -l <<<"$parser" | tr -d ' ') flags)"
