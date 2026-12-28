// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type modeReads struct {
	store.Store
	pages, trails int
	fail          bool
}

func (s *modeReads) DisplayStepResults(ctx context.Context, ids []string) (map[string][]string, map[string]bool, error) {
	s.pages++
	if s.fail {
		return nil, nil, errors.New("step outcomes unavailable")
	}
	return s.Store.DisplayStepResults(ctx, ids)
}

func (s *modeReads) AuditTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.trails++
	return s.Store.AuditTrail(ctx, id)
}

func TestRecordedStepMode(t *testing.T) {
	readinessStores(t, "records", func(t *testing.T, st failoverStore) {
		ctx := t.Context()
		now := time.Now()
		s := &modeReads{Store: st}
		c := &Controller{store: s}
		const action = "platform.cordon"
		live := auditStepOutcomeResult(action, false, true)
		dry := auditStepOutcomeResult(action, true, true)
		unknown := auditStepOutcomeResult(action, false, false)
		want := map[string]string{}
		for _, tc := range []struct {
			id, mode string
			results  []string
		}{
			{"empty", "not_recorded", nil},
			{"refused", "not_recorded", []string{auditStepNotStartedResult(action)}},
			{"legacy", "not_recorded", []string{auditExecutingResult(action)}},
			{"start", "not_recorded", []string{auditStepStartResult(action)}},
			{"live", "live", []string{live}},
			{"unknown", "live", []string{unknown}},
			{"dry", "dry_run", []string{dry, dry}},
			{"mixed", "mixed", []string{dry, live}},
			{"uncertain", "mixed", []string{unknown, dry}},
			{"legacy-then-dry", "dry_run", []string{auditExecutingResult(action), dry}},
		} {
			want[tc.id] = tc.mode
			inc := &types.Incident{ID: tc.id, Target: types.Target{Node: tc.id}, Class: types.ClassDriverHang, State: types.StateVerifying, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			appendRow := func(e *types.AuditEntry) {
				e.IncidentID, e.Time = tc.id, now
				if err := st.AppendAudit(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			// A person's reason can have the exact text of a real outcome.
			appendRow(&types.AuditEntry{Actor: "user", Action: "earlier-successor-settled", Params: map[string]string{"operation": "old"}, FromState: types.StateEvaluating, ToState: types.StateEvaluating, Result: live})
			for i, result := range tc.results {
				if i > 0 {
					appendRow(&types.AuditEntry{Actor: "system", Action: "start-again", FromState: types.StateVerifying, ToState: types.StateEvaluating})
				}
				from := types.StateExecuting
				if result == auditExecutingResult(action) || result == auditStepStartResult(action) {
					from = types.StateEvaluating
				}
				appendRow(&types.AuditEntry{Actor: "system", Action: "cordon", FromState: from, ToState: types.StateExecuting, Result: result})
			}
		}
		check := func(inc *types.Incident, mode string) {
			t.Helper()
			raw, err := json.Marshal(types.WithholdRecordDetails(inc))
			if err != nil {
				t.Fatal(err)
			}
			var row struct {
				StepMode string `json:"step_mode"`
				DryRun   bool   `json:"dry_run"`
			}
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.StepMode != mode || row.DryRun {
				t.Errorf("%s: mode %q, opening flag %t, want %q, false", inc.ID, row.StepMode, row.DryRun, mode)
			}
		}
		list := func() []*types.Incident {
			t.Helper()
			page, err := c.ListIncidents(ctx, nil, "", 0)
			if err != nil || len(page) != len(want) {
				t.Fatalf("list: %d rows, %v", len(page), err)
			}
			return page
		}
		page := list()
		if s.pages != 1 || s.trails != 0 {
			t.Errorf("list read %d pages and %d trails", s.pages, s.trails)
		}
		for _, inc := range page {
			check(inc, want[inc.ID])
			detail, _, err := c.IncidentDetail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			check(detail, want[inc.ID])
		}
		if s.pages != 1 || s.trails != len(want) {
			t.Errorf("after details: %d pages and %d trails", s.pages, s.trails)
		}
		for _, inc := range page {
			for _, opening := range []bool{false, true} {
				inc.DryRun = opening
				inc.StepMode = "old"
				got := c.noticeIncident(ctx, inc)
				mode := want[inc.ID]
				wantDry := mode == "dry_run" || (mode == "not_recorded" && opening)
				if got == inc || inc.DryRun != opening || inc.StepMode != "old" || string(got.StepMode) != mode || got.DryRun != wantDry {
					t.Errorf("%s opening %v: notice %q, %v, want %q, %v", inc.ID, opening, got.StepMode, got.DryRun, mode, wantDry)
				}
			}
		}
		// A note sent once after a failed insert bypasses the stored
		// notice path. It still describes only committed outcomes.
		checkNote := func(id string, mode types.StepMode, dry bool) {
			t.Helper()
			rec := &recordingNotifier{}
			c.notifier = rec
			inc := &types.Incident{ID: id, DryRun: !dry}
			if err := c.sendOnlyOnce(ctx, &storedNotice{ev: notify.NotifyEvent{Incident: inc}}); err != nil {
				t.Fatal(err)
			}
			if got := rec.event(0).Incident; got == inc || got.StepMode != mode || got.DryRun != dry || inc.DryRun == dry {
				t.Errorf("one-shot note %s: mode %q, dry run %t", id, got.StepMode, got.DryRun)
			}
		}
		checkNote("dry", types.StepDryRun, true)
		checkNote("mixed", types.StepMixed, false)
		s.fail = true
		checkNote("dry", "", false)
		for _, inc := range list() {
			check(inc, "unreadable")
			inc.DryRun, inc.RecoveryNotChecked = true, true
			got := c.noticeIncident(ctx, inc)
			if got.DryRun || got.StepMode != "" || got.RecoveryNotChecked {
				t.Errorf("failed read reported evidence for %s", inc.ID)
			}
		}
	})
}

// A step name, a person's closure, or a superseded resolution is not
// evidence that the controller skipped verification on the last close.
func TestLatestResolutionEvidence(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		now := time.Now()
		inc := &types.Incident{ID: "closed", Target: types.Target{Node: "node-a"}, Class: types.ClassDriverHang, State: types.StateResolved, OpenedAt: now, UpdatedAt: now, StateChangedAt: now, ResolvedAt: &now}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		c := &Controller{store: st}
		for _, tc := range []struct {
			actor, action     string
			from, to          types.IncidentState
			unchecked, credit bool
		}{
			{"system", "resolve-unchecked", types.StateExecuting, types.StateExecuting, false, false},
			{"user", "resolve-unchecked", types.StateVerifying, types.StateResolved, false, false},
			{"system", "resolve-unchecked", types.StateEvaluating, types.StateResolved, false, false},
			{"system", "resolve-unchecked", types.StateVerifying, types.StateResolved, true, false},
			{"system", "resolve", types.StateVerifying, types.StateResolved, false, true},
			{"user", "resolve", types.StateVerifying, types.StateResolved, false, false},
		} {
			row := &types.AuditEntry{IncidentID: inc.ID, Actor: tc.actor, Action: tc.action, FromState: tc.from, ToState: tc.to, Time: now}
			if tc.to == types.StateExecuting {
				row.Result = auditStepOutcomeResult("platform.cordon", false, true)
			}
			if err := st.AppendAudit(ctx, row); err != nil {
				t.Fatal(err)
			}
			list, err := c.ListIncidents(ctx, nil, "", 0)
			if err != nil || len(list) != 1 {
				t.Fatalf("list: %d, %v", len(list), err)
			}
			detail, _, err := c.IncidentDetail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []*types.Incident{list[0], detail, c.operationReply(ctx, inc.Clone())} {
				if got.RecoveryNotChecked != tc.unchecked || got.StepMode != types.StepLive {
					t.Errorf("%+v: unchecked %t, mode %s", tc, got.RecoveryNotChecked, got.StepMode)
				}
			}
			verified, err := st.VerifiedStepResults(ctx, []string{inc.ID})
			if err != nil || (len(verified[inc.ID]) > 0) != tc.credit {
				t.Errorf("%+v: verified %v (%v)", tc, verified, err)
			}
		}
	})
}

func TestStepModeOnOperatorReplies(t *testing.T) {
	onStores(t, func(t *testing.T, st switchedStore) {
		ctx := t.Context()
		c := failoverLeader(t, st)
		reads := &modeReads{Store: st}
		c.store = struct {
			*modeReads
			store.OperationalStore
		}{reads, st.(store.OperationalStore)}
		now := time.Now()
		inc := &types.Incident{ID: "reply", Target: types.Target{Node: "node"}, Class: types.ClassDriverHang, State: types.StateEvaluating, OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
		if err := st.CreateIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: now, Actor: "system", Action: "cordon",
			FromState: types.StateExecuting, ToState: types.StateExecuting, DryRun: true,
			Result: auditStepOutcomeResult("platform.cordon", true, true),
		}); err != nil {
			t.Fatal(err)
		}
		for _, op := range []struct {
			name string
			run  func(context.Context, string, string, string, int, string) (*types.Incident, bool, error)
		}{
			{"ack", c.AcknowledgeIncident},
			{"resolve", c.ResolveIncidentRequest},
		} {
			for i, want := range []types.StepMode{types.StepDryRun, types.StepDryRun, types.StepUnreadable} {
				reads.fail = want == types.StepUnreadable
				got, replay, err := op.run(ctx, inc.ID, "operator", "test", 0, op.name)
				if err != nil || replay != (i > 0) || got == nil {
					t.Fatalf("%s attempt %d: replay %v, error %v", op.name, i, replay, err)
				}
				if got.StepMode != want || got.DryRun || got.RecoveryNotChecked {
					t.Errorf("%s attempt %d: mode %q, opening %v, unchecked %v", op.name, i, got.StepMode, got.DryRun, got.RecoveryNotChecked)
				}
			}
		}
	})
}

