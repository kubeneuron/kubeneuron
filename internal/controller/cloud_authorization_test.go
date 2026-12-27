// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestCloudAuthorizationHoldsBeforeCordonAndApprovalResume(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateEvaluating, types.StateAwaitingApproval} {
		t.Run(string(state), func(t *testing.T) {
			c, st := stackTestController(t, &janitorPlatform{})
			ctx := context.Background()
			cordon := playbook.Step{Name: "cordon", Action: "platform.cordon"}
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"cloud": {Name: "cloud", Steps: []playbook.Step{cordon, {Name: "replace", Action: "platform.replace_node"}}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.SetEngine(engine)
			inc := &types.Incident{ID: "no-pin", Playbook: "cloud", State: state, Target: types.Target{Node: "node-a"}}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := c.authorizeAndStartStep(ctx, inc, &cordon); err != nil {
					t.Fatal(err)
				}
			}
			got, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.State != state || got.StepIndex != 0 {
				t.Fatalf("incident advanced: %+v", got)
			}
			trail, err := st.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(trail) != 1 || trail[0].Action != "provider-recovery-unavailable" || trail[0].Result == "" {
				t.Fatalf("audit=%+v", trail)
			}
		})
	}
}

// Embed the remaining methods only to satisfy the contract; this read-only
// gate must never invoke an observer or a mutation through this fake.
type changingEligibilityPlatform struct {
	janitorPlatform
	platform.GuardedNodeRecycler
	verdict cloud.RecoveryEligibility
	err     error
	calls   int
}

func (p *changingEligibilityPlatform) RecoveryEligibility(context.Context, cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	p.calls++
	return p.verdict, p.err
}
func TestCloudEligibilityRestoredOnlyForPinnedIdentity(t *testing.T) {
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	inc := &types.Incident{ID: "restore", State: types.StateAwaitingApproval, Target: types.Target{Node: "node-a"}, CloudIdentity: &pin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	check := func(want bool) {
		t.Helper()
		held, _, err := c.holdUnavailableCloudRecovery(ctx, inc, step)
		if err != nil || held != want {
			t.Fatalf("held=%v err=%v", held, err)
		}
		got, err := st.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if *got.CloudIdentity != pin || got.State != types.StateAwaitingApproval {
			t.Fatalf("identity/state changed: %+v", got)
		}
	}
	p.err = errors.New("temporary read failure")
	check(true)
	p.err = nil
	askProviderAgain(c, inc.ID)
	p.verdict = cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true}
	check(false)
	check(false)
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(trail) != 2 || trail[0].Action != "provider-recovery-unavailable" || trail[1].Action != "provider-recovery-available" {
		t.Fatalf("audit=%+v", trail)
	}
}

// While the provider's own repair holds recovery, a step on the node itself
// waits only on a ladder that reaches a cloud recycle or replace step. On a
// ladder without one the GPU reset is not held at either boundary, while the
// pinned identity still holds the cordon.
func TestNativeRepairHoldsANodeStepOnlyOnACloudLadder(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	reset := playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	cordon := playbook.Step{Name: "cordon", Action: "platform.cordon"}
	for _, tc := range []struct {
		name string
		next playbook.Step
		held bool
	}{
		{"no cloud step", playbook.Step{Name: "reboot", Action: "agent.reboot"}, false},
		{"replace in the next rung", playbook.Step{Name: "replace", Action: "platform.replace_node"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const reason = "the provider repairs this node itself"
			p := &changingEligibilityPlatform{verdict: cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOn, ReplaceAllowed: true, Reason: reason}}
			c, st := stackTestController(t, p)
			ctx := context.Background()
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
				"reset": {Name: "reset", Steps: []playbook.Step{reset}, OnFailure: playbook.OnFailure{EscalateTo: "next"}},
				"next":  {Name: "next", Steps: []playbook.Step{cordon, tc.next}},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.SetEngine(engine)
			inc := &types.Incident{ID: "native", Playbook: "reset", State: types.StateEvaluating, Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"}, CloudIdentity: &pin}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			held, _, err := c.holdUnavailableCloudRecovery(ctx, inc, &reset)
			if err != nil || held != tc.held {
				t.Fatalf("GPU reset: held=%v err=%v, want held=%v", held, err, tc.held)
			}
			if tc.held {
				return
			}
			if err := c.requireCloudRecovery(ctx, inc, &reset); err != nil {
				t.Fatalf("GPU reset refused at the final boundary: %v", err)
			}
			if err := c.requireCloudRecovery(ctx, inc, &cordon); !errors.Is(err, errCloudRecoveryUnavailable) || !strings.Contains(err.Error(), reason) {
				t.Fatalf("cordon of a pinned incident: err=%v, want it held by the provider's repair", err)
			}
		})
	}
}

