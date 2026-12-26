// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// histogram_quantile knows only that a pass lies between two bucket limits. A
// rule that compares with a value between them fires for passes below it, so
// the limit of the rule must be a bucket limit.
func TestReconcileBucketsEndAtTheLimitOfTheAlert(t *testing.T) {
	var m dto.Metric
	if err := ReconcileSeconds.(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	var limits []float64
	for _, b := range m.GetHistogram().GetBucket() {
		limits = append(limits, b.GetUpperBound())
	}
	expr := regexp.MustCompile(`alert: KubeNeuronReconcileSlow\n\s+expr: .*kubeneuron_reconcile_seconds_bucket.* > ([0-9.]+)\n`)
	for _, file := range []string{
		"../../configs/vmalert/self-rules.yaml",
		"../../deploy/kubernetes/dependencies/observability/rules.yaml",
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		found := expr.FindAllStringSubmatch(string(data), -1)
		if len(found) != 1 {
			t.Fatalf("%s: %d rules found, want 1", file, len(found))
		}
		limit, err := strconv.ParseFloat(found[0][1], 64)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(limits, limit) {
			t.Errorf("%s compares with %v s, which is no bucket limit of %v", file, limit, limits)
		}
	}
	// A dashboard or a rule of a user may name one of the limits of the earlier
	// releases.
	for _, limit := range prometheus.ExponentialBuckets(0.001, 4, 8) {
		if !slices.Contains(limits, limit) {
			t.Errorf("the bucket limit %v is gone from %v", limit, limits)
		}
	}
}
