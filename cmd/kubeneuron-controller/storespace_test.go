// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
)

// A store refused for want of space says, in the log and where kubectl
// describe pod reads it, how much the migration needs and the volume has,
// rounded so that the need is not understated nor the free space overstated.
func TestNotEnoughSpaceSaysWhatTheMigrationNeeds(t *testing.T) {
	for _, tc := range []struct {
		need, free uint64
		want       string
	}{
		{5 << 29, 1<<30 + 1, "the migration needs about 2.5 GiB, the volume has 1.0 GiB free."},
		{5<<29 + 1, 1<<30 - 1, "the migration needs about 2.6 GiB, the volume has 1023 MiB free."},
		{300<<20 + 1, 299<<20 + 1<<19, "the migration needs about 301 MiB, the volume has 299 MiB free."},
	} {
		got := notEnoughSpace(&sqlite.NotEnoughSpaceError{Need: tc.need, Free: tc.free})
		want := "not enough free space to migrate the workflow store: " + tc.want +
			" The store is unchanged. Enlarge the volume (spec.workflowStore.sqlite.size) or set the previous images again"
		if got != want {
			t.Fatalf("got  %q\nwant %q", got, want)
		}
	}

	dir := t.TempDir()
	log := filepath.Join(dir, "termination-log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recordTermination(log, "why")
	if got, err := os.ReadFile(log); err != nil || string(got) != "why" {
		t.Fatalf("termination log = %q, %v; want why", got, err)
	}
	missing := filepath.Join(dir, "absent")
	recordTermination(missing, "why")
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("outside a Pod nothing is written, got %v", err)
	}
}

// The termination message says in a sentence why the store did not open;
// the log keeps the error as the controller returns it.
func TestStoreOpenFailureSaysWhyInASentence(t *testing.T) {
	why, err := storeOpenFailure(errors.New("migration migrations/0042_retention_indexes.sql: disk I/O error (6410)"))
	if why != "could not open the workflow store: migration migrations/0042_retention_indexes.sql: disk I/O error (6410)" ||
		err.Error() != "opening store: migration migrations/0042_retention_indexes.sql: disk I/O error (6410)" {
		t.Fatalf("termination message %q, error %q", why, err)
	}
	short := &sqlite.NotEnoughSpaceError{Need: 5 << 29, Free: 1 << 30}
	why, err = storeOpenFailure(fmt.Errorf("migrate: %w", short))
	if why != notEnoughSpace(short) || err.Error() != why {
		t.Fatalf("for want of space: termination message %q, error %q; want the sizes in both", why, err)
	}
}
