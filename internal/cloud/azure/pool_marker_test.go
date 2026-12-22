// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The pool's tags are read as they are, successor first, without a write; a
// tag that does not parse keeps no replacement out and is not one.
func TestPoolMarkersReadTheReplacementTags(t *testing.T) {
	successor := poolmarker.SuccessorToken("inc-9-a1") + ":3"
	replacing := testMachine(0).Name + ":3"
	for name, tc := range map[string]struct {
		tags map[string]string
		want []poolmarker.Marker
	}{
		"none":      {tags: map[string]string{"team": "ml"}},
		"successor": {tags: map[string]string{successorTag: successor}, want: []poolmarker.Marker{{Pool: testPool, Tag: successorTag, Value: successor, Successor: poolmarker.SuccessorToken("inc-9-a1"), Count: 3}}},
		"replacing": {tags: map[string]string{replacingTag: replacing}, want: []poolmarker.Marker{{Pool: testPool, Tag: replacingTag, Value: replacing, Machine: testMachine(0).Name, Count: 3}}},
		"both": {tags: map[string]string{replacingTag: replacing, successorTag: successor}, want: []poolmarker.Marker{
			{Pool: testPool, Tag: successorTag, Value: successor, Successor: poolmarker.SuccessorToken("inc-9-a1"), Count: 3},
			{Pool: testPool, Tag: replacingTag, Value: replacing, Machine: testMachine(0).Name, Count: 3},
		}},
		"malformed": {tags: map[string]string{successorTag: "kn-1", replacingTag: "machine"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAKS(3)
			f.tags = tc.tags
			got, err := testProvider(f).PoolMarkers(t.Context(), testInstance(1))
			if err != nil || !slices.Equal(got, tc.want) || len(f.calls) != 0 {
				t.Fatalf("markers = %+v, %v, calls %q; want %+v", got, err, f.calls, tc.want)
			}
		})
	}
}

// A replacement refused for another one's tag says which tag, so the caller
// can tell whether that replacement is still open; the texts are unchanged.
func TestARefusalForAnotherReplacementNamesItsTag(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		successor := poolmarker.SuccessorToken("inc-9-a1")
		other := testMachine(2).Name
		for name, tc := range map[string]struct {
			tag, value  string
			removeFirst bool
			want        poolmarker.Marker
			text        string
		}{
			"add-first, successor tag": {tag: successorTag, value: successor + ":3",
				want: poolmarker.Marker{Pool: testPool, Tag: successorTag, Value: successor + ":3", Successor: successor, Count: 3},
				text: "azure: agent pool gpu is preparing a successor for another operation (tag " + successor + "); waiting, one replacement per pool at a time"},
			"add-first, replacing tag": {tag: replacingTag, value: other + ":3",
				want: poolmarker.Marker{Pool: testPool, Tag: replacingTag, Value: other + ":3", Machine: other, Count: 3},
				text: "azure: agent pool gpu is replacing " + other + "; waiting, one replacement per pool at a time"},
			"remove-first, successor tag": {tag: successorTag, value: successor + ":3", removeFirst: true,
				want: poolmarker.Marker{Pool: testPool, Tag: successorTag, Value: successor + ":3", Successor: successor, Count: 3},
				text: "azure: agent pool gpu is preparing a successor for another operation (tag " + successor + "); waiting, one replacement per pool at a time"},
			"remove-first, another machine's tag": {tag: replacingTag, value: other + ":3", removeFirst: true,
				want: poolmarker.Marker{Pool: testPool, Tag: replacingTag, Value: other + ":3", Machine: other, Count: 3},
				text: "azure: agent pool gpu is replacing " + other + "; waiting, one replacement per pool at a time"},
		} {
			t.Run(name, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				var planned = newOperation()
				if !tc.removeFirst {
					planned = prepare(t, p, newOperation(), "planned")
				}
				f.tags[tc.tag] = tc.value
				f.calls = nil
				var err error
				if tc.removeFirst {
					err = p.Replace(t.Context(), testInstance(1))
				} else {
					_, err = p.PrepareSuccessor(t.Context(), planned)
				}
				var refused *poolmarker.Refused
				if !errors.As(err, &refused) || refused.Marker != tc.want || err.Error() != tc.text || len(f.calls) != 0 {
					t.Fatalf("refusal = %v (%+v), calls %q; want %+v", err, refused, f.calls, tc.want)
				}
			})
		}
		// Even the machine's own tag cannot recover the original machine list.
		f := newFake(3)
		f.tags[replacingTag] = testMachine(1).Name + ":3"
		f.count, f.machines = 4, append(f.machines, testMachine(3))
		if err := testProvider(f).Replace(t.Context(), testInstance(1)); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
			t.Fatalf("tag alone: %v, writes %v", err, f.calls)
		}
	})
}

