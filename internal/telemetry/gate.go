// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// cancelWait bounds how long Close waits for an export that it cancelled.
const cancelWait = 250 * time.Millisecond

// Gate holds the export of one process back while another process may export
// the same series. Two replicas of a component on one node have the same
// resource attributes, so a store cannot tell their series apart.
//
// A closed Gate does not open again.
type Gate struct {
	until func() time.Time
	now   func() time.Time

	// closed ends every export in progress when the Gate closes.
	closed context.Context
	close  context.CancelFunc
	// exporting is held during an export.
	exporting chan struct{}

	mu    sync.Mutex
	flush func(context.Context) error
}

// NewGate returns a Gate that lets the process export until the time that
// until returns. The zero time means not now; until is asked again for every
// collection and every export.
func NewGate(until func() time.Time) *Gate {
	closed, cancel := context.WithCancel(context.Background())
	return &Gate{until: until, now: time.Now, closed: closed, close: cancel, exporting: make(chan struct{}, 1)}
}

func (g *Gate) setFlush(flush func(context.Context) error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.flush = flush
}

// open returns the time until which the process may export, and whether it
// may export now.
func (g *Gate) open() (time.Time, bool) {
	if g.closed.Err() != nil {
		return time.Time{}, false
	}
	until := g.until()
	return until, g.now().Before(until)
}

// Close ends the export. While the process may still export, it first exports
// the current values once more and gives up on that after lastPush; zero
// leaves that export out. When Close returns, no export starts any more, and
// one that was in progress is cancelled.
func (g *Gate) Close(lastPush time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.flush != nil && lastPush > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), lastPush)
		// The exporter counts and logs its own failures.
		_ = g.flush(ctx)
		cancel()
	}
	g.close()
	select {
	case g.exporting <- struct{}{}:
		<-g.exporting
	case <-time.After(cancelWait):
	}
}

// gatedGatherer gathers nothing while its Gate is not open. The time of a
// point is the time of its collection, so a value collected before the Gate
// opens must not be exported after it.
type gatedGatherer struct {
	prometheus.Gatherer
	gate *Gate
}

func (g *gatedGatherer) Gather() ([]*dto.MetricFamily, error) {
	if _, open := g.gate.open(); !open {
		return nil, nil
	}
	return g.Gatherer.Gather()
}

// gatedExporter exports nothing while its Gate is not open, and ends an
// export, with its retries, at the time until which the process may export.
type gatedExporter struct {
	sdkmetric.Exporter
	gate *Gate
}

func (e *gatedExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	// What a closed Gate leaves is a request with no metric in it.
	if len(rm.ScopeMetrics) == 0 {
		return nil
	}
	e.gate.exporting <- struct{}{}
	defer func() { <-e.gate.exporting }()
	until, open := e.gate.open()
	if !open {
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	defer context.AfterFunc(e.gate.closed, cancel)()
	return e.Exporter.Export(ctx, rm)
}
