// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A refusal crosses the wire only as a header: the agent sets it, the
// controller's result route reads it into the store, and agentrpc hands it to
// the controller with the failed result. Here the whole path runs in one
// piece, with nothing faked between the executor and agentrpc.
func TestAgentRefusalReachesTheControllerThroughTheWire(t *testing.T) {
	for _, tt := range []struct {
		name  string
		act   types.Action
		setup func(t *testing.T, a *Agent)
		want  string
	}{
		{"run_diag", types.Action{ID: "act-refusal-1", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "1"}},
			func(t *testing.T, a *Agent) {
				// No DCGM client on the node: run_diag refuses before anything runs.
				a.executor.DCGMClientPath = filepath.Join(t.TempDir(), "dcgmi")
			}, types.RefusalNoDCGMClient},
		{"collect_bundle", types.Action{ID: "act-refusal-2", Type: types.ActionCollectBundle},
			func(t *testing.T, _ *Agent) {
				// No nvidia-bug-report.sh on the node's PATH.
				t.Setenv("PATH", t.TempDir())
			}, types.RefusalNoBundleScript},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, err := sqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			srv := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1")))
			defer srv.Close()

			a := nodeAgent(t, "gpu-node-1", t.TempDir(), srv.URL)
			a.cfg.NodeLevelActions = true
			tt.setup(t, a)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			type outcome struct {
				res *types.ActionResult
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				res, err := agentrpc.New(st, 0).Execute(ctx, types.Node{Name: "gpu-node-1"}, tt.act)
				done <- outcome{res, err}
			}()

			for !a.runQueuedAction(ctx) {
				if ctx.Err() != nil {
					t.Fatal("the agent never leased the action")
				}
				select {
				case <-ctx.Done():
				case <-time.After(20 * time.Millisecond):
				}
			}
			var got outcome
			select {
			case got = <-done:
			case <-ctx.Done():
				t.Fatal("agentrpc never saw the result")
			}
			if got.err == nil {
				t.Fatalf("a refused %s came back as a success: %+v", tt.name, got.res)
			}
			if got.res == nil || got.res.OK || got.res.Refusal != tt.want {
				t.Fatalf("result = %+v, want a failed result with refusal %q", got.res, tt.want)
			}
		})
	}
}
