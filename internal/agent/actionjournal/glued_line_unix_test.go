// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package actionjournal

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Open rewrites a journal with a line written onto a failed append through a
// temporary file and a rename. A rewrite cut short, as on a full disk, leaves
// the journal as it was and the next Open reads it again.
func TestOpenLeavesTheJournalAsItWasWhenItsRewriteIsCutShort(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	path, glued := gluedRunningJournal(t)
	var openErr error
	// The temporary file is new: 40 bytes of its first record fit, as both
	// Linux and macOS apply the limit from its offset 0.
	withFileSizeLimit(t, 40, func() {
		_, openErr = Open(path)
	})
	if openErr == nil {
		t.Skip("the file size limit did not stop the rewrite on this system")
	}
	if !strings.Contains(openErr.Error(), "rewrite action journal") {
		t.Fatalf("Open() error = %v, want the rewrite to have failed", openErr)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, glued) {
		t.Fatalf("Open() whose rewrite failed changed the journal:\n%s", after)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name() != filepath.Base(path) {
		var names []string
		for _, f := range files {
			names = append(names, f.Name())
		}
		t.Fatalf("directory holds %v, want only the journal", names)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() with room again error = %v", err)
	}
	if got := reopened.RecoveredLines(); !slices.Equal(got, []int{3}) {
		t.Fatalf("RecoveredLines() = %v, want [3]", got)
	}
	if entry, ok := reopened.Get("act-glued"); !ok || entry.State != StateOutcomeUnknown {
		t.Fatalf("entry = %#v, found %t; want the running action outcome-unknown", entry, ok)
	}
}
