// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/operator"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// cutLock is the way of one replica to the API server. Once cut is set, a
// request is refused at once, or hangs until its context ends.
type cutLock struct {
	resourcelock.Interface
	cut atomic.Bool
	// get and update say which requests fail, and hang how.
	get, update, hang bool
}

func (l *cutLock) fail(ctx context.Context) error {
	if l.hang {
		<-ctx.Done()
	}
	return errors.New("no answer")
}

func (l *cutLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if l.get && l.cut.Load() {
		return nil, nil, l.fail(ctx)
	}
	return l.Interface.Get(ctx)
}

func (l *cutLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	if l.update && l.cut.Load() {
		return l.fail(ctx)
	}
	return l.Interface.Update(ctx, record)
}

// replica is one operator with the election it has in a cluster. Its only
// work is to run until its context ends, or for ever when stuck is set.
type replica struct {
	leases *fake.Clientset
	id     string
	lock   *cutLock
	stuck  bool
	// halt is what the lock calls to end the process at once.
	halt func()

	// signal tells the process to stop, changed is the namespace check with
	// another result, failure is an error of the manager.
	signal           context.CancelFunc
	ctx              context.Context
	changed, failure chan error
	// working is closed when the work begins, and stopped when its context
	// ends.
	working, stopped chan struct{}
	// ended is closed when start returned or the process had to end at once.
	ended chan struct{}
	once  sync.Once
	// err is what start returned; code is the status of the process.
	err  error
	code int
}

func (r *replica) end(err error, code int) {
	r.once.Do(func() {
		r.err, r.code = err, code
		close(r.ended)
	})
}

func (r *replica) run(t *testing.T) *replica {
	t.Helper()
	r.changed, r.failure = make(chan error, 1), make(chan error, 1)
	r.working, r.stopped, r.ended = make(chan struct{}), make(chan struct{}), make(chan struct{})
	options := leaderElection(true, "kube-neuron")
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	late := &lateLock{}
	options.LeaderElectionResourceLockInterface = late
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	parent, signal := context.WithCancel(context.Background())
	t.Cleanup(signal)
	r.signal = signal
	ctx, stop := context.WithCancelCause(parent)
	r.ctx = ctx
	if r.lock == nil {
		r.lock = &cutLock{}
	}
	r.lock.Interface = &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: options.LeaderElectionID, Namespace: options.LeaderElectionNamespace},
		Client:     r.leases.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: r.id},
	}
	export, err := followLease(ctx, stop, mgr, late, r.lock, func(code int) { r.end(nil, code) })
	if err != nil {
		t.Fatal(err)
	}
	r.halt = late.Interface.(*leaderexport.WatchedLock).Halt
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	first := func(ctx context.Context, ch chan error) error {
		select {
		case err := <-ch:
			return err
		case <-ctx.Done():
			return nil
		}
	}
	for _, runnable := range []manager.Runnable{
		manager.RunnableFunc(func(ctx context.Context) error {
			close(r.working)
			<-ctx.Done()
			close(r.stopped)
			if r.stuck {
				<-release
			}
			return nil
		}),
		manager.RunnableFunc(func(ctx context.Context) error { return first(ctx, r.failure) }),
		namespaceCheck{stop: stop, Runnable: manager.RunnableFunc(func(ctx context.Context) error { return first(ctx, r.changed) })},
	} {
		if err := mgr.Add(runnable); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		err := start(ctx, stop, mgr, export, telemetry.Options{ServiceName: "kubeneuron-operator"})
		code := 0
		if err != nil {
			_, code = outcome(err)
		}
		r.end(err, code)
	}()
	return r
}

func await(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(40 * time.Second):
		t.Fatalf("%s: not in 40 s", what)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// takesOver waits until next works, and fails when the process before it
// still runs then.
func takesOver(t *testing.T, before, next *replica) {
	t.Helper()
	await(t, "the work of the second operator", next.working)
	if !isClosed(before.stopped) {
		t.Fatal("two operators work as the leader")
	}
	if !isClosed(before.ended) {
		t.Fatal("the process of the old leader still runs")
	}
}

// An operator that cannot renew the Lease stops its work, and its process
// ends without a failure, before another replica can take the Lease.
func TestOperatorWithoutAnswersStopsBeforeTheNextLeads(t *testing.T) {
	for name, tc := range map[string]struct {
		lock  *cutLock
		stuck bool
	}{
		"requests are refused":                  {lock: &cutLock{get: true, update: true}},
		"writes are refused":                    {lock: &cutLock{update: true}},
		"writes hang":                           {lock: &cutLock{update: true, hang: true}},
		"requests hang":                         {lock: &cutLock{get: true, update: true, hang: true}},
		"requests hang and so does a reconcile": {lock: &cutLock{get: true, update: true, hang: true}, stuck: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Runs last, so that everything in the bubble has ended.
				t.Cleanup(func() { time.Sleep(time.Minute) })
				leases := fake.NewClientset()
				old := (&replica{leases: leases, id: "old", lock: tc.lock, stuck: tc.stuck}).run(t)
				await(t, "the work of the first operator", old.working)
				next := (&replica{leases: leases, id: "new"}).run(t)
				time.Sleep(3 * time.Second)
				tc.lock.cut.Store(true)
				takesOver(t, old, next)
				if old.code != 0 || old.err != nil && !errors.Is(old.err, errNotLeading) {
					t.Fatalf("the old leader ended with status %d and %v, want 0 and %v", old.code, old.err, errNotLeading)
				}
			})
		})
	}
}

