// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// VERIFYING counts a heartbeat only if the controller received it after the
// incident entered VERIFYING, and a report only if the agent stamped it later
// than that by verifyDriverClockMargin. Nodes where no report can exist still
// pass on a fresh heartbeat.
func TestVerifyingCountsOnlyEvidenceFromAfterTheLastStep(t *testing.T) {
	now := time.Now()
	entered := now.Add(-3 * time.Minute)
	before := entered.Add(-30 * time.Second) // fresh, but from before the last step ended
	insideMargin := entered.Add(verifyDriverClockMargin / 2)
	after := entered.Add(verifyDriverClockMargin + 30*time.Second)
	const (
		noHeartbeat = "no agent heartbeat since the last step ended"
		noReport    = "no nvidia accelerator report since the last step ended"
		noAMDReport = "no amd accelerator report since the last step ended"
	)
	amdReport := func(at time.Time) *types.AgentAcceleratorReport {
		return &types.AgentAcceleratorReport{
			Node: "node-a", NodeUID: "node-uid-a", Vendor: types.AcceleratorVendorAMD, ObservedAt: at,
			Readiness: types.AcceleratorReadinessDegraded, TopologySafety: types.AcceleratorTopologyUnknown,
			ReadinessReasons: []string{"observation only: the amd adapter provides no runtime preflight"},
			DriverVersion:    "6.8.5", RuntimeVersion: "amd-smi 24.6.2",
			Devices: []types.AgentAcceleratorDevice{{ID: "GPU-a", Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU}},
		}
	}
	nvidiaReport := func(at time.Time) *types.AgentAcceleratorReport {
		r := readyNVIDIAResetReport(at, testNVIDIAResetProfile().ProfileDigest)
		return &r
	}
	wrongNVIDIA, wrongAMD := nvidiaReport(after), amdReport(after)
	wrongNVIDIA.NodeUID, wrongAMD.NodeUID = "other", "other"
	for _, tc := range []struct {
		name      string
		gpu       bool
		vendor    types.AcceleratorVendor
		profile   bool
		heartbeat time.Time
		report    *types.AgentAcceleratorReport
		ok        bool
		reason    string
	}{
		{name: "ready report from another node", gpu: true, vendor: types.AcceleratorVendorNVIDIA,
			heartbeat: now, report: wrongNVIDIA, reason: verifyNodeUnconfirmed},
		{name: "observation report from another node", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: now, report: wrongAMD, reason: verifyNodeUnconfirmed},
		{name: "node incident, heartbeat from before the step", heartbeat: before, reason: noHeartbeat},
		{name: "node incident, heartbeat after the step", heartbeat: now, ok: true},
		{name: "profile, report from before the step", gpu: true, vendor: types.AcceleratorVendorNVIDIA, profile: true,
			heartbeat: now, report: nvidiaReport(before), reason: noReport},
		{name: "profile, report inside the clock margin", gpu: true, vendor: types.AcceleratorVendorNVIDIA, profile: true,
			heartbeat: now, report: nvidiaReport(insideMargin), reason: noReport},
		{name: "profile, report after the margin", gpu: true, vendor: types.AcceleratorVendorNVIDIA, profile: true,
			heartbeat: now, report: nvidiaReport(after), ok: true},
		{name: "profile, report after but heartbeat from before", gpu: true, vendor: types.AcceleratorVendorNVIDIA, profile: true,
			heartbeat: before, report: nvidiaReport(after), reason: noHeartbeat},
		{name: "no profile, heartbeat after the step", gpu: true, vendor: types.AcceleratorVendorNVIDIA,
			heartbeat: now, ok: true, reason: "verified on the agent heartbeat: no nvidia accelerator runtime profile selects the node"},
		{name: "no profile, heartbeat from before the step", gpu: true, vendor: types.AcceleratorVendorNVIDIA,
			heartbeat: before, reason: noHeartbeat},
		{name: "no adapter, heartbeat after the step", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: now, ok: true, reason: "verified on the agent heartbeat: this build has no amd runtime adapter"},
		{name: "no adapter, heartbeat from before the step", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: before, reason: noHeartbeat},
		{name: "no adapter, observation report from before the step", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: now, report: amdReport(before), reason: noAMDReport},
		{name: "no adapter, observation report inside the clock margin", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: now, report: amdReport(insideMargin), reason: noAMDReport},
		{name: "no adapter, observation report after the margin", gpu: true, vendor: types.AcceleratorVendorAMD,
			heartbeat: now, report: amdReport(after), ok: true, reason: "verified against the amd observation-only accelerator report"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, ctx := sinceStepFixture(t, tc.heartbeat)
			if tc.profile {
				if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.report != nil {
				if err := st.UpsertAcceleratorReport(ctx, tc.report); err != nil {
					t.Fatal(err)
				}
			}
			inc := &types.Incident{ID: "inc-since-step", RepairNodeUID: "node-uid-a", Target: types.Target{Node: "node-a"}, Class: types.ClassECCDBE,
				State: types.StateVerifying, Vendor: tc.vendor, OpenedAt: entered, UpdatedAt: entered, StateChangedAt: entered}
			if tc.gpu {
				inc.Target.GPUUUID = "GPU-a"
			}
			ok, reason := c.verifyRuntimeEvidence(ctx, inc)
			if ok != tc.ok || !strings.HasPrefix(reason, tc.reason) || (tc.reason == "" && reason != "") {
				t.Fatalf("verifyRuntimeEvidence = %v, %q; want %v, %q", ok, reason, tc.ok, tc.reason)
			}
		})
	}
}

// With the default quiet window, evidence fresh enough to count when the
// window ends is from after the last step and after the clock margin, so an
// incident that resolved on fresh evidence before still resolves.
func TestDefaultQuietWindowOutlastsTheEvidenceBound(t *testing.T) {
	if defaultVerifyQuietWindow <= verifyEvidenceMaxAge+verifyDriverClockMargin {
		t.Fatalf("default quiet window %s is not longer than the evidence bound %s plus the clock margin %s",
			defaultVerifyQuietWindow, verifyEvidenceMaxAge, verifyDriverClockMargin)
	}
}

func sinceStepFixture(t *testing.T, heartbeat time.Time) (*Controller, *storesqlite.Store, context.Context) {
	t.Helper()
	st, err := storesqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := New(st, st, engine,
		safety.NewGate(safety.Limits{MaxConcurrentRemediations: 4, MaxConcurrentReboots: 1}),
		nil, nil, nil, &notify.Log{Logger: log}, log)
	ctx := context.Background()
	if err := st.UpsertNode(ctx, &types.Node{
		Name: "node-a", UID: "node-uid-a", AgentLastSeen: heartbeat,
		Labels: map[string]string{"accelerator": "nvidia-h100", "nvidia.com/gpu.present": "true"},
		GPUs:   []types.GPUInfo{{Index: 0, UUID: "GPU-a"}},
	}); err != nil {
		t.Fatal(err)
	}
	return c, st, ctx
}
