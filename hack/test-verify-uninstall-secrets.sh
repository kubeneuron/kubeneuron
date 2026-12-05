#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
python3 -I hack/verify-uninstall-secrets.py
# shellcheck disable=SC2016 # The backticks are literal Markdown, not a command.
sed 's/`<name>-panel-admin`,//' docs/uninstall.md >"$dir/missing.md"
if output=$(python3 -I hack/verify-uninstall-secrets.py deploy/install.sh "$dir/missing.md" 2>&1); then
	echo "expected a Secret missing from the guide to fail" >&2
	exit 1
fi
grep -Fq 'does not name <name>-panel-admin' <<<"$output"
# shellcheck disable=SC2016 # $NAME is the literal text in install.sh, not a shell variable.
sed 's/"\$NAME-webhook-token" //' deploy/install.sh >"$dir/install.sh"
if output=$(python3 -I hack/verify-uninstall-secrets.py "$dir/install.sh" docs/uninstall.md 2>&1); then
	echo "expected a Secret install.sh no longer deletes to fail" >&2
	exit 1
fi
grep -Fq 'names <name>-webhook-token, which install.sh does not delete' <<<"$output"
