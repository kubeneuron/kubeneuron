// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A report degraded only because the GPU cannot be reset still matches the
// profile, and still admits no action: CheckAction answers not ready.
func TestCheckActionRefusesAReportDegradedOnlyByTheReset(t *testing.T) {
	now := time.Date(2026, time.July, 24, 12, 0, 0, 0, time.UTC)
	profile := validNVIDIAProfile()
	report := readyNVIDIAReport(now.Add(-5 * time.Minute))
	report.Readiness = types.AcceleratorReadinessDegraded
	report.ReadinessReasons = []string{types.ReasonPrefixResetUnavailable + "the kernel exposes no PCI reset for device 0000:00:1e.0"}
	if err := profile.CheckReportIdentity(now, report); err != nil {
		t.Fatalf("CheckReportIdentity() = %v, want the report to match the profile", err)
	}
	var notReady *ReportNotReadyError
	if err := profile.CheckReport(now, report); !errors.As(err, &notReady) || notReady.Readiness != types.AcceleratorReadinessDegraded {
		t.Fatalf("CheckReport() = %v, want a ReportNotReadyError for degraded", err)
	}
	for _, action := range []types.AcceleratorAction{types.AcceleratorActionResetDevice, types.AcceleratorActionRebootNode, types.AcceleratorActionCollectDiagnostics} {
		for _, scope := range []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice, types.AcceleratorScopeNode} {
			if err := profile.CheckAction(now, report, action, scope); !errors.As(err, &notReady) {
				t.Errorf("CheckAction(%s, %s) = %v, want not ready", action, scope, err)
			}
		}
	}
}
