// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// serving is this process's part in the leader election: what it has only
// while it leads, and how it lets go of that.
type serving struct {
	log *slog.Logger
	// leading is true when this replica serves as the leader: readiness, the
	// routes fenced to the leader and the walk. Always without leader
	// election; with it, once the state restored on taking the Lease is in
	// place, until the Lease is lost.
	leading atomic.Bool
	lease   *leaseHold
	term    *termFailure
	// export is nil without leader election: the only replica always exports.
	export *leaderexport.Export
	// collectBase is the context of the reads behind the metrics. The last
	// export of a leader runs after the process was told to stop, and still
	// reads the store.
	collectBase context.Context
	// began is set once this replica took the lead; ended is closed when what
	// it did as the leader has returned.
	began atomic.Bool
	ended chan struct{}
}

// newServing returns the replica of a process that runs until ctx ends, which
// stop brings about.
func newServing(ctx context.Context, stop func(), lease *leaseHold, log *slog.Logger) *serving {
	s := &serving{log: log, lease: lease, term: newTermFailure(stop), collectBase: ctx, ended: make(chan struct{})}
	s.leading.Store(!lease.elected)
	if lease.elected {
		s.export = leaderexport.New(ctx, s.leading.Load)
		s.collectBase = context.WithoutCancel(ctx)
	}
	return s
}

// startMetrics registers the gauge that says whether this replica leads, and
// starts the OTLP export, which only the leader sends.
func (s *serving) startMetrics(ctx context.Context, registerLeading func(func() bool), options telemetry.Options) telemetry.Shutdown {
	registerLeading(s.leading.Load)
	if s.export != nil {
		options.Gate = s.export.Gate
	}
	return telemetry.Start(ctx, options)
}

// collectContext returns the context for reading a metric from the store,
// which takes no longer than budget, and whether this replica leads: a standby
// reads nothing.
func (s *serving) collectContext(budget time.Duration) (context.Context, context.CancelFunc, bool) {
	ctx, cancel := context.WithTimeout(s.collectBase, budget)
	return ctx, cancel, s.leading.Load()
}

// waitEnded waits up to limit for the work of a leader to return. The
// leader-election library does not wait for it. The wait does not keep a
// leader past its time: the lock ends the process before another replica can
// take the Lease.
func (s *serving) waitEnded(limit time.Duration) {
	if !s.began.Load() {
		return
	}
	select {
	case <-s.ended:
	case <-time.After(limit):
	}
}

// election is the leader election with lock. A new leader runs takeLead, then
// serves as the leader and runs walk; an error of either ends its term, and
// so does the end of the leadership. exit ends the process at once.
func (s *serving) election(lock resourcelock.Interface, exit func(int), takeLead, walk func(leadCtx context.Context) error, newLeader func(holder string)) leaderelection.LeaderElectionConfig {
	watched := &leaderexport.WatchedLock{Lock: s.export.Watch(lock), Halt: func() { s.term.exitAtOnce(s.log, exit) }}
	drop := func() {
		s.lease.drop()
		s.leading.Store(false)
	}
	return leaderelection.LeaderElectionConfig{
		Lock:            watched,
		LeaseDuration:   leaderexport.LeaseDuration,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leadCtx context.Context) {
				s.began.Store(true)
				defer close(s.ended)
				leadCtx = watched.Lead(leadCtx, drop, func() {
					s.log.Error("the leader Lease was not renewed in time or names another replica; no longer acting as the leader")
					s.term.stop()
				})
				if err := takeLead(leadCtx); err != nil {
					s.term.fail(leadCtx, err)
					return
				}
				s.leading.Store(true)
				if leadCtx.Err() != nil {
					// The leadership ended meanwhile, maybe before the
					// line above.
					s.leading.Store(false)
					return
				}
				if err := walk(leadCtx); err != nil {
					// Release leadership, like a failure to take the lead
					// above. client-go runs this callback in a goroutine
					// and keeps renewing the Lease regardless, so simply
					// logging would leave this replica holding the lock,
					// reporting Ready, and doing no work — with no standby
					// able to take over.
					s.term.fail(leadCtx, err)
				}
			},
			OnNewLeader: newLeader,
			OnStoppedLeading: func() {
				// Fail fast: a fresh process re-enters the election with
				// clean in-memory state instead of risking a stale writer.
				s.log.Error("leadership lost; exiting for a clean restart")
				// client-go gives the Lease up before it calls this, but
				// not when it could not read the Lease then.
				s.export.End()
				drop()
				s.term.stop()
			},
		},
	}
}
