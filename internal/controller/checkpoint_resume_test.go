// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// startedAt is what the clock of checkpointFixture starts with.
var startedAt = time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)

// switchedOff is cleanupFixture with its clock.
func switchedOff(t *testing.T, plat *checkpointPlatform) (*Controller, *types.Incident, *fake.Clientset, *fakeClock) {
	t.Helper()
	c, inc, kube := cleanupFixture(t, plat, firstSwitchOff)
	clock := &fakeClock{now: startedAt}
	c.checkpointNow = clock.Now
	setIncidentState(t, c, inc.ID, types.StateExecuting)
	return c, inc, kube, clock
}

func openAnother(t *testing.T, c *Controller, id string, change func(*types.Incident)) {
	t.Helper()
	inc := &types.Incident{
		ID: id, Target: types.Target{Node: "node-of-" + id}, Class: types.ClassECCDBE, State: types.StateExecuting,
		OpenedAt: startedAt, UpdatedAt: startedAt, StateChangedAt: startedAt,
	}
	if change != nil {
		change(inc)
	}
	if err := c.store.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

func drainWait(t *testing.T, c *Controller, inc *types.Incident) map[checkpoint.Outcome]int {
	t.Helper()
	s, err := c.coordinateCheckpoint(t.Context(), inc, &disruptivePlaybook().Steps[1], "drain", nil)
	if err != nil {
		t.Fatal(err)
	}
	return s.counts
}

func assertOutcomes(t *testing.T, got, want map[checkpoint.Outcome]int) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("outcomes = %v, want %v", got, want)
	}
}

func checkpointRows(t *testing.T, c *Controller, id string) string {
	t.Helper()
	trail, err := c.store.AuditTrail(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, e := range trail {
		if strings.HasPrefix(e.Result, "checkpoint: ") {
			rows = append(rows, e.Result)
		}
	}
	return strings.Join(rows, "\n")
}

func assertNothingWritten(t *testing.T, plat *checkpointPlatform) {
	t.Helper()
	for _, call := range plat.Calls() {
		if !strings.HasPrefix(call, "list ") && !strings.HasPrefix(call, "observe ") {
			t.Fatalf("calls = %v, want only reads", plat.Calls())
		}
	}
}

// A workload that was asked keeps its time after the switch-off. The request
// goes when nobody will act on it or when its time is up, the report follows at
// once, and a restart in between changes nothing.
func TestSwitchOffLeavesARequestItsTime(t *testing.T) {
	state := func(s types.IncidentState) func(*testing.T, *Controller, *fakeClock) {
		return func(t *testing.T, c *Controller, _ *fakeClock) { setIncidentState(t, c, fixtureIncidentID, s) }
	}
	for name, end := range map[string]func(*testing.T, *Controller, *fakeClock){
		"resolved":           state(types.StateResolved),
		"expired":            state(types.StateExpired),
		"superseded":         state(types.StateSuperseded),
		"handed to a person": state(types.StateNeedsHuman),
		"deadline":           func(_ *testing.T, _ *Controller, clock *fakeClock) { clock.Advance(time.Second) },
	} {
		for _, restart := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " after a restart"}[restart], func(t *testing.T) {
				plat := &checkpointPlatform{}
				c, _, kube, clock := switchedOff(t, plat)
				train := stampOf("train", fixtureIncidentID)
				plat.ask(train, "n1", startedAt.Add(5*time.Minute))
				plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
				// The last look of a waiting step at the deadline still finds the
				// request next to an answer.
				for _, wait := range []time.Duration{0, time.Minute, 4 * time.Minute, checkpointLastLook - time.Second} {
					clock.Advance(wait)
					c.finishCheckpointCoordination(t.Context())
					assertStamps(t, plat, train)
					assertReported(t, kube, "")
				}
				if restart {
					c.checkpointStamps = checkpointStamps{}
				}
				end(t, c, clock)
				c.finishCheckpointCoordination(t.Context())
				assertStamps(t, plat)
				assertReported(t, kube, firstSwitchOff)
			})
		}
	}
}

