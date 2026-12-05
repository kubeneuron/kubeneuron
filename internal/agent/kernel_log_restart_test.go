// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/kmsg"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/journal"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	restartBoot = "6f1c2a3b-4d5e-4f60-8172-93a4b5c6d7e8"
	restartXID  = "NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, GPU has fallen off the bus."
	laterXID    = "NVRM: Xid (PCI:0000:af:00): 48, pid=1234, Ch 00000008"
)

// fileJournal is a journal in dir whose kernel entries a test appends. A
// catch-up cursor reads every entry, the tail none, and cursor "n" the
// entries after the n-th.
type fileJournal struct {
	dir     string
	mu      sync.Mutex
	entries []journal.Record
}

func (j *fileJournal) add(message string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, journal.Record{Message: message, ID: "5d1e:" + strconv.Itoa(len(j.entries)+1)})
}

func (j *fileJournal) Next(_ context.Context, after journal.Cursor) (journal.Batch, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	from := len(j.entries)
	switch {
	case strings.HasPrefix(string(after), "{"):
		from = 0
	case after != "":
		n, err := strconv.Atoi(string(after))
		if err != nil {
			return journal.Batch{}, err
		}
		from = n
	}
	return journal.Batch{Records: append([]journal.Record(nil), j.entries[from:]...), Cursor: journal.Cursor(strconv.Itoa(len(j.entries)))}, nil
}

// restartedAgent is an agent of gpu-node-1 whose state is in state, as the
// agent finds it after a restart, reading the kernel log at kmsgPath and, if
// it is set, the journal j.
func restartedAgent(t *testing.T, state, url, kmsgPath string, j *fileJournal) *Agent {
	t.Helper()
	cfg := Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          url,
		AllowInsecureHTTP:      true,
		SpoolPath:              filepath.Join(state, "spool.jsonl"),
		ActionJournalPath:      filepath.Join(t.TempDir(), "actions.jsonl"),
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}
	if j != nil {
		cfg.JournalDir = j.dir
		cfg.JournalOpen = func(string) (journal.Reader, error) { return j, nil }
	}
	a, err := New(cfg, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.watcher.Path = kmsgPath
	a.watcher.BootID = restartBoot
	a.kernelBoot.BootID = restartBoot
	a.kernelBoot.Uptime = func() (time.Duration, bool) { return 30 * time.Minute, true }
	if a.journalSource != nil {
		a.journalSource.BootID = restartBoot
		a.journalSource.Idle = time.Millisecond
	}
	return a
}

// savedCursor waits until a journal cursor is saved at path.
func savedCursor(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatal("journal cursor not saved")
}

// watch opens a kernel log source until the test ends.
func watch(t *testing.T, open func(context.Context) (<-chan kmsg.Event, error)) <-chan kmsg.Event {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	events, err := open(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	// The source writes its cursor into the state directory; wait for it to
	// stop before t.TempDir removes the directory.
	t.Cleanup(func() {
		cancel()
		for range events {
		}
	})
	return events
}

// A kernel log record that an agent posted, and that it read again after a
// restart because it stopped before its cursor moved past the record, is
// sent again under the same event ID: the controller archives it once and
// answers the second send as a replay, which the agent takes as delivered.
// Once the restarted agent has taken the record, its cursor moves past it,
// and the next restart reads only what the kernel log printed after it. The
// same holds for /dev/kmsg and for the journal.
func TestKernelLogRecordReadAgainAfterARestartIsAReplay(t *testing.T) {
	for _, source := range []string{kmsg.SourceKMsg, kmsg.SourceJournal} {
		t.Run(source, func(t *testing.T) {
			st, err := sqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			sink := &writes{Store: st, fresh: map[string][]bool{}}
			c := controller.New(st, sink, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			srv := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1")))
			defer srv.Close()
			ctx := context.Background()

			// The record was printed 22 minutes after boot, 8 minutes before
			// the first agent read the kernel log of the boot.
			state := t.TempDir()
			kmsgPath := filepath.Join(t.TempDir(), "kmsg")
			var j *fileJournal
			if source == kmsg.SourceKMsg {
				if err := os.WriteFile(kmsgPath, []byte("2,7,1320000000,-;"+restartXID+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				// An empty /dev/kmsg: the journal is the only source of the record.
				if err := os.WriteFile(kmsgPath, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				j = &fileJournal{dir: t.TempDir()}
				j.add(restartXID)
			}
			read := func(a *Agent) <-chan kmsg.Event {
				if j == nil {
					return watch(t, a.watcher.Watch)
				}
				return watch(t, a.journalSource.Watch)
			}

			// The first agent posts the record and stops before it
			// acknowledges it, so its cursor stays before the record.
			first := restartedAgent(t, state, srv.URL, kmsgPath, j)
			posted := firstEvent(t, read(first))
			if !first.handleKernelEvent(ctx, posted) {
				t.Fatal("first read not accepted")
			}

			// The restarted agent reads the record again, with the same ID.
			second := restartedAgent(t, state, srv.URL, kmsgPath, j)
			again := firstEvent(t, read(second))
			if again.Record == "" || again.Record != posted.Record || again.XID != 79 {
				t.Fatalf("restart read record %q (XID %d), want %q again", again.Record, again.XID, posted.Record)
			}
			if !second.handleKernelEvent(ctx, again) {
				t.Fatal("the read after a restart was not taken as delivered")
			}
			if err := again.Acknowledge(); err != nil {
				t.Fatal(err)
			}
			if j != nil {
				// The journal source saves its cursor after the agent has
				// acknowledged the batch, from its own goroutine.
				savedCursor(t, filepath.Join(state, "journal-cursor.json"))
			}
			if got := sink.of("gpu-node-1"); len(got) != 2 || !got[0] || got[1] {
				t.Fatalf("archives %v, want one fresh event and one replay", got)
			}

			// The kernel log prints another fault; the next restart reads
			// only that one.
			if j == nil {
				f, err := os.OpenFile(kmsgPath, os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString("2,8,1500000000,-;" + laterXID + "\n"); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				j.add(laterXID)
			}
			third := restartedAgent(t, state, srv.URL, kmsgPath, j)
			next := firstEvent(t, read(third))
			if next.XID != 48 || next.Record == posted.Record {
				t.Fatalf("the next restart read record %q (XID %d), want only the later fault", next.Record, next.XID)
			}
			if !third.handleKernelEvent(ctx, next) {
				t.Fatal("the later fault not accepted")
			}
			if got := sink.of("gpu-node-1"); len(got) != 3 || !got[2] {
				t.Fatalf("archives %v, want the later fault as a fresh event", got)
			}
		})
	}
}
