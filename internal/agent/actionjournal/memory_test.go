// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
)

// allocated is how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A journal over its size limit is refused before it is read: the memory
// that Open takes does not grow with the file.
func TestOpenRefusesAJournalOverItsLimitWithoutReadingIt(t *testing.T) {
	saved := maxJournalBytes
	maxJournalBytes = 64 << 10
	t.Cleanup(func() { maxJournalBytes = saved })
	path := filepath.Join(t.TempDir(), "actions.jsonl")
	writeJournal(t, path, bytes.Repeat([]byte("x"), 1<<20))

	var err error
	n := allocated(func() { _, err = Open(path) })
	if want := "action journal exceeds 65536 byte limit"; err == nil || err.Error() != want {
		t.Fatalf("Open() error = %v, want %s", err, want)
	}
	if n >= uint64(maxJournalBytes) {
		t.Fatalf("Open() allocated %d bytes for a journal over its %d byte limit", n, maxJournalBytes)
	}
}

// A journal of many lines that Open refuses at its first one takes no memory
// for each of them: the file is not split into all of its lines first.
func TestOpenRefusesAJournalOfEmptyLinesInLittleMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "actions.jsonl")
	data := bytes.Repeat([]byte("\n"), 1<<20)
	writeJournal(t, path, data)

	var err error
	n := allocated(func() { _, err = Open(path) })
	if want := refusal(path, 1, "is empty", nil).Error(); err == nil || err.Error() != want {
		t.Fatalf("Open() error = %v\nwant %s", err, want)
	}
	if n > 2*uint64(len(data)) {
		t.Fatalf("Open() allocated %d bytes for a journal of %d bytes", n, len(data))
	}
}

// kept is how many records readRecords kept in file.
func kept(file journalFile) int {
	n := 0
	for _, line := range file.lines {
		n += len(line.before) + 1
	}
	return n
}

// Open refuses a journal at its first line with a record that no journal can
// apply, or at a line before it, and keeps no record of the lines after that
// one: many short lines that read as JSON but hold no record take no memory
// for each of them.
func TestOpenKeepsNoRecordsAfterOneThatNoJournalCanApply(t *testing.T) {
	data := lifecycleJournal(t)
	lines := bytes.Count(data, []byte{'\n'})
	noEntry := []byte(`{"version":1,"entry":{}}`)
	for _, tc := range []struct {
		name   string
		data   []byte
		line   int
		reason string
		kept   int
	}{
		{"objects", bytes.Repeat([]byte("{}\n"), 1<<16), 1, "unsupported action journal record version 0", 1},
		{"nulls", bytes.Repeat([]byte("null\n"), 1<<16), 1, "unsupported action journal record version 0", 1},
		{"objects after records", join(data, bytes.Repeat([]byte("{}\n"), 1<<16)), lines + 1, "unsupported action journal record version 0", lines + 1},
		// The first record and the one that ends the line.
		{"records without an entry on one line", append(bytes.Repeat(noEntry, 1<<12), '\n'), 1, "action ID must be between 1 and 256 bytes", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "actions.jsonl")
			writeJournal(t, path, tc.data)

			file, err := readRecords(path)
			if err != nil {
				t.Fatal(err)
			}
			if kept(file) != tc.kept {
				t.Fatalf("readRecords() kept %d records, want %d", kept(file), tc.kept)
			}
			_, err = Open(path)
			want := refusal(path, tc.line, "is not a record that can follow the lines before it", errors.New(tc.reason)).Error()
			if err == nil || err.Error() != want {
				t.Fatalf("Open() error = %v\nwant %s", err, want)
			}
		})
	}
}
