// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// jsonLog is a controller log its goroutines can share, read as JSON
// records.
type jsonLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *jsonLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *jsonLog) logger() *slog.Logger { return slog.New(slog.NewJSONHandler(l, nil)) }

// errs returns the incident and err attributes of each record of msg.
func (l *jsonLog) errs(t *testing.T, msg string) [][2]string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var got [][2]string
	for _, line := range strings.Split(strings.TrimSpace(l.buf.String()), "\n") {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if r["msg"] == msg {
			incident, _ := r["incident"].(string)
			e, _ := r["err"].(string)
			got = append(got, [2]string{incident, e})
		}
	}
	return got
}

// String is the whole log, for failure messages.
func (l *jsonLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// diagnosticHold is a hold whose Cause is the provider's error, which only
// the controller log may carry.
func diagnosticHold(diagnostic string) *cloud.RecoveryHold {
	return &cloud.RecoveryHold{Code: cloud.HoldPermissionMissing, Reason: "The controller's role is missing a permission.",
		Action: "Allow it.", Cause: errors.New(diagnostic)}
}

// requireLoggedCause fails unless msg was logged for incident with err
// exactly the cause: the provider's text, not the hold's sentence around it.
func requireLoggedCause(t *testing.T, logs *jsonLog, msg, incident, cause string) {
	t.Helper()
	got := logs.errs(t, msg)
	if len(got) == 0 {
		t.Fatalf("no %q record in the controller log:\n%s", msg, logs)
	}
	for _, r := range got {
		if r != [2]string{incident, cause} {
			t.Fatalf("%q logged incident %q err %q, want incident %q err %q", msg, r[0], r[1], incident, cause)
		}
	}
}

// Each cloud failure the controller turns into its own sentence logs the
// provider's error, the hold's Cause or the failure's, as the err attribute
// with the incident ID.
func TestCloudFailuresLogTheProvidersError(t *testing.T) {
	const diagnostic = "test-provider-diagnostic"
	for _, tc := range []struct {
		name, action, msg string
		err               error
	}{
		{"replacement held by its permission check", "platform.replace_node", "cloud mutation failed",
			platform.CloudNotAsked(diagnosticHold(diagnostic))},
		{"remove-first availability", "checking remove-first availability", "checking remove-first availability", diagnosticHold(diagnostic)},
		{"add-first availability", "checking add-first availability", "checking add-first availability", diagnosticHold(diagnostic)},
		{"pool tag left after a replacement", "platform.replace_node", "cloud mutation failed",
			&mutation.Failure{Reason: "azure: machine X is replaced; clearing the replacement tag of agent pool P failed", Cause: errors.New(diagnostic)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &jsonLog{}
			c := &Controller{log: logs.logger()}
			err := c.cloudMutationFailure("inc-1", tc.action, tc.err)
			if strings.Contains(err.Error(), diagnostic) {
				t.Fatalf("the step's error carries the provider's text: %v", err)
			}
			requireLoggedCause(t, logs, tc.msg, "inc-1", diagnostic)
		})
	}
}

// A step held after a failed cloud recovery check logs the provider's
// error, the hold's Cause, with the incident ID.
func TestAHeldRecoveryLogsTheProvidersError(t *testing.T) {
	const diagnostic = "test-provider-diagnostic"
	p := &changingEligibilityPlatform{}
	c, st := stackTestController(t, p)
	logs := &jsonLog{}
	c.log = logs.logger()
	inc := &types.Incident{ID: "waits", State: types.StateEvaluating, Target: types.Target{Node: "node-a"}, CloudIdentity: &holdPin}
	if err := st.CreateIncident(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	holdingEligibility(p, diagnosticHold(diagnostic))
	if !recheck(t, c, inc, &playbook.Step{Action: "platform.replace_node"}) {
		t.Fatal("not held")
	}
	requireLoggedCause(t, logs, "cloud recovery held", inc.ID, diagnostic)
}

// An add-first replacement handed to an operator, as when AKS could not
// clear the pool's tag after it, logs the provider's error, the failure's
// Cause, with the incident ID.
func TestAHandedOverReplacementLogsTheProvidersError(t *testing.T) {
	const diagnostic = "test-provider-diagnostic"
	p := newSuccessorPlatform()
	c, st, _ := successorFixture(t, recoverymode.Automatic, p, "")
	logs := &jsonLog{}
	c.log = logs.logger()
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	rec := &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op", Instance: "i-old", Pool: "train", Phase: cloud.SuccessorRequested, RequestedAt: time.Now()}}
	if err := c.saveSuccessor(t.Context(), inc, rec, "successor-requested", "fixture"); err != nil {
		t.Fatal(err)
	}
	failure := &mutation.Failure{Reason: "azure: the operation is done; clearing the kubeneuron-successor tag of agent pool train failed", Cause: errors.New(diagnostic)}
	if err := c.handOverSuccessor(t.Context(), inc, fmt.Errorf("%w: %w", cloud.ErrNeedsOperator, failure)); err != nil {
		t.Fatal(err)
	}
	if got := mustIncident(t, st, id).Successor; got == nil || got.Outcome != types.SuccessorHandedOver || strings.Contains(got.Reason, diagnostic) {
		t.Fatalf("successor %+v", got)
	}
	requireLoggedCause(t, logs, "replacement handed to operator", id, diagnostic)
}
