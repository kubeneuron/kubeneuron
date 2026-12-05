// SPDX-License-Identifier: Apache-2.0

package sentstate

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestARecordIsReadOnlyInTheBootItWasWrittenIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "sent.json")
	keys := map[string]bool{"thermal-throttle|0": true, "1/hbm": true, "cleared": false}
	if err := Save(path, "boot-A", keys); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path, "boot-A")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"thermal-throttle|0": true, "1/hbm": true}; !maps.Equal(got, want) {
		t.Fatalf("same boot = %v, want %v", got, want)
	}
	for _, boot := range []string{"boot-B", ""} {
		if got, err := Load(path, boot); err != nil || len(got) != 0 {
			t.Fatalf("boot %q = %v, %v, want no keys and no error", boot, got, err)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode = %v, %v, want 0600", info, err)
	}
}

func TestNoRecordIsWrittenWithoutABoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sent.json")
	if err := Save(path, "", map[string]bool{"k": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stat = %v, want no record", err)
	}
}

func TestAnotherVersionOrAGarbledRecordGivesNoKeys(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, []byte(`{"version":2,"boot_id":"boot-A","sent":["k"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(other, "boot-A"); err != nil || len(got) != 0 {
		t.Fatalf("other version = %v, %v, want no keys and no error", got, err)
	}
	garbled := filepath.Join(dir, "garbled.json")
	if err := os.WriteFile(garbled, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(garbled, "boot-A"); err == nil || len(got) != 0 {
		t.Fatalf("garbled = %v, %v, want no keys and an error", got, err)
	}
}
