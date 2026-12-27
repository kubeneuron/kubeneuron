// SPDX-License-Identifier: Apache-2.0

// Package approval manages the human-approval workflow for risky playbook
// steps: parking incidents in AWAITING_APPROVAL, recording decisions from
// any channel (Slack, CLI, Web UI), and expiring stale requests.
package approval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ChangedRequest marks a decision bound to an outdated round or impact preview.
type ChangedRequest struct{ error }

func RequestChanged(err error) error   { return ChangedRequest{err} }
func (e ChangedRequest) Unwrap() error { return e.error }

// KubeNeuronWrapper says the error's text is the wrapped error's
// (owntext.Wrapper).
func (e ChangedRequest) KubeNeuronWrapper() {}

// KubeNeuronText says the error's text is KubeNeuron's own (owntext.Own).
func (e InvalidDecision) KubeNeuronText() {}

// KubeNeuronText says the error's text is KubeNeuron's own (owntext.Own).
func (e NotRecorded) KubeNeuronText() {}

// KubeNeuronText says the error's text is KubeNeuron's own (owntext.Own).
func (e AlreadyDecided) KubeNeuronText() {}

func ExpiredRequest(id string) error {
	return owntext.Errorf("The approval request for %s has already expired, so this decision was not recorded. See the incident's current state with kubeneuronctl incidents show %s", id, id)
}

// InvalidDecision is a decision a person cannot make: only approve and
// reject. A withdrawal is the controller's.
type InvalidDecision types.ApprovalDecision

func (e InvalidDecision) Error() string {
	return fmt.Sprintf("%q is not a decision a person can record; use approve or reject", string(e))
}

// NotRecorded is a person's decision the store did not write: the decision
// and its audit entry are written together, and that write failed, so the
// round is still undecided and the decision must be made again.
type NotRecorded struct {
	IncidentID string
	Round      int
	Err        error
}

func (e NotRecorded) Error() string {
	//nolint:staticcheck // This operator-facing message is complete sentences.
	return fmt.Sprintf("Your decision on approval round %d of incident %s was not recorded: the controller could not write it together with its audit entry. The round is still open; make the decision again. To see the incident, run kubeneuronctl incidents show %s", e.Round, e.IncidentID, e.IncidentID)
}

func (e NotRecorded) Unwrap() error { return e.Err }

type AlreadyDecided struct {
	IncidentID string
	Round      int
	Prior      *types.Approval
}

