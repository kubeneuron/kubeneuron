// SPDX-License-Identifier: Apache-2.0

package journal

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The agent keeps the reader's cursor in its state directory. Whatever the
// cursor it gives back holds, a read neither fails nor returns an entry from
// before the tail of a journal it did not read, and the cursor of that read
// is one that the next read takes.
func FuzzNextAfterAnySavedCursor(f *testing.F) {
	f.Add("broken")
	f.Add(`{"FileList":"` + strings.Repeat("0", 64) + `","Positions":{}}`)
	f.Add(`{"FileList":"` + strings.Repeat("0", 64) + `","Positions":{"` + strings.Repeat("0", 32) + `":{"After":7}}}`)
	f.Add(`{"Starting":true,"Boot":"` + strings.Repeat("0", 32) + `","Since":1}`)
	f.Add(`{"Positions":null,"Starting":true}`)
	f.Fuzz(func(t *testing.T, after string) {
		dir := t.TempDir()
		header := make([]byte, 208)
		copy(header, "LPKSHHRH")
		binary.LittleEndian.PutUint64(header[88:], 208)
		binary.LittleEndian.PutUint64(header[160:], 42)
		if err := os.WriteFile(filepath.Join(dir, "system.journal"), header, 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := r.Next(context.Background(), Cursor(after))
		if err != nil || len(batch.Records) != 0 {
			t.Fatalf("Next(%q) = %+v, %v", after, batch, err)
		}
		next, err := r.Next(context.Background(), batch.Cursor)
		if err != nil || next.UnreadableEntries != 0 || len(next.Records) != 0 {
			t.Fatalf("Next(%q) after Next(%q) = %+v, %v", batch.Cursor, after, next, err)
		}
	})
}
