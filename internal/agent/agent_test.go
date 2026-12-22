// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/accelerator/nvidia"
	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/internal/agent/dcgm"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/httpapi/httpapitest"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/pkg/accelerator"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

type countingDriver struct {
	nvml.GPUDriver
	idleChecks atomic.Int32
}

type staticNVIDIAPreflight struct {
	report nvidia.PreflightReport
}

func (p staticNVIDIAPreflight) Preflight(context.Context) nvidia.PreflightReport {
	return p.report
}

type staticRuntimeVersionProber struct {
	version string
	gpus    int
	err     error
}

func (p staticRuntimeVersionProber) Version(context.Context) (string, error) { return p.version, p.err }
func (p staticRuntimeVersionProber) GPUCount(context.Context) (int, error)   { return p.gpus, p.err }

func (d *countingDriver) EnsureIdle(ctx context.Context, index int) error {
	d.idleChecks.Add(1)
	return d.GPUDriver.EnsureIdle(ctx, index)
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestAgent(t *testing.T, controllerURL string, clock *testClock, log *slog.Logger) *Agent {
	t.Helper()
	a, err := New(Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          controllerURL,
		AllowInsecureHTTP:      true,
		SpoolPath:              t.TempDir() + "/spool.jsonl",
		ActionJournalPath:      t.TempDir() + "/actions.jsonl",
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}}, log)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	a.now = clock.Now
	return a
}

// TestSecondAgentDoesNotRepairSpoolBeforeAcquiringLock is the regression test for
// the spool self-heal running before the cross-process lock. The spool's torn-tail
// repair truncates an uncommitted tail; if a second starting agent ran that repair
// while the first was mid-Append, it could truncate the running agent's in-flight
// tail (the first agent's fsync would then "succeed" on a record that no longer
// exists). Acquiring the node-singleton lock BEFORE opening the spool means a
// second agent fails to start without ever touching the running agent's spool.
func TestSecondAgentDoesNotRepairSpoolBeforeAcquiringLock(t *testing.T) {
	dir := t.TempDir()
	spoolPath := dir + "/spool.jsonl"
	journalPath := dir + "/actions.jsonl"
	cfg := Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          "http://controller.invalid",
		AllowInsecureHTTP:      true,
		SpoolPath:              spoolPath,
		ActionJournalPath:      journalPath,
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	driver := func() nvml.GPUDriver {
		return &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test", Model: "test"}}}
	}

	first, err := New(cfg, driver(), log)
	if err != nil {
		t.Fatalf("first New() error = %v", err)
	}
	// The cleanup keeps the first agent reachable until the test ends. Without
	// it, a garbage collection could finalize its lock file and release the
	// lock, and the second agent would then start.
	t.Cleanup(func() { _ = releaseActionJournalLock(first.journalLock) })
	runtime.GC()

	// Simulate the running agent mid-Append: a torn (newline-less) tail on disk.
	torn := []byte(`{"event_id":"torn","node":"n","xi`)
	if err := os.WriteFile(spoolPath, torn, 0o600); err != nil {
		t.Fatal(err)
	}

	// A second agent must fail to start (the first holds the lock) WITHOUT having
	// repaired/truncated the running agent's torn tail first.
	if _, err := New(cfg, driver(), log); err == nil {
		t.Fatal("second concurrent agent must fail to acquire the singleton lock")
	}
	got, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, torn) {
		t.Fatalf("second agent truncated the running agent's torn tail before locking: got %q, want it untouched", got)
	}
}

func probe(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

// serveRegistrationCapability answers both capability probes like a current
// controller: agents probe v2 first, so a fake serving v2 keeps registration
// at one GET + one POST per tick, exactly like production against an upgraded
// controller.
func serveRegistrationCapability(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case types.AgentRegistrationPath:
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, types.AgentRegistrationProtocol+"\n")
		return true
	case types.AgentRegistrationV2Path:
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, types.AgentRegistrationV2Protocol+"\n")
		return true
	}
	return false
}

func TestHealthNeverReadyWithoutControllerAcknowledgment(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := a.healthHandler()

	if got := probe(t, handler, "/livez").Code; got != http.StatusOK {
		t.Fatalf("GET /livez status = %d, want %d", got, http.StatusOK)
	}
	ready := probe(t, handler, "/readyz")
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz status = %d, want %d", ready.Code, http.StatusServiceUnavailable)
	}
	if !strings.Contains(ready.Body.String(), "controller registration acknowledgment") {
		t.Fatalf("GET /readyz body = %q, want controller acknowledgment scope", ready.Body.String())
	}
	if strings.Contains(ready.Body.String(), "last_ack_unix_nano=") {
		t.Fatalf("GET /readyz body = %q, must not expose an absent acknowledgment timestamp", ready.Body.String())
	}
	if strings.Contains(ready.Body.String(), "ack_sequence=") {
		t.Fatalf("GET /readyz body = %q, must not expose an absent acknowledgment sequence", ready.Body.String())
	}
}

func TestRegistrationAcknowledgmentMakesReadyAndPayloadIsAgentOwned(t *testing.T) {
	var payload map[string]json.RawMessage
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		if r.Method != http.MethodPost ||
			(r.URL.Path != types.AgentRegistrationPath && r.URL.Path != types.AgentRegistrationV2Path) {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode registration: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("register() error = %v", err)
	}
	ready := probe(t, a.healthHandler(), "/readyz")
	if ready.Code != http.StatusOK {
		t.Fatalf("GET /readyz status = %d, want %d", ready.Code, http.StatusOK)
	}
	wantReadyBody := fmt.Sprintf(
		"controller registration acknowledged\nlast_ack_unix_nano=%d\nack_sequence=1\n",
		clock.Now().UnixNano(),
	)
	if got := ready.Body.String(); got != wantReadyBody {
		t.Fatalf("GET /readyz body = %q, want %q", got, wantReadyBody)
	}
	for key := range payload {
		switch key {
		case "name", "gpus", "boot_id", "destructive_armed":
		default:
			t.Errorf("registration payload contains server-owned field %q", key)
		}
	}
	for _, forbidden := range []string{"agent_last_seen", "platform", "labels", "paused", "ssh_addr", "bmc_addr"} {
		if _, ok := payload[forbidden]; ok {
			t.Errorf("registration payload contains forbidden field %q", forbidden)
		}
	}

	clock.Advance(a.cfg.RegistrationInterval)
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("heartbeat register() error = %v", err)
	}
	heartbeatReady := probe(t, a.healthHandler(), "/readyz")
	wantHeartbeatBody := fmt.Sprintf(
		"controller registration acknowledged\nlast_ack_unix_nano=%d\nack_sequence=2\n",
		clock.Now().UnixNano(),
	)
	if got := heartbeatReady.Body.String(); got != wantHeartbeatBody {
		t.Fatalf("heartbeat GET /readyz body = %q, want %q", got, wantHeartbeatBody)
	}
	if got := strings.Count(logs.String(), `"msg":"controller registration acknowledged"`); got != 1 {
		t.Fatalf("initial acknowledgment log count = %d, want 1; logs: %s", got, logs.String())
	}
}

func TestRegistrationAcknowledgmentBecomesStale(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("register() error = %v", err)
	}
	clock.Advance(a.cfg.RegistrationStaleAfter)
	ready := probe(t, a.healthHandler(), "/readyz")
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale GET /readyz status = %d, want %d", ready.Code, http.StatusServiceUnavailable)
	}
	if strings.Contains(ready.Body.String(), "last_ack_unix_nano=") {
		t.Fatalf("stale GET /readyz body = %q, must not expose a stale acknowledgment timestamp", ready.Body.String())
	}
	if strings.Contains(ready.Body.String(), "ack_sequence=") {
		t.Fatalf("stale GET /readyz body = %q, must not expose a stale acknowledgment sequence", ready.Body.String())
	}
}

func TestRegistrationFailureTransitionAndRecovery(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("initial register() error = %v", err)
	}

	status.Store(http.StatusServiceUnavailable)
	clock.Advance(a.cfg.RegistrationInterval)
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil, want controller failure")
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusOK {
		t.Fatalf("current acknowledgment after one failure status = %d, want %d", got, http.StatusOK)
	}

	clock.Advance(a.cfg.RegistrationStaleAfter - a.cfg.RegistrationInterval)
	if err := a.register(context.Background()); err == nil {
		t.Fatal("stale register() error = nil, want controller failure")
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("stale acknowledgment status = %d, want %d", got, http.StatusServiceUnavailable)
	}
	clock.Advance(a.cfg.RegistrationInterval)
	_ = a.register(context.Background())
	if got := strings.Count(logs.String(), `"msg":"controller registration acknowledgment lost"`); got != 1 {
		t.Fatalf("lost transition log count = %d, want 1; logs: %s", got, logs.String())
	}

	status.Store(http.StatusNoContent)
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("recovery register() error = %v", err)
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusOK {
		t.Fatalf("recovered acknowledgment status = %d, want %d", got, http.StatusOK)
	}
	if got := strings.Count(logs.String(), `"msg":"controller registration acknowledgment recovered"`); got != 1 {
		t.Fatalf("recovery transition log count = %d, want 1; logs: %s", got, logs.String())
	}
	clock.Advance(a.cfg.RegistrationInterval)
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("post-recovery heartbeat error = %v", err)
	}
	if got := strings.Count(logs.String(), `"msg":"controller registration acknowledgment recovered"`); got != 1 {
		t.Fatalf("recovery log count after heartbeat = %d, want 1; logs: %s", got, logs.String())
	}
}

// An agent that has NEVER been acknowledged (booted straight into a
// persistent failure, e.g. a rejected client certificate) must not stay
// silent at the default log level forever: the boot-time "initial
// registration failed" line may have caught a transient error, not the
// persistent one. After RegistrationStaleAfter of never-acked failures the
// agent reports once, with the CURRENT error, and recovers loudly.
func TestNeverAcknowledgedRegistrationReportsOnce(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewJSONHandler(&logs, nil)))

	// Failures within the staleness bound stay quiet (Debug-level retries).
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil, want controller failure")
	}
	clock.Advance(a.cfg.RegistrationInterval)
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil, want controller failure")
	}
	if strings.Contains(logs.String(), "controller registration never acknowledged") {
		t.Fatalf("never-acked warning fired before the staleness bound; logs: %s", logs.String())
	}

	// Past the bound: exactly one warning, carrying the current error.
	clock.Advance(a.cfg.RegistrationStaleAfter)
	for i := 0; i < 3; i++ {
		if err := a.register(context.Background()); err == nil {
			t.Fatal("register() error = nil, want controller failure")
		}
		clock.Advance(a.cfg.RegistrationInterval)
	}
	if got := strings.Count(logs.String(), `"msg":"controller registration never acknowledged"`); got != 1 {
		t.Fatalf("never-acked warning count = %d, want exactly 1; logs: %s", got, logs.String())
	}

	// First-ever acknowledgment logs the normal initial message.
	status.Store(http.StatusNoContent)
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("recovery register() error = %v", err)
	}
	if got := strings.Count(logs.String(), `"msg":"controller registration acknowledged"`); got != 1 {
		t.Fatalf("initial acknowledgment log count = %d, want 1; logs: %s", got, logs.String())
	}
}

