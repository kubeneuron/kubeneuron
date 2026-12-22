// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// oldNodeTiming is when the cloud deletes the Node of a machine it removes.
type oldNodeTiming int

const (
	// nodeGoneBeforeAnswer: the Node is gone while the delete still runs,
	// and the delete answers later. AKS deletes a machine in a long-running
	// operation that goes on after the Node is gone.
	nodeGoneBeforeAnswer oldNodeTiming = iota
	// nodeLingers: the delete answers at once and the Node stays, NotReady,
	// until the test deletes it. EKS deletes it minutes later.
	nodeLingers
)

// honestCloud is successorPlatform with the Nodes a cloud leaves around a
// replacement. A Node the cloud deleted is not found by any read; one it has
// not deleted yet keeps its machine's identity and is NotReady; a Node
// created later under a name used before is another machine, with an
// identity of its own. The guarded replace reads the live Node before it
// calls the provider, as the Kubernetes platform does, and the provider
// answers a delete it made on an earlier call as done, as the AWS, GCP and
// Azure providers do once the machine has left its pool. Its pool reads show
// the old machine untouched until the delete is made, and gone after it.
type honestCloud struct {
	*successorPlatform
	timing oldNodeTiming

	live     sync.Mutex
	gone     map[string]bool   // Nodes the cloud deleted
	notReady map[string]bool   // Nodes of removed machines not deleted yet
	machine  map[string]string // the machine behind a Node, when not its name
	removed  map[string]bool   // instances the provider deleted
	resumed  int               // replace calls answered as done on an earlier call
	answer   error             // what a delete answers once it is made
	hang     bool              // a delete, once made, answers only when its context ends
	applied  chan struct{}     // closed once the first delete is made
	once     sync.Once
	// leaving is how many replace calls and pool reads after the delete
	// still find the old instance a member of its group, Terminating. The
	// AWS provider sends no second terminate then, and answers that the
	// group, back to its size, no longer confirms the successor; its pool
	// reads show the delete going.
	leaving int
	// blind: the provider cannot read its pool, and answers every read as
	// unknown.
	blind bool
	// lateAllocatable is how many reads of the Ready successor still find no
	// allocatable accelerators: its device plugin registers after the Node
	// is Ready.
	lateAllocatable int
}

func newHonestCloud(timing oldNodeTiming) *honestCloud {
	return &honestCloud{successorPlatform: newSuccessorPlatform(), timing: timing,
		gone: map[string]bool{}, notReady: map[string]bool{}, machine: map[string]string{},
		removed: map[string]bool{}, applied: make(chan struct{})}
}

// node is the live Node of the name: its identity and readiness, or ok false
// once the cloud deleted it.
func (h *honestCloud) node(name string) (id cloud.NodeIdentity, ready, ok bool) {
	h.live.Lock()
	defer h.live.Unlock()
	if h.gone[name] {
		return cloud.NodeIdentity{}, false, false
	}
	m := h.machine[name]
	if m == "" {
		m = name
	}
	return cloud.NodeIdentity{Node: name, NodeUID: "uid-" + m, ProviderID: "aws:///zone/i-" + m,
		InstanceID: "i-" + m, BootID: "boot-" + m}, !h.notReady[name], true
}

// apiNotFound is the Kubernetes API's answer for a Node that is gone.
func apiNotFound(name string) error {
	return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, name)
}

// liveEligibility reads the pin's live Node first, as the Kubernetes
// platform does; a provider with its own repair off then allows the
// replacement.
func liveEligibility(ctx context.Context, pin cloud.NodeIdentity, read func(context.Context, string) (cloud.NodeRef, error), provider *autoCloudPlatform) (cloud.RecoveryEligibility, error) {
	v := cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairUnknown}
	if err := pin.Validate(); err != nil {
		v.Reason = err.Error()
		return v, err
	}
	ref, err := read(ctx, pin.Node)
	if err != nil {
		v.Reason = "live node identity unavailable"
		return v, err
	}
	if err := pin.Match(ref.Identity); err != nil {
		v.Reason = err.Error()
		return v, err
	}
	return provider.RecoveryEligibility(ctx, pin)
}

// deleteNode deletes the Node as the cloud does once it has removed the
// machine.
func (h *honestCloud) deleteNode(name string) {
	h.live.Lock()
	defer h.live.Unlock()
	h.gone[name] = true
}

