// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestRegisterNodeServerStampsLastSeen(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	c := New(st, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest("POST", types.AgentRegistrationPath, nil)
	registration := types.AgentRegistration{
		Name:   "node-a",
		GPUs:   []types.GPUInfo{{Index: 0, UUID: "GPU-a"}},
		BootID: "boot-a",
	}

	before := time.Now()
	if _, err := c.RegisterNode(req, registration); err != nil {
		t.Fatalf("RegisterNode() error = %v", err)
	}
	after := time.Now()

	got, err := st.GetNode(req.Context(), registration.Name)
	if err != nil {
		t.Fatalf("GetNode() error = %v", err)
	}
	if got.AgentLastSeen.Before(before) || got.AgentLastSeen.After(after) {
		t.Errorf("AgentLastSeen = %s, want between %s and %s", got.AgentLastSeen, before, after)
	}
}

func TestActionResultRequiresCurrentLease(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := New(st, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest("GET", types.AgentActionLeasePath, nil)
	if err := st.EnqueueAction(req.Context(), "node-a", types.Action{IncidentID: "incident-a",
		ID: "leased-action", Type: types.ActionGPUReset,
	}); err != nil {
		t.Fatal(err)
	}

	claimed, err := c.NextAction(req, "node-a")
	if err != nil || claimed == nil || claimed.LeaseToken == "" {
		t.Fatalf("NextAction() = %+v, %v; want a claimed action", claimed, err)
	}
	result := types.ActionResult{ActionID: claimed.Action.ID, OK: true}
	if err := c.CompleteAction(req, "node-a", claimed.Action.ID, "wrong-token", result); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("wrong token completion = %v, want ErrLeaseLost", err)
	}
	if err := c.CompleteAction(req, "node-a", claimed.Action.ID, claimed.LeaseToken, result); err != nil {
		t.Fatalf("current token completion = %v", err)
	}
	stored, err := st.GetAction(req.Context(), claimed.Action.ID)
	if err != nil || !stored.Done || stored.Result == nil || !stored.Result.OK {
		t.Fatalf("stored action = %+v, %v; want completed result", stored, err)
	}
}