func TestRegistrationRequiresDurableNoContentAcknowledgment(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil for non-204 response")
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz status = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestRegistrationCapabilityPreventsLegacyControllerPost(t *testing.T) {
	var posts atomic.Int32
	legacyController := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		// A legacy controller has no GET capability route.
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer legacyController.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, legacyController.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil for legacy controller without capability")
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("registration POST count = %d, want 0 before capability", got)
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz status = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestRegistrationCapabilityDoesNotFollowRedirect(t *testing.T) {
	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetRequests.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, types.AgentRegistrationProtocol+"\n")
	}))
	defer target.Close()

	redirectingController := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirectingController.Close()

	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, redirectingController.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := a.register(context.Background()); err == nil {
		t.Fatal("register() error = nil for redirected capability")
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("redirect target request count = %d, want 0", got)
	}
}

func TestProjectedTokenFileIsRereadForEveryRequest(t *testing.T) {
	var mu sync.Mutex
	var authorizations []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		mu.Unlock()
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()

	tokenFile := t.TempDir() + "/token"
	if err := os.WriteFile(tokenFile, []byte("first-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a, err := New(Config{
		NodeName:               "gpu-node-1",
		ControllerURL:          controller.URL,
		TokenFile:              tokenFile,
		AllowInsecureHTTP:      true,
		SpoolPath:              t.TempDir() + "/spool.jsonl",
		ActionJournalPath:      t.TempDir() + "/actions.jsonl",
		HealthListenAddress:    "127.0.0.1:0",
		RegistrationInterval:   10 * time.Second,
		RegistrationStaleAfter: 30 * time.Second,
	}, &nvml.Fake{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.now = clock.Now
	if err := a.register(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("second-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.register(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer first-token", "Bearer first-token", "Bearer second-token", "Bearer second-token"}
	if strings.Join(authorizations, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Authorization sequence = %q, want %q", authorizations, want)
	}
}

func TestConfigValidationAndDefaults(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	driver := &nvml.Fake{}

	a, err := New(Config{
		ControllerURL:     "http://controller.invalid",
		AllowInsecureHTTP: true,
		SpoolPath:         t.TempDir() + "/defaults.jsonl",
		ActionJournalPath: t.TempDir() + "/actions.jsonl",
	}, driver, log)
	if err != nil {
		t.Fatalf("New(defaults) error = %v", err)
	}
	if a.cfg.HealthListenAddress != defaultHealthListenAddress ||
		a.cfg.RegistrationInterval != defaultRegistrationInterval ||
		a.cfg.RegistrationStaleAfter != defaultRegistrationStaleAfter {
		t.Fatalf("defaults = (%q, %s, %s), want (%q, %s, %s)",
			a.cfg.HealthListenAddress,
			a.cfg.RegistrationInterval,
			a.cfg.RegistrationStaleAfter,
			defaultHealthListenAddress,
			defaultRegistrationInterval,
			defaultRegistrationStaleAfter,
		)
	}

	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "negative interval",
			cfg:  Config{RegistrationInterval: -time.Second, RegistrationStaleAfter: time.Second},
			want: "registration interval must be positive",
		},
		{
			name: "negative stale-after",
			cfg:  Config{RegistrationInterval: time.Second, RegistrationStaleAfter: -time.Second},
			want: "registration stale-after must be at least",
		},
		{
			name: "stale-after shorter than interval",
			cfg:  Config{RegistrationInterval: 2 * time.Second, RegistrationStaleAfter: time.Second},
			want: "registration stale-after must be at least",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.SpoolPath = t.TempDir() + "/spool.jsonl"
			tt.cfg.ActionJournalPath = t.TempDir() + "/actions.jsonl"
			tt.cfg.ControllerURL = "http://controller.invalid"
			tt.cfg.AllowInsecureHTTP = true
			_, err := New(tt.cfg, driver, log)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New() error = %v, want containing %q", err, tt.want)
			}
		})
	}

	if _, err := New(Config{
		ControllerURL:          "http://controller.invalid",
		AllowInsecureHTTP:      true,
		SpoolPath:              t.TempDir() + "/equal.jsonl",
		ActionJournalPath:      t.TempDir() + "/actions.jsonl",
		RegistrationInterval:   time.Second,
		RegistrationStaleAfter: time.Second,
	}, driver, log); err != nil {
		t.Fatalf("New(stale-after equal to interval) error = %v", err)
	}

	if _, err := New(Config{
		ControllerURL: "http://controller.invalid",
		SpoolPath:     t.TempDir() + "/insecure.jsonl",
	}, driver, log); err == nil || !strings.Contains(err.Error(), "explicit insecure development mode") {
		t.Fatalf("New(implicit HTTP) error = %v", err)
	}
	if _, err := New(Config{
		ControllerURL: "https://controller.invalid",
		Token:         "token",
		SpoolPath:     t.TempDir() + "/missing-tls.jsonl",
	}, driver, log); err == nil || !strings.Contains(err.Error(), "requires CA, client certificate, and client key") {
		t.Fatalf("New(incomplete HTTPS) error = %v", err)
	}
}

