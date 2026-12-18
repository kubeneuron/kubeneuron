// SPDX-License-Identifier: Apache-2.0

package storegen

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

type memStore map[string][]byte

func (m memStore) LoadSafetyState(_ context.Context, kind string) ([]byte, error) {
	return m[kind], nil
}

func (m memStore) SaveSafetyState(_ context.Context, kind string, payload []byte) error {
	m[kind] = append([]byte(nil), payload...)
	return nil
}

func (m memStore) CreateSafetyState(_ context.Context, kind string, payload []byte) ([]byte, error) {
	if _, ok := m[kind]; !ok {
		m[kind] = append([]byte(nil), payload...)
	}
	return m[kind], nil
}

func (m memStore) ReplaceSafetyState(_ context.Context, kind string, old, payload []byte) (bool, error) {
	if have, ok := m[kind]; ok != (old != nil) || string(have) != string(old) {
		return false, nil
	}
	m[kind] = append([]byte(nil), payload...)
	return true, nil
}

func (m memStore) clone() memStore {
	c := memStore{}
	for k, v := range m {
		c[k] = append([]byte(nil), v...)
	}
	return c
}

const ns, lease = "kube-neuron", "fleet-controller"

var owner = metav1.OwnerReference{APIVersion: "kubeneuron.io/v1alpha1", Kind: "KubeNeuron", Name: "fleet", UID: "root-uid"}

func tracker(client *fake.Clientset, store Store) *Tracker {
	return New(store, client.CoordinationV1().Leases(ns), lease, &owner)
}

func older(t *testing.T, tr *Tracker) bool {
	t.Helper()
	got, err := tr.Older(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func advance(t *testing.T, tr *Tracker) {
	t.Helper()
	if err := tr.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOlderOnlyForAStoreBehindItsCopy(t *testing.T) {
	ctx := context.Background()
	client := fake.NewClientset()
	store := memStore{}
	tr := tracker(client, store)

	// First installation: no Lease, no generation.
	if older(t, tr) {
		t.Fatal("first installation reported as older")
	}
	advance(t, tr)
	got, err := client.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
	if err != nil || got.Annotations[Annotation] != "1" || string(store[stateKind]) != "1" {
		t.Fatalf("after first start: lease %v err %v store %q", got, err, store[stateKind])
	}

	backup := store.clone()

	// Ordinary restarts and a change of leader see the same store.
	for range 3 {
		if older(t, tr) {
			t.Fatal("restart reported as older")
		}
		advance(t, tr)
	}

	// The store from the backup is behind the copy.
	restored := tracker(client, backup)
	if !older(t, restored) {
		t.Fatal("restored store not reported as older")
	}
	advance(t, restored)
	if older(t, restored) {
		t.Fatal("still older after advancing")
	}
}

func TestOlderWithoutACopy(t *testing.T) {
	// An upgrade from a version without the copy: the Lease exists, held by
	// leader election, with no annotation, and the store has no generation.
	client := fake.NewClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns}})
	tr := tracker(client, memStore{})
	if older(t, tr) {
		t.Fatal("upgrade reported as older")
	}
	advance(t, tr)
	if older(t, tr) {
		t.Fatal("restart after upgrade reported as older")
	}

	// A store with a generation whose Lease was deleted.
	store := memStore{stateKind: []byte("7")}
	if older(t, tracker(fake.NewClientset(), store)) {
		t.Fatal("deleted Lease reported as older")
	}
}

func TestOlderReportsAnUnreadableCopy(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(coordinationv1.Resource("leases"), lease, errors.New("denied"))
	})
	if _, err := tracker(client, memStore{}).Older(context.Background()); !errors.Is(err, ErrNoCopy) {
		t.Fatalf("got %v, want ErrNoCopy", err)
	}
}

