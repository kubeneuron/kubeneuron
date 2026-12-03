// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/journal"
)

const testBoot = "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8"

func firstBoot(t *testing.T) *BootRecord {
	t.Helper()
	return bootAt(filepath.Join(t.TempDir(), "kernel-log-boot.json"), 20*time.Minute)
}

// bootAt is the record at path as an agent started at uptime reads it.
func bootAt(path string, uptime time.Duration) *BootRecord {
	return &BootRecord{Path: path, BootID: testBoot, Uptime: uptimeOf(uptime)}
}

func uptimeOf(d time.Duration) func() (time.Duration, bool) {
	return func() (time.Duration, bool) { return d, true }
}

func readRecord(t *testing.T, path string) bootReadFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec bootReadFile
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

type start struct {
	since          time.Duration
	catchUp, track bool
}

func startOf(b *BootRecord, source string, haveCursor bool) start {
	since, catchUp, track := b.Start(source, haveCursor)
	return start{since, catchUp, track}
}

func TestBootRecordKeepsTheCatchUpUntilItIsDone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "kernel-log-boot.json")
	// The first agent of the boot, 20 min after boot: both sources catch up
	// from 10 min.
	first := bootAt(path, 20*time.Minute)
	want := start{10 * time.Minute, true, true}
	if got := startOf(first, SourceKMsg, false); got != want {
		t.Fatalf("kmsg start = %+v, want %+v", got, want)
	}
	if got := startOf(first, SourceJournal, false); got != want {
		t.Fatalf("journal start = %+v, want %+v", got, want)
	}
	if rec := readRecord(t, path); rec.Version != 2 || rec.BootID != testBoot || rec.SinceUS != uint64(10*time.Minute/time.Microsecond) ||
		rec.Sources[SourceKMsg] != "started" || rec.Sources[SourceJournal] != "started" {
		t.Fatalf("record %+v", rec)
	}
	first.Done(SourceJournal)

	// A restart 30 min later, before kmsg finished: kmsg catches up again
	// from the same time, the journal that finished starts at its cursor or
	// the tail.
	again := bootAt(path, 50*time.Minute)
	if got := startOf(again, SourceKMsg, false); got != want {
		t.Fatalf("kmsg after a restart = %+v, want %+v", got, want)
	}
	if got := startOf(again, SourceJournal, false); got != (start{}) {
		t.Fatalf("finished journal after a restart = %+v, want the tail", got)
	}
	// A source that resumes at its cursor finishes the catch-up from there.
	if got := startOf(bootAt(path, time.Hour), SourceKMsg, true); got != (start{10 * time.Minute, false, true}) {
		t.Fatalf("kmsg with a cursor = %+v, want it tracked without catch-up", got)
	}
	again.Done(SourceKMsg)
	if got := startOf(bootAt(path, time.Hour), SourceKMsg, false); got != (start{}) {
		t.Fatalf("finished kmsg = %+v, want the tail", got)
	}

	// A source no earlier agent of the boot opened starts at the tail.
	only := filepath.Join(t.TempDir(), "kernel-log-boot.json")
	startOf(bootAt(only, 20*time.Minute), SourceKMsg, false)
	if got := startOf(bootAt(only, 30*time.Minute), SourceJournal, false); got != (start{}) {
		t.Fatalf("journal added later in the boot = %+v, want the tail", got)
	}

	// After a reboot the new boot catches up from its own time.
	reboot := &BootRecord{Path: path, BootID: "boot-after-reboot", Uptime: uptimeOf(3 * time.Minute)}
	if got := startOf(reboot, SourceKMsg, false); got != (start{0, true, true}) {
		t.Fatalf("new boot = %+v, want a catch-up from boot", got)
	}
}

