// SPDX-License-Identifier: Apache-2.0

package leaderexport

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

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

// The lock knows the Lease as held for one lease duration from each renewal
// that was accepted, and not once it saw it gone or with another holder.
func TestLockHeldUntil(t *testing.T) {
	ctx := context.Background()
	mine := resourcelock.LeaderElectionRecord{HolderIdentity: "this"}
	gone := apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, "leader")
	refused := errors.New("refused")
	for _, tc := range []struct {
		name string
		// then is what happens after a renewal that was accepted.
		then func(l *Lock, in *scriptedLock)
		held bool
	}{
		{"nothing", func(*Lock, *scriptedLock) {}, true},
		{"a read with this holder", func(l *Lock, in *scriptedLock) { in.holder = "this"; _, _, _ = l.Get(ctx) }, true},
		{"a read with another holder", func(l *Lock, in *scriptedLock) { in.holder = "other"; _, _, _ = l.Get(ctx) }, false},
		{"a read with no holder", func(l *Lock, in *scriptedLock) { _, _, _ = l.Get(ctx) }, false},
		{"a read that finds no Lease", func(l *Lock, in *scriptedLock) { in.err = gone; _, _, _ = l.Get(ctx) }, false},
		{"a read that failed", func(l *Lock, in *scriptedLock) { in.err = refused; _, _, _ = l.Get(ctx) }, true},
		{"a renewal that failed", func(l *Lock, in *scriptedLock) { in.err = refused; _ = l.Update(ctx, mine) }, true},
		{"a release", func(l *Lock, in *scriptedLock) { _ = l.Update(ctx, resourcelock.LeaderElectionRecord{}) }, false},
		{"a release that failed", func(l *Lock, in *scriptedLock) {
			in.err = refused
			_ = l.Update(ctx, resourcelock.LeaderElectionRecord{})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &scriptedLock{}
			l := NewLock(in, time.Minute, func() {})
			if !l.HeldUntil().IsZero() {
				t.Fatal("held before the first renewal")
			}
			before := time.Now()
			if err := l.Update(ctx, mine); err != nil {
				t.Fatal(err)
			}
			first := l.HeldUntil()
			if first.Before(before.Add(time.Minute)) || first.After(in.updated.Add(time.Minute)) {
				t.Fatalf("held until %v after the renewal began, want one minute", first.Sub(before))
			}
			tc.then(l, in)
			if got := l.HeldUntil(); tc.held && !got.Equal(first) || !tc.held && !got.IsZero() {
				t.Fatalf("held until %v, renewed until %v, want held = %v", got, first, tc.held)
			}
		})
	}
}

// A refused first write does not make a replica the holder.
func TestLockRefusedCreate(t *testing.T) {
	l := NewLock(&scriptedLock{err: errors.New("refused")}, time.Minute, func() {})
	if err := l.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err == nil {
		t.Fatal("the error is lost")
	}
	if !l.HeldUntil().IsZero() {
		t.Fatal("held after a refused write")
	}
}

// What has to run before the Lease is given up runs once, before the request,
// and while the Lease is still held.
func TestLockPreparesReleaseOnce(t *testing.T) {
	ctx := context.Background()
	in := &scriptedLock{}
	calls := 0
	var l *Lock
	l = NewLock(in, time.Minute, func() {
		calls++
		if l.HeldUntil().IsZero() || !in.updated.IsZero() {
			t.Error("ran after the Lease was given up")
		}
	})
	if err := l.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	l.PrepareRelease()
	for range 2 {
		if err := l.Update(ctx, resourcelock.LeaderElectionRecord{}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("ran %d times, want once", calls)
	}
}