// Only a deadline that KubeNeuron can have written keeps the right to patch
// workloads, and only a request of an incident that is known.
func TestSwitchOffDoesNotKeepARequestWithoutAGenuineDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		incident string
		deadline time.Time
		kept     bool
	}{
		"longest":          {incident: fixtureIncidentID, deadline: startedAt.Add(checkpoint.MaxWaitCeiling), kept: true},
		"too far":          {incident: fixtureIncidentID, deadline: startedAt.Add(checkpoint.MaxWaitCeiling + time.Second)},
		"none":             {incident: fixtureIncidentID},
		"unknown incident": {incident: "inc-lost", deadline: startedAt.Add(time.Minute)},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, kube, _ := switchedOff(t, plat)
			s := stampOf("train", tc.incident)
			plat.stampOwn(s)
			plat.ask(s, "n1", tc.deadline)
			c.finishCheckpointCoordination(t.Context())
			if tc.kept {
				assertStamps(t, plat, s)
				assertReported(t, kube, "")
				return
			}
			assertStamps(t, plat)
			assertReported(t, kube, firstSwitchOff)
		})
	}
}

// A request written while coordination was on for a moment keeps its time too,
// although the pass for the operator's word had listed the workloads before.
func TestSwitchOffLeavesARequestWrittenAfterTheList(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _, _ := switchedOff(t, plat)
	pass := func() {
		t.Helper()
		if seen, err := c.clearEveryCheckpointStamp(t.Context(), plat, firstSwitchOff); err != nil || !seen {
			t.Fatalf("seen = %v, %v", seen, err)
		}
	}
	pass()
	switchCoordination(c, true)
	req := checkpoint.Request{IncidentID: fixtureIncidentID, RequestedAt: startedAt, DeadlineAt: startedAt.Add(time.Minute)}
	if _, err := c.stampCheckpoint(t.Context(), plat, enabledPolicy(), "n1", optedIn("train", true), req, time.Time{}); err != nil {
		t.Fatal(err)
	}
	switchCoordination(c, false)
	pass()
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
}

// Another incident's step can wait on a request whose own incident is closed,
// and on one of several whose deadline is the first to pass.
func TestSwitchOffLeavesAnAwaitedRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube, clock := switchedOff(t, plat)
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	s := stampOf("train", fixtureIncidentID)
	plat.ask(s, "n1", startedAt.Add(time.Minute))
	waiting, done := context.WithCancel(t.Context())
	defer done()
	c.checkpointStamps.await(waiting, s)
	for range 2 {
		c.finishCheckpointCoordination(t.Context())
		assertStamps(t, plat, s)
		assertReported(t, kube, "")
		clock.Advance(2 * time.Minute)
	}
	done()
	waitNotAwaited(t, c, s)
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)
}

