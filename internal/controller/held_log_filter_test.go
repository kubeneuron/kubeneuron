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

const heldLogDiagnostic = "read failed Bearer PRIVATE https://PRIVATE.invalid/hook"

func requireHeldLog(t *testing.T, logs *jsonLog, msg, id, step string) {
	t.Helper()
	const want = "read failed [redacted] [redacted]"
	requireLoggedCause(t, logs, msg, id, want)
	logs.requireStepCause(t, id, step, want)
	if strings.Contains(logs.String(), "PRIVATE") {
		t.Fatal("held step logged a credential or endpoint")
	}
}

type heldReadFailure struct{ store.Store }

func (heldReadFailure) GetAction(context.Context, string) (*types.QueuedAction, error) {
	return nil, errors.New(heldLogDiagnostic)
}

func (heldReadFailure) GetNode(context.Context, string) (*types.Node, error) {
	return nil, errors.New(heldLogDiagnostic)
}

func TestHeldLogFiltersStoreReads(t *testing.T) {
	c, st, _ := autoFixture(t, recoverymode.Automatic, autoSettings(), 4)
	book := cordonDrainThen("cloud-recycle", "platform.recycle_node", "")
	c.SetEngine(ladderEngine(t, recoverymode.Automatic, recoverymode.RemoveFirst, true, book))
	id := openOn(t, c, "n1")
	inc := mustIncident(t, st, id)
	inc.State = types.StateEvaluating
	c.store = heldReadFailure{st}
	t.Run("pause", func(t *testing.T) {
		logs := &jsonLog{}
		c.log = logs.logger()
		if held, unreadable := c.pauseHold(t.Context(), inc); !held || !unreadable {
			t.Fatal("unreadable pause did not hold")
		}
		requireHeldLog(t, logs, "cannot read the node's pause state; holding the incident", id, "cordon")
	})
	t.Run("rung", func(t *testing.T) {
		logs := &jsonLog{}
		c.log = logs.logger()
		if err := c.skipRecycle(t.Context(), inc, &book.Steps[0], "recycle unavailable"); err != nil {
			t.Fatal(err)
		}
		requireHeldLog(t, logs, "cannot tell whether the rung started; holding the recycle skip", id, "cordon")
	})
}

func TestHeldLogFiltersPoolReads(t *testing.T) {
	t.Run("size", func(t *testing.T) {
		p := newPlannedPlatform()
		p.sizeErr = errors.New(heldLogDiagnostic)
		c, st := plannedFixture(t, p)
		id := openOn(t, c, "n1")
		inc := mustIncident(t, st, id)
		inc.RemoveFirst = &types.RemoveFirstRecord{}
		logs := &jsonLog{}
		c.log = logs.logger()
		if _, ok := c.observePoolSize(t.Context(), inc); ok {
			t.Fatal("read succeeded with an unavailable pool")
		}
		requireHeldLog(t, logs, "reading the size of a pool with a held resize failed", id, "replace")
	})
	t.Run("grow", func(t *testing.T) {
		p := &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{{}},
			readErr: errors.New(heldLogDiagnostic)}
		c, _, id := growing(t, p, 0)
		logs := &jsonLog{}
		c.log = logs.logger()
		c.sweepRemoveFirst(t.Context())
		requireHeldLog(t, logs, "checking recorded grow failed", id, "replace")
	})
	t.Run("delete", func(t *testing.T) {
		p := &growPlatform{plannedPlatform: newPlannedPlatform(),
			reads:       []removefirst.GrowObservation{{State: removefirst.GrowApplied, Size: 3}},
			deleteState: removefirst.Deleted, settleErr: errors.New(heldLogDiagnostic)}
		c, _, id := growing(t, p, 0)
		c.sweepRemoveFirst(t.Context()) // recorded grow advances to deletion
		logs := &jsonLog{}
		c.log = logs.logger()
		c.sweepRemoveFirst(t.Context())
		requireHeldLog(t, logs, "checking recorded delete failed; the delete is not sent", id, "replace")
	})
}

// Once the deadline passes the sweep hands off the plan instead of returning
// the provider error to its caller. Keep that error in the log alone.
func TestHeldLogFiltersOverdueHandover(t *testing.T) {
	for _, phase := range []string{"grow", "delete", "settle", "no error"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			p := &growPlatform{plannedPlatform: newPlannedPlatform(),
				reads:       []removefirst.GrowObservation{{State: removefirst.GrowUnknown}},
				deleteState: removefirst.Deleted}
			c, st, id := growing(t, p, removeFirstDeadline+time.Second)
			if phase == "delete" || phase == "settle" {
				inc := mustIncident(t, st, id)
				if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, testGrow.Pool, testGrow.Machine, ""); err != nil {
					t.Fatal(err)
				}
			}
			cause := errors.New(heldLogDiagnostic)
			switch phase {
			case "grow":
				p.readErr = cause
			case "delete":
				c.platform = &readbackPlatform{plannedPlatform: p.plannedPlatform, readErr: cause}
			case "settle":
				p.settleErr = cause
			}
			logs := &jsonLog{}
			c.log = logs.logger()
			c.sweepRemoveFirst(ctx)
			got := mustIncident(t, st, id)
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
				!strings.Contains(got.RemoveFirst.Reason, "more than an hour ago") || strings.Contains(got.RemoveFirst.Reason, "read failed") {
				t.Fatalf("unexpected handover: state=%s record=%+v", got.State, got.RemoveFirst)
			}
			requireHandoverLog(t, logs, id, phase != "no error")
		})
	}
}

func TestHeldLogFiltersEarlyHandover(t *testing.T) {
	for _, phase := range []string{"refused grow", "settle with cause", "settle marker"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			p := &growPlatform{plannedPlatform: newPlannedPlatform(), reads: []removefirst.GrowObservation{{}},
				readErr: errors.New(heldLogDiagnostic), deleteState: removefirst.Deleted, settleErr: cloud.ErrNeedsOperator,
				settle: removefirst.SettleResult{Size: 3, Before: 2, Extra: true}}
			c, st, id := growing(t, p, 0)
			inc := mustIncident(t, st, id)
			logs := &jsonLog{}
			c.log = logs.logger()
			if phase == "refused grow" {
				if err := c.settleRefusedGrow(ctx, inc); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := c.claimDeleteIntent(ctx, inc, *inc.CloudIdentity, testGrow.Pool, testGrow.Machine, ""); err != nil {
					t.Fatal(err)
				}
				if phase == "settle with cause" {
					p.settleErr = errors.Join(cloud.ErrNeedsOperator, diagnosticHold(heldLogDiagnostic))
				}
				c.sweepRemoveFirst(ctx)
			}
			got := mustIncident(t, st, id)
			if got.State != types.StateNeedsHuman || got.RemoveFirst.Outcome != types.RemoveFirstNeedsOperator ||
				strings.Contains(got.RemoveFirst.Reason, "read failed") {
				t.Fatalf("unexpected handover: state=%s record=%+v", got.State, got.RemoveFirst)
			}
			requireHandoverLog(t, logs, id, phase != "settle marker")
		})
	}
}

func requireHandoverLog(t *testing.T, logs *jsonLog, id string, wantCause bool) {
	t.Helper()
	const msg = "remove-first plan needs an operator"
	if !wantCause {
		if len(logs.errs(t, msg)) != 0 {
			t.Fatalf("logged a provider failure without a cause: %s", logs)
		}
		return
	}
	requireHeldLog(t, logs, msg, id, "replace")
	if strings.Count(logs.String(), "read failed") != 1 {
		t.Fatalf("logged the same failure twice: %s", logs)
	}
}
