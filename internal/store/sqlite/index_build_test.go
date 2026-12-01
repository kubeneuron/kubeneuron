// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHelperMigrate is the child process of the tests below: it opens, and so
// migrates, the store named by KUBENEURON_TEST_MIGRATE.
func TestHelperMigrate(t *testing.T) {
	path := os.Getenv("KUBENEURON_TEST_MIGRATE")
	if path == "" {
		t.Skip("child process of the index build tests")
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// migrateInChild returns a child process that migrates the store at path,
// with env added to its environment.
func migrateInChild(path string, env ...string) *exec.Cmd {
	child := exec.Command(os.Args[0], "-test.run=^TestHelperMigrate$", "-test.count=1")
	child.Env = append(append(os.Environ(), "KUBENEURON_TEST_MIGRATE="+path), env...)
	return child
}

// TestHelperSort is the other child process of
// TestIndexBuildSortsInSQLiteTmpdir: it sorts the events of the store named
// by KUBENEURON_TEST_SORT, as an index build does, in more than its sorter
// holds in memory, and, while the temporary files of the sort are open, prints
// those in SQLITE_TMPDIR, as /proc/self/fd names them, or that it cannot list
// the files it has open.
func TestHelperSort(t *testing.T) {
	path := os.Getenv("KUBENEURON_TEST_SORT")
	if path == "" {
		t.Skip("child process of TestIndexBuildSortsInSQLiteTmpdir")
	}
	db, err := sql.Open("sqlite", sqliteURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// The sorter holds in memory about what the page cache does, at least ten
	// pages, and writes the rest to temporary files.
	if _, err := conn.ExecContext(ctx, `PRAGMA cache_size = 10`); err != nil {
		t.Fatal(err)
	}
	// No index holds this order.
	rows, err := conn.QueryContext(ctx, `SELECT node || timestamp AS k FROM events ORDER BY k`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatalf("nothing sorted: %v", rows.Err())
	}
	// The sort is done, and its temporary files stay open until the rows are
	// closed.
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		fmt.Println("open files unknown:", err)
		return
	}
	dir := os.Getenv("SQLITE_TMPDIR")
	if dir == "" {
		t.Fatal("SQLITE_TMPDIR is not set")
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	for _, fd := range fds {
		if file, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && strings.HasPrefix(file, dir+"/") {
			fmt.Println("sorting in SQLITE_TMPDIR:", file)
		}
	}
}

// The operator sets SQLITE_TMPDIR to the directory of the store, so that the
// sort for an index too large to build in memory writes its temporary files
// on the volume whose free space Open checks, and not to /var/tmp or /tmp.
// SQLite reads the variable as the process has it from the start, hence the
// child processes. A temporary file with a name changes the directory's
// modification time, though SQLite removes the file as soon as it opens it.
// On Linux SQLite opens it without a name (O_TMPFILE) where the file system
// allows that, so nothing changes the directory: there a second child sorts
// as the index build does and lists the files open in the directory while
// they are.
func TestIndexBuildSortsInSQLiteTmpdir(t *testing.T) {
	path, _ := storeBeforeIndexBuild(t)
	// Many times the events whose timestamps the sort holds in memory.
	execRaw(t, path, addEvents(60000))
	tmp := t.TempDir()
	// A time long past rather than one read from time.Now: the system sets
	// the directory's modification time by its own clock.
	before := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(tmp, before, before); err != nil {
		t.Fatal(err)
	}
	if out, err := migrateInChild(path, "SQLITE_TMPDIR="+tmp).CombinedOutput(); err != nil {
		t.Fatalf("migrating with SQLITE_TMPDIR set: %v\n%s", err, out)
	}
	if version, indexed := schemaAndIndex(t, path); version != latestSchema || !indexed {
		t.Fatalf("schema %d, indexed %v; want the store migrated", version, indexed)
	}
	info, err := os.Stat(tmp)
	if err != nil {
		t.Fatal(err)
	}
	named := info.ModTime().After(before)

	sorting := exec.Command(os.Args[0], "-test.run=^TestHelperSort$", "-test.count=1")
	sorting.Env = append(os.Environ(), "KUBENEURON_TEST_SORT="+path, "SQLITE_TMPDIR="+tmp)
	out, err := sorting.CombinedOutput()
	if err != nil {
		t.Fatalf("sorting with SQLITE_TMPDIR set: %v\n%s", err, out)
	}
	switch {
	case bytes.Contains(out, []byte("open files unknown")):
		if !named {
			t.Fatalf("nothing written in SQLITE_TMPDIR %s: the sort put its temporary files elsewhere", tmp)
		}
	case !bytes.Contains(out, []byte("sorting in SQLITE_TMPDIR: ")):
		t.Fatalf("no temporary file of the sort open in SQLITE_TMPDIR %s: the sort put its temporary files elsewhere\n%s", tmp, out)
	}
}

// A controller killed while it builds the retention indexes, as when its Pod
// is removed, leaves the store as the previous release wrote it: the
// migration is one transaction, and the next open discards what it wrote.
// The previous release then opens the store without a restore, and the next
// start of this one builds the indexes again. The kill comes while the last
// index is built, after the others.
func TestKilledIndexBuildLeavesTheStoreAsItWas(t *testing.T) {
	path, _ := storeBeforeIndexBuild(t)
	// The last index many times the page cache, so that its pages go to the
	// WAL long before the migration commits.
	execRaw(t, path, addEvents(1000), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 120000)
		INSERT INTO approvals (incident_id, step_name, decision, actor, channel, at)
		SELECT printf('%036d', i), 'reboot', 'approved', 'oncall', 'cli', '2026-11-25T09:15:00Z' FROM n`)
	child := migrateInChild(path)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	deadline := time.After(2 * time.Minute)
	for building := false; !building; {
		select {
		case err := <-exited:
			t.Fatalf("the migration ended before it was killed: %v", err)
		case <-deadline:
			_ = child.Process.Kill()
			t.Fatal("no index build seen in the WAL")
		case <-time.After(time.Millisecond):
		}
		info, err := os.Stat(path + "-wal")
		building = err == nil && info.Size() > 1<<20
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := <-exited; err == nil {
		t.Fatal("the migration finished before the kill")
	}

	if version, indexed := schemaAndIndex(t, path); version != 41 || indexed {
		t.Fatalf("after the kill: schema %d, indexed %v; want the store as it was", version, indexed)
	}
	db, err := sql.Open("sqlite", sqliteURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	var integrity string
	err = db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity)
	_ = db.Close()
	if err != nil || integrity != "ok" {
		t.Fatalf("integrity check after the kill: %q, %v", integrity, err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatalf("opening after the kill: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if version, indexed := schemaAndIndex(t, path); version != latestSchema || !indexed {
		t.Fatalf("next start: schema %d, indexed %v; want the store migrated", version, indexed)
	}
}
