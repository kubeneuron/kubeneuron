// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

type recycleProbe struct {
	*recyclePlatform
	probes, dueProbes, audits   int
	answer                      error
	onFirst, onAudit, onConfirm func()
	deadlines                   []time.Time
}

func (p *recycleProbe) CheckRecycleNode(ctx context.Context, _ string) error {
	p.probes++
	if checkingFirst(ctx) != nil {
		p.dueProbes++
	}
	deadline, _ := ctx.Deadline()
	p.deadlines = append(p.deadlines, deadline)
	if p.probes == 1 && p.onFirst != nil {
		p.onFirst()
	}
	if p.probes == 2 && p.onConfirm != nil {
		p.onConfirm()
	}
	return p.answer
}

func (p *recycleProbe) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.audits++
	if p.onAudit != nil {
		p.onAudit()
	}
	return &types.NodeConditionSnapshot{NodeUID: "observed"}, nil
}

func recycleTurnFixture(t *testing.T, next string, before ...playbook.Step) (*Controller, *sqlite.Store, *recordingNotifier, *recycleProbe, *types.Incident) {
	t.Helper()
	books := map[string]*playbook.Playbook{
		"recycle": {Name: "recycle", Target: "node", OnFailure: playbook.OnFailure{EscalateTo: next},
			Steps: append(before, playbook.Step{Name: "restart", Action: "platform.recycle_node", Approval: "required"})},
		"tell": {Name: "tell", Target: "node", Steps: []playbook.Step{{Name: "tell", Action: "notify"}}},
	}
	engine, err := playbook.NewEngine(books, []playbook.Policy{{Class: types.ClassFellOffBus, Playbook: "recycle", RecycleEnabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	c, st, n := miniController(t, engine)
	p := &recycleProbe{recyclePlatform: &recyclePlatform{configured: true}}
	c.platform = p
	now := time.Now()
	inc := &types.Incident{ID: "restart", Target: types.Target{Node: "node-a"}, CloudIdentity: recycleTestPin(),
		Class: types.ClassFellOffBus, State: types.StateEvaluating, Playbook: "recycle", OpenedAt: now, UpdatedAt: now, StateChangedAt: now}
	if err := st.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	return c, st, n, p, inc
}

func queueRecycleProbe(t *testing.T, c *Controller, inc *types.Incident, clock *passClock) {
	t.Helper()
	c.turns.now = clock.now
	c.turns.begin()
	c.turns.ask("other", cloudAssessmentKey{}, turnJump{})
	c.turns.done("other", cloudAssessmentKey{}, turnJump{}, clock.now().Add(-2*time.Second), false, turnHold{})
	c.advanceOne(t.Context(), inc)
	c.turns.end()
	if !c.turns.waiting(inc.ID) {
		t.Fatal("incident did not queue behind the exhausted budget")
	}
}

// A queued check runs before the ordinary walk. Even a long pass cannot
// give the same incident a second viability probe to get to approval.
func TestRecycleProbeInTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer error
		delay  time.Duration
	}{
		{"viable", nil, 0},
		{"inconclusive", errors.New("unavailable"), 0},
		{"expired during pass", nil, 61 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, n, p, inc := recycleTurnFixture(t, "")
			ctx := t.Context()
			clock := &passClock{t: time.Now()}
			p.answer = tc.answer
			queueRecycleProbe(t, c, inc, clock)
			if p.probes != 0 || len(n.approvals) != 0 {
				t.Fatalf("exhausted budget: %d probes, approvals %v", p.probes, n.approvals)
			}
			if tc.delay == 0 {
				c.reconcile(ctx)
			} else {
				// Separate the two visits so the answer ages after the
				// check has finished, without spending the turn budget.
				c.turns.begin()
				mark := &checkFirst{}
				c.advanceOne(context.WithValue(ctx, checkFirstKey{}, mark), inc)
				if !mark.passed || p.probes != 1 || len(n.approvals) != 0 {
					t.Fatalf("due check: passed %v, %d probes, approvals %v", mark.passed, p.probes, n.approvals)
				}
				clock.add(tc.delay)
				c.advanceOne(ctx, inc)
				c.turns.end()
			}
			if p.probes != 1 || p.dueProbes != 1 || c.turns.given != 1 {
				t.Fatalf("walk: %d probes, %d on due visit, %d turns", p.probes, p.dueProbes, c.turns.given)
			}
			if tc.delay != 0 {
				if len(n.approvals) != 0 || !c.turns.waiting(inc.ID) {
					t.Fatal("expired check must queue again")
				}
				c.reconcile(ctx)
				if p.probes != 2 {
					t.Fatalf("next pass: %d probes, want 2 total", p.probes)
				}
			}
			if got := mustIncident(t, st, inc.ID); got.State != types.StateAwaitingApproval || len(n.approvals) != 1 {
				t.Fatalf("state %s, approvals %v", got.State, n.approvals)
			}
			before := p.probes
			clock.add(61 * time.Second)
			c.reconcile(ctx)
			if p.probes != before {
				t.Fatal("parked approval probed again")
			}
		})
	}
}

