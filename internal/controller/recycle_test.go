// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// recyclePlatform is a platform that can recycle/replace, and records the calls.
type recyclePlatform struct {
	replaceErr error
	stackPlatform
	configured         bool
	nodeReady          bool
	recycled, replaced string
	replacedBoot       string
	checkErr           error
}

func (p *recyclePlatform) CloudRecyclingConfigured() bool                  { return p.configured }
func (p *recyclePlatform) NodeReady(context.Context, string) (bool, error) { return p.nodeReady, nil }
func (p *recyclePlatform) CheckRecycleNode(context.Context, string) error  { return p.checkErr }
func (p *recyclePlatform) RecycleNode(_ context.Context, node string) error {
	p.recycled = node
	return nil
}
func (p *recyclePlatform) ReplaceNode(_ context.Context, node string) error {
	p.replaced = node
	return nil
}

func (p *recyclePlatform) CloudNode(context.Context, string) (cloud.NodeRef, error) {
	return cloud.NodeRef{Identity: *recycleTestPin()}, nil
}
func (p *recyclePlatform) RecoveryEligibility(_ context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairOff, ReplaceAllowed: p.checkErr == nil, RecycleAllowed: p.checkErr == nil}, p.checkErr
}
func (p *recyclePlatform) RecyclePinnedNode(_ context.Context, pin cloud.NodeIdentity) error {
	p.recycled = pin.InstanceID
	return nil
}
func (p *recyclePlatform) RecyclePinnedNodeVerified(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecycleResult, error) {
	p.recycled = pin.InstanceID
	if !p.nodeReady {
		<-ctx.Done()
		return cloud.RecycleResult{}, ctx.Err()
	}
	after := pin
	after.BootID = "boot-after-recycle"
	return cloud.RecycleResult{Before: pin, After: after, CompletedAt: time.Now()}, nil
}
func (p *recyclePlatform) ReplacePinnedNode(_ context.Context, pin cloud.NodeIdentity) error {
	if p.replaceErr != nil {
		return p.replaceErr
	}
	p.replaced = pin.InstanceID
	p.replacedBoot = pin.BootID
	return nil
}
func recycleTestPin() *cloud.NodeIdentity {
	return &cloud.NodeIdentity{Node: "node-a", NodeUID: "uid-a", ProviderID: "aws:///zone/i-old", InstanceID: "i-old", BootID: "boot-a"}
}

func recycleController(t *testing.T, p *recyclePlatform) *Controller {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(st, nil, nil, nil, nil, p, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// storedRecycleIncident is inc stored in c's store, as a running step's is.
func storedRecycleIncident(t *testing.T, c *Controller, inc *types.Incident) *types.Incident {
	t.Helper()
	now := time.Now()
	inc.Class, inc.State, inc.OpenedAt, inc.UpdatedAt, inc.StateChangedAt = types.ClassFellOffBus, types.StateExecuting, now, now, now
	if err := c.store.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return inc
}

func TestRecycleNodeStepCallsThePlatform(t *testing.T) {
	p := &recyclePlatform{configured: true, nodeReady: true}
	c := recycleController(t, p)
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	c.store = st
	inc := &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(), State: types.StateExecuting, OpenedAt: time.Now(), StateChangedAt: time.Now()}

	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	if _, err := c.recycleNodeStep(context.Background(), inc, false); err != nil {
		t.Fatal(err)
	}
	if p.recycled != "i-old" {
		t.Fatalf("recycled %q, want pinned i-old", p.recycled)
	}

	saved, err := st.GetIncident(context.Background(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.CloudIdentity.BootID != "boot-after-recycle" {
		t.Fatal("new boot not persisted")
	}
	inc = saved
	if _, err := c.recycleNodeStep(context.Background(), inc, true); err != nil {
		t.Fatal(err)
	}
	if p.replaced != "i-old" || p.replacedBoot != "boot-after-recycle" {
		t.Fatalf("replaced %q, want pinned i-old", p.replaced)
	}
}

// A GPU node whose reset was refused (no PCI reset) must not be reported
// recycled when no cloud provider can actually restart it.
func TestRecycleNodeFailsClosedWithoutCloudProvider(t *testing.T) {
	c := recycleController(t, &recyclePlatform{configured: false})
	inc := &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()}
	if _, err := c.recycleNodeStep(context.Background(), inc, false); err == nil {
		t.Fatal("recycle must fail closed when no cloud provider is configured")
	}
}

// A recycle is not done when the instance is merely powered on: the node must
// rejoin. Otherwise the next step (verify) fires on a stale heartbeat, which is
// exactly what failed on a live managed node group. With a node that never
// returns Ready, the step must fail rather than report success.
func TestRecycleWaitsForNodeToRejoin(t *testing.T) {
	p := &recyclePlatform{configured: true, nodeReady: false}
	c := recycleController(t, p)
	inc := storedRecycleIncident(t, c, &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()})
	// The node never becomes Ready within the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.recycleNodeStep(ctx, inc, false); err == nil {
		t.Fatal("recycle must not report success while the node has not rejoined")
	}
	if p.recycled != "i-old" {
		t.Fatal("the instance should still have been recycled before the wait")
	}
}

