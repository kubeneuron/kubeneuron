// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// KernelLogCatchUp is how far back a kernel log source reads when it opens
// in the first agent to read the kernel log of a boot: on a new node, in the
// first boot after a reboot, or at the first start of an agent that reads
// the kernel log. A fault printed before the source opened, but within this
// time of it, is read; an older one is not.
const KernelLogCatchUp = 10 * time.Minute

// bootReadVersion guards the on-disk format of the boot-read record. A
// version 1 record, which named only the boot, reads as a boot whose sources
// have all caught up.
const bootReadVersion = 2

// Source names in the boot-read record.
const (
	SourceKMsg    = "kmsg"
	SourceJournal = "journal"
)

// Catch-up states of a source in the boot-read record.
const (
	catchUpStarted = "started"
	catchUpDone    = "done"
)

// bootReadFile records the boot whose kernel log an agent has started to
// read, the time after boot from which its sources catch up, and how far
// each source that caught up has got. A source is "started" from its first
// open until it has read, and the agent has taken, what the kernel log held
// when it opened; then it is "done". An agent that restarts while a source
// is started, and finds no cursor of that source, catches up again from the
// same time, so a restart in the first seconds of a boot loses nothing and
// reads no further back. A source that is done, or that no earlier agent of
// the boot opened, starts at its cursor or the tail.
type bootReadFile struct {
	Version int               `json:"version"`
	BootID  string            `json:"boot_id"`
	SinceUS uint64            `json:"since_us"`
	Sources map[string]string `json:"sources,omitempty"`
	// IDKey is the key of the event IDs of this boot's kernel log records
	// (EventKey), made with the record. It is known only to the agents of
	// this node, so no other node can name an event of this one.
	IDKey []byte `json:"id_key,omitempty"`
}

// eventKeySize is the size of IDKey.
const eventKeySize = 32

// BootRecord is the boot-read record one agent process shares between its
// kernel log sources. It is read on the first open of a source; the process
// that starts the record for a boot lets every source of it catch up, and an
// agent that opens no source, such as one without /dev/kmsg or a journal,
// records nothing. Any record that cannot be read, parsed or written makes
// the sources start at the tail, as without catch-up, so a record that
// cannot be kept never makes every reopen read the boot again.
type BootRecord struct {
	Path   string
	BootID string
	Logger *slog.Logger
	// Uptime overrides the node uptime; tests set it.
	Uptime func() (time.Duration, bool)

	mu     sync.Mutex
	loaded bool
	// ours says this process started the record of the boot.
	ours bool
	// usable is false when the record cannot be kept; no source catches up.
	usable bool
	rec    bootReadFile
}

// load reads the record once. It returns with b.mu held by the caller.
func (b *BootRecord) load() {
	if b.loaded {
		return
	}
	b.loaded = true
	if b.Path == "" || b.BootID == "" {
		return
	}
	data, err := os.ReadFile(b.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		b.warn("kernel log boot record unusable; the kernel log is read from the tail", fmt.Errorf("read kernel log boot record: %w", err))
		return
	default:
		var rec bootReadFile
		if json.Unmarshal(data, &rec) != nil || rec.Version < 1 || rec.Version > bootReadVersion {
			// Unknown contents: this boot reads from the tail, and the record
			// is replaced so that the next boot catches up again.
			b.warn("kernel log boot record unusable; the kernel log is read from the tail", errors.New("kernel log boot record has an unknown format"))
			b.rec = bootReadFile{Version: bootReadVersion, BootID: b.BootID, Sources: map[string]string{SourceKMsg: catchUpDone, SourceJournal: catchUpDone}}
			if err := b.writeLocked(); err == nil {
				b.usable = true
			}
			return
		}
		if rec.BootID == b.BootID {
			if rec.Version == 1 {
				rec = bootReadFile{Version: bootReadVersion, BootID: b.BootID, Sources: map[string]string{SourceKMsg: catchUpDone, SourceJournal: catchUpDone}}
			}
			b.rec, b.usable = rec, true
			return
		}
	}
	// A boot no agent has read: catch up from KernelLogCatchUp before now.
	since, ok := catchUpSince(b.Uptime)
	if !ok {
		return
	}
	key := make([]byte, eventKeySize)
	if _, err := rand.Read(key); err != nil {
		key = nil // the events of this boot get random IDs
	}
	b.rec = bootReadFile{Version: bootReadVersion, BootID: b.BootID, SinceUS: uint64(since / time.Microsecond), Sources: map[string]string{}, IDKey: key}
	if err := b.writeLocked(); err != nil {
		b.warn("kernel log boot record unusable; the kernel log is read from the tail", err)
		return
	}
	b.ours, b.usable = true, true
}

