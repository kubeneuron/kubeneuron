// SPDX-License-Identifier: Apache-2.0

// Package poolmarker describes the tags a built-in provider writes on a pool
// while a replacement runs in it, so that one left behind can be shown.
package poolmarker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// SuccessorToken is how a marker names an add-first operation: "kn-" and the
// first 16 hex digits of the operation's SHA-256. The operation names the
// incident and so the node; the token, visible to anyone who can read the
// pool, names neither.
func SuccessorToken(operation string) string {
	sum := sha256.Sum256([]byte(operation))
	return "kn-" + hex.EncodeToString(sum[:8])
}

// Marker is a tag on a pool. While the pool carries one, the provider starts
// no other replacement there, and a marker whose replacement ended without
// removing it stays until an operator does.
type Marker struct {
	// Pool is the provider's name for the pool, Tag the marker's name and
	// Value what the pool shows.
	Pool, Tag, Value string
	// Successor is the SuccessorToken of the add-first operation that wrote
	// the marker; Machine is the machine a remove-first replacement
	// replaces. A marker has one of them.
	Successor, Machine string
	// Count is the pool's node count the marker records: its size before
	// the replacement grew it.
	Count int32
}

// Reader is implemented by a provider that marks a pool while a replacement
// runs in it.
type Reader interface {
	// PoolMarkers reads the markers of the instance's pool; none is no
	// replacement under way. It never writes.
	PoolMarkers(ctx context.Context, instanceID string) ([]Marker, error)
}

// Refused is a provider's refusal to start a replacement in a pool that
// carries the marker of another one: one replacement runs per pool at a time.
// Whether to wait depends on whether that replacement is still open, which
// only the caller can tell.
type Refused struct {
	Marker Marker
	// Refusal is the provider's text.
	Refusal string
}

func (e *Refused) Error() string { return e.Refusal }
