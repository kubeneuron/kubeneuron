// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestNodeReadScopes(t *testing.T) {
	ctx := t.Context()
	c, st := newIngestTestController(t)
	if err := st.UpsertNode(ctx, &types.Node{Name: "node"}); err != nil {
		t.Fatal(err)
	}
	counter := &listCounter{Store: st}
	c.store = counter
	if _, err := c.BuildDecisionSnapshot(ctx, "node", decision.Request{Class: decision.ActionAutonomous}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.openDeviceIncident(ctx, "node", types.ClassECCDBE); err != nil {
		t.Fatal(err)
	}
	if _, err := c.openInterruptionIncidents(ctx); err != nil {
		t.Fatal(err)
	}
	reads := counter.incidents
	if len(reads) != 3 || !reads[0].Nonterminal || reads[0].Node != "node" || reads[1].Node != "node" || reads[1].Class != types.ClassECCDBE || reads[2].Class != types.ClassCloudInterruption {
		t.Fatalf("unexpected decision, device and interruption reads: %+v", reads)
	}
}