// recreate has a new machine join under a name used before.
func (h *honestCloud) recreate(name, machine string) {
	h.live.Lock()
	defer h.live.Unlock()
	delete(h.gone, name)
	delete(h.notReady, name)
	h.machine[name] = machine
}

func (h *honestCloud) setHang(hang bool) {
	h.live.Lock()
	defer h.live.Unlock()
	h.hang = hang
}

func (h *honestCloud) deleteMade() bool {
	select {
	case <-h.applied:
		return true
	default:
		return false
	}
}

func (h *honestCloud) resumedCalls() int {
	h.live.Lock()
	defer h.live.Unlock()
	return h.resumed
}

func (h *honestCloud) CloudNode(_ context.Context, name string) (cloud.NodeRef, error) {
	id, ready, ok := h.node(name)
	if !ok {
		return cloud.NodeRef{}, nodeNotFound(name)
	}
	return cloud.NodeRef{Identity: id, Ready: ready}, nil
}

func (h *honestCloud) MatchCloudNodeUID(ctx context.Context, name, uid string) (cloud.NodeIdentity, error) {
	ref, err := h.CloudNode(ctx, name)
	return matchUID(ref, err, uid)
}

func (h *honestCloud) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return liveEligibility(ctx, pin, h.CloudNode, &h.autoCloudPlatform)
}

func (h *honestCloud) NodeExists(_ context.Context, name string) (bool, error) {
	_, _, ok := h.node(name)
	return ok, nil
}

func (h *honestCloud) NodeReady(_ context.Context, name string) (bool, error) {
	_, ready, ok := h.node(name)
	return ok && ready, nil
}

func (h *honestCloud) NodeResources(ctx context.Context, name string) (topology.Resources, bool, error) {
	if _, _, ok := h.node(name); !ok {
		return topology.Resources{}, false, nil
	}
	return h.successorPlatform.NodeResources(ctx, name)
}

func (h *honestCloud) NodeConditions(_ context.Context, name string) (*types.NodeConditionSnapshot, error) {
	id, ready, ok := h.node(name)
	if !ok {
		return nil, apiNotFound(name)
	}
	status := "True"
	if !ready {
		status = "Unknown"
	}
	return &types.NodeConditionSnapshot{NodeUID: id.NodeUID, ObservedAt: time.Now().UTC(),
		Conditions: []types.NodeConditionObservation{{Type: "Ready", Status: status}}}, nil
}

func (h *honestCloud) CordonForOwner(ctx context.Context, name, owner, reason string) error {
	if _, _, ok := h.node(name); !ok {
		return apiNotFound(name)
	}
	return h.successorPlatform.CordonForOwner(ctx, name, owner, reason)
}

func (h *honestCloud) SuccessorNode(ctx context.Context, providerID string) (platform.SuccessorNode, error) {
	n, err := h.successorPlatform.SuccessorNode(ctx, providerID)
	if err != nil || !n.Found || !n.Ready {
		return n, err
	}
	h.live.Lock()
	defer h.live.Unlock()
	if h.lateAllocatable > 0 {
		h.lateAllocatable--
		n.Allocatable = map[string]int64{}
	}
	return n, nil
}

func (h *honestCloud) ReplacePinnedNodeWithSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) error {
	return h.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, nil)
}

// ReplacePinnedNodeWithSuccessorIntent checks the pin against the live Node,
// as the Kubernetes platform does, and records the delete before the
// provider deletes the machine.
func (h *honestCloud) ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error {
	v, err := h.RecoveryEligibility(ctx, pin)
	if err != nil {
		return err
	}
	if !v.ReplaceAllowed {
		return fmt.Errorf("cloud replacement unavailable: %s", v.Reason)
	}
	if record != nil {
		if err := record(); err != nil {
			return err
		}
	}
	h.live.Lock()
	done := h.removed[pin.InstanceID]
	leaving := done && h.leaving > 0
	if leaving {
		h.leaving--
	} else if done {
		h.resumed++
	}
	h.live.Unlock()
	if leaving {
		return fmt.Errorf("%w: scaled ASG identity, zone or desired capacity differs from the plan", cloud.ErrNeedsOperator)
	}
	if done {
		return nil
	}
	if err := h.successorPlatform.ReplacePinnedNodeWithSuccessor(ctx, pin, s); err != nil {
		return err
	}
	h.live.Lock()
	h.removed[pin.InstanceID] = true
	if h.timing == nodeGoneBeforeAnswer {
		h.gone[pin.Node] = true
	} else {
		h.notReady[pin.Node] = true
	}
	hang, answer := h.hang, h.answer
	h.live.Unlock()
	h.once.Do(func() { close(h.applied) })
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return answer
}