// A move in the due visit ends this incident's pass. The ordinary
// walk must not start the next playbook in the same pass.
func TestRecycleDueEscalationEndsTurn(t *testing.T) {
	c, st, n, p, inc := recycleTurnFixture(t, "tell")
	queueRecycleProbe(t, c, inc, &passClock{t: time.Now()})
	p.answer = cloud.ErrRecycleNotViable
	c.reconcile(t.Context())
	got := mustIncident(t, st, inc.ID)
	if p.probes != 2 || p.dueProbes != 2 || c.turns.given != 1 || !c.turns.room() {
		t.Fatalf("%d probes, %d on due visit, %d turns, room %v", p.probes, p.dueProbes, c.turns.given, c.turns.room())
	}
	if got.Playbook != "tell" || got.Attempt != 1 || got.State != types.StateEvaluating || len(n.events) != 1 || len(n.approvals) != 0 {
		t.Fatalf("%s attempt %d, %s, %d notices, approvals %v", got.Playbook, got.Attempt, got.State, len(n.events), n.approvals)
	}
}

// Each visit pins its own configuration. A reload during the due
// check changes the key for the walk, even without a step change.
func TestRecycleTurnChangedKeyWithinPass(t *testing.T) {
	c, st, n, p, inc := recycleTurnFixture(t, "")
	queueRecycleProbe(t, c, inc, &passClock{t: time.Now()})
	p.onFirst = func() { loadDigest(t, c, "new") }
	c.reconcile(t.Context())
	if p.probes != 1 || p.dueProbes != 1 || c.turns.given != 1 || !c.turns.room() || !c.turns.waiting(inc.ID) {
		t.Fatalf("%d probes, %d on due visit, %d turns, room %v, queued %v", p.probes, p.dueProbes, c.turns.given, c.turns.room(), c.turns.waiting(inc.ID))
	}
	if got := mustIncident(t, st, inc.ID); got.State != types.StateEvaluating || len(n.approvals) != 0 {
		t.Fatalf("reload: state %s, approvals %v", got.State, n.approvals)
	}
	// The new key is eligible next pass without advancing the clock.
	c.reconcile(t.Context())
	if got := mustIncident(t, st, inc.ID); got.State != types.StateAwaitingApproval || len(n.approvals) != 1 || p.probes != 2 || c.turns.given != 1 {
		t.Fatalf("next pass: state %s, approvals %v, %d total probes, %d turns", got.State, n.approvals, p.probes, c.turns.given)
	}
}

func TestRecycleRefusalConfirmedBeforeWrite(t *testing.T) {
	for _, next := range []string{"tell", ""} {
		for _, change := range []string{"confirmed", "viable", "unread", "publication"} {
			t.Run("next="+next+"/"+change, func(t *testing.T) {
				c, st, n, p, inc := recycleTurnFixture(t, next)
				kube := fake.NewSimpleClientset()
				c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
				loadDigest(t, c, "enabled")
				publishDigest(t, kube, "enabled")
				p.answer = cloud.ErrRecycleNotViable
				p.onAudit = func() {
					switch change {
					case "viable":
						p.answer = nil
					case "unread":
						p.answer = errors.New("unavailable")
					}
				}
				if change == "publication" {
					p.onConfirm = func() { publishDigest(t, kube, "other") }
				}
				c.facts.begin()
				defer c.facts.end()
				if err := c.advance(t.Context(), inc); err != nil {
					t.Fatal(err)
				}
				got := mustIncident(t, st, inc.ID)
				if p.probes != 2 || p.audits != 1 || p.deadlines[0].IsZero() || !p.deadlines[0].Equal(p.deadlines[1]) || len(n.approvals) != 0 {
					t.Fatalf("probes %d, audits %d, deadlines %v, approvals %v", p.probes, p.audits, p.deadlines, n.approvals)
				}
				rows := trail(t, st, inc.ID)
				if change != "confirmed" {
					if got.State != types.StateEvaluating || got.Playbook != "recycle" || got.Attempt != 0 || inc.Attempt != 0 || len(n.events) != 0 || len(entriesOf(rows, escalateAction))+len(entriesOf(rows, "quarantine")) != 0 {
						t.Fatalf("changed during preparation: %s %s attempt %d, notices %d, %s", got.State, got.Playbook, got.Attempt, len(n.events), dump(rows))
					}
					if change == "publication" && len(heldRows(t, c, inc.ID)) != 1 {
						t.Fatal("missing configuration hold")
					}
					return
				}
				want, book, attempt, action := types.StateNeedsHuman, "recycle", 0, "quarantine"
				if next != "" {
					want, book, attempt, action = types.StateEvaluating, next, 1, escalateAction
				}
				moves := entriesOf(rows, action)
				if got.State != want || got.Playbook != book || got.Attempt != attempt || len(n.events) != 1 || len(moves) != 1 || !strings.Contains(moves[0].Params["node_conditions"], "observed") {
					t.Fatalf("confirmed: %s %s attempt %d, notices %d, %s", got.State, got.Playbook, got.Attempt, len(n.events), dump(rows))
				}
			})
		}
	}
}

