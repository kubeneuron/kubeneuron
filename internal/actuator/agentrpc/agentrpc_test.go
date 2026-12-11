// SPDX-License-Identifier: Apache-2.0

package agentrpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func openStore(t *testing.T) *sqlite.Store {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestExecuteWaitsForAgentResult(t *testing.T) {
	st := openStore(t)
	a := New(st, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	action := types.Action{ID: "act-1", Type: types.ActionGPUReset, Params: map[string]string{"gpu_index": "0"}}

	// Simulate the node's agent: poll the queue, execute, post the result.
	go func() {
		for {
			queued, err := st.NextPendingAction(ctx, "n1")
			if err == nil {
				_ = st.CompleteAction(ctx, queued.Action.ID, types.ActionResult{
					ActionID: queued.Action.ID, OK: true, Output: "reset done",
				})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	res, err := a.Execute(ctx, types.Node{Name: "n1"}, action)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.OK || res.Output != "reset done" {
		t.Fatalf("result = %+v", res)
	}
}

func TestExecuteReturnsFailureAsError(t *testing.T) {
	st := openStore(t)
	a := New(st, 0)
	ctx := context.Background()

	action := types.Action{ID: "act-fail", Type: types.ActionGPUReset}
	if err := st.EnqueueAction(ctx, "n1", action); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteAction(ctx, "act-fail", types.ActionResult{
		ActionID: "act-fail", OK: false, Error: "reset refused",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := a.Execute(ctx, types.Node{Name: "n1"}, action)
	if err == nil {
		t.Fatal("failed action must surface as an error")
	}
	if res == nil || res.Error != "reset refused" {
		t.Fatalf("result = %+v", res)
	}
}

func TestExecuteReplayReturnsStoredResult(t *testing.T) {
	st := openStore(t)
	a := New(st, 0)
	ctx := context.Background()

	action := types.Action{ID: "act-replay", Type: types.ActionGPUReset}
	if err := st.EnqueueAction(ctx, "n1", action); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteAction(ctx, "act-replay", types.ActionResult{
		ActionID: "act-replay", OK: true, Output: "already done",
	}); err != nil {
		t.Fatal(err)
	}

	// A controller-restart replay re-attaches instead of re-executing.
	res, err := a.Execute(ctx, types.Node{Name: "n1"}, action)
	if err != nil || res.Output != "already done" {
		t.Fatalf("replay = %+v, %v", res, err)
	}
}

func TestExecuteTimeoutLeavesActionQueued(t *testing.T) {
	st := openStore(t)
	a := New(st, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()

	action := types.Action{ID: "act-slow", Type: types.ActionReboot}
	if _, err := a.Execute(ctx, types.Node{Name: "n1"}, action); err == nil {
		t.Fatal("Execute must fail when no agent picks up the action")
	}
	queued, err := st.GetAction(context.Background(), "act-slow")
	if err != nil || queued.Done {
		t.Fatalf("action must stay queued for replay: %+v, %v", queued, err)
	}
}

func TestHealthyRequiresFreshHeartbeat(t *testing.T) {
	st := openStore(t)
	a := New(st, 90*time.Second)
	ctx := context.Background()

	if err := a.Healthy(ctx, types.Node{Name: "ghost"}); err == nil {
		t.Fatal("unknown node must be unhealthy")
	}

	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := a.Healthy(ctx, types.Node{Name: "n1"}); err != nil {
		t.Fatalf("fresh heartbeat must be healthy: %v", err)
	}

	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "n2", AgentLastSeen: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := a.Healthy(ctx, types.Node{Name: "n2"}); err == nil {
		t.Fatal("stale heartbeat must be unhealthy")
	}
}

// A node read from Kubernetes has no agent: an agent step on it is refused
// before anything is queued.
func TestHealthyRefusesANodeWithoutAnAgent(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	if err := st.UpsertKubernetesInventory(ctx, &types.Node{Name: "k1", Devices: []types.DeviceCount{
		{Resource: "google.com/tpu", Capacity: 4, Allocatable: 4, Unit: types.DeviceUnitTPUChip},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := New(st, 90*time.Second).Healthy(ctx, types.Node{Name: "k1"}); err == nil {
		t.Fatal("a node without an agent must be unhealthy")
	}
}

// A reboot whose command failed without a refusal code may still have shut
// the node down. Its failure stands only if the node does not come back on
// another boot than the one whose agent took it before the deadline.
func TestFailedRebootWaitsForTheNodesNewBoot(t *testing.T) {
	for _, tc := range []struct {
		name, boot string
		ok         bool
	}{
		{"node came back", "boot-2", true},
		{"same boot", "boot-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openStore(t)
			a := New(st, 0)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := st.UpsertNode(ctx, &types.Node{Name: "n1", BootID: "boot-1"}); err != nil {
				t.Fatal(err)
			}
			action := types.Action{ID: "act-reboot", Type: types.ActionReboot, Timeout: time.Second}
			if err := st.EnqueueAction(ctx, "n1", action); err != nil {
				t.Fatal(err)
			}
			queued, err := st.ClaimNextAction(ctx, "n1", "boot-1", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.CompleteClaimedAction(ctx, action.ID, queued.LeaseToken, "boot-1", types.ActionResult{
				ActionID: action.ID, Error: "systemctl reboot: exit status 1",
			}); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				// The failure is in before the node registers again.
				time.Sleep(700 * time.Millisecond)
				if err := st.UpsertNode(ctx, &types.Node{Name: "n1", BootID: tc.boot}); err != nil {
					t.Error(err)
				}
			}()
			res, err := a.Execute(ctx, types.Node{Name: "n1"}, action)
			<-done
			if tc.ok != (err == nil) || res == nil || res.OK != tc.ok {
				t.Fatalf("result = %+v, %v", res, err)
			}
		})
	}
}

// A queued action of another type or with other params is not the one asked
// for: Execute fails without waiting, returns no result, and leaves the row
// as it is. Params the controller fills in at dispatch may differ.
func TestExecuteRefusesAStoredActionItWasNotAskedFor(t *testing.T) {
	stored := types.Action{ID: "act-m", Type: types.ActionRunDiag,
		Params: map[string]string{"diag_level": "2", "gpu_index": "0", "boot_id": "b1"}}
	for _, tc := range []struct {
		name   string
		act    types.Action
		differ bool
	}{
		{"other type", types.Action{ID: "act-m", Type: types.ActionGPUReset, Params: map[string]string{"diag_level": "2", "gpu_index": "0"}}, true},
		{"other param value", types.Action{ID: "act-m", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "3", "gpu_index": "0"}}, true},
		{"param added", types.Action{ID: "act-m", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "2", "gpu_index": "0", "mode": "long"}}, true},
		{"param removed", types.Action{ID: "act-m", Type: types.ActionRunDiag, Params: map[string]string{"gpu_index": "0"}}, true},
		{"same, other boot ID", types.Action{ID: "act-m", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "2", "gpu_index": "0", "boot_id": "b2"}}, false},
		{"same, GPU named since", types.Action{ID: "act-m", Type: types.ActionRunDiag, Params: map[string]string{"diag_level": "2", "gpu_uuid": "GPU-1", "gpu_index": "0"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openStore(t)
			ctx := context.Background()
			if err := st.EnqueueAction(ctx, "n1", stored); err != nil {
				t.Fatal(err)
			}
			if err := st.CompleteAction(ctx, "act-m", types.ActionResult{ActionID: "act-m", OK: true, Output: "earlier"}); err != nil {
				t.Fatal(err)
			}
			res, err := New(st, 0).Execute(ctx, types.Node{Name: "n1"}, tc.act)
			if !tc.differ {
				if err != nil || res == nil || res.Output != "earlier" {
					t.Fatalf("Execute = %+v, %v; want the stored result", res, err)
				}
				return
			}
			if !errors.Is(err, actuator.ErrStoredActionDiffers) || res != nil {
				t.Fatalf("Execute = %+v, %v; want ErrStoredActionDiffers and no result", res, err)
			}
			q, err := st.GetAction(ctx, "act-m")
			if err != nil {
				t.Fatal(err)
			}
			if !q.Done || q.Cancelled || q.Action.Type != stored.Type || len(q.Action.Params) != 3 {
				t.Fatalf("stored row changed: %+v", q)
			}
		})
	}
}
