// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// moved is a row of the trail that takes the incident from one state to
// another, at a time after base.
func moved(base time.Time, after time.Duration, from, to types.IncidentState, action, result, id string) *types.AuditEntry {
	e := &types.AuditEntry{Time: base.Add(after), FromState: from, ToState: to, Actor: "system", Action: action, Result: result}
	if id != "" {
		e.Params = map[string]string{"action_id": id}
	}
	return e
}

func started(base time.Time, after time.Duration, id string) *types.AuditEntry {
	return moved(base, after, types.StateEvaluating, types.StateExecuting, "evict", auditStepStartResult("platform.evict_gpu_workload"), id)
}

func appendRows(t *testing.T, c *Controller, inc *types.Incident, rows ...*types.AuditEntry) {
	t.Helper()
	for _, row := range rows {
		row.IncidentID = inc.ID
		if err := c.store.AppendAudit(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
}

// A step that comes after the one that asked makes its own request. The answer
// to the earlier request does not end the new wait, and the deadline of the
// earlier request does not either.
func TestALaterStepMakesItsOwnRequest(t *testing.T) {
	named := func(id string) string { return id }
	unnamed := func(string) string { return "" }
	for _, tc := range []struct {
		name             string
		answered, answer bool
		want             checkpoint.Outcome
		step             func(id string) string
		// made is when the earlier request was made, after the first step
		// started. The second starts two hours after the first.
		made time.Duration
	}{
		{"answered, and answers again", true, true, checkpoint.OutcomeAcknowledged, named, time.Second},
		{"answered, and stays silent", true, false, checkpoint.OutcomeExpired, named, time.Second},
		{"unanswered, and answers now", false, true, checkpoint.OutcomeAcknowledged, named, time.Second},
		{"unanswered, and stays silent", false, false, checkpoint.OutcomeExpired, named, time.Second},
		{"answered by a clock that was ahead, and stays silent", true, false, checkpoint.OutcomeExpired, named, 3 * time.Hour},
		{"of an earlier release, answered, and answers again", true, true, checkpoint.OutcomeAcknowledged, unnamed, time.Second},
		{"of an earlier release, answered, and stays silent", true, false, checkpoint.OutcomeExpired, unnamed, time.Second},
		{"of an earlier release, unanswered, and stays silent", false, false, checkpoint.OutcomeExpired, unnamed, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
			first := clock.Now()
			firstID := actionID(inc)
			carried := checkpoint.Request{
				IncidentID: inc.ID, RequestedAt: first.Add(tc.made), DeadlineAt: first.Add(tc.made + 5*time.Minute),
				Reason: inc.Class, NextAction: "platform.evict_gpu_workload", Step: tc.step(firstID),
			}.Annotations()
			if tc.answered {
				carried[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
			}
			clock.Advance(2 * time.Hour)
			inc.Attempt++
			appendRows(t, c, inc, started(first, 0, firstID),
				moved(first, 10*time.Minute, types.StateExecuting, types.StateEvaluating, "evict", "failed", ""),
				started(first, 2*time.Hour, actionID(inc)))
			pod := newAnsweringPod(clock.Now, carried)
			pod.answers = tc.answer
			c.platform = podAPIPlatform(t, pod.client)
			if !tc.answer {
				pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					clock.Advance(time.Minute)
					return false, nil, nil
				})
			}
			asked := clock.Now()

			s, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
			if err != nil {
				t.Fatal(err)
			}
			if !s.waited || !maps.Equal(s.counts, map[checkpoint.Outcome]int{tc.want: 1}) {
				t.Fatalf("waited = %v, counts = %v; want a wait that ends with %s", s.waited, s.counts, tc.want)
			}
			request, ok := checkpoint.ParseRequest(pod.live().Annotations)
			if !ok || !request.RequestedAt.Equal(asked) || !request.DeadlineAt.Equal(asked.Add(5*time.Minute)) || request.Step != actionID(inc) {
				t.Fatalf("request = %+v, want one of step %s made at %v with a window of its own", request, actionID(inc), asked)
			}
			if tc.want == checkpoint.OutcomeExpired && clock.Now().Before(request.DeadlineAt) {
				t.Fatalf("the wait ended at %v, before its deadline %v", clock.Now(), request.DeadlineAt)
			}
			results := auditResults(t, c, inc)
			requireAudit(t, results, "(wait 5m0s) before platform.evict_gpu_workload")
			if got := containsText(results, "removed the answer to an earlier request"); got != tc.answered {
				t.Fatalf("a removal is named: %v, want %v\n%s", got, tc.answered, strings.Join(results, "\n"))
			}
		})
	}
}

// A request that names no step is no step's of this release, unless an earlier
// release had started that step too and the request names its next action. Its
// time does not decide: it may be ahead, missing or not a time. The workload has
// the whole wait again, also when it had not answered.
func TestARequestWithoutAStepIsNoStepsOfThisRelease(t *testing.T) {
	for next, tc := range map[string]struct {
		step, attempt int
		row           *types.AuditEntry
		// asked is the next action in the request.
		asked string
	}{
		"the next step": {step: 1},
		"the next step, that an earlier release started and did not ask for": {
			step: 1, row: started(time.Now(), 0, ""), asked: "platform.drain",
		},
		"an escalation":                  {attempt: 1, row: moved(time.Now(), 0, types.StateEvaluating, types.StateEvaluating, "escalate", "the step failed; escalating a -> b (attempt 1)", "")},
		"an attempt that no row records": {attempt: 1},
	} {
		for stamp, change := range map[string]func(map[string]string, time.Time){
			"ahead": func(a map[string]string, now time.Time) {
				a[checkpoint.AnnotationRequestedAt] = now.Add(3 * time.Second).Format(checkpoint.TimestampLayout)
			},
			"missing":    func(a map[string]string, _ time.Time) { delete(a, checkpoint.AnnotationRequestedAt) },
			"not a time": func(a map[string]string, _ time.Time) { a[checkpoint.AnnotationRequestedAt] = "then" },
		} {
			for _, answered := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, answered %v", next, stamp, answered), func(t *testing.T) {
					c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
					first := clock.Now()
					clock.Advance(2 * time.Minute)
					carried := checkpoint.Request{
						IncidentID: inc.ID, RequestedAt: first, DeadlineAt: first.Add(5 * time.Minute),
						Reason: inc.Class, NextAction: cmp.Or(tc.asked, "platform.evict_gpu_workload"),
					}.Annotations()
					change(carried, clock.Now())
					if answered {
						carried[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
					}
					inc.StepIndex, inc.Attempt = tc.step, tc.attempt
					appendRows(t, c, inc, started(first, 0, ""),
						moved(first, time.Minute, types.StateExecuting, types.StateEvaluating, stepRecoverAction, stepRecoverResult, ""))
					if tc.step > 0 {
						appendRows(t, c, inc, moved(first, time.Minute, types.StateExecuting, types.StateEvaluating, "evict", "ok", ""))
					}
					if tc.row != nil {
						row := *tc.row
						row.Time = clock.Now()
						appendRows(t, c, inc, &row)
					}
					appendRows(t, c, inc, started(clock.Now(), 0, actionID(inc)))
					pod := newAnsweringPod(clock.Now, carried)
					pod.answers = false
					c.platform = podAPIPlatform(t, pod.client)
					pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						clock.Advance(30 * time.Second)
						return false, nil, nil
					})
					asked := clock.Now()

					s, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
					if err != nil {
						t.Fatal(err)
					}
					if !maps.Equal(s.counts, map[checkpoint.Outcome]int{checkpoint.OutcomeExpired: 1}) {
						t.Fatalf("counts = %v, want one expired", s.counts)
					}
					live := pod.live().Annotations
					request, ok := checkpoint.ParseRequest(live)
					if !ok || request.Step != actionID(inc) || !request.RequestedAt.Equal(asked) || !request.DeadlineAt.Equal(asked.Add(5*time.Minute)) {
						t.Fatalf("request = %+v, want a new one of %v with the whole wait", request, asked)
					}
					if state, ok := live[checkpoint.AnnotationState]; ok || clock.Now().Before(request.DeadlineAt) {
						t.Fatalf("state = %q (present %v), the wait ended at %v", state, ok, clock.Now())
					}
				})
			}
		}
	}
}

