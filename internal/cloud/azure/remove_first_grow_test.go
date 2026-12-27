// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The grow is handed to the caller before it is sent, with the size read
// and the absolute target; a failed record sends nothing.
func TestReplaceRecordsTheGrowBeforeSendingIt(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		target := testMachine(1)
		var got []removefirst.Grow
		wantErr := errors.New("record failed")
		_, err := testProvider(f).ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
			Grow:   func(g removefirst.Grow) error { got = append(got, g); return wantErr },
			Delete: func(string, string, string) error { t.Fatal("delete intent before the grow"); return nil },
		})
		want := removefirst.Grow{Snapshot: membership{Original: f.machines}.encode(), Pool: testPool, Machine: target.Name, Before: 3, Target: 4, Marker: target.Name + ":3"}
		if !errors.Is(err, wantErr) || len(got) != 1 || got[0] != want || len(f.calls) != 0 || f.count != 3 {
			t.Fatalf("err=%v grows=%+v calls=%v count=%d", err, got, f.calls, f.count)
		}

		// Recorded, the grow is sent and the delete intent follows.
		var deletes int
		_, err = testProvider(f).ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
			Grow:   func(removefirst.Grow) error { return nil },
			Delete: func(string, string, string) error { deletes++; return nil },
		})
		if err != nil || deletes != 1 || f.count != 3 || slices.Contains(f.machines, target) {
			t.Fatalf("err=%v deletes=%d count=%d machines=%v", err, deletes, f.count, f.machines)
		}
	})
}

// A retry of a pool already grown for the machine records no second grow,
// also while the grow still runs.
func TestReplaceRecordsNoGrowForAPoolAlreadyGrown(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		f.LoseNextAnswer()
		p := testProvider(f)
		if err := p.Replace(t.Context(), testInstance(0)); err == nil {
			t.Fatal("lost answer reported success")
		}
		err := whileBusy(f, func() error {
			_, err := p.ReplaceWithIntents(t.Context(), testInstance(0), removefirst.Intents{
				Grow:   func(removefirst.Grow) error { t.Fatal("recorded a second grow"); return nil },
				Delete: func(string, string, string) error { return nil },
			})
			return err
		})
		if !errors.Is(err, cloud.ErrNeedsOperator) || f.requests != 1 || f.count != 3 || !slices.Contains(f.machines, testMachine(0)) {
			t.Fatalf("err=%v grow requests=%d count=%d", err, f.requests, f.count)
		}
	})
}

func TestObserveRemoveFirstGrow(t *testing.T) {
	g := removefirst.Grow{Pool: testPool, Machine: testMachine(0).Name, Before: 2, Target: 3, Marker: testMachine(0).Name + ":2"}
	for _, tc := range []struct {
		name  string
		setup func(f *fakeAKS)
		want  removefirst.GrowState
		size  int32
	}{
		{"not sent", func(*fakeAKS) {}, removefirst.GrowNotApplied, 2},
		{"applied", func(f *fakeAKS) { grow(f, g.Marker) }, removefirst.GrowApplied, 3},
		{"applied, machine not listed yet", func(f *fakeAKS) { grow(f, g.Marker); f.machines = f.machines[:2] }, removefirst.GrowUnknown, 3},
		{"busy", func(f *fakeAKS) { f.state = "Scaling" }, removefirst.GrowUnknown, 0},
		{"failed", func(f *fakeAKS) { grow(f, g.Marker); f.state = "Failed" }, removefirst.GrowChanged, 0},
		{"another tag", func(f *fakeAKS) { grow(f, testMachine(1).Name+":2") }, removefirst.GrowChanged, 3},
		{"resized by someone else", func(f *fakeAKS) { f.count = 5 }, removefirst.GrowChanged, 5},
		{"tagged at another size", func(f *fakeAKS) { grow(f, g.Marker); f.count = 4 }, removefirst.GrowChanged, 4},
		{"autoscaled", func(f *fakeAKS) { f.autoscaling = true }, removefirst.GrowChanged, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAKS(2)
			tc.setup(f)
			obs, err := testProvider(f).ObserveRemoveFirstGrow(t.Context(), g)
			if err != nil || obs.State != tc.want || obs.Size != tc.size || len(f.calls) != 0 {
				t.Fatalf("obs=%+v err=%v writes=%v; want %q size %d", obs, err, f.calls, tc.want, tc.size)
			}
		})
	}
}

func savedTwo() removefirst.Grow {
	old := testMachine(0)
	return removefirst.Grow{Pool: testPool, Machine: old.Name, Before: 2, Target: 3, Marker: marker(old.Name, 2), Snapshot: membership{Original: []machine{old, testMachine(1)}, New: testMachine(2)}.encode()}
}