// The switch-off during a wait changes nothing for that wait: the answer
// counts, and without one the step goes on at the deadline it had.
func TestSwitchOffDuringTheWait(t *testing.T) {
	for _, answers := range []bool{true, false} {
		t.Run(map[bool]string{true: "answered", false: "not answered"}[answers], func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.workloads = []platform.Workload{optedIn("train", true)}
			c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
			setIncidentState(t, c, inc.ID, types.StateExecuting)
			train := stampOf("train", inc.ID)
			var deadline time.Time
			plat.observe = func(w platform.Workload, pass int) checkpoint.Observation {
				if pass == 1 {
					deadline = plat.requested[train].Request.DeadlineAt
					switchCoordination(c, false)
				}
				if _, err := c.clearEveryCheckpointStamp(t.Context(), plat, firstSwitchOff); err != nil {
					t.Error(err)
				}
				if left := plat.stamps(); len(left) != 1 {
					t.Errorf("pass %d: requests on workloads = %v", pass, left)
				}
				if answers && pass > 1 {
					return stampedAck(w, inc.ID, deadline)
				}
				if clock.Now().Before(deadline) {
					clock.Advance(time.Minute)
				}
				return checkpoint.Observation{Found: true, UID: w.UID, Annotations: checkpoint.Request{IncidentID: inc.ID, DeadlineAt: deadline}.Annotations()}
			}
			got := drainWait(t, c, inc)
			if answers {
				assertOutcomes(t, got, map[checkpoint.Outcome]int{checkpoint.OutcomeAcknowledged: 1})
				if now := clock.Now(); !now.Before(deadline) {
					t.Fatalf("went on at %v, deadline %v", now, deadline)
				}
				assertStamps(t, plat, train)
				return
			}
			assertOutcomes(t, got, map[checkpoint.Outcome]int{checkpoint.OutcomeExpired: 1})
			if now := clock.Now(); !now.Equal(deadline) {
				t.Fatalf("went on at %v, deadline %v", now, deadline)
			}
			clock.Advance(checkpointLastLook)
			if _, err := c.clearEveryCheckpointStamp(t.Context(), plat, firstSwitchOff); err != nil {
				t.Fatal(err)
			}
			assertStamps(t, plat)
		})
	}
}

// After a restart the step starts under the configuration that has coordination
// off. It waits for what was asked before, for the time that is left, and asks
// nobody.
func TestRestartAfterTheSwitchOffWaitsTheRestOfTheWindow(t *testing.T) {
	const other = "inc-other"
	for name, tc := range map[string]struct {
		incident, node string
		row            string
	}{
		"own":                 {fixtureIncidentID, "n1", "an earlier request stands on 1 workload(s) training/train; deadline 2026-09-29T10:03:00Z (wait 3m0s) before "},
		"group peer":          {fixtureIncidentID, "n2", "an earlier request stands on 1 workload(s) training/train; deadline 2026-09-29T10:03:00Z (wait 3m0s) before "},
		"of another incident": {other, "n1", "honoring an already-live request on 1 workload(s) training/train before "},
	} {
		for _, answers := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " answered"}[answers], func(t *testing.T) {
				plat := &checkpointPlatform{}
				plat.workloads = []platform.Workload{optedIn("bystander", true)}
				if tc.node == "n1" {
					plat.workloads = append(plat.workloads, optedIn("train", true))
				}
				c, inc, _, clock := switchedOff(t, plat)
				openAnother(t, c, other, nil)
				s, deadline := stampOf("train", tc.incident), startedAt.Add(3*time.Minute)
				plat.ask(s, tc.node, deadline)
				plat.observe = func(w platform.Workload, pass int) checkpoint.Observation {
					// The incident that asked can close while this one waits.
					setIncidentState(t, c, other, types.StateResolved)
					c.finishCheckpointCoordination(t.Context())
					assertStamps(t, plat, s)
					if answers && pass > 1 {
						return stampedAck(w, tc.incident, deadline)
					}
					if clock.Now().Before(deadline) {
						clock.Advance(time.Minute)
					}
					return checkpoint.Observation{Found: true, UID: w.UID, Annotations: checkpoint.Request{IncidentID: tc.incident, DeadlineAt: deadline}.Annotations()}
				}
				got := drainWait(t, c, inc)
				want, at := checkpoint.OutcomeExpired, deadline
				if answers {
					want, at = checkpoint.OutcomeAcknowledged, startedAt.Add(time.Minute)
				}
				line := " training/train=" + string(want) + ";"
				if tc.node == "n1" {
					assertOutcomes(t, got, map[checkpoint.Outcome]int{want: 1})
				} else {
					// A peer is not counted with the workloads of the node.
					assertOutcomes(t, got, map[checkpoint.Outcome]int{})
					line = " peer" + line
				}
				if now := clock.Now(); !now.Equal(at) {
					t.Fatalf("went on at %v, want %v", now, at)
				}
				assertNothingWritten(t, plat)
				rows := checkpointRows(t, c, inc.ID)
				if !strings.HasPrefix(rows, "checkpoint: coordination is switched off and nothing new was asked; "+tc.row) ||
					!strings.Contains(rows, "\ncheckpoint: complete after ") || !strings.Contains(rows, ":"+line) {
					t.Fatalf("audit = %s", rows)
				}
			})
		}
	}
}