// ReplaceNode does not wait for the old node: it is terminated and the
// vanished-node reconciler closes the incident as replaced.
func TestReplaceDoesNotWaitForNode(t *testing.T) {
	p := &recyclePlatform{configured: true, nodeReady: false}
	c := recycleController(t, p)
	inc := storedRecycleIncident(t, c, &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()})
	if _, err := c.recycleNodeStep(context.Background(), inc, true); err != nil {
		t.Fatalf("replace must not block on node readiness: %v", err)
	}
}

// A replacement with no capacity for a successor is its own failure, never a
// generic one and never success.
func TestReplaceReportsMissingCapacity(t *testing.T) {
	p := &recyclePlatform{configured: true, replaceErr: fmt.Errorf("growing pool: %w", cloud.ErrReplacementCapacity)}
	c := recycleController(t, p)
	inc := storedRecycleIncident(t, c, &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()})
	_, err := c.recycleNodeStep(context.Background(), inc, true)
	if !errors.Is(err, cloud.ErrReplacementCapacity) || !strings.Contains(err.Error(), "replacement capacity unavailable") {
		t.Fatalf("err = %v, want the capacity reason", err)
	}
}

func TestNotReadyOnlyModeAllowsCloudRecovery(t *testing.T) {
	v := cloud.RecoveryEligibility{Mode: cloud.RepairNotReadyOnly, ReplaceAllowed: true}
	if !cloudRecoveryAllowed(v, "platform.replace_node") {
		t.Fatal("an eligible not-ready-only verdict must allow replacement")
	}
	if cloudRecoveryAllowed(v, "platform.recycle_node") {
		t.Fatal("a verdict without recycle must not allow recycle")
	}
	v.Mode = cloud.RepairOn
	if cloudRecoveryAllowed(v, "platform.replace_node") {
		t.Fatal("native repair on must not allow replacement")
	}
}