func retrySaved(t *testing.T, p *Provider) {
	t.Helper()
	g := savedTwo()
	if err := p.DeleteListedMachine(t.Context(), testInstance(0), testPool, g.Machine, g, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if res, err := p.SettleGrownPool(t.Context(), testPool, g.Machine, testInstance(0), g); err != nil || !res.Untagged {
		t.Fatalf("settle: %+v %v", res, err)
	}
}

// grow puts the pool one machine larger with the replacing tag value.
func grow(f *fakeAKS, value string) {
	f.count++
	f.machines = append(f.machines, testMachine(f.next))
	f.next++
	f.tags[replacingTag] = value
}

func TestSettleGrownPool(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		old := testMachine(0)
		t.Run("back to size", func(t *testing.T) {
			f := newFake(2)
			grow(f, old.Name+":2")
			f.machines, f.count = f.machines[1:], 2
			res, err := testProvider(f).SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, savedTwo())
			if _, tagged := f.tags[replacingTag]; err != nil || tagged || res.Extra || !res.Untagged || f.tags["team"] != "ml" {
				t.Fatalf("res=%+v err=%v tags=%v", res, err, f.tags)
			}
		})
		for _, cause := range []error{errors.New("lost reply"), cloud.ErrNeedsOperator} {
			t.Run("tag clear "+cause.Error(), func(t *testing.T) {
				f := newFake(2)
				grow(f, old.Name+":2")
				f.machines, f.count = f.machines[1:], 2
				f.closeErr = cause
				res, err := testProvider(f).SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, savedTwo())
				if !errors.Is(err, removefirst.ErrTagClearUnconfirmed) || !errors.Is(err, cause) || errors.Is(err, removefirst.ErrTargetChanged) || res.Confirmed || res.Untagged || len(f.calls) != 1 || f.tags[replacingTag] != savedTwo().Marker {
					t.Fatalf("res=%+v err=%v calls=%v tags=%v", res, err, f.calls, f.tags)
				}
				// A later read can prove the write succeeded despite the lost reply.
				delete(f.tags, replacingTag)
				res, err = testProvider(f).SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, savedTwo())
				if err != nil || !res.Confirmed || res.Untagged || len(f.calls) != 1 {
					t.Fatalf("res=%+v err=%v calls=%v", res, err, f.calls)
				}
			})
		}
		t.Run("one node more", func(t *testing.T) {
			f := newFake(2)
			grow(f, old.Name+":2")
			f.machines = f.machines[1:]
			res, err := testProvider(f).SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, savedTwo())
			if !errors.Is(err, cloud.ErrNeedsOperator) || !res.Extra || res.Size != 3 || len(f.calls) != 0 {
				t.Fatalf("res=%+v err=%v calls=%v", res, err, f.calls)
			}
		})
		t.Run("another machine's tag", func(t *testing.T) {
			f := newFake(2)
			grow(f, testMachine(1).Name+":2")
			res, err := testProvider(f).SettleGrownPool(t.Context(), testPool, old.Name, old.ResourceID, savedTwo())
			if !errors.Is(err, cloud.ErrNeedsOperator) || res != (removefirst.SettleResult{}) || len(f.calls) != 0 {
				t.Fatalf("res=%+v err=%v calls=%v", res, err, f.calls)
			}
		})
	})
}

// A rejected initial request is a refusal; capacity codes still read through.
func TestRefusedKeepsCapacityCodes(t *testing.T) {
	err := refused(armFailure("BadRequest", "QuotaExceeded"))
	if !errors.Is(err, removefirst.ErrRefused) || capacityFailure(err) == nil {
		t.Fatalf("err=%v", err)
	}
	if plain := errors.New("context deadline exceeded"); refused(plain) != plain {
		t.Fatal("a lost answer was read as a refusal")
	}
}

func TestRecoverRemoveFirstGrowFromTag(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		old := testMachine(0).Name
		g := removefirst.Grow{Pool: testPool, Machine: old}
		for _, tc := range []struct {
			name  string
			setup func(*fakeAKS)
			want  removefirst.GrowState
		}{
			{"resumed", func(f *fakeAKS) { grow(f, marker(old, 2)) }, removefirst.GrowApplied},
			{"other machine", func(f *fakeAKS) { grow(f, marker(testMachine(1).Name, 2)) }, removefirst.GrowChanged},
			{"wrong count", func(f *fakeAKS) { grow(f, marker(old, 1)) }, removefirst.GrowChanged},
			{"missing tag", func(*fakeAKS) {}, removefirst.GrowChanged},
			{"busy", func(f *fakeAKS) { grow(f, marker(old, 2)); f.state = "Scaling" }, removefirst.GrowUnknown},
			{"autoscaled", func(f *fakeAKS) { f.autoscaling = true }, removefirst.GrowNotApplied},
			{"now autoscaled", func(f *fakeAKS) { grow(f, marker(old, 2)); f.autoscaling = true }, removefirst.GrowChanged},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFake(2)
				tc.setup(f)
				obs, err := testProvider(f).ObserveRemoveFirstGrow(t.Context(), g)
				if err != nil || obs.State != tc.want || len(f.calls) != 0 {
					t.Fatalf("obs=%+v err=%v writes=%v", obs, err, f.calls)
				}
				if obs.State == removefirst.GrowApplied && (obs.Marker != marker(old, 2) || obs.Size != 3) {
					t.Fatalf("missing evidence: %+v", obs)
				}
			})
		}
	})
}
