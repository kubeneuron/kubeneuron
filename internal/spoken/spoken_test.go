// SPDX-License-Identifier: Apache-2.0

package spoken

import (
	"testing"
	"time"
)

// The words of the durations that the texts give today: the window after
// which an observed incident resolves and the age beyond which an
// accelerator report is old, and around them. A duration that is not whole
// in a larger unit is said in the smaller one; days are said in hours.
func TestDuration(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{24 * time.Hour, "24 hours"},
		{48 * time.Hour, "48 hours"},
		{time.Hour, "1 hour"},
		{90 * time.Minute, "90 minutes"},
		{10 * time.Minute, "10 minutes"},
		{5 * time.Minute, "5 minutes"},
		{2 * time.Minute, "2 minutes"},
		{time.Minute, "1 minute"},
		{time.Hour + 30*time.Second, "3630 seconds"},
		{61 * time.Second, "61 seconds"},
		{45 * time.Second, "45 seconds"},
		{time.Second, "1 second"},
		{1500 * time.Millisecond, "2 seconds"},
		{0, "0 seconds"},
	} {
		if got := Duration(tc.d); got != tc.want {
			t.Errorf("Duration(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}
