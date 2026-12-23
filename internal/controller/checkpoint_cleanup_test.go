// SPDX-License-Identifier: Apache-2.0

package controller

// The last removal of checkpoint requests, once coordination is switched off
// (finishCheckpointCoordination in checkpoint_clear.go).

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const firstSwitchOff, secondSwitchOff = "2026-09-29T10:00:00Z", "2026-09-29T11:00:00Z"

// cleanupFixture is a controller whose coordination was on, was then switched
// off, and whose operator asked for the clean-up as switchOff.
func cleanupFixture(t *testing.T, plat *checkpointPlatform, switchOff string) (*Controller, *types.Incident, *fake.Clientset) {
	t.Helper()
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	switchCoordination(c, false)
	cm := firstAlertSummary("uid-a")
	cm.Data = map[string]string{"gpuCount": "8"}
	kube := fake.NewClientset(cm)
	c.ConfigureFirstAlertRecord(kube.CoreV1().ConfigMaps("kube-neuron"), "fleet", "uid-a")
	if switchOff != "" {
		askForCleanup(t, kube, switchOff)
	}
	kube.ClearActions()
	return c, inc, kube
}

func switchCoordination(c *Controller, on bool) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint.Enabled = on })
}

func cleanupSummary(t *testing.T, kube *fake.Clientset) *corev1.ConfigMap {
	t.Helper()
	cm, err := kube.CoreV1().ConfigMaps("kube-neuron").Get(t.Context(), "fleet"+inventory.Suffix, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

func askForCleanup(t *testing.T, kube *fake.Clientset, switchOff string) {
	t.Helper()
	cm := cleanupSummary(t, kube)
	cm.Annotations = map[string]string{inventory.CheckpointCleanupRequested: switchOff}
	if _, err := kube.CoreV1().ConfigMaps("kube-neuron").Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func assertReported(t *testing.T, kube *fake.Clientset, want string) {
	t.Helper()
	data := cleanupSummary(t, kube).Data
	if got := data[inventory.CheckpointCleanupDone]; got != want {
		t.Fatalf("reported %q, want %q", got, want)
	}
	if data["gpuCount"] != "8" {
		t.Fatalf("the report changed the inventory: %v", data)
	}
}

// Nobody follows up a request once coordination is off, so the last pass
// removes those of open incidents too, and those another step waits on. What
// is not this installation's stays and does not keep the report back. This
// process knows none of them, as after a restart.
func TestSwitchOffRemovesEveryCheckpointRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	now := time.Now()
	for id, inc := range map[string]*types.Incident{
		"inc-closed": {State: types.StateResolved},
		"inc-sim":    {State: types.StateExecuting, DryRun: true},
	} {
		inc.ID, inc.Target, inc.Class = id, types.Target{Node: "node-of-" + id}, types.ClassECCDBE
		inc.OpenedAt, inc.UpdatedAt, inc.StateChangedAt = now, now, now
		if err := c.store.CreateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
	}
	setIncidentState(t, c, fixtureIncidentID, types.StateExecuting)
	plat.stamp(stampOf("awaited", fixtureIncidentID))
	plat.stamp(stampOf("closed", "inc-closed"))
	plat.stamp(stampOf("foreign", "inc-other-installation"))
	plat.stamp(stampOf("open", fixtureIncidentID))
	plat.stamp(stampOf("simulated", "inc-sim"))
	c.checkpointRequests.await(t.Context(), stampOf("awaited", fixtureIncidentID))

	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat, stampOf("foreign", "inc-other-installation"), stampOf("simulated", "inc-sim"))
	assertReported(t, kube, firstSwitchOff)

	// It is done: the workloads are not read again and the report is not
	// written again, before and after the operator has taken note of it.
	calls := len(plat.Calls())
	for _, word := range []string{firstSwitchOff, ""} {
		askForCleanup(t, kube, word)
		kube.ClearActions()
		c.finishCheckpointCoordination(t.Context())
		if got := plat.Calls()[calls:]; len(got) != 0 {
			t.Fatalf("asked for %q: calls after the report: %v", word, got)
		}
		for _, action := range kube.Actions() {
			if action.GetVerb() != "get" {
				t.Fatalf("asked for %q: %s after the report", word, action.GetVerb())
			}
		}
	}
}

// The janitors run it, so it needs no incident and no event.
func TestJanitorsFinishCheckpointCoordination(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	plat.stamp(stampOf("train", fixtureIncidentID))
	c.reconcileEvery = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.runJanitors(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-c.FirstJanitorPass():
	case <-time.After(10 * time.Second):
		t.Fatal("no janitor pass")
	}
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)
}

