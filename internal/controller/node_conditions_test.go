// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// An unexpected platform mutation would call the nil embedded implementation.
type diskPressureNode struct{ platform.Platform }

func (diskPressureNode) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	return &types.NodeConditionSnapshot{ObservedAt: time.Now(), Conditions: []types.NodeConditionObservation{{Type: "DiskPressure", Status: "True"}}}, nil
}
func TestDiskPressureContextCannotEscalateObserveOnlyIncident(t *testing.T) {
	c, st := newIngestTestController(t)
	c.platform = diskPressureNode{}
	ctx := t.Context()
	if err := c.ingest(ctx, signal(types.ClassAgentDown, "node", "")); err != nil {
		t.Fatal(err)
	}
	incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents=%v err=%v", incidents, err)
	}
	inc := incidents[0]
	if err := c.advance(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if inc.State != types.StateObserving {
		t.Fatalf("state %s", inc.State)
	}
	_, audit, err := c.IncidentDetail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	captured := map[string]bool{}
	for _, entry := range audit {
		if entry.Params["node_conditions"] != "" {
			captured[entry.Action] = true
		}
	}
	if !captured["node-context"] || !captured["observe-only"] {
		t.Fatalf("missing observations: %v", captured)
	}
}

// unreadNode is a platform that fails to read the node.
type unreadNode struct{ platform.Platform }

func (unreadNode) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	return nil, errors.New("no answer")
}

// A playbook step can have parameters with the names of the observations. The
// row of the step has what the controller read and not what the playbook says.
func TestStepParametersDoNotStandForObservations(t *testing.T) {
	for name, tc := range map[string]struct {
		platform     platform.Platform
		read, failed bool
	}{
		"the node is read":     {diskPressureNode{}, true, false},
		"the read fails":       {unreadNode{}, false, true},
		"the node is not read": {nil, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, id := approvalEpochFixture(t)
			ctx := t.Context()
			inc, err := st.GetIncident(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.platform != nil {
				c.platform = tc.platform
			}
			static := map[string]string{"node_conditions": "static", "node_conditions_unavailable": "static", "note": "kept"}
			given := maps.Clone(static)
			if err := c.transition(ctx, inc, types.StateExecuting, "system", "reboot", "step-start: agent.reboot", given); err != nil {
				t.Fatal(err)
			}
			rows := trail(t, st, id)
			got := rows[len(rows)-1].Params
			conditions, read := got["node_conditions"]
			reason, failed := got["node_conditions_unavailable"]
			if read != tc.read || failed != tc.failed || conditions == "static" || reason == "static" || got["note"] != "kept" {
				t.Errorf("parameters of the row = %v", got)
			}
			if !maps.Equal(given, static) {
				t.Errorf("the parameters of the step changed: %v", given)
			}
		})
	}
}
