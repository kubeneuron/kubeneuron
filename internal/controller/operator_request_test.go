// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/impact"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refuseOperationalAudit makes the database refuse every new operational
// audit entry until the returned function is called.
func refuseOperationalAudit(t *testing.T, st store.Store) (restore func()) {
	t.Helper()
	exec := func(queries ...string) {
		t.Helper()
		for _, q := range queries {
			var err error
			switch s := st.(type) {
			case *storesqlite.Store:
				_, err = s.SQL.ExecContext(context.Background(), q)
			case *postgres.Store:
				_, err = s.SQL.ExecContext(context.Background(), q)
			default:
				t.Fatalf("unknown store %T", st)
			}
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	if _, ok := st.(*postgres.Store); ok {
		exec(`CREATE FUNCTION refuse_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the test'; END $$`,
			`CREATE TRIGGER refuse_audit BEFORE INSERT ON operational_audit FOR EACH ROW EXECUTE FUNCTION refuse_audit()`)
		return func() { exec(`DROP TRIGGER refuse_audit ON operational_audit`) }
	}
	exec(`CREATE TRIGGER refuse_audit BEFORE INSERT ON operational_audit BEGIN SELECT RAISE(ABORT, 'refused by the test'); END`)
	return func() { exec(`DROP TRIGGER refuse_audit`) }
}

func operatorRequestController(t *testing.T, st store.Store) *Controller {
	t.Helper()
	engine, err := playbook.NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := New(st, nil, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 1}), nil, nil, nil, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Impact = impactPolicy(false) })
	return c
}

