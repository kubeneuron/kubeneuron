// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"slices"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Restore the grown membership between the adapter observation and the
// provider's last read. Closing the operation must never issue a delete.
type changedAfterObservation struct {
	*Provider
	change func()
}

func (p *changedAfterObservation) ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error) {
	obs, err := p.Provider.ObserveSuccessorReplacement(ctx, s)
	if obs == addfirst.Settled {
		p.change()
	}
	return obs, err
}

func TestAKSFinishOnly(t *testing.T) {
	inModes(t, func(t *testing.T, newFake func(int) *fakeAKS) {
		for _, state := range []string{"settled", "already-cleared", "grown-again"} {
			t.Run(state, func(t *testing.T) {
				f := newFake(3)
				p := testProvider(f)
				s := prepare(t, p, newOperation(), cloud.SuccessorCreated)
				grown := slices.Clone(f.machines)
				f.machines = slices.Delete(f.machines, 1, 2)
				f.count = 3
				f.calls = nil
				observed := false
				adapter := new(kubernetes.Platform)
				adapter.SetInstanceRecycler(&changedAfterObservation{Provider: p, change: func() {
					observed = true
					switch state {
					case "already-cleared":
						delete(f.tags, successorTag)
					case "grown-again":
						f.machines = grown
						f.count = 4
					}
				}})
				removed, err := adapter.FinishSuccessorReplacement(t.Context(), s)
				if !observed {
					t.Fatal("did not observe a settled replacement")
				}
				writes := 0
				if state == "settled" {
					writes = 1
				}
				if removed != (writes == 1) {
					t.Fatalf("removed=%v, expected %d writes", removed, writes)
				}
				if (err != nil) != (state == "grown-again") || len(f.calls) != writes || len(f.machines) != int(f.count) || (state == "grown-again" && len(f.machines) != 4) {
					t.Fatalf("finish: err=%v, calls=%v, count=%d, members=%d", err, f.calls, f.count, len(f.machines))
				}
			})
		}
	})
}
