// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"testing"
	"time"
)

// The two texts for a health check that holds the node, with times that
// are not on a whole second (rounded up, never before the real time) and in
// another zone (printed in UTC). A queued check whose deadline is not after
// the evaluation time gets the past-deadline text; any other state, or no
// hold, gets the text for a node held by an incident or an action.
func TestHealthCheckHoldExplanation(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	kyiv := time.FixedZone("UTC+2", 2*60*60)
	held := "KubeNeuron did not find node gpu-a free for this request: an incident holds the node's repair slot, " +
		"or an action that the agent has taken is not finished. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents"
	passed := "Health check health-1 on node gpu-a passed its deadline without a result. " +
		"The agent can still report its result until 2026-09-05T13:00:15Z, and requests like this one are blocked for the node until then. " +
		"Send this request again after that time, or sooner if kubeneuronctl health-check show health-1 shows a result from the agent"
	cases := []struct {
		name string
		hold *HealthCheckHold
		want string
	}{
		{"no hold", nil, held},
		{"in progress", &HealthCheckHold{
			ID: "health-1", State: "queued",
			Deadline: time.Date(2026, 9, 5, 14, 10, 0, 1, kyiv), HeldUntil: now.Add(time.Hour),
		}, "Health check health-1 is in progress on node gpu-a; its deadline is 2026-09-05T12:10:01Z. " +
			"Send this request again when that check has ended: kubeneuronctl health-check show health-1"},
		{"timed out", &HealthCheckHold{
			ID: "health-1", State: "timed_out",
			Deadline: now.Add(-time.Minute), HeldUntil: time.Date(2026, 9, 5, 13, 0, 15, 0, time.UTC),
		}, "Health check health-1 on node gpu-a passed its deadline without a result. " +
			"The agent can still report its result until 2026-09-05T13:00:15Z, and requests like this one are blocked for the node until then. " +
			"Send this request again after that time, or sooner if kubeneuronctl health-check show health-1 shows a result from the agent"},
		// Still queued after its deadline: the controller has not marked it
		// timed_out yet. At the deadline itself it is no longer in progress.
		{"queued past its deadline", &HealthCheckHold{
			ID: "health-1", State: "queued",
			Deadline: now.Add(-time.Nanosecond), HeldUntil: time.Date(2026, 9, 5, 13, 0, 15, 0, time.UTC),
		}, passed},
		{"queued at its deadline", &HealthCheckHold{
			ID: "health-1", State: "queued",
			Deadline: now.In(kyiv), HeldUntil: time.Date(2026, 9, 5, 13, 0, 15, 0, time.UTC),
		}, passed},
		{"queued a nanosecond before its deadline", &HealthCheckHold{
			ID: "health-1", State: "queued",
			Deadline: now.Add(time.Nanosecond), HeldUntil: now.Add(time.Hour),
		}, "Health check health-1 is in progress on node gpu-a; its deadline is 2026-09-05T12:00:01Z. " +
			"Send this request again when that check has ended: kubeneuronctl health-check show health-1"},
		{"completed", &HealthCheckHold{ID: "health-1", State: "completed", Deadline: now, HeldUntil: now}, held},
	}
	for _, tc := range cases {
		s := testSnapshot(now)
		s.Request = Request{Class: ActionSimulate, AcceleratorAction: s.Request.AcceleratorAction, Scope: s.Request.Scope, TargetDeviceID: "GPU-a"}
		s.OwnershipConflict, s.HealthCheckHold = true, tc.hold
		result := Evaluate(s)
		if result.State != StateBlocked || len(result.ReasonCodes) != 1 || result.ReasonCodes[0] != ReasonSharedOwnershipConflict {
			t.Fatalf("%s: %s %v", tc.name, result.State, result.ReasonCodes)
		}
		if result.Explanation != tc.want {
			t.Errorf("%s: explanation\n%q\nwant\n%q", tc.name, result.Explanation, tc.want)
		}
	}

	// The hold is only read with the ownership reason: under another
	// reason it adds nothing.
	s := testSnapshot(now)
	s.IncidentConflict = true
	s.HealthCheckHold = &HealthCheckHold{ID: "health-1", State: "timed_out", Deadline: now, HeldUntil: now}
	if result := Evaluate(s); result.Explanation != "An incident for node gpu-a is not closed: its state is not RESOLVED, EXPIRED or SUPERSEDED. While that is so, this request is Blocked. To see the incidents: kubeneuronctl incidents" {
		t.Fatalf("incident conflict: %v %q", result.ReasonCodes, result.Explanation)
	}
}

func TestUTCSecondAfter(t *testing.T) {
	base := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in   time.Time
		want string
	}{
		{base, "2026-09-05T12:00:00Z"},
		{base.Add(time.Nanosecond), "2026-09-05T12:00:01Z"},
		{base.Add(999 * time.Millisecond), "2026-09-05T12:00:01Z"},
		{base.Add(-time.Nanosecond), "2026-09-05T12:00:00Z"},
		{base.In(time.FixedZone("UTC-5", -5*60*60)).Add(time.Millisecond), "2026-09-05T12:00:01Z"},
		{time.Date(2026, 12, 31, 23, 59, 59, 1, time.UTC), "2027-01-01T00:00:00Z"},
	} {
		if got := utcSecondAfter(tc.in); got != tc.want {
			t.Errorf("utcSecondAfter(%s) = %s, want %s", tc.in.Format(time.RFC3339Nano), got, tc.want)
		}
	}
}
