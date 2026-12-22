// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

const (
	resizeTo3 = "gcloud container clusters resize " + testCluster + " --node-pool " + testPool + " --num-nodes 3 --location " + testLocation + " --project " + testProject
	resizeTo2 = "gcloud container clusters resize " + testCluster + " --node-pool " + testPool + " --num-nodes 2 --location " + testLocation + " --project " + testProject
)

// replaced is a pool of three whose add-first replacement has ended: GKE has
// four nodes on record, the instance group has three.
func replaced(t *testing.T) (*fakeGKE, *Provider, cloud.Successor) {
	t.Helper()
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if f.recorded != 4 || f.groups[0].target != 3 {
		t.Fatalf("recorded %d, target %d after the replacement, want 4 and 3", f.recorded, f.groups[0].target)
	}
	f.calls = nil
	return f, p, s
}

// Once an add-first operation has ended, the size the pool had before it is
// written through GKE. It moves no node, and the next remove-first
// replacement in the pool plans that size; without the write it is refused.
func TestRecordedSizeIsSetAfterAnAddFirst(t *testing.T) {
	for name, end := range map[string]func(*testing.T) (*fakeGKE, *Provider, cloud.Successor){
		"replaced": replaced,
		"released": func(t *testing.T) (*fakeGKE, *Provider, cloud.Successor) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			return f, p, s
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, p, s := end(t)
			next := testInstance(2)
			var refusal *removefirst.PoolRestriction
			if _, err := p.PlanRemoveFirst(t.Context(), next, "inc-2-a1"); !errors.As(err, &refusal) {
				t.Fatalf("remove-first before the write = %v, want a refusal", err)
			}
			size, err := p.ObserveRecordedSize(t.Context(), s)
			if err != nil || size.State != addfirst.SizeStale || size.Size != "3 nodes per zone" || size.Recorded != "4 nodes per zone" || len(f.calls) != 0 {
				t.Fatalf("observed %+v, %v, calls %q", size, err, f.calls)
			}
			if want := resizeTo3 + " to record the size it has now, 3 nodes per zone"; size.Command != want {
				t.Fatalf("command %q, want %q", size.Command, want)
			}
			members := len(f.groups[0].members)
			if size, err := p.SetRecordedSize(t.Context(), s); err != nil || size.State != addfirst.SizeStale {
				t.Fatalf("set = %+v, %v", size, err)
			}
			if !slices.Equal(f.calls, []string{"setSize gpu 3"}) || f.recorded != 3 || len(f.groups[0].members) != members {
				t.Fatalf("calls %q, recorded %d, %d members, want one write that moves no node", f.calls, f.recorded, len(f.groups[0].members))
			}
			// Written already: a repeat sends nothing.
			if size, err := p.SetRecordedSize(t.Context(), s); err != nil || size.State != addfirst.SizeRecorded || size.Recorded != "3 nodes per zone" || len(f.calls) != 1 {
				t.Fatalf("repeat = %+v, %v, calls %q", size, err, f.calls)
			}
			plan, err := p.PlanRemoveFirst(t.Context(), next, "inc-2-a1")
			if err != nil || removefirst.PlannedSize(plan) != "3 nodes per zone" {
				t.Fatalf("remove-first after the write: plan %+v, %v", plan, err)
			}
		})
	}
}

