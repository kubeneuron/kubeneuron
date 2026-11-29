// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/journal"
)

const testBoot = "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8"

func firstBoot(t *testing.T) *BootRecord {
	t.Helper()
	return &BootRecord{Path: filepath.Join(t.TempDir(), "kernel-log-boot.json"), BootID: testBoot}
}

func uptimeOf(d time.Duration) func() (time.Duration, bool) {
	return func() (time.Duration, bool) { return d, true }
}

func TestFirstReadOfBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "kernel-log-boot.json")
	for i, step := range []struct {
		boot string
		want bool
	}{{testBoot, true}, {testBoot, false}, {"boot-after-reboot", true}, {"boot-after-reboot", false}, {"", false}} {
		got, err := FirstReadOfBoot(path, step.boot)
		if err != nil || got != step.want {
			t.Fatalf("step %d boot %q: first = %t %v, want %t", i, step.boot, got, err, step.want)
		}
	}
	if got, err := FirstReadOfBoot("", testBoot); got || err != nil {
		t.Fatalf("no path: %t %v, want false", got, err)
	}
	// A record that cannot be written reads as not first, so a reopen never
	// reads the boot again.
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := FirstReadOfBoot(filepath.Join(blocked, "kernel-log-boot.json"), testBoot); got || err == nil {
		t.Fatalf("unwritable record: %t %v, want false with an error", got, err)
	}
}

func TestParseUptimeAndTimestamp(t *testing.T) {
	if d, ok := parseUptime("1234.56 9876.54\n"); !ok || d != 1234560*time.Millisecond {
		t.Fatalf("uptime = %v %t", d, ok)
	}
	for _, bad := range []string{"", "x 1", "-1 2"} {
		if _, ok := parseUptime(bad); ok {
			t.Fatalf("uptime %q parsed", bad)
		}
	}
	if d, ok := parseTimestamp("6,42,720000000,-;NVRM: Xid"); !ok || d != 12*time.Minute {
		t.Fatalf("timestamp = %v %t", d, ok)
	}
	for _, bad := range []string{"NVRM: Xid", "6,42;NVRM", "6,42,x,-;NVRM"} {
		if _, ok := parseTimestamp(bad); ok {
			t.Fatalf("timestamp of %q parsed", bad)
		}
	}
}

// kmsgFile writes records as /dev/kmsg prints them: "prio,seq,usec,flags;msg".
func kmsgFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kmsg")
	var data []byte
	for _, l := range lines {
		data = append(data, l+"\n"...)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// drain reads a regular file to its end: the watcher closes the channel at EOF.
func drain(t *testing.T, w *Watcher) []int {
	t.Helper()
	ch, err := w.Watch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var xids []int
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return xids
			}
			xids = append(xids, ev.XID)
		case <-timeout:
			t.Fatal("watcher did not reach the end of the file")
		}
	}
}

func TestWatcherCatchUpReadsThisBootFromTheCatchUpTime(t *testing.T) {
	// Uptime 20 min: the catch-up reads from 10 min after boot.
	path := kmsgFile(t,
		"6,1,60000000,-;NVRM: Xid (PCI:0000:3b:00): 48, pid=1, older than the catch-up time",
		"6,2,720000000,-;NVRM: Xid (PCI:0000:3b:00): 79, pid=1, within it",
	)
	w := &Watcher{Path: path, BootID: testBoot, Boot: firstBoot(t), Uptime: uptimeOf(20 * time.Minute)}
	if got := drain(t, w); len(got) != 1 || got[0] != 79 {
		t.Fatalf("catch-up read %v, want only the record within the catch-up time", got)
	}
	// The catch-up is for one open: a reopen without a cursor reads from the
	// tail, as before.
	if got := drain(t, w); len(got) != 0 {
		t.Fatalf("reopen read %v, want the tail", got)
	}

	// A boot another agent has read, no record, or an unknown uptime: the
	// read starts at the tail.
	read := firstBoot(t)
	read.First()
	for name, w := range map[string]*Watcher{
		"boot already read": {Path: path, BootID: testBoot, Boot: &BootRecord{Path: read.Path, BootID: testBoot}, Uptime: uptimeOf(20 * time.Minute)},
		"no boot record":    {Path: path, BootID: testBoot, Uptime: uptimeOf(20 * time.Minute)},
		"unknown uptime":    {Path: path, BootID: testBoot, Boot: firstBoot(t), Uptime: func() (time.Duration, bool) { return 0, false }},
	} {
		if got := drain(t, w); len(got) != 0 {
			t.Fatalf("%s: read %v, want the tail", name, got)
		}
	}

	// Early in a boot everything in the ring is within the catch-up time.
	w = &Watcher{Path: path, BootID: testBoot, Boot: firstBoot(t), Uptime: uptimeOf(3 * time.Minute)}
	if got := drain(t, w); len(got) != 2 {
		t.Fatalf("early catch-up read %v, want both records", got)
	}
}

