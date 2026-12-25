// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// failingCollector fails every scrape with an error that carries text from
// another system.
type failingCollector struct{ desc *prometheus.Desc }

func (c failingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }
func (c failingCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.NewInvalidMetric(c.desc, errors.New("upstream said dependency-marker-7f3a"))
}

// A scrape whose collector fails is a 500 with a fixed body; the collector's
// error is in the log.
func TestHandlerKeepsACollectorErrorInTheLog(t *testing.T) {
	const marker = "dependency-marker-7f3a"
	collector := failingCollector{prometheus.NewDesc("kubeneuron_test_failing", "Fails every scrape.", nil, nil)}
	prometheus.MustRegister(collector)
	t.Cleanup(func() { prometheus.Unregister(collector) })
	var logged bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })

	recorder := httptest.NewRecorder()
	Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(recorder.Result().Body)
	if recorder.Code != http.StatusInternalServerError || strings.Contains(string(body), marker) ||
		!strings.Contains(string(body), "a metric collector failed; the log has the cause") {
		t.Fatalf("scrape = %d %q, want 500 with the fixed sentence", recorder.Code, body)
	}
	if !strings.Contains(logged.String(), marker) {
		t.Fatalf("log = %q, want the collector's error", logged.String())
	}
}

// The scrape tells the leader from a standby; the OTLP export, which reads
// the default registry, does not carry the series.
func TestHandlerServesLeading(t *testing.T) {
	registry := scrapeOnly
	t.Cleanup(func() { scrapeOnly = registry })
	scrapeOnly = prometheus.NewRegistry()
	var leading atomic.Bool
	RegisterLeading(leading.Load)
	handler := Handler()
	for _, tc := range []struct {
		leading bool
		want    string
	}{{false, "\nkubeneuron_controller_leading 0\n"}, {true, "\nkubeneuron_controller_leading 1\n"}} {
		leading.Store(tc.leading)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("leading %v: status %d, the scrape has no line %q", tc.leading, rec.Code, tc.want)
		}
		if !strings.Contains(rec.Body.String(), "\ngo_goroutines ") {
			t.Fatal("the scrape lost the default registry")
		}
	}
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "kubeneuron_controller_leading" {
			t.Fatal("the default registry has the series, so the OTLP export would carry it")
		}
	}
}
