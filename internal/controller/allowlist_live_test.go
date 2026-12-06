// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// drainPlaybook cordons and drains the node and runs nothing on its GPUs: its
// steps are quarantine-node and evacuate-workloads in profile terms.
func drainPlaybook() *playbook.Playbook {
	return &playbook.Playbook{Name: "cordon-and-drain", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain"},
	}}
}

// nodeStepActions allows at scope node every action a repair step needs, so a
// test profile that is about the reset gate lets the steps around the reset
// run.
func nodeStepActions() []config.AcceleratorActionPolicy {
	var out []config.AcceleratorActionPolicy
	for _, a := range []types.AcceleratorAction{
		types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads,
		types.AcceleratorActionRestartRuntime, types.AcceleratorActionRebootNode, types.AcceleratorActionReplaceNode,
	} {
		out = append(out, config.AcceleratorActionPolicy{Action: a, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode}})
	}
	return out
}

// allowingProfile is observeOnlyProfile with the given actions allowed at
// scope node.
func allowingProfile(actions ...types.AcceleratorAction) config.AcceleratorRuntimeProfile {
	profile := observeOnlyProfile()
	for _, a := range actions {
		profile.AllowedActions = append(profile.AllowedActions, config.AcceleratorActionPolicy{
			Action: a, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopeNode},
		})
	}
	return profile
}

// Every action the playbook loader accepts is either checked against the
// runtime profile, with the action named here, or on the list of steps that
// only read, wait, notify or undo; a new action fails this test until it is
// placed. The GPU reset has its own gate (reset-device at physical-device).
func TestEveryPlaybookActionIsCheckedOrExempt(t *testing.T) {
	checked := map[string]types.AcceleratorAction{
		"platform.cordon":                    types.AcceleratorActionQuarantineNode,
		"platform.drain":                     types.AcceleratorActionEvacuateWorkloads,
		"platform.evict_gpu_workload":        types.AcceleratorActionEvacuateWorkloads,
		"platform.quiesce_accelerator_stack": types.AcceleratorActionRestartRuntime,
		"agent.reboot":                       types.AcceleratorActionRebootNode,
		"platform.recycle_node":              types.AcceleratorActionReplaceNode,
		"platform.replace_node":              types.AcceleratorActionReplaceNode,
		"agent.driver_reload":                types.AcceleratorActionRestartRuntime,
		"agent.driver_reinstall":             types.AcceleratorActionRebootNode,
		"agent.run_script":                   types.AcceleratorActionRebootNode,
	}
	exempt := map[string]bool{
		"agent.gpu_reset":                    true,
		"notify.observe":                     true,
		"platform.uncordon":                  true,
		"agent.idle_check":                   true,
		"agent.wait_idle":                    true,
		"platform.restore_accelerator_stack": true,
		"agent.collect_bundle":               true,
		"agent.run_diag":                     true,
		"verify.gpu_health":                  true,
		"verify.node_health":                 true,
		"notify.ticket":                      true,
		"platform.checkpoint_warning":        true,
	}
	seen := map[string]bool{}
	for _, def := range action.Definitions() {
		seen[def.Wire] = true
		got, needs := profileAction(&playbook.Step{Action: def.Wire})
		want, listed := checked[def.Wire]
		switch {
		case listed && (!needs || got != want):
			t.Errorf("%s needs %q (%v), want %q", def.Wire, got, needs, want)
		case exempt[def.Wire] && needs:
			t.Errorf("%s is exempt but needs %q", def.Wire, got)
		case !listed && !exempt[def.Wire]:
			t.Errorf("%s is neither checked nor exempt: place it", def.Wire)
		}
	}
	for wire := range checked {
		if !seen[wire] {
			t.Errorf("%s is not an action the loader accepts", wire)
		}
	}
	for wire := range exempt {
		if !seen[wire] {
			t.Errorf("%s is not an action the loader accepts", wire)
		}
	}
}

