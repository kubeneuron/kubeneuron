// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// stage is the pool as the fake holds it, for a failure message.
func stage(f *fakeAKS, m machine) string {
	return fmt.Sprintf("pool %s at %d nodes, %s listed %t", f.state, f.count, m.Name, slices.Contains(f.machines, m))
}

// An add-first grow whose answer was lost runs on. The retry finds the
// operation's tag and sends no second request, and the successor is named
// only once the pool has settled, not when its machine is listed while the
// pool still scales.
func TestAnUnansweredAddFirstGrowRunsOn(t *testing.T) {
	f := newHonestAKS(3)
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.LoseNextAnswer()
	if _, err := p.PrepareSuccessor(t.Context(), s); err == nil || f.running == nil {
		t.Fatalf("request = %v, running %v; want a lost answer and the grow running on", err, f.running != nil)
	}
	for _, want := range []struct {
		machines int
		state    string
		phase    cloud.SuccessorPhase
	}{
		{3, "Scaling", cloud.SuccessorRequested},
		{4, "Scaling", cloud.SuccessorRequested},
		{4, "Succeeded", cloud.SuccessorCreated},
	} {
		if len(f.machines) != want.machines || f.state != want.state {
			t.Fatalf("pool %s with %d machines, want %s with %d", f.state, len(f.machines), want.state, want.machines)
		}
		next, err := p.PrepareSuccessor(t.Context(), s)
		if err != nil || next.Phase != want.phase {
			t.Fatalf("prepare from %q, pool %s with %d machines = %q, %v; want %q", s.Phase, want.state, want.machines, next.Phase, err, want.phase)
		}
		s = next
	}
	if f.requests != 1 || s.ProviderID != testMachine(3).providerID() {
		t.Fatalf("%d requests, successor %q; want one request and %s", f.requests, s.ProviderID, testMachine(3).Name)
	}
}

// A delete of the pinned machine whose answer was lost runs on: the pool
// Updating with the machine listed, then without it, then at its size, and
// only then Succeeded. Until it has ended, the replacement reads as
// deleting and a release keeps the successor without a write; then it reads
// as settled, and closing the replacement removes only its tag.
func TestAnUnansweredAddFirstDeleteRunsOn(t *testing.T) {
	f := newHonestAKS(3)
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested), cloud.SuccessorCreated)
	old := testMachine(1)
	f.LoseNextAnswer()
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || f.running == nil {
		t.Fatalf("replace = %v, running %v; want needs-operator for a delete whose result is unknown", err, f.running != nil)
	}
	f.calls = nil
	steps := 0
	for ; f.running != nil; steps++ {
		at := stage(f, old)
		if steps%2 == 0 {
			if got, err := p.ObserveSuccessorReplacement(t.Context(), s); err != nil || got != addfirst.Deleting {
				t.Fatalf("%s: observation %q, %v; want deleting", at, got, err)
			}
		} else if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) {
			t.Fatalf("%s: release = %v; want the successor kept while the delete runs", at, err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("%s: wrote %q while the delete runs", at, f.calls)
		}
	}
	if steps != 3 {
		t.Fatalf("the delete ran %d steps, want 3", steps)
	}
	if got, err := p.ObserveSuccessorReplacement(t.Context(), s); err != nil || got != addfirst.Settled {
		t.Fatalf("observation after the delete = %q, %v; want settled", got, err)
	}
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 {
		t.Fatalf("release after the delete = %v, calls %q; want the successor kept", err, f.calls)
	}
	tags := maps.Clone(f.tags)
	delete(tags, successorTag)
	if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil || !slices.Equal(f.calls, []string{`write count=3 tag=""`}) ||
		!maps.Equal(f.tags, tags) || f.count != 3 || slices.Contains(f.machines, old) {
		t.Fatalf("closing = %v, calls %q, tags %v, %s; want only the tag removed", err, f.calls, f.tags, stage(f, old))
	}
}

// A remove-first grow whose answer was lost runs on. The retry waits while
// the pool scales and never grows it again; the machine is deleted once the
// new one is listed in the settled pool.
func TestAnUnansweredRemoveFirstGrowRunsOn(t *testing.T) {
	f := newHonestAKS(2)
	p := testProvider(f)
	target := testMachine(0)
	f.LoseNextAnswer()
	if err := p.Replace(t.Context(), testInstance(0)); err == nil || f.running == nil {
		t.Fatalf("replace = %v, running %v; want a lost answer and the grow running on", err, f.running != nil)
	}
	if err := p.Replace(t.Context(), testInstance(0)); err == nil || !strings.Contains(err.Error(), "is busy") {
		t.Fatalf("retry while the pool scales = %v, want busy", err)
	}
	g := removefirst.Grow{Pool: testPool, Machine: target.Name, Before: 2, Target: 3, Marker: marker(target.Name, 2)}
	for f.running != nil {
		at := stage(f, target)
		if obs, err := p.ObserveRemoveFirstGrow(t.Context(), g); err != nil || obs.State != removefirst.GrowUnknown {
			t.Fatalf("%s: grow observation %+v, %v; want unknown while the pool scales", at, obs, err)
		}
	}
	if obs, err := p.ObserveRemoveFirstGrow(t.Context(), g); err != nil || obs.State != removefirst.GrowApplied {
		t.Fatalf("grow observation once settled = %+v, %v; want applied", obs, err)
	}
	if err := p.Replace(t.Context(), testInstance(0)); err != nil {
		t.Fatal(err)
	}
	want := []string{`write count=3 tag="` + marker(target.Name, 2) + `"`, "delete " + target.Name, `write count=2 tag=""`}
	if _, tagged := f.tags[replacingTag]; tagged || !slices.Equal(f.calls, want) || f.count != 2 || slices.Contains(f.machines, target) {
		t.Fatalf("calls %q, tags %v, %s; want %q", f.calls, f.tags, stage(f, target), want)
	}
}