func TestNewRejectsSecondProcessForSameActionJournal(t *testing.T) {
	journalPath := t.TempDir() + "/actions.jsonl"
	cfg := Config{
		NodeName:          "gpu-node-1",
		ControllerURL:     "http://controller.invalid",
		AllowInsecureHTTP: true,
		SpoolPath:         t.TempDir() + "/spool.jsonl",
		ActionJournalPath: journalPath,
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	first, err := New(cfg, &nvml.Fake{}, log)
	if err != nil {
		t.Fatalf("first New() error = %v", err)
	}
	defer func() { _ = releaseActionJournalLock(first.journalLock) }()

	if _, err := New(cfg, &nvml.Fake{}, log); err == nil || !strings.Contains(err.Error(), "locking action journal") {
		t.Fatalf("second New() error = %v, want action journal lock failure", err)
	}
}

func TestRunServesAndShutsDownHealthEndpointsWithoutKmsg(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	clock := &testClock{now: time.Date(2026, 7, 13, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.cfg.RegistrationInterval = 5 * time.Millisecond
	a.cfg.RegistrationStaleAfter = 15 * time.Millisecond
	a.watcher.Path = t.TempDir() + "/no-kmsg"
	a.listen = func(_, _ string) (net.Listener, error) { return listener, nil }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	client := &http.Client{Timeout: time.Second}
	readyURL := "http://" + listener.Addr().String() + "/readyz"
	deadline := time.Now().Add(2 * time.Second)
	for {
		response, requestErr := client.Get(readyURL)
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("health server did not become ready")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not stop after cancellation")
	}
}

func TestRunQueuedActionExecutesAndPostsResult(t *testing.T) {
	var mu sync.Mutex
	served := false
	var posted []types.ActionResult
	controller := httptest.NewServer(httpapitest.AgentMux(t, map[string]http.HandlerFunc{
		httpapitest.ActionLeaseRoute: func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if served {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			served = true
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(types.AgentActionLeaseHeader, "lease-test")
			w.Header().Set(types.AgentActionLeaseExpiresHeader, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
			_ = json.NewEncoder(w).Encode(types.Action{
				ID: "act-1", Type: types.ActionIdleCheck,
				Params: map[string]string{"gpu_index": "0"},
			})
		},
		httpapitest.ActionResultRoute: func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get(types.AgentActionLeaseHeader); got != "lease-test" {
				t.Errorf("action-result lease = %q, want lease-test", got)
			}
			res := httpapitest.DecodeResult(t, r)
			mu.Lock()
			posted = append(posted, res)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		},
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 14, 1, 2, 3, 0, time.UTC)}
	// Every early return of runQueuedAction logs why; show it on failure.
	var logs strings.Builder
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	a.cfg.NodeLevelActions = true
	defer func() {
		if t.Failed() {
			t.Logf("agent log:\n%s", logs.String())
		}
	}()

	ctx := context.Background()
	if !a.runQueuedAction(ctx) {
		t.Fatal("first poll must process the queued action")
	}
	if a.runQueuedAction(ctx) {
		t.Fatal("empty queue must report no work")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 {
		t.Fatalf("results posted = %d, want 1", len(posted))
	}
	if !posted[0].OK || posted[0].ActionID != "act-1" {
		t.Fatalf("result = %+v, want OK for act-1 (fake driver idle check)", posted[0])
	}
}

// TestRunQueuedActionPostsAResultForAnIDWithASlash serves the result route as
// the controller registers it, with the action ID as one path segment.
// Controllers of earlier versions queue a health check's diagnostic as
// "healthcheck/<run ID>", so the slash has to travel escaped for the result to
// arrive.
func TestRunQueuedActionPostsAResultForAnIDWithASlash(t *testing.T) {
	const actionID = "healthcheck/health-1"
	var mu sync.Mutex
	served := false
	var posted []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+types.AgentActionLeasePath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if served {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		served = true
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(types.AgentActionLeaseHeader, "lease-test")
		w.Header().Set(types.AgentActionLeaseExpiresHeader, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
		_ = json.NewEncoder(w).Encode(types.Action{
			ID: actionID, Type: types.ActionIdleCheck,
			Params: map[string]string{"gpu_index": "0"},
		})
	})
	mux.HandleFunc("POST "+types.AgentActionLeasePath+"/{id}/result", func(w http.ResponseWriter, r *http.Request) {
		var res types.ActionResult
		if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
			t.Errorf("bad result payload: %v", err)
		}
		if res.ActionID != r.PathValue("id") {
			t.Errorf("result for %q posted to %q", res.ActionID, r.PathValue("id"))
		}
		mu.Lock()
		posted = append(posted, r.PathValue("id"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
		w.WriteHeader(http.StatusNotFound)
	})
	controller := httptest.NewServer(mux)
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 14, 1, 2, 3, 0, time.UTC)}
	var logs strings.Builder
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	a.cfg.NodeLevelActions = true
	defer func() {
		if t.Failed() {
			t.Logf("agent log:\n%s", logs.String())
		}
	}()

	if !a.runQueuedAction(context.Background()) {
		t.Fatal("the result must reach the controller's route")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 || posted[0] != actionID {
		t.Fatalf("results posted for %q, want one for %q", posted, actionID)
	}
	if entry, ok := a.journal.Get(actionID); !ok || entry.State != actionjournal.StateReported {
		t.Fatalf("journal = %#v, found %t; want the result reported", entry, ok)
	}
}

func TestRunQueuedActionPostsFailureResults(t *testing.T) {
	var mu sync.Mutex
	served := false
	var posted []types.ActionResult
	controller := httptest.NewServer(httpapitest.AgentMux(t, map[string]http.HandlerFunc{
		httpapitest.ActionLeaseRoute: func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if served {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			served = true
			w.Header().Set(types.AgentActionLeaseHeader, "lease-test")
			w.Header().Set(types.AgentActionLeaseExpiresHeader, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
			_ = json.NewEncoder(w).Encode(types.Action{ID: "act-2", Type: types.ActionReboot})
		},
		httpapitest.ActionResultRoute: func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get(types.AgentActionLeaseHeader); got != "lease-test" {
				t.Errorf("action-result lease = %q, want lease-test", got)
			}
			res := httpapitest.DecodeResult(t, r)
			mu.Lock()
			posted = append(posted, res)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		},
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 14, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.cfg.NodeLevelActions = true

	if !a.runQueuedAction(context.Background()) {
		t.Fatal("failed action must still be processed and reported")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 || posted[0].OK || posted[0].Error == "" {
		t.Fatalf("posted = %+v, want one not-OK result with error detail", posted)
	}
}

func TestRunQueuedActionRetriesDurableResultWithoutReexecution(t *testing.T) {
	const actionID = "act-journal-known"
	var posts atomic.Int32
	var polls atomic.Int32
	controller := httptest.NewServer(httpapitest.AgentMux(t, map[string]http.HandlerFunc{
		httpapitest.ActionLeaseRoute: func(w http.ResponseWriter, r *http.Request) {
			polls.Add(1)
			w.Header().Set(types.AgentActionLeaseHeader, "lease-original")
			w.Header().Set(types.AgentActionLeaseExpiresHeader, time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano))
			_ = json.NewEncoder(w).Encode(types.Action{
				ID: actionID, Type: types.ActionIdleCheck,
				Params: map[string]string{"gpu_index": "0"},
			})
		},
		httpapitest.ActionResultRoute: func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get(types.AgentActionLeaseHeader); got != "lease-original" {
				t.Errorf("result lease = %q, want original lease", got)
			}
			result := httpapitest.DecodeResult(t, r)
			if result.ActionID != actionID || !result.OK {
				t.Errorf("result = %+v, want successful durable result for %s", result, actionID)
			}
			if posts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		},
	}))
	defer controller.Close()

	driver := &countingDriver{GPUDriver: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}}}
	actionJournalPath := t.TempDir() + "/actions.jsonl"
	newAgent := func(driver nvml.GPUDriver) *Agent {
		t.Helper()
		a, err := New(Config{
			NodeName:          "gpu-node-1",
			ControllerURL:     controller.URL,
			AllowInsecureHTTP: true,
			SpoolPath:         t.TempDir() + "/spool.jsonl",
			NodeLevelActions:  true,
			ActionJournalPath: actionJournalPath,
		}, driver, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return a
	}
	first := newAgent(driver)

	if first.runQueuedAction(context.Background()) {
		t.Fatal("failed result post must leave the action for a later retry")
	}
	entry, ok := first.journal.Get(actionID)
	if !ok || entry.State != actionjournal.StateOutcomeKnown || entry.Result == nil {
		t.Fatalf("journal after failed post = %#v, found %t; want durable known result", entry, ok)
	}
	if entry.LeaseToken != "lease-original" || entry.LeaseExpiresAt.Before(time.Now()) {
		t.Fatalf("journal after failed post = %#v, want original live claim", entry)
	}
	if got := driver.idleChecks.Load(); got != 1 {
		t.Fatalf("idle checks after first delivery = %d, want 1", got)
	}
	if err := releaseActionJournalLock(first.journalLock); err != nil {
		t.Fatalf("release first journal lock: %v", err)
	}

	recovered := newAgent(driver)
	recovered.recoverQueuedActions(context.Background())
	if got := polls.Load(); got != 1 {
		t.Fatalf("controller polls = %d, want only the original claim", got)
	}
	if got := posts.Load(); got != 2 {
		t.Fatalf("result POSTs = %d, want failed original plus recovered retry", got)
	}
	if got := driver.idleChecks.Load(); got != 1 {
		t.Fatalf("idle checks after result retry = %d, want 1 (must not re-execute)", got)
	}
	entry, ok = recovered.journal.Get(actionID)
	if !ok || entry.State != actionjournal.StateReported {
		t.Fatalf("journal after controller acknowledgement = %#v, found %t; want reported", entry, ok)
	}
}

func TestRunQueuedActionReportsUnknownRecoveryWithoutReexecution(t *testing.T) {
	const actionID = "act-journal-unknown"
	var posted types.ActionResult
	var polls atomic.Int32
	controller := httptest.NewServer(httpapitest.AgentMux(t, map[string]http.HandlerFunc{
		httpapitest.ActionLeaseRoute: func(w http.ResponseWriter, r *http.Request) {
			polls.Add(1)
			http.Error(w, "recovery must use persisted lease before polling", http.StatusInternalServerError)
		},
		httpapitest.ActionResultRoute: func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get(types.AgentActionLeaseHeader); got != "lease-original" {
				t.Errorf("result lease = %q, want original lease", got)
			}
			posted = httpapitest.DecodeResult(t, r)
			w.WriteHeader(http.StatusNoContent)
		},
	}))
	defer controller.Close()

	actionJournalPath := t.TempDir() + "/actions.jsonl"
	newAgent := func(driver nvml.GPUDriver) *Agent {
		t.Helper()
		a, err := New(Config{
			NodeName:          "gpu-node-1",
			ControllerURL:     controller.URL,
			AllowInsecureHTTP: true,
			SpoolPath:         t.TempDir() + "/spool.jsonl",
			ActionJournalPath: actionJournalPath,
		}, driver, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return a
	}

	first := newAgent(&nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}})
	action := types.Action{ID: actionID, Type: types.ActionIdleCheck, Params: map[string]string{"gpu_index": "0"}}
	if _, err := first.journal.RecordReceived(action); err != nil {
		t.Fatalf("RecordReceived() error = %v", err)
	}
	if _, err := first.journal.SetClaim(actionID, "lease-original", time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetClaim() error = %v", err)
	}
	if _, err := first.journal.MarkRunning(actionID); err != nil {
		t.Fatalf("MarkRunning() error = %v", err)
	}
	if err := releaseActionJournalLock(first.journalLock); err != nil {
		t.Fatalf("release first journal lock: %v", err)
	}

	driver := &countingDriver{GPUDriver: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}}}
	recovered := newAgent(driver) // Open converts the durable running marker to unknown.
	recovered.recoverQueuedActions(context.Background())
	if got := polls.Load(); got != 0 {
		t.Fatalf("controller polls during recovery = %d, want 0", got)
	}
	if got := driver.idleChecks.Load(); got != 0 {
		t.Fatalf("idle checks after unknown recovery = %d, want 0 (must not re-execute)", got)
	}
	if posted.ActionID != actionID || posted.OK || !strings.Contains(posted.Error, "outcome is unknown") {
		t.Fatalf("posted recovery result = %+v, want non-OK unknown-outcome result", posted)
	}
	entry, ok := recovered.journal.Get(actionID)
	if !ok || entry.State != actionjournal.StateReported || entry.Result != nil {
		t.Fatalf("journal after unknown acknowledgement = %#v, found %t; want reported unknown", entry, ok)
	}
}

func TestRecoveryDoesNotExecuteReceivedActionAfterLeaseExpiry(t *testing.T) {
	const actionID = "act-expired-lease"
	actionJournalPath := t.TempDir() + "/actions.jsonl"
	newAgent := func(driver nvml.GPUDriver) *Agent {
		t.Helper()
		a, err := New(Config{
			NodeName:          "gpu-node-1",
			ControllerURL:     "http://controller.invalid",
			AllowInsecureHTTP: true,
			SpoolPath:         t.TempDir() + "/spool.jsonl",
			ActionJournalPath: actionJournalPath,
		}, driver, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return a
	}

	first := newAgent(&nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}})
	action := types.Action{ID: actionID, Type: types.ActionIdleCheck, Params: map[string]string{"gpu_index": "0"}}
	if _, err := first.journal.RecordReceived(action); err != nil {
		t.Fatalf("RecordReceived() error = %v", err)
	}
	if _, err := first.journal.SetClaim(actionID, "expired-lease", time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetClaim() error = %v", err)
	}
	if err := releaseActionJournalLock(first.journalLock); err != nil {
		t.Fatalf("release first journal lock: %v", err)
	}

	driver := &countingDriver{GPUDriver: &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-test"}}}}
	recovered := newAgent(driver)
	recovered.recoverQueuedActions(context.Background())
	if got := driver.idleChecks.Load(); got != 0 {
		t.Fatalf("idle checks after expired lease recovery = %d, want 0", got)
	}
	entry, ok := recovered.journal.Get(actionID)
	if !ok || entry.State != actionjournal.StateReceived || entry.LeaseToken != "expired-lease" {
		t.Fatalf("expired recoverable entry = %#v, found %t; want untouched received action", entry, ok)
	}
}

func TestNVIDIAObservationNeverTreatsFakeDriverAsRuntimeEvidence(t *testing.T) {
	var logs bytes.Buffer
	a, err := New(Config{
		NodeName:          "gpu-node-1",
		ControllerURL:     "http://controller.invalid",
		AllowInsecureHTTP: true,
		SpoolPath:         t.TempDir() + "/spool.jsonl",
		ActionJournalPath: t.TempDir() + "/actions.jsonl",
		NVIDIAObservation: NVIDIAObservationConfig{
			Enabled:           true,
			DriverVersion:     "550.54.15",
			RuntimeVersion:    "gpu-operator-v24.9.2",
			PartitionTopology: nvidia.PartitionTopologyNone,
		},
	}, &nvml.Fake{GPUs: []types.GPUInfo{{Index: 0, UUID: "GPU-fake"}}}, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if a.nvidia != nil {
		t.Fatal("fake GPU driver must never create an NVIDIA observation reporter")
	}
	if !strings.Contains(logs.String(), "no real nvidia-smi runtime evidence") {
		t.Fatalf("logs = %s, want explicit fake-driver refusal", logs.String())
	}
}

// An agent the NVIDIA runtime gave no GPU sends no NVIDIA report and
// registers none: the controller then verifies a replacement of its node by
// readiness and advertised capacity, not by a report the new node cannot send.
func TestRuntimeDeviceAgentWithoutGPUsSendsNoNVIDIAReport(t *testing.T) {
	driver, err := nvml.RuntimeInjected(t.TempDir()+"/nvidia-smi", t.TempDir())
	if err == nil {
		t.Fatal("RuntimeInjected found an nvidia-smi in an empty directory")
	}
	a, err := New(Config{
		NodeName:          "gpu-node-1",
		ControllerURL:     "http://controller.invalid",
		AllowInsecureHTTP: true,
		SpoolPath:         t.TempDir() + "/spool.jsonl",
		ActionJournalPath: t.TempDir() + "/actions.jsonl",
		NVIDIAObservation: NVIDIAObservationConfig{Enabled: true, PartitionTopology: nvidia.PartitionTopologyNone},
	}, driver, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if a.nvidia != nil {
		t.Fatal("an agent without runtime GPUs must not send NVIDIA reports")
	}
	gpus, err := driver.ListGPUs(context.Background())
	if err != nil || len(gpus) != 0 {
		t.Fatalf("ListGPUs = %v, %v; want none registered", gpus, err)
	}
}

func TestNVIDIAControllerProfileRejectsStaticDigestFallbackConfiguration(t *testing.T) {
	_, err := New(Config{
		NodeName:          "gpu-node-1",
		ControllerURL:     "http://controller.invalid",
		AllowInsecureHTTP: true,
		NVIDIAObservation: NVIDIAObservationConfig{
			Enabled:              true,
			ProfileDigest:        "sha256:local",
			UseControllerProfile: true,
		},
	}, &nvml.Fake{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("New() error = %v, want controller/static digest rejection", err)
	}
}

func TestNVIDIAAcceleratorReportRequiresRuntimeAttestation(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	snapshot := eligibleNVIDIAPreflight(clock.Now())
	a.nvidia = &nvidiaObservation{
		preflight:      staticNVIDIAPreflight{report: snapshot},
		driverVersion:  "550.54.15",
		runtimeVersion: "gpu-operator-v24.9.2",
		profileDigest:  "sha256:profile",
	}

	report, err := a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded {
		t.Fatalf("unattested report readiness = %q, want degraded; report=%+v", report.Readiness, report)
	}
	if !strings.Contains(strings.Join(report.ReadinessReasons, " | "), "not attested") {
		t.Fatalf("unattested report reasons = %v, want runtime-attestation denial", report.ReadinessReasons)
	}
	if report.TopologySafety != types.AcceleratorTopologyVerifiedUnpartitioned {
		t.Fatalf("report topology = %q, want verified-unpartitioned", report.TopologySafety)
	}
	if report.ProfileDigest != "sha256:profile" || len(report.Devices) != 1 {
		t.Fatalf("report lost profile or inventory: %+v", report)
	}
	if len(report.Capabilities) != 2 || report.Capabilities[1].Action != types.AcceleratorActionResetDevice {
		t.Fatalf("report capabilities = %+v, want mapped NVIDIA capabilities", report.Capabilities)
	}

	// A bounded local DCGM observation must agree with the controller/profile
	// value before an otherwise matching NVIDIA preflight can be ready.
	a.nvidia.runtimeProber = staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 1}
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("attested nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessReady {
		t.Fatalf("attested report readiness = %q, want ready; report=%+v", report.Readiness, report)
	}
	a.nvidia.runtimeProber = staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 2}
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("mismatched discovery nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded ||
		!strings.Contains(strings.Join(report.ReadinessReasons, " | "), "DCGM discovery found 2 GPUs") {
		t.Fatalf("mismatched discovery report = %+v, want degraded inventory mismatch", report)
	}
	// No dcgmi in the agent's container is said in words, which reads as no
	// DCGM client; it says nothing of DCGM elsewhere on the node. A startup
	// failure is distinct from both that and a failed request.
	_, missing := exec.Command("/nonexistent/dcgmi", "--version").Output()
	const marker = "dependency-marker-7f3a"
	var logs bytes.Buffer
	a.log = slog.New(slog.NewJSONHandler(&logs, nil))
	for _, tc := range []struct {
		err      error
		want     string
		noClient bool
	}{
		{fmt.Errorf("dcgmi --version: %w", missing), "DCGM is not available to the agent; device health is not checked", true},
		{fmt.Errorf("%w: %s", exec.Command("/bin/sh", "-c", "exit 127").Run(), marker), types.ReasonDCGMVersionClientNotStarted, false},
		{exec.Command("/bin/sh", "-c", "exit 126").Run(), types.ReasonDCGMVersionClientNotStarted, false},
		{exec.Command("/bin/sh", "-c", "exit 1").Run(), types.ReasonDCGMVersionProbeFailed, false},
		{&os.PathError{Op: "fork/exec", Path: "dcgmi", Err: os.ErrPermission}, types.ReasonDCGMVersionClientNotStarted, false},
		{errors.New("no host engine " + marker), types.ReasonDCGMVersionProbeFailed, false},
	} {
		logs.Reset()
		a.nvidia.runtimeProber = staticRuntimeVersionProber{err: tc.err}
		report, err = a.nvidiaAcceleratorReport(context.Background())
		if err != nil {
			t.Fatalf("failed DCGM probe nvidiaAcceleratorReport() error = %v", err)
		}
		if report.Readiness != types.AcceleratorReadinessDegraded || !slices.Contains(report.ReadinessReasons, tc.want) {
			t.Fatalf("failed DCGM probe report reasons = %q, want %q", report.ReadinessReasons, tc.want)
		}
		if strings.Contains(strings.Join(report.ReadinessReasons, " | "), marker) {
			t.Fatalf("failed DCGM probe report reasons = %q carry the probe's text", report.ReadinessReasons)
		}
		if got := types.NoDCGMClient(report.ReadinessReasons); got != tc.noClient {
			t.Fatalf("NoDCGMClient(%q) = %v, want %v", report.ReadinessReasons, got, tc.noClient)
		}
		if strings.Contains(tc.err.Error(), marker) && !strings.Contains(logs.String(), marker) {
			t.Fatalf("agent log = %s, want the probe's text", logs.String())
		}
	}
	a.nvidia.runtimeProber = failedDiscovery{staticRuntimeVersionProber{version: "gpu-operator-v24.9.2"}}
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil || !slices.Contains(report.ReadinessReasons, types.ReasonDCGMDiscoveryClientNotStarted) {
		t.Fatalf("discovery start failure = %v, %v", report.ReadinessReasons, err)
	}
	a.nvidia.runtimeProber = staticRuntimeVersionProber{version: "dcgm-9.9", gpus: 1}
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("mismatched attestation nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded ||
		!strings.Contains(strings.Join(report.ReadinessReasons, " | "), "does not match the controller profile") {
		t.Fatalf("mismatched attested report = %+v, want degraded profile mismatch", report)
	}

	// A healthy probe cannot fill in missing immutable profile metadata. It
	// remains a report, but is deliberately degraded rather than ready.
	a.nvidia.runtimeProber = nil
	a.nvidia.runtimeVersion = ""
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("missing-version nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded {
		t.Fatalf("missing runtime version readiness = %q, want degraded", report.Readiness)
	}
	if !strings.Contains(strings.Join(report.ReadinessReasons, " | "), "missing driver_version or runtime_version") {
		t.Fatalf("missing-version reasons = %v, want profile metadata reason", report.ReadinessReasons)
	}
}

// A preflight probe that failed is named in the report; its error, which
// can quote nvidia-smi's output, goes to the agent log only.
func TestNVIDIAAcceleratorReportLogsPreflightProbeErrors(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewJSONHandler(&logs, nil)))
	const output = "nvidia-smi-output-marker-41c9"
	snapshot := eligibleNVIDIAPreflight(clock.Now())
	snapshot.Readiness = nvidia.PreflightBlocked
	snapshot.Reasons = []string{types.AdapterReason("driver version probe failed")}
	snapshot.ProbeFailures = []nvidia.ProbeFailure{{Probe: "driver version", Err: "exit status 9 (output: " + output + ")"}}
	a.nvidia = &nvidiaObservation{
		preflight:      staticNVIDIAPreflight{report: snapshot},
		driverVersion:  "550.54.15",
		runtimeVersion: "gpu-operator-v24.9.2",
		profileDigest:  "sha256:profile",
	}

	report, err := a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("nvidiaAcceleratorReport() error = %v", err)
	}
	if !slices.Contains(report.ReadinessReasons, "driver version probe failed; the agent log has the cause") {
		t.Fatalf("report reasons = %q, want the failed probe named", report.ReadinessReasons)
	}
	if encoded, _ := json.Marshal(report); bytes.Contains(encoded, []byte(output)) {
		t.Fatalf("report %s carries the probe's output", encoded)
	}
	if !strings.Contains(logs.String(), `"level":"WARN","msg":"NVIDIA preflight probe failed","probe":"driver version"`) ||
		!strings.Contains(logs.String(), output) {
		t.Fatalf("agent log = %s, want the probe's error at warning", logs.String())
	}
}

func TestNVIDIAAcceleratorReportUsesObservedDriverVersionForRealRuntime(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	snapshot := eligibleNVIDIAPreflight(clock.Now())
	snapshot.Inventory.DriverVersion = "570.86.15"
	a.nvidia = &nvidiaObservation{
		preflight:                staticNVIDIAPreflight{report: snapshot},
		driverVersion:            "manual-fallback-must-not-win",
		runtimeVersion:           "gpu-operator-v24.9.2",
		useObservedDriverVersion: true,
	}
	report, err := a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.DriverVersion != "570.86.15" {
		t.Fatalf("reported driver version = %q, want observed version", report.DriverVersion)
	}

	snapshot.Inventory.DriverVersion = ""
	a.nvidia.preflight = staticNVIDIAPreflight{report: snapshot}
	report, err = a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded || report.DriverVersion != "" {
		t.Fatalf("missing observed driver = readiness %q version %q, want degraded with no fallback", report.Readiness, report.DriverVersion)
	}
}

func TestNVIDIAAcceleratorReportUnknownTopologyDoesNotDeclareReset(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	snapshot := eligibleNVIDIAPreflight(clock.Now())
	snapshot.Readiness = nvidia.PreflightObservedOnly
	snapshot.Topology = nvidia.PartitionTopologyUnknown
	snapshot.Capabilities = accelerator.CapabilitySet{{
		Action: accelerator.ActionVerifyHealth,
		Scopes: []accelerator.TargetScope{accelerator.ScopeNode, accelerator.ScopePhysicalDevice},
	}}
	snapshot.Reasons = []string{"physical-device reset unavailable: partition topology \"unknown\" is not explicitly unpartitioned"}
	a.nvidia = &nvidiaObservation{
		preflight:      staticNVIDIAPreflight{report: snapshot},
		driverVersion:  "550.54.15",
		runtimeVersion: "gpu-operator-v24.9.2",
	}

	report, err := a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("nvidiaAcceleratorReport() error = %v", err)
	}
	if report.Readiness != types.AcceleratorReadinessDegraded || report.TopologySafety != types.AcceleratorTopologyUnknown {
		t.Fatalf("unknown-topology report = %+v, want degraded unknown observation", report)
	}
	for _, capability := range report.Capabilities {
		if capability.Action == types.AcceleratorActionResetDevice {
			t.Fatalf("unknown topology reported reset capability: %+v", report.Capabilities)
		}
	}
}

func TestNVIDIAReportPostsDriverHealthWithoutDCGM(t *testing.T) {
	captured := &capturedPosts{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(types.AgentAcceleratorObservationProfile{Vendor: types.AcceleratorVendorNVIDIA, ProfileDigest: "sha256:" + strings.Repeat("b", 64), ProfileUID: "profile", ProfileGeneration: 1, RuntimeVersion: "gpu-operator-v24.9.2"})
			return
		}
		captured.handler(t)(w, r)
	}))
	defer server.Close()
	clock := &testClock{now: time.Now().UTC()}
	a := newTestAgent(t, server.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.driver = &nvml.SMI{}
	snapshot := eligibleNVIDIAPreflight(clock.Now())
	snapshot.Inventory.NodeName = a.cfg.NodeName
	snapshot.NodeHealth = accelerator.HealthReport{
		Target: accelerator.Target{NodeName: a.cfg.NodeName, Vendor: accelerator.VendorNVIDIA, Scope: accelerator.ScopeNode},
		Status: accelerator.HealthHealthy, CheckedAt: clock.Now(),
	}
	a.nvidia = &nvidiaObservation{useControllerProfile: true, preflight: staticNVIDIAPreflight{report: snapshot}}
	a.reportNVIDIA(context.Background())
	report, ok := captured.report(types.AcceleratorVendorNVIDIA)
	if !ok || report.Readiness != types.AcceleratorReadinessDegraded || len(report.Devices) != 1 ||
		report.Devices[0].DriverHealthyAt == nil || !report.Devices[0].DriverHealthyAt.Equal(snapshot.NodeHealth.CheckedAt) {
		t.Fatalf("posted inventory = %+v", report)
	}

	snapshot.Reasons = []string{"additional inventory fault"}
	a.nvidia.preflight = staticNVIDIAPreflight{report: snapshot}
	a.reportNVIDIA(context.Background())
	captured.mu.Lock()
	defer captured.mu.Unlock()
	if len(captured.reports) != 2 || captured.reports[1].Readiness != types.AcceleratorReadinessDegraded || captured.reports[1].Devices[0].DriverHealthyAt != nil {
		t.Fatalf("mixed degradation reports = %+v", captured.reports)
	}
}

