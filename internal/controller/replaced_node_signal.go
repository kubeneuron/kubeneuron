// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A node whose machine an incident has removed goes on reporting for minutes:
// its agent stops answering and its devices go, and the cloud deletes the
// Node object only later. What it reports then is the removal, not a new
// fault, so the signal is recorded on the incident that removed the machine
// instead of opening an incident of its own. The incident's own fault,
// reported again from there, is not that fault coming back on the node that
// took the machine's place either: it is recorded the same way and does not
// fail the verification. An alert rule that looks back over a window goes on
// reporting the machine after its Node is deleted; while no Node of the name
// exists, that is recorded the same way. For replacedNodeSignalWindow after
// that incident went to a person or ended, a signal is recorded on it only
// while no Node of the name exists or the Node is still the removed machine's
// and out of service: a Ready one may be a machine the cloud did not stop,
// and what it reports is its own.
//
// The removal starts when the delete is about to be sent, not when the cloud
// confirms it: the node goes on reporting its going from the moment the
// cloud starts the delete. While automation works on the incident, a signal
// of the machine it is removing is recorded the same way, marked as sent
// before the cloud confirmed the delete. That machine may still be in
// service, so the first report of each class and device also goes to the
// operator without waiting for the cloud. If the cloud refuses the delete or
// the step goes to a person, the machine may still be in service: its
// signals open incidents again, and the hand-over names the classes it
// recorded in the meantime. An interruption handled by a linked incident
// is recorded with that incident's ID and left out of the hand-over.
const replacedNodeSignalAction = "replaced-node-signal"

// replacedNodeSignalWindow is how long after an incident that removed a
// machine went to a person or ended the signals of its node may still be the
// machine's. Alert rules that look back over a window go on firing for the
// machine once it is gone: the longest window of the rules KubeNeuron ships
// is the hour of GpuPcieReplayHigh, and as long again leaves room for a
// rule's evaluation, the alert's grouping and its delivery.
const replacedNodeSignalWindow = 2 * time.Hour

// replacingStates are the states of an incident automation is still working
// on. In them, an incident that removed a machine takes the signals of its
// node while the Node is still the machine's, Ready or not.
var replacingStates = []types.IncidentState{
	types.StateOpen, types.StateObserving, types.StateEvaluating,
	types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
}

// removedMachine is the machine inc's replacement has removed, or nil while
// it has removed none: until then the node is in service and what it reports
// may be a fault of its own. An add-first successor is recorded as replaced
// once the cloud accepted the delete of the pinned instance; a targeted
// remove-first delete is confirmed; a GKE plan resizes the pool, and sets it
// back, only once the instance is gone.
func removedMachine(inc *types.Incident) *cloud.NodeIdentity {
	if s := inc.Successor; s != nil && s.Outcome == types.SuccessorReplaced {
		return inc.CloudIdentity
	}
	r := inc.RemoveFirst
	switch {
	case r == nil:
		return nil
	case r.Version == 1 && r.Outcome == types.RemoveFirstDeleteConfirmed:
		return r.DeleteTarget
	case r.Version == 0 && (r.Outcome == types.RemoveFirstRestored ||
		r.Open() && (r.Phase == cloud.RemoveFirstResizing || r.Phase == cloud.RemoveFirstDone)):
		if pin := inc.CloudIdentity; pin != nil && pin.InstanceID == r.Instance {
			return pin
		}
	}
	return nil
}

// removingMachine is the machine whose delete inc recorded and the cloud has
// not confirmed yet, or nil. The record is written before the delete is sent,
// and the step waits for the cloud's report from there; in that time the
// machine is already on its way out, and its node reports the removal much
// as it does after it. A delete the cloud refused, or one left for a person,
// ends the record, and the node is in service again.
func removingMachine(inc *types.Incident) *cloud.NodeIdentity {
	r := inc.RemoveFirst
	if !r.Open() || r.Phase != cloud.RemoveFirstDeleting {
		return nil
	}
	switch r.Version {
	case 0:
		if pin := inc.CloudIdentity; pin != nil && pin.InstanceID == r.Instance {
			return pin
		}
	case 1:
		return r.DeleteTarget
	}
	return nil
}

// signalMachine is the machine whose signals inc takes while it is still
// worked on: the one it removed, or else the one it is removing.
func signalMachine(inc *types.Incident) *cloud.NodeIdentity {
	if removed := removedMachine(inc); removed != nil {
		return removed
	}
	return removingMachine(inc)
}

// removedMachineDecides reports whether sig's Node decides how inc takes sig:
// inc, still worked on, has removed a machine or is removing one, and sig was
// not raised by a person.
func removedMachineDecides(inc *types.Incident, sig types.Signal) bool {
	return sig.Source != types.SourceManual && slices.Contains(replacingStates, inc.State) && signalMachine(inc) != nil
}

