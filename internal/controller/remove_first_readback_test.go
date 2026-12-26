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
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// readbackPlatform deletes the pinned machine through a recorded intent,
// as the AWS provider does, and reads it back as state says.
type readbackPlatform struct {
	*plannedPlatform

	rmu          sync.Mutex
	state        removefirst.Observation
	readErr      error
	reads        int
	sent         int
	poolFromNode bool
}

func (p *readbackPlatform) PlanRemoveFirst(context.Context, cloud.NodeIdentity, string) (cloud.RemoveFirstPlan, error) {
	return cloud.RemoveFirstPlan{}, cloud.ErrRemoveFirstUnplanned
}

func (p *readbackPlatform) SupportsDeleteIntent() bool { return true }

func (p *readbackPlatform) ReplacePinnedNodeWithIntent(_ context.Context, pin cloud.NodeIdentity, record func(string, string, string) error) (string, error) {
	pool := "gpu"
	if p.poolFromNode {
		pool = ""
	}
	if err := record(pool, pin.InstanceID, ""); err != nil {
		return "", err
	}
	p.rmu.Lock()
	defer p.rmu.Unlock()
	p.sent++
	return "", nil
}

func (p *readbackPlatform) ObservePinnedDelete(context.Context, cloud.NodeIdentity, string, string) (removefirst.Observation, error) {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	p.reads++
	return p.state, p.readErr
}

func (p *readbackPlatform) set(state removefirst.Observation) {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	p.state = state
}

func (p *readbackPlatform) counts() (reads, sent int) {
	p.rmu.Lock()
	defer p.rmu.Unlock()
	return p.reads, p.sent
}

func readbackFixture(t *testing.T, state removefirst.Observation) (*Controller, *sqlite.Store, *readbackPlatform, string) {
	t.Helper()
	p := &readbackPlatform{plannedPlatform: newPlannedPlatform(), state: state}
	c, st := plannedFixture(t, p.plannedPlatform)
	c.platform = p
	c.successorPoll = time.Millisecond
	return c, st, p, openOn(t, c, "n1")
}

