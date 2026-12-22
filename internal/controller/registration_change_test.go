// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestAgentRegistersBeforeInventorySweep(t *testing.T) {
	for _, tc := range []struct {
		name, live, pin string
		readErr         error
		marked, accept  bool
	}{
		{"before-mark", "second", "first", nil, false, true},
		{"before-mark-no-pin", "second", "", nil, false, true},
		{"after-mark", "second", "first", nil, true, true},
		{"after-mark-no-pin", "second", "", nil, true, true},
		{"old-request", "first", "first", nil, false, false},
		{"third-machine", "third", "first", nil, false, false},
		{"no-node", "", "first", nil, false, false},
		{"unreadable", "second", "first", errors.New("API unavailable"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, p := inventoryFixture(t)
			c.platform = &liveRepairInventory{inventoryPlatform: p, uid: tc.live, readErr: tc.readErr}
			ctx := t.Context()
			now := time.Now().UTC()
			old := &types.Node{Name: "worker", UID: "first", AgentLastSeen: now, GPUs: make([]types.GPUInfo, 2)}
			if err := st.UpsertAgentRegistration(ctx, old); err != nil {
				t.Fatal(err)
			}
			inc := incident("h", types.ClassFellOffBus, old.Name, "", types.StateResolved, now.Add(-2*time.Hour), now.Add(-time.Hour))
			inc.RepairNodeUID = tc.pin
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if tc.marked {
				if err := st.MarkAgentNodeDeleted(ctx, old.Name, old.UID, now); err != nil {
					t.Fatal(err)
				}
			}
			_, err := c.RegisterNode(httptest.NewRequestWithContext(ctx, "POST", "/", nil), types.AgentRegistration{Name: old.Name, NodeUID: "second", GPUs: make([]types.GPUInfo, 4)})
			if (err == nil) != tc.accept {
				t.Fatalf("registration error %v, want accepted=%v", err, tc.accept)
			}
			wantUID, wantGPUs := "first", 2
			if tc.accept {
				wantUID, wantGPUs = "second", 4
			}
			if n, err := st.GetNode(ctx, old.Name); err != nil || n.UID != wantUID || len(n.GPUs) != wantGPUs || n.DeletedAt != nil {
				t.Fatalf("registration %+v, %v", n, err)
			}
			if h, err := st.GetIncident(ctx, inc.ID); err != nil || (h.DeletedNodeGPUs != nil) != tc.accept || tc.accept && *h.DeletedNodeGPUs != 2 {
				t.Fatalf("incident %+v, %v", h, err)
			}
			if r, err := c.RecoveryReport(ctx, 3*time.Hour); err != nil || r.DegradedGPUHours != 2 || r.AssumedSingleGPU != 0 {
				t.Fatalf("report %+v, %v", r, err)
			}
		})
	}
}

func TestIncidentOpensOnObservedNode(t *testing.T) {
	for _, tc := range []struct {
		name, stored, live, cached, wantUID string
		cloud, failed, marked, copyGPUs     bool
	}{
		{"different", "first", "second", "first", "second", false, false, true, false},
		{"cloud", "first", "second", "", "second", true, false, true, false},
		{"synced", "first", "", "second", "second", false, true, false, false},
		{"unreadable-no-inventory", "first", "", "", "first", false, true, false, false},
		{"never-seen", "", "", "", "", false, false, false, false},
		{"synced-same", "first", "", "first", "first", false, true, false, true},
		{"same", "first", "first", "second", "first", false, false, false, true},
		{"same-cloud", "first", "first", "", "first", true, false, false, true},
		{"no-registration", "", "second", "", "second", false, false, false, false},
		{"not-found", "first", "", "stale", "first", false, false, false, false},
		{"not-found-cloud", "first", "", "stale", "first", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, p := inventoryFixture(t)
			ctx := t.Context()
			if tc.stored != "" {
				n := &types.Node{Name: "worker", UID: tc.stored, AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{UUID: "GPU-old", Model: "NVIDIA H100"}}}
				if err := st.UpsertAgentRegistration(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cached != "" {
				c.inventory.rememberUIDs([]types.Node{{Name: "worker", UID: tc.cached}})
			}
			if tc.cloud {
				m := &machines{uids: map[string]string{}}
				if tc.live != "" {
					m.uids["worker"] = tc.live
				}
				c.platform = &replacedNodePlatform{machines: m}
			} else {
				live := &liveRepairInventory{inventoryPlatform: p, uid: tc.live}
				if tc.failed {
					live.readErr = errors.New("read failed")
				}
				c.platform = live
			}
			sig := signal(types.ClassFellOffBus, "worker", "")
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			inc, err := st.GetOpenIncident(ctx, sig.Target, sig.Class)
			if err != nil {
				t.Fatal(err)
			}
			if inc.RepairNodeUID != tc.wantUID || (len(inc.Accelerators) != 0) != tc.copyGPUs {
				t.Errorf("UID %q accelerators %+v", inc.RepairNodeUID, inc.Accelerators)
			}
			if (inc.CloudIdentity != nil) != (tc.cloud && tc.live != "") || inc.CloudIdentity != nil && inc.CloudIdentity.NodeUID != tc.wantUID {
				t.Errorf("cloud identity %+v", inc.CloudIdentity)
			}
			if tc.stored != "" {
				n, err := st.GetNode(ctx, "worker")
				if err != nil || (n.DeletedAt != nil) != tc.marked {
					t.Fatalf("registration %+v, %v", n, err)
				}
			}
		})
	}
}

