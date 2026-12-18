// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/approval"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// This file implements httpapi.OperatorBackend: the read and decision
// surface behind the authenticated operator API.

// ListIncidents returns incidents filtered by state names and node.
func (c *Controller) ListIncidents(ctx context.Context, states []string, node string, limit int) ([]*types.Incident, error) {
	f := store.IncidentFilter{Node: node, Limit: limit}
	for _, s := range states {
		f.States = append(f.States, types.IncidentState(s))
	}
	return c.store.ListIncidents(ctx, f)
}

// KeptMachines lists the successors left running for an operator that are
// not settled yet.
func (c *Controller) KeptMachines(ctx context.Context) ([]types.KeptIncident, error) {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{KeptSuccessor: true})
	if err != nil {
		return nil, err
	}
	kept := make([]types.KeptIncident, 0, len(incidents))
	for _, inc := range incidents {
		s := inc.Successor
		kept = append(kept, types.KeptIncident{Incident: inc.ID, State: inc.State, KeptMachine: types.KeptMachine{
			Node: s.Node, Machine: machineName(s.ProviderID), Pool: s.Pool,
			Since: s.EndedAt, Notice: s.NoticeState, NoticeAt: s.NoticeAt,
		}})
	}
	return kept, nil
}

// IncidentDetail returns one incident with its audit trail.
func (c *Controller) IncidentDetail(ctx context.Context, id string) (*types.Incident, []*types.AuditEntry, error) {
	inc, err := c.store.GetIncident(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	trail, err := c.store.AuditTrail(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return inc, trail, nil
}

// PendingApproval reads the durable request that identifies this round. A
// withdrawn round asks no one: it has no pending request.
func (c *Controller) PendingApproval(ctx context.Context, inc *types.Incident) (string, time.Time, error) {
	if decision, err := c.store.FirstApprovalDecision(ctx, inc.ID, inc.ApprovalEpoch); err == nil && decision.Decision == types.ApprovalWithdrawn {
		return "", time.Time{}, store.ErrNotFound
	}
	req, err := c.store.GetApprovalRequest(ctx, inc.ID, inc.ApprovalEpoch)
	if err != nil {
		return "", time.Time{}, err
	}
	return req.StepName, inc.StateChangedAt.Add(c.runtimeConfig(ctx).ApprovalTTL), nil
}

// RoundDecision returns the human decision recorded on one approval round
// (0 = the incident's current round), or store.ErrNotFound when the round
// has none yet. It is what the incident detail shows beside the preview
// digest: which digest the decision row itself persisted, not merely which
// preview is newest.
func (c *Controller) RoundDecision(ctx context.Context, id string, round int) (*types.Approval, error) {
	if round <= 0 {
		inc, err := c.store.GetIncident(ctx, id)
		if err != nil {
			return nil, err
		}
		round = inc.ApprovalEpoch
	}
	if round <= 0 {
		return nil, store.ErrNotFound
	}
	return c.store.FirstApprovalDecision(ctx, id, round)
}

// DecideApproval records an authenticated human decision; the reconcile walk
// picks it up on its next pass. The decision is bound to the identity of the
// step that is current now — the one the human is approving — so a later
// hot-swap or rewind that changes the action at this index is caught at resume
// and the approval is not honored for an action the human never saw.
func (c *Controller) DecideApproval(ctx context.Context, id, actor, channel string, decision types.ApprovalDecision, expectedEpoch int, reason, impactDigest string) error {
	if decision != types.ApprovalApproved && decision != types.ApprovalRejected {
		return approval.InvalidDecision(decision)
	}
	inc, err := c.store.GetIncident(ctx, id)
	if err != nil {
		return err
	}
	// The decision binds to the incident's CURRENT approval round: it inherits
	// the round's request record — the durable statement of what the round
	// asked — and the round's epoch, so a re-park (new epoch) orphans the
	// decision by construction and a swap AFTER the click cannot execute
	// under it. The notification-to-click half is covered by expectedEpoch
	// below, for every client that carries the round it displayed (the panel
	// and notification channels do; see RequestApproval).
	//
	// Epoch 0 is NOT a round: it is the pre-upgrade population, whose rows
	// (requests AND orphaned decisions from any number of old parks) all
	// carry park_epoch 0 — pairing them would let a stale approval execute a
	// step from a different park. Refuse; the walk re-parks epoch-0 incidents
	// into round 1, and the human decides that verifiable round.
	if inc.ApprovalEpoch == 0 {
		return inc.State.WithTerminalState(owntext.Errorf("cannot record a decision for %s: its park predates approval rounds; the controller will re-park it — decide the fresh request", id))
	}
	if inc.State != types.StateAwaitingApproval {
		if inc.State == types.StateExpired {
			return inc.State.WithTerminalState(approval.ExpiredRequest(id))
		}
		trail, err := c.store.AuditTrail(ctx, id)
		if err != nil {
			return err
		}
		for _, entry := range trail {
			if entry.FromState == types.StateAwaitingApproval && entry.Action == "approval-expired" {
				return inc.State.WithTerminalState(approval.ExpiredRequest(id))
			}
		}
	}
	// expectedEpoch closes the notification-to-click half of the hot-swap
	// window: when the client passes the round it DISPLAYED (>0) and a
	// re-park has since minted a newer round, the click must not be recorded
	// against content the human never saw. Zero means the client did not
	// carry a round (older CLI, raw curl) and keeps the bind-to-current
	// behavior, which the resume-time requestMismatch still guards.
	if expectedEpoch > 0 && expectedEpoch != inc.ApprovalEpoch {
		return inc.State.WithTerminalState(approval.RequestChanged(owntext.Errorf("the approval request for %s changed since it was displayed (you decided round %d; round %d is current) — re-read the incident and decide again",
			id, expectedEpoch, inc.ApprovalEpoch)))
	}
	// A decided round answers with its decision before anything else is
	// checked, also while the incident still waits: a withdrawn round whose
	// step waits at a limit.
	prior, err := c.store.FirstApprovalDecision(ctx, id, inc.ApprovalEpoch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if prior != nil {
		return inc.State.WithTerminalState(approval.AlreadyDecided{IncidentID: id, Round: inc.ApprovalEpoch, Prior: prior})
	}
	request, err := c.store.GetApprovalRequest(ctx, id, inc.ApprovalEpoch)
	if err != nil {
		return inc.State.WithTerminalState(owntext.Errorf("cannot record a decision for %s: its current approval round has no request record; wait for the controller to re-park it", id))
	}
	// The impact digest closes the same window for the preview that the
	// epoch closes for the request: an approve may be bound to the exact
	// preview the human read, and the policy may require it to be.
	recordedDigest, binding, err := c.bindImpactDigest(ctx, inc, decision, impactDigest)
	if err != nil {
		return err
	}
	if expectedEpoch <= 0 && binding == "round" {
		binding = "none"
	}
	step := approval.StepIdentity{
		PlaybookName: request.PlaybookName,
		StepName:     request.StepName,
		StepAction:   request.StepAction,
		StepHash:     request.StepHash,
		ParkEpoch:    request.ParkEpoch,
		ImpactDigest: recordedDigest,
	}
	params := c.decisionNodeContext(ctx, inc.Target.Node, nil)
	// The decision moment itself belongs in the audit trail — with the
	// human's stated reason, which the API and CLI accept and promise to
	// record — and is written with the decision: a decision is recorded with
	// its entry or not at all. The resume pass later audits the resulting
	// transition separately.
	entry := &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: actor, Action: "approval-" + string(decision), Params: params, DryRun: inc.DryRun,
		Result: firstNonBlank(reason, fmt.Sprintf("round %d %s via %s", inc.ApprovalEpoch, decision, channel)),
	}
	if err := approval.New(c.store, c.runtimeConfig(ctx).ApprovalTTL).Decide(ctx, id, step, actor, channel, decision, entry); err != nil {
		var notRecorded approval.NotRecorded
		if errors.As(err, &notRecorded) {
			c.log.Error("decision not recorded", "incident", id, "round", step.ParkEpoch, "err", notRecorded.Err)
		}
		return err
	}
	metrics.ApprovalsBound.WithLabelValues(binding).Inc()
	return nil
}

// ResolveIncident manually resolves an incident (typically from
// NEEDS_HUMAN after out-of-band repair). The transition validator rejects
// states that must not be short-circuited, such as EXECUTING.
func (c *Controller) ResolveIncident(ctx context.Context, id, actor, reason string) error {
	inc, err := c.store.GetIncident(ctx, id)
	if err != nil {
		return err
	}
	nctx, notice := withNotice(ctx, inc, types.StateResolved, notify.NotifyEvent{
		Kind: notify.EventResolved, Incident: inc,
		Message: fmt.Sprintf("manually resolved by %s: %s", actor, firstNonBlank(reason, "no reason given")),
	})
	if err := c.transition(nctx, inc, types.StateResolved, actor, "manual-resolve",
		firstNonBlank(reason, "manually resolved"), nil); err != nil {
		return err
	}
	return c.sendNotice(ctx, notice)
}

// ResolveIncidentRequest is the idempotent/optimistic-concurrency form
// of manual resolution. The older ResolveIncident method remains for existing
// integrations, while the public API uses this form whenever the controller
// advertises it. A retry returns the resolved incident instead of attempting a
// second terminal transition or sending a second resolution notification.
func (c *Controller) ResolveIncidentRequest(ctx context.Context, id, actor, reason string, expectedVersion int, idempotencyKey string) (*types.Incident, bool, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(actor) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("incident ID, actor, and idempotency key are required")
	}
	operational, ok := c.store.(store.OperationalStore)
	if !ok {
		return nil, false, owntext.New("incident resolution requires the operational store")
	}
	current, err := c.store.GetIncident(ctx, id)
	if err != nil {
		return nil, false, err
	}
	digest := incidentOperationDigest("resolve", id, actor, reason, expectedVersion)
	storageKey := incidentOperationKey("resolve", idempotencyKey)
	if existing, lookupErr := operational.GetOperationalIdempotency(ctx, types.ResourceIncidentOperation, actor, storageKey); lookupErr == nil {
		if existing.RequestDigest != digest || existing.ResourceID != id {
			return nil, false, store.ErrOperationalConflict
		}
		if current.State != types.StateResolved {
			// A record without the terminal result means the original request
			// lost a race or failed after reservation. Never masquerade that
			// partial write as a successful resolution; the caller must reread
			// and issue a fresh operation key if resolution is still appropriate.
			return nil, false, owntext.Errorf("%w: prior resolution request did not reach a terminal incident state", store.ErrOperationalConflict)
		}
		return current, true, nil
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	if expectedVersion > 0 && current.Version != expectedVersion {
		return nil, false, store.ErrConflict
	}
	// Validate the state transition before reserving the retry key. A typo or
	// stale terminal row must not poison a key an operator needs after rereading
	// the current incident.
	probe := *current
	if err := playbook.Transition(&probe, types.StateResolved); err != nil {
		return nil, false, current.State.WithTerminalState(err)
	}
	record, created, err := operational.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
		Kind: types.ResourceIncidentOperation, Actor: actor, Key: storageKey,
		RequestDigest: digest, ResourceID: id,
	})
	if err != nil {
		return nil, false, err
	}
	if !created {
		if record.RequestDigest != digest || record.ResourceID != id {
			return nil, false, store.ErrOperationalConflict
		}
		incident, getErr := c.store.GetIncident(ctx, id)
		if getErr == nil && incident.State != types.StateResolved {
			return nil, false, owntext.Errorf("%w: prior resolution request did not reach a terminal incident state", store.ErrOperationalConflict)
		}
		return incident, true, getErr
	}
	nctx, notice := withNotice(ctx, current, types.StateResolved, notify.NotifyEvent{
		Kind: notify.EventResolved, Incident: current,
		Message: fmt.Sprintf("manually resolved by %s: %s", actor, firstNonBlank(reason, "no reason given")),
	})
	if err := c.transition(nctx, current, types.StateResolved, actor, "manual-resolve", firstNonBlank(reason, "manually resolved"), nil); err != nil {
		return nil, false, err
	}
	if err := c.sendNotice(ctx, notice); err != nil {
		// The transactional state transition/audit is the operation's durable
		// result. Do not turn a notifier outage into a retry that appears
		// successful yet cannot re-deliver from this request key.
		c.log.Warn("manual resolution notification failed", "incident", id, "err", err)
	}
	if err := operational.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
		Kind: types.ResourceIncidentOperation, ResourceID: id, Time: current.UpdatedAt,
		Actor: actor, Action: "resolve", RequestID: idempotencyKey,
		Params: map[string]string{"reason": firstNonBlank(reason, "manually resolved")}, Result: "resolved",
	}); err != nil {
		c.log.Error("operational incident resolution audit append failed", "incident", id, "err", err)
	}
	return current, false, nil
}