func confirmedRows(t *testing.T, st *sqlite.Store, id string) int {
	t.Helper()
	trail, err := st.AuditTrail(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range trail {
		if e.Action == "remove-first-"+types.RemoveFirstDeleteConfirmed {
			n++
		}
	}
	return n
}

// A replace step whose delete was sent holds while the cloud still lists
// the machine, and completes once it reports the machine deleted.
func TestARemoveFirstReplaceWaitsUntilTheCloudReportsTheMachineDeleted(t *testing.T) {
	for _, present := range []removefirst.Observation{removefirst.SameMachine, removefirst.Listed, removefirst.Deleting, removefirst.IdentityChanged, removefirst.Unknown} {
		t.Run(string(present)+"-then-deleted", func(t *testing.T) {
			c, st, p, id := readbackFixture(t, present)
			type outcome struct {
				res *types.ActionResult
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				res, err := c.recycleNodeStep(t.Context(), mustIncident(t, st, id), true)
				done <- outcome{res, err}
			}()
			deadline := time.Now().Add(10 * time.Second)
			for reads, _ := p.counts(); reads < 5; reads, _ = p.counts() {
				if time.Now().After(deadline) {
					t.Fatalf("the step read the machine %d times", reads)
				}
				select {
				case o := <-done:
					t.Fatalf("the step ended while the machine read %q: %+v, %v", present, o.res, o.err)
				case <-time.After(time.Millisecond):
				}
			}
			select {
			case o := <-done:
				t.Fatalf("the step ended while the machine read %q: %+v, %v", present, o.res, o.err)
			default:
			}
			if got := mustIncident(t, st, id); !got.RemoveFirst.Open() || got.RemoveFirst.Phase != cloud.RemoveFirstDeleting || confirmedRows(t, st, id) != 0 {
				t.Fatalf("record=%+v confirmed=%d before the machine was read deleted", got.RemoveFirst, confirmedRows(t, st, id))
			}
			p.set(removefirst.Deleted)
			var o outcome
			select {
			case o = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the step did not end once the machine read deleted")
			}
			if o.err != nil || o.res == nil {
				t.Fatalf("res=%+v err=%v", o.res, o.err)
			}
			got := mustIncident(t, st, id)
			if got.RemoveFirst.Open() || got.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed || confirmedRows(t, st, id) != 1 {
				t.Fatalf("record=%+v confirmed=%d", got.RemoveFirst, confirmedRows(t, st, id))
			}
			if _, sent := p.counts(); sent != 1 {
				t.Fatalf("deletes sent = %d, want 1", sent)
			}
		})
	}
}

// A machine read deleted at the first read ends the step at once.
func TestARemoveFirstReplaceOfAMachineReadDeletedCompletes(t *testing.T) {
	c, st, p, id := readbackFixture(t, removefirst.Deleted)
	res, err := c.recycleNodeStep(t.Context(), mustIncident(t, st, id), true)
	if err != nil || res == nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := mustIncident(t, st, id); got.RemoveFirst.Outcome != types.RemoveFirstDeleteConfirmed || confirmedRows(t, st, id) != 1 {
		t.Fatalf("record=%+v", got.RemoveFirst)
	}
	if reads, sent := p.counts(); reads != 1 || sent != 1 {
		t.Fatalf("reads=%d sent=%d", reads, sent)
	}
}

// A machine the cloud never reports deleted fails the step at its deadline
// with what was last read. The delete is not confirmed, and the record
// stays open for the reconcile pass.
func TestARemoveFirstReplaceOfAMachineNeverReadDeletedFailsWithTheReason(t *testing.T) {
	for _, tc := range []struct {
		state   removefirst.Observation
		readErr error
		want    string
	}{
		{removefirst.SameMachine, nil, "KubeNeuron sent the delete, and the cloud still listed the machine when the step timed out"},
		{removefirst.Listed, nil, "KubeNeuron sent the delete, and the cloud still listed the machine when the step timed out"},
		{removefirst.Deleting, nil, "KubeNeuron sent the delete, and the cloud was still deleting the machine when the step timed out"},
		{removefirst.IdentityChanged, nil, "KubeNeuron sent the delete, and when the step timed out the cloud listed a machine by that name that KubeNeuron could not confirm as the original one"},
		{removefirst.Unknown, nil, "KubeNeuron sent the delete, and could not read whether the machine was deleted before the step timed out"},
		{removefirst.Deleted, errors.New("read failed"), "KubeNeuron sent the delete, and could not read whether the machine was deleted before the step timed out"},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			c, st, p, id := readbackFixture(t, tc.state)
			p.readErr = tc.readErr
			inc := mustIncident(t, st, id)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			res, err := c.recycleNodeStep(ctx, inc, true)
			want := "platform.replace_node: machine " + inc.CloudIdentity.InstanceID + " in pool gpu: " + tc.want
			if res != nil || err == nil || err.Error() != want {
				t.Fatalf("res=%+v err=%v\nwant %s", res, err, want)
			}
			// The channels and the handover carry the reason, not "the step
			// returned an error".
			if got := errorKind(err); got != tc.want || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("errorKind = %q, deadline = %v", got, errors.Is(err, context.DeadlineExceeded))
			}
			got := mustIncident(t, st, id)
			if !got.RemoveFirst.Open() || got.RemoveFirst.Phase != cloud.RemoveFirstDeleting || confirmedRows(t, st, id) != 0 {
				t.Fatalf("record=%+v confirmed=%d", got.RemoveFirst, confirmedRows(t, st, id))
			}
			if reads, sent := p.counts(); reads < 2 || sent != 1 {
				t.Fatalf("reads=%d sent=%d", reads, sent)
			}
		})
	}
}

// A wait cut short by a stopping controller is not reported as a timeout.
func TestARemoveFirstReplaceWaitStoppedByTheControllerSaysSo(t *testing.T) {
	c, st, _, id := readbackFixture(t, removefirst.Listed)
	ctx, cancel := context.WithCancel(t.Context())
	c.successorPoll = time.Hour
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := c.recycleNodeStep(ctx, mustIncident(t, st, id), true)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}

// Azure also checks the pool after the confirmed removal.
type settledAzureReadback struct {
	*readbackPlatform
	settles int
}

func (p *settledAzureReadback) SettlePinnedPool(context.Context, string, string, string, removefirst.Grow) (removefirst.SettleResult, error) {
	p.settles++
	return removefirst.SettleResult{Confirmed: true, Size: 2, Before: 2}, nil
}

