// SPDX-License-Identifier: Apache-2.0

// Package leaderexport ends what only a leader does before another replica can
// lead: its work, its process and the export of its metrics over OTLP.
package leaderexport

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
	// LeaseDuration is how long a replica that stopped renewing the Lease
	// keeps it from the others. An election with an Export must use it.
	LeaseDuration = 15 * time.Second
	// lastPushTimeout bounds the last export of a leader that stops. The next
	// leader waits for it, and a Collector that does not answer must not hold
	// the hand-over up for longer.
	lastPushTimeout = 2 * time.Second
)

// Lock is the Lease lock of an election. It knows until when no other
// replica can take the Lease, from the answers client-go gets, and it calls
// beforeRelease before client-go gives the Lease up. client-go itself says
// that a leadership ended only after it gave the Lease up.
type Lock struct {
	resourcelock.Interface
	duration      time.Duration
	beforeRelease func()
	released      sync.Once
	until         atomic.Pointer[time.Time]
}

// NewLock returns lock, watched, for an election with this Lease duration.
// beforeRelease runs once, before the Lease is given up.
func NewLock(lock resourcelock.Interface, duration time.Duration, beforeRelease func()) *Lock {
	return &Lock{Interface: lock, duration: duration, beforeRelease: beforeRelease}
}

// HeldUntil returns the time until which no other replica can take the Lease,
// or the zero time when this process does not hold it.
func (l *Lock) HeldUntil() time.Time {
	if until := l.until.Load(); until != nil {
		return *until
	}
	return time.Time{}
}

// Get reads the Lease.
func (l *Lock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	if err == nil && record.HolderIdentity != l.Identity() || apierrors.IsNotFound(err) {
		l.until.Store(nil)
	}
	return record, raw, err
}

// Create takes a Lease that does not exist yet.
func (l *Lock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.write(ctx, record, l.Interface.Create)
}

// Update takes or renews the Lease, or gives it up when record does not name
// this holder.
func (l *Lock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if record.HolderIdentity != l.Identity() {
		return l.Release(ctx, record)
	}
	return l.write(ctx, record, l.Interface.Update)
}

// write counts the time from before the request: another replica counts it
// from when it sees the new record, which is later.
func (l *Lock) write(ctx context.Context, record resourcelock.LeaderElectionRecord, send func(context.Context, resourcelock.LeaderElectionRecord) error) error {
	until := time.Now().Add(l.duration)
	err := send(ctx, record)
	if err == nil {
		l.until.Store(&until)
	}
	return err
}

// PrepareRelease runs what has to run before the Lease is given up. Release
// does not run it again.
func (l *Lock) PrepareRelease() { l.released.Do(l.beforeRelease) }

// Release gives the Lease up with record.
func (l *Lock) Release(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	l.PrepareRelease()
	l.until.Store(nil)
	return l.Interface.Update(ctx, record)
}

// Export lets only the replica that leads export its metrics over OTLP. Two
// replicas can have the same resource attributes, and a metrics store cannot
// tell their series apart then. A scrape still reads each replica.
type Export struct {
	// Gate holds the export back while the replica does not lead.
	Gate *telemetry.Gate

	stopping context.Context
	lock     *Lock
}

// New returns the export of a replica that leads while leading returns true
// and it holds the Lease. stopping ends when the process is to stop.
func New(stopping context.Context, leading func() bool) *Export {
	e := &Export{stopping: stopping}
	e.lock = NewLock(nil, LeaseDuration, e.End)
	e.Gate = telemetry.NewGate(func() time.Time {
		if !leading() {
			return time.Time{}
		}
		return e.lock.HeldUntil()
	})
	return e
}

// Watch returns lock with the export tied to it, for the election to use.
func (e *Export) Watch(lock resourcelock.Interface) *Lock {
	e.lock.Interface = lock
	return e.lock
}

// End ends the export for good. On a planned stop the leader still holds the
// Lease, and its counts since the last export would be lost with the process,
// so it exports once more. A leader that failed to renew the Lease does not.
func (e *Export) End() {
	var lastPush time.Duration
	if e.stopping.Err() != nil {
		lastPush = lastPushTimeout
	}
	e.Gate.Close(lastPush)
}