// AcknowledgeIncident records that an identified operator has taken custody
// of an active incident without changing its remediation state.  It is a
// first-class, optimistic-versioned operation rather than a UI-only audit
// comment: callers can safely retry with the same idempotency key and an old
// browser tab cannot acknowledge a row that has already moved on.
func (c *Controller) AcknowledgeIncident(ctx context.Context, id, actor, reason string, expectedVersion int, idempotencyKey string) (*types.Incident, bool, error) {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(actor) == "" || strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, owntext.New("incident ID, actor, and idempotency key are required")
	}
	operational, ok := c.store.(store.OperationalStore)
	if !ok {
		return nil, false, owntext.New("incident acknowledgement requires the operational store")
	}
	// Validate the caller's observed version before claiming the key. A bad
	// request must never leave an idempotency reservation that makes a later
	// corrected acknowledgement unretryable.
	current, err := c.store.GetIncident(ctx, id)
	if err != nil {
		return nil, false, err
	}
	digest := incidentOperationDigest("acknowledge", id, actor, reason, expectedVersion)
	storageKey := incidentOperationKey("acknowledge", idempotencyKey)
	if existing, lookupErr := operational.GetOperationalIdempotency(ctx, types.ResourceIncidentOperation, actor, storageKey); lookupErr == nil {
		if existing.RequestDigest != digest || existing.ResourceID != id {
			return nil, false, store.ErrOperationalConflict
		}
		return current, true, nil
	} else if !errors.Is(lookupErr, store.ErrNotFound) {
		return nil, false, lookupErr
	}
	if expectedVersion > 0 && current.Version != expectedVersion {
		return nil, false, store.ErrConflict
	}
	if current.State.Terminal() {
		return nil, false, owntext.Errorf("incident %q is already terminal", id)
	}
	record, created, err := operational.PutOperationalIdempotency(ctx, &types.OperationalIdempotencyRecord{
		Kind: types.ResourceIncidentOperation, Actor: actor, Key: storageKey,
		RequestDigest: digest, ResourceID: id,
	})
	if err != nil {
		return nil, false, err
	}
	if !created {
		if record.RequestDigest != digest || record.ResourceID != id {
			return nil, false, store.ErrOperationalConflict
		}
		incident, err := c.store.GetIncident(ctx, id)
		return incident, true, err
	}

	var acknowledged *types.Incident
	var ackAt time.Time
	err = c.store.WithTx(ctx, func(tx store.Tx) error {
		incident, err := tx.GetIncident(ctx, id)
		if err != nil {
			return err
		}
		if expectedVersion > 0 && incident.Version != expectedVersion {
			return store.ErrConflict
		}
		if incident.State.Terminal() {
			return owntext.Errorf("incident %q is already terminal", id)
		}
		ackAt = time.Now().UTC()
		incident.UpdatedAt = ackAt
		if err := tx.UpdateIncident(ctx, incident); err != nil {
			return err
		}
		if err := tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: incident.ID, Time: ackAt, FromState: incident.State, ToState: incident.State,
			Actor: actor, Action: "acknowledge", Params: map[string]string{"reason": firstNonBlank(reason, "acknowledged")},
			Result: "acknowledged", DryRun: incident.DryRun,
		}); err != nil {
			return err
		}
		acknowledged = incident
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	// The incident transition/audit above is the transactional system of
	// record. The operational chain adds global explorer correlation without
	// storing raw incident evidence a second time.
	if err := operational.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
		Kind: types.ResourceIncidentOperation, ResourceID: id, Time: ackAt,
		Actor: actor, Action: "acknowledge", RequestID: idempotencyKey,
		Params: map[string]string{"reason": firstNonBlank(reason, "acknowledged")}, Result: "acknowledged",
	}); err != nil {
		// The incident mutation and its native audit record committed together
		// above, so reporting this secondary explorer-index failure as a failed
		// acknowledgement would make a client retry look like an idempotent
		// success while never repairing the outcome.  Keep the transactional
		// incident trail authoritative and surface the degraded global explorer
		// through logs/monitoring instead.
		c.log.Error("operational incident acknowledgement audit append failed", "incident", id, "err", err)
	}
	return acknowledged, false, nil
}