// A copy too far ahead of the store to have been written by a raise is left
// out like one that is not a number, so it pauses nothing and is replaced; a
// copy the store has reached is believed at any size, and a raise never wraps.
func TestCheckLeavesOutACopyTooFarAhead(t *testing.T) {
	ctx := context.Background()
	for _, value := range []string{"18446744073709551615", "18446744073709551614", "9223372036854775808"} {
		client := fake.NewClientset(leaseWith(map[string]string{Annotation: value, IDAnnotation: idA}))
		store := memStore{stateKind: []byte("7"), idKind: []byte(idA)}
		tr := tracker(client, store)
		res := check(t, tr)
		if res.Older || res.Other || res.IDErr != nil || res.GenerationErr == nil ||
			res.GenerationErr.Error() != "annotation "+Annotation+"="+strconv.Quote(value)+" is too large" {
			t.Fatalf("generation %s: Check = %+v, want the generation error only", value, res)
		}
		advance(t, tr)
		if got := leaseAnnotations(t, client); got[Annotation] != "8" || string(store[stateKind]) != "8" {
			t.Fatalf("generation %s: lease annotations %v, store %s", value, got, store[stateKind])
		}
		if res := check(t, tr); res != (Result{}) {
			t.Fatalf("generation %s: after advance: Check = %+v", value, res)
		}
	}

	// The largest copy believed ahead of the store pauses once; the raises
	// then go on past it.
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "9223372036854775807", IDAnnotation: idA}))
	store := memStore{stateKind: []byte("7"), idKind: []byte(idA)}
	tr := tracker(client, store)
	if res := check(t, tr); !res.Older || res.GenerationErr != nil {
		t.Fatalf("Check = %+v, want older", res)
	}
	for range 3 {
		advance(t, tr)
		if res := check(t, tr); res != (Result{}) {
			t.Fatalf("after advance to %s: Check = %+v", store[stateKind], res)
		}
	}
	if got := leaseAnnotations(t, client); got[Annotation] != "9223372036854775810" || string(store[stateKind]) != "9223372036854775810" {
		t.Fatalf("lease annotations %v, store %s", got, store[stateKind])
	}

	// A store at the end of the numbers is not raised: no wrap to 0.
	client = fake.NewClientset(leaseWith(map[string]string{Annotation: "18446744073709551615", IDAnnotation: idA}))
	store = memStore{stateKind: []byte("18446744073709551615"), idKind: []byte(idA)}
	tr = tracker(client, store)
	if res := check(t, tr); res != (Result{}) {
		t.Fatalf("at the end: Check = %+v", res)
	}
	if err := tr.Advance(ctx); err == nil || string(store[stateKind]) != "18446744073709551615" {
		t.Fatalf("at the end: Advance = %v, store %s", err, store[stateKind])
	}
}

// A long value is cut to its first 64 characters in the error.
func TestALongGenerationCopyIsCutInTheError(t *testing.T) {
	for value, want := range map[string]string{
		strings.Repeat("a", 64):              strconv.Quote(strings.Repeat("a", 64)),
		strings.Repeat("a", 65):              strconv.Quote(strings.Repeat("a", 64)) + "...",
		strings.Repeat("é", 70):              strconv.Quote(strings.Repeat("é", 64)) + "...",
		strings.Repeat("1", 64) + "\n" + "x": strconv.Quote(strings.Repeat("1", 64)) + "...",
	} {
		client := fake.NewClientset(leaseWith(map[string]string{Annotation: value, IDAnnotation: idA}))
		res := check(t, tracker(client, memStore{stateKind: []byte("1"), idKind: []byte(idA)}))
		if res.GenerationErr == nil || res.GenerationErr.Error() != "annotation "+Annotation+"="+want+" is not a number" {
			t.Fatalf("value %q: Check = %+v", value, res)
		}
	}
}

