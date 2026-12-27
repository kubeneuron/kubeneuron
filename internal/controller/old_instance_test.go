// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// errDescribe is a cloud error with an instance ID and an account in it.
var errDescribe = errors.New("aws: describing i-0secret: UnauthorizedOperation for account 111122223333")

// readablePlatform is foundGonePlatform whose cloud also tells the state of
// the pinned instance itself.
type readablePlatform struct {
	*foundGonePlatform
	state addfirst.InstanceState
	err   error
	reads int
}

var _ platform.PinnedInstanceReader = (*readablePlatform)(nil)

func (p *readablePlatform) PinnedInstanceState(context.Context, cloud.Successor) (addfirst.InstanceState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return p.state, p.err
}

func (p *readablePlatform) set(state addfirst.InstanceState, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state, p.err = state, err
}

// oldMachine is one answer of the cloud about the old machine, and what the
// hand-over then says of it; "" when the replacement ends as done.
type oldMachine struct {
	name  string
	state addfirst.InstanceState
	err   error
	// waits: handed over only once removeFirstDeadline has passed.
	waits bool
	what  string
}

var oldMachines = []oldMachine{
	{"terminated", addfirst.Terminated, nil, false, ""},
	{"read only from the pool", addfirst.NotRead, nil, false, ""},
	{"pending", addfirst.Pending, nil, false, "but the machine is not terminated: the cloud provider shows it as pending."},
	{"running", addfirst.Running, nil, false, "but the machine is not terminated: the cloud provider shows it as running."},
	{"stopping", addfirst.Stopping, nil, false, "but the machine is not terminated: the cloud provider shows it as stopping."},
	{"stopped", addfirst.Stopped, nil, false, "but the machine is not terminated: the cloud provider shows it as stopped."},
	{"another state", addfirst.OtherState, nil, false, "but the cloud provider does not show the machine as terminated."},
	{"unreadable", addfirst.NotRead, errDescribe, true, "and KubeNeuron could not read from the cloud provider whether the machine is terminated."},
}

func (m oldMachine) handover(id string) string {
	return "Pool train no longer lists the old machine of node n1, " + m.what +
		" It may still be running and billed. The new node n9 was kept. Find the old machine with your cloud provider, and terminate it if nothing needs it. Then run " + settlementCommand(id)
}

// noCloudAnswer fails when the cloud's error or an instance ID from it is in
// the record or the trail.
func noCloudAnswer(t *testing.T, inc *types.Incident, entries []*types.AuditEntry) {
	t.Helper()
	text := inc.Successor.Reason + dump(entries)
	for _, secret := range []string{"i-0secret", "111122223333", "UnauthorizedOperation"} {
		if strings.Contains(text, secret) {
			t.Fatalf("the cloud's answer %q is in the incident%s", secret, text)
		}
	}
}

func overdueNow(t *testing.T) {
	t.Helper()
	removeFirstDeadline = 0
	t.Cleanup(func() { removeFirstDeadline = time.Hour })
}

