// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func seedAutonomyReason(t *testing.T, m *Manager, writer string, rollout AutonomyRollout) {
	t.Helper()
	plan := GPUAutonomyPlan{
		ID: "p", RolloutID: "r", State: rollout.State, Actor: "creator",
		CreatedAt: m.now(), ExpiresAt: m.now().Add(time.Hour),
		AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice},
	}
	rollout.ID, rollout.PlanID = "r", "p"
	for _, row := range []struct {
		kind      types.OperationalResourceKind
		id, actor string
		payload   any
	}{
		{types.ResourceAutonomyPlan, "p", writer, plan},
		{types.ResourceAutonomyRollout, "r", "creator", rollout},
	} {
		payload, err := json.Marshal(row.payload)
		if err != nil {
			t.Fatal(err)
		}
		err = m.resources.CreateOperationalResource(t.Context(), &types.OperationalResource{
			Kind: row.kind, ID: row.id, State: string(rollout.State), Actor: row.actor, Payload: payload,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestAutonomyFailureWritesOwnedReasonAndLogsDetail(t *testing.T) {
	const detail = "autonomy-private-test-marker"
	for _, tc := range []struct {
		name             string
		state, wantState AutonomyPlanState
		failures         int
		wantReason       string
	}{
		{"canary admission", AutonomyCanary, AutonomyPaused, 0, "canary admission failed"},
		{"canary budget", AutonomyCanary, AutonomyRolledBack, 1, "canary exceeded error budget"},
		{"bake observation", AutonomyBaking, AutonomyPaused, 0, "bake measurement unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T, m *Manager, st *faultyQualificationStore, _ store.Store, now time.Time) {
				var logs bytes.Buffer
				m.log = slog.New(slog.NewTextHandler(&logs, nil))
				m.listNodes = func(context.Context) ([]*types.Node, error) { return nil, errors.New(detail) }
				source := AutonomyRollout{State: tc.state, Failures: tc.failures}
				if tc.state == AutonomyBaking {
					source.ExecutionMode = "hardware-qualified"
					source.BakeStartedAt = &now
					source.BakeEffectIDs = []string{"effect-1"}
					source.Observations = []AutonomyObservation{{Node: "gpu-a", EffectID: "effect-1"}}
					err := st.CreateOperationalResource(t.Context(), &types.OperationalResource{
						Kind: types.ResourceAutonomyEffect, ID: "effect-1", State: "completed",
						Payload: []byte(`{"id":"effect-1","state":"completed"}`),
					})
					if err != nil {
						t.Fatal(err)
					}
					m.buildSnapshot = func(context.Context, string, decision.Request) (decision.Snapshot, error) {
						return decision.Snapshot{}, errors.New(detail)
					}
				}
				seedAutonomyReason(t, m, "system", source)
				if err := m.ReconcileAutonomy(t.Context()); err != nil {
					t.Fatal(err)
				}
				rollout, err := m.GetAutonomyRollout(t.Context(), "p")
				if err != nil || rollout.State != tc.wantState || rollout.Reason != tc.wantReason || rollout.ReasonSource != controllerReason {
					t.Fatalf("shown rollout = %+v, err = %v", rollout, err)
				}
				stored, err := m.getAutonomyRollout(t.Context(), st, "r")
				if err != nil || stored.Reason != tc.wantReason {
					t.Fatalf("stored rollout = %+v, err = %v", stored, err)
				}
				events, err := st.ListOperationalAudit(t.Context(), types.ResourceAutonomyPlan, "p", 10)
				if err != nil || len(events) != 1 || events[0].Params["reason"] != tc.wantReason || events[0].Params["reason_source"] != controllerReason {
					t.Fatalf("stored audit = %+v, err = %v", events, err)
				}
				for _, response := range []any{rollout, stored, events} {
					data, err := json.Marshal(response)
					if err != nil || bytes.Contains(data, []byte(detail)) {
						t.Fatalf("unexpected marker in rollout or audit, err = %v, data = %s", err, data)
					}
				}
				if !strings.Contains(logs.String(), detail) {
					t.Fatalf("dependency detail absent from log: %s", logs.String())
				}
			})
		})
	}
}