func TestBootRecordFailsSafeToTheTail(t *testing.T) {
	dir := t.TempDir()
	// A version 1 record, written by an agent before this one, names a boot
	// whose sources have caught up.
	v1 := filepath.Join(dir, "v1.json")
	if err := os.WriteFile(v1, []byte(`{"version":1,"boot_id":"`+testBoot+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := startOf(bootAt(v1, 20*time.Minute), SourceKMsg, false); got != (start{}) {
		t.Fatalf("v1 record = %+v, want the tail", got)
	}

	// Contents it cannot parse: the tail, and the record is replaced, so the
	// next boot catches up.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := startOf(bootAt(bad, 20*time.Minute), SourceKMsg, false); got != (start{}) {
		t.Fatalf("unparsable record = %+v, want the tail", got)
	}
	if got := startOf(bootAt(bad, 20*time.Minute), SourceKMsg, false); got != (start{}) {
		t.Fatalf("replaced record in the same boot = %+v, want the tail", got)
	}
	next := &BootRecord{Path: bad, BootID: "boot-after-reboot", Uptime: uptimeOf(20 * time.Minute)}
	if got := startOf(next, SourceKMsg, false); !got.catchUp {
		t.Fatalf("next boot after a replaced record = %+v, want a catch-up", got)
	}

	// A record that cannot be read or written, no path, no boot, or no
	// uptime: the tail.
	blocked := filepath.Join(dir, "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "dir.json")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*BootRecord{
		"unwritable":     bootAt(filepath.Join(blocked, "kernel-log-boot.json"), 20*time.Minute),
		"unreadable":     bootAt(unreadable, 20*time.Minute),
		"no path":        bootAt("", 20*time.Minute),
		"no boot":        {Path: filepath.Join(dir, "none.json"), Uptime: uptimeOf(20 * time.Minute)},
		"unknown uptime": {Path: filepath.Join(dir, "up.json"), BootID: testBoot, Uptime: func() (time.Duration, bool) { return 0, false }},
	} {
		if got := startOf(b, SourceKMsg, false); got != (start{}) {
			t.Fatalf("%s: %+v, want the tail", name, got)
		}
	}
	var none *BootRecord
	if got := startOf(none, SourceKMsg, false); got != (start{}) {
		t.Fatalf("nil record: %+v", got)
	}
	none.Done(SourceKMsg)
}

func TestParseUptimeAndTimestamp(t *testing.T) {
	if d, ok := parseUptime("1234.56 9876.54\n"); !ok || d != 1234560*time.Millisecond {
		t.Fatalf("uptime = %v %t", d, ok)
	}
	for _, bad := range []string{"", "x 1", "-1 2", "NaN 1", "inf 1", "1e300 1", "9300000000 1"} {
		if d, ok := parseUptime(bad); ok {
			t.Fatalf("uptime %q parsed as %v", bad, d)
		}
	}
	if d, ok := parseTimestamp("6,42,720000000,-;NVRM: Xid"); !ok || d != 12*time.Minute {
		t.Fatalf("timestamp = %v %t", d, ok)
	}
	// The largest time a Duration holds in microseconds, and past it.
	if d, ok := parseTimestamp("6,42,9223372036854775,-;NVRM: Xid"); !ok || d != 9223372036854775*time.Microsecond {
		t.Fatalf("timestamp = %v %t", d, ok)
	}
	for _, bad := range []string{"NVRM: Xid", "6,42;NVRM", "6,42,x,-;NVRM", "6,42,9223372036854776,-;NVRM", "6,42,9223372036854775807,-;NVRM"} {
		if d, ok := parseTimestamp(bad); ok {
			t.Fatalf("timestamp of %q parsed as %v", bad, d)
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
	w := &Watcher{Path: path, BootID: testBoot, Boot: firstBoot(t)}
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
	read.Start(SourceKMsg, false)
	read.Done(SourceKMsg)
	for name, w := range map[string]*Watcher{
		"boot already read": {Path: path, BootID: testBoot, Boot: bootAt(read.Path, 20*time.Minute)},
		"no boot record":    {Path: path, BootID: testBoot},
		"unknown uptime":    {Path: path, BootID: testBoot, Boot: &BootRecord{Path: filepath.Join(t.TempDir(), "b.json"), BootID: testBoot, Uptime: func() (time.Duration, bool) { return 0, false }}},
	} {
		if got := drain(t, w); len(got) != 0 {
			t.Fatalf("%s: read %v, want the tail", name, got)
		}
	}

	// Early in a boot everything in the ring is within the catch-up time.
	w = &Watcher{Path: path, BootID: testBoot, Boot: bootAt(filepath.Join(t.TempDir(), "kernel-log-boot.json"), 3*time.Minute)}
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
	if got := startOf(bootAt(boot.Path, 20*time.Minute), SourceKMsg, false); !got.catchUp {
		t.Fatalf("the next agent: %+v, want it to catch up", got)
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
	w := &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: bootAt(filepath.Join(dir, "kernel-log-boot.json"), time.Hour)}
	if got := drain(t, w); len(got) != 1 || got[0] != 79 {
		t.Fatalf("read %v, want the record after the cursor, whatever its time", got)
	}
}

func TestJournalSourceCatchUpStartsFromTheCatchUpTime(t *testing.T) {
	dir := t.TempDir()
	f := &fakeJournal{}
	s := journalSource(t, f, filepath.Join(dir, "journal"), filepath.Join(dir, "journal-cursor.json"), nil)
	s.BootID, s.Boot = testBoot, bootAt(filepath.Join(dir, "kernel-log-boot.json"), 25*time.Minute)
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
	s.BootID = "not-a-boot-id"
	s.Boot = &BootRecord{Path: filepath.Join(t.TempDir(), "kernel-log-boot.json"), BootID: s.BootID, Uptime: uptimeOf(25 * time.Minute)}
	stop()
	if len(f.reads) == 0 || f.reads[0] != "" {
		t.Fatalf("unknown boot read from %q, want the tail", f.reads)
	}
}

func drainEvents(t *testing.T, w *Watcher) []Event {
	t.Helper()
	ch, err := w.Watch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, ev)
		case <-timeout:
			t.Fatal("watcher did not reach the end of the file")
		}
	}
}

