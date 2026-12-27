// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"testing"

	aks "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v9"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// A pool set to deallocate its machines gets no delete, and none is told as
// accepted.
func TestAKSAddFirstOnADeallocatingPoolTellsNoDelete(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete"}
		p := testProvider(f.fakeAKS)
		p.api = f
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		s = prepare(t, p, s, cloud.SuccessorRequested)
		s = prepare(t, p, s, cloud.SuccessorCreated)
		f.mode = "Deallocate"
		err := p.ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Sent: func() { t.Error("told as sent") }})
		if err == nil || f.deletes != 0 {
			t.Fatalf("replace = %v, requests=%d; want it stopped with no delete", err, f.deletes)
		}
	})
}

// A mode change between reading the pool and the delete can leave the
// original machine listed even though the pool returned to its old size.
type stoppingPool struct {
	*fakeAKS
	mode       aks.ScaleDownMode
	deletes    int
	unreadable bool
}

func (f *stoppingPool) Pool(ctx context.Context, name string) (pool, error) {
	p, err := f.fakeAKS.Pool(ctx, name)
	mode := f.mode
	p.raw.Properties.ScaleDownMode = &mode
	return p, err
}

func (f *stoppingPool) DeleteMachines(_ context.Context, _ string, _ []string) error {
	f.deletes++
	f.mode = "Deallocate"
	f.count--
	if f.unreadable {
		f.onMachines = func() error { return errors.New("list unavailable") }
	}
	return nil
}

func TestAKSCountAloneCannotConfirmRemoval(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tc := range []struct {
			name                 string
			addFirst, unreadable bool
		}{
			{"add-listed", true, false}, {"remove-listed", false, false},
			{"add-list-error", true, true}, {"remove-list-error", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete", unreadable: tc.unreadable}
				p := testProvider(f.fakeAKS)
				p.api = f
				var err error
				tag := replacingTag
				if tc.addFirst {
					tag = successorTag
					s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
					s = prepare(t, p, s, cloud.SuccessorRequested)
					s = prepare(t, p, s, cloud.SuccessorCreated)
					err = p.ReplaceWithSuccessor(t.Context(), s)
				} else {
					err = p.Replace(t.Context(), testInstance(1))
				}
				if err == nil || f.deletes != 1 || f.count != 3 || len(f.machines) != 4 || f.tags[tag] == "" {
					t.Fatalf("delete returned %v, requests=%d, count=%d listed=%d tag=%q", err, f.deletes, f.count, len(f.machines), f.tags[tag])
				}
			})
		}
	})
}

func TestAKSReleaseWithDeallocate(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tc := range []struct {
			name                                 string
			beforeRelease, oldDelete, unreadable bool
			wantDeletes                          int
		}{
			{"before release", true, false, false, 0},
			{"old machine stopped", false, true, false, 1},
			{"successor stopped", false, false, false, 1},
			{"unknown after release", false, false, true, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete", unreadable: tc.unreadable}
				p := testProvider(f.fakeAKS)
				p.api = f
				s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
				if tc.beforeRelease {
					f.mode = "Deallocate"
				}
				if tc.oldDelete && p.ReplaceWithSuccessor(t.Context(), s) == nil {
					t.Fatal("stopped old machine counted as gone")
				}
				err := p.ReleaseSuccessor(t.Context(), s)
				if !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) || f.deletes != tc.wantDeletes || f.tags[successorTag] == "" {
					t.Fatalf("release returned %v, requests=%d, tag=%q", err, f.deletes, f.tags[successorTag])
				}
			})
		}
	})
}

