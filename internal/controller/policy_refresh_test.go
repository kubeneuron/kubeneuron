// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Track the read order from the version check through admission.
type admissionReads struct {
	store.Store
	store.OperationalStore
	order        []string
	failVersions bool
}

func (s *admissionReads) IncidentVersions(ctx context.Context, states []types.IncidentState) ([]store.IncidentVersion, error) {
	s.order = append(s.order, "versions")
	if s.failVersions {
		return nil, store.ErrConflict
	}
	return s.Store.IncidentVersions(ctx, states)
}

func (s *admissionReads) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	name := "active"
	if f.Node != "" {
		name = "cooldown"
	}
	s.order = append(s.order, name)
	return s.Store.ListIncidents(ctx, f)
}

func (s *admissionReads) GetNode(ctx context.Context, node string) (*types.Node, error) {
	s.order = append(s.order, "node")
	return s.Store.GetNode(ctx, node)
}

func (s *admissionReads) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.order = append(s.order, "trail")
	return s.Store.DecisionTrail(ctx, id)
}

func (s *admissionReads) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	s.order = append(s.order, "trail")
	return s.Store.AuditMatches(ctx, id, f)
}

func (s *admissionReads) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(&admissionTx{tx, s}) })
}

type admissionTx struct {
	store.Tx
	reads *admissionReads
}

func (s *admissionReads) ListNodes(ctx context.Context) ([]*types.Node, error) {
	s.order = append(s.order, "inventory")
	return s.Store.ListNodes(ctx)
}

func (tx *admissionTx) ClaimNodeRemediation(ctx context.Context, node, uid, id string, now time.Time) (string, error) {
	tx.reads.order = append(tx.reads.order, "owner")
	return tx.Tx.ClaimNodeRemediation(ctx, node, uid, id, now)
}

func (tx *admissionTx) GetNode(ctx context.Context, node string) (*types.Node, error) {
	tx.reads.order = append(tx.reads.order, "txNode")
	return tx.Tx.GetNode(ctx, node)
}

func (tx *admissionTx) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	tx.reads.order = append(tx.reads.order, "target")
	return tx.Tx.GetIncident(ctx, id)
}

func (tx *admissionTx) ClaimRepairStep(ctx context.Context, node, uid, id, actionID string, device bool, now time.Time) (bool, error) {
	tx.reads.order = append(tx.reads.order, "claim")
	return tx.Tx.ClaimRepairStep(ctx, node, uid, id, actionID, device, now)
}

func (tx *admissionTx) UpdateIncident(ctx context.Context, inc *types.Incident) error {
	tx.reads.order = append(tx.reads.order, "write")
	return store.ErrConflict // stop here, before any step goroutine
}

func TestPolicyAdmissionReadOrder(t *testing.T) {
	ctx := t.Context()
	settings := autoSettings()
	settings.MaxUnhealthyPercent = 100
	c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 1)
	c.SetEngine(drainFirstEngine(t, settings))
	opened := waitForOnePass(t, c, st, signal(types.ClassFellOffBus, "n1", "GPU-a"))
	inc := mustIncident(t, st, opened[0].ID)
	cfg := *c.runtimeConfig(ctx)
	limits := *cfg.SafetyLimits
	limits.DryRun = false
	cfg.SafetyLimits = &limits
	if err := c.InstallRuntimeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	inc.DryRun = false
	inc.RepairNodeUID = "uid-n1"
	if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, inc) }); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, inc.ID)
	pol, ok := c.automaticPolicyFor(ctx, inc)
	if !ok {
		t.Fatal("expected automatic policy")
	}
	step := &playbook.Step{Name: "drain", Action: "platform.drain", Approval: "required"}
	c.facts.begin()
	defer c.facts.end()
	if _, err := c.passIncidents(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.trailFactsOf(ctx, inc); err != nil {
		t.Fatal(err)
	}
	reads := &admissionReads{Store: st, OperationalStore: st}
	c.store = reads
	if err := c.authorizeAutomatic(ctx, inc, step, pol); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("admission stopped at %v: %v", reads.order, err)
	}
	t.Logf("admission order %v", reads.order)
	if !slices.Equal(reads.order, strings.Fields("node versions inventory cooldown trail target owner node node target claim write")) {
		t.Fatalf("order %v", reads.order)
	}
}

