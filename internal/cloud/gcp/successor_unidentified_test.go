// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// A resize followed by abandonment can look just like a deletion. If the
// name was never seen, a restart must not turn either into a confirmed cleanup.
func TestAddFirstUnidentifiedMachine(t *testing.T) {
	for _, reply := range []string{"received", "lost"} {
		for _, history := range []string{"listed", "expired", "missing start"} {
			for _, gone := range []string{"abandoned", "deleted"} {
				t.Run(reply+"/"+history+"/"+gone, func(t *testing.T) {
					f := newFakeGKE(3)
					p := testProvider(f)
					s := prepare(t, p, newOperation(), cloud.SuccessorPlanned)
					s.RequestedAt = f.now
					if reply == "lost" {
						f.LoseNextAnswer()
						if _, err := p.PrepareSuccessor(t.Context(), s); err == nil {
							t.Fatal("expected lost reply")
						}
					} else {
						s = prepare(t, p, s, cloud.SuccessorRequested)
					}
					if len(f.groups[0].members) != 4 {
						t.Fatal("growth did not run")
					}
					added := f.groups[0].members[3].Name
					f.leave(added)
					if gone == "deleted" {
						f.deleted = []string{added}
					}
					if history == "missing start" {
						for i := range f.ops {
							f.ops[i].Start = time.Time{}
						}
					}
					if history == "expired" {
						f.ops = nil
					}
					f.calls = nil
					before := f.instanceReads
					for range 2 {
						err := testProvider(f).ReleaseSuccessor(t.Context(), s)
						if !errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrSuccessorUnidentified) || len(f.calls) != 0 || f.instanceReads != before {
							t.Fatalf("release %v, writes %q, machine reads %d", err, f.calls, f.instanceReads-before)
						}
					}
				})
			}
		}
	}
}