// N3: the provider capability admits RecycleNode at compile time, but
// viability is per-instance — an autoscaling-group member is terminated by
// its group the moment it stops. A definitive non-viability verdict must
// escalate the ladder at admission, BEFORE a human is asked to approve a
// recycle that cannot work; anything less rediscovers the gap by timeout.
func TestUnrecyclableNodeEscalatesBeforeApprovalIsRequested(t *testing.T) {
	book := &playbook.Playbook{
		Name: "recycle", Target: "node",
		Steps: []playbook.Step{{Name: "recycle", Action: "platform.recycle_node", Approval: "required"}},
	}
	// The policy enables the restart through the cloud API (off by
	// default).
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"recycle": book}, []playbook.Policy{
		{Class: types.ClassFellOffBus, Playbook: "recycle", RecycleEnabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, checkErr error) (*types.Incident, *recordingNotifier) {
		t.Helper()
		st, err := sqlite.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		p := &recyclePlatform{configured: true, checkErr: checkErr}
		notifier := &recordingNotifier{}
		c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
			nil, p, nil, notifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx := context.Background()
		inc := &types.Incident{
			ID: "inc-recycle", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
			Class: types.ClassFellOffBus, State: types.StateEvaluating,
			Playbook: "recycle", OpenedAt: time.Now(), UpdatedAt: time.Now(), StateChangedAt: time.Now(),
		}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := c.advanceEvaluating(ctx, inc); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetIncident(ctx, inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got, notifier
	}

	t.Run("definitive non-viability escalates", func(t *testing.T) {
		inc, notifier := run(t, fmt.Errorf("aws: instance i-1 belongs to autoscaling group %q: %w", "gpu-mng", cloud.ErrRecycleNotViable))
		if inc.State != types.StateNeedsHuman {
			t.Fatalf("state = %s, want NEEDS_HUMAN (escalate with no ladder quarantines), never AWAITING_APPROVAL", inc.State)
		}
		if len(notifier.approvals) != 0 {
			t.Fatal("no approval may be requested for a recycle that provably cannot work")
		}
	})
	t.Run("viable instance parks for approval", func(t *testing.T) {
		inc, notifier := run(t, nil)
		if inc.State != types.StateAwaitingApproval {
			t.Fatalf("state = %s, want AWAITING_APPROVAL", inc.State)
		}
		if len(notifier.approvals) != 1 {
			t.Fatalf("approvals requested = %d, want 1", len(notifier.approvals))
		}
	})
	t.Run("transient lookup failure holds without approval", func(t *testing.T) {
		inc, _ := run(t, errors.New("aws: describing i-1: throttled"))
		if inc.State != types.StateEvaluating {
			t.Fatalf("state = %s, want EVALUATING while provider eligibility is unknown", inc.State)
		}
	})
}

func TestCloudMutationRejectsMissingOrForeignPin(t *testing.T) {
	for _, replace := range []bool{false, true} {
		for _, pin := range []*cloud.NodeIdentity{nil, {}, {Node: "other", NodeUID: "u", ProviderID: "p", InstanceID: "i", BootID: "b"}} {
			p := &recyclePlatform{configured: true, nodeReady: true}
			c := recycleController(t, p)
			inc := &types.Incident{Target: types.Target{Node: "node-a"}, CloudIdentity: pin}
			if _, err := c.recycleNodeStep(context.Background(), inc, replace); err == nil {
				t.Fatal("invalid pin admitted")
			}
			if p.recycled != "" || p.replaced != "" {
				t.Fatal("invalid pin reached cloud mutation")
			}
		}
	}
}

func TestDirectReplaceDiagnostic(t *testing.T) {
	for provider, diagnostic := range map[string]string{
		"aws":       "arn:aws:iam::123456789012:role/test",
		"gcp":       "controller@example-project.iam.gserviceaccount.com",
		"azure-tag": "/subscriptions/private-provider-text",
		"azure":     "/subscriptions/00000000-1111-2222-3333-444444444444",
	} {
		t.Run(provider, func(t *testing.T) {
			cause := errors.New(diagnostic)
			reason := "cloud operation failed"
			if provider == "azure-tag" {
				reason = "azure: machine X is replaced; clearing the replacement tag of agent pool P failed"
				cause = &mutation.Failure{Reason: reason, Cause: cause}
			}
			c := recycleController(t, &recyclePlatform{configured: true, replaceErr: cause})
			inc := &types.Incident{ID: "i", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin()}
			inc.State = types.StateExecuting
			inc.OpenedAt = time.Now()
			inc.StateChangedAt = inc.OpenedAt
			if err := c.store.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			_, err := c.recycleNodeStep(context.Background(), inc, true)
			if !errors.Is(err, cause) {
				t.Fatalf("missing replacement failure: %v", err)
			}
			if strings.Contains(err.Error(), diagnostic) {
				t.Fatal("replacement step returned the provider diagnostic")
			}
			step := playbook.Step{Name: "replace", Action: "platform.replace_node"}
			book := &playbook.Playbook{Name: "replace", Target: "node", Steps: []playbook.Step{step}}
			controller, st, incident := protectionFixture(t, book, nil, &recyclePlatform{configured: true, replaceErr: cause}, nil)
			engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{{Class: incident.Class, Playbook: book.Name, ReplacementStrategy: recoverymode.RemoveFirst}})
			if err != nil {
				t.Fatal(err)
			}
			if err := controller.InstallRuntimeConfig(RuntimeConfig{Engine: engine}); err != nil {
				t.Fatal(err)
			}
			incident.CloudIdentity = recycleTestPin()
			incident.CloudIdentity.Node = incident.Target.Node
			incident.State = types.StateExecuting
			if err := st.UpdateIncident(t.Context(), incident); err != nil {
				t.Fatal(err)
			}
			messages := &recordingNotifier{}
			controller.notifier = messages
			controller.runStep(t.Context(), controller.runtimeConfig(t.Context()).Engine, incident, &step)
			if provider == "azure-tag" && (!messages.hasMessage(reason) || messages.hasMessage(diagnostic)) {
				t.Errorf("handover omitted outcome or exposed diagnostic: %v", messages.events)
			}
			requireCleanIncidentResponse(t, controller, incident.ID, reason+cloudLogHint, diagnostic, provider == "azure-tag")
			rows, err := st.AuditTrail(t.Context(), incident.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				detail := row.Params[types.AuditDetailParam]
				// The result says the outcome in KubeNeuron's words where it
				// has them; the detail keeps the error as the step returned it.
				said := types.FailedStepPrefix + "the step returned an error"
				if provider == "azure-tag" {
					said = types.FailedStepPrefix + reason
				}
				if row.Action == step.Name && row.Result == said && strings.Contains(detail, reason+cloudLogHint) &&
					!strings.Contains(row.Result, diagnostic) && !strings.Contains(detail, diagnostic) {
					return
				}
			}
			t.Fatal("missing classified replacement failure in the step audit row")

		})
	}
}

