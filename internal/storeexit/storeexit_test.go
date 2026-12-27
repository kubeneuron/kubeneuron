// SPDX-License-Identifier: Apache-2.0

package storeexit

import "testing"

func TestRecognisedOnlyTheControllerSentences(t *testing.T) {
	for _, message := range []string{OpenFailed, NotEnoughSpace("2.5 GiB", "1023 MiB", 41), NotEnoughSpace("301 MiB", "299 MiB", 47), RolledBack(48, 47), RolledBack(1, 0)} {
		if !Recognised(message) {
			t.Errorf("not recognised: %q", message)
		}
	}
	for _, message := range []string{
		"",
		"opening store: disk I/O error",
		OpenFailed + ": disk I/O error",
		NotEnoughSpace("2.5 GiB", "1.0 GiB", 41) + " /var/lib/kubeneuron",
		NotEnoughSpace("a lot", "1.0 GiB", 41),
		NotEnoughSpace("2.5 GiB", "1.0 GiB", 10000),
		RolledBack(48, -1),
		RolledBack(10000, 47),
		RolledBack(48, 47) + "\nmore",
		RolledBack(48, 47) + " /var/lib/kubeneuron",
	} {
		if Recognised(message) {
			t.Errorf("recognised: %q", message)
		}
	}
}
