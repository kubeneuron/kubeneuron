// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/cloudtest"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestSuccessorConformance(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		cloudtest.SuccessorConformance(t, cloudtest.SuccessorCase{Offline: &Provider{},
			Instance: testInstance(1),
			New: func(*testing.T) (cloud.SuccessorProvider, cloudtest.SuccessorCloud) {
				f := newFake(3)
				return testProvider(f), f
			},
		})
	})
}

// prepare runs PrepareSuccessor until the wanted phase, or fails.
func prepare(t *testing.T, p *Provider, s cloud.Successor, want cloud.SuccessorPhase) cloud.Successor {
	t.Helper()
	for range 3 {
		next, err := p.PrepareSuccessor(t.Context(), s)
		if err != nil {
			t.Fatalf("prepare from %q: %v", s.Phase, err)
		}
		s = next
		if s.UnrequestedPlan() {
			s.RequestedAt = time.Now().UTC()
		}
		if s.Phase == want {
			return s
		}
	}
	t.Fatalf("phase %q, want %q", s.Phase, want)
	return s
}

func newOperation() cloud.Successor {
	return cloud.Successor{Operation: "inc-1-a1", Instance: testInstance(1)}
}

// The pool grows by one with the operation's tag, the one new machine is the
// successor, and the replacement deletes only the old machine and leaves the
// pool at its size with only its own tags.
func TestAddFirstGrowsTheTaggedPoolAndRemovesTheOldMachine(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		if len(f.calls) != 0 || s.Pool != testPool || s.State[stateCount] != "3" {
			t.Fatalf("planning wrote %q; plan %+v", f.calls, s)
		}
		s = prepare(t, p, s, cloud.SuccessorRequested)
		if f.count != 4 || f.tags[successorTag] != poolmarker.SuccessorToken("inc-1-a1")+":3" || strings.Contains(f.tags[successorTag], "inc-1") || f.tags["team"] != "ml" {
			t.Fatalf("count=%d tags=%v after the request", f.count, f.tags)
		}
		s = prepare(t, p, s, cloud.SuccessorCreated)
		if want := "azure://" + testMachine(3).ResourceID; s.ProviderID != want {
			t.Fatalf("successor %q, want %q", s.ProviderID, want)
		}
		f.calls = nil
		if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if f.calls[0] != "delete "+testMachine(1).Name || f.count != 3 || slices.Contains(f.machines, testMachine(1)) {
			t.Fatalf("calls=%q count=%d machines=%v", f.calls, f.count, f.machines)
		}
		if _, tagged := f.tags[successorTag]; tagged || f.tags["team"] != "ml" {
			t.Fatalf("tags = %v", f.tags)
		}
		// A retry after the replacement finished does nothing.
		f.calls = nil
		if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil || len(f.calls) != 0 {
			t.Fatalf("retry: %v, calls %q", err, f.calls)
		}
	})
}

// A replacement whose tag could not be cleared after the delete has already
// removed the old machine. Releasing the operation afterwards must not remove
// the successor too: the pool would be left with neither.
func TestReleaseAfterTheOldMachineWasDeletedKeepsTheSuccessor(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		s = prepare(t, p, s, cloud.SuccessorRequested)
		s = prepare(t, p, s, cloud.SuccessorCreated)
		f.closeErr = errors.New("connection reset by peer")
		if err := p.ReplaceWithSuccessor(t.Context(), s); err == nil || errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("replace = %v, want an ordinary error after the delete", err)
		}
		if slices.Contains(f.machines, testMachine(1)) || f.count != 3 {
			t.Fatalf("count=%d machines=%v, want the old machine deleted", f.count, f.machines)
		}
		f.calls = nil
		err := p.ReleaseSuccessor(t.Context(), s)
		if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 ||
			f.count != 3 || !slices.ContainsFunc(f.machines, func(m machine) bool { return "azure://"+m.ResourceID == s.ProviderID }) {
			t.Fatalf("release = %v; calls=%q count=%d machines=%v, want the old machine gone and the successor kept", err, f.calls, f.count, f.machines)
		}
	})
}

