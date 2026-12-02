// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// recordLine is the line an append of entry writes.
func recordLine(t *testing.T, entry Entry) []byte {
	t.Helper()
	line, err := json.Marshal(newDiskRecord(entry))
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

func appendRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// journalStates decodes every line of the journal file as a whole record.
func journalStates(t *testing.T, path string) []State {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var states []State
	for i, line := range bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'}) {
		var record diskRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("journal line %d %q: %v", i+1, line, err)
		}
		states = append(states, record.Entry.State)
	}
	return states
}

// An append that fails part way, as on a full disk, leaves what it wrote
// after the last committed record. The next append must start a line of its
// own: written onto that part, it made a line that cannot be read, and the
// agent could not open its journal again.
func TestAppendAfterAFailedAppendStartsALineOfItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		left func(line []byte) []byte
	}{
		{"part of the record", func(line []byte) []byte { return line[:40] }},
		{"the record without its newline", func(line []byte) []byte { return line[:len(line)-1] }},
		{"the whole record, whose sync failed", func(line []byte) []byte { return line }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal, path := openTestJournal(t)
			action := testAction("act-partial")
			received, err := journal.RecordReceived(action)
			if err != nil {
				t.Fatal(err)
			}
			// What the failed append of the running marker left; the journal
			// still holds the action as received.
			running := received
			running.State = StateRunning
			running.UpdatedAt = received.UpdatedAt.Add(time.Second)
			appendRaw(t, path, tc.left(recordLine(t, running)))

			if _, err := journal.MarkRunning(action.ID); err != nil {
				t.Fatalf("MarkRunning() after a failed append error = %v", err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("Open() after a failed append error = %v", err)
			}
			if entry, ok := reopened.Get(action.ID); !ok || entry.State != StateOutcomeUnknown {
				t.Fatalf("reopened entry = %#v, found %t; want the running action outcome-unknown", entry, ok)
			}
			want := []State{StateReceived, StateRunning, StateOutcomeUnknown}
			if got := journalStates(t, path); !equalStates(got, want) {
				t.Fatalf("journal records = %v, want %v", got, want)
			}
		})
	}
}

func equalStates(a, b []State) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A file shorter than the records the journal committed was changed outside
// it. Appending there would write after a missing record, so the append is
// refused and the file left as it is.
func TestAppendRefusesAJournalShorterThanItsRecords(t *testing.T) {
	journal, path := openTestJournal(t)
	for _, id := range []string{"act-a", "act-b"} {
		if _, err := journal.RecordReceived(testAction(id)); err != nil {
			t.Fatal(err)
		}
	}
	cut := fileSize(t, path) - 10
	if err := os.Truncate(path, cut); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning("act-a"); err == nil {
		t.Fatal("MarkRunning() on a journal shorter than its records error = nil, want a refusal")
	}
	if size := fileSize(t, path); size != cut {
		t.Fatalf("journal size after the refused append = %d, want %d", size, cut)
	}
	if entry, _ := journal.Get("act-a"); entry.State != StateReceived {
		t.Fatalf("state after the refused append = %s, want %s", entry.State, StateReceived)
	}
}

// A compaction has replaced the file once its rename succeeds, even when the
// directory sync after it fails. The next append must take the new file as
// the committed one: neither refuse it as too short nor cut its records.
func TestAppendAfterACompactionWhoseDirectorySyncFailed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a user that file modes apply to")
	}
	journal, path := openTestJournal(t)
	reportEntry(t, journal, "act-old", true)
	if _, err := journal.RecordReceived(testAction("act-live")); err != nil {
		t.Fatal(err)
	}
	// A directory without read permission cannot be opened for its sync,
	// while a rename into it still works.
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := journal.CompactReported(0); err == nil {
		t.Fatal("CompactReported() error = nil, want the directory sync error")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := journal.MarkRunning("act-live"); err != nil {
		t.Fatalf("MarkRunning() after the compaction error = %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() after the compaction error = %v", err)
	}
	if _, ok := reopened.Get("act-old"); ok {
		t.Fatal("compacted act-old is back after reopen")
	}
	if entry, ok := reopened.Get("act-live"); !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("act-live after reopen = %#v, found %t; want outcome-unknown", entry, ok)
	}
}