func TestMutationFailureClassification(t *testing.T) {
	c := recycleController(t, &recyclePlatform{})
	failed := &mutation.Failure{Reason: "deleting the machine: the result is unknown", Cause: errors.Join(cloud.ErrNeedsOperator, errors.New("provider diagnostic"))}
	err := c.cloudMutationFailure("incident", "replace", failed)
	if !errors.Is(err, cloud.ErrNeedsOperator) || errorKind(err) != failed.Reason {
		t.Fatalf("unexpected handover classification: %v", err)
	}
	capacity := &capacityreason.Failure{Reason: capacityreason.Quota, Cause: failed}
	err = c.cloudMutationFailure("incident", "replace", capacity)
	const want = "the cloud did not give a machine for the replacement (capacity or quota), and nothing was deleted"
	if !errors.Is(err, cloud.ErrReplacementCapacity) || errorKind(err) != want || !strings.Contains(err.Error(), want) {
		t.Fatalf("unexpected capacity classification: %v", err)
	}
}

func TestJoinedCloudFailureRetainsClassification(t *testing.T) {
	c := recycleController(t, &recyclePlatform{})
	settlement := errors.New("could not record settlement")
	for _, class := range []error{cloud.ErrReplacementCapacity, cloud.ErrNeedsOperator, cloud.ErrIdentityChanged} {
		diagnostic := fmt.Errorf("provider diagnostic: %w", class)
		joined := errors.Join(c.cloudMutationFailure("incident", "platform.replace_node", diagnostic), settlement)
		if !errors.Is(joined, class) || !errors.Is(joined, settlement) || strings.Contains(joined.Error(), "provider diagnostic") {
			t.Fatalf("joined failure for %v: %v", class, joined)
		}
	}
}

func TestCloudCheckLogsChangesInReason(t *testing.T) {
	var log strings.Builder
	c := &Controller{log: slog.New(slog.NewTextHandler(&log, nil))}
	for _, reason := range []string{"permission", "permission", "read", "", "read"} {
		var err error
		if reason != "" {
			err = errors.New("provider diagnostic")
		}
		c.cloudCheckWarning("one", "checking pool", reason, err)
	}
	if got := strings.Count(log.String(), "provider diagnostic"); got != 3 {
		t.Fatalf("expected three diagnostics across repeat, change and recovery, got %d: %s", got, log.String())
	}
}