// In a recycle-only playbook the cordon asks about the later recycle.
// Its eligibility check did not probe viability at the actual recycle step.
func TestRecycleProbeAfterCordon(t *testing.T) {
	c, st, n, p, inc := recycleTurnFixture(t, "", playbook.Step{Name: "cordon", Action: "platform.cordon"})
	p.answer = cloud.ErrRecycleNotViable
	mark := &checkFirst{}
	c.turns.begin()
	c.advanceOne(context.WithValue(t.Context(), checkFirstKey{}, mark), inc)
	c.turns.end()
	if !mark.passed || p.probes != 0 {
		t.Fatalf("before cordon: passed %v, probes %d", mark.passed, p.probes)
	}
	// The cordon finished between passes, within the minute.
	inc.StepIndex++
	c.turns.begin()
	c.advanceOne(t.Context(), inc)
	c.turns.end()
	if got := mustIncident(t, st, inc.ID); p.probes != 2 || got.State != types.StateNeedsHuman || len(n.approvals) != 0 {
		t.Fatalf("at recycle: probes %d, state %s, approvals %v", p.probes, got.State, n.approvals)
	}
}

func TestRecycleHandoverPreparesSignalsBeforeConfirmation(t *testing.T) {
	c, st, _, p, inc := recycleTurnFixture(t, "")
	inc.RemoveFirst = removingFirst(inc.State, 1, cloud.RemoveFirstDeleting, "", *inc.CloudIdentity, inc.CloudIdentity.InstanceID).RemoveFirst
	counter := &trailCounter{Store: st}
	c.store = counter
	p.answer = cloud.ErrRecycleNotViable
	before, during := -1, -1
	p.onAudit = func() { before = counter.reads }
	p.onConfirm = func() { during = counter.reads }
	if err := c.advance(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	if before < 0 || during != before+1 || counter.reads != during || inc.State != types.StateNeedsHuman {
		t.Fatalf("trail reads before %d, during %d, after %d, state %s", before, during, counter.reads, inc.State)
	}
}

// The second probe left the refusal unconfirmed. The wait has its
// own reason even when the previous leader wrote the queue entry.
func TestRecycleRefusalHold(t *testing.T) {
	const reason = "restart held: KubeNeuron could not confirm the cloud provider's refusal to restart this machine in place. KubeNeuron asks again when it next reaches this check."
	for _, tc := range []struct {
		name, next      string
		confirmation    error
		queued, restart bool
		want            types.IncidentState
	}{
		{"viable then awaiting approval", "", nil, false, false, types.StateAwaitingApproval},
		{"unread then escalated", "tell", errors.New("unavailable"), true, false, types.StateEvaluating},
		{"late then handed over", "", errProviderNoAnswer, true, true, types.StateNeedsHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, st, n, p, inc := recycleTurnFixture(t, tc.next)
			ctx := t.Context()
			clock := &passClock{t: time.Now()}
			c.turns.now = clock.now
			rows := 1
			if tc.queued {
				queueRecycleProbe(t, c, inc, clock)
				if got := shownHold(t, st, inc.ID); got != "restart"+waitingForFirstCheck {
					t.Fatalf("before the turn: %q", got)
				}
				rows++
			}
			if tc.restart {
				c.turns.reset()
				c.holds.reset()
			}
			p.answer = cloud.ErrRecycleNotViable
			p.onConfirm = func() { p.answer = tc.confirmation }
			c.reconcile(ctx)
			checkWait := func() {
				t.Helper()
				if got := shownHold(t, st, inc.ID); got != reason || len(holdRows(t, st, inc.ID)) != rows || p.probes != 2 || len(n.events) != 0 || len(n.approvals) != 0 {
					t.Fatalf("hold %q, %d probes, %d notices, approvals %v, %s", got, p.probes, len(n.events), n.approvals, dump(trail(t, st, inc.ID)))
				}
			}
			checkWait()
			clock.add(58 * time.Second)
			c.reconcile(ctx)
			checkWait()
			probes := 3
			if tc.want != types.StateAwaitingApproval {
				p.answer = cloud.ErrRecycleNotViable
				probes = 4
			}
			clock.add(3 * time.Second)
			c.reconcile(ctx)
			got := mustIncident(t, st, inc.ID)
			if got.State != tc.want || (tc.next != "" && got.Playbook != tc.next) || p.probes != probes || shownHold(t, st, inc.ID) != "" {
				t.Fatalf("next turn: %s %s, %d probes, %s", got.State, got.Playbook, p.probes, dump(trail(t, st, inc.ID)))
			}
		})
	}
}
