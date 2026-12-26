// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type auditLookupPlatform struct {
	*resetlessPlatform
	onRead func()
	reads  int
}

func (p *auditLookupPlatform) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.reads++
	if p.reads == 1 && p.onRead != nil {
		p.onRead()
	}
	if p.reads > 1 {
		return nil, errors.New("node unavailable")
	}
	return &types.NodeConditionSnapshot{NodeUID: "audit-node"}, nil
}

// The start uses the prepared observation exactly once. The step outcome
// must collect its own observation even when that later lookup fails.
func TestStartAuditEndsAtAdmission(t *testing.T) {
	f := newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
	f.readyReport(t)
	f.open(t, "inc-audit", "drain-and-reset", false)
	p := &auditLookupPlatform{resetlessPlatform: f.platform}
	f.c.platform = p
	f.advance(t, "inc-audit")
	rows := entriesOf(trail(t, f.st, "inc-audit"), "cordon")
	if p.reads != 2 || len(rows) < 2 || !strings.Contains(rows[0].Params["node_conditions"], "audit-node") ||
		rows[len(rows)-1].Params["node_conditions_unavailable"] != "NodeReadFailed" {
		t.Fatalf("node reads %d, cordon rows %s", p.reads, dump(rows))
	}
}

// Both the cordon history and any unconfirmed removal signals come from
// the store. Neither lookup belongs after the confirming agent read.
func TestHostToolingHandoverAfterTrail(t *testing.T) {
	ctx := t.Context()
	inc := removingFirst(types.StateEvaluating, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
	c, st, _, _ := replacedNodeFixture(t, inc)
	if err := c.ingest(ctx, agentDown("node-a")); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, inc.ID)
	counter := &trailCounter{Store: st}
	c.store = counter
	p := &auditLookupPlatform{}
	c.platform = p
	atCheck := -1
	c.nodeAgentPods = func(_ context.Context, node string) ([]corev1.Pod, error) {
		if node != "" {
			atCheck = counter.reads
		}
		return []corev1.Pod{*agentRefusing(78, 6, time.Now().Add(-time.Hour))}, nil
	}
	c.facts.begin()
	defer c.facts.end()
	c.checkHostTooling(ctx, inc.Target.Node, time.Now(), c.facts.current())
	if _, handled, err := c.holdForHostTooling(ctx, inc, nil); err != nil || !handled {
		t.Fatalf("handover handled=%t, err=%v", handled, err)
	}
	if atCheck < 1 || atCheck != counter.reads || p.reads != 1 {
		t.Fatalf("trail reads before check %d, total %d, node audits %d", atCheck, counter.reads, p.reads)
	}
	rows := entriesOf(trail(t, st, inc.ID), "quarantine")
	if len(rows) != 1 || !strings.Contains(rows[0].Params["node_conditions"], "audit-node") || strings.Count(rows[0].Result, "agent-down") != 1 {
		t.Fatalf("want one handover with the node observation and removal signal: %s", dump(rows))
	}
}

// A lookup for the audit can take long enough for the operator to publish
// DryRun or the agent to change. The decision must see the new answer.
func TestChangeDuringNodeAudit(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		approved, publication, handover bool
	}{
		{name: "publication before cordon", publication: true},
		{name: "publication after approval", approved: true, publication: true},
		{name: "agent before cordon"},
		{name: "agent after approval", approved: true},
		{name: "agent before handover", handover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "inc-late"
			var f *resetlessFixture
			var pods *agentPods
			if tc.approved {
				f, pods = lateHostToolingFixture(t)
				approveRound(t, f.c, f.st, id)
			} else {
				f = newResetlessFixture(t, map[string]*playbook.Playbook{"drain-and-reset": resetPlaybook("")})
				f.readyReport(t)
				f.open(t, id, "drain-and-reset", false)
				pods = f.withAgentPods()
			}
			pods.set(nil, agentReady())
			if tc.handover {
				pods.set(nil, agentRefusing(78, 6, time.Now().Add(-time.Hour)))
			}
			kube := fake.NewClientset()
			f.c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
			loadDigest(t, f.c, "enabled")
			publishDigest(t, kube, "enabled")
			f.c.facts.begin()
			defer f.c.facts.end()
			f.c.checkHostTooling(t.Context(), "node-a", time.Now(), f.c.facts.current())

			p := &auditLookupPlatform{resetlessPlatform: f.platform, onRead: func() {
				if tc.publication {
					publishDigest(t, kube, "dry-run")
				} else {
					// A recent refusal holds, even if the earlier one warranted handover.
					pods.set(nil, agentRefusing(78, 2, time.Now().Add(-time.Minute)))
				}
			}}
			f.c.platform = p
			before := mustIncident(t, f.st, id)
			starts, cordons := len(stepStarts(t, f.c, id)), p.count("cordon ")
			got := f.advance(t, id)
			if got.State != before.State || got.StepIndex != before.StepIndex || got.RemediationSlotHeld != before.RemediationSlotHeld ||
				len(stepStarts(t, f.c, id)) != starts || p.count("cordon ") != cordons {
				t.Fatalf("state %s, step %d, slot %t, starts %v, cordons %d", got.State, got.StepIndex, got.RemediationSlotHeld, stepStarts(t, f.c, id), p.count("cordon "))
			}
			if p.reads != 1 {
				t.Fatalf("audit reads = %d, want one", p.reads)
			}
			if tc.publication {
				if reason := parkReason(t, f.st, id); !strings.Contains(reason, "has not yet loaded the published configuration") {
					t.Fatalf("want publication hold, got %q", reason)
				}
			} else if len(entriesOf(trail(t, f.st, id), agentStartHeldAction)) != 1 {
				t.Fatal("missing agent hold")
			}
			if !tc.approved {
				for _, node := range []string{"b", "c", "d", "e"} {
					if err := f.c.gate.Allow(types.Target{Node: node}, gateAction(&resetPlaybook("").Steps[0])); err != nil {
						t.Fatalf("reservation leaked: %v", err)
					}
				}
			}
		})
	}
}