// A remove-first delete whose answer was lost runs on. While it does, the
// machine reads as listed and then as deleted, never as another one; its
// node's cloud repair cannot be excluded, so the platform sends no second
// delete; and the grown pool is not settled before it is back at its size.
func TestAnUnansweredRemoveFirstDeleteRunsOn(t *testing.T) {
	f := newHonestAKS(2)
	p := testProvider(f)
	target := testMachine(0)
	_, err := p.ReplaceWithIntents(t.Context(), testInstance(0), removefirst.Intents{
		Delete: func(string, string, string) error { f.LoseNextAnswer(); return nil },
	})
	if err == nil || f.running == nil {
		t.Fatalf("replace = %v, running %v; want a lost answer and the delete running on", err, f.running != nil)
	}
	f.calls = nil
	if repair, err := p.OpenRepair(t.Context(), testRef(0)); err != nil || repair.Known {
		t.Fatalf("repair while the delete runs = %+v, %v; want it unknown", repair, err)
	}
	if _, err := p.SettleGrownPool(t.Context(), testPool, target.Name, target.ResourceID, marker(target.Name, 2)); err == nil || !strings.Contains(err.Error(), "is busy") {
		t.Fatalf("settle while the delete runs = %v, want busy", err)
	}
	for f.running != nil {
		at := stage(f, target)
		want := removefirst.Deleted
		if slices.Contains(f.machines, target) {
			want = removefirst.Listed
		}
		if got, err := p.ObserveRemoveFirstDelete(t.Context(), testInstance(0), testPool, target.Name); err != nil || got != want {
			t.Fatalf("%s: delete observation %q, %v; want %q", at, got, err, want)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("wrote %q while the delete ran", f.calls)
	}
	res, err := p.SettleGrownPool(t.Context(), testPool, target.Name, target.ResourceID, marker(target.Name, 2))
	if _, tagged := f.tags[replacingTag]; err != nil || !res.Untagged || tagged || f.count != 2 || !slices.Equal(f.calls, []string{`write count=2 tag=""`}) {
		t.Fatalf("settle = %+v, %v, calls %q, tags %v; want the tag removed at size 2", res, err, f.calls, f.tags)
	}
}

// A delete that answers late has lost its machine before it answers, as the
// live AKS runs showed, and the pool still runs it at the grown size. A
// remove-first retry then reads the machine as deleted, waits for the pool
// without a second delete, and settles nothing before the delete has ended.
func TestARemoveFirstDeleteLosesItsMachineBeforeItAnswers(t *testing.T) {
	f := newHonestAKS(2)
	p := testProvider(f)
	target := testMachine(0)
	f.slowDelete = true
	if err := p.Replace(t.Context(), testInstance(0)); err == nil {
		t.Fatal("a delete that did not answer reported success")
	}
	if slices.Contains(f.machines, target) || f.state != "Updating" || f.count != 3 {
		t.Fatalf("%s; want the machine gone while the delete runs at 3 nodes", stage(f, target))
	}
	f.calls = nil
	if got, err := p.ObserveRemoveFirstDelete(t.Context(), testInstance(0), testPool, target.Name); err != nil || got != removefirst.Deleted {
		t.Fatalf("delete observation %q, %v; want deleted", got, err)
	}
	if err := p.Replace(t.Context(), testInstance(0)); err == nil || !strings.Contains(err.Error(), "is busy") {
		t.Fatalf("retry while the delete runs = %v, want busy", err)
	}
	if _, err := p.SettleGrownPool(t.Context(), testPool, target.Name, target.ResourceID, marker(target.Name, 2)); err == nil || !strings.Contains(err.Error(), "is busy") {
		t.Fatalf("settle while the delete runs = %v, want busy", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("sent %q while the delete ran", f.calls)
	}
	f.finishDeletes()
	res, err := p.SettleGrownPool(t.Context(), testPool, target.Name, target.ResourceID, marker(target.Name, 2))
	if _, tagged := f.tags[replacingTag]; err != nil || !res.Untagged || tagged || f.count != 2 || !slices.Equal(f.calls, []string{`write count=2 tag=""`}) {
		t.Fatalf("settle = %+v, %v, calls %q, tags %v; want the tag removed at size 2", res, err, f.calls, f.tags)
	}
}
