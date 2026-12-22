// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/capacityreason"
	"github.com/kubeneuron/kubeneuron/internal/cloud/cloudtest"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestSuccessorConformance(t *testing.T) {
	cloudtest.SuccessorConformance(t, cloudtest.SuccessorCase{Offline: &Provider{},
		Instance: testInstance(1),
		New: func(*testing.T) (cloud.SuccessorProvider, cloudtest.SuccessorCloud) {
			f := newFakeGKE(3)
			f.now = time.Now().UTC()
			return testProvider(f), f
		},
	})
}

// prepare runs PrepareSuccessor until the wanted phase, or fails.
func prepare(t *testing.T, p *Provider, s cloud.Successor, want cloud.SuccessorPhase) cloud.Successor {
	t.Helper()
	for range 3 {
		next, err := p.PrepareSuccessor(t.Context(), s)
		if err != nil {
			t.Fatalf("prepare from %q: %v", s.Phase, err)
		}
		s = next
		if s.UnrequestedPlan() {
			s.RequestedAt = fakeStartTime
		}
		if s.Phase == want {
			return s
		}
	}
	t.Fatalf("phase %q, want %q", s.Phase, want)
	return s
}

func newOperation() cloud.Successor {
	return cloud.Successor{Operation: "inc-1-a1", Instance: testInstance(1)}
}

func created(t *testing.T, p *Provider) cloud.Successor {
	t.Helper()
	return prepare(t, p, prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested), cloud.SuccessorCreated)
}

// The pool grows by one through GKE, the one new member is the successor,
// and the replacement deletes only the old instance, which leaves the pool at
// its size. Nothing names the operation in Google Cloud.
func TestAddFirstGrowsThePoolAndRemovesTheOldInstance(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	if len(f.calls) != 0 || s.Pool != testPool || s.State[stateSize] != "3" {
		t.Fatalf("planning wrote %q; plan %+v", f.calls, s)
	}
	s = prepare(t, p, s, cloud.SuccessorRequested)
	if !slices.Equal(f.calls, []string{"setSize gpu 4"}) || s.State[stateOperation] == "" {
		t.Fatalf("calls=%q state=%v after the request", f.calls, s.State)
	}
	s = prepare(t, p, s, cloud.SuccessorCreated)
	if want := "gce://" + testProject + "/" + testZone + "/" + testName(testZone, 3); s.ProviderID != want {
		t.Fatalf("successor %q, want %q", s.ProviderID, want)
	}
	f.calls = nil
	if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 1)}) || f.groups[0].target != 3 {
		t.Fatalf("calls=%q target=%d", f.calls, f.groups[0].target)
	}
	f.calls = nil
	if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil || len(f.calls) != 0 {
		t.Fatalf("retry: %v, calls %q", err, f.calls)
	}
	for _, op := range f.ops {
		if strings.Contains(op.Target, "inc-1") {
			t.Fatalf("operation %+v names the incident", op)
		}
	}
}

func TestAddFirstIsUnavailableWhereGKEOwnsTheSize(t *testing.T) {
	for name, tc := range map[string]struct {
		f    *fakeGKE
		want string
	}{
		"autoscaled": {func() *fakeGKE { f := newFakeGKE(3); f.autoscaling = true; return f }(), "autoscaler"},
		"multi-zone": {newFakeGKE(3, testZone, "us-central1-b"), "add-first would add a node in every zone of this pool"},
		"autopilot":  {func() *fakeGKE { f := newFakeGKE(3); f.autopilot = true; return f }(), "Autopilot"},
	} {
		p := testProvider(tc.f)
		var refusal *cloud.PoolRefusal
		if err := p.CheckAddFirst(t.Context(), testInstance(1)); !errors.As(err, &refusal) || refusal.Code != name || !errors.Is(err, cloud.ErrAddFirstUnavailable) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: CheckAddFirst = %v", name, err)
		}
		if _, err := p.PrepareSuccessor(t.Context(), newOperation()); !errors.Is(err, cloud.ErrAddFirstUnavailable) {
			t.Fatalf("%s: plan = %v", name, err)
		}
	}
	if err := testProvider(newFakeGKE(3)).CheckAddFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("fixed-size pool: %v", err)
	}
}

func TestAnyPoolZoneGKEAddFirst(t *testing.T) {
	if err := testProvider(newFakeGKE(3)).CheckAddFirstInZone(t.Context(), testInstance(1), recoverymode.AnyPoolZone, nil); err != nil {
		t.Fatal(err)
	}
	p := testProvider(newFakeGKE(3, testZone, "us-central1-b"))
	var refusal *cloud.PoolRefusal
	err := p.CheckAddFirstInZone(t.Context(), testInstance(1), recoverymode.AnyPoolZone, nil)
	if !errors.As(err, &refusal) || refusal.Code != cloud.PoolMultiZone || refusal.Reason != "add-first would add a node in every zone of this pool; replacement.successorZone: AnyPoolZone does not change this on GKE" || refusal.Action != "use a single-zone node pool, or set RemoveFirst in the remediation policy that applies to these nodes" {
		t.Fatalf("multi-zone check: %v", err)
	}
}

func TestAddFirstRefusesAPoolChangedSinceThePlan(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.groups[0].target = 2
	f.groups[0].members = f.groups[0].members[1:]
	if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrAddFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q; want a refusal without a call", err, f.calls)
	}
}

// Another operation on the pool is waited for, not joined.
func TestAddFirstWaitsForAForeignOperation(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	op := f.addOp("UPGRADE_NODES", "RUNNING", poolLink(testPool))
	if _, err := p.PrepareSuccessor(t.Context(), planned); err == nil || errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q", err, f.calls)
	}
	op.Status = opDone
	prepare(t, p, planned, cloud.SuccessorRequested)
}

// Two resizes the plan had not seen cannot be told apart.
func TestAddFirstWithTwoUnknownResizesNeedsAnOperator(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.addOp(opSetSize, opDone, poolLink(testPool))
	f.addOp(opSetSize, opDone, poolLink(testPool))
	if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q", err, f.calls)
	}
}

// Resizes from before the plan are not taken for this operation's.
func TestAddFirstIgnoresResizesFromBeforeThePlan(t *testing.T) {
	f := newFakeGKE(3)
	f.addOp(opSetSize, opDone, poolLink(testPool))
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	if f.requests != 1 || s.State[stateOperation] == "operation-1" {
		t.Fatalf("requests=%d state=%v", f.requests, s.State)
	}
}