// A copy of the generation that is not a number is left out like a missing
// one: the IDs are still compared, the error holds the value but no ID, and
// Advance replaces the copy with the store's raised generation.
func TestCheckLeavesOutACopyThatIsNotANumber(t *testing.T) {
	for _, value := range []string{"x", "", " 7", "7 ", "+7", "7.0", "0x10", "-1", "-0", "18446744073709551616"} {
		// Another store's ID is still noticed.
		client := fake.NewClientset(leaseWith(map[string]string{Annotation: value, IDAnnotation: idB}))
		store := memStore{stateKind: []byte("4"), idKind: []byte(idA)}
		tr := tracker(client, store)
		if res := check(t, tr); !res.Other || res.Older || res.IDErr != nil {
			t.Fatalf("generation %q, other ID: Check = %+v, want other", value, res)
		}
		advance(t, tr)
		if got := leaseAnnotations(t, client); got[IDAnnotation] != idA || got[Annotation] != "5" {
			t.Fatalf("generation %q, other ID: lease annotations %v", value, got)
		}

		// With the same ID the generations cannot be compared this time.
		client = fake.NewClientset(leaseWith(map[string]string{Annotation: value, IDAnnotation: idA}))
		store = memStore{stateKind: []byte("1"), idKind: []byte(idA)}
		tr = tracker(client, store)
		res := check(t, tr)
		if res.Older || res.Other || res.IDErr != nil || res.GenerationErr == nil {
			t.Fatalf("generation %q: Check = %+v, want the generation error only", value, res)
		}
		if msg := res.GenerationErr.Error(); !strings.Contains(msg, Annotation+"="+strconv.Quote(value)) || strings.Contains(msg, idA) {
			t.Fatalf("generation %q: error %q", value, msg)
		}
		advance(t, tr)
		if got := leaseAnnotations(t, client); got[IDAnnotation] != idA || got[Annotation] != "2" || string(store[stateKind]) != "2" {
			t.Fatalf("generation %q: lease annotations %v, store %s", value, got, store[stateKind])
		}
		if res := check(t, tr); res != (Result{}) {
			t.Fatalf("generation %q: after advance: Check = %+v", value, res)
		}
	}
}

func TestAdvanceWritesTheStoreFirstAndKeepsTheLease(t *testing.T) {
	ctx := context.Background()
	holder := "pod-a"
	renewed := metav1.NewMicroTime(time.Date(2026, 11, 25, 1, 0, 0, 0, time.UTC))
	client := fake.NewClientset(&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns, Annotations: map[string]string{"other": "kept"}},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, RenewTime: &renewed},
	})
	store := memStore{}
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		written := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease).Annotations[Annotation]
		if string(store[stateKind]) != written {
			t.Errorf("Lease written before the store: store %q, lease %q", store[stateKind], written)
		}
		return false, nil, nil
	})
	conflicts := 1
	client.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(coordinationv1.Resource("leases"), lease, errors.New("renewed"))
		}
		return false, nil, nil
	})
	advance(t, tracker(client, store))
	got, err := client.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Annotations[Annotation] != "1" || got.Annotations["other"] != "kept" || *got.Spec.HolderIdentity != holder ||
		!got.Spec.RenewTime.Equal(&renewed) || len(got.OwnerReferences) != 1 || got.OwnerReferences[0] != owner {
		t.Fatalf("lease after advance: %+v", got)
	}
	// A second write keeps one owner reference.
	advance(t, tracker(client, store))
	if got, _ = client.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{}); len(got.OwnerReferences) != 1 {
		t.Fatalf("owner references after a second advance: %v", got.OwnerReferences)
	}
}

// The Lease created without leader election belongs to the installation, so
// deleting the installation deletes the copy with it.
func TestAdvanceCreatesALeaseOwnedByTheInstallation(t *testing.T) {
	client := fake.NewClientset()
	advance(t, tracker(client, memStore{}))
	got, err := client.CoordinationV1().Leases(ns).Get(context.Background(), lease, metav1.GetOptions{})
	if err != nil || len(got.OwnerReferences) != 1 || got.OwnerReferences[0] != owner || got.Spec.HolderIdentity != nil {
		t.Fatalf("created lease %+v, %v", got, err)
	}
}

