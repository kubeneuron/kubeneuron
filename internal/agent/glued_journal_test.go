// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/httpapi/httpapitest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Versions before this one could write a record on the line of one whose
// append had failed, as on a full disk, and the agent then exited at every
// start. It now starts, logs which lines it recovered without what they
// hold, and reports the action that had started as unknown instead of
// running it again.
func TestAgentStartsOnAJournalWrittenOntoAFailedAppend(t *testing.T) {
	for _, tc := range []struct {
		name string
		// failed is what the append that failed left of the running marker.
		failed func(running []byte) []byte
	}{
		{"part of the running marker", func(running []byte) []byte { return running[:40] }},
		{"the running marker but its newline", func(running []byte) []byte { return running[:len(running)-1] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAgentStartsOnAJournalWrittenOntoAFailedAppend(t, tc.failed)
		})
	}
}

func testAgentStartsOnAJournalWrittenOntoAFailedAppend(t *testing.T, failed func(running []byte) []byte) {
	journalPath := filepath.Join(t.TempDir(), "actions.jsonl")
	action := types.Action{ID: "act-glued", Type: types.ActionIdleCheck, Timeout: time.Minute,
		Params: map[string]string{"gpu_index": "0"}}
	const leaseToken = "lease-glued"
	journal, err := actionjournal.Open(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.RecordReceived(action); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.SetClaim(action.ID, leaseToken, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.MarkRunning(action.ID); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	// The running marker's line, with what the same marker's first append
	// left before it.
	lines := bytes.SplitAfter(data, []byte{'\n'})
	running := lines[2]
	glued := bytes.Join([][]byte{lines[0], lines[1], failed(running), running}, nil)
	if err := os.WriteFile(journalPath, glued, 0o600); err != nil {
		t.Fatal(err)
	}

	var posted types.ActionResult
	controller := httptest.NewServer(httpapitest.AgentMux(t, map[string]http.HandlerFunc{
		httpapitest.ActionResultRoute: func(w http.ResponseWriter, r *http.Request) {
			posted = httpapitest.DecodeResult(t, r)
			w.WriteHeader(http.StatusNoContent)
		},
	}))
	t.Cleanup(controller.Close)
	driver := &deadlineDriver{GPUDriver: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}}}
	var logs bytes.Buffer
	a, err := New(Config{
		NodeName:          "gpu-node-1",
		ControllerURL:     controller.URL,
		AllowInsecureHTTP: true,
		SpoolPath:         filepath.Join(t.TempDir(), "spool.jsonl"),
		ActionJournalPath: journalPath,
	}, driver, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatalf("New() on a journal written onto a failed append error = %v", err)
	}
	t.Cleanup(func() { _ = releaseActionJournalLock(a.journalLock) })

	var journalLogs []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte{'\n'}) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if msg, _ := record["msg"].(string); strings.Contains(msg, "action journal") {
			journalLogs = append(journalLogs, record)
		}
	}
	if len(journalLogs) != 1 || journalLogs[0]["level"] != "WARN" || journalLogs[0]["path"] != journalPath ||
		fmt.Sprint(journalLogs[0]["lines"]) != "[3]" {
		t.Fatalf("action journal log lines = %v, want one warning with the path and line 3", journalLogs)
	}
	if bytes.Contains(logs.Bytes(), []byte(leaseToken)) || bytes.Contains(logs.Bytes(), []byte(action.ID)) {
		t.Fatalf("the agent's log holds what the journal records hold:\n%s", logs.Bytes())
	}

	a.cfg.NodeLevelActions = true
	a.recoverQueuedActions(context.Background())
	if driver.probes.Load() != 0 {
		t.Fatalf("probes = %d: the agent ran again an action that had started", driver.probes.Load())
	}
	if posted.ActionID != action.ID || posted.OK || !strings.Contains(posted.Error, "outcome is unknown") {
		t.Fatalf("posted = %+v, want the unknown outcome", posted)
	}
	if entry, ok := a.journal.Get(action.ID); !ok || entry.State != actionjournal.StateReported {
		t.Fatalf("journal entry = %#v, found %t; want it reported", entry, ok)
	}
}

// Any other line that the agent cannot read stops it at every start, with an
// error that names the file and the line, and the file stays as it was.
func TestAgentRefusesToStartOnAJournalLineThatDoesNotRead(t *testing.T) {
	journalPath := filepath.Join(t.TempDir(), "actions.jsonl")
	data := []byte("xyz\n")
	if err := os.WriteFile(journalPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	want := "opening action journal: line 1 of " + journalPath + " cannot be read: "
	for start := 1; start <= 2; start++ {
		_, err := New(Config{
			NodeName:          "gpu-node-1",
			ControllerURL:     "http://controller.invalid",
			AllowInsecureHTTP: true,
			SpoolPath:         filepath.Join(t.TempDir(), "spool.jsonl"),
			ActionJournalPath: journalPath,
		}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), " in docs/troubleshooting.md") {
			t.Fatalf("start %d: New() error = %v, want %q… naming the troubleshooting section", start, err, want)
		}
		after, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, data) {
			t.Fatalf("start %d changed the journal it refused: %q", start, after)
		}
	}
}