// No capacity: the new member fails to come up, the settle reports it, and
// the release deletes just that member.
func TestAddFirstWithoutCapacityDeletesOnlyTheNewMember(t *testing.T) {
	f := newFakeGKE(3)
	f.createErrors = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"}
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrReplacementCapacity) {
		t.Fatalf("settle = %v, want capacity", err)
	}
	f.calls = nil
	if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 3)}) || f.groups[0].target != 3 {
		t.Fatalf("calls=%q target=%d", f.calls, f.groups[0].target)
	}
	f.calls = nil
	// A restart before the outcome was saved has no name to check.
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, addfirst.ErrSuccessorUnidentified) || len(f.calls) != 0 {
		t.Fatalf("second release: %v, calls %q", err, f.calls)
	}
}

// A refusal for quota names the quota and region that Compute Engine named
// for the new member, and nothing else of its message.
func TestAddFirstWithoutQuotaNamesTheQuota(t *testing.T) {
	for name, tc := range map[string]struct {
		codes, messages []string
		want            string
	}{
		"regional quota": {[]string{"QUOTA_EXCEEDED"},
			[]string{"Instance '" + testName(testZone, 3) + "' creation failed: Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1."},
			"The cloud refused a new node: quota PREEMPTIBLE_NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider."},
		"message in another form": {[]string{"QUOTA_EXCEEDED"}, []string{"quota exceeded"}, capacityreason.Quota.Guidance()},
		"no message":              {[]string{"QUOTA_EXCEEDED"}, nil, capacityreason.Quota.Guidance()},
		"the quota code second": {[]string{"CONDITION_NOT_MET", "QUOTA_EXCEEDED"},
			[]string{"Quota 'CPUS' exceeded.  Limit: 8.0 in region us-central1.", "Quota 'NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1."},
			"The cloud refused a new node: quota NVIDIA_T4_GPUS in region us-central1 is used up. Request an increase of this quota from the cloud provider."},
		"no capacity": {[]string{"ZONE_RESOURCE_POOL_EXHAUSTED"},
			[]string{"Quota 'NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1."}, capacityreason.Unavailable.Guidance()},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			f.createErrors, f.createMessages = tc.codes, tc.messages
			p := testProvider(f)
			s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
			_, err := p.PrepareSuccessor(t.Context(), s)
			if !errors.Is(err, cloud.ErrReplacementCapacity) {
				t.Fatalf("settle = %v, want capacity", err)
			}
			if got := capacityreason.GuidanceOf(err); got != tc.want {
				t.Fatalf("guidance = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAddFirstFailedResizeIsCapacity(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.HoldNextRequest()
	s = prepare(t, p, s, cloud.SuccessorRequested)
	f.held = false
	for i := range f.ops {
		f.ops[i].Status, f.ops[i].ErrorCode, f.ops[i].Error = opDone, codes.ResourceExhausted, "quota"
	}
	f.groups[0].target = 3
	if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrReplacementCapacity) {
		t.Fatalf("settle = %v, want capacity", err)
	}
	f.calls = nil
	// The failure gives no name to check outside the pool.
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, addfirst.ErrSuccessorUnidentified) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q", err, f.calls)
	}
}

func TestAddFirstWithTwoNewMembersNeedsAnOperator(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	f.groups[0].target = 5
	f.groups[0].grow(5, nil)
	if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("settle = %v, want needs-operator", err)
	}
	f.calls = nil
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want needs-operator and no change", err, f.calls)
	}
}

func TestAddFirstReleaseDeletesOnlyTheSuccessor(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.calls = nil
	if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 3)}) || f.groups[0].target != 3 {
		t.Fatalf("calls=%q target=%d", f.calls, f.groups[0].target)
	}
}

// The release deletes the new member only from a pool that, as read right
// before, keeps all its planned members. In any other pool the new member may
// be what is left in the place of one that went, so it stays, and a person is
// asked. A read that failed, or a new member that is leaving already, is tried
// again: neither is a delete, nor a success, nor a reason to call anyone. A
// member that no poll identified yet is returned, not deleted.
func TestAddFirstReleaseKeepsTheSuccessorUnlessThePoolIsWhole(t *testing.T) {
	old, other, added := testName(testZone, 1), testName(testZone, 2), testName(testZone, 3)
	action := func(name, action string) func(*fakeGKE) {
		return func(f *fakeGKE) {
			for i, m := range f.groups[0].members {
				if m.Name == name {
					f.groups[0].members[i].Action = action
				}
			}
		}
	}
	unread := errors.New("503 backend error")
	for name, tc := range map[string]struct {
		change  func(*fakeGKE)
		deletes bool
		want    string
	}{
		"whole":                               {func(*fakeGKE) {}, true, "done"},
		"another repaired in place":           {action(other, "RECREATING"), true, "done"},
		"old one gone":                        {func(f *fakeGKE) { f.leave(old) }, false, "operator"},
		"another gone":                        {func(f *fakeGKE) { f.leave(other) }, false, "operator"},
		"another gone, size not yet":          {func(f *fakeGKE) { f.leave(other); f.groups[0].target = 4 }, false, "operator"},
		"old one being deleted":               {func(f *fakeGKE) { action(old, "DELETING")(f); f.groups[0].target = 3 }, false, "operator"},
		"another being deleted":               {func(f *fakeGKE) { action(other, "DELETING")(f); f.groups[0].target = 3 }, false, "operator"},
		"another being deleted, size not yet": {action(other, "DELETING"), false, "operator"},
		"another being abandoned":             {action(other, "ABANDONING"), false, "operator"},
		"size set back":                       {func(f *fakeGKE) { f.groups[0].target = 3 }, false, "operator"},
		"size raised":                         {func(f *fakeGKE) { f.groups[0].target = 5 }, false, "operator"},
		"new one being abandoned":             {func(f *fakeGKE) { action(added, "ABANDONING")(f); f.groups[0].target = 3 }, false, "leaving"},
		"new one being deleted":               {func(f *fakeGKE) { action(added, "DELETING")(f); f.groups[0].target = 3 }, false, "leaving"},
		"new one being deleted, size not yet": {action(added, "DELETING"), false, "leaving"},
		"new one being deleted, size too low": {func(f *fakeGKE) { action(added, "DELETING")(f); f.groups[0].target = 2 }, false, "operator"},
		"new one and another being deleted": {func(f *fakeGKE) {
			action(added, "DELETING")(f)
			action(other, "DELETING")(f)
			f.groups[0].target = 2
		}, false, "operator"},
		"new one and another gone":            {func(f *fakeGKE) { f.leave(added); f.leave(other) }, false, "operator"},
		"new one gone, another being deleted": {func(f *fakeGKE) { f.leave(added); action(other, "DELETING")(f) }, false, "operator"},
		"new one gone, another abandoned":     {func(f *fakeGKE) { f.leave(added); action(other, "ABANDONING")(f) }, false, "operator"},
		"new one gone, size not yet":          {func(f *fakeGKE) { f.leave(added); f.groups[0].target = 4 }, false, "operator"},
		"new one gone, its growth unread":     {func(f *fakeGKE) { f.leave(added); f.operationErr = unread }, false, "retry"},
		"another gone, reads failing":         {func(f *fakeGKE) { f.leave(other); f.groupErr = unread }, false, "retry"},
		"pool unread":                         {func(f *fakeGKE) { f.clusterErr = unread }, false, "retry"},
		"members unread":                      {func(f *fakeGKE) { f.membersErr = unread }, false, "retry"},
		"size unread":                         {func(f *fakeGKE) { f.groupErr = unread }, false, "retry"},
		"operations unread":                   {func(f *fakeGKE) { f.opsErr = unread }, false, "retry"},
	} {
		for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorRequested, cloud.SuccessorCreated} {
			t.Run(name+"/"+string(phase), func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
				if phase == cloud.SuccessorCreated {
					s = prepare(t, p, s, cloud.SuccessorCreated)
				}
				tc.change(f)
				f.calls = nil
				size, answer := f.groups[0].target, tc.want
				var want []string
				if tc.deletes && phase == cloud.SuccessorRequested {
					answer = "unchecked"
				} else if tc.deletes {
					want, size = []string{"delete " + testZone + " " + added}, 3
				}
				err := p.ReleaseSuccessor(t.Context(), s)
				if got := releaseAnswer(err); got != answer {
					t.Fatalf("release = %v (%s), want %s", err, got, answer)
				}
				if !slices.Equal(f.calls, want) || f.groups[0].target != size {
					t.Fatalf("calls %q at size %d, want %q at %d", f.calls, f.groups[0].target, want, size)
				}
			})
		}
	}
}