// An operator whose requests to the API server hang ends its work at least two
// seconds before another replica can take the Lease. The documentation names
// that number, so it stands here as a number too.
func TestOperatorStopsTwoSecondsBeforeTheLeaseEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Runs last: the clock of the bubble goes on until the request that
		// still hangs has timed out and the manager has returned.
		t.Cleanup(func() { time.Sleep(time.Minute) })
		leases := fake.NewClientset()
		r := (&replica{leases: leases, id: "this", lock: &cutLock{get: true, update: true, hang: true}}).run(t)
		await(t, "the work", r.working)
		time.Sleep(3 * time.Second)
		r.lock.cut.Store(true)
		await(t, "the end of the work", r.stopped)
		ended := time.Now()
		lease, err := leases.CoordinationV1().Leases("kube-neuron").Get(t.Context(), "kubeneuron-operator.kubeneuron.io", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if seconds := *lease.Spec.LeaseDurationSeconds; seconds != 15 {
			t.Fatalf("the Lease is held for %d s, want 15 s", seconds)
		}
		if left := lease.Spec.RenewTime.Add(15 * time.Second).Sub(ended); left < 2*time.Second {
			t.Fatalf("the work ended %v before another replica could take the Lease, want at least 2 s", left)
		}
	})
}

// An operator that is told to stop hands the Lease over: the next replica
// does not wait for it to expire, and works only when the process has ended.
func TestStoppedOperatorHandsTheLeaseOver(t *testing.T) {
	for name, stop := range map[string]func(*replica){
		"told to stop":           func(r *replica) { r.signal() },
		"the namespaces changed": func(r *replica) { r.changed <- operator.ErrNamespacesChanged },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Runs last, so that everything in the bubble has ended.
				t.Cleanup(func() { time.Sleep(time.Minute) })
				leases := fake.NewClientset()
				old := (&replica{leases: leases, id: "old"}).run(t)
				await(t, "the work of the first operator", old.working)
				next := (&replica{leases: leases, id: "new"}).run(t)
				time.Sleep(time.Second)
				stopped := time.Now()
				stop(old)
				await(t, "the end of the first operator", old.ended)
				if isClosed(next.working) {
					t.Fatal("the next operator works at once, while requests of the first can still be on their way")
				}
				lease, err := leases.CoordinationV1().Leases("kube-neuron").Get(context.Background(), "kubeneuron-operator.kubeneuron.io", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if holder, seconds := *lease.Spec.HolderIdentity, *lease.Spec.LeaseDurationSeconds; holder != "old" || seconds != 2 {
					t.Fatalf("the Lease was left to %q for %d s, want old and 2 s", holder, seconds)
				}
				takesOver(t, old, next)
				if took := time.Since(stopped); took < 2*time.Second || took > 8*time.Second {
					t.Fatalf("the next operator worked after %v, want 2 to 8 s", took)
				}
				if old.code != 0 {
					t.Fatalf("status %d, want 0", old.code)
				}
			})
		})
	}
}

// Work that does not end when the operator stops cannot keep the process
// beyond the Lease. The status says whether an error made the operator stop.
func TestStuckOperatorEndsWithinTheLease(t *testing.T) {
	broken := errors.New("a cache failed")
	for name, tc := range map[string]struct {
		stop func(*replica)
		code int
	}{
		"told to stop":           {func(r *replica) { r.signal() }, 0},
		"the namespaces changed": {func(r *replica) { r.changed <- operator.ErrNamespacesChanged }, 0},
		"the manager failed":     {func(r *replica) { r.failure <- broken }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// Runs last, so that everything in the bubble has ended.
				t.Cleanup(func() { time.Sleep(time.Minute) })
				r := (&replica{leases: fake.NewClientset(), id: "this", stuck: true}).run(t)
				await(t, "the work", r.working)
				stopped := time.Now()
				tc.stop(r)
				await(t, "the end of the process", r.ended)
				if took := time.Since(stopped); took > 15*time.Second {
					t.Fatalf("the process ran for %v after the stop", took)
				}
				if r.code != tc.code || r.err != nil {
					t.Fatalf("status %d and %v from start, want %d from an end at once", r.code, r.err, tc.code)
				}
			})
		})
	}
}