// Even when the concurrency limit still holds, the breaker must see
// a crossing that ends before the next pass.
func TestPolicyBreakerDuringHold(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, crossing := range []string{"persistent", "transient", "failed refresh"} {
			t.Run(backend+"/"+crossing, func(t *testing.T) {
				dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
				if backend == "postgres" && dsn == "" {
					t.Skip("PostgreSQL test DSN not set")
				}
				ctx := t.Context()
				cfg := autoSettings()
				cfg.MaxConcurrentNodes = 1
				cfg.MaxUnhealthyPercent = 50
				cfg.MinUnhealthyNodes = 2
				c, local, _ := autoFixture(t, recoverymode.Automatic, cfg, 0)
				c.SetEngine(drainFirstEngine(t, cfg))
				st := &admissionReads{Store: local, OperationalStore: local}
				if backend == "postgres" {
					db, err := postgres.Open(ctx, storetest.PostgresSchema(t, dsn))
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := db.Close(); err != nil {
							t.Error(err)
						}
					}()
					st.Store, st.OperationalStore = db, db
				}
				c.store = st
				for _, name := range []string{"n1", "n2", "n3", "n4"} {
					if err := st.UpsertNode(ctx, &types.Node{Name: name, Labels: map[string]string{"pool": "train"}}); err != nil {
						t.Fatal(err)
					}
				}
				now := time.Now()
				open := func(name string, state types.IncidentState) *types.Incident {
					t.Helper()
					inc := &types.Incident{ID: name, Target: types.Target{Node: name}, State: state, Class: types.ClassFellOffBus, Playbook: "drain-first", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
					if err := st.CreateIncident(ctx, inc); err != nil {
						t.Fatal(err)
					}
					return inc
				}
				target := open("n1", types.StateEvaluating)
				other := open("n2", types.StateExecuting)
				pol, ok := c.automaticPolicyFor(ctx, target)
				if !ok {
					t.Fatal("no policy")
				}
				if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: other.ID, Time: now, Actor: policyActor(pol.Name), FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "drain"}); err != nil {
					t.Fatal(err)
				}
				step := &playbook.Step{Name: "drain", Action: "platform.drain", Approval: "required"}
				check := func(want policyVerdict, part, order string) {
					t.Helper()
					st.order = nil
					v, reason := c.authorizeByPolicy(ctx, target, step, pol, &readinessCheck{})
					tripped, err := c.breakerTripped(ctx, pol)
					t.Logf("%v trip %v %q", st.order, tripped, reason)
					if err != nil || tripped != (want == policyPark) || v != want || !strings.Contains(reason, part) {
						t.Fatalf("want %v %q [%s], got %v %q %v, tripped %v err %v", want, part, order, v, reason, st.order, tripped, err)
					}
					if !slices.Equal(st.order, strings.Fields(order)) {
						t.Errorf("order %v, want %s", st.order, order)
					}
				}
				c.facts.begin()
				const held = "already recovering 1 node"
				check(policyHold, held, "node versions active inventory trail trail")
				check(policyHold, held, "node versions")
				third := open("n3", types.StateEvaluating)
				if crossing == "failed refresh" {
					// Another decision loaded all three incidents before the
					// version check failed. Even that list cannot trip the breaker.
					if rows, err := c.passIncidents(ctx); err != nil || len(rows) != 3 {
						t.Fatalf("snapshot of %d incidents, %v", len(rows), err)
					}
					st.failVersions = true
					check(policyHold, "open incidents cannot be read", "node versions")
					st.failVersions = false
					events, err := st.ListOperationalAudit(ctx, types.ResourceRecoveryPolicy, pol.Name, 10)
					if err != nil || len(events) != 0 {
						t.Fatalf("policy audit %v, %v", events, err)
					}
					for _, inc := range []*types.Incident{target, other, third} {
						rows, err := st.AuditTrail(ctx, inc.ID)
						if err != nil {
							t.Fatal(err)
						}
						if inc == other {
							if len(rows) != 1 || rows[0].Action != "drain" || rows[0].Actor != policyActor(pol.Name) {
								t.Fatalf("drain audit %v", rows)
							}
						} else if len(rows) != 0 {
							t.Fatalf("unexpected audit for %s: %v", inc.ID, rows)
						}
					}
				} else {
					check(policyPark, "circuit breaker: 3 of 4", "node versions active trail")
				}
				c.facts.end()
				if crossing != "persistent" {
					third.State = types.StateResolved
					if err := st.Store.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, third) }); err != nil {
						t.Fatal(err)
					}
				}
				c.facts.begin()
				defer c.facts.end()
				if crossing == "failed refresh" {
					check(policyHold, held, "node versions active inventory")
				} else {
					check(policyPark, "tripped for this revision", "node")
				}
			})
		}
	}
}

