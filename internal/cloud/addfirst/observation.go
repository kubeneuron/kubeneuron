// SPDX-License-Identifier: Apache-2.0

// Package addfirst describes what a built-in provider can establish about
// the pinned instance of an add-first operation after its delete may have
// reached the cloud.
package addfirst

import (
	"context"
	"errors"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// ErrOldInstanceGone is wrapped, with cloud.ErrNeedsOperator, by a
// ReleaseSuccessor that finds the pinned instance deleted and the successor
// serving in its place, with the pool at its size before the request: the
// replacement is done, so the successor stays.
var ErrOldInstanceGone = errors.New("the pinned instance is gone, and its successor serves in its place")

// Observation is what the cloud shows of the delete of a created successor's
// pinned instance.
type Observation string

const (
	// Unknown: the pool cannot be read, or is in a state the operation does
	// not explain.
	Unknown Observation = ""
	// Untouched: the pinned instance and its successor both serve in the
	// pool, a node larger than before the request, and nothing is deleting
	// the pinned instance.
	Untouched Observation = "untouched"
	// Deleting: the cloud is deleting the pinned instance.
	Deleting Observation = "deleting"
	// Settled: the pinned instance is gone, and its successor serves in its
	// place with the pool at its size before the request.
	Settled Observation = "settled"
)

// Observer is implemented by a cloud.SuccessorProvider that can read,
// without changing anything, how far the delete of a created successor's
// pinned instance has got. After a restart, or a call whose answer was lost,
// the caller asks it rather than the pinned instance's Node, which may be
// gone already. A provider without it leaves such a delete unconfirmed.
type Observer interface {
	ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (Observation, error)
}