// Only a pool that is quiet, at its size before the operation and still
// counted with the temporary node is written; every other state sends
// nothing.
func TestRecordedSizeIsNotSet(t *testing.T) {
	for name, tc := range map[string]struct {
		change       func(*fakeGKE, *cloud.Successor)
		state        addfirst.SizeState
		why, command string
	}{
		"autoscaler on": {change: func(f *fakeGKE, _ *cloud.Successor) { f.autoscaling = true }, state: addfirst.SizeAutoscaled},
		"autopilot":     {change: func(f *fakeGKE, _ *cloud.Successor) { f.autopilot = true }, state: addfirst.SizeAutoscaled},
		"another resize runs": {change: func(f *fakeGKE, _ *cloud.Successor) {
			f.addOp(opSetSize, "RUNNING", poolLink(testPool))
		}, state: addfirst.SizeWaiting},
		"group not stable": {change: func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].stable = false }, state: addfirst.SizeWaiting},
		"one node fewer now": {change: func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].target = 2 }, state: addfirst.SizeUnclear,
			why:     "node pool gpu has 2 nodes per zone now, not the 3 it had before the replacement",
			command: resizeTo2 + " to record the size it has now, 2 nodes per zone"},
		"one node more now":          {change: func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].target = 4 }, state: addfirst.SizeRecorded},
		"two nodes more now":         {change: func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].target = 5 }, state: addfirst.SizeSmaller},
		"record is smaller":          {change: func(f *fakeGKE, _ *cloud.Successor) { f.recorded = 2 }, state: addfirst.SizeSmaller},
		"record is the size already": {change: func(f *fakeGKE, _ *cloud.Successor) { f.recorded = 3 }, state: addfirst.SizeRecorded},
		// GKE shows no size: nothing says that it is right.
		"no record": {change: func(f *fakeGKE, _ *cloud.Successor) { f.recorded = 0 }, state: addfirst.SizeStale},
		"another zone": {change: func(f *fakeGKE, _ *cloud.Successor) {
			g := *f.groups[0]
			g.ref.name += "-b"
			f.groups = append(f.groups, &g)
		}, state: addfirst.SizeUnclear, why: "the zones of node pool gpu changed since the replacement was planned"},
		"planned without the record": {change: func(_ *fakeGKE, s *cloud.Successor) { delete(s.State, stateRecorded) }, state: addfirst.SizeUnclear,
			why:     "the node count GKE had on record for node pool gpu before the replacement is not known",
			command: resizeTo3 + " to record the size it has now, 3 nodes per zone"},
		"short before the plan": {change: func(f *fakeGKE, s *cloud.Successor) { s.State[stateRecorded] = "5" }, state: addfirst.SizeUnclear,
			why:     "node pool gpu had 3 nodes per zone before the replacement, fewer than the 5 GKE had on record",
			command: "--num-nodes 5 --location " + testLocation + " --project " + testProject + " to go back to 5 per zone, which adds nodes that the cloud provider can bill"},
		"short by the temporary node": {change: func(f *fakeGKE, s *cloud.Successor) { s.State[stateRecorded] = "4" }, state: addfirst.SizeUnclear,
			why:     "node pool gpu had 3 nodes per zone before the replacement, fewer than the 4 GKE had on record",
			command: resizeTo3 + " to keep 3 per zone, or " + strings.Replace(resizeTo3, "nodes 3", "nodes 4", 1) + " to go back to 4 per zone"},
		"pool deleted": {change: func(f *fakeGKE, s *cloud.Successor) { s.Pool = "old" }, state: addfirst.SizeGone},
	} {
		t.Run(name, func(t *testing.T) {
			f, p, s := replaced(t)
			tc.change(f, &s)
			size, err := p.ObserveRecordedSize(t.Context(), s)
			if err != nil || size.State != tc.state || size.Why != tc.why || !strings.Contains(size.Command, tc.command) {
				t.Fatalf("observed %+v, %v", size, err)
			}
			if tc.state == addfirst.SizeGone && size != (addfirst.RecordedSize{State: addfirst.SizeGone, Size: "3 nodes per zone"}) {
				t.Fatalf("a deleted pool is told as %+v", size)
			}
			if tc.state == addfirst.SizeUnclear && tc.command == "" && size.Command != "" {
				t.Fatalf("command %q for a pool whose size is not known", size.Command)
			}
			if strings.Contains(size.Why+size.Command, testName(testZone, 1)) {
				t.Fatalf("the texts name an instance: %+v", size)
			}
			if tc.state == addfirst.SizeStale {
				return
			}
			if again, err := p.SetRecordedSize(t.Context(), s); err != nil || again.State != tc.state || len(f.calls) != 0 {
				t.Fatalf("set = %+v, %v, calls %q", again, err, f.calls)
			}
		})
	}
}

// A pool that changes after the controller's read is not written: the write
// reads the pool again first, and lists the operations once more after that.
func TestRecordedSizeChangesBeforeTheWrite(t *testing.T) {
	resize := func(f *fakeGKE) { f.addOp(opSetSize, "RUNNING", poolLink(testPool)) }
	for name, tc := range map[string]struct {
		// list is the list of operations, counted from the first of the
		// write, before which the pool changes.
		list   int
		change func(*fakeGKE)
		state  addfirst.SizeState
		now    string
	}{
		"another size":                   {1, func(f *fakeGKE) { f.groups[0].target = 2 }, addfirst.SizeUnclear, "2 nodes per zone"},
		"a larger size":                  {1, func(f *fakeGKE) { f.groups[0].target = 6 }, addfirst.SizeSmaller, "6 nodes per zone"},
		"the autoscaler on":              {1, func(f *fakeGKE) { f.autoscaling = true }, addfirst.SizeAutoscaled, ""},
		"an operation":                   {1, resize, addfirst.SizeWaiting, ""},
		"nodes on the move":              {1, func(f *fakeGKE) { f.groups[0].stable = false }, addfirst.SizeWaiting, ""},
		"an operation after the re-read": {2, resize, addfirst.SizeWaiting, "3 nodes per zone"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p, s := replaced(t)
			if size, err := p.ObserveRecordedSize(t.Context(), s); err != nil || size.State != addfirst.SizeStale || size.Now != "3 nodes per zone" {
				t.Fatalf("observed %+v, %v", size, err)
			}
			f.opsN, f.atOps = 0, func(n int) {
				if n == tc.list {
					tc.change(f)
				}
			}
			size, err := p.SetRecordedSize(t.Context(), s)
			if err != nil || size.State != tc.state || size.Now != tc.now || len(f.calls) != 0 || f.recorded != 4 {
				t.Fatalf("set = %+v, %v, calls %q, recorded %d", size, err, f.calls, f.recorded)
			}
		})
	}
	t.Run("the operations cannot be listed again", func(t *testing.T) {
		f, p, s := replaced(t)
		down := errors.New("unavailable")
		f.opsN, f.atOps = 0, func(n int) {
			if n == 2 {
				f.opsErr = down
			}
		}
		if size, err := p.SetRecordedSize(t.Context(), s); !errors.Is(err, down) || size.State != addfirst.SizeUnknown || len(f.calls) != 0 {
			t.Fatalf("set = %+v, %v, calls %q", size, err, f.calls)
		}
	})
}

