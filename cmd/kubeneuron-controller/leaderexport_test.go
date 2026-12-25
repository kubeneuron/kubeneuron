// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// exportRig is one replica in an election: the elector of client-go on a
// fake API server, and the export of its metrics to a local Collector.
type exportRig struct {
	leases  *fake.Clientset
	leading atomic.Bool
	export  *leaderExport
	stop    context.CancelFunc
	led     chan struct{}
	ended   chan struct{}
	stopOTP telemetry.Shutdown
	// broken makes every request to the API server fail.
	broken atomic.Bool

	mu     sync.Mutex
	events []string
	at     map[string]time.Time
}

// note records the first time of an event, in order.
func (r *exportRig) note(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	if _, seen := r.at[event]; !seen {
		r.at[event] = time.Now()
	}
}

func (r *exportRig) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

const rigLease = "kube-neuron-controller"

// newExportRig starts a replica that exports every interval. The Collector
// answers unless silent is set.
func newExportRig(t *testing.T, interval string, silent bool, objects ...runtime.Object) *exportRig {
	t.Helper()
	r := &exportRig{leases: fake.NewClientset(objects...), led: make(chan struct{}), ended: make(chan struct{}), at: map[string]time.Time{}}
	r.leases.PrependReactor("*", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if r.broken.Load() {
			return true, nil, errors.New("the API server does not answer")
		}
		if update, ok := action.(k8stesting.UpdateAction); ok {
			if seconds := update.GetObject().(*coordinationv1.Lease).Spec.LeaseDurationSeconds; *seconds == int32(handOver/time.Second) {
				r.note("release")
			}
		}
		return false, nil, nil
	})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		r.note("push")
		if silent {
			<-req.Context().Done()
		}
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", interval)

	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	r.stop = stop
	r.export = newLeaderExport(ctx, &r.leading, func() {})
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "test_total", Help: "test"}))
	r.stopOTP = telemetry.Start(ctx, telemetry.Options{ServiceName: "kubeneuron-controller", Gatherer: reg, Registerer: reg, Gate: r.export.gate})
	go func() {
		defer close(r.ended)
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock: r.export.watch(&resourcelock.LeaseLock{
				LeaseMeta:  metav1.ObjectMeta{Name: rigLease, Namespace: "kube-neuron"},
				Client:     r.leases.CoordinationV1(),
				LockConfig: resourcelock.ResourceLockConfig{Identity: "this"},
			}),
			LeaseDuration:   leaseDuration,
			RenewDeadline:   time.Second,
			RetryPeriod:     100 * time.Millisecond,
			ReleaseOnCancel: true,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(context.Context) {
					r.leading.Store(true)
					close(r.led)
				},
				OnStoppedLeading: func() {
					r.export.end()
					r.leading.Store(false)
				},
			},
		})
		_ = r.stopOTP(context.Background())
	}()
	return r
}

func await(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("%s: not in 30 s", what)
	}
}

// A leader that is told to stop exports its last values and then gives the
// Lease up; nothing is exported after that.
func TestStoppedLeaderPushesBeforeItReleases(t *testing.T) {
	r := newExportRig(t, "3600000", false)
	await(t, "leadership", r.led)
	r.stop()
	await(t, "the end of the election", r.ended)
	if got := r.seen(); len(got) != 2 || got[0] != "push" || got[1] != "release" {
		t.Fatalf("events = %v, want one push and then the release", got)
	}
}

// The regular export ends with the Lease too.
func TestNoPushAfterRelease(t *testing.T) {
	r := newExportRig(t, "5", false)
	await(t, "leadership", r.led)
	time.Sleep(200 * time.Millisecond)
	r.stop()
	await(t, "the end of the election", r.ended)
	time.Sleep(200 * time.Millisecond)
	got := r.seen()
	if len(got) < 3 {
		t.Fatalf("events = %v, want regular exports", got)
	}
	for i, event := range got {
		if (event == "release") != (i == len(got)-1) {
			t.Fatalf("events = %v, want the release last", got)
		}
	}
}

// A Collector that does not answer holds the hand-over up for the time of
// the last push and no longer.
func TestSilentCollectorDelaysReleaseByLastPush(t *testing.T) {
	r := newExportRig(t, "3600000", true)
	await(t, "leadership", r.led)
	stopped := time.Now()
	r.stop()
	await(t, "the end of the election", r.ended)
	if got := r.seen(); len(got) != 2 || got[0] != "push" || got[1] != "release" {
		t.Fatalf("events = %v, want one push and then the release", got)
	}
	if took := r.at["release"].Sub(stopped); took < time.Second || took > 3500*time.Millisecond {
		t.Fatalf("the Lease was released %v after the stop, want about 2 s", took)
	}
}

// A leader that cannot renew the Lease exports nothing more once it gives up,
// because another replica may lead by then.
func TestLeaderThatLosesLeasePushesNothingMore(t *testing.T) {
	r := newExportRig(t, "3600000", false)
	await(t, "leadership", r.led)
	r.broken.Store(true)
	await(t, "the end of the election", r.ended)
	if got := r.seen(); len(got) != 0 {
		t.Fatalf("events = %v, want none", got)
	}
}

// A leader that is told to stop while the API server does not answer cannot
// release the Lease, and still holds it: it exports its last values.
func TestStoppedLeaderPushesWithoutAPIServer(t *testing.T) {
	r := newExportRig(t, "3600000", false)
	await(t, "leadership", r.led)
	r.broken.Store(true)
	r.stop()
	await(t, "the end of the election", r.ended)
	if got := r.seen(); len(got) != 1 || got[0] != "push" {
		t.Fatalf("events = %v, want one push", got)
	}
}

