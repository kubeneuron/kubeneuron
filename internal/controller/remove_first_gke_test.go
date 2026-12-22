// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// gkePool is honestPool on a GKE node pool under the cluster autoscaler, as
// the Kubernetes platform runs the GCP provider there. The pool has no plan.
// The machine is recorded with its pool immediately before the delete, and a
// refused delete changes nothing. The record is read as the provider reads
// it: listed while the machine is still a running member of its pool and its
// Node keeps its UID, deleted once it is gone, unknown otherwise. A refused
// delete of a machine read deleted finishes the replacement. A listed delete is
// not sent again: the provider has no delete of a listed machine. The
// autoscaler may delete the machine itself, as it deletes a drained node it
// no longer needs.
type gkePool struct {
	*honestPool

	gmu sync.Mutex
	// refuse is the answer to the next delete, which then changes nothing.
	// unread makes every read unknown, as of a machine the autoscaler
	// began to delete meanwhile.
	refuse error
	unread bool
	// holdAt keeps the next call that comes to it there until its context
	// ends; held is closed once one is there.
	holdAt  gkeHold
	held    chan struct{}
	deletes int // deletes sent
	retries int // deletes the sweep asked to send again
	// newMachine has a new machine join under n1's name.
	newMachine bool
	// busy is why the provider cannot exclude a repair of the node now: a
	// GKE operation runs on the pool, or the instance's group acts on the
	// instance. busyAfterDrain becomes busy once n1 is drained.
	busy, busyAfterDrain string
	// takenFirst has the cluster autoscaler delete n1's machine itself
	// after the checks, before the provider looks for it; goneMeanwhile,
	// after the record, before the delete, which refuse then answers.
	takenFirst, goneMeanwhile bool
	// beforeDelete runs after the record, before the delete is sent.
	beforeDelete func()
}

type gkeHold int

const (
	holdNothing gkeHold = iota
	holdBeforeRecord
	holdBeforeDelete
	// holdAfterDelete: the delete is made, its answer lost.
	holdAfterDelete
	// holdConditions: the first read of the Node's conditions after the
	// delete, which the step's transition makes once the delete is
	// confirmed.
	holdConditions
)

func newGKEPool() *gkePool {
	return &gkePool{honestPool: newHonestPool(false, recordsBeforeDelete), held: make(chan struct{})}
}

// gkeFixture is honestPoolFixture run on g.
func gkeFixture(t *testing.T, g *gkePool) (*Controller, *sqlite.Store) {
	t.Helper()
	c, st, _ := successorFixture(t, recoverymode.Automatic, g.successorPlatform, recoverymode.RemoveFirst)
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	return restartWith(t, c, st, g), st
}

func (g *gkePool) set(f func(*gkePool)) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	f(g)
}

func (g *gkePool) sent() (deletes, retries int) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return g.deletes, g.retries
}