// A read that fails answers no state, and still names the size and the
// command the plan tells. A write that fails says which pool.
func TestRecordedSizeErrors(t *testing.T) {
	f, p, s := replaced(t)
	f.clusterErr = errors.New("unavailable")
	size, err := p.ObserveRecordedSize(t.Context(), s)
	if !errors.Is(err, f.clusterErr) || size.State != addfirst.SizeUnknown || size.Size != "3 nodes per zone" || !strings.HasPrefix(size.Command, resizeTo3) {
		t.Fatalf("observed %+v, %v", size, err)
	}
	if _, err := p.SetRecordedSize(t.Context(), s); !errors.Is(err, f.clusterErr) || len(f.calls) != 0 {
		t.Fatalf("set = %v, calls %q", err, f.calls)
	}
	f.clusterErr = nil
	f.setSizeErr = errors.New("permission denied")
	if _, err := p.SetRecordedSize(t.Context(), s); !errors.Is(err, f.setSizeErr) || !strings.Contains(err.Error(), "recording the size of node pool gpu failed") {
		t.Fatalf("set = %v", err)
	}
	if _, err := p.ObserveRecordedSize(t.Context(), newOperation()); err == nil {
		t.Fatal("an operation without a plan was observed")
	}
}

// Only GKE's own refusal says that a write did not arrive. An error of its
// server, a timeout and a lost connection leave it open.
func TestRecordedSizeRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		refused bool
	}{
		"forbidden":          {&googleapi.Error{Code: 403}, true},
		"bad request":        {&googleapi.Error{Code: 400}, true},
		"too many requests":  {fmt.Errorf("wrapped: %w", &googleapi.Error{Code: 429}), true},
		"request timeout":    {&googleapi.Error{Code: 408}, false},
		"server error":       {&googleapi.Error{Code: 503}, false},
		"no answer":          {context.DeadlineExceeded, false},
		"connection is lost": {io.ErrUnexpectedEOF, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, p, s := replaced(t)
			f.setSizeErr = tc.err
			_, err := p.SetRecordedSize(t.Context(), s)
			var fail *mutation.Failure
			if errors.Is(err, addfirst.ErrSizeRefused) != tc.refused || !errors.Is(err, tc.err) || !errors.As(err, &fail) || err.Error() != "gcp: recording the size of node pool gpu failed" {
				t.Fatalf("set = %v, want refused %v", err, tc.refused)
			}
		})
	}
}

// Turning the autoscaler on does not refresh GKE's record, so it is not
// written then. Once the autoscaler is off again, a record larger than the
// pool is refused with both commands, and with a smaller one the pool's
// current size is planned.
func TestRecordAfterTheAutoscaler(t *testing.T) {
	f, p, s := replaced(t)
	f.autoscaling = true
	if size, err := p.SetRecordedSize(t.Context(), s); err != nil || size.State != addfirst.SizeAutoscaled || len(f.calls) != 0 || f.recorded != 4 {
		t.Fatalf("set = %+v, %v, calls %q", size, err, f.calls)
	}
	f.autoscaling = false
	var refusal *removefirst.PoolRestriction
	_, err := p.PlanRemoveFirst(t.Context(), testInstance(2), "inc-2-a1")
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Reason, "--num-nodes 3 ") || !strings.Contains(refusal.Reason, "--num-nodes 4 ") {
		t.Fatalf("plan with a larger record = %v, want a refusal with both commands", err)
	}
	f.recorded = 2
	plan, err := p.PlanRemoveFirst(t.Context(), testInstance(2), "inc-2-a1")
	if err != nil || removefirst.PlannedSize(plan) != "3 nodes per zone" {
		t.Fatalf("plan with a smaller record %+v, %v, want the size the pool has", plan, err)
	}
}