// Without the operator's word nothing is read from the workloads, whether the
// feature was never used, is on, or another installation holds the summary.
func TestNoLastPassWithoutTheOperatorsWord(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, c *Controller, kube *fake.Clientset){
		"never asked": func(t *testing.T, _ *Controller, kube *fake.Clientset) {
			askForCleanup(t, kube, "")
		},
		"coordination on": func(_ *testing.T, c *Controller, _ *fake.Clientset) {
			switchCoordination(c, true)
		},
		"another installation's summary": func(_ *testing.T, c *Controller, kube *fake.Clientset) {
			c.ConfigureFirstAlertRecord(kube.CoreV1().ConfigMaps("kube-neuron"), "fleet", "uid-b")
		},
		"no operator": func(_ *testing.T, c *Controller, _ *fake.Clientset) {
			c.ConfigureFirstAlertRecord(nil, "", "")
		},
		"newer configuration not loaded": func(_ *testing.T, c *Controller, _ *fake.Clientset) {
			config := fake.NewClientset(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "fleet" + runtimeConfigSuffix, Namespace: "kube-neuron"},
				Data:       map[string]string{"config-digest": "newer"},
			})
			c.ConfigurePublishedConfig(config.CoreV1().ConfigMaps("kube-neuron"), "fleet")
		},
		"published configuration unreadable": func(_ *testing.T, c *Controller, _ *fake.Clientset) {
			c.ConfigurePublishedConfig(fake.NewClientset().CoreV1().ConfigMaps("kube-neuron"), "fleet")
		},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
			plat.stamp(stampOf("train", fixtureIncidentID))
			prepare(t, c, kube)
			c.finishCheckpointCoordination(t.Context())
			if calls := plat.Calls(); len(calls) != 0 {
				t.Fatalf("calls = %v, want none", calls)
			}
			assertReported(t, kube, "")
		})
	}
}

// Nothing is reported while a request may be left, and the next pass goes on,
// also in another process.
func TestCleanupIsNotReportedBeforeEveryRequestIsGone(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same process", true: "after a restart"}[restart], func(t *testing.T) {
			plat := &checkpointPlatform{}
			broken := true
			plat.clear = func(s platform.StampedWorkload, _ int) error {
				if broken && s.Name == "train" {
					return errors.New("the API server does not answer")
				}
				return nil
			}
			c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
			plat.stamp(stampOf("other", fixtureIncidentID))
			plat.stamp(stampOf("train", fixtureIncidentID))

			plat.stampErr = errors.New("listing failed")
			c.finishCheckpointCoordination(t.Context())
			assertReported(t, kube, "")
			assertNotCleared(t, plat)

			plat.stampErr = nil
			c.finishCheckpointCoordination(t.Context())
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			assertReported(t, kube, "")

			if restart {
				c.checkpointRequests = checkpointRequests{}
			}
			broken = false
			c.finishCheckpointCoordination(t.Context())
			assertStamps(t, plat)
			assertReported(t, kube, firstSwitchOff)
			lists := 0
			for _, call := range plat.Calls() {
				if call == "list requests" {
					lists++
				}
			}
			if want := map[bool]int{false: 2, true: 3}[restart]; lists != want {
				t.Fatalf("read the workloads %d times, want %d", lists, want)
			}
		})
	}
}

// An incident that was seen closed may be past its retention when the switch
// is turned off. What could not be removed before is removed then.
func TestSwitchOffRemovesTheRequestOfAnIncidentPastRetention(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	switchCoordination(c, true)
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	plat.stamp(stampOf("train", fixtureIncidentID))
	plat.clear = func(_ platform.StampedWorkload, attempt int) error {
		if attempt == 1 {
			return errors.New("the API server does not answer")
		}
		return nil
	}
	c.clearCheckpointRequests(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))

	c.store = &forgetfulStore{Store: c.store}
	switchCoordination(c, false)
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)
}