func TestAStoreAheadOfItsCopyIsNotOlder(t *testing.T) {
	// The controller stopped between writing the store and the copy.
	client := fake.NewClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: lease, Namespace: ns, Annotations: map[string]string{Annotation: "4"},
	}})
	store := memStore{stateKind: []byte("5")}
	tr := tracker(client, store)
	if older(t, tr) {
		t.Fatal("store ahead of its copy reported as older")
	}
	advance(t, tr)
	if string(store[stateKind]) != "6" {
		t.Fatalf("store generation %q, want 6", store[stateKind])
	}
}

// A Lease left by an earlier installation of the same name, which garbage
// collection has not removed yet, is not this installation's copy.
func TestALeaseOfAnEarlierInstallationIsNoCopy(t *testing.T) {
	ctx := context.Background()
	earlier := owner
	earlier.UID = "earlier-root-uid"
	client := fake.NewClientset(&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: lease, Namespace: ns, Annotations: map[string]string{Annotation: "40"},
		OwnerReferences: []metav1.OwnerReference{earlier},
	}})
	tr := tracker(client, memStore{})
	if got, err := tr.Older(ctx); got || !errors.Is(err, ErrNoCopy) {
		t.Fatalf("Older = %v, %v; want not older and ErrNoCopy", got, err)
	}
	advance(t, tr)
	got, err := client.CoordinationV1().Leases(ns).Get(ctx, lease, metav1.GetOptions{})
	if err != nil || got.Annotations[Annotation] != "1" || len(got.OwnerReferences) != 1 || got.OwnerReferences[0] != owner {
		t.Fatalf("lease after advance: %+v, %v", got, err)
	}
	if older(t, tr) {
		t.Fatal("older after taking the Lease over")
	}
}

type slowStore struct {
	mu   sync.Mutex
	data memStore
}

func (s *slowStore) LoadSafetyState(ctx context.Context, kind string) ([]byte, error) {
	s.mu.Lock()
	payload := append([]byte(nil), s.data[kind]...)
	s.mu.Unlock()
	time.Sleep(time.Millisecond)
	if len(payload) == 0 {
		return nil, nil
	}
	return payload, nil
}

func (s *slowStore) SaveSafetyState(ctx context.Context, kind string, payload []byte) error {
	time.Sleep(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.SaveSafetyState(ctx, kind, payload)
}

func (s *slowStore) CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error) {
	time.Sleep(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.CreateSafetyState(ctx, kind, payload)
}

func (s *slowStore) ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error) {
	time.Sleep(time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.ReplaceSafetyState(ctx, kind, old, payload)
}

// The periodic raise and the one after a backup run at the same time; the
// store must never end up behind its copy.
func TestConcurrentAdvanceKeepsTheStoreAhead(t *testing.T) {
	client := fake.NewClientset()
	store := &slowStore{data: memStore{}}
	tr := tracker(client, store)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tr.Advance(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if older(t, tr) {
		t.Fatal("concurrent raises left the store behind its copy")
	}
	if got := string(store.data[stateKind]); got != "16" {
		t.Fatalf("store generation %s, want 16", got)
	}
}

func check(t *testing.T, tr *Tracker) Result {
	t.Helper()
	res, err := tr.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func leaseWith(annotations map[string]string) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: lease, Namespace: ns, Annotations: annotations}}
}

