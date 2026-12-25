// SPDX-License-Identifier: Apache-2.0

package leaderexport

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const (
	// leadMargin is how long before another replica can take the Lease a
	// leader that could not renew it stops acting.
	leadMargin = 2 * time.Second
	// haltMargin is how long before that time the process ends, if it still
	// runs. Some requests do not end with the leadership on purpose, such as
	// the record of a change that was already sent to the cloud.
	haltMargin = 500 * time.Millisecond
	// HandOver is how long the Lease stays with a leader that gives it up.
	// Its process ends within that time, less haltMargin.
	HandOver = 2 * time.Second
)

// WatchedLock is the Lease lock of an election. It ends the leadership, and
// then the process, before another replica can take the Lease.
type WatchedLock struct {
	*Lock
	// Halt ends the process at once.
	Halt func()
	// taken is set once this process took the Lease, releasing once it
	// gives the Lease up.
	taken, releasing atomic.Bool
	leadership       leadership
}

// Get reads the Lease. A leadership ends when the Lease names another replica.
func (l *WatchedLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Lock.Get(ctx)
	if err == nil && record.HolderIdentity != l.Identity() && l.taken.Load() {
		l.leadership.end()
		l.haltBefore(time.Now())
	}
	return record, raw, err
}

// Create takes a Lease that does not exist yet.
func (l *WatchedLock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	err := l.Lock.Create(ctx, record)
	if err == nil {
		l.taken.Store(true)
	}
	return err
}

// Update takes or renews the Lease, or gives it up when record does not name
// this holder.
func (l *WatchedLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if record.HolderIdentity != l.Identity() {
		return l.giveUp(ctx, record)
	}
	err := l.Lock.Update(ctx, record)
	if err == nil {
		l.taken.Store(true)
	}
	return err
}

// leadership is the time during which this replica may act as the leader.
//
// client-go cancels the context of a leadership only after it tried to give
// the Lease up, and with an API server that does not answer it waits for that
// try. Another replica can take the Lease meanwhile. So a leadership here
// ends on its own, before the Lease can change hands.
type leadership struct {
	mu     sync.Mutex
	over   bool
	cancel context.CancelFunc
	ended  func()
}

// begin returns the context of the leadership that client-go started with
// leadCtx. ended is called once, when the leadership is over and its context
// is cancelled.
func (l *leadership) begin(leadCtx context.Context, ended func()) context.Context {
	ctx, cancel := context.WithCancel(leadCtx)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancel, l.ended = cancel, ended
	if l.over {
		cancel()
		ended()
	}
	return ctx
}

// end ends the leadership for good, also one that has yet to begin.
func (l *leadership) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return
	}
	l.over = true
	if l.cancel != nil {
		l.cancel()
		l.ended()
	}
}

// Lead returns the context of the leadership that client-go started with
// leadCtx. It ends with leadCtx, and also
//   - leadMargin before another replica can take the Lease, or at once when
//     this replica does not hold it any more,
//   - when the Lease names another replica,
//   - before client-go gives the Lease up.
//
// ended is called once in those three cases, after the context is cancelled.
// lost is called when the leadership ended while client-go still tries to
// renew the Lease. However the leadership ended, the process does not outlast
// the time for which it holds the Lease.
func (l *WatchedLock) Lead(leadCtx context.Context, ended, lost func()) context.Context {
	ctx := l.leadership.begin(leadCtx, ended)
	go func() {
		// Without a time of its own the Lease can be taken at once: it was
		// deleted after this replica won it. That is the end of the
		// leadership, and the process gets no more time than any other
		// leader that lost the Lease.
		until := time.Now().Add(leadMargin)
		for {
			if t := l.HeldUntil(); !t.IsZero() {
				until = t
			}
			left := time.Until(until) - leadMargin
			if left <= 0 {
				l.leadership.end()
				break
			}
			timer := time.NewTimer(left)
			select {
			case <-timer.C:
				continue
			case <-ctx.Done():
				timer.Stop()
			}
			break
		}
		l.haltBefore(until)
		if leadCtx.Err() == nil && !l.releasing.Load() {
			lost()
		}
	}()
	return ctx
}

// haltBefore ends the process haltMargin before t, if it still runs then.
func (l *WatchedLock) haltBefore(t time.Time) {
	time.AfterFunc(time.Until(t)-haltMargin, l.Halt)
}

// giveUp hands the Lease over. Other replicas could take a Lease without a
// holder at once, while requests of this process are still on their way. So
// the record keeps this holder, for HandOver only, and the process ends
// before that time is over. Another replica counts it from when it sees the
// record, which is later than the start of the request.
func (l *WatchedLock) giveUp(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	l.releasing.Store(true)
	l.PrepareRelease()
	l.leadership.end()
	end := time.Now().Add(HandOver)
	if until := l.HeldUntil(); !until.IsZero() && until.Before(end) {
		end = until
	}
	l.haltBefore(end)
	record.HolderIdentity = l.Identity()
	record.LeaseDurationSeconds = int(HandOver / time.Second)
	return l.Release(ctx, record)
}
