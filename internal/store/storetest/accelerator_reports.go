// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AcceleratorReports checks storing and reading agent accelerator reports.
func AcceleratorReports(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	t.Run("AcceleratorReportsRoundTripGetAndList", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		observedAt := time.Date(2026, time.July, 24, 12, 0, 0, 123, time.UTC)
		nvidia := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt)
		if err := s.UpsertAcceleratorReport(ctx, nvidia); err != nil {
			t.Fatalf("UpsertAcceleratorReport(nvidia): %v", err)
		}

		got, err := s.GetAcceleratorReport(ctx, nvidia.Node, nvidia.Vendor)
		if err != nil {
			t.Fatalf("GetAcceleratorReport: %v", err)
		}
		if !reflect.DeepEqual(got, nvidia) {
			t.Fatalf("GetAcceleratorReport = %#v, want %#v", got, nvidia)
		}

		amd := testAcceleratorReport("node-a", types.AcceleratorVendorAMD, observedAt.Add(time.Second))
		amd.ProfileDigest = "sha256:runtime-profile-amd-v1"
		if err := s.UpsertAcceleratorReport(ctx, amd); err != nil {
			t.Fatalf("UpsertAcceleratorReport(amd): %v", err)
		}
		otherNode := testAcceleratorReport("node-b", types.AcceleratorVendorNVIDIA, observedAt)
		if err := s.UpsertAcceleratorReport(ctx, otherNode); err != nil {
			t.Fatalf("UpsertAcceleratorReport(other node): %v", err)
		}

		nodeReports, err := s.ListAcceleratorReports(ctx, "node-a")
		if err != nil {
			t.Fatalf("ListAcceleratorReports(node): %v", err)
		}
		if len(nodeReports) != 2 || nodeReports[0].Vendor != types.AcceleratorVendorAMD || nodeReports[1].Vendor != types.AcceleratorVendorNVIDIA {
			t.Fatalf("node reports = %#v, want AMD and NVIDIA in vendor order", nodeReports)
		}
		allReports, err := s.ListAcceleratorReports(ctx, "")
		if err != nil {
			t.Fatalf("ListAcceleratorReports(all): %v", err)
		}
		if len(allReports) != 3 {
			t.Fatalf("all reports count = %d, want 3", len(allReports))
		}
		if _, err := s.GetAcceleratorReport(ctx, "missing", types.AcceleratorVendorNVIDIA); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetAcceleratorReport(missing) = %v, want ErrNotFound", err)
		}
	})

	t.Run("AcceleratorReportsRejectOutOfOrderAndAmbiguousObservations", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		observedAt := time.Date(2026, time.July, 24, 12, 0, 0, 0, time.UTC)
		current := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt)
		current.ProfileDigest = "sha256:current"
		if err := s.UpsertAcceleratorReport(ctx, current); err != nil {
			t.Fatalf("initial UpsertAcceleratorReport: %v", err)
		}

		// At-least-once transport replay of precisely the same observation is
		// harmless and must not turn a successful write into an agent retry loop.
		if err := s.UpsertAcceleratorReport(ctx, current); err != nil {
			t.Fatalf("identical timestamp replay: %v", err)
		}

		older := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt.Add(-time.Second))
		older.ProfileDigest = "sha256:old"
		if err := s.UpsertAcceleratorReport(ctx, older); !errors.Is(err, store.ErrStaleAcceleratorReport) {
			t.Fatalf("older UpsertAcceleratorReport = %v, want ErrStaleAcceleratorReport", err)
		}

		// Equal observation times do not establish an ordering. A different
		// payload is therefore rejected rather than selecting a potentially unsafe
		// readiness or capability declaration by arrival order.
		conflicting := *current
		conflicting.ProfileUID = "replacement-profile-uid"
		if err := s.UpsertAcceleratorReport(ctx, &conflicting); !errors.Is(err, store.ErrStaleAcceleratorReport) {
			t.Fatalf("conflicting same-time UpsertAcceleratorReport = %v, want ErrStaleAcceleratorReport", err)
		}

		got, err := s.GetAcceleratorReport(ctx, current.Node, current.Vendor)
		if err != nil {
			t.Fatal(err)
		}
		if got.ProfileDigest != current.ProfileDigest || !got.ObservedAt.Equal(current.ObservedAt) {
			t.Fatalf("stale reports overwrote current report: %#v", got)
		}

		newer := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt.Add(time.Second))
		newer.ProfileDigest = "sha256:new"
		if err := s.UpsertAcceleratorReport(ctx, newer); err != nil {
			t.Fatalf("newer UpsertAcceleratorReport: %v", err)
		}
		got, err = s.GetAcceleratorReport(ctx, newer.Node, newer.Vendor)
		if err != nil {
			t.Fatal(err)
		}
		if got.ProfileDigest != newer.ProfileDigest || !got.ObservedAt.Equal(newer.ObservedAt) {
			t.Fatalf("newer report was not retained: %#v", got)
		}
	})

	t.Run("AcceleratorReportsValidateBeforePersisting", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		if err := s.UpsertAcceleratorReport(ctx, nil); err == nil {
			t.Fatal("nil accelerator report was accepted")
		}

		invalid := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, time.Now())
		invalid.Readiness = types.AcceleratorReadinessNotReady
		invalid.ReadinessReasons = nil
		if err := s.UpsertAcceleratorReport(ctx, invalid); err == nil {
			t.Fatal("invalid accelerator report was accepted")
		}
		if _, err := s.GetAcceleratorReport(ctx, invalid.Node, invalid.Vendor); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("invalid report persisted: %v", err)
		}
	})

	// A report an older agent stored with a probe's text in its reasons reads
	// back with the reasons current agents write.
	t.Run("AcceleratorReportReadsNormalizeStoredReasons", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		const marker = "dependency-marker-7f3a"
		report := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, time.Date(2026, time.July, 24, 12, 0, 0, 0, time.UTC))
		report.Readiness = types.AcceleratorReadinessDegraded
		report.ReadinessReasons = []string{types.ReasonPrefixDCGMVersionProbe + "no host engine " + marker}
		if err := s.UpsertAcceleratorReport(ctx, report); err != nil {
			t.Fatalf("UpsertAcceleratorReport: %v", err)
		}
		got, err := s.GetAcceleratorReport(ctx, report.Node, report.Vendor)
		if err != nil {
			t.Fatalf("GetAcceleratorReport: %v", err)
		}
		listed, err := s.ListAcceleratorReports(ctx, report.Node)
		if err != nil || len(listed) != 1 {
			t.Fatalf("ListAcceleratorReports = %v, %v", listed, err)
		}
		for _, read := range []*types.AgentAcceleratorReport{got, listed[0]} {
			if !reflect.DeepEqual(read.ReadinessReasons, []string{types.ReasonDCGMVersionProbeFailed}) {
				t.Fatalf("reasons = %q, want %q", read.ReadinessReasons, types.ReasonDCGMVersionProbeFailed)
			}
		}
	})

	t.Run("AcceleratorReportsDeleteOnlyTheReportRead", func(t *testing.T) {
		s := open(t)
		ctx := context.Background()
		observedAt := time.Date(2026, time.July, 24, 12, 0, 0, 0, time.UTC)
		gone := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt)
		live := testAcceleratorReport("node-b", types.AcceleratorVendorNVIDIA, observedAt)
		for _, r := range []*types.AgentAcceleratorReport{gone, live} {
			if err := s.UpsertAcceleratorReport(ctx, r); err != nil {
				t.Fatalf("UpsertAcceleratorReport(%s): %v", r.Node, err)
			}
		}

		// Another machine's UID, or a later observation, is not the report
		// read: it stays.
		otherUID := *gone
		otherUID.NodeUID = "node-uid-replacement"
		earlier := *gone
		earlier.ObservedAt = observedAt.Add(-time.Second)
		for _, r := range []*types.AgentAcceleratorReport{&otherUID, &earlier} {
			if deleted, err := s.DeleteAcceleratorReport(ctx, r); err != nil || deleted {
				t.Fatalf("DeleteAcceleratorReport(%+v) = %v, %v; want nothing deleted", r, deleted, err)
			}
		}
		if _, err := s.GetAcceleratorReport(ctx, gone.Node, gone.Vendor); err != nil {
			t.Fatalf("report deleted by a stale read: %v", err)
		}

		if deleted, err := s.DeleteAcceleratorReport(ctx, gone); err != nil || !deleted {
			t.Fatalf("DeleteAcceleratorReport = %v, %v; want deleted", deleted, err)
		}
		if _, err := s.GetAcceleratorReport(ctx, gone.Node, gone.Vendor); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetAcceleratorReport after delete = %v, want ErrNotFound", err)
		}
		if _, err := s.GetAcceleratorReport(ctx, live.Node, live.Vendor); err != nil {
			t.Fatalf("another node's report: %v", err)
		}

		// A node that comes back reports again, also with an older clock.
		back := testAcceleratorReport("node-a", types.AcceleratorVendorNVIDIA, observedAt.Add(-time.Hour))
		if err := s.UpsertAcceleratorReport(ctx, back); err != nil {
			t.Fatalf("UpsertAcceleratorReport after delete: %v", err)
		}
		got, err := s.GetAcceleratorReport(ctx, back.Node, back.Vendor)
		if err != nil || !got.ObservedAt.Equal(back.ObservedAt) {
			t.Fatalf("report after coming back = %+v, %v", got, err)
		}
	})
}