func leaseAnnotations(t *testing.T, client *fake.Clientset) map[string]string {
	t.Helper()
	got, err := client.CoordinationV1().Leases(ns).Get(context.Background(), lease, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return got.Annotations
}

const (
	idA = "0123456789abcdef0123456789abcdef"
	idB = "fedcba9876543210fedcba9876543210"
)

// An upgrade from a version without IDs: the store gets one and the copy
// takes it, with no pause.
func TestCheckAdoptsAnIDOntoALeaseWithoutOne(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "3"}))
	store := memStore{stateKind: []byte("3")}
	tr := tracker(client, store)
	if res := check(t, tr); res != (Result{}) {
		t.Fatalf("Check = %+v, want nothing", res)
	}
	id := string(store[idKind])
	if !validID(id) {
		t.Fatalf("store ID %q", id)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != id || got[Annotation] != "4" {
		t.Fatalf("lease annotations %v, want ID %s and generation 4", got, id)
	}
	if res := check(t, tr); res != (Result{}) || string(store[idKind]) != id {
		t.Fatalf("restart: Check = %+v, store ID %q", res, store[idKind])
	}
}

// Another installation's store, even one with a higher generation, is other
// and not compared by generation; after Advance the copy is its.
func TestCheckReportsAStoreWithAnotherID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "3", IDAnnotation: idB}))
	store := memStore{stateKind: []byte("50"), idKind: []byte(idA)}
	tr := tracker(client, store)
	if res := check(t, tr); !res.Other || res.Older || res.IDErr != nil {
		t.Fatalf("Check = %+v, want other", res)
	}
	if older(t, tr) {
		t.Fatal("other store reported as older")
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != idA || got[Annotation] != "51" {
		t.Fatalf("lease annotations %v", got)
	}
	if string(store[idKind]) != idA {
		t.Fatalf("store ID changed to %q", store[idKind])
	}
	if res := check(t, tr); res != (Result{}) {
		t.Fatalf("after advance: Check = %+v", res)
	}

	// Another store behind its copy is still only other.
	client = fake.NewClientset(leaseWith(map[string]string{Annotation: "30", IDAnnotation: idB}))
	if res := check(t, tracker(client, memStore{stateKind: []byte("2"), idKind: []byte(idA)})); !res.Other || res.Older {
		t.Fatalf("Check = %+v, want other only", res)
	}
}

// Copies of one store share its ID: a restored backup is older, not other.
func TestCheckComparesGenerationsForTheSameID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "9", IDAnnotation: idA}))
	if res := check(t, tracker(client, memStore{stateKind: []byte("4"), idKind: []byte(idA)})); res != (Result{Older: true}) {
		t.Fatalf("Check = %+v, want older", res)
	}
	if res := check(t, tracker(client, memStore{stateKind: []byte("9"), idKind: []byte(idA)})); res != (Result{}) {
		t.Fatalf("Check = %+v, want nothing", res)
	}
}

// A store without an ID (an empty store, a backup from before IDs) gets one
// and is compared by generation only.
func TestCheckDoesNotReportAStoreThatHadNoID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "5", IDAnnotation: idB}))
	store := memStore{}
	tr := tracker(client, store)
	if res := check(t, tr); res != (Result{Older: true}) {
		t.Fatalf("Check = %+v, want older only", res)
	}
	id := string(store[idKind])
	if !validID(id) || id == idB {
		t.Fatalf("store ID %q", id)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != id || got[Annotation] != "6" {
		t.Fatalf("lease annotations %v", got)
	}
}

// A store without an ID that is ahead of the copy is not reported at all.
func TestCheckDoesNotReportAStoreAheadThatHadNoID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "5", IDAnnotation: idB}))
	store := memStore{stateKind: []byte("9")}
	tr := tracker(client, store)
	if res := check(t, tr); res != (Result{}) {
		t.Fatalf("Check = %+v, want nothing", res)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != string(store[idKind]) || got[Annotation] != "10" {
		t.Fatalf("lease annotations %v, store ID %q", got, store[idKind])
	}
}