// An incident can close between the read of the incident and the read of its
// rows. The answer then still shows the state before the close.
func TestNotCheckedIsShownOnlyOnAClosedIncident(t *testing.T) {
	for _, state := range types.IncidentStates() {
		inc := &types.Incident{State: state}
		stepHistory{}.setDisplayFields(inc, true)
		if want := state == types.StateResolved; inc.RecoveryNotChecked != want {
			t.Errorf("%s: recovery not checked = %t, want %t", state, inc.RecoveryNotChecked, want)
		}
	}
}

type missingNoticeIncident struct{ store.Store }

func (missingNoticeIncident) GetIncident(context.Context, string) (*types.Incident, error) {
	return nil, errors.New("cannot read incident")
}

func TestNoticeWithAnUnreadIncident(t *testing.T) {
	c, st := newIngestTestController(t)
	ctx := t.Context()
	rec := &recordingNotifier{}
	c.notifier = rec
	reads := &modeReads{Store: st}
	c.store = missingNoticeIncident{reads}
	row := &store.PendingNotice{IncidentID: "unread", Node: "n1", Kind: string(notify.EventNeedsHuman), DedupKey: "key", Message: "check"}
	if added, err := st.AddPendingNotice(ctx, row); err != nil || !added {
		t.Fatalf("added %v: %v", added, err)
	}
	if _, err := c.sendWaitingNotice(ctx, st, row, 0); err != nil {
		t.Fatal(err)
	}
	if n, _ := rec.counts(); n != 1 {
		t.Fatalf("got %d notices", n)
	}
	got := rec.event(0).Incident
	if got == nil || got.ID != row.IncidentID || got.Target.Node != row.Node || got.StepMode != "" || got.DryRun || got.RecoveryNotChecked || reads.pages != 0 {
		t.Errorf("stub %+v, step reads %d", got, reads.pages)
	}
}

