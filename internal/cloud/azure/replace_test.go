// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/resizediff"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// A fixed-size pool grows first, the old machine goes once the new one is
// listed, and the pool ends at its size with only its own tags.
func TestReplaceGrowsFixedPoolBeforeDeleting(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		target := testMachine(1)
		if err := testProvider(f).Replace(t.Context(), testInstance(1)); err != nil {
			t.Fatal(err)
		}
		want := []string{
			`write count=4 tag="` + target.Name + `:3"`,
			"delete " + target.Name,
			`write count=3 tag=""`,
		}
		if !slices.Equal(f.calls, want) {
			t.Fatalf("calls = %q, want %q", f.calls, want)
		}
		if f.count != 3 || len(f.machines) != 3 || slices.Contains(f.machines, target) {
			t.Fatalf("pool count=%d machines=%v", f.count, f.machines)
		}
		if _, tagged := f.tags[replacingTag]; tagged || f.tags["team"] != "ml" {
			t.Fatalf("tags = %v", f.tags)
		}
	})
}

// An autoscaled pool keeps its size: only the machine is deleted.
func TestReplaceOnAutoscaledPoolOnlyDeletes(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.autoscaling = true
		if err := testProvider(f).Replace(t.Context(), testInstance(0)); err != nil {
			t.Fatal(err)
		}
		if want := []string{"delete " + testMachine(0).Name}; !slices.Equal(f.calls, want) {
			t.Fatalf("calls = %q, want %q", f.calls, want)
		}
	})
}

// A retry after the pool was grown deletes without growing it again, and a
// retry after the replacement finished does nothing.
func TestReplaceRetryKeepsOneOperation(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		p := testProvider(f)
		target := testMachine(0)
		// The first attempt grew the pool and stopped before the delete.
		if err := f.WritePool(t.Context(), testPool, mustPool(t, f), 3, map[string]string{"team": "ml", replacingTag: target.Name + ":2"}); err != nil {
			t.Fatal(err)
		}
		f.calls = nil
		retrySaved(t, p)
		if want := []string{"delete " + target.Name, `write count=2 tag=""`}; !slices.Equal(f.calls, want) {
			t.Fatalf("calls = %q, want %q", f.calls, want)
		}
		f.calls = nil
		if err := p.Replace(t.Context(), testInstance(0)); err != nil {
			t.Fatalf("retry of a finished replacement: %v", err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("a finished replacement made calls: %q", f.calls)
		}
	})
}

// No quota or capacity: the failure is the contract's capacity verdict, and
// nothing is deleted, on the first attempt or a retry.
func TestReplaceCapacityFailureDeletesNothing(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, scenario := range []string{"scale-refused"} {
			t.Run(scenario, func(t *testing.T) {
				f := newFake(2)
				f.growErr = armFailure("ScaleVMSSAgentPoolFailed", "QuotaExceeded")
				p := testProvider(f)
				err := p.Replace(t.Context(), testInstance(0))
				if !errors.Is(err, cloud.ErrReplacementCapacity) {
					t.Fatalf("err = %v, want ErrReplacementCapacity", err)
				}
				if err := p.Replace(t.Context(), testInstance(0)); err == nil {
					t.Fatal("a retry of a failed growth succeeded")
				}
				for _, c := range f.calls {
					if strings.HasPrefix(c, "delete") {
						t.Fatalf("deleted with no successor: %q", f.calls)
					}
				}
			})
		}
	})
}

// In case AKS answers the resize as done before it lists the new machine,
// the step reads the pool again until its deadline, and the replacement goes
// on once the machine is listed.
func TestReplaceWaitsForTheNewMachineToBeListed(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, read := range []int{2, 3} {
			t.Run(fmt.Sprintf("listed at read %d", read), func(t *testing.T) {
				f := newFake(2)
				f.growsMachine, f.lateMachine = false, read
				p := testProvider(f)
				p.machineListInterval = time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				named, err := p.ReplaceNamed(ctx, testInstance(0))
				if err != nil {
					t.Fatal(err)
				}
				if named != testMachine(2).providerID() {
					t.Fatalf("named %q, want the machine that joined", named)
				}
				if f.count != 2 || slices.Contains(f.machines, testMachine(0)) {
					t.Fatalf("pool at %d with %v, want the old machine replaced", f.count, f.machines)
				}
				if _, tagged := f.tags[replacingTag]; tagged {
					t.Fatal("the replacing tag stayed")
				}
			})
		}
	})
}

