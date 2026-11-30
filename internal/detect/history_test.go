// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"regexp"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// GpuDoubleBitEccAggregate counts double-bit errors over the GPU's lifetime.
// It opens its own class, which is observe only and the one lifetime count,
// while the volatile alert still opens ecc-dbe.
func TestAggregateDBEAlertOpensItsOwnObserveOnlyClass(t *testing.T) {
	for name, want := range map[string]types.ProblemClass{
		"GpuDoubleBitEccAggregate": types.ClassECCDBEHistory,
		"GpuDoubleBitEccVolatile":  types.ClassECCDBE,
	} {
		sig, ok := SignalFromAlert(Alert{Status: "firing", Labels: map[string]string{
			"alertname": name, "node": "n1", "UUID": "GPU-1", "gpu": "3",
		}})
		if !ok || sig.Class != want {
			t.Errorf("%s: signal %+v, %v; want class %s", name, sig, ok, want)
		}
	}
	if _, ok := ObserveOnly(types.ClassECCDBEHistory); !ok {
		t.Error("ecc-dbe-history is not observe only")
	}
	if ObserveOnlyAdvice(types.ClassECCDBEHistory) == "" {
		t.Error("ecc-dbe-history says nothing a person can do")
	}
	if !LifetimeCount(types.ClassECCDBEHistory) {
		t.Error("ecc-dbe-history is not a lifetime count")
	}
	for _, class := range []types.ProblemClass{types.ClassECCDBE, types.ClassAgentDown, types.ClassExporterDown} {
		if LifetimeCount(class) {
			t.Errorf("%s is a lifetime count", class)
		}
	}
	for _, class := range []types.ProblemClass{types.ClassAgentDown, types.ClassExporterDown} {
		if advice := ObserveOnlyAdvice(class); advice != "" {
			t.Errorf("%s has advice %q", class, advice)
		}
	}
}

// Only an observed incident of the lifetime count is left out of the active
// ones; the line about such GPUs names double-bit ECC errors, so that count
// must stay the one lifetime count.
func TestObservedLifetimeCount(t *testing.T) {
	for _, tc := range []struct {
		class types.ProblemClass
		state types.IncidentState
		want  bool
	}{
		{types.ClassECCDBEHistory, types.StateObserving, true},
		{types.ClassECCDBEHistory, types.StateNeedsHuman, false},
		{types.ClassECCDBEHistory, types.StateResolved, false},
		{types.ClassECCDBE, types.StateObserving, false},
		{types.ClassAgentDown, types.StateObserving, false},
	} {
		if got := ObservedLifetimeCount(&types.Incident{Class: tc.class, State: tc.state}); got != tc.want {
			t.Errorf("%s in %s: %v, want %v", tc.class, tc.state, got, tc.want)
		}
	}
	for class, c := range observeOnlyClasses {
		if c.lifetime != (class == types.ClassECCDBEHistory) {
			t.Errorf("%s: lifetime %v; LifetimeCountLine names only double-bit ECC errors", class, c.lifetime)
		}
	}
	for n, want := range map[int]string{
		1: "1 GPU has a history of double-bit ECC errors (observed, no action), not counted above. To list its incident, run: kubeneuronctl incidents --class ecc-dbe-history --state OBSERVING",
		3: "3 GPUs have a history of double-bit ECC errors (observed, no action), not counted above. To list their incidents, run: kubeneuronctl incidents --class ecc-dbe-history --state OBSERVING",
	} {
		if got := LifetimeCountLine(n); got != want {
			t.Errorf("LifetimeCountLine(%d) = %q, want %q", n, got, want)
		}
	}
}

// The reason of ecc-dbe-history names the threshold of the rule that opens
// it, in both copies of the rule.
func TestAggregateDBEReasonNamesTheRuleThreshold(t *testing.T) {
	reason, _ := ObserveOnly(types.ClassECCDBEHistory)
	expr := regexp.MustCompile(`^DCGM_FI_DEV_ECC_DBE_AGG_TOTAL > (\d+)$`)
	for path, groups := range map[string][]alertRuleGroup{
		"configs/vmalert/gpu-rules.yaml": loadRuleGroups(t, "configs/vmalert/gpu-rules.yaml"),
		deployedRulesPath:                loadDeployedVMRuleGroups(t, legacyVMRuleName),
	} {
		found := false
		for _, g := range groups {
			for _, r := range g.Rules {
				if r.Alert != "GpuDoubleBitEccAggregate" {
					continue
				}
				found = true
				m := expr.FindStringSubmatch(strings.TrimSpace(r.Expr))
				if m == nil {
					t.Fatalf("%s: GpuDoubleBitEccAggregate expr %q is not a threshold on the lifetime counter", path, r.Expr)
				}
				if want := "more than " + m[1] + " double-bit ECC errors"; !strings.Contains(reason, want) {
					t.Errorf("%s: the rule fires above %s, the reason says %q", path, m[1], reason)
				}
			}
		}
		if !found {
			t.Errorf("%s: no GpuDoubleBitEccAggregate rule", path)
		}
	}
}