// hold keeps the call at at until ctx ends, when the test holds calls there.
func (g *gkePool) hold(ctx context.Context, at gkeHold) error {
	g.gmu.Lock()
	here := g.holdAt == at
	if here {
		g.holdAt = holdNothing
		close(g.held)
	}
	g.gmu.Unlock()
	if !here {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// reached reports whether a call is held.
func (g *gkePool) reached() bool {
	select {
	case <-g.held:
		return true
	default:
		return false
	}
}

func (g *gkePool) PlanRemoveFirst(context.Context, cloud.NodeIdentity, string) (cloud.RemoveFirstPlan, error) {
	return cloud.RemoveFirstPlan{}, fmt.Errorf("%w: node pool train is under the cluster autoscaler", cloud.ErrRemoveFirstUnplanned)
}

func (g *gkePool) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	return plan, errors.New("a node pool under the cluster autoscaler has no plan")
}

// autoscalerRemoves has the cluster autoscaler delete n1's machine itself, as
// it deletes a drained node it no longer needs, and add a node for the pods
// that node held. The pool changes as on a removal; the controller sent no
// delete.
func (g *gkePool) autoscalerRemoves(ctx context.Context) {
	_ = g.ReplacePinnedNode(ctx, cloud.NodeIdentity{Node: "n1", InstanceID: "i-n1"})
}

// RecoveryEligibility is the Kubernetes platform's with the GCP provider:
// while busy, the cloud's repair cannot be excluded, and once n1's machine is
// gone, the provider cannot read its pool's repair policy.
func (g *gkePool) RecoveryEligibility(ctx context.Context, pin cloud.NodeIdentity) (cloud.RecoveryEligibility, error) {
	v, err := g.honestPool.RecoveryEligibility(ctx, pin)
	if err != nil {
		return v, err
	}
	if pin.InstanceID == "i-n1" && g.machineGone() {
		return cloud.RecoveryEligibility{Identity: pin, Mode: cloud.RepairUnknown, Reason: "native-repair policy unavailable"}, errors.New("the instance no longer exists")
	}
	g.gmu.Lock()
	busy := g.busy
	g.gmu.Unlock()
	if busy != "" {
		v.ReplaceAllowed, v.RecycleAllowed = false, false
		v.Reason = "cloud repair is active, changed the target, or cannot be excluded: " + busy
	}
	return v, nil
}

func (g *gkePool) Drain(ctx context.Context, node string, opts platform.DrainOptions) error {
	if err := g.honestPool.Drain(ctx, node, opts); err != nil {
		return err
	}
	g.set(func(g *gkePool) {
		if g.busyAfterDrain != "" {
			g.busy, g.busyAfterDrain = g.busyAfterDrain, ""
		}
	})
	return nil
}

func (g *gkePool) ReplacePinnedNodeWithIntent(ctx context.Context, pin cloud.NodeIdentity, record func(pool, machine, successor string) error) (string, error) {
	g.gmu.Lock()
	takenFirst := g.takenFirst
	g.takenFirst = false
	g.gmu.Unlock()
	if takenFirst {
		g.autoscalerRemoves(ctx)
	}
	if g.machineGone() {
		return "", nil
	}
	if err := g.hold(ctx, holdBeforeRecord); err != nil {
		return "", err
	}
	if err := record("train", pin.InstanceID, ""); err != nil {
		return "", err
	}
	if err := g.hold(ctx, holdBeforeDelete); err != nil {
		return "", err
	}
	g.gmu.Lock()
	before := g.beforeDelete
	g.gmu.Unlock()
	if before != nil {
		before()
	}
	g.gmu.Lock()
	g.deletes++
	refuse, gone := g.refuse, g.goneMeanwhile
	g.refuse, g.goneMeanwhile = nil, false
	g.gmu.Unlock()
	if gone {
		g.autoscalerRemoves(ctx)
	}
	if refuse != nil {
		if state, _ := g.ObservePinnedDelete(ctx, pin, "train", pin.InstanceID); errors.Is(refuse, removefirst.ErrRefused) && state == removefirst.Deleted {
			return "", nil
		}
		return "", fmt.Errorf("gcp: deleting instance %s from node pool train: %w", pin.InstanceID, refuse)
	}
	if _, err := g.ReplacePinnedNodeNamed(ctx, pin); err != nil {
		return "", err
	}
	return "", g.hold(ctx, holdAfterDelete)
}

func (g *gkePool) ObservePinnedDelete(ctx context.Context, pin cloud.NodeIdentity, pool, machine string) (removefirst.Observation, error) {
	g.gmu.Lock()
	unread := g.unread
	g.gmu.Unlock()
	if unread || pool != "train" || machine != pin.InstanceID {
		return removefirst.Unknown, nil
	}
	if g.machineGone() {
		return removefirst.Deleted, nil
	}
	live, err := g.MatchCloudNodeUID(ctx, pin.Node, pin.NodeUID)
	if err == nil {
		err = pin.Match(live)
	}
	if errors.Is(err, cloud.ErrIdentityChanged) {
		return removefirst.IdentityChanged, nil
	}
	if err != nil {
		return removefirst.Unknown, err
	}
	return removefirst.Listed, nil
}

func (g *gkePool) RetryPinnedDelete(ctx context.Context, pin cloud.NodeIdentity, _, _ string, _ removefirst.Grow, state removefirst.Observation, _ func() error) error {
	g.set(func(g *gkePool) { g.retries++ })
	v, err := g.RecoveryEligibility(ctx, pin)
	if err != nil {
		return err
	}
	if !v.ReplaceAllowed {
		return fmt.Errorf("cloud replacement unavailable: %s", v.Reason)
	}
	if state == removefirst.Listed {
		return cloud.ErrRemoveFirstUnplanned
	}
	return cloud.ErrIdentityChanged
}

func (g *gkePool) recreated(node string) bool {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return g.newMachine && node == "n1"
}

// CloudNode reads n1, once a new machine joined under its name, as that
// machine's Node: Ready, with an identity of its own.
func (g *gkePool) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	if !g.recreated(node) {
		return g.honestPool.CloudNode(ctx, node)
	}
	ref, err := g.autoCloudPlatform.CloudNode(ctx, node)
	ref.Identity.NodeUID, ref.Identity.InstanceID, ref.Identity.BootID = "uid-n1-new", "i-n1-new", "boot-n1-new"
	ref.Identity.ProviderID = "aws:///zone/i-n1-new"
	ref.Labels, ref.Ready = map[string]string{"eks.amazonaws.com/nodegroup": "train"}, true
	return ref, err
}

