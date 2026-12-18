// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Through the controller's agent routes: while the leader's workflow store is
// unusable, every agent request is answered 503 with the workflow-store
// header. The agent takes it as "try again later": registration is tried
// again sooner, a detection is spooled and delivered once the store is usable,
// a queued action stays queued, and an action result stays in the journal
// and is posted again. Nothing returns an error that would end the agent.
func TestWorkflowStoreUnusableIsTryAgainLaterForTheAgent(t *testing.T) {
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	sink := &writes{Store: st, fresh: map[string][]bool{}}
	c := controller.New(st, sink, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server := httpapi.New(c)
	routes := server.AgentRoutes(nodeAuth("gpu-node-1"))
	var fenced, fenceNextResult atomic.Bool
	var answered503 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/result") && fenceNextResult.Swap(false) {
			fenced.Store(true)
		}
		server.SetStoreUnusable(fenced.Load())
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, r)
		if rec.Code == http.StatusServiceUnavailable {
			if rec.Header().Get(httpapi.UnavailableHeader) != httpapi.UnavailableWorkflowStore {
				t.Errorf("%s %s: 503 without the workflow-store header", r.Method, r.URL.Path)
			}
			answered503.Add(1)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer srv.Close()
	a := nodeAgent(t, "gpu-node-1", t.TempDir(), srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fenced.Store(true)
	if failed, soon := a.heartbeat(ctx, 0); failed != 1 || soon == nil {
		t.Fatalf("registration while the store is unusable: failed=%d, sooner=%t; want 1, true", failed, soon != nil)
	}
	ev := types.AgentEvent{Node: "gpu-node-1", GPUIndex: 0, GPUUUID: "GPU-test", XID: 79, Timestamp: time.Now()}
	if !a.handleDetection(ctx, ev, "test") {
		t.Fatal("detection neither sent nor spooled")
	}
	if a.spool.Len() != 1 || len(sink.of("gpu-node-1")) != 0 {
		t.Fatalf("detection while the store is unusable: spool %d, stored %v", a.spool.Len(), sink.of("gpu-node-1"))
	}
	action := types.Action{ID: "act-fenced-1", Type: types.ActionIdleCheck, Params: map[string]string{"gpu_index": "0"}}
	type outcome struct {
		result *types.ActionResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := agentrpc.New(st, 0).Execute(ctx, types.Node{Name: "gpu-node-1"}, action)
		done <- outcome{result, err}
	}()
	for {
		if _, err := st.GetAction(ctx, action.ID); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the action was never queued")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if a.runQueuedAction(ctx) {
		t.Fatal("an action was leased while the store is unusable")
	}
	if len(a.journal.ListRecoverable()) != 0 {
		t.Fatal("the journal took an action it was not leased")
	}
	before := answered503.Load()
	if before < 4 {
		t.Fatalf("%d requests answered 503, want registration, event and lease ones", before)
	}

	// Usable again: the spooled detection is delivered.
	fenced.Store(false)
	if failed, soon := a.heartbeat(ctx, 1); failed != 0 || soon != nil {
		t.Fatalf("registration with a usable store: failed=%d, sooner=%t", failed, soon != nil)
	}
	a.flushSpool(ctx)
	if a.spool.Len() != 0 || len(sink.of("gpu-node-1")) != 1 {
		t.Fatalf("after the store is usable: spool %d, stored %v", a.spool.Len(), sink.of("gpu-node-1"))
	}

	// The store turns unusable between the lease and the result: the result
	// stays in the journal and is posted again.
	fenceNextResult.Store(true)
	if a.runQueuedAction(ctx) {
		t.Fatal("the result was taken as posted while the store is unusable")
	}
	if answered503.Load() == before || len(a.journal.ListRecoverable()) != 1 {
		t.Fatalf("result while the store is unusable: 503s %d→%d, journal %d", before, answered503.Load(), len(a.journal.ListRecoverable()))
	}
	fenced.Store(false)
	a.recoverQueuedActions(ctx)
	if n := len(a.journal.ListRecoverable()); n != 0 {
		t.Fatalf("%d journaled actions left after the store is usable", n)
	}
	select {
	case got := <-done:
		// The agent refuses the idle check, as node-level recovery is not set
		// up here, so the call ends with that failure; it must carry the result.
		if got.result == nil {
			t.Fatalf("the controller's call ended without the agent's result: %v", got.err)
		}
	case <-ctx.Done():
		t.Fatal("the controller never saw the result")
	}
	stored, err := st.GetAction(ctx, action.ID)
	if err != nil || stored.Result == nil {
		t.Fatalf("stored action = %+v, %v", stored, err)
	}
}