// A delete of the pinned machine that may still run keeps the successor: a
// release while it runs, or after it ended, changes nothing.
func TestAddFirstReleaseWhileTheOldMachineIsDeletedKeepsTheSuccessor(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		s = prepare(t, p, s, cloud.SuccessorRequested)
		s = prepare(t, p, s, cloud.SuccessorCreated)
		f.slowDelete = true
		if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("replace = %v, want needs-operator while the delete runs", err)
		}
		f.calls = nil
		err := p.ReleaseSuccessor(t.Context(), s)
		if !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 {
			t.Fatalf("release while deleting = %v; calls=%q, want needs-operator and no write", err, f.calls)
		}
		f.finishDeletes()
		err = p.ReleaseSuccessor(t.Context(), s)
		if !errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 || f.count != 3 {
			t.Fatalf("release after the delete = %v; calls=%q count=%d, want the old machine gone and no write", err, f.calls, f.count)
		}
	})
}

// The observation follows the pool from the grown size to the replaced one,
// without the pinned machine's Node and without a write.
func TestObserveSuccessorReplacementFollowsTheDelete(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tc := range []struct {
			name  string
			shape func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor)
			want  addfirst.Observation
		}{
			{"grown, both listed", func(*testing.T, *fakeAKS, *Provider, cloud.Successor) {}, addfirst.Untouched},
			{"delete running", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				f.slowDelete = true
				_ = p.ReplaceWithSuccessor(t.Context(), s)
			}, addfirst.Deleting},
			{"back at its size, the machine still listed", func(_ *testing.T, f *fakeAKS, _ *Provider, _ cloud.Successor) {
				f.count--
			}, addfirst.Deleting},
			{"deleted, answer lost", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				f.LoseNextAnswer()
				_ = p.ReplaceWithSuccessor(t.Context(), s)
			}, addfirst.Settled},
			{"deleted, tag left", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				f.closeErr = errors.New("connection reset by peer")
				_ = p.ReplaceWithSuccessor(t.Context(), s)
			}, addfirst.Settled},
			{"replaced", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}, addfirst.Settled},
			{"pool failed", func(_ *testing.T, f *fakeAKS, _ *Provider, _ cloud.Successor) {
				f.state = "Failed"
			}, addfirst.Unknown},
			{"successor gone", func(_ *testing.T, f *fakeAKS, _ *Provider, _ cloud.Successor) {
				f.machines = f.machines[:3]
			}, addfirst.Unknown},
			{"tag removed by hand", func(_ *testing.T, f *fakeAKS, _ *Provider, _ cloud.Successor) {
				delete(f.tags, successorTag)
			}, addfirst.Unknown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				s = prepare(t, p, s, cloud.SuccessorRequested)
				s = prepare(t, p, s, cloud.SuccessorCreated)
				tc.shape(t, f, p, s)
				f.calls = nil
				// An honest fake runs on a delete whose answer was lost; until
				// it ends, the pool shows it deleting.
				for f.running != nil && !f.running.held {
					if got, err := p.ObserveSuccessorReplacement(t.Context(), s); err != nil || got != addfirst.Deleting || len(f.calls) != 0 {
						t.Fatalf("observation while the delete runs = %q, %v, calls %q; want deleting and no write", got, err, f.calls)
					}
				}
				got, err := p.ObserveSuccessorReplacement(t.Context(), s)
				if err != nil || got != tc.want || len(f.calls) != 0 {
					t.Fatalf("observation = %q, %v, calls %q; want %q and no write", got, err, f.calls, tc.want)
				}
			})
		}
	})
}

func TestAddFirstIsUnavailableOnAnAutoscaledPool(t *testing.T) {
	f := newFakeAKS(3)
	f.autoscaling = true
	p := testProvider(f)
	var refusal *cloud.PoolRefusal
	if err := p.CheckAddFirst(t.Context(), testInstance(1)); !errors.As(err, &refusal) || refusal.Code != cloud.PoolAutoscaled || !errors.Is(err, cloud.ErrAddFirstUnavailable) || !strings.Contains(err.Error(), "autoscaler") {
		t.Fatalf("CheckAddFirst = %v", err)
	}
	if _, err := p.PrepareSuccessor(t.Context(), newOperation()); !errors.Is(err, cloud.ErrAddFirstUnavailable) {
		t.Fatalf("plan = %v", err)
	}
	if err := testProvider(newFakeAKS(3)).CheckAddFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("fixed-size pool: %v", err)
	}
}

