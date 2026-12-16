// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Every health check profile and every repair request class, decided with no
// maintenance window covering the node, with one that is not open (the
// controller reports a window outside its time range as not active, the same
// snapshot as no window), with one that is open, and on a node a
// GPUNodeConfig pauses. A Quick check a person requests inside an open window
// is queued like one outside it; Extended runs only there; a Passive check and
// every repair class are decided as they always were.
func TestHealthCheckAndRepairDecisionsUnderMaintenanceWindowsAndNodePause(t *testing.T) {
	want := strings.TrimSpace(`
no window             Quick       queued Eligible
no window             Extended    blocked Blocked MaintenanceWindowClosed
no window             Passive     completed Eligible
no window             observe     Eligible
no window             simulate    Eligible
no window             remediate   Eligible
no window             autonomous  Eligible
window not open       Quick       queued Eligible
window not open       Extended    blocked Blocked MaintenanceWindowClosed
window not open       Passive     completed Eligible
window not open       observe     Eligible
window not open       simulate    Eligible
window not open       remediate   Eligible
window not open       autonomous  Eligible
window open           Quick       queued Eligible
window open           Extended    queued Eligible
window open           Passive     completed Blocked MaintenanceWindowClosed
window open           observe     Blocked MaintenanceWindowClosed
window open           simulate    Blocked MaintenanceWindowClosed
window open           remediate   Blocked MaintenanceWindowClosed
window open           autonomous  Blocked MaintenanceWindowClosed
node paused           Quick       blocked Blocked HealthCheckNodePaused
node paused           Extended    blocked Blocked HealthCheckNodePaused
node paused           Passive     completed Blocked MaintenanceWindowClosed
node paused           observe     Blocked MaintenanceWindowClosed
node paused           simulate    Blocked MaintenanceWindowClosed
node paused           remediate   Blocked MaintenanceWindowClosed
node paused           autonomous  Blocked MaintenanceWindowClosed
node paused, no stop  Quick       blocked Blocked MaintenanceWindowClosed
node paused, no stop  Extended    blocked Blocked MaintenanceWindowClosed
window open, paused   Quick       blocked Blocked HealthCheckNodePaused
window open, paused   Extended    blocked Blocked HealthCheckNodePaused
window open, paused   Passive     completed Blocked MaintenanceWindowClosed
`)
	if got := healthCheckWindowMatrix(t); got != want {
		t.Fatalf("decision matrix:\n%s\nwant:\n%s", got, want)
	}
}

// healthCheckWindowMatrix is one line per case: the node's situation, the
// profile or request class, then the run's state (health checks only) and the
// decision with its reason codes.
func healthCheckWindowMatrix(t *testing.T) string {
	t.Helper()
	situations := []struct {
		name         string
		windowOpen   bool
		nodePaused   bool
		stop         decision.ReasonCode
		repairsToo   bool
		passiveToo   bool
		healthChecks bool
	}{
		{name: "no window", repairsToo: true, passiveToo: true, healthChecks: true},
		{name: "window not open", repairsToo: true, passiveToo: true, healthChecks: true},
		{name: "window open", windowOpen: true, repairsToo: true, passiveToo: true, healthChecks: true},
		{name: "node paused", nodePaused: true, stop: decision.HealthCheckNodePaused, repairsToo: true, passiveToo: true, healthChecks: true},
		// The stop reason comes from the compiled GPUNodeConfig pauses; the
		// node row can carry the pause a moment before it does.
		{name: "node paused, no stop", nodePaused: true, healthChecks: true},
		{name: "window open, paused", windowOpen: true, nodePaused: true, stop: decision.HealthCheckNodePaused, passiveToo: true, healthChecks: true},
	}
	repair := func(class decision.ActionClass) decision.Request {
		return decision.Request{
			Class: class, AcceleratorAction: types.AcceleratorActionResetDevice,
			Scope: types.AcceleratorScopePhysicalDevice, TargetDeviceID: "GPU-a",
		}
	}
	var lines []string
	for _, situation := range situations {
		for _, profile := range []HealthCheckProfile{HealthCheckQuick, HealthCheckExtended, HealthCheckPassive} {
			if !situation.healthChecks || (profile == HealthCheckPassive && !situation.passiveToo) {
				continue
			}
			mgr, st, now := newOperationManager(t)
			mgr.buildSnapshot = func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
				s := operationSnapshot(now, request)
				s.MaintenanceActive, s.ChangeFreeze = situation.windowOpen, situation.nodePaused
				return s, nil
			}
			mgr.healthCheckStopReason = func(context.Context, string) decision.ReasonCode { return situation.stop }
			run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{
				Node: "gpu-a", Profile: profile, Reason: "verify", IdempotencyKey: "matrix",
				ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
			})
			_ = st.Close()
			if err != nil {
				t.Fatalf("%s, %s: %v", situation.name, profile, err)
			}
			lines = append(lines, fmt.Sprintf("%-21s %-11s %s %s", situation.name, profile, run.State, decisionLine(run.Decision)))
		}
		if !situation.repairsToo {
			continue
		}
		for _, class := range []decision.ActionClass{decision.ActionObserve, decision.ActionSimulate, decision.ActionRemediate, decision.ActionAutonomous} {
			s := operationSnapshot(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC), repair(class))
			s.MaintenanceActive, s.ChangeFreeze = situation.windowOpen, situation.nodePaused
			lines = append(lines, fmt.Sprintf("%-21s %-11s %s", situation.name, class, decisionLine(decision.Evaluate(s))))
		}
	}
	return strings.Join(lines, "\n")
}

func decisionLine(result decision.Result) string {
	parts := []string{string(result.State)}
	for _, code := range result.ReasonCodes {
		parts = append(parts, string(code))
	}
	return strings.Join(parts, " ")
}
