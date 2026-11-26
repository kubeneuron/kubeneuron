// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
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
		"successor": {tags: map[string]string{successorTag: successor}, want: []poolmarker.Marker{{Pool: testPool, Tag: successorTag, Value: successor, Successor: poolmarker.SuccessorToken("inc-9-a1")}}},
		"replacing": {tags: map[string]string{replacingTag: replacing}, want: []poolmarker.Marker{{Pool: testPool, Tag: replacingTag, Value: replacing, Machine: testMachine(0).Name}}},
		"both": {tags: map[string]string{replacingTag: replacing, successorTag: successor}, want: []poolmarker.Marker{
			{Pool: testPool, Tag: successorTag, Value: successor, Successor: poolmarker.SuccessorToken("inc-9-a1")},
			{Pool: testPool, Tag: replacingTag, Value: replacing, Machine: testMachine(0).Name},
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
	successor := poolmarker.SuccessorToken("inc-9-a1")
	other := testMachine(2).Name
	for name, tc := range map[string]struct {
		tag, value  string
		removeFirst bool
		want        poolmarker.Marker
		text        string
	}{
		"add-first, successor tag": {tag: successorTag, value: successor + ":3",
			want: poolmarker.Marker{Pool: testPool, Tag: successorTag, Value: successor + ":3", Successor: successor},
			text: "azure: agent pool gpu is preparing a successor for another operation (tag " + successor + "); waiting, one replacement per pool at a time"},
		"add-first, replacing tag": {tag: replacingTag, value: other + ":3",
			want: poolmarker.Marker{Pool: testPool, Tag: replacingTag, Value: other + ":3", Machine: other},
			text: "azure: agent pool gpu is replacing " + other + "; waiting, one replacement per pool at a time"},
		"remove-first, successor tag": {tag: successorTag, value: successor + ":3", removeFirst: true,
			want: poolmarker.Marker{Pool: testPool, Tag: successorTag, Value: successor + ":3", Successor: successor},
			text: "azure: agent pool gpu is preparing a successor for another operation (tag " + successor + "); waiting, one replacement per pool at a time"},
		"remove-first, another machine's tag": {tag: replacingTag, value: other + ":3", removeFirst: true,
			want: poolmarker.Marker{Pool: testPool, Tag: replacingTag, Value: other + ":3", Machine: other},
			text: "azure: agent pool gpu is replacing " + other + "; waiting, one replacement per pool at a time"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAKS(3)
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
	// The machine's own replacing tag is its replacement under way.
	f := newFakeAKS(3)
	f.tags[replacingTag] = testMachine(1).Name + ":3"
	f.count, f.machines = 4, append(f.machines, testMachine(3))
	if err := testProvider(f).Replace(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("continuing the machine's own replacement: %v", err)
	}
}
