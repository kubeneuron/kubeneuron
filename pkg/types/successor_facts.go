// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"
	"time"
)

// SuccessorFact is one labelled line about an add-first successor, as
// kubeneuronctl incidents show prints it and the panel shows it.
type SuccessorFact struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// Facts describes an add-first successor: its node, where its operation
// stands, how long two nodes have run (both are billed), why it ended and
// whether the operator was told. With a pending settlement, a reason that
// closes with the same command leaves it out, so it is shown once.
func (s *SuccessorRecord) Facts(now time.Time, settlement *CloudSettlement) []SuccessorFact {
	if s == nil {
		return nil
	}
	status := "open"
	if s.Outcome != "" {
		status = s.Outcome
	}
	line := fmt.Sprintf("%s in pool %s, phase %s, %s (operation %s)", s.Node, s.Pool, s.Phase, status, s.Operation)
	if s.Node == "" {
		// No node registered: one that ended says that none came, rather
		// than where a request it withdrew had stood.
		switch s.Outcome {
		case SuccessorCapacityDenied:
			line = fmt.Sprintf("none, the cloud refused a new node in pool %s (%s, operation %s)", s.Pool, status, s.Operation)
		case SuccessorNotCreated:
			line = fmt.Sprintf("none, the request was withdrawn before a node existed (%s, operation %s)", status, s.Operation)
		default:
			line = fmt.Sprintf("(not registered yet) in pool %s, phase %s, %s (operation %s)", s.Pool, s.Phase, status, s.Operation)
		}
	}
	facts := []SuccessorFact{{"successor", line}}
	if s.ReadyAt != nil {
		end := now
		if s.EndedAt != nil {
			end = *s.EndedAt
		}
		facts = append(facts, SuccessorFact{"overlap", fmt.Sprintf("two nodes ran for %s from %s", end.Sub(*s.ReadyAt).Round(time.Second), s.ReadyAt.UTC().Format(time.RFC3339))})
	}
	if s.Reason != "" {
		facts = append(facts, SuccessorFact{"why", settlement.WithoutCommand(s.Reason)})
	}
	if size := s.PoolSize.text(); size != "" {
		facts = append(facts, SuccessorFact{"pool size", size})
	}
	if notice := SuccessorNoticeText(s.NoticeState, s.NoticeAt); notice != "" {
		facts = append(facts, SuccessorFact{"notice", notice})
	}
	return facts
}

// text says where the write of the pool's size to the cloud's record stands,
// or "" when none was needed.
func (p *PoolSizeRecord) text() string {
	switch {
	case p.Open() && p.State == PoolSizePending && p.Refusals == 0:
		// No write was sent, and the check may find that none is needed.
		return "to be checked with GKE, and recorded there if needed"
	case p.Open():
		return "being recorded with GKE"
	case p == nil:
		return ""
	case p.State == PoolSizeSet:
		return "recorded with GKE: " + p.Size
	case p.State == PoolSizeAutoscaled:
		return "not recorded: the pool is under the cluster autoscaler, which owns its size"
	case p.State == PoolSizeNotSet && p.Unconfirmed:
		return "could not be confirmed with GKE: " + p.Reason
	case p.State == PoolSizeNotSet:
		return "not recorded with GKE: " + p.Reason
	}
	return ""
}

// SuccessorNoticeText says whether the operator was told about a kept
// successor, or "" when no notice applies.
func SuccessorNoticeText(state string, at *time.Time) string {
	switch state {
	case SuccessorNoticePending:
		return "pending"
	case SuccessorNoticeSent:
		when := ""
		if at != nil {
			when = at.UTC().Format(time.RFC3339)
		}
		return "sent " + when
	case SuccessorNoticeSkipped:
		return "not sent (no notification channel)"
	case SuccessorNoticeDropped:
		return "not sent (the operation was settled first)"
	}
	return ""
}

// WithoutCommand drops a reason's closing "Then run <command>" when the
// command is exactly this settlement's, which is shown after it. Any other
// reason is returned as the controller recorded it.
func (c *CloudSettlement) WithoutCommand(reason string) string {
	if c == nil {
		return reason
	}
	if rest, ok := strings.CutSuffix(reason, " Then run "+c.Command); ok {
		return rest
	}
	if rest, ok := strings.CutSuffix(reason, ", then run "+c.Command); ok {
		return rest + "."
	}
	return reason
}
