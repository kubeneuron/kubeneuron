// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"

	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// operatorRequest is what an operator's request on an incident keeps beside
// the change it makes: its idempotency key and its operational audit entry.
// Both are written in the transaction of the change, so a change without its
// entry, or a used key without its change, is never stored.
type operatorRequest struct {
	key   *types.OperationalIdempotencyRecord
	event *types.OperationalAuditEvent
}

// newOperatorRequest is the request of actor under key, a client's
// idempotency key, for action on incident id.
func newOperatorRequest(action, id, actor, key, digest string) *operatorRequest {
	return &operatorRequest{
		key: &types.OperationalIdempotencyRecord{
			Kind: types.ResourceIncidentOperation, Actor: actor, Key: incidentOperationKey(action, key),
			RequestDigest: digest, ResourceID: id,
		},
		event: &types.OperationalAuditEvent{
			Kind: types.ResourceIncidentOperation, ResourceID: id, Actor: actor, Action: action, RequestID: key,
		},
	}
}

// keyTakenError ends the transaction of a request whose key another request
// stored first; record is that request's.
type keyTakenError struct {
	record *types.OperationalIdempotencyRecord
}

func (e *keyTakenError) Error() string { return "the idempotency key is already used" }

// keyTaken returns the record of the request that holds the key, when err
// says that there is one.
func keyTaken(err error) (*types.OperationalIdempotencyRecord, bool) {
	var taken *keyTakenError
	if !errors.As(err, &taken) {
		return nil, false
	}
	return taken.record, true
}

// matches says whether record is of this same request.
func (r *operatorRequest) matches(record *types.OperationalIdempotencyRecord) bool {
	return record.RequestDigest == r.key.RequestDigest && record.ResourceID == r.key.ResourceID
}

// claim takes the request's key in tx, or returns a keyTakenError. It is the
// transaction's first write, so two requests under one key wait for each
// other here and the second sees what the first stored.
func (r *operatorRequest) claim(ctx context.Context, tx store.Tx) error {
	op, ok := tx.(store.OperationalWriter)
	if !ok {
		return owntext.New("the workflow store cannot record an operator's request with its change")
	}
	record, created, err := op.PutOperationalIdempotency(ctx, r.key)
	if err != nil {
		return err
	}
	if !created {
		return &keyTakenError{record: record}
	}
	return nil
}

// audit appends the request's operational audit entry in tx.
func (r *operatorRequest) audit(ctx context.Context, tx store.Tx) error {
	op, ok := tx.(store.OperationalWriter)
	if !ok {
		return owntext.New("the workflow store cannot record an operator's request with its change")
	}
	return op.AppendOperationalAudit(ctx, r.event)
}

type operatorRequestKey struct{}

// withOperatorRequest returns ctx carrying r, to be stored by the transition
// that the request asks for.
func withOperatorRequest(ctx context.Context, r *operatorRequest) context.Context {
	return context.WithValue(ctx, operatorRequestKey{}, r)
}

// takeOperatorRequest returns the request the transition of inc stores, if
// the caller attached one.
func takeOperatorRequest(ctx context.Context, inc *types.Incident) *operatorRequest {
	r, ok := ctx.Value(operatorRequestKey{}).(*operatorRequest)
	if !ok || r.key.ResourceID != inc.ID {
		return nil
	}
	return r
}