func TestAKSModeChangedBeforeGrowth(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, order := range []string{"add first", "remove first"} {
			t.Run(order, func(t *testing.T) {
				f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete"}
				p := testProvider(f.fakeAKS)
				p.api = f
				s := newOperation()
				if order == "add first" {
					s = prepare(t, p, s, cloud.SuccessorPlanned)
				} else if err := p.CheckRemoveFirst(t.Context(), s.Instance); err != nil {
					t.Fatal(err)
				}
				f.mode = "Deallocate"
				if order == "add first" {
					_, err := p.PrepareSuccessor(t.Context(), s)
					var refusal *cloud.PoolRefusal
					if !errors.As(err, &refusal) || refusal.Reason != deallocateRefusal {
						t.Fatalf("expected refusal before growth, got %v", err)
					}
				} else {
					err := p.Replace(t.Context(), s.Instance)
					var restriction *removefirst.PoolRestriction
					if !errors.As(err, &restriction) || restriction.Reason != deallocateRefusal {
						t.Fatalf("expected refusal before growth, got %v", err)
					}
				}
				if f.count != 3 || f.deletes != 0 || len(f.calls) != 0 || f.requests != 0 {
					t.Fatalf("count=%d deletes=%d calls=%v requests=%d", f.count, f.deletes, f.calls, f.requests)
				}
			})
		}
	})
}

func TestAKSModeChangedAfterGrowth(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		t.Run("add first", func(t *testing.T) {
			f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete"}
			p := testProvider(f.fakeAKS)
			p.api = f
			s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
			f.mode = "Deallocate"
			f.calls = nil
			if err := p.ReplaceWithSuccessor(t.Context(), s); err == nil || f.deletes != 0 || len(f.calls) != 0 || f.tags[successorTag] == "" {
				t.Fatalf("err=%v deletes=%d calls=%v tags=%v", err, f.deletes, f.calls, f.tags)
			}
		})
		t.Run("remove first resume", func(t *testing.T) {
			f := &stoppingPool{fakeAKS: newFake(3), mode: "Deallocate"}
			p := testProvider(f.fakeAKS)
			p.api = f
			m := testMachine(1).Name
			grow(f.fakeAKS, marker(m, 3))
			var intents int
			_, err := p.ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
				Grow: func(removefirst.Grow) error { t.Fatal("another grow"); return nil },
				Delete: func(pool, machine, _ string) error {
					if pool != testPool || machine != m {
						t.Fatalf("wrong target %s %s", pool, machine)
					}
					intents++
					return nil
				},
			})
			if err == nil || intents != 1 || f.deletes != 0 || len(f.calls) != 0 || f.tags[replacingTag] == "" {
				t.Fatalf("err=%v intents=%d deletes=%d calls=%v tags=%v", err, intents, f.deletes, f.calls, f.tags)
			}
		})
	})
}

// The saved ARM path disappeared, but the saved name is still listed.
// Neither the pool size nor a missing operation tag proves completion.
func TestAKSChangedPathDoesNotCloseSuccessor(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, tagged := range []bool{true, false} {
			f := newFake(3)
			p := testProvider(f)
			s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
			f.machines[1].ResourceID = testInstance(9)
			f.count = 3
			if !tagged {
				delete(f.tags, successorTag)
			}
			f.calls = nil
			err := p.ReplaceWithSuccessor(t.Context(), s)
			if !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
				t.Errorf("tagged=%v: got %v, writes %v", tagged, err, f.calls)
			}
			if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 {
				t.Errorf("tagged=%v: release got %v, writes %v", tagged, err, f.calls)
			}
		}
	})
}

type retaggedPool struct{ *fakeAKS }

func (f retaggedPool) DeleteMachines(ctx context.Context, name string, machines []string) error {
	if err := f.fakeAKS.DeleteMachines(ctx, name, machines); err != nil {
		return err
	}
	f.tags[successorTag] = poolmarker.SuccessorToken("other") + ":3"
	return nil
}

