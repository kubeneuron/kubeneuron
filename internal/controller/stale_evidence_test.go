// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/nodehealth"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The tests below cover evidence older than a repair while the incident
// verifies it. Node health's report of a condition its source last renewed
// before the incident began verifying is recorded and does not fail the
// verification. An alert is taken as before: one that became active before
// the step still fails the verification, and the ladder climbs to the next
// playbook.

// ladder is a playbook name running step whose verification, when it fails,
// escalates to the playbook next, running nextStep.
func ladder(t *testing.T, name, step, next, nextStep string) *playbook.Engine {
	t.Helper()
	first := &playbook.Playbook{Name: name, Target: "gpu", Steps: []playbook.Step{{Name: name, Action: step}},
		OnFailure: playbook.OnFailure{EscalateTo: next}}
	if step == "agent.reboot" {
		first.Target = "node"
	}
	second := &playbook.Playbook{Name: next, Target: "node", Steps: []playbook.Step{{Name: next, Action: nextStep}}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{name: first, next: second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// escalatedOnRecurrence reports whether the trail escalates from playbook
// from to playbook to on a signal during the quiet window.
func escalatedOnRecurrence(trail []*types.AuditEntry, from, to string) bool {
	for _, e := range trail {
		if e.Action == "escalate" && e.FromState == types.StateVerifying && strings.HasPrefix(e.Result, recurrence) &&
			strings.Contains(e.Result, "escalating "+from+" -> "+to) {
			return true
		}
	}
	return false
}

// vmalert sends a firing alert again on every evaluation, with the startsAt
// of when it became active. A rule that looks back over a window, such as
// increase(DCGM_FI_DEV_ECC_DBE_VOL_TOTAL[5m]) > 0, fires for errors counted
// before the GPU reset for up to the window after them; a rule on a value,
// such as DCGM_FI_DEV_ROW_REMAP_PENDING == 1, until the first scrape and
// evaluation after the reset. The alert sent again while the incident
// verifies the reset fails the verification, and the ladder climbs to the
// reboot, although the alert became active before the reset. An alert that
// became active after the reset is the fault coming back.
func TestAlertActiveSinceBeforeTheResetFailsItsVerification(t *testing.T) {
	cases := []struct {
		name, alertname string
		class           types.ProblemClass
		// active is how long before the reset ended the alert became active;
		// negative is after.
		active time.Duration
	}{
		{"ECC errors over five minutes", "GpuDoubleBitEccVolatile", types.ClassECCDBE, 3 * time.Minute},
		{"NVLink errors over fifteen minutes", "GpuNvlinkCrcErrors", types.ClassNVLink, 10 * time.Minute},
		{"row remap pending", "GpuRowRemapPending", types.ClassRowRemapOK, 6 * time.Minute},
		{"ECC errors after the reset", "GpuDoubleBitEccVolatile", types.ClassECCDBE, -30 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st, _ := miniController(t, ladder(t, "reset", "agent.gpu_reset", "reboot", "agent.reboot"))
			ctx := context.Background()
			// The reset ended a minute ago, and the incident verifies it since.
			reset := time.Now().Add(-time.Minute)
			opened := reset.Add(-20 * time.Minute)
			inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"}, Class: tc.class,
				State: types.StateVerifying, Playbook: "reset", Attempt: 1, SignalSeen: 1,
				OpenedAt: opened, UpdatedAt: reset, StateChangedAt: reset, LastSignalAt: opened}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			sig, ok := detect.SignalFromAlert(detect.Alert{Status: "firing", StartsAt: reset.Add(-tc.active),
				Labels: map[string]string{"alertname": tc.alertname, "node": "node-a", "UUID": "GPU-1", "gpu": "0"}})
			if !ok || sig.Class != tc.class || !sig.ObservedAt.Equal(reset.Add(-tc.active)) {
				t.Fatalf("alert taken as %+v, %v", sig, ok)
			}
			if err := c.ingest(ctx, sig); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}

			after := mustIncident(t, st, inc.ID)
			entries := trail(t, st, inc.ID)
			if after.State != types.StateEvaluating || after.Playbook != "reboot" || after.Attempt != 2 || !escalatedOnRecurrence(entries, "reset", "reboot") {
				t.Fatalf("state %s, playbook %s, attempt %d: want the verification failed and the reboot next%s",
					after.State, after.Playbook, after.Attempt, dump(entries))
			}
		})
	}
}

