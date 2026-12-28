// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/utils/ptr"
)

// verifyStepTimeout is the verify steps' timeout in these tests. The
// controller waits agentResultGrace longer.
const verifyStepTimeout = time.Second

// rebootVerifyRig is a playbook that cordons the node, reboots it, verifies
// it and uncordons it, with the rig agent on boot-1 answering the reboot.
func rebootVerifyRig(t *testing.T) (*Controller, *sqlite.Store, *types.Incident) {
	t.Helper()
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "reboot", Action: "agent.reboot"},
		{Name: "verify", Action: "verify.node_health", Timeout: playbook.Duration(verifyStepTimeout)},
		{Name: "uncordon", Action: "platform.uncordon"},
	})
	c.platform = &basePlatform{}
	register(t, c, "boot-1")
	inc := rigIncident()
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)
	return c, st, inc
}

// register sends the agent registration of n1 on boot.
func register(t *testing.T, c *Controller, boot string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/agents/register", nil)
	if _, err := c.RegisterNode(req, types.AgentRegistration{Name: "n1", BootID: boot}); err != nil {
		t.Errorf("register n1 on %q: %v", boot, err)
	}
}

// keepRegistering registers n1 every few milliseconds, on the boot boot returns,
// until the test ends.
func keepRegistering(t *testing.T, c *Controller, boot func() string) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			register(t, c, boot())
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
}

// rebootedOnce answers "boot-1" until the incident's reboot step has ended,
// and then "boot-2": the node came back on a new boot.
func rebootedOnce(t *testing.T, st *sqlite.Store, id string) func() string {
	var mu sync.Mutex
	boot := "boot-1"
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		if boot == "boot-1" {
			if inc, err := st.GetIncident(context.Background(), id); err == nil && inc.StepIndex > 1 {
				boot = "boot-2"
			}
		}
		return boot
	}
}

// driveVerify runs the incident until it verifies or halts, and returns it
// once its last step has handed its notice to the notifier.
func driveVerify(t *testing.T, c *Controller, st *sqlite.Store, id string) *types.Incident {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(verifyStepTimeout + agentResultGrace + 20*time.Second)
	for {
		inc := mustIncident(t, st, id)
		if inc.State == types.StateVerifying || inc.State.Halted() {
			waitStepDone(t, c, id)
			return inc
		}
		if inc.State == types.StateAwaitingApproval {
			if err := c.DecideApproval(ctx, id, "alice", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("state=%s step=%d, want VERIFYING or halted%s", inc.State, inc.StepIndex, dump(trail(t, st, id)))
		}
		if !c.isInFlight(id) {
			c.reconcile(ctx)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// failedOnVerify checks that the incident failed its verify step with a
// reason that says want, and that the uncordon never ran: the node stays
// cordoned.
func failedOnVerify(t *testing.T, st *sqlite.Store, got *types.Incident, want string) {
	t.Helper()
	entries := trail(t, st, got.ID)
	if got.State == types.StateVerifying || !stepStarted(trail(t, st, got.ID), "cordon") {
		t.Fatalf("state=%s, want the incident halted after the cordon%s", got.State, dump(entries))
	}
	if stepStarted(trail(t, st, got.ID), "uncordon") {
		t.Fatalf("the uncordon ran after a verify that must fail%s", dump(entries))
	}
	for _, e := range entries {
		if e.Action == "verify" && strings.HasPrefix(e.Result, types.FailedStepPrefix) && strings.Contains(e.Params[types.AuditDetailParam], want) {
			return
		}
	}
	t.Fatalf("no failed verify saying %q%s", want, dump(entries))
}

// The agent answers the reboot once it has issued the command, and keeps its
// heartbeat going until the node goes down. A heartbeat from the boot before
// the reboot does not pass the verify step: it fails at its timeout, and the
// uncordon does not run.
func TestVerifyAfterRebootDoesNotPassOnTheOldBoot(t *testing.T) {
	t.Parallel()
	c, st, inc := rebootVerifyRig(t)
	keepRegistering(t, c, func() string { return "boot-1" })

	got := driveVerify(t, c, st, inc.ID)

	failedOnVerify(t, st, got, "still reports the boot from before the reboot")
}

// The node comes back on a new boot and its agent registers: the verify step
// passes and the uncordon runs.
func TestVerifyAfterRebootPassesOnANewBoot(t *testing.T) {
	t.Parallel()
	c, st, inc := rebootVerifyRig(t)
	keepRegistering(t, c, rebootedOnce(t, st, inc.ID))

	got := driveVerify(t, c, st, inc.ID)

	if got.State != types.StateVerifying || !stepStarted(trail(t, st, inc.ID), "uncordon") {
		t.Fatalf("state=%s, want VERIFYING after the uncordon%s", got.State, dump(trail(t, st, inc.ID)))
	}
	if node := mustNode(t, st, "n1"); node.BootID != "boot-2" {
		t.Fatalf("boot ID %q, want boot-2", node.BootID)
	}
}

// The node does not come back: no heartbeat arrives after the reboot. The
// verify step fails at its timeout with the node still cordoned.
func TestVerifyAfterRebootFailsAtItsTimeoutWithoutAHeartbeat(t *testing.T) {
	t.Parallel()
	c, st, inc := rebootVerifyRig(t)

	got := driveVerify(t, c, st, inc.ID)

	failedOnVerify(t, st, got, "no agent heartbeat from n1 since the step before ended")
}

// gpuVerifyRig is a playbook that cordons n1, verifies its GPU GPU-a and
// uncordons it, with n1 labeled for the H100 runtime profile and its agent
// sending heartbeats but no accelerator report. profiled installs that
// profile.
func gpuVerifyRig(t *testing.T, profiled bool) (*Controller, *sqlite.Store, *types.Incident) {
	t.Helper()
	c, st, _ := executionRig(t, []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "verify", Action: "verify.gpu_health", Timeout: playbook.Duration(verifyStepTimeout)},
		{Name: "uncordon", Action: "platform.uncordon"},
	})
	c.platform = &labelledNodes{Platform: &basePlatform{}, labels: map[string]map[string]string{"n1": h100Labels}}
	if profiled {
		if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}); err != nil {
			t.Fatal(err)
		}
	}
	register(t, c, "boot-1")
	inc := rigIncident()
	inc.Target.GPUUUID = "GPU-a"
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	agent := &rigAgent{c: c, node: "n1", bootID: "boot-1"}
	agent.serve(t)
	keepRegistering(t, c, func() string { return "boot-1" })
	return c, st, inc
}

