// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"
)

// A node whose report names another driver, or another runtime, than its
// profile is Blocked with DriverUnsupported for every request, and the
// decision names both versions and what to change. A runtime version that
// differs only below the minor satisfies the profile and is not named.
func TestDriverUnsupportedNamesBothVersions(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	const until = "Until they match, KubeNeuron runs no GPU reset and no DCGM diagnostic on this node. "
	for _, tc := range []struct {
		name, driver, runtime, explanation string
	}{
		{"driver", "580.178.04", "dcgm-3.3.5", "the agent reports NVIDIA driver 580.178.04 on this node, and the AcceleratorRuntimeProfile nvidia-a100 names driver 550.54.15. " + until +
			"If the node runs the driver you want, set spec.driverVersion of the profile to it; otherwise install the driver the profile names"},
		{"no driver", "", "dcgm-3.3.5", "the agent reports NVIDIA driver (none) on this node, and the AcceleratorRuntimeProfile nvidia-a100 names driver 550.54.15. " + until +
			"If the node runs the driver you want, set spec.driverVersion of the profile to it; otherwise install the driver the profile names"},
		{"runtime", "550.54.15", "dcgm-4.1.0", "the agent reports runtime dcgm-4.1.0 on this node, and the AcceleratorRuntimeProfile nvidia-a100 names runtime dcgm-3.3.5. " + until +
			"If the node runs the runtime you want, set spec.runtimeVersion of the profile to it; otherwise install the runtime the profile names"},
	} {
		for _, request := range []Request{{Class: ActionObserve}, {Class: ActionDiagnostic}, testSnapshot(now).Request} {
			s := testSnapshot(now)
			s.Request = request
			s.Report.DriverVersion, s.Report.RuntimeVersion = tc.driver, tc.runtime
			got := Evaluate(s)
			if got.State != StateBlocked || !reflect.DeepEqual(got.ReasonCodes, []ReasonCode{ReasonDriverUnsupported}) ||
				!reflect.DeepEqual(got.RequiredActions, []string{"review_runtime_profile"}) {
				t.Errorf("%s, %q: %s %v %v", tc.name, request.Class, got.State, got.ReasonCodes, got.RequiredActions)
			}
			if got.Explanation != tc.explanation || got.HumanSummary != "Blocked: DriverUnsupported — "+tc.explanation {
				t.Errorf("%s, %q explains %q / %q", tc.name, request.Class, got.Explanation, got.HumanSummary)
			}
		}
	}

	s := testSnapshot(now)
	s.Report.RuntimeVersion = "dcgm-3.3.7"
	if got := Evaluate(s); got.State == StateBlocked && len(got.ReasonCodes) == 1 && got.ReasonCodes[0] == ReasonDriverUnsupported {
		t.Errorf("a patch-level runtime difference: %s %v %q", got.State, got.ReasonCodes, got.Explanation)
	}
}
