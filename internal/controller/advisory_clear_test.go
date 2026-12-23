// SPDX-License-Identifier: Apache-2.0

package controller

// Withdrawing the notices that no longer stand (checkpoint_clear.go).

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func noticeStamp(name, incident string, round int) platform.StampedWorkload {
	s := stampOf(name, incident)
	s.Round = round
	return s
}

func switchAdvisories(c *Controller, on bool) {
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint.Advisory.Enabled = on })
}

func setApprovalRound(t *testing.T, c *Controller, id string, round int) {
	t.Helper()
	inc, err := c.store.GetIncident(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	inc.State, inc.ApprovalEpoch = types.StateAwaitingApproval, round
	if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

func assertNotWithdrawn(t *testing.T, plat *checkpointPlatform) {
	t.Helper()
	for _, call := range plat.Calls() {
		if strings.HasPrefix(call, "withdraw ") {
			t.Fatalf("%q, want no withdrawal", call)
		}
	}
}

func withdrawalRows(t *testing.T, c *Controller, incident string) []string {
	t.Helper()
	trail, err := c.store.AuditTrail(t.Context(), incident)
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, e := range trail {
		if e.Action == auditActionAdvisoryWithdraw {
			rows = append(rows, e.Result)
		}
	}
	return rows
}

// An approved round leaves its notice standing. If the workload is still there
// when the incident ends, or goes to a person, the notice is withdrawn then.
// This process knows of neither notice, as after a restart.
func TestAdvisoryIsWithdrawnWhenTheIncidentStops(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateResolved, types.StateExpired, types.StateSuperseded, types.StateNeedsHuman,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
			plat.stamp(noticeStamp("a", fixtureIncidentID, 2))
			plat.stamp(noticeStamp("b", fixtureIncidentID, 2))
			setIncidentState(t, c, fixtureIncidentID, state)
			before := snapshotAdvisories()
			if !c.clearCheckpointStamps(t.Context()) {
				t.Fatal("the pass did not see every notice")
			}
			assertStamps(t, plat)
			assertNotCleared(t, plat)
			assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 2})
			rows := withdrawalRows(t, c, fixtureIncidentID)
			if len(rows) != 1 || !strings.HasPrefix(rows[0], "round 2: withdrew 2 advisory notice(s) ") ||
				!strings.Contains(rows[0], "training/a") || !strings.Contains(rows[0], "training/b") {
				t.Fatalf("audit rows = %q, want one for both workloads", rows)
			}
			c.clearCheckpointStamps(t.Context())
			if again := withdrawalRows(t, c, fixtureIncidentID); len(again) != 1 {
				t.Fatalf("a pass with nothing to do wrote audit rows: %q", again)
			}
		})
	}
}

func TestAdvisoryStaysWhileTheIncidentGoesOn(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
			setApprovalRound(t, c, fixtureIncidentID, 1)
			setIncidentState(t, c, fixtureIncidentID, state)
			plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
			if !c.clearCheckpointStamps(t.Context()) {
				t.Fatal("the pass did not see every notice")
			}
			assertStamps(t, plat, noticeStamp("train", fixtureIncidentID, 1))
			assertNotWithdrawn(t, plat)
		})
	}
}

// The notice of an earlier round stands on when the incident waits in a later
// one that has no disruption ahead: that round writes no notice of its own.
func TestAdvisoryOfAnEarlierRoundIsWithdrawn(t *testing.T) {
	harmless := &playbook.Playbook{Name: "gated", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	}}
	for name, tc := range map[string]struct {
		book  *playbook.Playbook
		state types.IncidentState
		round int
		goes  bool
	}{
		"no disruption ahead":                  {harmless, types.StateAwaitingApproval, 2, true},
		"a disruption ahead":                   {gatedPlaybook(), types.StateAwaitingApproval, 2, false},
		"the round it waits in":                {harmless, types.StateAwaitingApproval, 1, false},
		"a round this controller never got to": {harmless, types.StateAwaitingApproval, 0, false},
		"a later round that was approved":      {harmless, types.StateExecuting, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, inc, _ := advisoryFixture(t, tc.book, plat, advisoryPolicy())
			setApprovalRound(t, c, inc.ID, tc.round)
			setIncidentState(t, c, inc.ID, tc.state)
			notice := noticeStamp("train", inc.ID, 1)
			plat.stamp(notice)
			plat.stamp(stampOf("train", inc.ID))
			c.clearCheckpointStamps(t.Context())
			if tc.goes {
				assertStamps(t, plat, stampOf("train", inc.ID))
				return
			}
			assertStamps(t, plat, stampOf("train", inc.ID), notice)
			assertNotWithdrawn(t, plat)
		})
	}
}