// The controller removes the successor tag of a handed-over operation as the
// platform closes a replacement: only once the pool shows the old machine
// gone, the successor in the pool and the pool Succeeded at its size before
// the request, the size the tag records. Closing then writes the pool's
// tags without that one, at the count it has. Any other pool keeps the tag
// and is not written.
func TestOnlyAFinishedAddFirstLosesItsTag(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		finish := func(t *testing.T, p *Provider, s cloud.Successor) error {
			got, err := p.ObserveSuccessorReplacement(t.Context(), s)
			if err != nil {
				return err
			}
			if got != addfirst.Settled {
				return fmt.Errorf("the pool shows %s", got)
			}
			return p.ReplaceWithSuccessor(t.Context(), s)
		}
		// deleted leaves the pool as a delete whose tag write was lost does.
		deleted := func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
			f.closeErr = errors.New("connection reset by peer")
			_ = p.ReplaceWithSuccessor(t.Context(), s)
		}
		for _, tc := range []struct {
			name    string
			shape   func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor)
			removed bool
		}{
			{"finished", deleted, true},
			{"the old machine still there", func(*testing.T, *fakeAKS, *Provider, cloud.Successor) {}, false},
			{"the old machine going", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				f.slowDelete = true
				_ = p.ReplaceWithSuccessor(t.Context(), s)
			}, false},
			{"another size", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				deleted(t, f, p, s)
				f.count, f.machines = f.count+1, append(f.machines, testMachine(7))
			}, false},
			{"another size in the tag", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				deleted(t, f, p, s)
				f.tags[successorTag] = poolmarker.SuccessorToken(s.Operation) + ":4"
			}, false},
			{"the successor gone", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				deleted(t, f, p, s)
				f.count, f.machines = f.count-1, slices.DeleteFunc(f.machines, func(m machine) bool { return m.Name == testMachine(3).Name })
			}, false},
			{"the pool updating", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				deleted(t, f, p, s)
				f.state = "Updating"
			}, false},
			{"another operation's tag", func(t *testing.T, f *fakeAKS, p *Provider, s cloud.Successor) {
				deleted(t, f, p, s)
				f.tags[successorTag] = poolmarker.SuccessorToken("inc-2-a1") + ":3"
			}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				s = prepare(t, p, s, cloud.SuccessorRequested)
				s = prepare(t, p, s, cloud.SuccessorCreated)
				tc.shape(t, f, p, s)
				count, machines, tags := f.count, slices.Clone(f.machines), maps.Clone(f.tags)
				f.calls = nil
				err := finish(t, p, s)
				if !tc.removed {
					if len(f.calls) != 0 || !maps.Equal(f.tags, tags) || f.count != count {
						t.Fatalf("closing (%v) wrote %q, tags %v; want the pool kept as %v", err, f.calls, f.tags, tags)
					}
					return
				}
				delete(tags, successorTag)
				if err != nil || !slices.Equal(f.calls, []string{`write count=3 tag=""`}) || !maps.Equal(f.tags, tags) || f.count != count || !slices.Equal(f.machines, machines) {
					t.Fatalf("closing (%v) wrote %q: count %d, tags %v, machines %v; want only the tag removed", err, f.calls, f.count, f.tags, f.machines)
				}
			})
		}
	})
}
