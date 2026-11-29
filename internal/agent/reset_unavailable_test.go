// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/accelerator/nvidia"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// On a node that offers no GPU reset the report says why, in the reason the
// controller reads to let a diagnostic run, and it does not leave out that
// nothing asked DCGM.
func TestNVIDIAReportOfANodeWithoutGPUResetNamesTheResetAndDCGM(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	noReset := types.ReasonPrefixResetUnavailable + "the kernel exposes no PCI reset for device 0000:00:1e.0"
	for name, tc := range map[string]struct {
		prober runtimeVersionProber
		want   []string
	}{
		"DCGM answers":   {staticRuntimeVersionProber{version: "dcgm-3.3.5", gpus: 1}, []string{noReset}},
		"no DCGM prober": {nil, []string{noReset, types.ReasonDCGMAttestationUnavailable}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newTestAgent(t, "http://controller.invalid", clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
			snapshot := eligibleNVIDIAPreflight(clock.Now())
			snapshot.Readiness = nvidia.PreflightObservedOnly
			snapshot.Capabilities = nil
			snapshot.Reasons = []string{noReset}
			a.nvidia = &nvidiaObservation{
				preflight:      staticNVIDIAPreflight{report: snapshot},
				driverVersion:  "550.54.15",
				runtimeVersion: "dcgm-3.3.5",
				runtimeProber:  tc.prober,
			}
			report, err := a.nvidiaAcceleratorReport(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if report.Readiness != types.AcceleratorReadinessDegraded || !reflect.DeepEqual(report.ReadinessReasons, tc.want) {
				t.Fatalf("report = %s %q, want degraded %q", report.Readiness, report.ReadinessReasons, tc.want)
			}
			if !types.ResetUnavailable(report.ReadinessReasons[0]) {
				t.Fatalf("reason %q is not read as reset unavailable", report.ReadinessReasons[0])
			}
		})
	}
}
