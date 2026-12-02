// SPDX-License-Identifier: Apache-2.0

package gpuhealth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Whatever the health state file holds, the watcher uses only a record of
// this boot in the current format; with anything else it baselines.
func FuzzLoadHealthState(f *testing.F) {
	valid, err := json.Marshal(stateFile{Version: stateVersion, BootID: "boot-a", Emitted: map[string]uint64{"xid/0": 79}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add(valid[:len(valid)-1])
	f.Add([]byte(`{"version":1,"boot_id":"boot-a","emitted":null}`))
	f.Add([]byte(`{"version":1,"boot_id":"boot-a","emitted":{"xid/0":-1}}`))
	f.Add([]byte(`{"version":2,"boot_id":"boot-a","emitted":{}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "gpuhealth.state")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		emitted, ok, err := loadHealthState(path, "boot-a")
		var sf stateFile
		usable := json.Unmarshal(data, &sf) == nil && sf.Version == stateVersion && sf.BootID == "boot-a"
		if ok != usable || (ok && (err != nil || !reflect.DeepEqual(emitted, sf.Emitted))) || (!ok && emitted != nil) {
			t.Fatalf("loadHealthState() = %v, %t, %v; want usable %t", emitted, ok, err, usable)
		}
	})
}

// A health state file cut short at any byte is not used.
func TestLoadHealthStateAfterTheFileIsCutAtEveryByte(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuhealth.state")
	if err := saveHealthState(path, "boot-a", map[string]uint64{"xid/0": 79, "xid/1": 48}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(data); cut++ {
		if err := os.WriteFile(path, data[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		if emitted, ok, _ := loadHealthState(path, "boot-a"); ok || emitted != nil {
			t.Fatalf("cut at %d: loadHealthState() = %v, %t", cut, emitted, ok)
		}
	}
}