// With advisories off and coordination on, every notice of this installation
// is withdrawn at once, and nothing else changes. The notices of an incident
// this store does not know, and of one that only simulates, stay.
func TestAdvisoriesAreWithdrawnWhenSwitchedOff(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
	now := time.Now()
	if err := c.store.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-sim", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateExecuting,
		DryRun: true, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	setApprovalRound(t, c, fixtureIncidentID, 1)
	kept := []platform.StampedWorkload{
		noticeStamp("foreign", "inc-other-installation", 1), noticeStamp("simulated", "inc-sim", 1), stampOf("train", fixtureIncidentID),
	}
	for _, s := range kept {
		plat.stamp(s)
	}
	plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
	before := snapshotAdvisories()
	reads := &countedStore{Store: c.store}
	c.store = reads

	switchAdvisories(c, false)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, kept...)
	if reads.incidents != 1 {
		t.Fatalf("%d incidents read again, want the one of the notice", reads.incidents)
	}
	assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 1})
	if rows := withdrawalRows(t, c, fixtureIncidentID); len(rows) != 1 || rows[0] != "round 1: withdrew 1 advisory notice(s) training/train" {
		t.Fatalf("audit rows = %q", rows)
	}
}

// countedStore counts the reads of a single incident.
type countedStore struct {
	store.Store
	incidents int
}

func (s *countedStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	s.incidents++
	return s.Store.GetIncident(ctx, id)
}

// A configuration that is about to be replaced does not withdraw anything, and
// neither does one that was switched on again before the write.
func TestAdvisoriesStayUnlessTheyAreSwitchedOffForGood(t *testing.T) {
	notice := noticeStamp("train", fixtureIncidentID, 1)
	for name, maps := range map[string][]*corev1.ConfigMap{
		"newer configuration not loaded": {{
			ObjectMeta: metav1.ObjectMeta{Name: "fleet" + runtimeConfigSuffix, Namespace: "kube-neuron"},
			Data:       map[string]string{"config-digest": "newer"},
		}},
		"published configuration unreadable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
			setApprovalRound(t, c, fixtureIncidentID, 1)
			plat.stamp(notice)
			kube := fake.NewClientset()
			for _, cm := range maps {
				if err := kube.Tracker().Add(cm); err != nil {
					t.Fatal(err)
				}
			}
			c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "fleet")
			switchAdvisories(c, false)
			if seen := c.clearCheckpointStamps(t.Context()); seen != (maps != nil) {
				t.Errorf("seen = %v", seen)
			}
			assertStamps(t, plat, notice)
			assertNotWithdrawn(t, plat)
		})
	}
	t.Run("switched on again", func(t *testing.T) {
		plat := &checkpointPlatform{}
		c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
		setApprovalRound(t, c, fixtureIncidentID, 1)
		plat.stamp(noticeStamp("a", fixtureIncidentID, 1))
		plat.stamp(noticeStamp("b", fixtureIncidentID, 1))
		plat.clear = func(platform.StampedWorkload, int) error {
			switchAdvisories(c, true)
			return nil
		}
		switchAdvisories(c, false)
		c.clearCheckpointStamps(t.Context())
		if left := plat.stamps(); len(left) != 1 {
			t.Fatalf("notices on workloads = %v, want the one the pass had not reached", left)
		}
	})
}

// The last pass after coordination was switched off withdraws the notices of
// open incidents too, and reports only once both are done: requests and
// notices.
func TestSwitchOffWithdrawsEveryAdvisory(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same process", true: "after a restart"}[restart], func(t *testing.T) {
			plat := &checkpointPlatform{}
			broken := true
			plat.clear = func(s platform.StampedWorkload, _ int) error {
				if broken && s.Round > 0 {
					return errors.New("the API server does not answer")
				}
				return nil
			}
			c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
			setApprovalRound(t, c, fixtureIncidentID, 3)
			foreign, notice := noticeStamp("foreign", "inc-other-installation", 1), noticeStamp("train", fixtureIncidentID, 3)
			plat.stamp(foreign)
			plat.stamp(notice)
			plat.stamp(stampOf("train", fixtureIncidentID))

			c.finishCheckpointCoordination(t.Context())
			assertStamps(t, plat, foreign, notice)
			assertReported(t, kube, "")
			if rows := withdrawalRows(t, c, fixtureIncidentID); len(rows) != 0 {
				t.Fatalf("a failed withdrawal is in the audit trail: %q", rows)
			}

			if restart {
				c.checkpointStamps = checkpointStamps{}
			}
			broken = false
			before := snapshotAdvisories()
			c.finishCheckpointCoordination(t.Context())
			assertStamps(t, plat, foreign)
			assertReported(t, kube, firstSwitchOff)
			assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 1})
			if rows := withdrawalRows(t, c, fixtureIncidentID); len(rows) != 1 || rows[0] != "round 3: withdrew 1 advisory notice(s) training/train" {
				t.Fatalf("audit rows = %q", rows)
			}
		})
	}
}