// An automatic policy that gives a workload less time limits this wait too. The
// wait counts from when the workload was asked.
func TestRestartAfterTheSwitchOffKeepsToTheWaitOfThePolicy(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.workloads = []platform.Workload{optedIn("train", true)}
	c, inc, _, clock := switchedOff(t, plat)
	settings := autoSettings()
	settings.CheckpointWait = time.Minute
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"book": disruptivePlaybook()}, []playbook.Policy{{
		Name: autoPolicy, Class: inc.Class, Playbook: "book", Mode: recoverymode.Automatic, Automatic: settings,
	}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	deadline := startedAt.Add(3 * time.Minute)
	plat.ask(stampOf("train", inc.ID), "n1", deadline)
	asked := deadline.Add(-5 * time.Minute)
	plat.observe = func(w platform.Workload, _ int) checkpoint.Observation {
		if clock.Now().Before(startedAt.Add(settings.CheckpointWait)) {
			clock.Advance(30 * time.Second)
		}
		return checkpoint.Observation{Found: true, UID: w.UID, Annotations: checkpoint.Request{IncidentID: inc.ID, DeadlineAt: deadline}.Annotations()}
	}
	count, sum := waitHistogram(t)
	assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{checkpoint.OutcomeExpired: 1})
	end := startedAt.Add(settings.CheckpointWait)
	if now := clock.Now(); !now.Equal(end) {
		t.Fatalf("went on at %v, want %v", now, end)
	}
	assertWaitObserved(t, count, sum, end.Sub(asked))
}

// No pass can remove a request between the look for it and the wait.
func TestRestartAfterTheSwitchOffLooksUnderTheLock(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _, _ := switchedOff(t, plat)
	c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "drain"}, "checkpoint: requested 1 workload(s)")
	looks := 0
	plat.listing = func() {
		looks++
		if c.checkpointStamps.stamping.TryLock() {
			c.checkpointStamps.stamping.Unlock()
			t.Error("a pass could run during the look")
		}
	}
	drainWait(t, c, inc)
	if looks != 1 {
		t.Fatalf("looks = %d, want 1", looks)
	}
}

