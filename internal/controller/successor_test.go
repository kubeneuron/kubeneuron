// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const successorNodeName = "n9"

// successorPlatform is a cloud platform whose provider prepares successors in
// a simulated pool. Every cloud mutation is recorded.
type successorPlatform struct {
	autoCloudPlatform

	mu sync.Mutex
	// unavailable: CheckAddFirst's refusal; capacity / ambiguous: what the
	// request answers; createAfter: polls before the successor appears.
	zonePolicy      recoverymode.SuccessorZone
	poolZones       string
	constraintReads int
	constraintErr   error
	unavailable     error
	capacity        error
	ambiguous       bool
	ambiguousErr    error
	// nextPool, when set, is the pool a requested successor reports.
	nextPool             string
	createAfter          int
	polls                int
	requests             int
	nodeReady            bool
	successorAllocatable int64
	successorWorkload    bool
	releaseErr           error
	// releaseFinds: the release is the first to see the new machine.
	releaseFinds    bool
	replaceErr      error
	replaceAttempts int
	// oldGPUs is what the replaced node advertises; dropAfterPlan sets it to
	// 0 once the operation is planned. prepareErrs / nodeErrs: transient
	// failures of the next requested-phase polls and successor node reads.
	oldGPUs               int64
	oldNoResource         bool
	dropAfterPlan         bool
	plans                 int
	prepareErrs, nodeErrs int

	// removeFirstRefusal: RemoveFirstAvailable's answer.
	removeFirstRefusal error

	created    time.Time
	cordoned   map[string][]string
	drained    []string
	released   []cloud.Successor
	replacedBy []cloud.Successor
	plain      []string // ReplacePinnedNode: remove-first

	// gate, when set, holds each replacement until it is closed; held counts
	// the replacements it held. readErr fails the live reads of a Node.
	gate    chan struct{}
	held    int
	readErr error
	// lostReply fails a replacement after it removed the machine, as a call
	// whose answer was lost does.
	lostReply error
	// nodeLingers keeps the Node of a removed machine, as EKS does for
	// minutes after the instance is terminated.
	nodeLingers bool
	// observe, when set, answers the reads of the pool after a recorded
	// delete, under mu; otherwise the pinned instance is gone once a
	// replacement or someone else removed it, and untouched before.
	// finished counts the replacements closed from the pool; finishErr
	// fails them.
	observe   func() (addfirst.Observation, error)
	finished  int
	finishErr error
	// removedOutside are the machines someone else removed: the cluster
	// autoscaler or a person. presenceErr fails the reads of whether a Node
	// exists; failedPresenceReads counts them.
	removedOutside      []string
	presenceErr         error
	failedPresenceReads int
	// registeredAgain are the Nodes deleted and registered again under
	// their name, with when: another object on the same machine and boot,
	// as the kubelet registers again after kubectl delete node.
	registeredAgain map[string]time.Time

	// markers are the pool's tags, which refuse the request of another
	// operation; markerErr fails their read. leaveMarker is put on the
	// pool by the next request, as a tag that came after the preflight.
	markers     []poolmarker.Marker
	markerErr   error
	markerReads int
	leaveMarker *poolmarker.Marker
	// unmarked is a provider that writes no markers, as on EKS and GKE.
	unmarked bool
	// labels are the labels every Node has, such as its pool's.
	labels map[string]string
}

func newSuccessorPlatform() *successorPlatform {
	return &successorPlatform{nodeReady: true, successorAllocatable: 8, oldGPUs: 8, cordoned: map[string][]string{}}
}

func (p *successorPlatform) CloudRecyclingConfigured() bool                 { return true }
func (p *successorPlatform) CheckRecycleNode(context.Context, string) error { return nil }
func (p *successorPlatform) RecycleNode(context.Context, string) error      { return nil }
func (p *successorPlatform) ReplaceNode(context.Context, string) error      { return nil }

func (p *successorPlatform) AddFirstAvailable(context.Context, cloud.NodeIdentity) error {
	return p.unavailable
}

func (p *successorPlatform) RemoveFirstAvailable(context.Context, cloud.NodeIdentity) error {
	return p.removeFirstRefusal
}

func (p *successorPlatform) MarksPools() bool { return !p.unmarked }

func (p *successorPlatform) PoolMarkers(context.Context, cloud.NodeIdentity) ([]poolmarker.Marker, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.markerReads++
	return slices.Clone(p.markers), p.markerErr
}

func (p *successorPlatform) PrepareSuccessor(_ context.Context, pin cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch s.Phase {
	case "":
		p.plans++
		s.Phase, s.Pool = cloud.SuccessorPlanned, "train"
		s.State = map[string]string{"members": "4", "pool_zones": p.poolZones}
		if p.dropAfterPlan {
			p.oldGPUs = 0
		}
	case cloud.SuccessorPlanned:
		if p.leaveMarker != nil {
			p.markers, p.leaveMarker = append(p.markers, *p.leaveMarker), nil
		}
		for _, m := range p.markers {
			if m.Successor != poolmarker.SuccessorToken(s.Operation) {
				return s, &poolmarker.Refused{Marker: m, Refusal: "pool train carries the tag of another replacement; waiting"}
			}
		}
		p.requests++
		if p.capacity != nil {
			return s, p.capacity
		}
		s.Phase = cloud.SuccessorRequested
	case cloud.SuccessorRequested:
		if p.prepareErrs > 0 {
			p.prepareErrs--
			return s, errors.New("the cloud API timed out")
		}
		if p.ambiguousErr != nil {
			return s, p.ambiguousErr
		}
		if p.ambiguous {
			return s, fmt.Errorf("two new instances in pool train: %w", cloud.ErrNeedsOperator)
		}
		if p.nextPool != "" {
			s.Pool = p.nextPool
			return s, nil
		}
		p.polls++
		if p.polls > p.createAfter {
			s.Phase, s.ProviderID = cloud.SuccessorCreated, "aws:///zone/i-"+successorNodeName
			p.created = time.Now()
		}
	}
	return s, nil
}

func (p *successorPlatform) SuccessorNode(_ context.Context, providerID string) (platform.SuccessorNode, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if providerID == "aws:///zone/i-n1" && p.poolZones != "" {
		return platform.SuccessorNode{Found: true, Name: "n1", UID: "uid-n1", Zone: "a"}, nil
	}
	if providerID == "" || p.created.IsZero() {
		return platform.SuccessorNode{}, nil
	}
	if p.nodeErrs > 0 {
		p.nodeErrs--
		return platform.SuccessorNode{}, errors.New("the node list timed out")
	}
	return platform.SuccessorNode{Found: true, Name: successorNodeName, UID: "uid-" + successorNodeName,
		CreatedAt: p.created, Ready: p.nodeReady, Allocatable: map[string]int64{topology.ResourceWholeGPU: p.successorAllocatable}}, nil
}

func (p *successorPlatform) ReleaseSuccessor(_ context.Context, s cloud.Successor) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.releaseErr != nil {
		return p.releaseErr
	}
	if p.releaseFinds && s.Phase != cloud.SuccessorCreated {
		return firstSeen(s)
	}
	p.released = append(p.released, s)
	return nil
}

// holdReplacement waits for the gate, when one is set.
func (p *successorPlatform) holdReplacement() {
	p.mu.Lock()
	gate := p.gate
	if gate != nil {
		p.held++
	}
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
}

func (p *successorPlatform) ReplacePinnedNodeWithSuccessor(_ context.Context, pin cloud.NodeIdentity, s cloud.Successor) error {
	p.holdReplacement()
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.Instance != pin.InstanceID {
		return errors.New("wrong instance")
	}
	p.replaceAttempts++
	if p.replaceErr != nil {
		return p.replaceErr
	}
	p.replacedBy = append(p.replacedBy, s)
	return p.lostReply
}