// A release that keeps the new machine because the old one leaves the pool, or
// has left it, says so in its error, which is what the controller log shows.
func TestAddFirstReleaseSaysThatTheOldInstanceLeaves(t *testing.T) {
	old := testName(testZone, 1)
	for name, change := range map[string]func(*fakeGKE){
		"being deleted": func(f *fakeGKE) {
			f.groups[0].members[1].Action = "DELETING"
			f.groups[0].target = 3
		},
		"being deleted, size not yet": func(f *fakeGKE) { f.groups[0].members[1].Action = "DELETING" },
		"gone, size not yet":          func(f *fakeGKE) { f.leave(old); f.groups[0].target = 4 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			if m := f.groups[0].members[1].Name; m != old {
				t.Fatalf("member 1 is %s, want the old instance %s", m, old)
			}
			change(f)
			f.calls = nil
			err := p.ReleaseSuccessor(t.Context(), s)
			want := "instance " + old + " of operation " + s.Operation + " is gone or being deleted from node pool " + testPool + ", so successor " + s.ProviderID + " stays"
			if releaseAnswer(err) != "operator" || !strings.Contains(err.Error(), want) || len(f.calls) != 0 {
				t.Fatalf("release = %v with calls %q, want %q and no call", err, f.calls, want)
			}
		})
	}
}

// releaseAnswer is what a release asks of its caller.
func releaseAnswer(err error) string {
	var leaving *addfirst.SuccessorLeaving
	var unchecked *addfirst.SuccessorUnchecked
	switch {
	case err == nil:
		return "done"
	case errors.As(err, &unchecked) && !errors.Is(err, cloud.ErrNeedsOperator):
		return "unchecked"
	case errors.Is(err, addfirst.ErrSuccessorRemains) && errors.Is(err, cloud.ErrNeedsOperator):
		return "remains"
	case errors.Is(err, cloud.ErrNeedsOperator):
		return "operator"
	case errors.As(err, &leaving):
		return "leaving"
	}
	return "retry"
}

// A new member that was leaving its pool already is followed by name until
// Compute Engine shows its machine deleted: an abandoned one leaves the list
// just the same, and still runs.
func TestAddFirstReleaseFollowsASuccessorThatIsLeaving(t *testing.T) {
	added := testName(testZone, 3)
	for name, tc := range map[string]struct {
		status  string
		deleted bool
		err     error
		want    string
	}{
		"deleted":    {deleted: true, want: "done"},
		"stopping":   {status: "STOPPING", want: "leaving"},
		"running":    {status: "RUNNING", want: "remains"},
		"terminated": {status: "TERMINATED", want: "remains"}, // stopped; its disks are billed
		"unread":     {err: errors.New("503 backend error"), want: "leaving"},
	} {
		for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorRequested, cloud.SuccessorCreated} {
			t.Run(name+"/"+string(phase), func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
				if phase == cloud.SuccessorCreated {
					s = prepare(t, p, s, cloud.SuccessorCreated)
				}
				f.calls = nil
				f.groups[0].members[3].Action = "ABANDONING"
				var leaving *addfirst.SuccessorLeaving
				if err := p.ReleaseSuccessor(t.Context(), s); !errors.As(err, &leaving) || errors.Is(err, cloud.ErrNeedsOperator) {
					t.Fatalf("release = %v, want the leaving successor", err)
				}
				s = leaving.Successor
				f.leave(added)
				f.statuses = map[string]string{added: tc.status}
				if tc.deleted {
					f.deleted = append(f.deleted, added)
				}
				f.instanceErrs = []error{tc.err}
				err := testProvider(f).ReleaseSuccessor(t.Context(), s)
				if got := releaseAnswer(err); got != tc.want || len(f.calls) != 0 {
					t.Fatalf("release = %v (%s), calls %q; want %s and no write", err, got, f.calls, tc.want)
				}
			})
		}
	}
}

