// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"os"
	"regexp"
	"testing"
	"time"
)

// A complete final record that reads as JSON but cannot be applied is
// corruption like any other complete line. Dropped as a torn append, it took
// a running action back to received with its lease, and an agent restarted
// within the lease ran the action again.
func TestOpenRefusesADamagedFinalRecord(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
	}{
		{"update time zeroed", `"updated_at":"[^"]*"`, `"updated_at":"0001-01-01T00:00:00Z"`},
		{"lease token changed", `"lease_token":"lease-1"`, `"lease_token":"lease-2"`},
		{"timeout changed", `"timeout":60000000000`, `"timeout":60000000001`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal, path := openTestJournal(t)
			action := testAction("act-damaged")
			if _, err := journal.RecordReceived(action); err != nil {
				t.Fatal(err)
			}
			if _, err := journal.SetClaim(action.ID, "lease-1", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := journal.MarkRunning(action.ID); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// SplitAfter leaves an empty element after the final newline.
			lines := bytes.SplitAfter(data, []byte{'\n'})
			final := len(lines) - 2
			damaged := regexp.MustCompile(tc.from).ReplaceAll(lines[final], []byte(tc.to))
			if bytes.Equal(damaged, lines[final]) {
				t.Fatalf("the damage did not change the final record %q", lines[final])
			}
			lines[final] = damaged
			damagedFile := bytes.Join(lines, nil)
			if err := os.WriteFile(path, damagedFile, 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := Open(path); err == nil {
				t.Fatal("Open() of a journal whose final record cannot be applied error = nil, want a refusal")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, damagedFile) {
				t.Fatalf("Open() changed the journal it refused:\n%s", after)
			}
		})
	}
}