// A failed grow that left the count and list inconsistent needs an operator.
func TestAddFirstWithoutCapacityLeavesUnconfirmedSize(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		f.growErr = armFailure("OperationNotAllowed", "QuotaExceeded")
		p := testProvider(f)
		planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Fatalf("request = %v, want capacity", err)
		}
		f.calls = nil
		if err := p.ReleaseSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 || f.tags[successorTag] == "" {
			t.Fatalf("release on failed capacity: %v calls=%v tags=%v", err, f.calls, f.tags)
		}
	})
}

func TestAddFirstRefusesAPoolChangedSinceThePlan(t *testing.T) {
	f := newFakeAKS(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.machines = append(f.machines, testMachine(9))
	f.count = 4
	f.calls = nil
	if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrAddFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q; want a refusal without a write", err, f.calls)
	}
}

func TestAddFirstWithTwoNewMachinesNeedsAnOperator(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
		f.machines = append(f.machines, testMachine(9))
		if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("settle = %v, want needs-operator", err)
		}
		f.calls = nil
		if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
			t.Fatalf("release = %v, calls %q; want needs-operator and no change", err, f.calls)
		}
	})
}

func TestAddFirstReleaseDeletesOnlyTheSuccessor(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested), cloud.SuccessorCreated)
		f.calls = nil
		readErr := errors.New("machine list unavailable")
		f.onMachines = func() error { return readErr }
		if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, readErr) || errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 || f.count != 4 {
			t.Fatalf("failed list: err=%v calls=%q count=%d, want retry without deletion", err, f.calls, f.count)
		}
		f.onMachines = nil
		if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if f.calls[0] != "delete "+testMachine(3).Name || f.count != 3 || !slices.Contains(f.machines, testMachine(1)) {
			t.Fatalf("calls=%q count=%d machines=%v", f.calls, f.count, f.machines)
		}
		if _, tagged := f.tags[successorTag]; tagged {
			t.Fatalf("tags = %v", f.tags)
		}
	})
}

// A delete whose result is unknown is never retried blindly nor followed by
// a release of the successor.
func TestAddFirstUnknownDeleteNeedsAnOperator(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested), cloud.SuccessorCreated)
		f.deleteErr = errors.New("context deadline exceeded")
		if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("replace = %v, want needs-operator", err)
		}
	})
}

// One replacement per pool: an add-first operation and a remove-first
// replacement never run on the same pool together.
func TestAddFirstAndRemoveFirstShareThePool(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		f.tags[replacingTag] = testMachine(0).Name + ":3"
		f.calls = nil
		if _, err := p.PrepareSuccessor(t.Context(), planned); err == nil || len(f.calls) != 0 {
			t.Fatalf("request during a remove-first replacement = %v, calls %q", err, f.calls)
		}
		delete(f.tags, replacingTag)
		prepare(t, p, planned, cloud.SuccessorRequested)
		f.calls = nil
		if err := p.Replace(t.Context(), testInstance(0)); err == nil || len(f.calls) != 0 {
			t.Fatalf("remove-first during an add-first operation = %v, calls %q", err, f.calls)
		}
	})
}

// A requested operation whose tag is gone reached AKS: unless the pool is
// exactly as planned, that needs an operator, not a quiet "nothing to do".
func TestAddFirstReleaseWithoutItsTagNeedsAnOperator(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
		delete(f.tags, successorTag)
		f.calls = nil
		if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
			t.Fatalf("release = %v, calls %q; want needs-operator and no change", err, f.calls)
		}
	})
}

// A release that deleted the successor but failed to drop the tag finishes
// on the next call.
func TestAddFirstReleaseFinishesAfterTheTagWriteFailed(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested), cloud.SuccessorCreated)
		if err := f.DeleteMachines(t.Context(), testPool, []string{testMachine(3).Name}); err != nil {
			t.Fatal(err)
		}
		if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
			t.Fatalf("release after the delete: %v", err)
		}
		if _, tagged := f.tags[successorTag]; tagged || f.count != 3 {
			t.Fatalf("count=%d tags=%v", f.count, f.tags)
		}
		if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
			t.Fatalf("release once closed: %v", err)
		}
	})
}

