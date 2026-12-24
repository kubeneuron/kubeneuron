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
sed '/uninstall_secrets=(/s/"\$NAME-webhook-token" //' deploy/install.sh >"$dir/install.sh"
if output=$(python3 -I hack/verify-uninstall-secrets.py "$dir/install.sh" docs/uninstall.md 2>&1); then
	echo "expected a Secret install.sh no longer deletes to fail" >&2
	exit 1
fi
grep -Fq 'names <name>-webhook-token, which install.sh does not delete' <<<"$output"
# shellcheck disable=SC2016 # $NAME is literal.
sed 's/"\$NAME-agent-client-ca")/"$NAME-agent-client-ca" "$NAME-extra")/' deploy/install.sh >"$dir/install.sh"
if output=$(python3 -I hack/verify-uninstall-secrets.py "$dir/install.sh" docs/uninstall.md 2>&1); then
	echo "expected a Secret added to the list in install.sh to fail" >&2
	exit 1
fi
grep -Fq 'does not name <name>-extra' <<<"$output"
# shellcheck disable=SC2016 # Both variables are literal.
sed 's/"\$NAME-agent-client-ca")/"$NAME-agent-client-ca" "$extra")/' deploy/install.sh >"$dir/install.sh"
if output=$(python3 -I hack/verify-uninstall-secrets.py "$dir/install.sh" docs/uninstall.md 2>&1); then
	echo "expected a name the checker cannot read to fail" >&2
	exit 1
fi
grep -Fq 'unreadable name in the uninstall Secret list' <<<"$output"
sed '/for secret in /s/uninstall_secrets/other_secrets/' deploy/install.sh >"$dir/install.sh"
if output=$(python3 -I hack/verify-uninstall-secrets.py "$dir/install.sh" docs/uninstall.md 2>&1); then
	echo "expected a loop reading a different list to fail" >&2
	exit 1
fi
grep -Fq 'loop over the uninstall Secret list not found' <<<"$output"