func testAcceleratorReport(node string, vendor types.AcceleratorVendor, observedAt time.Time) *types.AgentAcceleratorReport {
	return &types.AgentAcceleratorReport{
		Node:           node,
		NodeUID:        "node-uid-" + node,
		BootID:         "boot-" + node,
		Vendor:         vendor,
		ObservedAt:     observedAt.UTC(),
		DriverVersion:  "550.54.15",
		RuntimeVersion: "gpu-operator-24.9.2",
		TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned,
		Capabilities: []types.AgentAcceleratorCapability{
			{Action: types.AcceleratorActionVerifyHealth, Scopes: []types.AcceleratorTargetScope{
				types.AcceleratorScopeNode, types.AcceleratorScopePhysicalDevice,
			}},
			{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{
				types.AcceleratorScopePhysicalDevice,
			}},
		},
		Readiness:         types.AcceleratorReadinessReady,
		ProfileDigest:     "sha256:runtime-profile-v1",
		ProfileUID:        "runtime-profile-uid",
		ProfileGeneration: 1,
		Devices: []types.AgentAcceleratorDevice{
			{
				ID:         "GPU-0001",
				Kind:       types.AcceleratorDevicePhysical,
				Family:     types.AcceleratorFamilyGPU,
				Model:      "NVIDIA H100",
				Attributes: map[string]string{"pci_bus_id": "0000:01:00.0"},
			},
		},
	}
}
