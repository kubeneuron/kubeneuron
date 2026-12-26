// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/operator"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// logLines keeps what a replica logged.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logLines) has(line string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.buf.String(), line)
}

// term is one replica that holds the Lease, with the callbacks that client-go
// would call.
type term struct {
	self     *serving
	election leaderelection.LeaderElectionConfig
	script   *scriptedLock
	log      *logLines
	// done ends when the replica is told to stop.
	done context.Context
	// halted gets the exit status of a process that ends at once.
	halted chan int
	// walks is closed when the walk begins.
	walks chan struct{}
	stop  context.CancelFunc
}

// newTerm returns a replica that has just taken the Lease. takeLead and walk
// are its work; a nil walk goes on until the leadership ends.
func newTerm(t *testing.T, takeLead, walk func(*term, context.Context) error) *term {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	r := &term{script: &scriptedLock{holder: "this"}, log: &logLines{}, done: ctx, stop: stop, halted: make(chan int, 1), walks: make(chan struct{})}
	r.self = newServing(ctx, stop, newLeaseHold(true), slog.New(slog.NewTextHandler(r.log, nil)))
	r.election = r.self.election(r.script, func(status int) {
		select {
		case r.halted <- status:
		default:
		}
	}, func(leadCtx context.Context) error {
		r.self.lease.take(leadCtx)
		if takeLead != nil {
			return takeLead(r, leadCtx)
		}
		return nil
	}, func(leadCtx context.Context) error {
		close(r.walks)
		if walk != nil {
			return walk(r, leadCtx)
		}
		<-leadCtx.Done()
		return nil
	}, nil)
	if err := r.election.Lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	return r
}

// start begins the leadership as client-go does.
func (r *term) start(t *testing.T) <-chan struct{} {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.election.Callbacks.OnStartedLeading(t.Context())
	}()
	return ended
}

// names makes the Lease name holder at the next read.
func (r *term) names(holder string) {
	r.script.holder = holder
	_, _, _ = r.election.Lock.Get(context.Background())
}

// wantOver fails unless the replica no longer acts as the leader and stops.
func (r *term) wantOver(t *testing.T) {
	t.Helper()
	await(t, "the stop", r.done.Done())
	if r.self.leading.Load() {
		t.Error("the replica still serves as the leader")
	}
	if r.self.lease.lead.Load() != nil {
		t.Error("the replica still keeps the leadership")
	}
}

// main waits for a leader's work before it exits: until that work returned,
// for no longer than the limit, and not at all on a replica that never led.
func TestExitWaitsForTheWorkOfALeader(t *testing.T) {
	for _, tc := range []struct {
		name             string
		leads            bool
		late, wantWaited time.Duration
	}{
		{"never led", false, 0, 0},
		{"the work returns", true, time.Second, time.Second},
		{"the work goes on", true, time.Minute, 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newTerm(t, nil, func(_ *term, leadCtx context.Context) error {
					<-leadCtx.Done()
					time.Sleep(tc.late)
					return nil
				})
				if tc.leads {
					ended := r.start(t)
					await(t, "the walk", r.walks)
					r.names("other")
					r.wantOver(t)
					defer func() { <-ended }()
				}
				from := time.Now()
				r.self.waitEnded(controller.StopTimeout)
				if waited := time.Since(from); waited != tc.wantWaited {
					t.Fatalf("waited %v, want %v", waited, tc.wantWaited)
				}
			})
		})
	}
}

// The controller's exit is a row of waits, each with a limit of its own. A
// wait added to it belongs in this sum: all of them have to end well before
// the kubelet kills the Pod. The HTTP servers stop next to it, unwaited. A
// leader that gives the Lease up does not get that long: its lock ends the
// process, whatever still runs.
func TestExitEndsWellBeforeThePodIsKilled(t *testing.T) {
	exit := controller.StopTimeout + // the work in progress
		backupStopTimeout + // a backup download, SQLite only
		telemetry.ShutdownTimeout // the last flush of the metrics
	if exit != 18*time.Second {
		t.Errorf("the waits of the exit take up to %v together, want 18s", exit)
	}
	if left := operator.ControllerTerminationGrace - exit; left < 10*time.Second {
		t.Errorf("the exit leaves %v of the Pod's %v, want at least 10s", left, operator.ControllerTerminationGrace)
	}
	synctest.Test(t, func(t *testing.T) {
		r := newTerm(t, nil, func(_ *term, leadCtx context.Context) error {
			<-leadCtx.Done()
			time.Sleep(time.Minute)
			return nil
		})
		ended := r.start(t)
		defer func() { <-ended }()
		await(t, "the walk", r.walks)
		from := time.Now()
		if err := r.election.Lock.Update(t.Context(), resourcelock.LeaderElectionRecord{}); err != nil {
			t.Fatal(err)
		}
		<-r.halted
		if took := time.Since(from); took != 1500*time.Millisecond {
			t.Errorf("a leader that gave the Lease up ended after %v, want 1.5s", took)
		}
	})
}

// The times of the election decide how long a cluster is without a leader,
// and the margins of the leadership are taken from them.
func TestElectionTimes(t *testing.T) {
	r := newTerm(t, nil, nil)
	if e := r.election; e.LeaseDuration != 15*time.Second || e.RenewDeadline != 10*time.Second || e.RetryPeriod != 2*time.Second || !e.ReleaseOnCancel {
		t.Fatalf("Lease %v, renewal within %v, retry after %v, release %v; want 15 s, 10 s, 2 s and true",
			e.LeaseDuration, e.RenewDeadline, e.RetryPeriod, e.ReleaseOnCancel)
	}
}

