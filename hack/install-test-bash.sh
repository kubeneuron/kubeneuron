#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Before Bash 4.1, errexit can ignore a failed [[ ... ]] or (( ... ))
# assertion and let an installer test report success.
if ((BASH_VERSINFO[0] < 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] < 1))); then
	echo "Run the installer tests with Bash 4.1 or newer. This shell can ignore failed assertions." >&2
	exit 1
fi
