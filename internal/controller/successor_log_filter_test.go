// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const successorLogSecret = "Bearer PRIVATE https://PRIVATE.invalid/hook api_key=PRIVATE"

func requireSuccessorLog(t *testing.T, logs *jsonLog, msg, diagnostic string) {
	t.Helper()
	text := logs.String()
	if strings.Contains(text, "PRIVATE") {
		t.Fatalf("unfiltered successor log: %s", text)
	}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != msg {
			continue
		}
		cause, _ := record["err"].(string)
		if record["incident"] != "inc-7" || record["step"] != "replace" || !strings.Contains(cause, diagnostic) || !strings.Contains(cause, "[redacted]") {
			t.Fatalf("missing filtered cause or step on %s", line)
		}
		return
	}
	t.Fatalf("missing %q in log: %s", msg, text)
}

type successorLogAuditFailure struct{ store.Store }

func (successorLogAuditFailure) DecisionTrail(context.Context, string) ([]*types.AuditEntry, error) {
	return nil, errors.New("trail: " + successorLogSecret)
}

func (successorLogAuditFailure) AuditMatches(context.Context, string, store.AuditFilter) ([]*types.AuditEntry, error) {
	return nil, errors.New("trail: " + successorLogSecret)
}

// A failed pool read or close needs the same diagnostic on retry and on
// handover, including when handover itself succeeds and returns nil.
func TestSuccessorLogFilterDeleteAndKept(t *testing.T) {
	const (
		recorded = "checking a recorded add-first delete failed"
		kept     = "following the successor of a node removed outside KubeNeuron failed"
		closing  = "closing an add-first replacement whose original machine is gone failed"
	)
	for _, tc := range []struct {
		name, diagnostic, msg string
		keep, overdue         bool
	}{
		{"delete read", "pool", recorded, false, false},
		{"delete close", "finish", recorded, false, false},
		{"delete read on handover", "pool", recorded, false, true},
		{"delete close on handover", "finish", closing, false, true},
		{"kept read", "pool", kept, true, false},
		{"kept close", "finish", kept, true, false},
		{"kept read on handover", "pool", kept, true, true},
		{"kept close on handover", "finish", closing, true, true},
		{"kept trail", "trail", "reading the history of a kept successor failed", true, false},
		{"kept presence", "presence", "checking the original node of a kept successor failed", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			logs := &jsonLog{}
			c.log = logs.logger()
			inc := keptIncident(types.StateAwaitingApproval, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
			when := time.Now().Add(-5 * time.Minute)
			if tc.overdue {
				when = when.Add(-removeFirstDeadline)
			}
			if !tc.keep {
				inc.Successor.DeleteIntentAt = &when
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			cause := diagnosticHold(tc.diagnostic + ": " + successorLogSecret)
			switch tc.diagnostic {
			case "pool":
				p.observe = func() (addfirst.Observation, error) { return addfirst.Unknown, cause }
			case "finish":
				p.observe = func() (addfirst.Observation, error) { return addfirst.Settled, nil }
				p.finishErr = cause
			case "presence":
				p.presenceErr = cause
			case "trail":
				c.store = successorLogAuditFailure{st}
			}
			if tc.keep {
				p.removeOutside("n1", false)
				if err := st.AppendAudit(ctx, &types.AuditEntry{IncidentID: inc.ID, Time: when, FromState: inc.State,
					ToState: inc.State, Actor: "system", Action: nodeNotFoundAction, Result: keptNodeNotFoundMessage(inc)}); err != nil {
					t.Fatal(err)
				}
				_ = c.followKeptSuccessor(ctx, inc)
			} else {
				_ = c.sweepSuccessorDelete(ctx, inc)
			}
			requireSuccessorLog(t, logs, tc.msg, tc.diagnostic)
			saved := mustIncident(t, st, inc.ID).Successor
			if (saved.Outcome == types.SuccessorHandedOver) != tc.overdue || strings.Contains(saved.Reason, "PRIVATE") {
				t.Fatalf("unexpected successor: %+v", saved)
			}
		})
	}
}

type successorLogNotifierFailure struct{ recordingNotifier }

func (*successorLogNotifierFailure) Notify(context.Context, notify.NotifyEvent) error {
	return errors.New("notifier: " + successorLogSecret)
}

type successorLogWriteFailure struct{ store.Store }

func (successorLogWriteFailure) WithTx(context.Context, func(store.Tx) error) error {
	return errors.New("store: " + successorLogSecret)
}

func TestSuccessorLogFilterCleanup(t *testing.T) {
	for _, test := range []string{"prepare and hand over", "presence", "release", "cordon refused", "delete read", "kept write", "close", "notify"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			logs := &jsonLog{}
			if test == "cordon refused" {
				c, _, _, _ := refusedSuccessorFixture(t, successorRefusal{cordon: true}, func(int) error {
					return fmt.Errorf("cordon: %s: %w", successorLogSecret, platform.ErrNodeChangeRefused)
				})
				c.log = logs.logger()
				c.notifier = &successorLogNotifierFailure{}
				for range abandonedReleaseNoticeAfter {
					c.sweepSuccessors(ctx)
				}
				requireSuccessorLog(t, logs, sweepFailedLine, "cordon")
				requireSuccessorLog(t, logs, "an abandoned successor stays because its node could not be changed", "cordon")
				requireSuccessorLog(t, logs, "direct alert remains pending, will retry if still needed", "notifier")
				return
			}
			p := newSuccessorPlatform()
			c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
			c.log = logs.logger()
			inc := keptIncident(types.StateNeedsHuman, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
			if test == "prepare and hand over" {
				inc = keptIncident(types.StateNeedsHuman, cloud.SuccessorRequested, "", "")
			}
			if test == "close" || test == "notify" {
				inc.State = types.StateAwaitingApproval
			}
			if test == "delete read" {
				inc.State, inc.StepIndex = types.StateExecuting, 2
			}
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			switch test {
			case "prepare and hand over":
				p.ambiguousErr = fmt.Errorf("prepare: %s: %w", successorLogSecret, cloud.ErrReplacementCapacity)
				p.releaseErr = fmt.Errorf("release: %s: %w", successorLogSecret, cloud.ErrNeedsOperator)
				_ = c.sweepSuccessor(ctx, inc, "ended")
				requireSuccessorLog(t, logs, "checking a requested successor before cleanup failed", "prepare")
				requireSuccessorLog(t, logs, "removing a successor needs an operator", "release")
				if s := mustIncident(t, st, inc.ID).Successor; s.Outcome != types.SuccessorHandedOver || strings.Contains(s.Reason, "PRIVATE") {
					t.Fatalf("unexpected handover: %+v", s)
				}
			case "presence":
				p.presenceErr = diagnosticHold("presence: " + successorLogSecret)
				_ = c.sweepSuccessor(ctx, inc, "ended")
				requireSuccessorLog(t, logs, "checking the original node before successor cleanup failed", "presence")
			case "release":
				p.releaseErr = diagnosticHold("release: " + successorLogSecret)
				_ = c.sweepSuccessor(ctx, inc, "ended")
				requireSuccessorLog(t, logs, sweepFailedLine, "release")
			case "kept write":
				c.store = successorLogWriteFailure{st}
				p.removeOutside("n1", false)
				_ = c.sweepSuccessor(ctx, inc, "ended")
				requireSuccessorLog(t, logs, "recording a kept successor failed", "store")
			case "close":
				c.store = successorLogWriteFailure{st}
				c.endWithKeptSuccessor(ctx, inc)
				requireSuccessorLog(t, logs, "closing an incident whose node was removed outside KubeNeuron failed", "store")
			case "notify":
				c.store = struct{ store.Store }{st}
				c.notifier = &successorLogNotifierFailure{}
				c.endWithKeptSuccessor(ctx, inc)
				requireSuccessorLog(t, logs, "notifying the end of an incident whose node was removed outside KubeNeuron failed", "notifier")
			case "delete read":
				p.replaceErr = errors.New("lost delete reply")
				p.observe = func() (addfirst.Observation, error) {
					return addfirst.Unknown, diagnosticHold("observation: " + successorLogSecret)
				}
				if _, err := c.replaceRecordingDelete(ctx, inc, p, *inc.CloudIdentity); !errors.Is(err, errSuccessorDeletePending) {
					t.Fatalf("want recorded delete pending, got %v", err)
				}
				requireSuccessorLog(t, logs, "checking a recorded add-first delete failed", "observation")
			}
		})
	}
}

