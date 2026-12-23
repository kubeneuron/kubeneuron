// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// The member list and the size may still be unchanged when another resize
// has started. A new provider with the same saved plan must check again.
func TestAddFirstResizeBeforeOldDelete(t *testing.T) {
	pool := poolLink(testPool)
	other := strings.Replace(pool, "/clusters/"+testCluster+"/", "/clusters/other/", 1)
	for name, tc := range map[string]struct {
		status, target string
		send           bool
	}{
		"same pool":       {"RUNNING", pool, false},
		"pending":         {"PENDING", pool, false},
		"aborting":        {"ABORTING", pool, false},
		"unknown status":  {"", pool, false},
		"unknown target":  {"RUNNING", "", false},
		"cluster only":    {"RUNNING", strings.Split(pool, "/nodePools/")[0], false},
		"missing cluster": {"RUNNING", strings.Split(pool, "/clusters/")[0] + "/clusters/", false},
		"missing pool":    {"RUNNING", strings.Split(pool, "/nodePools/")[0] + "/nodePools/", false},
		"other pool":      {"RUNNING", poolLink(testPool + "-other"), true},
		"other cluster":   {"RUNNING", other, true},
		"finished":        {"DONE", pool, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			f.calls = nil
			f.addOp(opSetSize, tc.status, tc.target)
			for _, provider := range []*Provider{p, testProvider(f)} {
				err := provider.ReplaceWithSuccessor(t.Context(), s)
				if tc.send {
					if err != nil || !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) || f.groups[0].target != 3 {
						t.Fatalf("delete = %v, calls %q, target %d", err, f.calls, f.groups[0].target)
					}
					continue
				}
				checkResizeRefusal(t, f, err)
			}
		})
	}
}

func checkResizeRefusal(t *testing.T, f *fakeGKE, err error) {
	t.Helper()
	if errors.Is(err, addfirst.ErrPoolNotAsPlanned) {
		t.Fatalf("operation check reported a changed pool: %v", err)
	}
	if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrDeleteUnsent) || len(f.calls) != 0 || f.groups[0].target != 4 {
		t.Fatalf("replace = %v, calls %q, target %d, want no delete and handover", err, f.calls, f.groups[0].target)
	}
}

func TestAddFirstResizeListUnavailableBeforeOldDelete(t *testing.T) {
	f := newFakeGKE(3)
	s := created(t, testProvider(f))
	f.calls = nil
	f.opsErr = errors.New("simulated upstream detail")
	for range 2 {
		err := testProvider(f).ReplaceWithSuccessor(t.Context(), s)
		checkResizeRefusal(t, f, err)
		if !errors.Is(err, f.opsErr) || strings.Contains(err.Error(), f.opsErr.Error()) {
			t.Fatalf("list failure = %v", err)
		}
	}
	// An observation of an earlier removal needs no new delete.
	f.leave(testName(testZone, 1))
	var got addfirst.Finding
	err := testProvider(f).ReplaceWithSuccessorIntents(t.Context(), s, addfirst.Intents{Found: func(f addfirst.Finding) { got = f }})
	if err != nil || got != addfirst.InstanceGroupUnlisted || len(f.calls) != 0 {
		t.Fatalf("found %v, err %v, calls %q", got, err, f.calls)
	}
}

// A second resize can start even after a successful grow. Only the saved
// grow may still be running when cleanup deletes its own extra member.
func TestAddFirstResizeBeforeSuccessorDelete(t *testing.T) {
	pool := poolLink(testPool)
	for name, tc := range map[string]struct {
		status, target string
		send           bool
	}{
		"same pool":      {"RUNNING", pool, false},
		"not started":    {"PENDING", pool, false},
		"missing status": {"", pool, false},
		"missing target": {"RUNNING", "", false},
		"finished":       {opDone, pool, true},
		"other pool":     {"RUNNING", poolLink(testPool + "-other"), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			s := created(t, testProvider(f))
			f.calls = nil
			f.addOp(opSetSize, tc.status, tc.target)
			for range 2 {
				err := testProvider(f).ReleaseSuccessor(t.Context(), s)
				if tc.send {
					if err != nil || !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 3)}) || f.groups[0].target != 3 {
						t.Fatalf("release = %v, calls %q, target %d", err, f.calls, f.groups[0].target)
					}
					break
				}
				checkReleaseRefusal(t, f, err, tc.status == "" || tc.target == "")
			}
		})
	}
}