// An unreadable incident does not become an unknown one, whose request would
// be left behind and reported gone.
func TestCleanupIsNotReportedWhenIncidentsCannotBeRead(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	plat.stamp(stampOf("train", fixtureIncidentID))
	working := c.store
	c.store = &staleStore{Store: working, listErr: errors.New("store is down")}
	c.finishCheckpointCoordination(t.Context())
	assertNotCleared(t, plat)
	assertReported(t, kube, "")
	c.store = working
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)
}

// A step that read the switch before it was turned off can still be writing
// its request. The report waits for it, and the next pass removes it.
func TestCleanupIsNotReportedDuringAWrite(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, kube := cleanupFixture(t, plat, firstSwitchOff)
	switchCoordination(c, true)
	writing, finish := make(chan struct{}), make(chan struct{})
	plat.request = func(_ platform.Workload, req checkpoint.Request, _ int) (checkpoint.Request, error) {
		close(writing)
		<-finish
		return req, nil
	}
	written := make(chan error, 1)
	go func() {
		_, err := c.stampCheckpoint(context.Background(), plat, enabledPolicy(), "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID})
		written <- err
	}()
	<-writing
	switchCoordination(c, false)
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, "")
	close(finish)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)

	// No step that starts now writes one.
	if _, err := c.stampCheckpoint(t.Context(), plat, enabledPolicy(), "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID}); !errors.Is(err, errCheckpointSwitchedOff) {
		t.Fatalf("a request after the switch-off: %v", err)
	}
	assertStamps(t, plat)
}

// The write that is under way may not be noted yet: its lock alone holds the
// report back.
func TestCleanupIsNotReportedWhileTheLockOfAWriteIsHeld(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	c.checkpointRequests.stamping.RLock()
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, "")
	c.checkpointRequests.stamping.RUnlock()
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, firstSwitchOff)
}

// Coordination that is switched on again in the middle of the pass keeps the
// requests the pass has not reached, and nothing is reported: the controller
// needs its right.
func TestSwitchOnAgainStopsTheCleanup(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	plat.clear = func(platform.StampedWorkload, int) error {
		switchCoordination(c, true)
		return nil
	}
	plat.stamp(stampOf("a", fixtureIncidentID))
	plat.stamp(stampOf("b", fixtureIncidentID))
	c.finishCheckpointCoordination(t.Context())
	if left := plat.stamps(); len(left) != 1 {
		t.Fatalf("requests on workloads = %v, want the one the pass had not reached", left)
	}
	assertReported(t, kube, "")

	// The last removal can be the one during which it was switched on.
	plat = &checkpointPlatform{}
	c, _, kube = cleanupFixture(t, plat, firstSwitchOff)
	plat.clear = func(platform.StampedWorkload, int) error {
		switchCoordination(c, true)
		return nil
	}
	plat.stamp(stampOf("a", fixtureIncidentID))
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, "")
}

// Each switch-off has its own report, and the workloads are read again for
// it: another leader may have written requests in between.
func TestEachSwitchOffIsCleanedUp(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, firstSwitchOff)
	plat.stamp(stampOf("train", fixtureIncidentID))
	askForCleanup(t, kube, secondSwitchOff)
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, secondSwitchOff)
}

// The report is written against the summary that carried the operator's word.
func TestCleanupReportIsRetriedAfterAConflict(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
	plat.stamp(stampOf("train", fixtureIncidentID))
	conflicts := 1
	kube.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts == 0 {
			return false, nil, nil
		}
		conflicts--
		return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, "fleet", errors.New("changed"))
	})
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, "")
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, firstSwitchOff)
	if clears := plat.clears[stampOf("train", fixtureIncidentID)]; clears != 1 {
		t.Fatalf("%d removals, want 1", clears)
	}
}

// Every pass is bounded, so that a platform that hangs does not stop the
// other janitors.
func TestCleanupIsBounded(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := cleanupFixture(t, plat, firstSwitchOff)
	plat.stamp(stampOf("train", fixtureIncidentID))
	var seen []string
	plat.seen = func(ctx context.Context, call string) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > checkpointClearBudget {
			t.Errorf("%s: deadline %v", call, deadline)
		}
		seen = append(seen, call)
	}
	c.finishCheckpointCoordination(t.Context())
	if !slices.Contains(seen, "list requests") || len(seen) != 2 {
		t.Fatalf("calls = %v", seen)
	}
}