func TestPolicyRefreshBeforeStartOrTrip(t *testing.T) {
	for _, tc := range []string{"hold", "released", "start", "trip", "failed start", "failed trip", "failed list trip", "closed before trip"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			settings := autoSettings()
			settings.MaxConcurrentNodes = 1
			settings.MinUnhealthyNodes = 2
			settings.MaxUnhealthyPercent = 100
			c, st, _ := autoFixture(t, recoverymode.Automatic, settings, 2)
			c.SetEngine(drainFirstEngine(t, settings))
			target := mustIncident(t, st, openOn(t, c, "n1"))
			other := mustIncident(t, st, openOn(t, c, "n2"))
			c.appendEvidenceRow(ctx, target, map[string]string{"fault_location": `{"location":"this-node","rule":"test"}`})
			target = mustIncident(t, st, target.ID)
			pol, ok := c.automaticPolicyFor(ctx, target)
			if !ok {
				t.Fatal("expected automatic policy")
			}
			step := &playbook.Step{Name: "drain", Action: "platform.drain", Approval: "required"}
			if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: other.ID, Time: time.Now(), Actor: policyActor(pol.Name), FromState: types.StateEvaluating, ToState: types.StateExecuting, Action: "drain"}); err != nil {
				t.Fatal(err)
			}
			counter := &listCounter{Store: st}
			c.store = counter
			c.facts.begin()
			defer c.facts.end()
			check := func(want policyVerdict, part string, n int) {
				t.Helper()
				verdict, reason := c.authorizeByPolicy(ctx, target, step, pol, &readinessCheck{})
				if verdict != want || !strings.Contains(reason, part) || counter.versions != n {
					t.Fatalf("got %v %q, %d version reads, want %v %q, %d", verdict, reason, counter.versions, want, part, n)
				}
			}
			const held = "already recovering 1 node"
			check(policyHold, held, 1)
			if strings.Contains(tc, "trip") {
				pol.Automatic.MaxUnhealthyPercent = 50
			}
			if strings.Contains(tc, "start") {
				pol.Automatic.MaxConcurrentNodes = 2
			}
			if tc == "failed list trip" {
				// A changed version invalidates the prior list even
				// if reading the changed incident fails.
				if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, other) }); err != nil {
					t.Fatal(err)
				}
				counter.err = store.ErrConflict
			} else if strings.HasPrefix(tc, "failed") {
				counter.versionsErr = store.ErrConflict
			}
			switch tc {
			case "hold":
				check(policyHold, held, 2)
			case "released", "closed before trip":
				other.State = types.StateResolved
				if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.UpdateIncident(ctx, other) }); err != nil {
					t.Fatal(err)
				}
				check(policyRun, "", 2)
			case "start":
				check(policyRun, "", 2)
			case "trip":
				check(policyPark, "circuit breaker:", 2)
			default:
				check(policyHold, "open incidents cannot be read", 2)
				counter.versionsErr, counter.err = nil, nil
				check(policyHold, "open incidents cannot be read", 2)
			}
			if tripped, err := c.breakerTripped(ctx, pol); err != nil || tripped != (tc == "trip") {
				t.Fatalf("trip %v, %v", tripped, err)
			}
		})
	}
}