func (h *honestCloud) ObserveSuccessorReplacement(_ context.Context, s cloud.Successor) (addfirst.Observation, error) {
	h.live.Lock()
	defer h.live.Unlock()
	switch {
	case h.blind:
		return addfirst.Unknown, nil
	case !h.removed[s.Instance]:
		return addfirst.Untouched, nil
	case h.leaving > 0:
		h.leaving--
		return addfirst.Deleting, nil
	}
	return addfirst.Settled, nil
}

func (h *honestCloud) FinishSuccessorReplacement(ctx context.Context, s cloud.Successor) (bool, error) {
	observed, err := h.ObserveSuccessorReplacement(ctx, s)
	if err != nil {
		return false, err
	}
	if observed != addfirst.Settled {
		return false, fmt.Errorf("the pool does not show instance %s gone", s.Instance)
	}
	return h.successorPlatform.FinishSuccessorReplacement(ctx, s)
}

// honestFixture is successorFixture's add-first installation, run by a
// controller on h.
func honestFixture(t *testing.T, h *honestCloud) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st, _ := successorFixture(t, recoverymode.Automatic, h.successorPlatform, "")
	return restartWith(t, c, st, h), st
}

// reconcileUntil runs reconcile passes until stop holds for the incident and
// its trail, or ten seconds pass, and returns them.
func reconcileUntil(t *testing.T, c *Controller, st *sqlite.Store, id string, stop func(*types.Incident, []*types.AuditEntry) bool) (*types.Incident, []*types.AuditEntry) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.reconcile(context.Background())
		waitStepDone(t, c, id)
		inc, entries := mustIncident(t, st, id), trail(t, st, id)
		if stop(inc, entries) || time.Now().After(deadline) {
			return inc, entries
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// endedOrHeld: the incident ended, or holds for the provider. A hold is
// assessed again only a minute later, so nothing moves before then.
func endedOrHeld(inc *types.Incident, entries []*types.AuditEntry) bool {
	return inc.State.Halted() || inc.State == types.StateEvaluating && auditHas(entries, "provider-recovery-unavailable", "")
}

func lastEntry(entries []*types.AuditEntry, action string) *types.AuditEntry {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action == action {
			return entries[i]
		}
	}
	return nil
}

// AKS: the old Node is gone while the delete still runs. The replacement
// goes on to the verified successor; the audit records that the Node was not
// found.
func TestStubFidelityAddFirstNodeGoneBeforeTheDeleteAnswers(t *testing.T) {
	h := newHonestCloud(nodeGoneBeforeAnswer)
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved {
		t.Fatalf("state = %s, want RESOLVED%s", inc.State, dump(entries))
	}
	if _, released, replaced, plain, _ := h.counts(); replaced != 1 || released != 0 || plain != 0 || h.resumedCalls() != 0 {
		t.Fatalf("replaced=%d released=%d remove-first=%d resumed=%d, want the one delete", replaced, released, plain, h.resumedCalls())
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v", s)
	}
	if e := lastEntry(entries, "resolve"); e == nil || e.Params["node_conditions_unavailable"] != "NodeNotFound" {
		t.Fatalf("resolve entry %+v, want the Node recorded as not found%s", e, dump(entries))
	}
}

// EKS: the controller restarts after the delete was made; the old Node stays
// NotReady for minutes. The restarted controller ends the same replacement;
// the provider answers the delete it already made as done.
func TestStubFidelityAddFirstRestartWhileTheNodeLingers(t *testing.T) {
	h := newHonestCloud(nodeLingers)
	h.hang = true
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return h.deleteMade() })
	h.setHang(false)
	c = restartWith(t, c, st, h)
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved || !auditHas(entries, "recover", "controller restarted mid-step") {
		t.Fatalf("state = %s, want RESOLVED after the restart%s", inc.State, dump(entries))
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 || h.resumedCalls() > 1 {
		t.Fatalf("replaced=%d released=%d resumed=%d, want the one delete", replaced, released, h.resumedCalls())
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v", s)
	}
}