// AWS supplies no pool to the delete callback. The controller reads it from
// the pinned node's labels. Azure supplies the pool with the machine.
func TestAPoolHeldAfterTheCordonRefusesTheDeleteIntent(t *testing.T) {
	for _, provider := range []string{"aws", "azure"} {
		t.Run(provider, func(t *testing.T) {
			ctx := t.Context()
			c, st, p, id := readbackFixture(t, removefirst.Deleted)
			next := mustIncident(t, st, id)
			held := mustIncident(t, st, openOn(t, c, "n3"))
			var azure *settledAzureReadback
			if provider == "aws" {
				p.poolFromNode = true
				p.labels = map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}
			} else {
				p.labels = map[string]string{"kubernetes.azure.com/agentpool": "gpu"}
				azure = &settledAzureReadback{readbackPlatform: p}
				c.platform = azure
			}
			for _, inc := range []*types.Incident{next, held} {
				inc.CloudIdentity.ProviderID = provider + ":///zone/" + inc.CloudIdentity.InstanceID
				inc.State = types.StateExecuting
				if err := st.UpdateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.appendAudit(ctx, next, "system", "cordon", auditStepStartResult("platform.cordon")); err != nil {
				t.Fatal(err)
			}
			if err := p.CordonForOwner(ctx, next.Target.Node, next.ID, "replacement"); err != nil {
				t.Fatal(err)
			}
			if err := c.claimDeleteIntent(ctx, held, *held.CloudIdentity, "gpu", held.CloudIdentity.InstanceID, ""); err != nil {
				t.Fatal(err)
			}
			if err := c.parkRemoveFirst(ctx, held, "machine removal unconfirmed"); err != nil {
				t.Fatal(err)
			}
			if rec := mustIncident(t, st, held.ID).RemoveFirst; rec == nil || rec.Version != 1 || rec.Outcome != types.RemoveFirstNeedsOperator {
				t.Fatalf("want version 1 delete left for an operator, got %+v", rec)
			}
			if hold, notice := c.removeFirstHold(ctx, next, &playbook.Step{Action: "platform.replace_node"}, nil); hold != "" || notice != "" {
				t.Fatalf("unexpected hold after cordon: %q, %q", hold, notice)
			}
			_, err := c.recycleNodeStep(ctx, next, true)
			want := "node pool gpu waits for an operator after incident " + held.ID + " (operation " + held.RemoveFirst.Operation + "): " +
				"check the pool's size, set it back if it is short, and run " + settlementCommand(held.ID) + "; this repair is refused until then"
			if !errors.Is(err, errPoolHeldForOperator) || failedStepResult(err) != want || err.Error() != "platform.replace_node: "+want {
				t.Fatalf("want refusal naming the unsettled incident and command, got %v (audit %q)", err, failedStepResult(err))
			}
			requireDeleteRefusalText(t, c, next, err, want)
			if reads, sent := p.counts(); reads+sent != 0 || mustIncident(t, st, id).RemoveFirst != nil || auditHas(trail(t, st, id), deleteIntentAction, "") {
				t.Fatalf("refused intent: %d reads, %d deletes%s", reads, sent, dump(trail(t, st, id)))
			}
			if azure != nil && azure.settles != 0 {
				t.Fatalf("before settlement: %d Azure pool checks, want 0", azure.settles)
			}
			if _, _, err := c.ResolveSettledCloudOperation(ctx, held.ID, "operator", "checked the pool", 0, "settle"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.recycleNodeStep(ctx, next, true); err != nil {
				t.Fatal(err)
			}
			if azure != nil && azure.settles != 1 {
				t.Fatalf("after settlement: %d Azure pool checks, want 1", azure.settles)
			}
			if reads, sent := p.counts(); reads != 1 || sent != 1 {
				t.Fatalf("after settlement: %d reads, %d deletes, want one of each", reads, sent)
			}
		})
	}
}

func TestAWSDeleteWithoutAKnownPoolIsNotSent(t *testing.T) {
	c, st, p, id := readbackFixture(t, removefirst.Deleted)
	p.poolFromNode = true
	p.labels = nil
	_, err := c.recycleNodeStep(t.Context(), mustIncident(t, st, id), true)
	const want = "the node pool could not be identified, so KubeNeuron did not send the delete. Check the node's pool membership and pool label before trying another replacement"
	if err == nil || err.Error() != "platform.replace_node: "+want || failedStepResult(err) != want {
		t.Fatalf("want refusal for unknown pool, got %v (audit %q)", err, failedStepResult(err))
	}
	requireDeleteRefusalText(t, c, mustIncident(t, st, id), err, want)
	if reads, sent := p.counts(); reads+sent != 0 || mustIncident(t, st, id).RemoveFirst != nil || auditHas(trail(t, st, id), deleteIntentAction, "") {
		t.Fatalf("unnamed pool: %d reads, %d deletes%s", reads, sent, dump(trail(t, st, id)))
	}
}

// Both an escalation and the last handover carry the controller's refusal.
// Neither includes a diagnostic a provider wrapped around it.
func requireDeleteRefusalText(t *testing.T, c *Controller, inc *types.Incident, err error, want string) {
	t.Helper()
	wrapped := fmt.Errorf("diagnostic from provider: %w", err)
	reason := errorFailure("step replace failed", wrapped, "")
	if got := reason.said; got != "step replace failed: "+want {
		t.Fatalf("channel refusal = %q", got)
	}
	h := c.ladderEnd(t.Context(), inc, reason, handover{What: "No next playbook.", Command: resolveCommand(inc.ID)})
	if h.What != "No next playbook. The replacement was refused because "+want+"." || h.Command != resolveCommand(inc.ID) {
		t.Fatalf("handover = %q", h.message())
	}
}
