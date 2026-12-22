// SPDX-License-Identifier: Apache-2.0

package types

import "fmt"

// RemoveFirstGrowthHeld follows a refused targeted delete after a grow.
// Only observations can settle this phase. Never retry the delete.
const RemoveFirstGrowthHeld = "delete-refused"

// State keys of an open remove-first record whose size is not set back yet
// because the resize is held: what it waits for, and the pool's node count
// now and at the plan, as last read from the cloud.
const (
	RemoveFirstHeldFor     = "held_for"
	RemoveFirstHeldCurrent = "held_current"
	RemoveFirstHeldPlanned = "held_planned"
	// RemoveFirstHeldForOperator is held_for of a record handed to an
	// operator with its pool's size not set back.
	RemoveFirstHeldForOperator = "operator"
	// RemoveFirstDeleteWaitsFor is what the delete of an open record waits
	// for. The pool can be at its size, so no node count goes with it.
	RemoveFirstDeleteWaitsFor = "delete_waits_for"
)

// RemoveFirstHeldNote is the note of an open record whose delete waits for its
// pool or whose resize is held, or of one handed to an operator with its pool
// short, as the pools row shows it; "" otherwise.
func RemoveFirstHeldNote(inc *Incident) string {
	r := inc.RemoveFirst
	if r.Open() && r.Phase == RemoveFirstGrowthHeld {
		return r.Reason
	}
	if r.Open() && r.State[RemoveFirstDeleteWaitsFor] != "" {
		return fmt.Sprintf("replacement of %s is waiting for %s (incident %s)", inc.Target.Node, r.State[RemoveFirstDeleteWaitsFor], inc.ID)
	}
	if r != nil && r.Outcome == RemoveFirstNeedsOperator && inc.State == StateNeedsHuman && r.State[RemoveFirstHeldFor] == RemoveFirstHeldForOperator {
		return fmt.Sprintf("%s of %s nodes — replacement of %s needs the operator (incident %s)",
			r.State[RemoveFirstHeldCurrent], r.State[RemoveFirstHeldPlanned], inc.Target.Node, inc.ID)
	}
	if !r.Open() || r.State[RemoveFirstHeldFor] == "" || r.State[RemoveFirstHeldFor] == RemoveFirstHeldForOperator {
		return ""
	}
	if r.State[RemoveFirstHeldCurrent] == "" {
		return fmt.Sprintf("replacement of %s is waiting for %s (incident %s); the pool's size could not be read",
			inc.Target.Node, r.State[RemoveFirstHeldFor], inc.ID)
	}
	return fmt.Sprintf("%s of %s nodes — replacement of %s is waiting for %s (incident %s)",
		r.State[RemoveFirstHeldCurrent], r.State[RemoveFirstHeldPlanned], inc.Target.Node, r.State[RemoveFirstHeldFor], inc.ID)
}

// RemoveFirstHeld is the status line of the same note, with its pool.
func RemoveFirstHeld(inc *Incident) string {
	if note := RemoveFirstHeldNote(inc); note != "" {
		return "pool " + inc.RemoveFirst.Pool + ": " + note
	}
	return ""
}

// RemoveFirstUnsettledLine is the status line of a plan left for an operator
// and not settled, which refuses a new plan on its pool, also once its
// incident is closed; "" otherwise. It is printed also when RemoveFirstHeld
// shows the same plan, since only this line names the settlement command.
func RemoveFirstUnsettledLine(inc *Incident) string {
	r := inc.RemoveFirst
	if !r.HoldsPool() {
		return ""
	}
	return fmt.Sprintf("node pool %s: waits for an operator after incident %s (operation %s); a remove-first replacement in this pool is refused until %s",
		r.Pool, inc.ID, r.Operation, SettlementCommand(inc.ID))
}

// RemoveFirstNotice says whether the notice of a remove-first hand-over was
// sent when the incident had already ended, or "" when there is none.
func RemoveFirstNotice(inc *Incident) string {
	r := inc.RemoveFirst
	if r == nil || r.NoticeState == "" {
		return ""
	}
	text := SuccessorNoticeText(r.NoticeState, r.NoticeAt)
	if r.NoticeState == RemoveFirstNoticeExpired {
		text = "not sent (no notification channel accepted it in time)"
	}
	if text == "" {
		return ""
	}
	return "remove-first hand-over, " + text
}
