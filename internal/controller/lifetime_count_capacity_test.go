// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Nodes whose GPUs have only a lifetime count of double-bit errors are not
// unhealthy: they do not trip the breaker of an Automatic policy, and the
// broken node of the pool is still repaired without a person.
func TestLifetimeCountsDoNotTripTheBreaker(t *testing.T) {
	c, st, notifier := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	for i := 2; i <= 4; i++ {
		openIncidentOf(t, st, "history-"+nodeName(i), types.ClassECCDBEHistory, nodeName(i))
	}
	if inc := step(t, c, st, openOn(t, c, "n1"), 200); inc.State != types.StateResolved || len(notifier.approvals) != 0 {
		t.Fatalf("state=%s approvals=%v, want the fault repaired beside the lifetime counts", inc.State, notifier.approvals)
	}
}

// Beside a lifetime count the faults still count: the breaker trips on the
// two nodes with a fault, and its reason counts only those.
func TestBreakerCountsTheFaultsBesideALifetimeCount(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 3)
	first := openOn(t, c, "n1")
	setNodePaused(t, st, "n1", true) // keeps the first incident open
	step(t, c, st, first, 10)
	openIncidentOf(t, st, "history-n3", types.ClassECCDBEHistory, "n3")
	id := openOn(t, c, "n2")
	const want = "circuit breaker: 2 of 3 nodes in the pool are unhealthy, above 50%"
	if inc := step(t, c, st, id, 50); inc.State != types.StateAwaitingApproval || !strings.Contains(parkReason(t, st, id), want) {
		t.Fatalf("state=%s park=%q, want %q", inc.State, parkReason(t, st, id), want)
	}
}

// A lifetime count is no degraded GPU: the gauge and the counters leave its
// incident out, and a fault on the same GPU counts as before.
func TestLifetimeCountIsNoDegradedCapacity(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := New(st, st, nil, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 2}), nil, nil, nil, &notify.Log{Logger: log}, log)
	ctx := context.Background()

	opened := time.Now().Add(-time.Hour)
	gpu := types.Target{Node: "n1", GPUUUID: "GPU-1"}
	devices := []types.IncidentAccelerator{{Resource: "nvidia.com/gpu", Unit: types.DeviceUnitGPU, Count: 1}}
	history := &types.Incident{ID: "history", Class: types.ClassECCDBEHistory, Target: gpu, State: types.StateObserving,
		OpenedAt: opened, UpdatedAt: opened, StateChangedAt: opened, Accelerators: devices}
	fault := &types.Incident{ID: "fault", Class: types.ClassECCDBE, Target: gpu, State: types.StateAwaitingApproval,
		OpenedAt: opened, UpdatedAt: opened, StateChangedAt: opened, Accelerators: devices}
	for _, inc := range []*types.Incident{history, fault} {
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	degraded, err := c.DegradedGPUs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[metrics.DegradedKey]int{{Class: string(types.ClassECCDBE), Owner: "automation"}: 1}; !reflect.DeepEqual(degraded, want) {
		t.Fatalf("degraded gauge %v, want %v", degraded, want)
	}

	gpuSeconds := func(class types.ProblemClass) float64 {
		return testutil.ToFloat64(metrics.DegradedGPUSeconds.WithLabelValues(string(class), "resolved"))
	}
	deviceSeconds := func(class types.ProblemClass) float64 {
		return testutil.ToFloat64(metrics.DegradedAcceleratorSeconds.WithLabelValues(string(class), "resolved", "nvidia.com/gpu"))
	}
	historyGPU, historyDevice := gpuSeconds(types.ClassECCDBEHistory), deviceSeconds(types.ClassECCDBEHistory)
	faultGPU, faultDevice := gpuSeconds(types.ClassECCDBE), deviceSeconds(types.ClassECCDBE)
	c.recordRecoveryOutcome(ctx, history, types.StateResolved)
	c.recordRecoveryOutcome(ctx, fault, types.StateResolved)
	if got, gotDevice := gpuSeconds(types.ClassECCDBEHistory)-historyGPU, deviceSeconds(types.ClassECCDBEHistory)-historyDevice; got != 0 || gotDevice != 0 {
		t.Fatalf("the lifetime count charged %v GPU-seconds and %v device-seconds", got, gotDevice)
	}
	for name, got := range map[string]float64{
		"GPU-seconds":    gpuSeconds(types.ClassECCDBE) - faultGPU,
		"device-seconds": deviceSeconds(types.ClassECCDBE) - faultDevice,
	} {
		if math.Abs(got-3600) > 60 {
			t.Errorf("the fault on the same GPU charged %v %s, want about 3600", got, name)
		}
	}
}

// The report reads the same with ecc-dbe-history incidents as without them:
// no GPU-hours, no cost, none among the open incidents, live or dry-run.
func TestReportLeavesOutLifetimeCounts(t *testing.T) {
	to := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	from := to.Add(-24 * time.Hour)
	gpu := func(inc *types.Incident) *types.Incident {
		return withDevices(inc, "nvidia.com/gpu", types.DeviceUnitGPU, 1)
	}
	fault := gpu(incident("fault", types.ClassECCDBE, "gpu-1", "GPU-1", types.StateResolved, at(to, -10), at(to, -9)))
	open := gpu(incident("history", types.ClassECCDBEHistory, "gpu-1", "GPU-1", types.StateObserving, at(to, -2000), at(to, -1)))
	closed := gpu(incident("history-closed", types.ClassECCDBEHistory, "gpu-1", "GPU-2", types.StateResolved, at(to, -30), at(to, -5)))
	dry := gpu(incident("history-dry", types.ClassECCDBEHistory, "gpu-1", "GPU-3", types.StateObserving, at(to, -20), at(to, -1)))
	dry.DryRun = true
	inv := reportInventory{
		gpusPerNode: map[string]int{"gpu-1": 8},
		rates:       &config.CostRates{Currency: "USD", PerDeviceHour: map[string]float64{"nvidia.com/gpu": 4}},
	}
	remediated := map[string]bool{"fault": true}

	without := aggregateRecoveryOf([]*types.Incident{fault}, inv, remediated, from, to, 4*time.Hour)
	if without.Incidents != 1 || without.DegradedGPUHours != 1 || without.Recovered != 1 {
		t.Fatalf("report of the fault alone %+v", without)
	}
	with := aggregateRecoveryOf([]*types.Incident{fault, open, closed, dry}, inv, remediated, from, to, 4*time.Hour)
	if !reflect.DeepEqual(with, without) {
		t.Fatalf("report with the lifetime counts:\n%+v\nwithout them:\n%+v", with, without)
	}
}
