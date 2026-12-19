// SPDX-License-Identifier: Apache-2.0

package safety

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A restored cooldown that ends later than the one the gate holds replaces
// it; an earlier or ended one changes nothing.
func TestRestoreCooldownsKeepsTheLaterEnd(t *testing.T) {
	now := time.Now()
	g := NewGate(Limits{})
	g.now = func() time.Time { return now }
	n1, n2 := types.Target{Node: "n1"}, types.Target{Node: "n2"}
	g.RecordCooldown(n1, "playbook:rig", time.Hour)
	g.RestoreCooldowns([]Cooldown{
		{Target: n1, Action: "playbook:rig", Until: now.Add(30 * time.Minute)},
		{Target: n2, Action: "playbook:rig", Until: now.Add(-time.Minute)},
		{Target: n2, Action: "playbook:other", Until: now.Add(2 * time.Hour)},
	})
	if got := g.CooldownRemaining(n1, "playbook:rig"); got != time.Hour {
		t.Fatalf("n1 cooldown = %s, want the hour it held", got)
	}
	if got := g.CooldownRemaining(n2, "playbook:rig"); got != 0 {
		t.Fatalf("n2 cooldown = %s, want none for an ended one", got)
	}
	if got := g.CooldownRemaining(n2, "playbook:other"); got != 2*time.Hour {
		t.Fatalf("n2 other cooldown = %s, want the restored two hours", got)
	}
}

// The store's history of a pair counts its reopens and the resolution not
// yet followed by an incident.
func TestRebuildCountsTheStoresHistory(t *testing.T) {
	now := time.Now()
	f := NewFlapDetector(3, time.Hour)
	f.now = func() time.Time { return now }
	n1 := types.Target{Node: "n1"}
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	f.Rebuild([]FlapHistory{
		{Target: n1, Class: types.ClassFellOffBus, Opened: at(-50), Resolved: at(-40)},
		{Target: n1, Class: types.ClassFellOffBus, Opened: at(-40), Resolved: at(-20)},
		{Target: n1, Class: types.ClassFellOffBus, Opened: at(-10), Resolved: at(-5)},
	})
	// Two reopens and a pending resolution: the next incident is the third.
	if flapping := f.RecordReopen(n1, types.ClassFellOffBus); !flapping {
		t.Fatalf("the next reopen does not flap; reopens %v pending %v", f.reopens, f.pendingResolve)
	}
}

// A resolution the detector holds is dropped when the store shows an
// incident of the pair opened after it, and kept otherwise; the longer list
// of reopens stays.
func TestRebuildMergesWithTheDetectorsState(t *testing.T) {
	now := time.Now()
	n1 := types.Target{Node: "n1"}
	key := targetKey(n1) + "|" + string(types.ClassFellOffBus)
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }

	f := NewFlapDetector(5, time.Hour)
	f.now = func() time.Time { return now }
	f.pendingResolve[key] = at(-30)
	f.reopens[key] = []time.Time{at(-45), at(-35), at(-31)}
	f.Rebuild([]FlapHistory{{Target: n1, Class: types.ClassFellOffBus, Opened: at(-20)}})
	if _, ok := f.pendingResolve[key]; ok {
		t.Fatal("a resolution followed by an incident in the store stayed pending")
	}
	if len(f.reopens[key]) != 3 {
		t.Fatalf("reopens = %v, want the detector's three", f.reopens[key])
	}

	f = NewFlapDetector(5, time.Hour)
	f.now = func() time.Time { return now }
	f.pendingResolve[key] = at(-5)
	f.Rebuild([]FlapHistory{{Target: n1, Class: types.ClassFellOffBus, Opened: at(-20), Resolved: at(-10)}})
	if got := f.pendingResolve[key]; !got.Equal(at(-5)) {
		t.Fatalf("pending = %v, want the detector's later resolution", got)
	}
}
