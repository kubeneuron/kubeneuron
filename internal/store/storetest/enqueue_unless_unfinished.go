// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const hostRestore = types.ActionRestoreAcceleratorHost

// queuedActionIDs returns the IDs of the node's queue rows, sorted.
func queuedActionIDs(t *testing.T, c *sqlcore.Core, node string) []string {
	t.Helper()
	rows, err := c.SQL.QueryContext(context.Background(),
		fmt.Sprintf(`SELECT id FROM actions WHERE node='%s' ORDER BY id`, node))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// EnqueueUnlessUnfinished checks which action counts for a node: the one in
// flight, waiting or taken, the oldest of several; a new one once that one
// has finished in any of the three ways. open returns an empty store.
func EnqueueUnlessUnfinished(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	ctx := context.Background()
	queue := func(t *testing.T, c *sqlcore.Core, id string) string {
		t.Helper()
		got, err := c.EnqueueUnlessUnfinished(ctx, "n1", types.Action{ID: id, Type: hostRestore,
			Params: map[string]string{"by": id}, Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	enqueue := func(t *testing.T, c *sqlcore.Core, node string, a types.Action) {
		t.Helper()
		a.Timeout = time.Minute
		if err := c.EnqueueAction(ctx, node, a); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // the order is by the time of creation
	}
	expect := func(t *testing.T, c *sqlcore.Core, want ...string) {
		t.Helper()
		if got := queuedActionIDs(t, c, "n1"); !slices.Equal(got, want) {
			t.Fatalf("the queue holds %v, want %v", got, want)
		}
	}

	t.Run("in flight", func(t *testing.T) {
		c := open(t)
		if got := queue(t, c, "first"); got != "first" {
			t.Fatalf("queued %s on an empty queue, want first", got)
		}
		if got := queue(t, c, "second"); got != "first" {
			t.Fatalf("beside a waiting action %s counts, want first", got)
		}
		claimed, err := c.ClaimNextAction(ctx, "n1", "boot-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if claimed.Action.ID != "first" || claimed.Action.Params["by"] != "first" {
			t.Fatalf("the agent gets %s with %v, want first as it was queued", claimed.Action.ID, claimed.Action.Params)
		}
		if got := queue(t, c, "third"); got != "first" {
			t.Fatalf("beside an action the agent holds %s counts, want first", got)
		}
		expect(t, c, "first")
		if err := c.CompleteClaimedAction(ctx, "first", claimed.LeaseToken, "boot-1",
			types.ActionResult{ActionID: "first", Error: "failed"}); err != nil {
			t.Fatal(err)
		}
		if got := queue(t, c, "fourth"); got != "fourth" {
			t.Fatalf("after the action failed %s counts, want fourth", got)
		}
		expect(t, c, "fourth")
		if row, err := c.GetAction(ctx, "fourth"); err != nil || row.Terminal() || row.Result != nil {
			t.Fatalf("the new action is %+v, %v, want one that waits", row, err)
		}
	})

	t.Run("oldest of several", func(t *testing.T) {
		c := open(t)
		enqueue(t, c, "n1", types.Action{ID: "z-older", Type: hostRestore})
		enqueue(t, c, "n1", types.Action{ID: "a-younger", Type: hostRestore})
		if got := queue(t, c, "new"); got != "z-older" {
			t.Fatalf("%s counts, want z-older", got)
		}
		if err := c.CompleteAction(ctx, "z-older", types.ActionResult{ActionID: "z-older", OK: true}); err != nil {
			t.Fatal(err)
		}
		if got := queue(t, c, "new"); got != "a-younger" {
			t.Fatalf("%s counts, want a-younger", got)
		}
		expect(t, c, "a-younger")
	})

	// Another node's action, another type and an incident's step are not
	// asked, and their finished rows stay.
	t.Run("others", func(t *testing.T) {
		c := open(t)
		others := []struct {
			node string
			a    types.Action
		}{
			{"n1", types.Action{ID: "of-an-incident", Type: hostRestore, IncidentID: "inc-1"}},
			{"n1", types.Action{ID: "of-another-type", Type: types.ActionQuiesceAcceleratorHost}},
			{"n2", types.Action{ID: "of-another-node", Type: hostRestore}},
		}
		for _, o := range others {
			enqueue(t, c, o.node, o.a)
		}
		if got := queue(t, c, "first"); got != "first" {
			t.Fatalf("%s counts, want first", got)
		}
		for _, o := range others {
			if err := c.CompleteAction(ctx, o.a.ID, types.ActionResult{ActionID: o.a.ID, OK: true}); err != nil {
				t.Fatal(err)
			}
		}
		if got := queue(t, c, "second"); got != "first" {
			t.Fatalf("%s counts, want first", got)
		}
		expect(t, c, "first", "of-an-incident", "of-another-type")
		if _, err := c.GetAction(ctx, "of-another-node"); err != nil {
			t.Fatalf("the other node's finished action: %v", err)
		}
		if _, err := c.EnqueueUnlessUnfinished(ctx, "n1",
			types.Action{ID: "step", Type: hostRestore, IncidentID: "inc-1"}); err == nil {
			t.Fatal("an incident's step was accepted")
		}
	})

	// The states are set directly: none depends on how a row gets there.
	for _, state := range []string{"done", "dead", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			c := open(t)
			enqueue(t, c, "n1", types.Action{ID: "finished", Type: hostRestore})
			if _, err := c.SQL.ExecContext(ctx,
				fmt.Sprintf(`UPDATE actions SET state='%s' WHERE id='finished'`, state)); err != nil {
				t.Fatal(err)
			}
			if got := queue(t, c, "new"); got != "new" {
				t.Fatalf("beside a finished action %s counts, want new", got)
			}
			expect(t, c, "new")
		})
	}

	// The way to 'dead': the agent takes the action again and again and never
	// answers.
	t.Run("claims used up", func(t *testing.T) {
		c := open(t)
		queue(t, c, "never-answered")
		for range sqlcore.MaxActionAttempts {
			if _, err := c.ClaimNextAction(ctx, "n1", "boot-1", time.Minute); err != nil {
				t.Fatal(err)
			}
			if got := queue(t, c, "beside"); got != "never-answered" {
				t.Fatalf("%s counts, want never-answered", got)
			}
			if _, err := c.SQL.ExecContext(ctx, `UPDATE actions SET lease_expires_at_ns=1`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.ClaimNextAction(ctx, "n1", "boot-1", time.Minute); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("claim after the last allowed one: %v, want none", err)
		}
		if got := queue(t, c, "new"); got != "new" {
			t.Fatalf("%s counts, want new", got)
		}
		claimed, err := c.ClaimNextAction(ctx, "n1", "boot-2", time.Minute)
		if err != nil || claimed.Action.ID != "new" {
			t.Fatalf("the agent gets %+v, %v, want new", claimed, err)
		}
	})
}

// EnqueueUnlessUnfinishedTogether checks that of several callers at the same
// moment, as two controllers that overlap, one queues its action and all get
// the ID of that one, also when a finished one is in the queue.
func EnqueueUnlessUnfinishedTogether(t *testing.T, open func(t *testing.T) *sqlcore.Core) {
	c := open(t)
	ctx := context.Background()
	const callers = 8
	for round := range 25 {
		node := fmt.Sprintf("node-%d", round)
		if round%2 == 1 {
			id := node + "-finished"
			if err := c.EnqueueAction(ctx, node, types.Action{ID: id, Type: hostRestore, Timeout: time.Minute}); err != nil {
				t.Fatal(err)
			}
			if err := c.CompleteAction(ctx, id, types.ActionResult{ActionID: id}); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var ids [callers]string
		var errs [callers]error
		for i := range callers {
			wg.Go(func() {
				<-start
				ids[i], errs[i] = c.EnqueueUnlessUnfinished(ctx, node, types.Action{
					ID: fmt.Sprintf("%s-by-%d", node, i), Type: hostRestore, Timeout: time.Minute,
				})
			})
		}
		close(start)
		wg.Wait()
		if err := errors.Join(errs[:]...); err != nil {
			t.Fatal(err)
		}
		queued := queuedActionIDs(t, c, node)
		if len(queued) != 1 {
			t.Fatalf("%d callers left %v in the queue, want one action", callers, queued)
		}
		for i, id := range ids {
			if id != queued[0] {
				t.Fatalf("caller %d got %s, the queue holds %s", i, id, queued[0])
			}
		}
	}
}
