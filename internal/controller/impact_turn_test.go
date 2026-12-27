// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type timedRequests struct {
	*contextNotifier
	clock *passClock
	ids   []string
	cost  time.Duration
}

func (n *timedRequests) RequestApprovalWithContext(ctx context.Context, inc *types.Incident, step string, ac notify.ApprovalContext) error {
	n.ids = append(n.ids, inc.ID)
	n.clock.add(n.cost)
	return n.contextNotifier.RequestApprovalWithContext(ctx, inc, step, ac)
}

func TestPreviewTurnBeforeFiveHundredParks(t *testing.T) {
	ctx := t.Context()
	c, inc, _, n, clock := impactFixtureClock(t, false)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = checkpoint.Policy{} })
	k := &passClock{t: time.Now()}
	c.turns.now = k.now
	requests := &timedRequests{contextNotifier: n, clock: k, cost: 2 * time.Second}
	c.notifier = requests
	var parks []*types.Incident
	for i := range 500 {
		row := *inc
		row.ID = fmt.Sprintf("park-%03d", i)
		row.Target.Node = row.ID
		if err := c.store.CreateIncident(ctx, &row); err != nil {
			t.Fatal(err)
		}
		parks = append(parks, &row)
	}
	step := &gatedPlaybook().Steps[0]
	visit := func(row *types.Incident) {
		from := row.State
		if err := c.parkForApproval(ctx, row, step, "step requires human approval"); err != nil {
			t.Fatal(err)
		}
		c.recordHold(ctx, row, from)
	}
	// A slow park finishes. Every following park waits before its write.
	c.turns.begin()
	for i, row := range parks {
		visit(row)
		k.add(time.Millisecond)
		if i == 0 {
			continue
		}
		got, err := c.store.GetIncident(ctx, row.ID)
		if err != nil || got.State != types.StateEvaluating || got.ApprovalEpoch != 0 || !got.StateChangedAt.Equal(inc.StateChangedAt) {
			t.Fatalf("park %d started its round: %+v, %v", i, got, err)
		}
		trail, err := c.store.AuditTrail(ctx, row.ID)
		held := types.CurrentHold(trail)
		if err != nil || held == nil || held.Params[types.HeldForParam] != types.HeldForImpactPreview || !strings.Contains(held.Result, "impact preview") {
			t.Fatalf("park %d lacks hold: %v, %v", i, held, err)
		}
	}
	c.turns.walkedAll()
	c.turns.end()
	if len(requests.ids) != 1 || requests.ids[0] != parks[0].ID || len(c.turns.retries.entries) != 499 {
		t.Fatal("one park should complete and 499 should wait")
	}
	// The newest arrives first in the next walk. A previous failed check
	// already used the share. The oldest still gets its reserved turn.
	c.turns.begin()
	c.turns.retries.failed = passRetryBudget
	visit(parks[499])
	visit(parks[1])
	if len(requests.ids) != 2 || requests.ids[1] != parks[1].ID {
		t.Fatalf("reserved turn: %v", requests.ids)
	}
	clock.Advance(time.Minute)
	if _, replayed, err := c.RecomputeImpactPreview(ctx, parks[1].ID, "alice", "key"); err != nil || replayed {
		t.Fatalf("recompute: %v, %v", err, replayed)
	}
	c.turns.end()
	c.turns.begin()
	visit(parks[499])
	if len(requests.ids) != 2 {
		t.Fatal("a later park overtook the longest wait")
	}
	requests.cost = 0
	for _, row := range parks[2:] {
		visit(row)
	}
	c.turns.walkedAll()
	c.turns.end()
	if len(requests.ids) != 500 || len(c.turns.retries.entries) != 0 {
		t.Fatalf("requests %d, waiting %d", len(requests.ids), len(c.turns.retries.entries))
	}
	for i, ac := range n.seen() {
		row := parks[i]
		if requests.ids[i] != row.ID || row.ApprovalEpoch != 1 || ac.ImpactDigest == "" || !ac.Deadline.Equal(row.StateChangedAt.Add(c.runtimeConfig(ctx).ApprovalTTL)) {
			t.Fatalf("round %d: %v %+v", i, requests.ids[i], ac)
		}
		trail, err := c.store.AuditTrail(ctx, row.ID)
		if err != nil || types.CurrentHold(trail) != nil {
			t.Fatalf("park %d still held: %v", i, err)
		}
	}
}

