// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
)

// A process registers the gauge once, also when the tests run again.
var registerLeading = sync.OnceFunc(func() { metrics.RegisterLeading(func() bool { return true }) })

// slowExport leaves only the exports that the process asks for itself.
func slowExport(t *testing.T, endpoint string) {
	fastExport(t, endpoint)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "3600000")
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *receiver) last() *colmetrics.ExportMetricsServiceRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

// sumOf is the value of the first point of the counter name in req, or -1.
func sumOf(req *colmetrics.ExportMetricsServiceRequest, name string) float64 {
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() == name {
					return m.GetSum().GetDataPoints()[0].GetAsDouble()
				}
			}
		}
	}
	return -1
}

// The leader's push carries the default registry and not the gauge that tells
// the leader from a standby, which only the scrape has.
func TestLeaderPushLeavesOutLeading(t *testing.T) {
	registerLeading()
	rcv := newReceiver()
	slowExport(t, rcv.serve(t))
	gate := NewGate(always)
	stop := Start(context.Background(), Options{
		ServiceName: "kubeneuron-test",
		Gatherer:    prometheus.DefaultGatherer,
		Registerer:  prometheus.NewRegistry(),
		Gate:        gate,
	})
	gate.Close(5 * time.Second)
	if err := stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if n := rcv.count(); n != 1 {
		t.Fatalf("exports = %d, want 1", n)
	}
	names := map[string]bool{}
	for _, rm := range rcv.last().GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				names[m.GetName()] = true
			}
		}
	}
	if !names["go_goroutines"] {
		t.Fatalf("the push has %d metrics and not the default registry's go_goroutines", len(names))
	}
	const leading = "kubeneuron_controller_leading"
	if names[leading] {
		t.Fatalf("the push carries %s", leading)
	}
	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "\n"+leading+" 1\n") {
		t.Fatalf("the scrape has no %s", leading)
	}
}

func always() time.Time { return time.Now().Add(time.Hour) }

// A process exports nothing before its Gate opens and nothing after it
// closes, also when the export itself is stopped.
func TestGateHoldsExport(t *testing.T) {
	rcv := newReceiver()
	fastExport(t, rcv.serve(t))
	var open atomic.Bool
	var gathered atomic.Int64
	gate := NewGate(func() time.Time {
		if open.Load() {
			return always()
		}
		return time.Time{}
	})
	reg := testRegistry()
	gatherer := prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		gathered.Add(1)
		return reg.Gather()
	})
	stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: gatherer, Registerer: reg, Gate: gate})
	time.Sleep(400 * time.Millisecond)
	if n := rcv.count(); n != 0 {
		t.Fatalf("%d exports before the Gate opened, want 0", n)
	}
	if n := gathered.Load(); n != 0 {
		t.Fatalf("collected %d times before the Gate opened, want 0", n)
	}
	open.Store(true)
	if got := sumOf(rcv.wait(t), "kubeneuron_signals_total"); got != 3 {
		t.Fatalf("exported value = %v, want 3", got)
	}
	open.Store(false)
	time.Sleep(200 * time.Millisecond)
	paused := rcv.count()
	time.Sleep(300 * time.Millisecond)
	if n := rcv.count(); n != paused {
		t.Fatalf("%d exports while the Gate was not open, want 0", n-paused)
	}
	open.Store(true)
	for deadline := time.Now().Add(10 * time.Second); rcv.count() == paused; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no export after the Gate opened again")
		}
	}
	gate.Close(0)
	closed := rcv.count()
	time.Sleep(300 * time.Millisecond)
	if err := stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if n := rcv.count(); n != closed {
		t.Fatalf("%d exports after the Gate closed, want 0", n-closed)
	}
}

// Close exports the current values once more, and only then ends the export.
func TestGateLastPush(t *testing.T) {
	for _, tc := range []struct {
		name     string
		until    func() time.Time
		lastPush time.Duration
		want     int
	}{
		{"while open", always, 5 * time.Second, 1},
		{"not asked for", always, 0, 0},
		{"not open", func() time.Time { return time.Time{} }, 5 * time.Second, 0},
		{"time over", func() time.Time { return time.Now().Add(-time.Millisecond) }, 5 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rcv := newReceiver()
			slowExport(t, rcv.serve(t))
			reg := testRegistry()
			late := prometheus.NewCounter(prometheus.CounterOpts{Name: "late_total", Help: "test"})
			reg.MustRegister(late)
			gate := NewGate(tc.until)
			stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg, Gate: gate})
			late.Add(7)
			gate.Close(tc.lastPush)
			if n := rcv.count(); n != tc.want {
				t.Fatalf("exports when Close returned = %d, want %d", n, tc.want)
			}
			gate.Close(tc.lastPush)
			if err := stop(context.Background()); err != nil {
				t.Fatalf("stop: %v", err)
			}
			if n := rcv.count(); n != tc.want {
				t.Fatalf("exports after stop = %d, want %d", n, tc.want)
			}
			if tc.want == 1 {
				if got := sumOf(rcv.last(), "late_total"); got != 7 {
					t.Fatalf("last value = %v, want 7", got)
				}
			}
		})
	}
}

// A component without a Gate exports its last values when it stops.
func TestStopWithoutGateExportsLastValues(t *testing.T) {
	rcv := newReceiver()
	slowExport(t, rcv.serve(t))
	reg := testRegistry()
	stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg})
	if err := stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if n := rcv.count(); n != 1 {
		t.Fatalf("exports = %d, want 1", n)
	}
}