// The attempt at the end of a round can fail. The janitor pass repeats it,
// logs the failure once, and forgets a workload that is gone without saying
// that it withdrew anything there.
func TestFailedAdvisoryWithdrawalIsRetried(t *testing.T) {
	plat := &checkpointPlatform{basePlatform: basePlatform{workloads: []platform.Workload{optedIn("gone", true), optedIn("train", true)}}}
	c, inc, _ := advisoryFixture(t, gatedPlaybook(), plat, advisoryPolicy())
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.clearCheckpointStamps(t.Context())
	fresh := park(t, c, inc)
	assertStamps(t, plat, noticeStamp("gone", inc.ID, 1), noticeStamp("train", inc.ID, 1))
	plat.mu.Lock()
	plat.listErr = errors.New("apiserver down")
	plat.mu.Unlock()
	if err := c.DecideApproval(context.Background(), inc.ID, "alice", "cli", types.ApprovalRejected, fresh.ApprovalEpoch, "", ""); err != nil {
		t.Fatal(err)
	}
	unreachable := snapshotAdvisories()[checkpoint.AdvisoryUnreachable]
	c.reconcile(context.Background())
	eventually(t, "the failed attempt", func() bool {
		return snapshotAdvisories()[checkpoint.AdvisoryUnreachable] == unreachable+1
	})

	plat.mu.Lock()
	delete(plat.stamped, noticeStamp("gone", inc.ID, 1))
	plat.mu.Unlock()
	plat.clear = func(s platform.StampedWorkload, attempt int) error {
		if s.Name == "train" && attempt < 3 {
			return errors.New("pods is forbidden")
		}
		return nil
	}
	for range 4 {
		if !c.clearCheckpointStamps(t.Context()) {
			t.Fatal("a failed withdrawal kept store retention waiting")
		}
	}
	assertStamps(t, plat)
	if n := plat.clears[noticeStamp("train", inc.ID, 1)]; n != 3 {
		t.Fatalf("%d withdrawals, want no more after the one that worked", n)
	}
	if n := plat.clears[noticeStamp("gone", inc.ID, 1)]; n != 1 {
		t.Fatalf("looked %d times at a workload that is gone, want once", n)
	}
	if n := strings.Count(logs.String(), "could not withdraw a notice"); n != 1 {
		t.Fatalf("logged the failure %d times, want once:\n%s", n, logs.String())
	}
	var named []string
	for _, row := range withdrawalRows(t, c, inc.ID) {
		if strings.Contains(row, ": withdrew 1 advisory notice(s) training/train") {
			named = append(named, row)
		}
		if strings.Contains(row, "training/gone") {
			t.Fatalf("the audit names a workload that was gone: %q", row)
		}
	}
	if len(named) != 1 {
		t.Fatalf("audit rows of the withdrawal = %q, want one", named)
	}
}

// A round that started before the switch was turned off, or whose budget is
// spent, writes no notice.
func TestNoAdvisoryAfterTheSwitchOff(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx    context.Context
		change func(*Controller)
		want   error
	}{
		"advisories off":   {t.Context(), func(c *Controller) { switchAdvisories(c, false) }, errAdvisoriesSwitchedOff},
		"coordination off": {t.Context(), func(c *Controller) { switchCoordination(c, false) }, errAdvisoriesSwitchedOff},
		"budget spent":     {ended, func(*Controller) {}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, inc, clock := checkpointFixture(t, plat, advisoryPolicy())
			tc.change(c)
			err := c.stampAdvisory(tc.ctx, plat, advisoryPolicy(), "n1", optedIn("train", true),
				checkpoint.Advisory{IncidentID: inc.ID, Round: 1, AdvisedAt: clock.Now()})
			if !errors.Is(err, tc.want) || len(plat.Calls()) != 0 {
				t.Fatalf("err = %v, calls = %v; want %v and none", err, plat.Calls(), tc.want)
			}
		})
	}
}

// A notice under way holds the report back, like a request.
func TestCleanupIsNotReportedDuringAnAdvisory(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, kube := cleanupFixture(t, plat, firstSwitchOff)
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint = advisoryPolicy() })
	writing, finish := make(chan struct{}), make(chan struct{})
	plat.advise = func(platform.Workload, checkpoint.Advisory) error {
		close(writing)
		<-finish
		return nil
	}
	written := make(chan error, 1)
	go func() {
		written <- c.stampAdvisory(context.Background(), plat, advisoryPolicy(), "n1", optedIn("train", true),
			checkpoint.Advisory{IncidentID: inc.ID, Round: 1, AdvisedAt: time.Now()})
	}()
	<-writing
	switchCoordination(c, false)
	c.finishCheckpointCoordination(t.Context())
	assertReported(t, kube, "")
	close(finish)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	c.finishCheckpointCoordination(t.Context())
	assertStamps(t, plat)
	assertReported(t, kube, firstSwitchOff)
}