// An agent that stops before the agent took the events of its catch-up
// leaves the catch-up to the next start, from the same time: the record of
// the window is read again, once, and no record older than the window.
func TestWatcherCatchUpSurvivesARestartBeforeItIsDone(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "kernel-log-boot.json")
	cursor := filepath.Join(dir, "kmsg-cursor.json")
	path := kmsgFile(t,
		"6,1,300000000,-;NVRM: Xid (PCI:0000:3b:00): 48, pid=1, older than the catch-up time",
		"6,2,720000000,-;NVRM: Xid (PCI:0000:3b:00): 79, pid=1, within it",
	)
	// 20 min after boot: the catch-up reads from 10 min. The agent stops
	// before it acknowledges the event.
	first := drainEvents(t, &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: bootAt(record, 20*time.Minute)})
	if len(first) != 1 || first[0].XID != 79 {
		t.Fatalf("first agent read %v, want XID 79", first)
	}
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "started" {
		t.Fatalf("record after a stop before the ack: %+v, want kmsg started", rec)
	}

	// The next agent, 30 min later, reads from the same 10 min.
	w := &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: bootAt(record, 50*time.Minute)}
	again := drainEvents(t, w)
	if len(again) != 1 || again[0].XID != 79 {
		t.Fatalf("restarted agent read %v, want XID 79 once", again)
	}
	// The record is named the same both times, so the controller drops the
	// second event if it took the first.
	if want := "kmsg/" + testBoot + "/2"; first[0].Record != want || again[0].Record != want {
		t.Fatalf("records %q and %q, want %q", first[0].Record, again[0].Record, want)
	}
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "started" {
		t.Fatalf("record before the ack: %+v, want kmsg started", rec)
	}
	if err := again[0].Acknowledge(); err != nil {
		t.Fatal(err)
	}
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "done" {
		t.Fatalf("record after the ack: %+v, want kmsg done", rec)
	}

	// Later starts resume at the cursor, or without one at the tail.
	if got := drain(t, &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: bootAt(record, time.Hour)}); len(got) != 0 {
		t.Fatalf("start at the cursor read %v, want nothing", got)
	}
	if err := os.Remove(cursor); err != nil {
		t.Fatal(err)
	}
	if got := drain(t, &Watcher{Path: path, CursorPath: cursor, BootID: testBoot, Boot: bootAt(record, time.Hour)}); len(got) != 0 {
		t.Fatalf("start after the catch-up was done read %v, want the tail", got)
	}
}

