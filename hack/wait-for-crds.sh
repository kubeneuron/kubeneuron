#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0

# A newly created CRD can have status.conditions: null. kubectl wait
# treats that as an accessor error. A template range simply has no
# entries yet, and a failed GET remains an error.
wait_for_crds() {
	local timeout=$1 kubectl_bin=$2 crd state remaining
	shift 2
	local deadline=$((SECONDS + timeout))
	for crd in "$@"; do
		while :; do
			remaining=$((deadline - SECONDS))
			if ((remaining <= 0)); then
				printf 'timed out waiting for %s to become Established\n' "$crd" >&2
				return 1
			fi
			state=$("$kubectl_bin" get "$crd" --request-timeout="${remaining}s" \
				-o 'go-template={{range .status.conditions}}{{if eq .type "Established"}}{{.status}}{{end}}{{end}}' 2>/dev/null) || {
				printf 'could not read %s while waiting for Established\n' "$crd" >&2
				return 1
			}
			[[ $state == True ]] && break
			sleep 1
		done
	done
}

# The test scripts source this file to keep their own kubectl wrappers.
if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
	set -euo pipefail
	if (($# < 2)) || [[ ! $1 =~ ^[1-9][0-9]*$ ]]; then
		echo 'usage: bash hack/wait-for-crds.sh SECONDS crd/NAME ...' >&2
		exit 1
	fi
	wait_for_crds "$1" kubectl "${@:2}"
fi
