// SPDX-License-Identifier: Apache-2.0

package addfirst

import (
	"context"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// SizeState is where the cloud's record of a pool's size stands once an
// add-first operation has ended.
type SizeState string

const (
	// SizeUnknown: the pool or its record cannot be read.
	SizeUnknown SizeState = ""
	// SizeRecorded: nothing to write. The record is not larger than the pool,
	// is what it was before the operation, or the pool is gone.
	SizeRecorded SizeState = "recorded"
	// SizeStale: the record still counts the temporary node, and the pool is
	// at its size before the operation.
	SizeStale SizeState = "stale"
	// SizeWaiting: the pool is changing; the size is not clear yet.
	SizeWaiting SizeState = "waiting"
	// SizeAutoscaled: the cloud's autoscaler owns the size.
	SizeAutoscaled SizeState = "autoscaled"
	// SizeUnclear: the record is larger than the pool, and KubeNeuron cannot
	// tell which size the pool is meant to have.
	SizeUnclear SizeState = "unclear"
)

// RecordedSize is what the cloud shows of a pool's recorded size. Its texts
// are KubeNeuron's own.
type RecordedSize struct {
	State SizeState
	// Size is the size the operation leaves the pool at.
	Size string
	// Now is the size the pool has now, or "" when that was not read.
	Now string
	// Why is why the state is SizeUnclear.
	Why string
	// Command is what a person runs to bring the record and the pool
	// together, with what it does. It is set with a read error too, as far as
	// the operation's plan tells.
	Command string
}

// SizeRecorder is implemented by a cloud.SuccessorProvider whose cloud keeps
// a pool size of its own, which growing the pool raises and deleting one of
// its machines does not lower. Once an operation has ended, the caller has
// the size the pool is left at written there, so that a later replacement
// does not take the pool for a short one. The write adds and removes no
// machine.
type SizeRecorder interface {
	// ObserveRecordedSize reads and changes nothing.
	ObserveRecordedSize(ctx context.Context, s cloud.Successor) (RecordedSize, error)
	// SetRecordedSize reads again right before the write and sends it only
	// when the state is still SizeStale. It returns the state it read: with
	// any other one, or none, nothing was sent.
	SetRecordedSize(ctx context.Context, s cloud.Successor) (RecordedSize, error)
}