// fromRemovedMachine reports whether inc, still worked on, removed or is
// removing the machine that sent sig: node, read for sig before the
// transaction, is still that machine's Node, or no Node of its name exists
// any more. A signal a person raised, or one for a node that could not be
// read, never is.
func fromRemovedMachine(inc *types.Incident, sig types.Signal, node signalNode) bool {
	if !removedMachineDecides(inc, sig) {
		return false
	}
	removed := signalMachine(inc)
	if node.deleted {
		return removed.Node == sig.Target.Node
	}
	return node.identity != nil && node.identity.NodeUID != "" &&
		removed.Node == node.identity.Node && removed.NodeUID == node.identity.NodeUID
}

// fromMachineRemovedBefore reports whether inc, which went to a person or
// ended within replacedNodeSignalWindow of now, removed the machine that sent
// sig: no Node of its name exists any more, or node is still that machine's
// Node and out of service. A signal a person raised never is, and neither is
// one of a machine whose delete the cloud did not confirm: when the step
// that sent it gave up, the cloud may still have had it in service.
func fromMachineRemovedBefore(inc *types.Incident, sig types.Signal, node signalNode, now time.Time) bool {
	if sig.Source == types.SourceManual || inc.State != types.StateNeedsHuman && !inc.State.Terminal() ||
		now.Sub(stoppedAt(inc)) > replacedNodeSignalWindow {
		return false
	}
	removed := removedMachine(inc)
	if removed == nil {
		return false
	}
	if node.deleted {
		return removed.Node == sig.Target.Node
	}
	return node.outOfService && node.identity != nil && node.identity.NodeUID != "" &&
		removed.Node == node.identity.Node && removed.NodeUID == node.identity.NodeUID
}

// stoppedAt is when automation stopped working on inc, which waits for a
// person or ended, as the incident list filters it: its resolution, or the
// transition to the state it is in.
func stoppedAt(inc *types.Incident) time.Time {
	if inc.ResolvedAt != nil {
		return *inc.ResolvedAt
	}
	return firstSetTime(inc.StateChangedAt, inc.UpdatedAt)
}

// replacingIncidentTx is the incident that removed the machine behind sig's
// node, for a signal that names no incident of its own: one still worked on,
// or else the latest one that went to a person or ended within
// replacedNodeSignalWindow.
func replacingIncidentTx(ctx context.Context, tx store.Tx, sig types.Signal, node signalNode) (*types.Incident, error) {
	if sig.Source == types.SourceManual || !node.deleted && (node.identity == nil || node.identity.NodeUID == "") {
		return nil, nil
	}
	now := time.Now()
	recent, err := tx.ListIncidents(ctx, store.IncidentFilter{Node: sig.Target.Node, ActiveSince: now.Add(-replacedNodeSignalWindow)})
	if err != nil {
		return nil, err
	}
	for _, inc := range recent {
		if fromRemovedMachine(inc, sig, node) {
			return inc, nil
		}
	}
	for _, inc := range recent {
		if fromMachineRemovedBefore(inc, sig, node, now) {
			return inc, nil
		}
	}
	return nil, nil
}

// RemovedMachineOf reports whether an incident of node removed its machine
// and still takes the signals reported for it: one still worked on, also
// while the cloud has not confirmed the delete, or one that went to a person
// or ended within replacedNodeSignalWindow. The webhook asks it for a node
// Kubernetes deleted, whose alerts it drops otherwise; ingest then records
// the alert on that incident.
func (c *Controller) RemovedMachineOf(ctx context.Context, node string) (bool, error) {
	now := time.Now()
	recent, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: node, ActiveSince: now.Add(-replacedNodeSignalWindow)})
	if err != nil {
		return false, err
	}
	for _, inc := range recent {
		if slices.Contains(replacingStates, inc.State) && signalMachine(inc) != nil ||
			removedMachine(inc) != nil && (inc.State == types.StateNeedsHuman || inc.State.Terminal()) && now.Sub(stoppedAt(inc)) <= replacedNodeSignalWindow {
			return true, nil
		}
	}
	return false, nil
}

