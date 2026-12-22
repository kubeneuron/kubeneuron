// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Every writer of a successor name takes it from the group. Once it
// disappears from the group, check that very machine after a restart.
func TestAddFirstSavedMachineAfterRestart(t *testing.T) {
	for _, writer := range []string{"poll", "cleanup", "leaving"} {
		for _, ending := range []string{"deleted", "abandoned"} {
			t.Run(writer+"/"+ending, func(t *testing.T) {
				f := newFakeGKE(3)
				p := testProvider(f)
				s := prepare(t, p, prepare(t, p, newOperation(), cloud.SuccessorPlanned), cloud.SuccessorRequested)
				g := f.groups[0]
				actual := g.members[3].Name
				switch writer {
				case "poll":
					s = prepare(t, p, s, cloud.SuccessorCreated)
				case "cleanup":
					var u *addfirst.SuccessorUnchecked
					if err := p.ReleaseSuccessor(t.Context(), s); !errors.As(err, &u) {
						t.Fatalf("cleanup = %v", err)
					}
					s = u.Successor
				case "leaving":
					g.members[3].Action = "ABANDONING"
					var l *addfirst.SuccessorLeaving
					if err := p.ReleaseSuccessor(t.Context(), s); !errors.As(err, &l) {
						t.Fatalf("leaving = %v", err)
					}
					s = l.Successor
				}
				b, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				var saved cloud.Successor
				if err := json.Unmarshal(b, &saved); err != nil {
					t.Fatal(err)
				}
				if writer == "leaving" {
					if saved.State[stateLeaving] != actual {
						t.Fatalf("saved state = %v", saved.State)
					}
				} else if saved.ProviderID != g.ref.instance(actual).providerID() {
					t.Fatalf("saved provider ID = %s", saved.ProviderID)
				}
				f.leave(actual)
				if ending == "deleted" {
					f.deleted = []string{actual}
				}
				f.calls = nil
				before := f.instanceReads
				err = testProvider(f).ReleaseSuccessor(t.Context(), saved)
				if ending == "deleted" && err != nil || ending == "abandoned" && (!errors.Is(err, cloud.ErrNeedsOperator) || !errors.Is(err, addfirst.ErrSuccessorRemains)) || len(f.calls) != 0 || f.instanceReads != before+1 {
					t.Fatalf("release = %v, calls %v, reads %d", err, f.calls, f.instanceReads-before)
				}
			})
		}
	}
}
