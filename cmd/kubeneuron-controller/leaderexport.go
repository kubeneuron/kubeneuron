// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

const (
	// leaseDuration is how long a replica that stopped renewing the Lease
	// keeps it from the others.
	leaseDuration = 15 * time.Second
	// lastPushTimeout bounds the last export of a leader that stops. The next
	// leader waits for it, and a Collector that does not answer must not hold
	// the hand-over up for longer.
	lastPushTimeout = 2 * time.Second
)

// watchedLock is the Lease lock of the election. It knows until when no other
// replica can take the Lease, from the answers client-go gets, and it calls
// beforeRelease before client-go gives the Lease up. client-go itself says
// that a leadership ended only after it gave the Lease up.
type watchedLock struct {
	resourcelock.Interface
	duration      time.Duration
	beforeRelease func()
	released      sync.Once
	// halt ends the process at once.
	halt func()
	// taken is set once this process took the Lease, releasing once it
	// gives the Lease up.
	taken, releasing atomic.Bool
	until            atomic.Pointer[time.Time]
	leadership       leadership
}

// heldUntil returns the time until which no other replica can take the Lease,
// or the zero time when this process does not hold it.
func (l *watchedLock) heldUntil() time.Time {
	if until := l.until.Load(); until != nil {
		return *until
	}
	return time.Time{}
}

func (l *watchedLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	other := err == nil && record.HolderIdentity != l.Identity()
	if other && l.taken.Load() {
		l.leadership.end()
		l.haltBefore(time.Now())
	}
	if other || apierrors.IsNotFound(err) {
		l.until.Store(nil)
	}
	return record, raw, err
}

func (l *watchedLock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.write(ctx, record, l.Interface.Create)
}

func (l *watchedLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if record.HolderIdentity != l.Identity() {
		return l.giveUp(ctx, record)
	}
	return l.write(ctx, record, l.Interface.Update)
}

// write counts the time from before the request: another replica counts it
// from when it sees the new record, which is later.
func (l *watchedLock) write(ctx context.Context, record resourcelock.LeaderElectionRecord, send func(context.Context, resourcelock.LeaderElectionRecord) error) error {
	until := time.Now().Add(l.duration)
	err := send(ctx, record)
	if err == nil {
		l.until.Store(&until)
		l.taken.Store(true)
	}
	return err
}

// leaderExport lets only the replica that leads export its metrics over OTLP.
// Two replicas on one node have the same resource attributes, so a metrics
// store cannot tell their series apart. A scrape still reads each replica.
type leaderExport struct {
	ctx  context.Context
	lock *watchedLock
	gate *telemetry.Gate
}

// newLeaderExport returns the export of a replica that leads while leading is
// true and it holds the Lease. ctx ends when the process is to stop, and halt
// ends it at once.
func newLeaderExport(ctx context.Context, leading *atomic.Bool, halt func()) *leaderExport {
	e := &leaderExport{ctx: ctx, lock: &watchedLock{duration: leaseDuration, halt: halt}}
	e.lock.beforeRelease = e.end
	e.gate = telemetry.NewGate(func() time.Time {
		if !leading.Load() {
			return time.Time{}
		}
		return e.lock.heldUntil()
	})
	return e
}

// watch returns lock with the export tied to it, for the election to use.
func (e *leaderExport) watch(lock resourcelock.Interface) resourcelock.Interface {
	e.lock.Interface = lock
	return e.lock
}

// end ends the export for good. On a planned stop the leader still holds the
// Lease, and its counts since the last export would be lost with the process,
// so it exports once more. A leader that failed to renew the Lease does not.
func (e *leaderExport) end() {
	var lastPush time.Duration
	if e.ctx.Err() != nil {
		lastPush = lastPushTimeout
	}
	e.gate.Close(lastPush)
}