// EKS: the successor's Node is Ready before its device plugin registers, and
// its accelerators become allocatable only then. The successor is waited
// for, not refused, and replaces the node once they are.
func TestStubFidelityAddFirstSuccessorAdvertisesAfterReady(t *testing.T) {
	h := newHonestCloud(nodeLingers)
	h.lateAllocatable = 3
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved {
		t.Fatalf("state = %s, want RESOLVED%s", inc.State, dump(entries))
	}
	if !auditHas(entries, "successor-waiting", "has 0 allocatable") {
		t.Fatalf("no wait for the successor's accelerators%s", dump(entries))
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 {
		t.Fatalf("replaced=%d released=%d, want the successor kept and the node replaced", replaced, released)
	}
}

// AKS: the delete's answer is lost after the old Node is gone. The pool
// shows the old machine gone, and the replacement ends without a person.
// A provider that cannot read its pool leaves the incident to a person, the
// successor kept. Nothing more is deleted in the cloud.
func TestStubFidelityAddFirstUnknownDeleteAfterTheNodeIsGone(t *testing.T) {
	for _, blind := range []bool{false, true} {
		t.Run(fmt.Sprintf("pool unread %v", blind), func(t *testing.T) {
			h := newHonestCloud(nodeGoneBeforeAnswer)
			h.answer = fmt.Errorf("deleting the old machine: the result is unknown: %w", cloud.ErrNeedsOperator)
			h.blind = blind
			c, st := honestFixture(t, h)
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			reconcileUntil(t, c, st, id, endedOrHeld)
			for range 5 {
				c.reconcile(context.Background())
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			state, outcome := types.StateResolved, types.SuccessorReplaced
			if blind {
				state, outcome = types.StateNeedsHuman, types.SuccessorHandedOver
			}
			if inc.State != state {
				t.Fatalf("state = %s, want %s%s", inc.State, state, dump(entries))
			}
			if s := inc.Successor; s == nil || s.Outcome != outcome {
				t.Fatalf("successor = %+v, want it %s", s, outcome)
			}
			if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 || h.resumedCalls() != 0 {
				t.Fatalf("replaced=%d released=%d resumed=%d, want the one delete and nothing after it", replaced, released, h.resumedCalls())
			}
		})
	}
}

// EKS: the old Node stays NotReady after the replacement resolved, and its
// machine goes on reporting while the Node stays, and after it is deleted.
// What it reports is recorded on the incident that removed the machine, and
// opens no incident.
func TestStubFidelityAddFirstOldNodeReportsAfterTheResolution(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("Node deleted %v", deleted), func(t *testing.T) {
			h := newHonestCloud(nodeLingers)
			c, st := honestFixture(t, h)
			registerSuccessorAgent(t, st, 8)
			id := openOn(t, c, "n1")
			inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
			if inc.State != types.StateResolved {
				t.Fatalf("state = %s, want RESOLVED%s", inc.State, dump(entries))
			}
			from := ""
			if deleted {
				h.deleteNode("n1")
				from = "deleted"
			}
			ctx := context.Background()
			for _, sig := range []types.Signal{signal(types.ClassFellOffBus, "n1", "GPU-n1"), agentDown("n1")} {
				if err := c.ingest(ctx, sig); err != nil {
					t.Fatal(err)
				}
			}
			all, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(all) != 1 {
				t.Fatalf("%d incidents on n1, want only the replacement", len(all))
			}
			recorded := map[types.ProblemClass]string{}
			for _, e := range replacedNodeSignals(t, st, id) {
				recorded[types.ProblemClass(e.Params["signal_class"])] = e.Params["signal_node"]
			}
			for _, class := range []types.ProblemClass{types.ClassFellOffBus, types.ClassAgentDown} {
				if node, ok := recorded[class]; !ok || node != from {
					t.Fatalf("recorded %v, want %s from Node %q on the replacement%s", recorded, class, from, dump(trail(t, st, id)))
				}
			}
		})
	}
}

