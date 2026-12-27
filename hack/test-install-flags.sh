#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Pins the flags of deploy/install.sh: every flag its parser accepts is in
# its --help text and named somewhere under docs/, and --help names no flag
# the parser does not accept.
#
#   hack/test-install-flags.sh

set -euo pipefail
# shellcheck source=hack/install-test-bash.sh
source "$(dirname "${BASH_SOURCE[0]}")/install-test-bash.sh"

REPO_ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL_SH="$REPO_ROOT/deploy/install.sh"

help=$(bash "$INSTALL_SH" --help)
[[ -n $help ]] || { echo "test-install-flags: empty help" >&2; exit 1; }
LC_ALL=C awk 'length > 80 {
	print "test-install-flags: help exceeds 80 columns on line " NR ": " $0
	bad = 1
}
END { exit bad }' <<<"$help" >&2

# Check the pasted example, including the line continuation. Only run
# the exact expected commands, in a shell with no executables on PATH.
url=https://github.com/kubeneuron/kubeneuron/releases/download/vX.Y.Z/install.sh
original="curl -fsSLO $url && bash install.sh --version vX.Y.Z"
example=$(awk '/^  curl -fsSLO / { n = 3 } n > 0 { print; n-- }' <<<"$help")
expected=$(printf '  curl -fsSLO %s\n %s &&\n  bash install.sh --version vX.Y.Z' "\\" "$url")
joined=${example//$'\\\n'/}
if [[ $example != "$expected" || $(awk '{$1=$1}1' <<<"$joined" | paste -sd ' ' -) != "$original" ]]; then
	echo "test-install-flags: unexpected release download example" >&2
	exit 1
fi

mock_download() {
	local status=0
	# The inner shell expands the positional arguments of each mock.
	# shellcheck disable=SC2016
	env -i PATH=/nonexistent CURL_RC="$2" INSTALL_RC="$3" /bin/bash -c '
		curl() { printf "curl <%s>\n" "$@"; return "$CURL_RC"; }
		bash() { printf "bash <%s>\n" "$@"; return "$INSTALL_RC"; }
	'"$1" || status=$?
	printf 'exit %s\n' "$status"
}
for result in '0 0' '22 0' '0 1'; do
	read -r download install <<<"$result"
	if [[ $(mock_download "$original" "$download" "$install") != "$(mock_download "$example" "$download" "$install")" ]]; then
		echo "test-install-flags: pasted example changes arguments or exit status" >&2
		exit 1
	fi
done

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