// eligibleApprovalPlatform keeps the original platform's behavior while
// supplying the explicit cloud preconditions needed by approval-only tests.
type eligibleApprovalPlatform struct {
	platform.Platform
	platform.GuardedNodeRecycler
}

func (p eligibleApprovalPlatform) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true, RecycleAllowed: true}, nil
}
func allowCloudApprovalFixture(c *Controller, inc *types.Incident) {
	inc.CloudIdentity = &cloud.NodeIdentity{Node: inc.Target.Node, NodeUID: "test-uid", ProviderID: "aws:///zone/i-test", InstanceID: "i-test", BootID: "test-boot"}
	c.platform = eligibleApprovalPlatform{Platform: c.platform}
}

func TestCloudAuthorizationSupersedesOnlyConfirmedMismatch(t *testing.T) {
	for _, state := range []types.IncidentState{types.StateEvaluating, types.StateAwaitingApproval} {
		for _, scenario := range []string{"typed", "uid", "boot", "read-error", "missing"} {
			t.Run(string(state)+"/"+scenario, func(t *testing.T) {
				pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
				p := &changingEligibilityPlatform{verdict: cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true}}
				want := types.StateSuperseded
				switch scenario {
				case "typed":
					p.err = cloud.ErrIdentityChanged
				case "uid":
					p.verdict.Identity.NodeUID = "other"
				case "boot":
					p.verdict.Identity.BootID = "other"
				case "read-error":
					p.err = errors.New("read failed")
					want = state
				case "missing":
					p.verdict.Identity = cloud.NodeIdentity{}
					want = state
				}
				c, st := stackTestController(t, p)
				ctx := context.Background()
				inc := &types.Incident{ID: "target", State: state, Target: types.Target{Node: pin.Node}, CloudIdentity: &pin}
				if err := st.CreateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				if err := c.authorizeAndStartStep(ctx, inc, &playbook.Step{Action: "platform.replace_node"}); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetIncident(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.State != want || got.ResolvedAt != nil || *got.CloudIdentity != pin {
					t.Fatalf("unexpected outcome: %+v", got)
				}
				trail, err := st.AuditTrail(ctx, inc.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(trail) != 1 {
					t.Fatalf("unexpected audit: %+v", trail)
				}
				action := "provider-recovery-unavailable"
				if want == types.StateSuperseded {
					action = "cloud-target-changed"
				}
				if trail[0].Action != action {
					t.Fatalf("audit action=%s", trail[0].Action)
				}
			})
		}
	}
}

type countedCloudAuditStore struct {
	store.Store
	reads int
}

func (s *countedCloudAuditStore) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.reads++
	return s.Store.DecisionTrail(ctx, id)
}

func (s *countedCloudAuditStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	s.reads++
	return s.Store.AuditMatches(ctx, id, f)
}
func TestCloudWaitingAssessmentCacheDoesNotCacheExecutionGate(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	p := &changingEligibilityPlatform{verdict: cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: true}}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	counted := &countedCloudAuditStore{Store: st}
	c.store = counted
	inc := &types.Incident{ID: "cached", State: types.StateAwaitingApproval, Target: types.Target{Node: pin.Node}, CloudIdentity: &pin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	step := &playbook.Step{Action: "platform.replace_node"}
	for range 6 {
		held, _, err := c.holdUnavailableCloudRecovery(ctx, inc, step)
		if held || err != nil {
			t.Fatalf("held=%v err=%v", held, err)
		}
	}
	if p.calls != 1 || counted.reads != 1 {
		t.Fatalf("calls=%d audit=%d", p.calls, counted.reads)
	}
	p.verdict.Mode = cloud.RepairUnknown
	if err := c.requireCloudRecovery(ctx, inc, step); err == nil {
		t.Fatal("cached eligibility bypassed fresh gate")
	}
	askProviderAgain(c, inc.ID)
	held, _, err := c.holdUnavailableCloudRecovery(ctx, inc, step)
	if !held || err != nil {
		t.Fatalf("held=%v err=%v", held, err)
	}
	if p.calls != 3 || counted.reads != 1 {
		t.Fatalf("calls=%d audit=%d", p.calls, counted.reads)
	}
}

