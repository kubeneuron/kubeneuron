// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/storegen"
)

// ReplaceSafetyState checks the conditional write of a safety state row: it
// is written only while the row holds what the caller read, and of callers
// on two handles replacing the same payload at once exactly one does. open
// returns two handles of one new, empty database.
func ReplaceSafetyState(t *testing.T, open func(t *testing.T) (*sqlcore.Core, *sqlcore.Core)) {
	ctx := context.Background()
	load := func(t *testing.T, c *sqlcore.Core) string {
		t.Helper()
		got, err := c.LoadSafetyState(ctx, "storetest")
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			return "<none>"
		}
		return string(got)
	}

	t.Run("a missing row is created once", func(t *testing.T) {
		c, _ := open(t)
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("1"), []byte("2")); err != nil || ok {
			t.Fatalf("replace of a missing row = %v, %v; want not written", ok, err)
		}
		if got := load(t, c); got != "<none>" {
			t.Fatalf("row %q after a refused replace", got)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", nil, []byte("1")); err != nil || !ok {
			t.Fatalf("first create = %v, %v; want written", ok, err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", nil, []byte("9")); err != nil || ok {
			t.Fatalf("second create = %v, %v; want not written", ok, err)
		}
		if got := load(t, c); got != "1" {
			t.Fatalf("row %q, want 1", got)
		}
	})

	t.Run("only the payload read is replaced", func(t *testing.T) {
		c, _ := open(t)
		if err := c.SaveSafetyState(ctx, "storetest", []byte("3")); err != nil {
			t.Fatal(err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("2"), []byte("4")); err != nil || ok {
			t.Fatalf("replace of a changed row = %v, %v; want not written", ok, err)
		}
		if ok, err := c.ReplaceSafetyState(ctx, "storetest", []byte("3"), []byte("4")); err != nil || !ok {
			t.Fatalf("replace = %v, %v; want written", ok, err)
		}
		if got := load(t, c); got != "4" {
			t.Fatalf("row %q, want 4", got)
		}
	})

	t.Run("concurrent replaces on two handles: one wins", func(t *testing.T) {
		a, b := open(t)
		if err := a.SaveSafetyState(ctx, "storetest", []byte("0")); err != nil {
			t.Fatal(err)
		}
		const callers = 16
		won := make([]bool, callers)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range callers {
			c := a
			if i%2 == 1 {
				c = b
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				won[i], errs[i] = c.ReplaceSafetyState(ctx, "storetest", []byte("0"), []byte(strconv.Itoa(i+1)))
			}()
		}
		close(start)
		wg.Wait()
		winner := -1
		for i := range callers {
			if errs[i] != nil {
				t.Fatalf("caller %d: %v", i, errs[i])
			}
			if won[i] {
				if winner >= 0 {
					t.Fatalf("callers %d and %d both replaced the row", winner, i)
				}
				winner = i
			}
		}
		if winner < 0 {
			t.Fatal("no caller replaced the row")
		}
		if got := load(t, b); got != strconv.Itoa(winner+1) {
			t.Fatalf("row %q, want caller %d's", got, winner)
		}
	})
}