// The lock can end the process while its work still runs: the Lease named
// another replica just as this one began to lead. That is no failure.
func TestOperatorHaltedAtWorkReportsNoFailure(t *testing.T) {
	t.Parallel()
	r := (&replica{leases: fake.NewClientset(), id: "this"}).run(t)
	await(t, "the work", r.working)
	time.Sleep(100 * time.Millisecond)
	r.halt()
	if !isClosed(r.ended) || r.code != 0 || r.err != nil {
		t.Fatalf("status %d and %v, want the end at once with 0", r.code, r.err)
	}
}

// The manager can end by itself after a lost election, before anything it runs
// for the leader has begun. That is no failure either, and controller-runtime
// has no name for the error, only this text.
func TestManagerThatLostTheElectionReportsNoFailure(t *testing.T) {
	t.Parallel()
	options := leaderElection(true, "kube-neuron")
	renew, retry := time.Second, 100*time.Millisecond
	options.RenewDeadline, options.RetryPeriod = &renew, &retry
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	lock := &cutLock{update: true, Interface: &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: options.LeaderElectionID, Namespace: options.LeaderElectionNamespace},
		Client:     fake.NewClientset().CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: "this"},
	}}
	options.LeaderElectionResourceLockInterface = lock
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx, stop := context.WithCancelCause(parent)
	ended := make(chan error, 1)
	// Without followLease nothing but the manager sees the lost election.
	go func() {
		ended <- start(ctx, stop, mgr, nil, telemetry.Options{ServiceName: "kubeneuron-operator"})
	}()
	await(t, "the election", mgr.Elected())
	lock.cut.Store(true)
	select {
	case err = <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the manager did not end")
	}
	if _, code := outcome(err); !errors.Is(err, errNotLeading) || code != 0 {
		t.Fatalf("start returned %v with status %d, want %v with 0", err, code, errNotLeading)
	}
}

// An error of the manager is still what the process reports.
func TestFailedOperatorReportsTheError(t *testing.T) {
	t.Parallel()
	broken := errors.New("a cache failed")
	r := (&replica{leases: fake.NewClientset(), id: "this"}).run(t)
	await(t, "the work", r.working)
	r.failure <- broken
	await(t, "the end of the process", r.ended)
	if !errors.Is(r.err, broken) || r.code != 1 {
		t.Fatalf("status %d and %v, want 1 and %v", r.code, r.err, broken)
	}
	// The manager gave the Lease up itself: it is not reported as lost.
	if cause := context.Cause(r.ctx); cause != nil {
		t.Fatalf("the operator also stopped because of %v", cause)
	}
}

// A Lease that names another replica ends the work and the process at the
// next look at it.
func TestOperatorStopsWhenTheLeaseNamesAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Runs last, so that everything in the bubble has ended.
		t.Cleanup(func() { time.Sleep(time.Minute) })
		leases := fake.NewClientset()
		r := (&replica{leases: leases, id: "this", lock: &cutLock{update: true}}).run(t)
		await(t, "the work", r.working)
		// The first renewal comes with the work. The stand-in client would let it
		// write over the change below, so it has to be done by then.
		time.Sleep(time.Second)
		// An API server refuses a renewal of a record that changed since. The
		// stand-in client would accept it.
		r.lock.cut.Store(true)
		client := leases.CoordinationV1().Leases("kube-neuron")
		lease, err := client.Get(context.Background(), "kubeneuron-operator.kubeneuron.io", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		other := "other"
		lease.Spec.HolderIdentity = &other
		if _, err := client.Update(context.Background(), lease, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		changed := time.Now()
		await(t, "the end of the work", r.stopped)
		await(t, "the end of the process", r.ended)
		if took := time.Since(changed); took > 2*time.Second {
			t.Fatalf("the process ended after %v, want the next renewal", took)
		}
		if r.code != 0 || r.err != nil && !errors.Is(r.err, errNotLeading) {
			t.Fatalf("status %d and %v, want 0", r.code, r.err)
		}
	})
}

// Only a stop that is part of the design ends with status 0.
func TestOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		what string
		code int
	}{
		{errNotLeading, "stopping:", 0},
		{operator.ErrNamespacesChanged, "stopping:", 0},
		{fmt.Errorf("check: %w", operator.ErrNamespacesChanged), "stopping:", 0},
		{errors.New("a cache failed"), "running manager:", 1},
	} {
		if what, code := outcome(tc.err); what != tc.what || code != tc.code {
			t.Errorf("outcome(%v) = %q, %d; want %q, %d", tc.err, what, code, tc.what, tc.code)
		}
	}
}