var _ platform.SuccessorDeleteRecorder = (*successorPlatform)(nil)

// ReplacePinnedNodeWithSuccessorIntent records the delete, then replaces as
// ReplacePinnedNodeWithSuccessor does.
func (p *successorPlatform) ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error {
	if s.Instance != pin.InstanceID {
		return errors.New("wrong instance")
	}
	if record != nil {
		if err := record(); err != nil {
			return err
		}
	}
	return p.ReplacePinnedNodeWithSuccessor(ctx, pin, s)
}

func (p *successorPlatform) ObserveSuccessorReplacement(_ context.Context, s cloud.Successor) (addfirst.Observation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.observe != nil {
		return p.observe()
	}
	for _, r := range p.replacedBy {
		if r.Instance == s.Instance {
			return addfirst.Settled, nil
		}
	}
	if slices.Contains(p.removedOutside, s.Instance) {
		return addfirst.Settled, nil
	}
	return addfirst.Untouched, nil
}

// FinishSuccessorReplacement closes the operation while the pool shows its
// instance gone, as the Kubernetes platform does.
func (p *successorPlatform) FinishSuccessorReplacement(ctx context.Context, s cloud.Successor) (bool, error) {
	observed, err := p.ObserveSuccessorReplacement(ctx, s)
	if err != nil {
		return false, err
	}
	if observed != addfirst.Settled {
		return false, fmt.Errorf("the pool does not show instance %s gone", s.Instance)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finished++
	before := len(p.markers)
	if p.finishErr == nil {
		// Closed: the operation's tag is off the pool.
		p.markers = slices.DeleteFunc(p.markers, func(m poolmarker.Marker) bool { return m.Successor == poolmarker.SuccessorToken(s.Operation) })
	}
	return len(p.markers) < before, p.finishErr
}

func (p *successorPlatform) ReplacePinnedNode(_ context.Context, pin cloud.NodeIdentity) error {
	p.holdReplacement()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plain = append(p.plain, pin.InstanceID)
	return p.lostReply
}

func (p *successorPlatform) NodeResources(_ context.Context, node string) (topology.Resources, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.oldGPUs
	if p.oldNoResource {
		return topology.Resources{}, true, nil
	}
	return topology.Resources{Capacity: map[string]int64{topology.ResourceWholeGPU: n}, Allocatable: map[string]int64{topology.ResourceWholeGPU: n}}, true, nil
}

// machineRemoved reports whether a replacement removed the machine of the
// node: the cloud then deletes its Node, so the live reads find no Node of the
// name and the provider cannot read the pin's live identity, as the
// Kubernetes platform answers once the replaced instance is gone.
func (p *successorPlatform) machineRemoved(node string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.nodeLingers {
		return false
	}
	instance := "i-" + node
	for _, s := range p.replacedBy {
		if s.Instance == instance {
			return true
		}
	}
	return slices.Contains(p.plain, instance) || slices.Contains(p.removedOutside, instance)
}

// removeOutside has someone else remove node's machine, as the cluster
// autoscaler scales a node down or a person deletes it; back undoes it, as
// when a Node of the name is found again.
func (p *successorPlatform) removeOutside(node string, back bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removedOutside = slices.DeleteFunc(p.removedOutside, func(instance string) bool { return instance == "i-"+node })
	if !back {
		p.removedOutside = append(p.removedOutside, "i-"+node)
	}
}

// registerAgain has node's Node deleted and registered again now.
func (p *successorPlatform) registerAgain(node string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.registeredAgain == nil {
		p.registeredAgain = map[string]time.Time{}
	}
	p.registeredAgain[node] = time.Now()
}

// againUID is the UID of node's Node once registered again.
func againUID(node string) string { return "uid-" + node + "-again" }

func nodeNotFound(node string) error {
	return fmt.Errorf("nodes %q not found: %w", node, platform.ErrNodeNotFound)
}

func (p *successorPlatform) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	p.mu.Lock()
	err := p.readErr
	_, again := p.registeredAgain[node]
	labels := maps.Clone(p.labels)
	p.mu.Unlock()
	if err != nil {
		return cloud.NodeRef{}, err
	}
	if p.machineRemoved(node) {
		return cloud.NodeRef{}, nodeNotFound(node)
	}
	ref, err := p.autoCloudPlatform.CloudNode(ctx, node)
	ref.Labels = labels
	if again {
		ref.Identity.NodeUID = againUID(node)
	}
	return ref, err
}

// LiveNodeCreated answers from the live state CloudNode reads: a Node
// registered again was created then, the others long before.
func (p *successorPlatform) LiveNodeCreated(_ context.Context, node string) (string, time.Time, bool, error) {
	p.mu.Lock()
	err := p.readErr
	at, again := p.registeredAgain[node]
	p.mu.Unlock()
	switch {
	case err != nil:
		return "", time.Time{}, false, err
	case p.machineRemoved(node):
		return "", time.Time{}, false, nil
	case again:
		return againUID(node), at, true, nil
	}
	return "uid-" + node, time.Now().Add(-24 * time.Hour), true, nil
}

// matchUID answers MatchCloudNodeUID from a live read of the Node, as the
// Kubernetes platform does.
func matchUID(ref cloud.NodeRef, err error, uid string) (cloud.NodeIdentity, error) {
	if err != nil {
		return cloud.NodeIdentity{}, err
	}
	if ref.Identity.NodeUID != uid {
		return cloud.NodeIdentity{}, cloud.ErrIdentityChanged
	}
	return ref.Identity, nil
}

func (p *successorPlatform) MatchCloudNodeUID(ctx context.Context, node, uid string) (cloud.NodeIdentity, error) {
	ref, err := p.CloudNode(ctx, node)
	return matchUID(ref, err, uid)
}

// RecoveryEligibility checks the pin against the live identity, as the
// Kubernetes platform does.
func (p *successorPlatform) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	ref, err := p.CloudNode(ctx, pin.Node)
	if err != nil {
		return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairUnknown, Reason: "live node identity unavailable"}, err
	}
	if err := pin.Match(ref.Identity); err != nil {
		return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairUnknown, Reason: err.Error()}, err
	}
	return p.autoCloudPlatform.RecoveryEligibility(ctx, pin)
}

func (p *successorPlatform) NodeExists(_ context.Context, node string) (bool, error) {
	p.mu.Lock()
	err := p.presenceErr
	if err != nil {
		p.failedPresenceReads++
	}
	p.mu.Unlock()
	if err != nil {
		return false, err
	}
	return !p.machineRemoved(node), nil
}

func (p *successorPlatform) CordonForOwner(_ context.Context, node, owner, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cordoned[node] = append(p.cordoned[node], owner)
	return nil
}

func (p *successorPlatform) ReleaseCordonOwners(_ context.Context, node string, owners []string) (bool, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var kept []string
	for _, o := range p.cordoned[node] {
		drop := false
		for _, r := range owners {
			drop = drop || o == r
		}
		if !drop {
			kept = append(kept, o)
		}
	}
	p.cordoned[node] = kept
	return len(kept) == 0, len(kept), nil
}

func (p *successorPlatform) Drain(_ context.Context, node string, _ platform.DrainOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drained = append(p.drained, node)
	return nil
}

func (p *successorPlatform) NodeWorkloads(_ context.Context, node string) ([]platform.Workload, error) {
	out := []platform.Workload{{Name: "dcgm-exporter", Namespace: "gpu", DrainExclusion: platform.DrainExclusionInfrastructure}}
	if node == successorNodeName && p.successorWorkload {
		out = append(out, platform.Workload{Name: "trainer-0", Namespace: "ml"})
	}
	return out, nil
}

func (p *successorPlatform) cordonedNode(node string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.cordoned[node]) > 0
}