// A cloud GPU that cannot be reset is observed-only, and the node health
// probe that passed through the real nvidia-smi still marks its devices. A
// probe that did not pass, or a driver that is not nvidia-smi, marks none.
func TestNVIDIAObservedOnlyReportCarriesDriverHealth(t *testing.T) {
	clock := &testClock{now: time.Now().UTC()}
	for _, tc := range []struct {
		name   string
		driver nvml.GPUDriver
		status accelerator.HealthStatus
		marked bool
	}{
		{"real nvidia-smi, healthy", &nvml.SMI{}, accelerator.HealthHealthy, true},
		{"real nvidia-smi, unhealthy", &nvml.SMI{}, accelerator.HealthUnhealthy, false},
		{"fake driver", &nvml.Fake{}, accelerator.HealthHealthy, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
			a.driver = tc.driver
			snapshot := eligibleNVIDIAPreflight(clock.Now())
			snapshot.Readiness = nvidia.PreflightObservedOnly
			snapshot.Inventory.NodeName = a.cfg.NodeName
			snapshot.Reasons = []string{"physical-device reset unavailable: GPU 0 cannot be reset: the kernel exposes no PCI reset for device 0000:00:1e.0; without it the agent cannot reset this GPU and does not declare the reset capability"}
			snapshot.NodeHealth = accelerator.HealthReport{
				Target: accelerator.Target{NodeName: a.cfg.NodeName, Vendor: accelerator.VendorNVIDIA, Scope: accelerator.ScopeNode},
				Status: tc.status, CheckedAt: clock.Now(),
			}
			a.nvidia = &nvidiaObservation{preflight: staticNVIDIAPreflight{report: snapshot}, useObservedDriverVersion: true}
			report, err := a.nvidiaAcceleratorReport(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if report.Readiness != types.AcceleratorReadinessDegraded || len(report.Devices) != 1 {
				t.Fatalf("report = %+v, want one degraded device", report)
			}
			if at := report.Devices[0].DriverHealthyAt; (at != nil) != tc.marked || at != nil && !at.Equal(snapshot.NodeHealth.CheckedAt) {
				t.Fatalf("driver healthy at = %v, want marked %v at the probe", at, tc.marked)
			}
		})
	}
}

