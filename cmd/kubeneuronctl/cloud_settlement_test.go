// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestFollowerShowsOwnerSettlementCommand(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	at := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	target := types.Target{Node: "worker"}
	owner := &types.Incident{ID: "inc-owner", State: types.StateResolved, Target: target, CloudIdentity: &cloud.NodeIdentity{ProviderID: "aws:///zone/i-old"}, Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training", RequestedAt: at}}}
	follower := &types.Incident{ID: "inc-follower", State: types.StateEvaluating, Target: target, Class: types.ClassFellOffBus}
	err = st.WithTx(ctx, func(tx store.Tx) error {
		for _, inc := range []*types.Incident{owner, follower} {
			if err := tx.CreateIncident(ctx, inc); err != nil {
				return err
			}
			if _, err := tx.ClaimNodeRemediation(ctx, "worker", "uid", inc.ID, at); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.Default())
	api := httpapi.New(nil)
	api.EnableOperatorAPI(c, "test-token")
	server := httptest.NewServer(api.Routes())
	defer server.Close()
	show := func() string {
		t.Helper()
		out, err := runCommand(t, server.URL, "incidents", "show", follower.ID)
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(out, "audit trail:")
		return header
	}
	want, err := os.ReadFile("testdata/cloud-settlement.golden")
	if err != nil {
		t.Fatal(err)
	}
	_, hint, _ := strings.Cut(string(want), "\n")
	if got := show(); !strings.Contains(got, hint) {
		t.Fatalf("follower header missing owner's command:\n%s", got)
	}
	if _, err := runCommand(t, server.URL, "resolve", owner.ID, "--cloud-operation-settled", "--reason", "checked group activity"); err != nil {
		t.Fatal(err)
	}
	if got := show(); strings.Contains(got, "--cloud-operation-settled") || strings.Contains(got, "unavailable [node-repair]") {
		t.Fatalf("stale hold after settlement:\n%s", got)
	}
	wantClosed := "Incident " + owner.ID + " is already RESOLVED. Nothing was changed."
	if out, err := runCommand(t, server.URL, "resolve", owner.ID); err != nil || strings.TrimSpace(out) != wantClosed {
		t.Fatalf("repeat resolve: output %q, error %v", out, err)
	}
	for _, command := range []string{"approve", "reject"} {
		if _, err := runCommand(t, server.URL, command, owner.ID); err == nil || err.Error() != wantClosed {
			t.Fatalf("%s returned %v", command, err)
		}
	}
	_, err = runCommand(t, server.URL, "resolve", owner.ID, "--cloud-operation-settled", "--reason", "checked again")
	if err == nil || err.Error() != wantClosed {
		t.Fatalf("missing closed-incident explanation: %v", err)
	}
}

func TestResolveEarlierSuccessorReportsContinuingAttempt(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	inc := &types.Incident{
		ID: "inc-earlier", Attempt: 2, State: types.StateExecuting,
		Target: types.Target{Node: "worker"},
		Successor: &types.SuccessorRecord{
			Outcome:   types.SuccessorHandedOver,
			Successor: cloud.Successor{Operation: "inc-earlier-a1", Pool: "training"},
		},
	}
	if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.CreateIncident(ctx, inc) }); err != nil {
		t.Fatal(err)
	}
	c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.Default())
	api := httpapi.New(nil)
	api.EnableOperatorAPI(c, "test-token")
	server := httptest.NewServer(api.Routes())
	defer server.Close()
	got, err := runCommand(t, server.URL, "resolve", inc.ID, "--cloud-operation-settled", "--reason", "checked training pool")
	if err != nil {
		t.Fatal(err)
	}
	want := "Recorded: the replacement node left by an earlier attempt of incident inc-earlier is settled. The incident stays open; its current attempt continues."
	if strings.TrimSpace(got) != want {
		t.Fatalf("resolve output = %q, want %q", got, want)
	}
}

