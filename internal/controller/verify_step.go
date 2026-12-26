// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// verifyStepPoll is how often a verify step reads the node again while it
// waits for evidence from after the step before it. Tests shorten it.
var verifyStepPoll = 2 * time.Second

// missingReport is why a step's check has no current accelerator report.
// verifyWithoutCurrentReport writes the reason and leaves the text of a
// dependency's error out of it.
type missingReport struct{ reason string }

func (e missingReport) Error() string { return e.reason }
func (missingReport) KubeNeuronText() {}

// verifyWaitEnded keeps the timeout or cancellation for errors.Is. The
// displayed reason is safe only when the evidence check wrote it itself.
// A store or actuator error may have supplied that reason instead.
type verifyWaitEnded struct {
	reason error
	stop   error
}

func (e verifyWaitEnded) Error() string        { return e.reason.Error() }
func (e verifyWaitEnded) Unwrap() error        { return e.reason }
func (e verifyWaitEnded) Is(target error) bool { return errors.Is(e.stop, target) }
func (verifyWaitEnded) KubeNeuronWrapper()     {}

// verifyStep runs a VerifyNodeHealth or VerifyGPUHealth step. The agent
// answers a reboot as soon as it has issued the command, and its last
// heartbeat stays current for a while after: read at once, the node would
// pass on what the agent said before the step. So the step passes only on
// evidence the node sent after the step before it ended, which is when the
// incident entered this step:
//   - an agent heartbeat received after then;
//   - after a reboot in the same playbook run, a boot ID that is set and
//     differs from the one the agent had when the reboot was sent;
//   - for an incident that names a GPU, an accelerator report observed after
//     then that lists the GPU, where the node's agent reports one (see
//     gpuReportedSince).
//
// Until then the step waits. At its timeout it fails, with the last reason
// the evidence fell short, and the playbook goes on to its failure path.
func (c *Controller) verifyStep(ctx context.Context, inc *types.Incident, step *playbook.Step) (*types.ActionResult, error) {
	since := inc.StateChangedAt
	before, rebooted, err := c.bootIDBeforeReboot(ctx, inc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", step.Action, err)
	}
	if rebooted && before == "" {
		// Never set by a reboot the agent ran: its executor refuses one
		// without a boot ID. Nothing the node sends can show it rebooted.
		return nil, owntext.Errorf("%s: the reboot was sent without the node's boot ID, so a new boot cannot be told from the old one", step.Action)
	}
	tick := time.NewTicker(verifyStepPoll)
	defer tick.Stop()
	var missing error
	for {
		err := c.verifyStepEvidence(ctx, inc, step, since, before, rebooted)
		if err == nil {
			return okResult(inc, step.Action+" passed"), nil
		}
		// A read the deadline cut short says nothing about the node: the
		// step fails with what the last whole read found missing.
		if missing == nil || ctx.Err() == nil {
			missing = err
		}
		select {
		case <-ctx.Done():
			return nil, verifyWaitEnded{reason: owntext.Errorf("%s: %w", step.Action, missing), stop: ctx.Err()}
		case <-tick.C:
		}
	}
}

// verifyStepEvidence returns nil when the node has sent all the evidence
// verifyStep needs, and otherwise what is missing.
func (c *Controller) verifyStepEvidence(ctx context.Context, inc *types.Incident, step *playbook.Step, since time.Time, before string, rebooted bool) error {
	node, err := c.nodeFor(ctx, inc.Target.Node)
	if err != nil {
		return err
	}
	if err := c.actuator.Healthy(ctx, node); err != nil {
		return err
	}
	if !node.AgentLastSeen.After(since) {
		return owntext.Errorf("no agent heartbeat from %s since the step before ended", inc.Target.Node)
	}
	if rebooted {
		if node.BootID == "" {
			return owntext.Errorf("the agent on %s reports no boot ID since the reboot", inc.Target.Node)
		}
		if node.BootID == before {
			return owntext.Errorf("the agent on %s still reports the boot from before the reboot", inc.Target.Node)
		}
	}
	if step.Action != "verify.gpu_health" {
		return nil
	}
	if inc.Target.GPUUUID == "" || !inc.Vendor.Valid() {
		// A signal can name the device or its vendor while the step waits, and
		// the vendor says which report to read.
		fresh, err := c.store.GetIncident(ctx, inc.ID)
		if err != nil {
			return err
		}
		named := *inc
		named.Target, named.Vendor = fresh.Target, fresh.Vendor
		inc = &named
	}
	if inc.Target.GPUUUID == "" {
		return nil
	}
	return c.gpuReportedSince(ctx, inc, since)
}

// gpuReportedSince returns nil when the node's accelerator report was
// observed after since and lists the incident's GPU. The report carries the
// agent's clock, so it counts only when stamped later than since by
// verifyDriverClockMargin, as the driver probe VERIFYING reads.
//
// Where no report can exist, the step asks for none, by the rule VERIFYING
// uses: this build has no runtime adapter for the incident's vendor, or no
// runtime profile selects the node, so its agent holds observation. The
// heartbeat and boot ID checked before are then the evidence. A current
// report, where one exists all the same, must still be from after the step.
func (c *Controller) gpuReportedSince(ctx context.Context, inc *types.Incident, since time.Time) error {
	vendor := inc.Vendor
	attested := !vendor.Valid() || vendorRuntimeAttested(vendor)
	if !vendor.Valid() {
		vendor = types.AcceleratorVendorNVIDIA
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		if !attested {
			c.logReducedVerificationOnce(inc, vendor)
			return nil
		}
		return owntext.New("accelerator report store is not configured")
	}
	report, err := reports.GetAcceleratorReport(ctx, inc.Target.Node, vendor)
	if err != nil || report == nil || time.Since(report.ObservedAt) > verifyEvidenceMaxAge {
		if !attested {
			c.logReducedVerificationOnce(inc, vendor)
			return nil
		}
		absence := fmt.Sprintf("no current %s accelerator report for %s", vendor, inc.Target.Node)
		if ok, reason := c.verifyWithoutCurrentReport(ctx, inc, vendor, absence); !ok {
			return missingReport{reason}
		}
		return nil
	}
	if !report.ObservedAt.After(since.Add(verifyDriverClockMargin)) {
		return owntext.Errorf("no %s accelerator report from %s since the step before ended", vendor, inc.Target.Node)
	}
	for _, device := range report.Devices {
		if device.ID == inc.Target.GPUUUID && device.Kind == types.AcceleratorDevicePhysical &&
			device.Family == types.AcceleratorFamilyGPU {
			return nil
		}
	}
	return owntext.Errorf("the affected GPU is missing from the %s accelerator report since the step before ended", vendor)
}

// bootIDBeforeReboot finds the last reboot this playbook run sent before the
// current step and returns the boot ID the controller sent with it: the boot
// the agent was on when the reboot was sent. rebooted is false when the run
// sent no reboot.
func (c *Controller) bootIDBeforeReboot(ctx context.Context, inc *types.Incident) (before string, rebooted bool, err error) {
	for i := inc.StepIndex - 1; i >= 0; i-- {
		probe := types.Incident{ID: inc.ID, StepIndex: i, Attempt: inc.Attempt}
		a, err := c.store.GetAction(ctx, actionID(&probe))
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if a.Action.Type == types.ActionReboot {
			return a.Action.Params["boot_id"], true, nil
		}
	}
	return "", false, nil
}