// A machine still not listed when the step's deadline comes is not a
// capacity shortage: the step stops with the pool grown and tagged, and the
// old machine stays, on the first attempt and on a retry.
func TestReplaceLeavesAGrownPoolWhoseMachineIsNeverListed(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.growsMachine = false
		p := testProvider(f)
		p.machineListInterval = time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		want := "azure: agent pool gpu is one node larger than before (3 nodes, was 2) and carries the kubeneuron-replacing tag, but AKS did not list its new machine in time; machine " +
			testMachine(0).Name + " was not deleted. List the pool's machines with az aks machine list, set the pool to the size you want and remove the tag (docs/cloud-azure.md, When a pool needs an operator)"
		{
			err := p.Replace(ctx, testInstance(0))
			var failure *mutation.Failure
			if !errors.As(err, &failure) || failure.Reason != want || errors.Is(err, cloud.ErrReplacementCapacity) {
				t.Fatalf("err = %v, want %q and no capacity verdict", err, want)
			}
		}
		if err := p.Replace(t.Context(), testInstance(0)); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("retry without saved membership = %v", err)
		}
		if f.count != 3 || f.tags[replacingTag] != testMachine(0).Name+":2" {
			t.Fatalf("pool at %d tagged %q, want it left grown and tagged", f.count, f.tags[replacingTag])
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "delete") {
				t.Fatalf("deleted with no successor listed: %q", f.calls)
			}
		}
	})
}

// awaitingMachine is a pool grown and settled whose new machine is not
// listed yet.
func awaitingMachine(f *fakeAKS) bool {
	return f.count == 3 && len(f.machines) < 3 && strings.EqualFold(f.state, "Succeeded")
}

// A controller that stops while the step waits for the new machine gets no
// operator message and no capacity verdict: the pool stays grown and tagged,
// and the next attempt waits again and goes on once the machine is listed.
func TestReplaceStoppedWhileWaitingForTheNewMachine(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.growsMachine = false
		p := testProvider(f)
		p.machineListInterval = time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		waits := 0
		f.onMachines = func() error {
			if awaitingMachine(f) {
				if waits++; waits == 2 {
					cancel()
				}
			}
			return nil
		}
		err := p.Replace(ctx, testInstance(0))
		want := "azure: stopped waiting for agent pool gpu to list its new machine; machine " + testMachine(0).Name + " was not deleted"
		var failure *mutation.Failure
		if !errors.As(err, &failure) || failure.Reason != want || !errors.Is(err, context.Canceled) || errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Fatalf("err = %v, want %q, cancelled and no capacity verdict", err, want)
		}
		if f.count != 3 || f.tags[replacingTag] != testMachine(0).Name+":2" {
			t.Fatalf("pool at %d tagged %q, want it left grown and tagged", f.count, f.tags[replacingTag])
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "delete") {
				t.Fatalf("deleted with no successor listed: %q", f.calls)
			}
		}

		f.onMachines, f.lateMachine = nil, 2
		if err := p.Replace(t.Context(), testInstance(0)); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("retry without saved membership = %v", err)
		}
		if _, err := f.Machines(t.Context(), testPool); err != nil {
			t.Fatal(err)
		}
		retrySaved(t, p)
		if f.count != 2 || slices.Contains(f.machines, testMachine(0)) {
			t.Fatalf("pool at %d with %v, want the old machine replaced", f.count, f.machines)
		}
		if _, tagged := f.tags[replacingTag]; tagged {
			t.Fatal("the replacing tag stayed")
		}
	})
}

// A failed read while the step waits for the new machine ends the step at
// once with that failure, not with the operator message.
func TestReplaceReadFailureWhileWaitingForTheNewMachine(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.growsMachine = false
		p := testProvider(f)
		p.machineListInterval = time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		refused := armAnswer(http.StatusInternalServerError, "InternalServerError")
		waits := 0
		f.onMachines = func() error {
			if awaitingMachine(f) {
				if waits++; waits == 2 {
					return refused
				}
			}
			return nil
		}
		err := p.Replace(ctx, testInstance(0))
		if !errors.Is(err, refused) || strings.Contains(err.Error(), "did not list its new machine in time") || errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Fatalf("err = %v, want the read failure and no capacity verdict", err)
		}
		if ctx.Err() != nil {
			t.Fatal("the step waited out its deadline after the read failed")
		}
		if f.count != 3 || f.tags[replacingTag] != testMachine(0).Name+":2" {
			t.Fatalf("pool at %d tagged %q, want it left grown and tagged", f.count, f.tags[replacingTag])
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "delete") {
				t.Fatalf("deleted with no successor listed: %q", f.calls)
			}
		}
	})
}

// A failure that is not about capacity is not reported as one.
func TestReplaceOtherFailureIsNotCapacity(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.growErr = armFailure("AuthorizationFailed", "AuthorizationFailed")
		err := testProvider(f).Replace(t.Context(), testInstance(0))
		if err == nil || errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Fatalf("err = %v, want a failure that is not capacity", err)
		}
	})
}

