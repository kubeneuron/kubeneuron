// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
)

// cutLock is the way of one replica to the API server. Once cut is set, no
// write is accepted: it is refused at once, or hangs until its context ends.
type cutLock struct {
	resourcelock.Interface
	cut atomic.Bool
	// get and update say which requests hang. With lands, the update that
	// gives the Lease up reaches the API server and only its answer is lost.
	get, update, lands bool
}

func (l *cutLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if l.cut.Load() && l.get {
		<-ctx.Done()
		return nil, nil, errors.New("no answer")
	}
	return l.Interface.Get(ctx)
}

func (l *cutLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if l.cut.Load() {
		if l.lands && record.LeaseDurationSeconds == int(leaderexport.HandOver/time.Second) {
			_ = l.Interface.Update(ctx, record)
		}
		if l.update {
			<-ctx.Done()
		}
		return errors.New("no answer")
	}
	return l.Interface.Update(ctx, record)
}

// elected is one replica in an election with short times.
type elected struct {
	lock    *leaderexport.WatchedLock
	hold    *leaseHold
	leading atomic.Bool
	// lost is closed when the replica lost the lead, halted when its process
	// had to end at once.
	lost, halted chan struct{}
}

// acts reports whether the replica serves as the leader.
func (r *elected) acts() bool { return r.hold.holds() || r.leading.Load() }

// leads reports whether the replica has all that a leader has.
func (r *elected) leads() bool { return r.hold.holds() && r.leading.Load() }

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func elect(ctx context.Context, lock resourcelock.Interface) *elected {
	const duration = 4 * time.Second
	r := &elected{hold: newLeaseHold(true), lost: make(chan struct{}), halted: make(chan struct{})}
	halt := sync.OnceFunc(func() { close(r.halted) })
	r.lock = &leaderexport.WatchedLock{Lock: leaderexport.NewLock(lock, duration, func() {}), Halt: halt}
	go leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: r.lock, LeaseDuration: duration, RenewDeadline: 3 * time.Second, RetryPeriod: 200 * time.Millisecond, ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leadCtx context.Context) {
				leadCtx = r.lock.Lead(leadCtx, func() {
					r.hold.drop()
					r.leading.Store(false)
				}, func() { close(r.lost) })
				r.hold.take(leadCtx)
				r.leading.Store(true)
			},
			OnStoppedLeading: func() {
				r.hold.drop()
				r.leading.Store(false)
			},
		},
	})
	return r
}

func waitUntil(t *testing.T, what string, limit time.Duration, is func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not in %v", what, limit)
		}
	}
}

func leaseOf(client *fake.Clientset, id string) resourcelock.Interface {
	return &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: rigLease, Namespace: "kube-neuron"},
		Client:     client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: id},
	}
}

// takesOver waits until next leads, and fails when the one before still acts
// or its process still runs then.
func takesOver(t *testing.T, before, next *elected) {
	t.Helper()
	waitUntil(t, "the second leader", 20*time.Second, func() bool {
		if next.acts() {
			if before.acts() {
				t.Fatal("two replicas act as the leader")
			}
			if !isClosed(before.halted) {
				t.Fatal("the process of the old leader still runs")
			}
		}
		return next.leads()
	})
}

// A leader whose requests to the API server have no answer stops acting, and
// its process ends, before another replica can take the Lease.
func TestLeaderWithoutAnswersStopsBeforeTheNextLeads(t *testing.T) {
	for name, lock := range map[string]*cutLock{
		"writes are refused, reads hang":            {get: true},
		"writes are refused":                        {},
		"writes hang":                               {update: true},
		"reads and writes hang":                     {get: true, update: true},
		"the release lands and its answer does not": {update: true, lands: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			client := fake.NewClientset()
			lock.Interface = leaseOf(client, "old")
			old := elect(ctx, lock)
			waitUntil(t, "the first leader", 10*time.Second, old.leads)
			next := elect(ctx, leaseOf(client, "new"))
			time.Sleep(500 * time.Millisecond)
			lock.cut.Store(true)
			takesOver(t, old, next)
			if !isClosed(old.lost) {
				t.Fatal("the old leader was not told that it lost the lead")
			}
		})
	}
}

// A process that is told to stop and goes on running ends before another
// replica can take the Lease, whether the API server answers it or not.
func TestStoppedLeaderEndsBeforeTheNextLeads(t *testing.T) {
	for name, tc := range map[string]struct {
		lock *cutLock
		cut  bool
		// from and to bound the time until the next replica leads.
		from, to time.Duration
	}{
		"the Lease is handed over": {lock: &cutLock{}, from: 1500 * time.Millisecond, to: 3500 * time.Millisecond},
		"reads hang":               {lock: &cutLock{get: true}, cut: true, from: 2 * time.Second, to: 6 * time.Second},
		"writes hang":              {lock: &cutLock{update: true}, cut: true, from: 2 * time.Second, to: 6 * time.Second},
		"the release lands and its answer does not": {lock: &cutLock{update: true, lands: true}, cut: true, from: 1500 * time.Millisecond, to: 3500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			oldCtx, stopOld := context.WithCancel(context.Background())
			defer stopOld()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			client := fake.NewClientset()
			tc.lock.Interface = leaseOf(client, "old")
			old := elect(oldCtx, tc.lock)
			waitUntil(t, "the first leader", 10*time.Second, old.leads)
			next := elect(ctx, leaseOf(client, "new"))
			time.Sleep(500 * time.Millisecond)
			tc.lock.cut.Store(tc.cut)
			stopped := time.Now()
			stopOld()
			takesOver(t, old, next)
			if took := time.Since(stopped); took < tc.from || took > tc.to {
				t.Fatalf("the next replica led after %v, want %v to %v", took, tc.from, tc.to)
			}
			if isClosed(old.lost) {
				t.Fatal("a planned stop was reported as a lost lead")
			}
		})
	}
}

// Renewals keep the leadership beyond the time of one Lease.
func TestLeadershipLastsWhileTheLeaseIsRenewed(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	r := elect(ctx, leaseOf(fake.NewClientset(), "this"))
	waitUntil(t, "leadership", 10*time.Second, r.leads)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if !r.leads() || isClosed(r.halted) {
			t.Fatal("the leadership ended while the Lease was renewed")
		}
	}
}

// scriptedLock answers as the test says.
type scriptedLock struct {
	holder string
	err    error
	// updated is when the last update arrived; each takes a moment.
	updated time.Time
}

func (l *scriptedLock) Get(context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if l.err != nil {
		return nil, nil, l.err
	}
	return &resourcelock.LeaderElectionRecord{HolderIdentity: l.holder}, nil, nil
}
func (l *scriptedLock) Create(context.Context, resourcelock.LeaderElectionRecord) error { return l.err }
func (l *scriptedLock) Update(context.Context, resourcelock.LeaderElectionRecord) error {
	l.updated = time.Now()
	time.Sleep(5 * time.Millisecond)
	return l.err
}
func (l *scriptedLock) RecordEvent(string) {}
func (l *scriptedLock) Identity() string   { return "this" }
func (l *scriptedLock) Describe() string   { return "test" }
