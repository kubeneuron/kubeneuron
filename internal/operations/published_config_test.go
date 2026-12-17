// SPDX-License-Identifier: Apache-2.0

package operations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A request a maintenance window holds, decided while the controller has not
// yet loaded the configuration the operator published, says so instead of
// naming the window: a window just published still reads as closed, and one
// just removed still reads as open. The published configuration is read only
// for such a request. When it is the loaded one, or cannot be read, the
// window's own reason stays; a failed read goes to the log with its error.
func TestWindowHoldReportsAPublishedConfigurationNotYetLoaded(t *testing.T) {
	readErr := errors.New("configmaps is forbidden")
	type read struct {
		notLoaded bool
		err       error
	}
	cases := []struct {
		name       string
		windowOpen bool
		paused     bool
		profile    HealthCheckProfile // "" asks for the node's readiness
		read       read
		wantReads  int
		want       string
	}{
		{name: "window just published, Extended", profile: HealthCheckExtended, read: read{notLoaded: true}, wantReads: 1,
			want: "blocked Blocked " + string(decision.ReasonConfigurationNotLoaded)},
		{name: "window just removed, Passive", windowOpen: true, profile: HealthCheckPassive, read: read{notLoaded: true}, wantReads: 1,
			want: "completed Blocked " + string(decision.ReasonConfigurationNotLoaded)},
		{name: "window just removed, readiness", windowOpen: true, read: read{notLoaded: true}, wantReads: 1,
			want: "Blocked " + string(decision.ReasonConfigurationNotLoaded)},
		{name: "loaded, Extended", profile: HealthCheckExtended, wantReads: 1, want: "blocked Blocked MaintenanceWindowClosed"},
		{name: "loaded, readiness", windowOpen: true, wantReads: 1, want: "Blocked MaintenanceWindowOpen"},
		{name: "read fails, Extended", profile: HealthCheckExtended, read: read{err: readErr}, wantReads: 1,
			want: "blocked Blocked MaintenanceWindowClosed"},
		{name: "read fails, readiness", windowOpen: true, read: read{err: readErr}, wantReads: 1, want: "Blocked MaintenanceWindowOpen"},
		// No window holds these: nothing is read and nothing changes.
		{name: "no window, Quick", profile: HealthCheckQuick, read: read{notLoaded: true}, want: "queued Eligible"},
		{name: "window open, Extended", windowOpen: true, profile: HealthCheckExtended, read: read{notLoaded: true}, want: "queued Eligible"},
		{name: "no window, readiness", read: read{notLoaded: true}, want: "Eligible"},
		{name: "paused in a window, readiness", windowOpen: true, paused: true, read: read{notLoaded: true}, want: "Blocked NodePaused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, st, now := newOperationManager(t)
			defer func() { _ = st.Close() }()
			var logs bytes.Buffer
			mgr.log = slog.New(slog.NewTextHandler(&logs, nil))
			mgr.buildSnapshot = func(_ context.Context, _ string, request decision.Request) (decision.Snapshot, error) {
				s := operationSnapshot(now, request)
				s.MaintenanceActive, s.ChangeFreeze = tc.windowOpen, tc.paused
				return s, nil
			}
			reads := 0
			mgr.publishedConfigNotLoaded = func(context.Context) (bool, error) {
				reads++
				return tc.read.notLoaded, tc.read.err
			}
			var got string
			if tc.profile == "" {
				readiness, err := mgr.NodeReadiness(t.Context(), "gpu-a")
				if err != nil {
					t.Fatal(err)
				}
				got = decisionLine(readiness.Decision)
				// The snapshot carries the flag only where it was read.
				if want := tc.wantReads > 0 && tc.read.notLoaded; readiness.Snapshot.PublishedConfigNotLoaded != want {
					t.Errorf("snapshot published_config_not_loaded = %v", readiness.Snapshot.PublishedConfigNotLoaded)
				}
			} else {
				run, _, err := mgr.CreateHealthCheck(t.Context(), "alice", HealthCheckRequest{
					Node: "gpu-a", Profile: tc.profile, Reason: "verify", IdempotencyKey: "published",
					ElevatedAuthorizationGranted: true, DisruptionBudgetApproved: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				got = fmt.Sprintf("%s %s", run.State, decisionLine(run.Decision))
			}
			if got != tc.want || reads != tc.wantReads {
				t.Errorf("= %q after %d reads, want %q after %d", got, reads, tc.want, tc.wantReads)
			}
			logged := strings.Contains(logs.String(), "cannot compare the published configuration")
			if logged != (tc.read.err != nil && tc.wantReads > 0) ||
				logged && !strings.Contains(logs.String(), readErr.Error()) {
				t.Errorf("log = %q", logs.String())
			}
		})
	}
}

// A fleet readiness page reads the published configuration once, however
// many of its nodes a window holds.
func TestFleetReadinessPageReadsThePublishedConfigurationOnce(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	names := []string{"gpu-a", "gpu-b", "gpu-c"}
	mgr.listNodes = func(context.Context) ([]*types.Node, error) {
		nodes := make([]*types.Node, 0, len(names))
		for _, name := range names {
			nodes = append(nodes, &types.Node{Name: name})
		}
		return nodes, nil
	}
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(now, request)
		s.Node.Name, s.MaintenanceActive = node, true
		return s, nil
	}
	reads := 0
	mgr.publishedConfigNotLoaded = func(context.Context) (bool, error) {
		reads++
		return true, nil
	}
	page, _, err := mgr.FleetReadinessPage(t.Context(), ReadinessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != len(names) || reads != 1 {
		t.Fatalf("%d nodes after %d reads", len(page), reads)
	}
	for _, item := range page {
		if got := decisionLine(item.Decision); got != "Blocked "+string(decision.ReasonConfigurationNotLoaded) {
			t.Errorf("%s = %s", item.Node, got)
		}
	}
}

// An autonomy bake pass reads the published configuration once, however many
// of its measured nodes a window holds.
func TestAutonomyBakePassReadsThePublishedConfigurationOnce(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(now, request)
		s.Node.Name, s.MaintenanceActive = node, true
		return s, nil
	}
	reads := 0
	mgr.publishedConfigNotLoaded = func(context.Context) (bool, error) {
		reads++
		return true, nil
	}
	plan := &GPUAutonomyPlan{ID: "p", AllowedActions: []types.AcceleratorAction{types.AcceleratorActionResetDevice}}
	rollout := &AutonomyRollout{ExecutionMode: "hardware-qualified"}
	for _, node := range []string{"gpu-a", "gpu-b", "gpu-c"} {
		id := "effect-" + node
		err := st.CreateOperationalResource(t.Context(), &types.OperationalResource{
			Kind: types.ResourceAutonomyEffect, ID: id, State: "completed",
			Payload: []byte(`{"id":"` + id + `","state":"completed"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		rollout.BakeEffectIDs = append(rollout.BakeEffectIDs, id)
		rollout.Observations = append(rollout.Observations, AutonomyObservation{Node: node, EffectID: id})
	}
	measurements, failures, err := mgr.measureAutonomyBake(t.Context(), plan, rollout)
	if err != nil {
		t.Fatal(err)
	}
	if len(measurements) != 3 || failures != 3 || reads != 1 {
		t.Fatalf("%d measurements, %d failures after %d reads", len(measurements), failures, reads)
	}
	for _, measurement := range measurements {
		if got := decisionLine(measurement.Decision); got != "Blocked "+string(decision.ReasonConfigurationNotLoaded) {
			t.Errorf("%s = %s", measurement.Node, got)
		}
	}
}

// The first target a maintenance window holds stops an admission pass: it
// is not permitted, so the pass records it and captures no further target.
// The published configuration is read once, for that target.
func TestAutonomyAdmissionStopsAtTheFirstHeldTargetAfterOneRead(t *testing.T) {
	mgr, st, now := newOperationManager(t)
	defer func() { _ = st.Close() }()
	mgr.buildSnapshot = func(_ context.Context, node string, request decision.Request) (decision.Snapshot, error) {
		s := operationSnapshot(now, request)
		s.Node.Name, s.MaintenanceActive = node, true
		return s, nil
	}
	reads := 0
	mgr.publishedConfigNotLoaded = func(context.Context) (bool, error) {
		reads++
		return true, nil
	}
	seedAutonomyReason(t, mgr, "creator", AutonomyRollout{State: AutonomyCanary})
	plan, err := mgr.getAutonomyPlan(t.Context(), "p")
	if err != nil {
		t.Fatal(err)
	}
	plan.TargetDeviceID = "GPU-a"
	if _, err := mgr.admitAutonomyTargets(t.Context(), plan, []string{"gpu-a", "gpu-b", "gpu-c"}); err == nil ||
		!strings.HasPrefix(err.Error(), "autonomy node gpu-a is Blocked: "+string(decision.ReasonConfigurationNotLoaded)) {
		t.Fatalf("admission error = %v", err)
	}
	rollout, err := mgr.getAutonomyRollout(t.Context(), mgr.resources, "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(rollout.Observations) != 1 || reads != 1 {
		t.Fatalf("%d observations after %d reads", len(rollout.Observations), reads)
	}
	if got := decisionLine(rollout.Observations[0].Decision); rollout.Observations[0].Node != "gpu-a" ||
		got != "Blocked "+string(decision.ReasonConfigurationNotLoaded) {
		t.Errorf("%s = %s", rollout.Observations[0].Node, got)
	}
}
