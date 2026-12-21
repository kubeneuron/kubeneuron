// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The clean-up removes the content of a reported action whose 24 hours are
// over when it starts, and what it could not remove on a later tick. An action
// that is not reported stays whole, however old. The controller sending the
// reported action again does not run it.
func TestActionJournalCleanUpRemovesOldReportedContent(t *testing.T) {
	for _, fails := range []bool{false, true} {
		name := "at the start"
		if fails {
			name = "on a tick after a failure"
		}
		t.Run(name, func(t *testing.T) {
			if fails && os.Geteuid() == 0 {
				t.Skip("root writes to a read-only directory")
			}
			path := filepath.Join(t.TempDir(), "actions.jsonl")
			writeOldJournal(t, path)
			journal, err := actionjournal.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			var log lockedBuffer
			a := &Agent{journal: journal, log: slog.New(slog.NewTextHandler(&log, nil))}
			if fails {
				if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
			}
			interval := time.Hour
			if fails {
				interval = 5 * time.Millisecond
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); a.cleanActionJournal(ctx, interval) }()
			defer func() { cancel(); <-done }()
			if fails {
				waitFor(t, func() bool { return strings.Contains(log.String(), "will retry") })
				if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, func() bool {
				data, err := os.ReadFile(path)
				return err == nil && !bytes.Contains(data, []byte("inc-act-reported"))
			})
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(data, []byte("inc-act-open")) {
				t.Fatalf("the action that is not reported is gone: err=%v\n%s", err, data)
			}
			if _, err := journal.RecordReceived(types.Action{ID: "act-reported", IncidentID: "inc-act-reported", Type: types.ActionIdleCheck}); !errors.Is(err, actionjournal.ErrAlreadyReported) {
				t.Fatalf("the reported action sent again: err = %v, want ErrAlreadyReported", err)
			}
		})
	}
}

// lockedBuffer is a log that a test reads while the agent writes to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("did not happen within 10 seconds")
		}
	}
}

// writeOldJournal leaves a journal of 25 hours ago with a reported action and
// one that is not.
func writeOldJournal(t *testing.T, path string) {
	t.Helper()
	journal, err := actionjournal.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"act-reported", "act-open"} {
		if _, err := journal.RecordReceived(types.Action{ID: id, IncidentID: "inc-" + id, Type: types.ActionIdleCheck}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := journal.MarkRunning("act-reported"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := journal.RecordOutcome("act-reported", types.ActionResult{ActionID: "act-reported", StartedAt: now, FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkReported("act-reported"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte(`"updated_at":"` + time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339Nano) + `"`)
	data = regexp.MustCompile(`"updated_at":"[^"]*"`).ReplaceAll(data, old)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
