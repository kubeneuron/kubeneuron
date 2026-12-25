// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/leaderelection"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/operator"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// lateLock is the Lease lock of the election. A manager takes its lock when
// it is made, and the lock takes its event recorder from the manager, so the
// lock inside is set between NewManager and Start.
type lateLock struct {
	resourcelock.Interface
	// stopped is called when client-go ends the leadership, before it tells
	// the manager.
	stopped func()
}

// stoppedLeading is the event client-go records when a leadership ended.
const stoppedLeading = "stopped leading"

// RecordEvent records event.
func (l *lateLock) RecordEvent(event string) {
	l.Interface.RecordEvent(event)
	if event == stoppedLeading {
		l.stopped()
	}
}

// newManager returns the manager of the operator, which will run with ctx, and,
// with leader election, the export that is tied to it. The export is nil
// without leader election: the only replica always exports. stop ends ctx, and
// exit ends the process.
func newManager(ctx context.Context, stop context.CancelCauseFunc, config *rest.Config, options ctrl.Options, exit func(code int)) (ctrl.Manager, *leaderexport.Export, error) {
	late := &lateLock{}
	options.LeaderElectionResourceLockInterface = late
	mgr, err := ctrl.NewManager(config, options)
	if err != nil {
		return nil, nil, fmt.Errorf("creating manager: %w", err)
	}
	if !options.LeaderElection {
		return mgr, nil, nil
	}
	lock, err := newLeaseLock(mgr, options)
	if err != nil {
		return nil, nil, fmt.Errorf("setting up leader election: %w", err)
	}
	export, err := followLease(ctx, stop, mgr, late, lock, exit)
	if err != nil {
		return nil, nil, fmt.Errorf("setting up leader election: %w", err)
	}
	return mgr, export, nil
}

// newLeaseLock returns the lock that mgr would make for itself.
func newLeaseLock(mgr ctrl.Manager, options ctrl.Options) (resourcelock.Interface, error) {
	return leaderelection.NewResourceLock(mgr.GetConfig(), mgr, leaderelection.Options{
		LeaderElection:          options.LeaderElection,
		LeaderElectionID:        options.LeaderElectionID,
		LeaderElectionNamespace: options.LeaderElectionNamespace,
		RenewDeadline:           *options.RenewDeadline,
	})
}

// errNotLeading ends an operator that may not act as the leader any longer.
var errNotLeading = errors.New("no longer the leader")

// electionLost is the text of the error with which a manager stops after its
// election ended. controller-runtime has no name for that error.
const electionLost = "leader election lost"

// followLease ties the work of the leader, the process and the OTLP export to
// the election of mgr, which was made with late and uses lock. stop ends ctx,
// the context mgr will run with, and exit ends the process.
//
// The manager itself stops the work of a leader that could not renew the
// Lease only when client-go tells it, which can be after another replica took
// the Lease.
//
// When ctx ends, the manager first waits for what runs without leadership, the
// namespace check among it, and then ends the work of the leader. So the work
// ends early only if those return soon. If they do not, Halt still ends the
// process before another replica can take the Lease.
func followLease(ctx context.Context, stop context.CancelCauseFunc, mgr ctrl.Manager, late *lateLock, lock resourcelock.Interface, exit func(code int)) (*leaderexport.Export, error) {
	log := ctrl.Log.WithName("leader-election")
	// giving ends when the manager stops while it still holds the Lease.
	giving, give := context.WithCancel(context.Background())
	export := leaderexport.New(giving, func() bool {
		select {
		case <-mgr.Elected():
			return true
		default:
			return false
		}
	})
	// running is the context of what the manager runs while it leads.
	var running atomic.Pointer[context.Context]
	leave := func(work context.Context) {
		if work.Err() == nil {
			log.Info("the leader Lease was not renewed in time or names another replica; no longer acting as the leader")
			stop(errNotLeading)
		}
	}
	watched := &leaderexport.WatchedLock{Lock: export.Watch(lock), Halt: func() {
		log.Info("another replica leads or can soon take the leader Lease; exiting at once")
		if work := running.Load(); work != nil && (*work).Err() != nil && ctx.Err() == nil {
			// The manager stopped because of an error.
			exit(1)
			return
		}
		exit(0)
	}}
	if err := mgr.Add(manager.RunnableFunc(func(work context.Context) error {
		running.Store(&work)
		watched.Lead(work, func() { leave(work) }, func() {})
		<-work.Done()
		if !errors.Is(context.Cause(ctx), errNotLeading) {
			give()
		}
		return nil
	})); err != nil {
		give()
		return nil, fmt.Errorf("watching the leader Lease: %w", err)
	}
	late.Interface = watched
	// The manager reads its grace period when it stops, and writes it without
	// a lock when client-go tells it that the election is over. So the stop
	// comes first here: work ends after the manager read the grace period.
	late.stopped = func() {
		if work := running.Load(); work != nil {
			leave(*work)
			<-(*work).Done()
		}
	}
	return export, nil
}

// namespaceCheck runs the namespace check. A changed result ends the operator
// like a signal does, not like a failure of the manager.
type namespaceCheck struct {
	manager.Runnable
	stop context.CancelCauseFunc
}

// NeedLeaderElection is false: every replica checks its own cache.
func (namespaceCheck) NeedLeaderElection() bool { return false }

// Start checks until ctx ends or the result changes.
func (c namespaceCheck) Start(ctx context.Context) error {
	err := c.Runnable.Start(ctx)
	if errors.Is(err, operator.ErrNamespacesChanged) {
		c.stop(err)
		return nil
	}
	return err
}

// start runs mgr until it stops, and the OTLP export with it. It returns why
// the operator stopped, and nil when ctx ended without a cause. export is what
// newManager returned.
func start(ctx context.Context, stop context.CancelCauseFunc, mgr ctrl.Manager, export *leaderexport.Export, options telemetry.Options) error {
	if export != nil {
		options.Gate = export.Gate
	}
	stopTelemetry := telemetry.Start(ctx, options)
	err := mgr.Start(ctx)
	if err != nil && err.Error() == electionLost {
		stop(errNotLeading)
		err = nil
	}
	if cause := context.Cause(ctx); err == nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	if export != nil {
		// client-go does not give the Lease up when it could not read it
		// then, and the last export is still to come. A leader that lost the
		// Lease makes none.
		export.End()
	}
	_ = stopTelemetry(context.Background())
	return err
}