func (p *successorPlatform) counts() (requests, released, replaced, plain, drained int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests, len(p.released), len(p.replacedBy), len(p.plain), len(p.drained)
}

// successorFixture is a live installation (nothing simulated) whose policy
// adds first and whose playbook cordons, drains and replaces.
func successorFixture(t *testing.T, mode recoverymode.Mode, p *successorPlatform, strategy recoverymode.Strategy) (*Controller, *sqlite.Store, *recordingNotifier) {
	return successorFixtureTimeout(t, mode, p, strategy, 0)
}

func successorFixtureTimeout(t *testing.T, mode recoverymode.Mode, p *successorPlatform, strategy recoverymode.Strategy, timeout time.Duration) (*Controller, *sqlite.Store, *recordingNotifier) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c, notifier := successorOnStore(t, st, mode, p, strategy, timeout)
	return c, st, notifier
}

func successorOnStore(t *testing.T, st failoverStore, mode recoverymode.Mode, p *successorPlatform, strategy recoverymode.Strategy, timeout time.Duration) (*Controller, *recordingNotifier) {
	t.Helper()
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		if err := st.UpsertNode(ctx, &types.Node{Name: nodeName(i), Labels: map[string]string{"pool": "train"}}); err != nil {
			t.Fatal(err)
		}
	}
	live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
	notifier := &recordingNotifier{}
	c := New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, notifier,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &live}); err != nil {
		t.Fatal(err)
	}
	book := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	}}
	pol := playbook.Policy{Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: book.Name, Mode: mode,
		ReplacementStrategy: strategy, SuccessorZone: p.zonePolicy, SuccessorTimeout: timeout}
	if mode == recoverymode.Automatic {
		pol.Automatic = autoSettings()
		qualifyAutoProfile(t, c)
	}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{pol})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	c.SetTimings(time.Millisecond, 0)
	c.successorPoll = time.Millisecond
	return c, notifier
}

// registerSuccessorAgent keeps the simulated agent reporting while the test runs.
// Replacement verification needs a heartbeat after the successor becomes ready.
func registerSuccessorAgent(t *testing.T, st failoverStore, gpus int) {
	t.Helper()
	node := &types.Node{Name: successorNodeName, UID: "uid-" + successorNodeName}
	for i := 0; i < gpus; i++ {
		node.GPUs = append(node.GPUs, types.GPUInfo{UUID: fmt.Sprintf("GPU-new-%d", i), Index: i})
	}
	heartbeat := func() error {
		node.AgentLastSeen = time.Now()
		return st.UpsertAgentRegistration(context.Background(), node)
	}
	if err := heartbeat(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-t.Context().Done():
				return
			case <-ticker.C:
				if err := heartbeat(); err != nil {
					t.Errorf("successor agent heartbeat: %v", err)
					return
				}
			}
		}
	}()
	t.Cleanup(func() { <-done })
}

// registerOldAgent has the agent of n1, the node being replaced, report its accelerators.
func registerOldAgent(t *testing.T, st *sqlite.Store, gpus int) {
	t.Helper()
	node := &types.Node{Name: "n1", Labels: map[string]string{"pool": "train"}, AgentLastSeen: time.Now()}
	for i := 0; i < gpus; i++ {
		node.GPUs = append(node.GPUs, types.GPUInfo{UUID: fmt.Sprintf("GPU-old-%d", i), Index: i})
	}
	if err := st.UpsertAgentRegistration(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

// waitSettled reconciles until done holds for the stored incident. When that
// incident is halted, it also waits for the step that halted it: the state is
// stored before the step's notice is sent.
func waitSettled(t *testing.T, c *Controller, st *sqlite.Store, id string, done func(*types.Incident) bool) *types.Incident {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c.reconcile(context.Background())
		inc := mustIncident(t, st, id)
		if done(inc) {
			if inc.State.Halted() {
				waitStepDone(t, c, id)
				inc = mustIncident(t, st, id)
			}
			return inc
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not reached%s", dump(trail(t, st, id)))
	return nil
}

func auditHas(entries []*types.AuditEntry, action, text string) bool {
	for _, e := range entries {
		if e.Action == action && (strings.Contains(e.Result, text) || strings.Contains(e.Params[types.AuditDetailParam], text)) {
			return true
		}
	}
	return false
}

func TestAddFirstPreparesTheSuccessorBeforeTheCordon(t *testing.T) {
	p := newSuccessorPlatform()
	p.createAfter = 2
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	entries := trail(t, st, id)
	if inc.State.Halted() && inc.State != types.StateResolved {
		t.Fatalf("state = %s%s", inc.State, dump(entries))
	}
	requests, released, replaced, plain, drained := p.counts()
	if requests != 1 || replaced != 1 || released != 0 || plain != 0 || drained != 1 {
		t.Fatalf("requests=%d replaced=%d released=%d plain=%d drained=%d, want one request, one replacement by the successor%s",
			requests, replaced, released, plain, drained, dump(entries))
	}
	s := inc.Successor
	if s == nil || s.Outcome != types.SuccessorReplaced || s.Node != successorNodeName || s.ReadyAt == nil || s.EndedAt == nil {
		t.Fatalf("successor = %+v", s)
	}
	// The successor was accepted before the node was cordoned.
	ready, cordon := -1, -1
	for i, e := range entries {
		if e.Action == "successor-ready" && ready < 0 {
			ready = i
		}
		if e.Action == "cordon" && strings.HasPrefix(e.Params[types.AuditDetailParam], "cordoned") && cordon < 0 {
			cordon = i
		}
	}
	if ready < 0 || cordon < 0 || ready > cordon {
		t.Fatalf("successor-ready at %d, cordon at %d: the successor must be ready first%s", ready, cordon, dump(entries))
	}
}

func TestAddFirstNoCapacityLeavesTheNodeAlone(t *testing.T) {
	p := newSuccessorPlatform()
	const secret = "arn:aws:private-test /subscriptions/private-test projects/private-test"
	p.capacity = fmt.Errorf("%s: %w", secret, &capacityreason.Failure{Reason: capacityreason.Quota, Cause: errors.New(secret)})
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	// A read just before the refusal: the next pass reads again only because
	// the controller ended the successor.
	c.noteCapacityRefusals(context.Background(), time.Now().UTC())
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
	entries := trail(t, st, id)
	data, err := json.Marshal([]any{inc, entries})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) || !auditHas(entries, "successor-capacity-denied", "Request a quota increase from the cloud provider.") {
		t.Fatalf("unexpected capacity audit: %s", data)
	}
	if p.cordonedNode("n1") {
		t.Fatalf("the node was cordoned without a successor%s", dump(entries))
	}
	if _, _, replaced, plain, drained := p.counts(); replaced+plain+drained != 0 {
		t.Fatalf("the node was drained or removed without a successor%s", dump(entries))
	}
	if !auditHas(entries, "cordon", "replacement capacity unavailable") {
		t.Fatalf("no step result names the missing capacity%s", dump(entries))
	}
	// The cordon never started, and its outcome says so.
	if !auditHas(entries, "cordon", auditStepNotStartedResult("platform.cordon")) || auditHas(entries, "cordon", auditStepUnknownPrefix) {
		t.Fatalf("the cordon's outcome is not recorded as not started%s", dump(entries))
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorCapacityDenied || s.CapacityReason != string(capacityreason.Quota) {
		t.Fatalf("successor = %+v, want capacity-denied for quota", s)
	}
	c.noteCapacityRefusals(context.Background(), time.Now().UTC())
	refusal := c.lastRefusals()[inc.Successor.Pool]
	if refusal == nil || refusal.Reason != capacityreason.Quota.Refusal() || !refusal.At.Equal(*inc.Successor.EndedAt) {
		t.Fatalf("pool %s refusal = %+v, want the quota refusal at %s", inc.Successor.Pool, refusal, inc.Successor.EndedAt)
	}
}

// A refusal for quota that named the quota names it to the operator: in the
// successor's reason, the audit and the step's failure.
func TestAddFirstQuotaRefusalNamesTheQuota(t *testing.T) {
	p := newSuccessorPlatform()
	p.capacity = &capacityreason.Failure{Reason: capacityreason.Quota,
		Quota: &capacityreason.NamedQuota{Name: "PREEMPTIBLE_NVIDIA_T4_GPUS", Region: "us-central1"},
		Cause: errors.New("Instance 'gke-training-gpu-a-0003' creation failed: Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1.")}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	logs := &jsonLog{}
	c.log = logs.logger()
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
	logs.requireStepCause(t, id, "cordon", "gke-training-gpu-a-0003")
	entries := trail(t, st, id)
	const why = "The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider."
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorCapacityDenied || s.Reason != why {
		t.Fatalf("successor = %+v, want capacity-denied because %q%s", s, why, dump(entries))
	}
	if !auditHas(entries, "successor-capacity-denied", why) || !auditHas(entries, "cordon", why) {
		t.Fatalf("the audit does not name the quota%s", dump(entries))
	}
	data, err := json.Marshal([]any{inc, entries})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "gke-training-gpu-a-0003") {
		t.Fatalf("the cloud's message reached the record: %s", data)
	}
}

// Where the ladder ends after the cloud refused the successor and nothing
// ran, the handover says first that no step acted on the node, then what the
// cloud refused and what to do, and ends with the command. The cause stays in
// the audit, and the notification carries only the handover.
func TestAddFirstRefusalHandsOverAnUnchangedNode(t *testing.T) {
	const cloudText = "Instance 'gke-training-gpu-a-0003' creation failed"
	quota := &capacityreason.NamedQuota{Name: "PREEMPTIBLE_NVIDIA_T4_GPUS", Region: "us-central1"}
	for name, tc := range map[string]struct {
		failure        *capacityreason.Failure
		refused, check string
	}{
		"a named quota": {&capacityreason.Failure{Reason: capacityreason.Quota, Quota: quota, Cause: errors.New(cloudText)},
			"The cloud refused the new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up.",
			"Check whether the node needs repair meanwhile, and request an increase of this quota from the cloud provider."},
		"a quota for all regions": {&capacityreason.Failure{Reason: capacityreason.Quota, Quota: &capacityreason.NamedQuota{Name: "GPUS_ALL_REGIONS"}, Cause: errors.New(cloudText)},
			"The cloud refused the new node: quota GPUS_ALL_REGIONS for all regions is used up.",
			"Check whether the node needs repair meanwhile, and request an increase of this quota from the cloud provider."},
		"a quota not named": {&capacityreason.Failure{Reason: capacityreason.Quota, Cause: errors.New(cloudText)},
			capacityreason.Quota.Guidance(), "Check whether the node needs repair meanwhile."},
		"no capacity": {&capacityreason.Failure{Reason: capacityreason.Unavailable, Cause: errors.New(cloudText)},
			capacityreason.Unavailable.Guidance(), "Check whether the node needs repair meanwhile."},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			p.capacity = tc.failure
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
			entries := trail(t, st, id)
			want := fmt.Sprintf("No step of this incident cordoned, drained or otherwise changed node n1. KubeNeuron withdrew its request for a new node in pool %s. %s "+
				"KubeNeuron does not try again for this incident. %s After this incident is closed, a later signal for the node opens a new incident and a new attempt under its policy. "+
				"An Automatic policy starts that attempt no sooner than its nodeCooldown after this one. To close this incident, run: kubeneuronctl resolve %s",
				inc.Successor.Pool, tc.refused, tc.check, id)
			var handedOver bool
			for _, e := range entries {
				if e.Action == "quarantine" {
					handedOver = e.Result == want && strings.Contains(e.Params["cause"], "replacement capacity unavailable") && !strings.Contains(e.Params["cause"], cloudText)
				}
			}
			if inc.State != types.StateNeedsHuman || !handedOver {
				t.Fatalf("handover is not %q with the cause in the audit%s", want, dump(entries))
			}
			notifier.mu.Lock()
			defer notifier.mu.Unlock()
			var notified bool
			for _, ev := range notifier.events {
				notified = notified || ev.Kind == notify.EventNeedsHuman && ev.Message == want
				if strings.Contains(ev.Message, "gke-training") || strings.Contains(ev.Message, "replacement capacity unavailable") {
					t.Errorf("a notification carries the cause: %q", ev.Message)
				}
			}
			if !notified {
				t.Errorf("no notification carries the handover %q: %+v", want, notifier.events)
			}
		})
	}
}