func (e AlreadyDecided) Error() string {
	if e.Prior.Decision == types.ApprovalWithdrawn && e.Prior.Channel == types.ApprovalChannelResetUnavailable {
		//nolint:staticcheck // This operator-facing message is complete sentences.
		return fmt.Sprintf("Approval round %d of incident %s was withdrawn: the step cannot succeed, because a GPU reset is not possible on the node, and the incident went to a person. Your decision was not recorded. To see the incident, run kubeneuronctl incidents show %s", e.Round, e.IncidentID, e.IncidentID)
	}
	if e.Prior.Decision == types.ApprovalWithdrawn && e.Prior.Channel == types.ApprovalChannelProviderUnavailable {
		//nolint:staticcheck // This operator-facing message is complete sentences.
		return fmt.Sprintf("Approval round %d of incident %s was withdrawn: the step cannot run while the incident waits for its cloud provider. Your decision was not recorded, and none is needed; when the step can run, a new request follows if it still needs approval. To see why the incident waits, run kubeneuronctl incidents show %s", e.Round, e.IncidentID, e.IncidentID)
	}
	if e.Prior.Decision == types.ApprovalWithdrawn {
		//nolint:staticcheck // This operator-facing message is complete sentences.
		return fmt.Sprintf("Approval round %d of incident %s was withdrawn: the fault was confirmed on the node, so the Automatic policy decides the step again. Your decision was not recorded, and none is needed. To follow the incident, run kubeneuronctl incidents show %s", e.Round, e.IncidentID, e.IncidentID)
	}
	// The decision names who made it, where and when: a person who repeats a
	// decision whose answer they did not get, as after NotRecorded, can tell
	// their own decision from another person's.
	how := string(e.Prior.Decision) + " by " + e.Prior.Actor
	if e.Prior.Channel != "" {
		how += " via " + e.Prior.Channel
	}
	if !e.Prior.At.IsZero() {
		how += " at " + e.Prior.At.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("approval round %d of %s is already decided (%s); the first decision is final", e.Round, e.IncidentID, how)
}

// Manager records approval decisions and expires stale requests. The
// controller consults it before resuming an AWAITING_APPROVAL incident.
type Manager struct {
	store store.Store
	ttl   time.Duration
}

// New builds a Manager; ttl bounds how long a request may stay pending.
func New(s store.Store, ttl time.Duration) *Manager {
	return &Manager{store: s, ttl: ttl}
}

// StepIdentity binds a decision to the specific step it was made for — the
// identity of the approval round's request — so a later hot-swap or rewind
// that changes the action at the incident's current step index is detected at
// resume and the decision is not honored for an action the human never saw.
// ParkEpoch scopes the decision to one approval round: a re-park mints a new
// epoch and orphans the decision by construction.
type StepIdentity struct {
	PlaybookName string
	StepName     string
	StepAction   string
	StepHash     string
	ParkEpoch    int
	// ImpactDigest is the impact preview the human was shown, when the
	// client carried one and the controller accepted it.
	ImpactDigest string
}

// ReadDecision reads the first decision on a round. Only store.ErrNotFound
// means the round is undecided. An incomplete answer must not permit a vote.
func ReadDecision(ctx context.Context, s store.Store, id string, epoch int) (*types.Approval, error) {
	a, err := s.FirstApprovalDecision(ctx, id, epoch)
	if err != nil {
		return nil, err
	}
	if a == nil || a.Decision == "" {
		return nil, errors.New("approval lookup returned no decision")
	}
	return a, nil
}

// Decide records a decision for an incident's pending step. The caller
// (HTTP API) has already authenticated the actor and resolved the identity of
// the step being approved.
//
// A round takes one decision: once it is decided, a second approve or reject
// is refused rather than recorded, so a reject can never be overridden by a
// later approve. A request older than the TTL is refused too — it is expired
// even if the reconcile walk has not moved it to EXPIRED yet.
//
// audit is the decision's audit entry, written in the decision's
// transaction; a failed write records neither and returns NotRecorded.
func (m *Manager) Decide(ctx context.Context, incidentID string, step StepIdentity, actor, channel string, decision types.ApprovalDecision, audit *types.AuditEntry) error {
	if decision != types.ApprovalApproved && decision != types.ApprovalRejected {
		return InvalidDecision(decision)
	}
	inc, err := m.store.GetIncident(ctx, incidentID)
	if err != nil {
		return err
	}
	if inc.State != types.StateAwaitingApproval {
		return inc.State.WithTerminalState(owntext.Errorf("incident %s is in state %s, not awaiting approval", incidentID, inc.State))
	}
	// A decided round says so even after its TTL: a withdrawn round whose
	// step waits at a limit is not an expired request.
	prior, err := ReadDecision(ctx, m.store, incidentID, step.ParkEpoch)
	switch {
	case err == nil:
		return AlreadyDecided{incidentID, step.ParkEpoch, prior}
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	now := time.Now()
	if m.expiredAt(inc, now) {
		return ExpiredRequest(incidentID)
	}
	err = Record(ctx, m.store, &types.Approval{
		IncidentID:   incidentID,
		StepName:     step.StepName,
		Decision:     decision,
		Actor:        actor,
		Channel:      channel,
		At:           now,
		PlaybookName: step.PlaybookName,
		StepAction:   step.StepAction,
		StepHash:     step.StepHash,
		ParkEpoch:    step.ParkEpoch,
		ImpactDigest: step.ImpactDigest,
	}, audit)
	var decided AlreadyDecided
	var ended store.RoundEnded
	switch {
	case errors.As(err, &ended):
		return roundEnded(incidentID, step.ParkEpoch, ended)
	case err != nil && !errors.As(err, &decided):
		return NotRecorded{incidentID, step.ParkEpoch, err}
	}
	return err
}

// roundEnded is the refusal of a decision whose round ended after Decide
// read the incident: the same answer the decision gets when the round has
// ended before.
func roundEnded(incidentID string, round int, ended store.RoundEnded) error {
	if ended.State != types.StateAwaitingApproval {
		return ended.State.WithTerminalState(owntext.Errorf("incident %s is in state %s, not awaiting approval", incidentID, ended.State))
	}
	return RequestChanged(owntext.Errorf("the approval request for %s changed since it was displayed (you decided round %d; round %d is current) — re-read the incident and decide again",
		incidentID, round, ended.Epoch))
}

// Record writes a decision for its round, with its audit entry in the same
// transaction, and reports whether it is the round's first: of two
// decisions racing past the check in Decide, or a decision and the
// controller's withdrawal of the round, the one written first is final and
// the other gets AlreadyDecided and appends no entry.
func Record(ctx context.Context, s interface {
	DecideApprovalRound(context.Context, *types.Approval, *types.AuditEntry) (*types.Approval, bool, error)
}, a *types.Approval, audit *types.AuditEntry) error {
	first, recorded, err := s.DecideApprovalRound(ctx, a, audit)
	if err != nil {
		return err
	}
	if !recorded {
		return AlreadyDecided{a.IncidentID, a.ParkEpoch, first}
	}
	return nil
}

// Expired reports whether an incident has been awaiting approval longer
// than the TTL and must move to EXPIRED (and be re-notified). The TTL
// anchors to StateChangedAt — the moment the incident entered
// AWAITING_APPROVAL — not UpdatedAt, which every attached duplicate signal
// bumps and which would let a signal storm postpone expiry indefinitely.
func (m *Manager) Expired(inc *types.Incident) bool {
	return m.expiredAt(inc, time.Now())
}

func (m *Manager) expiredAt(inc *types.Incident, now time.Time) bool {
	return inc.State == types.StateAwaitingApproval && m.ttl > 0 && now.Sub(inc.StateChangedAt) > m.ttl
}

// DecidedInTime reports whether a decision was made while its request was
// still live: at or before StateChangedAt + ttl. A decision recorded after
// that (a click racing the expiry) must not be honored.
func DecidedInTime(inc *types.Incident, decision *types.Approval, ttl time.Duration) bool {
	return ttl <= 0 || !decision.At.After(inc.StateChangedAt.Add(ttl))
}