// GKE does not keep its operations: a successor once found leaving is followed
// all the same, from a record with the resize's name and from one without it.
func TestAddFirstReleaseFollowsALeavingSuccessorWithoutItsResize(t *testing.T) {
	added := testName(testZone, 3)
	for name, tc := range map[string]struct {
		change func(*fakeGKE)
		want   string
	}{
		"still leaving":         {func(*fakeGKE) {}, "leaving"},
		"outside, running":      {func(f *fakeGKE) { f.leave(added) }, "remains"},
		"outside, stopping":     {func(f *fakeGKE) { f.leave(added); f.statuses = map[string]string{added: "STOPPING"} }, "leaving"},
		"outside, unread":       {func(f *fakeGKE) { f.leave(added); f.instanceErrs = []error{errors.New("503 backend error")} }, "leaving"},
		"deleted":               {func(f *fakeGKE) { f.leave(added); f.deleted = []string{added} }, "done"},
		"deleted, another gone": {func(f *fakeGKE) { f.leave(added); f.deleted = []string{added}; f.leave(testName(testZone, 2)) }, "operator"},
		"deleted, size not yet": {func(f *fakeGKE) { f.leave(added); f.deleted = []string{added}; f.groups[0].target = 4 }, "operator"},
		"staying after all":     {func(f *fakeGKE) { f.groups[0].members[3].Action = "NONE" }, "unchecked"},
		"another in its place": {func(f *fakeGKE) {
			f.groups[0].members[3] = member{Name: testName(testZone, 7), Action: "NONE", Status: "RUNNING"}
		}, "operator"},
	} {
		for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorPlanned, cloud.SuccessorRequested, cloud.SuccessorCreated} {
			for _, saved := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/resize saved %t", name, phase, saved), func(t *testing.T) {
					f := newFakeGKE(3)
					p := testProvider(f)
					s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
					switch phase {
					case cloud.SuccessorPlanned:
						s.RequestedAt = f.now
						f.LoseNextAnswer()
						if _, err := p.PrepareSuccessor(t.Context(), s); err == nil {
							t.Fatal("the lost answer reported no error")
						}
					case cloud.SuccessorCreated:
						s = prepare(t, p, prepare(t, p, s, cloud.SuccessorRequested), cloud.SuccessorCreated)
					default:
						s = prepare(t, p, s, cloud.SuccessorRequested)
					}
					f.groups[0].members[3].Action = "ABANDONING"
					var leaving *addfirst.SuccessorLeaving
					if err := p.ReleaseSuccessor(t.Context(), s); !errors.As(err, &leaving) {
						t.Fatalf("release = %v, want the leaving successor", err)
					}
					s = leaving.Successor
					if s.State[stateOperation] != f.ops[0].Name || s.State[stateLeaving] != added {
						t.Fatalf("state %v, want the resize %s and the member %s", s.State, f.ops[0].Name, added)
					}
					if !saved {
						delete(s.State, stateOperation)
					}
					f.ops, f.calls = nil, nil
					tc.change(f)
					if phase == cloud.SuccessorRequested && saved {
						// The cleanup polls such an operation first.
						if next, err := p.PrepareSuccessor(t.Context(), s); err != nil && !errors.Is(err, cloud.ErrNeedsOperator) {
							t.Fatalf("poll = %+v, %v; want no error to try again", next, err)
						}
					}
					want, calls := tc.want, []string(nil)
					if want == "unchecked" && phase == cloud.SuccessorCreated {
						want, calls = "done", []string{"delete " + testZone + " " + added}
					}
					err := testProvider(f).ReleaseSuccessor(t.Context(), s)
					if got := releaseAnswer(err); got != want || !slices.Equal(f.calls, calls) {
						t.Fatalf("release = %v (%s), calls %q; want %s and %q", err, got, f.calls, want, calls)
					}
				})
			}
		}
	}
}

// Another new member than the one that was leaving is not the operation's to
// delete.
func TestAddFirstReleaseKeepsAnotherNewMember(t *testing.T) {
	for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorRequested, cloud.SuccessorCreated} {
		f := newFakeGKE(3)
		p := testProvider(f)
		s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
		if phase == cloud.SuccessorCreated {
			s = prepare(t, p, s, cloud.SuccessorCreated)
		} else {
			s.State = withState(s.State, stateLeaving, testName(testZone, 3))
		}
		f.leave(testName(testZone, 3))
		f.groups[0].target = 4
		f.groups[0].grow(4, nil)
		if len(f.groups[0].members) != 4 {
			t.Fatalf("members %v", memberNames(f.groups[0].members))
		}
		f.calls = nil
		if err := p.ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "operator" || len(f.calls) != 0 {
			t.Fatalf("%s: release = %v, calls %q; want needs-operator and no write", phase, err, f.calls)
		}
	}
}

// A growth whose answer was lost is the operation's own, whatever size the
// group has by now: the pool it left is checked like any other.
func TestAddFirstReleaseAfterALostGrowthChecksThePool(t *testing.T) {
	old, other, added := testName(testZone, 1), testName(testZone, 2), testName(testZone, 3)
	for name, tc := range map[string]struct {
		change func(*fakeGKE)
		want   string
		writes int
	}{
		"whole":                      {func(*fakeGKE) {}, "unchecked", 0},
		"another gone":               {func(f *fakeGKE) { f.leave(other) }, "operator", 0},
		"another gone, size not yet": {func(f *fakeGKE) { f.leave(other); f.groups[0].target = 4 }, "operator", 0},
		"old one gone":               {func(f *fakeGKE) { f.leave(old) }, "operator", 0},
		"new one and another gone":   {func(f *fakeGKE) { f.leave(added); f.leave(other) }, "operator", 0},
		"size set back":              {func(f *fakeGKE) { f.groups[0].target = 3 }, "operator", 0},
		"new one being deleted":      {func(f *fakeGKE) { f.groups[0].members[3].Action = "DELETING"; f.groups[0].target = 3 }, "leaving", 0},
		"new one gone":               {func(f *fakeGKE) { f.leave(added) }, "operator", 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			plan := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
			plan.RequestedAt = f.now
			f.LoseNextAnswer()
			if _, err := p.PrepareSuccessor(t.Context(), plan); err == nil || len(f.groups[0].members) != 4 {
				t.Fatalf("request = %v with members %v, want the pool grown and the answer lost", err, memberNames(f.groups[0].members))
			}
			tc.change(f)
			f.calls = nil
			if err := testProvider(f).ReleaseSuccessor(t.Context(), plan); releaseAnswer(err) != tc.want || len(f.calls) != tc.writes {
				t.Fatalf("release = %v, calls %q; want %s after %d writes", err, f.calls, tc.want, tc.writes)
			}
		})
	}
}