// After a refusal the handover tells of a machine that appeared all the same,
// and of the size GKE keeps on record, only where each applies.
func TestAddFirstRefusalTellsOfTheMachineAndTheRecordedSize(t *testing.T) {
	const machine = " A machine appeared in the pool after the request. KubeNeuron asked the cloud to delete it, if it was not already deleted; the cloud may have billed it."
	for _, appeared := range []bool{false, true} {
		for _, sized := range []bool{false, true} {
			t.Run(fmt.Sprintf("appeared=%t,sized=%t", appeared, sized), func(t *testing.T) {
				p := newSizedPlatform()
				p.capacity = &capacityreason.Failure{Reason: capacityreason.Unavailable, Cause: errors.New("stockout")}
				p.releaseFinds = appeared
				var c *Controller
				var st *sqlite.Store
				if sized {
					c, st, _ = sizedFixture(t, p, "")
				} else {
					c, st, _ = successorFixture(t, recoverymode.Automatic, p.successorPlatform, "")
				}
				id := openOn(t, c, "n1")
				inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() })
				entries := trail(t, st, id)
				if s := inc.Successor; s == nil || s.Outcome != types.SuccessorCapacityDenied || (s.PoolSize != nil) != sized || (s.Phase == cloud.SuccessorCreated) != appeared {
					t.Fatalf("successor = %+v%s", s, dump(entries))
				}
				want := "No step of this incident cordoned, drained or otherwise changed node n1. KubeNeuron withdrew its request for a new node in pool train."
				if appeared {
					want += machine
				}
				if sized {
					want += " The refused request can leave the size GKE has on record for the node pool above the pool's size. What KubeNeuron does about it is in the pool size line of kubeneuronctl incidents show " + id + "; the line is not shown when the check found the size already right."
				}
				want += " " + capacityreason.Unavailable.Guidance() + " KubeNeuron does not try again for this incident."
				var got string
				for _, e := range entries {
					if e.Action == "quarantine" {
						got = e.Result
					}
				}
				if inc.State != types.StateNeedsHuman || !strings.HasPrefix(got, want) {
					t.Fatalf("handover %q, want it to start with %q", got, want)
				}
			})
		}
	}
}

// The handover of a refused successor speaks for the whole incident, so it is
// given only when the trail shows that no action ran.
func TestAddFirstRefusalSpeaksOfTheNodeOnlyWithACleanTrail(t *testing.T) {
	ctx := t.Context()
	plain := handover{What: "The ladder ended.", Check: "Then run", Command: "plain"}
	refused := failure{denied: &deniedSuccessor{pool: "train", why: "No capacity."}}
	for name, tc := range map[string]struct {
		ran, unread, own bool
	}{
		"nothing ran":     {own: true},
		"a cordon ran":    {ran: true},
		"an unread trail": {unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := successorFixture(t, recoverymode.Automatic, newSuccessorPlatform(), "")
			inc := mustIncident(t, st, openOn(t, c, "n1"))
			if tc.ran {
				if err := st.AppendAudit(ctx, stepRow(&types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), Actor: "controller", Action: "cordon", Result: auditStepOutcomePrefix + auditExecutingPrefix + "platform.cordon"})); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unread {
				c.store = successorLogAuditFailure{st}
			}
			h := c.ladderEnd(ctx, inc, refused, plain)
			if tc.own {
				if !strings.HasPrefix(h.What, "No step of this incident cordoned, drained or otherwise changed node n1.") || h.Command != resolveCommand(inc.ID) {
					t.Fatalf("handover = %+v", h)
				}
			} else if h.What != plain.What || h.Command != plain.Command {
				t.Fatalf("handover = %+v, want %+v", h, plain)
			}
		})
	}
}

