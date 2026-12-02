// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// A refusal names the file, the line and the section of the docs that says
// what to do, not what the line holds.
func TestOpenRefusalNamesTheFileTheLineAndTheDocs(t *testing.T) {
	for _, tc := range []struct {
		name string
		line func(claimed Entry) []byte
		want string
		is   error
	}{
		{"a line that does not read", func(Entry) []byte { return []byte("xyz\n") },
			"cannot be read: invalid character 'x' looking for beginning of value", nil},
		{"an empty line", func(Entry) []byte { return []byte("\n") }, "is empty", nil},
		{"a line longer than a record", func(Entry) []byte { return []byte(strings.Repeat("x", maxRecordBytes) + "\n") },
			"has 131073 bytes, more than a record can have", nil},
		{"a record that cannot follow the lines before it", func(claimed Entry) []byte {
			reported := later(claimed, StateReported, time.Second)
			reported.LeaseToken, reported.LeaseExpiresAt = "", time.Time{}
			return recordLine(t, reported)
		}, "is not a record that can follow the lines before it: action journal invalid state transition: received -> reported", ErrInvalidTransition},
		// The error is the record's against the lines before it, not against
		// the record that an earlier version wrote before it on the line.
		{"that record after a whole record", func(claimed Entry) []byte {
			running := recordLine(t, later(claimed, StateRunning, time.Second))
			reported := later(claimed, StateReported, 2*time.Second)
			reported.LeaseToken, reported.LeaseExpiresAt = "", time.Time{}
			return join(running[:len(running)-1], recordLine(t, reported))
		}, "is not a record that can follow the lines before it: action journal invalid state transition: received -> reported", ErrInvalidTransition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, committed, claimed := claimedJournal(t, testAction("act-refused"), false)
			writeJournal(t, path, join(committed, tc.line(claimed)))

			_, err := Open(path)
			want := "line 3 of " + path + " " + tc.want +
				`; see "The agent exits because its action journal cannot be read" in docs/troubleshooting.md`
			if err == nil || err.Error() != want {
				t.Fatalf("Open() error = %v\nwant %s", err, want)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("Open() error = %v, want it to wrap %v", err, tc.is)
			}
			if strings.Contains(err.Error(), claimed.LeaseToken) {
				t.Fatalf("Open() error = %v holds the lease token", err)
			}
		})
	}
}

// The section that refusals name is in docs/troubleshooting.md, with the
// refusal it shows as an example.
func TestTroubleshootingHasTheSectionThatRefusalsName(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/troubleshooting.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	if !strings.Contains(doc, "\n## "+troubleshooting+"\n") {
		t.Fatalf("docs/troubleshooting.md has no section %q", troubleshooting)
	}
	var value any
	cause := json.Unmarshal([]byte("xyz"), &value)
	example := "opening action journal: " + refusal("/var/lib/kube-neuron/actions.jsonl", 3, "cannot be read", cause).Error()
	if !strings.Contains(doc, example) {
		t.Fatalf("docs/troubleshooting.md does not show the refusal\n%s", example)
	}
}