func TestLegacyAutonomyReasonsAreProjectedWithoutChangingChain(t *testing.T) {
	const detail = "earlier-reason-test-marker"
	for _, tc := range []struct {
		actor string
		state AutonomyPlanState
		want  string
	}{
		{"system", AutonomyPaused, legacyAutonomyReason},
		{"system", AutonomyRolledBack, legacyAutonomyReason},
		{"operator", AutonomyPaused, detail},
		{"operator", AutonomyRolledBack, detail},
	} {
		t.Run(tc.actor+string(tc.state), func(t *testing.T) {
			forEachBackend(t, func(t *testing.T, m *Manager, st *faultyQualificationStore, _ store.Store, _ time.Time) {
				ctx := t.Context()
				seedAutonomyReason(t, m, tc.actor, AutonomyRollout{State: tc.state, Reason: detail, Observations: []AutonomyObservation{
					{EffectState: "failed", EffectSummary: detail}, {EffectState: "blocked", EffectSummary: detail},
				}})
				for _, event := range []*types.OperationalAuditEvent{
					{Kind: types.ResourceAutonomyPlan, ResourceID: "p", Actor: "creator", Action: "create", Result: "Draft"},
					{Kind: types.ResourceAutonomyPlan, ResourceID: "p", Actor: tc.actor, Action: strings.ToLower(string(tc.state)), Result: string(tc.state), Params: map[string]string{"reason": detail}},
					{Kind: types.ResourceAutonomyEffect, ResourceID: "e", Actor: "system", Action: "block-effect", Result: detail},
				} {
					if err := st.AppendOperationalAudit(ctx, event); err != nil {
						t.Fatal(err)
					}
				}
				filter := types.OperationalAuditFilter{}
				original, err := st.ListOperationalAuditEvents(ctx, filter)
				if err != nil || len(original) != 3 || original[1].PrevHash == "" || original[0].Hash != original[1].PrevHash {
					t.Fatalf("stored chain = %+v, err = %v", original, err)
				}
				events, err := m.ListAuditEvents(ctx, filter)
				if err != nil {
					t.Fatal(err)
				}
				for _, shown := range [][]*types.OperationalAuditEvent{publicAutonomyAudit(original), events} {
					if shown[1].Params["reason"] != tc.want || shown[2].Result != autonomyEffectBlocked || original[1].Params["reason"] != detail || original[2].Result != detail {
						t.Fatalf("wrong displayed or original reason: %v, %q", shown[1].Params, shown[2].Result)
					}
					for i, event := range shown {
						if event.Hash != original[i].Hash || event.PrevHash != original[i].PrevHash {
							t.Fatal("audit hash changed in projection")
						}
					}
				}
				again, err := st.ListOperationalAuditEvents(ctx, filter)
				if err != nil || !reflect.DeepEqual(original, again) {
					t.Fatal("audit records changed during read")
				}
				rollout, err := m.GetAutonomyRollout(ctx, "p")
				if err != nil || rollout.Reason != tc.want || rollout.Observations[0].EffectSummary != autonomyEffectFailed || rollout.Observations[1].EffectSummary != autonomyEffectBlocked {
					t.Fatalf("shown rollout = %+v, err = %v", rollout, err)
				}
				stored, err := m.getAutonomyRollout(ctx, st, "r")
				if err != nil || stored.Reason != detail || stored.Observations[0].EffectSummary != detail {
					t.Fatal("stored rollout changed during read")
				}
			})
		})
	}
}

