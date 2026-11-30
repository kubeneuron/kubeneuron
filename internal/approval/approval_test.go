// SPDX-License-Identifier: Apache-2.0

package approval

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestExpiredAnchorsToStateChange(t *testing.T) {
	m := New(nil, time.Hour)
	parked := time.Now().Add(-2 * time.Hour)

	inc := &types.Incident{
		State:          types.StateAwaitingApproval,
		StateChangedAt: parked,
		// A signal storm keeps bumping UpdatedAt; it must not postpone expiry.
		UpdatedAt: time.Now(),
	}
	if !m.Expired(inc) {
		t.Fatal("incident awaiting approval past TTL must be expired despite recent UpdatedAt")
	}

	fresh := &types.Incident{
		State:          types.StateAwaitingApproval,
		StateChangedAt: time.Now().Add(-time.Minute),
		UpdatedAt:      time.Now(),
	}
	if m.Expired(fresh) {
		t.Fatal("incident within TTL must not be expired")
	}

	other := &types.Incident{
		State:          types.StateExecuting,
		StateChangedAt: parked,
	}
	if m.Expired(other) {
		t.Fatal("only AWAITING_APPROVAL incidents can expire")
	}
}

func decideTestStore(t *testing.T) store.Store {
	t.Helper()
	s, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDecideRecordsOnlyForAwaitingApproval(t *testing.T) {
	st := decideTestStore(t)
	ctx := context.Background()
	now := time.Now()
	inc := &types.Incident{
		ID: "inc-1", Target: types.Target{Node: "n1", GPUUUID: "GPU-1"},
		Class: types.ClassECCDBE, State: types.StateAwaitingApproval,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := st.CreateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}

	m := New(st, time.Hour)
	if err := m.Decide(ctx, "inc-1", StepIdentity{StepName: "reboot", StepAction: "agent.reboot", PlaybookName: "pb", StepHash: "h"}, "alice", "api", types.ApprovalApproved, nil); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	recorded, err := st.LatestApproval(ctx, "inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Decision != types.ApprovalApproved || recorded.Actor != "alice" ||
		recorded.Channel != "api" || recorded.StepName != "reboot" ||
		recorded.StepAction != "agent.reboot" || recorded.PlaybookName != "pb" || recorded.StepHash != "h" {
		t.Fatalf("approval = %+v", recorded)
	}

	// A decision for an unknown incident fails loudly.
	if err := m.Decide(ctx, "missing", StepIdentity{StepName: "reboot"}, "alice", "api", types.ApprovalApproved, nil); err == nil {
		t.Fatal("decision for an unknown incident must fail")
	}

	// A decision for an incident not awaiting approval is rejected: nothing
	// is pending, so recording one would fabricate an audit trail entry.
	executing := &types.Incident{
		ID: "inc-2", Target: types.Target{Node: "n2", GPUUUID: "GPU-2"},
		Class: types.ClassECCDBE, State: types.StateExecuting,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := st.CreateIncident(ctx, executing); err != nil {
		t.Fatal(err)
	}
	if err := m.Decide(ctx, "inc-2", StepIdentity{StepName: "reboot"}, "alice", "api", types.ApprovalRejected, nil); err == nil {
		t.Fatal("decision outside AWAITING_APPROVAL must be rejected")
	}
	if _, err := st.LatestApproval(ctx, "inc-2"); err == nil {
		t.Fatal("rejected decision must not be recorded")
	}
}

// A decision made again after an unclear answer is refused with the decision
// already recorded: who made it, where and when, so the person can tell it is
// their own.
func TestAlreadyDecidedNamesTheRecordedDecision(t *testing.T) {
	at := time.Date(2026, 11, 30, 9, 15, 0, 0, time.UTC)
	err := AlreadyDecided{IncidentID: "inc-1", Round: 2, Prior: &types.Approval{
		Decision: types.ApprovalApproved, Actor: "alice", Channel: "cli", At: at}}
	want := "approval round 2 of inc-1 is already decided (approved by alice via cli at 2026-11-30T09:15:00Z); the first decision is final"
	if err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}
}

// A round the controller withdrew while the incident waits for its cloud
// provider says why the decision is not recorded and that none is needed.
func TestAlreadyDecidedNamesAWithdrawalForTheProvider(t *testing.T) {
	err := AlreadyDecided{IncidentID: "inc-1", Round: 2, Prior: &types.Approval{
		Decision: types.ApprovalWithdrawn, Actor: "system", Channel: types.ApprovalChannelProviderUnavailable}}
	want := "Approval round 2 of incident inc-1 was withdrawn: the step cannot run while the incident waits for its cloud provider. " +
		"Your decision was not recorded, and none is needed; when the step can run, a new request follows if it still needs approval. " +
		"To see why the incident waits, run kubeneuronctl incidents show inc-1"
	if err.Error() != want {
		t.Fatalf("got %q, want %q", err.Error(), want)
	}
}
