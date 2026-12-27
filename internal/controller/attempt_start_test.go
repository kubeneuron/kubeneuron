// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// firstStepStart stops at the row of an attempt, which beginAttempt writes: no
// other code may raise the number.
func TestOnlyBeginAttemptRaisesTheAttemptNumber(t *testing.T) {
	raise := regexp.MustCompile(`\.Attempt\s*(\+\+|\+=|=[^=])`)
	var found []string
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n != ".." && strings.HasPrefix(n, ".") || n == "node_modules" || n == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for range raise.FindAllIndex(source, -1) {
			found = append(found, filepath.ToSlash(path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"../../internal/controller/execution.go"}; !slices.Equal(found, want) {
		t.Fatalf("the attempt number is written in %v, want only beginAttempt in %v", found, want)
	}
}

// attemptRowStore refuses the row with the given action while refuse is set.
type attemptRowStore struct {
	*sqlite.Store
	action  string
	refuse  bool
	refused int
}

func (s *attemptRowStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx store.Tx) error { return fn(attemptRowTx{tx, s}) })
}

type attemptRowTx struct {
	store.Tx
	s *attemptRowStore
}

func (tx attemptRowTx) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if tx.s.refuse && e.Action == tx.s.action {
		tx.s.refused++
		return errors.New("the row could not be written")
	}
	return tx.Tx.AppendAudit(ctx, e)
}

