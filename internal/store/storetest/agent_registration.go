// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AgentRegistration checks what an agent registration writes to a node and
// what it leaves to the controller. open returns an empty store.
func AgentRegistration(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	t.Run("DeletedNodeUIDsAtMark", func(t *testing.T) { deletedNodeUIDs(t, open(t), "old", false) })
	t.Run("DeletedNodeUIDsAtRemoval", func(t *testing.T) { deletedNodeUIDs(t, open(t), "old", true) })
	t.Run("DeletedNodeWithoutUID", func(t *testing.T) { deletedNodeUIDs(t, open(t), "", false) })
	t.Run("GoneNodeKeepRules", func(t *testing.T) { goneNodeKeepRules(t, open) })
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
		if want := []string{"closed", "gone", "reused", "unrecorded"}; !reflect.DeepEqual(names, want) {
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
			{"unrecorded", "unrecorded-uid", true},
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
		want := []string{"live/live-uid", "open/open-uid", "paused/paused-uid", "recent/recent-uid", "reused/reused-new-uid"}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("rows left = %v, want %v", names, want)
		}
	})

	t.Run("MarkDeletedSavesOnlyTheMissingCountForThatRegistration", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		now := time.Now().UTC()
		node := &types.Node{Name: "worker", UID: "original", GPUs: make([]types.GPUInfo, 4), AgentLastSeen: now}
		if err := s.UpsertAgentRegistration(ctx, node); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ id, uid, gpu string }{
			{"wide", node.UID, ""}, {"device", node.UID, "GPU-1"}, {"other", "older", ""},
		} {
			inc := &types.Incident{ID: tc.id, Target: types.Target{Node: node.Name, GPUUUID: tc.gpu},
				RepairNodeUID: tc.uid, Class: types.ClassFellOffBus, State: types.StateResolved,
				OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
		}
		before, err := s.GetIncident(ctx, "wide")
		if err != nil {
			t.Fatal(err)
		}
		for _, uid := range []string{"stale", node.UID} {
			if err := s.MarkAgentNodeDeleted(ctx, node.Name, uid, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"wide", "device", "other"} {
				inc, err := s.GetIncident(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				want := uid == node.UID && id == "wide"
				if want != (inc.DeletedNodeGPUs != nil) || want && *inc.DeletedNodeGPUs != 4 ||
					!inc.UpdatedAt.Equal(before.UpdatedAt) || inc.Version != before.Version || len(inc.Accelerators) != 0 {
					t.Fatalf("after mark for %s: unexpected incident %+v", uid, inc)
				}
			}
		}
	})

	t.Run("ReplaceActiveRegistration", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		now := time.Now().UTC()
		old := &types.Node{Name: "worker", UID: "old", GPUs: make([]types.GPUInfo, 2), AgentLastSeen: now}
		next := &types.Node{Name: old.Name, UID: "new", GPUs: make([]types.GPUInfo, 4), AgentLastSeen: now}
		if err := s.UpsertAgentRegistration(ctx, old); err != nil {
			t.Fatal(err)
		}
		SeedDeletedNodePins(t, s.SQL, now)
		if err := s.UpsertAgentRegistration(ctx, next); !errors.Is(err, store.ErrRegistrationChanged) {
			t.Fatalf("unconfirmed replacement returned %v", err)
		}
		if err := s.ReplaceAgentRegistration(ctx, "another", next); !errors.Is(err, store.ErrRegistrationChanged) {
			t.Fatalf("wrong predecessor returned %v", err)
		}
		if inc, err := s.GetIncident(ctx, "unpinned"); err != nil || inc.DeletedNodeGPUs != nil {
			t.Fatalf("unconfirmed replacement saved a count: %+v, %v", inc, err)
		}
		if err := s.ReplaceAgentRegistration(ctx, old.UID, next); err != nil {
			t.Fatal(err)
		}
		CheckDeletedNodePins(t, s, old.UID)
		// Another registration took the name between our read and our write.
		late := &types.Node{Name: old.Name, UID: "late", AgentLastSeen: now}
		if err := s.ReplaceAgentRegistration(ctx, old.UID, late); !errors.Is(err, store.ErrRegistrationChanged) {
			t.Fatalf("late replacement returned %v", err)
		}
		if n, err := s.GetNode(ctx, old.Name); err != nil || n.UID != next.UID || n.DeletedAt != nil || len(n.GPUs) != 4 {
			t.Fatalf("registration after replacement: %+v, %v", n, err)
		}
	})

	t.Run("DeletedNodeGPUsSurviveNameReuseWithoutIncidentUID", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		now := time.Now().UTC()
		mark := func(uid string, count int, at time.Time) {
			t.Helper()
			node := &types.Node{Name: "worker", UID: uid, GPUs: make([]types.GPUInfo, count), AgentLastSeen: at}
			if err := s.UpsertAgentRegistration(ctx, node); err != nil {
				t.Fatal(err)
			}
			// Neither incident pins a UID, so both match the replacement by name.
			inc := &types.Incident{ID: "inc-" + uid, Target: types.Target{Node: node.Name}, Class: types.ClassFellOffBus,
				State: types.StateResolved, OpenedAt: at, UpdatedAt: at, StateChangedAt: at}
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkAgentNodeDeleted(ctx, node.Name, uid, at); err != nil {
				t.Fatal(err)
			}
		}
		check := func(id string, want int) {
			t.Helper()
			inc, err := s.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if inc.DeletedNodeGPUs == nil {
				t.Fatalf("%s has no saved GPU count, want %d", id, want)
			}
			if got := *inc.DeletedNodeGPUs; got != want {
				t.Errorf("%s saved GPU count = %d, want %d", id, got, want)
			}
		}
		mark("old", 2, now)
		check("inc-old", 2)
		mark("new", 4, now.Add(time.Hour))
		if deleted, err := s.DeleteGoneNode(ctx, "worker", "new", now.Add(2*time.Hour)); err != nil || !deleted {
			t.Fatalf("DeleteGoneNode = %v, %v, want true, nil", deleted, err)
		}
		check("inc-old", 2)
		check("inc-new", 4)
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

// Each guard must hold both when looking for candidates and when removing
// one from an earlier list. Clearing it does not restart the deletion clock.
func goneNodeKeepRules(t *testing.T, open func(*testing.T) *sqlcore.Core) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name             string
		state            types.IncidentState
		paused, follower bool
		successor        *types.SuccessorRecord
		removeFirst      *types.RemoveFirstRecord
		cooldown         time.Duration
	}{
		{name: "OpenIncident", state: types.StateOpen},
		{name: "NeedsHuman", state: types.StateNeedsHuman},
		{name: "Paused", paused: true},
		{name: "WaitingRepairFollower", follower: true},
		{name: "OpenSuccessor", successor: &types.SuccessorRecord{}},
		{name: "PendingSuccessorNotice", successor: &types.SuccessorRecord{Outcome: types.SuccessorReleased, NoticeState: types.SuccessorNoticePending}},
		{name: "KeptSuccessor", successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver}},
		{name: "RemoveFirstOpen", removeFirst: &types.RemoveFirstRecord{}},
		{name: "RemoveFirstUnsettled", removeFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Pool: "pool"}, Outcome: types.RemoveFirstNeedsOperator}},
		{name: "LongerCooldown", cooldown: 40 * day},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := open(t)
			now := time.Now().UTC()
			marked := now.Add(-31 * day)
			cutoff := now.Add(-max(30*day, tc.cooldown))
			n := &types.Node{Name: "worker", UID: "old", AgentLastSeen: marked}
			if err := s.UpsertAgentRegistration(ctx, n); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkAgentNodeDeleted(ctx, n.Name, n.UID, marked); err != nil {
				t.Fatal(err)
			}
			inc := &types.Incident{ID: "owner", Target: types.Target{Node: n.Name}, Class: types.ClassFellOffBus,
				State: types.StateResolved, OpenedAt: marked, UpdatedAt: marked, Successor: tc.successor, RemoveFirst: tc.removeFirst}
			if tc.state != "" {
				inc.State = tc.state
			}
			if err := s.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if tc.paused {
				if err := s.ApplyNodeConfigPauses(ctx, []string{n.Name}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.follower {
				// A distinct target isolates the persisted dependency from
				// the independent open-incident guard on the owner's name.
				follower := &types.Incident{ID: "waiting", Target: types.Target{Node: "other"}, Class: inc.Class, State: types.StateVerifying, OpenedAt: marked, UpdatedAt: marked}
				if err := s.CreateIncident(ctx, follower); err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{inc.ID, follower.ID} {
					if owner, err := s.ClaimNodeRemediation(ctx, n.Name, n.UID, id, marked); err != nil || owner != inc.ID {
						t.Fatalf("owner for %s = %q, %v", id, owner, err)
					}
				}
				if err := s.ReleaseNodeRemediation(ctx, inc.ID); err != nil {
					t.Fatal(err)
				}
				inc = follower
			}
			if listed, err := s.ListGoneNodes(ctx, cutoff); err != nil || len(listed) != 0 {
				t.Fatalf("listed while held = %v, %v", listed, err)
			}
			if deleted, err := s.DeleteGoneNode(ctx, n.Name, n.UID, cutoff); err != nil || deleted {
				t.Fatalf("deleted while held = %v, %v", deleted, err)
			}
			switch {
			case tc.paused:
				if err := s.ApplyNodeConfigPauses(ctx, nil); err != nil {
					t.Fatal(err)
				}
			case tc.cooldown > 0:
				cutoff = marked // the later minimum age has now elapsed
			default:
				inc.State, inc.Successor, inc.RemoveFirst, inc.UpdatedAt = types.StateResolved, nil, nil, now
				if err := s.UpdateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
			}
			if listed, err := s.ListGoneNodes(ctx, cutoff); err != nil || len(listed) != 1 || listed[0].Name != n.Name {
				t.Fatalf("listed after release = %v, %v", listed, err)
			}
			if deleted, err := s.DeleteGoneNode(ctx, n.Name, n.UID, cutoff); err != nil || !deleted {
				t.Fatalf("deleted after release = %v, %v", deleted, err)
			}
		})
	}
}