// StoreGeneration checks the store generation raise of two controllers on
// two handles of one store, where one of them, a leader that lost the Lease,
// raises late: it read the store before the other raised it twice. open
// returns two handles of one new, empty database.
func StoreGeneration(t *testing.T, open func(t *testing.T) (*sqlcore.Core, *sqlcore.Core)) {
	ctx := context.Background()
	const ns, name = "kube-neuron", "fleet-controller"

	setup := func(t *testing.T) (*sqlcore.Core, *sqlcore.Core, *fake.Clientset, *storegen.Tracker) {
		t.Helper()
		late, current := open(t)
		client := fake.NewClientset()
		next := storegen.New(current, client.CoordinationV1().Leases(ns), name, nil)
		if err := next.Advance(ctx); err != nil {
			t.Fatal(err)
		}
		return late, current, client, next
	}
	raise := func(t *testing.T, tr *storegen.Tracker, times int) {
		t.Helper()
		for range times {
			if err := tr.Advance(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	generations := func(t *testing.T, c *sqlcore.Core, client *fake.Clientset) (stored, copied uint64) {
		t.Helper()
		payload, err := c.LoadSafetyState(ctx, "store_generation")
		if err != nil {
			t.Fatal(err)
		}
		lease, err := client.CoordinationV1().Leases(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored, err = strconv.ParseUint(string(payload), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		copied, err = strconv.ParseUint(lease.Annotations[storegen.Annotation], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return stored, copied
	}

	// The late leader's copy write is refused, as when its leadership ended
	// right after its store write: the store must not be left behind the
	// copy the other leader wrote.
	t.Run("a late raise without its copy write", func(t *testing.T) {
		late, current, client, next := setup(t)
		leases := &hookedLeases{LeaseInterface: client.CoordinationV1().Leases(ns)}
		// The late leader's second read is the store ID, after it read the
		// generation and its copy.
		store := &hookedStore{Core: late, afterLoad: map[int]func(){2: func() {
			raise(t, next, 2)
			leases.refuse = true
		}}}
		if err := storegen.New(store, leases, name, nil).Advance(ctx); err == nil {
			t.Fatal("late raise succeeded with its copy write refused")
		}
		if store.loads < 2 {
			t.Fatalf("late raise read the store %d times; the hook did not run", store.loads)
		}
		stored, copied := generations(t, current, client)
		if stored < copied {
			t.Fatalf("store generation %d behind its copy %d", stored, copied)
		}
		res, err := storegen.New(current, client.CoordinationV1().Leases(ns), name, nil).Check(ctx)
		if err != nil || res != (storegen.Result{}) {
			t.Fatalf("Check = %+v, %v; want neither older nor other", res, err)
		}
	})

	// The other leader raises after the late one read the store: the late
	// raise reads again and still raises past it.
	t.Run("a late raise reads again", func(t *testing.T) {
		late, current, client, next := setup(t)
		store := &hookedStore{Core: late, afterLoad: map[int]func(){2: func() { raise(t, next, 2) }}}
		if err := storegen.New(store, client.CoordinationV1().Leases(ns), name, nil).Advance(ctx); err != nil {
			t.Fatal(err)
		}
		if store.loads < 2 {
			t.Fatalf("late raise read the store %d times; the hook did not run", store.loads)
		}
		stored, copied := generations(t, current, client)
		if stored != 4 || copied != 4 {
			t.Fatalf("store generation %d, copy %d; want both 4", stored, copied)
		}
	})

	// The other leader raises between the late one's store and copy writes:
	// the copy keeps the higher generation.
	t.Run("a late copy write does not lower the copy", func(t *testing.T) {
		late, current, client, next := setup(t)
		leases := &hookedLeases{LeaseInterface: client.CoordinationV1().Leases(ns)}
		leases.beforeGet = map[int]func(){2: func() { raise(t, next, 1) }}
		if err := storegen.New(late, leases, name, nil).Advance(ctx); err != nil {
			t.Fatal(err)
		}
		if leases.gets < 2 {
			t.Fatalf("late raise read the Lease %d times; the hook did not run", leases.gets)
		}
		stored, copied := generations(t, current, client)
		if stored != 3 || copied != 3 {
			t.Fatalf("store generation %d, copy %d; want both 3", stored, copied)
		}
	})
}

// hookedStore runs afterLoad[n] after its nth read.
type hookedStore struct {
	*sqlcore.Core
	loads     int
	afterLoad map[int]func()
}

func (s *hookedStore) LoadSafetyState(ctx context.Context, kind string) ([]byte, error) {
	payload, err := s.Core.LoadSafetyState(ctx, kind)
	s.loads++
	if hook := s.afterLoad[s.loads]; hook != nil {
		hook()
	}
	return payload, err
}

// hookedLeases runs beforeGet[n] before its nth Get, and refuses writes once
// refuse is set.
type hookedLeases struct {
	coordinationclient.LeaseInterface
	gets      int
	beforeGet map[int]func()
	refuse    bool
}

var errLeaseWriteRefused = errors.New("lease write refused")

func (l *hookedLeases) Get(ctx context.Context, name string, opts metav1.GetOptions) (*coordinationv1.Lease, error) {
	l.gets++
	if hook := l.beforeGet[l.gets]; hook != nil {
		hook()
	}
	return l.LeaseInterface.Get(ctx, name, opts)
}

func (l *hookedLeases) Update(ctx context.Context, lease *coordinationv1.Lease, opts metav1.UpdateOptions) (*coordinationv1.Lease, error) {
	if l.refuse {
		return nil, errLeaseWriteRefused
	}
	return l.LeaseInterface.Update(ctx, lease, opts)
}

func (l *hookedLeases) Create(ctx context.Context, lease *coordinationv1.Lease, opts metav1.CreateOptions) (*coordinationv1.Lease, error) {
	if l.refuse {
		return nil, errLeaseWriteRefused
	}
	return l.LeaseInterface.Create(ctx, lease, opts)
}