func (g *gkePool) MatchCloudNodeUID(ctx context.Context, node, uid string) (cloud.NodeIdentity, error) {
	ref, err := g.CloudNode(ctx, node)
	return matchUID(ref, err, uid)
}

func (g *gkePool) NodeExists(ctx context.Context, node string) (bool, error) {
	if g.recreated(node) {
		return true, nil
	}
	return g.honestPool.NodeExists(ctx, node)
}

func (g *gkePool) NodeReady(ctx context.Context, node string) (bool, error) {
	if g.recreated(node) {
		return true, nil
	}
	return g.honestPool.NodeReady(ctx, node)
}

// confirmLostPool is g whose controller ends at the transition after the
// confirmed delete: what the step did is recorded, the incident is not
// moved on.
type confirmLostPool struct{ *gkePool }

func (p *confirmLostPool) NodeConditions(ctx context.Context, _ string) (*types.NodeConditionSnapshot, error) {
	p.gmu.Lock()
	after := p.deletes > 0
	p.gmu.Unlock()
	if after {
		if err := p.hold(ctx, holdConditions); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("not read")
}

// escalateToReplaceAgain has a failed replacement escalate to a playbook that
// replaces the node again, as a new attempt.
func escalateToReplaceAgain(t *testing.T, c *Controller) {
	t.Helper()
	steps := func() []playbook.Step {
		return []playbook.Step{
			{Name: "cordon", Action: "platform.cordon"},
			{Name: "drain", Action: "platform.drain", Approval: "required"},
			{Name: "replace", Action: "platform.replace_node", Approval: "required"},
		}
	}
	first := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: steps()}
	first.OnFailure.EscalateTo = "replace-again"
	again := &playbook.Playbook{Name: "replace-again", Target: "node", Steps: steps()}
	pol := playbook.Policy{Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: first.Name, Mode: recoverymode.Automatic,
		ReplacementStrategy: recoverymode.RemoveFirst, Automatic: autoSettings()}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{first.Name: first, again.Name: again}, []playbook.Policy{pol})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
}

func deleteIntents(entries []*types.AuditEntry) int {
	n := 0
	for _, e := range entries {
		if e.Action == deleteIntentAction {
			n++
		}
	}
	return n
}

// untilVerifiedAndResolved runs the replacement on until the new node is
// Ready, has its agent report, and runs it on to its end.
func untilVerifiedAndResolved(t *testing.T, c *Controller, st *sqlite.Store, g *gkePool, id string) (*types.Incident, []*types.AuditEntry) {
	t.Helper()
	inc, entries := reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State.Halted() || inc.State == types.StateVerifying && g.newNodeReady()
	})
	if inc.State != types.StateVerifying {
		t.Fatalf("state = %s, want VERIFYING%s", inc.State, dump(entries))
	}
	newNodeReports(t, st)
	inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
	resolvedOnTheNewNode(t, g.honestPool, inc, entries)
	return inc, entries
}

