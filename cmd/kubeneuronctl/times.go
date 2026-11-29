// SPDX-License-Identifier: Apache-2.0

package main

import "time"

// humanTime is how kubeneuronctl prints a point in time for a person to read:
// RFC 3339 in UTC, to the second, such as 2026-11-29T05:21:48Z. JSON output
// keeps the controller's values as they are.
func humanTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// humanTimeText is humanTime for a timestamp the CLI holds as JSON text.
// Text that is not a timestamp, such as "—" for a missing value, is printed
// as it came.
func humanTimeText(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return humanTime(t)
}
