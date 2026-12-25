// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/operator"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// operatorRig is one operator replica: its manager, with an election on a
// fake API server, and the export of its metrics to a local Collector.
type operatorRig struct {
	mgr  ctrl.Manager
	lock resourcelock.Interface
	// metrics are the options of the export.
	metrics telemetry.Options
	stop    context.CancelFunc
	// exited gets the status with which the process had to end at once.
	exited chan int
	// changed makes the operator stop as the namespace check does.
	changed chan struct{}
	// ended gets what start returned.
	ended chan error
	// broken makes every request to the API server fail.
	broken atomic.Bool

	mu     sync.Mutex
	events []string
	at     map[string]time.Time
}

// note records the first time of an event, in order.
func (r *operatorRig) note(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	if _, seen := r.at[event]; !seen {
		r.at[event] = time.Now()
	}
}

func (r *operatorRig) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// want fails unless the events are these.
func (r *operatorRig) want(t *testing.T, events ...string) {
	t.Helper()
	if got := r.seen(); !slices.Equal(got, events) {
		t.Fatalf("events = %v, want %v", got, events)
	}
}

// settledManager returns from Start a moment later, when its runnables have
// seen the stop. After a lost Lease a manager does not wait for them.
type settledManager struct{ ctrl.Manager }

func (m settledManager) Start(ctx context.Context) error {
	err := m.Manager.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	return err
}

type rigOptions struct {
	interval   string
	silent     bool // the Collector does not answer
	noElection bool
	idle       bool // the manager is not started
	leases     []runtime.Object
}

func newOperatorRig(t *testing.T, o rigOptions) *operatorRig {
	t.Helper()
	r := &operatorRig{changed: make(chan struct{}), exited: make(chan int, 1), ended: make(chan error, 1), at: map[string]time.Time{}}
	leases := fake.NewClientset(o.leases...)
	leases.PrependReactor("*", "leases", func(action k8stesting.Action) (bool, runtime.Object, error) {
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
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		r.note("push")
		if o.silent {
			<-req.Context().Done()
		}
	}))
	t.Cleanup(collector.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", o.interval)

	options := leaderElection(!o.noElection, "kube-neuron")
	renew, retry := time.Second, 100*time.Millisecond
	options.RenewDeadline, options.RetryPeriod = &renew, &retry
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	late := &lateLock{}
	options.LeaderElectionResourceLockInterface = late
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	r.mgr, r.lock = mgr, late
	parent, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.stop = cancel
	ctx, stop := context.WithCancelCause(parent)
	if err := mgr.Add(namespaceCheck{stop: stop, Runnable: manager.RunnableFunc(func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return nil
		case <-r.changed:
			return operator.ErrNamespacesChanged
		}
	})}); err != nil {
		t.Fatal(err)
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "test_total", Help: "test"}))
	r.metrics = telemetry.Options{ServiceName: "kubeneuron-operator", Gatherer: registry, Registerer: registry}
	if o.noElection {
		go func() { r.ended <- start(ctx, stop, mgr, nil, r.metrics) }()
		return r
	}
	export, err := followLease(ctx, stop, mgr, late, &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: options.LeaderElectionID, Namespace: options.LeaderElectionNamespace},
		Client:     leases.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: "this"},
	}, func(code int) { r.exited <- code })
	if err != nil {
		t.Fatal(err)
	}
	if o.idle {
		r.metrics.Gate = export.Gate
		return r
	}
	go func() { r.ended <- start(ctx, stop, settledManager{mgr}, export, r.metrics) }()
	return r
}

func (r *operatorRig) awaitElected(t *testing.T) {
	t.Helper()
	select {
	case <-r.mgr.Elected():
	case <-time.After(30 * time.Second):
		t.Fatal("the operator does not lead")
	}
}

func (r *operatorRig) awaitEnd(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.ended:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the operator did not stop")
		return nil
	}
}

const hourly = "3600000"

// An operator that stops, for whatever reason, exports its last values and
// then gives the Lease up; nothing is exported after that.
func TestStoppedOperatorPushesBeforeItReleases(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*operatorRig)
		want error
	}{
		{"told to stop", func(r *operatorRig) { r.stop() }, nil},
		{"the namespaces changed", func(r *operatorRig) { close(r.changed) }, operator.ErrNamespacesChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOperatorRig(t, rigOptions{interval: hourly})
			r.awaitElected(t)
			tc.stop(r)
			if err := r.awaitEnd(t); !errors.Is(err, tc.want) {
				t.Fatalf("start returned %v, want %v", err, tc.want)
			}
			r.want(t, "push", "release")
		})
	}
}