func installPlaybooks(t *testing.T, c *Controller, books ...*playbook.Playbook) {
	t.Helper()
	byName := map[string]*playbook.Playbook{}
	for _, book := range books {
		if err := book.Validate(); err != nil {
			t.Fatal(err)
		}
		byName[book.Name] = book
	}
	engine, err := playbook.NewEngine(byName, nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := *c.runtimeConfig(t.Context())
	rc.Engine, rc.Checkpoint = engine, enabledPolicy()
	if err := c.InstallRuntimeConfigContext(t.Context(), rc); err != nil {
		t.Fatal(err)
	}
}

// Without its row an attempt does not begin: the incident stays as it was, and
// the next pass begins it.
func TestAnAttemptBeginsWithItsRowOrNotAtAll(t *testing.T) {
	quiesce := playbook.Step{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"}
	reset := playbook.Step{Name: "reset", Action: "agent.gpu_reset"}
	first := &playbook.Playbook{Name: "reset", Target: "gpu", Steps: []playbook.Step{quiesce, reset}}
	first.OnFailure.EscalateTo = "again"
	again := &playbook.Playbook{Name: "again", Target: "gpu", Steps: []playbook.Step{quiesce, reset}}

	startAgain := func(c *Controller, inc *types.Incident) bool {
		began, err := c.startAgainAfterSimulation(t.Context(), inc, &reset)
		return began && err == nil
	}
	for _, tc := range []struct {
		name, action, playbook string
		state, next            types.IncidentState
		begin                  func(*Controller, *types.Incident) bool
	}{
		{"return in EVALUATING", quiesceAgainAction, "reset", types.StateEvaluating, types.StateEvaluating, nil},
		{"return in EXECUTING", quiesceAgainAction, "reset", types.StateExecuting, types.StateExecuting, nil},
		{"return in AWAITING_APPROVAL", quiesceAgainAction, "reset", types.StateAwaitingApproval, types.StateAwaitingApproval, nil},
		{"escalation", escalateAction, "again", types.StateExecuting, types.StateEvaluating, func(c *Controller, inc *types.Incident) bool {
			return c.escalate(t.Context(), inc, ownFailure("the reset failed")) == nil
		}},
		{"start again in EVALUATING", startAgainAction, "reset", types.StateEvaluating, types.StateEvaluating, startAgain},
		{"start again in AWAITING_APPROVAL", startAgainAction, "reset", types.StateAwaitingApproval, types.StateAwaitingApproval, startAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st := stackTestControllerWithActuator(t, &stackPlatform{quiescedNodes: []string{"node-a"}}, &hostActuator{output: "restored"})
			installPlaybooks(t, c, first, again)
			refusing := &attemptRowStore{Store: st, action: tc.action, refuse: true}
			c.store = refusing
			begin := tc.begin
			if begin == nil {
				begin = func(c *Controller, _ *types.Incident) bool {
					return c.rewindIncidentsToQuiesce(t.Context(), "node-a")
				}
			}
			// Nothing starts again while steps are only simulated.
			dryRun := tc.action != startAgainAction
			inc := resetIncident()
			inc.State, inc.Playbook, inc.StepIndex, inc.DryRun = tc.state, "reset", 1, dryRun
			if err := st.CreateIncident(t.Context(), inc); err != nil {
				t.Fatal(err)
			}
			if tc.action == startAgainAction {
				if err := st.AppendAudit(t.Context(), &types.AuditEntry{IncidentID: inc.ID, Time: time.Now(), FromState: types.StateExecuting,
					ToState: types.StateExecuting, Actor: "system", Action: quiesce.Name, DryRun: true,
					Result: auditStepOutcomeResult(quiesce.Action, true, true)}); err != nil {
					t.Fatal(err)
				}
			}
			before := mustIncident(t, st, inc.ID)

			if begin(c, mustIncident(t, st, inc.ID)) || refusing.refused != 1 {
				t.Fatalf("the attempt began, or its row was not tried once: %d", refusing.refused)
			}
			got := mustIncident(t, st, inc.ID)
			if got.State != before.State || got.Playbook != before.Playbook || got.StepIndex != 1 || got.Attempt != 0 ||
				got.Version != before.Version || !got.StateChangedAt.Equal(before.StateChangedAt) {
				t.Fatalf("the incident changed without the row: %+v", got)
			}

			refusing.refuse = false
			if !begin(c, got) {
				t.Fatal("the attempt did not begin")
			}
			got = mustIncident(t, st, inc.ID)
			if got.State != tc.next || got.Playbook != tc.playbook || got.StepIndex != 0 || got.Attempt != 1 {
				t.Fatalf("state %s, playbook %s, step %d, attempt %d", got.State, got.Playbook, got.StepIndex, got.Attempt)
			}
			rows := slices.DeleteFunc(trail(t, st, inc.ID), func(e *types.AuditEntry) bool { return !beginsAttempt(e) })
			if len(rows) != 1 || rows[0].Action != tc.action || rows[0].FromState != tc.state || rows[0].ToState != tc.next ||
				rows[0].Actor != "system" || rows[0].DryRun != dryRun || !strings.HasSuffix(rows[0].Result, "(attempt 1)") ||
				!rows[0].Time.Equal(got.StateChangedAt) {
				t.Fatalf("rows that begin an attempt:%s", dump(rows))
			}
		})
	}
}

// reloadPlatform is a node with a quiesced stack and a Pod in the API.
type reloadPlatform struct {
	*stackPlatform
	platform.WorkloadCheckpointer
}

// After the return to the quiesce step the playbook may be reloaded without
// that step, so that the step an earlier version had started comes first. It is
// a step of another attempt: the workload is asked again, and the answer to the
// request of the earlier version, which names no step, does not count. That holds
// too when the earlier version made the return, which it did not record, whatever
// the time of its request says.
func TestAReloadAfterTheReturnToTheQuiesceStepAsksAgain(t *testing.T) {
	for _, tc := range []struct {
		name, supplied string
		unrecorded     bool
		// stamp replaces the time of the request, "-" removes it.
		stamp string
	}{
		{"no action ID", "", false, ""},
		{"supplied action ID", "order-17", false, ""},
		{"unrecorded return", "", true, ""},
		{"unrecorded return, supplied action ID", "order-17", true, ""},
		{"unrecorded return, request by a clock that was ahead", "", true, time.Now().UTC().Add(time.Minute).Format(checkpoint.TimestampLayout)},
		{"unrecorded return, request without a time", "", true, "-"},
		{"unrecorded return, request with a broken time", "", true, "then"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			supplied := tc.supplied
			ctx := t.Context()
			stack := &stackPlatform{Platform: &basePlatform{workloads: []platform.Workload{optedIn("trainer", true)}}, quiescedNodes: []string{"node-a"}}
			c, st := stackTestControllerWithActuator(t, stack, &hostActuator{output: "restored"})
			evict := playbook.Step{Name: "evict", Action: "platform.evict_gpu_workload"}
			if supplied != "" {
				evict.Params = map[string]string{"action_id": supplied}
			}
			installPlaybooks(t, c, &playbook.Playbook{Name: "reset", Target: "gpu", Steps: []playbook.Step{
				{Name: "quiesce", Action: "platform.quiesce_accelerator_stack"}, evict, {Name: "reset", Action: "agent.gpu_reset"},
			}})
			inc := resetIncident()
			inc.State, inc.Playbook, inc.StepIndex, inc.Class = types.StateExecuting, "reset", 1, types.ClassECCDBE
			if err := st.CreateIncident(ctx, inc); err != nil {
				t.Fatal(err)
			}
			clock := &fakeClock{now: time.Now().UTC().Truncate(time.Millisecond)}
			c.checkpointNow, c.checkpointPoll = clock.Now, time.Millisecond
			before := clock.Now().Add(-2 * time.Minute)
			appendRows(t, c, inc, started(before, 0, supplied))
			asked := before.Add(time.Second)
			carried := checkpoint.Request{
				IncidentID: inc.ID, RequestedAt: asked, DeadlineAt: asked.Add(5 * time.Minute),
				Reason: inc.Class, NextAction: "platform.evict_gpu_workload",
			}.Annotations()
			carried[checkpoint.AnnotationState] = checkpoint.StateCompleteFor(inc.ID)
			switch tc.stamp {
			case "":
			case "-":
				delete(carried, checkpoint.AnnotationRequestedAt)
			default:
				carried[checkpoint.AnnotationRequestedAt] = tc.stamp
			}
			pod := newAnsweringPod(clock.Now, carried)
			pod.answers = false
			live := pod.live()
			live.Spec.NodeName = "node-a"
			if _, err := pod.client.CoreV1().Pods("training").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			pod.client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				clock.Advance(30 * time.Second)
				return false, nil, nil
			})
			c.platform = &reloadPlatform{stack, podAPIPlatform(t, pod.client)}

			restored := 1
			if tc.unrecorded {
				appendRows(t, c, inc, moved(before, time.Minute, types.StateExecuting, types.StateEvaluating, stepRecoverAction, "controller restarted mid-step; re-evaluating (idempotent action IDs)", ""))
				inc.State, inc.StepIndex, inc.Attempt = types.StateEvaluating, 0, 1
				if err := st.UpdateIncident(ctx, inc); err != nil {
					t.Fatal(err)
				}
				stack.quiescedNodes, restored = nil, 0
			} else {
				c.reconcile(ctx)
				c.restoreAbandonedAcceleratorStacks(c.pinRuntimeConfig(ctx))
			}
			inc = mustIncident(t, st, inc.ID)
			if inc.State != types.StateEvaluating || inc.StepIndex != 0 || inc.Attempt != 1 || len(stack.restored) != restored {
				t.Fatalf("state %s, step %d, attempt %d, %d stacks restored", inc.State, inc.StepIndex, inc.Attempt, len(stack.restored))
			}
			evict.Params = nil
			installPlaybooks(t, c, &playbook.Playbook{Name: "reset", Target: "gpu", Steps: []playbook.Step{evict}})
			c.reconcile(ctx)
			waitStepDone(t, c, inc.ID)

			rows, err := st.AuditTrail(ctx, inc.ID)
			if err != nil {
				t.Fatal(err)
			}
			at := startOf(t, rows, inc.ID, 0, 1)
			if got := timeOf(firstStepStart(rows, actionID(inc), inc.Attempt)); !got.Equal(rows[at].Time) {
				t.Errorf("started at %v, want %v%s", got, rows[at].Time, dump(rows))
			}
			request, ok := checkpoint.ParseRequest(pod.live().Annotations)
			if !ok || request.Step != actionID(inc) || !request.RequestedAt.After(asked) || request.DeadlineAt.Sub(request.RequestedAt) != 5*time.Minute {
				t.Errorf("request = %+v, want a new one with the whole wait", request)
			}
			if text := strings.Join(auditResults(t, c, inc), "\n"); strings.Contains(text, "trainer=acknowledged") || !strings.Contains(text, "trainer=expired") {
				t.Errorf("the answer to the earlier request counts:%s", dump(rows))
			}
		})
	}
}