// A new member that the release is the first to see may run work already, so
// the release returns it as the created successor and deletes nothing. Asked
// again with that successor, it deletes it.
func TestAddFirstReleaseReturnsASuccessorThatNobodyChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		lost    bool
		member  member // Action and Status of the new member
		deletes bool   // at once
	}{
		"answer lost, running":           {true, member{Action: "NONE", Status: "RUNNING"}, false},
		"requested, running":             {false, member{Action: "NONE", Status: "RUNNING"}, false},
		"requested, being verified":      {false, member{Action: "VERIFYING", Status: "RUNNING"}, false},
		"requested, created and running": {false, member{Action: "CREATING", Status: "RUNNING"}, false},
		"requested, recreated":           {false, member{Action: "RECREATING", Status: "STAGING"}, false},
		"requested, status unknown":      {false, member{Action: "NONE"}, false},
		"requested, stopped":             {false, member{Action: "NONE", Status: "TERMINATED"}, false},
		"answer lost, no machine yet":    {true, member{Action: "CREATING"}, true},
		"requested, no machine yet":      {false, member{Action: "CREATING"}, true},
		"requested, pending":             {false, member{Action: "CREATING", Status: "PENDING"}, true},
		"requested, provisioning":        {false, member{Action: "CREATING", Status: "PROVISIONING"}, true},
		"requested, staging, one try":    {false, member{Action: "CREATING_WITHOUT_RETRIES", Status: "STAGING"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
			if tc.lost {
				s.RequestedAt = f.now
				f.LoseNextAnswer()
				if _, err := p.PrepareSuccessor(t.Context(), s); err == nil {
					t.Fatal("the lost answer reported no error")
				}
			} else {
				s = prepare(t, p, s, cloud.SuccessorRequested)
			}
			m := &f.groups[0].members[3]
			m.Action, m.Status = tc.member.Action, tc.member.Status
			f.calls = nil
			want := []string{"delete " + testZone + " " + testName(testZone, 3)}
			err := testProvider(f).ReleaseSuccessor(t.Context(), s)
			if tc.deletes {
				if err != nil || !slices.Equal(f.calls, want) {
					t.Fatalf("release = %v, calls %q; want %q", err, f.calls, want)
				}
				return
			}
			var found *addfirst.SuccessorUnchecked
			if !errors.As(err, &found) || errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
				t.Fatalf("release = %v, calls %q; want the unchecked successor and no write", err, f.calls)
			}
			next := found.Successor
			if next.Phase != cloud.SuccessorCreated || next.ProviderID != "gce://"+f.groups[0].ref.project+"/"+testZone+"/"+testName(testZone, 3) ||
				next.Operation != s.Operation || next.Instance != s.Instance || next.Pool != s.Pool || next.State[stateMembers] != s.State[stateMembers] || next.State[stateOperation] == "" {
				t.Fatalf("successor %+v of %+v", next, s)
			}
			if err := testProvider(f).ReleaseSuccessor(t.Context(), next); err != nil || !slices.Equal(f.calls, want) || f.groups[0].target != 3 {
				t.Fatalf("release = %v, calls %q at size %d; want %q", err, f.calls, f.groups[0].target, want)
			}
		})
	}
}

// The successor that was leaving is the only one that this operation can have
// added: another member that takes its place is neither promoted nor deleted.
func TestAddFirstKeepsTheMemberThatFollowsALeavingSuccessor(t *testing.T) {
	added := testName(testZone, 3)
	for name, tc := range map[string]struct {
		created, poll bool
		next          func(*fakeGKE)
		want          string
	}{
		"requested, polled again":     {false, true, func(f *fakeGKE) { f.groups[0].target = 4; f.groups[0].grow(4, nil) }, "operator"},
		"requested, not polled again": {false, false, func(f *fakeGKE) { f.groups[0].target = 4; f.groups[0].grow(4, nil) }, "operator"},
		"created":                     {true, false, func(f *fakeGKE) { f.groups[0].target = 4; f.groups[0].grow(4, nil) }, "operator"},
		"deleted":                     {false, true, func(f *fakeGKE) { f.deleted = append(f.deleted, added) }, "done"},
		"abandoned":                   {false, true, func(*fakeGKE) {}, "remains"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
			if tc.created {
				s = prepare(t, p, s, cloud.SuccessorCreated)
			}
			f.groups[0].members[3].Action = "ABANDONING"
			var leaving *addfirst.SuccessorLeaving
			if err := p.ReleaseSuccessor(t.Context(), s); !errors.As(err, &leaving) {
				t.Fatalf("release = %v, want the leaving successor", err)
			}
			s = leaving.Successor
			f.leave(added)
			tc.next(f)
			f.calls = nil
			p = testProvider(f)
			if tc.poll {
				next, err := p.PrepareSuccessor(t.Context(), s)
				if next.Phase == cloud.SuccessorCreated || tc.want == "operator" && !errors.Is(err, cloud.ErrNeedsOperator) {
					t.Fatalf("poll = %+v, %v; want no created successor", next, err)
				}
			}
			if err := p.ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != tc.want || len(f.calls) != 0 {
				t.Fatalf("release = %v (%s), calls %q; want %s and no write", err, releaseAnswer(err), f.calls, tc.want)
			}
		})
	}
}

// A created successor is deleted, or taken for gone, only under the whole
// provider ID that was saved: its project, zone and name.
func TestAddFirstReleaseComparesTheWholeProviderID(t *testing.T) {
	added := testName(testZone, 3)
	for name, change := range map[string]func(*instance, *cloud.Successor){
		"project": func(in *instance, _ *cloud.Successor) { in.project = "other-project" },
		"zone":    func(in *instance, _ *cloud.Successor) { in.zone = "us-central1-b" },
		"name":    func(in *instance, _ *cloud.Successor) { in.name = "other-machine" },
		"leaving": func(_ *instance, s *cloud.Successor) { s.State = withState(s.State, stateLeaving, "other-machine") },
	} {
		for _, gone := range []bool{false, true} {
			if gone && name == "name" {
				continue // nothing in the pool tells the names apart
			}
			t.Run(fmt.Sprintf("%s, gone %t", name, gone), func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := created(t, p)
				in, err := parseInstance(s.ProviderID)
				if err != nil {
					t.Fatal(err)
				}
				change(&in, &s)
				s.ProviderID = in.providerID()
				if gone {
					f.leave(added)
					f.deleted = append(f.deleted, added)
				}
				f.calls = nil
				size := f.groups[0].target
				if err := p.ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "operator" || len(f.calls) != 0 || f.groups[0].target != size {
					t.Fatalf("release = %v, calls %q; want needs-operator and no write", err, f.calls)
				}
			})
		}
	}
}

// A resize known to precede the request is different from no history:
// in the latter case the request may have reached GKE.
func TestAddFirstReleaseWithoutAGrowthStillChecksThePool(t *testing.T) {
	for name, early := range map[string]bool{"no resize": false, "someone else's earlier resize": true} {
		unchanged := "operator"
		if early {
			unchanged = "done"
		}
		for _, tc := range []struct {
			change func(*fakeGKE)
			want   string
		}{
			{func(*fakeGKE) {}, unchanged},
			{func(f *fakeGKE) { f.leave(testName(testZone, 2)) }, "operator"},
			{func(f *fakeGKE) { f.groups[0].members[2].Action = "ABANDONING" }, "operator"},
		} {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
			if early {
				f.addOp(opSetSize, opDone, poolLink(testPool))
				f.now = f.now.Add(time.Hour)
			}
			s.RequestedAt = f.now
			f.calls = nil
			tc.change(f)
			if err := p.ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != tc.want || len(f.calls) != 0 {
				t.Fatalf("%s: release = %v, calls %q; want %s and no write", name, err, f.calls, tc.want)
			}
		}
	}
}

