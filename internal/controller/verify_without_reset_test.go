// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const noPCIResetReason = types.ReasonPrefixResetUnavailable +
	"GPU 0 cannot be reset: the kernel exposes no PCI reset for device 0000:00:1e.0"

// resetlessReport is the report of a node that offers no reset for its GPU,
// because the guest has no PCI reset for the device, whose driver answered at
// probed.
func resetlessReport(observedAt, probed time.Time) *types.AgentAcceleratorReport {
	report := readyNVIDIAResetReport(observedAt, "digest")
	report.Readiness = types.AcceleratorReadinessDegraded
	report.ReadinessReasons = []string{noPCIResetReason}
	report.Capabilities = nil
	report.Devices[0].DriverHealthyAt = &probed
	return &report
}

// withoutDCGMClient makes the report that of an agent with no dcgmi in its
// container: DCGM is not available to it, and it attests no runtime version.
func withoutDCGMClient(r *types.AgentAcceleratorReport) {
	r.ReadinessReasons = append(r.ReadinessReasons, types.ReasonDCGMNotAvailable)
	r.RuntimeVersion = ""
}

func TestVerifiedWithoutReset(t *testing.T) {
	entered := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	now := entered.Add(4 * time.Minute)
	inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, StateChangedAt: entered}
	at := func(d time.Duration) *time.Time { t := entered.Add(d); return &t }
	for _, tc := range []struct {
		name   string
		change func(*types.AgentAcceleratorReport)
		depth  string
	}{
		{"only the reset is unavailable", func(*types.AgentAcceleratorReport) {}, verifiedWithoutResetDepth},
		{"and the agent has no DCGM client", withoutDCGMClient, verifiedWithoutResetNoClientDepth},
		{"and DCGM does not answer", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, types.ReasonPrefixDCGMVersionProbe+"no host engine")
		}, verifiedWithoutResetDCGMDepth},
		{"and the agent's DCGM client did not start", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, types.ReasonDCGMDiscoveryClientNotStarted)
		}, verifiedWithoutResetNotStartedDepth},
		{"and DCGM discovery fails", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, types.ReasonPrefixDCGMDiscoveryProbe+"timed out")
		}, verifiedWithoutResetDCGMDepth},
		// An agent older than v1.0.0-rc.2 says so when it has no client.
		{"and the DCGM version probe found no dcgmi", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons,
				types.ReasonPrefixDCGMVersionProbe+"dcgmi --version: fork/exec /usr/bin/dcgmi: no such file or directory")
		}, verifiedWithoutResetDCGMDepth},
		{"and DCGM attestation is unavailable", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, types.ReasonDCGMAttestationUnavailable)
		}, verifiedWithoutResetDCGMDepth},
		{"no DCGM client, reset not named", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = []string{types.ReasonDCGMNotAvailable}
		}, ""},
		{"another reason", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = append(r.ReadinessReasons, "DCGM discovery found 1 GPUs, nvidia-smi inventory found 2")
		}, ""},
		{"a reason worded otherwise", func(r *types.AgentAcceleratorReport) {
			r.ReadinessReasons = []string{"physical device reset unavailable: no PCI reset"}
		}, ""},
		{"not ready", func(r *types.AgentAcceleratorReport) { r.Readiness = types.AcceleratorReadinessNotReady }, ""},
		{"partitioned topology", func(r *types.AgentAcceleratorReport) {
			r.TopologySafety = types.AcceleratorTopologyPartitioned
		}, ""},
		{"unknown topology", func(r *types.AgentAcceleratorReport) { r.TopologySafety = types.AcceleratorTopologyUnknown }, ""},
		{"target GPU missing", func(r *types.AgentAcceleratorReport) { r.Devices[0].ID = "GPU-other" }, ""},
		{"target is not a physical GPU", func(r *types.AgentAcceleratorReport) {
			r.Devices[0].Kind = types.AcceleratorDevicePartition
		}, ""},
		{"no driver probe", func(r *types.AgentAcceleratorReport) { r.Devices[0].DriverHealthyAt = nil }, ""},
		{"driver probe before VERIFYING", func(r *types.AgentAcceleratorReport) { r.Devices[0].DriverHealthyAt = at(-time.Minute) }, ""},
		{"driver probe within the clock margin", func(r *types.AgentAcceleratorReport) {
			r.Devices[0].DriverHealthyAt = at(verifyDriverClockMargin)
		}, ""},
		{"driver probe in the future", func(r *types.AgentAcceleratorReport) { r.Devices[0].DriverHealthyAt = at(5 * time.Minute) }, ""},
		{"driver probe too old", func(r *types.AgentAcceleratorReport) {
			r.Devices[0].DriverHealthyAt = at(2 * time.Minute)
			late := entered.Add(2*time.Minute + verifyEvidenceMaxAge + time.Second)
			r.ObservedAt = late
		}, "late"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := resetlessReport(now, entered.Add(2*time.Minute))
			tc.change(report)
			when := now
			want := tc.depth
			if want == "late" {
				when, want = entered.Add(2*time.Minute+verifyEvidenceMaxAge+time.Second), ""
			}
			depth, ok := verifiedWithoutReset(report, inc, when)
			if ok != (want != "") || depth != want {
				t.Fatalf("verifiedWithoutReset = %q %v, want %q", depth, ok, want)
			}
			if want != "" {
				return
			}
			// The agent having no DCGM client changes the note, not what is
			// refused.
			report = resetlessReport(now, entered.Add(2*time.Minute))
			withoutDCGMClient(report)
			tc.change(report)
			if depth, ok := verifiedWithoutReset(report, inc, when); ok {
				t.Fatalf("without a DCGM client, verifiedWithoutReset = %q %v, want a refusal", depth, ok)
			}
		})
	}
}

