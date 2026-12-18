// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// OperationalResources checks versioned, idempotent and audited operational
// resources, and that pruning keeps qualification audit and breaker trips.
func OperationalResources(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	t.Run("OperationalResourcesAreVersionedIdempotentAndAuditable", func(t *testing.T) {
		ctx := context.Background()
		s := open(t)

		resource := &types.OperationalResource{
			Kind:    types.ResourceCandidateConfiguration,
			ID:      "candidate-1",
			State:   "uploaded",
			Tenant:  "tenant-a",
			Cluster: "cluster-a",
			Actor:   "alice",
			Payload: []byte(`{"api_version":"v1"}`),
		}
		if err := s.CreateOperationalResource(ctx, resource); err != nil {
			t.Fatal(err)
		}
		if resource.Version != 1 || resource.CreatedAt.IsZero() {
			t.Fatalf("created resource = %#v", resource)
		}

		stored, err := s.GetOperationalResource(ctx, resource.Kind, resource.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored.State = "previewed"
		stored.Payload = []byte(`{"api_version":"v1","previewed":true}`)
		if err := s.UpdateOperationalResource(ctx, stored, 1); err != nil {
			t.Fatal(err)
		}
		if stored.Version != 2 {
			t.Fatalf("version after update = %d, want 2", stored.Version)
		}
		if err := s.UpdateOperationalResource(ctx, stored, 1); !errors.Is(err, store.ErrOperationalConflict) {
			t.Fatalf("stale update error = %v, want operational conflict", err)
		}

		record := &types.OperationalIdempotencyRecord{
			Kind: types.ResourceCandidateConfiguration, Actor: "alice", Key: "req-1",
			RequestDigest: "sha256:request", ResourceID: resource.ID,
		}
		got, created, err := s.PutOperationalIdempotency(ctx, record)
		if err != nil || !created || got.ResourceID != resource.ID {
			t.Fatalf("first idempotency = %#v created=%v err=%v", got, created, err)
		}
		got, created, err = s.PutOperationalIdempotency(ctx, record)
		if err != nil || created || got.RequestDigest != record.RequestDigest {
			t.Fatalf("replayed idempotency = %#v created=%v err=%v", got, created, err)
		}

		first := &types.OperationalAuditEvent{
			Kind: resource.Kind, ResourceID: resource.ID, Actor: "alice", Action: "upload",
			Time: time.Now(), Params: map[string]string{"source": "api"},
		}
		if err := s.AppendOperationalAudit(ctx, first); err != nil {
			t.Fatal(err)
		}
		second := &types.OperationalAuditEvent{
			Kind: resource.Kind, ResourceID: resource.ID, Actor: "bob", Action: "preview",
			Time: time.Now(),
		}
		if err := s.AppendOperationalAudit(ctx, second); err != nil {
			t.Fatal(err)
		}
		if second.PrevHash != first.Hash || second.Hash == "" {
			t.Fatalf("audit chain first=%#v second=%#v", first, second)
		}
		if first.Tenant != resource.Tenant || first.Cluster != resource.Cluster || second.Tenant != resource.Tenant || second.Cluster != resource.Cluster {
			t.Fatalf("audit scope was not inherited from resource: first=%#v second=%#v", first, second)
		}
		events, err := s.ListOperationalAudit(ctx, resource.Kind, resource.ID, 10)
		if err != nil || len(events) != 2 || events[1].PrevHash != events[0].Hash {
			t.Fatalf("audit events=%#v err=%v", events, err)
		}
		page, err := s.ListOperationalAuditEvents(ctx, types.OperationalAuditFilter{Actor: "bob", AfterID: first.ID, Limit: 10})
		if err != nil || len(page) != 1 || page[0].ID != second.ID || page[0].Action != "preview" {
			t.Fatalf("filtered audit page=%#v err=%v", page, err)
		}
		scoped, err := s.ListOperationalAuditEvents(ctx, types.OperationalAuditFilter{Tenant: "tenant-a", Cluster: "cluster-a", Limit: 10})
		if err != nil || len(scoped) != 2 || scoped[0].Tenant != "tenant-a" || scoped[1].Cluster != "cluster-a" {
			t.Fatalf("scoped audit page=%#v err=%v", scoped, err)
		}
		otherScope, err := s.ListOperationalAuditEvents(ctx, types.OperationalAuditFilter{Tenant: "tenant-other", Limit: 10})
		if err != nil || len(otherScope) != 0 {
			t.Fatalf("cross-tenant audit page=%#v err=%v", otherScope, err)
		}

		resources, err := s.ListOperationalResources(ctx, types.OperationalResourceFilter{Kind: resource.Kind})
		if err != nil || len(resources) != 1 || resources[0].State != "previewed" {
			t.Fatalf("resources=%#v err=%v", resources, err)
		}
	})

	// Audit times are stored as variable-width RFC3339Nano text. The since and
	// until bounds must still compare as times: a record with a fraction in
	// the bound's second is after a whole-second bound, ".9" is before ".95",
	// and a bound in another zone means the same instant. The list keeps
	// insertion order, so the records go in out of time order.
	t.Run("AuditEventTimeFilterComparesTimes", func(t *testing.T) {
		ctx := context.Background()
		s := open(t)

		second := time.Date(2026, 12, 18, 19, 8, 17, 0, time.UTC)
		ms := time.Millisecond
		for _, offset := range []time.Duration{900 * ms, 0, time.Second, 950 * ms} {
			event := &types.OperationalAuditEvent{
				Kind: types.ResourceCandidateConfiguration, ResourceID: "audit-time", Actor: "alice",
				Action: "upload", Time: second.Add(offset),
			}
			if err := s.AppendOperationalAudit(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
		east, west := time.FixedZone("UTC+3", 3*3600), time.FixedZone("UTC-5", -5*3600)
		for _, tc := range []struct {
			name         string
			since, until time.Time
			want         []time.Duration
		}{
			{name: "since whole second", since: second, want: []time.Duration{900 * ms, 0, time.Second, 950 * ms}},
			{name: "since .9", since: second.Add(900 * ms), want: []time.Duration{900 * ms, time.Second, 950 * ms}},
			{name: "since .95", since: second.Add(950 * ms), want: []time.Duration{time.Second, 950 * ms}},
			{name: "since next second", since: second.Add(time.Second), want: []time.Duration{time.Second}},
			{name: "until whole second", until: second, want: []time.Duration{0}},
			{name: "until .9", until: second.Add(900 * ms), want: []time.Duration{900 * ms, 0}},
			{name: "between .9 and .95", since: second.Add(900 * ms), until: second.Add(950 * ms), want: []time.Duration{900 * ms, 950 * ms}},
			{name: "since .9 at UTC+3", since: second.Add(900 * ms).In(east), want: []time.Duration{900 * ms, time.Second, 950 * ms}},
			{name: "until .9 at UTC-5", until: second.Add(900 * ms).In(west), want: []time.Duration{900 * ms, 0}},
		} {
			events, err := s.ListOperationalAuditEvents(ctx, types.OperationalAuditFilter{
				ResourceID: "audit-time", Since: tc.since, Until: tc.until, Limit: 10,
			})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			got := make([]time.Duration, 0, len(events))
			for _, event := range events {
				got = append(got, event.Time.Sub(second))
			}
			if len(got) != len(tc.want) {
				t.Fatalf("%s: offsets = %v, want %v", tc.name, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("%s: offsets = %v, want %v", tc.name, got, tc.want)
				}
			}
		}
	})

	// The retention pass compares a chain's newest event with the boundary in
	// the same stored encoding, so it must compare as times too: an event a
	// fraction of a second after the boundary keeps its chain, and one on the
	// whole second before a boundary later in that second does not.
	t.Run("AuditChainPruneComparesTimes", func(t *testing.T) {
		ctx := context.Background()
		s := open(t)

		second := time.Date(2026, 12, 18, 19, 8, 17, 0, time.UTC)
		ms := time.Millisecond
		for _, event := range []struct {
			chain string
			at    time.Duration
		}{
			{"older", -100 * ms},
			{"same-second", -10 * time.Second},
			{"same-second", 500 * ms},
			{"same-prefix", 123 * ms},
			{"whole-second", 0},
		} {
			if err := s.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
				Kind: types.ResourceCandidateConfiguration, ResourceID: event.chain, Actor: "alice",
				Action: "upload", Time: second.Add(event.at),
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, boundary := range []time.Time{second, second.Add(120 * ms)} {
			if _, err := s.PruneChains(ctx, boundary); err != nil {
				t.Fatal(err)
			}
		}
		for chain, want := range map[string]int{"older": 0, "same-second": 2, "same-prefix": 1, "whole-second": 0} {
			events, err := s.ListOperationalAudit(ctx, types.ResourceCandidateConfiguration, chain, 10)
			if err != nil || len(events) != want {
				t.Fatalf("chain %s kept %d events (err %v), want %d", chain, len(events), err, want)
			}
		}
	})

	// Data retention prunes only the terminal runtime contract qualification
	// summaries (Invalidated, Expired) whose expiry has passed the boundary. Live
	// rows past their expiry are kept until an Observe records the outcome, and
	// every audit chain survives the data prune untouched.
	t.Run("PruneRecognizesTerminalQualificationStatesAndKeepsAudit", func(t *testing.T) {
		ctx := context.Background()
		s := open(t)

		kind := types.ResourceRuntimeContractQualification
		longAgo := time.Now().Add(-72 * time.Hour).UTC()
		states := map[string]string{
			"rcq-invalidated": "Invalidated",
			"rcq-expired":     "Expired",
			"rcq-observing":   "Observing",
			"rcq-ready":       "ReadyForApproval",
		}
		for id, state := range states {
			expires := longAgo
			if err := s.CreateOperationalResource(ctx, &types.OperationalResource{
				Kind: kind, ID: id, State: state, Tenant: "team-a", Cluster: "east", Actor: "alice",
				Payload: []byte(`{"version":"runtime-contract-qualification/v1"}`), ExpiresAt: &expires,
			}); err != nil {
				t.Fatal(err)
			}
			for _, action := range []string{"create", "observe"} {
				if err := s.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
					Kind: kind, ResourceID: id, Actor: "alice", Action: action, Time: longAgo, Result: state,
				}); err != nil {
					t.Fatal(err)
				}
			}
		}

		stats, err := s.Prune(ctx, 24*time.Hour, 0)
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if stats.OperationalResources != 2 {
			t.Fatalf("pruned operational resources = %d, want 2 (Invalidated and Expired)", stats.OperationalResources)
		}
		if stats.OperationalAudit != 0 || stats.OperationalAuditHeads != 0 {
			t.Fatalf("data prune touched audit: %+v", stats)
		}
		for id, state := range states {
			_, getErr := s.GetOperationalResource(ctx, kind, id)
			terminal := state == "Invalidated" || state == "Expired"
			if terminal && !errors.Is(getErr, store.ErrNotFound) {
				t.Fatalf("%s (%s) after prune: err=%v, want ErrNotFound", id, state, getErr)
			}
			if !terminal && getErr != nil {
				t.Fatalf("%s (%s) after prune: err=%v, want the live row retained", id, state, getErr)
			}
			events, listErr := s.ListOperationalAudit(ctx, kind, id, 10)
			if listErr != nil || len(events) != 2 || events[1].PrevHash != events[0].Hash {
				t.Fatalf("%s audit chain after data prune = (%#v, %v), want both events intact", id, events, listErr)
			}
		}
		// Audit retention only releases a chain whose summary is gone and whose
		// newest event is older than the boundary; live chains are never cut.
		stats, err = s.Prune(ctx, 0, 24*time.Hour)
		if err != nil {
			t.Fatalf("audit Prune: %v", err)
		}
		if stats.OperationalAudit != 4 || stats.OperationalAuditHeads != 2 {
			t.Fatalf("audit prune stats = %+v, want 4 events and 2 heads from the two pruned summaries", stats)
		}
		for _, id := range []string{"rcq-observing", "rcq-ready"} {
			events, listErr := s.ListOperationalAudit(ctx, kind, id, 10)
			if listErr != nil || len(events) != 2 {
				t.Fatalf("%s audit chain after audit prune = (%d, %v), want retained with its live summary", id, len(events), listErr)
			}
		}
	})

	// A tripped circuit breaker holds its policy out of automatic until a person
	// changes the policy, and nothing is appended to the policy's chain meanwhile.
	// Audit retention keeps that chain whatever its age, while an old chain of
	// another kind with no summary still goes.
	t.Run("PruneKeepsCircuitBreakerTrips", func(t *testing.T) {
		ctx := context.Background()
		s := open(t)

		longAgo := time.Now().Add(-72 * time.Hour).UTC()
		for _, event := range []*types.OperationalAuditEvent{
			{Kind: types.ResourceRecoveryPolicy, ResourceID: "gpu-repair", Actor: "system", Action: "circuit-breaker-tripped", Time: longAgo,
				Params: map[string]string{"revision": "generation=3 enabled_at=2026-11-01T00:00:00Z", "incident": "inc-1"}},
			{Kind: types.ResourceIncidentOperation, ResourceID: "inc-1", Actor: "alice", Action: "acknowledge", Time: longAgo},
		} {
			if err := s.AppendOperationalAudit(ctx, event); err != nil {
				t.Fatal(err)
			}
		}

		stats, err := s.Prune(ctx, 0, 24*time.Hour)
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if stats.OperationalAudit != 1 || stats.OperationalAuditHeads != 1 {
			t.Fatalf("audit prune stats = %+v, want only the incident-operation chain and its head", stats)
		}
		trips, err := s.ListOperationalAudit(ctx, types.ResourceRecoveryPolicy, "gpu-repair", 0)
		if err != nil || len(trips) != 1 || trips[0].Params["revision"] != "generation=3 enabled_at=2026-11-01T00:00:00Z" {
			t.Fatalf("breaker trips after audit prune = (%#v, %v), want the trip kept", trips, err)
		}
		if others, err := s.ListOperationalAudit(ctx, types.ResourceIncidentOperation, "inc-1", 0); err != nil || len(others) != 0 {
			t.Fatalf("old incident-operation chain after audit prune = (%d, %v), want it gone", len(others), err)
		}
	})
}