// A source that cannot open records nothing: the first agent on a new node
// may have no kernel log source, and the agent that has one catches up.
func TestBootIsRecordedOnlyWhenASourceOpens(t *testing.T) {
	boot := firstBoot(t)
	w := &Watcher{Path: filepath.Join(t.TempDir(), "absent"), BootID: testBoot, Boot: boot}
	if _, err := w.Watch(context.Background()); err == nil {
		t.Fatal("an absent kmsg opened")
	}
	s := &JournalSource{BootID: testBoot, Boot: boot}
	if _, err := s.Watch(context.Background()); err == nil {
		t.Fatal("a journal without a directory opened")
	}
	if _, err := os.Stat(boot.Path); !os.IsNotExist(err) {
		t.Fatalf("boot record written by sources that did not open: %v", err)
	}
	if first, err := FirstReadOfBoot(boot.Path, testBoot); !first || err != nil {
		t.Fatalf("the next agent: first = %t %v, want it to catch up", first, err)
	}
}

func TestWatcherWithACursorIgnoresCatchUp(t *testing.T) {
	dir := t.TempDir()
	cursor := filepath.Join(dir, "kmsg-cursor.json")
	if err := saveCursor(cursor, testBoot, 1); err != nil {
		t.Fatal(err)
	}
	path := kmsgFile(t,
		"6,1,60000000,-;NVRM: Xid (PCI:0000:3b:00): 48, pid=1, already read",
		"6,2,61000000,-;NVRM: Xid (PCI:0000:3b:00): 79, pid=1, older than the catch-up time but after the cursor",
	)
	w := &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: firstBoot(t), Uptime: uptimeOf(time.Hour)}
	if got := drain(t, w); len(got) != 1 || got[0] != 79 {
		t.Fatalf("read %v, want the record after the cursor, whatever its time", got)
	}
}

func TestJournalSourceCatchUpStartsFromTheCatchUpTime(t *testing.T) {
	dir := t.TempDir()
	f := &fakeJournal{}
	s := journalSource(t, f, filepath.Join(dir, "journal"), filepath.Join(dir, "journal-cursor.json"), nil)
	s.BootID, s.Boot, s.Uptime = testBoot, firstBoot(t), uptimeOf(25*time.Minute)
	stop := func() {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := s.Watch(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			f.mu.Lock()
			n := len(f.reads)
			f.mu.Unlock()
			if n > 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		for range ch {
		}
	}
	stop()
	want, err := journal.CatchUpCursor(testBoot, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.reads) == 0 || f.reads[0] != want {
		t.Fatalf("first read from %q, want the catch-up cursor %q", f.reads, want)
	}

	// A reopen in the same boot, without a saved cursor, reads from the tail.
	f.reads = nil
	if err := os.Remove(s.CursorPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	stop()
	if len(f.reads) == 0 || f.reads[0] != "" {
		t.Fatalf("reopen read from %q, want the tail", f.reads)
	}

	// A boot ID the journal cannot name starts at the tail.
	f.reads = nil
	s = journalSource(t, f, filepath.Join(dir, "journal"), filepath.Join(dir, "journal-cursor.json"), nil)
	s.BootID, s.Uptime = "not-a-boot-id", uptimeOf(25*time.Minute)
	s.Boot = &BootRecord{Path: filepath.Join(t.TempDir(), "kernel-log-boot.json"), BootID: s.BootID}
	stop()
	if len(f.reads) == 0 || f.reads[0] != "" {
		t.Fatalf("unknown boot read from %q, want the tail", f.reads)
	}
}