// A new machine joins under the old name after the replacement resolved, as
// a managed instance group that keeps its instances' names can do. It is
// Ready, with an identity of its own: its fault is its own, and opens an
// incident of its own.
func TestStubFidelityAddFirstNewMachineUnderTheOldName(t *testing.T) {
	h := newHonestCloud(nodeGoneBeforeAnswer)
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved {
		t.Fatalf("state = %s, want RESOLVED%s", inc.State, dump(entries))
	}
	h.recreate("n1", "n1-next")
	ctx := context.Background()
	if err := c.ingest(ctx, signal(types.ClassFellOffBus, "n1", "GPU-n1")); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || len(replacedNodeSignals(t, st, id)) != 0 {
		t.Fatalf("%d incidents on n1, want the new machine's own besides the replacement%s", len(all), dump(trail(t, st, id)))
	}
}

// honestPool is poolPlatform in the order the clouds replace a machine
// remove-first. The new node joins the pool some reads after the removal,
// NotReady at first. The old Node goes at once, as on GKE, or stays NotReady
// with its machine's identity until the test deletes it, as on EKS, where
// the new node joins while it is still there. The provider records the
// machine it deletes as recording says.
type honestPool struct {
	*poolPlatform
	lingers   bool
	recording poolRecording
	// joinAfter is how many reads of the pool after the removal do not find
	// the new node yet, and notReady how many more find it NotReady.
	joinAfter, notReady int

	live        sync.Mutex
	reads       int  // reads of the pool since the removal
	deleteReads int  // reads of the removed machine
	deleted     bool // the old Node is deleted
}

// poolRecording is how a provider records the machine it removes
// remove-first.
type poolRecording int

const (
	// recordsNothing: it only deletes the instance, as a provider without
	// ReplaceNamedWithIntent does.
	recordsNothing poolRecording = iota
	// recordsFirst: it records the instance before anything else and leaves
	// the pool to the controller, as the AWS provider does.
	recordsFirst
	// recordsBeforeDelete: it records the pool and the instance after its
	// checks, immediately before the delete, as the GCP provider does in a
	// node pool under the cluster autoscaler. A machine already gone is a
	// finished replacement, with nothing recorded.
	recordsBeforeDelete
)

func newHonestPool(lingers bool, recording poolRecording) *honestPool {
	return &honestPool{poolPlatform: &poolPlatform{successorPlatform: newSuccessorPlatform()},
		lingers: lingers, recording: recording, joinAfter: 3, notReady: 2}
}

func (h *honestPool) machineGone() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.removed
}

// oldNode says how node reads once its machine is removed: the old Node is
// gone, or still there.
func (h *honestPool) oldNode(node string) (gone, lingering bool) {
	if node != "n1" || !h.machineGone() {
		return false, false
	}
	h.live.Lock()
	defer h.live.Unlock()
	lingering = h.lingers && !h.deleted
	return !lingering, lingering
}

func (h *honestPool) deleteOld() {
	h.live.Lock()
	defer h.live.Unlock()
	h.deleted = true
}

// newNodeReady reports whether a read of the pool found the new node Ready.
func (h *honestPool) newNodeReady() bool {
	h.live.Lock()
	defer h.live.Unlock()
	return h.reads > h.joinAfter+h.notReady
}

func (h *honestPool) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	switch gone, lingering := h.oldNode(node); {
	case gone:
		return cloud.NodeRef{}, nodeNotFound(node)
	case lingering:
		// Its machine's identity, not Ready.
		ref, err := h.autoCloudPlatform.CloudNode(ctx, node)
		ref.Labels = map[string]string{"eks.amazonaws.com/nodegroup": "train"}
		return ref, err
	}
	return h.poolPlatform.CloudNode(ctx, node)
}

func (h *honestPool) MatchCloudNodeUID(ctx context.Context, node, uid string) (cloud.NodeIdentity, error) {
	ref, err := h.CloudNode(ctx, node)
	return matchUID(ref, err, uid)
}

func (h *honestPool) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	return liveEligibility(ctx, pin, h.CloudNode, &h.autoCloudPlatform)
}

func (h *honestPool) NodeExists(ctx context.Context, node string) (bool, error) {
	if gone, lingering := h.oldNode(node); gone || lingering {
		return lingering, nil
	}
	return h.poolPlatform.NodeExists(ctx, node)
}