// TestNativeRepairHoldsANodeStepOnlyOnACloudLadder covers a GPU reset. The
// same holds for every step on the node of a ladder without a cloud step: it
// runs without asking the provider, and a cordon waits for the provider only
// when the incident's node was matched to its cloud instance.
func TestNativeRepairLeavesEveryStepOnTheNodeOfALadderWithoutACloudStep(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	p := &changingEligibilityPlatform{verdict: cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOn, ReplaceAllowed: true, Reason: "the provider repairs this node itself"}}
	c, st := stackTestController(t, p)
	ctx := context.Background()
	cordon := playbook.Step{Name: "cordon", Action: "platform.cordon"}
	nodeSteps := []playbook.Step{
		{Name: "reboot", Action: "agent.reboot"},
		{Name: "driver", Action: "agent.driver_reinstall"},
		{Name: "script", Action: "agent.run_script"},
	}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"node": {Name: "node", Steps: append([]playbook.Step{cordon}, nodeSteps...)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	inc := &types.Incident{ID: "node-ladder", Playbook: "node", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &pin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	for _, step := range nodeSteps {
		if held, _, err := c.holdUnavailableCloudRecovery(ctx, inc, &step); err != nil || held {
			t.Fatalf("%s: held=%v err=%v", step.Action, held, err)
		}
		if err := c.requireCloudRecovery(ctx, inc, &step); err != nil {
			t.Fatalf("%s refused at the final boundary: %v", step.Action, err)
		}
	}
	if p.calls != 0 {
		t.Fatalf("the provider was asked %d times about steps on the node", p.calls)
	}
	unmatched := *inc
	unmatched.CloudIdentity = nil
	if err := c.requireCloudRecovery(ctx, &unmatched, &cordon); err != nil || p.calls != 0 {
		t.Fatalf("cordon of a node not matched to its instance: err=%v provider calls=%d", err, p.calls)
	}
}

// A node the provider cannot confirm is clear of the cloud's own repair, as
// on AWS a node outside an EKS managed node group, holds a recycle-first
// ladder before its cordon, also when checked again a minute later: no
// approval is asked, the audit gives the provider's reason once, and the
// channels are told once.
func TestUnconfirmedCloudRecoveryHoldsWithoutApprovalAndNotifiesOnce(t *testing.T) {
	pin := cloud.NodeIdentity{Node: "node-a", NodeUID: "uid", ProviderID: "aws:///zone/i-1", InstanceID: "i-1", BootID: "boot"}
	hold := &cloud.RecoveryHold{Code: cloud.HoldUnconfirmed,
		Reason: "KubeNeuron could not confirm that EKS is not repairing the node's EKS node group: EKS, Auto Scaling or EC2 did not confirm the node's group and state.",
		Action: "KubeNeuron checks again in about a minute, or later when checks for other incidents come first."}
	p := &changingEligibilityPlatform{verdict: cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairUnknown, Reason: hold.Message()}, err: hold}
	c, st := stackTestController(t, p)
	notifier := &recordingNotifier{}
	c.notifier = notifier
	ctx := context.Background()
	cordon := playbook.Step{Name: "cordon", Action: "platform.cordon"}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"recycle": {Name: "recycle", Steps: []playbook.Step{cordon, {Name: "drain", Action: "platform.drain"}, {Name: "recycle", Action: "platform.recycle_node"}},
			OnFailure: playbook.OnFailure{EscalateTo: "replace"}},
		"replace": {Name: "replace", Steps: []playbook.Step{cordon, {Name: "replace", Action: "platform.replace_node"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	inc := &types.Incident{ID: "unconfirmed", Playbook: "recycle", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &pin}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if i > 0 {
			askProviderAgain(c, inc.ID)
		}
		if err := c.authorizeAndStartStep(ctx, inc, &cordon); err != nil {
			t.Fatal(err)
		}
	}
	if p.calls != 2 {
		t.Fatalf("eligibility asked %d times, want 2", p.calls)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateEvaluating || got.StepIndex != 0 || got.Playbook != "recycle" {
		t.Fatalf("incident moved: %+v", got)
	}
	trail, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(trail) != 2 || trail[0].Action != "provider-recovery-unavailable" || trail[0].Result != hold.Message() || trail[1].Action != "provider-recovery-notice-recorded" {
		t.Fatalf("audit=%+v", trail)
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if len(notifier.events) != 1 || notifier.events[0].Kind != notify.EventNeedsHuman || len(notifier.approvals) != 0 {
		t.Fatalf("notified: events %+v, approval requests %v", notifier.events, notifier.approvals)
	}
}
