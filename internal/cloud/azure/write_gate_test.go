// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestAKSWriteGate(t *testing.T) {
	old, other, next, foreign := testMachine(0), testMachine(1), testMachine(2), testMachine(3)
	original := []machine{old, other}
	grown := []machine{old, other, next}
	settled := []machine{other, next}
	token := poolmarker.SuccessorToken("inc-9-a1")
	rm := writePlan{membership: membership{Original: original, New: next}, old: old, before: 2, marker: marker(old.Name, 2)}
	add := rm
	add.token, add.marker = token, marker(token, 2)
	startRemove, startAdd := rm, add
	startRemove.New, startAdd.New = machine{}, machine{}
	autoscaled := startRemove
	autoscaled.Autoscaling, autoscaled.marker = true, ""
	size := func(n int32, tags map[string]string) pool {
		return pool{ProvisioningState: "Succeeded", Count: n, Tags: tags}
	}
	removeTag := map[string]string{replacingTag: rm.marker}
	addTag := map[string]string{successorTag: add.marker}
	auto := size(2, nil)
	auto.Autoscaling = true
	busy := size(2, removeTag)
	busy.ProvisioningState = "Updating"
	stopped, err := (&stoppingPool{fakeAKS: newFakeAKS(3), mode: "Deallocate"}).Pool(t.Context(), testPool)
	if err != nil {
		t.Fatal(err)
	}
	stopped.Tags = addTag
	badOld, badNext := old, next
	badOld.ResourceID = foreign.ResourceID
	badNext.Name = foreign.Name
	incomplete := rm
	incomplete.Original = nil
	noCount := add
	noCount.before = 0
	noName := add
	noName.New.Name = ""
	hold := cloud.ErrNeedsOperator
	for _, tc := range []struct {
		name  string
		plan  writePlan
		step  poolStep
		state pool
		list  []machine
		want  error
	}{
		{"remove first grow", startRemove, growPool, size(2, nil), original, nil},
		{"add first grow", startAdd, growPool, size(2, nil), original, nil},
		{"first or repeat delete", rm, deleteOriginal, size(3, removeTag), grown, nil},
		{"autoscaled delete", autoscaled, deleteOriginal, auto, original, nil},
		{"add first delete", add, deleteOriginal, size(3, addTag), grown, nil},
		{"settle", rm, finishReplacement, size(2, removeTag), settled, nil},
		{"close", add, finishReplacement, size(2, addTag), settled, nil},
		{"cancel created", add, deleteSuccessor, size(3, addTag), grown, nil},
		{"close release", add, finishRelease, size(2, addTag), original, nil},
		{"release without successor", startAdd, finishRelease, size(2, addTag), original, nil},
		{"already closed", add, observedReplacement, size(2, nil), settled, nil},
		{"already released", add, observedRelease, size(2, nil), original, nil},
		{"remove grow short", startRemove, growPool, size(2, nil), original[:1], hold},
		{"add grow short", startAdd, growPool, size(2, nil), original[:1], hold},
		{"add grow long", startAdd, growPool, size(2, nil), grown, hold},
		{"reused before growth", startAdd, growPool, size(2, nil), []machine{badOld, other}, hold},
		{"malformed remove tag", startAdd, growPool, size(2, map[string]string{replacingTag: "?"}), original, hold},
		{"malformed successor tag", startRemove, growPool, size(2, map[string]string{successorTag: "?"}), original, hold},
		{"empty successor tag", startRemove, growPool, size(2, map[string]string{successorTag: ""}), original, hold},
		{"empty conflicting tag", rm, deleteOriginal, size(3, map[string]string{successorTag: "", replacingTag: rm.marker}), grown, hold},
		{"pool switched to deallocate", add, deleteOriginal, stopped, grown, hold},
		{"pool switched to autoscaling", rm, deleteOriginal, auto, original, hold},
		{"old name reused", rm, deleteOriginal, size(3, removeTag), []machine{badOld, other, next}, hold},
		{"short retry", rm, deleteOriginal, size(3, removeTag), original, hold},
		{"another growth retry", rm, deleteOriginal, size(3, map[string]string{replacingTag: marker(old.Name, 1)}), grown, hold},
		{"another growth settle", rm, finishReplacement, size(2, map[string]string{replacingTag: marker(old.Name, 1)}), settled, hold},
		{"missing tag correct size", rm, finishReplacement, size(2, nil), settled, hold},
		{"missing tag extra", rm, finishReplacement, size(3, nil), []machine{other, next, foreign}, hold},
		{"missing tag short", rm, finishReplacement, size(2, nil), settled[:1], hold},
		{"changing", rm, finishReplacement, busy, settled, errPoolBusy},
		{"another operation", add, finishReplacement, size(2, map[string]string{successorTag: marker("another", 2)}), settled, hold},
		{"unrelated member after delete", add, finishReplacement, size(2, addTag), []machine{foreign, next}, hold},
		{"both machines absent", add, observedReplacement, size(2, nil), []machine{other, foreign}, hold},
		{"missing original on release", add, deleteSuccessor, size(3, addTag), []machine{old, next, foreign}, hold},
		{"changed successor name", add, deleteSuccessor, size(3, addTag), []machine{old, other, badNext}, hold},
		{"successor path under original name", add, finishRelease, size(2, addTag), []machine{old, {Name: other.Name, ResourceID: next.ResourceID}}, hold},
		{"unlisted original", startAdd, finishRelease, size(2, addTag), original[:1], hold},
		{"wrong live size", startAdd, finishRelease, size(4, addTag), original, hold},
		{"legacy missing originals", incomplete, deleteOriginal, size(3, removeTag), grown, hold},
		{"legacy missing count", noCount, deleteSuccessor, size(3, addTag), grown, hold},
		{"legacy missing successor name", noName, deleteOriginal, size(3, addTag), grown, hold},
		{"duplicate listing", rm, deleteOriginal, size(3, removeTag), []machine{old, old, next}, hold},
		{"unrecognised step", rm, poolStep(255), size(3, removeTag), grown, hold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.plan.checkWrite(tc.step, tc.state, tc.list); !errors.Is(err, tc.want) {
				t.Fatalf("decision = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestAKSDeferredSettlementRequiresRecordedMembers(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		f := newFake(3)
		p := testProvider(f)
		var proof removefirst.Grow
		_, err := p.ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
			Resume: func(g removefirst.Grow) { proof = g }, DeferSettlement: true,
		})
		if err != nil || proof.Snapshot == "" || proof.Marker == "" || f.tags[replacingTag] != proof.Marker {
			t.Fatalf("deferred deletion: %v, tags=%v", err, f.tags)
		}
		legacy := proof
		legacy.Snapshot = ""
		settle := func(g removefirst.Grow) error {
			_, err := p.SettleGrownPool(t.Context(), g.Pool, g.Machine, testInstance(1), g)
			return err
		}
		if err := settle(legacy); !errors.Is(err, removefirst.ErrTargetChanged) || f.tags[replacingTag] != proof.Marker {
			t.Fatalf("incomplete record: %v, tags=%v", err, f.tags)
		}
		if err := settle(proof); err != nil || f.tags[replacingTag] != "" {
			t.Fatalf("saved record: %v, tags=%v", err, f.tags)
		}
	})
}
