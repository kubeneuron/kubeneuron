// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// successorRecycler is a provider with the add-first contract that cannot
// read its pool. It counts the deletes asked of it.
type successorRecycler struct {
	repairRecycler
	replaced int
}

func (*successorRecycler) Capabilities() cloud.Capabilities {
	return cloud.Capabilities{Replace: true, AddFirst: true}
}
func (*successorRecycler) CheckAddFirst(context.Context, string) error { return nil }
func (*successorRecycler) PrepareSuccessor(_ context.Context, s cloud.Successor) (cloud.Successor, error) {
	return s, nil
}
func (*successorRecycler) ReleaseSuccessor(context.Context, cloud.Successor) error { return nil }
func (r *successorRecycler) ReplaceWithSuccessor(context.Context, cloud.Successor) error {
	r.replaced++
	return nil
}

// observingRecycler is successorRecycler reading its pool as observed.
type observingRecycler struct {
	successorRecycler
	observed addfirst.Observation
}

func (r *observingRecycler) ObserveSuccessorReplacement(context.Context, cloud.Successor) (addfirst.Observation, error) {
	return r.observed, nil
}

var _ addfirst.Observer = (*observingRecycler)(nil)

func createdSuccessor() cloud.Successor {
	return cloud.Successor{Operation: "op", Instance: "i-old", Pool: "train", Phase: cloud.SuccessorCreated, ProviderID: "cloud:///zone/i-new"}
}

// The delete of the pinned instance is recorded once the pinned node has
// passed every check, and the provider is asked only after the record.
func TestSuccessorDeleteIsRecordedBetweenTheChecksAndTheProvider(t *testing.T) {
	for _, scenario := range []string{"allowed", "repair-active", "identity-changed", "record-failed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "uid-old"}, Spec: corev1.NodeSpec{ProviderID: "cloud:///zone/i-old"},
				Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-old"}}}
			client := fake.NewSimpleClientset(n)
			rec := &successorRecycler{repairRecycler: repairRecycler{mode: cloud.RepairOff, repair: cloud.RepairObservation{Known: true}}}
			p := &Platform{client: client, recycler: rec}
			ref, err := p.CloudNode(ctx, n.Name)
			if err != nil {
				t.Fatal(err)
			}
			recorded, sentBefore := 0, 0
			var recordErr error
			switch scenario {
			case "repair-active":
				rec.repair.Active = true
			case "identity-changed":
				n.UID = "uid-new"
				if _, err := client.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			case "record-failed":
				recordErr = errors.New("the workflow store is unavailable")
			}
			err = p.ReplacePinnedNodeWithSuccessorIntent(ctx, ref.Identity, createdSuccessor(), func() error {
				recorded++
				sentBefore = rec.replaced
				return recordErr
			})
			switch scenario {
			case "allowed":
				if err != nil || recorded != 1 || sentBefore != 0 || rec.replaced != 1 {
					t.Fatalf("err=%v recorded=%d sent before the record=%d sent=%d, want one record, then the delete", err, recorded, sentBefore, rec.replaced)
				}
			case "record-failed":
				if err == nil || recorded != 1 || rec.replaced != 0 {
					t.Fatalf("err=%v recorded=%d sent=%d, want nothing sent without the record", err, recorded, rec.replaced)
				}
			default:
				if err == nil || recorded != 0 || rec.replaced != 0 {
					t.Fatalf("err=%v recorded=%d sent=%d, want neither for a node that fails its checks", err, recorded, rec.replaced)
				}
			}
		})
	}
}

// How far the delete got is read from a provider that reads its pool; any
// other cannot tell. Only a pool that shows the instance gone lets the
// replacement close, and closing it needs no pinned node.
func TestSuccessorDeleteIsReadAndClosedFromThePool(t *testing.T) {
	ctx := context.Background()
	blind := &successorRecycler{}
	p := &Platform{client: fake.NewSimpleClientset(), recycler: blind}
	if got, err := p.ObserveSuccessorReplacement(ctx, createdSuccessor()); err != nil || got != addfirst.Unknown {
		t.Fatalf("provider without an observer: %q, %v; want unknown", got, err)
	}
	if err := p.FinishSuccessorReplacement(ctx, createdSuccessor()); err == nil || blind.replaced != 0 {
		t.Fatalf("closed without a reading of the pool: err=%v, sent=%d", err, blind.replaced)
	}
	for _, observed := range []addfirst.Observation{addfirst.Unknown, addfirst.Untouched, addfirst.Deleting, addfirst.Settled} {
		rec := &observingRecycler{observed: observed}
		p := &Platform{client: fake.NewSimpleClientset(), recycler: rec}
		if got, err := p.ObserveSuccessorReplacement(ctx, createdSuccessor()); err != nil || got != observed {
			t.Fatalf("observed %q, %v; want %q", got, err, observed)
		}
		err := p.FinishSuccessorReplacement(ctx, createdSuccessor())
		want := 0
		if observed == addfirst.Settled {
			want = 1
		}
		if (err == nil) != (want == 1) || rec.replaced != want {
			t.Fatalf("pool %q: closing err=%v, provider asked %d times, want %d", observed, err, rec.replaced, want)
		}
	}
}

// goneRecycler is successorRecycler that finds the pinned instance gone.
type goneRecycler struct{ successorRecycler }

func (r *goneRecycler) ReplaceWithSuccessorIntents(_ context.Context, _ cloud.Successor, intents addfirst.Intents) error {
	if intents.Found != nil {
		intents.Found(addfirst.InstanceGroupUnlisted)
	}
	return nil
}

var _ addfirst.IntentsReplacer = (*goneRecycler)(nil)

// The intents reach a provider that runs them, after the record; a provider
// without them is asked as before, and none runs.
func TestSuccessorDeleteIntentsReachTheProvider(t *testing.T) {
	ctx := context.Background()
	for _, withIntents := range []bool{true, false} {
		gone := &goneRecycler{}
		base := &gone.successorRecycler
		var rec platform.InstanceRecycler = base
		if withIntents {
			rec = gone
		}
		base.mode, base.repair = cloud.RepairOff, cloud.RepairObservation{Known: true}
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "uid-old"}, Spec: corev1.NodeSpec{ProviderID: "cloud:///zone/i-old"},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-old"}}}
		p := &Platform{client: fake.NewSimpleClientset(n), recycler: rec}
		ref, err := p.CloudNode(ctx, n.Name)
		if err != nil {
			t.Fatal(err)
		}
		recorded, told, toldBeforeRecord := false, false, false
		err = p.ReplacePinnedNodeWithSuccessorIntents(ctx, ref.Identity, createdSuccessor(), func() error {
			recorded = true
			toldBeforeRecord = told
			return nil
		}, addfirst.Intents{Found: func(addfirst.Finding) { told = true }})
		// The provider with intents finds the instance gone and deletes
		// nothing; the one without deletes it.
		if err != nil || !recorded || toldBeforeRecord || told != withIntents || (base.replaced == 0) != withIntents {
			t.Fatalf("intents %v: err=%v recorded=%v told=%v (before the record %v) deletes=%d", withIntents, err, recorded, told, toldBeforeRecord, base.replaced)
		}
	}
}
