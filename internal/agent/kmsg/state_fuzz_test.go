// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/journal"
)

const stateBoot = "boot-a"

func writeState(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// usableCursor says whether data is a kmsg cursor of stateBoot that the
// watcher resumes from, and its sequence number.
func usableCursor(data []byte) (uint64, bool) {
	var cf cursorFile
	if json.Unmarshal(data, &cf) != nil || cf.Version != cursorVersion || cf.BootID != stateBoot || cf.Seq == 0 {
		return 0, false
	}
	return cf.Seq, true
}

// Whatever the kmsg cursor file holds, the watcher resumes only at a cursor
// that the agent saved in this boot; with anything else it starts as without
// a cursor.
func FuzzLoadCursor(f *testing.F) {
	valid, err := json.Marshal(cursorFile{Version: cursorVersion, BootID: stateBoot, Seq: 1234})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add([]byte(`{"version":1,"boot_id":"boot-a","seq":0}`))
	f.Add([]byte(`{"version":2,"boot_id":"boot-a","seq":5}`))
	f.Add([]byte(`{"version":1,"seq":5}`))
	f.Add([]byte(`{"version":1,"boot_id":"boot-a","seq":-1}`))
	f.Add([]byte(`{"version":1,"boot_id":"boot-a","seq":18446744073709551616}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		seq, ok, err := loadCursor(writeState(t, "kmsg.cursor", data), stateBoot)
		want, usable := usableCursor(data)
		if ok != usable || seq != want || (ok && err != nil) {
			t.Fatalf("loadCursor() = %d, %t, %v; want %d, %t", seq, ok, err, want, usable)
		}
	})
}

// A kmsg cursor cut short at any byte is not resumed from.
func TestLoadCursorAfterTheCursorIsCutAtEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kmsg.cursor")
	if err := saveCursor(path, stateBoot, 1234); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(data); cut++ {
		if seq, ok, _ := loadCursor(writeState(t, "kmsg.cursor", data[:cut]), stateBoot); ok || seq != 0 {
			t.Fatalf("cut at %d: loadCursor() = %d, %t", cut, seq, ok)
		}
	}
	if seq, ok, err := loadCursor(path, stateBoot); !ok || seq != 1234 || err != nil {
		t.Fatalf("whole cursor: loadCursor() = %d, %t, %v", seq, ok, err)
	}
}

func testBootRecord(path string) *BootRecord {
	return &BootRecord{Path: path, BootID: stateBoot, Uptime: func() (time.Duration, bool) { return time.Hour, true }}
}

// Whatever the boot-read record holds, a source catches up only in a boot no
// agent has read, or when the record of this boot says that its catch-up was
// started and not finished. A record that cannot be read makes the sources
// start at the tail, and is replaced so that no later start reads the boot.
func FuzzBootRecord(f *testing.F) {
	for _, rec := range []bootReadFile{
		{Version: bootReadVersion, BootID: stateBoot, SinceUS: 5, Sources: map[string]string{SourceKMsg: catchUpStarted}, IDKey: make([]byte, eventKeySize)},
		{Version: bootReadVersion, BootID: stateBoot, Sources: map[string]string{SourceKMsg: catchUpDone, SourceJournal: catchUpStarted}},
		{Version: 1, BootID: stateBoot},
		{Version: bootReadVersion, BootID: "boot-b"},
	} {
		data, err := json.Marshal(rec)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
		f.Add(data[:len(data)/2])
	}
	f.Add([]byte(`{"version":2,"boot_id":"boot-a","sources":null}`))
	f.Add([]byte(`{"version":3,"boot_id":"boot-a"}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := writeState(t, "kernel-log-boot", data)
		b := testBootRecord(path)
		_, catchUp, track := b.Start(SourceKMsg, false)
		if key := b.EventKey(); key != nil && len(key) != eventKeySize {
			t.Fatalf("event key of %d bytes", len(key))
		}
		var rec bootReadFile
		known := json.Unmarshal(data, &rec) == nil && rec.Version >= 1 && rec.Version <= bootReadVersion
		var want bool
		switch {
		case !known:
			if _, again, _ := testBootRecord(path).Start(SourceKMsg, false); again {
				t.Fatal("the record that replaced an unreadable one makes the next start catch up")
			}
		case rec.BootID != stateBoot:
			want = true
		default:
			want = rec.Version == bootReadVersion && rec.Sources[SourceKMsg] == catchUpStarted
		}
		if catchUp != want || track != want {
			t.Fatalf("Start() = catch up %t, track %t; want %t", catchUp, track, want)
		}
	})
}

// A boot-read record cut short at any byte makes the sources start at the
// tail, and the next start does not catch up either.
func TestBootRecordAfterItIsCutAtEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kernel-log-boot")
	if _, catchUp, _ := testBootRecord(path).Start(SourceKMsg, false); !catchUp {
		t.Fatal("the first start of a boot does not catch up")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(data); cut++ {
		cutPath := writeState(t, "kernel-log-boot", data[:cut])
		for start := 1; start <= 2; start++ {
			if _, catchUp, track := testBootRecord(cutPath).Start(SourceKMsg, false); catchUp || track {
				t.Fatalf("cut at %d, start %d: catch up %t, track %t", cut, start, catchUp, track)
			}
		}
	}
}

// Whatever the journal cursor file holds, the journal source resumes only at
// the cursor it saved for its directory in this boot, and the next save
// replaces a file that cannot be read.
func FuzzJournalCursorFile(f *testing.F) {
	valid, err := json.Marshal(journalCursorFile{Version: journalCursorVersion, Cursors: map[string]journalCursorEntry{
		"/var/log/journal": {Cursor: "c-0", BootID: stateBoot},
		"/run/log/journal": {Cursor: "c-1", BootID: "boot-b"},
	}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add([]byte(`{"version":1,"cursors":null}`))
	f.Add([]byte(`{"version":2,"cursors":{}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		s := &JournalSource{CursorPath: writeState(t, "journal.cursor", data), Dir: "/var/log/journal", BootID: stateBoot}
		cursor, err := s.loadCursor()
		var file journalCursorFile
		readable := json.Unmarshal(data, &file) == nil && file.Version == journalCursorVersion
		var want journal.Cursor
		if entry := file.Cursors[s.Dir]; readable && entry.BootID == stateBoot {
			want = entry.Cursor
		}
		if (err == nil) != readable || cursor != want {
			t.Fatalf("loadCursor() = %q, %v; want %q, readable %t", cursor, err, want, readable)
		}
		if err := s.saveCursor("c-2"); err != nil {
			t.Fatal(err)
		}
		if cursor, err := s.loadCursor(); cursor != "c-2" || err != nil {
			t.Fatalf("after a save: loadCursor() = %q, %v", cursor, err)
		}
	})
}
