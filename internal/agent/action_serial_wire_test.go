// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// actionWireSerial is a made-up GPU serial number.
const actionWireSerial = "KNTEST-SERIAL-0042"

// An operator script that prints nvidia-smi -q's serial line and fails. An
// operator's script loses only the value on that line, so a word it shares
// with that value stays elsewhere.
const actionWireScript = `#!/bin/sh
echo "    Serial Number                         : KNTEST-SERIAL-0042"
echo "Serial console: enabled"
echo "ECC: enabled"
exit 1
`

// An operator script's output and error reach the agent's journal and log,
// the posted result and the store with no serial number in them; the agent
// removes it before any of these, not the controller after the POST.
func TestScriptOutputSerialReachesNothingThroughTheWire(t *testing.T) {
	t.Setenv("KUBENEURON_DESTRUCTIVE_LAB", "1")
	for _, tc := range []struct {
		action types.Action
		script string
	}{
		{types.Action{ID: "act-script-1", Type: types.ActionRunScript, Params: map[string]string{"script": "inspect.sh"}}, "inspect.sh"},
		{types.Action{ID: "act-reload-1", Type: types.ActionDriverReload}, "driver_reload.sh"},
		{types.Action{ID: "act-reinstall-1", Type: types.ActionDriverReinstall}, "driver_reinstall.sh"},
	} {
		t.Run(string(tc.action.Type), func(t *testing.T) {
			scripts := t.TempDir()
			if err := os.WriteFile(filepath.Join(scripts, tc.script), []byte(actionWireScript), 0o700); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(t.TempDir(), "kn.db")
			st, err := sqlite.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			c := controller.New(st, st, nil, nil, nil, nil, nil, nil, log)
			routes := httpapi.New(c).AgentRoutes(nodeAuth("gpu-node-1"))
			var mu sync.Mutex
			var posted bytes.Buffer
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					posted.Write(body)
					mu.Unlock()
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				routes.ServeHTTP(w, r)
			}))
			defer srv.Close()

			a := nodeAgent(t, "gpu-node-1", t.TempDir(), srv.URL)
			a.cfg.NodeLevelActions = true
			a.armed.Store(true)
			a.executor.ScriptsDir = scripts
			a.log = log

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := agentrpc.New(st, 0).Execute(ctx, types.Node{Name: "gpu-node-1"}, tc.action)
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
				if err == nil {
					t.Fatal("agentrpc reported the failed script as a success")
				}
			case <-ctx.Done():
				t.Fatal("agentrpc never saw the result")
			}
			stored, err := st.GetAction(ctx, tc.action.ID)
			if err != nil || stored.Result == nil {
				t.Fatalf("stored action = %+v, %v", stored, err)
			}
			if !strings.Contains(stored.Result.Output, "Serial Number                         : [removed]") {
				t.Fatalf("stored output does not show the removal: %q", stored.Result.Output)
			}
			if !strings.Contains(stored.Result.Output, "Serial console: [removed]\nECC: enabled") {
				t.Fatalf("stored output was swept: %q", stored.Result.Output)
			}
			journal, err := os.ReadFile(a.cfg.ActionJournalPath)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			body := posted.String()
			mu.Unlock()
			if !strings.Contains(body, "[removed]") {
				t.Fatalf("no posted result was seen: %q", body)
			}
			for what, text := range map[string]string{"output": stored.Result.Output, "error": stored.Result.Error, "posted result": body, "log": logs.String(), "journal": string(journal)} {
				if strings.Contains(text, actionWireSerial) {
					t.Fatalf("the serial number reached the %s: %q", what, text)
				}
			}
			for _, path := range []string{dbPath, dbPath + "-wal"} {
				data, err := os.ReadFile(path)
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if bytes.Contains(data, []byte(actionWireSerial)) {
					t.Fatalf("the serial number reached %s", filepath.Base(path))
				}
			}
		})
	}
}