// Even a matching live UID cannot make a deleted registration's GPUs current.
func TestIncidentOpensWithoutDevicesFromDeletedRegistration(t *testing.T) {
	ctx := t.Context()
	c, st, p := inventoryFixture(t)
	n := &types.Node{
		Name: "worker", UID: "first", AgentLastSeen: time.Now(),
		GPUs: []types.GPUInfo{{UUID: "GPU-old", Model: "NVIDIA H100"}},
	}
	if err := st.UpsertAgentRegistration(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(ctx, n.Name, n.UID, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.platform = &liveRepairInventory{inventoryPlatform: p, uid: n.UID}
	sig := signal(types.ClassFellOffBus, n.Name, "")
	if err := c.ingest(ctx, sig); err != nil {
		t.Fatal(err)
	}
	inc, err := st.GetOpenIncident(ctx, sig.Target, sig.Class)
	if err != nil {
		t.Fatal(err)
	}
	if inc.RepairNodeUID != n.UID || len(inc.Accelerators) != 0 {
		t.Errorf("UID %q, accelerators %+v, want UID %q and no accelerators", inc.RepairNodeUID, inc.Accelerators, n.UID)
	}
}

type registrationLookup struct{ *liveRepairInventory }

func (p registrationLookup) NodeExists(context.Context, string) (bool, error) {
	return p.uid != "", nil
}

func TestLastKnownNodeAtOpen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
		marked  bool
	}{
		{"not-found", nil, false},
		{"read-failed", errors.New("read failed"), false},
		{"retained", nil, true},
		{"retained-read-failed", errors.New("read failed"), true},
	} {
		for _, outcome := range []string{"gone", "new-heartbeat"} {
			t.Run(tc.name+"/"+outcome, func(t *testing.T) {
				ctx := t.Context()
				c, st, p := inventoryFixture(t)
				live := &liveRepairInventory{inventoryPlatform: p, readErr: tc.readErr}
				c.platform = registrationLookup{live}
				old := &types.Node{Name: "worker", UID: "first", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{UUID: "GPU-old", Model: "NVIDIA H100"}}}
				if err := st.UpsertAgentRegistration(ctx, old); err != nil {
					t.Fatal(err)
				}
				if tc.marked {
					if err := st.MarkAgentNodeDeleted(ctx, old.Name, old.UID, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				sig := signal(types.ClassFellOffBus, old.Name, "")
				if err := c.ingest(ctx, sig); err != nil {
					t.Fatal(err)
				}
				inc, err := st.GetOpenIncident(ctx, sig.Target, sig.Class)
				if err != nil {
					t.Fatal(err)
				}
				if inc.RepairNodeUID != old.UID || len(inc.Accelerators) != 0 {
					t.Errorf("UID %q, accelerators %+v", inc.RepairNodeUID, inc.Accelerators)
				}
				live.readErr = nil
				if outcome == "gone" {
					c.resolveIncidentsOnVanishedNodes(ctx)
					trail, err := st.AuditTrail(ctx, inc.ID)
					if err != nil || len(trail) == 0 {
						t.Fatalf("audit %v, %v", trail, err)
					}
					last := trail[len(trail)-1]
					if last.Action != "node-replaced" || !strings.Contains(last.Result, "no longer exists") {
						t.Fatalf("closure %s: %s", last.Action, last.Result)
					}
					return
				}
				inc.State, inc.StateChangedAt = types.StateVerifying, time.Now().Add(-time.Second)
				live.uid = "second"
				req := httptest.NewRequestWithContext(ctx, "POST", "/", nil)
				if _, err := c.RegisterNode(req, types.AgentRegistration{Name: old.Name, NodeUID: live.uid, GPUs: make([]types.GPUInfo, 2)}); err != nil {
					t.Fatal(err)
				}
				if node, err := st.GetNode(ctx, old.Name); err != nil || node.UID != live.uid || !node.AgentLastSeen.After(inc.StateChangedAt) {
					t.Fatalf("new registration %+v, %v", node, err)
				}
				if ok, why := c.verifyRuntimeEvidence(ctx, inc); ok || why != "the node identity could not be confirmed" {
					t.Fatalf("verified=%t, reason %q", ok, why)
				}
			})
		}
	}
}