// A repair on a node whose GPUs cannot be reset resolves on a driver probe
// after the step, and the resolution says how deep it looked.
func TestRepairOnANodeWithoutGPUResetResolves(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, nil, &notify.Log{Logger: log}, log)
	c.SetTimings(time.Millisecond, time.Hour)
	ctx := context.Background()
	now := time.Now()
	if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		id, depth string
		reasons   []string
		probed    time.Duration
		state     types.IncidentState
	}{
		{"inc-reset", verifiedWithoutResetDepth, []string{noPCIResetReason}, -10 * time.Second, types.StateResolved},
		{"inc-no-client", verifiedWithoutResetNoClientDepth, []string{noPCIResetReason, types.ReasonDCGMNotAvailable}, -10 * time.Second, types.StateResolved},
		{"inc-client-start-version", verifiedWithoutResetNotStartedDepth, []string{noPCIResetReason, types.ReasonDCGMVersionClientNotStarted}, -10 * time.Second, types.StateResolved},
		{"inc-client-start-discovery", verifiedWithoutResetNotStartedDepth, []string{noPCIResetReason, types.ReasonDCGMDiscoveryClientNotStarted}, -10 * time.Second, types.StateResolved},
		{"inc-dcgm", verifiedWithoutResetDCGMDepth, []string{noPCIResetReason, types.ReasonPrefixDCGMVersionProbe + "no host engine"}, -10 * time.Second, types.StateResolved},
		{"inc-attestation", verifiedWithoutResetDCGMDepth, []string{noPCIResetReason, types.ReasonDCGMAttestationUnavailable}, -10 * time.Second, types.StateResolved},
		{"inc-before", "", []string{noPCIResetReason}, -3 * time.Minute, types.StateVerifying},
	} {
		t.Run(tc.id, func(t *testing.T) {
			report := resetlessReport(now.UTC().Add(time.Duration(i)*time.Millisecond), now.Add(tc.probed))
			report.ReadinessReasons = tc.reasons
			if len(tc.reasons) > 1 {
				// DCGM attested no runtime version.
				report.RuntimeVersion = ""
			}
			if err := st.UpsertAcceleratorReport(ctx, report); err != nil {
				t.Fatal(err)
			}
			entered := now.Add(-2 * time.Minute)
			inc := &types.Incident{
				ID: tc.id, Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Class: types.ClassECCContained,
				State: types.StateVerifying, OpenedAt: entered, UpdatedAt: entered, StateChangedAt: entered,
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, inc); err != nil {
				t.Fatal(err)
			}
			got, _ := st.GetIncident(ctx, inc.ID)
			if got.State != tc.state {
				t.Fatalf("state = %s, want %s", got.State, tc.state)
			}
			if tc.depth == "" {
				return
			}
			trail, _ := st.AuditTrail(ctx, inc.ID)
			last := trail[len(trail)-1]
			if last.Action != "resolve" || !strings.HasSuffix(last.Result, "; "+tc.depth) || last.Params["verification_depth"] != tc.depth {
				t.Fatalf("resolve audit = %s %q %v, want the depth %q in the result and as verification_depth", last.Action, last.Result, last.Params, tc.depth)
			}
		})
	}
}

// The quiet window holds on this path as on every other: a driver probe after
// the step does not resolve the incident before the quiet window has passed.
func TestRepairOnANodeWithoutGPUResetWaitsTheQuietWindow(t *testing.T) {
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := New(st, st, engine, safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, nil, &notify.Log{Logger: log}, log)
	c.SetTimings(10*time.Minute, time.Hour)
	ctx := context.Background()
	now := time.Now()
	if err := st.UpsertNode(ctx, &types.Node{Name: "node-a", UID: "node-uid-a", AgentLastSeen: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertAcceleratorReport(ctx, resetlessReport(now.UTC(), now.Add(-10*time.Second))); err != nil {
		t.Fatal(err)
	}
	// The same report resolves the incident whose quiet window has passed,
	// so only the window holds the other one.
	for _, tc := range []struct {
		id    string
		ago   time.Duration
		state types.IncidentState
	}{
		{"inc-quiet-over", 11 * time.Minute, types.StateResolved},
		{"inc-quiet", 2 * time.Minute, types.StateVerifying},
	} {
		entered := now.Add(-tc.ago)
		inc := &types.Incident{
			ID: tc.id, Target: types.Target{Node: "node-a", GPUUUID: "GPU-a"}, Class: types.ClassECCContained,
			State: types.StateVerifying, OpenedAt: entered, UpdatedAt: entered, StateChangedAt: entered,
		}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := c.advance(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetIncident(ctx, inc.ID); got.State != tc.state {
			t.Fatalf("%s: state = %s, want %s", tc.id, got.State, tc.state)
		}
		trail, _ := st.AuditTrail(ctx, inc.ID)
		for _, e := range trail {
			if e.Action == verifyWaitAction {
				t.Fatalf("%s: verification waited for evidence (%q), want it held by the quiet window alone", tc.id, e.Result)
			}
		}
	}
}