// GKE, a node pool under the cluster autoscaler: the controller ends before
// the record. Nothing was deleted; the restarted controller runs the step
// again, which records the machine and deletes it once.
func TestGKEAutoscaledPoolRestartBeforeTheRecord(t *testing.T) {
	g := newGKEPool()
	g.holdAt = holdBeforeRecord
	c, st := gkeFixture(t, g)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	crashWhen(t, c, st, id, func(*types.Incident) bool { return g.reached() })
	if rec := mustIncident(t, st, id).RemoveFirst; rec != nil {
		t.Fatalf("recorded before the crash: %+v", rec)
	}
	c = restartWith(t, c, st, g)
	inc, entries := untilVerifiedAndResolved(t, c, st, g, id)
	if deletes, _ := g.sent(); deletes != 1 || deleteIntents(entries) != 1 || !auditHas(entries, "recover", "controller restarted mid-step") {
		t.Fatalf("deletes = %d, records = %d, want one of each after the restart%s", deletes, deleteIntents(entries), dump(entries))
	}
	if rec := inc.RemoveFirst; rec.Outcome != types.RemoveFirstDeleteConfirmed || rec.Pool != "train" || rec.DeleteTarget == nil || rec.DeleteTarget.NodeUID != "uid-n1" {
		t.Fatalf("record %+v", rec)
	}
}

// The same pool: the controller ends between the record and the delete's
// answer. The restarted controller does not send the delete again, whether
// it was sent or not: the machine reads as still in its pool, or as unknown,
// as when the group of its pool cannot be read. No repeat is recorded either.
// The record stays open, and an hour after it was made the incident goes to
// a person with what to check and the command that settles it.
func TestGKEAutoscaledPoolRestartBetweenTheRecordAndTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hold    gkeHold
		deletes int
		unread  bool
	}{
		{"before the delete is sent", holdBeforeDelete, 0, false},
		{"after the delete, its answer lost", holdAfterDelete, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGKEPool()
			g.holdAt, g.unread = tc.hold, tc.unread
			c, st := gkeFixture(t, g)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			crashWhen(t, c, st, id, func(*types.Incident) bool { return g.reached() })
			c = restartWith(t, c, st, g)
			repeatDue(t, c, st, id)
			passes := 0
			inc, entries := reconcileUntil(t, c, st, id, func(*types.Incident, []*types.AuditEntry) bool { passes++; return passes == 5 })
			deletes, retries := g.sent()
			if !inc.RemoveFirst.Open() || inc.State != types.StateEvaluating || deletes != tc.deletes || deleteIntents(entries) != 1 {
				t.Fatalf("state = %s, record %+v, deletes = %d; want the record open and the delete not sent again%s", inc.State, inc.RemoveFirst, deletes, dump(entries))
			}
			if listed := tc.hold == holdBeforeDelete; listed != (retries > 0) {
				t.Fatalf("asked to send the delete again %d times", retries)
			}
			for _, e := range entries {
				if e.Action == deleteRepeatAction {
					t.Fatalf("a repeat recorded where none is sent%s", dump(entries))
				}
			}
			inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline)
			if err := st.UpdateIncident(context.Background(), inc); err != nil {
				t.Fatal(err)
			}
			inc, entries = reconcileUntil(t, c, st, id, endedOrHeld)
			want := fmt.Sprintf("The removal of machine i-n1 from pool train was started more than an hour ago, and KubeNeuron could not confirm that it completed. Check the machine and the size of the pool, then run kubeneuronctl resolve %s --cloud-operation-settled", id)
			if inc.State != types.StateNeedsHuman || inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(inc.RemoveFirst.Reason, want) {
				t.Fatalf("state = %s, record %+v; want it with a person%s", inc.State, inc.RemoveFirst, dump(entries))
			}
			if deletes, _ := g.sent(); deletes != tc.deletes {
				t.Fatalf("deletes = %d, want %d", deletes, tc.deletes)
			}
		})
	}
}

