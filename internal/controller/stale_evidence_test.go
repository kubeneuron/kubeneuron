// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The tests below reproduce evidence older than a repair counting as the
// fault coming back while the repair is verified. They pin what happens
// today: the verification fails and the ladder climbs to the next playbook.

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

// A node problem detector renews its condition every few minutes, and node
// health takes the condition as current for ten minutes after the last
// renewal. The node reboots to repair the fault; until the detector on the
// rebooted node renews the condition, the Node keeps what it wrote before
// the reboot. Node health reports that fault again while the incident
// verifies the reboot: the verification fails, and the ladder climbs to the
// replacement, although the condition was last renewed before the reboot. A
// condition renewed after the reboot with the fault is the fault coming back,
// and one not renewed for ten minutes is not read as a fault.
func TestConditionRenewedBeforeTheRebootFailsItsVerification(t *testing.T) {
	cases := []struct {
		name string
		// renewed is how long before the reboot ended the detector last
		// renewed the condition; negative is after.
		renewed  time.Duration
		escalate bool
	}{
		{"renewed before the reboot", 3 * time.Minute, true},
		{"renewed after the reboot", -30 * time.Second, true},
		{"not renewed for ten minutes", 10 * time.Minute, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, st, plat, clock := healthFixture(t)
			ctx := context.Background()
			// One timeline: node health reads with the fake clock, and the
			// incident's times come from time.Now.
			clock.Advance(time.Since(clock.Now()))
			c.SetEngine(ladder(t, "reboot", "agent.reboot", "replace", "platform.replace_node"))
			reboot := clock.Now().Add(-time.Minute)
			opened := reboot.Add(-20 * time.Minute)
			inc := &types.Incident{ID: "trn", Target: types.Target{Node: "trn-1"}, Class: types.ClassAcceleratorFault,
				State: types.StateVerifying, Playbook: "reboot", Attempt: 1, SignalSeen: 1,
				OpenedAt: opened, UpdatedAt: reboot, StateChangedAt: reboot, LastSignalAt: opened}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			node := neuronNode(clock, "True", neuronDMA)
			node.Conditions[0].LastHeartbeatTime = reboot.Add(-tc.renewed)
			plat.set(node)
			for range 6 {
				c.pollNodeHealth(ctx)
				clock.Advance(10 * time.Second)
			}
			current, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.advance(ctx, current); err != nil {
				t.Fatal(err)
			}

			after, err := st.GetIncident(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := st.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			escalated := after.State == types.StateEvaluating && after.Playbook == "replace" && after.Attempt == 2 &&
				escalatedOnRecurrence(entries, "reboot", "replace")
			if escalated != tc.escalate || !tc.escalate && after.State != types.StateVerifying {
				t.Fatalf("state %s, playbook %s, attempt %d: want escalated %v%s", after.State, after.Playbook, after.Attempt, tc.escalate, dump(entries))
			}
		})
	}
}