func (h *honestPool) NodeReady(ctx context.Context, node string) (bool, error) {
	if gone, lingering := h.oldNode(node); gone || lingering {
		return false, nil
	}
	return h.poolPlatform.NodeReady(ctx, node)
}

func (h *honestPool) SupportsDeleteIntent() bool { return h.recording != recordsNothing }

// ReplacePinnedNodeWithIntent records the machine, then deletes it.
func (h *honestPool) ReplacePinnedNodeWithIntent(ctx context.Context, pin cloud.NodeIdentity, record func(pool, machine, successor string) error) (string, error) {
	pool := "" // the one the controller recorded
	if h.recording == recordsBeforeDelete {
		if h.machineGone() {
			return "", nil
		}
		pool = "train"
	}
	if err := record(pool, pin.InstanceID, ""); err != nil {
		return "", err
	}
	return h.ReplacePinnedNodeNamed(ctx, pin)
}

// ObservePinnedDelete reads the removed machine as the cloud does: still
// deleting at the first read after the removal, deleted after it.
func (h *honestPool) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	if !h.machineGone() {
		return removefirst.SameMachine, nil
	}
	h.live.Lock()
	defer h.live.Unlock()
	h.deleteReads++
	if h.deleteReads == 1 {
		return removefirst.Deleting, nil
	}
	return removefirst.Deleted, nil
}

// PoolNodes lists the pool as the cluster does: after the removal the new
// node is not in it for joinAfter reads and is NotReady for notReady more,
// and the old Node is in it while it lingers.
func (h *honestPool) PoolNodes(ctx context.Context, label, pool string) ([]platform.SuccessorNode, error) {
	nodes, err := h.poolPlatform.PoolNodes(ctx, label, pool)
	if err != nil || len(nodes) == 0 || !h.machineGone() {
		return nodes, err
	}
	_, lingering := h.oldNode("n1")
	h.live.Lock()
	defer h.live.Unlock()
	h.reads++
	var out []platform.SuccessorNode
	for _, n := range nodes {
		if n.Name != "n2" { // n2 was in the pool before
			if h.reads <= h.joinAfter {
				continue
			}
			if h.reads <= h.joinAfter+h.notReady {
				n.Ready = false
			}
		}
		out = append(out, n)
	}
	if lingering {
		out = append(out, platform.SuccessorNode{Found: true, Name: "n1", UID: "uid-n1", CreatedAt: time.Now().Add(-time.Hour)})
	}
	return out, nil
}

// honestPoolFixture is successorFixture's installation replacing
// remove-first, with n1's agent reporting its accelerators, run by a
// controller on h.
func honestPoolFixture(t *testing.T, h *honestPool) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st, _ := successorFixture(t, recoverymode.Automatic, h.successorPlatform, recoverymode.RemoveFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	return restartWith(t, c, st, h), st
}

// newNodeReports has the new node's agent register and report its
// accelerators.
func newNodeReports(t *testing.T, st *sqlite.Store) {
	t.Helper()
	registerAgentAs(t, st, poolNodeName, "uid-"+poolNodeName)
	reportFrom(t, st, poolNodeName, "uid-"+poolNodeName, types.AcceleratorVendorNVIDIA, types.AcceleratorReadinessReady)
}

// resolvedOnTheNewNode fails t unless inc resolved on the node that joined
// the pool, after the one removal.
func resolvedOnTheNewNode(t *testing.T, h *honestPool, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	resolved := resolveEntry(entries)
	if inc.State != types.StateResolved || resolved == nil || resolved.Params["replacement_node"] != poolNodeName ||
		resolved.Params["replacement_correlation"] != replacementByPool {
		t.Fatalf("state = %s, want RESOLVED on %s, found by its pool%s", inc.State, poolNodeName, dump(entries))
	}
	if _, _, _, plain, _ := h.counts(); plain != 1 {
		t.Fatalf("removals = %d, want the one", plain)
	}
}

