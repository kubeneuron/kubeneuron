// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync"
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
	// handOver is how long the Lease stays with a leader that gives it up.
	// Its process ends within that time, less haltMargin.
	handOver = 2 * time.Second
)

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

// lead returns the context of the leadership that client-go started with
// leadCtx. It ends with leadCtx, and also
//   - leadMargin before another replica can take the Lease,
//   - when the Lease names another replica,
//   - before client-go gives the Lease up.
//
// ended is called once in those three cases, after the context is cancelled.
// lost is called when the leadership ended while client-go still tries to
// renew the Lease. However the leadership ended, the process does not outlast
// the time for which it holds the Lease.
func (l *watchedLock) lead(leadCtx context.Context, ended, lost func()) context.Context {
	ctx := l.leadership.begin(leadCtx, ended)
	go func() {
		until := l.heldUntil()
		for {
			if t := l.heldUntil(); !t.IsZero() {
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
		if !until.IsZero() {
			l.haltBefore(until)
		}
		if leadCtx.Err() == nil && !l.releasing.Load() {
			lost()
		}
	}()
	return ctx
}

// haltBefore ends the process haltMargin before t, if it still runs then.
func (l *watchedLock) haltBefore(t time.Time) {
	time.AfterFunc(time.Until(t)-haltMargin, l.halt)
}

// giveUp hands the Lease over. Other replicas could take a Lease without a
// holder at once, while requests of this process are still on their way. So
// the record keeps this holder, for handOver only, and the process ends
// before that time is over. Another replica counts it from when it sees the
// record, which is later than the start of the request.
func (l *watchedLock) giveUp(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	l.releasing.Store(true)
	l.released.Do(l.beforeRelease)
	l.leadership.end()
	end := time.Now().Add(handOver)
	if until := l.heldUntil(); !until.IsZero() && until.Before(end) {
		end = until
	}
	l.until.Store(nil)
	l.haltBefore(end)
	record.HolderIdentity = l.Identity()
	record.LeaseDurationSeconds = int(handOver / time.Second)
	return l.Interface.Update(ctx, record)
}
