// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The routes that judge one node answer a node whose record carries the
// controller's "gone" mark with 404 and the reason, not with a judgement of
// the stored record.
func TestNodeRoutesAnswerAGoneNodeWith404AndTheReason(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", UID: "node-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(ctx, "gpu-a", "node-uid", now); err != nil {
		t.Fatal(err)
	}
	manager := operations.New(operations.Options{
		Resources: st,
		Workflow:  st,
		BuildSnapshot: func(context.Context, string, decision.Request) (decision.Snapshot, error) {
			t.Fatal("a gone node must be refused before its snapshot is built")
			return decision.Snapshot{}, nil
		},
		BuildTopology: func(context.Context, string) (topology.Classification, error) {
			t.Fatal("a gone node must be refused before it is classified")
			return topology.Classification{}, nil
		},
		BuildRuntimeContractCoverage: func(context.Context, string, types.AcceleratorVendor) (config.RuntimeContractCoverage, error) {
			t.Fatal("a gone node must be refused before its coverage is built")
			return config.RuntimeContractCoverage{}, nil
		},
	})
	handler := operatorServer(&operationalOperator{&fakeOperator{}, manager}, "secret")
	for _, path := range []string{
		"/api/v1/nodes/gpu-a/readiness",
		"/api/v1/nodes/gpu-a/evidence",
		"/api/v1/nodes/gpu-a/topology",
		"/api/v1/nodes/gpu-a/runtime-contract?vendor=nvidia",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, operatorRequest(http.MethodGet, path, "secret", ""))
		if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `node "gpu-a" is gone: Kubernetes deleted its Node object` {
			t.Fatalf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}
