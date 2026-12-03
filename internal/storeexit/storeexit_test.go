// SPDX-License-Identifier: Apache-2.0

package storeexit

import "testing"

func TestRecognisedOnlyTheControllerSentences(t *testing.T) {
	for _, message := range []string{OpenFailed, NotEnoughSpace("2.5 GiB", "1023 MiB"), NotEnoughSpace("301 MiB", "299 MiB")} {
		if !Recognised(message) {
			t.Errorf("not recognised: %q", message)
		}
	}
	for _, message := range []string{
		"",
		"opening store: disk I/O error",
		OpenFailed + ": disk I/O error",
		NotEnoughSpace("2.5 GiB", "1.0 GiB") + " /var/lib/kubeneuron",
		NotEnoughSpace("a lot", "1.0 GiB"),
	} {
		if Recognised(message) {
			t.Errorf("recognised: %q", message)
		}
	}
}
