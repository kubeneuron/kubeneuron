// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"sync"
)

// Direct reports one outcome for an alert with no durable queue. One
// acceptance suffices, but the log beside a channel is not a delivery.
// A failure is final only when all channels have finished. Report the
// first error on failure, if any. A queue drop need not have an error.
func Direct(ctx context.Context, n Notifier, ev NotifyEvent, done func(context.Context, bool, error)) {
	if ctx.Err() != nil || n == nil {
		done(ctx, false, ctx.Err())
		return
	}
	count := len(Channels(n))
	if count == 0 {
		if ev.Dropped != nil {
			if gone, err := ev.Dropped(ctx); gone || err != nil {
				done(ctx, false, err)
				return
			}
			ev.Dropped = nil
		}
		err := n.Notify(ctx, ev)
		done(ctx, err == nil && ctx.Err() == nil, err)
		return
	}
	// Wait for the whole fan-out. Clearing the token on the first
	// acceptance would cancel the copies still queued for other channels.
	var mu sync.Mutex
	var success context.Context
	var firstErr error
	ev.directDone = func(worker context.Context, accepted bool, err error) {
		mu.Lock()
		if accepted {
			success = worker
		}
		if firstErr == nil {
			firstErr = err
		}
		count--
		last := count == 0
		mu.Unlock()
		if last {
			if success != nil {
				done(success, true, nil)
			} else {
				done(worker, false, firstErr)
			}
		}
	}
	// Use the same reporting path as a stored notice. In particular, a log
	// alongside any external channel cannot settle either kind of notice.
	_ = NotifyReported(ctx, n, ev)
}