func TestAKSRecheckBeforeWrite(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		ctx := t.Context()
		t.Run("remove after growth", func(t *testing.T) {
			f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete"}
			p := testProvider(f.fakeAKS)
			p.api = f
			f.onMachines = func() error {
				if f.count == 4 {
					f.machines[1].ResourceID = testMachine(77).ResourceID
				}
				return nil
			}
			claimed := false
			_, err := p.ReplaceWithIntents(ctx, testInstance(1), removefirst.Intents{Delete: func(pool, machine, successor string) error { claimed = true; return nil }})
			if !claimed || !errors.Is(err, cloud.ErrNeedsOperator) || f.deletes != 0 || f.tags[replacingTag] == "" {
				t.Fatalf("intent=%t deletes=%d tags=%v err=%v", claimed, f.deletes, f.tags, err)
			}
		})
		t.Run("grow after planning", func(t *testing.T) {
			f := newFake(3)
			p := testProvider(f)
			s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
			f.machines[1].ResourceID = testMachine(77).ResourceID
			if _, err := p.PrepareSuccessor(ctx, s); !errors.Is(err, cloud.ErrNeedsOperator) || f.count != 3 || len(f.calls) != 0 {
				t.Fatalf("calls=%v count=%d err=%v", f.calls, f.count, err)
			}
		})
		t.Run("changed tag after removal", func(t *testing.T) {
			f := newFake(3)
			p := testProvider(f)
			p.api = retaggedPool{f}
			s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
			if err := p.ReleaseSuccessor(ctx, s); !errors.Is(err, cloud.ErrNeedsOperator) || f.tags[successorTag] != poolmarker.SuccessorToken("other")+":3" {
				t.Fatalf("tags=%v err=%v", f.tags, err)
			}
		})
		t.Run("successor under planned name", func(t *testing.T) {
			f := &stoppingPool{fakeAKS: newFake(3), mode: "Delete"}
			p := testProvider(f.fakeAKS)
			p.api = f
			s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
			f.mode = "Deallocate"
			tag := f.tags[successorTag]
			f.machines[2].ResourceID = f.machines[3].ResourceID
			f.machines = f.machines[:3]
			f.count = 3
			if err := p.ReleaseSuccessor(ctx, s); !errors.Is(err, cloud.ErrNeedsOperator) || f.tags[successorTag] != tag {
				t.Fatalf("tags=%v err=%v", f.tags, err)
			}
		})
		t.Run("mode before missing target", func(t *testing.T) {
			f := &stoppingPool{fakeAKS: newFake(3), mode: "Deallocate"}
			p := testProvider(f.fakeAKS)
			p.api = f
			f.machines[1].ResourceID = testMachine(77).ResourceID
			var r *removefirst.PoolRestriction
			if err := p.CheckRemoveFirst(ctx, testInstance(1)); !errors.As(err, &r) || !r.Notify || r.Reason != deallocateRefusal {
				t.Fatal(err)
			}
			var a *cloud.PoolRefusal
			if err := p.CheckAddFirst(ctx, testInstance(1)); !errors.As(err, &a) || a.Reason != deallocateRefusal {
				t.Fatal(err)
			}
		})
	})
}

func TestAKSSettlementRequiresBothIdentifiers(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, rename := range []bool{true, false} {
			f := newFake(3)
			old := f.machines[1]
			tag := marker(old.Name, 3)
			f.tags = map[string]string{replacingTag: tag}
			if rename {
				f.machines[1].Name = "renamed"
			} else {
				f.machines[1].ResourceID = testMachine(77).ResourceID
			}
			p := testProvider(f)
			if _, err := p.SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, removefirst.Grow{Pool: testPool, Machine: old.Name, Before: 3, Target: 4, Marker: tag, Snapshot: membership{Original: []machine{testMachine(0), old, testMachine(2)}, New: testMachine(3)}.encode()}); err == nil || f.tags[replacingTag] != tag {
				t.Fatalf("rename=%v tags=%v err=%v", rename, f.tags, err)
			}
		}
	})
}

func TestAKSRefuseMissingTargetAndForeignMarker(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		var r *removefirst.PoolRestriction
		if err := p.CheckRemoveFirst(t.Context(), testInstance(77)); !errors.As(err, &r) || !r.Notify || r.Reason != identityRefusal {
			t.Fatalf("refusal=%+v err=%v", r, err)
		}
		f.tags = map[string]string{replacingTag: marker(f.machines[2].Name, 2)}
		if err := p.DeleteListedMachine(t.Context(), testInstance(1), testPool, f.machines[1].Name, removefirst.Grow{Pool: testPool, Machine: f.machines[1].Name, Before: 2, Target: 3, Marker: marker(f.machines[1].Name, 2), Snapshot: membership{Original: f.machines[:2], New: f.machines[2]}.encode()}, func() error { return nil }); !errors.Is(err, removefirst.ErrTargetChanged) || len(f.calls) != 0 {
			t.Fatalf("err=%v calls=%v", err, f.calls)
		}
	})
}