// A replacement that deleted nothing, the pool no longer listing the old
// machine, ends as done only when the cloud shows that machine terminated.
// Otherwise an operator is told that it may still be running and billed.
func TestAddFirstDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for name, found := range map[string]addfirst.Finding{"unlisted": addfirst.GroupUnlisted, "terminate denied": addfirst.TerminateDenied} {
		for _, tc := range oldMachines {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				sp := newSuccessorPlatform()
				sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
				c, st, notifier := successorFixture(t, recoverymode.Automatic, sp, "")
				p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp, found: found}, state: tc.state, err: tc.err}
				c.platform = p
				registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
				registerSuccessorAgent(t, st, 8)
				id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
				if tc.waits {
					reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
						return inc.State == types.StateEvaluating && inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
					})
					passes(c, 3)
					if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating || !inc.Successor.Open() {
						t.Fatalf("state = %s, successor %+v; want it read again%s", inc.State, inc.Successor, dump(trail(t, st, id)))
					}
					overdueNow(t)
					afterRetryWait(c)
				}
				inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
				entries := trail(t, st, id)
				if tc.what == "" {
					if inc.Successor.Outcome != types.SuccessorReplaced || inc.State.Halted() {
						t.Fatalf("state = %s, successor %+v; want it replaced%s", inc.State, inc.Successor, dump(entries))
					}
					return
				}
				want := tc.handover(id)
				if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
					t.Fatalf("state = %s, successor %+v; want it with a person, saying %q%s", inc.State, s, want, dump(entries))
				}
				noCloudAnswer(t, inc, entries)
				if n := notifications(notifier, id, notify.EventNeedsHuman, want); n != 1 {
					t.Fatalf("%d notifications saying %q, want one", n, want)
				}
				if _, released, _, _, _ := sp.counts(); released != 0 {
					t.Fatalf("released=%d, want the successor kept", released)
				}
				printedSettlementReleasesTheNode(t, c, st, id)
			})
		}
	}
}

// An old machine that could not be read and is then found terminated ends the
// replacement as done, without an operator.
func TestAddFirstEndsOnceTheOldMachineIsReadTerminated(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp, found: addfirst.GroupUnlisted}, err: errDescribe}
	c.platform = p
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	registerSuccessorAgent(t, st, 8)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State == types.StateEvaluating && inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	p.set(addfirst.Terminated, nil)
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.Successor.Outcome != "" })
	if inc.Successor.Outcome != types.SuccessorReplaced || inc.State.Halted() {
		t.Fatalf("state = %s, successor %+v; want it replaced%s", inc.State, inc.Successor, dump(trail(t, st, id)))
	}
}

// A terminate the cloud accepted is not read again: the step ends as before.
func TestAddFirstDoesNotReadTheMachineItTerminated(t *testing.T) {
	sp := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: addfirst.Running}
	c.platform = p
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	registerSuccessorAgent(t, st, 8)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	inc := waitSettled(t, c, st, id, func(inc *types.Incident) bool { return inc.State.Halted() || inc.State == types.StateVerifying })
	if inc.Successor.Outcome != types.SuccessorReplaced || p.reads != 0 {
		t.Fatalf("successor %+v after %d reads; want it replaced without one%s", inc.Successor, p.reads, dump(trail(t, st, id)))
	}
}

// The node of the old machine was deleted by someone else, and its pool no
// longer lists the machine: the kept successor ends the replacement only when
// the cloud shows the machine terminated.
func TestKeptSuccessorDoesNotEndWhileTheOldMachineRemains(t *testing.T) {
	for _, tc := range oldMachines {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, st, sp, notifier, id := successorReadyAtReplace(t)
			c.platform = &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: tc.state, err: tc.err}
			sp.mu.Lock()
			sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
			sp.mu.Unlock()
			sp.removeOutside("n1", false)
			c.resolveIncidentsOnVanishedNodes(ctx)
			confirmNodeGoneAfter(t, 0)
			c.sweepSuccessors(ctx)
			if tc.waits {
				if inc := mustIncident(t, st, id); inc.State != types.StateAwaitingApproval || !inc.Successor.Open() {
					t.Fatalf("state = %s, successor %+v; want the incident waiting%s", inc.State, inc.Successor, dump(trail(t, st, id)))
				}
				overdueNow(t)
				c.sweepSuccessors(ctx)
			}
			inc, entries := mustIncident(t, st, id), trail(t, st, id)
			if tc.what == "" {
				if inc.State != types.StateSuperseded || inc.Successor.Outcome != types.SuccessorReplaced {
					t.Fatalf("state = %s, successor %+v; want it closed, its successor kept%s", inc.State, inc.Successor, dump(entries))
				}
				return
			}
			want := tc.handover(id)
			if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
				t.Fatalf("state = %s, successor %+v; want it with a person, saying %q%s", inc.State, s, want, dump(entries))
			}
			noCloudAnswer(t, inc, entries)
			if n := notifications(notifier, id, notify.EventNeedsHuman, want); n != 1 {
				t.Fatalf("%d notifications saying %q, want one", n, want)
			}
			printedSettlementReleasesTheNode(t, c, st, id)
		})
	}
}