// A catch-up that finds no event is done when the read reaches the tail.
func TestWatcherCatchUpWithoutEventsIsDoneAtTheTail(t *testing.T) {
	record := filepath.Join(t.TempDir(), "kernel-log-boot.json")
	path := kmsgFile(t, "6,1,720000000,-;eth0: link up")
	if got := drain(t, &Watcher{Path: path, BootID: testBoot, Boot: bootAt(record, 20*time.Minute)}); len(got) != 0 {
		t.Fatalf("read %v", got)
	}
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "done" {
		t.Fatalf("record %+v, want kmsg done", rec)
	}
}

// catchUpOnce returns the one kernel entry only to the catch-up cursor; the
// tail and a saved cursor read nothing.
type catchUpOnce struct {
	mu    sync.Mutex
	reads []journal.Cursor
	line  string
}

func (j *catchUpOnce) Next(_ context.Context, after journal.Cursor) (journal.Batch, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.reads = append(j.reads, after)
	if after == "" || after == "read" {
		return journal.Batch{Cursor: "read"}, nil
	}
	return journal.Batch{Records: []journal.Record{{Message: j.line}}, Cursor: "read"}, nil
}

func (j *catchUpOnce) first() journal.Cursor {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.reads) == 0 {
		return "none"
	}
	return j.reads[0]
}

