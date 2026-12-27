// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestWithdrawalNeedsItsNotice(t *testing.T) {
	for _, why := range []string{"confirmed", "provider", "legacy"} {
		t.Run(why+"/sqlite", func(t *testing.T) {
			st := noticeStore(t)
			checkWithdrawalNotice(t, st, st.Core, why)
		})
		t.Run(why+"/postgres", func(t *testing.T) {
			dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("PostgreSQL test DSN not set")
			}
			st, err := postgres.Open(t.Context(), storetest.PostgresSchema(t, dsn))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			checkWithdrawalNotice(t, st, st.Core, why)
		})
	}
}

func checkWithdrawalNotice(t *testing.T, base store.Store, st *sqlcore.Core, why string) {
	ctx := t.Context()
	now := time.Now()
	inc := &types.Incident{ID: "inc-2", Target: types.Target{Node: "n1"}, Class: types.ClassECCDBE, State: types.StateAwaitingApproval, ApprovalEpoch: 1, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordApproval(ctx, &types.Approval{IncidentID: inc.ID, StepName: "cordon", Decision: types.ApprovalRequested, Actor: "system", Channel: "system", At: now, ParkEpoch: 1}); err != nil {
		t.Fatal(err)
	}
	for _, row := range []*types.AuditEntry{
		{Action: "cordon", FromState: types.StateEvaluating, Params: map[string]string{parkKindParam: parkKindUnconfirmed, approvalRoundParam: "1"}},
		{Action: evidence.AuditAction, FromState: inc.State, Params: map[string]string{"incident_evidence": `{"observed_at":"2026-11-18T12:00:00Z","fault_location":{"location":"this-node"}}`}},
		{Action: evidence.ConfirmAction, FromState: inc.State, Params: map[string]string{"source": string(types.SourceAgentEvent)}},
	} {
		row.IncidentID, row.Time, row.Actor, row.ToState = inc.ID, now, "system", inc.State
		if err := st.AppendAudit(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddPendingNotice(ctx, &store.PendingNotice{IncidentID: inc.ID, Kind: "opened", State: types.StateOpen, DedupKey: "opening"}); err != nil {
		t.Fatal(err)
	}
	n := &noticeChannel{}
	controller := func() *Controller {
		return New(base, nil, nil, safety.NewGate(safety.Limits{}), nil, nil, nil, n, slog.Default())
	}
	c := controller()
	if why == "legacy" {
		if _, ok, err := st.DecideApprovalRound(ctx, &types.Approval{IncidentID: inc.ID, StepName: "cordon", Decision: types.ApprovalWithdrawn, Actor: "system", At: now, ParkEpoch: 1}, nil); err != nil || !ok {
			t.Fatalf("legacy withdrawal: %v %v", ok, err)
		}
	}
	attempt := func() error {
		switch why {
		case "provider":
			return c.holdForProvider(ctx, inc, "held", cloud.HoldUnconfirmed, nil)
		case "legacy":
			return c.announceWithdrawal(ctx, inc, "cordon")
		}
		_, err := c.withdrawUnconfirmedRound(ctx, inc)
		return err
	}
	check := func(want int) {
		t.Helper()
		d, err := st.FirstApprovalDecision(ctx, inc.ID, 1)
		if want == 0 && why != "legacy" {
			if !errors.Is(err, store.ErrNotFound) {
				t.Errorf("decision without notice: %+v, %v", d, err)
			}
		} else if err != nil || d.Decision != types.ApprovalWithdrawn {
			t.Fatalf("decision: %+v, %v", d, err)
		}
		rows, err := st.AuditEntries(ctx, inc.ID, withdrawnAction)
		if err != nil || len(rows) != want {
			t.Errorf("withdrawal audit rows: %d, want %d, %v", len(rows), want, err)
		}
		waiting, err := st.ListPendingNotices(ctx)
		if err != nil || len(waiting) != 1+want || n.count() != 0 {
			t.Fatalf("waiting=%d sends=%d err=%v", len(waiting), n.count(), err)
		}
		if want == 1 && !strings.Contains(waiting[1].Message, withdrawnNotice) {
			t.Fatal("missing withdrawal text")
		}
	}
	// Make only the notice table unavailable. The round and audit can
	// still be written, but neither may commit without the notice.
	if _, err := st.SQL.ExecContext(ctx, "ALTER TABLE pending_notices RENAME TO unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := attempt(); err == nil {
		t.Error("notice failure ignored")
	}
	if _, err := st.SQL.ExecContext(ctx, "ALTER TABLE unavailable RENAME TO pending_notices"); err != nil {
		t.Fatal(err)
	}
	check(0)
	if why == "legacy" {
		// Two controllers repair the same old decision. Both reach
		// the transaction boundary before either starts its write.
		pair := &pairedRepairs{Store: base, PendingNoticeStore: st}
		pair.ready.Add(2)
		results := make(chan error, 2)
		for range 2 {
			other := noticeController(pair, n, nil)
			go func() { results <- other.announceWithdrawal(ctx, inc, "cordon") }()
		}
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		check(1)
	}
	for range 2 {
		if err := attempt(); err != nil {
			t.Fatal(err)
		}
		check(1)
		c = controller()
	}
	c.sweepPendingNotices(ctx)
	if got := n.got(); len(got) != 2 || got[0] != "opened inc-2 OPEN" {
		t.Fatalf("delivery order: %v", got)
	}
}

type pairedRepairs struct {
	store.Store
	store.PendingNoticeStore
	ready sync.WaitGroup
}

func (s *pairedRepairs) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	s.ready.Done()
	s.ready.Wait()
	return s.Store.WithTx(ctx, fn)
}