func checkReleaseRefusal(t *testing.T, f *fakeGKE, err error, immediate bool) {
	t.Helper()
	if err == nil || errors.Is(err, cloud.ErrNeedsOperator) != immediate || errors.Is(err, addfirst.ErrDeleteUnsent) || len(f.calls) != 0 || f.groups[0].target != 4 {
		t.Fatalf("release = %v, calls %q, target %d, want no delete and immediate handover=%v", err, f.calls, f.groups[0].target, immediate)
	}
}

func TestAddFirstStockoutDuringAnotherResize(t *testing.T) {
	f := newFakeGKE(3)
	f.createErrors = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"}
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	f.calls = nil
	f.ops[0].Status = "RUNNING"
	f.addOp(opSetSize, "RUNNING", poolLink(testPool))
	checkReleaseRefusal(t, f, p.ReleaseSuccessor(t.Context(), s), false)
	// Without a saved operation ID a single recent resize is not proof
	// that it was ours. Do not exempt it on the strength of its time.
	delete(s.State, stateOperation)
	f.ops = f.ops[1:]
	checkReleaseRefusal(t, f, testProvider(f).ReleaseSuccessor(t.Context(), s), false)
}

// The exemption for the saved grow is only for a member that never ran. One
// that may have run waits for that resize too, before it is handed over to
// be checked.
func TestAddFirstRunningSuccessorWaitsForItsOwnResize(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	if s.State[stateResizeAcknowledged] != "true" || f.groups[0].members[3].Status != "RUNNING" {
		t.Fatalf("want an acknowledged resize and a running member, got %v, %+v", s.State, f.groups[0].members[3])
	}
	f.calls = nil
	f.ops[0].Status = "RUNNING"
	for range 2 {
		if err := testProvider(f).ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "retry" || len(f.calls) != 0 {
			t.Fatalf("release = %v, calls %q; want a retry and no write", err, f.calls)
		}
	}
	f.ops[0].Status = opDone
	if err := testProvider(f).ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "unchecked" || len(f.calls) != 0 {
		t.Fatalf("release after the resize = %v, calls %q; want the unchecked successor and no write", err, f.calls)
	}
}

// A list that names a planned member twice is as long as a group with one
// member more. The size alone then shows that a member may still come.
func TestAddFirstReleaseWithARepeatedMember(t *testing.T) {
	f := newFakeGKE(3)
	s := created(t, testProvider(f))
	added := testName(testZone, 3)
	f.leave(added)
	f.deleted = []string{added}
	f.calls = nil
	if err := testProvider(f).ReleaseSuccessor(t.Context(), s); err != nil {
		t.Fatalf("release of the deleted successor = %v", err)
	}
	g := f.groups[0]
	g.members = append(g.members, g.members[0])
	g.target = 4
	if err := testProvider(f).ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "operator" || !strings.Contains(err.Error(), "a member may still come") || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want a handover and no write", err, f.calls)
	}
}

func TestAddFirstLeavingSuccessorDoesNotAuthorizeAnotherResize(t *testing.T) {
	f := newFakeGKE(3)
	s := created(t, testProvider(f))
	delete(s.State, stateOperation)
	f.calls = nil
	f.ops[0].Status = "RUNNING"
	f.groups[0].members[3].Action = "ABANDONING"
	var leaving *addfirst.SuccessorLeaving
	if err := testProvider(f).ReleaseSuccessor(t.Context(), s); !errors.As(err, &leaving) || leaving.Successor.State[stateOperation] == "" {
		t.Fatalf("wanted a departing member with a recovered resize, got %v", err)
	}
	f.groups[0].members[3].Action = "NONE"
	checkReleaseRefusal(t, f, testProvider(f).ReleaseSuccessor(t.Context(), leaving.Successor), false)
}