// A controller that cannot renew the Lease stops acting as the leader at least
// two seconds before another replica can take it. The documentation names that
// number, so it stands here as a number too.
func TestReplicaStopsTwoSecondsBeforeTheLeaseEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renewed := time.Now()
		var ended time.Time
		r := newTerm(t, nil, func(_ *term, leadCtx context.Context) error {
			<-leadCtx.Done()
			ended = time.Now()
			return nil
		})
		await(t, "the end of the walk", r.start(t))
		r.wantOver(t)
		if left := renewed.Add(15 * time.Second).Sub(ended); left < 2*time.Second {
			t.Fatalf("the walk ended %v before another replica could take the Lease, want at least 2 s", left)
		}
	})
}

// The replica serves as the leader from the end of takeLead on. When the
// Lease names another replica it stops, says why, and exits with status 0.
func TestReplicaThatLosesTheLeaseStops(t *testing.T) {
	r := newTerm(t, func(r *term, _ context.Context) error {
		if r.self.leading.Load() {
			t.Error("the replica serves as the leader before its state is in place")
		}
		return nil
	}, nil)
	ended := r.start(t)
	await(t, "the walk", r.walks)
	if !r.self.leading.Load() || !r.self.lease.holds() {
		t.Fatal("the replica walks and does not lead")
	}
	r.names("other")
	r.wantOver(t)
	await(t, "the end of the walk", ended)
	// Operators search the log for this line.
	if line := "the leader Lease was not renewed in time or names another replica; no longer acting as the leader"; !r.log.has(line) {
		t.Errorf("the log lacks %q", line)
	}
	if status := <-r.halted; status != 0 {
		t.Errorf("exit status %d, want 0", status)
	}
	if err := r.self.term.err(); err != nil {
		t.Errorf("the replica ended with %v, want no error", err)
	}
}

// client-go may report the end of the leadership first, without a try to give
// the Lease up.
func TestStoppedLeadingEndsTheTerm(t *testing.T) {
	r := newTerm(t, nil, nil)
	r.start(t)
	await(t, "the walk", r.walks)
	r.election.Callbacks.OnStoppedLeading()
	// Not only when the time of the Lease is over.
	if r.done.Err() == nil {
		t.Error("the replica was not told to stop")
	}
	r.wantOver(t)
}

// A leadership that ends while the replica takes the lead never serves.
func TestLeadershipThatEndsWhileTakenDoesNotServe(t *testing.T) {
	r := newTerm(t, func(r *term, _ context.Context) error {
		r.names("other")
		return nil
	}, nil)
	await(t, "the end of the term", r.start(t))
	r.wantOver(t)
	if isClosed(r.walks) {
		t.Error("the walk ran")
	}
}

// An error of a leader's work ends its term, and the process exits with it.
func TestLeaderErrorEndsTheTerm(t *testing.T) {
	broken := errors.New("broken")
	fails := func(*term, context.Context) error { return broken }
	for name, work := range map[string][2]func(*term, context.Context) error{
		"taking the lead": {fails, nil},
		"the walk":        {nil, fails},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTerm(t, work[0], work[1])
			await(t, "the end of the term", r.start(t))
			await(t, "the stop", r.done.Done())
			if err := r.self.term.err(); !errors.Is(err, broken) {
				t.Errorf("the term ended with %v, want %v", err, broken)
			}
			if walked := isClosed(r.walks); walked != (work[0] == nil) {
				t.Errorf("the walk ran: %v", walked)
			}
		})
	}
}

// The gauge and the reads behind the metrics follow the leadership.
func TestMetricsFollowTheLeadership(t *testing.T) {
	r := newTerm(t, nil, nil)
	registered := 0
	var leads func() bool
	reg := prometheus.NewRegistry()
	shutdown := r.self.startMetrics(t.Context(), func(f func() bool) { registered++; leads = f }, telemetry.Options{Gatherer: reg, Registerer: reg})
	defer func() { _ = shutdown(context.Background()) }()
	if registered != 1 {
		t.Fatalf("the gauge was registered %d times, want once", registered)
	}
	check := func(want bool) {
		t.Helper()
		ctx, cancel, reads := r.self.collectContext(time.Minute)
		defer cancel()
		if leads() != want || reads != want {
			t.Fatalf("the gauge says %v and the metrics are read: %v; want %v", leads(), reads, want)
		}
		if _, limited := ctx.Deadline(); !limited {
			t.Fatal("a read behind the metrics has no time limit")
		}
	}
	check(false)
	r.start(t)
	await(t, "the walk", r.walks)
	check(true)
	r.names("other")
	r.wantOver(t)
	check(false)
}

// Without leader election the replica always leads and exports all the time.
func TestReplicaWithoutElectionServes(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	self := newServing(ctx, stop, newLeaseHold(false), slog.New(slog.DiscardHandler))
	if self.export != nil {
		t.Error("the export waits for an election that does not run")
	}
	var leads atomic.Bool
	reg := prometheus.NewRegistry()
	shutdown := self.startMetrics(ctx, func(f func() bool) { leads.Store(f()) }, telemetry.Options{Gatherer: reg, Registerer: reg})
	defer func() { _ = shutdown(context.Background()) }()
	if !self.leading.Load() || !self.lease.holds() || !leads.Load() {
		t.Error("the only replica does not lead")
	}
}
