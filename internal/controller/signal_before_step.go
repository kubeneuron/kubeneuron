// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A step that repairs a machine in place, such as a reboot, leaves on the
// Node what a node problem detector wrote before it, until the detector
// renews the condition. Node health takes the condition as current for ten
// minutes after its heartbeat, and reports the fault again while the
// incident verifies the step. A condition last renewed before the incident
// began verifying says nothing about the machine since the repair: the
// report is recorded on the incident and does not fail the verification.
// Once the source renews the condition with the fault, the report is the
// fault coming back.
const signalBeforeStepAction = "signal-before-step"

// renewedBeforeStep reports whether sig is node health's report, for inc
// while it verifies a step, of a condition its source last renewed before
// inc began verifying. Kubernetes keeps a condition's heartbeat to the
// second, so a heartbeat in the second inc began verifying counts as after
// it. A report without a heartbeat, and a signal from any other source,
// counts as it always has.
func renewedBeforeStep(inc *types.Incident, sig types.Signal) bool {
	if inc.State != types.StateVerifying || sig.Source != types.SourceNodeHealth {
		return false
	}
	heartbeat, err := time.Parse(time.RFC3339, sig.Evidence["heartbeat"])
	return err == nil && heartbeat.Before(inc.StateChangedAt.Truncate(time.Second))
}

// recordSignalBeforeStep records sig on inc once for each class and device
// while inc verifies one step: node health reads the condition again on
// every poll until its source renews it. Only the audit trail changes: the
// incident's signal count, its last signal and its timestamps stay as they
// are, so the report neither delays nor fails the verification.
func recordSignalBeforeStep(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal) error {
	trail, err := tx.AuditTrail(ctx, inc.ID)
	if err != nil {
		return err
	}
	for _, entry := range trail {
		if auditRow(entry).Control(signalBeforeStepAction) && !entry.Time.Before(inc.StateChangedAt) &&
			entry.Params["signal_class"] == string(sig.Class) &&
			entry.Params["signal_gpu_uuid"] == sig.Target.GPUUUID && entry.Params["signal_pci_addr"] == sig.Target.PCIAddr {
			return nil
		}
	}
	params := map[string]string{}
	for k, v := range sig.Evidence {
		params[k] = v
	}
	params["signal_class"] = string(sig.Class)
	params["signal_source"] = string(sig.Source)
	params["signal_severity"] = string(sig.Severity)
	params["verifying_since"] = inc.StateChangedAt.UTC().Format(time.RFC3339)
	if sig.Target.GPUUUID != "" {
		params["signal_gpu_uuid"] = sig.Target.GPUUUID
	}
	if sig.Target.PCIAddr != "" {
		params["signal_pci_addr"] = sig.Target.PCIAddr
	}
	return tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: signalBeforeStepAction, Params: params, DryRun: inc.DryRun,
		Result: fmt.Sprintf("%s was reported again for %s from a condition its source last renewed at %s, before this incident began verifying the repair at %s. It is recorded here and does not count as a recurrence",
			sig.Class, sig.Target.Node, params["heartbeat"], params["verifying_since"]),
	})
}