// Two steps, or two attempts, may name the same next action. When an earlier
// release started both, a request without a step may be of either and is not
// resumed, whatever its time says. The starts of one step attempt are not two
// steps: the wait of the only step with that action goes on.
func TestARequestThatTwoStepsMayHaveMadeIsNotResumed(t *testing.T) {
	first := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	ended := func(after time.Duration) *types.AuditEntry {
		return moved(first, after, types.StateExecuting, types.StateEvaluating, "evict", types.StepCompleteNote, "")
	}
	restart := func(after time.Duration) *types.AuditEntry {
		return moved(first, after, types.StateExecuting, types.StateEvaluating, stepRecoverAction, stepRecoverResult, "")
	}
	another := func(name, action string) *types.AuditEntry {
		return moved(first, 0, types.StateEvaluating, types.StateExecuting, name, auditStepStartResult(action), "")
	}
	escalated := moved(first, 40*time.Second, types.StateEvaluating, types.StateEvaluating, "escalate", "the step failed; escalating a -> b (attempt 1)", "")
	for _, tc := range []struct {
		name    string
		before  []*types.AuditEntry
		attempt int
		// own is a step that this release started first, before a downgrade.
		own  bool
		kept bool
		// step is the name of the step when it is not evict.
		step string
	}{
		// A finished step named recover ends with the action of a restart row.
		{name: "the step before, named recover", step: stepRecoverAction, before: []*types.AuditEntry{
			another(stepRecoverAction, "platform.evict_gpu_workload"),
			moved(first, 30*time.Second, types.StateExecuting, types.StateEvaluating, stepRecoverAction, types.StepCompleteNote, ""),
		}},
		{name: "no step before one named recover", step: stepRecoverAction, kept: true},
		{name: "the step before", before: []*types.AuditEntry{started(first, 0, ""), ended(30 * time.Second)}},
		{name: "a step before with another name", before: []*types.AuditEntry{another("free", "platform.evict_gpu_workload"), ended(30 * time.Second)}},
		{name: "a step before of this release", before: []*types.AuditEntry{started(first, 0, "act-0"), ended(30 * time.Second)}},
		{name: "the attempt before", before: []*types.AuditEntry{started(first, 0, ""), ended(30 * time.Second), escalated}, attempt: 1},
		{name: "no step before", kept: true},
		{name: "no step before, and this release started it first", own: true},
		{name: "a step before with another action", before: []*types.AuditEntry{another("evict", "platform.drain"), ended(30 * time.Second)}, kept: true},
	} {
		for stamp, made := range map[string]time.Duration{"then": time.Second, "now": 61 * time.Second, "ahead": 3 * time.Minute} {
			if tc.kept && stamp == "then" {
				continue
			}
			for _, answered := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, stamp %s, answered %v", tc.name, stamp, answered), func(t *testing.T) {
					c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
					clock.Advance(first.Add(2 * time.Minute).Sub(clock.Now()))
					carried := checkpoint.Request{
						IncidentID: inc.ID, RequestedAt: first.Add(made), DeadlineAt: first.Add(5 * time.Minute),
						Reason: inc.Class, NextAction: "platform.evict_gpu_workload",
					}
					annotations := carried.Annotations()
					if answered {
						annotations[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
					}
					inc.StepIndex, inc.Attempt = 1, tc.attempt
					for _, row := range tc.before {
						row := *row
						appendRows(t, c, inc, &row)
					}
					// An earlier release started the step twice, and this one
					// starts it again.
					id := ""
					if tc.own {
						id = actionID(inc)
					}
					start := func(after time.Duration, id string) *types.AuditEntry {
						row := started(first, after, id)
						row.Action = cmp.Or(tc.step, row.Action)
						return row
					}
					appendRows(t, c, inc, start(time.Minute, id), restart(70*time.Second),
						start(80*time.Second, ""), restart(90*time.Second), start(2*time.Minute, actionID(inc)))
					pod := newAnsweringPod(clock.Now, annotations)
					pod.answers = false
					c.platform = podAPIPlatform(t, pod.client)
					pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						clock.Advance(30 * time.Second)
						return false, nil, nil
					})
					asked, want := clock.Now(), checkpoint.OutcomeExpired
					deadline := asked.Add(5 * time.Minute)
					if tc.kept {
						asked, deadline = carried.RequestedAt, carried.DeadlineAt
						if answered {
							want = checkpoint.OutcomeAcknowledged
						}
					}

					s, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
					if err != nil {
						t.Fatal(err)
					}
					if !maps.Equal(s.counts, map[checkpoint.Outcome]int{want: 1}) {
						t.Fatalf("counts = %v, want one %s", s.counts, want)
					}
					live := pod.live().Annotations
					request, ok := checkpoint.ParseRequest(live)
					if !ok || request.Step != actionID(inc) || !request.RequestedAt.Equal(asked) || !request.DeadlineAt.Equal(deadline) {
						t.Fatalf("request = %+v, want one of %v with the deadline %v", request, asked, deadline)
					}
					if _, has := live[checkpoint.AnnotationState]; has != (tc.kept && answered) {
						t.Fatalf("state present %v", has)
					}
				})
			}
		}
	}
}

// The request to a peer of the group names the step too, like the request on the
// node itself: without the name, only its time tells it from the request of an
// earlier step.
func TestTheRequestToAGroupPeerNamesItsStep(t *testing.T) {
	local, peer := grouped("rank-0", "training", "n1", "run-42"), grouped("rank-1", "training", "n2", "run-42")
	asked := map[string]string{}
	plat := &checkpointPlatform{members: []platform.Workload{local, peer}}
	plat.request = func(w platform.Workload, req checkpoint.Request, _ int) (checkpoint.Request, error) {
		asked[w.Name] = req.Step
		return req, nil
	}
	plat.observe = func(w platform.Workload, _ int) checkpoint.Observation {
		return stampedAck(w, fixtureIncidentID, time.Now().Add(time.Minute))
	}
	c, inc, _ := checkpointFixture(t, plat, groupPolicy(true, 64))
	for _, attempt := range []string{"first", "second"} {
		clear(asked)
		if _, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{local}); err != nil {
			t.Fatal(err)
		}
		if want := map[string]string{"rank-0": actionID(inc), "rank-1": actionID(inc)}; !maps.Equal(asked, want) {
			t.Fatalf("%s attempt: the requests name the steps %q, want %q", attempt, asked, want)
		}
		inc.Attempt++
	}
}

// The same step run again, after a restart of the controller or after it was
// held, resumes the window it opened and still counts the answer to it.
func TestTheSameStepKeepsItsRequest(t *testing.T) {
	type back struct{ action, result string }
	for name, b := range map[string]back{
		"controller restart": {stepRecoverAction, stepRecoverResult},
		"step held":          {"evict", errCloudRecoveryUnavailable.Error()},
	} {
		for _, tc := range []struct {
			answered bool
			attempt  int
			// made is when the request was made, by a clock that was behind
			// the one that recorded the start of the step, or ahead of it.
			made time.Duration
		}{
			{true, 0, -time.Second}, {false, 0, -time.Second}, {true, 1, -time.Second}, {false, 1, -time.Second},
			{true, 1, 3*time.Minute + 3*time.Second}, {false, 1, 3*time.Minute + 3*time.Second},
		} {
			answered := tc.answered
			t.Run(name, func(t *testing.T) {
				c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
				inc.Attempt = tc.attempt
				first := clock.Now()
				deadline := first.Add(5 * time.Minute)
				carried := checkpoint.Request{
					IncidentID: inc.ID, RequestedAt: first.Add(tc.made), DeadlineAt: deadline,
					Reason: inc.Class, NextAction: "platform.evict_gpu_workload", Step: actionID(inc),
				}.Annotations()
				if answered {
					carried[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
				}
				clock.Advance(3 * time.Minute)
				appendRows(t, c, inc, started(first, 0, actionID(inc)),
					moved(first, 2*time.Minute, types.StateExecuting, types.StateEvaluating, b.action, b.result, ""),
					started(first, 3*time.Minute, actionID(inc)))
				pod := newAnsweringPod(clock.Now, carried)
				c.platform = podAPIPlatform(t, pod.client)
				if !answered {
					pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
						clock.Advance(30 * time.Second)
						return false, nil, nil
					})
				}

				s, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
				if err != nil {
					t.Fatal(err)
				}
				want := checkpoint.OutcomeExpired
				if answered {
					want = checkpoint.OutcomeAcknowledged
				}
				if !maps.Equal(s.counts, map[checkpoint.Outcome]int{want: 1}) {
					t.Fatalf("answered %v: counts = %v, want %s", answered, s.counts, want)
				}
				live := pod.live().Annotations
				request, ok := checkpoint.ParseRequest(live)
				if !ok || !request.DeadlineAt.Equal(deadline) || !request.RequestedAt.Equal(first.Add(tc.made)) || live[checkpoint.AnnotationState] != carried[checkpoint.AnnotationState] {
					t.Fatalf("answered %v: annotations = %v, want the request and the answer as they were", answered, live)
				}
				if late := clock.Now().Sub(deadline); !answered && (late < 0 || late > time.Minute) {
					t.Fatalf("the wait ended %v after the deadline of the request it resumed", late)
				}
				if containsText(auditResults(t, c, inc), "removed the answer") {
					t.Fatal("a removal is named")
				}
			})
		}
	}
}