func TestAddFirstRejectsASuccessorWithoutItsAccelerators(t *testing.T) {
	for name, setup := range map[string]func(*successorPlatform, *sqlite.Store, *testing.T){
		"no agent inventory": func(_ *successorPlatform, _ *sqlite.Store, _ *testing.T) {},
		"inventory, no GPUs": func(_ *successorPlatform, st *sqlite.Store, t *testing.T) {
			registerOldAgent(t, st, 2)
			registerSuccessorAgent(t, st, 0)
		},
		"fewer allocatable GPUs": func(p *successorPlatform, st *sqlite.Store, t *testing.T) {
			p.successorAllocatable = 4
			registerSuccessorAgent(t, st, 8)
		},
		"node not Ready": func(p *successorPlatform, st *sqlite.Store, t *testing.T) {
			p.nodeReady = false
			registerSuccessorAgent(t, st, 8)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			setup(p, st, t)
			id := openOn(t, c, "n1")
			waitSettled(t, c, st, id, func(inc *types.Incident) bool {
				return inc.Successor != nil && inc.Successor.Node != "" && inc.Successor.Reason != ""
			})
			inc := mustIncident(t, st, id)
			if inc.Successor.ReadyAt != nil || p.cordonedNode("n1") {
				t.Fatalf("an unfit successor was accepted: %+v%s", inc.Successor, dump(trail(t, st, id)))
			}
		})
	}
}

// An agent that inventories no device of this vendor reported none on the old
// node either: allocatable and a fresh registration make the successor ready.
func TestAddFirstAcceptsAFreshAgentWhenTheOldNodeReportedNoDevices(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	registerSuccessorAgent(t, st, 0)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	if inc.Successor == nil || inc.Successor.ExpectedGPUs != 0 || inc.Successor.ReadyAt == nil || inc.Successor.Node != successorNodeName {
		t.Fatalf("successor = %+v%s", inc.Successor, dump(trail(t, st, id)))
	}
	// It says no more than was checked.
	want := "successor " + successorNodeName + " is Ready and advertises the same accelerator capacity. Device health on it was not checked; two nodes run until n1 is removed"
	if entries := trail(t, st, id); !auditHas(entries, "successor-ready", want) || auditHas(entries, "successor-ready", "with its accelerators") {
		t.Fatalf("successor-ready, want %q%s", want, dump(entries))
	}
}

// The agent's registration must be fresh and the successor's own, whatever
// the old node's agent reported; the reason names what is awaited.
func TestAddFirstWaitsForTheSuccessorAgentToRegister(t *testing.T) {
	for name, tc := range map[string]struct {
		oldGPUs int
		node    types.Node
	}{
		"stale, no old inventory":     {0, types.Node{Name: successorNodeName, UID: "uid-" + successorNodeName, AgentLastSeen: time.Now().Add(-time.Hour)}},
		"stale, old inventory":        {2, types.Node{Name: successorNodeName, UID: "uid-" + successorNodeName, AgentLastSeen: time.Now().Add(-time.Hour), GPUs: []types.GPUInfo{{UUID: "GPU-a"}, {UUID: "GPU-b", Index: 1}}}},
		"another node's registration": {0, types.Node{Name: successorNodeName, UID: "uid-earlier", AgentLastSeen: time.Now().Add(time.Second)}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			registerOldAgent(t, st, tc.oldGPUs)
			node := tc.node
			if err := st.UpsertAgentRegistration(context.Background(), &node); err != nil {
				t.Fatal(err)
			}
			id := openOn(t, c, "n1")
			inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool {
				return inc.Successor != nil && inc.Successor.Node != "" && inc.Successor.Reason != ""
			})
			if inc.Successor.ReadyAt != nil || p.cordonedNode("n1") || !strings.Contains(inc.Successor.Reason, "has not registered since the request") {
				t.Fatalf("successor = %+v%s", inc.Successor, dump(trail(t, st, id)))
			}
		})
	}
}

func TestAddFirstTimeoutRemovesAnIdleSuccessor(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("workload on successor=%t", busy), func(t *testing.T) {
			p := newSuccessorPlatform()
			p.nodeReady = false // never ready
			p.successorWorkload = busy
			c, st, _ := successorFixtureTimeout(t, recoverymode.Automatic, p, "", 50*time.Millisecond)
			id := openOn(t, c, "n1")
			waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor != nil && !inc.Successor.Open() })
			// The step is still running when the operation has ended.
			waitStepDone(t, c, id)
			inc := mustIncident(t, st, id)
			entries := trail(t, st, id)
			_, released, replaced, plain, drained := p.counts()
			if replaced+plain+drained != 0 || p.cordonedNode("n1") {
				t.Fatalf("the node was disrupted after the timeout%s", dump(entries))
			}
			if busy {
				if released != 0 || inc.Successor.Outcome != types.SuccessorHandedOver || p.cordonedNode(successorNodeName) {
					t.Fatalf("a busy successor: released=%d outcome=%s cordoned=%t, want it kept, in service, for an operator",
						released, inc.Successor.Outcome, p.cordonedNode(successorNodeName))
				}
				want := fmt.Sprintf(`Replacement node n9 in pool train is running workload ml/trainer-0, so KubeNeuron did not remove it. Pool train may now have one node more than planned, and that node is billed. Check its workloads and the size of the pool, and remove the extra node when it is safe. Then run kubeneuronctl resolve %s --cloud-operation-settled --reason "<what you found>"`, id)
				if inc.Successor.Reason != want {
					t.Fatalf("successor reason = %q, want %q", inc.Successor.Reason, want)
				}
				return
			}
			if released != 1 || inc.Successor.Outcome != types.SuccessorReleased {
				t.Fatalf("released=%d outcome=%s, want the idle successor removed%s", released, inc.Successor.Outcome, dump(entries))
			}
		})
	}
}

func TestAddFirstAmbiguousSuccessorGoesToAnOperator(t *testing.T) {
	p := newSuccessorPlatform()
	p.ambiguous = true
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor != nil && !inc.Successor.Open() })
	if _, released, _, _, _ := p.counts(); released != 0 || inc.Successor.Outcome != types.SuccessorHandedOver {
		t.Fatalf("released=%d outcome=%s, want nothing removed and an operator named", released, inc.Successor.Outcome)
	}
	if p.cordonedNode("n1") {
		t.Fatal("the node was cordoned without a successor")
	}
}

