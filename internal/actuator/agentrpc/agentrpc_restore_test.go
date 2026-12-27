// SPDX-License-Identifier: Apache-2.0

package agentrpc

import (
	"context"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// answeredRestoreStore has the agent's answer to a restore the moment Execute
// has asked for one.
type answeredRestoreStore struct {
	store.Store
	t *testing.T
}

func (s answeredRestoreStore) EnqueueUnlessUnfinished(ctx context.Context, node string, a types.Action) (string, error) {
	id, err := s.Store.EnqueueUnlessUnfinished(ctx, node, a)
	if err != nil {
		return "", err
	}
	if err := s.CompleteAction(ctx, id, types.ActionResult{ActionID: id, OK: true, Output: "restored"}); err != nil {
		s.t.Errorf("completing %s: %v", id, err)
	}
	return id, nil
}

// A host restore that no incident owns returns the result of the one that is
// already unfinished for the node. One of an incident's step stays its own
// action.
func TestExecuteOfAHostRestoreFollowsTheUnfinishedOne(t *testing.T) {
	st := openStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	restore := func(id, incident string) types.Action {
		return types.Action{ID: id, IncidentID: incident, Type: types.ActionRestoreAcceleratorHost,
			Params: map[string]string{"host_state_key": "n1"}}
	}
	if err := st.EnqueueAction(ctx, "n1", restore("before", "")); err != nil {
		t.Fatal(err)
	}

	res, err := New(answeredRestoreStore{st, t}, 0).Execute(ctx, types.Node{Name: "n1"}, restore("new", ""))
	if err != nil {
		t.Fatal(err)
	}
	if res.ActionID != "before" || !res.OK || res.Output != "restored" {
		t.Fatalf("result = %+v, want that of the restore in flight", res)
	}

	if err := st.EnqueueAction(ctx, "n1", restore("unfinished", "")); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if _, err := New(st, 0).Execute(short, types.Node{Name: "n1"}, restore("step", "inc-1")); err == nil {
		t.Fatal("the step's restore has a result that no agent gave")
	}
	if _, err := st.GetAction(ctx, "step"); err != nil {
		t.Fatalf("the restore of an incident's step was not queued: %v", err)
	}
}