// A pool that failed without adding a machine is a capacity failure the
// release cannot undo automatically while the pool is failed.
func TestAddFirstFailedPoolWithoutANewMachineIsCapacity(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		f.HoldNextRequest()
		s = prepare(t, p, s, cloud.SuccessorRequested)
		f.failRunning()
		if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrReplacementCapacity) {
			t.Fatalf("settle = %v, want capacity", err)
		}
		f.calls = nil
		if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 || f.tags[successorTag] == "" {
			t.Fatalf("release on failed pool: %v calls=%v tags=%v", err, f.calls, f.tags)
		}

		f = newFake(3)
		p = testProvider(f)
		s = prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
		f.state = "Failed"
		if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
			t.Fatalf("settle with a new machine = %v, want needs-operator", err)
		}
	})
}

func TestAddFirstRefusesMultizoneBeforeGrowth(t *testing.T) {
	f := newFakeAKS(3)
	f.zones = []string{"1"}
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	// Resume the state shape saved before placement policies existed.
	s.State = map[string]string{stateMachine: s.State[stateMachine], stateCount: s.State[stateCount], stateMembers: s.State[stateMembers]}
	f.zones = []string{"2", "1"}
	refused := func(err error) {
		t.Helper()
		var refusal *cloud.PoolRefusal
		if !errors.As(err, &refusal) || refusal.Code != cloud.PoolMultiZone || refusal.Reason != "AKS chooses the zone of a new node in this pool" {
			t.Fatalf("expected multi-zone refusal: %v", err)
		}
	}
	refused(p.CheckAddFirst(t.Context(), testInstance(1)))
	_, err := p.PrepareSuccessor(t.Context(), newOperation())
	refused(err)
	s.RequestedAt = time.Now()
	_, err = p.PrepareSuccessor(t.Context(), s)
	refused(err)
	if f.requests != 0 || len(f.calls) != 0 {
		t.Fatalf("unexpected cloud writes: %v", f.calls)
	}
}

func TestAnyPoolZoneRechecksAutoscalingBeforeGrowth(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		f.zones = []string{"2", "1"}
		p := testProvider(f)
		var zones []string
		if err := p.CheckAddFirstInZone(t.Context(), testInstance(1), "AnyPoolZone", &zones); err != nil {
			t.Fatal(err)
		}
		if strings.Join(zones, ",") != "1,2" {
			t.Fatalf("configured zones: %v", zones)
		}
		s := newOperation()
		s.State = map[string]string{"successor_zone": "AnyPoolZone"}
		s = prepare(t, p, s, cloud.SuccessorPlanned)
		f.autoscaling = true
		s.RequestedAt = time.Now()
		_, err := p.PrepareSuccessor(t.Context(), s)
		var refusal *cloud.PoolRefusal
		if !errors.As(err, &refusal) || refusal.Code != cloud.PoolAutoscaled || f.requests != 0 {
			t.Fatalf("autoscaled pool: err=%v requests=%d", err, f.requests)
		}
		f.autoscaling = false
		s = prepare(t, p, s, cloud.SuccessorRequested)
		prepare(t, p, s, cloud.SuccessorCreated)
	})
}

// A matching token can recover a lost response only in the planned pool.
func TestPrepareSuccessorChecksPoolBeforeAcceptingTag(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tc := range []struct {
			phase cloud.SuccessorPhase
			busy  bool
		}{
			{cloud.SuccessorPlanned, false},
			{cloud.SuccessorRequested, false},
			{cloud.SuccessorRequested, true},
		} {
			phase := tc.phase
			name := string(phase)
			if tc.busy {
				name += "-updating"
			}
			t.Run(name, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorRequested)
				f.calls = nil
				s.Phase = phase
				if tc.busy {
					f.state = "Updating"
				}
				for _, pool := range []string{"other", ""} {
					s.Pool = pool
					got, err := p.PrepareSuccessor(t.Context(), s)
					if !errors.Is(err, cloud.ErrNeedsOperator) || got.Phase != phase || len(f.calls) != 0 {
						t.Errorf("saved pool %q: phase %s, err %v, writes %v", pool, got.Phase, err, f.calls)
					}
				}
				s.Pool = strings.ToUpper(testPool)
				want := cloud.SuccessorRequested
				if phase == cloud.SuccessorRequested && !tc.busy {
					want = cloud.SuccessorCreated
				}
				got, err := p.PrepareSuccessor(t.Context(), s)
				if err != nil || got.Phase != want || len(f.calls) != 0 {
					t.Fatalf("same pool: phase %s, err %v, writes %v", got.Phase, err, f.calls)
				}
			})
		}
	})
}
