// SPDX-License-Identifier: Apache-2.0

// Package sentstate keeps, in a file, which standing faults a detection source
// has already delivered in this boot. A source reports a standing fault (a
// level, not a counter) once when it appears and stays quiet while it stands;
// without this record a restarted agent would report it again as a new event,
// and the controller would open a new incident for it once the first one was
// closed.
//
// The record is bound to the boot it was written in. After a reboot it is not
// used, so a fault that still stands is reported once more on the new boot.
package sentstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

const version = 1

type file struct {
	Version int      `json:"version"`
	BootID  string   `json:"boot_id"`
	Sent    []string `json:"sent"`
}

// Load reads the keys recorded at path in boot bootID. A missing file, another
// boot's, or one of another version gives no keys and no error. A file that
// cannot be read or decoded gives no keys and the error, so the caller can say
// so once and carry on without a record. With no path or no boot ID there is
// nothing to bind a record to, and Load gives no keys.
func Load(path, bootID string) (map[string]bool, error) {
	keys := map[string]bool{}
	if path == "" || bootID == "" {
		return keys, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return keys, nil
	}
	if err != nil {
		return keys, fmt.Errorf("read sent faults: %w", err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return keys, fmt.Errorf("decode sent faults: %w", err)
	}
	if f.Version != version || f.BootID != bootID {
		return keys, nil
	}
	for _, k := range f.Sent {
		keys[k] = true
	}
	return keys, nil
}

// Save writes keys for boot bootID with a temporary file, fsync and rename,
// so a crash leaves the old record or the new one. With no path or no boot ID
// it writes nothing.
func Save(path, bootID string, keys map[string]bool) (retErr error) {
	if path == "" || bootID == "" {
		return nil
	}
	sent := make([]string, 0, len(keys))
	for k, ok := range keys {
		if ok {
			sent = append(sent, k)
		}
	}
	sort.Strings(sent)
	data, err := json.Marshal(file{Version: version, BootID: bootID, Sent: sent})
	if err != nil {
		return fmt.Errorf("encode sent faults: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create sent faults directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".sent-faults-*")
	if err != nil {
		return fmt.Errorf("create sent faults: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) && retErr == nil {
			retErr = err
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("protect sent faults: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write sent faults: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync sent faults: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close sent faults: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace sent faults: %w", err)
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open sent faults directory: %w", err)
	}
	defer func() { _ = dirFile.Close() }()
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("sync sent faults directory: %w", err)
	}
	return nil
}