func TestNVIDIAReportPostFailureRetriesWithoutChangingReadiness(t *testing.T) {
	var reportPosts atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == types.AgentAcceleratorReportPath {
			var report types.AgentAcceleratorReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Errorf("decode report: %v", err)
			} else if report.BootID != "test-current-boot" {
				t.Errorf("report BootID = %q, want current boot", report.BootID)
			}
			reportPosts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.bootIDOnce.Do(func() {})
	a.bootID = "test-current-boot"
	a.nvidia = &nvidiaObservation{
		preflight:      staticNVIDIAPreflight{report: eligibleNVIDIAPreflight(clock.Now())},
		driverVersion:  "550.54.15",
		runtimeVersion: "gpu-operator-v24.9.2",
	}
	a.recordRegistrationAcknowledgment()
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusOK {
		t.Fatalf("ready before report failure = %d, want %d", got, http.StatusOK)
	}

	a.reportNVIDIA(context.Background())
	a.reportNVIDIA(context.Background())
	if got := reportPosts.Load(); got != 2 {
		t.Fatalf("NVIDIA report post attempts = %d, want retry on each call", got)
	}
	if got := probe(t, a.healthHandler(), "/readyz").Code; got != http.StatusOK {
		t.Fatalf("report failure changed readiness to %d, want %d", got, http.StatusOK)
	}
}

func TestNVIDIAControllerProfileBindingDoesNotFallBackToStaticDigest(t *testing.T) {
	var profileLookups atomic.Int32
	var reportPosts atomic.Int32
	var publishProfile atomic.Bool
	var posted types.AgentAcceleratorReport
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == types.AgentAcceleratorProfilePath:
			profileLookups.Add(1)
			if r.URL.Query().Get("vendor") != string(types.AcceleratorVendorNVIDIA) {
				http.Error(w, "wrong vendor", http.StatusBadRequest)
				return
			}
			if !publishProfile.Load() {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(types.AgentAcceleratorObservationProfile{
				Vendor:            types.AcceleratorVendorNVIDIA,
				ProfileDigest:     "sha256:" + strings.Repeat("b", 64),
				ProfileUID:        "controller-profile-uid",
				ProfileGeneration: 3,
				RuntimeVersion:    "gpu-operator-v24.9.2",
			})
		case r.Method == http.MethodPost && r.URL.Path == types.AgentAcceleratorReportPath:
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reportPosts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.nvidia = &nvidiaObservation{
		preflight:            staticNVIDIAPreflight{report: eligibleNVIDIAPreflight(clock.Now())},
		driverVersion:        "550.54.15",
		runtimeVersion:       "gpu-operator-v24.9.2",
		profileDigest:        "sha256:unsafe-static-fallback",
		useControllerProfile: true,
	}

	// No selected profile must not produce a report carrying the local digest.
	a.reportNVIDIA(context.Background())
	if got := reportPosts.Load(); got != 0 {
		t.Fatalf("report posts without selected profile = %d, want 0", got)
	}
	publishProfile.Store(true)
	a.reportNVIDIA(context.Background())
	if got := profileLookups.Load(); got != 2 {
		t.Fatalf("profile lookups = %d, want 2 heartbeat attempts", got)
	}
	if got := reportPosts.Load(); got != 1 {
		t.Fatalf("report posts with selected profile = %d, want 1", got)
	}
	if posted.ProfileDigest != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("posted profile digest = %q, want controller-selected digest", posted.ProfileDigest)
	}
	if posted.ProfileUID != "controller-profile-uid" || posted.ProfileGeneration != 3 {
		t.Fatalf("posted profile identity = %q/%d, want controller-profile-uid/3", posted.ProfileUID, posted.ProfileGeneration)
	}
}

