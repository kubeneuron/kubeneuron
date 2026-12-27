// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// healthCheckNode is a controller that runs diagnostics and one node, gpu-a,
// whose agent reports now and whose fresh accelerator report the one
// runtime profile selects: a Quick health check on it is queued. Each case
// changes one of these before the check is asked for.
type healthCheckNode struct {
	c        *Controller
	st       *sqlite.Store
	platform *labelledNodes
	now      time.Time
}

func newHealthCheckNode(t *testing.T, now time.Time, withReport bool) healthCheckNode {
	t.Helper()
	c, st := newIngestTestController(t)
	ctx := t.Context()
	limits := safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1}
	if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &limits}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{runtimeContractProfile()}); err != nil {
		t.Fatal(err)
	}
	nodes := &labelledNodes{labels: map[string]map[string]string{"gpu-a": {"pool": "a100"}}}
	c.platform = nodes
	if err := st.UpsertNode(ctx, &types.Node{Name: "gpu-a", UID: "gpu-a-uid", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	if withReport {
		report := runtimeContractReport("gpu-a", "gpu-a-uid", now)
		if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
			t.Fatal(err)
		}
	}
	return healthCheckNode{c: c, st: st, platform: nodes, now: now}
}

// A Quick health check that the shared decision does not permit is recorded
// blocked with no action queued; its outcome is the decision's summary and
// its next step the decision's required action. Each case is one reason the
// controller's snapshot of the node gives today.
func TestQuickHealthCheckDecisionsFromTheControllerSnapshot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lastSeen := now.Add(-time.Hour)
	staleReport := now.Add(-10 * time.Minute)
	control := newHealthCheckNode(t, now, true)
	run, _, err := control.c.Operations().CreateHealthCheck(t.Context(), "alice", operations.HealthCheckRequest{
		Node: "gpu-a", Profile: operations.HealthCheckQuick, Reason: "check", IdempotencyKey: "quick",
	})
	if err != nil || run.State != "queued" || run.ActionID == "" || run.Decision.State != decision.StateEligible {
		t.Fatalf("Quick health check on the unchanged node = %+v, %v; want queued and Eligible", run, err)
	}
	for _, tc := range []struct {
		name string
		node string
		// noReport leaves out the fresh accelerator report.
		noReport    bool
		edit        func(context.Context, *testing.T, healthCheckNode)
		state       decision.State
		codes       []decision.ReasonCode
		outcome     string
		nextActions []string
	}{
		{
			name: "a node of the cluster with no inventory row has no UID",
			node: "gpu-b",
			edit: func(_ context.Context, _ *testing.T, f healthCheckNode) {
				f.platform.set("gpu-b", map[string]string{"pool": "a100"})
			},
			state: decision.StateUnknown,
			codes: []decision.ReasonCode{decision.ReasonSnapshotIncomplete},
			outcome: "Unknown: SnapshotIncomplete — KubeNeuron has no current record of node gpu-b: the cluster lists it, but no KubeNeuron agent has registered from it since it joined the cluster. " +
				"Until one does, KubeNeuron assesses nothing on this node. Check the agent Pod on the node: " +
				"kubectl -n <namespace> get pods -l kubeneuron.io/agent=true --field-selector spec.nodeName=gpu-b (<namespace> is the namespace the KubeNeuron agents run in)",
		},
		{
			name: "an incident step holds the node's action lease",
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				if err := f.st.EnqueueAction(ctx, "gpu-a", types.Action{ID: "incident-step", Type: types.ActionRunDiag, Timeout: time.Minute}); err != nil {
					t.Fatal(err)
				}
				if _, err := f.st.ClaimNextAction(ctx, "gpu-a", "boot-a", time.Minute); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateBlocked,
			codes: []decision.ReasonCode{decision.ReasonSharedOwnershipConflict},
			outcome: "Blocked: SharedOwnershipConflict — KubeNeuron did not find node gpu-a free for this request: an incident holds the node's repair slot, " +
				"or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents",
			nextActions: []string{"resolve_conflicting_ownership"},
		},
		{
			name: "an incident on the node has not ended",
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				if err := f.st.CreateIncident(ctx, &types.Incident{
					ID: "open-incident", Target: types.Target{Node: "gpu-a", GPUUUID: "GPU-a"},
					Class: types.ClassECCDBE, State: types.StateAwaitingApproval, Playbook: "ecc-dbe",
					SignalSeen: 1, OpenedAt: f.now, UpdatedAt: f.now, StateChangedAt: f.now,
				}); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateBlocked,
			codes: []decision.ReasonCode{decision.ReasonIncidentConflict},
			outcome: "Blocked: IncidentConflict — An incident for node gpu-a is not closed: its state is not RESOLVED, EXPIRED or SUPERSEDED. " +
				"While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents",
			nextActions: []string{"resolve_conflicting_ownership"},
		},
		{
			name: "an incident on the node holds the remediation slot",
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				if err := f.st.CreateIncident(ctx, &types.Incident{
					ID: "executing-incident", Target: types.Target{Node: "gpu-a", GPUUUID: "GPU-a"},
					Class: types.ClassECCDBE, State: types.StateExecuting, Playbook: "ecc-dbe",
					RemediationSlotHeld: true, SignalSeen: 1, OpenedAt: f.now, UpdatedAt: f.now, StateChangedAt: f.now,
				}); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateBlocked,
			codes: []decision.ReasonCode{decision.ReasonSharedOwnershipConflict},
			outcome: "Blocked: SharedOwnershipConflict — KubeNeuron did not find node gpu-a free for this request: an incident holds the node's repair slot, " +
				"or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents",
			nextActions: []string{"resolve_conflicting_ownership"},
		},
		{
			name: "the node's agent has gone silent",
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				if err := f.st.UpsertNode(ctx, &types.Node{Name: "gpu-a", UID: "gpu-a-uid", AgentLastSeen: lastSeen}); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateUnknown,
			codes: []decision.ReasonCode{decision.ReasonNoHealthyAgent},
			outcome: "Unknown: NoHealthyAgent — The agent on node gpu-a has not reported since " + lastSeen.Format(time.RFC3339) +
				", so a Quick or Extended health check cannot run there. A Passive check still completes: it records what KubeNeuron already knows about the node." +
				" To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN",
			nextActions: []string{"refresh_evidence"},
		},
		{
			name:     "the node's agent has gone silent and never sent an accelerator report",
			noReport: true,
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				if err := f.st.UpsertNode(ctx, &types.Node{Name: "gpu-a", UID: "gpu-a-uid", AgentLastSeen: lastSeen}); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateUnknown,
			codes: []decision.ReasonCode{decision.ReasonNoHealthyAgent},
			outcome: "Unknown: NoHealthyAgent — The agent on node gpu-a has not reported since " + lastSeen.Format(time.RFC3339) +
				", so a Quick or Extended health check cannot run there. A Passive check still completes: it records what KubeNeuron already knows about the node." +
				" To see whether the agent reports again: kubeneuronctl nodes, column AGENT LAST SEEN",
			nextActions: []string{"refresh_evidence"},
		},
		{
			name: "no runtime profile selects the node",
			edit: func(_ context.Context, _ *testing.T, f healthCheckNode) {
				f.platform.set("gpu-a", map[string]string{"pool": "other"})
			},
			state: decision.StateObservedOnly,
			codes: []decision.ReasonCode{decision.ReasonProfileMismatch},
			outcome: `ObservedOnly: ProfileMismatch — no AcceleratorRuntimeProfile selects this node, so KubeNeuron runs no GPU reset and no DCGM diagnostic on it.` +
				` Observation and node replacement do not need a profile. To allow those actions, create an AcceleratorRuntimeProfile that selects the node;` +
				` see "Allow actions on a GPU node" in docs/accelerator-runtime-profiles.md`,
			nextActions: []string{"review_runtime_profile"},
		},
		{
			name: "two runtime profiles select the node",
			edit: func(_ context.Context, t *testing.T, f healthCheckNode) {
				second := runtimeContractProfile()
				second.Name = "nvidia-a100-second"
				if err := f.c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{runtimeContractProfile(), second}); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateObservedOnly,
			codes: []decision.ReasonCode{decision.ReasonProfileMismatch},
			outcome: "ObservedOnly: ProfileMismatch — more than one AcceleratorRuntimeProfile selects this node, so KubeNeuron applies none." +
				" Change their selectors so that only one selects it",
			nextActions: []string{"review_runtime_profile"},
		},
		{
			name:     "the agent reports but its accelerator report is stale",
			noReport: true,
			edit: func(ctx context.Context, t *testing.T, f healthCheckNode) {
				report := runtimeContractReport("gpu-a", "gpu-a-uid", staleReport)
				if err := f.st.UpsertAcceleratorReport(ctx, &report); err != nil {
					t.Fatal(err)
				}
			},
			state: decision.StateUnknown,
			codes: []decision.ReasonCode{decision.ReasonEvidenceStale},
			outcome: "Unknown: EvidenceStale — the last accelerator report from this node's agent is from " + staleReport.Format(time.RFC3339) +
				", older than 5 minutes. The agent still reports in, but has sent no newer accelerator report. Check the agent log on this node",
			nextActions: []string{"refresh_evidence"},
		},
		{
			name:        "the agent reports but has sent no accelerator report",
			noReport:    true,
			state:       decision.StateUnknown,
			codes:       []decision.ReasonCode{decision.ReasonEvidenceStale},
			outcome:     "Unknown: EvidenceStale — the agent on this node reports in, but it registered no GPUs and has sent no accelerator report. Check the agent log on this node",
			nextActions: []string{"refresh_evidence"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHealthCheckNode(t, now, !tc.noReport)
			ctx := t.Context()
			if tc.edit != nil {
				tc.edit(ctx, t, f)
			}
			node := tc.node
			if node == "" {
				node = "gpu-a"
			}
			run, _, err := f.c.Operations().CreateHealthCheck(ctx, "alice", operations.HealthCheckRequest{
				Node: node, Profile: operations.HealthCheckQuick, Reason: "check", IdempotencyKey: "quick",
			})
			if err != nil {
				t.Fatalf("Quick health check = %v, want a blocked run", err)
			}
			if run.State != "blocked" || run.ActionID != "" {
				t.Fatalf("run = state %s action %q, want blocked with no action", run.State, run.ActionID)
			}
			if run.Decision.State != tc.state || !slices.Equal(run.Decision.ReasonCodes, tc.codes) || run.Decision.Permitted() {
				t.Fatalf("decision = %s %v permitted %v, want %s %v not permitted", run.Decision.State, run.Decision.ReasonCodes, run.Decision.Permitted(), tc.state, tc.codes)
			}
			if run.Outcome != tc.outcome {
				t.Fatalf("outcome = %q\nwant %q", run.Outcome, tc.outcome)
			}
			if !slices.Equal(run.Decision.RequiredActions, tc.nextActions) {
				t.Fatalf("next step = %v, want %v", run.Decision.RequiredActions, tc.nextActions)
			}
			if queued, err := f.st.ClaimNextAction(ctx, node, "boot-b", time.Minute); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("next action on the node = %+v, %v; want none queued", queued, err)
			}
		})
	}
}