// The same pool: the controller ends once the delete is confirmed, before the
// step's outcome moves the incident on. The restarted controller takes the
// confirmed delete as the step's, sends nothing, and verifies the
// replacement.
func TestGKEAutoscaledPoolRestartAfterTheConfirm(t *testing.T) {
	g := newGKEPool()
	g.holdAt = holdConditions
	c, st := gkeFixture(t, g)
	c = restartWith(t, c, st, &confirmLostPool{g})
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	crashWhen(t, c, st, id, func(*types.Incident) bool { return g.reached() })
	if inc := mustIncident(t, st, id); inc.State != types.StateExecuting || inc.RemoveFirst == nil || inc.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed {
		t.Fatalf("state = %s, record %+v; want the delete confirmed and the step not moved on", inc.State, inc.RemoveFirst)
	}
	c = restartWith(t, c, st, g)
	_, entries := untilVerifiedAndResolved(t, c, st, g, id)
	if deletes, _ := g.sent(); deletes != 1 || deleteIntents(entries) != 1 || !auditHas(entries, "recover-confirmed-delete", "confirmed after restart") {
		t.Fatalf("deletes = %d, records = %d%s", deletes, deleteIntents(entries), dump(entries))
	}
}

// The same pool: Compute Engine refuses the delete. The machine reads as
// still in its pool, so the record ends with the delete not started, and the
// replacement goes on as before: the next attempt records the machine again
// and deletes it.
func TestGKEAutoscaledPoolRefusedDelete(t *testing.T) {
	g := newGKEPool()
	g.refuse = removefirst.ErrRefused
	c, st := gkeFixture(t, g)
	escalateToReplaceAgain(t, c)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := untilVerifiedAndResolved(t, c, st, g, id)
	refused := lastEntry(entries, "remove-first-"+types.RemoveFirstNotStarted)
	if refused == nil || !strings.Contains(refused.Result, "The cloud provider refused to remove machine i-n1 from pool train. The machine is still in the pool.") ||
		refused.Params["operation"] != id+"-a0" {
		t.Fatalf("no record ended with the delete not started%s", dump(entries))
	}
	if deletes, _ := g.sent(); deletes != 2 || deleteIntents(entries) != 2 || !auditHas(entries, "escalate", "escalating cloud-replace -> replace-again (attempt 1)") {
		t.Fatalf("deletes = %d, records = %d; want the refused one and the next attempt's%s", deletes, deleteIntents(entries), dump(entries))
	}
	if rec := inc.RemoveFirst; rec.Operation != id+"-a1" || rec.Outcome != types.RemoveFirstDeleteConfirmed {
		t.Fatalf("record %+v", rec)
	}
}

// The same pool: the delete is refused, but the machine no longer reads as
// in its pool. The record stays open: the next attempt sends no delete, and
// the incident goes to a person.
func TestGKEAutoscaledPoolRefusedDeleteOfAMachineNotRead(t *testing.T) {
	g := newGKEPool()
	g.refuse, g.unread = removefirst.ErrRefused, true
	c, st := gkeFixture(t, g)
	escalateToReplaceAgain(t, c)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if rec := inc.RemoveFirst; inc.State != types.StateNeedsHuman || !rec.Open() || rec.Operation != id+"-a0" || rec.Phase != cloud.RemoveFirstDeleting {
		t.Fatalf("state = %s, record %+v; want the record open%s", inc.State, inc.RemoveFirst, dump(entries))
	}
	if deletes, _ := g.sent(); deletes != 1 || deleteIntents(entries) != 1 || !auditHas(entries, "replace", "check the recorded outcome of remove-first operation "+id+"-a0 before another delete") {
		t.Fatalf("deletes = %d, records = %d; want the one%s", deletes, deleteIntents(entries), dump(entries))
	}
}