// What the drain does not touch, or what no step of an open incident asked, is
// not waited for.
func TestRestartAfterTheSwitchOffWaitsForNothingElse(t *testing.T) {
	const other = "inc-other"
	open := startedAt.Add(time.Minute)
	for name, prepare := range map[string]func(t *testing.T, c *Controller, plat *checkpointPlatform){
		"deadline passed": func(_ *testing.T, _ *Controller, plat *checkpointPlatform) {
			plat.ask(stampOf("train", fixtureIncidentID), "n1", startedAt)
		},
		"notice": func(_ *testing.T, _ *Controller, plat *checkpointPlatform) {
			plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
		},
		"not drained": func(_ *testing.T, _ *Controller, plat *checkpointPlatform) {
			plat.workloads[0].DrainExclusion = platform.DrainExclusionUnmanaged
			plat.ask(stampOf("train", fixtureIncidentID), "n1", open)
		},
		"another incident's on another node": func(t *testing.T, c *Controller, plat *checkpointPlatform) {
			openAnother(t, c, other, nil)
			plat.ask(stampOf("peer", other), "n2", open)
		},
		"unknown incident's": func(_ *testing.T, _ *Controller, plat *checkpointPlatform) {
			plat.ask(stampOf("train", other), "n1", open)
		},
		"closed incident's": func(t *testing.T, c *Controller, plat *checkpointPlatform) {
			openAnother(t, c, other, func(inc *types.Incident) { inc.State = types.StateResolved })
			plat.ask(stampOf("train", other), "n1", open)
		},
		"simulated incident's": func(t *testing.T, c *Controller, plat *checkpointPlatform) {
			openAnother(t, c, other, func(inc *types.Incident) { inc.DryRun = true })
			plat.ask(stampOf("train", other), "n1", open)
		},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.workloads = []platform.Workload{optedIn("train", true)}
			c, inc, _, _ := switchedOff(t, plat)
			prepare(t, c, plat)
			assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{})
			assertNothingWritten(t, plat)
			if calls := plat.Calls(); calls[0] != "list stamps" || slices.Contains(calls, "observe training/train") {
				t.Fatalf("calls = %v", calls)
			}
			if rows := checkpointRows(t, c, inc.ID); rows != "" {
				t.Fatalf("audit = %s", rows)
			}
		})
	}

	// A device that is gone has no job left that could answer. Its own request
	// is there only if a policy asked for it.
	for id, want := range map[string]map[checkpoint.Outcome]int{
		other: {}, fixtureIncidentID: {checkpoint.OutcomeAcknowledged: 1},
	} {
		t.Run("device gone, asked by "+id, func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.workloads = []platform.Workload{optedIn("train", true)}
			c, inc, _, _ := switchedOff(t, plat)
			inc.Class = types.ClassGPULost
			openAnother(t, c, other, nil)
			plat.ask(stampOf("train", id), "n1", open)
			plat.observe = func(w platform.Workload, _ int) checkpoint.Observation { return stampedAck(w, id, open) }
			assertOutcomes(t, drainWait(t, c, inc), want)
		})
	}
}

// An eviction waits for the workloads it evicts, not for all of the node.
func TestRestartAfterTheSwitchOffWaitsForTheEvictedWorkloads(t *testing.T) {
	plat := &checkpointPlatform{}
	holder, idle := optedIn("holder", true), optedIn("idle", false)
	plat.workloads = []platform.Workload{holder, idle}
	c, inc, _, _ := switchedOff(t, plat)
	deadline := startedAt.Add(time.Minute)
	plat.ask(stampOf("holder", inc.ID), "n1", deadline)
	plat.ask(stampOf("idle", inc.ID), "n1", deadline)
	plat.observe = func(w platform.Workload, _ int) checkpoint.Observation { return stampedAck(w, inc.ID, deadline) }
	step := &playbook.Step{Name: "evict", Action: "platform.evict_gpu_workload"}
	got, _ := c.coordinateCheckpoint(t.Context(), inc, step, "evict_gpu_workload", []platform.Workload{holder})
	assertOutcomes(t, got.counts, map[checkpoint.Outcome]int{checkpoint.OutcomeAcknowledged: 1})
	if want := []string{"list stamps", "observe training/holder"}; !slices.Equal(plat.Calls(), want) {
		t.Fatalf("calls = %v, want %v", plat.Calls(), want)
	}
}