// A standby exports nothing, neither while it waits nor when it stops.
func TestStandbyPushesNothing(t *testing.T) {
	other, seconds, now := "other", int32(3600), metav1.NowMicro()
	r := newExportRig(t, "5", false, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: rigLease, Namespace: "kube-neuron"},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &other, LeaseDurationSeconds: &seconds, AcquireTime: &now, RenewTime: &now},
	})
	// A flag that came too early must not be enough.
	r.leading.Store(true)
	time.Sleep(300 * time.Millisecond)
	r.stop()
	await(t, "the end of the election", r.ended)
	if got := r.seen(); len(got) != 0 {
		t.Fatalf("events = %v, want none", got)
	}
}

// A replica that took the Lease exports only once it serves as the leader.
func TestNoPushBeforeReplicaLeads(t *testing.T) {
	var leading atomic.Bool
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	e := newLeaderExport(ctx, &leading, func() {})
	lock := e.watch(&scriptedLock{})
	if err := lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	if e.lock.heldUntil().IsZero() {
		t.Fatal("the replica does not hold the Lease it created")
	}
	var pushed atomic.Bool
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "5")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { pushed.Store(true) }))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	reg := prometheus.NewRegistry()
	shutdown := telemetry.Start(ctx, telemetry.Options{ServiceName: "kubeneuron-controller", Gatherer: reg, Registerer: reg, Gate: e.gate})
	time.Sleep(200 * time.Millisecond)
	stop()
	e.end()
	_ = shutdown(context.Background())
	srv.Close()
	if pushed.Load() {
		t.Fatal("exported before the replica led")
	}
}

// scriptedLock answers as the test says.
type scriptedLock struct {
	holder string
	err    error
	// updated is when the last update arrived; each takes a moment.
	updated time.Time
}

func (l *scriptedLock) Get(context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	if l.err != nil {
		return nil, nil, l.err
	}
	return &resourcelock.LeaderElectionRecord{HolderIdentity: l.holder}, nil, nil
}
func (l *scriptedLock) Create(context.Context, resourcelock.LeaderElectionRecord) error { return l.err }
func (l *scriptedLock) Update(context.Context, resourcelock.LeaderElectionRecord) error {
	l.updated = time.Now()
	time.Sleep(5 * time.Millisecond)
	return l.err
}
func (l *scriptedLock) RecordEvent(string) {}
func (l *scriptedLock) Identity() string   { return "this" }
func (l *scriptedLock) Describe() string   { return "test" }

// The lock knows the Lease as held for one lease duration from each renewal
// that was accepted, and not once it saw it gone or with another holder.
func TestWatchedLockHeldUntil(t *testing.T) {
	ctx := context.Background()
	mine := resourcelock.LeaderElectionRecord{HolderIdentity: "this"}
	gone := apierrors.NewNotFound(schema.GroupResource{Resource: "leases"}, rigLease)
	refused := errors.New("refused")
	for _, tc := range []struct {
		name string
		// then is what happens after a renewal that was accepted.
		then func(l *watchedLock, in *scriptedLock)
		held bool
	}{
		{"nothing", func(*watchedLock, *scriptedLock) {}, true},
		{"a read with this holder", func(l *watchedLock, in *scriptedLock) { in.holder = "this"; _, _, _ = l.Get(ctx) }, true},
		{"a read with another holder", func(l *watchedLock, in *scriptedLock) { in.holder = "other"; _, _, _ = l.Get(ctx) }, false},
		{"a read with no holder", func(l *watchedLock, in *scriptedLock) { _, _, _ = l.Get(ctx) }, false},
		{"a read that finds no Lease", func(l *watchedLock, in *scriptedLock) { in.err = gone; _, _, _ = l.Get(ctx) }, false},
		{"a read that failed", func(l *watchedLock, in *scriptedLock) { in.err = refused; _, _, _ = l.Get(ctx) }, true},
		{"a renewal that failed", func(l *watchedLock, in *scriptedLock) { in.err = refused; _ = l.Update(ctx, mine) }, true},
		{"a release", func(l *watchedLock, in *scriptedLock) { _ = l.Update(ctx, resourcelock.LeaderElectionRecord{}) }, false},
		{"a release that failed", func(l *watchedLock, in *scriptedLock) {
			in.err = refused
			_ = l.Update(ctx, resourcelock.LeaderElectionRecord{})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &scriptedLock{}
			l := &watchedLock{Interface: in, duration: time.Minute, beforeRelease: func() {}, halt: func() {}}
			if !l.heldUntil().IsZero() {
				t.Fatal("held before the first renewal")
			}
			before := time.Now()
			if err := l.Update(ctx, mine); err != nil {
				t.Fatal(err)
			}
			first := l.heldUntil()
			if first.Before(before.Add(time.Minute)) || first.After(in.updated.Add(time.Minute)) {
				t.Fatalf("held until %v after the renewal began, want one minute", first.Sub(before))
			}
			tc.then(l, in)
			if got := l.heldUntil(); tc.held && !got.Equal(first) || !tc.held && !got.IsZero() {
				t.Fatalf("held until %v, renewed until %v, want held = %v", got, first, tc.held)
			}
		})
	}
}

// A refused first write does not make a replica the holder.
func TestWatchedLockRefusedCreate(t *testing.T) {
	l := &watchedLock{Interface: &scriptedLock{err: errors.New("refused")}, duration: time.Minute}
	if err := l.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err == nil {
		t.Fatal("the error is lost")
	}
	if !l.heldUntil().IsZero() {
		t.Fatal("held after a refused write")
	}
}