// If the delete does not bring the pool back to its size, nothing shrinks it:
// that would delete a machine AKS picks.
func TestReplaceNeverShrinksAPoolLeftLarger(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.shrinkOnDelete = false
		p := testProvider(f)
		err := p.Replace(t.Context(), testInstance(0))
		if err == nil || !strings.Contains(err.Error(), "needs an operator") {
			t.Fatalf("err = %v, want an operator to be needed", err)
		}
		if err := p.Replace(t.Context(), testInstance(0)); err == nil {
			t.Fatal("a retry hid a pool left larger")
		}
		for _, c := range f.calls {
			if strings.HasPrefix(c, "write count=2") {
				t.Fatalf("shrank the pool: %q", f.calls)
			}
		}
	})
}

// One replacement per pool: another machine's tag means wait.
func TestReplaceWaitsForAnotherReplacementInThePool(t *testing.T) {
	f := newFakeAKS(3)
	f.tags[replacingTag] = testMachine(2).Name + ":3"
	f.count = 4
	err := testProvider(f).Replace(t.Context(), testInstance(0))
	if err == nil || !strings.Contains(err.Error(), "waiting") || len(f.calls) != 0 {
		t.Fatalf("err = %v calls = %q", err, f.calls)
	}
}

func TestReplaceWaitsForABusyPool(t *testing.T) {
	f := newFakeAKS(2)
	f.state = "Scaling"
	err := testProvider(f).Replace(t.Context(), testInstance(0))
	if err == nil || !strings.Contains(err.Error(), "busy") || len(f.calls) != 0 {
		t.Fatalf("err = %v calls = %q", err, f.calls)
	}
}

// Anything that is not a machine of this cluster is refused before any write.
func TestReplaceRefusesAWrongNode(t *testing.T) {
	other := strings.Replace(testInstance(0), testSub, "99999999-2222-3333-4444-555555555555", 1)
	for name, id := range map[string]string{
		"other subscription":   other,
		"other cluster":        strings.Replace(testInstance(0), "mc_ml_training_eastus", "mc_ml_other_eastus", 1),
		"not an AKS scale set": strings.Replace(testInstance(0), testVMSS, "batch-vmss", 1),
		"not listed in pool":   testInstance(7),
		"standalone VM":        "/subscriptions/" + testSub + "/resourceGroups/mc_ml_training_eastus/providers/Microsoft.Compute/virtualMachines/gpu-0",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAKS(2)
			err := testProvider(f).Replace(t.Context(), id)
			if name == "not listed in pool" {
				// A machine absent from its pool is an already finished
				// replacement, never a write.
				err = nil
			}
			if len(f.calls) != 0 {
				t.Fatalf("calls = %q for %s (err %v)", f.calls, name, err)
			}
			if name != "not listed in pool" && err == nil {
				t.Fatalf("Replace(%s) succeeded", id)
			}
		})
	}
}

// Only a machine its pool no longer lists, in a pool not grown for it, is
// reported gone: never one this call deletes, nor one whose pool is set back
// to its size after the grow for it.
func TestReplaceReportsAMachineAlreadyGone(t *testing.T) {
	replace := func(t *testing.T, f *fakeAKS, instance string) int {
		t.Helper()
		gone := 0
		if _, err := testProvider(f).ReplaceWithIntents(t.Context(), instance, removefirst.Intents{Gone: func() { gone++ }}); err != nil {
			t.Fatal(err)
		}
		return gone
	}
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		if gone := replace(t, f, testInstance(7)); gone != 1 || len(f.calls) != 0 {
			t.Fatalf("not listed: gone %d, calls %q", gone, f.calls)
		}
		if gone := replace(t, f, testInstance(0)); gone != 0 {
			t.Fatalf("deleted by this call: gone %d, calls %q", gone, f.calls)
		}
		f = newFake(2)
		if err := f.WritePool(t.Context(), testPool, mustPool(t, f), 3, map[string]string{"team": "ml", replacingTag: testMachine(0).Name + ":2"}); err != nil {
			t.Fatal(err)
		}
		if err := f.DeleteMachines(t.Context(), testPool, []string{testMachine(0).Name}); err != nil {
			t.Fatal(err)
		}
		f.finishDeletes()
		f.calls = nil
		if err := testProvider(f).Replace(t.Context(), testInstance(0)); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 || f.tags[replacingTag] == "" {
			t.Fatalf("cleared tag without a pinned name: %v, calls %q", err, f.calls)
		}
	})
}