// v1.0.0-rc.2 started the step and asked for a checkpoint. Its request names no
// step, and its row has no action ID but one the playbook supplied. The
// controller that replaces it in the middle of the wait resumes that wait: the
// deadline and the answer stay, and the request names the step from then on, so
// that the next step can tell it from its own. The same holds after an
// escalation, which that release recorded with the attempt number.
func TestAnUpgradeInTheMiddleOfAWaitKeepsIt(t *testing.T) {
	for _, tc := range []struct {
		answered bool
		supplied string
		attempt  int
	}{
		{true, "", 0}, {false, "", 0}, {true, "order-17", 0}, {false, "order-17", 0},
		{true, "", 1}, {false, "", 1},
	} {
		answered := tc.answered
		c, inc, clock := checkpointFixture(t, &checkpointPlatform{}, enabledPolicy())
		first := clock.Now()
		deadline := first.Add(5 * time.Minute)
		carried := checkpoint.Request{
			IncidentID: inc.ID, RequestedAt: first.Add(time.Second), DeadlineAt: deadline,
			Reason: inc.Class, NextAction: "platform.evict_gpu_workload",
		}.Annotations()
		if answered {
			carried[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
		}
		if tc.attempt > 0 {
			appendRows(t, c, inc, moved(first, -time.Second, types.StateEvaluating, types.StateEvaluating, "escalate", "the step failed; escalating a -> b (attempt 1)", ""))
		}
		appendRows(t, c, inc, started(first, 0, tc.supplied))
		inc.State, inc.Attempt = types.StateExecuting, tc.attempt
		if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		if err := c.recoverOrphanedExecution(t.Context(), inc); err != nil {
			t.Fatal(err)
		}
		pod := newAnsweringPod(clock.Now, carried)
		c.platform = podAPIPlatform(t, pod.client)
		clock.Advance(3 * time.Minute)
		if !answered {
			pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				clock.Advance(30 * time.Second)
				return false, nil, nil
			})
		}

		appendRows(t, c, inc, started(time.Now(), 0, actionID(inc)))
		// A new wait in place of the resumed one ends too, and fails below.
		late := time.AfterFunc(5*time.Second, func() { clock.Advance(time.Hour) })
		s, err := c.coordinateCheckpoint(t.Context(), inc, evictStep(), "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
		late.Stop()
		if err != nil {
			t.Fatal(err)
		}
		want := checkpoint.OutcomeExpired
		if answered {
			want = checkpoint.OutcomeAcknowledged
		}
		if !maps.Equal(s.counts, map[checkpoint.Outcome]int{want: 1}) {
			t.Fatalf("%+v: counts = %v, want %s", tc, s.counts, want)
		}

		live := pod.live().Annotations
		request, ok := checkpoint.ParseRequest(live)
		if !ok || !request.DeadlineAt.Equal(deadline) || request.Step != actionID(inc) {
			t.Fatalf("%+v: request = %+v, want deadline %v and step %s", tc, request, deadline, actionID(inc))
		}
		// A workload that is asked again gets a request with a time of its own.
		if !request.RequestedAt.Equal(first.Add(time.Second)) {
			t.Fatalf("%+v: requested at %v, want the request of %v: the workload is not asked again", tc, request.RequestedAt, first.Add(time.Second))
		}
		if live[checkpoint.AnnotationState] != carried[checkpoint.AnnotationState] {
			t.Fatalf("%+v: state = %q, want it as it was", tc, live[checkpoint.AnnotationState])
		}
		if late := clock.Now().Sub(deadline); !answered && (late < 0 || late > time.Minute) {
			t.Fatalf("the wait ended %v after the deadline of the request it resumed", late)
		}
		if containsText(auditResults(t, c, inc), "removed the answer") {
			t.Fatal("a removal is named")
		}
	}
}

// timeOf is the time of a row, and the zero time without one.
func timeOf(e *types.AuditEntry) time.Time {
	if e == nil {
		return time.Time{}
	}
	return e.Time
}

