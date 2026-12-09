// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestConcurrentNodeRemediationClaims(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	ids := []string{"incident-a", "incident-b"}
	for _, id := range ids {
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			inc := testIncident(id)
			inc.RepairNodeUID = "uid-a"
			if id == ids[1] {
				inc.Class = types.ClassFellOffBus
			}
			return tx.CreateIncident(ctx, inc)
		}); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		owner string
		err   error
	}
	results := make(chan result, len(ids))
	start := make(chan struct{})
	for _, id := range ids {
		go func(id string) {
			<-start
			var owner string
			err := s.WithTx(ctx, func(tx store.Tx) error {
				inc, err := tx.GetIncident(ctx, id)
				if err != nil {
					return err
				}
				if inc.RepairNodeUID != "uid-a" {
					return fmt.Errorf("stored repair UID = %q", inc.RepairNodeUID)
				}
				owner, err = tx.ClaimNodeRemediation(ctx, "node-a", inc.RepairNodeUID, id, time.Now())
				return err
			})
			results <- result{owner, err}
		}(id)
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("claim errors: %v, %v", first.err, second.err)
	}
	if first.owner != second.owner || (first.owner != ids[0] && first.owner != ids[1]) {
		t.Fatalf("unexpected owners: %q and %q", first.owner, second.owner)
	}

	follower := ids[0]
	if follower == first.owner {
		follower = ids[1]
	}
	entries, err := s.AuditTrail(ctx, follower)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Params["owner_id"] != first.owner {
		t.Fatalf("unexpected follower trail: %+v", entries)
	}
}

// A follower of a node repair checks the owner's outcome, in the owner's
// record and audit, after the owner ended. Audit retention keeps a terminal
// owner while a follower that has not ended links to it: pruning the owner
// drops the link with it, and the follower then claims the node as its own
// repair. Once the follower ends, the owner ages out like any other incident.
func TestPruneKeepsRepairOwnerWhileFollowerWaits(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	claim := func(id string) string {
		t.Helper()
		var owner string
		if err := s.WithTx(ctx, func(tx store.Tx) error {
			var err error
			owner, err = tx.ClaimNodeRemediation(ctx, "node-a", "uid-a", id, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	for _, id := range []string{"owner", "follower"} {
		inc := testIncident(id)
		if id == "owner" {
			inc.Target.GPUUUID = ""
		}
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if got := claim(id); got != "owner" {
			t.Fatalf("initial owner for %s = %q", id, got)
		}
	}
	// The owner ended its repair two days ago; the follower still waits.
	if err := s.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseNodeRemediation(ctx, "owner") }); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAudit(ctx, &types.AuditEntry{IncidentID: "owner", Time: time.Now(), FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve"}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
	if _, err := s.SQL.Exec(`UPDATE incidents SET state='RESOLVED', updated_at=$1 WHERE id='owner'`, old); err != nil {
		t.Fatal(err)
	}

	stats, err := s.Prune(ctx, 0, 24*time.Hour)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.Incidents != 0 || stats.Audit != 0 {
		t.Fatalf("prune stats = %+v, want the owner and its audit kept while the follower waits", stats)
	}
	if got := claim("follower"); got != "owner" {
		t.Fatalf("owner after prune = %q, want the follower still linked to the owner", got)
	}

	if _, err := s.SQL.Exec(`UPDATE incidents SET state='RESOLVED' WHERE id='follower'`); err != nil {
		t.Fatal(err)
	}
	if stats, err = s.Prune(ctx, 0, 24*time.Hour); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if stats.Incidents != 1 || stats.Audit != 1 {
		t.Fatalf("prune stats = %+v, want the owner and its audit row gone once the follower ended", stats)
	}
	if _, err := s.GetIncident(ctx, "owner"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("owner after the follower ended: %v, want ErrNotFound", err)
	}
}

// The postgres half of the sqlite listing test, without a step guard: the
// guards outlive the truncation between tests.
func TestListRepairClaimsGivesEachOwnerWithItsStatePG(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	for id, state := range map[string]types.IncidentState{"closed": types.StateResolved, "open": types.StateEvaluating, "waiting": types.StateEvaluating,
		"vanished": types.StateResolved, "waiting-vanished": types.StateEvaluating} {
		inc := testIncident(id)
		inc.Target.GPUUUID = id
		inc.State = state
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithTx(ctx, func(tx store.Tx) error {
		for _, claim := range []struct{ node, uid, id string }{{"n1", "u1", "closed"}, {"n2", "u2", "open"}, {"n1", "u1", "waiting"}, {"n4", "u4", "vanished"}, {"n4", "u4", "waiting-vanished"}} {
			if _, err := tx.ClaimNodeRemediation(ctx, claim.node, claim.uid, claim.id, time.Now()); err != nil {
				return err
			}
		}
		return tx.ReleaseVanishedRepairNode(ctx, "n4", "u4")
	})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.ListRepairClaims(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.RepairClaim{
		{Node: "n1", NodeUID: "u1", IncidentID: "closed", State: types.StateResolved},
		{Node: "n2", NodeUID: "u2", IncidentID: "open", State: types.StateEvaluating},
		{IncidentID: "vanished", State: types.StateResolved},
	}
	if !slices.Equal(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
}

// The postgres half of the sqlite listing test.
func TestListHeldRepairStepsGivesNodeStepsWithoutANodeClaimPG(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	for id, state := range map[string]types.IncidentState{"step-only": types.StateResolved, "both": types.StateResolved,
		"device": types.StateResolved, "open": types.StateEvaluating} {
		inc := testIncident(id)
		inc.Target.GPUUUID = id
		inc.State = state
		if err := s.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	err := s.WithTx(ctx, func(tx store.Tx) error {
		if _, err := tx.ClaimNodeRemediation(ctx, "n2", "u2", "both", time.Now()); err != nil {
			return err
		}
		for _, claim := range []struct {
			node, uid, id string
			device        bool
		}{{"n1", "u1", "step-only", false}, {"n2", "u2", "both", false}, {"n3", "u3", "device", true}, {"n4", "u4", "open", false}} {
			if ok, err := tx.ClaimRepairStep(ctx, claim.node, claim.uid, claim.id, "", claim.device, time.Now()); err != nil || !ok {
				return fmt.Errorf("claim of %s admitted %v: %v", claim.id, ok, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.ListHeldRepairSteps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.RepairClaim{
		{Node: "n4", NodeUID: "u4", IncidentID: "open", State: types.StateEvaluating},
		{Node: "n1", NodeUID: "u1", IncidentID: "step-only", State: types.StateResolved},
	}
	if !slices.Equal(claims, want) {
		t.Fatalf("claims = %+v, want %+v", claims, want)
	}
}