// TestActionResultKeepsTheDiagReadingOfADiagnosticOnly: the store keeps the
// agent's reading of a DCGM diagnostic with its result, and drops one sent
// with the result of any other action.
func TestActionResultKeepsTheDiagReadingOfADiagnosticOnly(t *testing.T) {
	const reading = "v1;result=fail;failed=software:29"
	for actionType, want := range map[types.ActionType]string{
		types.ActionRunDiag:  reading,
		types.ActionGPUReset: "",
	} {
		st, err := storesqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		c := New(st, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		req := httptest.NewRequest("GET", types.AgentActionLeasePath, nil)
		if err := st.EnqueueAction(req.Context(), "node-a", types.Action{ID: "a-1", Type: actionType}); err != nil {
			t.Fatal(err)
		}
		claimed, err := c.NextAction(req, "node-a")
		if err != nil || claimed == nil {
			t.Fatalf("NextAction() = %+v, %v", claimed, err)
		}
		result := types.ActionResult{ActionID: "a-1", Error: "exit status 226", Diag: reading}
		if err := c.CompleteAction(req, "node-a", "a-1", claimed.LeaseToken, result); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetAction(req.Context(), "a-1")
		if err != nil || stored.Result == nil || stored.Result.Diag != want {
			t.Fatalf("%s: stored result = %+v, %v; want diag %q", actionType, stored.Result, err, want)
		}
	}
}

// TestActionResultOfAnOlderAgentStoresNoSerialNumber: an agent from before
// the agent removed them posts DCGM's output with the GPUs' serial numbers;
// the stored row and a backup of the store hold none, and the reading the
// agent sent is kept as it is.
func TestActionResultOfAnOlderAgentStoresNoSerialNumber(t *testing.T) {
	const serial = "GPU-SERIAL-KNTEST-0042"
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c := New(st, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest("GET", types.AgentActionLeasePath, nil)
	if err := st.EnqueueAction(req.Context(), "node-a", types.Action{ID: "diag-a", Type: types.ActionRunDiag}); err != nil {
		t.Fatal(err)
	}
	claimed, err := c.NextAction(req, "node-a")
	if err != nil || claimed == nil {
		t.Fatalf("NextAction() = %+v, %v", claimed, err)
	}
	result := types.ActionResult{
		ActionID: claimed.Action.ID,
		Error:    "dcgmi diag -r 1: exit status 226; serial: " + serial,
		Output:   `{"DCGM Diagnostic":{"test_categories":[]},"entity_groups":[{"entities":[{"entity_id":0,"serial_num":"` + serial + `"}]}],"metadata":{"version":"4.5.2"}}`,
		Diag:     "v1;result=fail;failed=software:29",
	}
	if err := c.CompleteAction(req, "node-a", claimed.Action.ID, claimed.LeaseToken, result); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetAction(req.Context(), claimed.Action.ID)
	if err != nil || stored.Result == nil {
		t.Fatalf("stored action = %+v, %v", stored, err)
	}
	if stored.Result.Diag != result.Diag || !strings.Contains(stored.Result.Output, `"serial_num":"[removed]"`) {
		t.Fatalf("stored result = %+v", stored.Result)
	}
	if strings.Contains(stored.Result.Output+stored.Result.Error, serial) {
		t.Fatalf("the stored result holds the serial number: %+v", stored.Result)
	}
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := st.BackupTo(req.Context(), backup); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(serial)) {
		t.Fatal("the backup holds the serial number")
	}
	if !bytes.Contains(data, []byte(claimed.Action.ID)) {
		t.Fatal("the backup does not hold the action")
	}
}

// TestAnyActionResultOfAnOlderAgentStoresNoSerialNumber: an agent from
// before the agent removed them can post a serial number in any action's
// output or error; the stored row shows the removal. An operator's script
// loses only the value on a line that names a serial; every other action
// loses it where it appears bare too.
func TestAnyActionResultOfAnOlderAgentStoresNoSerialNumber(t *testing.T) {
	const serial = "KNTEST-SERIAL-0042"
	for _, actionType := range []types.ActionType{
		types.ActionRunScript, types.ActionDriverReload, types.ActionDriverReinstall, types.ActionCollectBundle,
		types.ActionGPUReset, types.ActionIdleCheck, types.ActionWaitIdle, types.ActionQuiesceAcceleratorHost,
		types.ActionRestoreAcceleratorHost, types.ActionReboot,
	} {
		st, err := storesqlite.Open(filepath.Join(t.TempDir(), "kn.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		c := New(st, nil, nil, nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		req := httptest.NewRequest("GET", types.AgentActionLeasePath, nil)
		if err := st.EnqueueAction(req.Context(), "node-a", types.Action{ID: "a-1", Type: actionType}); err != nil {
			t.Fatal(err)
		}
		claimed, err := c.NextAction(req, "node-a")
		if err != nil || claimed == nil {
			t.Fatalf("%s: NextAction() = %+v, %v", actionType, claimed, err)
		}
		result := types.ActionResult{
			ActionID: "a-1",
			Error:    "failed: exit status 1 (output: Serial Number : " + serial + ")",
			Output:   "    Serial Number : " + serial + "\nboard " + serial + " checked",
		}
		if err := c.CompleteAction(req, "node-a", "a-1", claimed.LeaseToken, result); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetAction(req.Context(), "a-1")
		if err != nil || stored.Result == nil {
			t.Fatalf("%s: stored action = %+v, %v", actionType, stored, err)
		}
		want := "    Serial Number : [removed]\nboard [removed] checked"
		if actionType == types.ActionRunScript || actionType == types.ActionDriverReload || actionType == types.ActionDriverReinstall {
			want = "    Serial Number : [removed]\nboard " + serial + " checked"
		}
		if strings.Contains(stored.Result.Error, serial) || stored.Result.Output != want {
			t.Fatalf("%s: stored result = %+v", actionType, stored.Result)
		}
	}
}
