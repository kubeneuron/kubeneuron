#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# modernc.org/sqlite is tested with one modernc.org/libc, the version its own
# go.mod names, and its documentation ("Fragile modernc.org/libc dependency",
# https://gitlab.com/cznic/sqlite/-/issues/177) asks every program that
# imports it to use exactly that version. A libc update on its own still
# builds and passes our tests, so this fails unless the build selects the libc
# version that the selected modernc.org/sqlite requires. Move the two together:
# `go get modernc.org/sqlite@<version>` moves libc to the version it requires.
set -euo pipefail

cd "$(dirname "$0")/.."
GO=${GO:-go}
sqlite=$("$GO" list -m -f '{{.Version}}' modernc.org/sqlite)
selected=$("$GO" list -m -f '{{.Version}}' modernc.org/libc)
required=$("$GO" mod graph | awk -v from="modernc.org/sqlite@$sqlite" \
	'$1 == from && index($2, "modernc.org/libc@") == 1 { print substr($2, 18) }')
if [[ -z $required ]]; then
	echo "verify-sqlite-libc: the module graph shows no modernc.org/libc that modernc.org/sqlite $sqlite requires" >&2
	exit 1
fi
if [[ $selected != "$required" ]]; then
	echo "verify-sqlite-libc: modernc.org/sqlite $sqlite requires modernc.org/libc $required, but the build selects $selected." >&2
	echo "Use the libc version that the driver requires, or a driver version that requires $selected." >&2
	exit 1
fi
echo "verify-sqlite-libc: modernc.org/sqlite $sqlite with modernc.org/libc $selected, the version it requires"
