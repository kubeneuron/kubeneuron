// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// exportRig is one replica in an election: the elector of client-go on a
// fake API server, and the export of its metrics to a local Collector.
type exportRig struct {
	leases  *fake.Clientset
	self    *serving
	stop    context.CancelFunc
	led     chan struct{}
	ended   chan struct{}
	stopOTP telemetry.Shutdown
	// broken makes every request to the API server fail.
	broken atomic.Bool
	// collected is what the last read of the metrics saw.
	collected atomic.Pointer[collection]

	mu     sync.Mutex
	events []string
	at     map[string]time.Time
}

// collection is one read of the metrics: whether the replica led, and whether
// a read of the store could still answer.
type collection struct {
	leads bool
	err   error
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
			if seconds := update.GetObject().(*coordinationv1.Lease).Spec.LeaseDurationSeconds; *seconds == int32(leaderexport.HandOver/time.Second) {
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
	log := slog.New(slog.DiscardHandler)
	r.self = newServing(ctx, stop, newLeaseHold(true), log)
	reg := prometheus.NewRegistry()
	r.stopOTP = r.self.startMetrics(ctx, func(leads func() bool) {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "test_leading", Help: "test"}, func() float64 {
			ctx, cancel, _ := r.self.collectContext(time.Minute)
			defer cancel()
			r.collected.Store(&collection{leads: leads(), err: ctx.Err()})
			return 0
		}))
	}, telemetry.Options{ServiceName: "kubeneuron-controller", Gatherer: reg, Registerer: reg})
	election := r.self.election(&resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: rigLease, Namespace: "kube-neuron"},
		Client:     r.leases.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: "this"},
	}, func(int) {}, func(leadCtx context.Context) error {
		r.self.lease.take(leadCtx)
		return nil
	}, func(context.Context) error {
		close(r.led)
		return nil
	}, nil)
	election.RenewDeadline, election.RetryPeriod = time.Second, 100*time.Millisecond
	go func() {
		defer close(r.ended)
		leaderelection.RunOrDie(ctx, election)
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
	// The values are those of a leader, and the store still answers although
	// the process was told to stop.
	if got := r.collected.Load(); got == nil || !got.leads || got.err != nil {
		t.Fatalf("the last read of the metrics = %+v, want a leader and a context that has not ended", got)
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
	r.self.leading.Store(true)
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
	e := leaderexport.New(ctx, leading.Load)
	lock := e.Watch(&scriptedLock{})
	if err := lock.Create(ctx, resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	if lock.HeldUntil().IsZero() {
		t.Fatal("the replica does not hold the Lease it created")
	}
	var pushed atomic.Bool
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "5")
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { pushed.Store(true) }))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	reg := prometheus.NewRegistry()
	shutdown := telemetry.Start(ctx, telemetry.Options{ServiceName: "kubeneuron-controller", Gatherer: reg, Registerer: reg, Gate: e.Gate})
	time.Sleep(200 * time.Millisecond)
	stop()
	e.End()
	_ = shutdown(context.Background())
	srv.Close()
	if pushed.Load() {
		t.Fatal("exported before the replica led")
	}
}
