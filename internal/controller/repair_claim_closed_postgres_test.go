// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// pgClaimRaceStore runs during once, in the first transaction that claims a
// node's repair, after the claim and before the transaction commits.
type pgClaimRaceStore struct {
	store.Store
	once   sync.Once
	during func()
}

func (s *pgClaimRaceStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(pgClaimRaceTx{Tx: tx, s: s}) })
}

type pgClaimRaceTx struct {
	store.Tx
	s *pgClaimRaceStore
}

func (tx pgClaimRaceTx) ClaimNodeRemediation(ctx context.Context, node, uid, incidentID string, at time.Time) (string, error) {
	owner, err := tx.Tx.ClaimNodeRemediation(ctx, node, uid, incidentID, at)
	if err == nil {
		tx.s.once.Do(tx.s.during)
	}
	return owner, err
}

// On PostgreSQL an operator's resolve can commit while the walk's claim is in
// a transaction that read the incident before the resolve: the resolve does
// not see the claim and releases nothing, and the claim commits after it. The
// janitors release that claim, and the next incident on the node asks for its
// own approval on the next pass.
func TestPostgresJanitorsReleaseTheClaimOfAResolveDuringTheClaim(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	ctx := context.Background()
	// Store conformance tests truncate their own tables in parallel packages.
	// Keep this race on an independent schema in that same service.
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	schema := fmt.Sprintf("closed_repair_claim_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test URL")
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	st, err := postgres.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.UpsertNode(ctx, &types.Node{Name: claimNode, UID: claimNodeUID}); err != nil {
		t.Fatal(err)
	}
	book := &playbook.Playbook{Name: "repair", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon", Approval: "required"},
	}}
	var policies []playbook.Policy
	for _, class := range claimClasses {
		policies = append(policies, playbook.Policy{Name: string(class), Class: class, Playbook: book.Name, Mode: recoverymode.Approval})
	}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, policies)
	if err != nil {
		t.Fatal(err)
	}
	notifier := &recordingNotifier{}
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		safety.NewFlapDetector(3, 24*time.Hour), nil, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	open := func(class types.ProblemClass) *types.Incident {
		t.Helper()
		sig := signal(class, claimNode, "")
		if err := c.IngestSignal(ctx, sig); err != nil {
			t.Fatal(err)
		}
		inc, err := st.GetOpenIncident(ctx, sig.Target, class)
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	state := func(id string) types.IncidentState {
		t.Helper()
		inc, err := st.GetIncident(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return inc.State
	}
	owner := func() string {
		t.Helper()
		var owner string
		if err := st.WithTx(ctx, func(tx store.Tx) (err error) {
			owner, err = tx.NodeRemediationOwner(ctx, claimNode, claimNodeUID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	auditTrail := func(id string) []*types.AuditEntry {
		t.Helper()
		entries, err := st.AuditTrail(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	first := open(claimClasses[0])
	c.reconcile(ctx)
	if got := state(first.ID); got != types.StateEvaluating || owner() != "" {
		t.Fatalf("before the close: %s, owner %q; want EVALUATING and no claim", got, owner())
	}
	next := open(claimClasses[1])
	raced := &pgClaimRaceStore{Store: st}
	var resolveErr error
	raced.during = func() {
		done := make(chan error, 1)
		go func() { done <- c.ResolveIncident(ctx, first.ID, "alice", "repaired by hand") }()
		select {
		case resolveErr = <-done:
		case <-time.After(30 * time.Second):
			resolveErr = errors.New("the resolve did not commit while the claim's transaction was open")
		}
	}
	c.store = raced
	c.reconcile(ctx)
	c.store = st
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	if got := state(first.ID); got != types.StateResolved {
		t.Fatalf("closed incident is %s, want RESOLVED", got)
	}
	if got := owner(); got != first.ID {
		t.Fatalf("after the race the repair is owned by %q, want the closed incident %s", got, first.ID)
	}

	// The walk first: the next incident waits for the closed one until the
	// janitors release the claim.
	c.reconcile(ctx)
	if !auditHas(auditTrail(next.ID), "wait-for-node-repair", "node repair is owned by incident "+first.ID) {
		t.Fatalf("next incident did not wait for the closed one: %+v", auditTrail(next.ID))
	}
	c.releaseRepairsOfClosedIncidents(ctx)
	if got := owner(); got != "" {
		t.Fatalf("after the janitors the repair is owned by %q, want no claim", got)
	}
	if !auditHas(auditTrail(first.ID), releaseNodeRepairAction, "which this incident still held after it closed") {
		t.Fatalf("closed incident has no release in its trail: %+v", auditTrail(first.ID))
	}
	c.reconcile(ctx)
	if got := state(next.ID); got != types.StateAwaitingApproval || owner() != next.ID || len(notifier.approvals) != 1 {
		t.Fatalf("next incident: %s, owner %q, approvals %d; want AWAITING_APPROVAL owning the repair after one approval request",
			got, owner(), len(notifier.approvals))
	}
}
