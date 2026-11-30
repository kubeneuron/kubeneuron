// SPDX-License-Identifier: Apache-2.0

// Package spoken words values in the texts that KubeNeuron shows people, as
// a person says them.
package spoken

import (
	"strconv"
	"time"
)

// Duration is d in whole hours, minutes or seconds, as a person says it.
func Duration(d time.Duration) string {
	count := func(n int64, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.FormatInt(n, 10) + " " + unit + "s"
	}
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return count(int64(d/time.Hour), "hour")
	case d >= time.Minute && d%time.Minute == 0:
		return count(int64(d/time.Minute), "minute")
	}
	return count(int64(d.Round(time.Second)/time.Second), "second")
}
