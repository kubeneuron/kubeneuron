// SPDX-License-Identifier: Apache-2.0

package actionjournal

import (
	"bytes"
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
