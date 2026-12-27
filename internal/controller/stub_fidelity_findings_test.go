// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AKS: the controller restarts while the delete runs, after the old Node is
// gone. The delete goes on in the cloud and the successor serves. The
// restarted controller ends the replacement it started: the provider answers
// the delete it made before the restart as done.
func TestStubFidelityAddFirstRestartAfterTheNodeIsGone(t *testing.T) {
	h := newHonestCloud(nodeGoneBeforeAnswer)
	h.hang = true
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return h.deleteMade() })
	h.setHang(false)
	c = restartWith(t, c, st, h)
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved || !auditHas(entries, "recover", "controller restarted mid-step") {
		t.Fatalf("state = %s, want RESOLVED after the restart%s", inc.State, dump(entries))
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 {
		t.Fatalf("replaced=%d released=%d, want the one delete and the successor kept", replaced, released)
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v", s)
	}
}

// EKS: the controller restarts after the delete was made, and the old
// instance is still a member of its group, Terminating, while its Node
// lingers. The provider sends no second terminate in that window. The
// restarted controller ends the replacement once the instance has left its
// group, and hands nothing over to a person.
func TestStubFidelityAddFirstRestartWhileTheOldInstanceTerminates(t *testing.T) {
	h := newHonestCloud(nodeLingers)
	h.hang = true
	h.leaving = 2
	c, st := honestFixture(t, h)
	registerSuccessorAgent(t, st, 8)
	id := openOn(t, c, "n1")
	crashWhen(t, c, st, id, func(*types.Incident) bool { return h.deleteMade() })
	h.setHang(false)
	c = restartWith(t, c, st, h)
	passes(c, 3) // two that see it leaving, one that does not
	inc, entries := reconcileUntil(t, c, st, id, endedOrHeld)
	if inc.State != types.StateResolved {
		t.Fatalf("state = %s, want RESOLVED once the old instance left its group%s", inc.State, dump(entries))
	}
	if _, released, replaced, _, _ := h.counts(); replaced != 1 || released != 0 {
		t.Fatalf("replaced=%d released=%d, want the one delete and the successor kept", replaced, released)
	}
	if s := inc.Successor; s == nil || s.Outcome != types.SuccessorReplaced {
		t.Fatalf("successor = %+v, want Replaced", s)
	}
}