// No runtime profile selects the node, so its agent sends no accelerator
// report: the GPU verify step passes on the heartbeat, and the uncordon runs.
func TestVerifyGPUWithoutARuntimeProfilePassesOnTheHeartbeat(t *testing.T) {
	t.Parallel()
	c, st, inc := gpuVerifyRig(t, false)

	got := driveVerify(t, c, st, inc.ID)

	if got.State != types.StateVerifying || !stepStarted(trail(t, st, inc.ID), "uncordon") {
		t.Fatalf("state=%s, want VERIFYING after the uncordon%s", got.State, dump(trail(t, st, inc.ID)))
	}
}

// A runtime profile selects the node, but no accelerator report comes after
// the step before: the GPU verify step fails at its timeout, and the uncordon
// does not run.
func TestVerifyGPUOnAProfiledNodeFailsAtItsTimeoutWithoutAReport(t *testing.T) {
	t.Parallel()
	c, st, inc := gpuVerifyRig(t, true)

	got := driveVerify(t, c, st, inc.ID)

	failedOnVerify(t, st, got, "no current nvidia accelerator report for n1")
}

func mustNode(t *testing.T, st *sqlite.Store, name string) *types.Node {
	t.Helper()
	n, err := st.GetNode(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// verifyEvidenceRig is a controller whose incident on n1 is at a verify step
// it entered at since, with an action stored for each earlier step that
// actions names.
func verifyEvidenceRig(t *testing.T, since time.Time, actions map[int]types.Action) (*Controller, *sqlite.Store, *types.Incident) {
	t.Helper()
	c, st, _ := executionRig(t, nil)
	inc := rigIncident()
	inc.StepIndex, inc.Attempt, inc.StateChangedAt = 2, 1, since
	for i, a := range actions {
		probe := types.Incident{ID: inc.ID, StepIndex: i, Attempt: inc.Attempt}
		a.ID, a.IncidentID = actionID(&probe), inc.ID
		if err := st.EnqueueAction(context.Background(), "n1", a); err != nil {
			t.Fatal(err)
		}
	}
	return c, st, inc
}

// What each verify step needs, read once.
func TestVerifyStepEvidence(t *testing.T) {
	reboot := map[int]types.Action{1: {Type: types.ActionReboot, Params: map[string]string{"boot_id": "boot-1"}}}
	nodeStep := &playbook.Step{Name: "verify", Action: "verify.node_health"}
	gpuStep := &playbook.Step{Name: "verify", Action: "verify.gpu_health"}
	for name, tc := range map[string]struct {
		actions map[int]types.Action
		step    *playbook.Step
		gpu     string
		boot    string
		seen    time.Duration // heartbeat relative to the step's start
		report  *time.Duration
		devices []string
		vendor  types.AcceleratorVendor
		profile int    // runtime profiles that select n1: two make the lookup fail
		want    string // "" passes
	}{
		"heartbeat after the step before":             {step: nodeStep, seen: time.Second},
		"heartbeat before the step began":             {step: nodeStep, seen: -time.Second, want: "no agent heartbeat"},
		"new boot after a reboot":                     {actions: reboot, step: nodeStep, boot: "boot-2", seen: time.Second},
		"old boot after a reboot":                     {actions: reboot, step: nodeStep, boot: "boot-1", seen: time.Second, want: "still reports the boot from before"},
		"no boot ID after a reboot":                   {actions: reboot, step: nodeStep, boot: "", seen: time.Second, want: "reports no boot ID"},
		"a GPU step without a GPU needs no report":    {step: gpuStep, seen: time.Second},
		"a node step does not read the GPU report":    {step: nodeStep, gpu: "GPU-a", seen: time.Second, profile: 1},
		"GPU in a report after the step before":       {step: gpuStep, gpu: "GPU-a", seen: time.Second, report: ptr.To(verifyDriverClockMargin + time.Second), devices: []string{"GPU-a"}},
		"GPU in a report within the clock margin":     {step: gpuStep, gpu: "GPU-a", seen: time.Second, report: ptr.To(verifyDriverClockMargin - time.Second), devices: []string{"GPU-a"}, want: "no nvidia accelerator report from n1"},
		"GPU missing from the report":                 {step: gpuStep, gpu: "GPU-a", seen: time.Second, report: ptr.To(verifyDriverClockMargin + time.Second), devices: []string{"GPU-b"}, want: "the affected GPU is missing"},
		"no report and no profile":                    {step: gpuStep, gpu: "GPU-a", seen: time.Second},
		"no report for the node a profile selects":    {step: gpuStep, gpu: "GPU-a", seen: time.Second, profile: 1, want: "no current nvidia accelerator report for n1"},
		"no report and the profile lookup fails":      {step: gpuStep, gpu: "GPU-a", seen: time.Second, profile: 2, want: "cannot tell whether a runtime profile selects the node"},
		"stale report for the node a profile selects": {step: gpuStep, gpu: "GPU-a", seen: time.Second, profile: 1, report: ptr.To(-verifyEvidenceMaxAge), devices: []string{"GPU-a"}, want: "no current nvidia accelerator report for n1"},
		"AMD GPU without a report":                    {step: gpuStep, gpu: "GPU-a", seen: time.Second, vendor: types.AcceleratorVendorAMD},
		"AMD GPU in a report from before the step":    {step: gpuStep, gpu: "GPU-a", seen: time.Second, vendor: types.AcceleratorVendorAMD, report: ptr.To(-time.Second), devices: []string{"GPU-a"}, want: "no amd accelerator report from n1"},
		"AMD GPU without a heartbeat":                 {step: gpuStep, gpu: "GPU-a", seen: -time.Second, vendor: types.AcceleratorVendorAMD, want: "no agent heartbeat"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			since := time.Now().Add(-time.Minute)
			c, st, inc := verifyEvidenceRig(t, since, tc.actions)
			inc.Target.GPUUUID, inc.Vendor = tc.gpu, tc.vendor
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			node := &types.Node{Name: "n1", BootID: tc.boot, AgentLastSeen: since.Add(tc.seen), Labels: map[string]string{"pool": "train"}}
			if tc.profile > 0 {
				profiles := []config.AcceleratorRuntimeProfile{testNVIDIAResetProfile()}
				if tc.profile > 1 {
					second := profiles[0]
					second.Name = "second"
					profiles = append(profiles, second)
				}
				if err := c.SetAcceleratorRuntimeProfiles(profiles); err != nil {
					t.Fatal(err)
				}
				node.Labels = h100Labels
			}
			if err := st.UpsertNode(ctx, node); err != nil {
				t.Fatal(err)
			}
			if tc.report != nil {
				vendor := tc.vendor
				if vendor == "" {
					vendor = types.AcceleratorVendorNVIDIA
				}
				report := types.AgentAcceleratorReport{Node: "n1", Vendor: vendor, ObservedAt: since.Add(*tc.report),
					Readiness: types.AcceleratorReadinessReady, DriverVersion: "570.42", RuntimeVersion: "gpu-operator-25.3", TopologySafety: types.AcceleratorTopologyVerifiedUnpartitioned}
				for _, id := range tc.devices {
					report.Devices = append(report.Devices, types.AgentAcceleratorDevice{ID: id, Kind: types.AcceleratorDevicePhysical, Family: types.AcceleratorFamilyGPU})
				}
				if err := st.UpsertAcceleratorReport(ctx, &report); err != nil {
					t.Fatal(err)
				}
			}
			before, rebooted, err := c.bootIDBeforeReboot(ctx, inc)
			if err != nil {
				t.Fatal(err)
			}
			if rebooted != (tc.actions != nil) || (rebooted && before != "boot-1") {
				t.Fatalf("boot before the reboot = %q, %v", before, rebooted)
			}
			err = c.verifyStepEvidence(ctx, inc, tc.step, since, before, rebooted)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("evidence = %v, want it to pass", err)
			case tc.want != "" && (err == nil || !strings.Contains(stepFailureDetail(err), tc.want)):
				t.Fatalf("evidence = %v, want audit detail containing %q", err, tc.want)
			case err != nil && tc.gpu != "" && strings.Contains(stepFailureDetail(err), tc.gpu):
				t.Fatal("verification detail includes the device ID")
			}
		})
	}
}