// The workloads are read only where a request can be left. An installation that
// never used the feature reads none.
func TestSwitchedOffStepReadsWorkloadsOnlyAfterTheFeatureWasUsed(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, c *Controller, inc *types.Incident, kube *fake.Clientset)
		reads   bool
	}{
		"never used": {func(t *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "cordon"}, "ok")
		}, false},
		"no operator": {func(_ *testing.T, c *Controller, _ *types.Incident, _ *fake.Clientset) {
			c.ConfigureFirstAlertRecord(nil, "", "")
		}, false},
		"request known": {func(_ *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.checkpointStamps.note(platform.ListedStamp{StampedWorkload: stampOf("a", inc.ID)})
		}, true},
		"only a notice known": {func(_ *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.checkpointStamps.note(platform.ListedStamp{StampedWorkload: noticeStamp("a", inc.ID, 1)})
		}, false},
		"asked before by this incident": {func(t *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "drain"}, "checkpoint: requested 1 workload(s)")
		}, true},
		"a look failed before": {func(t *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "drain"}, checkpointLookFailed)
		}, false},
		"asked, then a look failed": {func(t *testing.T, c *Controller, inc *types.Incident, _ *fake.Clientset) {
			c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "drain"}, "checkpoint: requested 1 workload(s)")
			c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "evict"}, checkpointLookFailed)
		}, true},
		"clean-up asked": {func(t *testing.T, _ *Controller, _ *types.Incident, kube *fake.Clientset) {
			askForCleanup(t, kube, firstSwitchOff)
		}, true},
		"clean-up done": {func(t *testing.T, c *Controller, _ *types.Incident, kube *fake.Clientset) {
			askForCleanup(t, kube, firstSwitchOff)
			c.finishCheckpointCoordination(t.Context())
		}, false},
		"earlier clean-up done": {func(t *testing.T, c *Controller, _ *types.Incident, kube *fake.Clientset) {
			askForCleanup(t, kube, firstSwitchOff)
			c.finishCheckpointCoordination(t.Context())
			askForCleanup(t, kube, secondSwitchOff)
		}, true},
		"clean-up no longer asked": {func(t *testing.T, c *Controller, _ *types.Incident, kube *fake.Clientset) {
			askForCleanup(t, kube, firstSwitchOff)
			c.finishCheckpointCoordination(t.Context())
			askForCleanup(t, kube, "")
		}, false},
		"summary unreadable": {func(t *testing.T, _ *Controller, _ *types.Incident, kube *fake.Clientset) {
			if err := kube.CoreV1().ConfigMaps("kube-neuron").Delete(t.Context(), "fleet"+inventory.Suffix, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}, true},
		"audit unreadable": {func(_ *testing.T, c *Controller, _ *types.Incident, _ *fake.Clientset) {
			c.store = &staleStore{Store: c.store, trailErr: errors.New("store is down")}
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, inc, kube := cleanupFixture(t, plat, "")
			tc.prepare(t, c, inc, kube)
			before := len(plat.Calls())
			assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{})
			if calls := plat.Calls()[before:]; (len(calls) != 0) != tc.reads {
				t.Fatalf("calls = %v, want reads = %v", calls, tc.reads)
			}
		})
	}
}

// A step goes on without a request that it cannot look for, and says so.
func TestRestartAfterTheSwitchOffGoesOnWhenTheLookFails(t *testing.T) {
	for name, fail := range map[string]func(c *Controller, plat *checkpointPlatform){
		"requests":  func(_ *Controller, plat *checkpointPlatform) { plat.stampErr = errors.New("secret detail") },
		"workloads": func(_ *Controller, plat *checkpointPlatform) { plat.listErr = errors.New("secret detail") },
		"incidents": func(c *Controller, _ *checkpointPlatform) {
			c.store = &staleStore{Store: c.store, listErr: errors.New("secret detail")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.workloads = []platform.Workload{optedIn("train", true)}
			c, inc, _, _ := switchedOff(t, plat)
			plat.ask(stampOf("train", inc.ID), "n1", startedAt.Add(time.Minute))
			fail(c, plat)
			assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{})
			const want = "checkpoint: coordination is switched off, and looking for the requests made before that failed; proceeding without them"
			if got := checkpointRows(t, c, inc.ID); got != want {
				t.Fatalf("audit = %q, want %q", got, want)
			}
		})
	}
}