func TestAddFirstUnavailablePoolHoldsWithTheReason(t *testing.T) {
	p := newSuccessorPlatform()
	p.unavailable = fmt.Errorf("%s: %w", poison, &cloud.PoolRefusal{Code: cloud.PoolAtMaximum, Reason: "agent pool train is at its maximum size"})
	c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if inc.State != types.StateEvaluating || inc.StepIndex != 0 || inc.Successor != nil {
		t.Fatalf("state=%s step=%d successor=%+v, want held before the cordon%s", inc.State, inc.StepIndex, inc.Successor, dump(entries))
	}
	if strings.Contains(dump(entries), poison) || !auditHas(entries, "recovery-unavailable", "maximum size") {
		t.Fatalf("the hold does not carry the provider's reason%s", dump(entries))
	}

	// The audit and notifications keep the classified restriction.
	holdNotices := func() int {
		n := 0
		for _, event := range notifier.events {
			if strings.Contains(event.Message, poison) {
				t.Fatalf("a notification carries the provider's reason: %q", event.Message)
			}
			if strings.Contains(event.Message, "maximum size") || strings.Contains(event.Message, "several zones") {
				n++
			}
		}
		return n
	}
	if notifications := holdNotices(); notifications != 1 {
		t.Fatalf("got %d pool hold notifications after 20 passes", notifications)
	}
	for _, action := range []string{"notify-pending", noticeRecorded} {
		count := 0
		for _, entry := range entries {
			if entry.Action == action {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("got %d %s rows", count, action)
		}
	}
	// Advance the cached observation past its TTL without changing the incident.
	expireCheck := func() {
		turnsDue(c)
		c.addFirst.mu.Lock()
		defer c.addFirst.mu.Unlock()
		key := successorOperation(inc)
		entry := c.addFirst.entries[key]
		entry.at = time.Now().Add(-2 * addFirstCheckTTL)
		c.addFirst.entries[key] = entry
	}
	p.unavailable = fmt.Errorf("%s: %w", poison, &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: "node group spans several zones"})
	expireCheck()
	step(t, c, st, id, 10)
	if !auditHas(trail(t, st, id), "recovery-unavailable", "several zones") {
		t.Fatalf("the changed hold does not carry the provider's reason%s", dump(trail(t, st, id)))
	}
	// The restriction changed, so the operator gets the new explanation.
	if notices := holdNotices(); notices != 2 || p.cordonedNode("n1") {
		t.Fatalf("changed reason: notices=%d cordoned=%v", notices, p.cordonedNode("n1"))
	}
	if requests, released, replaced, plain, drained := p.counts(); requests+released+replaced+plain+drained != 0 {
		t.Fatal("provider acted during the hold")
	}
	registerSuccessorAgent(t, st, 8)
	p.unavailable = nil
	expireCheck()
	inc = waitSettled(t, c, st, id, func(i *types.Incident) bool { return i.State.Halted() || i.State == types.StateVerifying })
	if inc.Successor == nil || inc.Successor.Outcome != types.SuccessorReplaced || !auditHas(trail(t, st, id), "recovery-available-again", "") {
		t.Fatalf("corrected pool did not resume the existing incident: %s%s", inc.State, dump(trail(t, st, id)))
	}

}

func TestRemoveFirstStillReplacesDirectly(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	if requests, _, replaced, plain, _ := p.counts(); requests != 0 || replaced != 0 || plain != 1 || inc.Successor != nil {
		t.Fatalf("requests=%d replaced=%d plain=%d successor=%+v, want a direct remove-first replacement", requests, replaced, plain, inc.Successor)
	}
}

// A provider that cannot replace the node remove-first says so before the
// cordon: the node is never drained for a replacement that cannot run.
func TestRemoveFirstRefusedHoldsBeforeTheCordon(t *testing.T) {
	p := newSuccessorPlatform()
	p.removeFirstRefusal = &removefirst.PoolRestriction{Reason: "node pool gpu is fixed-size"}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, recoverymode.RemoveFirst)
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if inc.State != types.StateEvaluating || inc.StepIndex != 0 || p.cordonedNode("n1") {
		t.Fatalf("state=%s step=%d cordoned=%v, want held before the cordon%s", inc.State, inc.StepIndex, p.cordonedNode("n1"), dump(entries))
	}
	if !auditHas(entries, "recovery-unavailable", "fixed-size") || !auditHas(entries, "recovery-unavailable", "KubeNeuron does not start this step") {
		t.Fatalf("the hold does not carry the provider's reason%s", dump(entries))
	}
	if _, _, replaced, plain, drained := p.counts(); replaced != 0 || plain != 0 || drained != 0 {
		t.Fatalf("replaced=%d plain=%d drained=%d, want nothing", replaced, plain, drained)
	}
}

func TestAddFirstApprovalNamesTheExtraNodeBeforeAnyRequest(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, notifier := successorFixture(t, recoverymode.Approval, p, "")
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if inc.State != types.StateAwaitingApproval || inc.StepIndex != 0 || len(notifier.approvals) != 1 {
		t.Fatalf("state=%s step=%d approvals=%d, want the cordon parked for approval%s", inc.State, inc.StepIndex, len(notifier.approvals), dump(entries))
	}
	if requests, _, _, _, _ := p.counts(); requests != 0 {
		t.Fatalf("%d requests before approval", requests)
	}
	if !auditHas(entries, "cordon", "temporary additional node in pool train") {
		t.Fatalf("the approval round does not say a billed node is added%s", dump(entries))
	}
	// Rejected: nothing was requested, so nothing is left to remove.
	if err := c.DecideApproval(context.Background(), id, "bob", "test", types.ApprovalRejected, inc.ApprovalEpoch, "no", ""); err != nil {
		t.Fatal(err)
	}
	inc = waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor != nil && !inc.Successor.Open() })
	if requests, released, _, _, _ := p.counts(); requests != 0 || released != 0 || inc.Successor.Outcome != types.SuccessorNotCreated {
		t.Fatalf("requests=%d released=%d outcome=%s", requests, released, inc.Successor.Outcome)
	}
}

func TestAddFirstManualResolveDuringOverlapRemovesTheSuccessor(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Approval, p, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	if err := c.DecideApproval(context.Background(), id, "bob", "test", types.ApprovalApproved, inc.ApprovalEpoch, "ok", ""); err != nil {
		t.Fatal(err)
	}
	// Two nodes run: the successor is ready, the drain waits for its own approval.
	waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State == types.StateAwaitingApproval && inc.StepIndex == 1 })
	if err := c.ResolveIncident(context.Background(), id, "bob", "fixed by hand"); err != nil {
		t.Fatal(err)
	}
	inc = waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor != nil && !inc.Successor.Open() })
	if _, released, _, _, _ := p.counts(); released != 1 || inc.Successor.Outcome != types.SuccessorReleased {
		t.Fatalf("released=%d outcome=%s, want the idle successor removed%s", released, inc.Successor.Outcome, dump(trail(t, st, id)))
	}
}

func TestAddFirstRestartContinuesTheSameOperation(t *testing.T) {
	p := newSuccessorPlatform()
	p.createAfter = 1_000_000 // stays requested
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	// The first process dies mid-wait: its context ends and nothing it does
	// afterwards reaches the store.
	ctx, crash := context.WithCancel(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.reconcile(ctx)
		if inc := mustIncident(t, st, id); inc.Successor != nil && inc.Successor.Phase == cloud.SuccessorRequested {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never requested%s", dump(trail(t, st, id)))
		}
		time.Sleep(2 * time.Millisecond)
	}
	crash()
	waitStepDone(t, c, id)
	p.mu.Lock()
	p.createAfter = 0
	p.mu.Unlock()
	live := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8}
	restarted := New(st, st, nil, safety.NewGate(live), safety.NewFlapDetector(100, time.Hour), p, nil, &recordingNotifier{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := restarted.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &live}); err != nil {
		t.Fatal(err)
	}
	restarted.SetEngine(c.runtimeConfig(context.Background()).Engine)
	qualifyAutoProfile(t, restarted)
	restarted.SetTimings(time.Millisecond, 0)
	restarted.successorPoll = time.Millisecond
	registerSuccessorAgent(t, st, 8)
	inc := waitSettled(t, restarted, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	if requests, _, replaced, _, _ := p.counts(); requests != 1 || replaced != 1 {
		t.Fatalf("requests=%d replaced=%d, want the one request continued after the restart%s", requests, replaced, dump(trail(t, st, id)))
	}
	if inc.Successor.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v", inc.Successor)
	}
}

