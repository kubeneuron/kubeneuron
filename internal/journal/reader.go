// SPDX-License-Identifier: Apache-2.0

package journal

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Limits apply to one Next call, including traversal of non-matching objects.
const (
	MaxEntriesPerTick = 256
	MaxBytesPerTick   = 8 << 20
	MaxFieldBytes     = 1 << 20
)

// ErrInvalidJournal indicates an invalid layout or unsupported on-disk feature.
// Filesystem and context errors retain their original errors.Is semantics.
var ErrInvalidJournal = errors.New("invalid or unsupported journal")

// Cursor is an opaque checkpoint. Its zero value starts at the current tail.
// Persist it as a JSON string in the agent state directory.
type Cursor string

// CatchUpCursor is a starting checkpoint that reads the kernel entries of
// one boot from its start instead of from the tail, skipping every entry of
// another boot and every entry written earlier than since after that boot
// began. Files whose newest entry is of another boot or older than since
// start at their tail. bootID is the boot's 32 hex digits, with or without
// the dashes of /proc/sys/kernel/random/boot_id.
func CatchUpCursor(bootID string, since time.Duration) (Cursor, error) {
	raw, err := hex.DecodeString(strings.ReplaceAll(bootID, "-", ""))
	if err != nil || len(raw) != 16 || since < 0 {
		return "", fmt.Errorf("journal catch-up needs a boot ID of 16 bytes and a positive time: %q", bootID)
	}
	encoded, err := json.Marshal(scanCursor{Starting: true, Positions: map[string]filePosition{},
		Boot: hex.EncodeToString(raw), Since: uint64(since / time.Microsecond)})
	return Cursor(encoded), err
}

// Record contains the MESSAGE of a kernel entry and the entry's identity:
// the journal's sequence number ID and the entry's sequence number, which
// together name one entry of the node's journal.
type Record struct {
	Message string
	// ID is "<sequence number ID>:<sequence number>"; empty when unknown.
	ID string
}

// Batch carries a resumable checkpoint even when no records matched.
// More indicates another tick is needed to catch up.
type Batch struct {
	// UnreadableEntries counts skipped records or files, file selection overflow,
	// and resets of an unusable saved cursor to the current tail.
	UnreadableEntries int
	Records           []Record
	Cursor            Cursor
	More              bool
}

// Reader follows system journal files under a single journal directory,
// including rotation. Calls are sequential. Each call releases its file handles.
type Reader interface {
	// Next consumes at most one tick. On success, persist Cursor only after all
	// returned records have been processed and resulting events durably spooled
	// or delivered. On error retain the input cursor. An idle tail returns an
	// empty successful batch with More false.
	Next(ctx context.Context, after Cursor) (Batch, error)
}

// OpenReader is the signature of the Open constructor and the injection point
// for integration tests. The directory is the read-only journal mount root.
type OpenReader func(directory string) (Reader, error)
