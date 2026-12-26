// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Keep the fleet fixed. Each checkPasses call gives the current counts
// for one walk or sweep, including calls shared with other incidents.
const waitingNodes = 50

type liveRequests struct {
	nodeGets, nodeLists, configGets, daemonGets, podLists, eventLists int
	recycleChecks, deleteChecks, growChecks                           int
}

type waitingFleet struct {
	c         *Controller
	st        *sqlite.Store
	live      *kubernetes.Platform
	incidents []*types.Incident
	requests  func(func()) (int, int)
	mu        sync.Mutex
	counts    liveRequests
}

func fleetNode(i int) string { return fmt.Sprintf("worker-%02d", i) }

func fleetPin(name string) *cloud.NodeIdentity {
	return &cloud.NodeIdentity{Node: name, NodeUID: "uid-" + name, ProviderID: "aws:///zone/i-" + name, InstanceID: "i-" + name, BootID: "boot-" + name}
}

func newWaitingFleet(t *testing.T, engine *playbook.Engine, book string, missing int) *waitingFleet {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &waitingFleet{st: st}
	now := time.Now().UTC()
	nodes := corev1.NodeList{TypeMeta: metav1.TypeMeta{Kind: "NodeList", APIVersion: "v1"}, ListMeta: metav1.ListMeta{ResourceVersion: "5"}}
	for i := range waitingNodes + missing {
		name := fleetNode(i)
		pin := fleetPin(name)
		labels := map[string]string{"pool": "train", "eks.amazonaws.com/nodegroup": "train"}
		nodes.Items = append(nodes.Items, corev1.Node{
			TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: apitypes.UID(pin.NodeUID), Labels: labels, ResourceVersion: "5"},
			Spec:       corev1.NodeSpec{ProviderID: pin.ProviderID},
			Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: pin.BootID}, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		})
		if err := st.UpsertNode(t.Context(), &types.Node{Name: name, Labels: labels}); err != nil {
			t.Fatal(err)
		}
		if i < waitingNodes {
			f.incidents = append(f.incidents, &types.Incident{ID: "inc-" + name, Class: types.ClassFellOffBus, Target: types.Target{Node: name, GPUUUID: "GPU-" + name}, State: types.StateEvaluating, Playbook: book, OpenedAt: now, UpdatedAt: now, StateChangedAt: now})
		}
	}
	f.live, f.requests = poolAPI(t, nodes, func(r *http.Request) any {
		if r.Method != http.MethodGet {
			return nil
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case missing > 0 && r.URL.Path == "/api/v1/nodes" && f.live.NodeInventorySynced():
			// The informer saw every member. A readiness list omits some,
			// though individual reads of those members still succeed.
			f.counts.nodeLists++
			listed := nodes
			listed.Items = listed.Items[:waitingNodes]
			return listed
		case r.URL.Path == "/api/v1/namespaces/system/configmaps/test-runtime":
			f.counts.configGets++
			return &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"}, Data: map[string]string{"config-digest": "newer"}}
		case strings.HasPrefix(r.URL.Path, "/apis/apps/v1/namespaces/system/daemonsets/"):
			f.counts.daemonGets++
			name := strings.TrimPrefix(r.URL.Path, "/apis/apps/v1/namespaces/system/daemonsets/")
			ds := &appsv1.DaemonSet{TypeMeta: metav1.TypeMeta{Kind: "DaemonSet", APIVersion: "apps/v1"}, ObjectMeta: metav1.ObjectMeta{Name: name}}
			if name == "kubeneuron-agent" {
				ds.UID = "uid-ds"
				ds.OwnerReferences = []metav1.OwnerReference{{UID: "installation", Controller: new(true)}}
				ds.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}}
			}
			return ds
		case r.URL.Path == "/api/v1/namespaces/system/pods":
			f.counts.podLists++
			pod := agentRefusing(78, 2, now.Add(-time.Minute))
			pod.Spec.NodeName = strings.TrimPrefix(r.URL.Query().Get("fieldSelector"), "spec.nodeName=")
			return &corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}, Items: []corev1.Pod{*pod}}
		case r.URL.Path == "/api/v1/namespaces/default/events":
			f.counts.eventLists++
			return &corev1.EventList{TypeMeta: metav1.TypeMeta{Kind: "EventList", APIVersion: "v1"}}
		}
		return nil
	})
	f.live.SetInstanceRecycler(f)
	gate := safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2, MaxConcurrentReboots: 1})
	f.c = New(st, st, engine, gate, safety.NewFlapDetector(100, time.Hour), f.live, nil, &recordingNotifier{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

// The API server handles Kubernetes reads. The provider answers the checks
// without removing a machine or returning the grown pool to its old size.
func (f *waitingFleet) InstanceID(providerID string) (string, error) {
	return strings.TrimPrefix(providerID, "aws:///zone/"), nil
}
func (f *waitingFleet) NodeEventSources() []string { return []string{"provider"} }
func (f *waitingFleet) CheckRecycle(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts.recycleChecks++
	return nil
}
func (f *waitingFleet) Recycle(context.Context, string) error { panic("unexpected recycle") }
func (f *waitingFleet) Replace(context.Context, string) error { panic("unexpected replacement") }
func (f *waitingFleet) ObserveRemoveFirstDelete(context.Context, string, string, string) (removefirst.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts.deleteChecks++
	return removefirst.Listed, nil
}
func (f *waitingFleet) ObserveRemoveFirstGrow(_ context.Context, g removefirst.Grow) (removefirst.GrowObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts.growChecks++
	return removefirst.GrowObservation{Size: g.Target}, nil
}

func (f *waitingFleet) seed(t *testing.T) {
	t.Helper()
	for _, inc := range f.incidents {
		if err := f.st.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
}

// Check the requests of each pass separately. One setup pass lets the first
// hold be recorded. A lower count due to incidents leaving the wait must fail.
func (f *waitingFleet) checkPasses(t *testing.T, pass func(context.Context), want liveRequests) {
	t.Helper()
	ctx := t.Context()
	pass(ctx)
	for _, inc := range f.incidents {
		got := mustIncident(t, f.st, inc.ID)
		if got.State != inc.State || got.StepIndex != inc.StepIndex || got.RemediationSlotHeld || f.c.isInFlight(inc.ID) {
			t.Fatalf("%s after setup: %s step %d, want %s without a slot", inc.ID, got.State, got.StepIndex, inc.State)
		}
	}
	read := func() []*types.Incident {
		all, err := f.st.ListIncidents(ctx, store.IncidentFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	before := read()
	for i := 1; i <= 3; i++ {
		f.mu.Lock()
		f.counts = liveRequests{}
		f.mu.Unlock()
		lists, gets := f.requests(func() { pass(ctx) })
		f.mu.Lock()
		got := f.counts
		f.mu.Unlock()
		got.nodeGets += gets
		got.nodeLists += lists
		if got != want {
			t.Errorf("pass %d: got %+v, want %+v", i, got, want)
		}
		if !reflect.DeepEqual(before, read()) {
			t.Fatalf("pass %d changed the waiting incidents", i)
		}
	}
}

func waitingBook(t *testing.T, actions ...string) *waitingFleet {
	t.Helper()
	b := &playbook.Playbook{Name: "wait", Target: "node"}
	for _, action := range actions {
		b.Steps = append(b.Steps, playbook.Step{Name: strings.Split(action, ".")[1], Action: action})
	}
	return newWaitingFleet(t, ladderEngine(t, recoverymode.Approval, recoverymode.RemoveFirst, true, b), b.Name, 0)
}

func (f *waitingFleet) pendingConfig() {
	f.c.ConfigurePublishedConfig(f.live.Client().CoreV1().ConfigMaps("system"), "test")
}

func (f *waitingFleet) wantReason(t *testing.T, part string) {
	t.Helper()
	for _, inc := range f.incidents {
		if reason := parkReason(t, f.st, inc.ID); !strings.Contains(reason, part) {
			t.Fatalf("%s: got %q, want %q", inc.ID, reason, part)
		}
	}
}

func TestSteadyRequestsEvaluatingUnloadedConfigMap(t *testing.T) {
	f := waitingBook(t, "platform.cordon")
	f.pendingConfig()
	f.seed(t)
	// Each incident reads the same digest.
	f.checkPasses(t, f.c.reconcile, liveRequests{configGets: waitingNodes})
	f.wantReason(t, "has not yet loaded the published configuration")
}

func TestSteadyRequestsWaitingBeforeCordonAgentDaemonSetsAndPods(t *testing.T) {
	f := waitingBook(t, "platform.cordon", "agent.reboot")
	f.c.ConfigureNodeAgentPods(f.live.Client(), "system", "installation", []string{"kubeneuron-agent", "journal", "companion", "legacy"})
	f.seed(t)
	// Only the later step needs an agent. Each incident checks the
	// installation before the first step.
	f.checkPasses(t, f.c.reconcile, liveRequests{daemonGets: 4 * waitingNodes, podLists: waitingNodes})
	f.wantReason(t, "the agent could not find nvidia-smi")
}

func TestSteadyRequestsRecycleHeldByConfigNodeAndProvider(t *testing.T) {
	f := waitingBook(t, "platform.recycle_node")
	f.pendingConfig()
	f.seed(t)
	// Each incident checks viability before the configuration hold.
	f.checkPasses(t, f.c.reconcile, liveRequests{nodeGets: waitingNodes, recycleChecks: waitingNodes, configGets: waitingNodes})
	f.wantReason(t, "has not yet loaded the published configuration")
}

func TestSteadyRequestsPausedRestoreWithoutQuiesceNodeList(t *testing.T) {
	f := waitingBook(t, "platform.restore_accelerator_stack")
	f.seed(t)
	for _, inc := range f.incidents {
		approveRound(t, f.c, f.st, inc.ID)
		inc.State = types.StateAwaitingApproval
	}
	f.c.gate.Pause()
	// Without an ownership pin the paused restore makes no node list request.
	f.checkPasses(t, f.c.reconcile, liveRequests{})
	f.wantReason(t, "paused for all nodes")
}

func TestSteadyRequestsNeedsHumanCloudNodeIdentity(t *testing.T) {
	f := waitingBook(t, "platform.replace_node")
	for _, inc := range f.incidents {
		inc.State = types.StateNeedsHuman
		inc.RepairNodeUID = fleetPin(inc.Target.Node).NodeUID
	}
	f.seed(t)
	// Each incident checks presence and identity separately.
	f.checkPasses(t, f.c.resolveIncidentsOnVanishedNodes, liveRequests{nodeGets: 2 * waitingNodes})
}

func TestSteadyRequestsNeedsHumanSameNodePresence(t *testing.T) {
	f := waitingBook(t, "platform.cordon")
	for _, inc := range f.incidents {
		inc.State = types.StateNeedsHuman
		inc.Target.Node = fleetNode(0)
	}
	f.seed(t)
	// Each incident checks the same node.
	f.checkPasses(t, f.c.resolveIncidentsOnVanishedNodes, liveRequests{nodeGets: waitingNodes})
}

func TestSteadyRequestsLinkedInterruptionOriginalNodeAndEvents(t *testing.T) {
	f := waitingBook(t, "platform.cordon")
	current := map[string]bool{}
	for _, inc := range f.incidents {
		inc.State = types.StateNeedsHuman
		inc.Class = types.ClassCloudInterruption
		inc.Target.GPUUUID = ""
		inc.CloudIdentity = fleetPin(inc.Target.Node)
		current[inc.Target.Node] = true
	}
	f.seed(t)
	for _, inc := range f.incidents {
		n := interruptionNotice{Kind: cloud.InterruptionRebalance, Replacement: "owner-" + inc.ID, Key: inc.ID, SeenAt: inc.OpenedAt}
		if err := f.c.appendNotice(t.Context(), inc, n, "linked"); err != nil {
			t.Fatal(err)
		}
	}
	// Each link triggers a check of the original machine on every sweep.
	f.checkPasses(t, func(ctx context.Context) {
		open, err := f.c.openInterruptionIncidents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f.c.endInterruptions(ctx, open, current, nil)
	}, liveRequests{nodeGets: waitingNodes, eventLists: waitingNodes})
}

func TestSteadyRequestsGrowthHeldDeleteAndPoolObservations(t *testing.T) {
	f := waitingBook(t, "platform.replace_node")
	for _, inc := range f.incidents {
		name := inc.Target.Node
		inc.State = types.StateNeedsHuman
		inc.CloudIdentity = fleetPin(name)
		inc.RemoveFirst = &types.RemoveFirstRecord{Version: 1, Provider: "aws", DeleteTarget: inc.CloudIdentity, MachineName: name,
			RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: inc.ID, Instance: inc.CloudIdentity.InstanceID, Pool: "pool-" + name,
				Phase: types.RemoveFirstGrowthHeld, PlannedAt: inc.OpenedAt, State: map[string]string{stateCountBefore: "2"}}}
	}
	f.seed(t)
	// Each open plan checks both the machine and the pool size on every pass.
	f.checkPasses(t, f.c.reconcile, liveRequests{nodeGets: waitingNodes, deleteChecks: waitingNodes, growChecks: waitingNodes})
}

type waitingPoolPlatform struct{ *kubernetes.Platform }

func (p *waitingPoolPlatform) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return (&autoCloudPlatform{}).RecoveryEligibility(ctx, pin)
}

func TestSteadyRequestsRemoveFirstHeldPoolNodeAndEvents(t *testing.T) {
	f := newWaitingFleet(t, modeEngine(t, recoverymode.Approval, nil), "cloud-replace", 0)
	f.c.platform = &waitingPoolPlatform{f.live}
	for _, inc := range f.incidents {
		inc.CloudIdentity = fleetPin(inc.Target.Node)
	}
	f.seed(t)
	now := time.Now().UTC()
	other := &types.Incident{ID: "other", Class: types.ClassFellOffBus, Target: types.Target{Node: "other"}, State: types.StateNeedsHuman,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now, CloudIdentity: fleetPin("other"),
		RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, EndedAt: &now, RemoveFirstPlan: cloud.RemoveFirstPlan{Pool: "train", Operation: "op", PlannedAt: now}}}
	if err := f.st.CreateIncident(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	// Each incident reads its pool before consulting the availability cache.
	f.checkPasses(t, f.c.reconcile, liveRequests{nodeGets: waitingNodes, eventLists: waitingNodes})
	f.wantReason(t, "pool train waits for an operator")
}

func TestSteadyRequestsAutomaticHeldMissingPoolMemberReads(t *testing.T) {
	const missing = 2
	settings := autoSettings()
	settings.MaxConcurrentNodes, settings.MaxUnhealthyPercent = 0, 100
	f := newWaitingFleet(t, drainFirstEngine(t, settings), "drain-first", missing)
	f.c.platform = &livePoolPlatform{Platform: f.live}
	f.live.StartNodeCache(t.Context())
	eventually(t, "the node cache is synced", f.live.NodeInventorySynced)
	f.c.gate.SetDryRun(true)
	qualifyAutoProfile(t, f.c)
	for _, inc := range f.incidents {
		inc.CloudIdentity = fleetPin(inc.Target.Node)
	}
	f.seed(t)
	// Each decision reads every missing member again.
	f.checkPasses(t, f.c.reconcile, liveRequests{nodeLists: 1, nodeGets: missing * waitingNodes})
	f.wantReason(t, "already recovering 0 node(s), its limit")
}
