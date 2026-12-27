// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// resizeNext leaves an incident whose step stopped after the delete, with
// the plan recorded as resizing and its resize not sent, on a pool one node
// short, and a new controller on it.
func resizeNext(t *testing.T) (*plannedPlatform, *Controller, *sqlite.Store, string) {
	t.Helper()
	p := newPlannedPlatform()
	c, st := plannedFixture(t, p)
	id := prepareResize(t, c, st, p)
	return p, restartWith(t, c, st, p), st, id
}

func prepareResize(t *testing.T, c *Controller, st failoverStore, p *plannedPlatform) string {
	t.Helper()
	id := openOn(t, c, "n1")
	ctx := t.Context()
	inc := mustIncident(t, st, id)
	inc.State, inc.StepIndex, inc.Playbook = types.StateExecuting, 2, "cloud-replace"
	if err := st.UpdateIncident(ctx, inc); err != nil {
		t.Fatal(err)
	}
	inc = mustIncident(t, st, id)
	pin := *inc.CloudIdentity
	if err := st.WithTx(ctx, func(tx store.Tx) error {
		_, err := tx.ClaimNodeRemediation(ctx, pin.Node, pin.NodeUID, id, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := p.PlanRemoveFirst(ctx, pin, successorOperation(inc))
	if err != nil {
		t.Fatal(err)
	}
	plan.Phase = cloud.RemoveFirstResizing
	if err := c.claimRemoveFirst(ctx, inc, plan); err != nil {
		t.Fatal(err)
	}
	p.set(func(p *plannedPlatform) { p.gone[pin.InstanceID], p.size = true, p.before-1 })
	return id
}

type automaticResizeRead struct {
	*plannedPlatform
	change func()
}

func (p automaticResizeRead) CloudNode(ctx context.Context, node string) (cloud.NodeRef, error) {
	p.change()
	return p.plannedPlatform.CloudNode(ctx, node)
}

type resizeHoldStore struct {
	*sqlite.Store
	afterSave func()
}

func (s resizeHoldStore) WithTx(ctx context.Context, fn func(store.Tx) error) error {
	if err := s.Store.WithTx(ctx, fn); err != nil {
		return err
	}
	s.afterSave()
	return nil
}

func TestAutomaticResizeAfterPublicationChange(t *testing.T) {
	for _, at := range []string{"preflight", "hold lifted"} {
		t.Run(at, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			kube := fake.NewSimpleClientset()
			maps := kube.CoreV1().ConfigMaps("kube-neuron")
			r.ConfigurePublishedConfig(maps, "kn")
			loadDigest(t, r, "automatic")
			publishDigest(t, kube, "automatic")
			r.facts.begin()
			defer r.facts.end()
			if reason, _, _ := r.unloadedConfig(t.Context(), id, "replace", r.facts.current()); reason != "" {
				t.Fatal(reason)
			}
			changed := false
			if at == "preflight" {
				r.platform = automaticResizeRead{p, func() {
					changed = true
					publishDigest(t, kube, "dry-run")
				}}
			} else {
				r.gate.Pause()
				r.sweepRemoveFirst(t.Context())
				r.gate.Resume()
				r.store = resizeHoldStore{st, func() {
					if changed || !strings.Contains(dump(trail(t, st, id)), "remove-first-hold-lifted") {
						return
					}
					changed = true
					if err := maps.Delete(t.Context(), "kn-runtime", metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				}}
			}
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			if _, sent := p.calls(got.RemoveFirst.Operation); !changed || sent != 0 || !got.RemoveFirst.Open() || types.RemoveFirstHeld(got) != "" {
				t.Fatalf("changed=%t resizes=%d record=%+v", changed, sent, got.RemoveFirst)
			}

			// The next sweep records the new hold. A matching publication
			// later lets the same operation restore the pool once.
			r.store, r.platform = st, p
			r.sweepRemoveFirst(t.Context())
			got = mustIncident(t, st, id)
			if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 || !got.RemoveFirst.Open() ||
				got.RemoveFirst.State[types.RemoveFirstHeldFor] != "the published configuration to be loaded" {
				t.Fatalf("held: resizes=%d record=%+v", sent, got.RemoveFirst)
			}
			publishDigest(t, kube, "automatic")
			r.sweepRemoveFirst(t.Context()) // Send and record the operation.
			r.sweepRemoveFirst(t.Context()) // Confirm restoration.
			got = mustIncident(t, st, id)
			if _, sent := p.calls(got.RemoveFirst.Operation); sent != 1 || got.RemoveFirst.Outcome != types.RemoveFirstRestored {
				t.Fatalf("retry: resizes=%d record=%+v", sent, got.RemoveFirst)
			}
		})
	}
}

// A resize the sweep would send after a restart is held like the step:
// nothing is sent, the pool's size is read, and the record says what it
// waits for and how to restore the capacity.
func TestHeldResizeNotesThePool(t *testing.T) {
	for _, tc := range []struct {
		name, waitingFor, text string
		hold                   func(*testing.T, *Controller)
	}{
		{"paused", "remediation to be resumed", "Setting it back is waiting for remediation to be resumed. To restore capacity: run kubeneuronctl resume.",
			func(_ *testing.T, r *Controller) { r.gate.Pause() }},
		{"node paused", "the pause on node n1 to be lifted", "Setting it back is waiting for the pause on node n1 to be lifted. To restore capacity: set spec.paused to false in the GPUNodeConfig whose spec.nodeName is n1, or delete that GPUNodeConfig.",
			func(t *testing.T, r *Controller) {
				n, err := r.store.GetNode(t.Context(), "n1")
				if err != nil {
					t.Fatal(err)
				}
				n.Paused = true
				if err := r.store.UpsertNode(t.Context(), n); err != nil {
					t.Fatal(err)
				}
			}},
		{"dry-run", "policy " + autoPolicy + " to leave DryRun", "Setting it back is waiting for policy " + autoPolicy + " to leave DryRun. To restore capacity: set the mode of policy " + autoPolicy + " to Approval or Automatic.",
			func(t *testing.T, r *Controller) { r.SetEngine(modeEngine(t, recoverymode.DryRun, nil)) }},
		{"digest", "the published configuration to be loaded", "held: the controller has not yet loaded the published configuration",
			func(t *testing.T, r *Controller) {
				kube := fake.NewSimpleClientset()
				r.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
				loadDigest(t, r, "before")
				publishDigest(t, kube, "after")
			}},
		{"files", "the configuration files to be loaded", "held: " + filesHeldReason,
			func(_ *testing.T, r *Controller) { failReloads(r, 2, true) }},
		{"other", "KubeNeuron's checks to allow the replacement", otherHeldText,
			func(t *testing.T, r *Controller) { r.SetEngine(addFirstEngine(t)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			tc.hold(t, r)
			r.sweepRemoveFirst(t.Context())
			r.sweepRemoveFirst(t.Context())
			inc := mustIncident(t, st, id)
			if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || !inc.RemoveFirst.Open() {
				t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
			}
			want := "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for " + tc.waitingFor + " (incident " + id + ")"
			if got := types.RemoveFirstHeld(inc); got != want {
				t.Fatalf("held line %q, want %q", got, want)
			}
			if got := r.heldResizes()["gpu"]; len(got) != 1 || "pool gpu: "+got[0] != want {
				t.Fatalf("pool notes %q", got)
			}
			text := "Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size has not been set back yet. " + strings.ReplaceAll(tc.text, "<id>", id)
			if n := strings.Count(dump(trail(t, st, id)), "remove-first-held"); n != 1 || !auditHas(trail(t, st, id), "remove-first-held", text) {
				t.Fatalf("held %d times, want once with %q%s", n, text, dump(trail(t, st, id)))
			}
		})
	}
}

// The first failed reload explains the hold immediately. A second failure
// replaces that reason with the confirmed failure.
func TestUnconfirmedReloadFailureShowsTheResizeHold(t *testing.T) {
	p, r, st, id := resizeNext(t)
	failReloads(r, 1, true)
	r.sweepRemoveFirst(t.Context())
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || !inc.RemoveFirst.Open() {
		t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
	}
	if got := types.RemoveFirstHeld(inc); got != "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for a successful configuration reload (incident "+id+")" || strings.Count(dump(trail(t, st, id)), "The last configuration reload failed.") != 1 {
		t.Fatalf("held line %q%s", got, dump(trail(t, st, id)))
	}
	failReloads(r, 1, true)
	r.sweepRemoveFirst(t.Context())
	inc = mustIncident(t, st, id)
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || !auditHas(trail(t, st, id), "remove-first-held", "held: "+filesHeldReason) {
		t.Fatalf("resizes=%d, want the confirmed failure recorded%s", resizes, dump(trail(t, st, id)))
	}
}

// restarted runs the passes after a restart: the step is not decided again,
// as its node is gone, and the incident waits in EVALUATING.
func restarted(t *testing.T, r *Controller, st *sqlite.Store, id string) {
	t.Helper()
	for range 3 {
		r.reconcile(t.Context())
	}
	if inc := mustIncident(t, st, id); inc.State != types.StateEvaluating && inc.State != types.StateVerifying {
		t.Fatalf("state %s%s", inc.State, dump(trail(t, st, id)))
	}
}

// A restart before the resize was sent: under Automatic the sweep sends it
// once from EVALUATING, and the plan ends restored.
func TestRestartBeforeTheResizeSendsItOnce(t *testing.T) {
	p, r, st, id := resizeNext(t)
	restarted(t, r, st, id)
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 1 || inc.RemoveFirst.Outcome != types.RemoveFirstRestored {
		t.Fatalf("resizes=%d plan %+v%s", resizes, inc.RemoveFirst, dump(trail(t, st, id)))
	}
	if n := strings.Count(dump(trail(t, st, id)), "step-start: platform.replace_node"); n != 0 {
		t.Fatalf("the step was started again after the restart%s", dump(trail(t, st, id)))
	}
}

// Under Approval the resize needs an approval no step can ask for after the
// restart. A pool known to be short goes to an operator at once.
func TestUnapprovableResizeNeedsAnOperatorAtOnce(t *testing.T) {
	p, r, st, id := resizeNext(t)
	r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
	for range 3 {
		r.reconcile(t.Context())
	}
	inc := mustIncident(t, st, id)
	want := "Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size was not set back. Policy " + autoPolicy +
		" requires approval for this step, and the approval can no longer be requested because the step was interrupted after the node was removed. Set the size of pool gpu back to 4 nodes, then run kubeneuronctl resolve " +
		id + " --cloud-operation-settled --reason \"<what you found>\""
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || inc.State != types.StateNeedsHuman ||
		inc.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || inc.RemoveFirst.Reason != want || inc.ApprovalEpoch != 0 {
		t.Fatalf("resizes=%d state %s round %d plan %+v", resizes, inc.State, inc.ApprovalEpoch, inc.RemoveFirst)
	}
	line := "pool gpu: 3 of 4 nodes — replacement of n1 needs the operator (incident " + id + ")"
	if got := types.RemoveFirstHeld(inc); got != line {
		t.Fatalf("status line %q", got)
	}
	r.sweepRemoveFirst(t.Context())
	if got := r.heldResizes()["gpu"]; len(got) != 1 || "pool gpu: "+got[0] != line {
		t.Fatalf("pool notes %q", got)
	}
}

func TestResizeApprovalWaitsForPoolSize(t *testing.T) {
	for _, retry := range []string{"short", "restored", "overdue"} {
		t.Run(retry, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			r.gate.Pause()
			r.sweepRemoveFirst(t.Context()) // Counts from a previous hold must disappear.
			r.gate.Resume()
			r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			p.set(func(p *plannedPlatform) { p.sizeErr = context.DeadlineExceeded })
			r.sweepRemoveFirst(t.Context())
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			want := "pool gpu: replacement of n1 is waiting for the pool's size to be confirmed (incident " + id + "); the pool's size could not be read"
			if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 || got.State != types.StateExecuting || !got.RemoveFirst.Open() ||
				len(told(r, id)) != 0 || len(waitingNotices(t, st)) != 0 || types.RemoveFirstHeld(got) != want ||
				strings.Count(dump(trail(t, st, id)), "The size of node pool gpu could not be read.") != 1 {
				t.Fatalf("resizes=%d state=%s line=%q%s", sent, got.State, types.RemoveFirstHeld(got), dump(trail(t, st, id)))
			}

			reason := "Pool gpu has 3 of 4 nodes"
			if retry == "overdue" {
				endedAs(t, st, id, got.State, 2*removeFirstDeadline)
				reads := 0
				r.platform = resizeReads{p, func(at string) {
					if at == "pool" {
						reads++
						if reads > 1 {
							t.Fatal("read the pool again after the overdue observation")
						}
					}
				}}
				reason = "could not confirm that the pool size was set back"
			} else {
				p.set(func(p *plannedPlatform) {
					p.sizeErr = nil
					if retry == "restored" {
						p.size = p.before
					}
				})
			}
			r.sweepRemoveFirst(t.Context())
			got = mustIncident(t, st, id)
			if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 {
				t.Fatalf("sent %d resizes", sent)
			}
			if retry == "restored" {
				if got.RemoveFirst.Outcome != types.RemoveFirstRestored || len(told(r, id)) != 0 {
					t.Fatalf("restored: %+v", got.RemoveFirst)
				}
			} else if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
				!strings.Contains(got.RemoveFirst.Reason, reason) || len(told(r, id)) != 1 {
				t.Fatalf("state=%s record=%+v notices=%d", got.State, got.RemoveFirst, len(told(r, id)))
			}
		})
	}
}

// A pause or files that are not loaded hold a resize before the policy's
// Approval mode does. The hour since the plan ends that wait too.
func TestHeldResizeUnderApproval(t *testing.T) {
	for _, hold := range []struct {
		name, waitingFor, text string
		set                    func(*testing.T, *Controller)
	}{
		{"paused", "remediation to be resumed", "Setting it back is waiting for remediation to be resumed. To restore capacity: run kubeneuronctl resume.",
			func(_ *testing.T, r *Controller) { r.gate.Pause() }},
		{"node paused", "the pause on node n1 to be lifted", "Setting it back is waiting for the pause on node n1 to be lifted. To restore capacity: set spec.paused to false in the GPUNodeConfig whose spec.nodeName is n1, or delete that GPUNodeConfig.",
			func(t *testing.T, r *Controller) {
				n, err := r.store.GetNode(t.Context(), "n1")
				if err != nil {
					t.Fatal(err)
				}
				n.Paused = true
				if err := r.store.UpsertNode(t.Context(), n); err != nil {
					t.Fatal(err)
				}
			}},
		{"digest", "the published configuration to be loaded", "held: the controller has not yet loaded the published configuration",
			func(t *testing.T, r *Controller) {
				kube := fake.NewSimpleClientset()
				r.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
				loadDigest(t, r, "before")
				publishDigest(t, kube, "after")
			}},
		{"files", "the configuration files to be loaded", "held: " + filesHeldReason,
			func(_ *testing.T, r *Controller) { failReloads(r, 2, true) }},
	} {
		for _, pool := range []struct {
			name, line, text, overdue string
			err                       error
		}{
			{"unread", "pool gpu: replacement of n1 is waiting for %s (incident %s); the pool's size could not be read",
				"The size of node pool gpu could not be read; node n1 was removed and the pool size has not been set back yet. ",
				"could not confirm that the pool size was set back", context.DeadlineExceeded},
			{"short", "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for %s (incident %s)",
				"Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size has not been set back yet. ",
				"Pool gpu has had 3 of 4 nodes for more than an hour", nil},
		} {
			t.Run(hold.name+"/"+pool.name, func(t *testing.T) {
				p, r, st, id := resizeNext(t)
				r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
				hold.set(t, r)
				p.set(func(p *plannedPlatform) { p.sizeErr = pool.err })
				r.sweepRemoveFirst(t.Context())
				got := mustIncident(t, st, id)
				if want := fmt.Sprintf(pool.line, hold.waitingFor, id); types.RemoveFirstHeld(got) != want {
					t.Fatalf("held line %q, want %q", types.RemoveFirstHeld(got), want)
				}
				if got.State != types.StateExecuting || !got.RemoveFirst.Open() || len(told(r, id)) != 0 ||
					!auditHas(trail(t, st, id), "remove-first-held", pool.text+hold.text) {
					t.Fatalf("state=%s record=%+v%s", got.State, got.RemoveFirst, dump(trail(t, st, id)))
				}

				endedAs(t, st, id, got.State, 2*removeFirstDeadline)
				r.sweepRemoveFirst(t.Context())
				got = mustIncident(t, st, id)
				if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 || got.State != types.StateNeedsHuman ||
					got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || !strings.Contains(got.RemoveFirst.Reason, pool.overdue) || len(told(r, id)) != 1 {
					t.Fatalf("resizes=%d state=%s record=%+v notices=%d", sent, got.State, got.RemoveFirst, len(told(r, id)))
				}
			})
		}
	}
}

type resizeReads struct {
	*plannedPlatform
	onRead func(string)
}

func (p resizeReads) NodeConditions(context.Context, string) (*types.NodeConditionSnapshot, error) {
	p.onRead("audit")
	return nil, errors.New("node unavailable")
}

func (p resizeReads) ObservePinnedPoolSize(ctx context.Context, plan cloud.RemoveFirstPlan) (removefirst.PoolSize, error) {
	p.onRead("pool")
	return p.plannedPlatform.ObservePinnedPoolSize(ctx, plan)
}

type resizeTrail struct {
	*sqlite.Store
	onRead func(string)
}

func (s resizeTrail) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	s.onRead("trail")
	return s.Store.DecisionTrail(ctx, id)
}

func TestResizeHandoverChecksPublication(t *testing.T) {
	for _, tc := range []struct {
		name, changeAt string
		ended, missing bool
	}{
		{"during pool read", "pool", false, false},
		{"during audit", "audit", false, false},
		{"publication unreadable", "pool", false, true},
		{"ended during pool read", "pool", true, false},
		{"ended during notice preparation", "trail", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			if tc.ended {
				endedAs(t, st, id, types.StateExpired, 0)
			}
			before := mustIncident(t, st, id)
			r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			kube := fake.NewSimpleClientset()
			maps := kube.CoreV1().ConfigMaps("kube-neuron")
			r.ConfigurePublishedConfig(maps, "kn")
			loadDigest(t, r, "approval")
			publishDigest(t, kube, "approval")
			r.facts.begin()
			defer r.facts.end()
			if reason, _, _ := r.unloadedConfig(t.Context(), id, "replace", r.facts.current()); reason != "" {
				t.Fatal(reason)
			}
			changes := 0
			change := func(at string) {
				if at != tc.changeAt {
					return
				}
				changes++
				if tc.missing {
					if err := maps.Delete(t.Context(), "kn-runtime", metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				} else {
					publishDigest(t, kube, "dry-run")
				}
			}
			r.platform = resizeReads{p, change}
			r.store = resizeTrail{st, change}
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 || changes != 1 || got.State != before.State ||
				!got.RemoveFirst.Open() || len(told(r, id)) != 0 || len(waitingNotices(t, st)) != 0 {
				t.Fatalf("changes=%d resizes=%d state=%s record=%+v%s", changes, sent, got.State, got.RemoveFirst, dump(trail(t, st, id)))
			}

			// A matching publication on the next sweep permits exactly one notice.
			r.platform, r.store = p, st
			publishDigest(t, kube, "approval")
			r.sweepRemoveFirst(t.Context())
			got = mustIncident(t, st, id)
			want := types.StateNeedsHuman
			if tc.ended {
				want = before.State
			}
			if got.State != want || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || len(told(r, id)) != 1 {
				t.Fatalf("retry: state=%s record=%+v notices=%d", got.State, got.RemoveFirst, len(told(r, id)))
			}
		})
	}
}

// A publication that stops matching while the hand-over is prepared puts
// off the hand-over of a short pool after the hour too. The next sweep finds
// the mismatch at the start, where it no longer holds an overdue resize. A
// pool whose size cannot be read is handed over at once.
func TestOverdueResizeHandoverChecksPublication(t *testing.T) {
	for _, tc := range []struct {
		name            string
		missing, unread bool
	}{
		{"short, changed", false, false},
		{"short, unreadable", true, false},
		{"unread, changed", false, true},
		{"unread, unreadable", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
			r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			kube := fake.NewSimpleClientset()
			maps := kube.CoreV1().ConfigMaps("kube-neuron")
			r.ConfigurePublishedConfig(maps, "kn")
			loadDigest(t, r, "approval")
			publishDigest(t, kube, "approval")
			if tc.unread {
				p.set(func(p *plannedPlatform) { p.sizeErr = context.DeadlineExceeded })
			}
			changes := 0
			r.platform = resizeReads{p, func(at string) {
				if at != "pool" {
					return
				}
				changes++
				if !tc.missing {
					publishDigest(t, kube, "dry-run")
				} else if err := maps.Delete(t.Context(), "kn-runtime", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}}
			handedOver := func() bool {
				t.Helper()
				got := mustIncident(t, st, id)
				if _, sent := p.calls(got.RemoveFirst.Operation); sent != 0 {
					t.Fatalf("sent %d resizes", sent)
				}
				if got.State == types.StateExecuting && got.RemoveFirst.Open() && len(told(r, id)) == 0 {
					return false
				}
				if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || len(told(r, id)) != 1 {
					t.Fatalf("state=%s record=%+v notices=%d", got.State, got.RemoveFirst, len(told(r, id)))
				}
				return true
			}
			r.sweepRemoveFirst(t.Context())
			if got := handedOver(); changes != 1 || got != tc.unread {
				t.Fatalf("changes=%d handed over %v, want %v%s", changes, got, tc.unread, dump(trail(t, st, id)))
			}
			// The publication still does not match.
			r.platform = p
			r.sweepRemoveFirst(t.Context())
			if !handedOver() {
				t.Fatalf("not handed over by the next sweep%s", dump(trail(t, st, id)))
			}
		})
	}
}

func TestResizeHandoverRetriesFailedWrite(t *testing.T) {
	for _, tc := range []struct {
		action  string
		state   types.IncidentState
		notices int
	}{
		{"quarantine", types.StateExecuting, 0},
		{"remove-first-" + types.RemoveFirstNeedsOperator, types.StateNeedsHuman, 1},
	} {
		t.Run(tc.action, func(t *testing.T) {
			_, r, st, id := resizeNext(t)
			r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			r.store = &refusesRow{Store: st, action: tc.action, err: errors.New("write failed")}
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			if got.State != tc.state || !got.RemoveFirst.Open() || len(told(r, id)) != tc.notices {
				t.Fatalf("state=%s record=%+v notices=%d", got.State, got.RemoveFirst, len(told(r, id)))
			}
			r.store = st
			r.sweepRemoveFirst(t.Context())
			got = mustIncident(t, st, id)
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator || len(told(r, id)) != 1 {
				t.Fatalf("retry: state=%s record=%+v notices=%d", got.State, got.RemoveFirst, len(told(r, id)))
			}
		})
	}
}

func TestResizeRestoredDuringAudit(t *testing.T) {
	for _, restoreAt := range []string{"audit", "trail"} {
		t.Run(restoreAt, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			if restoreAt == "trail" {
				endedAs(t, st, id, types.StateExpired, 0)
			}
			r.SetEngine(modeEngine(t, recoverymode.Approval, nil))
			restore := func(at string) {
				if at == restoreAt {
					p.set(func(p *plannedPlatform) { p.size = p.before })
				}
			}
			checks := 0
			r.platform = overdueResize{resizeReads{p, restore}, func(ctx context.Context) {
				checks++
				if removefirst.MaySend(ctx) {
					t.Error("resize allowed to send without approval")
				}
			}}
			r.store = resizeTrail{st, restore}
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			_, sent := p.calls(got.RemoveFirst.Operation)
			if checks != 1 || sent != 0 || got.RemoveFirst.Outcome != types.RemoveFirstRestored || len(told(r, id)) != 0 {
				t.Fatalf("checks=%d resizes=%d record=%+v", checks, sent, got.RemoveFirst)
			}
		})
	}
}

// A pool someone set back while the resize was held ends the plan restored
// by its final state, with nothing sent.
func TestHeldResizeEndsOnARestoredPool(t *testing.T) {
	p, r, st, id := resizeNext(t)
	r.gate.Pause()
	r.sweepRemoveFirst(t.Context())
	p.set(func(p *plannedPlatform) { p.size = p.before })
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || inc.RemoveFirst.Outcome != types.RemoveFirstRestored ||
		inc.RemoveFirst.Reason != "confirmed by the pool's final state, not by the cloud operation" {
		t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
	}
}

// Once the hold is lifted the resize is sent, as a new mutation the policy
// allows, and the note is dropped.
func TestLiftedHoldSendsTheResize(t *testing.T) {
	p, r, st, id := resizeNext(t)
	r.gate.Pause()
	restarted(t, r, st, id)
	r.sweepRemoveFirst(t.Context())
	if inc := mustIncident(t, st, id); inc.RemoveFirst.State[types.RemoveFirstHeldFor] != "remediation to be resumed" {
		t.Fatalf("plan %+v", inc.RemoveFirst)
	}
	r.gate.Resume()
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 1 || inc.RemoveFirst.State[types.RemoveFirstHeldFor] != "" {
		t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
	}
	r.sweepRemoveFirst(t.Context())
	if inc := mustIncident(t, st, id); inc.RemoveFirst.Outcome != types.RemoveFirstRestored || inc.RemoveFirst.Reason != "" {
		t.Fatalf("plan %+v", inc.RemoveFirst)
	}
}

// A resize held for more than an hour leaves the incident for an operator,
// with the size read and the command that settles it.
func TestHeldResizeNeedsAnOperatorAfterAnHour(t *testing.T) {
	p, r, st, id := resizeNext(t)
	r.gate.Pause()
	removeFirstDeadline = 0
	t.Cleanup(func() { removeFirstDeadline = time.Hour })
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	want := "Pool gpu has had 3 of 4 nodes for more than an hour: node n1 was removed and the pool size was not set back. Check the machine and the size of the pool, then run kubeneuronctl resolve " + id + " --cloud-operation-settled --reason \"<what you found>\""
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || inc.State != types.StateNeedsHuman || inc.RemoveFirst.Reason != want {
		t.Fatalf("resizes=%d state %s plan %+v", resizes, inc.State, inc.RemoveFirst)
	}
}

// addFirstEngine is the fixture's policy with the add-first strategy: no
// automatic remove-first policy applies to the incident any more.
func addFirstEngine(t *testing.T) *playbook.Engine {
	t.Helper()
	book := &playbook.Playbook{Name: "cloud-replace", Target: "node", Steps: []playbook.Step{
		{Name: "cordon", Action: "platform.cordon"},
		{Name: "drain", Action: "platform.drain", Approval: "required"},
		{Name: "replace", Action: "platform.replace_node", Approval: "required"},
	}}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{"cloud-replace": book}, []playbook.Policy{{
		Name: autoPolicy, Class: types.ClassFellOffBus, Playbook: "cloud-replace", Mode: recoverymode.Automatic,
		ReplacementStrategy: recoverymode.AddFirst,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

// A hold that changes after the note was written replaces the note: the
// line names the hold that stands now. Nothing is sent.
func TestChangedHoldReplacesTheNote(t *testing.T) {
	for _, tc := range []struct {
		name, line, action, result string
		hold                       func(*testing.T, *Controller)
	}{
		{"other", "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for KubeNeuron's checks to allow the replacement (incident <id>)", "remove-first-held",
			"Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size has not been set back yet. " + otherHeldText,
			func(t *testing.T, r *Controller) { r.SetEngine(addFirstEngine(t)) }},
		{"unconfirmed reload failure", "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for a successful configuration reload (incident <id>)", "remove-first-held",
			"Pool gpu has 3 of 4 nodes: node n1 was removed and the pool size has not been set back yet. The last configuration reload failed. Setting the pool size back is waiting for a successful reload.",
			func(_ *testing.T, r *Controller) { failReloads(r, 1, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			r.gate.Pause()
			r.sweepRemoveFirst(t.Context())
			if inc := mustIncident(t, st, id); inc.RemoveFirst.State[types.RemoveFirstHeldFor] != "remediation to be resumed" {
				t.Fatalf("plan %+v", inc.RemoveFirst)
			}
			r.gate.Resume()
			tc.hold(t, r)
			r.sweepRemoveFirst(t.Context())
			r.sweepRemoveFirst(t.Context())
			inc := mustIncident(t, st, id)
			if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || !inc.RemoveFirst.Open() {
				t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
			}
			want := strings.ReplaceAll(tc.line, "<id>", id)
			if got := types.RemoveFirstHeld(inc); got != want {
				t.Fatalf("held line %q, want %q", got, want)
			}
			if got := r.heldResizes()["gpu"]; want == "" && len(got) != 0 || want != "" && (len(got) != 1 || "pool gpu: "+got[0] != want) {
				t.Fatalf("pool notes %q", got)
			}
			if !auditHas(trail(t, st, id), tc.action, tc.result) || strings.Count(dump(trail(t, st, id)), tc.result) != 1 {
				t.Fatalf("want %q once%s", tc.result, dump(trail(t, st, id)))
			}
		})
	}
}

// A pool whose size cannot be read keeps the hold's reason on the line,
// without the counts; they are back after the next read.
func TestUnreadPoolKeepsTheReason(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(map[bool]string{false: "first", true: "after a read"}[paused], func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			r.gate.Pause()
			if paused {
				r.sweepRemoveFirst(t.Context())
			}
			p.set(func(p *plannedPlatform) { p.sizeErr = errors.New("read failed") })
			r.sweepRemoveFirst(t.Context())
			r.sweepRemoveFirst(t.Context())
			inc := mustIncident(t, st, id)
			want := "pool gpu: replacement of n1 is waiting for remediation to be resumed (incident " + id + "); the pool's size could not be read"
			if got := types.RemoveFirstHeld(inc); got != want {
				t.Fatalf("held line %q, want %q", got, want)
			}
			if got := r.heldResizes()["gpu"]; len(got) != 1 || "pool gpu: "+got[0] != want {
				t.Fatalf("pool notes %q", got)
			}
			text := "The size of node pool gpu could not be read; node n1 was removed and the pool size has not been set back yet. Setting it back is waiting for remediation to be resumed. To restore capacity: run kubeneuronctl resume."
			if n := strings.Count(dump(trail(t, st, id)), text); n != 1 {
				t.Fatalf("held %d times, want once with %q%s", n, text, dump(trail(t, st, id)))
			}
			p.set(func(p *plannedPlatform) { p.sizeErr = nil })
			r.sweepRemoveFirst(t.Context())
			inc = mustIncident(t, st, id)
			if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 ||
				types.RemoveFirstHeld(inc) != "pool gpu: 3 of 4 nodes — replacement of n1 is waiting for remediation to be resumed (incident "+id+")" {
				t.Fatalf("resizes=%d held line %q", resizes, types.RemoveFirstHeld(inc))
			}
		})
	}
}

const otherHeldText = "Setting it back is waiting for KubeNeuron's checks to allow the replacement; the controller log names the check. " +
	"If they do not allow it within an hour of the start of the replacement, the pool is handed to an operator: the incident goes to NEEDS_HUMAN, or keeps its state if it has already ended."

func TestUnconfirmedReloadFailureWithUnreadPool(t *testing.T) {
	p, r, st, id := resizeNext(t)
	p.set(func(p *plannedPlatform) { p.sizeErr = errors.New("read failed") })
	failReloads(r, 1, true)
	r.sweepRemoveFirst(t.Context())
	inc := mustIncident(t, st, id)
	want := "pool gpu: replacement of n1 is waiting for a successful configuration reload (incident " + id + "); the pool's size could not be read"
	if got := types.RemoveFirstHeld(inc); got != want {
		t.Fatalf("held line %q, want %q", got, want)
	}
	if _, resizes := p.calls(inc.RemoveFirst.Operation); resizes != 0 || !inc.RemoveFirst.Open() {
		t.Fatalf("resizes=%d plan %+v", resizes, inc.RemoveFirst)
	}
}

type overdueResize struct {
	resizeReads
	check func(context.Context)
}

func (p overdueResize) ContinueRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	p.check(ctx)
	return p.plannedPlatform.ContinueRemoveFirst(ctx, pin, plan)
}

func TestOverdueResizeRestoredOnRetry(t *testing.T) {
	p, r, st, id := resizeNext(t)
	r.gate.Pause()
	endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
	p.set(func(p *plannedPlatform) { p.sizeErr = context.DeadlineExceeded })
	reads, checks := 0, 0
	r.platform = overdueResize{resizeReads{p, func(at string) {
		if at == "pool" {
			reads++
			if reads == 2 {
				p.set(func(p *plannedPlatform) { p.sizeErr, p.size = nil, p.before })
			}
		}
	}}, func(ctx context.Context) {
		checks++
		if removefirst.MaySend(ctx) {
			t.Error("held resize allowed to send")
		}
	}}
	r.sweepRemoveFirst(t.Context())
	got := mustIncident(t, st, id)
	_, sent := p.calls(got.RemoveFirst.Operation)
	if reads != 2 || checks != 1 || sent != 0 || got.State != types.StateExecuting || got.RemoveFirst.Outcome != types.RemoveFirstRestored ||
		len(told(r, id)) != 0 || len(waitingNotices(t, st)) != 0 || strings.Contains(dump(trail(t, st, id)), "could not confirm") {
		t.Fatalf("reads=%d checks=%d sent=%d state=%s record=%+v", reads, checks, sent, got.State, got.RemoveFirst)
	}
}

func TestOverdueResizeWithNoFinalResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"pending", nil}, {"failed read", context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			p, r, st, id := resizeNext(t)
			endedAs(t, st, id, types.StateExecuting, 2*removeFirstDeadline)
			p.set(func(p *plannedPlatform) { p.size = p.before })
			r.platform = &failingContinue{p, tc.err}
			r.sweepRemoveFirst(t.Context())
			got := mustIncident(t, st, id)
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
				!strings.Contains(got.RemoveFirst.Reason, "Pool gpu has 4 nodes, planned 4. More than an hour after the replacement was planned, "+
					"KubeNeuron still has no final result for it; the node count alone does not show that the replacement finished.") || len(told(r, id)) != 1 {
				t.Fatalf("state=%s record=%+v", got.State, got.RemoveFirst)
			}
		})
	}
}

func TestResizeHandoverUsesSavedZoneCount(t *testing.T) {
	p, c, st, id := resizeNext(t)
	inc := mustIncident(t, st, id)
	inc.RemoveFirst.State = map[string]string{"size": "3", "groups": "a,b"}
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	p.needsOperator, p.sizeErr = true, context.DeadlineExceeded
	c.platform = resizeReads{p, func(at string) {
		if at == "pool" {
			t.Error("read the pool for a count already in the plan")
		}
	}}
	c.sweepRemoveFirst(t.Context())
	if got := mustIncident(t, st, id).RemoveFirst.Reason; !strings.Contains(got, "6 nodes") {
		t.Fatalf("handover %q", got)
	}
}
