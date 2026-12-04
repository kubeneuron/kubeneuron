// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package actionjournal

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// ownProcessEnv names the test a child test binary runs on its own.
const ownProcessEnv = "ACTIONJOURNAL_TEST_OWN_PROCESS"

// inOwnProcess runs the calling test again in a child test binary and reports
// whether the caller is that child. The file size limit holds for the whole
// process: a test binary run by a cached go test writes its test log to a file
// meanwhile, and that write past the limit fails the run.
func inOwnProcess(t *testing.T) bool {
	t.Helper()
	if os.Getenv(ownProcessEnv) == t.Name() {
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), ownProcessEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s in its own process: %v\n%s", t.Name(), err, out)
	}
	if strings.Contains(string(out), "--- SKIP: "+t.Name()) {
		t.Skipf("%s in its own process skipped:\n%s", t.Name(), out)
	}
	if !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("%s in its own process did not run:\n%s", t.Name(), out)
	}
	return false
}

// withFileSizeLimit runs fn with the process's file size limit set to limit.
// A write past the limit stores what fits and the next one fails, as on a
// full disk; Go ignores the SIGXFSZ the kernel sends with it.
func withFileSizeLimit(t *testing.T, limit uint64, fn func()) {
	t.Helper()
	if os.Getenv(ownProcessEnv) != t.Name() {
		t.Fatal("withFileSizeLimit outside the test's own process; start the test with inOwnProcess")
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	cut := old
	cut.Cur = limit
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &cut); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
			t.Fatal(err)
		}
	}()
	fn()
}

// A write cut short by the system, not by the test: the journal appends
// again once there is room, and the agent can still open it.
func TestAppendCutShortByTheFileSizeLimit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	journal, path := openTestJournal(t)
	action := testAction("act-limit")
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	before := fileSize(t, path)
	// Linux applies the limit at the end of the file an append writes to;
	// macOS applies it to the first write on a new descriptor as if from
	// offset 0. Either way 40 bytes of the running marker fit.
	limit := uint64(before) + 40
	if runtime.GOOS == "darwin" {
		limit = 40
	}
	var markErr error
	withFileSizeLimit(t, limit, func() {
		_, markErr = journal.MarkRunning(action.ID)
	})
	if markErr == nil {
		t.Skip("the file size limit did not stop the append on this system")
	}
	if left := fileSize(t, path) - before; left <= 0 {
		t.Skipf("the failed append left %d bytes; this system did not cut the write part way", left)
	}

	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatalf("MarkRunning() once there is room error = %v", err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() after a write cut short error = %v", err)
	}
	if entry, ok := reopened.Get(action.ID); !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("reopened entry = %#v, found %t; want the running action outcome-unknown", entry, ok)
	}
}
