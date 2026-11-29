// SPDX-License-Identifier: Apache-2.0

package journal

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	bootNow    = "6f1c2a3b4d5e4f60817293a4b5c6d7e8"
	bootBefore = "0123456789abcdef0123456789abcdef"
)

type testEntry struct {
	boot      string
	monotonic time.Duration
	message   string
}

// writeKernelJournal writes a system.journal whose kernel entries are
// entries, in order; the header's newest entry is the last one.
func writeKernelJournal(t *testing.T, dir string, entries []testEntry) {
	t.Helper()
	buf := make([]byte, 208)
	copy(buf, "LPKSHHRH")
	put := binary.LittleEndian.PutUint64
	put(buf[88:], 208)
	add := func(kind byte, size int) int {
		for len(buf)%8 != 0 {
			buf = append(buf, 0)
		}
		off := len(buf)
		buf = append(buf, make([]byte, size)...)
		buf[off] = kind
		put(buf[off+8:], uint64(size))
		put(buf[136:], uint64(off))
		put(buf[96:], uint64(len(buf)-208))
		return off
	}
	data := func(field string) int { off := add(1, 64+len(field)); copy(buf[off+64:], field); return off }
	transport := data("_TRANSPORT=kernel")
	var offsets []int
	for i, e := range entries {
		msg := data("MESSAGE=" + e.message)
		off := add(3, 96)
		seq := uint64(i + 1)
		put(buf[off+16:], seq)
		put(buf[off+32:], uint64(e.monotonic/time.Microsecond))
		boot, err := hex.DecodeString(e.boot)
		if err != nil {
			t.Fatal(err)
		}
		copy(buf[off+40:off+56], boot)
		put(buf[off+64:], uint64(transport))
		put(buf[off+80:], uint64(msg))
		put(buf[160:], seq)
		copy(buf[56:72], boot)
		put(buf[200:], uint64(e.monotonic/time.Microsecond))
		offsets = append(offsets, off)
	}
	put(buf[transport+40:], uint64(offsets[0]))
	if len(offsets) > 1 {
		array := add(6, 24+8*(len(offsets)-1))
		for i, off := range offsets[1:] {
			put(buf[array+24+8*i:], uint64(off))
		}
		put(buf[transport+48:], uint64(array))
	}
	put(buf[transport+56:], uint64(len(offsets)))
	if err := os.WriteFile(filepath.Join(dir, "system.journal"), buf, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, r Reader, cursor Cursor) ([]string, Cursor) {
	t.Helper()
	var messages []string
	for range 10 {
		b, err := r.Next(context.Background(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		if b.UnreadableEntries != 0 {
			t.Fatalf("unreadable entries %d", b.UnreadableEntries)
		}
		for _, rec := range b.Records {
			messages = append(messages, rec.Message)
		}
		cursor = b.Cursor
		if !b.More {
			return messages, cursor
		}
	}
	t.Fatal("reader did not reach the tail")
	return nil, ""
}

func TestCatchUpReadsOnlyThisBootFromSince(t *testing.T) {
	dir := t.TempDir()
	writeKernelJournal(t, dir, []testEntry{
		{bootBefore, 20 * time.Minute, "previous boot"},
		{bootNow, time.Minute, "this boot, before since"},
		{bootNow, 12 * time.Minute, "this boot, after since"},
	})
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	start, err := CatchUpCursor("6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8", 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got, cursor := readAll(t, r, start)
	if len(got) != 1 || got[0] != "this boot, after since" {
		t.Fatalf("catch-up read %q, want only this boot's entry after since", got)
	}
	// The cursor after the catch-up is an ordinary one: nothing again.
	if again, _ := readAll(t, r, cursor); len(again) != 0 {
		t.Fatalf("read again %q", again)
	}
	// The zero cursor still starts at the tail.
	if tail, _ := readAll(t, r, ""); len(tail) != 0 {
		t.Fatalf("tail read %q", tail)
	}
}

func TestCatchUpStartsAtTheTailOfAnotherBootsFile(t *testing.T) {
	for name, entries := range map[string][]testEntry{
		"newest entry of another boot": {{bootNow, 12 * time.Minute, "this boot"}, {bootBefore, 30 * time.Minute, "previous boot"}},
		"newest entry before since":    {{bootNow, 2 * time.Minute, "this boot, early"}},
	} {
		dir := t.TempDir()
		writeKernelJournal(t, dir, entries)
		r, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		start, err := CatchUpCursor(bootNow, 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := readAll(t, r, start); len(got) != 0 {
			t.Fatalf("%s: read %q, want the tail", name, got)
		}
	}
}

func TestCatchUpCursorNeedsABootID(t *testing.T) {
	for _, bad := range []string{"", "boot-1", "6f1c2a3b"} {
		if _, err := CatchUpCursor(bad, time.Minute); err == nil {
			t.Fatalf("boot %q accepted", bad)
		}
	}
	if _, err := CatchUpCursor(bootNow, -time.Second); err == nil {
		t.Fatal("negative since accepted")
	}
}

// An entry read again from the same start has the same ID; two entries have
// two.
func TestRecordIDNamesTheEntry(t *testing.T) {
	dir := t.TempDir()
	writeKernelJournal(t, dir, []testEntry{
		{bootNow, 11 * time.Minute, "first"},
		{bootNow, 12 * time.Minute, "second"},
	})
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	start, err := CatchUpCursor(bootNow, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ids := func() []string {
		b, err := r.Next(context.Background(), start)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, rec := range b.Records {
			out = append(out, rec.ID)
		}
		return out
	}
	first, again := ids(), ids()
	if len(first) != 2 || first[0] == "" || first[0] == first[1] || !slices.Equal(first, again) {
		t.Fatalf("IDs %q and %q, want two distinct IDs read the same way twice", first, again)
	}
	if id, seq, ok := strings.Cut(first[0], ":"); !ok || len(id) != 32 || seq == "" {
		t.Fatalf("ID %q, want <sequence number ID>:<sequence number>", first[0])
	}
}
