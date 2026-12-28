// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

type repeatAnswers struct {
	lists    int
	mismatch bool
	confirm  func()
}

func (p *repeatAnswers) NodesReady(context.Context) (map[string]bool, error) {
	p.lists++
	if p.lists == 2 && p.confirm != nil {
		p.confirm()
	}
	ok := p.lists != 2 || !p.mismatch
	return map[string]bool{"n1": true, "n2": ok, "n3": ok, "n4": ok}, nil
}

type waitingResize struct {
	*plannedPlatform
	*repeatAnswers
}

func (p waitingResize) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	return plan, nil
}

type clearedResize struct {
	*plannedPlatform
	inc *types.Incident
}

func (p clearedResize) ContinueRemoveFirst(_ context.Context, _ cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	p.inc.RemoveFirst = nil
	return plan, errors.New("test: plan cleared")
}

func TestRepeatHoldAfterResizePlanCleared(t *testing.T) {
	p, c, st, id := resizeNext(t)
	inc := mustIncident(t, st, id)
	c.recordRepeatHold(t.Context(), inc, types.HeldForRepeatReadiness, readinessTurn)
	before := trail(t, st, id)
	if types.CurrentHold(before) == nil {
		t.Fatal("no readiness hold before resize")
	}
	err := c.sweepResize(t.Context(), inc, clearedResize{p, inc})
	if inc.RemoveFirst != nil || err == nil || err.Error() != "test: plan cleared" {
		t.Fatalf("resize did not clear the plan: %v", err)
	}
	if after := trail(t, st, id); len(after) != len(before) {
		t.Fatalf("unexpected row after the plan was cleared%s", dump(after))
	}
}

type rejectIntent struct {
	failoverStore
	rejected bool
}
type rejectIntentTx struct {
	store.Tx
	s *rejectIntent
}

func (s *rejectIntent) WithTx(ctx context.Context, f func(store.Tx) error) error {
	return s.failoverStore.WithTx(ctx, func(tx store.Tx) error { return f(rejectIntentTx{tx, s}) })
}
func (tx rejectIntentTx) AppendAudit(ctx context.Context, row *types.AuditEntry) error {
	if row.Action == successorDeleteIntentAction || row.Action == deleteRepeatAction || row.Action == "remove-first-resizing" {
		tx.s.rejected = true
		return errors.New("test: claim audit unavailable")
	}
	return tx.Tx.AppendAudit(ctx, row)
}