// healthRoute is how node health's report reaches an incident that verifies
// a step: as the node's own incident, or as the incident the agent opened
// for one of the node's devices.
type healthRoute struct {
	// incident verifies its step since verifying.
	incident func(verifying time.Time) *types.Incident
	// node is the Node whose detector last renewed the fault at renewed.
	node func(renewed time.Time) types.NodeHealthSnapshot
	// playbook runs step; when its verification fails, the ladder climbs to
	// next, running nextStep.
	playbook, step, next, nextStep string
}

var healthRoutes = map[string]healthRoute{
	"node incident": {
		incident: func(verifying time.Time) *types.Incident {
			opened := verifying.Add(-20 * time.Minute)
			return &types.Incident{ID: "trn", Target: types.Target{Node: "trn-1"}, Class: types.ClassAcceleratorFault,
				State: types.StateVerifying, Playbook: "reboot", Attempt: 1, SignalSeen: 1,
				OpenedAt: opened, UpdatedAt: verifying, StateChangedAt: verifying, LastSignalAt: opened}
		},
		node: func(renewed time.Time) types.NodeHealthSnapshot {
			return types.NodeHealthSnapshot{Node: "trn-1", UID: "uid-trn-1",
				Devices: []types.DeviceCount{{Resource: "aws.amazon.com/neuron", Capacity: 1, Allocatable: 1, Unit: types.DeviceUnitAWSDevice}},
				Conditions: []types.NodeHealthCondition{{Type: "NeuronHealth", Status: "True", Reason: neuronDMA,
					LastHeartbeatTime: renewed, LastTransitionTime: renewed.Add(-time.Hour)}}}
		},
		playbook: "reboot", step: "agent.reboot", next: "replace", nextStep: "platform.replace_node",
	},
	"device incident": {
		incident: func(verifying time.Time) *types.Incident {
			opened := verifying.Add(-20 * time.Minute)
			return &types.Incident{ID: "dbe", Target: types.Target{Node: "gpu-1", GPUUUID: "GPU-abc", GPUIndex: 2}, Class: types.ClassECCDBE,
				State: types.StateVerifying, Playbook: "reset", Attempt: 1, SignalSeen: 1,
				OpenedAt: opened, UpdatedAt: verifying, StateChangedAt: verifying, LastSignalAt: opened}
		},
		node: func(renewed time.Time) types.NodeHealthSnapshot {
			return types.NodeHealthSnapshot{Node: "gpu-1", UID: "uid-gpu-1",
				Devices: []types.DeviceCount{{Resource: "nvidia.com/gpu", Capacity: 8, Allocatable: 8}},
				Conditions: []types.NodeHealthCondition{{Type: "AcceleratedHardwareReady", Status: "False", Reason: "NvidiaDoubleBitError",
					LastHeartbeatTime: renewed, LastTransitionTime: renewed.Add(-time.Hour)}}}
		},
		playbook: "reset", step: "agent.gpu_reset", next: "reboot", nextStep: "agent.reboot",
	},
}

// verifyingHealthFixture is a controller reading node health, with route's
// incident verifying its step since a minute before now, half a second into
// that second.
func verifyingHealthFixture(t *testing.T, route healthRoute) (*Controller, store.Store, *healthPlatform, *fakeClock, *types.Incident) {
	t.Helper()
	c, st, plat, clock := healthFixture(t)
	// One timeline: node health reads with the fake clock, and the
	// verification and the audit trail with time.Now.
	clock.Advance(time.Since(clock.Now()))
	c.SetEngine(ladder(t, route.playbook, route.step, route.next, route.nextStep))
	inc := route.incident(clock.Now().Truncate(time.Second).Add(-time.Minute + 500*time.Millisecond))
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, plat, clock, inc
}