func TestPreviewTurnVisibleOnAdvanceAndOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		c, inc, _, n := impactFixture(t, false)
		c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Impact.Enabled = enabled })
		c.turns.begin()
		c.turns.retries.failed = passRetryBudget
		if err := c.advance(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		c.turns.end()
		trail, err := c.store.AuditTrail(t.Context(), inc.ID)
		if err != nil || (types.CurrentHold(trail) != nil) != enabled {
			t.Fatalf("enabled %t, hold %v, %v", enabled, types.CurrentHold(trail), err)
		}
		if enabled {
			if inc.ApprovalEpoch != 0 || len(n.seen()) != 0 {
				t.Fatal("deferred preview requested approval")
			}
			c.turns.begin()
			if err := c.advance(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			c.turns.end()
		}
		if inc.ApprovalEpoch != 1 || len(n.seen()) != 1 {
			t.Fatal("lost approval request")
		}
	}
}

type previewAuditDeadline struct {
	store.Store
	store.ImpactPreviewStore
	remaining time.Duration
	requested int
	n         *contextNotifier
}

func (s *previewAuditDeadline) PutImpactPreviewWithAudit(ctx context.Context, p *types.ImpactPreview, e *types.AuditEntry) error {
	deadline, _ := ctx.Deadline()
	s.remaining = time.Until(deadline)
	s.requested = len(s.n.seen())
	<-ctx.Done()
	return ctx.Err()
}

func TestPreviewTurnIncludesSeparateAuditDeadline(t *testing.T) {
	c, inc, plat, n := impactFixture(t, false)
	plat.blockOn = map[string]bool{"list": true}
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Impact.Budget = 20 * time.Millisecond; rc.Checkpoint = checkpoint.Policy{} })
	s := &previewAuditDeadline{Store: c.store, ImpactPreviewStore: c.store.(store.ImpactPreviewStore), n: n}
	c.store = s
	c.turns.begin()
	park(t, c, inc)
	c.turns.end()
	if s.remaining < time.Second || s.remaining > 2*time.Second || s.requested != 0 || len(n.seen()) != 1 || c.turns.retries.failed < 2*time.Second {
		t.Fatalf("audit time left %v, requests %d then %d, charged %v", s.remaining, s.requested, len(n.seen()), c.turns.retries.failed)
	}
}

func TestPreviewTurnVisibleAfterAnotherHold(t *testing.T) {
	c, inc, _, _ := impactFixture(t, false)
	ctx := t.Context()
	c.holds.note(inc.ID, heldNote{text: "another hold"})
	c.recordHold(ctx, inc, inc.State)
	c.turns.retries.put(retryKey{"earlier", retryWorkers}, time.Now().Add(-time.Minute), time.Time{})
	for range 2 {
		c.turns.begin()
		c.turns.retries.failed = passRetryBudget
		if err := c.advance(ctx, inc); err != nil {
			t.Fatal(err)
		}
		c.turns.end()
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	held := types.CurrentHold(trail)
	if err != nil || held == nil || held.Params[types.HeldForParam] != types.HeldForImpactPreview || len(trail) != 2 {
		t.Fatalf("want one visible preview wait after the first hold, got %v, %v", held, err)
	}
}

func TestPreviewTurnKeepsTheDecisionUntilTheNextPark(t *testing.T) {
	c, inc, _, n := impactFixture(t, false)
	ctx := t.Context()
	first := park(t, c, inc)
	if err := c.DecideApproval(ctx, inc.ID, "alice", "cli", types.ApprovalApproved, first.ApprovalEpoch, "", ""); err != nil {
		t.Fatal(err)
	}
	repark := func(spent time.Duration) *types.Incident {
		row, err := c.store.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		c.turns.begin()
		c.turns.retries.failed = spent
		if err := c.parkForApproval(ctx, row, &gatedPlaybook().Steps[0], "not executing approved step: changed scope"); err != nil {
			t.Fatal(err)
		}
		c.recordHold(ctx, row, types.StateAwaitingApproval)
		c.turns.end()
		saved, err := c.store.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	waiting := repark(passRetryBudget)
	round, err := c.readApprovalRound(ctx, waiting)
	if err != nil || round.decision == nil || round.decision.Decision != types.ApprovalApproved ||
		waiting.ApprovalEpoch != first.ApprovalEpoch || !waiting.StateChangedAt.Equal(first.StateChangedAt) || len(n.seen()) != 1 {
		t.Fatalf("deferred park changed the decided round: %+v, %v", round, err)
	}
	trail, err := c.store.AuditTrail(ctx, inc.ID)
	if err != nil || types.CurrentHold(trail) == nil {
		t.Fatalf("missing hold: %v", err)
	}
	next := repark(passRetryBudget)
	trail, err = c.store.AuditTrail(ctx, inc.ID)
	if err != nil || types.CurrentHold(trail) != nil || next.ApprovalEpoch != first.ApprovalEpoch+1 || len(n.seen()) != 2 {
		t.Fatalf("reserved park left epoch %d, hold %v: %v", next.ApprovalEpoch, types.CurrentHold(trail), err)
	}
}