// The same pool: a new machine joins under the old name after the replacement
// resolved. Its Node has an identity of its own: its fault is its own, and
// opens an incident of its own.
func TestGKEAutoscaledPoolNewMachineUnderTheOldName(t *testing.T) {
	g := newGKEPool()
	c, st := gkeFixture(t, g)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	untilVerifiedAndResolved(t, c, st, g, id)
	g.set(func(g *gkePool) { g.newMachine = true })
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

// The same pool: once n1 is drained, a GKE operation runs on the pool, or the
// instance's group acts on the instance. The provider cannot exclude a repair
// of the node then, and says why. The replacement waits, however often it
// asks, without a failed step, an escalation or a person; once the pool is
// quiet, the machine is recorded and deleted once.
func TestGKEAutoscaledPoolWaitsWhileThePoolOrItsGroupActs(t *testing.T) {
	for _, tc := range []struct{ name, busy string }{
		{"a GKE operation on the pool", "node pool train has GKE operation operation-1 running (UPGRADE_NODES)"},
		{"its group acting on the instance", "node pool train: its instance group is acting on instance i-n1 (REFRESHING)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGKEPool()
			g.busyAfterDrain = tc.busy
			c, st := gkeFixture(t, g)
			id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
			inc, entries := waitAsking(t, c, st, id, 10)
			held := lastEntry(entries, "provider-recovery-unavailable")
			if deletes, _ := g.sent(); inc.State != types.StateEvaluating || held == nil || !strings.HasSuffix(held.Result, "cannot be excluded: "+tc.busy) || deletes != 0 || inc.RemoveFirst != nil {
				t.Fatalf("state = %s, deletes = %d, record %+v; want the replacement waiting%s", inc.State, deletes, inc.RemoveFirst, dump(entries))
			}
			g.set(func(g *gkePool) { g.busy = "" })
			askProviderAgain(c, id)
			_, entries = untilVerifiedAndResolved(t, c, st, g, id)
			if deletes, _ := g.sent(); deletes != 1 || deleteIntents(entries) != 1 || auditHas(entries, "escalate", "") || auditHas(entries, "replace", "FAILED") {
				t.Fatalf("deletes = %d, records = %d; want one of each, no step failed%s", deletes, deleteIntents(entries), dump(entries))
			}
		})
	}
}

// waitAsking runs passes passes, each asking the provider again.
func waitAsking(t *testing.T, c *Controller, st *sqlite.Store, id string, passes int) (*types.Incident, []*types.AuditEntry) {
	t.Helper()
	return reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		passes--
		askProviderAgain(c, id)
		return inc.State.Halted() || passes == 0
	})
}

// The same pool: the cluster autoscaler deletes n1's machine itself while the
// replacement waits, as it deletes a drained node it no longer needs, for
// one awaiting approval longer than its scale-down delay. The replacement
// waits while the group deletes it. Once the machine and its Node are gone,
// it waits on: nothing was recorded or deleted, and no incident replaced the
// machine. The janitor records the first read that finds no Node, and one a
// minute later ends the incident: the node was removed outside KubeNeuron.
func TestGKEAutoscaledPoolMachineTheAutoscalerDeletesWhileTheReplacementWaits(t *testing.T) {
	const deleting = "node pool train: its instance group is acting on instance i-n1 (DELETING)"
	ctx := context.Background()
	g := newGKEPool()
	g.busyAfterDrain = deleting
	c, st := gkeFixture(t, g)
	inGKEPool(t, st)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := waitAsking(t, c, st, id, 10)
	if inc.State != types.StateEvaluating || !auditHas(entries, "provider-recovery-unavailable", deleting) {
		t.Fatalf("state = %s; want the replacement waiting while the group deletes the machine%s", inc.State, dump(entries))
	}
	g.autoscalerRemoves(ctx)
	g.set(func(g *gkePool) { g.busy = "" })
	inc, entries = waitAsking(t, c, st, id, 30)
	held := lastEntry(entries, "provider-recovery-unavailable")
	if deletes, _ := g.sent(); inc.State != types.StateEvaluating || held == nil || held.Result != "live node identity unavailable" ||
		deletes != 0 || deleteIntents(entries) != 0 || auditHas(entries, "escalate", "") {
		t.Fatalf("state = %s, deletes = %d; want the replacement waiting on, nothing recorded or deleted%s", inc.State, deletes, dump(entries))
	}
	c.resolveIncidentsOnVanishedNodes(ctx)
	if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating {
		t.Fatalf("state = %s, want the incident waiting after the first read%s", inc.State, dump(trail(t, st, id)))
	}
	confirmNodeGoneAfter(t, 0)
	c.resolveIncidentsOnVanishedNodes(ctx)
	inc, entries = mustIncident(t, st, id), trail(t, st, id)
	end := lastEntry(entries, nodeRemovedOutsideAction)
	if deletes, _ := g.sent(); inc.State != types.StateSuperseded || end == nil || end.FromState != types.StateEvaluating || end.Result != removedOutsideInPool ||
		inc.RemediationSlotHeld || deletes != 0 || inc.RemoveFirst != nil {
		t.Fatalf("state = %s, deletes = %d; want SUPERSEDED with %q, nothing deleted%s", inc.State, deletes, removedOutsideInPool, dump(entries))
	}
	if n := notifications(c.notifier.(*recordingNotifier), id, notify.EventResolved, removedOutsideInPool); n != 1 {
		t.Fatalf("%d closing notifications, want one", n)
	}
}