// pollAndVerify reads node health polls times, ten seconds apart, and then
// takes the incident on.
func pollAndVerify(t *testing.T, c *Controller, st store.Store, clock *fakeClock, id string, polls int) (*types.Incident, []*types.AuditEntry) {
	t.Helper()
	ctx := context.Background()
	for range polls {
		c.pollNodeHealth(ctx)
		clock.Advance(10 * time.Second)
	}
	current, err := st.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.advance(ctx, current); err != nil {
		t.Fatal(err)
	}
	after, err := st.GetIncident(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := st.AuditTrail(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return after, entries
}

func signalsBeforeStep(entries []*types.AuditEntry) []*types.AuditEntry {
	var out []*types.AuditEntry
	for _, e := range entries {
		if e.Action == signalBeforeStepAction {
			out = append(out, e)
		}
	}
	return out
}

// untouched reports whether after is the incident before, as far as signals
// go: nothing counted, and no time moved.
func untouched(before, after *types.Incident) bool {
	return after.State == before.State && after.SignalSeen == before.SignalSeen && after.LastSignalAt.Equal(before.LastSignalAt) &&
		after.UpdatedAt.Equal(before.UpdatedAt) && after.StateChangedAt.Equal(before.StateChangedAt)
}

// After a reboot, or a GPU reset, the Node keeps the condition its detector
// wrote before the step until the detector renews it, and node health
// reports the fault again while the incident verifies the step. A condition
// last renewed before the incident began verifying is recorded on the
// incident once and changes nothing else. Kubernetes keeps a heartbeat to
// the second, so one renewed in the second the step ended counts as after
// it: that, and a condition renewed after the step, is the fault coming
// back. A condition not renewed for ten minutes is unknown and reports
// nothing.
func TestConditionRenewedBeforeTheStepIsNoRecurrence(t *testing.T) {
	const (
		recorded = "recorded"
		recurred = "recurred"
		nothing  = "nothing"
	)
	cases := []struct {
		name string
		// renewed is when the detector last renewed the condition, from when
		// the incident began verifying.
		renewed time.Duration
		want    string
	}{
		{"renewed minutes before the step", -3 * time.Minute, recorded},
		{"renewed in the second before the step", -1500 * time.Millisecond, recorded},
		{"renewed earlier in the second the step ended", -400 * time.Millisecond, recurred},
		{"renewed after the step", 30 * time.Second, recurred},
		{"not renewed for ten minutes", -10 * time.Minute, nothing},
	}
	for route, r := range healthRoutes {
		for _, tc := range cases {
			t.Run(route+", "+tc.name, func(t *testing.T) {
				c, st, plat, clock, inc := verifyingHealthFixture(t, r)
				renewed := inc.StateChangedAt.Add(tc.renewed)
				plat.set(r.node(renewed))
				after, entries := pollAndVerify(t, c, st, clock, inc.ID, 6)

				got := signalsBeforeStep(entries)
				if tc.want == recurred {
					if after.State != types.StateEvaluating || after.Playbook != r.next || after.Attempt != 2 ||
						!escalatedOnRecurrence(entries, r.playbook, r.next) || len(got) != 0 {
						t.Fatalf("state %s, playbook %s, attempt %d: want the verification failed and %s next%s",
							after.State, after.Playbook, after.Attempt, r.next, dump(entries))
					}
					return
				}
				if !untouched(inc, after) {
					t.Fatalf("state %s, signals %d, last signal %v, updated %v: the report counted as the fault coming back%s",
						after.State, after.SignalSeen, after.LastSignalAt, after.UpdatedAt, dump(entries))
				}
				if tc.want == nothing {
					if len(got) != 0 {
						t.Fatalf("recorded %+v for a condition that is unknown", got[0].Params)
					}
					return
				}
				if len(got) != 1 {
					t.Fatalf("recorded %d times, want once%s", len(got), dump(entries))
				}
				p := got[0].Params
				if p["heartbeat"] != renewed.UTC().Format(time.RFC3339) || p["verifying_since"] != inc.StateChangedAt.UTC().Format(time.RFC3339) ||
					p["signal_source"] != string(types.SourceNodeHealth) || p["signal_class"] != string(inc.Class) ||
					p["signal_gpu_uuid"] != inc.Target.GPUUUID || got[0].FromState != types.StateVerifying || got[0].ToState != types.StateVerifying ||
					!strings.HasSuffix(got[0].Result, "It is recorded here and does not count as a recurrence") {
					t.Fatalf("recorded %+v: %s", p, got[0].Result)
				}
				all, err := st.ListIncidents(context.Background(), store.IncidentFilter{Node: inc.Target.Node})
				if err != nil {
					t.Fatal(err)
				}
				if len(all) != 1 {
					t.Fatalf("%d incidents on %s, want the one verifying", len(all), inc.Target.Node)
				}
			})
		}
	}
}

// A condition renewed before the step is recorded; once the detector on
// the repaired machine renews it with the fault, the verification fails. The
// report before it does not hide the fault coming back.
func TestConditionRenewedWithTheFaultAfterTheStepIsARecurrence(t *testing.T) {
	for route, r := range healthRoutes {
		t.Run(route, func(t *testing.T) {
			c, st, plat, clock, inc := verifyingHealthFixture(t, r)
			plat.set(r.node(inc.StateChangedAt.Add(-3 * time.Minute)))
			after, entries := pollAndVerify(t, c, st, clock, inc.ID, 3)
			if !untouched(inc, after) || len(signalsBeforeStep(entries)) != 1 {
				t.Fatalf("state %s, signals %d: want the condition from before the step recorded once%s", after.State, after.SignalSeen, dump(entries))
			}

			plat.set(r.node(clock.Now()))
			after, entries = pollAndVerify(t, c, st, clock, inc.ID, 1)
			if after.State != types.StateEvaluating || after.Playbook != r.next || after.Attempt != 2 || !escalatedOnRecurrence(entries, r.playbook, r.next) {
				t.Fatalf("state %s, playbook %s, attempt %d: want the verification failed on the renewed condition%s",
					after.State, after.Playbook, after.Attempt, dump(entries))
			}
		})
	}
}

// Only a verification is compared with the heartbeat: while the step runs,
// node health's report joins the incident as it always has.
func TestConditionRenewedBeforeTheStepJoinsAnIncidentNotVerifying(t *testing.T) {
	r := healthRoutes["node incident"]
	c, st, plat, clock, inc := verifyingHealthFixture(t, r)
	ctx := context.Background()
	running, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	running.State = types.StateExecuting
	if err := st.UpdateIncident(ctx, running); err != nil {
		t.Fatal(err)
	}
	plat.set(r.node(inc.StateChangedAt.Add(-3 * time.Minute)))
	for range 3 {
		c.pollNodeHealth(ctx)
		clock.Advance(10 * time.Second)
	}
	after, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := st.AuditTrail(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.SignalSeen != inc.SignalSeen+1 || len(signalsBeforeStep(entries)) != 0 {
		t.Fatalf("signals %d: want the report joined as before%s", after.SignalSeen, dump(entries))
	}
}

// Node health reports the condition on every read until the detector renews
// it: it is recorded once while the incident verifies one step, and once
// more when the incident verifies the next.
func TestSignalBeforeStepIsRecordedOncePerVerification(t *testing.T) {
	r := healthRoutes["node incident"]
	c, st, plat, clock, inc := verifyingHealthFixture(t, r)
	ctx := context.Background()
	plat.set(r.node(inc.StateChangedAt.Add(-3 * time.Minute)))
	if _, entries := pollAndVerify(t, c, st, clock, inc.ID, 6); len(signalsBeforeStep(entries)) != 1 {
		t.Fatalf("want one record while the step verifies%s", dump(entries))
	}

	next, err := st.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	next.StateChangedAt = time.Now()
	next.UpdatedAt = next.StateChangedAt
	if err := st.UpdateIncident(ctx, next); err != nil {
		t.Fatal(err)
	}
	after, entries := pollAndVerify(t, c, st, clock, inc.ID, 6)
	got := signalsBeforeStep(entries)
	if after.State != types.StateVerifying || len(got) != 2 || got[1].Params["verifying_since"] != next.StateChangedAt.UTC().Format(time.RFC3339) {
		t.Fatalf("state %s, %d records: want one more for the next step%s", after.State, len(got), dump(entries))
	}
}

// A source that sets a condition and never renews it leaves its heartbeat at
// the transition, before the step. Node health's report of it is recorded
// on the incident while the condition is fresh, and the condition is unknown
// ten minutes after that heartbeat. Neither fails the verification: from
// such a source, only a new transition shows the fault coming back.
func TestConditionNeverRenewedIsRecordedAndThenUnknown(t *testing.T) {
	for route, r := range healthRoutes {
		t.Run(route, func(t *testing.T) {
			c, st, plat, clock, inc := verifyingHealthFixture(t, r)
			set := inc.StateChangedAt.Add(-3 * time.Minute)
			node := r.node(set)
			node.Conditions[0].LastTransitionTime = set
			plat.set(node)
			after, entries := pollAndVerify(t, c, st, clock, inc.ID, 3)
			if !untouched(inc, after) || len(signalsBeforeStep(entries)) != 1 {
				t.Fatalf("state %s, signals %d: want the condition recorded once%s", after.State, after.SignalSeen, dump(entries))
			}

			clock.Advance(set.Add(10 * time.Minute).Sub(clock.Now()))
			after, entries = pollAndVerify(t, c, st, clock, inc.ID, 6)
			c.health.mu.Lock()
			state := c.health.latest[nodeHealthSource{}.name()+"/"+node.Node].State
			c.health.mu.Unlock()
			if state != nodehealth.StateUnknown {
				t.Fatalf("node health %s, want unknown once the heartbeat is ten minutes old", state)
			}
			if !untouched(inc, after) || len(signalsBeforeStep(entries)) != 1 {
				t.Fatalf("state %s, signals %d, %d records: want the incident verifying as before%s",
					after.State, after.SignalSeen, len(signalsBeforeStep(entries)), dump(entries))
			}
		})
	}
}

// A report without its condition's heartbeat, one whose heartbeat cannot be
// read, and a signal from another source count as they always have: while
// the incident verifies the step, each fails the verification. That holds
// down either path of ingest: a signal straight from its source, and an
// agent event through the outbox.
func TestSignalWithoutTheConditionsHeartbeatIsARecurrence(t *testing.T) {
	verifying := time.Now().Add(-time.Minute)
	before := verifying.Add(-3 * time.Minute)
	nodeHealth := func(source string, heartbeat time.Time, evidence string) func(*Controller) error {
		return func(c *Controller) error {
			sig := healthSignal(source, nodehealth.NodeHealth{Node: "node-a"}, nodehealth.Observation{Profile: "nvidia",
				Rule: "eks-node-monitoring", State: nodehealth.StateFault, Class: types.ClassECCDBE,
				Key: "condition:AcceleratedHardwareReady=False", Reason: "NvidiaDoubleBitError", Heartbeat: heartbeat}, time.Now())
			sig.Target = types.Target{Node: "node-a", GPUUUID: "GPU-1"}
			if evidence != "" {
				sig.Evidence["heartbeat"] = evidence
			}
			return c.ingest(context.Background(), sig)
		}
	}
	cases := []struct {
		name   string
		class  types.ProblemClass
		ingest func(*Controller) error
		// recorded is the one report taken as from before the step.
		recorded bool
	}{
		{"node health renewed before the step", types.ClassECCDBE, nodeHealth("kubernetes-node", before, ""), true},
		{"node health without a heartbeat", types.ClassECCDBE, nodeHealth("cloud-monitoring", time.Time{}, ""), false},
		{"node health whose heartbeat cannot be read", types.ClassECCDBE, nodeHealth("kubernetes-node", time.Time{}, "four minutes ago"), false},
		{"an alert naming a heartbeat", types.ClassECCDBE, func(c *Controller) error {
			sig, _ := detect.SignalFromAlert(detect.Alert{Status: "firing", StartsAt: verifying.Add(time.Second),
				Labels:      map[string]string{"alertname": "GpuDoubleBitEccVolatile", "node": "node-a", "UUID": "GPU-1", "gpu": "0"},
				Annotations: map[string]string{"heartbeat": before.UTC().Format(time.RFC3339)}})
			return c.ingest(context.Background(), sig)
		}, false},
		{"an agent event through the outbox", types.ClassFellOffBus, sendXID79, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st, _ := miniController(t, ladder(t, "reset", "agent.gpu_reset", "reboot", "agent.reboot"))
			ctx := context.Background()
			opened := verifying.Add(-20 * time.Minute)
			inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a", GPUUUID: "GPU-1"}, Class: tc.class,
				State: types.StateVerifying, Playbook: "reset", Attempt: 1, SignalSeen: 1,
				OpenedAt: opened, UpdatedAt: verifying, StateChangedAt: verifying, LastSignalAt: opened}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := tc.ingest(c); err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, mustIncident(t, st, inc.ID)); err != nil {
				t.Fatal(err)
			}

			after := mustIncident(t, st, inc.ID)
			entries := trail(t, st, inc.ID)
			if tc.recorded {
				if !untouched(inc, after) || len(signalsBeforeStep(entries)) != 1 {
					t.Fatalf("state %s, signals %d: want the report recorded%s", after.State, after.SignalSeen, dump(entries))
				}
				return
			}
			if after.State != types.StateEvaluating || after.Playbook != "reboot" || after.Attempt != 2 ||
				!escalatedOnRecurrence(entries, "reset", "reboot") || len(signalsBeforeStep(entries)) != 0 {
				t.Fatalf("state %s, playbook %s, attempt %d: want the verification failed as before%s",
					after.State, after.Playbook, after.Attempt, dump(entries))
			}
		})
	}
}