// remove-first: the new node joins the pool a while after the removal,
// NotReady first. On GKE the old Node is gone by then; on EKS it is still
// there, NotReady with its machine's identity, and the cloud deletes it while
// the replacement is verified. The replacement waits for the new node and
// resolves on it.
func TestStubFidelityRemoveFirstNewNodeJoinsLater(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lingers   bool
		recording poolRecording
	}{
		{name: "GKE order, the old Node gone first", recording: recordsBeforeDelete},
		{name: "EKS order, the old Node still there", lingers: true, recording: recordsFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHonestPool(tc.lingers, tc.recording)
			c, st := honestPoolFixture(t, h)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
				return inc.State.Halted() || h.newNodeReady()
			})
			if inc.State != types.StateVerifying {
				t.Fatalf("state = %s, want VERIFYING while the new node joins%s", inc.State, dump(entries))
			}
			for _, wait := range []string{"No node joined pool train after the removal.", "New node n10 is not Ready."} {
				if !auditHas(entries, verifyWaitAction, wait) {
					t.Fatalf("no wait on %q%s", wait, dump(entries))
				}
			}
			h.deleteOld()
			newNodeReports(t, st)
			inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
			resolvedOnTheNewNode(t, h, inc, entries)
		})
	}
}

// oldNodeReportsWhileVerifying replaces n1 remove-first with the old Node
// staying after the removal, NotReady, while its machine goes on reporting:
// node-health reads its fault again from the Node, and once the Node is
// deleted the agent-down alert fires for its name. What it reports is
// recorded on the incident that removed the machine, and fails no
// verification.
func oldNodeReportsWhileVerifying(t *testing.T, recording poolRecording) {
	t.Helper()
	h := newHonestPool(true, recording)
	c, st := honestPoolFixture(t, h)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State.Halted() || inc.State == types.StateVerifying
	})
	if inc.State != types.StateVerifying {
		t.Fatalf("state = %s, want VERIFYING%s", inc.State, dump(entries))
	}
	ctx := context.Background()
	fault := signal(types.ClassFellOffBus, "n1", "")
	fault.Source, fault.Evidence = types.SourceNodeHealth, map[string]string{"condition": "GPUFellOffBus"}
	if err := c.ingest(ctx, fault); err != nil {
		t.Fatal(err)
	}
	inc, entries = reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State != types.StateVerifying || h.newNodeReady()
	})
	if inc.State != types.StateVerifying {
		t.Fatalf("state = %s after the old Node reported its fault again, want VERIFYING%s", inc.State, dump(entries))
	}
	h.deleteOld()
	if err := c.ingest(ctx, agentDown("n1")); err != nil {
		t.Fatal(err)
	}
	newNodeReports(t, st)
	inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
	resolvedOnTheNewNode(t, h, inc, entries)
	all, err := st.ListIncidents(ctx, store.IncidentFilter{Node: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("%d incidents on n1, want only the replacement", len(all))
	}
	recorded := map[types.ProblemClass]string{}
	for _, e := range replacedNodeSignals(t, st, id) {
		recorded[types.ProblemClass(e.Params["signal_class"])] = e.Params["signal_node"]
	}
	if node, ok := recorded[types.ClassFellOffBus]; !ok || node != "" {
		t.Fatalf("recorded %v, want the fault from the old Node on the replacement%s", recorded, dump(entries))
	}
	if node, ok := recorded[types.ClassAgentDown]; !ok || node != "deleted" {
		t.Fatalf("recorded %v, want agent-down once the Node was deleted on the replacement%s", recorded, dump(entries))
	}
}

// EKS: the provider records the machine before it deletes it.
func TestStubFidelityRemoveFirstOldNodeReportsWhileVerifying(t *testing.T) {
	oldNodeReportsWhileVerifying(t, recordsFirst)
}

// GKE, a node pool under the cluster autoscaler: the provider records the
// machine after its checks, immediately before the delete. The old Node
// stays a while after the removal, NotReady, and its machine goes on
// reporting while the replacement is verified. What it reports is recorded
// on the incident, as on EKS.
func TestStubFidelityRemoveFirstAutoscaledPoolOldNodeReportsWhileVerifying(t *testing.T) {
	oldNodeReportsWhileVerifying(t, recordsBeforeDelete)
}