func TestAddFirstPoolOperationBeforeEitherDelete(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*fakeGKE)
		immediate bool
	}{
		{"repair", func(f *fakeGKE) { f.addOp(opAutoRepair, "RUNNING", poolLink(testPool)+"/nodes/n") }, false},
		{"upgrade", func(f *fakeGKE) { f.addOp("UPGRADE_NODES", "PENDING", poolLink(testPool)) }, false},
		{"aborting", func(f *fakeGKE) { f.addOp(opSetSize, "ABORTING", poolLink(testPool)) }, false},
		{"missing type", func(f *fakeGKE) { f.addOp("", "RUNNING", poolLink(testPool)) }, true},
		{"read failure", func(f *fakeGKE) { f.opsErr = errors.New("provider detail") }, false},
		{"missing time", func(f *fakeGKE) { f.addOp(opAutoRepair, "RUNNING", poolLink(testPool)).Start = time.Time{} }, true},
		{"future", func(f *fakeGKE) {
			f.addOp(opAutoRepair, "RUNNING", poolLink(testPool)).Start = time.Now().Add(time.Hour)
		}, true},
		{"no name", func(f *fakeGKE) { f.addOp(opAutoRepair, "RUNNING", poolLink(testPool)).Name = "" }, true},
		{"unknown after running", func(f *fakeGKE) {
			f.addOp(opAutoRepair, "RUNNING", poolLink(testPool))
			f.addOp("UPGRADE_NODES", "UNKNOWN", poolLink(testPool))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGKE(3)
			s := created(t, testProvider(f))
			f.calls = nil
			tc.change(f)
			checkResizeRefusal(t, f, testProvider(f).ReplaceWithSuccessor(t.Context(), s))
			checkReleaseRefusal(t, f, testProvider(f).ReleaseSuccessor(t.Context(), s), tc.immediate)
		})
	}
}

// Replaying the request can recover an operation name by time alone. That
// is enough to avoid a second grow, but not to cancel the running one.
func TestAddFirstRecoveredResizeDoesNotAuthorizeAStockoutDelete(t *testing.T) {
	f := newFakeGKE(3)
	f.createErrors = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"}
	p := testProvider(f)
	plan := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	if _, err := f.SetPoolSize(t.Context(), testPool, 4); err != nil {
		t.Fatal(err)
	}
	f.ops[0].Status = "RUNNING"
	f.calls = nil
	recovered := prepare(t, testProvider(f), plan, cloud.SuccessorRequested)
	if recovered.State[stateOperation] == "" {
		t.Fatal("expected the resize name to be recovered")
	}
	checkReleaseRefusal(t, f, testProvider(f).ReleaseSuccessor(t.Context(), recovered), false)
}

// A direct reply proves which ID was returned. Cleanup must still check
// the operation behind it, even when no new member has appeared yet.
func TestAddFirstInvalidAcknowledgedResize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*operation)
	}{
		{"different pool", func(op *operation) { op.Target = poolLink(testPool + "-other") }},
		{"different type", func(op *operation) { op.Type = opAutoRepair }},
		{"running without start", func(op *operation) { op.Start = time.Time{} }},
		{"pending without start", func(op *operation) { op.Status, op.Start = "PENDING", time.Time{} }},
	} {
		for _, listed := range []bool{true, false} {
			path := "before delete"
			if !listed {
				path = "no new member"
			}
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				if listed {
					f.createErrors = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"}
				} else {
					f.HoldNextRequest()
				}
				s = prepare(t, p, s, cloud.SuccessorRequested)
				if s.State[stateResizeAcknowledged] != "true" || s.State[stateOperation] != f.ops[0].Name {
					t.Fatal("expected the resize ID from a direct reply")
				}
				f.calls = nil
				f.ops[0].Status = "RUNNING"
				tc.change(&f.ops[0])
				checkReleaseRefusal(t, f, testProvider(f).ReleaseSuccessor(t.Context(), s), true)
			})
		}
	}
}