func TestAddFirstDryRunCreatesNothingAndSaysWhatWouldBeAdded(t *testing.T) {
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	dry := safety.Limits{MaxConcurrentRemediations: 8, MaxConcurrentReboots: 8, DryRun: true}
	engine := c.runtimeConfig(context.Background()).Engine
	if err := c.InstallRuntimeConfig(RuntimeConfig{SafetyLimits: &dry}); err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	qualifyAutoProfile(t, c)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	entries := trail(t, st, id)
	if requests, _, replaced, plain, drained := p.counts(); requests+replaced+plain+drained != 0 || inc.Successor != nil {
		t.Fatalf("a dry run changed the cloud or recorded a successor: %+v%s", inc.Successor, dump(entries))
	}
	if !auditHas(entries, "cordon", "creates one temporary additional node in the node's pool") {
		t.Fatalf("the simulated cordon does not say a node would be added%s", dump(entries))
	}
	if !auditHas(entries, "replace", "DRY-RUN") {
		t.Fatalf("the replacement was not simulated%s", dump(entries))
	}
}

func TestAddFirstRetriesTransientCloudErrors(t *testing.T) {
	p := newSuccessorPlatform()
	p.prepareErrs, p.nodeErrs = 2, 1
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	logs := &jsonLog{}
	c.log = logs.logger()
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	logs.requireStepCause(t, id, "cordon", "timed out")
	entries := trail(t, st, id)
	requests, _, replaced, plain, _ := p.counts()
	if requests != 1 || replaced != 1 || plain != 0 || inc.Successor.Outcome != types.SuccessorReplaced {
		t.Fatalf("requests=%d replaced=%d plain=%d successor=%+v, want one request and a replacement after the retries%s",
			requests, replaced, plain, inc.Successor, dump(entries))
	}
	if !auditHas(entries, "successor-retrying", successorRetryReason) || auditHas(entries, "successor-retrying", "timed out") {
		t.Fatalf("the retry needs a record without the provider's error%s", dump(entries))
	}
}

func TestAddFirstComparesAgainstTheNodeAsPlanned(t *testing.T) {
	// The device plugin stops counting the lost devices after the plan.
	p := newSuccessorPlatform()
	p.dropAfterPlan = true
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	if _, _, replaced, _, _ := p.counts(); replaced != 1 || inc.Successor.Expected[topology.ResourceWholeGPU] != 8 {
		t.Fatalf("replaced=%d successor=%+v, want a replacement checked against the 8 GPUs planned%s", replaced, inc.Successor, dump(trail(t, st, id)))
	}
}

func TestAddFirstTakesTheAgentCountWhenTheNodeAdvertisesNone(t *testing.T) {
	p := newSuccessorPlatform()
	p.oldGPUs = 0
	p.successorAllocatable = 4
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	old := &types.Node{Name: "n1", AgentLastSeen: time.Now()}
	for i := range 8 {
		old.GPUs = append(old.GPUs, types.GPUInfo{UUID: fmt.Sprintf("GPU-old-%d", i), Index: i})
	}
	if err := st.UpsertAgentRegistration(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.Reason != "" || inc.State.Halted()
	})
	if s := inc.Successor; s.Expected[topology.ResourceWholeGPU] != 8 || s.ExpectedGPUs != 8 || !strings.Contains(s.Reason, "fewer than the 8") {
		t.Fatalf("successor = %+v, want 8 GPUs expected from the agent and a 4-GPU successor refused%s", s, dump(trail(t, st, id)))
	}
	if p.cordonedNode("n1") {
		t.Fatal("the node was cordoned for a smaller successor")
	}
}

func TestAddFirstHoldsWithNothingToCompareAgainst(t *testing.T) {
	p := newSuccessorPlatform()
	p.oldGPUs = 0
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	inc := step(t, c, st, id, 20)
	entries := trail(t, st, id)
	if inc.State != types.StateEvaluating || inc.Successor != nil || p.plans != 0 || p.requests != 0 {
		t.Fatalf("state=%s successor=%+v plans=%d requests=%d, want held before any plan%s", inc.State, inc.Successor, p.plans, p.requests, dump(entries))
	}
	if !auditHas(entries, "recovery-unavailable", "advertises no accelerator resources") {
		t.Fatalf("the hold does not say why%s", dump(entries))
	}
}

func TestAddFirstNeedsAllocatableDevicesWhenOnlyTheAgentCountIsKnown(t *testing.T) {
	p := newSuccessorPlatform()
	p.oldNoResource = true
	p.successorAllocatable = 0
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	old := &types.Node{Name: "n1", AgentLastSeen: time.Now()}
	for i := range 8 {
		old.GPUs = append(old.GPUs, types.GPUInfo{UUID: fmt.Sprintf("GPU-old-%d", i), Index: i})
	}
	if err := st.UpsertAgentRegistration(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool {
		return inc.Successor != nil && inc.Successor.Reason != "" || inc.State.Halted()
	})
	if s := inc.Successor; len(s.Expected) != 0 || s.ExpectedGPUs != 8 || !strings.Contains(s.Reason, "0 allocatable accelerator resources") {
		t.Fatalf("successor = %+v, want a successor with nothing allocatable refused%s", s, dump(trail(t, st, id)))
	}
	if p.cordonedNode("n1") || inc.Successor.ReadyAt != nil {
		t.Fatal("a successor with only agent inventory was accepted")
	}
}

func TestAddFirstUnknownDeleteKeepsTheSuccessor(t *testing.T) {
	p := newSuccessorPlatform()
	p.replaceErr = fmt.Errorf("deleting the old machine: the result is unknown: %w", cloud.ErrNeedsOperator)
	p.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	configureRepairClasses(t, c)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor != nil && !inc.Successor.Open() })
	for range 5 {
		c.reconcile(context.Background())
	}
	if _, released, _, _, _ := p.counts(); released != 0 || inc.Successor.Outcome != types.SuccessorHandedOver {
		t.Fatalf("released=%d successor=%+v, want the successor kept for an operator%s", released, inc.Successor, dump(trail(t, st, id)))
	}
	c = restartWith(t, c, st, p)
	sig := signal(types.ClassAcceleratorFault, "n1", "")
	if err := c.IngestSignal(t.Context(), sig); err != nil {
		t.Fatal(err)
	}
	follower, err := st.GetOpenIncident(t.Context(), sig.Target, sig.Class)
	if err != nil {
		t.Fatal(err)
	}
	got := step(t, c, st, follower.ID, 20)
	assessment := types.RecoveryAvailabilityFromAudit(trail(t, st, follower.ID))
	if got.State != types.StateEvaluating || assessment == nil || assessment.Source != "node-repair" || !strings.Contains(assessment.Reason, id) {
		t.Fatalf("follower state=%s assessment=%+v", got.State, assessment)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.replaceAttempts != 1 || len(p.drained) != 1 || len(p.plain) != 0 {
		t.Fatalf("replace attempts=%d drains=%d remove-first calls=%d", p.replaceAttempts, len(p.drained), len(p.plain))
	}
}

// A replacement whose delete went through, but whose call then failed with an
// ordinary error, as when AKS cannot clear the pool's tag afterwards, has
// already removed the old machine. The successor is the node in its place:
// removing it as well would leave the pool a node short.
func TestAddFirstReplacementThatFailedAfterTheDeleteKeepsTheSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lingers bool
	}{
		{"node gone", false},
		{"node still listed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			p.lostReply = errors.New("azure: clearing the kubeneuron-successor tag of agent pool train failed: connection reset by peer")
			p.nodeLingers = tc.lingers
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			waitSettled(t, c, st, id, func(*types.Incident) bool {
				_, _, replaced, _, _ := p.counts()
				return replaced > 0
			})
			for range 20 {
				c.reconcile(context.Background())
			}
			inc := mustIncident(t, st, id)
			if _, released, replaced, _, _ := p.counts(); released != 0 || replaced != 1 {
				t.Fatalf("released=%d replaced=%d state=%s successor=%+v, want the successor kept%s",
					released, replaced, inc.State, inc.Successor, dump(trail(t, st, id)))
			}
		})
	}
}

