// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestAKSGuardSavedGrow(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, test := range []string{"retry-control", "retry-held", "retry-foreign-count", "retry-short-list", "retry-auto", "retry-foreign-name-control", "settle-control", "settle-foreign-count"} {
			t.Run(test, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				ctx := t.Context()
				stop := errors.New("interrupt after intent")
				var g removefirst.Grow
				instance := testInstance(1)
				name := testMachine(1).Name
				_, err := p.ReplaceWithIntents(ctx, instance, removefirst.Intents{
					Resume: func(saved removefirst.Grow) { g = saved },
					Grow:   func(saved removefirst.Grow) error { g = saved; return nil },
					Delete: func(pool, machine, successor string) error {
						if pool != g.Pool || machine != g.Machine || machine != name {
							t.Fatal("bad intent")
						}
						return stop
					},
				})
				if !errors.Is(err, stop) || len(f.machines) != 4 || f.tags[replacingTag] != g.Marker || g.Before != 3 {
					t.Fatalf("setup: %v,%+v", err, g)
				}
				f.calls = nil
				switch test {
				case "retry-foreign-count":
					f.tags[replacingTag] = marker(name, 2)
					f.count = 3
					f.machines = f.machines[:3]
				case "retry-short-list":
					f.machines = f.machines[:3]
				case "retry-auto":
					delete(f.tags, replacingTag)
					f.autoscaling = true
				case "retry-foreign-name-control":
					f.tags[replacingTag] = marker(testMachine(2).Name, 3)
				case "settle-control", "settle-foreign-count":
					f.machines = append(f.machines[:1], f.machines[2:]...)
					f.count = 3
					if test == "settle-foreign-count" {
						f.tags[replacingTag] = marker(name, 2)
						f.count = 2
						f.machines = f.machines[:2]
					}
					live := f.tags[replacingTag]
					obs, err := p.ObserveRemoveFirstDelete(ctx, instance, testPool, name)
					if err != nil || obs != removefirst.Deleted {
						t.Fatalf("observation %v %v", obs, err)
					}
					res, err := p.SettleGrownPool(ctx, testPool, name, instance, g)
					t.Logf("saved=%s live=%s result=%+v error=%v calls=%v", g.Marker, live, res, err, f.calls)
					if test == "settle-control" {
						if err != nil || !res.Untagged {
							t.Error("control did not settle")
						}
					} else if !errors.Is(err, removefirst.ErrTargetChanged) || len(f.calls) != 0 || f.tags[replacingTag] != live {
						t.Error("cleared a different marker")
					}
					return
				}
				obs, err := p.ObserveRemoveFirstDelete(ctx, instance, testPool, name)
				if err != nil || obs != removefirst.Listed {
					t.Fatalf("observation %v %v", obs, err)
				}
				live := f.tags[replacingTag]
				growth, err := p.ObserveRemoveFirstGrow(ctx, g)
				if err != nil {
					t.Fatal(err)
				}
				oldCount, n := f.count, len(f.machines)
				records := 0
				err = p.DeleteListedMachine(ctx, instance, testPool, name, g, func() error {
					records++
					if test == "retry-held" {
						return stop
					}
					return nil
				})
				t.Logf("saved=%s live=%s grow check=%q count=%d listed=%d err=%v calls=%v count after=%d", g.Marker, live, growth.State, oldCount, n, err, f.calls, f.count)
				if test == "retry-held" {
					if !errors.Is(err, stop) || records != 1 || len(f.calls) != 0 {
						t.Error("held retry sent or skipped the record")
					}
				} else if test == "retry-control" {
					if err != nil || records != 1 || len(f.calls) != 1 {
						t.Error("matching retry did not delete")
					}
				} else if !errors.Is(err, removefirst.ErrTargetChanged) || records != 0 || len(f.calls) != 0 {
					t.Error("changed pool got delete")
				}
			})
		}
	})
}

type poolUnavailableAfterDelete struct {
	*fakeAKS
	sent bool
}

func (f *poolUnavailableAfterDelete) Pool(ctx context.Context, n string) (pool, error) {
	if f.sent {
		return pool{}, errors.New("post-delete pool unavailable")
	}
	return f.fakeAKS.Pool(ctx, n)
}

func (f *poolUnavailableAfterDelete) DeleteMachines(ctx context.Context, n string, names []string) error {
	f.sent = true
	f.calls = append(f.calls, "accepted "+names[0])
	return nil
}

func TestAKSGuardCancellation(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, test := range []string{"restore-control", "restore-missing-planned-member", "restore-missing-at-target", "restore-external-count", "renamed-successor", "unreadable-pool-after-delete", "created-missing-planned-member", "created-control", "malformed-remove-marker"} {
			t.Run(test, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				if test == "malformed-remove-marker" {
					s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
					f.tags[replacingTag] = "malformed"
					_, err := p.PrepareSuccessor(t.Context(), s)
					if err == nil || len(f.calls) != 0 {
						t.Errorf("nonempty malformed remove marker, grow calls=%v err=%v tags=%v", f.calls, err, f.tags)
					}
					return
				}
				phase := cloud.SuccessorCreated
				if test[:7] == "restore" {
					phase = cloud.SuccessorRequested
					f.growsMachine = false
				}
				s := prepare(t, p, newOperation(), phase)
				f.calls = nil
				switch test {
				case "restore-control":
					f.count = 3
				case "restore-missing-planned-member":
					f.machines = f.machines[:2]
					f.count = 2
				case "restore-missing-at-target":
					f.machines = f.machines[:2]
				case "restore-external-count":
					f.count = 5
				case "renamed-successor":
					f.machines[3].Name = testMachine(77).Name
				case "unreadable-pool-after-delete":
					p.api = &poolUnavailableAfterDelete{fakeAKS: f}
				case "created-missing-planned-member":
					f.machines = append(f.machines[:2], f.machines[3:]...)
				}
				pre, n := f.count, len(f.machines)
				err := p.ReleaseSuccessor(t.Context(), s)
				t.Logf("before=%d listed=%d err=%v calls=%v count after=%d marker left=%v", pre, n, err, f.calls, f.count, f.tags[successorTag] != "")
				switch test {
				case "restore-control", "created-control":
					if err != nil || f.count != 3 || f.tags[successorTag] != "" {
						t.Error("control failed")
					}
				case "unreadable-pool-after-delete":
					if !errors.Is(err, cloud.ErrNeedsOperator) {
						t.Errorf("accepted removal, failed pool read, needs-operator missing")
					}
				default:
					if err == nil || len(f.calls) != 0 {
						t.Error("changed pool got mutation")
					}
				}
			})
		}
	})
}

func TestAKSGuardResumeMarker(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(2)
		old := testMachine(0)
		grow(f, marker(old.Name, 2))
		var saved removefirst.Grow
		stop := errors.New("stop after saving the delete intent")
		_, err := testProvider(f).ReplaceWithIntents(t.Context(), testInstance(0), removefirst.Intents{
			Resume: func(g removefirst.Grow) { saved = g },
			Delete: func(pool, machine, _ string) error {
				if saved.Pool != pool || saved.Machine != machine || saved.Marker != marker(old.Name, 2) || saved.Before != 2 || saved.Target != 3 {
					t.Fatalf("missing marker at delete intent: %+v", saved)
				}
				return stop
			}})
		if !errors.Is(err, stop) || len(f.calls) != 0 {
			t.Fatalf("err=%v calls=%v", err, f.calls)
		}
	})
}