// The operator that leads exports at every interval, until it gives the
// Lease up.
func TestLeadingOperatorPushesUntilRelease(t *testing.T) {
	r := newOperatorRig(t, rigOptions{interval: "5"})
	r.awaitElected(t)
	time.Sleep(200 * time.Millisecond)
	r.stop()
	if err := r.awaitEnd(t); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	got := r.seen()
	if len(got) < 3 || slices.Index(got, "release") != len(got)-1 {
		t.Fatalf("events = %v, want regular exports and the release last", got)
	}
}

// A Collector that does not answer holds the hand-over up for the time of
// the last push and no longer.
func TestSilentCollectorDelaysOperatorReleaseByLastPush(t *testing.T) {
	r := newOperatorRig(t, rigOptions{interval: hourly, silent: true})
	r.awaitElected(t)
	stopped := time.Now()
	r.stop()
	if err := r.awaitEnd(t); err != nil {
		t.Fatal(err)
	}
	r.want(t, "push", "release")
	if took := r.at["release"].Sub(stopped); took < time.Second || took > 3500*time.Millisecond {
		t.Fatalf("the Lease was released %v after the stop, want about 2 s", took)
	}
}

// An operator that stops because it could not renew the Lease does not export
// once more, because another replica may lead by then.
func TestOperatorThatLosesLeasePushesNothingMore(t *testing.T) {
	r := newOperatorRig(t, rigOptions{interval: hourly})
	r.awaitElected(t)
	lost := time.Now()
	r.broken.Store(true)
	if err := r.awaitEnd(t); !errors.Is(err, errNotLeading) {
		t.Fatalf("start returned %v, want %v", err, errNotLeading)
	}
	r.want(t)
	// client-go gives up after 1 s here, and the Lease lasts for 15 s.
	if took := time.Since(lost); took > 8*time.Second {
		t.Fatalf("the operator worked for %v without a renewal, want its end when client-go gives up", took)
	}
}

// An operator that is told to stop while the API server does not answer
// cannot release the Lease, and still holds it: it exports its last values.
func TestStoppedOperatorPushesWithoutAPIServer(t *testing.T) {
	for name, stop := range map[string]func(*operatorRig){
		"told to stop":           func(r *operatorRig) { r.stop() },
		"the namespaces changed": func(r *operatorRig) { close(r.changed) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newOperatorRig(t, rigOptions{interval: hourly})
			r.awaitElected(t)
			r.broken.Store(true)
			stop(r)
			if err := r.awaitEnd(t); err != nil && !errors.Is(err, operator.ErrNamespacesChanged) {
				t.Fatal(err)
			}
			r.want(t, "push")
		})
	}
}

// An operator that took the Lease exports only once its manager leads.
func TestNoPushBeforeOperatorLeads(t *testing.T) {
	r := newOperatorRig(t, rigOptions{interval: "5", idle: true})
	if err := r.lock.Create(context.Background(), resourcelock.LeaderElectionRecord{HolderIdentity: "this"}); err != nil {
		t.Fatal(err)
	}
	shutdown := telemetry.Start(context.Background(), r.metrics)
	time.Sleep(200 * time.Millisecond)
	_ = shutdown(context.Background())
	r.want(t)
}

// A standby exports nothing, neither while it waits nor when it stops.
func TestStandbyOperatorPushesNothing(t *testing.T) {
	other, seconds, now := "other", int32(3600), metav1.NowMicro()
	r := newOperatorRig(t, rigOptions{interval: "5", leases: []runtime.Object{&coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "kubeneuron-operator.kubeneuron.io", Namespace: "kube-neuron"},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &other, LeaseDurationSeconds: &seconds, AcquireTime: &now, RenewTime: &now},
	}}})
	time.Sleep(500 * time.Millisecond)
	r.stop()
	if err := r.awaitEnd(t); err != nil {
		t.Fatal(err)
	}
	r.want(t)
}

// An operator without leader election exports as long as it runs, and once
// more when it stops.
func TestOperatorWithoutElectionPushes(t *testing.T) {
	r := newOperatorRig(t, rigOptions{interval: hourly, noElection: true})
	r.awaitElected(t)
	r.stop()
	if err := r.awaitEnd(t); err != nil {
		t.Fatal(err)
	}
	r.want(t, "push")
}

// The lock of the operator is the Lease that earlier releases use too, so an
// upgrade does not make two leaders.
func TestLeaseLockNamesTheLease(t *testing.T) {
	options := leaderElection(true, "kube-neuron")
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	options.LeaderElectionResourceLockInterface = &lateLock{}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := newLeaseLock(mgr, options)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := lock.Describe(), "kube-neuron/kubeneuron-operator.kubeneuron.io"; got != want {
		t.Fatalf("Lease = %s, want %s", got, want)
	}
	if lock.Identity() == "" {
		t.Fatal("the lock has no identity")
	}
}
