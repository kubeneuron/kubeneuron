// SPDX-License-Identifier: Apache-2.0

package controller

// Removing the checkpoint requests of finished incidents (checkpoint_clear.go).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func stampOf(name, incident string) platform.StampedWorkload {
	return platform.StampedWorkload{Namespace: "training", Name: name, UID: "uid-" + name, IncidentID: incident}
}

func setIncidentState(t *testing.T, c *Controller, id string, state types.IncidentState) {
	t.Helper()
	inc, err := c.store.GetIncident(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	inc.State = state
	if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

func assertStamps(t *testing.T, plat *checkpointPlatform, want ...platform.StampedWorkload) {
	t.Helper()
	if got := plat.stamps(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("requests on workloads = %v, want %v", got, want)
	}
}

func assertNotCleared(t *testing.T, plat *checkpointPlatform) {
	t.Helper()
	for _, call := range plat.Calls() {
		if strings.HasPrefix(call, "clear ") {
			t.Fatalf("removal %q, want none", call)
		}
	}
}

// Every way an incident ends, or goes to a person, takes its request off the
// workloads. This process knows neither request: both are found by reading the
// cluster, as after a restart or a change of leader.
func TestCheckpointRequestGoesWhenTheIncidentStops(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateResolved, types.StateExpired, types.StateSuperseded, types.StateNeedsHuman,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			plat.stamp(stampOf("peer", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, state)
			if !c.clearCheckpointRequests(t.Context()) {
				t.Fatal("the pass did not see every request")
			}
			assertStamps(t, plat)
		})
	}
}

// A step that is tried again relies on the deadline its request left on the
// workload, so the request stays while the incident goes on, whatever state
// it passes through between two attempts and however old the deadline is.
func TestCheckpointRequestStaysWhileTheIncidentGoesOn(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, clock := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, state)
			for range 3 {
				if !c.clearCheckpointRequests(t.Context()) {
					t.Fatal("the pass did not see every request")
				}
				clock.Advance(2 * time.Hour)
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			assertNotCleared(t, plat)
		})
	}
}

// That an incident goes on is no proof that it ended. If it is gone from the
// store later, as with a new database, its request is one of an incident this
// store does not know.
func TestCheckpointRequestOfAnIncidentNeverSeenClosedStays(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateExecuting)
	c.clearCheckpointRequests(t.Context())
	c.store = &forgetfulStore{Store: c.store}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	assertNotCleared(t, plat)
}