func createOperatorIncident(t *testing.T, st store.Store, set func(*types.Incident)) string {
	t.Helper()
	now := time.Now()
	inc := &types.Incident{
		ID: "inc-1", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"},
		Class: types.ClassECCDBE, State: types.StateOpen, SignalSeen: 1,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if set != nil {
		set(inc)
	}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc.ID
}

// operatorRequests are the operator's requests that change an incident, each
// with the incident it needs and the operational audit action it leaves.
var operatorRequests = []struct {
	name, action string
	set          func(*types.Incident)
	send         func(ctx context.Context, c *Controller, id string) (replayed bool, err error)
}{
	{"acknowledge", "acknowledge", nil, func(ctx context.Context, c *Controller, id string) (bool, error) {
		_, replayed, err := c.AcknowledgeIncident(ctx, id, "alice", "mine", 0, "key")
		return replayed, err
	}},
	{"resolve", "resolve", nil, func(ctx context.Context, c *Controller, id string) (bool, error) {
		_, replayed, err := c.ResolveIncidentRequest(ctx, id, "alice", "replaced", 0, "key")
		return replayed, err
	}},
	{"recompute", "impact-recompute", func(inc *types.Incident) {
		inc.State, inc.ApprovalEpoch = types.StateAwaitingApproval, 1
	}, func(ctx context.Context, c *Controller, id string) (bool, error) {
		_, replayed, err := c.RecomputeImpactPreview(ctx, id, "alice", "key")
		return replayed, err
	}},
	{"settle", "cloud-operation-settled", func(inc *types.Incident) {
		inc.State = types.StateNeedsHuman
		inc.Successor = &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-1", Pool: "p", Phase: cloud.SuccessorRequested}}
	}, func(ctx context.Context, c *Controller, id string) (bool, error) {
		_, replayed, err := c.ResolveSettledCloudOperation(ctx, id, "alice", "checked the pool", 0, "key")
		return replayed, err
	}},
	{"settle an earlier replacement", "earlier-successor-settled", func(inc *types.Incident) {
		inc.State, inc.Attempt = types.StateExecuting, 1
		inc.Successor = &types.SuccessorRecord{Outcome: types.SuccessorHandedOver}
		inc.Successor.Operation = successorOperation(inc)
		inc.Attempt++
	}, func(ctx context.Context, c *Controller, id string) (bool, error) {
		_, replayed, err := c.ResolveSettledCloudOperation(ctx, id, "alice", "checked the pool", 0, "key")
		return replayed, err
	}},
}

// storedState is everything a request on the incident can change, as text.
func storedState(t *testing.T, st pauseQueueStore, id string) string {
	t.Helper()
	ctx := context.Background()
	inc, err := st.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	trail, err := st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.ListOperationalAudit(ctx, types.ResourceIncidentOperation, id, 100)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := st.(store.ImpactPreviewStore).LatestImpactPreview(ctx, id, 1)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	text, err := json.Marshal([]any{inc, trail, events, preview})
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// A request whose operational audit entry the database refuses returns an
// error and changes nothing, not even its key: the same key succeeds once the
// database takes entries again, and then answers as a replay.
func TestOperatorRequestIsStoredWithItsAuditEntryOrNotAtAll(t *testing.T) {
	for backend, open := range pauseQueueStores() {
		for _, request := range operatorRequests {
			t.Run(backend+"/"+request.name, func(t *testing.T) {
				ctx := context.Background()
				st := open(t)
				c := operatorRequestController(t, st)
				id := createOperatorIncident(t, st, request.set)
				before := storedState(t, st, id)

				restore := refuseOperationalAudit(t, st)
				if _, err := request.send(ctx, c, id); err == nil {
					t.Fatal("the request succeeded without its audit entry")
				}
				if after := storedState(t, st, id); after != before {
					t.Fatalf("a failed request changed the store:\nbefore %s\nafter  %s", before, after)
				}

				restore()
				if replayed, err := request.send(ctx, c, id); err != nil || replayed {
					t.Fatalf("retry under the same key: replayed=%v err=%v", replayed, err)
				}
				done := storedState(t, st, id)
				if replayed, err := request.send(ctx, c, id); err != nil || !replayed {
					t.Fatalf("replay: replayed=%v err=%v", replayed, err)
				}
				if again := storedState(t, st, id); again != done {
					t.Fatalf("a replay changed the store:\nbefore %s\nafter  %s", done, again)
				}
				events, err := st.ListOperationalAudit(ctx, types.ResourceIncidentOperation, id, 10)
				if err != nil || len(events) != 1 || events[0].Action != request.action || events[0].Actor != "alice" || events[0].RequestID != "key" {
					t.Fatalf("operational audit = %+v err=%v, want one %s entry", events, err, request.action)
				}
			})
		}
	}
}

// Requests under one key at the same time make one change; the others answer
// as its replay.
func TestOperatorRequestsUnderOneKeyMakeOneChange(t *testing.T) {
	const senders = 6
	for backend, open := range pauseQueueStores() {
		for _, request := range operatorRequests {
			t.Run(backend+"/"+request.name, func(t *testing.T) {
				ctx := context.Background()
				st := open(t)
				c := operatorRequestController(t, st)
				id := createOperatorIncident(t, st, request.set)
				var wg sync.WaitGroup
				replays, errs := make([]bool, senders), make([]error, senders)
				for i := range senders {
					wg.Go(func() { replays[i], errs[i] = request.send(ctx, c, id) })
				}
				wg.Wait()
				first := 0
				for i := range senders {
					if errs[i] != nil {
						t.Errorf("sender %d: %v", i, errs[i])
					} else if !replays[i] {
						first++
					}
				}
				events, err := st.ListOperationalAudit(ctx, types.ResourceIncidentOperation, id, 10)
				if err != nil || first != 1 || len(events) != 1 {
					t.Fatalf("%d requests made a change, %d audit entries, err=%v; want one of each", first, len(events), err)
				}
			})
		}
	}
}

// A recompute whose preview is stored already, by a write whose answer was
// lost, still stores its key and its audit entries, and no second preview.
func TestRecomputeOfAStoredPreviewStoresItsRequest(t *testing.T) {
	for backend, open := range pauseQueueStores() {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			st := open(t)
			c := operatorRequestController(t, st)
			id := createOperatorIncident(t, st, operatorRequests[2].set)
			inc, err := st.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			p := impact.Unavailable(impact.Input{IncidentID: id, Round: inc.ApprovalEpoch, ComputedAt: now, Node: "n1"}, impact.UnavailableNoPendingStep, "the round has no pending step")
			if _, err := c.storeImpact(ctx, inc, p, "computed", now, nil); err != nil {
				t.Fatal(err)
			}
			request := &recomputeRequest{inc: inc, actor: "alice", operator: newOperatorRequest("impact-recompute", id, "alice", "key", "digest")}
			got, err := c.storeImpact(ctx, inc, p, "recomputed by alice", now, request)
			if err != nil {
				t.Fatal(err)
			}
			events, err := st.ListOperationalAudit(ctx, types.ResourceIncidentOperation, id, 10)
			if err != nil || len(events) != 1 || events[0].Result != got.Digest {
				t.Fatalf("operational audit = %+v err=%v, want one entry for %s", events, err, got.Digest)
			}
			keys := st.(interface {
				GetOperationalIdempotency(ctx context.Context, kind types.OperationalResourceKind, actor, key string) (*types.OperationalIdempotencyRecord, error)
			})
			record, err := keys.GetOperationalIdempotency(ctx, types.ResourceIncidentOperation, "alice", incidentOperationKey("impact-recompute", "key"))
			if err != nil || record.ResultDigest != got.Digest {
				t.Fatalf("key = %+v err=%v, want it stored for %s", record, err, got.Digest)
			}
		})
	}
}

// Releases before this one stored the key of a resolve before the change, so
// a store can hold the key of a resolve that failed. That key answers with a
// conflict and changes nothing; another key resolves the incident.
func TestResolveUnderAKeyLeftByAFailedResolveIsAConflict(t *testing.T) {
	for backend, open := range pauseQueueStores() {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			st := open(t)
			c := operatorRequestController(t, st)
			id := createOperatorIncident(t, st, nil)
			left := newOperatorRequest("resolve", id, "alice", "key", incidentOperationDigest("resolve", id, "alice", "replaced", 0))
			if err := st.WithTx(ctx, func(tx store.Tx) error { return left.claim(ctx, tx) }); err != nil {
				t.Fatal(err)
			}
			before := storedState(t, st, id)
			if _, _, err := c.ResolveIncidentRequest(ctx, id, "alice", "replaced", 0, "key"); !errors.Is(err, store.ErrOperationalConflict) {
				t.Fatalf("resolve under the left key: err = %v, want ErrOperationalConflict", err)
			}
			if after := storedState(t, st, id); after != before {
				t.Fatalf("the refused resolve changed the store:\nbefore %s\nafter  %s", before, after)
			}
			inc, replayed, err := c.ResolveIncidentRequest(ctx, id, "alice", "replaced", 0, "another key")
			if err != nil || replayed || inc.State != types.StateResolved {
				t.Fatalf("resolve under another key: %+v replayed=%v err=%v", inc, replayed, err)
			}
		})
	}
}
