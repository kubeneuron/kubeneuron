// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A controller that stops closes its store while its HTTP server may still
// answer. Nobody gets a success for something the store did not take: the
// sender keeps it, or the person sees the error.
func TestNothingIsAcknowledgedOnceTheStoreIsClosed(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1})
	if err := gate.RestoreAndPersist(ctx, st, log); err != nil {
		t.Fatal(err)
	}
	c := New(st, st, nil, gate, nil, nil, nil, nil, log)
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	api.SetWebhookToken("test-hook")
	api.SetReadyCheck(func() bool { return true })
	handler := api.Routes()
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "node-a", UID: "uid-a", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}

	post := func(path, token, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	const labels = `"labels":{"alertname":"GpuRowRemapFailure","node":"node-a"}`
	requests := []struct {
		name, path, token, body string
		taken                   int
	}{
		{"alert from Alertmanager", "/api/v1/webhooks/alertmanager", "test-hook", `{"alerts":[{"status":"firing",` + labels + `}]}`, http.StatusAccepted},
		{"alert from vmalert", "/api/v1/webhooks/vmalert/api/v2/alerts", "test-hook", `[{` + labels + `}]`, http.StatusOK},
		{"manual incident", "/api/v1/incidents", "test-token", `{"node":"node-a","class":"ecc-dbe","actor":"alice"}`, http.StatusAccepted},
		{"pause", "/api/v1/pause", "test-token", `{"actor":"alice"}`, http.StatusNoContent},
	}
	for _, r := range requests {
		if got := post(r.path, r.token, r.body); got != r.taken {
			t.Errorf("%s with the store open = %d, want %d", r.name, got, r.taken)
		}
	}
	agent := httptest.NewRequest(http.MethodPost, "/", nil)
	if err := c.HandleAgentEvent(agent, types.AgentEvent{EventID: "e1", Node: "node-a", XID: 79}); err != nil {
		t.Errorf("agent event with the store open: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, r := range requests {
		if got := post(r.path, r.token, r.body); got != http.StatusServiceUnavailable {
			t.Errorf("%s with the store closed = %d, want 503", r.name, got)
		}
	}
	if err := c.HandleAgentEvent(agent, types.AgentEvent{EventID: "e2", Node: "node-a", XID: 79}); err == nil {
		t.Error("agent event with the store closed was acknowledged")
	}
	if _, err := c.RegisterNode(agent, types.AgentRegistration{Name: "node-a", NodeUID: "uid-a"}); err == nil {
		t.Error("registration with the store closed was acknowledged")
	}
	if err := c.DecideApproval(ctx, "inc-1", "alice", "api", types.ApprovalApproved, 1, "", ""); err == nil {
		t.Error("approval with the store closed was acknowledged")
	}
	if err := c.CompleteAction(agent, "node-a", "act-1", "lease", types.ActionResult{}); err == nil {
		t.Error("action result with the store closed was acknowledged")
	}
	if _, err := c.RemovedMachineOf(ctx, "node-a"); err == nil {
		t.Error("the closed store said whether an incident removed the machine of node-a")
	}
}

// failingLookup fails the read of one node, as a store does that stops
// answering in the middle of a batch.
type failingLookup struct {
	*Controller
	node string
}

func (f failingLookup) Node(ctx context.Context, name string) (*types.Node, error) {
	if name == f.node {
		return nil, errors.New("database is closed")
	}
	return f.Controller.Node(ctx, name)
}

// The alerts of a batch are recorded one by one. When a later one is refused,
// the sender repeats the whole batch: the earlier ones then join the
// incidents they opened, open no second one and send no second notice.
func TestRepeatedBatchJoinsTheIncidentsItOpened(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, name := range []string{"node-a", "node-b", "node-c"} {
		if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: name, UID: "uid-" + name, AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	told := &recordingNotifier{}
	c := New(st, st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil, told, log)
	send := func(failing string) int {
		api := httpapi.New(c)
		api.EnableOperatorAPI(failingLookup{c, failing}, "test-token")
		api.SetWebhookToken("test-hook")
		api.SetReadyCheck(func() bool { return true })
		var alerts []string
		for _, node := range []string{"node-a", "node-b", "node-c"} {
			alerts = append(alerts, `{"status":"firing","labels":{"alertname":"GpuRowRemapFailure","node":"`+node+`"}}`)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/alertmanager", strings.NewReader(`{"alerts":[`+strings.Join(alerts, ",")+`]}`))
		req.Header.Set("Authorization", "Bearer test-hook")
		rec := httptest.NewRecorder()
		api.Routes().ServeHTTP(rec, req)
		return rec.Code
	}
	check := func(when string, seen map[string]int) {
		t.Helper()
		incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, inc := range incidents {
			if _, twice := got[inc.Target.Node]; twice {
				t.Errorf("%s: %s has two incidents", when, inc.Target.Node)
			}
			got[inc.Target.Node] = inc.SignalSeen
		}
		if !maps.Equal(got, seen) {
			t.Errorf("%s: signals by node = %v, want %v", when, got, seen)
		}
		c.sendWaitingNotices(ctx, st, "", true)
		notices := map[string]int{}
		told.mu.Lock()
		defer told.mu.Unlock()
		for _, ev := range told.events {
			notices[ev.Incident.Target.Node]++
		}
		for node := range seen {
			if notices[node] != 1 {
				t.Errorf("%s: %d notices about %s, want 1", when, notices[node], node)
			}
		}
	}

	if got := send("node-c"); got != http.StatusServiceUnavailable {
		t.Fatalf("batch whose third alert fails = %d, want 503", got)
	}
	check("after the refused batch", map[string]int{"node-a": 1, "node-b": 1})
	if got := send(""); got != http.StatusAccepted {
		t.Fatalf("repeated batch = %d, want 202", got)
	}
	check("after the repeat", map[string]int{"node-a": 2, "node-b": 2, "node-c": 1})
}

// Only a store that fails refuses a batch. What one alert carries never does:
// the sender would repeat the batch, and with it the alerts beside that one,
// until the alert ends.
func TestWhatAnAlertCarriesDoesNotRefuseItsBatch(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		testOddAlerts(t, st)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("PostgreSQL test DSN not set")
		}
		st, err := postgres.Open(context.Background(), storetest.PostgresSchema(t, dsn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		testOddAlerts(t, st)
	})
}

func testOddAlerts(t *testing.T, st interface {
	store.Store
	store.EventSink
}) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := New(st, st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil, nil, log)
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	api.SetWebhookToken("test-hook")
	api.SetReadyCheck(func() bool { return true })
	handler := api.Routes()
	random := make([]byte, 6000)
	for i := range random {
		random[i] = byte('a' + rand.IntN(26))
	}
	tests := []struct {
		name    string
		dropped bool
		labels  map[string]string
		notes   map[string]string
	}{
		{name: "no node", dropped: true},
		{name: "unknown node", dropped: true, labels: map[string]string{"node": "elsewhere"}},
		{name: "over-long node", dropped: true, labels: map[string]string{"node": strings.Repeat("n", 6000)}},
		{name: "node no cluster can have", dropped: true, labels: map[string]string{"node": "Node_A\x00"}},
		{name: "NUL in the device", labels: map[string]string{"node": "odd", "UUID": "GPU-\x00"}},
		{name: "over-long device", labels: map[string]string{"node": "odd", "UUID": string(random)}},
		{name: "device number no column holds", labels: map[string]string{"node": "odd", "gpu": "4294967296"}},
		{name: "negative device number", labels: map[string]string{"node": "odd", "gpu": "-4294967296"}},
		{name: "NUL in an annotation", labels: map[string]string{"node": "odd"}, notes: map[string]string{"summary": "a\x00b"}},
		{name: "unknown severity", labels: map[string]string{"node": "odd", "severity": strings.Repeat("s", 6000)}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			good, odd := fmt.Sprintf("good-%d", i), fmt.Sprintf("odd-%d", i)
			for _, name := range []string{good, odd} {
				if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: name, UID: "uid-" + name, AgentLastSeen: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			labels := map[string]string{"alertname": "GpuRowRemapFailure"}
			maps.Copy(labels, tt.labels)
			if labels["node"] == "odd" {
				labels["node"] = odd
			}
			for _, sender := range []struct {
				path  string
				taken int
				body  func([]map[string]any) any
			}{
				{"/api/v1/webhooks/alertmanager", http.StatusAccepted, func(a []map[string]any) any { return map[string]any{"alerts": a} }},
				{"/api/v1/webhooks/vmalert/api/v2/alerts", http.StatusOK, func(a []map[string]any) any { return a }},
			} {
				body, err := json.Marshal(sender.body([]map[string]any{
					{"status": "firing", "labels": labels, "annotations": tt.notes},
					{"status": "firing", "labels": map[string]string{"alertname": "GpuRowRemapFailure", "node": good}},
				}))
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, sender.path, bytes.NewReader(body))
				req.Header.Set("Authorization", "Bearer test-hook")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != sender.taken {
					t.Errorf("%s = %d, want %d", sender.path, rec.Code, sender.taken)
				}
			}
			for node, want := range map[string]bool{good: true, odd: !tt.dropped} {
				incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: node})
				if err != nil {
					t.Fatal(err)
				}
				if got := len(incidents) == 1 && incidents[0].SignalSeen == 2; got != want {
					t.Errorf("both alerts of %s recorded on one incident = %v, want %v", node, got, want)
				}
			}
		})
	}

	// A device number no column holds is stored as the missing label is: it
	// names no device, with a UUID beside it or without one.
	for _, uuid := range []string{"", "GPU-1"} {
		stored := map[string]types.Target{}
		for _, number := range []string{"", "4294967296", "-4294967296"} {
			node := fmt.Sprintf("number%s-device-%d", number, len(uuid))
			if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: node, UID: "uid-" + node, AgentLastSeen: time.Now()}); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{"alertname": "GpuRowRemapFailure", "node": node}
			if uuid != "" {
				labels["UUID"] = uuid
			}
			if number != "" {
				labels["gpu"] = number
			}
			body, err := json.Marshal(map[string]any{"alerts": []map[string]any{{"status": "firing", "labels": labels}}})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/alertmanager", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-hook")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{Node: node})
			if err != nil || rec.Code != http.StatusAccepted || len(incidents) != 1 {
				t.Fatalf("alert with gpu %q = %d, %d incidents, %v", number, rec.Code, len(incidents), err)
			}
			target := incidents[0].Target
			target.Node = ""
			stored[number] = target
		}
		for number, target := range stored {
			if target != stored[""] || target.IsGPU() != (uuid != "") {
				t.Errorf("UUID %q, gpu %q: stored target = %+v, without the label %+v", uuid, number, target, stored[""])
			}
		}
	}
}