// A reboot sent without the node's boot ID cannot be told from the boot
// before it: the verify step fails at once.
func TestVerifyAfterARebootWithoutABootIDFails(t *testing.T) {
	c, _, inc := verifyEvidenceRig(t, time.Now(), map[int]types.Action{1: {Type: types.ActionReboot}})
	_, err := c.verifyStep(context.Background(), inc, &playbook.Step{Name: "verify", Action: "verify.node_health"})
	if err == nil || !strings.Contains(stepFailureDetail(err), "sent without the node's boot ID") {
		t.Fatalf("verify = %v, want a failure naming the missing boot ID", err)
	}
}

type failingVerifyProbe struct {
	refusingActuator
	stop context.CancelFunc
}

func (a failingVerifyProbe) Healthy(context.Context, types.Node) error {
	a.stop()
	return a.err
}

func TestVerifyStepKeepsProbeErrorOutOfAuditDetail(t *testing.T) {
	c, _, inc := verifyEvidenceRig(t, time.Now(), nil)
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	probeErr := errors.New("private probe error")
	c.actuator = failingVerifyProbe{refusingActuator{err: probeErr}, stop}
	_, err := c.verifyStep(ctx, inc, &playbook.Step{Name: "verify", Action: "verify.node_health"})
	if !errors.Is(err, probeErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("verify = %v, want the probe error and cancellation", err)
	}
	if detail := stepFailureDetail(err); strings.Contains(detail, probeErr.Error()) {
		t.Fatal("verification detail includes the probe error")
	}
}

// The profile lookup can fail with the text of an API server. The step's
// record keeps the fixed words only.
func TestVerifyStepKeepsLookupErrorOutOfAuditDetail(t *testing.T) {
	node := types.Node{Name: "n1", UID: "uid-1", Labels: h100Labels}
	c, p := profileCluster(t, node, node)
	p.uidErr = errors.New("private lookup error")
	inc := &types.Incident{ID: "i1", Target: types.Target{Node: "n1", GPUUUID: "GPU-a"}, RepairNodeUID: "uid-1"}
	err := c.gpuReportedSince(context.Background(), inc, time.Now())
	const want = "no current nvidia accelerator report for n1; cannot tell whether a runtime profile selects the node: the controller log has the error"
	if err == nil || stepFailureDetail(err) != want {
		t.Fatalf("evidence = %v, want audit detail %q", err, want)
	}
}