func TestHoldAfterRepeatReadiness(t *testing.T) {
	for _, reason := range []string{"turn", "mismatch"} {
		for _, exit := range []string{
			"remove-publication", "add-publication", "resize-unloaded",
			"add-approval", "remove-approval", "remove-unread", "resize-unread", "add-unread",
			"add-claim", "remove-claim", "add-pin", "add-owner", "remove-pin",
			"resize-wait", "resize-error", "resize-lost", "resize-save",
			"resize-done", "resize-handover",
			"resize-pin", "resize-no-identity", "add-ok", "remove-ok", "resize-ok",
		} {
			readinessStores(t, reason+"-"+exit, func(t *testing.T, st failoverStore) {
				ctx := t.Context()
				var c *Controller
				var id string
				var sweep func(context.Context)
				var sent func() bool
				a := &repeatAnswers{mismatch: reason == "mismatch"}
				switch strings.Split(exit, "-")[0] {
				case "add":
					cc := newCrashingCloud(nodeLingers, afterIntent)
					c, _ = successorOnStore(t, st, recoverymode.Automatic, cc.successorPlatform, "", 0)
					registerSuccessorAgent(t, st, 8)
					c = restartWith(t, c, st, cc)
					id = openOn(t, c, "n1")
					crashWhen(t, c, st, id, func(*types.Incident) bool { return cc.stopped() })
					c = restartWith(t, c, st, cc)
					c.gate.Pause()
					passes(c, 3)
					c.gate.Resume()
					untouchedFor(c, mustIncident(t, st, id), 2*untouchedBeforeRepeat)
					c.platform = struct {
						*crashingCloud
						*repeatAnswers
					}{cc, a}
					sweep = c.sweepSuccessors
					sent = cc.deleteMade
				case "remove":
					p := &retryCountingPlatform{plannedPlatform: newPlannedPlatform(), state: removefirst.Listed, stays: true}
					c, _ = successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
					c.platform = p.plannedPlatform
					id = prepareListedDelete(t, c, st)
					c = restartWith(t, c, st, p)
					repeatDue(t, c, st, id)
					c.platform = struct {
						*retryCountingPlatform
						*repeatAnswers
					}{p, a}
					sweep = c.sweepRemoveFirst
					sent = func() bool { return p.deletes != 0 }
				case "resize":
					p := newPlannedPlatform()
					c, _ = successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
					c.platform = p
					id = prepareResize(t, c, st, p)
					c = restartWith(t, c, st, p)
					switch exit {
					case "resize-error":
						p.resizeErr = errors.New("unavailable")
					case "resize-lost":
						p.loseResize = true
					case "resize-done":
						p.size = p.before
					case "resize-handover":
						p.poolGone = true
					}
					op := mustIncident(t, st, id).RemoveFirst.Operation
					c.platform = struct {
						*plannedPlatform
						*repeatAnswers
					}{p, a}
					sweep = c.sweepRemoveFirst
					if exit == "resize-wait" {
						c.platform = waitingResize{p, a}
					}
					sent = func() bool {
						_, n := p.calls(op)
						if n > 1 {
							t.Errorf("resize sent %d times", n)
						}
						return n != 0
					}
				}
				c.facts.begin()
				want := readinessMismatch
				if reason == "turn" {
					c.facts.current().unwrittenChecks = 2
					want = readinessTurn
				}
				sweep(ctx)
				c.facts.end()
				old := trail(t, st, id)
				h := types.CurrentHold(old)
				if sent() || h == nil || h.Params[types.HeldForParam] != types.HeldForRepeatReadiness || !strings.Contains(h.Result, want) {
					t.Fatalf("N missing: %s", dump(old))
				}
				*a = repeatAnswers{}
				if strings.HasSuffix(exit, "-approval") {
					c.SetEngine(modeEngine(t, recoverymode.Approval, nil))
				}
				if strings.HasSuffix(exit, "-unread") {
					c.store = &unreadable{Store: st, node: "n1"}
				}
				bad := &rejectIntent{failoverStore: st}
				if strings.HasSuffix(exit, "-claim") || exit == "resize-save" {
					a.confirm = func() { c.store = bad }
				}
				if strings.HasSuffix(exit, "-pin") || exit == "resize-no-identity" {
					inc := mustIncident(t, st, id)
					if exit == "resize-no-identity" {
						inc.CloudIdentity = nil
					} else {
						inc.CloudIdentity.InstanceID = "changed"
					}
					if err := st.UpdateIncident(ctx, inc); err != nil {
						t.Fatal(err)
					}
				}
				if exit == "add-owner" {
					if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseNodeRemediation(ctx, id) }); err != nil {
						t.Fatal(err)
					}
				}
				var changed bool
				var checked func() bool
				if strings.HasSuffix(exit, "publication") || exit == "resize-unloaded" {
					kube := repeatPublication(t, c, id)
					a.confirm = func() { publishDigest(t, kube, "paused"); changed = true; kube.ClearActions() }
					checked = func() bool {
						for _, v := range kube.Actions() {
							if v.GetVerb() == "get" && v.GetResource().Resource == "configmaps" {
								return true
							}
						}
						return false
					}
				} else {
					c.facts.begin()
					defer c.facts.end()
				}
				sweep(ctx)
				now := trail(t, st, id)
				cur := types.CurrentHold(now)
				if checked != nil && (!changed || !checked()) {
					t.Error("no publication recheck")
				}
				if (strings.HasSuffix(exit, "-claim") || exit == "resize-save") && !bad.rejected {
					t.Error("claim not reached")
				}
				if sent() != (strings.HasSuffix(exit, "-ok") || exit == "resize-lost" || exit == "resize-save") {
					t.Error("unexpected send")
				}
				if strings.HasSuffix(exit, "-ok") || exit == "resize-no-identity" || exit == "resize-done" || exit == "resize-handover" {
					if cur != nil {
						t.Fatalf("hold after repeat or hand-over: %+v", cur)
					}
					return
				}
				want = "has not yet loaded the published configuration"
				lists := 2
				switch {
				case strings.HasSuffix(exit, "-approval"):
					want = "Policy " + autoPolicy + " requires approval for this step; no approval request is pending"
					lists = 0
					state := types.StateExecuting
					if exit == "add-approval" {
						state = types.StateEvaluating
					}
					if cur == nil || cur.ToState != state || cur.Result != want {
						t.Fatalf("approval hold in %s: %+v", state, cur)
					}
					request := &types.AuditEntry{Actor: "system", Action: "replace", FromState: state, ToState: types.StateAwaitingApproval}
					if held := types.CurrentHold(append(now, request)); held != nil {
						t.Fatalf("hold after request from %s: %+v", state, held)
					}
				case strings.HasSuffix(exit, "-unread"):
					want = "the node's pause setting could not be read, so the step is held as if the node were paused."
					lists = 0
					if exit == "resize-unread" {
						note := "3 of 4 nodes — replacement of n1 is waiting for the node's pause setting to be read (incident " + id + ")"
						if got := c.heldResizes()["gpu"]; len(got) != 1 || got[0] != note {
							t.Fatalf("resize note %q, want %q", got, note)
						}
						last := now[len(now)-1]
						if last.Action != "remove-first-held" || last.Result != "Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size has not been set back yet. held: "+want {
							t.Fatalf("resize audit: %+v", last)
						}
					}
				case strings.HasSuffix(exit, "-claim"):
					want = "KubeNeuron could not record the repeat of the delete request and did not send it; KubeNeuron can try again when it next reaches this check"
				case strings.HasSuffix(exit, "-pin"):
					want = "the record does not pin the incident's cloud node"
					lists = 0
				case exit == "resize-error", exit == "resize-lost", exit == "resize-save", exit == "resize-wait":
					want = "KubeNeuron has recorded no result yet for setting the pool size back"
				case exit == "add-owner":
					want = "the incident no longer handles the original node"
					lists = 1
				}
				if a.lists != lists || cur == nil || cur.Params[types.HeldForParam] != types.HeldForReplacementRepeat || !strings.Contains(cur.Result, want) {
					t.Fatalf("lists=%d, want %d and %q%s", a.lists, lists, want, dump(now))
				}
				if exit == "resize-save" || exit == "resize-lost" {
					// The provider restored the size but no operation was recorded.
					// The next observation can complete the plan without another send.
					c.store = st
					*a = repeatAnswers{}
					c.facts.end()
					c.facts.begin()
					sweep(ctx)
					if !sent() || mustIncident(t, st, id).RemoveFirst.Open() || types.CurrentHold(trail(t, st, id)) != nil {
						t.Fatalf("resize not settled after observation%s", dump(trail(t, st, id)))
					}
				}
			})
		}
	}
}