// silentCollector takes a request and never answers it. It reports when a
// request arrives and when the client gives it up.
func silentCollector(t *testing.T) (url string, arrived, gaveUp chan time.Time) {
	arrived, gaveUp = make(chan time.Time, 16), make(chan time.Time, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The server sees that the client went away once the body is read.
		_, _ = io.Copy(io.Discard, req.Body)
		arrived <- time.Now()
		<-req.Context().Done()
		gaveUp <- time.Now()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, arrived, gaveUp
}

func within(t *testing.T, what string, ch chan time.Time) time.Time {
	t.Helper()
	select {
	case at := <-ch:
		return at
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: nothing in 10 s", what)
		return time.Time{}
	}
}

// A Collector that does not answer holds Close up for the time it is given,
// and the request does not outlive Close.
func TestGateCloseGivesUpOnSilentCollector(t *testing.T) {
	url, arrived, gaveUp := silentCollector(t)
	slowExport(t, url)
	reg := testRegistry()
	gate := NewGate(always)
	stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg, Gate: gate})
	began := time.Now()
	gate.Close(300 * time.Millisecond)
	took := time.Since(began)
	if took < 300*time.Millisecond || took > 300*time.Millisecond+cancelWait+500*time.Millisecond {
		t.Fatalf("Close took %v, want about 300ms", took)
	}
	within(t, "the last export", arrived)
	if at := within(t, "the cancelled export", gaveUp); at.Sub(began) > took+time.Second {
		t.Fatalf("the export ended %v after Close began, Close took %v", at.Sub(began), took)
	}
	_ = stop(context.Background())
	select {
	case <-arrived:
		t.Fatal("an export arrived after Close")
	default:
	}
}

// Close without a last export cancels an export in progress at once.
func TestGateCloseCancelsExport(t *testing.T) {
	url, arrived, gaveUp := silentCollector(t)
	fastExport(t, url)
	reg := testRegistry()
	gate := NewGate(always)
	stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg, Gate: gate})
	defer func() { _ = stop(context.Background()) }()
	within(t, "an export", arrived)
	began := time.Now()
	gate.Close(0)
	if at := within(t, "the cancelled export", gaveUp); at.Sub(began) > 2*time.Second {
		t.Fatalf("the export ended %v after Close, want at once", at.Sub(began))
	}
}

// An export in progress ends when the time of the process is over, also when
// nothing closes the Gate.
func TestGateEndsExportWithItsTime(t *testing.T) {
	url, arrived, gaveUp := silentCollector(t)
	fastExport(t, url)
	reg := testRegistry()
	until := time.Now().Add(700 * time.Millisecond)
	gate := NewGate(func() time.Time { return until })
	stop := Start(context.Background(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg, Gate: gate})
	defer func() { _ = stop(context.Background()) }()
	within(t, "an export", arrived)
	if at := within(t, "the export at the end of the time", gaveUp); at.Sub(until) > 2*time.Second {
		t.Fatalf("the export ended %v after the time was over", at.Sub(until))
	}
	time.Sleep(200 * time.Millisecond)
	select {
	case <-arrived:
		t.Fatal("an export began after the time was over")
	default:
	}
}

// countedExporter counts the exports that reach it. With stuck set, one ends
// only when the test says so, whatever its context says.
type countedExporter struct {
	sdkmetric.Exporter
	begun atomic.Int64
	stuck chan struct{}
}

func (e *countedExporter) Export(context.Context, *metricdata.ResourceMetrics) error {
	e.begun.Add(1)
	if e.stuck != nil {
		<-e.stuck
	}
	return nil
}

// What was collected while the Gate was open is still held back when it is
// not open any more, and a request without a metric is never sent.
func TestGatedExporterHoldsBack(t *testing.T) {
	full := &metricdata.ResourceMetrics{ScopeMetrics: []metricdata.ScopeMetrics{{}}}
	for _, tc := range []struct {
		name  string
		until time.Time
		rm    *metricdata.ResourceMetrics
		want  int64
	}{
		{"open", time.Now().Add(time.Hour), full, 1},
		{"open and empty", time.Now().Add(time.Hour), &metricdata.ResourceMetrics{}, 0},
		{"not open", time.Time{}, full, 0},
		{"time over", time.Now().Add(-time.Millisecond), full, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &countedExporter{}
			e := &gatedExporter{Exporter: inner, gate: NewGate(func() time.Time { return tc.until })}
			if err := e.Export(context.Background(), tc.rm); err != nil {
				t.Fatal(err)
			}
			if n := inner.begun.Load(); n != tc.want {
				t.Fatalf("exports = %d, want %d", n, tc.want)
			}
		})
	}
}

// An export that does not end when it is cancelled does not hold Close up.
func TestGateCloseLeavesStuckExport(t *testing.T) {
	inner := &countedExporter{stuck: make(chan struct{})}
	defer close(inner.stuck)
	gate := NewGate(always)
	e := &gatedExporter{Exporter: inner, gate: gate}
	go func() {
		_ = e.Export(context.Background(), &metricdata.ResourceMetrics{ScopeMetrics: []metricdata.ScopeMetrics{{}}})
	}()
	for deadline := time.Now().Add(10 * time.Second); inner.begun.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the export did not begin")
		}
	}
	began := time.Now()
	gate.Close(0)
	if took := time.Since(began); took < cancelWait || took > 2*time.Second {
		t.Fatalf("Close took %v, want about %v", took, cancelWait)
	}
}
