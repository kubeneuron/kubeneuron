// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"testing"
)

type workerListing struct {
	platform.Platform
	workers []types.TrainingWorker
}

func (p *workerListing) TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error) {
	return p.workers, nil
}

func TestIncidentCapturesWorkersBeforeLeavingOpen(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := t.Context()
	if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents %v: %v", incidents, err)
	}
	source := &workerListing{workers: []types.TrainingWorker{{PodUID: "original", OwnerUnknownReason: "unsupported-owner"}}}
	c.platform = source
	if err := c.advance(ctx, incidents[0]); err != nil {
		t.Fatal(err)
	}
	source.workers = nil
	got, err := c.IncidentTrainingWorkers(ctx, incidents[0].ID)
	if err != nil || len(got) != 1 || got[0].PodUID != "original" {
		t.Fatalf("stored workers %v: %v", got, err)
	}
}

// countedListing counts the live lookups of a node's training workers.
type countedListing struct {
	platform.Platform
	workers []types.TrainingWorker
	calls   int
}

func (p *countedListing) TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error) {
	p.calls++
	return p.workers, nil
}

// An incident that is still OPEN after its workers were saved is not looked up
// again, and "found none" is a saved answer like any other.
func TestSavedWorkersAreNotLookedUpAgain(t *testing.T) {
	for name, workers := range map[string][]types.TrainingWorker{
		"one worker": {{PodUID: "original", OwnerUnknownReason: "unsupported-owner"}},
		"none":       {},
	} {
		t.Run(name, func(t *testing.T) {
			c, st := newIngestTestController(t)
			ctx := t.Context()
			if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-1")); err != nil {
				t.Fatal(err)
			}
			incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
			if err != nil || len(incidents) != 1 {
				t.Fatalf("incidents %v: %v", incidents, err)
			}
			source := &countedListing{workers: workers}
			c.platform = source
			for range 3 {
				if err := c.captureTrainingWorkers(ctx, incidents[0]); err != nil {
					t.Fatal(err)
				}
				source.workers = []types.TrainingWorker{{PodUID: "later", OwnerUnknownReason: "unsupported-owner"}}
			}
			if source.calls != 1 {
				t.Fatalf("%d live lookups, want 1", source.calls)
			}
			got, err := c.IncidentTrainingWorkers(ctx, incidents[0].ID)
			if err != nil || len(got) != len(workers) {
				t.Fatalf("stored workers %v: %v", got, err)
			}
		})
	}
}

// unreadableWorkers is a store whose saved observations cannot be read.
type unreadableWorkers struct{ *sqlite.Store }

func (unreadableWorkers) TrainingWorkers(context.Context, string) ([]types.TrainingWorker, error) {
	return nil, errors.New("invalid character")
}

// A saved observation that cannot be read stays as it is and does not hold the
// incident.
func TestUnreadableWorkersDoNotHoldTheIncident(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := t.Context()
	if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-1")); err != nil {
		t.Fatal(err)
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents %v: %v", incidents, err)
	}
	id := incidents[0].ID
	if err := st.SaveTrainingWorkers(ctx, id, []types.TrainingWorker{{PodUID: "original", OwnerUnknownReason: "unsupported-owner"}}); err != nil {
		t.Fatal(err)
	}
	c.platform = &countedListing{workers: []types.TrainingWorker{{PodUID: "later", OwnerUnknownReason: "unsupported-owner"}}}
	c.store = unreadableWorkers{st}
	if err := c.captureTrainingWorkers(ctx, incidents[0]); err != nil {
		t.Fatalf("the incident is held: %v", err)
	}
	if got, err := st.TrainingWorkers(ctx, id); err != nil || len(got) != 1 || got[0].PodUID != "original" {
		t.Fatalf("stored workers %v: %v", got, err)
	}
}