func eligibleNVIDIAPreflight(observedAt time.Time) nvidia.PreflightReport {
	return nvidia.PreflightReport{
		Readiness: nvidia.PreflightEligible,
		Topology:  nvidia.PartitionTopologyNone,
		Inventory: accelerator.Inventory{
			NodeName:       "gpu-node-1",
			Vendor:         accelerator.VendorNVIDIA,
			DriverVersion:  "550.54.15",
			RuntimeVersion: "gpu-operator-v24.9.2",
			ObservedAt:     observedAt,
			Devices: []accelerator.Device{{
				ID:     "GPU-0001",
				Kind:   accelerator.DevicePhysical,
				Family: accelerator.FamilyGPU,
				Model:  "NVIDIA H100",
				Attributes: map[string]string{
					"nvidia.com/gpu-index": "0",
				},
			}},
		},
		Capabilities: accelerator.CapabilitySet{
			{
				Action: accelerator.ActionVerifyHealth,
				Scopes: []accelerator.TargetScope{accelerator.ScopeNode, accelerator.ScopePhysicalDevice},
			},
			{
				Action: accelerator.ActionResetDevice,
				Scopes: []accelerator.TargetScope{accelerator.ScopePhysicalDevice},
			},
		},
	}
}

// Destructive actions can never be armed against the fake driver: the fake
// reports success for ResetGPU, which would turn missing tooling into a
// silent lie about hardware state.
func TestNewRefusesDestructiveActionsWithFakeDriver(t *testing.T) {
	cfg := Config{
		NodeName:                 "gpu-node-1",
		ControllerURL:            "http://controller.invalid",
		AllowInsecureHTTP:        true,
		SpoolPath:                t.TempDir() + "/spool.jsonl",
		ActionJournalPath:        t.TempDir() + "/actions.jsonl",
		EnableDestructiveActions: true,
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := New(cfg, &nvml.Fake{}, log); err == nil ||
		!strings.Contains(err.Error(), "destructive actions require the real nvidia-smi driver") {
		t.Fatalf("New() error = %v, want fake-driver refusal", err)
	}

	// The same config with the real SMI driver type constructs successfully
	// (the binary path is never executed at construction time).
	a, err := New(cfg, nvml.NewSMI("/nonexistent/nvidia-smi"), log)
	if err != nil {
		t.Fatalf("New() with real driver type error = %v", err)
	}
	defer func() { _ = releaseActionJournalLock(a.journalLock) }()
}

// An agent that finds nvidia-smi but cannot read the GPUs with it stops before
// it registers, with ErrDriverInitialization: the error for which an agent
// that requires the real driver exits with inventory.ExitDriverUnavailable.
func TestRunStopsWhenNvidiaSMICannotReadTheGPUs(t *testing.T) {
	var requests atomic.Int32
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()
	smi := filepath.Join(t.TempDir(), "nvidia-smi")
	if err := os.WriteFile(smi, []byte("#!/bin/sh\necho 'driver not loaded' >&2\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{
		NodeName: "gpu-node-1", ControllerURL: controller.URL, AllowInsecureHTTP: true,
		SpoolPath: t.TempDir() + "/spool.jsonl", ActionJournalPath: t.TempDir() + "/actions.jsonl",
		HealthListenAddress: "127.0.0.1:0",
	}, nvml.NewSMI(smi), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = releaseActionJournalLock(a.journalLock) }()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := a.Run(ctx); !errors.Is(err, ErrDriverInitialization) {
		t.Fatalf("Run() = %v, want %v", err, ErrDriverInitialization)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("the agent sent %d requests to the controller, want none", n)
	}
}

// A response carrying the explicit rejection marker is a permanent semantic
// verdict on the payload: the event must be dropped (never spooled), the
// handler must still report handled so the kmsg cursor advances past it, and
// the dedup set must NOT remember it — the sibling source's acceptable
// representation of the same fault has to stay deliverable.
func TestRejectedEventIsDroppedNotSpooledAndDoesNotSilenceTheSiblingSource(t *testing.T) {
	var accepted []types.AgentEvent
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/events" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var ev types.AgentEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		if ev.XID != 0 && ev.Fault != nil {
			w.Header().Set(types.AgentEventRejectedHeader, "conflicting-identity")
			http.Error(w, "conflicting identity", http.StatusBadRequest)
			return
		}
		accepted = append(accepted, ev)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer controller.Close()
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()

	poison := types.AgentEvent{
		Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 48,
		Fault:     &types.FaultSignal{Vendor: "nvidia", Source: "kmsg", Code: "ecc-dbe"},
		Timestamp: clock.Now(),
	}
	if handled := a.handleDetection(ctx, poison, "kmsg"); !handled {
		t.Fatal("a permanently rejected event must count as handled so the cursor advances")
	}
	if got := a.spool.Len(); got != 0 {
		t.Fatalf("spool depth = %d, want 0 — poison must never be spooled", got)
	}

	// The sibling source's valid encoding of the same fault must go through:
	// the rejected copy must not have entered the dedup set.
	sibling := types.AgentEvent{
		Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test",
		Fault:     &types.FaultSignal{Vendor: "nvidia", Source: "nvidia-smi", Code: "ecc-dbe"},
		Timestamp: clock.Now(),
	}
	if handled := a.handleDetection(ctx, sibling, "gpuhealth"); !handled {
		t.Fatal("the sibling source's valid event must be delivered")
	}
	if len(accepted) != 1 || accepted[0].Fault == nil || accepted[0].XID != 0 {
		t.Fatalf("controller accepted %+v, want exactly the sibling's valid event", accepted)
	}
}