// A pool that is not as planned, with no resize of the operation listed, may
// still have grown by it: nothing is called undone.
func TestAddFirstReleaseOfAnUnlistedGrowthNeedsAnOperator(t *testing.T) {
	added := testName(testZone, 3)
	for name, change := range map[string]func(*fakeGKE){
		"grown":              func(*fakeGKE) {},
		"no member yet":      func(f *fakeGKE) { f.leave(added); f.groups[0].target = 4 },
		"size set back":      func(f *fakeGKE) { f.groups[0].target = 3 },
		"new member leaving": func(f *fakeGKE) { f.groups[0].members[3].Action = "ABANDONING"; f.groups[0].target = 3 },
	} {
		f := newFakeGKE(3)
		p := testProvider(f)
		s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
		s.RequestedAt = f.now
		f.LoseNextAnswer()
		if _, err := p.PrepareSuccessor(t.Context(), s); err == nil {
			t.Fatal("the lost answer reported no error")
		}
		f.ops, f.calls = nil, nil
		change(f)
		if err := testProvider(f).ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "operator" || len(f.calls) != 0 {
			t.Fatalf("%s: release = %v, calls %q; want needs-operator and no write", name, err, f.calls)
		}
	}
}

// The request's own resize is saved, GKE no longer lists it and no new member
// was ever seen. A retry cannot bring that history back.
func TestAddFirstReleaseHandsOverWhenItsResizeIsGoneAndNoMemberWasSeen(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	f.leave(testName(testZone, 3))
	f.groups[0].target = 3
	f.ops, f.calls = nil, nil
	err := testProvider(f).ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, addfirst.ErrSuccessorUnidentified) || !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want handover and no write", err, f.calls)
	}
}

// A group that lists another number of members than its size is not planned
// from: its missing member would later pass for the new one.
func TestAddFirstWaitsForEveryMemberBeforeThePlan(t *testing.T) {
	for _, target := range []int32{2, 4} {
		f := newFakeGKE(3)
		f.groups[0].target = target
		p := testProvider(f)
		s, err := p.PrepareSuccessor(t.Context(), newOperation())
		if err == nil || errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, cloud.ErrAddFirstUnavailable) || s.Phase != "" || len(f.calls) != 0 {
			t.Fatalf("size %d: plan = %+v, %v, calls %q; want to wait", target, s, err, f.calls)
		}
		f.groups[0].target = 3
		prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	}
}

// A saved plan that names another number of members than its size cannot tell
// the new member from an old one: nothing grows, is taken for the successor or
// is deleted, and its release is never called done.
func TestAddFirstPlanThatMissesAMemberNeedsAnOperator(t *testing.T) {
	names := func(numbers ...int) string {
		var out []string
		for _, n := range numbers {
			out = append(out, testName(testZone, n))
		}
		return strings.Join(out, ",")
	}
	for name, members := range map[string]string{"one short": names(0, 1), "one more": names(0, 1, 2, 5)} {
		for _, phase := range []cloud.SuccessorPhase{cloud.SuccessorPlanned, cloud.SuccessorRequested, cloud.SuccessorCreated} {
			t.Run(name+"/"+string(phase), func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
				if phase != cloud.SuccessorPlanned {
					s = prepare(t, p, s, cloud.SuccessorRequested)
				}
				if phase == cloud.SuccessorCreated {
					s = prepare(t, p, s, cloud.SuccessorCreated)
				}
				s.RequestedAt = f.now
				s.State = withState(s.State, stateMembers, members)
				f.calls = nil
				if phase != cloud.SuccessorCreated {
					if next, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || next.Phase != phase {
						t.Fatalf("prepare = %+v, %v; want needs-operator", next, err)
					}
				}
				release := func(what string) {
					t.Helper()
					if err := p.ReleaseSuccessor(t.Context(), s); releaseAnswer(err) != "operator" || len(f.calls) != 0 {
						t.Fatalf("%s: release = %v, calls %q; want needs-operator and no write", what, err, f.calls)
					}
				}
				release("as found")
				f.leave(testName(testZone, 3))
				f.deleted = []string{testName(testZone, 3)}
				release("new member gone")
				f.leave(testName(testZone, 2))
				release("another gone too")
			})
		}
	}
}

// A delete whose result is unknown is never retried blindly.
func TestAddFirstUnknownDeleteNeedsAnOperator(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.deleteErr = errors.New("context deadline exceeded")
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("replace = %v, want needs-operator", err)
	}
	if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("release = %v, want needs-operator", err)
	}
}

// A release while the old instance is still being deleted keeps the
// successor: deleting it as well would leave the pool with neither.
func TestAddFirstReleaseWhileTheOldInstanceIsDeletedKeepsTheSuccessor(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.slowDelete = true
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("replace = %v, want needs-operator while the delete runs", err)
	}
	f.calls = nil
	err := p.ReleaseSuccessor(t.Context(), s)
	if !errors.Is(err, cloud.ErrNeedsOperator) || errors.Is(err, addfirst.ErrOldInstanceGone) || len(f.calls) != 0 || f.groups[0].target != 3 {
		t.Fatalf("release = %v; calls=%q target=%d, want needs-operator while the delete runs and the successor kept", err, f.calls, f.groups[0].target)
	}
}

// The observation follows the group from the grown pool to the replaced one,
// without the pinned instance's Node and without a write.
func TestObserveSuccessorReplacementFollowsTheDelete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor)
		want  addfirst.Observation
	}{
		{"grown, both running", func(*testing.T, *fakeGKE, *Provider, cloud.Successor) {}, addfirst.Untouched},
		{"delete running", func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor) {
			f.slowDelete = true
			_ = p.ReplaceWithSuccessor(t.Context(), s)
		}, addfirst.Deleting},
		{"delete accepted, member not marked yet", func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor) {
			f.acceptDelete = true
			_ = p.ReplaceWithSuccessor(t.Context(), s)
		}, addfirst.Deleting},
		{"replaced", func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor) {
			if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}, addfirst.Settled},
		{"replaced, answer lost", func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor) {
			f.loseDelete = true
			_ = p.ReplaceWithSuccessor(t.Context(), s)
		}, addfirst.Settled},
		{"successor gone", func(t *testing.T, f *fakeGKE, p *Provider, s cloud.Successor) {
			f.groups[0].members = f.groups[0].members[:3]
		}, addfirst.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			tc.shape(t, f, p, s)
			f.calls = nil
			got, err := p.ObserveSuccessorReplacement(t.Context(), s)
			if err != nil || got != tc.want || len(f.calls) != 0 {
				t.Fatalf("observation = %q, %v, calls %q; want %q and no write", got, err, f.calls, tc.want)
			}
		})
	}
}

func TestAddFirstReplaceWithoutTheSuccessorNeedsAnOperator(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.groups[0].members = f.groups[0].members[:3]
	f.calls = nil
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("replace = %v, calls %q", err, f.calls)
	}
}