func incidentOperationDigest(action, id, actor, reason string, expectedVersion int) string {
	value := strings.Join([]string{action, id, actor, reason, fmt.Sprintf("%d", expectedVersion)}, "\x00")
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// incidentOperationKey keeps a client retry token local to one endpoint. The
// same operator can safely use a UI-generated key for an acknowledgement and
// a later resolution without one lifecycle operation shadowing the other.
func incidentOperationKey(action, key string) string { return action + ":" + key }

// NodesOutsideAgentSelector returns only confirmed exclusions for the node list.
func (c *Controller) NodesOutsideAgentSelector(ctx context.Context, nodes []*types.Node) map[string]bool {
	selector := c.agentNodeSelector(ctx)
	if len(selector) == 0 {
		return nil
	}
	outside := make(map[string]bool)
	for _, node := range nodes {
		if c.outsideAgentSelector(ctx, selector, node.Name) {
			outside[node.Name] = true
		}
	}
	return outside
}

// NodesAgentStartRefusals is, by node, why its agent does not start, for the
// node list: the reading that readiness names the cause from (see
// agentStartRefusedNodes). The map is that reading's; callers only read it.
func (c *Controller) NodesAgentStartRefusals(ctx context.Context) map[string]string {
	return c.agentStartRefusedNodes(ctx)
}

// Nodes lists inventory records whose identities still exist on the platform.
func (c *Controller) Nodes(ctx context.Context) ([]*types.Node, error) {
	rows, err := c.store.ListNodes(ctx)
	inventory, ok := c.platform.(platform.AcceleratorInventory)
	if err != nil || !ok {
		return rows, err
	}
	uidByName := c.inventory.nodeUIDs()
	if uidByName == nil {
		// Before the first synced snapshot, verify identities directly.
		live, err := inventory.NodeInventory(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing current nodes: %w", err)
		}
		uidByName = make(map[string]string, len(live))
		for _, node := range live {
			uidByName[node.Name] = node.UID
		}
	}
	var current []*types.Node
	for _, row := range rows {
		if row.UID != "" && uidByName[row.Name] == row.UID {
			current = append(current, row)
		}
	}
	return current, nil
}

// Node returns one inventory record.
func (c *Controller) Node(ctx context.Context, name string) (*types.Node, error) {
	return c.store.GetNode(ctx, name)
}

// NodeInCluster implements httpapi.ClusterNodeReader from the platform's own
// node objects: the inventory leaves out a node that has no registered agent
// and advertises no accelerator device. A platform that cannot read one exact
// node answers false.
func (c *Controller) NodeInCluster(ctx context.Context, name string) (bool, error) {
	if labeler, ok := c.platform.(platform.NodeLabeler); ok {
		_, found, err := labeler.NodeLabels(ctx, name)
		return found, err
	}
	if presence, ok := c.platform.(platform.NodePresence); ok {
		return presence.NodeExists(ctx, name)
	}
	return false, nil
}

// AcceleratorReports returns the latest retained report for each accelerator
// vendor on one known node. It is read-only operational evidence: exposing a
// ready report never changes execution mode or grants an action capability.
func (c *Controller) AcceleratorReports(ctx context.Context, node string) ([]*types.AgentAcceleratorReport, error) {
	if _, err := c.store.GetNode(ctx, node); err != nil {
		return nil, err
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return nil, fmt.Errorf("accelerator report store is not configured")
	}
	return reports.ListAcceleratorReports(ctx, node)
}

// AcceleratorObservationProfile returns only the immutable digest that the
// configured runtime profile selects for an authenticated node and vendor.
// It is an observation-binding API, not an action authorization API: a nil
// result is the normal default-deny outcome when no profile selects the node.
// Ambiguous selectors, invalid configuration, and unavailable node labels are
// errors so the HTTP layer can fail closed rather than choose an arbitrary
// profile. A non-empty nodeUID names the node object the profile is for: the
// labels are those of that object, and a node of the same name with another
// UID is an error.
func (c *Controller) AcceleratorObservationProfile(ctx context.Context, node, nodeUID string, vendor types.AcceleratorVendor) (*types.AgentAcceleratorObservationProfile, error) {
	if node == "" || !vendor.Valid() {
		return nil, fmt.Errorf("accelerator observation profile requires node and supported vendor")
	}
	labels, err := c.nodeLabelsOf(ctx, node, nodeUID)
	if err != nil {
		return nil, err
	}
	if labels == nil {
		return nil, fmt.Errorf("node labels are unavailable for runtime profile selection")
	}
	profiles := c.runtimeConfig(ctx).AcceleratorProfiles
	profile, err := (config.Config{AcceleratorProfiles: profiles}).ResolveAcceleratorRuntimeProfile(labels, vendor)
	if errors.Is(err, config.ErrNoAcceleratorRuntimeProfile) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &types.AgentAcceleratorObservationProfile{
		Vendor:            profile.Vendor,
		ProfileDigest:     profile.ProfileDigest,
		ProfileUID:        profile.ProfileUID,
		ProfileGeneration: profile.ProfileGeneration,
		RuntimeVersion:    profile.RuntimeVersion,
	}, nil
}

// nodeLabelsOf reads the labels of node as nodeLabels does, and, when uid is
// set and the platform reads node UIDs, only while the node object is uid:
// the UID is read before and after the labels, so labels of an earlier or a
// later node of the same name are never taken for it.
func (c *Controller) nodeLabelsOf(ctx context.Context, node, uid string) (map[string]string, error) {
	identity, ok := c.platform.(platform.NodeIdentity)
	if uid == "" || !ok {
		return c.nodeLabels(ctx, node), nil
	}
	same := func() error {
		live, found, err := identity.NodeUID(ctx, node)
		switch {
		case err != nil:
			return fmt.Errorf("node %s UID is unavailable: %w", node, err)
		case !found:
			return fmt.Errorf("node %s does not exist", node)
		case live != uid:
			return fmt.Errorf("node %s is another node object (UID %s, not %s)", node, live, uid)
		}
		return nil
	}
	if err := same(); err != nil {
		return nil, err
	}
	labels := c.nodeLabels(ctx, node)
	if err := same(); err != nil {
		return nil, err
	}
	return labels, nil
}

// SetPaused flips the global automation pause (the big red button) only after
// its replacement state is durable.  The caller returns an error instead of
// acknowledging a process-local pause that a leader failover would erase.
func (c *Controller) SetPaused(ctx context.Context, paused bool, actor string) error {
	return c.SetPausedWithReason(ctx, paused, actor, "")
}

// SetPausedWithReason is SetPaused with the operator's reason, which the audit
// row of the change records.
func (c *Controller) SetPausedWithReason(ctx context.Context, paused bool, actor, reason string) error {
	if c.gate == nil {
		return fmt.Errorf("global pause is unavailable: safety gate is not configured")
	}
	c.dispatchMu.Lock()
	defer c.dispatchMu.Unlock()
	// Every change of the pause after startup holds dispatchMu, so this is
	// the state the request changes or leaves.
	changed := c.gate.Paused() != paused
	if !paused {
		if !changed {
			// Resuming what runs changes nothing: the work automation
			// queued while it ran stays queued.
			return nil
		}
		// A resumption is a new authorization boundary, not permission to run
		// arbitrary work that accumulated while paused.
		if err := c.cancelUndeliveredActionsForSafetyStop(ctx); err != nil {
			return fmt.Errorf("cancel queued actions before resuming automation: %w", err)
		}
		if err := c.gate.SetPausedWithNote(ctx, false, actor, "operator", reason); err != nil {
			return err
		}
	} else {
		// Persist the red button before acknowledging it. Once that succeeds the
		// controller is fail-closed even if queue cancellation has a transient
		// store error and the caller receives a retryable response.
		if err := c.gate.SetPausedWithNote(ctx, true, actor, "operator", reason); err != nil {
			return err
		}
		// Pausing what is paused cancels again: it retries a cancellation
		// that failed after the pause was stored. While paused, no agent
		// can lease what it cancels, and the resume would cancel it anyway.
		if err := c.cancelUndeliveredActionsForSafetyStop(ctx); err != nil {
			return fmt.Errorf("cancel queued actions after pausing automation: %w", err)
		}
	}
	if changed {
		c.log.Warn("automation pause changed", "paused", paused, "actor", actor)
	}
	return nil
}

// Paused reports the global pause state.
func (c *Controller) Paused() bool { return c.gate.Paused() }

// PauseChange says who made the last change of the global pause and when.
func (c *Controller) PauseChange() (actor string, at time.Time) {
	if c.gate == nil {
		return "", time.Time{}
	}
	return c.gate.PauseChange()
}

// PausedForOlderStore reports whether the pause includes the controller's
// own, made because the store is older than the one it last used.
func (c *Controller) PausedForOlderStore() bool {
	return c.gate != nil && c.gate.PausedForOlderStore()
}

// PauseForOlderStore pauses automation because the store is older than the
// one this controller last used, and sends one notice. A pause that already
// carries this reason sends none.
func (c *Controller) PauseForOlderStore(ctx context.Context) error {
	if c.gate == nil {
		return fmt.Errorf("global pause is unavailable: safety gate is not configured")
	}
	c.dispatchMu.Lock()
	defer c.dispatchMu.Unlock()
	already := c.gate.PausedForOlderStore()
	if err := c.gate.PauseForOlderStore(ctx); err != nil {
		return err
	}
	if err := c.cancelUndeliveredActionsForSafetyStop(ctx); err != nil {
		return fmt.Errorf("cancel queued actions after pausing automation: %w", err)
	}
	c.log.Warn("automation paused: the workflow store is older than the one this controller last used (restored from a backup or replaced)")
	if already {
		return nil
	}
	if err := c.notify(ctx, notify.NotifyEvent{Kind: notify.EventStoreOlder, Message: notify.StoreOlderMessage}); err != nil {
		c.log.Warn("store-older notification failed", "err", err)
	}
	return nil
}

// PausedForOtherStore reports whether the pause includes the controller's
// own, made because the store is not the one it last used.
func (c *Controller) PausedForOtherStore() bool {
	return c.gate != nil && c.gate.PausedForOtherStore()
}

// PauseForOtherStore pauses automation because the store is not the one this
// controller last used, and sends one notice. A pause that already carries
// this reason sends none.
func (c *Controller) PauseForOtherStore(ctx context.Context) error {
	if c.gate == nil {
		return fmt.Errorf("global pause is unavailable: safety gate is not configured")
	}
	c.dispatchMu.Lock()
	defer c.dispatchMu.Unlock()
	already := c.gate.PausedForOtherStore()
	if err := c.gate.PauseForOtherStore(ctx); err != nil {
		return err
	}
	if err := c.cancelUndeliveredActionsForSafetyStop(ctx); err != nil {
		return fmt.Errorf("cancel queued actions after pausing automation: %w", err)
	}
	c.log.Warn("automation paused: this is not the workflow store this controller last used (the store's ID differs from the one recorded on the controller's Lease)")
	if already {
		return nil
	}
	if err := c.notify(ctx, notify.NotifyEvent{Kind: notify.EventStoreOther, Message: notify.StoreOtherMessage}); err != nil {
		c.log.Warn("store-other notification failed", "err", err)
	}
	return nil
}
