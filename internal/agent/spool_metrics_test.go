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
	"sync/atomic"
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

// denyDirectoryListing lets the spool create and rename its files in dir but
// not open dir itself, so the directory sync after a replace fails.
func denyDirectoryListing(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory without read permission")
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// When only the directory sync after the removal of a sent batch fails, the
// removal has taken effect: the events count, the gauge shows what is left,
// and the failed sync is logged.
func TestFlushSpoolCountsABatchWhoseDirectorySyncFailed(t *testing.T) {
	controller := spoolController(t, "ok", "reject", "ok")
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(&logs, nil)))
	appendSpoolEvents(t, a, 3)
	denyDirectoryListing(t, filepath.Dir(a.cfg.SpoolPath))
	metrics.AgentSpoolDepth.Set(99)
	before := readSpoolCounters()

	a.flushSpool(context.Background())

	if got := a.spool.Len(); got != 0 {
		t.Fatalf("spool length after flush = %d, want 0", got)
	}
	after := readSpoolCounters()
	if got := after.posted - before.posted; got != 2 {
		t.Errorf("events posted delta = %v, want 2", got)
	}
	if got := after.rejected - before.rejected; got != 1 {
		t.Errorf("events rejected delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != 0 {
		t.Errorf("spool depth gauge = %v, want 0", got)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="spool replay stopped"`) {
		t.Errorf("no warning for the failed directory sync in logs:\n%s", logs.String())
	}
}

// spoolBound is the spool's maxEvents.
const spoolBound = 10000

// newAgentWithFullSpool builds an agent whose spool holds spoolBound events
// that share no XID with the tests' detections.
func newAgentWithFullSpool(t *testing.T, controllerURL string, clock *testClock) (*Agent, string, *bytes.Buffer) {
	t.Helper()
	spoolPath := t.TempDir() + "/spool.jsonl"
	var lines bytes.Buffer
	for i := range spoolBound {
		line, err := json.Marshal(types.AgentEvent{
			EventID: fmt.Sprintf("old-%d", i), Node: "gpu-node-1", XID: 31, Timestamp: clock.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(append(line, '\n'))
	}
	if err := os.WriteFile(spoolPath, lines.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	a, err := New(Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          controllerURL,
		AllowInsecureHTTP:      true,
		SpoolPath:              spoolPath,
		ActionJournalPath:      t.TempDir() + "/actions.jsonl",
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}},
		slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	a.now = clock.Now
	return a, spoolPath, logs
}

// An event whose Append wrote and fsynced it, but whose drop of the oldest
// events past the bound failed the directory sync, is spooled once: it counts
// as spooled, a second source's detection of the same fault is deduplicated
// instead of appended again, and the failed sync is logged.
func TestHandleDetectionSpoolsOnceWhenTheTruncationDirectorySyncFails(t *testing.T) {
	controller := spoolController(t)
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a, spoolPath, logs := newAgentWithFullSpool(t, controller.URL, clock)
	denyDirectoryListing(t, filepath.Dir(spoolPath))
	spooledBefore := testutil.ToFloat64(metrics.AgentEventsSpooled)
	dedupBefore := testutil.ToFloat64(metrics.AgentDetectionsDeduplicated.WithLabelValues("gpuhealth"))

	ev := types.AgentEvent{
		Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 79, Timestamp: clock.Now(),
	}
	if handled := a.handleDetection(context.Background(), ev, "kmsg"); !handled {
		t.Fatal("an event on disk must count as handled")
	}
	if handled := a.handleDetection(context.Background(), ev, "gpuhealth"); !handled {
		t.Fatal("the second source's detection must count as handled")
	}

	if got := testutil.ToFloat64(metrics.AgentEventsSpooled) - spooledBefore; got != 1 {
		t.Errorf("events spooled delta = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.AgentDetectionsDeduplicated.WithLabelValues("gpuhealth")) - dedupBefore; got != 1 {
		t.Errorf("gpuhealth detections deduplicated delta = %v, want 1", got)
	}
	if got := a.spool.Len(); got != spoolBound {
		t.Errorf("spool length = %d, want %d", got, spoolBound)
	}
	if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != spoolBound {
		t.Errorf("spool depth gauge = %v, want %d", got, spoolBound)
	}
	data, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := bytes.Count(data, []byte(`"xid":79`)); got != 1 {
		t.Errorf("spool holds %d copies of the new event, want 1", got)
	}
	if bytes.Contains(data, []byte(`"old-0"`)) {
		t.Error("spool still holds the oldest event past the bound")
	}
	if !strings.Contains(logs.String(), `level=WARN msg="spool replaced without a directory sync`) ||
		strings.Contains(logs.String(), "spool append failed") {
		t.Errorf("want a warning and no append failure in logs:\n%s", logs.String())
	}
}

// An event whose Append wrote and fsynced it, but whose drop of the oldest
// events past the bound failed before the spool file was replaced, is spooled
// once for either source order, and the spool stays one event past the bound
// until a later Append drops the oldest events.
func TestHandleDetectionSpoolsOnceWhenDroppingTheOldestFails(t *testing.T) {
	for _, sources := range [][2]string{{"kmsg", "gpuhealth"}, {"gpuhealth", "kmsg"}} {
		t.Run(sources[0]+" first", func(t *testing.T) {
			controller := spoolController(t)
			clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
			a, spoolPath, logs := newAgentWithFullSpool(t, controller.URL, clock)
			spoolDir := filepath.Dir(spoolPath)
			if os.Geteuid() == 0 {
				t.Skip("root writes into a read-only directory")
			}
			if err := os.Chmod(spoolDir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(spoolDir, 0o700) })
			spooledBefore := testutil.ToFloat64(metrics.AgentEventsSpooled)
			dedupBefore := testutil.ToFloat64(metrics.AgentDetectionsDeduplicated.WithLabelValues(sources[1]))

			ev := types.AgentEvent{
				Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 79, Timestamp: clock.Now(),
			}
			if handled := a.handleDetection(context.Background(), ev, sources[0]); !handled {
				t.Fatal("an event on disk must count as handled")
			}
			if handled := a.handleDetection(context.Background(), ev, sources[1]); !handled {
				t.Fatal("the second source's detection must count as handled")
			}

			if got := testutil.ToFloat64(metrics.AgentEventsSpooled) - spooledBefore; got != 1 {
				t.Errorf("events spooled delta = %v, want 1", got)
			}
			if got := testutil.ToFloat64(metrics.AgentDetectionsDeduplicated.WithLabelValues(sources[1])) - dedupBefore; got != 1 {
				t.Errorf("%s detections deduplicated delta = %v, want 1", sources[1], got)
			}
			if got := a.spool.Len(); got != spoolBound+1 {
				t.Errorf("spool length = %d, want %d", got, spoolBound+1)
			}
			if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != spoolBound+1 {
				t.Errorf("spool depth gauge = %v, want %d", got, spoolBound+1)
			}
			data, err := os.ReadFile(spoolPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := bytes.Count(data, []byte(`"xid":79`)); got != 1 {
				t.Errorf("spool holds %d copies of the new event, want 1", got)
			}
			if !strings.Contains(logs.String(), `level=WARN msg="spool holds more events than its bound`) ||
				strings.Contains(logs.String(), "spool append failed") {
				t.Errorf("want a warning and no append failure in logs:\n%s", logs.String())
			}

			if err := os.Chmod(spoolDir, 0o700); err != nil {
				t.Fatal(err)
			}
			next := types.AgentEvent{
				Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 48, Timestamp: clock.Now(),
			}
			if handled := a.handleDetection(context.Background(), next, sources[0]); !handled {
				t.Fatal("a later event must count as handled")
			}
			if got := a.spool.Len(); got != spoolBound {
				t.Errorf("spool length after a later event = %d, want %d", got, spoolBound)
			}
			if got := testutil.ToFloat64(metrics.AgentSpoolDepth); got != spoolBound {
				t.Errorf("spool depth gauge after a later event = %v, want %d", got, spoolBound)
			}
			data, err = os.ReadFile(spoolPath)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(`"old-1"`)) ||
				bytes.Count(data, []byte(`"xid":79`)) != 1 || bytes.Count(data, []byte(`"xid":48`)) != 1 {
				t.Error("want the two oldest events dropped and one copy of each new event")
			}
		})
	}
}

// A replay canceled mid-batch logs no stop, but a failed directory sync after
// the removal of the events it sent is still logged.
func TestFlushSpoolWarnsOfAFailedDirectorySyncAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var posts atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" && posts.Add(1) == 2 {
			// The second post gets no answer before the agent gives it up
			// on the cancellation, so its event stays in the spool. An
			// answer sent with the cancellation could reach the agent first.
			cancel()
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(controller.Close)
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(&logs, nil)))
	appendSpoolEvents(t, a, 3)
	denyDirectoryListing(t, filepath.Dir(a.cfg.SpoolPath))

	a.flushSpool(ctx)

	if got := a.spool.Len(); got != 2 {
		t.Fatalf("spool length after flush = %d, want 2", got)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="spool replay stopped"`) ||
		!strings.Contains(logs.String(), "sync spool directory") {
		t.Errorf("no warning for the failed directory sync in logs:\n%s", logs.String())
	}
}