// secondLookupFails answers the first label lookup of a snapshot and fails the
// one for the maintenance windows.
type secondLookupFails struct {
	*labelledNodes
	lookups int
}

func (p *secondLookupFails) NodeLabels(ctx context.Context, node string) (map[string]string, bool, error) {
	if p.lookups++; p.lookups%2 == 0 {
		return nil, false, errors.New("node cache unavailable")
	}
	return p.labelledNodes.NodeLabels(ctx, node)
}

// A window that is taken as active only because the node's labels could not be
// read neither satisfies a request that runs in a window alone nor is given as
// the reason that blocks another. A request that runs in and out of a window
// goes on.
func TestGuessedMaintenanceWindowAdmitsNothing(t *testing.T) {
	now := time.Now().UTC()
	n := newHealthCheckNode(t, now, true)
	n.c.SetMaintenanceWindows([]config.MaintenanceWindow{{Name: "service", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		MatchLabels: map[string]string{"pool": "a100"}}})
	needs := decision.Request{Class: decision.ActionDiagnostic, MaintenanceRequired: true, AllowDuringMaintenance: true}
	if s, err := n.c.BuildDecisionSnapshot(t.Context(), "gpu-a", needs); err != nil || !s.MaintenanceActive {
		t.Fatalf("read labels: active %v, err %v; want active", s.MaintenanceActive, err)
	}
	n.c.platform = &secondLookupFails{labelledNodes: n.platform}
	if _, err := n.c.BuildDecisionSnapshot(t.Context(), "gpu-a", needs); !errors.Is(err, operations.ErrUnavailable) {
		t.Fatalf("a request that needs the window: err %v, want unavailable", err)
	}
	for _, class := range []decision.ActionClass{decision.ActionObserve, decision.ActionDiagnostic, decision.ActionSimulate,
		decision.ActionRemediate, decision.ActionAutonomous} {
		if _, err := n.c.BuildDecisionSnapshot(t.Context(), "gpu-a", decision.Request{Class: class}); !errors.Is(err, operations.ErrUnavailable) {
			t.Fatalf("a %s request that a window blocks: err %v, want unavailable", class, err)
		}
	}
	quick := decision.Request{Class: decision.ActionDiagnostic, AllowDuringMaintenance: true}
	if s, err := n.c.BuildDecisionSnapshot(t.Context(), "gpu-a", quick); err != nil || !decision.Evaluate(s).Permitted() {
		t.Fatalf("a request that runs in and out of a window: %+v, err %v; want permitted", decision.Evaluate(s), err)
	}
}