func TestReleaseRequestedSuccessorChecksWorkload(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			p := newSuccessorPlatform()
			p.createAfter = 0
			p.successorWorkload = busy
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.CloudIdentity = &cloud.NodeIdentity{InstanceID: "i-old"}
			rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: "cancel", Instance: "i-old", Pool: "train", Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}}
			if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
				t.Fatal(err)
			}
			if err := c.releaseSuccessor(t.Context(), inc, "cancelled"); err != nil {
				t.Fatal(err)
			}
			saved := mustIncident(t, st, id).Successor
			if saved.ProviderID == "" {
				t.Fatal("missing saved successor identity")
			}
			_, released, _, _, _ := p.counts()
			if busy && (released != 0 || saved.Outcome != types.SuccessorHandedOver) || !busy && (released != 1 || saved.Outcome != types.SuccessorReleased) {
				t.Fatalf("released=%d outcome=%s", released, saved.Outcome)
			}
		})
	}
}

func TestReportIncludesHeldAddFirstIncidentAfterManualClosure(t *testing.T) {
	p := newSuccessorPlatform()
	p.unavailable = &cloud.PoolRefusal{Code: cloud.PoolAtMaximum, Reason: "no room below maxSize"}
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	id := openOn(t, c, "n1")
	step(t, c, st, id, 10)
	if !auditHas(trail(t, st, id), "recovery-unavailable", "no room below maxSize") || !auditHas(trail(t, st, id), noticeRecorded, "") {
		t.Fatal("hold was not established")
	}
	readReport := func() *types.RecoveryReport {
		t.Helper()
		r, err := c.RecoveryReport(t.Context(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if r.Incidents != 1 || r.Recovered != 0 || r.RecoveredGPUHours != 0 || len(r.IncidentDetails) != 1 || r.IncidentDetails[0].ID != id {
			t.Fatalf("unexpected recovery accounting: %+v", r)
		}
		return r
	}
	r := readReport()
	if len(r.Open) != 1 || r.Open[0].ID != id || r.ObservedOnly != 0 {
		t.Fatalf("held incident: %+v", r)
	}
	if err := c.ResolveIncident(t.Context(), id, "operator", "closing without a replacement"); err != nil {
		t.Fatal(err)
	}
	r = readReport()
	if len(r.Open) != 0 || r.ObservedOnly != 1 || r.IncidentDetails[0].RecoverySeconds != nil {
		t.Fatalf("manually closed incident: %+v", r)
	}
}

func TestMultiZoneIncidentHoldsBeforeCordon(t *testing.T) {
	const action = "Use a single-zone node pool, or set RemoveFirst in the remediation policy that applies to these nodes."
	for name, reason := range map[string]string{"AKS": "AKS chooses the zone of a new node in this pool", "GKE": "add-first would add a node in every zone of this pool"} {
		t.Run(name, func(t *testing.T) {
			p := newSuccessorPlatform()
			p.unavailable = &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: reason}
			c, st, notifier := successorFixture(t, recoverymode.Automatic, p, "")
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 20)
			if inc.State != types.StateEvaluating || inc.StepIndex != 0 || inc.Successor != nil || p.cordonedNode("n1") || !auditHas(trail(t, st, id), "recovery-unavailable", reason) {
				t.Fatalf("unexpected hold: %s", dump(trail(t, st, id)))
			}
			notices := 0
			for _, e := range notifier.events {
				if strings.Contains(e.Message, reason) && strings.Contains(e.Message, action) {
					notices++
				}
			}
			if notices != 1 {
				t.Fatalf("expected one notification with reason and action, got %+v", notifier.events)
			}
		})
	}
}

func TestSuccessorPlacementEvidence(t *testing.T) {
	rec := &types.SuccessorRecord{Node: "worker-b", OriginalZone: "zone-a"}
	for zone, want := range map[string]string{
		"":       "",
		"zone-a": " Successor worker-b is in zone zone-a, the same as worker-a.",
		"zone-b": " Successor worker-b is in zone zone-b; worker-a was in zone zone-a (policy allows any zone of the pool).",
	} {
		rec.SuccessorZone = zone
		if got := successorPlacement(rec, "worker-a"); got != want {
			t.Errorf("placement for zone %q = %q, want %q", zone, got, want)
		}
	}
	rec.OriginalZone, rec.SuccessorZone = "", "zone-b"
	if got := successorPlacement(rec, "worker-a"); got != "" {
		t.Fatalf("missing original zone: %q", got)
	}

}

func (p *successorPlatform) NodeZoneConstraints(context.Context, string, string) (int, int, error) {
	p.constraintReads++
	return 2, 1, p.constraintErr
}

func TestZoneConstraintsAtApprovalPark(t *testing.T) {
	for _, tc := range []struct {
		name, zones string
		policy      recoverymode.SuccessorZone
		readErr     error
		reads       int
		warning     string
	}{
		{"counts", "a,b", recoverymode.AnyPoolZone, nil, 1, "2 pods on this node are tied to zone a"},
		{"unreadable", "a,b", recoverymode.AnyPoolZone, errors.New("read failed"), 1, "Zone constraints of the pods on this node could not be read."},
		{"same zone", "a,b", recoverymode.SameZone, nil, 0, ""},
		{"single zone", "a", recoverymode.AnyPoolZone, nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSuccessorPlatform()
			p.zonePolicy, p.poolZones, p.constraintErr = tc.policy, tc.zones, tc.readErr
			c, st, _ := successorFixture(t, recoverymode.Approval, p, "")
			c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Impact = impactPolicy(false) })
			id := openOn(t, c, "n1")
			inc := step(t, c, st, id, 20)
			if inc.State != types.StateAwaitingApproval || inc.Successor == nil || p.constraintReads != tc.reads {
				t.Fatalf("state=%s successor=%+v reads=%d", inc.State, inc.Successor, p.constraintReads)
			}
			ctx := context.Background()
			preview, err := st.LatestImpactPreview(ctx, id, inc.ApprovalEpoch)
			if err != nil || preview == nil {
				t.Fatalf("park preview: %v", err)
			}
			payload := string(preview.Payload)
			if strings.Contains(payload, "The replacement may join another zone") != (tc.warning != "") || !strings.Contains(payload, tc.warning) {
				t.Fatalf("unexpected preview: %s", payload)
			}
			rec := *inc.Successor
			rec.Node, rec.NodeUID, rec.ProviderID, rec.SuccessorZone = successorNodeName, "uid-"+successorNodeName, "aws:///zone/i-"+successorNodeName, "b"
			p.created = time.Now()
			_, found, _, reason := c.replacementNode(ctx, inc, &cloudReplacement{successor: &rec})
			if reason != "" || strings.Contains(found, "2 pods on the removed node were tied to zone a") != (tc.reads == 1 && tc.readErr == nil) {
				t.Fatalf("resolution=%q reason=%q", found, reason)
			}
		})
	}
}

func TestPoolHoldPlacesLogHintAfterConsequence(t *testing.T) {
	for _, tc := range []struct{ reason, consequence, want string }{
		{"the node's pool cannot replace the node by removing it first", "; nothing is removed", "recovery unavailable: the node's pool cannot replace the node by removing it first; nothing is removed. See the controller log for the full provider message."},
		{"whether the node's pool can add a replacement first could not be read: cloud operation failed", "; KubeNeuron does not start this step", "recovery unavailable: whether the node's pool can add a replacement first could not be read: cloud operation failed; KubeNeuron does not start this step. See the controller log for the full provider message."},
	} {
		if got := poolHoldMessage(tc.reason+cloudLogHint, tc.consequence); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