// An older pause or rollback whose plan was written without an actor shows
// its reason withheld, as one written by "system" does. The store refuses an
// audit event without an actor, so the audit row is projected directly.
func TestLegacyAutonomyReasonsWithoutAnActorAreWithheld(t *testing.T) {
	const detail = "earlier-reason-test-marker"
	for _, state := range []AutonomyPlanState{AutonomyPaused, AutonomyRolledBack} {
		t.Run(string(state), func(t *testing.T) {
			forEachBackend(t, func(t *testing.T, m *Manager, st *faultyQualificationStore, _ store.Store, _ time.Time) {
				seedAutonomyReason(t, m, "", AutonomyRollout{State: state, Reason: detail})
				rollout, err := m.GetAutonomyRollout(t.Context(), "p")
				if err != nil || rollout.Reason != legacyAutonomyReason {
					t.Fatalf("shown rollout = %+v, err = %v", rollout, err)
				}
				stored, err := m.getAutonomyRollout(t.Context(), st, "r")
				if err != nil || stored.Reason != detail {
					t.Fatal("stored rollout changed during read")
				}
			})
			event := &types.OperationalAuditEvent{Kind: types.ResourceAutonomyPlan, ResourceID: "p", Action: strings.ToLower(string(state)),
				Result: string(state), Params: map[string]string{"reason": detail}, Hash: "h", PrevHash: "g"}
			shown := publicAutonomyAudit([]*types.OperationalAuditEvent{event})
			if shown[0].Params["reason"] != legacyAutonomyReason || shown[0].Hash != "h" || shown[0].PrevHash != "g" || event.Params["reason"] != detail {
				t.Fatalf("shown %v, original %v", shown[0].Params, event.Params)
			}
		})
	}
}

func TestOperatorAutonomyReasonSurvivesSystemActorName(t *testing.T) {
	const reason = "operator-entered-test-marker"
	forEachBackend(t, func(t *testing.T, m *Manager, _ *faultyQualificationStore, _ store.Store, _ time.Time) {
		ctx := t.Context()
		seedAutonomyReason(t, m, "creator", AutonomyRollout{State: AutonomyCanary})
		if _, err := m.PauseAutonomyPlan(ctx, "system", "p", reason, 1); err != nil {
			t.Fatal(err)
		}
		rollout, err := m.GetAutonomyRollout(ctx, "p")
		if err != nil || rollout.Reason != reason || rollout.ReasonSource != operatorReason {
			t.Fatalf("operator rollout = %+v, err = %v", rollout, err)
		}
		events, err := m.ListAuditEvents(ctx, types.OperationalAuditFilter{})
		if err != nil || len(events) != 1 || events[0].Params["reason"] != reason || events[0].Params["reason_source"] != operatorReason {
			t.Fatalf("operator audit = %+v, err = %v", events, err)
		}
	})
}

func TestAutonomyExecutorFailureWritesOwnedEffectSummary(t *testing.T) {
	const detail = "executor-failure-test-marker"
	for _, mode := range []string{"error", "failed result"} {
		t.Run(mode, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T, m *Manager, st *faultyQualificationStore, _ store.Store, now time.Time) {
				var logs bytes.Buffer
				m.log = slog.New(slog.NewTextHandler(&logs, nil))
				m.autonomyExecute = func(context.Context, AutonomyEffectRequest) (AutonomyEffectResult, error) {
					if mode == "error" {
						return AutonomyEffectResult{}, errors.New(detail)
					}
					return AutonomyEffectResult{State: "failed", Summary: detail}, nil
				}
				ctx := t.Context()
				plan := atomicityPlan(t, m, now)
				for _, role := range []string{"platform", "safety"} {
					var err error
					plan, err = m.ApproveAutonomyPlan(ctx, role, plan.ID, role, plan.ResourceVersion)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := m.ReconcileAutonomy(ctx); err != nil {
					t.Fatal(err)
				}
				rollout, err := m.GetAutonomyRollout(ctx, plan.ID)
				if err != nil || len(rollout.Observations) != 1 {
					t.Fatalf("rollout = %+v, err = %v", rollout, err)
				}
				obs := rollout.Observations[0]
				if obs.EffectState != "failed" || obs.EffectSummary != autonomyEffectFailed {
					t.Fatalf("observation = %+v", obs)
				}
				effect, err := st.GetOperationalResource(ctx, types.ResourceAutonomyEffect, obs.EffectID)
				if err != nil || effect.State != "failed" || bytes.Contains(effect.Payload, []byte(detail)) {
					t.Fatalf("stored effect = %+v, err = %v", effect, err)
				}
				if !strings.Contains(logs.String(), detail) {
					t.Fatal("executor cause absent from log")
				}
			})
		})
	}
}
