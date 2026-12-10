// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/shell"
)

// CloudSettlement is what an operator reads before recording the outcome of
// a cloud operation KubeNeuron could not confirm: why the node's repair is
// blocked, what to check with the provider, and the command that records it.
type CloudSettlement struct {
	Blocked string `json:"blocked"`
	Check   string `json:"check"`
	Command string `json:"command"`
}

// SettlementCommand is the command that records an operator's account of an
// incident's cloud operation, with the ID quoted for a shell when it needs it.
func SettlementCommand(id string) string {
	return fmt.Sprintf(`kubeneuronctl resolve %s --cloud-operation-settled --reason "<what you found>"`, shell.Quote(id))
}

// PendingCloudSettlement returns the settlement an operator still owes for a
// halted incident, or nil when there is none. The controller accepts the
// settlement for any halted incident whose operation has no recorded outcome.
func (inc *Incident) PendingCloudSettlement() *CloudSettlement {
	if inc == nil || !inc.State.Halted() {
		return nil
	}
	var kind, operation, pool string
	var started time.Time
	switch {
	case inc.Successor != nil && (inc.Successor.Open() || inc.Successor.Outcome == SuccessorHandedOver):
		s := inc.Successor
		kind, operation, pool, started = "replace", s.Operation, s.Pool, s.RequestedAt
	case inc.RemoveFirst != nil && (inc.RemoveFirst.Open() || inc.RemoveFirst.Outcome == RemoveFirstNeedsOperator):
		r := inc.RemoveFirst
		kind, operation, pool, started = "remove-first", r.Operation, r.Pool, r.PlannedAt
	default:
		return nil
	}
	detail := ""
	if !started.IsZero() {
		detail = " started at " + started.UTC().Format(time.RFC3339)
	}
	var identifiers []string
	if operation != "" {
		identifiers = append(identifiers, "operation "+operation)
	}
	if pool != "" {
		identifiers = append(identifiers, "pool "+pool)
	}
	if len(identifiers) > 0 {
		detail += " (" + strings.Join(identifiers, ", ") + ")"
	}
	provider := "your cloud provider"
	if inc.CloudIdentity != nil {
		switch {
		case strings.HasPrefix(inc.CloudIdentity.ProviderID, "aws://"):
			provider = "AWS"
		case strings.HasPrefix(inc.CloudIdentity.ProviderID, "gce://"):
			provider = "Google Cloud"
		case strings.HasPrefix(inc.CloudIdentity.ProviderID, "azure://"):
			provider = "Azure"
		}
	}
	where := "the pool"
	if pool != "" {
		where = "pool " + pool
	}
	return &CloudSettlement{
		Blocked: fmt.Sprintf("Repair of node %s is still blocked: the cloud %s operation%s has no confirmed outcome.", inc.Target.Node, kind, detail),
		Check:   fmt.Sprintf("Check in %s which machines are in %s, its size and its tags. Once you have verified that the operation completed or was canceled, run:", provider, where),
		Command: SettlementCommand(inc.ID),
	}
}

// CloudSettlementHint explains why a resolved owner still holds its node.
func (inc *Incident) CloudSettlementHint() string {
	if inc == nil || inc.State != StateResolved {
		return ""
	}
	return inc.PendingCloudSettlement().hint()
}

// hint is the settlement as the lines a person reads, or "" for none.
func (s *CloudSettlement) hint() string {
	if s == nil {
		return ""
	}
	return s.Blocked + "\n" + s.Check + "\n  " + s.Command
}

// RepairWaitHint says what ends a wait for the incident it names, from that
// incident as it is now: the settlement of a cloud operation that keeps the
// node, which also closes an incident with a person, or else closing an
// incident with a person. source is the wait's recovery_availability source.
// A reset or reboot that incident left with an unknown outcome can keep a
// repair step held after it is closed, so a repair-step wait names no
// command that only closes the incident.
func (inc *Incident) RepairWaitHint(source string) string {
	if inc == nil {
		return ""
	}
	settlement := inc.PendingCloudSettlement().hint()
	if inc.State.Terminal() {
		return settlement
	}
	if inc.State != StateNeedsHuman {
		return ""
	}
	id := shell.Quote(inc.ID)
	if source == "node-repair" {
		if settlement != "" {
			return fmt.Sprintf("Incident %s waits for a person (NEEDS_HUMAN) and keeps the repair of this node.\n%s\nThis also closes incident %s.", inc.ID, settlement, inc.ID)
		}
		return fmt.Sprintf("Incident %s waits for a person (NEEDS_HUMAN) and keeps the repair of this node. This wait ends when %s is closed, for example with kubeneuronctl resolve %s.", inc.ID, inc.ID, id)
	}
	if settlement != "" {
		return fmt.Sprintf("Incident %s waits for a person (NEEDS_HUMAN) and holds this repair step.\n%s\nThis also closes incident %s.", inc.ID, settlement, inc.ID)
	}
	return fmt.Sprintf("Incident %s waits for a person (NEEDS_HUMAN) and holds this repair step. See kubeneuronctl incidents show %s.", inc.ID, id)
}