// An installation that does not use the feature has its workloads not read.
func TestNoCheckpointRemovalWhileCoordinationIsOff(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	switchCoordination(c, false)
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	if !c.clearCheckpointRequests(t.Context()) {
		t.Fatal("a feature that is off kept store retention waiting")
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}

// The value names whatever incident the writer put there. One this store does
// not know, and one that only simulates, are left alone.
func TestCheckpointRequestOfAnotherOwnerStays(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	simulated := &types.Incident{
		ID: "inc-sim", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateResolved,
		DryRun: true, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.store.CreateIncident(t.Context(), simulated); err != nil {
		t.Fatal(err)
	}
	plat.stamp(stampOf("a", "inc-other-installation"))
	plat.stamp(stampOf("b", "inc-sim"))
	if !c.clearCheckpointRequests(t.Context()) {
		t.Fatal("the pass did not see every request")
	}
	assertStamps(t, plat, stampOf("a", "inc-other-installation"), stampOf("b", "inc-sim"))
	assertNotCleared(t, plat)
}

// An incident can close while its step still waits. The request goes then, not
// when the wait is over, and a request sent in between two full reads is found
// without another one.
func TestCheckpointRequestGoesDuringTheWait(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.workloads = []platform.Workload{optedIn("train", true)}
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	if !c.clearCheckpointRequests(t.Context()) {
		t.Fatal("the pass did not see every request")
	}
	plat.observe = func(w platform.Workload, pass int) checkpoint.Observation {
		if pass == 1 {
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
			c.clearCheckpointRequests(t.Context())
			assertStamps(t, plat)
		}
		clock.Advance(time.Hour)
		return checkpoint.Observation{Found: true, UID: w.UID, Annotations: w.Annotations}
	}
	step := &disruptivePlaybook().Steps[0]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	c.coordinateCheckpoint(ctx, inc, step, "drain", nil)
	if plat.observes["train"] == 0 {
		t.Fatal("the step did not wait")
	}
	if n := strings.Count(strings.Join(plat.Calls(), "\n"), "list requests"); n != 1 {
		t.Fatalf("read every workload %d times, want once", n)
	}
}

// The API server may apply a write whose answer is lost.
func TestCheckpointRequestWithALostAnswerGoes(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	c.clearCheckpointRequests(t.Context())
	plat.request = func(w platform.Workload, req checkpoint.Request, _ int) (checkpoint.Request, error) {
		plat.stamp(stampOf(w.Name, req.IncidentID))
		return checkpoint.Request{}, context.DeadlineExceeded
	}
	_, outcome := c.requestCheckpoint(t.Context(), plat, enabledPolicy(), inc, "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID})
	if outcome != checkpoint.OutcomeUnreachable {
		t.Fatalf("outcome = %q", outcome)
	}
	setIncidentState(t, c, inc.ID, types.StateResolved)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// A failed removal blocks nothing, is logged once, and is tried again, also
// when retention removes the incident in between.
func TestFailedCheckpointRequestRemovalIsRetried(t *testing.T) {
	for name, failure := range map[string]error{
		"conflict":  fmt.Errorf("%w: training/train", platform.ErrCheckpointConflict),
		"forbidden": errors.New("pods is forbidden"),
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.clear = func(s platform.StampedWorkload, attempt int) error {
				if s.Name == "train" && attempt < 3 {
					return failure
				}
				return nil
			}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			var logs bytes.Buffer
			c.log = slog.New(slog.NewTextHandler(&logs, nil))
			plat.stamp(stampOf("other", fixtureIncidentID))
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)

			if !c.clearCheckpointRequests(t.Context()) {
				t.Fatal("a failed removal kept store retention waiting")
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			c.store = &forgetfulStore{Store: c.store}
			c.clearCheckpointRequests(t.Context())
			c.clearCheckpointRequests(t.Context())
			assertStamps(t, plat)
			if n := strings.Count(logs.String(), "could not remove a request"); n != 1 {
				t.Fatalf("logged the failure %d times, want once:\n%s", n, logs.String())
			}
			c.clearCheckpointRequests(t.Context())
			if n := plat.clears[stampOf("train", fixtureIncidentID)]; n != 3 {
				t.Fatalf("%d removals, want no more after the one that worked", n)
			}
		})
	}
}

// The full read that finds a request again does not undo what is known of it:
// its incident was closed, and may be past retention by now.
func TestAnotherListKeepsWhatIsKnownOfACheckpointRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.clear = func(_ platform.StampedWorkload, attempt int) error {
		if attempt == 1 {
			return errors.New("pods is forbidden")
		}
		return nil
	}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	c.store = &forgetfulStore{Store: c.store}
	clock.Advance(checkpointListEvery)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// forgetfulStore is a store whose retention removed every incident.
type forgetfulStore struct{ store.Store }

func (*forgetfulStore) ListIncidents(context.Context, store.IncidentFilter) ([]*types.Incident, error) {
	return nil, nil
}

func (*forgetfulStore) GetIncident(context.Context, string) (*types.Incident, error) {
	return nil, store.ErrNotFound
}

// staleStore lists an incident as it was before somebody resumed it, or fails.
type staleStore struct {
	store.Store
	listed  types.IncidentState
	listErr error
	getErr  error
	// trailErr fails the reads of the audit trail.
	trailErr error
}

func (s *staleStore) AuditTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if s.trailErr != nil {
		return nil, s.trailErr
	}
	return s.Store.AuditTrail(ctx, id)
}

func (s *staleStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	rows, err := s.Store.ListIncidents(ctx, f)
	for _, inc := range rows {
		inc.State = s.listed
	}
	return rows, err
}

func (s *staleStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.Store.GetIncident(ctx, id)
}

// The removal decides on the incident as it is at that moment, not as the pass
// listed it: a resumed incident may have asked again since.
func TestResumedIncidentKeepsItsCheckpointRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateExecuting)
	c.store = &staleStore{Store: c.store, listed: types.StateNeedsHuman}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	assertNotCleared(t, plat)
}

// A store that does not answer says nothing about an incident.
func TestCheckpointRequestStaysWhenTheIncidentCannotBeRead(t *testing.T) {
	for name, broken := range map[string]*staleStore{
		"list": {listErr: errors.New("store is down")},
		"get":  {listed: types.StateResolved, getErr: errors.New("store is down")},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
			working := c.store
			broken.Store = working
			c.store = broken
			if seen := c.clearCheckpointRequests(t.Context()); seen != (broken.listErr == nil) {
				t.Fatalf("seen = %v", seen)
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			c.store = working
			c.clearCheckpointRequests(t.Context())
			assertStamps(t, plat)
		})
	}
}

// Store retention waits until the requests were read once: it could otherwise
// remove the incident that says a request may go.
func TestFirstJanitorPassWaitsForTheCheckpointRequests(t *testing.T) {
	plat := &checkpointPlatform{stampErr: errors.New("apiserver unavailable")}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.reconcileEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.runJanitors(ctx) }()
	defer func() { cancel(); <-done }()

	select {
	case <-c.FirstJanitorPass():
		t.Fatal("FirstJanitorPass closed after passes that could not list the requests")
	case <-time.After(100 * time.Millisecond):
	}
	plat.mu.Lock()
	plat.stampErr = nil
	plat.mu.Unlock()
	select {
	case <-c.FirstJanitorPass():
	case <-time.After(10 * time.Second):
		t.Fatal("FirstJanitorPass did not close after a pass that listed the requests")
	}
	assertStamps(t, plat)
}