// recordReplacedNodeSignal records sig on inc once for each class and device:
// the sources repeat a signal while it holds (vmalert on every evaluation,
// node health on every read), and a repeat adds nothing. The signal and any
// notice are written together. The incident's count, last signal and timestamps
// stay as they are, so the signal neither delays nor fails its verification,
// and retention deletes an ended incident when it would have without it.
// The signal_ params name the signal beside its evidence, whose own keys
// (node health's gpu_uuid, for one) describe what the source observed:
// signal_node_uid is the UID of the Node read for sig, and signal_node is
// deleted when none of the name existed any more. recurrence is whether sig
// is inc's own fault, which would otherwise have counted as the fault coming
// back.
func (c *Controller) recordReplacedNodeSignal(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal, node signalNode, recurrence bool, interruptionID string) (ingestOutcome, error) {
	trail, err := tx.AuditEntries(ctx, inc.ID, replacedNodeSignalAction)
	if err != nil {
		return ingestOutcome{}, err
	}
	for _, entry := range trail {
		if auditRow(entry).Control(replacedNodeSignalAction) && entry.Params["signal_class"] == string(sig.Class) &&
			entry.Params["signal_gpu_uuid"] == sig.Target.GPUUUID && entry.Params["signal_pci_addr"] == sig.Target.PCIAddr {
			return ingestOutcome{}, nil
		}
	}
	params := map[string]string{}
	for k, v := range sig.Evidence {
		// Only a link made in this transaction may suppress a hand-over item.
		if k != interruptionIncidentParam {
			params[k] = v
		}
	}
	params["signal_class"] = string(sig.Class)
	params["signal_source"] = string(sig.Source)
	params["signal_severity"] = string(sig.Severity)
	if node.deleted {
		params["signal_node"] = "deleted"
	} else {
		params["signal_node_uid"] = node.identity.NodeUID
	}
	if sig.Target.GPUUUID != "" {
		params["signal_gpu_uuid"] = sig.Target.GPUUUID
	}
	if sig.Target.PCIAddr != "" {
		params["signal_pci_addr"] = sig.Target.PCIAddr
	}
	var result string
	unconfirmed := removedMachine(inc) == nil
	switch {
	case unconfirmed && interruptionID != "":
		params[removalParam] = removalUnconfirmed
		params[interruptionIncidentParam] = interruptionID
		result = fmt.Sprintf("KubeNeuron received an interruption notice for %s while it had no confirmation of deletion. Incident %s handles the interruption only. This incident handles removal of the machine.", sig.Target.Node, interruptionID)
	case unconfirmed:
		params[removalParam] = removalUnconfirmed
		result = removingSignalResult(sig, node, recurrence)
	case node.deleted && recurrence:
		result = fmt.Sprintf("%s was reported again for %s after this incident removed its machine and the cloud deleted its Node. It is recorded here and does not count as a recurrence", sig.Class, sig.Target.Node)
	case node.deleted:
		result = fmt.Sprintf("%s was reported for %s after this incident removed its machine and the cloud deleted its Node. It is recorded here and no separate incident was opened", sig.Class, sig.Target.Node)
	case recurrence:
		result = fmt.Sprintf("%s was reported again for %s after this incident removed its machine. It is recorded here and does not count as a recurrence", sig.Class, sig.Target.Node)
	default:
		result = fmt.Sprintf("%s was reported for %s after this incident removed its machine. It is recorded here and no separate incident was opened", sig.Class, sig.Target.Node)
	}
	err = tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: replacedNodeSignalAction, Params: params, DryRun: inc.DryRun,
		Result: result,
	})
	if err != nil || !unconfirmed || interruptionID != "" {
		return ingestOutcome{}, err
	}
	return c.removingSignalNotice(ctx, tx, inc, sig)
}

// removingSignalNotice queues an update for the replacement while its
// deletion is uncertain. The incident version stays unchanged across
// signals, so distinguish waiting notices by the same class and device as
// the audit, without copying device identifiers into the notice.
func (c *Controller) removingSignalNotice(ctx context.Context, tx store.Tx, inc *types.Incident, sig types.Signal) (ingestOutcome, error) {
	message := fmt.Sprintf("KubeNeuron recorded %s for node %s while it had no confirmation from the cloud provider that the node's machine was deleted. If the machine is still in service, check this signal now. KubeNeuron does not start a separate repair for this report.", sig.Class, inc.Target.Node)
	n := &storedNotice{
		ev:         notify.NotifyEvent{Kind: notify.EventActionTaken, Incident: inc, Message: message},
		incidentID: inc.ID, to: inc.State,
	}
	if _, ok := c.store.(store.PendingNoticeStore); ok {
		row := n.row(inc)
		key := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q", sig.Class, sig.Target.GPUUUID, sig.Target.PCIAddr))
		row.DedupKey = fmt.Sprintf("%s/%s/%x", inc.ID, replacedNodeSignalAction, key)
		if added, err := tx.AddPendingNotice(ctx, row); err != nil || !added {
			return ingestOutcome{}, err
		}
		n.id = row.ID
	}
	return ingestOutcome{removingNotice: n}, nil
}

// removalParam marks a signal recorded while the incident's delete of the
// machine was not confirmed yet: removalUnconfirmed.
const (
	removalParam              = "removal"
	removalUnconfirmed        = "unconfirmed"
	interruptionIncidentParam = "interruption_incident"
)

// removingSignalResult is the result of recording sig while inc's delete of
// the machine waits for the cloud's confirmation.
func removingSignalResult(sig types.Signal, node signalNode, recurrence bool) string {
	when := "while this incident was removing its machine, before the cloud confirmed the deletion"
	if node.deleted {
		when = "after its Node was deleted, while this incident was removing its machine and before the cloud confirmed the deletion"
	}
	if recurrence {
		return fmt.Sprintf("%s was reported again for %s %s. It is recorded here and does not count as a recurrence", sig.Class, sig.Target.Node, when)
	}
	return fmt.Sprintf("%s was reported for %s %s. It is recorded here and no separate incident was opened", sig.Class, sig.Target.Node, when)
}
