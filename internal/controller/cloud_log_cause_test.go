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
	const diagnostic = "test-provider-diagnostic Bearer PRIVATE https://PRIVATE.invalid/hook password=PRIVATE"
	const filtered = "test-provider-diagnostic [redacted] [redacted] [redacted]"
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
	requireLoggedCause(t, logs, "cloud recovery held", inc.ID, filtered)
	if strings.Contains(logs.String(), "PRIVATE") {
		t.Fatal("another line repeated the credential")
	}
}

// An add-first replacement handed to an operator, as when AKS could not
// clear the pool's tag after it, logs the provider's error, the failure's
// Cause, with the incident ID.
func TestAHandedOverReplacementLogsTheProvidersError(t *testing.T) {
	const diagnostic = "test-provider-diagnostic Bearer PRIVATE https://PRIVATE.invalid/hook password=PRIVATE"
	const filtered = "test-provider-diagnostic [redacted] [redacted] [redacted]"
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
	logs.requireStepCause(t, id, "replace", filtered)
	requireLoggedCause(t, logs, "replacement handed to operator", id, filtered)
	if strings.Contains(logs.String(), "PRIVATE") {
		t.Fatal("another line repeated the credential")
	}
}

// A pools pass logs the cloud's error behind a pool's row once for each
// change of the row's reason, not on every pass; a PoolRefusal, KubeNeuron's
// own reading of the pool, is not logged.
func TestPoolChecksLogTheProvidersErrorOnce(t *testing.T) {
	const diagnostic = "test-provider-diagnostic"
	logs := &jsonLog{}
	c := Controller{log: logs.logger()}
	nodes := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"cloud.google.com/gke-nodepool": "gpu"}, Devices: tpuDevices}}
	rc := &RuntimeConfig{Engine: poolOrderEngine(t, recoverymode.AddFirst)}
	var replaceErr, checkErr error
	replacement := func(types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) {
		if replaceErr != nil {
			return cloud.RecoveryEligibility{}, nil, replaceErr
		}
		return cloud.RecoveryEligibility{Mode: cloud.RepairOff, ReplaceAllowed: true}, nil, nil
	}
	check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return checkErr }
	// Each pass comes after the ten minutes a pool's row is kept, so each
	// asks the cloud again.
	now := time.Now().UTC()
	checked := 0
	pass := func() {
		t.Helper()
		now = now.Add(11 * time.Minute)
		c.logPoolChecks(c.inventory.recordPools(nodes, nil, rc, now, check, func(n types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) {
			checked++
			return replacement(n)
		}, nil))
	}
	count := func(msg string) int { return len(logs.errs(t, msg)) }

	// An unread replacement check leaves add-first to its own check.
	unread := &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "The pool could not be read.", Cause: errors.New(diagnostic)}
	replaceErr, checkErr = unread, diagnosticHold(diagnostic)
	pass()
	requireLoggedCause(t, logs, poolReplacementCheck, "", diagnostic)
	requireLoggedCause(t, logs, poolAddFirstCheck, "", diagnostic)
	pass()
	if count(poolReplacementCheck) != 1 || count(poolAddFirstCheck) != 1 {
		t.Fatalf("the same reasons were logged again:\n%s", logs)
	}

	// The checks pass, then fail again: the error is logged again.
	replaceErr, checkErr = nil, nil
	pass()
	replaceErr = unread
	pass()
	if count(poolReplacementCheck) != 2 || count(poolAddFirstCheck) != 1 {
		t.Fatalf("replacement logged %d, add-first %d, want 2 and 1:\n%s", count(poolReplacementCheck), count(poolAddFirstCheck), logs)
	}

	// A refusal is all in the row: nothing for the log.
	checkErr = &cloud.PoolRefusal{Code: cloud.PoolMultiZone, Reason: "multi-zone pool", Action: "select RemoveFirst"}
	pass()
	if row := c.PoolAvailability().Pools[0]; row.ReasonCode != cloud.PoolMultiZone {
		t.Fatalf("refusal not read: %+v", row)
	}
	if count(poolAddFirstCheck) != 1 {
		t.Fatalf("a PoolRefusal was logged:\n%s", logs)
	}
	if checked != 5 {
		t.Fatalf("the cloud was asked %d times in 5 passes", checked)
	}
}

// A pool that leaves the pass is forgotten: when it comes back with the same
// failure, the error is logged again.
func TestPoolChecksForgetAPoolThatLeftThePass(t *testing.T) {
	const diagnostic = "test-provider-diagnostic"
	logs := &jsonLog{}
	c := Controller{log: logs.logger()}
	gpu := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"cloud.google.com/gke-nodepool": "gpu"}, Devices: tpuDevices}}
	other := []types.Node{{Name: "n2", UID: "uid-2", Labels: map[string]string{"cloud.google.com/gke-nodepool": "other"}, Devices: tpuDevices}}
	rc := &RuntimeConfig{Engine: poolOrderEngine(t, recoverymode.AddFirst)}
	unread := &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "The pool could not be read.", Cause: errors.New(diagnostic)}
	replacement := func(n types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) {
		if n.Name == "n1" {
			return cloud.RecoveryEligibility{}, nil, unread
		}
		return cloud.RecoveryEligibility{Mode: cloud.RepairOff, ReplaceAllowed: true}, nil, nil
	}
	check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return nil }
	now := time.Now().UTC()
	pass := func(nodes []types.Node) {
		t.Helper()
		now = now.Add(11 * time.Minute)
		c.logPoolChecks(c.inventory.recordPools(nodes, nil, rc, now, check, replacement, nil))
	}
	count := func() int { return len(logs.errs(t, poolReplacementCheck)) }

	pass(gpu)
	pass(gpu)
	if count() != 1 {
		t.Fatalf("logged %d times while the pool stayed, want 1:\n%s", count(), logs)
	}
	pass(other)
	pass(gpu)
	if count() != 2 {
		t.Fatalf("logged %d times after the pool came back, want 2:\n%s", count(), logs)
	}
	c.poolWarnMu.Lock()
	defer c.poolWarnMu.Unlock()
	for key := range c.poolWarnings {
		if key[1] != "gpu" {
			t.Fatalf("a pool that passed its checks kept an entry: %v", key)
		}
	}
}