// The runtime profile that selects a node is checked live before every repair
// step, not only before a GPU reset: a step whose action the profile does not
// allow at scope node goes to a person, before the first step when the
// profile refuses any step of the playbook, and at the step when the profile
// changed after the playbook began.
func TestAllowListIsCheckedForEveryRepairStep(t *testing.T) {
	t.Run("empty list: nothing runs", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		f.profiles(t, observeOnlyProfile())
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		got := f.advance(t, "inc-drain")
		entries := trail(t, f.st, "inc-drain")
		if got.State != types.StateNeedsHuman {
			t.Fatalf("%s at step %d, want handed over: %s", got.State, got.StepIndex, dump(entries))
		}
		if calls := f.platform.Calls(); len(calls) != 0 {
			t.Fatalf("platform calls %v, want none", calls)
		}
		want := "KubeNeuron did not start playbook cordon-and-drain on node node-a: its step cordon needs action quarantine-node, and runtime profile nvidia-h100-observe does not allow it " +
			"(its spec.allowedActions has no entry with action quarantine-node and scope node). KubeNeuron ran no step of this playbook: the node was not cordoned or drained by this incident. " +
			"To let KubeNeuron run this step on this node, add an entry with action quarantine-node and scope node to spec.allowedActions of runtime profile nvidia-h100-observe; " + allowActionsDoc + ". " +
			"If you do not want this step here, bind this fault class to a playbook without it. " +
			"To keep new pods off the node meanwhile, run kubectl cordon node-a. After you handle the node, run kubeneuronctl resolve inc-drain"
		f.assertHandedOver(t, entries, want,
			"step cordon of playbook cordon-and-drain needs action quarantine-node, and runtime profile nvidia-h100-observe does not allow it on node node-a")
	})
	t.Run("a later step not allowed: refused before the first", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode))
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		if got := f.advance(t, "inc-drain"); got.State != types.StateNeedsHuman {
			t.Fatalf("%s at step %d, want handed over", got.State, got.StepIndex)
		}
		f.assertUntouched(t, trail(t, f.st, "inc-drain"))
	})
	t.Run("allowed: cordon and drain run", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads))
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		for i := 0; i < 2; i++ {
			if got := f.advance(t, "inc-drain"); got.State == types.StateNeedsHuman {
				t.Fatalf("handed over at step %d: %s", got.StepIndex, dump(trail(t, f.st, "inc-drain")))
			}
		}
		if f.platform.count("cordon ") == 0 || f.platform.count("drain ") == 0 {
			t.Fatalf("calls %v, want the cordon and the drain", f.platform.Calls())
		}
	})
	t.Run("no profile selects the node: unchanged", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		other := observeOnlyProfile()
		other.Name = "other-nodes"
		other.NodeSelector = map[string]string{"accelerator": "other"}
		f.profiles(t, other)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		for i := 0; i < 2; i++ {
			if got := f.advance(t, "inc-drain"); got.State == types.StateNeedsHuman {
				t.Fatalf("handed over at step %d: %s", got.StepIndex, dump(trail(t, f.st, "inc-drain")))
			}
		}
		if f.platform.count("cordon ") == 0 || f.platform.count("drain ") == 0 {
			t.Fatalf("calls %v, want the cordon and the drain", f.platform.Calls())
		}
	})
	t.Run("a profile of another vendor limits the step too", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		amd := observeOnlyProfile()
		amd.Name = "amd-observe"
		amd.Vendor = types.AcceleratorVendorAMD
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads), amd)
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		if got := f.advance(t, "inc-drain"); got.State != types.StateNeedsHuman {
			t.Fatalf("%s at step %d, want handed over", got.State, got.StepIndex)
		}
		entries := trail(t, f.st, "inc-drain")
		f.assertUntouched(t, entries)
		if cause := entries[len(entries)-1].Params["cause"]; !strings.Contains(cause, "runtime profile amd-observe does not allow it") {
			t.Fatalf("cause %q, want the amd profile named", cause)
		}
	})
	t.Run("profiles of two vendors both allow: the steps run", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		amd := allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads)
		amd.Name = "amd-drain"
		amd.Vendor = types.AcceleratorVendorAMD
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads), amd)
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		for i := 0; i < 2; i++ {
			if got := f.advance(t, "inc-drain"); got.State == types.StateNeedsHuman {
				t.Fatalf("handed over at step %d: %s", got.StepIndex, dump(trail(t, f.st, "inc-drain")))
			}
		}
		if f.platform.count("cordon ") == 0 || f.platform.count("drain ") == 0 {
			t.Fatalf("calls %v, want the cordon and the drain", f.platform.Calls())
		}
	})
	t.Run("two profiles of one vendor select the node: held", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		second := allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads)
		second.Name = "nvidia-h100-second"
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionEvacuateWorkloads), second)
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", false)
		if got := f.advance(t, "inc-drain"); got.State == types.StateNeedsHuman || got.StepIndex != 0 {
			t.Fatalf("%s at step %d, want held before the first step: %s", got.State, got.StepIndex, dump(trail(t, f.st, "inc-drain")))
		}
		if calls := f.platform.Calls(); len(calls) != 0 {
			t.Fatalf("platform calls %v, want none", calls)
		}
	})
	t.Run("dry run: unchanged", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"cordon-and-drain": drainPlaybook()})
		f.profiles(t, observeOnlyProfile())
		f.readyReport(t)
		f.open(t, "inc-drain", "cordon-and-drain", true)
		if got := f.advance(t, "inc-drain"); got.State == types.StateNeedsHuman {
			t.Fatalf("a dry-run incident was handed over: %s", dump(trail(t, f.st, "inc-drain")))
		}
	})
	t.Run("agent steps without a CRD action name the entry", func(t *testing.T) {
		for wire, want := range map[string]string{
			"agent.driver_reload":    "restart-runtime",
			"agent.driver_reinstall": "reboot-node",
			"agent.run_script":       "reboot-node",
		} {
			pb := &playbook.Playbook{Name: "agent-step", Target: "node", Steps: []playbook.Step{{Name: "fix", Action: wire}}}
			f := newResetlessFixture(t, map[string]*playbook.Playbook{"agent-step": pb})
			f.profiles(t, observeOnlyProfile())
			f.readyReport(t)
			f.open(t, "inc-agent", "agent-step", false)
			got := f.advance(t, "inc-agent")
			entries := trail(t, f.st, "inc-agent")
			if got.State != types.StateNeedsHuman || stepStarted(entries, "fix") {
				t.Fatalf("%s: %s, want refused before the step: %s", wire, got.State, dump(entries))
			}
			last := entries[len(entries)-1]
			if !strings.Contains(last.Params["cause"], "needs action "+want) ||
				!strings.Contains(last.Result, "add an entry with action "+want+" and scope node to spec.allowedActions") {
				t.Fatalf("%s: cause %q, message %q", wire, last.Params["cause"], last.Result)
			}
		}
	})
	t.Run("reboot: profile changed after approval", func(t *testing.T) {
		f := newResetlessFixture(t, map[string]*playbook.Playbook{"reboot": rebootPlaybook()})
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode, types.AcceleratorActionRebootNode))
		f.readyReport(t)
		f.open(t, "inc-reboot", "reboot", false)
		if got := f.advance(t, "inc-reboot"); got.StepIndex != 1 {
			t.Fatalf("%s at step %d, want the cordon done: %s", got.State, got.StepIndex, dump(trail(t, f.st, "inc-reboot")))
		}
		if got := f.advance(t, "inc-reboot"); got.State != types.StateAwaitingApproval {
			t.Fatalf("%s at step %d, want the reboot waiting for approval", got.State, got.StepIndex)
		}
		f.profiles(t, allowingProfile(types.AcceleratorActionQuarantineNode))
		if err := f.c.DecideApproval(context.Background(), "inc-reboot", "test-approver", "cli", types.ApprovalApproved, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		got := f.advance(t, "inc-reboot")
		entries := trail(t, f.st, "inc-reboot")
		if got.State != types.StateNeedsHuman || stepStarted(entries, "reboot") {
			t.Fatalf("%s, want the reboot refused and handed over: %s", got.State, dump(entries))
		}
		last := entries[len(entries)-1]
		if !strings.Contains(last.Params["cause"], "needs action reboot-node") {
			t.Fatalf("cause = %q", last.Params["cause"])
		}
	})
}