type repeatAuditStore struct {
	failoverStore
	failRead, failWrite bool
	attempts            int
	age                 time.Duration
}

func (s *repeatAuditStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if s.failRead {
		return nil, errors.New("trail unavailable")
	}
	rows, err := s.failoverStore.AuditMatches(ctx, id, f)
	for _, row := range rows {
		row.Time = row.Time.Add(-s.age)
	}
	return rows, err
}

func (s *repeatAuditStore) AppendAudit(ctx context.Context, row *types.AuditEntry) error {
	s.attempts++
	if s.failWrite {
		return errors.New("audit unavailable")
	}
	return s.failoverStore.AppendAudit(ctx, row)
}

func TestRepeatHoldChanges(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		name := "readiness first"
		if reverse {
			name = "other check first"
		}
		readinessStores(t, name, func(t *testing.T, st failoverStore) {
			ctx := t.Context()
			p := newPlannedPlatform()
			c, _ := successorOnStore(t, st, recoverymode.Automatic, p.successorPlatform, recoverymode.RemoveFirst, 0)
			c.platform = p
			id := prepareResize(t, c, st, p)
			inc := mustIncident(t, st, id)
			s := &repeatAuditStore{failoverStore: st}
			c.store = s
			first, second := types.HeldForRepeatReadiness, types.HeldForReplacementRepeat
			if reverse {
				first, second = second, first
				// The other check replaced a readiness reason more than a minute ago.
				if err := st.AppendAudit(ctx, &types.AuditEntry{
					IncidentID: id, Time: time.Now().Add(-2 * time.Minute), Actor: "system",
					FromState: inc.State, ToState: inc.State, Action: "recovery-held",
					Result: "earlier", Params: map[string]string{types.HeldForParam: second},
				}); err != nil {
					t.Fatal(err)
				}
			}
			record := func(kind string) {
				c.holds.reset()
				c.recordRepeatHold(ctx, inc, kind, kind)
			}
			if !reverse {
				c.holds.note(id, heldNote{text: "walk"})
				c.recordRepeatHold(ctx, inc, second, second)
				if n, ok := c.holds.take(id); !ok || n.text != "walk" {
					t.Fatal("a repeat consumed the walk's pending hold")
				}
				if s.attempts != 0 {
					t.Fatal("a different check started a repeat hold")
				}
			}
			record(first)
			before := len(trail(t, st, id))
			s.failRead = true
			record(first)
			record(second)
			s.failRead = false
			record(first)
			if s.attempts != 1 {
				t.Fatalf("duplicate or blind writes: %d attempts", s.attempts)
			}
			s.failWrite = true
			record(second)
			if h := types.CurrentHold(trail(t, st, id)); h == nil || h.Result != first || s.attempts != 2 {
				t.Fatalf("failed change: %+v, attempts %d", h, s.attempts)
			}
			s.failWrite = false
			record(second)
			for range 8 {
				record(first)
				record(second)
			}
			rows := trail(t, st, id)
			if h := types.CurrentHold(rows); h == nil || h.Result != second || len(rows) != before+1 || s.attempts != 3 {
				t.Fatalf("changed repeatedly: %d attempts%s", s.attempts, dump(rows))
			}
			s.age = holdRowInterval
			record(first)
			if h := types.CurrentHold(trail(t, st, id)); h == nil || h.Result != first || s.attempts != 4 {
				t.Fatalf("still waiting after the interval: %+v, attempts %d", h, s.attempts)
			}
		})
	}
}

func TestRepeatHoldBetweenReadinessReasons(t *testing.T) {
	_, c, st, id := resizeNext(t)
	inc := mustIncident(t, st, id)
	for _, reason := range []string{readinessTurn, readinessMismatch, readinessTurn} {
		c.holds.reset()
		c.recordRepeatHold(t.Context(), inc, types.HeldForRepeatReadiness, reason)
	}
	if h := types.CurrentHold(trail(t, st, id)); h == nil || h.Result != readinessMismatch {
		t.Fatalf("only the first change may be early: %+v", h)
	}
}
