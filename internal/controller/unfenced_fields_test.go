// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// passWrites are the two writers that put a pass's copy of an incident on top
// of a fresh row.
var passWrites = map[string]func(context.Context, *Controller, *types.Incident) error{
	"transition": func(ctx context.Context, c *Controller, inc *types.Incident) error {
		return c.transition(ctx, inc, types.StateObserving, "system", "observe", "", nil)
	},
	"park": func(ctx context.Context, c *Controller, inc *types.Incident) error {
		step := &playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
		return c.parkForApproval(ctx, inc, step, "step requires human approval")
	},
}

// TestPassKeepsWhatASignalStored ingests a signal between a pass's read of an
// incident and the pass's write. What the signal stored has to be in the row
// afterwards, and in the copy that the pass goes on with.
func TestPassKeepsWhatASignalStored(t *testing.T) {
	named := map[string]string{"vendor": string(types.AcceleratorVendorAMD)}
	unattributed := signal(types.ClassFellOffBus, "n1", "")
	unattributed.Target.PCIAddr = "0000:3b:00.0"
	unattributed.Target.GPUIndex = -1
	identified := unattributed
	identified.Target.GPUUUID, identified.Target.GPUIndex = "GPU-1", 3
	vendor := signal(types.ClassECCDBE, "n1", "GPU-1")
	vendor.Evidence = named

	for name, tc := range map[string]struct {
		first, second types.Signal
		check         func(*types.Incident) bool
	}{
		"vendor": {
			first: signal(types.ClassECCDBE, "n1", "GPU-1"), second: vendor,
			check: func(inc *types.Incident) bool { return inc.Vendor == types.AcceleratorVendorAMD },
		},
		"signal count": {
			first: signal(types.ClassECCDBE, "n1", "GPU-1"), second: signal(types.ClassECCDBE, "n1", "GPU-1"),
			check: func(inc *types.Incident) bool { return inc.SignalSeen == 2 },
		},
		"device": {
			first: unattributed, second: identified,
			check: func(inc *types.Incident) bool {
				return inc.Target.GPUUUID == "GPU-1" && inc.Target.GPUIndex == 3
			},
		},
	} {
		for writer, write := range passWrites {
			t.Run(name+"/"+writer, func(t *testing.T) {
				c, st := newIngestTestController(t)
				ctx := context.Background()
				if err := c.ingest(ctx, tc.first); err != nil {
					t.Fatal(err)
				}
				incidents, err := st.ListIncidents(ctx, store.IncidentFilter{})
				if err != nil || len(incidents) != 1 {
					t.Fatalf("incidents = %+v, %v", incidents, err)
				}
				if err := c.transition(ctx, incidents[0], types.StateEvaluating, "system", "evaluate", "", nil); err != nil {
					t.Fatal(err)
				}
				pass := *incidents[0]
				if tc.check(&pass) {
					t.Fatal("the incident has the value before the second signal; this test checks nothing")
				}
				if err := c.ingest(ctx, tc.second); err != nil {
					t.Fatal(err)
				}
				if err := write(ctx, c, &pass); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetIncident(ctx, pass.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !tc.check(got) {
					t.Errorf("the stored incident lost what the signal stored: %+v", got)
				}
				if !tc.check(&pass) {
					t.Errorf("the pass goes on without what the signal stored: %+v", pass)
				}
			})
		}
	}
}

// TestEveryIncidentFieldHasAnOwner names, for every field of an incident, who
// changes it once the incident is open. A field that another writer changes
// without moving StateChangedAt has to be taken from the fresh row; every
// other field is the pass's own or never changes, and stays as the pass has
// it. A new field fails here until it has an owner.
func TestEveryIncidentFieldHasAnOwner(t *testing.T) {
	const (
		unfenced = "another writer changes it, without moving StateChangedAt"
		fenced   = "changes only together with StateChangedAt, or in the pass's own write"
		fixed    = "does not change once the incident is open"
		apart    = "has a store method of its own; UpdateIncident does not write it"
		stamped  = "is set by every writer to the time of its own write"
		view     = "is computed for readers and never written to the incident row"
	)
	owners := map[string]string{
		"ID": fixed, "Class": fixed, "DryRun": fixed, "OpenedAt": fixed,
		"RepairNodeUID": fixed, "Accelerators": fixed,

		"State": fenced, "Playbook": fenced, "StepIndex": fenced, "Attempt": fenced,
		"RemediationSlotHeld": fenced, "ApprovalEpoch": fenced, "UpdatedAt": stamped,
		"StateChangedAt": fenced, "ResolvedAt": fenced,

		"ApprovalNotified": apart, "DeletedNodeGPUs": apart,
		"StepMode": view, "RecoveryNotChecked": view,

		"Target": unfenced, "SignalSeen": unfenced, "LastSignalAt": unfenced,
		"Vendor": unfenced, "CloudIdentity": unfenced, "Successor": unfenced,
		"RemoveFirst": unfenced, "Version": unfenced,
	}
	epoch := time.Unix(1, 0)
	zero := 0
	fresh := types.Incident{
		ID: "fresh", Target: types.Target{Node: "n1", GPUUUID: "GPU-1", GPUIndex: 3, PCIAddr: "0000:3b:00.0"},
		Class: types.ClassECCDBE, State: types.StateEvaluating, Playbook: "fresh", StepIndex: 1, Attempt: 1, DryRun: true,
		SignalSeen: 2, Vendor: types.AcceleratorVendorAMD, RemediationSlotHeld: true, ApprovalEpoch: 1,
		OpenedAt: epoch, UpdatedAt: epoch, StateChangedAt: epoch, LastSignalAt: epoch, ResolvedAt: &epoch,
		Version: 4, RepairNodeUID: "fresh", ApprovalNotified: types.ApprovalNotification{Epoch: 1},
		CloudIdentity: &cloud.NodeIdentity{}, Successor: &types.SuccessorRecord{}, RemoveFirst: &types.RemoveFirstRecord{},
		Accelerators: []types.IncidentAccelerator{{}}, DeletedNodeGPUs: &zero,
		StepMode: types.StepDryRun, RecoveryNotChecked: true,
	}
	var pass types.Incident
	takeUnfenced(&pass, &fresh)

	freshV, passV := reflect.ValueOf(fresh), reflect.ValueOf(pass)
	for i := range freshV.NumField() {
		field := freshV.Type().Field(i).Name
		owner, known := owners[field]
		if !known {
			t.Errorf("field %s has no owner: name who changes it once the incident is open, and take it in takeUnfenced when that is not fenced", field)
			continue
		}
		delete(owners, field)
		if freshV.Field(i).IsZero() {
			t.Errorf("field %s has no value in the fresh row of this test, so nothing checks it", field)
			continue
		}
		taken := reflect.DeepEqual(freshV.Field(i).Interface(), passV.Field(i).Interface())
		if want := owner == unfenced; taken != want {
			t.Errorf("field %s: taken from the fresh row = %t, want %t: it %s", field, taken, want, owner)
		}
	}
	for field := range owners {
		t.Errorf("field %s has an owner here but is not a field of an incident", field)
	}
}