// The outcome of a failed health check whose result could not be read names the
// GPUs with persistence mode off also while a maintenance window could not be
// checked against the node.
func TestUnreadMaintenanceWindowKeepsThePersistenceModeNote(t *testing.T) {
	now := time.Now().UTC()
	n := newHealthCheckNode(t, now, false)
	ctx := t.Context()
	report := runtimeContractReport("gpu-a", "gpu-a-uid", now)
	report.Devices[0].Attributes = map[string]string{
		types.DeviceAttributeNVIDIAGPUIndex:        "0",
		types.DeviceAttributeNVIDIAPersistenceMode: types.PersistenceModeDisabled,
	}
	if err := n.st.UpsertAcceleratorReport(ctx, &report); err != nil {
		t.Fatal(err)
	}
	run, _, err := n.c.Operations().CreateHealthCheck(ctx, "alice", operations.HealthCheckRequest{
		Node: "gpu-a", Profile: operations.HealthCheckQuick, Reason: "check", IdempotencyKey: "quick",
	})
	if err != nil || run.State != "queued" {
		t.Fatalf("health check = %+v, %v; want queued", run, err)
	}
	claimed, err := n.st.ClaimNextAction(ctx, "gpu-a", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.st.CompleteClaimedAction(ctx, claimed.Action.ID, claimed.LeaseToken, "", types.ActionResult{
		ActionID: claimed.Action.ID, Error: "exit status 226", Diag: "v1;result=unread;reason=no-json",
	}); err != nil {
		t.Fatal(err)
	}
	n.c.SetMaintenanceWindows([]config.MaintenanceWindow{{Name: "service", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
		MatchLabels: map[string]string{"pool": "h100"}}})
	p := &secondLookupFails{labelledNodes: n.platform}
	n.c.platform = p
	if err := n.c.Operations().ReconcileHealthChecks(ctx); err != nil {
		t.Fatal(err)
	}
	ended, err := n.c.Operations().GetHealthCheck(ctx, run.ID)
	if err != nil || ended.State != "failed" || !strings.Contains(ended.Outcome, "persistence mode off on GPU 0.") {
		t.Fatalf("run = %s %q, %v; want failed with the GPU named", ended.State, ended.Outcome, err)
	}
	if p.lookups != 2 {
		t.Fatalf("%d label lookups, want the one of the node and the failed one of the window", p.lookups)
	}
}

// An autonomy plan's window without a selector counts although the labels
// for another window it names could not be read, and only a named window does.
func TestAutonomyWindowWithoutASelectorNeedsNoLabels(t *testing.T) {
	now := time.Now().UTC()
	window := func(name, pool string) config.MaintenanceWindow {
		w := config.MaintenanceWindow{Name: name, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}
		if pool != "" {
			w.MatchLabels = map[string]string{"pool": pool}
		}
		return w
	}
	over := window("over", "")
	over.EndsAt = now.Add(-time.Minute)
	windows := []config.MaintenanceWindow{window("pool", "a100"), window("other", "h100"), window("fleet", ""), over}
	for _, tc := range []struct {
		names   []string
		active  bool
		unread  string
		lookups int
	}{
		{[]string{"fleet"}, true, "", 0},
		{[]string{"pool", "other", "fleet"}, true, "", 1},
		{[]string{"pool", "other"}, false, "pool", 1},
		{[]string{"other", "over"}, false, "other", 1},
		{[]string{"over"}, false, "", 0},
	} {
		t.Run(strings.Join(tc.names, ","), func(t *testing.T) {
			n := newHealthCheckNode(t, now, true)
			n.c.SetMaintenanceWindows(windows)
			p := &secondLookupFails{labelledNodes: n.platform, lookups: 1}
			n.c.platform = p
			active, err := n.c.autonomyMaintenanceWindowActive(t.Context(), "gpu-a", tc.names)
			if active != tc.active || (err != nil) != (tc.unread != "") || p.lookups != 1+tc.lookups {
				t.Fatalf("active %v, err %v after %d lookups; want %v, unread %q, %d", active, err, p.lookups-1, tc.active, tc.unread, tc.lookups)
			}
			if err != nil && !strings.Contains(err.Error(), `"`+tc.unread+`"`) {
				t.Fatalf("err %v, want the first unread window %q named", err, tc.unread)
			}
		})
	}
}

// An active window without a selector covers the node whatever its labels are,
// in either order beside a window whose labels could not be read. The labels
// are read once at most.
func TestWindowWithoutASelectorNeedsNoLabels(t *testing.T) {
	now := time.Now().UTC()
	window := func(name string, open bool, labels map[string]string) config.MaintenanceWindow {
		w := config.MaintenanceWindow{Name: name, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), MatchLabels: labels}
		if !open {
			w.EndsAt = now.Add(-time.Minute)
		}
		return w
	}
	a100, h100 := map[string]string{"pool": "a100"}, map[string]string{"pool": "h100"}
	pool, other, fleet, over := window("pool", true, a100), window("other", true, h100), window("fleet", true, nil), window("over", false, nil)
	for _, tc := range []struct {
		name    string
		windows []config.MaintenanceWindow
		want    string
		unread  bool
		lookups int
	}{
		{"first", []config.MaintenanceWindow{fleet, pool}, "fleet", false, 0},
		{"last", []config.MaintenanceWindow{pool, other, fleet}, "fleet", false, 1},
		{"none open", []config.MaintenanceWindow{pool, other, over}, "pool", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newHealthCheckNode(t, now, true)
			n.c.SetMaintenanceWindows(tc.windows)
			p := &secondLookupFails{labelledNodes: n.platform, lookups: 1}
			n.c.platform = p
			got, active, err := n.c.maintenanceWindow(t.Context(), "gpu-a")
			if got != tc.want || !active || (err != nil) != tc.unread || p.lookups != 1+tc.lookups {
				t.Fatalf("window %q, active %v, err %v after %d lookups; want %q, unread %v, %d",
					got, active, err, p.lookups-1, tc.want, tc.unread, tc.lookups)
			}
			needs := decision.Request{Class: decision.ActionDiagnostic, MaintenanceRequired: true, AllowDuringMaintenance: true}
			p.lookups = 0 // the snapshot asks first
			s, err := n.c.BuildDecisionSnapshot(t.Context(), "gpu-a", needs)
			if errors.Is(err, operations.ErrUnavailable) != tc.unread || (err == nil) != s.MaintenanceActive {
				t.Fatalf("a request that needs the window: active %v, err %v; want unavailable %v", s.MaintenanceActive, err, tc.unread)
			}
		})
	}
}
