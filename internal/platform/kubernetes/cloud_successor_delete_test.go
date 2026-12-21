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
	if _, err := p.FinishSuccessorReplacement(ctx, createdSuccessor()); err == nil || blind.replaced != 0 {
		t.Fatalf("closed without a reading of the pool: err=%v, sent=%d", err, blind.replaced)
	}
	for _, observed := range []addfirst.Observation{addfirst.Unknown, addfirst.Untouched, addfirst.Deleting, addfirst.Settled} {
		rec := &observingRecycler{observed: observed}
		p := &Platform{client: fake.NewSimpleClientset(), recycler: rec}
		if got, err := p.ObserveSuccessorReplacement(ctx, createdSuccessor()); err != nil || got != observed {
			t.Fatalf("observed %q, %v; want %q", got, err, observed)
		}
		removed, err := p.FinishSuccessorReplacement(ctx, createdSuccessor())
		if removed || (err == nil) != (observed == addfirst.Settled) || rec.replaced != 0 {
			t.Fatalf("pool %q: closing err=%v, sent %d replacements while closing, want zero", observed, err, rec.replaced)
		}
	}
}

// readingRecycler is successorRecycler that reads the pinned instance.
type readingRecycler struct {
	successorRecycler
	state addfirst.InstanceState
	err   error
}

func (r *readingRecycler) PinnedInstanceState(context.Context, cloud.Successor) (addfirst.InstanceState, error) {
	return r.state, r.err
}

// The state of the pinned instance is the provider's answer; one that does
// not read the instance says so, and that is not an error.
func TestPinnedInstanceStateIsTheProvidersAnswer(t *testing.T) {
	unread := errors.New("denied")
	for _, tc := range []struct {
		recycler platform.InstanceRecycler
		want     addfirst.InstanceState
		err      error
	}{
		{&successorRecycler{}, addfirst.NotRead, nil},
		{&readingRecycler{state: addfirst.Running}, addfirst.Running, nil},
		{&readingRecycler{err: unread}, addfirst.NotRead, unread},
	} {
		p := &Platform{client: fake.NewSimpleClientset(), recycler: tc.recycler}
		if got, err := p.PinnedInstanceState(t.Context(), createdSuccessor()); got != tc.want || !errors.Is(err, tc.err) {
			t.Fatalf("%T: %q, %v; want %q, %v", tc.recycler, got, err, tc.want, tc.err)
		}
	}
}

// goneRecycler is successorRecycler that finds the pinned instance gone.
type goneRecycler struct{ successorRecycler }

func (r *goneRecycler) ReplaceWithSuccessorIntents(_ context.Context, _ cloud.Successor, intents addfirst.Intents) error {
	if intents.Found != nil {
		intents.Found(addfirst.InstanceGroupUnlisted)
	}
	if intents.Sent != nil {
		intents.Sent()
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
		recorded, told, sent, toldBeforeRecord := false, false, false, false
		err = p.ReplacePinnedNodeWithSuccessorIntents(ctx, ref.Identity, createdSuccessor(), func() error {
			recorded = true
			toldBeforeRecord = told || sent
			return nil
		}, addfirst.Intents{Found: func(addfirst.Finding) { told = true }, Sent: func() { sent = true }})
		// The provider with intents finds the instance gone and deletes
		// nothing; the one without deletes it.
		if err != nil || !recorded || toldBeforeRecord || told != withIntents || sent != withIntents || (base.replaced == 0) != withIntents {
			t.Fatalf("intents %v: err=%v recorded=%v told=%v sent=%v (before the record %v) deletes=%d", withIntents, err, recorded, told, sent, toldBeforeRecord, base.replaced)
		}
	}
}

// sizingRecycler is successorRecycler whose cloud keeps a pool size.
type sizingRecycler struct {
	successorRecycler
	calls []string
}

func (r *sizingRecycler) ObserveRecordedSize(_ context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	r.calls = append(r.calls, "observe "+s.Operation)
	return addfirst.RecordedSize{State: addfirst.SizeStale}, nil
}

func (r *sizingRecycler) SetRecordedSize(_ context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	r.calls = append(r.calls, "set "+s.Operation)
	return addfirst.RecordedSize{State: addfirst.SizeRecorded}, nil
}

// A provider that keeps a pool size is asked for it; any other leaves the
// platform with none to record.
func TestPoolSizeGoesToTheProviderThatKeepsOne(t *testing.T) {
	ctx, s := context.Background(), createdSuccessor()
	r := &sizingRecycler{}
	p := &Platform{recycler: r}
	seen, err := p.ObserveRecordedSize(ctx, s)
	set, setErr := p.SetRecordedSize(ctx, s)
	if !p.RecordsPoolSize() || err != nil || setErr != nil || seen.State != addfirst.SizeStale || set.State != addfirst.SizeRecorded || len(r.calls) != 2 || r.calls[0] != "observe op" || r.calls[1] != "set op" {
		t.Fatalf("records %v, seen %+v %v, set %+v %v, calls %q", p.RecordsPoolSize(), seen, err, set, setErr, r.calls)
	}
	for name, p := range map[string]*Platform{"another provider": {recycler: &successorRecycler{}}, "no provider": {}} {
		_, err := p.ObserveRecordedSize(ctx, s)
		_, setErr := p.SetRecordedSize(ctx, s)
		if p.RecordsPoolSize() || err == nil || setErr == nil {
			t.Errorf("%s: records %v, observe %v, set %v", name, p.RecordsPoolSize(), err, setErr)
		}
	}
}