// The same pool: the cluster autoscaler deletes n1's machine itself after
// the checks, and the provider finds it gone: a finished replacement, with
// nothing recorded. What the machine reports afterwards is taken as new, as
// with a provider that records nothing.
func TestGKEAutoscaledPoolMachineTheAutoscalerDeletedFirst(t *testing.T) {
	unrecordedRemovalSignals(t, func(t *testing.T) (*Controller, *sqlite.Store, *honestPool) {
		g := &gkePool{honestPool: newHonestPool(true, recordsBeforeDelete), held: make(chan struct{}), takenFirst: true}
		c, st := gkeFixture(t, g)
		t.Cleanup(func() {
			if deletes, _ := g.sent(); deletes != 0 {
				t.Errorf("deletes = %d, want none: the machine was gone", deletes)
			}
		})
		return c, st, g.honestPool
	})
}

// The same pool: the cluster autoscaler finishes deleting the machine itself
// after the record, and Compute Engine refuses the delete of a machine it no
// longer has. The read does not say the machine is deleted, as when the
// group of its pool cannot be read, so the record
// stays open, though the machine is gone: the failed step goes to a person,
// and an hour after the record the incident says the removal could not be
// confirmed.
func TestGKEAutoscaledPoolDeleteOfAMachineGoneMeanwhile(t *testing.T) {
	g := newGKEPool()
	g.goneMeanwhile, g.unread = true, true
	g.refuse = fmt.Errorf("%w: googleapi: Error 404: The resource was not found", removefirst.ErrRefused)
	c, st := gkeFixture(t, g)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if deletes, _ := g.sent(); inc.State != types.StateNeedsHuman || !inc.RemoveFirst.Open() || !g.machineGone() || deletes != 1 || deleteIntents(entries) != 1 {
		t.Fatalf("state = %s, record %+v, deletes = %d; want the record open with a person%s", inc.State, inc.RemoveFirst, deletes, dump(entries))
	}
	inc.RemoveFirst.PlannedAt = time.Now().Add(-removeFirstDeadline)
	if err := st.UpdateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	inc, entries = reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool { return !inc.RemoveFirst.Open() })
	if rec := inc.RemoveFirst; rec.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(rec.Reason, "The removal of machine i-n1 from pool train was started more than an hour ago, and KubeNeuron could not confirm that it completed.") {
		t.Fatalf("record %+v%s", rec, dump(entries))
	}
}

// plannedIntentPlatform is plannedPlatform whose provider also deletes with
// intent, as the GCP provider does on every pool.
type plannedIntentPlatform struct {
	*plannedPlatform
	intents int
}

func (p *plannedIntentPlatform) SupportsDeleteIntent() bool { return true }

func (p *plannedIntentPlatform) ReplacePinnedNodeWithIntent(context.Context, cloud.NodeIdentity, func(string, string, string) error) (string, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.intents++
	return "", errors.New("a fixed-size pool is replaced through its plan")
}

// GKE, a fixed-size node pool: the replacement goes through its plan as
// before. Nothing is deleted with intent, and nothing else is recorded.
func TestFixedSizeGKEPoolKeepsItsPlan(t *testing.T) {
	p := &plannedIntentPlatform{plannedPlatform: newPlannedPlatform()}
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	id := openOn(t, c, "n1")
	inc := waitSettled(t, c, st, id, planEnded)
	entries := trail(t, st, id)
	if rec := inc.RemoveFirst; rec.Version != 0 || rec.Outcome != types.RemoveFirstRestored || deleteIntents(entries) != 0 {
		t.Fatalf("record %+v%s", rec, dump(entries))
	}
	p.pmu.Lock()
	intents := p.intents
	p.pmu.Unlock()
	if deletes, resizes := p.calls(inc.RemoveFirst.Operation); deletes != 1 || resizes != 1 || intents != 0 {
		t.Fatalf("deletes = %d, resizes = %d, deletes with intent = %d", deletes, resizes, intents)
	}
}
