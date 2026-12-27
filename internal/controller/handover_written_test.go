// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// Supplying an admission step here deliberately exercises a context these
// callers do not get today. Neither can interpret a hold as a hand-over.
func TestReplacementHandoverWithheld(t *testing.T) {
	for _, path := range []string{"remove first", "add first"} {
		t.Run(path, func(t *testing.T) {
			inc := replacing(types.StateAwaitingApproval, types.SuccessorHandedOver)
			if path == "remove first" {
				inc = removingFirst(types.StateEvaluating, 1, cloud.RemoveFirstDeleting, "", machineOf("node-a", "uid-a"), "i-uid-a")
			}
			c, st, n, _ := replacedNodeFixture(t, inc)
			kube := fake.NewSimpleClientset()
			c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
			loadDigest(t, c, "enabled")
			publishDigest(t, kube, "changed")
			step := &playbook.Step{Name: "replace", Action: "platform.replace_node"}
			ctx := context.WithValue(t.Context(), stepHandoverKey{}, step)
			var err error
			if path == "remove first" {
				err = c.parkRemoveFirst(ctx, inc, "The removal is unconfirmed.")
			} else {
				err = c.planSuccessor(ctx, inc)
			}
			got := mustIncident(t, st, inc.ID)
			if !errors.Is(err, errHandoverUnsaved) || len(n.events) != 0 || len(trail(t, st, inc.ID)) != 0 || got.State.Halted() {
				t.Fatalf("state %s, notices %d, error %v", got.State, len(n.events), err)
			}
			if path == "remove first" && !got.RemoveFirst.Open() {
				t.Fatal("withheld hand-over ended the removal")
			}
			if path == "add first" && (got.Successor == nil || got.Successor.Outcome != types.SuccessorHandedOver) {
				t.Fatal("lost the saved successor")
			}
		})
	}
}

func TestHostToolingLogsOnlyWrittenHandover(t *testing.T) {
	for _, result := range []string{"written", "held", "failed"} {
		t.Run(result, func(t *testing.T) {
			book := resetPlaybook("")
			f := newResetlessFixture(t, map[string]*playbook.Playbook{book.Name: book})
			inc := f.open(t, "agent", book.Name, false)
			f.withAgentPods().set(nil, agentRefusing(78, 6, time.Now().Add(-time.Hour)))
			step := &book.Steps[2]
			ctx := withEvaluatingStep(t.Context(), inc, step)
			switch result {
			case "held":
				kube := fake.NewSimpleClientset()
				f.c.ConfigurePublishedConfig(kube.CoreV1().ConfigMaps("kube-neuron"), "kn")
				loadDigest(t, f.c, "enabled")
				publishDigest(t, kube, "changed")
			case "failed":
				f.c.store = needsHumanRefusingStore{f.st, new(atomic.Bool)}
			}
			logs := &jsonLog{}
			f.c.log = logs.logger()
			_, handled, err := f.c.holdForHostTooling(ctx, inc, step)
			want := 0
			if result == "written" {
				want = 1
			}
			lines := strings.Count(logs.String(), "handing over: the node's agent does not start for missing host tooling")
			rows := entriesOf(trail(t, f.st, inc.ID), "quarantine")
			if !handled || (err != nil) != (result == "failed") || len(rows) != want || lines != want {
				t.Fatalf("handled %v, error %v, writes %d, log lines %d", handled, err, len(rows), lines)
			}
		})
	}
}
