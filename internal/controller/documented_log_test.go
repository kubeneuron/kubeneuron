// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// records returns the attributes of every record of msg in the log.
func (l *jsonLog) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var got []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if r["msg"] == msg {
			got = append(got, r)
		}
	}
	return got
}

// requireFields fails unless rec carries each of want.
func requireFields(t *testing.T, msg string, rec map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%q: %s = %v, want %v", msg, k, rec[k], v)
		}
	}
}

// An observe-only signal for a node that is gone, or that was replaced under
// the same name, is dropped with a line naming the class and the node.
func TestObserveOnlySignalForAGoneNodeIsLogged(t *testing.T) {
	c, st := newIngestTestController(t)
	logs := &jsonLog{}
	c.log = logs.logger()
	ctx := context.Background()
	for _, n := range []*types.Node{{Name: "removed", UID: "uid-old"}, {Name: "replaced", UID: "uid-old"}} {
		if err := st.UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	c.platform = &identityPlatform{uids: map[string]string{"replaced": "uid-new"}}
	for _, node := range []string{"removed", "replaced"} {
		if err := c.ingest(ctx, signal(types.ClassAgentDown, node, "")); err != nil {
			t.Fatal(err)
		}
	}
	for msg, node := range map[string]string{
		"ignoring an observe-only signal for a node that no longer exists": "removed",
		"ignoring an observe-only signal for a replaced node":              "replaced",
	} {
		got := logs.records(t, msg)
		if len(got) != 1 {
			t.Fatalf("%d %q records, want 1:\n%s", len(got), msg, logs)
		}
		requireFields(t, msg, got[0], map[string]any{"class": string(types.ClassAgentDown), "node": node})
	}
}

// Each resend of an approval request a channel has not accepted is logged
// with the incident, the round, the step and the channel.
func TestApprovalResendIsLogged(t *testing.T) {
	ch := &channel{name: "webhook", down: true}
	c, _, inc := redeliveryFixture(t, ch)
	logs := &jsonLog{}
	c.log = logs.logger()
	c.makeDue()
	c.reconcile(context.Background())

	const msg = "approval request not accepted by a notification channel yet; sending it again"
	got := logs.records(t, msg)
	if len(got) != 1 {
		t.Fatalf("%d %q records, want 1:\n%s", len(got), msg, logs)
	}
	requireFields(t, msg, got[0], map[string]any{
		"level": "WARN", "incident": inc.ID, "round": float64(1), "step": "reboot", "channel": "webhook",
	})
}

// Verifying on the heartbeat alone because the build cannot attest a vendor
// is logged once per node and vendor, not once per incident.
func TestReducedVerificationIsLoggedOncePerNodeAndVendor(t *testing.T) {
	c := newQueueTestController()
	logs := &jsonLog{}
	c.log = logs.logger()
	inc := func(id, node string) *types.Incident {
		return &types.Incident{ID: id, Target: types.Target{Node: node}}
	}
	c.logReducedVerificationOnce(inc("inc-1", "n1"), types.AcceleratorVendorAMD)
	c.logReducedVerificationOnce(inc("inc-2", "n1"), types.AcceleratorVendorAMD)
	c.logReducedVerificationOnce(inc("inc-3", "n2"), types.AcceleratorVendorAMD)
	c.logReducedVerificationOnce(inc("inc-4", "n1"), types.AcceleratorVendorIntel)

	const msg = "verifying a remediation on the agent heartbeat alone: this build has no runtime adapter for the incident's accelerator vendor, so no report can attest the device"
	got := logs.records(t, msg)
	if len(got) != 3 {
		t.Fatalf("%d records, want one per node and vendor:\n%s", len(got), logs)
	}
	for i, want := range []map[string]any{
		{"node": "n1", "vendor": "amd", "incident": "inc-1"},
		{"node": "n2", "vendor": "amd", "incident": "inc-3"},
		{"node": "n1", "vendor": "intel", "incident": "inc-4"},
	} {
		requireFields(t, msg, got[i], want)
	}
}

// A signal that finds the queue full is dropped with a line naming it and
// the running count of drops.
func TestFullSignalQueueDropIsLogged(t *testing.T) {
	c := newQueueTestController()
	logs := &jsonLog{}
	c.log = logs.logger()
	fillSignals(c)
	for i := 0; i < 2; i++ {
		c.HandleSignal(nil, types.Signal{Class: types.ClassXIDApp, Severity: types.SeverityWarning, Target: types.Target{Node: "n1"}})
	}

	const msg = "signal queue full, dropping"
	got := logs.records(t, msg)
	if len(got) != 2 {
		t.Fatalf("%d %q records, want 2:\n%s", len(got), msg, logs)
	}
	for i, rec := range got {
		requireFields(t, msg, rec, map[string]any{
			"level": "ERROR", "class": string(types.ClassXIDApp), "node": "n1",
			"severity": string(types.SeverityWarning), "dropped_total": float64(i + 1),
		})
	}
}

// A failed pool check is logged with the pool, the cloud and the row's
// reason next to the cloud's error.
func TestPoolCheckLogNamesThePool(t *testing.T) {
	logs := &jsonLog{}
	c := Controller{log: logs.logger()}
	nodes := []types.Node{{Name: "n1", UID: "uid-1", Labels: map[string]string{"cloud.google.com/gke-nodepool": "gpu"}, Devices: tpuDevices}}
	rc := &RuntimeConfig{Engine: poolOrderEngine(t, recoverymode.AddFirst)}
	unread := &cloud.RecoveryHold{Code: cloud.HoldReadFailed, Reason: "The pool could not be read.", Cause: errors.New("test-provider-diagnostic")}
	replacement := func(types.Node) (cloud.RecoveryEligibility, *cloud.RecoveryHold, error) {
		return cloud.RecoveryEligibility{}, nil, unread
	}
	check := func(types.Node, bool, recoverymode.SuccessorZone, *[]string) error { return nil }
	c.logPoolChecks(c.inventory.recordPools(nodes, nil, rc, time.Now().UTC(), check, replacement, nil))
	row := c.PoolAvailability().Pools[0]
	got := logs.records(t, poolReplacementCheck)
	if len(got) != 1 {
		t.Fatalf("%d %q records, want 1:\n%s", len(got), poolReplacementCheck, logs)
	}
	requireFields(t, poolReplacementCheck, got[0], map[string]any{
		"pool": "gpu", "cloud": row.Cloud, "reason": row.ReplacementReasonCode + ": " + row.ReplacementReason,
		"err": "test-provider-diagnostic", "level": "WARN",
	})
	if row.Cloud == "" {
		t.Fatalf("the row names no cloud: %+v", row)
	}
}