// The delete of the old instance is sent only when that read of the group
// shows every other planned member and the running successor, at a size that
// leaves the pool as it was planned.
func TestAddFirstReplaceSendsNoDeleteFromAChangedPool(t *testing.T) {
	old, other, succ := testName(testZone, 1), testName(testZone, 2), testName(testZone, 3)
	at := func(f *fakeGKE, name string) *member {
		i := slices.IndexFunc(f.groups[0].members, func(m member) bool { return m.Name == name })
		return &f.groups[0].members[i]
	}
	plan := func(numbers ...int) func(*fakeGKE, *cloud.Successor) {
		return func(_ *fakeGKE, s *cloud.Successor) {
			var names []string
			for _, n := range numbers {
				names = append(names, testName(testZone, n))
			}
			s.State = withState(s.State, stateMembers, strings.Join(names, ","))
		}
	}
	for name, tc := range map[string]struct {
		change func(*fakeGKE, *cloud.Successor)
		sent   bool
	}{
		"as planned": {func(*fakeGKE, *cloud.Successor) {}, true},
		"another node added": {func(f *fakeGKE, _ *cloud.Successor) {
			f.groups[0].target++
			f.groups[0].members = append(f.groups[0].members, member{Name: testName(testZone, 7), Status: "RUNNING", Action: "NONE"})
		}, true},
		"old instance leaving, already out of the size": {func(f *fakeGKE, _ *cloud.Successor) {
			at(f, old).Action = "DELETING"
			f.groups[0].target--
		}, false},
		"old instance leaving, a node added": {func(f *fakeGKE, _ *cloud.Successor) {
			at(f, old).Action = "DELETING"
		}, false},
		"old instance abandoned, already out of the size": {func(f *fakeGKE, _ *cloud.Successor) {
			at(f, old).Action = "ABANDONING"
			f.groups[0].target--
		}, false},
		"another planned member left, and the size with it": {func(f *fakeGKE, _ *cloud.Successor) {
			f.leave(other)
			f.groups[0].target = 3
		}, false},
		"another planned member left, size kept": {func(f *fakeGKE, _ *cloud.Successor) {
			f.leave(other)
			f.groups[0].target = 4
		}, false},
		"another planned member replaced": {func(f *fakeGKE, _ *cloud.Successor) {
			at(f, other).Name = testName(testZone, 7)
		}, false},
		"another planned member being deleted":           {func(f *fakeGKE, _ *cloud.Successor) { at(f, other).Action = "DELETING" }, false},
		"another planned member being abandoned":         {func(f *fakeGKE, _ *cloud.Successor) { at(f, other).Action = "ABANDONING" }, false},
		"size lowered, nobody marked yet":                {func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].target = 3 }, false},
		"size lowered below the plan, nobody marked yet": {func(f *fakeGKE, _ *cloud.Successor) { f.groups[0].target = 2 }, false},
		"size lowered below the plan, old instance leaving": {func(f *fakeGKE, _ *cloud.Successor) {
			at(f, old).Action = "DELETING"
			f.groups[0].target = 2
		}, false},
		"successor being deleted":        {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Action = "DELETING" }, false},
		"successor still being verified": {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Action = "VERIFYING" }, true},
		"successor being restarted":      {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Action = "RESTARTING" }, false},
		"successor being recreated":      {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Action = "RECREATING" }, false},
		"successor being stopped":        {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Action = "STOPPING" }, false},
		"successor stopped":              {func(f *fakeGKE, _ *cloud.Successor) { at(f, succ).Status = "STOPPED" }, false},
		"successor gone":                 {func(f *fakeGKE, _ *cloud.Successor) { f.leave(succ) }, false},
		"successor gone, size kept":      {func(f *fakeGKE, _ *cloud.Successor) { f.leave(succ); f.groups[0].target = 4 }, false},
		"successor gone, group not read": {func(f *fakeGKE, _ *cloud.Successor) { f.leave(succ); f.groupErr = errors.New("no answer") }, false},
		"group no longer the pool's": {func(f *fakeGKE, _ *cloud.Successor) {
			g := *f.groups[0]
			g.ref.name = "gke-training-other-grp"
			f.groups[0] = &g
		}, false},
		"plan one short":                 {plan(0, 1), false},
		"plan that names the successor":  {plan(0, 1, 3), false},
		"plan with a member not in pool": {plan(0, 1, 5), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			tc.change(f, &s)
			f.calls = nil
			before := f.groups[0].target
			err := p.ReplaceWithSuccessor(t.Context(), s)
			after := f.groups[0].target
			if tc.sent {
				if err != nil || !slices.Equal(f.calls, []string{"delete " + testZone + " " + old}) || after != before-1 || after < 3 {
					t.Fatalf("replace = %v, calls %q, size %d; want the old instance deleted and the planned size kept", err, f.calls, after)
				}
				return
			}
			if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrDeleteUnsent) || !errors.Is(err, addfirst.ErrPoolNotAsPlanned) || len(f.calls) != 0 || after != before {
				t.Fatalf("replace = %v, calls %q, size %d; want needs-operator, the delete unsent and no write", err, f.calls, after)
			}
		})
	}
}

// A recorded successor of another group sends no delete either. That is what
// KubeNeuron recorded, not a pool that changed.
func TestAddFirstReplaceWithASuccessorOfAnotherGroupSendsNoDelete(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.calls = nil
	s.ProviderID = strings.Replace(s.ProviderID, testZone, "other-zone", 1)
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrDeleteUnsent) || errors.Is(err, addfirst.ErrPoolNotAsPlanned) || len(f.calls) != 0 {
		t.Fatalf("replace = %v, calls %q; want needs-operator, the delete unsent and no write", err, f.calls)
	}
}

// A read that fails sends no delete, and is not a changed pool.
func TestAddFirstReplaceWithoutAReadOfThePoolSendsNoDelete(t *testing.T) {
	for name, fail := range map[string]func(*fakeGKE, error){
		"cluster":    func(f *fakeGKE, err error) { f.clusterErr = err },
		"members":    func(f *fakeGKE, err error) { f.membersErr = err },
		"group size": func(f *fakeGKE, err error) { f.groupErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			f.calls = nil
			unread := errors.New("no answer")
			fail(f, unread)
			if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, unread) || errors.Is(err, addfirst.ErrDeleteUnsent) || errors.Is(err, addfirst.ErrPoolNotAsPlanned) || len(f.calls) != 0 {
				t.Fatalf("replace = %v, calls %q; want the read's error and no write", err, f.calls)
			}
		})
	}
}

