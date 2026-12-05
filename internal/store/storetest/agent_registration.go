// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AgentRegistration checks what an agent registration writes to a node and
// what it leaves to the controller. open returns an empty store.
func AgentRegistration(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	t.Run("GoneNodeRecordsGoOnlyWhenNothingReadsThem", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		gone := time.Date(2026, time.July, 13, 10, 0, 0, 0, time.UTC)
		goneBefore := gone.Add(time.Hour)
		register := func(name, uid string) {
			t.Helper()
			if err := s.UpsertAgentRegistration(ctx, &types.Node{Name: name, UID: uid, AgentLastSeen: gone.Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		markGone := func(name, uid string, at time.Time) {
			t.Helper()
			if err := s.MarkAgentNodeDeleted(ctx, name, uid, at); err != nil {
				t.Fatal(err)
			}
		}
		recorded := []types.IncidentAccelerator{{Resource: "nvidia.com/gpu", Unit: types.DeviceUnitGPU, Count: 1}}
		incident := func(id, node string, state types.IncidentState, accelerators []types.IncidentAccelerator) {
			t.Helper()
			inc := &types.Incident{ID: id, Target: types.Target{Node: node}, Class: types.ClassFellOffBus,
				State: state, OpenedAt: gone, StateChangedAt: gone, UpdatedAt: gone, Accelerators: accelerators}
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"gone", "closed", "recent", "open", "unrecorded", "paused", "live", "reused"} {
			register(name, name+"-uid")
		}
		for _, name := range []string{"gone", "closed", "open", "unrecorded", "paused", "reused"} {
			markGone(name, name+"-uid", gone)
		}
		markGone("recent", "recent-uid", goneBefore.Add(time.Minute))
		if err := s.ApplyNodeConfigPauses(ctx, []string{"paused"}); err != nil {
			t.Fatal(err)
		}
		incident("inc-closed", "closed", types.StateResolved, recorded)
		incident("inc-open", "open", types.StateExecuting, recorded)
		incident("inc-unrecorded", "unrecorded", types.StateResolved, nil)

		listed, err := s.ListGoneNodes(ctx, goneBefore)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, n := range listed {
			names = append(names, n.Name)
		}
		if want := []string{"closed", "gone", "reused"}; !reflect.DeepEqual(names, want) {
			t.Fatalf("ListGoneNodes = %v, want %v", names, want)
		}

		// A new machine under a reused name registers: the row is its now.
		register("reused", "reused-new-uid")
		for _, tc := range []struct {
			name, uid string
			want      bool
		}{
			{"gone", "other-uid", false},
			{"reused", "reused-uid", false},
			{"recent", "recent-uid", false},
			{"open", "open-uid", false},
			{"unrecorded", "unrecorded-uid", false},
			{"paused", "paused-uid", false},
			{"live", "live-uid", false},
			{"gone", "gone-uid", true},
			{"closed", "closed-uid", true},
		} {
			deleted, err := s.DeleteGoneNode(ctx, tc.name, tc.uid, goneBefore)
			if err != nil || deleted != tc.want {
				t.Fatalf("DeleteGoneNode(%s, %s) = %v, %v; want %v", tc.name, tc.uid, deleted, err, tc.want)
			}
		}
		left, err := s.ListRetainedNodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		names = names[:0]
		for _, n := range left {
			names = append(names, n.Name+"/"+n.UID)
		}
		want := []string{"live/live-uid", "open/open-uid", "paused/paused-uid", "recent/recent-uid", "reused/reused-new-uid", "unrecorded/unrecorded-uid"}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("rows left = %v, want %v", names, want)
		}
	})

	t.Run("UpsertAgentRegistrationInsertsAgentNode", func(t *testing.T) {
		st := open(t)
		lastSeen := time.Date(2026, time.July, 13, 10, 11, 12, 345, time.UTC)
		registration := &types.Node{
			Name: "agent-new",
			UID:  "server-derived-node-uid",
			GPUs: []types.GPUInfo{
				{Index: 0, UUID: "GPU-new", Model: "test-model"},
			},
			BootID:        "boot-new",
			AgentLastSeen: lastSeen,
			// These fields are deliberately populated to prove that registration
			// cannot smuggle controller-owned values into a new row.
			Platform: "smuggled",
			Labels:   map[string]string{"smuggled": "true"},
			SSHAddr:  "smuggled:22",
			BMCAddr:  "smuggled-bmc",
			Paused:   true,
		}

		if err := st.UpsertAgentRegistration(context.Background(), registration); err != nil {
			t.Fatalf("UpsertAgentRegistration() error = %v", err)
		}

		got, err := st.GetNode(context.Background(), registration.Name)
		if err != nil {
			t.Fatalf("GetNode() error = %v", err)
		}
		if got.Platform != "agent" {
			t.Errorf("Platform = %q, want agent", got.Platform)
		}
		if got.UID != registration.UID {
			t.Errorf("UID = %q, want server-stamped %q", got.UID, registration.UID)
		}
		if len(got.Labels) != 0 || got.SSHAddr != "" || got.BMCAddr != "" || got.Paused {
			t.Errorf("controller-owned fields were inserted from registration: %+v", got)
		}
		if !reflect.DeepEqual(got.GPUs, registration.GPUs) {
			t.Errorf("GPUs = %#v, want %#v", got.GPUs, registration.GPUs)
		}
		if got.BootID != registration.BootID {
			t.Errorf("BootID = %q, want %q", got.BootID, registration.BootID)
		}
		if !got.AgentLastSeen.Equal(lastSeen) {
			t.Errorf("AgentLastSeen = %s, want %s", got.AgentLastSeen, lastSeen)
		}
	})

	t.Run("UpsertAgentRegistrationPreservesControllerOwnedFields", func(t *testing.T) {
		st := open(t)
		ctx := context.Background()
		originalLastSeen := time.Date(2026, time.July, 12, 1, 2, 3, 0, time.UTC)
		original := &types.Node{
			Name:          "managed-node",
			UID:           "controller-node-uid",
			Platform:      "baremetal",
			Labels:        map[string]string{"rack": "r42", "owner": "ops"},
			SSHAddr:       "10.0.0.42:22",
			BMCAddr:       "10.1.0.42",
			GPUs:          []types.GPUInfo{{Index: 0, UUID: "GPU-old"}},
			BootID:        "boot-old",
			Paused:        true,
			AgentLastSeen: originalLastSeen,
		}
		if err := st.UpsertNode(ctx, original); err != nil {
			t.Fatalf("UpsertNode() error = %v", err)
		}

		refreshedLastSeen := time.Date(2026, time.July, 13, 4, 5, 6, 789, time.UTC)
		registration := &types.Node{
			Name:          original.Name,
			Platform:      "agent",
			Labels:        map[string]string{"overwrite": "attempt"},
			SSHAddr:       "overwrite:22",
			BMCAddr:       "overwrite-bmc",
			GPUs:          []types.GPUInfo{{Index: 1, UUID: "GPU-new", Model: "new-model"}},
			BootID:        "boot-new",
			Paused:        false,
			AgentLastSeen: refreshedLastSeen,
		}
		if err := st.UpsertAgentRegistration(ctx, registration); err != nil {
			t.Fatalf("UpsertAgentRegistration() error = %v", err)
		}

		got, err := st.GetNode(ctx, original.Name)
		if err != nil {
			t.Fatalf("GetNode() error = %v", err)
		}
		if got.Platform != original.Platform || !reflect.DeepEqual(got.Labels, original.Labels) ||
			got.SSHAddr != original.SSHAddr || got.BMCAddr != original.BMCAddr || got.Paused != original.Paused {
			t.Errorf("controller-owned fields changed: got %+v, original %+v", got, original)
		}
		if got.UID != original.UID {
			t.Errorf("UID = %q, want preserved %q when registration has no server identity", got.UID, original.UID)
		}
		if !reflect.DeepEqual(got.GPUs, registration.GPUs) {
			t.Errorf("GPUs = %#v, want %#v", got.GPUs, registration.GPUs)
		}
		if got.BootID != registration.BootID {
			t.Errorf("BootID = %q, want %q", got.BootID, registration.BootID)
		}
		if !got.AgentLastSeen.Equal(refreshedLastSeen) {
			t.Errorf("AgentLastSeen = %s, want %s", got.AgentLastSeen, refreshedLastSeen)
		}
	})

	t.Run("UpsertNodePreservesKnownUIDWhenInventoryRefreshHasNone", func(t *testing.T) {
		st := open(t)
		ctx := context.Background()
		if err := st.UpsertNode(ctx, &types.Node{
			Name: "node-a", UID: "immutable-node-uid", Platform: "kubernetes",
			Labels: map[string]string{"accelerator": "nvidia"},
		}); err != nil {
			t.Fatalf("initial UpsertNode() error = %v", err)
		}
		if err := st.UpsertNode(ctx, &types.Node{
			Name: "node-a", Platform: "config", Labels: map[string]string{"rack": "r42"},
		}); err != nil {
			t.Fatalf("UID-less UpsertNode() error = %v", err)
		}
		got, err := st.GetNode(ctx, "node-a")
		if err != nil {
			t.Fatalf("GetNode() error = %v", err)
		}
		if got.UID != "immutable-node-uid" {
			t.Fatalf("UID = %q, want preserved immutable identity", got.UID)
		}
	})

	// Round-7 item C: agent_arming is agent-owned and written through
	// UNCONDITIONALLY at registration — including reverting to unknown (”) when
	// a registration carries no declaration (agent downgrade, v1 protocol) — and
	// the platform inventory refresh (UpsertNode) must never clobber it.
	t.Run("AgentArmingWriteThroughAndInventoryPreservation", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()

		if err := s.UpsertAgentRegistration(ctx, &types.Node{
			Name: "n1", AgentLastSeen: time.Now(), AgentArming: types.AgentArmingArmed,
		}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.GetNode(ctx, "n1"); err != nil || n.AgentArming != types.AgentArmingArmed {
			t.Fatalf("after armed registration: %+v, %v", n, err)
		}

		// Platform inventory refresh must not touch the agent-owned fact.
		if err := s.UpsertNode(ctx, &types.Node{Name: "n1", Platform: "kubernetes", Labels: map[string]string{"a": "b"}}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.GetNode(ctx, "n1"); err != nil || n.AgentArming != types.AgentArmingArmed {
			t.Fatalf("inventory refresh clobbered arming: %+v, %v", n, err)
		}

		// A registration with no declaration reverts to unknown: a stale 'armed'
		// surviving an agent downgrade would be a stale-authority bug.
		if err := s.UpsertAgentRegistration(ctx, &types.Node{Name: "n1", AgentLastSeen: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.GetNode(ctx, "n1"); err != nil || n.AgentArming != types.AgentArmingUnknown {
			t.Fatalf("undeclared registration must revert to unknown: %+v, %v", n, err)
		}
	})
}
