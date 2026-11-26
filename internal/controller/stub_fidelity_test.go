// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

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
// Azure providers do once the machine has left its pool.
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

// ReplacePinnedNodeWithSuccessor checks the pin against the live Node, as the
// Kubernetes platform does, before the provider deletes the machine.
func (h *honestCloud) ReplacePinnedNodeWithSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) error {
	v, err := h.RecoveryEligibility(ctx, pin)
	if err != nil {
		return err
	}
	if !v.ReplaceAllowed {
		return fmt.Errorf("cloud replacement unavailable: %s", v.Reason)
	}
	h.live.Lock()
	done := h.removed[pin.InstanceID]
	if done {
		h.resumed++
	}
	h.live.Unlock()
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
		for c.isInFlight(id) {
			time.Sleep(time.Millisecond)
		}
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

// AKS: the delete's answer is lost after the old Node is gone. The incident
// goes to a person with the successor kept; nothing more is changed in the
// cloud.
func TestStubFidelityAddFirstUnknownDeleteAfterTheNodeIsGone(t *testing.T) {
	h := newHonestCloud(nodeGoneBeforeAnswer)
	h.answer = fmt.Errorf("deleting the old machine: the result is unknown: %w", cloud.ErrNeedsOperator)
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	reconcileUntil(t, c, st, id, endedOrHeld)
	for range 5 {
		c.reconcile(context.Background())
	}
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if inc.State != types.StateNeedsHuman {
		t.Fatalf("state = %s, want NEEDS_HUMAN%s", inc.State, dump(entries))
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorHandedOver {
		t.Fatalf("successor = %+v, want it kept for an operator", s)
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 || h.resumedCalls() != 0 {
		t.Fatalf("replaced=%d released=%d resumed=%d, want the one delete and nothing after it", replaced, released, h.resumedCalls())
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