// A release refused because the pool no longer lists the old machine says
// that the machine was deleted only when the cloud shows it terminated.
func TestReleaseSaysWhatTheCloudShowsOfTheOldMachine(t *testing.T) {
	for _, tc := range oldMachines {
		t.Run(tc.name, func(t *testing.T) {
			sp := newSuccessorPlatform()
			sp.releaseErr = fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, addfirst.ErrOldInstanceGone)
			c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
			p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp}, state: tc.state, err: tc.err}
			c.platform = p
			id := openOn(t, c, "n1")
			inc := mustIncident(t, st, id)
			inc.CloudIdentity = &cloud.NodeIdentity{InstanceID: "i-old"}
			rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: successorOperation(inc), Instance: "i-old", Pool: "train",
				Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}}
			rec.Node = successorNodeName
			if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
				t.Fatal(err)
			}
			if err := c.releaseSuccessor(t.Context(), inc, "cancelled"); err != nil {
				t.Fatal(err)
			}
			got, entries := mustIncident(t, st, id), trail(t, st, id)
			want := tc.handover(id)
			if tc.what == "" {
				want = oldMachineGoneHandover(got).message()
			}
			if got.Successor.Outcome != types.SuccessorHandedOver || got.Successor.Reason != want {
				t.Fatalf("successor = %+v, want it handed over with %q", got.Successor, want)
			}
			noCloudAnswer(t, got, entries)
			if _, released, _, _, _ := sp.counts(); released != 0 {
				t.Fatalf("released=%d, want the successor kept", released)
			}
			if p.reads != 1 {
				t.Fatalf("the old machine was read %d times, want once", p.reads)
			}
		})
	}
}

// A repeat of the delete that finds the pool no longer listing the old machine
// deletes nothing, and does not end the replacement while that machine runs.
func TestAddFirstRepeatDoesNotEndWhileTheOldMachineRuns(t *testing.T) {
	sp := newSuccessorPlatform()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Untouched, nil }
	c, st, _ := successorFixture(t, recoverymode.Automatic, sp, "")
	p := &readablePlatform{foundGonePlatform: &foundGonePlatform{successorPlatform: sp, found: addfirst.GroupUnlisted}, err: errDescribe}
	c.platform = p
	registerOldNode(t, st, 8, types.AcceleratorVendorNVIDIA)
	registerSuccessorAgent(t, st, 8)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	reconcileUntil(t, c, st, id, func(inc *types.Incident, _ []*types.AuditEntry) bool {
		return inc.State == types.StateEvaluating && inc.Successor != nil && inc.Successor.DeleteIntentAt != nil
	})
	p.set(addfirst.Running, nil)
	before := intents(trail(t, st, id))
	untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
	c.sweepSuccessors(t.Context())
	inc, entries := mustIncident(t, st, id), trail(t, st, id)
	if n := intents(entries); n != before+1 || !inc.Successor.Open() {
		t.Fatalf("%d recorded deletes after %d, successor %+v; want one repeat and the replacement open%s", n, before, inc.Successor, dump(entries))
	}
	sp.mu.Lock()
	sp.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
	sp.mu.Unlock()
	inc = waitSettled(t, c, st, id, func(inc *types.Incident) bool { return !inc.Successor.Open() })
	want := oldMachine{what: "but the machine is not terminated: the cloud provider shows it as running."}.handover(id)
	if s := inc.Successor; inc.State != types.StateNeedsHuman || s.Outcome != types.SuccessorHandedOver || s.Reason != want {
		t.Fatalf("state = %s, successor %+v; want it with a person, saying %q%s", inc.State, s, want, dump(trail(t, st, id)))
	}
}
