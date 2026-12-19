// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// diagWireSerial is a made-up GPU serial number. The client's JSON carries
// it as DCGM's does, and it must stay in the restricted raw output.
const diagWireSerial = "KNTEST0000000042"

// A client that lists --json in its help and fails its software test with
// DCGM's persistence-mode code, in the layout of DCGM 4 and with our own
// text and a made-up serial number.
const diagWireClient = `#!/bin/sh
case "$*" in
"diag --help") echo "  -j, --json  Print the output in a json format" ;;
"diag -r 1 -j")
	echo '{"DCGM Diagnostic":{"test_categories":[{"category":"Example","tests":[{"name":"software","results":[{"status":"Fail","warnings":[{"error_id":29,"warning":"an example warning for KNTEST0000000042"}]}]}]}]},"entity_groups":[{"entity_group":"GPU","entity_group_id":1,"entities":[{"entity_id":0,"serial_num":"KNTEST0000000042"}]}],"metadata":{"version":"4.5.2"}}'
	exit 1 ;;
*) echo "unexpected: $*"; exit 2 ;;
esac
`

// The agent's reading of the diagnostic crosses the wire as a header and is
// stored with the result, with nothing faked between the client and the
// store.
func TestAgentDiagReadingReachesTheStoreThroughTheWire(t *testing.T) {
	client := filepath.Join(t.TempDir(), "dcgmi")
	if err := os.WriteFile(client, []byte(diagWireClient), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var logs bytes.Buffer
	c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	srv := httptest.NewServer(httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1")))
	defer srv.Close()

	a := nodeAgent(t, "gpu-node-1", t.TempDir(), srv.URL)
	a.cfg.NodeLevelActions = true
	a.executor.DCGMClientPath = client
	a.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	act := types.Action{ID: "act-diag-1", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "1"}}
	done := make(chan error, 1)
	go func() {
		_, err := agentrpc.New(st, 0).Execute(ctx, types.Node{Name: "gpu-node-1"}, act)
		done <- err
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
	select {
	case err := <-done:
		// The diagnostic failed, so Execute reports it; the result is
		// what this test reads.
		if err == nil {
			t.Fatal("agentrpc reported the failed diagnostic as a success")
		}
	case <-ctx.Done():
		t.Fatal("agentrpc never saw the result")
	}
	stored, err := st.GetAction(ctx, act.ID)
	if err != nil || stored.Result == nil {
		t.Fatalf("stored action = %+v, %v", stored, err)
	}
	if stored.Result.OK || stored.Result.Diag != "v1;result=fail;failed=software:29" {
		t.Fatalf("stored result = %+v; want a failed diagnostic read as software:29", stored.Result)
	}
	// The serial number is kept in the raw output only: not in the header's
	// value, the result's error string or either log.
	if !strings.Contains(stored.Result.Output, diagWireSerial) {
		t.Fatalf("stored output does not hold the client's JSON: %q", stored.Result.Output)
	}
	for what, text := range map[string]string{"diag": stored.Result.Diag, "error": stored.Result.Error, "log": logs.String()} {
		if strings.Contains(text, diagWireSerial) {
			t.Fatalf("the serial number reached the %s: %q", what, text)
		}
	}
}
