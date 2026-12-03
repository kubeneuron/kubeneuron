// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AuditDetail checks that the detail parameter of an audit record is kept as
// written, an empty one included: its presence tells a record written with
// it from one written before. open returns an empty store.
func AuditDetail(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	c := open(t)
	now := time.Now().UTC()
	inc := &types.Incident{ID: "inc-detail", Target: types.Target{Node: "n1"}, Class: types.ClassFellOffBus,
		State: types.StateExecuting, OpenedAt: now, StateChangedAt: now, UpdatedAt: now}
	if err := c.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{"", "drained n1"} {
		if err := c.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, FromState: types.StateExecuting, ToState: types.StateEvaluating,
			Actor: "system", Action: "drain", Result: types.StepCompleteNote, Params: map[string]string{types.AuditDetailParam: detail}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: now, FromState: types.StateExecuting, ToState: types.StateEvaluating,
		Actor: "system", Action: "drain", Result: "drained n1"}); err != nil {
		t.Fatal(err)
	}
	trail, err := c.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range trail {
		if e.Action != "drain" {
			continue
		}
		if d, ok := e.Params[types.AuditDetailParam]; ok {
			got = append(got, "detail="+d)
		} else {
			got = append(got, "none")
		}
	}
	if len(got) != 3 || got[0] != "detail=" || got[1] != "detail=drained n1" || got[2] != "none" {
		t.Fatalf("detail parameters read back: %q", got)
	}
}