func mustPool(t *testing.T, f *fakeAKS) pool {
	t.Helper()
	p, err := f.Pool(t.Context(), testPool)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The machine listed new once a fixed-size pool was grown is the one that
// replaced the deleted machine; nothing is named when this call did not grow
// the pool, the pool is too large to compare, or the delete failed.
func TestReplaceNamedNamesTheOneNewMachine(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		got, err := testProvider(f).ReplaceNamed(t.Context(), testInstance(1))
		if err != nil {
			t.Fatal(err)
		}
		if want := testMachine(3).providerID(); got != want {
			t.Fatalf("named %q, want %q", got, want)
		}
		// The node's providerID as AKS sets it: the resource group in lower case.
		if node := "azure://" + testInstance(3); !strings.EqualFold(got, node) {
			t.Fatalf("named %q, the node carries %q", got, node)
		}

		cases := map[string]func(t *testing.T, f *fakeAKS){
			"autoscaled pool": func(_ *testing.T, f *fakeAKS) { f.autoscaling = true },
			"retry after the pool was grown": func(t *testing.T, f *fakeAKS) {
				if err := f.WritePool(t.Context(), testPool, mustPool(t, f), 4, map[string]string{"team": "ml", replacingTag: testMachine(1).Name + ":3"}); err != nil {
					t.Fatal(err)
				}
			},
		}
		for name, setup := range cases {
			t.Run(name, func(t *testing.T) {
				f := newFake(3)
				setup(t, f)
				got, err := testProvider(f).ReplaceNamed(t.Context(), testInstance(1))
				var want error
				if !f.autoscaling {
					want = cloud.ErrNeedsOperator
				}
				if !errors.Is(err, want) || got != "" {
					t.Fatalf("named %q, %v", got, err)
				}
			})
		}

		t.Run("pool above the limit", func(t *testing.T) {
			f := newFake(resizediff.MaxMembers + 1)
			got, err := testProvider(f).ReplaceNamed(t.Context(), testInstance(1))
			if err != nil || got != "" {
				t.Fatalf("named %q, %v", got, err)
			}
		})
		t.Run("delete failed", func(t *testing.T) {
			f := newFake(3)
			f.deleteErr = errors.New("500")
			got, err := testProvider(f).ReplaceNamed(t.Context(), testInstance(1))
			if err == nil || got != "" {
				t.Fatalf("named %q, %v", got, err)
			}
		})
	})
}

func TestFailedDeleteIntentLeavesGrownPoolAndTargetIntact(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		wantErr := errors.New("intent write failed")
		_, err := testProvider(f).ReplaceNamedWithIntent(t.Context(), testInstance(0), func(pool, machine, successor string) error {
			if pool != testPool || machine != testMachine(0).Name || successor == "" || f.count != 3 {
				t.Fatalf("unexpected delete intent: pool=%s machine=%s successor=%s size=%d", pool, machine, successor, f.count)
			}
			return wantErr
		})
		if !errors.Is(err, wantErr) || len(f.calls) != 1 || !slices.Contains(f.machines, testMachine(0)) {
			t.Fatalf("error=%v calls=%v machines=%v", err, f.calls, f.machines)
		}
	})
}

func TestRefusalAfterGrowthEvidence(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tc := range []struct {
			name      string
			autoscale bool
			cause     error
			wantHold  bool
		}{
			{"fixed", false, refused(armAnswer(http.StatusForbidden, "AuthorizationFailed")), true},
			{"autoscaled", true, refused(armAnswer(http.StatusForbidden, "AuthorizationFailed")), false},
			{"uncertain", false, context.DeadlineExceeded, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFake(2)
				f.autoscaling, f.deleteErr = tc.autoscale, tc.cause
				var candidate string
				_, err := testProvider(f).ReplaceWithIntents(t.Context(), testInstance(0), removefirst.Intents{
					Delete: func(_, _, added string) error { candidate = added; return nil },
				})
				var growth *removefirst.RefusedAfterGrow
				if !errors.Is(err, tc.cause) || errors.As(err, &growth) != tc.wantHold {
					t.Fatalf("error %v, hold %v", err, tc.wantHold)
				}
				if tc.wantHold && (growth.GrownSize != 3 || growth.CurrentSize != 3 || candidate != testMachine(2).providerID()) {
					t.Fatalf("evidence %#v, candidate %q", growth, candidate)
				}
				want := []string{"delete " + testMachine(0).Name}
				if !tc.autoscale {
					want = append([]string{`write count=3 tag="` + testMachine(0).Name + `:2"`}, want...)
				}
				if !slices.Equal(f.calls, want) {
					t.Fatalf("calls %v", f.calls)
				}
			})
		}
	})
}
