// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/kmsg"
	"github.com/kubeneuron/kubeneuron/internal/journal"
)

// catchUpJournal holds one kernel entry that only a catch-up start reads;
// the tail and every later read return nothing.
type catchUpJournal struct{ message string }

func (j catchUpJournal) Next(_ context.Context, after journal.Cursor) (journal.Batch, error) {
	if after == "" || after == "read" {
		return journal.Batch{Cursor: "read"}, nil
	}
	return journal.Batch{Records: []journal.Record{{Message: j.message}}, Cursor: "read"}, nil
}

func firstEvent(t *testing.T, ch <-chan kmsg.Event) kmsg.Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("source closed without an event")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("source sent no event")
	}
	return kmsg.Event{}
}

// A fault printed 8 minutes before the agent started is read by both the
// kmsg and the journal catch-up, seconds apart, and posts one signal: the
// agent's detection window runs from when it handles an event, not from the
// time of the record.
func TestCatchUpOfBothSourcesPostsOneSignal(t *testing.T) {
	var posted int64
	controller := eventCountingController(t, &posted)
	defer controller.Close()
	clock := &testClock{now: time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))

	const boot = "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8"
	const xid = "NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, GPU has fallen off the bus."
	uptime := func() (time.Duration, bool) { return 30 * time.Minute, true }
	dir := t.TempDir()
	// The record was printed 22 minutes after boot: 8 minutes ago.
	kmsgPath := filepath.Join(dir, "kmsg")
	if err := os.WriteFile(kmsgPath, []byte("2,7,1320000000,-;"+xid+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	record := &kmsg.BootRecord{Path: filepath.Join(dir, "kernel-log-boot.json"), BootID: boot, Uptime: uptime}
	watcher := &kmsg.Watcher{Path: kmsgPath, BootID: boot, Boot: record}
	kmsgEvents, err := watcher.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source := &kmsg.JournalSource{Dir: dir, BootID: boot, Boot: record, Idle: time.Millisecond,
		Open: func(string) (journal.Reader, error) { return catchUpJournal{xid}, nil }}
	journalEvents, err := source.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Both sources write the boot record and their cursors into dir; wait for
	// them to stop before t.TempDir removes it.
	defer func() {
		cancel()
		for range kmsgEvents {
		}
		for range journalEvents {
		}
	}()

	fromKmsg := firstEvent(t, kmsgEvents)
	if !a.handleKernelEvent(ctx, fromKmsg) {
		t.Fatal("kmsg event not accepted")
	}
	clock.Advance(5 * time.Second)
	fromJournal := firstEvent(t, journalEvents)
	if !a.handleKernelEvent(ctx, fromJournal) {
		t.Fatal("journal event not accepted")
	}
	_ = fromJournal.Acknowledge()
	if fromKmsg.XID != 79 || fromJournal.XID != 79 {
		t.Fatalf("XIDs %d and %d, want 79 from both sources", fromKmsg.XID, fromJournal.XID)
	}
	if got := atomic.LoadInt64(&posted); got != 1 {
		t.Fatalf("posted = %d, want 1 (one fault caught up by two sources)", got)
	}
}

// New gives both sources one boot record beside the spool.
func TestAgentSharesOneBootRecordBesideTheSpool(t *testing.T) {
	a := journalAgent(t, t.TempDir(), func(string) (journal.Reader, error) { return tailJournal{}, nil })
	want := filepath.Join(filepath.Dir(a.cfg.SpoolPath), "kernel-log-boot.json")
	if a.watcher.Boot == nil || a.watcher.Boot != a.journalSource.Boot || a.kernelBoot != a.watcher.Boot || a.watcher.Boot.Path != want {
		t.Fatal("the kernel log sources do not share one boot record beside the spool")
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatalf("boot record written before a source opened: %v", err)
	}
}