// The full read is repeated: another process may have written a request that
// this one never knew of.
func TestCheckpointRequestsAreListedAgain(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointRequests(t.Context())
	plat.stamp(stampOf("train", fixtureIncidentID))
	clock.Advance(checkpointListEvery - time.Second)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	clock.Advance(time.Second)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// A step that waits on the live request of another incident keeps it on the
// workload until it is done, although that incident closed.
func TestAwaitedCheckpointRequestStaysUntilTheWaitEnds(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	if err := c.store.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-first", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateResolved,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	first := stampOf("train", "inc-first")
	plat.stamp(first)
	live := checkpoint.Request{IncidentID: "inc-first", RequestedAt: clock.Now(), DeadlineAt: clock.Now().Add(time.Minute)}
	plat.request = refuseLikeAdapter(live.Annotations())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tr, outcome := c.requestCheckpoint(ctx, plat, enabledPolicy(), inc, "n1", optedIn("train", true),
		checkpoint.Request{IncidentID: inc.ID, RequestedAt: clock.Now(), DeadlineAt: clock.Now().Add(time.Hour)})
	if outcome != "" || !tr.foreign {
		t.Fatalf("tracked %+v, outcome %q; want the other incident's request honored", tr, outcome)
	}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, first)

	cancel()
	for deadline := time.Now().Add(10 * time.Second); c.checkpointRequests.isAwaited(first); {
		if time.Now().After(deadline) {
			t.Fatal("the request is still awaited after the step ended")
		}
		time.Sleep(time.Millisecond)
	}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// While a request is being written nothing is removed, and the pass does not
// wait for it. That is no failure to report.
func TestCheckpointRemovalDoesNotWaitForAWrite(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.checkpointRequests.stamping.RLock()
	c.clearCheckpointRequests(t.Context())
	assertNotCleared(t, plat)
	if logs.Len() != 0 {
		t.Fatalf("logged: %s", logs.String())
	}
	c.checkpointRequests.stamping.RUnlock()
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// Every removal has its own short deadline.
func TestCheckpointRemovalIsBounded(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	checked := map[string]bool{}
	plat.seen = func(ctx context.Context, call string) {
		limit := checkpointClearBudget
		if strings.HasPrefix(call, "clear ") {
			limit = checkpointClearTimeout
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > limit {
			t.Errorf("%s: deadline %v, want one within %v", call, deadline, limit)
		}
		checked[strings.Fields(call)[0]] = true
	}
	c.clearCheckpointRequests(t.Context())
	if !checked["list"] || !checked["clear"] {
		t.Fatalf("calls seen: %v", checked)
	}
}

// A person who takes over a cloud interruption does not stop the cloud: the
// request stands until the deadline. A notice that is over takes it off.
func TestCloudInterruptionKeepsItsRequestUntilTheDeadline(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	inc := &types.Incident{
		ID: "inc-cloud", Target: types.Target{Node: "n2"}, Class: types.ClassCloudInterruption, State: types.StateVerifying,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.store.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	c.recordWarning(t.Context(), inc, interruptionNotice{}, clock.Now(), clock.Now().Add(time.Minute), 1, "asked")
	stamp := stampOf("train", inc.ID)
	plat.stamp(stamp)

	setIncidentState(t, c, inc.ID, types.StateNeedsHuman)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stamp)
	// A deadline that cannot be read is not one that has passed.
	working := c.store
	c.store = &staleStore{Store: working, listed: types.StateNeedsHuman, trailErr: errors.New("store is down")}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stamp)
	c.store = working
	setIncidentState(t, c, inc.ID, types.StateResolved)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)

	plat.stamp(stamp)
	c.checkpointRequests.note(stamp)
	setIncidentState(t, c, inc.ID, types.StateNeedsHuman)
	clock.Advance(time.Minute)
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat)
}

// A step that ended while it waited for a removal writes nothing any more.
func TestNoCheckpointRequestFromAnEndedStep(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.stampCheckpoint(ctx, plat, enabledPolicy(), "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stampCheckpoint() error = %v", err)
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}

// A step pinned to the configuration of before the switch-off writes nothing.
func TestNoCheckpointRequestAfterTheSwitchOff(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	pinned := c.pinRuntimeConfig(t.Context())
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint.Enabled = false })
	_, outcome := c.requestCheckpoint(pinned, plat, enabledPolicy(), inc, "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID})
	if outcome != checkpoint.OutcomeSkipped {
		t.Fatalf("outcome = %q, want skipped", outcome)
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}