type modeChannel struct{ recordingNotifier }

func (ch *modeChannel) RequestApproval(ctx context.Context, inc *types.Incident, _ string) error {
	return ch.Notify(ctx, notify.NotifyEvent{Incident: inc})
}

// Every path must replace the opening flag with the recorded step mode on
// the copy handed to the channel, without changing the original incident.
func TestStepModeAtEveryNoticeSend(t *testing.T) {
	for _, path := range []string{"ordinary", "one-shot", "stored", "operation", "approval", "resend"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			st, err := sqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			ch := &modeChannel{}
			engine := redeliveryEngine(t)
			c := redeliveryController(st, engine, ch)
			inc := keptIncident(types.StateEvaluating, cloud.SuccessorRequested, "", "")
			inc.Playbook = "pb"
			if path == "operation" {
				inc.Successor.Outcome = types.SuccessorHandedOver
				inc.Successor.NoticeState = types.SuccessorNoticePending
				inc.Successor.Notice = "check the replacement"
			} else {
				inc.Successor = nil
			}
			if path == "resend" {
				inc.State, inc.ApprovalEpoch = types.StateAwaitingApproval, 1
			}
			allowCloudApprovalFixture(c, inc)
			if err := st.UpsertNode(ctx, &types.Node{Name: inc.Target.Node}); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendAudit(ctx, &types.AuditEntry{
				IncidentID: inc.ID, Time: time.Now(), Actor: "system", Action: "cordon",
				FromState: types.StateExecuting, ToState: types.StateExecuting, DryRun: true,
				Result: auditStepOutcomeResult("platform.cordon", true, true),
			}); err != nil {
				t.Fatal(err)
			}
			ev := notify.NotifyEvent{Incident: inc, Kind: notify.EventActionTaken, Message: "test"}
			switch path {
			case "ordinary":
				err = c.notify(ctx, ev)
			case "one-shot":
				err = c.sendOnlyOnce(ctx, &storedNotice{ev: ev})
			case "stored":
				n := c.addNoticeAlone(ctx, inc, "test", ev)
				if n.id <= 0 {
					t.Fatal("notice was not stored")
				}
				err = c.sendNotice(ctx, n)
			case "operation":
				err = c.sendSuccessorNotice(ctx, inc)
			case "approval":
				book, _ := engine.Playbook(inc.Playbook)
				err = c.parkForApproval(ctx, inc, &book.Steps[0], "approval needed")
			case "resend":
				err = st.RecordApproval(ctx, &types.Approval{IncidentID: inc.ID, ParkEpoch: inc.ApprovalEpoch, StepName: "reboot",
					Decision: types.ApprovalRequested, Actor: "system", Channel: "system", At: time.Now()})
				c.resendApprovalRequest(ctx, inc, time.Now().Add(time.Hour))
			}
			if n, _ := ch.counts(); err != nil || n != 1 {
				t.Fatalf("got %d sends, error %v", n, err)
			}
			got := ch.event(0).Incident
			if got == inc || got.StepMode != types.StepDryRun || !got.DryRun || inc.DryRun || inc.StepMode != "" {
				t.Errorf("sent %q dry run %v, original %q dry run %v", got.StepMode, got.DryRun, inc.StepMode, inc.DryRun)
			}
		})
	}
}
