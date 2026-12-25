// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"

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

// exportWhileLeading ties the OTLP export of the operator to the election of
// mgr, which was made with late and uses lock.
func exportWhileLeading(mgr ctrl.Manager, late *lateLock, lock resourcelock.Interface) (*leaderexport.Export, error) {
	// The manager ends its runnables before it gives the Lease up, whatever
	// made it stop. It does not when it could not renew the Lease.
	stopping, stop := context.WithCancel(context.Background())
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		stop()
		return nil
	})); err != nil {
		stop()
		return nil, fmt.Errorf("watching the stop of the manager: %w", err)
	}
	export := leaderexport.New(stopping, func() bool {
		select {
		case <-mgr.Elected():
			return true
		default:
			return false
		}
	})
	late.Interface = export.Watch(lock)
	return export, nil
}

// start runs mgr until it stops, and the OTLP export with it. export is nil
// without leader election: the only replica always exports.
func start(ctx context.Context, mgr ctrl.Manager, export *leaderexport.Export, options telemetry.Options) error {
	if export != nil {
		options.Gate = export.Gate
	}
	stopTelemetry := telemetry.Start(ctx, options)
	err := mgr.Start(ctx)
	switch {
	case export == nil:
	case err == nil || errors.Is(err, operator.ErrNamespacesChanged):
		// client-go does not give the Lease up when it could not read it
		// then, and the last export is still to come.
		export.End()
	default:
		// The Lease may be lost.
		export.Gate.Close(0)
	}
	_ = stopTelemetry(context.Background())
	return err
}
