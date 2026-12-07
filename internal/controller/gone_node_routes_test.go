// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The "gone" mark makes the operator API's readiness judge a node the cluster
// still lists as a node without an agent. The controller's own reads of the
// node, which its open incidents run on, answer as they did before the mark,
// and the incident is untouched.
func TestTheGoneMarkLeavesTheControllersOwnReadsAlone(t *testing.T) {
	ctx := context.Background()
	c, st := newLabeledRuntimeContractController(t, signsPlatform(true, nil))
	now := time.Now().UTC()
	if err := st.UpsertAgentRegistration(ctx, &types.Node{Name: "gpu-a", UID: "gpu-a-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	open := &types.Incident{ID: "inc-open", Class: types.ClassFellOffBus, Target: types.Target{Node: "gpu-a"},
		State: types.StateNeedsHuman, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(ctx, open); err != nil {
		t.Fatal(err)
	}
	read := func() (decision.Result, *types.Incident) {
		t.Helper()
		snapshot, err := c.BuildDecisionSnapshot(ctx, "gpu-a", decision.Request{Class: decision.ActionRemediate})
		if err != nil {
			t.Fatal(err)
		}
		incident, err := st.GetIncident(ctx, "inc-open")
		if err != nil {
			t.Fatal(err)
		}
		return decision.Evaluate(snapshot), incident
	}
	before, incidentBefore := read()
	if _, err := c.Operations().NodeReadiness(ctx, "gpu-a"); errors.Is(err, operations.ErrNodeGone) {
		t.Fatalf("a live node was refused: %v", err)
	}

	if err := st.MarkAgentNodeDeleted(ctx, "gpu-a", "gpu-a-uid", now); err != nil {
		t.Fatal(err)
	}
	after, incidentAfter := read()
	if after.State != before.State || !reflect.DeepEqual(after.ReasonCodes, before.ReasonCodes) {
		t.Fatalf("the controller's read changed with the mark: %s %v, was %s %v", after.State, after.ReasonCodes, before.State, before.ReasonCodes)
	}
	if incidentAfter.State != incidentBefore.State || !incidentAfter.UpdatedAt.Equal(incidentBefore.UpdatedAt) {
		t.Fatalf("incident = %s at %s, was %s at %s", incidentAfter.State, incidentAfter.UpdatedAt, incidentBefore.State, incidentBefore.UpdatedAt)
	}
	readiness, err := c.Operations().NodeReadiness(ctx, "gpu-a")
	if err != nil || readiness.Snapshot.Node.UID != "" {
		t.Fatalf("readiness of a gone node the cluster lists = %+v, %v; want it judged without its stored record", readiness, err)
	}
}
