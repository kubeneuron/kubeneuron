// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The suggested approve carries the preview digest the notification showed,
// so running it approves exactly that preview and a recompute in between is
// refused; without a preview it pins the round alone.
func TestApproveHintCarriesTheDigestItShowed(t *testing.T) {
	inc := &types.Incident{ID: "inc-1", ApprovalEpoch: 3}
	if got := ApproveHint(inc, ApprovalContext{}); got != "approve with: kubeneuronctl approve inc-1 --round 3" {
		t.Fatalf("hint without a preview = %q", got)
	}
	if got := ApproveHint(inc, ApprovalContext{ImpactSummary: "2 workloads", ImpactDigest: "sha256:abc"}); got != "approve with: kubeneuronctl approve inc-1 --round 3 --impact-digest sha256:abc" {
		t.Fatalf("hint with a preview = %q", got)
	}
}

// The deadline in an approval request is RFC 3339 in UTC, to the second, in
// every channel and in incidents show alike.
func TestGuidanceGivesTheDeadlineInUTCToTheSecond(t *testing.T) {
	deadline := time.Date(2026, 11, 24, 14, 0, 0, 123456789, time.FixedZone("EET", 2*60*60))
	want := "Step reboot does not run until someone approves it. Without a decision by 2026-11-24T12:00:00Z, the step will not run. Reject stops this repair; the incident then waits for the operator."
	if got := (ApprovalContext{Deadline: deadline}).Guidance("reboot"); got != want {
		t.Fatalf("guidance = %q, want %q", got, want)
	}
	if got := (ApprovalContext{}).Guidance("reboot"); got != "Step reboot does not run until someone approves it. Reject stops this repair; the incident then waits for the operator." {
		t.Fatalf("guidance without a deadline = %q", got)
	}
}