// The old instance that the group no longer lists was replaced on an earlier
// call: the rest of the pool is not asked about.
func TestAddFirstReplaceOfAnUnlistedInstanceIsDone(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	f.leave(testName(testZone, 1))
	f.leave(testName(testZone, 2))
	f.calls = nil
	if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil || len(f.calls) != 0 {
		t.Fatalf("replace = %v, calls %q; want it done and no write", err, f.calls)
	}
}

// The pool is never shrunk through GKE, whatever happens.
func TestAddFirstNeverShrinksThroughGKE(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	_ = p.ReleaseSuccessor(t.Context(), s)
	s = created(t, testProvider(f))
	_ = p.ReplaceWithSuccessor(t.Context(), s)
	for _, c := range f.calls {
		if strings.HasPrefix(c, "setSize") && c != "setSize gpu 4" {
			t.Fatalf("calls %q", f.calls)
		}
	}
}

// A member still being created is waited for.
func TestAddFirstWaitsForTheNewMemberToRun(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	f.groups[0].members[3].Action, f.groups[0].members[3].Status = "CREATING", ""
	if s, err := p.PrepareSuccessor(t.Context(), s); err != nil || s.Phase != cloud.SuccessorRequested {
		t.Fatalf("settle = %+v, %v; want to wait", s, err)
	}
	f.groups[0].members[3].Action, f.groups[0].members[3].Status = "NONE", "RUNNING"
	prepare(t, p, s, cloud.SuccessorCreated)
}

// A resize still running is not undone, even before its group has grown.
func TestAddFirstReleaseWaitsForARunningResize(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	f.HoldNextRequest()
	s = prepare(t, p, s, cloud.SuccessorRequested)
	f.groups[0].target = 3
	f.calls = nil
	if err := p.ReleaseSuccessor(t.Context(), s); err == nil || errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q; want retry and no change", err, f.calls)
	}
}

// After quota refused the new member and the release deleted it, the pool's
// GKE record still holds the requested size while its group is back at its
// size. The next attempt plans from the group and asks for one node more
// than the pool has, never for one more than the record says.
func TestAddFirstAfterAQuotaRefusalGrowsFromTheGroupSize(t *testing.T) {
	f := newFakeGKE(1)
	f.createErrors = []string{"QUOTA_EXCEEDED"}
	f.createMessages = []string{"Instance '" + testName(testZone, 1) + "' creation failed: Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded.  Limit: 1.0 in region us-central1."}
	p := testProvider(f)
	first := cloud.Successor{Operation: "inc-1-a1", Instance: testInstance(0)}
	s := prepare(t, p, prepare(t, p, first, cloud.SuccessorPlanned), cloud.SuccessorRequested)
	if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrReplacementCapacity) {
		t.Fatalf("settle = %v, want capacity", err)
	}
	if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if f.groups[0].target != 1 || len(f.groups[0].members) != 1 || f.recorded != 2 {
		t.Fatalf("after the release: group target %d with %d members, pool record %d; want 1, 1 and 2",
			f.groups[0].target, len(f.groups[0].members), f.recorded)
	}

	f.createErrors, f.createMessages, f.calls = nil, nil, nil
	next := cloud.Successor{Operation: "inc-2-a1", Instance: testInstance(0)}
	next = prepare(t, p, next, cloud.SuccessorPlanned)
	if next.State[stateSize] != "1" {
		t.Fatalf("the next plan records size %q, want the group's 1", next.State[stateSize])
	}
	next = prepare(t, p, next, cloud.SuccessorRequested)
	if !slices.Equal(f.calls, []string{"setSize gpu 2"}) {
		t.Fatalf("the next request sent %q, want one resize to 2", f.calls)
	}
	next = prepare(t, p, next, cloud.SuccessorCreated)
	if err := p.ReplaceWithSuccessor(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if f.groups[0].target != 1 || len(f.groups[0].members) != 1 {
		t.Fatalf("after the replacement: group target %d with %d members, want 1 and 1", f.groups[0].target, len(f.groups[0].members))
	}
}

// A zone out of GPUs keeps retrying the new member while GKE's resize is
// not done: the release still deletes that member by name and needs no
// operator.
func TestAddFirstReleaseAfterAStockoutDeletesTheMember(t *testing.T) {
	f := newFakeGKE(3)
	f.createErrors = []string{"ZONE_RESOURCE_POOL_EXHAUSTED"}
	p := testProvider(f)
	s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
	for i := range f.ops {
		f.ops[i].Status = "RUNNING"
	}
	if _, err := p.PrepareSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrReplacementCapacity) {
		t.Fatalf("settle = %v, want capacity", err)
	}
	f.calls = nil
	if err := p.ReleaseSuccessor(t.Context(), s); err != nil {
		t.Fatalf("release = %v", err)
	}
	if !slices.Equal(f.calls, []string{"delete " + testZone + " " + testName(testZone, 3)}) || f.groups[0].target != 3 {
		t.Fatalf("calls=%q target=%d", f.calls, f.groups[0].target)
	}
}

// A resize someone made while the step waited for approval is not taken for
// the operation's own: the request is refused and nothing more is changed.
func TestAddFirstDoesNotTakeAResizeMadeBeforeTheRequest(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	// A person grows the pool by one; the request goes out an hour later.
	if _, err := f.SetPoolSize(t.Context(), testPool, 4); err != nil {
		t.Fatal(err)
	}
	planned.RequestedAt = f.now.Add(time.Hour)
	f.calls = nil
	if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrAddFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q", err, f.calls)
	}
	if err := p.ReleaseSuccessor(t.Context(), planned); err != nil || len(f.calls) != 0 {
		t.Fatalf("release = %v, calls %q", err, f.calls)
	}
}

// A resize after the request time that did not grow the pool by exactly one
// is not the operation's either.
func TestAddFirstDoesNotTakeAResizeOfAnotherSize(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	planned.RequestedAt = f.now
	if _, err := f.SetPoolSize(t.Context(), testPool, 5); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if _, err := p.PrepareSuccessor(t.Context(), planned); !errors.Is(err, cloud.ErrAddFirstUnavailable) || len(f.calls) != 0 {
		t.Fatalf("request = %v, calls %q", err, f.calls)
	}
}

// The operation's own resize, whose answer was lost, is found with the
// request time set.
func TestAddFirstFindsItsLostResizeAfterTheRequestTime(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	planned := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
	planned.RequestedAt = f.now.Add(30 * time.Second) // GKE's clock is behind
	f.LoseNextAnswer()
	if _, err := p.PrepareSuccessor(t.Context(), planned); err == nil {
		t.Fatal("a lost answer was reported as success")
	}
	s := prepare(t, p, planned, cloud.SuccessorRequested)
	if f.requests != 1 || s.State[stateOperation] == "" {
		t.Fatalf("requests=%d state=%v", f.requests, s.State)
	}
}
