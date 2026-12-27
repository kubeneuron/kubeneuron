// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/storeexit"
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
		got := notEnoughSpace(&sqlite.NotEnoughSpaceError{Schema: 41, Need: tc.need, Free: tc.free})
		want := "not enough free space to migrate the workflow store: " + tc.want +
			" Nothing was migrated in this start; the store is at schema 0041. Enlarge the volume (spec.workflowStore.sqlite.size). " +
			"Images of an earlier version open this store only if its schema is not newer than theirs; " +
			"if it is newer, going back to them needs a restore of a backup taken before the upgrade"
		if got != want {
			t.Fatalf("got  %q\nwant %q", got, want)
		}
		if !storeexit.Recognised(got) {
			t.Fatalf("the operator does not recognise %q", got)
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

// The termination message is a fixed sentence when the store did not open;
// the log keeps the cause in the error the controller returns.
func TestStoreOpenFailureKeepsTheCauseInTheLog(t *testing.T) {
	const marker = "dependency-marker-7f3a"
	why, err := storeOpenFailure(errors.New("migration 0042: disk I/O error " + marker))
	if why != storeexit.OpenFailed || !storeexit.Recognised(why) || strings.Contains(why, marker) ||
		err.Error() != "opening store: migration 0042: disk I/O error "+marker {
		t.Fatalf("termination message %q, error %q", why, err)
	}
	short := &sqlite.NotEnoughSpaceError{Schema: 41, Need: 5 << 29, Free: 1 << 30}
	why, err = storeOpenFailure(fmt.Errorf("migrate: %w", short))
	if why != notEnoughSpace(short) || err.Error() != why {
		t.Fatalf("for want of space: termination message %q, error %q; want the sizes in both", why, err)
	}
}

// An earlier migration can have committed even if this one rolled back.
// A new start refused at that version has not itself rolled anything back.
func TestStoreOpenFailureAfterPartialMigration(t *testing.T) {
	cause := errors.New("SQLITE_FULL: migration migrations/0048_reconcile_indexes.sql: disk is full")
	why, err := storeOpenFailure(fmt.Errorf("migrate: %w", &sqlite.RollbackError{Schema: 47, Migration: 48, Err: cause}))
	const failed = "migration 0048 of the workflow store failed and was rolled back; the store is at schema 0047. " +
		"The log of the stopped controller has the cause (kubectl logs --previous on the controller Pod). " +
		"If the volume filled up, enlarge it (spec.workflowStore.sqlite.size); at its next start the controller checks the free space of an " +
		"existing store again before it goes on with the migration. " +
		"Images of an earlier version open this store only if its schema is not newer than theirs; " +
		"if it is newer, going back to them needs a restore of a backup taken before the upgrade"
	if why != failed || !storeexit.Recognised(why) || !errors.Is(err, cause) || !strings.Contains(err.Error(), cause.Error()) {
		t.Fatalf("failed build: termination %q, log %v", why, err)
	}
	why, err = storeOpenFailure(&sqlite.NotEnoughSpaceError{Schema: 47, Need: 5 << 29, Free: 1 << 30})
	const refused = "not enough free space to migrate the workflow store: the migration needs about 2.5 GiB, the volume has 1.0 GiB free. " +
		"Nothing was migrated in this start; the store is at schema 0047. Enlarge the volume (spec.workflowStore.sqlite.size). " +
		"Images of an earlier version open this store only if its schema is not newer than theirs; " +
		"if it is newer, going back to them needs a restore of a backup taken before the upgrade"
	if why != refused || !storeexit.Recognised(why) || err.Error() != why {
		t.Fatalf("refused restart: termination %q, log %v", why, err)
	}
}