func TestCheckWithoutALease(t *testing.T) {
	client := fake.NewClientset()
	store := memStore{stateKind: []byte("7"), idKind: []byte(idA)}
	tr := tracker(client, store)
	if res := check(t, tr); res != (Result{}) {
		t.Fatalf("Check = %+v, want nothing", res)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != idA || got[Annotation] != "8" {
		t.Fatalf("created lease annotations %v", got)
	}
}

// A Lease left by an earlier installation of the same name is no copy, and
// its ID is replaced on Advance.
func TestCheckOnALeaseOfAnEarlierInstallation(t *testing.T) {
	earlier := owner
	earlier.UID = "earlier-root-uid"
	l := leaseWith(map[string]string{Annotation: "40", IDAnnotation: idB})
	l.OwnerReferences = []metav1.OwnerReference{earlier}
	client := fake.NewClientset(l)
	store := memStore{idKind: []byte(idA)}
	tr := tracker(client, store)
	if res, err := tr.Check(context.Background()); res.Other || res.Older || !errors.Is(err, ErrNoCopy) {
		t.Fatalf("Check = %+v, %v; want ErrNoCopy only", res, err)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != idA || got[Annotation] != "1" {
		t.Fatalf("lease annotations %v", got)
	}
}

// A copy of the ID that is not a valid ID is left out like a missing one:
// the generations are still compared, the ID error does not hold the value,
// and Advance replaces it with the store's ID.
func TestCheckLeavesOutAMalformedLeaseID(t *testing.T) {
	for _, value := range []string{"x", idA[:30], "0123456789ABCDEF0123456789ABCDEF", idB + "0"} {
		client := fake.NewClientset(leaseWith(map[string]string{Annotation: "9", IDAnnotation: value}))
		store := memStore{stateKind: []byte("4"), idKind: []byte(idB)}
		tr := tracker(client, store)
		res := check(t, tr)
		if !res.Older || res.Other || !errors.Is(res.IDErr, errBadIDCopy) {
			t.Fatalf("ID %q: Check = %+v, want older and the ID error", value, res)
		}
		if len(value) > 1 && strings.Contains(res.IDErr.Error(), value) {
			t.Fatalf("ID %q: error %q holds the value", value, res.IDErr)
		}
		advance(t, tr)
		if got := leaseAnnotations(t, client); got[IDAnnotation] != idB || got[Annotation] != "10" {
			t.Fatalf("ID %q: lease annotations %v", value, got)
		}
		if res := check(t, tr); res != (Result{}) {
			t.Fatalf("ID %q: after advance: Check = %+v", value, res)
		}
	}

	// A store ahead of the copy is not reported, whatever its ID.
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "3", IDAnnotation: "x"}))
	if res := check(t, tracker(client, memStore{stateKind: []byte("8"), idKind: []byte(idA)})); res.Older || res.Other || res.IDErr == nil {
		t.Fatalf("Check = %+v, want the ID error only", res)
	}

	// An unreadable store ID is the error reported; the copy is still left
	// out and kept until the store has a valid ID.
	client = fake.NewClientset(leaseWith(map[string]string{Annotation: "9", IDAnnotation: "x"}))
	tr := tracker(client, memStore{stateKind: []byte("4"), idKind: []byte("not-an-id")})
	if res := check(t, tr); !res.Older || res.Other || res.IDErr == nil || errors.Is(res.IDErr, errBadIDCopy) {
		t.Fatalf("Check = %+v, want older and the store ID error", res)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != "x" || got[Annotation] != "10" {
		t.Fatalf("lease annotations %v", got)
	}
}

// A store ID that cannot be read leaves the ID check out but not the
// generation check, and Advance keeps the copy's ID.
func TestCheckWithAMalformedStoreID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "5", IDAnnotation: idB}))
	store := memStore{stateKind: []byte("2"), idKind: []byte("not-an-id")}
	tr := tracker(client, store)
	res := check(t, tr)
	if res.IDErr == nil || res.Other || !res.Older {
		t.Fatalf("Check = %+v, want an ID error and older", res)
	}
	if strings.Contains(res.IDErr.Error(), "not-an-id") {
		t.Fatalf("ID error %q holds the stored value", res.IDErr)
	}
	advance(t, tr)
	if got := leaseAnnotations(t, client); got[IDAnnotation] != idB || got[Annotation] != "6" {
		t.Fatalf("lease annotations %v", got)
	}
	if string(store[idKind]) != "not-an-id" {
		t.Fatalf("store ID replaced with %q", store[idKind])
	}
}

