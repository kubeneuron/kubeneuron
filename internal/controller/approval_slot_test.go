// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func approvedCordons(t *testing.T, n int) *waitingFleet {
	t.Helper()
	book := &playbook.Playbook{Name: "wait", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon", Approval: "required"},
	}}
	f := newWaitingFleet(t, ladderEngine(t, recoverymode.Approval, recoverymode.RemoveFirst, true, book), book.Name, 0)
	f.incidents = f.incidents[:n]
	// An unread health source would hold the step before the real gate.
	f.c.health.read = make(map[string]bool)
	for _, source := range f.c.healthSources() {
		f.c.health.read[source.name()] = true
	}
	f.seed(t)
	for _, inc := range f.incidents {
		approveRound(t, f.c, f.st, inc.ID)
		inc.State = types.StateAwaitingApproval
	}
	return f
}

func fillApprovalSlot(t *testing.T, c *Controller) func() {
	t.Helper()
	rc := *c.runtimeConfig(t.Context())
	limits := *rc.SafetyLimits
	limits.MaxConcurrentRemediations = 1
	rc.SafetyLimits = &limits
	if err := c.InstallRuntimeConfig(rc); err != nil {
		t.Fatal(err)
	}
	occupied := types.Target{Node: "occupied"}
	c.gate.OccupyRemediation(occupied)
	return func() { c.gate.ReleaseRemediation(occupied) }
}

func TestApprovedStepsBehindFullSlot(t *testing.T) {
	for _, n := range []int{3, 50} {
		for _, tc := range []struct{ mode, digest, want string }{
			{"matching", "newer", "the limit on targets in repair at once is reached"},
			{"mismatch", "older", "the controller has not yet loaded the published configuration"},
			{"denied", "newer", "the published configuration cannot be read"},
		} {
			t.Run(fmt.Sprintf("%s/%d", tc.mode, n), func(t *testing.T) {
				f := approvedCordons(t, n)
				f.pendingConfig()
				loadDigest(t, f.c, tc.digest)
				f.denyConfig = tc.mode == "denied"
				fillApprovalSlot(t, f.c)
				f.checkPasses(t, f.c.reconcile, liveRequests{configGets: 1})
				for _, inc := range f.incidents {
					rows := heldRows(t, f.c, inc.ID)
					if len(rows) != 1 || !strings.Contains(rows[0].Result, tc.want) {
						t.Fatalf("%s: want one hold with %q, got %s", inc.ID, tc.want, parkReason(t, f.st, inc.ID))
					}
				}
			})
		}
	}
}

func TestApprovedStepOutsideSelectorWaitsForSlot(t *testing.T) {
	f := approvedCordons(t, 1)
	f.pendingConfig()
	loadDigest(t, f.c, "newer")
	f.c.SetDestructiveNodeSelector(map[string]string{"pool": "other"})
	release := fillApprovalSlot(t, f.c)
	f.checkPasses(t, f.c.reconcile, liveRequests{configGets: 1})
	f.wantReason(t, "the limit on targets in repair at once is reached")
	release()
	f.c.reconcile(t.Context())
	inc := mustIncident(t, f.st, f.incidents[0].ID)
	if inc.State != types.StateNeedsHuman {
		t.Fatalf("after release: %s", inc.State)
	}
	f.wantReason(t, "outside the nodes where this installation allows disruptive actions")
}

// Another incident already saw the loaded digest in this pass. Publish
// DryRun before visiting this approval and count only the new reads.
func switchApprovalPublication(t *testing.T, c *Controller, inc *types.Incident, wantReads int) {
	t.Helper()
	ctx := t.Context()
	epoch := inc.ApprovalEpoch
	starts := len(stepStarts(t, c, inc.ID))
	kube := fake.NewSimpleClientset()
	c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
	loadDigest(t, c, "enabled")
	publishDigest(t, kube, "enabled")
	c.facts.begin()
	defer c.facts.end()
	if digest, err := c.published.digest(ctx, c.facts.current()); err != nil || digest != "enabled" {
		t.Fatalf("initial publication: %q, %v", digest, err)
	}
	publishDigest(t, kube, "dry-run")
	kube.ClearActions()
	if err := c.advance(ctx, inc); err != nil {
		t.Fatal(err)
	}
	if got := kube.Actions(); len(got) != wantReads || (wantReads == 1 && !got[0].Matches("get", "configmaps")) {
		t.Fatalf("want %d live checks, got %v", wantReads, got)
	}
	got, err := c.store.GetIncident(ctx, inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != types.StateAwaitingApproval || got.ApprovalEpoch != epoch || c.isInFlight(inc.ID) || len(stepStarts(t, c, inc.ID)) != starts {
		t.Fatalf("state %s, round %d", got.State, got.ApprovalEpoch)
	}
}

func TestApprovedStepAlreadyHoldsSlot(t *testing.T) {
	f, _ := lateHostToolingFixture(t)
	approveRound(t, f.c, f.st, "inc-late")
	inc := mustIncident(t, f.st, "inc-late")
	if !inc.RemediationSlotHeld {
		t.Fatal("expected the slot from the preceding drain")
	}
	// Only a held step can proceed while new reservations are blocked.
	f.c.gate.SetUncounted(true)
	switchApprovalPublication(t, f.c, inc, 1)
	if !mustIncident(t, f.st, inc.ID).RemediationSlotHeld {
		t.Fatal("publication hold released the earlier slot")
	}
}

func TestApprovedStepChecksPublicationWithFreeSlot(t *testing.T) {
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprintf("outside=%t", outside), func(t *testing.T) {
			f := approvedCordons(t, 1)
			if outside {
				// This would quarantine before the final step-start check.
				f.c.SetDestructiveNodeSelector(map[string]string{"pool": "other"})
			}
			switchApprovalPublication(t, f.c, mustIncident(t, f.st, f.incidents[0].ID), 1)
			f.wantReason(t, "the controller has not yet loaded the published configuration")
		})
	}
}

