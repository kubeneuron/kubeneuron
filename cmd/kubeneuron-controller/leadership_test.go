// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		if l.lands && record.LeaseDurationSeconds == int(handOver/time.Second) {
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
	lock    *watchedLock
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
	r.lock = &watchedLock{Lock: leaderexport.NewLock(lock, duration, func() {}), halt: halt}
	go leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: r.lock, LeaseDuration: duration, RenewDeadline: 3 * time.Second, RetryPeriod: 200 * time.Millisecond, ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leadCtx context.Context) {
				leadCtx = r.lock.lead(leadCtx, func() {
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

// ledLock returns a lock that holds the Lease, its leadership, and counters
// of the calls to ended and lost. A halt closes the last channel.
func ledLock(t *testing.T, beforeRelease func()) (*watchedLock, *scriptedLock, context.Context, *atomic.Int32, *atomic.Int32, chan struct{}) {
	t.Helper()
	script := &scriptedLock{}
	lock := &watchedLock{Lock: leaderexport.NewLock(script, time.Hour, beforeRelease)}
	halted := make(chan struct{})
	lock.halt = sync.OnceFunc(func() { close(halted) })
	if err := lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	var ended, lost atomic.Int32
	leadCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return lock, script, lock.lead(leadCtx, func() { ended.Add(1) }, func() { lost.Add(1) }), &ended, &lost, halted
}

// The leadership is over before the request that gives the Lease up is sent,
// and the last export comes first. The Lease keeps its holder for handOver.
func TestLeadershipEndsBeforeTheRelease(t *testing.T) {
	exported := false
	var ctx context.Context
	lock, _, leadCtx, ended, lost, _ := ledLock(t, func() { exported = ctx.Err() == nil })
	ctx = leadCtx
	sent := false
	var record resourcelock.LeaderElectionRecord
	lock.Interface = updateFunc{lock.Interface, func(r resourcelock.LeaderElectionRecord) {
		sent, record = ctx.Err() != nil && ended.Load() == 1, r
	}}
	if err := lock.Update(context.Background(), resourcelock.LeaderElectionRecord{LeaderTransitions: 7}); err != nil {
		t.Fatal(err)
	}
	if !exported || !sent {
		t.Fatalf("last export before the end = %v, end before the release = %v, want both", exported, sent)
	}
	if want := (resourcelock.LeaderElectionRecord{HolderIdentity: "this", LeaseDurationSeconds: 2, LeaderTransitions: 7}); record != want {
		t.Fatalf("the Lease was given up with %+v, want %+v", record, want)
	}
	time.Sleep(50 * time.Millisecond)
	if ended.Load() != 1 || lost.Load() != 0 {
		t.Fatalf("ended %d times and lost %d times, want 1 and 0", ended.Load(), lost.Load())
	}
}

type updateFunc struct {
	resourcelock.Interface
	before func(resourcelock.LeaderElectionRecord)
}

func (l updateFunc) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	l.before(record)
	return l.Interface.Update(ctx, record)
}

// A Lease that is given up shortly before others could take it anyway does not
// let the process run any longer than that.
func TestReleaseDoesNotOutlastTheLease(t *testing.T) {
	halted := make(chan struct{})
	lock := &watchedLock{Lock: leaderexport.NewLock(&scriptedLock{}, time.Second, func() {}), halt: sync.OnceFunc(func() { close(halted) })}
	if err := lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	held := lock.HeldUntil()
	if err := lock.Update(context.Background(), resourcelock.LeaderElectionRecord{}); err != nil {
		t.Fatal(err)
	}
	await(t, "the end of the process", halted)
	if !time.Now().Before(held) {
		t.Fatal("the process outlasted the Lease")
	}
}

// A Lease that names another replica ends the leadership at once, also when
// the Lease was deleted before; a deleted Lease alone does not, because
// client-go creates it again.
func TestLeadershipEndsWhenTheLeaseNamesAnother(t *testing.T) {
	lock, script, ctx, ended, lost, halted := ledLock(t, func() {})
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, rigLease)
	_, _, _ = lock.Get(context.Background())
	if ctx.Err() != nil || isClosed(halted) {
		t.Fatal("a deleted Lease ended the leadership")
	}
	script.err, script.holder = nil, "other"
	_, _, _ = lock.Get(context.Background())
	if ctx.Err() == nil || ended.Load() != 1 {
		t.Fatalf("context error %v, ended %d times; want an ended leadership", ctx.Err(), ended.Load())
	}
	waitUntil(t, "the report", 5*time.Second, func() bool { return lost.Load() == 1 })
	await(t, "the end of the process", halted)
}

// A replica that made the Lease has taken it, before any renewal.
func TestLeadershipEndsWhenTheCreatedLeaseNamesAnother(t *testing.T) {
	script := &scriptedLock{holder: "other"}
	lock := &watchedLock{Lock: leaderexport.NewLock(script, time.Hour, func() {})}
	halted := make(chan struct{})
	lock.halt = sync.OnceFunc(func() { close(halted) })
	if err := lock.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	ctx := lock.lead(t.Context(), func() {}, func() {})
	_, _, _ = lock.Get(context.Background())
	if ctx.Err() == nil {
		t.Fatal("the leadership goes on")
	}
	await(t, "the end of the process", halted)
}

// A Lease that was deleted between the win and the callback of client-go gives
// the leadership no time: it ends at once, and the process ends with it. That
// client-go creates the Lease again later does not change it.
func TestLeadershipOfADeletedLeaseDoesNotBegin(t *testing.T) {
	script := &scriptedLock{}
	halted := make(chan struct{})
	lock := &watchedLock{Lock: leaderexport.NewLock(script, time.Hour, func() {}), halt: sync.OnceFunc(func() { close(halted) })}
	record := resourcelock.LeaderElectionRecord{HolderIdentity: "this"}
	if err := lock.Update(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, rigLease)
	_, _, _ = lock.Get(t.Context())
	script.err = nil
	var ended atomic.Int32
	lost := make(chan struct{})
	ctx := lock.lead(t.Context(), func() { ended.Add(1) }, func() { close(lost) })
	await(t, "the end of the leadership", ctx.Done())
	await(t, "the report", lost)
	if err := lock.Create(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	await(t, "the end of the process", halted)
	if ctx.Err() == nil || ended.Load() != 1 {
		t.Fatalf("context error %v, ended %d times; want an ended leadership", ctx.Err(), ended.Load())
	}
}

// A Lease that was deleted later, and that client-go could not create again,
// leaves the leadership the time of its last renewal and no more.
func TestLeadershipOfADeletedLeaseEndsInTime(t *testing.T) {
	script := &scriptedLock{}
	halted := make(chan struct{})
	held := leadMargin + time.Second
	lock := &watchedLock{Lock: leaderexport.NewLock(script, held, func() {}), halt: sync.OnceFunc(func() { close(halted) })}
	if err := lock.Update(t.Context(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	until := lock.HeldUntil()
	lost := make(chan struct{})
	ctx := lock.lead(t.Context(), func() {}, func() { close(lost) })
	if ctx.Err() != nil {
		t.Fatal("the leadership ended while the Lease was held")
	}
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, rigLease)
	_, _, _ = lock.Get(t.Context())
	await(t, "the end of the leadership", ctx.Done())
	if left := time.Until(until); left <= 0 {
		t.Errorf("the leadership ended %v after another replica could take the Lease", -left)
	}
	await(t, "the report", lost)
	await(t, "the end of the process", halted)
	if left := time.Until(until); left <= 0 {
		t.Errorf("the process ended %v after another replica could take the Lease", -left)
	}
}

// A leadership that ended before the callback of client-go ran stays ended.
func TestLeadershipThatEndedDoesNotBegin(t *testing.T) {
	var l leadership
	l.end()
	calls := 0
	if ctx := l.begin(context.Background(), func() { calls++ }); ctx.Err() == nil || calls != 1 {
		t.Fatalf("context error %v, ended %d times; want an ended leadership", ctx.Err(), calls)
	}
	l.end()
	if calls != 1 {
		t.Fatalf("ended %d times, want once", calls)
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