// Start is called on the first open of source in the process. haveCursor
// says the source resumes at a cursor of its own in this boot. It reports
// the time after boot from which the source reads (catchUp), and whether
// its catch-up is still to be finished (track): a source that resumes at its
// cursor while started finishes it from there. A nil record says neither.
func (b *BootRecord) Start(source string, haveCursor bool) (since time.Duration, catchUp, track bool) {
	if b == nil {
		return 0, false, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.load()
	if !b.usable {
		return 0, false, false
	}
	state, known := b.rec.Sources[source]
	if !known {
		if !b.ours {
			// The source did not open in the first agent of the boot.
			return 0, false, false
		}
		b.rec.Sources[source] = catchUpStarted
		if err := b.writeLocked(); err != nil {
			delete(b.rec.Sources, source)
			b.warn("kernel log boot record unusable; the kernel log is read from the tail", err)
			return 0, false, false
		}
		state = catchUpStarted
	}
	if state != catchUpStarted {
		return 0, false, false
	}
	return time.Duration(b.rec.SinceUS) * time.Microsecond, !haveCursor, true
}

// Done records that source has caught up: it has read what the kernel log
// held when it opened, and the agent has taken every event of it. A failed
// write leaves the source started, so a restart reads its catch-up again.
func (b *BootRecord) Done(source string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.usable || b.rec.Sources[source] != catchUpStarted {
		return
	}
	b.rec.Sources[source] = catchUpDone
	if err := b.writeLocked(); err != nil {
		b.rec.Sources[source] = catchUpStarted
		b.warn("kernel log boot record could not be saved, so a restart reads the catch-up window again; check that the agent's state directory is writable", err)
		return
	}
	if b.Logger != nil {
		b.Logger.Info("kernel log caught up for this boot", "source", source)
	}
}

// EventKey is the key from which the agent derives the event ID of a kernel
// log record, the same for every agent of the node in this boot; nil when the
// record has none, and the events get random IDs. It is never logged.
func (b *BootRecord) EventKey() []byte {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.load()
	if !b.usable || len(b.rec.IDKey) != eventKeySize {
		return nil
	}
	return b.rec.IDKey
}

func (b *BootRecord) writeLocked() error {
	data, err := json.Marshal(b.rec)
	if err != nil {
		return err
	}
	return writeDurably(b.Path, ".kernel-log-boot-*", data)
}

func (b *BootRecord) warn(msg string, err error) {
	if b.Logger != nil {
		b.Logger.Warn(msg, "err", err)
	}
}

// Uptime reads how long the node has run since it booted, from
// /proc/uptime. ok is false when it cannot be read. It counts time a node
// spent suspended, which the kernel log's timestamps do not; servers do not
// suspend, and on one that did the catch-up reads less, never more.
func Uptime() (time.Duration, bool) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	return parseUptime(string(data))
}

func parseUptime(s string) (time.Duration, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, false
	}
	// ParseFloat also reads "nan" and "inf", and seconds beyond what a
	// Duration holds would convert to a number that depends on the platform.
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(secs) || secs < 0 || secs >= math.MaxInt64/float64(time.Second) {
		return 0, false
	}
	return time.Duration(secs * float64(time.Second)), true
}

// catchUpSince is the time after boot from which a catching-up source reads:
// uptime less KernelLogCatchUp, or zero early in a boot. ok is false when the
// uptime is unknown, and the source starts at the tail.
func catchUpSince(uptime func() (time.Duration, bool)) (time.Duration, bool) {
	if uptime == nil {
		uptime = Uptime
	}
	up, ok := uptime()
	if !ok {
		return 0, false
	}
	return max(up-KernelLogCatchUp, 0), true
}

// parseTimestamp extracts the timestamp of a /dev/kmsg record, the
// microseconds since boot in the third prefix field. ok is false for a line
// without one.
func parseTimestamp(line string) (time.Duration, bool) {
	i := strings.IndexByte(line, ';')
	if i < 0 {
		return 0, false
	}
	fields := strings.Split(line[:i], ",")
	if len(fields) < 3 {
		return 0, false
	}
	// A Duration holds 292 years of microseconds; multiplied out, a larger
	// number would wrap around to a negative time since boot.
	usec, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 63)
	if err != nil || usec > uint64(math.MaxInt64/time.Microsecond) {
		return 0, false
	}
	return time.Duration(usec) * time.Microsecond, true
}