func TestApprovedStepChecksPublicationNextPassBehindFullSlot(t *testing.T) {
	f := approvedCordons(t, 1)
	fillApprovalSlot(t, f.c)
	id := f.incidents[0].ID
	switchApprovalPublication(t, f.c, mustIncident(t, f.st, id), 0)
	f.wantReason(t, "the limit on targets in repair at once is reached")
	// The next pass checks the publication again. Let a change of
	// reason through the one-minute hold row limit.
	ageHoldRow(f.c, id, holdRowInterval)
	f.c.reconcile(t.Context())
	rows := heldRows(t, f.c, id)
	if len(rows) != 2 || !strings.Contains(rows[1].Result, "the controller has not yet loaded the published configuration") {
		t.Fatalf("next pass: %s", parkReason(t, f.st, id))
	}
}

func TestApprovedStepMissingBehindFullSlot(t *testing.T) {
	f := approvedCordons(t, 1)
	rc := *f.c.runtimeConfig(t.Context())
	rc.Engine = engineWithDrain(t, recoverymode.Approval, "drain", "other")
	if err := f.c.InstallRuntimeConfig(rc); err != nil {
		t.Fatal(err)
	}
	fillApprovalSlot(t, f.c)
	switchApprovalPublication(t, f.c, mustIncident(t, f.st, f.incidents[0].ID), 1)
	loadDigest(t, f.c, "dry-run")
	f.c.reconcile(t.Context())
	if got := mustIncident(t, f.st, f.incidents[0].ID); got.State != types.StateNeedsHuman {
		t.Fatalf("missing step: %s", got.State)
	}
	f.wantReason(t, "could no longer find the step")
}

func TestWithdrawnResetBehindFullSlot(t *testing.T) {
	book := &playbook.Playbook{Name: "reset", Target: "gpu", Steps: []playbook.Step{
		{Name: "reset", Action: "agent.gpu_reset", Approval: "required"},
	}}
	f := newResetlessFixture(t, map[string]*playbook.Playbook{book.Name: book})
	f.report(t, time.Now().Add(-time.Hour), noReset)
	f.open(t, "inc-reset", book.Name, false)
	inc := f.advance(t, "inc-reset")
	if inc.State != types.StateAwaitingApproval || inc.RemediationSlotHeld {
		t.Fatal(inc.State)
	}
	f.report(t, time.Now(), noReset)
	if w, err := f.c.withdrawUnavailableReset(t.Context(), inc); err != nil || w == nil || w.Channel != types.ApprovalChannelResetUnavailable {
		t.Fatalf("withdrawal %v: %v", w, err)
	}
	fillApprovalSlot(t, f.c)
	switchApprovalPublication(t, f.c, inc, 1)
	loadDigest(t, f.c, "dry-run")
	if got := f.advance(t, inc.ID); got.State != types.StateNeedsHuman {
		t.Fatalf("withdrawal: %s", got.State)
	}
}

func TestApprovedStepNeedsNewRequest(t *testing.T) {
	for _, missing := range []bool{false, true} {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("missing=%t/full=%t", missing, full), func(t *testing.T) {
				f := approvedCordons(t, 1)
				id := f.incidents[0].ID
				before := mustIncident(t, f.st, id)
				if missing {
					if _, err := f.st.SQL.ExecContext(t.Context(), "DELETE FROM approvals WHERE incident_id=? AND decision=?", id, types.ApprovalRequested); err != nil {
						t.Fatal(err)
					}
				} else {
					book := &playbook.Playbook{Name: before.Playbook, Target: "node", Steps: []playbook.Step{
						{Name: "renamed", Action: "platform.cordon", Approval: "required"},
					}}
					f.c.SetEngine(ladderEngine(t, recoverymode.Approval, recoverymode.RemoveFirst, true, book))
				}
				if full {
					fillApprovalSlot(t, f.c)
				}
				switchApprovalPublication(t, f.c, before, 1)
				loadDigest(t, f.c, "dry-run")
				f.c.reconcile(t.Context())
				if got := mustIncident(t, f.st, id); got.State != types.StateAwaitingApproval || got.ApprovalEpoch != before.ApprovalEpoch+1 {
					t.Fatalf("new request: %s round %d", got.State, got.ApprovalEpoch)
				}
			})
		}
	}
}