func TestSuccessorLogFilterHandover(t *testing.T) {
	ctx := t.Context()
	p := newPlannedPlatform()
	p.labels = map[string]string{"eks.amazonaws.com/nodegroup": "gpu"}
	c, st := plannedFixture(t, p)
	inc := keptIncident(types.StateExecuting, cloud.SuccessorCreated, "aws:///zone/i-n9", "n9")
	logs := &jsonLog{}
	c.log = logs.logger()
	c.store = failingListStore{Store: st, err: errors.New("list: " + successorLogSecret)}
	if held, err := c.poolHeldForOperator(ctx, inc, "gpu"); held != nil || err == nil {
		t.Fatal("failed pool lookup did not return an error")
	}
	requireSuccessorLog(t, logs, "could not read the replacements left for an operator", "list:")

	logs = &jsonLog{}
	c.log = logs.logger()
	c.store = successorLogAuditFailure{st}
	c.ladderEnd(ctx, inc, failure{denied: &deniedSuccessor{}}, handover{})
	requireSuccessorLog(t, logs, "reading the audit trail for the handover failed", "trail:")

	logs = &jsonLog{}
	c.log = logs.logger()
	if c.incidentHold(ctx, inc) != holdUnknown || c.resetHistory(ctx, inc) != resetHistoryUnread {
		t.Fatal("read error changed handover fallback")
	}
	inc.RemoveFirst = &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Phase: cloud.RemoveFirstDeleting}}
	c.withRemovingSignals(ctx, inc, handover{})
	if strings.Contains(logs.String(), "PRIVATE") || strings.Count(logs.String(), "trail: [redacted]") != 3 {
		t.Errorf("missing or unsafe handover diagnostics: %s", logs.String())
	}
}