// A bare 400 without the rejection marker is NOT poison — an older controller
// 400s every event from a newer agent during a rolling upgrade, and dropping
// then would turn a skew window into permanent detection loss. The event must
// spool and survive for replay.
func TestBare400WithoutMarkerStillSpools(t *testing.T) {
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" {
			http.Error(w, "unknown field", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ev := types.AgentEvent{Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 79, Timestamp: clock.Now()}
	if handled := a.handleDetection(context.Background(), ev, "kmsg"); !handled {
		t.Fatal("a spooled event counts as durably handled")
	}
	if got := a.spool.Len(); got != 1 {
		t.Fatalf("spool depth = %d, want 1 — a markerless 400 must keep the event for replay", got)
	}
}

// Spool replay is strictly head-of-line: a marked-rejected event must be
// dropped mid-drain so the valid events behind it still get delivered.
func TestSpoolReplayDropsRejectedEventAndKeepsDraining(t *testing.T) {
	var mu sync.Mutex
	var accepted []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/events" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var ev types.AgentEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		if ev.XID != 0 && ev.Fault != nil {
			w.Header().Set(types.AgentEventRejectedHeader, "conflicting-identity")
			http.Error(w, "conflicting identity", http.StatusBadRequest)
			return
		}
		mu.Lock()
		accepted = append(accepted, ev.EventID)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer controller.Close()
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Head of the spool: a poison event; behind it: a valid one.
	if err := a.spool.Append(types.AgentEvent{
		EventID: "ev-poison", Node: "gpu-node-1", XID: 48,
		Fault:     &types.FaultSignal{Vendor: "nvidia", Source: "kmsg", Code: "ecc-dbe"},
		Timestamp: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.spool.Append(types.AgentEvent{
		EventID: "ev-valid", Node: "gpu-node-1", XID: 79, Timestamp: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	a.flushSpool(context.Background())

	if got := a.spool.Len(); got != 0 {
		t.Fatalf("spool depth after flush = %d, want 0 — the poison head must not block the drain", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(accepted) != 1 || accepted[0] != "ev-valid" {
		t.Fatalf("delivered = %v, want exactly ev-valid", accepted)
	}
}

// Round-7 item C, the rolling-upgrade case: against a controller that serves
// only the v1 capability, a new agent must fall back to the v1 route and OMIT
// destructive_armed entirely — the old controller strict-decodes and would
// 400 the extended payload, turning an upgrade skew into registration loss.
func TestRegistrationFallsBackToV1OmittingArming(t *testing.T) {
	var v1Payload map[string]any
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == types.AgentRegistrationPath:
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, types.AgentRegistrationProtocol+"\n")
		case r.Method == http.MethodPost && r.URL.Path == types.AgentRegistrationPath:
			if err := json.NewDecoder(r.Body).Decode(&v1Payload); err != nil {
				t.Errorf("decode v1 registration: %v", err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			// An OLD controller: no v2 route at all.
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.cfg.EnableDestructiveActions = true // an ARMED agent must still omit the field on v1
	if err := a.register(context.Background()); err != nil {
		t.Fatalf("register() against a v1-only controller = %v", err)
	}
	if _, present := v1Payload["destructive_armed"]; present {
		t.Fatal("the v1 payload must not carry destructive_armed — an old controller strict-decodes and would reject it")
	}
}

// pendingController refuses the first pending requests as the controller
// refuses an agent whose Pod it does not see running yet, marked or, with
// marked false, as an older controller does, and then serves registration. It
// records the requests it gets.
func pendingController(t *testing.T, pending int, marked bool) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		refuse := pending > 0
		if refuse {
			pending--
		}
		mu.Unlock()
		if refuse {
			if marked {
				w.Header().Set(types.AgentPodPendingHeader, "true")
			}
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		if serveRegistrationCapability(w, r) {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(controller.Close)
	return controller, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

// A new agent asks within moments of starting. While the controller refuses it
// because it does not see the agent's Pod running yet, the agent registers
// again soon, and does not ask the v1 route meanwhile.
func TestStartRegistrationRetriesWhileThePodIsPending(t *testing.T) {
	controller, requests := pendingController(t, 2, true)
	clock := &testClock{now: time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)}
	a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.startRetry = time.Millisecond

	if err := a.registerAtStart(context.Background()); err != nil {
		t.Fatalf("registerAtStart() error = %v", err)
	}
	probe := http.MethodGet + " " + types.AgentRegistrationV2Path
	want := []string{probe, probe, probe, http.MethodPost + " " + types.AgentRegistrationV2Path}
	if got := requests(); !slices.Equal(got, want) {
		t.Fatalf("requests = %q, want %q", got, want)
	}
}

// The agent registers again soon only on that refusal and only so many times:
// after a refusal without the marker, as from an older controller, and once
// the retries are spent, it leaves the next try to the registration interval.
func TestStartRegistrationRetriesOnlyThePendingRefusal(t *testing.T) {
	for _, tt := range []struct {
		name         string
		marked       bool
		wantRequests int
		wantPending  bool
	}{
		{name: "older controller", marked: false, wantRequests: 2},
		{name: "retries spent", marked: true, wantRequests: 1 + startRegistrationRetries, wantPending: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, requests := pendingController(t, 100, tt.marked)
			clock := &testClock{now: time.Date(2026, 11, 27, 1, 2, 3, 0, time.UTC)}
			a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
			a.startRetry = time.Millisecond

			err := a.registerAtStart(context.Background())
			if err == nil || errors.Is(err, errPodPending) != tt.wantPending {
				t.Fatalf("registerAtStart() error = %v, want a refusal that is errPodPending: %v", err, tt.wantPending)
			}
			if got := len(requests()); got != tt.wantRequests {
				t.Fatalf("requests = %q, want %d", requests(), tt.wantRequests)
			}
		})
	}
}

// fakeSMIBinary writes a stub nvidia-smi that answers the query-gpu CSV, so
// tests can construct a REAL nvml.SMI driver (required for arming) without
// hardware.
func fakeSMIBinary(t *testing.T) string {
	t.Helper()
	path := t.TempDir() + "/nvidia-smi"
	script := "#!/bin/sh\necho '0, GPU-test, Tesla T4, 00000000:00:1E.0'\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// Round-8 (N4 retirement): arming is controller-served. The agent boots
// unarmed, adopts the v2 registration response's arming answer each tick,
// disarms when the answer flips, refuses to arm on a non-real driver, and a
// static --enable-destructive-actions pins it regardless of answers.
func TestAgentAdoptsControllerServedArming(t *testing.T) {
	var mu sync.Mutex
	serve := types.AgentArmingUnarmed
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveRegistrationCapability(w, r) {
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == types.AgentRegistrationV2Path {
			mu.Lock()
			w.Header().Set(types.AgentArmingHeader, string(serve))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()
	clock := &testClock{now: time.Date(2026, 8, 4, 1, 2, 3, 0, time.UTC)}

	t.Run("real driver arms and disarms with the answer", func(t *testing.T) {
		a, err := New(Config{
			NodeName: "gpu-node-1", ControllerURL: controller.URL, AllowInsecureHTTP: true,
			SpoolPath: t.TempDir() + "/spool.jsonl", ActionJournalPath: t.TempDir() + "/actions.jsonl",
			HealthListenAddress: "127.0.0.1:0", RegistrationInterval: 10 * time.Second,
			RegistrationStaleAfter: 30 * time.Second,
		}, nvml.NewSMI(fakeSMIBinary(t)), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		a.now = clock.Now
		if a.armed.Load() {
			t.Fatal("the agent must boot unarmed")
		}
		mu.Lock()
		serve = types.AgentArmingArmed
		mu.Unlock()
		if err := a.register(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !a.armed.Load() {
			t.Fatal("the agent must adopt the served armed answer")
		}
		mu.Lock()
		serve = types.AgentArmingUnarmed
		mu.Unlock()
		if err := a.register(context.Background()); err != nil {
			t.Fatal(err)
		}
		if a.armed.Load() {
			t.Fatal("the agent must DISARM when the served answer flips")
		}
	})
	t.Run("fake driver never arms from an answer and says so once", func(t *testing.T) {
		var logs bytes.Buffer
		a := newTestAgent(t, controller.URL, clock, slog.New(slog.NewJSONHandler(&logs, nil)))
		answer := func(arming types.AgentArming, times int) {
			t.Helper()
			mu.Lock()
			serve = arming
			mu.Unlock()
			for range times {
				if err := a.register(context.Background()); err != nil {
					t.Fatal(err)
				}
				if a.armed.Load() {
					t.Fatal("a non-real driver must never be armed, whatever the controller serves")
				}
			}
		}
		said := func() int {
			return strings.Count(logs.String(), `"level":"INFO","msg":"controller served an armed answer but this agent runs a non-real GPU driver; staying unarmed"`)
		}
		answer(types.AgentArmingArmed, 3)
		if got := said(); got != 1 {
			t.Fatalf("refusal logged %d times after three armed answers, want once; logs: %s", got, logs.String())
		}
		answer(types.AgentArmingUnarmed, 1)
		answer(types.AgentArmingArmed, 2)
		if got := said(); got != 2 {
			t.Fatalf("refusal logged %d times in all, want twice: once more after the answer went from unarmed to armed; logs: %s", got, logs.String())
		}
		if strings.Contains(logs.String(), `"level":"ERROR"`) {
			t.Fatalf("a non-real driver logged an error: %s", logs.String())
		}
	})
	t.Run("agent without an NVIDIA GPU never arms from an answer and says so once", func(t *testing.T) {
		var logs bytes.Buffer
		a, err := New(Config{
			NodeName: "cpu-node-1", ControllerURL: controller.URL, AllowInsecureHTTP: true,
			SpoolPath: t.TempDir() + "/spool.jsonl", ActionJournalPath: t.TempDir() + "/actions.jsonl",
			HealthListenAddress: "127.0.0.1:0", RegistrationInterval: 10 * time.Second,
			RegistrationStaleAfter: 30 * time.Second, NodeLevelActions: true,
		}, nvml.NoGPU{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		a.now = clock.Now
		answer := func(arming types.AgentArming, times int) {
			t.Helper()
			mu.Lock()
			serve = arming
			mu.Unlock()
			for range times {
				if err := a.register(context.Background()); err != nil {
					t.Fatal(err)
				}
				if a.armed.Load() {
					t.Fatal("an agent without an NVIDIA GPU must never be armed, whatever the controller serves")
				}
			}
		}
		said := func() int {
			return strings.Count(logs.String(), `"level":"INFO","msg":"this node is selected for destructive actions (spec.safety.destructiveExecution.nodeSelector), but the agent found no NVIDIA GPU on it, so it stays unarmed.`)
		}
		answer(types.AgentArmingArmed, 3)
		if got := said(); got != 1 {
			t.Fatalf("said %d times after three armed answers that it stays unarmed, want once; logs: %s", got, logs.String())
		}
		answer(types.AgentArmingUnarmed, 1)
		answer(types.AgentArmingArmed, 2)
		if got := said(); got != 2 {
			t.Fatalf("said %d times in all, want twice: once more after the answer went from unarmed to armed; logs: %s", got, logs.String())
		}
		if strings.Contains(logs.String(), `"level":"ERROR"`) {
			t.Fatalf("an agent without an NVIDIA GPU logged an error: %s", logs.String())
		}
	})
	t.Run("static flag pins armed regardless of answers", func(t *testing.T) {
		a, err := New(Config{
			NodeName: "gpu-node-1", ControllerURL: controller.URL, AllowInsecureHTTP: true,
			SpoolPath: t.TempDir() + "/spool.jsonl", ActionJournalPath: t.TempDir() + "/actions.jsonl",
			HealthListenAddress: "127.0.0.1:0", RegistrationInterval: 10 * time.Second,
			RegistrationStaleAfter:   30 * time.Second,
			EnableDestructiveActions: true,
		}, nvml.NewSMI(fakeSMIBinary(t)), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		a.now = clock.Now
		mu.Lock()
		serve = types.AgentArmingUnarmed
		mu.Unlock()
		if err := a.register(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !a.armed.Load() {
			t.Fatal("an explicitly flagged agent must stay pinned armed")
		}
	})
}

func TestSignalSourceReportRetriesWithCurrentAvailability(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != types.AgentSignalSourcesPath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var rows []types.AgentSignalSource
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil {
			t.Error(err)
		}
		first := posts.Add(1) == 1
		found := false
		for _, row := range rows {
			if row.Source == "amd-kmsg" && row.Class == types.ClassPCIe {
				found = true
				if row.Node == "" || row.ReadAt.IsZero() || row.Available == first || (row.Reason == "kernel-log-unavailable") != first ||
					(row.Via == "kmsg") == first {
					t.Errorf("unexpected source observation %+v", row)
				}
			}
		}
		if !found {
			t.Error("missing AMD PCIe source")
		}
		if first {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	a := newTestAgent(t, server.URL, &testClock{now: time.Now()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	reportKernelSource(false, "kernel-log-unavailable", "kmsg")
	a.reportSignalSources(context.Background())
	reportKernelSource(true, "kernel-log-unavailable", "kmsg")
	a.reportSignalSources(context.Background())
	if posts.Load() != 2 {
		t.Fatalf("got %d posts", posts.Load())
	}
}

// A DCGM endpoint is read only through a DCGM client. Without one the agent
// polls no DCGM field, so its signal-source report must not list nvidia-dcgm
// as a source with an unread XID field; it says so in a start-up warning
// instead. With a client the rows stay until a poll reads the field.
func TestSignalSourceReportDCGMClient(t *testing.T) {
	cases := []struct {
		name       string
		client     bool
		wantRows   bool
		wantWarned bool
	}{
		{name: "endpoint without client", client: false, wantRows: false, wantWarned: true},
		{name: "endpoint with client", client: true, wantRows: true, wantWarned: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reported []types.AgentSignalSource
			controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == types.AgentSignalSourcesPath {
					if err := json.NewDecoder(r.Body).Decode(&reported); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer controller.Close()
			dcgmi := filepath.Join(t.TempDir(), "dcgmi")
			if tc.client {
				if err := os.WriteFile(dcgmi, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var logged bytes.Buffer
			a, err := New(Config{
				NodeName: "gpu-node-1", ControllerURL: controller.URL, AllowInsecureHTTP: true,
				SpoolPath: t.TempDir() + "/spool.jsonl", ActionJournalPath: t.TempDir() + "/actions.jsonl",
				HealthListenAddress: "127.0.0.1:0",
				NVIDIAObservation: NVIDIAObservationConfig{
					DCGMPath:     dcgmi,
					DCGMEndpoint: "127.0.0.1:5555",
				},
			}, nvml.NewSMI(fakeSMIBinary(t)), slog.New(slog.NewTextHandler(&logged, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = releaseActionJournalLock(a.journalLock) }()
			if a.health == nil || (a.health.DCGMPath != "") != tc.client {
				t.Fatalf("want a health source with DCGM client %v, got %+v", tc.client, a.health)
			}
			warned := strings.Contains(logged.String(), "level=WARN") && strings.Contains(logged.String(), "no DCGM client found")
			if warned != tc.wantWarned {
				t.Errorf("start-up warning logged = %v, want %v; log:\n%s", warned, tc.wantWarned, logged.String())
			}
			// What Run marks before its first poll, with a readable kernel log.
			metrics.SetXIDSourceUnavailable("nvidia-dcgm", "xid-field-unavailable", 1)
			metrics.SetXIDSourceVia("nvidia-kmsg", "kernel-log-unavailable", "kmsg", 0)
			a.reportSignalSources(t.Context())
			if len(reported) == 0 {
				t.Fatal("no signal-source report")
			}
			rows := 0
			for _, row := range reported {
				if row.Source == "nvidia-dcgm" {
					rows++
					if row.Available || row.Reason != "xid-field-unavailable" {
						t.Errorf("nvidia-dcgm %s: available=%v reason %q", row.Class, row.Available, row.Reason)
					}
				}
			}
			if got := rows > 0; got != tc.wantRows {
				t.Errorf("reported %d nvidia-dcgm row(s), want rows %v", rows, tc.wantRows)
			}
			if tc.wantRows && rows != 9 {
				t.Errorf("reported %d nvidia-dcgm rows, want one per XID class (9)", rows)
			}
		})
	}
}

// An inventory attribute reaches the report copied rather than shared, and
// the report still validates.
func TestReportDevicesCarriesPersistenceMode(t *testing.T) {
	inventory := eligibleNVIDIAPreflight(time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)).Inventory
	inventory.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] = types.PersistenceModeDisabled
	devices, err := reportDevices(inventory.Devices)
	if err != nil {
		t.Fatalf("reportDevices() error = %v", err)
	}
	if got := devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode]; got != types.PersistenceModeDisabled {
		t.Fatalf("reported persistence mode = %q, want %q", got, types.PersistenceModeDisabled)
	}
	inventory.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] = types.PersistenceModeEnabled
	if got := devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode]; got != types.PersistenceModeDisabled {
		t.Fatalf("report shares the adapter's attribute map: %q", got)
	}
}

// The prober the agent builds must keep the persistence mode reader, or
// every report silently loses the mode.
var _ persistenceModeReader = (*dcgm.Prober)(nil)

// persistenceRuntimeProber is a runtime prober that also reads persistence
// modes, for DCGM GPU ID 0 as GPU-0001 unless ids says otherwise.
type persistenceRuntimeProber struct {
	staticRuntimeVersionProber
	modes map[string]bool
	err   error
	ids   map[int]string
	calls *[]string
}

func (p persistenceRuntimeProber) GPUCount(context.Context) (int, error) {
	panic("GPUCount called on a prober that discovers GPU IDs")
}

func (p persistenceRuntimeProber) DiscoverGPUs(ctx context.Context) (int, map[int]string, error) {
	p.record("discovery")
	ids := p.ids
	if ids == nil {
		ids = map[int]string{0: "GPU-0001"}
	}
	return p.gpus, ids, p.err
}

func (p persistenceRuntimeProber) PersistenceModes(_ context.Context, ids map[int]string) (map[string]bool, error) {
	p.record("dmon")
	modes := map[string]bool{}
	for uuid, enabled := range p.modes {
		for _, known := range ids {
			if known == uuid {
				modes[uuid] = enabled
			}
		}
	}
	return modes, p.err
}

func (p persistenceRuntimeProber) record(call string) {
	if p.calls != nil {
		*p.calls = append(*p.calls, call)
	}
}

// The persistence mode on the wire is DCGM's, and only from an engine whose
// GPUs are the inventory's. Where nvidia-persistenced keeps the mode on,
// nvidia-smi in the agent's container can say off; an attribute that reached
// the inventory any other way is not reported.
func TestNVIDIAReportTakesPersistenceModeFromDCGM(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	attested := staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 1}
	for _, tc := range []struct {
		name   string
		prober runtimeVersionProber
		want   string
	}{
		{"DCGM says enabled", persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": true}}, types.PersistenceModeEnabled},
		{"DCGM says disabled", persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}}, types.PersistenceModeDisabled},
		{"DCGM read no mode for the GPU", persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-other": false}}, ""},
		{"the read failed", failingPersistenceRead{persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}}}, ""},
		{"the read timed out", timedOutPersistenceRead{persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}}}, ""},
		{"discovery maps another UUID to the ID", persistenceRuntimeProber{staticRuntimeVersionProber: attested, modes: map[string]bool{"GPU-0001": false}, ids: map[int]string{0: "GPU-other"}}, ""},
		{"discovery found other GPUs", persistenceRuntimeProber{staticRuntimeVersionProber: staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 2}, modes: map[string]bool{"GPU-0001": false}}, ""},
		{"DCGM did not answer", persistenceRuntimeProber{staticRuntimeVersionProber: staticRuntimeVersionProber{err: errors.New("no host engine")}, modes: map[string]bool{"GPU-0001": false}}, ""},
		{"a prober without the reader", attested, ""},
		{"no prober", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := eligibleNVIDIAPreflight(clock.Now())
			snapshot.Inventory.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] = types.PersistenceModeDisabled
			a.nvidia = &nvidiaObservation{
				preflight:      staticNVIDIAPreflight{report: snapshot},
				runtimeProber:  tc.prober,
				driverVersion:  "550.54.15",
				runtimeVersion: "gpu-operator-v24.9.2",
				profileDigest:  "sha256:profile",
			}
			report, err := a.nvidiaAcceleratorReport(context.Background())
			if err != nil {
				t.Fatalf("nvidiaAcceleratorReport() error = %v", err)
			}
			mode, present := report.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode]
			if mode != tc.want || present != (tc.want != "") {
				t.Fatalf("reported persistence mode = %q (present %v), want %q", mode, present, tc.want)
			}
			if report.Devices[0].Attributes[types.DeviceAttributeNVIDIAGPUIndex] != "0" {
				t.Fatalf("report lost the GPU index: %+v", report.Devices[0].Attributes)
			}
		})
	}
}

// failingPersistenceRead discovers GPUs and fails to read their modes.
type failingPersistenceRead struct{ persistenceRuntimeProber }

func (p failingPersistenceRead) PersistenceModes(context.Context, map[int]string) (map[string]bool, error) {
	return map[string]bool{"GPU-0001": false}, errors.New("dcgmi dmon -e 66: exit status 255 (output: Error: unable to connect to host engine)")
}

// timedOutPersistenceRead discovers GPUs and its mode read ends at its own
// bound, as a dcgmi dmon that hangs does.
type timedOutPersistenceRead struct{ persistenceRuntimeProber }

func (p timedOutPersistenceRead) PersistenceModes(context.Context, map[int]string) (map[string]bool, error) {
	return nil, fmt.Errorf("dcgmi dmon -e 66: %w", context.DeadlineExceeded)
}

// One discovery per report serves both the GPU count and the persistence
// mode, and a mode reading is reused for persistenceModeReadEvery: dmon
// takes seconds and the mode seldom changes. It is read again when the
// interval ends, when discovery maps other GPU IDs, and after a report that
// DCGM did not attest. A failed read is logged without DCGM's error text.
func TestNVIDIAReportReusesThePersistenceModeReading(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)}
	var logs bytes.Buffer
	a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(&logs, nil)))
	var calls []string
	prober := persistenceRuntimeProber{
		staticRuntimeVersionProber: staticRuntimeVersionProber{version: "gpu-operator-v24.9.2", gpus: 1},
		modes:                      map[string]bool{"GPU-0001": false},
		calls:                      &calls,
	}
	a.nvidia = &nvidiaObservation{
		preflight:      staticNVIDIAPreflight{report: eligibleNVIDIAPreflight(clock.Now())},
		runtimeProber:  prober,
		driverVersion:  "550.54.15",
		runtimeVersion: "gpu-operator-v24.9.2",
		profileDigest:  "sha256:profile",
	}
	report := func(step string, wantMode string, wantCalls ...string) {
		t.Helper()
		calls = nil
		got, err := a.nvidiaAcceleratorReport(context.Background())
		if err != nil {
			t.Fatalf("%s: nvidiaAcceleratorReport() error = %v", step, err)
		}
		if mode := got.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode]; mode != wantMode {
			t.Fatalf("%s: persistence mode = %q, want %q", step, mode, wantMode)
		}
		if !slices.Equal(calls, wantCalls) {
			t.Fatalf("%s: DCGM calls = %q, want %q", step, calls, wantCalls)
		}
	}
	report("first report", types.PersistenceModeDisabled, "discovery", "dmon")
	prober.modes = map[string]bool{"GPU-0001": true}
	a.nvidia.runtimeProber = prober
	clock.Advance(persistenceModeReadEvery - time.Second)
	report("within the interval", types.PersistenceModeDisabled, "discovery")
	clock.Advance(time.Second)
	report("interval ended", types.PersistenceModeEnabled, "discovery", "dmon")

	prober.ids = map[int]string{1: "GPU-0001"}
	a.nvidia.runtimeProber = prober
	report("other GPU IDs", types.PersistenceModeEnabled, "discovery", "dmon")

	a.nvidia.runtimeProber = persistenceRuntimeProber{staticRuntimeVersionProber: staticRuntimeVersionProber{err: errors.New("no host engine")}, calls: &calls}
	report("DCGM did not answer", "")
	prober.modes = map[string]bool{"GPU-0001": false}
	a.nvidia.runtimeProber = prober
	report("first attested report after", types.PersistenceModeDisabled, "discovery", "dmon")

	clock.Advance(persistenceModeReadEvery)
	a.nvidia.runtimeProber = failingPersistenceRead{prober}
	calls = nil
	logs.Reset()
	got, err := a.nvidiaAcceleratorReport(context.Background())
	if err != nil {
		t.Fatalf("failed read: nvidiaAcceleratorReport() error = %v", err)
	}
	if mode, present := got.Devices[0].Attributes[types.DeviceAttributeNVIDIAPersistenceMode]; present {
		t.Fatalf("failed read: persistence mode = %q, want none", mode)
	}
	if !strings.Contains(logs.String(), "DCGM persistence mode probe failed") || strings.Contains(logs.String(), "unable to connect") {
		t.Fatalf("failed read logged %q; want the fixed line without DCGM's error text", logs.String())
	}
	a.nvidia.runtimeProber = prober
	report("failed read is reused too", "", "discovery")
}

type failedDiscovery struct{ staticRuntimeVersionProber }

func (failedDiscovery) GPUCount(context.Context) (int, error) {
	return 0, &os.PathError{Op: "fork/exec", Path: "dcgmi", Err: os.ErrPermission}
}

func TestDCGMMissingInterpreter(t *testing.T) {
	client := t.TempDir() + "/dcgmi"
	if err := os.WriteFile(client, []byte("#!/nonexistent/loader\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(client).Run(); !dcgmClientStartFailed(err) {
		t.Fatalf("existing client with absent interpreter: %v", err)
	}
}