// A step that runs under the configuration from before the switch-off asks
// nobody new. A request that is on the workload already stays in force.
func TestStampAfterTheSwitchOffKeepsTheRequestInForce(t *testing.T) {
	open := startedAt.Add(time.Minute)
	for name, tc := range map[string]struct {
		live     checkpoint.Request
		want     error
		deadline time.Time
	}{
		"own":              {checkpoint.Request{IncidentID: fixtureIncidentID, DeadlineAt: open}, nil, open},
		"another incident": {checkpoint.Request{IncidentID: "inc-other", DeadlineAt: open}, platform.ErrCheckpointForeignRequest, open},
		"own, past":        {checkpoint.Request{IncidentID: fixtureIncidentID, DeadlineAt: startedAt}, errCheckpointSwitchedOff, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _, _ := switchedOff(t, plat)
			w := optedIn("train", true)
			maps.Copy(w.Annotations, tc.live.Annotations())
			fresh := checkpoint.Request{IncidentID: fixtureIncidentID, DeadlineAt: startedAt.Add(5 * time.Minute)}
			got, err := c.stampCheckpoint(t.Context(), plat, enabledPolicy(), "n1", w, fresh, time.Time{})
			if !errors.Is(err, tc.want) || !got.DeadlineAt.Equal(tc.deadline) {
				t.Fatalf("got %+v, %v; want deadline %v, %v", got, err, tc.deadline, tc.want)
			}
			if calls := plat.Calls(); len(calls) != 0 {
				t.Fatalf("calls = %v, want none", calls)
			}
			foreign := errors.Is(tc.want, platform.ErrCheckpointForeignRequest)
			if awaited := c.checkpointStamps.isAwaited(stampOf("train", tc.live.IncidentID)); awaited != foreign {
				t.Fatalf("awaited = %v, want %v", awaited, foreign)
			}
		})
	}
}

// With the production adapter: the request, a restart with coordination off,
// and coordination on again share one window.
func TestCheckpointWindowIsOneAcrossTheSwitch(t *testing.T) {
	client := fake.NewClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "train", Namespace: "training", UID: "uid-train",
			Annotations:     map[string]string{checkpoint.AnnotationOptIn: checkpoint.OptInValue},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "train", UID: "uid-job", Controller: new(true)}},
		},
		Spec:   corev1.PodSpec{NodeName: "n1"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	plat := podAPIPlatform(t, client)
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	setIncidentState(t, c, inc.ID, types.StateExecuting)
	annotations := func() map[string]string {
		pod, err := client.CoreV1().Pods("training").Get(t.Context(), "train", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return pod.Annotations
	}
	// Each look at the clock is a second later, so an unanswered wait ends.
	c.checkpointNow = func() time.Time { clock.Advance(time.Second); return clock.Now() }

	request := checkpoint.Request{IncidentID: inc.ID, RequestedAt: clock.Now(), DeadlineAt: clock.Now().Add(3 * time.Minute), Reason: "ecc-dbe", NextAction: "platform.drain", Step: actionID(inc)}
	if _, err := c.stampCheckpoint(t.Context(), plat, enabledPolicy(), "n1", optedIn("train", true), request, time.Time{}); err != nil {
		t.Fatal(err)
	}
	asked := annotations()
	deadline := asked[checkpoint.AnnotationDeadlineAt]

	c.checkpointStamps = checkpointStamps{}
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = checkpoint.Policy{} })
	c.auditCheckpoint(t.Context(), inc, &playbook.Step{Name: "drain"}, "checkpoint: requested 1 workload(s)")
	assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{checkpoint.OutcomeExpired: 1})
	if now := clock.Now(); now.Before(request.DeadlineAt) || now.After(request.DeadlineAt.Add(10*time.Second)) {
		t.Fatalf("went on at %v, deadline %v", now, request.DeadlineAt)
	}
	if got := annotations(); !maps.Equal(got, asked) {
		t.Fatalf("annotations = %v, want %v", got, asked)
	}

	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = enabledPolicy() })
	on := clock.Now()
	assertOutcomes(t, drainWait(t, c, inc), map[checkpoint.Outcome]int{checkpoint.OutcomeExpired: 1})
	if waited := clock.Now().Sub(on); waited > 10*time.Second {
		t.Fatalf("waited %v more after coordination was switched on again", waited)
	}
	if got := annotations()[checkpoint.AnnotationDeadlineAt]; got != deadline {
		t.Fatalf("deadline = %s, want %s", got, deadline)
	}
}