// What outlives an earlier round is the notice. The request of an incident that
// waits for approval is still over only with the incident.
func TestLaterRoundIsNotTheEndOfACheckpointRequest(t *testing.T) {
	book := &playbook.Playbook{Name: "gated", Target: "node", Steps: []playbook.Step{
		{Name: "reboot", Action: "agent.reboot", Approval: "required"},
	}}
	c, inc, _ := advisoryFixture(t, book, &checkpointPlatform{}, advisoryPolicy())
	setApprovalRound(t, c, inc.ID, 2)
	stored, err := c.store.GetIncident(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	for stamp, want := range map[platform.StampedWorkload]bool{
		stampOf("train", inc.ID): false, noticeStamp("train", inc.ID, 1): true,
	} {
		if over, err := c.checkpointStampOver(t.Context(), stamp, stored); err != nil || over != want {
			t.Errorf("round %d: over = %v, %v; want %v", stamp.Round, over, err, want)
		}
	}
}

// Advisories that are switched off end the notices, not the request of a cloud
// interruption that a person took over.
func TestAdvisorySwitchOffKeepsTheRequestOfACloudInterruption(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, advisoryPolicy())
	now := time.Now()
	inc := &types.Incident{
		ID: "inc-cloud", Target: types.Target{Node: "n2"}, Class: types.ClassCloudInterruption, State: types.StateNeedsHuman,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.store.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	c.recordWarning(t.Context(), inc, interruptionNotice{}, clock.Now(), clock.Now().Add(time.Minute), 1, "asked")
	setApprovalRound(t, c, fixtureIncidentID, 1)
	plat.stamp(stampOf("train", inc.ID))
	plat.stamp(noticeStamp("other", fixtureIncidentID, 1))
	before := snapshotAdvisories()

	switchAdvisories(c, false)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stampOf("train", inc.ID))
	assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 1})
	clock.Advance(time.Minute)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
	assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 1})
}

// The published configuration is read only when a notice may have to go.
func TestPublishedConfigIsReadOnlyForANoticeThatMayHaveToGo(t *testing.T) {
	for name, tc := range map[string]struct {
		on    bool
		stamp platform.StampedWorkload
		reads int
	}{
		"advisories on":        {true, noticeStamp("train", fixtureIncidentID, 1), 0},
		"off, only a request":  {false, stampOf("train", fixtureIncidentID), 0},
		"off, notice standing": {false, noticeStamp("train", fixtureIncidentID, 1), 1},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
			setApprovalRound(t, c, fixtureIncidentID, 1)
			plat.stamp(tc.stamp)
			kube := fake.NewClientset()
			c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "fleet")
			switchAdvisories(c, tc.on)
			c.clearCheckpointStamps(t.Context())
			if got := len(kube.Actions()); got != tc.reads {
				t.Fatalf("%d reads of the published configuration, want %d", got, tc.reads)
			}
		})
	}
}

// A withdrawal that failed is repeated even after retention removed the
// incident. There is no trail left to write it to.
func TestFailedAdvisoryWithdrawalOutlivesTheIncident(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.clear = func(_ platform.StampedWorkload, attempt int) error {
		if attempt == 1 {
			return errors.New("pods is forbidden")
		}
		return nil
	}
	c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
	kept := c.store
	plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, noticeStamp("train", fixtureIncidentID, 1))
	before := snapshotAdvisories()
	c.store = &forgetfulStore{Store: kept}
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
	assertAdvisories(t, before, advisoryCounts{checkpoint.AdvisoryWithdrawn: 1})
	c.store = kept
	if rows := withdrawalRows(t, c, fixtureIncidentID); len(rows) != 0 {
		t.Fatalf("audit rows = %q, want none", rows)
	}
}

// A request and a notice of one incident on one workload are two failures, and
// each is logged once.
func TestFailedRequestAndNoticeAreBothLogged(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.clear = func(platform.StampedWorkload, int) error { return errors.New("pods is forbidden") }
	c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	plat.stamp(stampOf("train", fixtureIncidentID))
	plat.stamp(noticeStamp("train", fixtureIncidentID, 1))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	c.clearCheckpointStamps(t.Context())
	for _, text := range []string{"could not remove a request", "could not withdraw a notice"} {
		if n := strings.Count(logs.String(), text); n != 1 {
			t.Errorf("%q logged %d times, want once:\n%s", text, n, logs.String())
		}
	}
}
