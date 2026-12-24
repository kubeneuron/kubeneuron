#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# quiet_step runs one setup step and prints nothing while it succeeds. When
# it fails, stderr gets a line that names the step and its exit status, then
# the last 80 lines of the step's output, and the status is returned.
#   quiet_step <name of the step> <command> [argument]...
# Not for a step whose output can hold a credential.
quiet_step() {
	local step=$1 output status=0
	shift
	output=$("$@" 2>&1) || status=$?
	((status)) || return 0
	printf 'FAILED: %s (exit status %d). The end of its output:\n' "$step" "$status" >&2
	tail -n 80 <<<"${output:-(no output)}" >&2
	return "$status"
}
