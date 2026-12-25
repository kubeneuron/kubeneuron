// SPDX-License-Identifier: Apache-2.0

package leaderexport

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// ledLock returns a lock that holds the Lease, its leadership, and counters
// of the calls to ended and lost. A halt closes the last channel.
func ledLock(t *testing.T, beforeRelease func()) (*WatchedLock, *scriptedLock, context.Context, *atomic.Int32, *atomic.Int32, chan struct{}) {
	t.Helper()
	script := &scriptedLock{}
	lock := &WatchedLock{Lock: NewLock(script, time.Hour, beforeRelease)}
	halted := make(chan struct{})
	lock.Halt = sync.OnceFunc(func() { close(halted) })
	if err := lock.Update(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	var ended, lost atomic.Int32
	leadCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return lock, script, lock.Lead(leadCtx, func() { ended.Add(1) }, func() { lost.Add(1) }), &ended, &lost, halted
}

// The leadership is over before the request that gives the Lease up is sent,
// and the last export comes first. The Lease keeps its holder for HandOver.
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
	lock := &WatchedLock{Lock: NewLock(&scriptedLock{}, time.Second, func() {}), Halt: sync.OnceFunc(func() { close(halted) })}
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
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, "leader")
	_, _, _ = lock.Get(context.Background())
	if ctx.Err() != nil || isClosed(halted) {
		t.Fatal("a deleted Lease ended the leadership")
	}
	script.err, script.holder = nil, "other"
	_, _, _ = lock.Get(context.Background())
	if ctx.Err() == nil || ended.Load() != 1 {
		t.Fatalf("context error %v, ended %d times; want an ended leadership", ctx.Err(), ended.Load())
	}
	await(t, "the end of the process", halted)
	for end := time.Now().Add(5 * time.Second); lost.Load() != 1; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the end of the leadership was not reported")
		}
	}
}

// A replica that made the Lease has taken it, before any renewal.
func TestLeadershipEndsWhenTheCreatedLeaseNamesAnother(t *testing.T) {
	script := &scriptedLock{holder: "other"}
	lock := &WatchedLock{Lock: NewLock(script, time.Hour, func() {})}
	halted := make(chan struct{})
	lock.Halt = sync.OnceFunc(func() { close(halted) })
	if err := lock.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	ctx := lock.Lead(t.Context(), func() {}, func() {})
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
	lock := &WatchedLock{Lock: NewLock(script, time.Hour, func() {}), Halt: sync.OnceFunc(func() { close(halted) })}
	record := resourcelock.LeaderElectionRecord{HolderIdentity: "this"}
	if err := lock.Update(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, "leader")
	_, _, _ = lock.Get(t.Context())
	script.err = nil
	var ended atomic.Int32
	lost := make(chan struct{})
	ctx := lock.Lead(t.Context(), func() { ended.Add(1) }, func() { close(lost) })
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
	lock := &WatchedLock{Lock: NewLock(script, held, func() {}), Halt: sync.OnceFunc(func() { close(halted) })}
	if err := lock.Update(t.Context(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	until := lock.HeldUntil()
	lost := make(chan struct{})
	ctx := lock.Lead(t.Context(), func() {}, func() { close(lost) })
	if ctx.Err() != nil {
		t.Fatal("the leadership ended while the Lease was held")
	}
	script.err = apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, "leader")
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

// A leader that cannot renew the Lease stops acting two seconds before another
// replica can take it. The documentation names that number, so it stands here
// as a number too.
func TestLeadershipEndsTwoSecondsBeforeTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lock := &WatchedLock{Lock: NewLock(&scriptedLock{}, 15*time.Second, func() {}), Halt: func() {}}
		renewed := time.Now()
		if err := lock.Update(t.Context(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
			t.Fatal(err)
		}
		ctx := lock.Lead(t.Context(), func() {}, func() {})
		await(t, "the end of the leadership", ctx.Done())
		if left := time.Until(renewed.Add(15 * time.Second)); left != 2*time.Second {
			t.Fatalf("the leadership ended %v before another replica could take the Lease, want 2 s", left)
		}
	})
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

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func await(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: not in 30 s", what)
	}
}
