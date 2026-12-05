// SPDX-License-Identifier: Apache-2.0

package spool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var errDirSync = errors.New("directory sync failed")

// failDirSync makes every directory sync of s fail after the rename and
// records the directories it was asked to sync.
func failDirSync(s *Spool) *[]string {
	var dirs []string
	s.syncDir = func(dir string) error {
		dirs = append(dirs, dir)
		return errDirSync
	}
	return &dirs
}

func diskXIDs(t *testing.T, s *Spool) []int {
	t.Helper()
	events, err := s.readLocked()
	if err != nil {
		t.Fatal(err)
	}
	xids := []int{}
	for _, ev := range events {
		xids = append(xids, ev.XID)
	}
	return xids
}

// A replay whose rename took effect and whose directory sync failed has
// removed the sent events: the count follows the file, the error is not
// ErrReplayNotCommitted, and the next replay does not send them again.
func TestReplayBatchCommitsWhenOnlyTheDirectorySyncFails(t *testing.T) {
	s := openTestSpool(t, 1, 2, 3, 4, 5)
	dirs := failDirSync(s)

	sent, err := s.ReplayBatch(context.Background(), 3, func(context.Context, types.AgentEvent) error { return nil })

	if sent != 3 {
		t.Fatalf("sent = %d, want 3", sent)
	}
	if !errors.Is(err, ErrNotDurable) || !errors.Is(err, errDirSync) {
		t.Fatalf("error = %v, want ErrNotDurable wrapping the sync error", err)
	}
	if errors.Is(err, ErrReplayNotCommitted) {
		t.Fatalf("error = %v, must not be ErrReplayNotCommitted after the rename", err)
	}
	if want := []string{filepath.Dir(s.path)}; !reflect.DeepEqual(*dirs, want) {
		t.Fatalf("synced directories = %v, want %v", *dirs, want)
	}
	if got := s.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
	if got := diskXIDs(t, s); !reflect.DeepEqual(got, []int{4, 5}) {
		t.Fatalf("XIDs on disk = %v, want [4 5]", got)
	}
	s.syncDir = nil
	if got := replayXIDs(t, s, 10); !reflect.DeepEqual(got, []int{4, 5}) {
		t.Fatalf("next replay sent %v, want [4 5]", got)
	}
}

// A batch stopped by a failed send keeps that error next to the sync error.
func TestReplayBatchKeepsTheSendErrorWhenTheDirectorySyncFails(t *testing.T) {
	s := openTestSpool(t, 1, 2, 3, 4)
	failDirSync(s)
	errSend := errors.New("controller unavailable")

	sent, err := s.ReplayBatch(context.Background(), 4, func(_ context.Context, ev types.AgentEvent) error {
		if ev.XID == 3 {
			return errSend
		}
		return nil
	})

	if sent != 2 {
		t.Fatalf("sent = %d, want 2", sent)
	}
	if !errors.Is(err, errSend) || !errors.Is(err, ErrNotDurable) || errors.Is(err, ErrReplayNotCommitted) {
		t.Fatalf("error = %v, want the send error and ErrNotDurable, not ErrReplayNotCommitted", err)
	}
	if got := s.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
	if got := diskXIDs(t, s); !reflect.DeepEqual(got, []int{3, 4}) {
		t.Fatalf("XIDs on disk = %v, want [3 4]", got)
	}
}

// writeSpoolFile writes events with XIDs 1..n as Append would, without an
// fsync per event.
func writeSpoolFile(t *testing.T, path string, n int) {
	t.Helper()
	var buf bytes.Buffer
	for i := 1; i <= n; i++ {
		line, err := json.Marshal(types.AgentEvent{
			Node: "node-1", XID: i, Timestamp: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC),
		})
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(append(line, '\n'))
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An Append past the bound whose truncation renamed the file and failed the
// directory sync has spooled the event: the error says so with ErrNotDurable,
// and the count is the bound, as in the file.
func TestAppendPastTheBoundCountsTheNewFileWhenOnlyTheDirectorySyncFails(t *testing.T) {
	path := t.TempDir() + "/spool.jsonl"
	writeSpoolFile(t, path, maxEvents)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	failDirSync(s)

	err = s.Append(types.AgentEvent{Node: "node-1", XID: maxEvents + 1})

	if !errors.Is(err, ErrNotDurable) || !errors.Is(err, errDirSync) || errors.Is(err, ErrOverBound) {
		t.Fatalf("Append error = %v, want ErrNotDurable wrapping the sync error, not ErrOverBound", err)
	}
	if got := s.Len(); got != maxEvents {
		t.Fatalf("Len = %d, want %d", got, maxEvents)
	}
	xids := diskXIDs(t, s)
	if len(xids) != maxEvents {
		t.Fatalf("disk holds %d events, want %d", len(xids), maxEvents)
	}
	if xids[0] != 2 || xids[len(xids)-1] != maxEvents+1 {
		t.Fatalf("disk holds XIDs %d to %d, want 2 to %d", xids[0], xids[len(xids)-1], maxEvents+1)
	}
}