func TestFirstStepStart(t *testing.T) {
	base := time.Date(2026, 9, 29, 10, 0, 0, 0, time.UTC)
	exit := func(after time.Duration, action, result string) *types.AuditEntry {
		return moved(base, after, types.StateExecuting, types.StateEvaluating, action, result, "")
	}
	numbered := func(after time.Duration, attempt int) *types.AuditEntry {
		return moved(base, after, types.StateEvaluating, types.StateEvaluating, "escalate", fmt.Sprintf("the step failed; escalating a -> b (attempt %d)", attempt), "")
	}
	escalated := func(after time.Duration) *types.AuditEntry { return numbered(after, 1) }
	heldEscalate := exit(0, "escalate", errCloudRecoveryUnavailable.Error()+": the node pool is being updated (attempt 1)")
	returned := func(after time.Duration) *types.AuditEntry {
		return moved(base, after, types.StateEvaluating, types.StateEvaluating, quiesceAgainAction, quiesceAgainResult+" (attempt 1)", "")
	}
	startedAgain := moved(base, 3, types.StateEvaluating, types.StateEvaluating, startAgainAction, startAgainResult+" (attempt 1)", "")
	named := moved(base, 0, types.StateExecuting, types.StateExecuting, quiesceAgainAction, auditStepOutcomeResult("platform.evict_gpu_workload", false, true), "")
	restart := func(after time.Duration) *types.AuditEntry { return exit(after, stepRecoverAction, stepRecoverResult) }
	// The rows of a step have its name as their action.
	as := func(name string, after time.Duration, id string) *types.AuditEntry {
		e := started(base, after, id)
		e.Action = name
		return e
	}
	recover := func(after time.Duration, id string) *types.AuditEntry { return as(stepRecoverAction, after, id) }
	other := started(base, 0, "")
	other.Action = "drain"
	otherResult := started(base, 0, "")
	otherResult.Result = auditStepStartResult("platform.drain")
	outcome := moved(base, 0, types.StateExecuting, types.StateExecuting, "evict", "ok", "act-2")
	// never is a trail that names no start of the step.
	const never = time.Duration(-1)
	for _, tc := range []struct {
		name  string
		trail []*types.AuditEntry
		want  time.Duration
		// attempt is the attempt number of the step, act-2.
		attempt int
	}{
		{"no rows", nil, never, 0},
		{"only another step", []*types.AuditEntry{started(base, 0, "act-1")}, never, 0},
		{"only rows of an earlier release", []*types.AuditEntry{started(base, 0, "")}, never, 0},
		{"an outcome row is no start", []*types.AuditEntry{outcome}, never, 0},
		{"one start", []*types.AuditEntry{started(base, 0, "act-1"), exit(1, "evict", "failed"), started(base, 2, "act-2")}, 2, 0},
		{"started again", []*types.AuditEntry{started(base, 2, "act-2"), restart(3), started(base, 4, "act-2"), exit(5, "evict", "held"), started(base, 6, "act-2")}, 2, 0},
		{"an earlier release started it, then a restart", []*types.AuditEntry{started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 1, 0},
		{"an earlier release started it twice", []*types.AuditEntry{started(base, 1, ""), restart(2), started(base, 3, ""), restart(4), started(base, 5, "act-2")}, 1, 0},
		{"an earlier release wrote rows of it before the restart", []*types.AuditEntry{started(base, 1, ""), outcome, restart(2), started(base, 3, "act-2")}, 1, 0},
		{"an earlier release held it", []*types.AuditEntry{started(base, 1, ""), exit(2, "evict", errCloudRecoveryUnavailable.Error()+": the node pool is being updated"), started(base, 3, "act-2")}, 1, 0},
		{"an earlier release ended it", []*types.AuditEntry{started(base, 1, ""), exit(2, "evict", "failed"), started(base, 3, "act-2")}, 3, 0},
		{"an earlier release ended the one before", []*types.AuditEntry{started(base, 1, ""), exit(2, "evict", "failed"), started(base, 3, ""), restart(4), started(base, 5, "act-2")}, 3, 0},
		{"a step named recover finished", []*types.AuditEntry{recover(1, ""), exit(2, stepRecoverAction, types.StepCompleteNote), recover(3, "act-2")}, 3, 0},
		{"a step ended with the text of a restart", []*types.AuditEntry{started(base, 1, ""), exit(2, "evict", stepRecoverResult), started(base, 3, "act-2")}, 3, 0},
		{"a step named escalate was held", []*types.AuditEntry{as("escalate", 1, ""), exit(2, "escalate", errCloudRecoveryUnavailable.Error()+": the node pool is being updated"), as("escalate", 3, "act-2")}, 1, 0},
		{"a step named escalate finished", []*types.AuditEntry{as("escalate", 1, ""), exit(2, "escalate", types.StepCompleteNote), as("escalate", 3, "act-2")}, 3, 0},
		{"a step named quiesce-again was held", []*types.AuditEntry{as(quiesceAgainAction, 1, ""), exit(2, quiesceAgainAction, errCloudRecoveryUnavailable.Error()), as(quiesceAgainAction, 3, "act-2")}, 1, 0},
		{"a step named recover, then a restart", []*types.AuditEntry{recover(1, ""), restart(2), recover(3, "act-2")}, 1, 0},
		{"another step's name before the restart", []*types.AuditEntry{other, restart(2), started(base, 3, "act-2")}, 3, 0},
		{"another action before the restart", []*types.AuditEntry{otherResult, restart(2), started(base, 3, "act-2")}, 3, 0},
		{"another attempt before the restart", []*types.AuditEntry{started(base, 1, "act-1"), restart(2), escalated(3), started(base, 4, "act-2")}, 4, 1},
		{"another attempt of an earlier release before the restart", []*types.AuditEntry{started(base, 1, ""), restart(2), escalated(3), started(base, 4, "act-2")}, 4, 1},
		{"another attempt after a return to the quiesce step", []*types.AuditEntry{started(base, 1, ""), restart(2), returned(3), started(base, 4, "act-2")}, 4, 1},
		{"another attempt after a return to the first step", []*types.AuditEntry{started(base, 1, ""), restart(2), startedAgain, started(base, 4, "act-2")}, 4, 1},
		{"a step named start-again was held", []*types.AuditEntry{as(startAgainAction, 1, ""), exit(2, startAgainAction, errCloudRecoveryUnavailable.Error()), as(startAgainAction, 3, "act-2")}, 1, 0},
		{"a step named as that return", []*types.AuditEntry{started(base, 1, ""), named, restart(2), started(base, 3, "act-2")}, 1, 0},
		// Releases up to v1.0.0-rc.2 wrote no row for the return to the quiesce
		// step, and one with the attempt number for an escalation.
		{"another attempt, and no row begins it", []*types.AuditEntry{started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 3, 1},
		{"no row begins it, and this release started it twice", []*types.AuditEntry{started(base, 1, ""), restart(2), started(base, 3, "act-2"), restart(4), started(base, 5, "act-2")}, 3, 1},
		{"no row begins it, and one begins the attempt before", []*types.AuditEntry{escalated(0), started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 3, 2},
		{"no row begins it, and a step named escalate was held", []*types.AuditEntry{heldEscalate, started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 3, 1},
		{"an escalation begins it, and no row the attempt before", []*types.AuditEntry{started(base, 0, ""), numbered(1, 2), started(base, 2, ""), restart(3), started(base, 4, "act-2")}, 2, 2},
		{"an escalation begins it, then a restart", []*types.AuditEntry{escalated(0), started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 1, 1},
		{"attempt 10 is not attempt 1", []*types.AuditEntry{numbered(0, 10), started(base, 1, ""), restart(2), started(base, 3, "act-2")}, 3, 1},
		{"another attempt after a return to an earlier step", []*types.AuditEntry{started(base, 1, "act-1"), restart(2), other, started(base, 4, "act-2")}, 4, 1},
		{"an earlier release started it with an action_id of the playbook", []*types.AuditEntry{started(base, 1, "order-17"), restart(2), started(base, 3, "act-2")}, 1, 0},
		{"an earlier release started it so twice", []*types.AuditEntry{started(base, 1, "order-17"), restart(2), started(base, 3, "order-17"), restart(4), started(base, 5, "act-2")}, 1, 0},
		{"an earlier release ended it, with an action_id of the playbook", []*types.AuditEntry{started(base, 1, "order-17"), exit(2, "evict", "failed"), started(base, 3, "act-2")}, 3, 0},
	} {
		want := time.Time{}
		if tc.want != never {
			want = base.Add(tc.want)
		}
		if got := timeOf(firstStepStart(tc.trail, "act-2", tc.attempt)); !got.Equal(want) {
			t.Errorf("%s: started at %v, want %v", tc.name, got, want)
		}
	}
}

// startOf returns the index in trail of the first row that starts the step
// attempt with the given index and attempt number, and fails without one.
func startOf(t *testing.T, trail []*types.AuditEntry, id string, step, attempt int) int {
	t.Helper()
	want := actionID(&types.Incident{ID: id, StepIndex: step, Attempt: attempt})
	at := slices.IndexFunc(trail, func(e *types.AuditEntry) bool { return auditRow(e).StartsStep() && namesAttempt(e, want) })
	if at < 0 {
		t.Fatalf("step %d of attempt %d has no start%s", step, attempt, dump(trail))
	}
	return at
}

// firstStepStart stops at the escalation, so each start of the next playbook
// must come after it, also of a step with the name and action of an earlier one.
func TestTheEscalationIsRecordedBeforeTheNextAttemptStarts(t *testing.T) {
	g := newGKEPool()
	g.refuse = removefirst.ErrRefused
	c, st := gkeFixture(t, g)
	escalateToReplaceAgain(t, c)
	id := openVendorIncident(t, c, "n1", types.AcceleratorVendorNVIDIA)
	_, entries := untilVerifiedAndResolved(t, c, st, g, id)
	escalation := slices.IndexFunc(entries, func(e *types.AuditEntry) bool {
		return e.Action == "escalate" && e.ToState == types.StateEvaluating
	})
	if escalation < 0 {
		t.Fatalf("no escalation is recorded%s", dump(entries))
	}
	for step := range 3 {
		earlier, next := startOf(t, entries, id, step, 0), startOf(t, entries, id, step, 1)
		if entries[earlier].Action != entries[next].Action || entries[earlier].Result != entries[next].Result {
			t.Fatalf("step %d: the attempts start with different rows%s", step, dump(entries))
		}
		if earlier > escalation || next < escalation {
			t.Fatalf("step %d: starts at rows %d and %d, the escalation is row %d%s", step, earlier, next, escalation, dump(entries))
		}
		got := timeOf(firstStepStart(entries, actionID(&types.Incident{ID: id, StepIndex: step, Attempt: 1}), 1))
		if !got.Equal(entries[next].Time) {
			t.Fatalf("step %d: started at %v, want %v%s", step, got, entries[next].Time, dump(entries))
		}
	}
}

// The return to the quiesce step makes another attempt too. Its row and those of
// the quiesce step, which runs first then, stop firstStepStart.
func TestTheReturnToTheQuiesceStepStartsAnotherStepFirst(t *testing.T) {
	c, st := stackTestControllerWithActuator(t, &stackPlatform{quiescedNodes: []string{"node-a"}}, &hostActuator{output: "restored"})
	book := &playbook.Playbook{Name: "reset", Target: "gpu", Steps: []playbook.Step{
		{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"},
		{Name: "evict", Action: "platform.evict_gpu_workload"},
		{Name: "reset", Action: "agent.gpu_reset"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"reset": book}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	inc := resetIncident()
	inc.State, inc.Playbook, inc.StepIndex = types.StateEvaluating, "reset", 1
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Hour)
	appendRows(t, c, inc, started(before, 0, actionID(inc)),
		moved(before, time.Minute, types.StateExecuting, types.StateEvaluating, stepRecoverAction, stepRecoverResult, ""))

	if !c.rewindIncidentsToQuiesce(t.Context(), "node-a") {
		t.Fatal("the return to the quiesce step is not complete")
	}
	inc = mustIncident(t, st, inc.ID)
	if inc.StepIndex != 0 || inc.Attempt != 1 {
		t.Fatalf("step %d of attempt %d, want step 0 of attempt 1", inc.StepIndex, inc.Attempt)
	}
	if err := c.startStep(t.Context(), inc, &book.Steps[0], "test"); err != nil {
		t.Fatal(err)
	}
	waitStepDone(t, c, inc.ID)
	evict := &types.Incident{ID: inc.ID, StepIndex: 1, Attempt: 1}
	again := time.Now()
	appendRows(t, c, inc, started(again, 0, actionID(evict)))
	entries, err := st.AuditTrail(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	startOf(t, entries, inc.ID, 0, 1)
	if got := timeOf(firstStepStart(entries, actionID(evict), 1)); !got.Equal(again) {
		t.Fatalf("started at %v, want %v%s", got, again, dump(entries))
	}
}

// The row that starts a step names the step attempt, and the parameters of the
// step itself stay as the playbook has them.
func TestTheStartRowNamesTheStepAttempt(t *testing.T) {
	c, inc, _ := checkpointFixture(t, &checkpointPlatform{}, checkpoint.Policy{})
	step := drainStep()
	// A playbook's own action_id does not take the place of the generated one.
	own := map[string]string{"force": "false", "action_id": "order-17"}
	step.Params = maps.Clone(own)
	want := map[string]string{"force": "false", "action_id": actionID(inc)}
	if err := c.startStep(t.Context(), inc, step, "test"); err != nil {
		t.Fatal(err)
	}
	waitStepDone(t, c, inc.ID)
	trail, err := c.store.AuditTrail(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	for _, e := range trail {
		if auditRow(e).StartsStep() {
			if starts++; !maps.Equal(e.Params, want) {
				t.Fatalf("the start row has %v, want %v", e.Params, want)
			}
		}
	}
	if starts != 1 || !maps.Equal(step.Params, own) {
		t.Fatalf("starts = %d, the step's own parameters = %v", starts, step.Params)
	}
}

// unreadableAudit is a store whose next reads of an audit trail fail.
type unreadableAudit struct {
	*sqlite.Store
	mu     sync.Mutex
	fails  int
	onFail func()
	// onRead is called after each read that succeeded.
	onRead func()
	// longest is the longest time one read was given.
	longest time.Duration
}

func (s *unreadableAudit) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.mu.Lock()
	failed := s.fails != 0
	if s.fails > 0 {
		s.fails--
	}
	if deadline, ok := ctx.Deadline(); ok {
		s.longest = max(s.longest, time.Until(deadline))
	}
	s.mu.Unlock()
	if !failed {
		trail, err := s.Store.DecisionTrail(ctx, id)
		if s.onRead != nil {
			s.onRead()
		}
		return trail, err
	}
	if s.onFail != nil {
		s.onFail()
	}
	return nil, errors.New("connection to 10.0.0.7 refused")
}

func (s *unreadableAudit) set(fails int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = fails
}

// Without the trail the step cannot tell its own request from an earlier one.
// It asks nobody and disrupts nothing, stays the same step, and runs once the
// trail can be read.
func TestAStepThatCannotReadTheTrailIsHeld(t *testing.T) {
	plat := &checkpointPlatform{basePlatform: basePlatform{workloads: []platform.Workload{optedIn("trainer", true)}}}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.observe = func(w platform.Workload, _ int) checkpoint.Observation {
		return stampedAck(w, inc.ID, time.Now().Add(time.Minute))
	}
	st := c.store.(*sqlite.Store)
	unreadable := &unreadableAudit{Store: st, fails: -1}
	c.store = unreadable
	step := drainStep()
	// The window is what the step's timeout leaves above the reserve.
	step.Timeout = playbook.Duration(checkpointBudgetReserve + 300*time.Millisecond)
	index, attempt, book, id := inc.StepIndex, inc.Attempt, inc.Playbook, actionID(inc)
	var logged bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logged, nil))

	run := func() *types.Incident {
		t.Helper()
		if err := c.startStep(t.Context(), inc, step, "test"); err != nil {
			t.Fatal(err)
		}
		waitStepDone(t, c, inc.ID)
		return mustIncident(t, st, inc.ID)
	}
	got := run()
	if got.State != types.StateEvaluating || got.StepIndex != index || got.Attempt != attempt || got.Playbook != book {
		t.Fatalf("the step is not held: %+v", got)
	}
	for _, call := range plat.Calls() {
		if strings.HasPrefix(call, "request ") || strings.HasPrefix(call, "drain ") {
			t.Fatalf("calls = %v, want nothing asked and nothing drained", plat.Calls())
		}
	}
	trail, err := st.AuditTrail(t.Context(), inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireOwnResultsShown(t, trail)
	last := trail[len(trail)-1]
	if last.ToState != types.StateEvaluating || last.Result != errStepStartUnread.Error() {
		t.Fatalf("last row = %+v, want the hold", last)
	}
	if outcome := trail[len(trail)-2]; outcome.Result != auditStepNotStartedResult(step.Action) {
		t.Fatalf("outcome row = %+v, want a step that did not start", outcome)
	}
	if text := logged.String(); !strings.Contains(text, "step held") || strings.Contains(text, "step failed") {
		t.Fatalf("log = %s, want a held step and no failed one", text)
	}
	for _, e := range trail {
		if strings.Contains(e.Result, "10.0.0.7") || strings.Contains(e.Params[types.AuditDetailParam], "10.0.0.7") {
			t.Fatalf("row %+v carries the database's text", e)
		}
	}

	unreadable.set(0)
	inc = got
	inc.Class = types.ClassECCDBE
	if actionID(inc) != id {
		t.Fatal("the held step got another identity")
	}
	if got = run(); got.StepIndex != index+1 && got.State != types.StateVerifying {
		t.Fatalf("the step did not end: %+v", got)
	}
	if calls := strings.Join(plat.Calls(), "\n"); !strings.Contains(calls, "request training/trainer@n1") || !strings.Contains(calls, "drain n1") {
		t.Fatalf("calls = %v, want the request and the drain\n%s", plat.Calls(), strings.Join(auditResults(t, c, inc), "\n"))
	}
}

// unreadTrailFixture is an opted-in workload, a store whose audit trail cannot
// be read and a drain step with a timeout of 15 minutes. pass is one pass over
// the incident as the store has it.
func unreadTrailFixture(t *testing.T) (c *Controller, plat *checkpointPlatform, unreadable *unreadableAudit, clock *fakeClock, step *playbook.Step, pass func() *types.Incident) {
	t.Helper()
	plat = &checkpointPlatform{basePlatform: basePlatform{workloads: []platform.Workload{optedIn("trainer", true)}}}
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	plat.observe = func(w platform.Workload, _ int) checkpoint.Observation {
		return stampedAck(w, inc.ID, clock.Now().Add(time.Minute))
	}
	st := c.store.(*sqlite.Store)
	unreadable = &unreadableAudit{Store: st, fails: -1, onFail: func() { clock.Advance(10 * time.Second) }}
	c.store = unreadable
	step = drainStep()
	step.Timeout = playbook.Duration(15 * time.Minute)
	return c, plat, unreadable, clock, step, func() *types.Incident {
		t.Helper()
		cur := mustIncident(t, st, inc.ID)
		cur.Class = types.ClassECCDBE
		if err := c.startStep(t.Context(), cur, step, "test"); err != nil {
			t.Fatal(err)
		}
		waitStepDone(t, c, inc.ID)
		return mustIncident(t, st, inc.ID)
	}
}

func auditRows(t *testing.T, s *unreadableAudit, id string) []*types.AuditEntry {
	t.Helper()
	trail, err := s.AuditTrail(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return trail
}

// A store that takes writes while the trail cannot be read gets the rows of a
// held step when the hold starts, and after that once in the time a step has,
// however many passes try the read.
func TestAHeldStepWritesNoRowsForEachPass(t *testing.T) {
	_, plat, unreadable, clock, step, pass := unreadTrailFixture(t)
	begin := clock.Now()
	window := effectiveStepTimeout(step) - agentResultGrace - checkpointBudgetReserve
	inc := pass()
	before := len(auditRows(t, unreadable, inc.ID))
	passes := 1
	for ; clock.Now().Sub(begin) < 3*window; passes++ {
		clock.Advance(10 * time.Second)
		if inc = pass(); inc.State != types.StateEvaluating {
			t.Fatalf("pass %d: state = %s, want the held step", passes, inc.State)
		}
	}
	rows := auditRows(t, unreadable, inc.ID)
	holds := 0
	for _, e := range rows {
		if e.Result == errStepStartUnread.Error() {
			holds++
		}
	}
	// Three rows for each start: the start, that the step did not start, and
	// the hold.
	if passes < 50 || holds != 3 || len(rows)-before != 6 {
		t.Fatalf("%d passes left %d holds and %d rows after the first hold, want 3 and 6", passes, holds, len(rows)-before)
	}
	for _, call := range plat.Calls() {
		if strings.HasPrefix(call, "request ") || strings.HasPrefix(call, "drain ") {
			t.Fatalf("calls = %v, want nothing asked and nothing drained", plat.Calls())
		}
	}
}

// The first pass that can read the trail starts the held step, and the step
// works from what that pass read: a store that fails again right after it does
// not hold the step once more.
func TestAHeldStepStartsWithTheTrailThePassRead(t *testing.T) {
	c, plat, unreadable, clock, step, pass := unreadTrailFixture(t)
	// An earlier release started the step first, which only the trail knows.
	earlier := clock.Now().Add(-time.Minute)
	appendRows(t, c, &types.Incident{ID: fixtureIncidentID}, moved(earlier, 0, types.StateEvaluating, types.StateExecuting, step.Name, auditStepStartResult(step.Action), ""))
	inc := pass()
	held := len(auditRows(t, unreadable, inc.ID))
	clock.Advance(10 * time.Second)
	unreadable.longest = 0
	pass()
	if rows := auditRows(t, unreadable, inc.ID); len(rows) != held {
		t.Fatalf("%d rows, want the %d of the hold", len(rows), held)
	}
	// The pass works on every incident: one read does not keep it long.
	if unreadable.longest <= 0 || unreadable.longest > checkpointTrailRead {
		t.Fatalf("the read of the pass was given %v, want at most %v", unreadable.longest, checkpointTrailRead)
	}
	// The row of the hold already shows the reason.
	if note, ok := c.holds.take(inc.ID); ok {
		t.Fatalf("note = %+v, want none beside the row of the hold", note)
	}
	unreadable.onRead = func() { unreadable.set(-1) }
	unreadable.set(0)
	index := inc.StepIndex
	if got := pass(); got.StepIndex != index+1 && got.State != types.StateVerifying {
		t.Fatalf("the step did not end: %+v", got)
	}
	if calls := strings.Join(plat.Calls(), "\n"); !strings.Contains(calls, "request training/trainer@n1") || !strings.Contains(calls, "drain n1") {
		t.Fatalf("calls = %v, want the request and the drain", plat.Calls())
	}
	if len(plat.stepStarts) != 1 || !plat.stepStarts[0].Equal(earlier) {
		t.Fatalf("step starts = %v, want %v", plat.stepStarts, earlier)
	}
	if _, ok := c.unreadTrailOf(inc); ok {
		t.Fatal("the hold outlived the step")
	}
}

// An approved step that is held for the trail keeps its approval, and the round
// shows the reason.
func TestAnApprovedStepHeldForTheTrailKeepsItsApproval(t *testing.T) {
	c, _, unreadable, clock, step, pass := unreadTrailFixture(t)
	inc := pass()
	inc.State = types.StateAwaitingApproval
	if err := unreadable.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	rows := len(auditRows(t, unreadable, inc.ID))
	clock.Advance(10 * time.Second)
	if got := pass(); got.State != types.StateAwaitingApproval {
		t.Fatalf("state = %s, want the approval kept", got.State)
	}
	if got := len(auditRows(t, unreadable, inc.ID)); got != rows {
		t.Fatalf("%d rows, want %d", got, rows)
	}
	if note, ok := c.holds.take(inc.ID); !ok || note.text != step.Name+" held: "+errStepStartUnread.Error() {
		t.Fatalf("note = %+v %v, want the reason of the hold", note, ok)
	}
	unreadable.set(0)
	index := inc.StepIndex
	if got := pass(); got.StepIndex != index+1 && got.State != types.StateVerifying {
		t.Fatalf("the approved step did not run: %+v", got)
	}
}

// blindPlatform can read neither the labels of a node nor the list of nodes.
type blindPlatform struct{ *checkpointPlatform }

func (blindPlatform) NodeLabels(context.Context, string) (map[string]string, bool, error) {
	return nil, false, errors.New("node cache unavailable")
}

func (blindPlatform) ListNodes(context.Context) ([]types.Node, error) {
	return nil, errors.New("node cache unavailable")
}

// The time a step was held for its trail is not time in which other evidence
// about it was missing: a short failure to read the node after a long hold
// holds the step and does not hand the incident to a person.
func TestALongHoldLeavesTheNextCheckItsTime(t *testing.T) {
	checks := map[string]func(*testing.T, *Controller){
		"confinement": func(_ *testing.T, c *Controller) {
			c.SetDestructiveNodeSelector(map[string]string{"pool": "prod"})
		},
		"runtime profile": func(t *testing.T, c *Controller) {
			if err := c.SetAcceleratorRuntimeProfiles([]config.AcceleratorRuntimeProfile{observeOnlyProfile()}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, set := range checks {
		for _, tc := range []struct {
			name   string
			passes int           // that could not read the trail after the hold
			age    time.Duration // of the state, beyond the deadline for evidence
			action string
			want   types.IncidentState
		}{
			{name: "the held step", passes: 1, age: time.Minute, want: types.StateEvaluating},
			{name: "read by the first pass", age: -time.Minute, want: types.StateEvaluating},
			{name: "read too late by the first pass", age: time.Minute, want: types.StateNeedsHuman},
			{name: "another step", passes: 1, age: time.Minute, action: "0123456789abcdef", want: types.StateNeedsHuman},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				c, plat, unreadable, clock, _, pass := unreadTrailFixture(t)
				inc := pass()
				for range tc.passes {
					clock.Advance(10 * time.Second)
					pass()
				}
				if tc.action != "" {
					c.unreadTrailMu.Lock()
					h := c.unreadTrails[inc.ID]
					h.action = tc.action
					c.unreadTrails[inc.ID] = h
					c.unreadTrailMu.Unlock()
				}
				inc.StateChangedAt = time.Now().Add(-c.verifyEvidenceDeadline(t.Context()) - tc.age)
				if err := unreadable.UpdateIncident(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				unreadable.set(0)
				set(t, c)
				c.platform = blindPlatform{plat}
				if got := pass(); got.State != tc.want {
					t.Fatalf("state = %s, want %s", got.State, tc.want)
				}
			})
		}
	}
}

// A transition that is committed while a pass reads the trail ends the hold,
// and the pass does not bring it back.
func TestATransitionDuringTheReadEndsTheTrailHold(t *testing.T) {
	c, _, unreadable, _, _, pass := unreadTrailFixture(t)
	inc := pass()
	unreadable.onFail = func() { c.forgetUnreadTrail(inc.ID) }
	pass()
	if len(c.unreadTrails) != 0 {
		t.Fatalf("holds = %v, want none", c.unreadTrails)
	}
}

// A hold whose incident was resolved in another way is not kept for ever.
func TestOldTrailHoldsAreDropped(t *testing.T) {
	c, _, clock := checkpointFixture(t, &checkpointPlatform{}, enabledPolicy())
	step := drainStep()
	step.Timeout = playbook.Duration(15 * time.Minute)
	c.holdUnreadTrail("old", "a", step, clock.Now(), errStepStartUnread)
	clock.Advance(effectiveStepTimeout(step) + agentResultGrace + time.Hour)
	c.holdUnreadTrail("kept", "a", step, clock.Now(), errStepStartUnread)
	if len(c.unreadTrails) != 2 {
		t.Fatalf("holds = %v, want both", c.unreadTrails)
	}
	clock.Advance(time.Second)
	c.holdUnreadTrail("new", "a", step, clock.Now(), errStepStartUnread)
	if _, ok := c.unreadTrails["old"]; ok || len(c.unreadTrails) != 2 {
		t.Fatalf("holds = %v, want the old one dropped", c.unreadTrails)
	}
}

// A trail that can be read after a while takes its time from the window. What a
// workload is promised is measured from when it is asked and is never less for
// it: a window that is too short for that by then holds the step.
func TestARepeatedReadOfTheTrailSpendsTheWindow(t *testing.T) {
	const nobody = time.Duration(-1)
	for _, tc := range []struct {
		name   string
		window time.Duration
		lost   time.Duration
		want   time.Duration
	}{
		{"a long window", 13*time.Minute + 30*time.Second, 30 * time.Second, 5 * time.Minute},
		{"just enough is left", 5*time.Minute + 30*time.Second, 30 * time.Second, 5 * time.Minute},
		{"less than the grant is left", 5*time.Minute + 30*time.Second, 31 * time.Second, nobody},
		{"the window is the grant", 4 * time.Minute, time.Second, nobody},
		{"nothing is left", 30 * time.Second, 30 * time.Second, nobody},
		{"most of a long window", 13*time.Minute + 30*time.Second, 12 * time.Minute, nobody},
		{"the end of a long window", 13*time.Minute + 30*time.Second, 13*time.Minute + 29*time.Second + 900*time.Millisecond, nobody},
		{"all of a long window", 13*time.Minute + 30*time.Second, 13*time.Minute + 30*time.Second, nobody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, inc, clock := checkpointFixture(t, nil, enabledPolicy())
			pod := newAnsweringPod(clock.Now, nil)
			pod.answers = true
			c.platform = podAPIPlatform(t, pod.client)
			c.store = &unreadableAudit{Store: c.store.(*sqlite.Store), fails: 1, onFail: func() { clock.Advance(tc.lost) }}
			step := evictStep()
			step.Timeout = playbook.Duration(checkpointBudgetReserve + tc.window)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
			defer cancel()
			from := clock.Now()
			// A wait that was granted next to nothing ends, and fails below.
			defer time.AfterFunc(5*time.Second, func() { clock.Advance(time.Hour) }).Stop()

			s, err := c.coordinateCheckpoint(ctx, inc, step, "evict_gpu_workload", []platform.Workload{optedIn("trainer", true)})
			request, asked := checkpoint.ParseRequest(pod.live().Annotations)
			if tc.want == nobody {
				if !errors.Is(err, errStepStartUnread) || asked {
					t.Fatalf("err = %v, counts = %v, asked = %v with a wait of %v; want the step held", err, s.counts, asked, request.DeadlineAt.Sub(request.RequestedAt))
				}
				return
			}
			if err != nil || s.counts[checkpoint.OutcomeAcknowledged] != 1 {
				t.Fatalf("counts = %v, err = %v", s.counts, err)
			}
			if !request.RequestedAt.Equal(from.Add(tc.lost)) || request.DeadlineAt.Sub(request.RequestedAt) != tc.want {
				t.Fatalf("request = %+v, want a wait of %v", request, tc.want)
			}
		})
	}
}

// The peers of a group are listed after the first request is out, and one of
// them may ask for the longest wait of the policy: nobody of the group is asked
// when the rest of the window is shorter than that.
func TestALateTrailShortensNoWaitOfAGroup(t *testing.T) {
	for _, tc := range []struct {
		lost  time.Duration
		asked bool
	}{{30 * time.Second, true}, {31 * time.Second, false}} {
		policy := groupPolicy(true, 64)
		local, peer := grouped("rank-0", "training", "n1", "run-42"), grouped("rank-1", "training", "n2", "run-42")
		peer.Annotations[checkpoint.AnnotationMaxWait] = policy.MaxWait.String()
		waits := map[string]time.Duration{}
		plat := &checkpointPlatform{members: []platform.Workload{local, peer}}
		plat.request = func(w platform.Workload, req checkpoint.Request, _ int) (checkpoint.Request, error) {
			waits[w.Name] = req.DeadlineAt.Sub(req.RequestedAt)
			return req, nil
		}
		plat.observe = func(w platform.Workload, _ int) checkpoint.Observation {
			return stampedAck(w, fixtureIncidentID, time.Now().Add(time.Minute))
		}
		c, inc, clock := checkpointFixture(t, plat, policy)
		c.store = &unreadableAudit{Store: c.store.(*sqlite.Store), fails: 1, onFail: func() { clock.Advance(tc.lost) }}
		step := evictStep()
		step.Timeout = playbook.Duration(checkpointBudgetReserve + policy.MaxWait + 30*time.Second)

		_, err := c.coordinateCheckpoint(t.Context(), inc, step, "evict_gpu_workload", []platform.Workload{local})
		want := map[string]time.Duration{}
		if tc.asked {
			want = map[string]time.Duration{"rank-0": policy.DefaultWait, "rank-1": policy.MaxWait}
		}
		if errors.Is(err, errStepStartUnread) == tc.asked || !maps.Equal(waits, want) {
			t.Fatalf("after %v: err = %v, waits = %v, want %v", tc.lost, err, waits, want)
		}
	}
}

func TestFullCheckpointGrant(t *testing.T) {
	asks := func(w platform.Workload, wait string) platform.Workload {
		w.Annotations[checkpoint.AnnotationMaxWait] = wait
		return w
	}
	long, short := asks(optedIn("a", true), "7m"), asks(optedIn("b", true), "2m")
	rank := asks(grouped("c", "training", "n1", "run-42"), "3m")
	on, off := groupPolicy(true, 64), enabledPolicy()
	for _, tc := range []struct {
		name       string
		policy     checkpoint.Policy
		candidates []platform.Workload
		window     time.Duration
		want       time.Duration
	}{
		{"the longest of them", off, []platform.Workload{short, long, short}, time.Hour, 7 * time.Minute},
		{"no longer than the window", off, []platform.Workload{short, long}, 4 * time.Minute, 4 * time.Minute},
		{"a group that is asked", on, []platform.Workload{short, rank}, time.Hour, on.MaxWait},
		{"a group in a shorter window", on, []platform.Workload{rank}, 4 * time.Minute, 4 * time.Minute},
		{"a group, and groups are off", off, []platform.Workload{rank}, time.Hour, 3 * time.Minute},
		{"groups are on, and no group", on, []platform.Workload{short}, time.Hour, 2 * time.Minute},
	} {
		if got := fullCheckpointGrant(tc.policy, tc.candidates, tc.window); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A trail that stays unreadable holds the step after about a minute, so that the
// reason shows long before the window ends. No single read takes that minute.
func TestTheReadOfTheTrailIsLimited(t *testing.T) {
	c, inc, clock := checkpointFixture(t, &checkpointPlatform{}, enabledPolicy())
	reads := 0
	unreadable := &unreadableAudit{Store: c.store.(*sqlite.Store), fails: -1, onFail: func() {
		reads++
		clock.Advance(6 * time.Second)
	}}
	c.store = unreadable
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	from := clock.Now()
	if _, _, err := c.stepTrail(ctx, inc); !errors.Is(err, errStepStartUnread) || ctx.Err() != nil {
		t.Fatalf("err = %v, the context's = %v", err, ctx.Err())
	}
	if took := clock.Now().Sub(from); reads != 10 || took != checkpointTrailRetry {
		t.Fatalf("held after %d reads and %v, want 10 and %v", reads, took, checkpointTrailRetry)
	}
	if unreadable.longest <= 0 || unreadable.longest > checkpointTrailRead {
		t.Fatalf("one read may take %v, want at most %v", unreadable.longest, checkpointTrailRead)
	}
}

// A store that answers, only more slowly than the first read waits, is waited
// for with all the time that is left. A read that failed early says nothing
// about that, and the last read is not cut below the usual limit.
func TestASlowReadOfTheTrailGetsTheTimeThatIsLeft(t *testing.T) {
	for _, tc := range []struct {
		name string
		took []time.Duration
		want []time.Duration
	}{
		{"a slow store", []time.Duration{10 * time.Second, 50 * time.Second}, []time.Duration{10 * time.Second, 50 * time.Second}},
		{"slow, then quick failures", []time.Duration{10 * time.Second, time.Second, 49 * time.Second}, []time.Duration{10 * time.Second, 50 * time.Second, 10 * time.Second}},
		{"slow near the end", []time.Duration{9 * time.Second, 45 * time.Second, 6 * time.Second}, []time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, inc, clock := checkpointFixture(t, &checkpointPlatform{}, enabledPolicy())
			unreadable := &unreadableAudit{Store: c.store.(*sqlite.Store), fails: -1}
			var given []time.Duration
			unreadable.onFail = func() {
				given = append(given, unreadable.longest.Round(time.Second))
				unreadable.longest = 0
				if len(given) <= len(tc.took) {
					clock.Advance(tc.took[len(given)-1])
				}
			}
			c.store = unreadable
			if _, _, err := c.stepTrail(t.Context(), inc); !errors.Is(err, errStepStartUnread) {
				t.Fatalf("err = %v, want the step held", err)
			}
			if !slices.Equal(given, tc.want) {
				t.Fatalf("the reads were given %v, want %v", given, tc.want)
			}
		})
	}
}

// The request for approval of a held step does not end the hold: the approved
// step neither reads for a minute again nor loses a trail that came late.
func TestAnApprovalRequestKeepsTheTrailHold(t *testing.T) {
	for _, fails := range []int{-1, 1} {
		c, _, unreadable, _, step, pass := unreadTrailFixture(t)
		step.Timeout = playbook.Duration(checkpointBudgetReserve + agentResultGrace + 4*time.Minute)
		unreadable.set(fails)
		inc := pass()
		held, ok := c.unreadTrailOf(inc)
		if !ok || (held.trail != nil) != (fails == 1) {
			t.Fatalf("hold = %+v, %v", held, ok)
		}
		if err := c.transition(t.Context(), inc, types.StateAwaitingApproval, "system", step.Name, "approval", nil); err != nil {
			t.Fatal(err)
		}
		if h, ok := c.unreadTrailOf(inc); !ok || !h.until.Equal(held.until) || len(h.trail) != len(held.trail) {
			t.Fatalf("hold = %+v, %v, want %+v", h, ok, held)
		}
		if err := c.transition(t.Context(), inc, types.StateExecuting, "system", step.Name, "started", nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.unreadTrailOf(inc); ok {
			t.Fatal("the hold outlived the step")
		}
	}
}

// A trail that was read too late for this start serves the next one, which
// comes with the next pass and does not depend on the store again.
func TestALateTrailServesTheNextStart(t *testing.T) {
	c, plat, unreadable, clock, step, pass := unreadTrailFixture(t)
	// An earlier release started the step first, which only the trail knows.
	earlier := clock.Now().Add(-time.Minute)
	appendRows(t, c, &types.Incident{ID: fixtureIncidentID}, moved(earlier, 0, types.StateEvaluating, types.StateExecuting, step.Name, auditStepStartResult(step.Action), ""))
	// The window is no longer than the longest wait, so any delay holds the
	// step.
	step.Timeout = playbook.Duration(checkpointBudgetReserve + agentResultGrace + 4*time.Minute)
	unreadable.set(1)
	inc := pass()
	if last := auditRows(t, unreadable, inc.ID); inc.State != types.StateEvaluating || last[len(last)-1].Result != errStepStartUnread.Error() {
		t.Fatalf("state = %s after %q, want the step held", inc.State, last[len(last)-1].Result)
	}
	if h, ok := c.unreadTrailOf(inc); !ok || h.trail == nil {
		t.Fatalf("hold = %+v, %v, want one with the trail", h, ok)
	}
	unreadable.set(-1)
	clock.Advance(10 * time.Second)
	index := inc.StepIndex
	if got := pass(); got.StepIndex != index+1 && got.State != types.StateVerifying {
		t.Fatalf("the step did not end: %+v", got)
	}
	if calls := strings.Join(plat.Calls(), "\n"); !strings.Contains(calls, "request training/trainer@n1") || !strings.Contains(calls, "drain n1") {
		t.Fatalf("calls = %v, want the request and the drain", plat.Calls())
	}
	if len(plat.stepStarts) != 1 || !plat.stepStarts[0].Equal(earlier) {
		t.Fatalf("step starts = %v, want %v", plat.stepStarts, earlier)
	}
}

// Everyone a step asks is asked in the name of that step and as of the start of
// it that an earlier release recorded.
func TestEveryRequestIsGivenItsStepAndTheStartOfIt(t *testing.T) {
	t.Run("group peers", func(t *testing.T) {
		c, plat, clock, drain := groupFixture(t, groupPolicy(true, 64))
		inc := mustIncident(t, c.store.(*sqlite.Store), fixtureIncidentID)
		appendRows(t, c, inc, started(clock.Now(), -time.Minute, ""), started(clock.Now(), 0, actionID(inc)))
		drain()
		if len(plat.stepStarts) != 4 {
			t.Fatalf("requests = %d, want 4", len(plat.stepStarts))
		}
		for _, at := range plat.stepStarts {
			if !at.Equal(clock.Now().Add(-time.Minute)) {
				t.Fatalf("step starts = %v", plat.stepStarts)
			}
		}
		for _, step := range plat.steps {
			if step != actionID(inc) {
				t.Fatalf("steps = %q, want %q for each", plat.steps, actionID(inc))
			}
		}
	})
	t.Run("the warning of an interruption", func(t *testing.T) {
		c, st, plat, _ := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil), liveLimits(), 1)
		plat.announce(spotNotice("n1", time.Time{}))
		c.pollInterruptions(t.Context())
		inc := interruptionIncident(t, st, "n1")
		earlier := time.Now().Add(-time.Minute)
		appendRows(t, c, inc, moved(earlier, 0, types.StateEvaluating, types.StateExecuting, "warn", auditStepStartResult(playbook.CheckpointWarningAction), ""))
		settle(t, c, st, inc.ID)
		trail, err := st.AuditTrail(t.Context(), inc.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range trail {
			if auditRow(e).StartsStep() && e.Params["action_id"] != "" {
				if len(plat.stepStarts) != 1 || !plat.stepStarts[0].Equal(earlier) {
					t.Fatalf("step starts = %v, want %v", plat.stepStarts, earlier)
				}
				if len(plat.steps) != 1 || plat.steps[0] != e.Params["action_id"] {
					t.Fatalf("steps = %q, want the one of the start row, %q", plat.steps, e.Params["action_id"])
				}
				return
			}
		}
		t.Fatal("no step started")
	})
}

func TestAWarningThatCannotReadTheTrailIsHeld(t *testing.T) {
	warn := func(t *testing.T, fails int, due, after time.Duration) (*interruptionPlatform, *types.ActionResult, error) {
		t.Helper()
		c, st, plat, clock := interruptionFixture(t, interruptionEngine(t, recoverymode.Approval, nil), liveLimits(), 1)
		c.checkpointPoll = time.Millisecond
		plat.announce(spotNotice("n1", clock.Now().Add(due)))
		c.pollInterruptions(t.Context())
		inc := interruptionIncident(t, st, "n1")
		c.store = &unreadableAudit{Store: st, fails: fails, onFail: func() { clock.Advance(after) }}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		if fails < 0 {
			cancel()
			ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
		}
		defer cancel()
		result, err := c.warnCheckpoint(ctx, inc)
		return plat, result, err
	}
	t.Run("asks nobody", func(t *testing.T) {
		plat, _, err := warn(t, -1, 10*time.Minute, 0)
		if !errors.Is(err, errStepStartUnread) || len(plat.requests) != 0 {
			t.Fatalf("err = %v, requests = %v; want the step held", err, plat.requests)
		}
		if !errors.As(err, new(stepNotStarted)) {
			t.Fatalf("err = %#v, want a step that did not start", err)
		}
	})
	t.Run("asks once it can", func(t *testing.T) {
		plat, result, err := warn(t, 1, 10*time.Minute, time.Second)
		if err != nil || len(plat.requests) != 1 {
			t.Fatalf("result = %+v, err = %v, requests = %v", result, err, plat.requests)
		}
	})
	t.Run("too late by then", func(t *testing.T) {
		plat, result, err := warn(t, 1, interruptionMargin+20*time.Second, 30*time.Second)
		if err != nil || len(plat.requests) != 0 || !strings.Contains(result.Output, "leaves no time for a checkpoint") {
			t.Fatalf("result = %+v, err = %v, requests = %v", result, err, plat.requests)
		}
	})
}