// The same pool: once the old Node is gone, the agent of the removed machine
// no longer answers, and vmalert reports agent-down for it while the
// replacement is verified. That opens no incident and notifies nobody: it is
// recorded on the incident that removed the machine.
func TestStubFidelityRemoveFirstAutoscaledPoolAgentDownWhileVerifying(t *testing.T) {
	h := newHonestPool(true, recordsBeforeDelete)
	c, st := honestPoolFixture(t, h)
	rec := c.notifier.(*recordingNotifier)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State.Halted() || inc.State == types.StateVerifying && h.newNodeReady()
	})
	if inc.State != types.StateVerifying {
		t.Fatalf("state = %s, want VERIFYING%s", inc.State, dump(entries))
	}
	h.deleteOld()
	ctx := context.Background()
	down := agentDown("n1")
	if err := c.ingest(ctx, down); err != nil {
		t.Fatal(err)
	}
	if opened, err := st.GetOpenIncident(ctx, down.Target, down.Class); err == nil {
		t.Fatalf("agent-down from the removed machine opened incident %s (%s), notified %+v; want it recorded on %s", opened.ID, opened.State, rec.events, id)
	}
	if rec.hasMessage("agent-down on n1") {
		t.Fatalf("notified %+v, want nothing for the removed machine", rec.events)
	}
	newNodeReports(t, st)
	inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
	resolvedOnTheNewNode(t, h, inc, entries)
	var recorded []string
	for _, e := range replacedNodeSignals(t, st, id) {
		recorded = append(recorded, e.Params["signal_class"]+" "+e.Params["signal_node"])
	}
	if !slices.Equal(recorded, []string{"agent-down deleted"}) {
		t.Fatalf("recorded %q, want agent-down once the Node was deleted%s", recorded, dump(entries))
	}
}

// A provider without ReplaceNamedWithIntent records nothing of the machine
// it deletes, so what that machine reports afterwards is taken as new.
func TestStubFidelityRemoveFirstWithoutARecord(t *testing.T) {
	unrecordedRemovalSignals(t, func(t *testing.T) (*Controller, *sqlite.Store, *honestPool) {
		h := newHonestPool(true, recordsNothing)
		c, st := honestPoolFixture(t, h)
		return c, st, h
	})
}

// unrecordedRemovalSignals replaces n1 remove-first on the installation
// fixture builds, which records nothing of the machine that leaves the pool.
// What that machine reports afterwards is taken as new: its fault again while
// the replacement is verified is a recurrence, and its agent-down opens an
// incident of its own.
func unrecordedRemovalSignals(t *testing.T, fixture func(*testing.T) (*Controller, *sqlite.Store, *honestPool)) {
	t.Run("the same fault again", func(t *testing.T) {
		c, st, _ := fixture(t)
		id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
		inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
			return inc.State.Halted() || inc.State == types.StateVerifying
		})
		if inc.State != types.StateVerifying {
			t.Fatalf("state = %s, want VERIFYING%s", inc.State, dump(entries))
		}
		fault := signal(types.ClassFellOffBus, "n1", "")
		fault.Source, fault.Evidence = types.SourceNodeHealth, map[string]string{"condition": "GPUFellOffBus"}
		if err := c.ingest(context.Background(), fault); err != nil {
			t.Fatal(err)
		}
		inc, entries = reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
			return inc.State != types.StateVerifying
		})
		if e := lastEntry(entries, "quarantine"); inc.State != types.StateNeedsHuman || e == nil || e.Params["cause"] != "verification failed: signal recurred during quiet window" {
			t.Fatalf("state = %s, want the fault again taken as a recurrence%s", inc.State, dump(entries))
		}
		if len(replacedNodeSignals(t, st, id)) != 0 || deleteIntents(entries) != 0 {
			t.Fatalf("recorded on the replacement%s", dump(entries))
		}
	})
	t.Run("agent-down", func(t *testing.T) {
		c, st, h := fixture(t)
		rec := c.notifier.(*recordingNotifier)
		id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
		inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
			return inc.State.Halted() || inc.State == types.StateVerifying && h.newNodeReady()
		})
		if inc.State != types.StateVerifying {
			t.Fatalf("state = %s, want VERIFYING%s", inc.State, dump(entries))
		}
		h.deleteOld()
		ctx := context.Background()
		down := agentDown("n1")
		if err := c.ingest(ctx, down); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GetOpenIncident(ctx, down.Target, down.Class); err != nil || !rec.hasMessage("agent-down on n1") {
			t.Fatalf("agent-down from the removed machine: %v, notified %+v; want an incident of its own", err, rec.events)
		}
	})
}