func TestJournalCatchUpSurvivesARestartBeforeItIsDone(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "kernel-log-boot.json")
	cursor := filepath.Join(dir, "journal-cursor.json")
	open := func(j *catchUpOnce, uptime time.Duration) (*JournalSource, <-chan Event, context.CancelFunc) {
		s := &JournalSource{Dir: dir, CursorPath: cursor, BootID: testBoot, Boot: bootAt(record, uptime), Idle: time.Millisecond,
			Open: func(string) (journal.Reader, error) { return j, nil }}
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := s.Watch(ctx)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		return s, ch, cancel
	}
	next := func(ch <-chan Event) Event {
		select {
		case ev := <-ch:
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		return Event{}
	}
	want, err := journal.CatchUpCursor(testBoot, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	const xid = "NVRM: Xid (PCI:0000:3b:00): 79, pid=1, GPU has fallen off the bus."

	// The first agent, 20 min after boot, stops while the event of its
	// catch-up waits to be taken: no cursor is saved.
	j := &catchUpOnce{line: xid}
	_, ch, cancel := open(j, 20*time.Minute)
	if ev := next(ch); ev.XID != 79 {
		t.Fatalf("first agent read XID %d", ev.XID)
	}
	cancel()
	for range ch {
	}
	if _, err := os.Stat(cursor); !os.IsNotExist(err) {
		t.Fatalf("cursor saved before the ack: %v", err)
	}

	// The next agent, 30 min later, reads from the same catch-up time, once.
	j = &catchUpOnce{line: xid}
	_, ch, cancel = open(j, 50*time.Minute)
	ev := next(ch)
	if ev.XID != 79 || j.first() != want {
		t.Fatalf("restarted agent read XID %d from %q, want 79 from %q", ev.XID, j.first(), want)
	}
	if err := ev.Acknowledge(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for readRecord(t, record).Sources[SourceJournal] != "done" {
		if time.Now().After(deadline) {
			t.Fatalf("record %+v, want journal done after the batch was saved", readRecord(t, record))
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("second event %+v, want the entry once", ev)
		}
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	for range ch {
	}

	// Without a cursor a start after the catch-up was done reads the tail.
	if err := os.Remove(cursor); err != nil {
		t.Fatal(err)
	}
	j = &catchUpOnce{line: xid}
	_, ch, cancel = open(j, time.Hour)
	deadline = time.Now().Add(5 * time.Second)
	for j.first() == "none" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	for range ch {
	}
	if j.first() != "" {
		t.Fatalf("start after the catch-up read from %q, want the tail", j.first())
	}
}

// On a stream that stays open, as /dev/kmsg does, the catch-up is done when
// a read finds the ring empty and its event is taken.
func TestWatcherCatchUpIsDoneWhenAnOpenStreamRunsDry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kmsg")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	if _, err := writer.WriteString("6,2,720000000,-;NVRM: Xid (PCI:0000:3b:00): 79, pid=1, within the catch-up time\n"); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, "kernel-log-boot.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := (&Watcher{Path: path, CursorPath: filepath.Join(dir, "kmsg-cursor.json"), BootID: testBoot, Boot: bootAt(record, 20*time.Minute)}).Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ev Event
	select {
	case ev = <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	time.Sleep(2 * catchUpIdle)
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "started" {
		t.Fatalf("record before the ack: %+v, want kmsg started", rec)
	}
	if err := ev.Acknowledge(); err != nil {
		t.Fatal(err)
	}
	if rec := readRecord(t, record); rec.Sources[SourceKMsg] != "done" {
		t.Fatalf("record after the ack: %+v, want kmsg done", rec)
	}
	// The stream reads on after the catch-up.
	if _, err := writer.WriteString("6,3,1300000000,-;NVRM: Xid (PCI:0000:3b:00): 48, pid=1, later\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case ev = <-events:
		if ev.XID != 48 {
			t.Fatalf("later event %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no later event")
	}
}

// The record of a new boot holds a key of its own, in a file only the agent
// reads; an agent of the same boot finds the same key, and a record without
// one, or one that cannot be kept, gives none.
func TestBootRecordEventKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kernel-log-boot.json")
	key := bootAt(path, 20*time.Minute).EventKey()
	if len(key) != 32 || bytes.Equal(key, make([]byte, 32)) {
		t.Fatalf("key of %d bytes", len(key))
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode %v %v, want 0600", info.Mode(), err)
	}
	if again := bootAt(path, time.Hour).EventKey(); !bytes.Equal(again, key) {
		t.Fatal("a restart in the same boot found another key")
	}
	other := bootAt(filepath.Join(t.TempDir(), "kernel-log-boot.json"), 20*time.Minute).EventKey()
	if bytes.Equal(other, key) {
		t.Fatal("two records have one key")
	}
	if reboot := (&BootRecord{Path: path, BootID: "boot-after-reboot", Uptime: uptimeOf(time.Minute)}).EventKey(); len(reboot) != 32 || bytes.Equal(reboot, key) {
		t.Fatal("a new boot did not get a new key")
	}

	// A record of this boot without a key gets none in the boot.
	nokey := filepath.Join(dir, "nokey.json")
	b := bootAt(nokey, 20*time.Minute)
	b.Start(SourceKMsg, false)
	rec := readRecord(t, nokey)
	rec.IDKey = nil
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nokey, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := bootAt(nokey, time.Hour).EventKey(); got != nil {
		t.Fatal("a record without a key gave one")
	}
	if got := readRecord(t, nokey); got.IDKey != nil {
		t.Fatal("a key was added in the middle of a boot")
	}
	var none *BootRecord
	if none.EventKey() != nil || (&BootRecord{Path: filepath.Join(dir, "up.json"), BootID: testBoot, Uptime: func() (time.Duration, bool) { return 0, false }}).EventKey() != nil {
		t.Fatal("an unusable record gave a key")
	}
}
