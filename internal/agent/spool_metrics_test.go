// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/agent/spool"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// spoolController answers event posts in order: "ok" accepts, "reject"
// refuses the payload for good, anything else is a 503 the agent retries.
func spoolController(t *testing.T, answers ...string) *httptest.Server {
	t.Helper()
	posts := 0
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/events" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var ev types.AgentEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		answer := "unavailable"
		if posts < len(answers) {
			answer = answers[posts]
		}
		posts++
		switch answer {
		case "ok":
			w.WriteHeader(http.StatusAccepted)
		case "reject":
			w.Header().Set(types.AgentEventRejectedHeader, "conflicting-identity")
			http.Error(w, "conflicting identity", http.StatusBadRequest)
		default:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(controller.Close)
	return controller
}

func appendSpoolEvents(t *testing.T, a *Agent, n int) {
	t.Helper()
	for i := range n {
		if err := a.spool.Append(types.AgentEvent{
			EventID: "ev-" + string(rune('a'+i)), Node: "gpu-node-1", XID: 79,
			Timestamp: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type spoolCounters struct{ posted, rejected float64 }

func readSpoolCounters() spoolCounters {
	return spoolCounters{
		posted:   testutil.ToFloat64(metrics.AgentEventsPosted),
		rejected: testutil.ToFloat64(metrics.AgentEventsRejected),
	}
}

// A replay batch that stops on a failed send has already removed the events
// it delivered, so they count, and the depth gauge shows what is left.
func TestFlushSpoolCountsEventsBeforeAFailedSend(t *testing.T) {
	controller := spoolController(t, "reject", "ok", "unavailable")
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	appendSpoolEvents(t, a, 4)
	metrics.AgentSpoolDepth.Set(99)
	before := readSpoolCounters()

	a.flushSpool(context.Background())

	if got := a.spool.Len(); got != 2 {
		t.Fatalf("spool length after flush = %d, want 2", got)
	}
	after := readSpoolCounters()
	if got := after.posted - before.posted; got != 1 {
		t.Errorf("events posted delta = %v, want 1", got)
	}
	if got := after.rejected - before.rejected; got != 1 {
		t.Errorf("events rejected delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != 2 {
		t.Errorf("spool depth gauge = %v, want 2", got)
	}
}

// When the removal of a sent batch fails, its events stay on disk and are sent
// again, so they do not count yet; the gauge still shows the spool's length.
func TestFlushSpoolDoesNotCountAnUncommittedBatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	controller := spoolController(t, "ok", "reject", "ok")
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	appendSpoolEvents(t, a, 3)
	dir := filepath.Dir(a.cfg.SpoolPath)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	metrics.AgentSpoolDepth.Set(99)
	before := readSpoolCounters()

	a.flushSpool(context.Background())

	if got := a.spool.Len(); got != 3 {
		t.Fatalf("spool length after flush = %d, want 3", got)
	}
	after := readSpoolCounters()
	if after != before {
		t.Errorf("counters moved on an uncommitted batch: posted %v -> %v, rejected %v -> %v",
			before.posted, after.posted, before.rejected, after.rejected)
	}
	if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != 3 {
		t.Errorf("spool depth gauge = %v, want 3", got)
	}
}

// An agent that starts with events on disk shows them before any detection
// or replay, also when the controller cannot be reached.
func TestNewSetsSpoolDepthFromTheSpoolOnDisk(t *testing.T) {
	spoolPath := t.TempDir() + "/spool.jsonl"
	sp, err := spool.Open(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ev-a", "ev-b"} {
		if err := sp.Append(types.AgentEvent{EventID: id, Node: "gpu-node-1", XID: 79}); err != nil {
			t.Fatal(err)
		}
	}
	metrics.AgentSpoolDepth.Set(0)

	if _, err := New(Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          "http://controller.invalid",
		AllowInsecureHTTP:      true,
		SpoolPath:              spoolPath,
		ActionJournalPath:      t.TempDir() + "/actions.jsonl",
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}},
		slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("New() error = %v", err)
	}

	if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != 2 {
		t.Errorf("spool depth gauge after New = %v, want 2", got)
	}
}
