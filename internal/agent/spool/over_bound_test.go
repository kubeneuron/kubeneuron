// SPDX-License-Identifier: Apache-2.0

package spool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// denyWrites makes dir read-only so that the replace of the spool file
// cannot create its temporary file there, and restores it at the end.
func denyWrites(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// An Append past the bound whose drop of the oldest events fails before the
// replace has spooled the event: the error says so with ErrOverBound, the
// count holds one event past the bound, as in the file, and a later Append
// whose drop works brings the spool back to the bound.
func TestAppendPastTheBoundKeepsTheEventWhenDroppingTheOldestFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool.jsonl")
	writeSpoolFile(t, path, maxEvents)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	denyWrites(t, dir)

	err = s.Append(types.AgentEvent{Node: "node-1", XID: maxEvents + 1})

	if !errors.Is(err, ErrOverBound) || errors.Is(err, ErrNotDurable) {
		t.Fatalf("Append error = %v, want ErrOverBound and not ErrNotDurable", err)
	}
	if got := s.Len(); got != maxEvents+1 {
		t.Fatalf("Len = %d, want %d", got, maxEvents+1)
	}
	xids := diskXIDs(t, s)
	if len(xids) != maxEvents+1 {
		t.Fatalf("disk holds %d events, want %d", len(xids), maxEvents+1)
	}
	if xids[0] != 1 || xids[len(xids)-1] != maxEvents+1 {
		t.Fatalf("disk holds XIDs %d to %d, want 1 to %d", xids[0], xids[len(xids)-1], maxEvents+1)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(types.AgentEvent{Node: "node-1", XID: maxEvents + 2}); err != nil {
		t.Fatalf("Append after the directory is writable again: %v", err)
	}
	if got := s.Len(); got != maxEvents {
		t.Fatalf("Len = %d, want %d", got, maxEvents)
	}
	xids = diskXIDs(t, s)
	if len(xids) != maxEvents {
		t.Fatalf("disk holds %d events, want %d", len(xids), maxEvents)
	}
	if xids[0] != 3 || xids[len(xids)-1] != maxEvents+2 {
		t.Fatalf("disk holds XIDs %d to %d, want 3 to %d", xids[0], xids[len(xids)-1], maxEvents+2)
	}
}