// incidents show ends with what to check and the settlement command for a
// halted incident whose cloud operation has no recorded outcome, superseded
// and expired ones included, and only then.
func TestShowEndsWithSettlementCommand(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	at := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	busy := "Replacement node worker-new is busy. Check its workloads and the size of the pool, and remove the extra node when it is safe."
	incidents := []*types.Incident{
		{ID: "inc-parked", State: types.StateNeedsHuman, Target: types.Target{Node: "worker"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "azure:///sub/rg/vmss/0"},
			Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Reason: busy + " Then run " + types.SettlementCommand("inc-parked"), OwnReason: true, Successor: cloud.Successor{Operation: "op-1", Pool: "training", RequestedAt: at}}},
		{ID: "inc-closed", State: types.StateResolved, Target: types.Target{Node: "worker-2"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "gce://project/zone/node"},
			RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-2", Pool: "inference", PlannedAt: at}}},
		{ID: "inc-superseded", State: types.StateSuperseded, Target: types.Target{Node: "worker-5"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "aws:///zone/i-old"},
			RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-5", Pool: "training", PlannedAt: at}}},
		{ID: "inc-expired", State: types.StateExpired, Target: types.Target{Node: "worker-6"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "azure:///sub/rg/vmss/1"},
			RemoveFirst: &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "op-6", Pool: "training", PlannedAt: at}}},
		{ID: "inc-plain", State: types.StateNeedsHuman, Target: types.Target{Node: "worker-3"}},
		{ID: "inc-active", State: types.StateEvaluating, Target: types.Target{Node: "worker-4"},
			Successor: &types.SuccessorRecord{Successor: cloud.Successor{Operation: "op-4", Pool: "training", RequestedAt: at}}},
	}
	err = st.WithTx(ctx, func(tx store.Tx) error {
		for _, inc := range incidents {
			if err := tx.CreateIncident(ctx, inc); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	c := controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.Default())
	api := httpapi.New(nil)
	api.EnableOperatorAPI(c, "test-token")
	server := httptest.NewServer(api.Routes())
	defer server.Close()
	show := func(id string) string {
		t.Helper()
		out, err := runCommand(t, server.URL, "incidents", "show", id)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range []struct{ id, tail string }{
		{"inc-parked", "\nRepair of node worker is still blocked: the cloud replace operation started at 2026-11-18T12:00:00Z (operation op-1, pool training) has no confirmed outcome.\n" +
			"Check in Azure which machines are in pool training, its size and its tags. Once you have verified that the operation completed or was canceled, run:\n" +
			`kubeneuronctl resolve inc-parked --cloud-operation-settled --reason "<what you found>"` + "\n"},
		{"inc-closed", "\nRepair of node worker-2 is still blocked: the cloud remove-first operation started at 2026-11-18T12:00:00Z (operation op-2, pool inference) has no confirmed outcome.\n" +
			"Check in Google Cloud which machines are in pool inference, its size and its tags. Once you have verified that the operation completed or was canceled, run:\n" +
			`kubeneuronctl resolve inc-closed --cloud-operation-settled --reason "<what you found>"` + "\n"},
		{"inc-superseded", "\nRepair of node worker-5 is still blocked: the cloud remove-first operation started at 2026-11-18T12:00:00Z (operation op-5, pool training) has no confirmed outcome.\n" +
			"Check in AWS which machines are in pool training, its size and its tags. Once you have verified that the operation completed or was canceled, run:\n" +
			`kubeneuronctl resolve inc-superseded --cloud-operation-settled --reason "<what you found>"` + "\n"},
		{"inc-expired", "\nRepair of node worker-6 is still blocked: the cloud remove-first operation started at 2026-11-18T12:00:00Z (operation op-6, pool training) has no confirmed outcome.\n" +
			"Check in Azure which machines are in pool training, its size and its tags. Once you have verified that the operation completed or was canceled, run:\n" +
			`kubeneuronctl resolve inc-expired --cloud-operation-settled --reason "<what you found>"` + "\n"},
	} {
		got := show(tc.id)
		if !strings.HasSuffix(got, tc.tail) {
			t.Fatalf("%s: output does not end with the settlement block:\n%s", tc.id, got)
		}
		if n := strings.Count(got, "--cloud-operation-settled"); n != 1 {
			t.Fatalf("%s: settlement command printed %d times:\n%s", tc.id, n, got)
		}
	}
	if got := show("inc-parked"); !strings.Contains(got, "why:       "+busy+"\n") {
		t.Fatalf("reason lost its text when its command was dropped:\n%s", got)
	}
	for _, id := range []string{"inc-plain", "inc-active"} {
		if got := show(id); strings.Contains(got, "--cloud-operation-settled") || strings.Contains(got, "still blocked") {
			t.Fatalf("%s: settlement block on an incident that owes none:\n%s", id, got)
		}
	}
}