type noCreateStore struct{ memStore }

func (noCreateStore) CreateSafetyState(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("writes stopped")
}

func TestCheckWhenTheIDCannotBeCreated(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "5", IDAnnotation: idB}))
	res := check(t, tracker(client, noCreateStore{memStore{stateKind: []byte("2")}}))
	if res.IDErr == nil || res.Other || !res.Older {
		t.Fatalf("Check = %+v, want an ID error and older", res)
	}
}

// Two controllers opening the same new store at once end up with one ID and
// neither reports the store as other. Raises by separate controllers are not
// serialised, so a late one can put the store behind the copy; only the ID is
// asserted.
func TestConcurrentFirstChecksAgreeOnTheID(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "1"}))
	store := &slowStore{data: memStore{stateKind: []byte("1")}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr := tracker(client, store)
			if res, err := tr.Check(context.Background()); err != nil || res.Other || res.IDErr != nil {
				t.Errorf("Check = %+v, %v", res, err)
			}
			if err := tr.Advance(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := leaseAnnotations(t, client)[IDAnnotation]; got != string(store.data[idKind]) || !validID(got) {
		t.Fatalf("lease ID %q, store ID %q", got, store.data[idKind])
	}
}

// raceStore runs raise once, just before or just after the first read of
// the stored generation.
type raceStore struct {
	memStore
	before bool
	raise  func()
}

func (s *raceStore) LoadSafetyState(ctx context.Context, kind string) ([]byte, error) {
	raise := s.raise
	if kind == stateKind {
		s.raise = nil
	}
	if raise != nil && kind == stateKind && s.before {
		raise()
	}
	payload, err := s.memStore.LoadSafetyState(ctx, kind)
	if raise != nil && kind == stateKind && !s.before {
		raise()
	}
	return payload, err
}

// A controller that still raises the generation while another one checks it,
// as a leader that lost the Lease in the middle of a raise does, does not make
// the store look older, wherever its raise falls in the check.
func TestCheckDuringARaiseByAnotherController(t *testing.T) {
	for _, before := range []bool{true, false} {
		client := fake.NewClientset(leaseWith(map[string]string{Annotation: "4", IDAnnotation: idA}))
		data := memStore{stateKind: []byte("4"), idKind: []byte(idA)}
		raised := false
		store := &raceStore{memStore: data, before: before, raise: func() {
			advance(t, tracker(client, data))
			raised = true
		}}
		res, err := tracker(client, store).Check(context.Background())
		if err != nil || res != (Result{}) || !raised {
			t.Fatalf("raise before the store read %v: Check = %+v, %v (raised %v)", before, res, err, raised)
		}
	}
}

// lostCreateStore is a store whose ID another controller creates between
// this one finding none and creating its own.
type lostCreateStore struct{ memStore }

func (s lostCreateStore) CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error) {
	if _, err := s.memStore.CreateSafetyState(ctx, kind, []byte(idA)); err != nil {
		return nil, err
	}
	return s.memStore.CreateSafetyState(ctx, kind, payload)
}

// The controller whose ID lost the insert did not find one either: the store
// had no ID and is compared by generation only.
func TestCheckWhenAnotherControllerCreatesTheIDFirst(t *testing.T) {
	client := fake.NewClientset(leaseWith(map[string]string{Annotation: "3", IDAnnotation: idB}))
	store := lostCreateStore{memStore{stateKind: []byte("1")}}
	if res := check(t, tracker(client, store)); res != (Result{Older: true}) {
		t.Fatalf("Check = %+v, want older only", res)
	}
	if string(store.memStore[idKind]) != idA {
		t.Fatalf("store ID %q, want the first one stored", store.memStore[idKind])
	}
}
