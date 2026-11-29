// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// bootReadVersion guards the on-disk format of the boot-read record.
const bootReadVersion = 1

// bootReadFile records the boot whose kernel log an agent has started to
// read. A source without a cursor of its own catches up only when the boot
// is new to the agent: a restarted agent, a source reopened after an error,
// or a journal source added later in the boot starts at the tail, so it
// does not read again what another source or an earlier start has read.
type bootReadFile struct {
	Version int    `json:"version"`
	BootID  string `json:"boot_id"`
}

// FirstReadOfBoot reports whether no agent has read the kernel log of the
// boot yet, and records that one now has. It returns false with no error
// when path or bootID is empty, and false with the error when the record
// cannot be read or written: in each case the sources start at the tail,
// as without catch-up, so a record that cannot be kept never makes every
// reopen read the boot again.
func FirstReadOfBoot(path, bootID string) (bool, error) {
	if path == "" || bootID == "" {
		return false, nil
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("read kernel log boot record: %w", err)
	default:
		var rec bootReadFile
		if json.Unmarshal(data, &rec) == nil && rec.Version == bootReadVersion && rec.BootID == bootID {
			return false, nil
		}
	}
	data, err = json.Marshal(bootReadFile{Version: bootReadVersion, BootID: bootID})
	if err != nil {
		return false, err
	}
	if err := writeDurably(path, ".kernel-log-boot-*", data); err != nil {
		return false, err
	}
	return true, nil
}

// BootRecord is the boot-read record one agent process shares between its
// kernel log sources. The first source that opens asks FirstReadOfBoot, and
// every source of the process gets that answer on its first open, so the
// sources that open in the first agent to read a boot all catch up, and an
// agent that opens none, such as one without /dev/kmsg or a journal,
// records nothing.
type BootRecord struct {
	Path   string
	BootID string
	Logger *slog.Logger

	once  sync.Once
	first bool
}

// First reports whether this process is the first to read the boot's
// kernel log; a nil record says false.
func (b *BootRecord) First() bool {
	if b == nil {
		return false
	}
	b.once.Do(func() {
		first, err := FirstReadOfBoot(b.Path, b.BootID)
		if err != nil && b.Logger != nil {
			b.Logger.Warn("kernel log boot record unusable; the kernel log is read from the tail", "err", err)
		}
		b.first = first
	})
	return b.first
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
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || secs < 0 {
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
	usec, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 63)
	if err != nil {
		return 0, false
	}
	return time.Duration(usec) * time.Microsecond, true
}
