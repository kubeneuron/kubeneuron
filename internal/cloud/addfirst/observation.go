// SPDX-License-Identifier: Apache-2.0

// Package addfirst describes what a built-in provider can establish about
// the pinned instance of an add-first operation after its delete may have
// reached the cloud.
package addfirst

import (
	"context"
	"errors"
	"fmt"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// ErrOldInstanceGone is wrapped, with cloud.ErrNeedsOperator, by a
// ReleaseSuccessor that finds the pinned instance gone from its pool and the
// successor serving in its place, with the pool at its size before the
// request, so the successor stays. Where an instance can leave its pool and
// still run, this does not say that it is terminated (see InstanceReader).
var ErrOldInstanceGone = errors.New("the pinned instance is gone, and its successor serves in its place")

// ErrSuccessorRemains is wrapped, with cloud.ErrNeedsOperator, by a
// ReleaseSuccessor whose successor left its pool without being deleted, as an
// instance does that was abandoned by its group: it can still be billed.
var ErrSuccessorRemains = errors.New("the successor left its pool, and its machine is not deleted")

// ErrAccepted denotes a delete request that the cloud accepted and whose end
// is not known, or failed: the request was sent, unlike after any other error.
var ErrAccepted = errors.New("delete request accepted; its end is not confirmed")

// accepted reads as the error of the wait, and is ErrAccepted as well.
type accepted struct{ err error }

func (a accepted) Error() string   { return a.err.Error() }
func (a accepted) Unwrap() []error { return []error{ErrAccepted, a.err} }

// Accepted marks err, the outcome of waiting for a delete that the cloud
// accepted. It is nil for nil.
func Accepted(err error) error {
	if err == nil {
		return nil
	}
	return accepted{err}
}

// ErrDeleteUnsent is wrapped, with cloud.ErrNeedsOperator, by a
// ReplaceWithSuccessor that sent no delete because of what it read right
// before it. It says nothing of an earlier call. Why is not in it: a pool that
// changed since the plan is ErrPoolNotAsPlanned as well.
var ErrDeleteUnsent = errors.New("no delete was sent")

// ErrPoolNotAsPlanned is wrapped, with ErrDeleteUnsent, when the pool does not
// show its planned members and the successor: a delete could leave it with
// fewer nodes than before the request.
var ErrPoolNotAsPlanned = errors.New("the pool is not as planned")

// SuccessorLeaving is the error of a ReleaseSuccessor that sent no delete
// because the successor is already leaving its pool, or has left it and is not
// yet shown as deleted. The caller stores Successor, as after a
// PrepareSuccessor, and asks again.
type SuccessorLeaving struct {
	Successor cloud.Successor
	Cause     error
}

func (e *SuccessorLeaving) Error() string { return e.Cause.Error() }
func (e *SuccessorLeaving) Unwrap() error { return e.Cause }

// SuccessorUnchecked is the error of a ReleaseSuccessor that sent no delete
// because it found the machine of a request whose successor the caller had not
// yet identified: a Node can run on it, with work. Successor is the created
// successor. The caller stores it, checks its Node and asks again.
type SuccessorUnchecked struct {
	Successor cloud.Successor
}

func (e *SuccessorUnchecked) Error() string {
	return "the successor was not checked for running work; nothing was deleted"
}

// DesiredRaised is wrapped, with cloud.ErrNeedsOperator, by an EKS
// ReleaseSuccessor when the cloud refused the one launch it made for the
// request and the group's desired size is still one above Before, its size
// before the request. The group can launch a machine later.
type DesiredRaised struct {
	Group  string
	Before string
}

func (e *DesiredRaised) Error() string {
	return fmt.Sprintf("ASG %s still has increased desired capacity after a failed launch; inspect pending launches before restoring desired to %s", e.Group, e.Before)
}

// Observation is what the cloud shows of the delete of a created successor's
// pinned instance.
type Observation string

const (
	// Unknown: the pool cannot be read, or is in a state the operation does
	// not explain.
	Unknown Observation = ""
	// ListedDeallocate: AKS still lists the target and another delete
	// can stop it without removing it. Do not retry.
	ListedDeallocate Observation = "listed-deallocate"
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

// InstanceState is what the cloud shows of a pinned instance that its pool
// no longer lists.
type InstanceState string

const (
	// NotRead: the provider does not read the instance apart from its pool.
	NotRead InstanceState = ""
	// Terminated: the cloud is deleting the instance, has deleted it, or
	// knows no instance of that ID. Compute Engine calls a stopped instance
	// terminated: that one is Stopped here.
	Terminated InstanceState = "terminated"
	// The states of an instance that is not terminated: it can still run and
	// be billed.
	Pending    InstanceState = "pending"
	Running    InstanceState = "running"
	Stopping   InstanceState = "stopping"
	Stopped    InstanceState = "stopped"
	OtherState InstanceState = "in an unknown state"
	// Ending: the cloud is stopping the instance or deleting it, and does not
	// tell which. It is read again, and settles as one or the other.
	Ending InstanceState = "being stopped or deleted"
)

// Remains reports whether the instance was read and is not terminated.
func (s InstanceState) Remains() bool { return s != NotRead && s != Terminated }

// InstanceReader is implemented by a cloud.SuccessorProvider whose pool can
// stop listing an instance that still runs. It reads the pinned instance
// itself, without changing anything.
type InstanceReader interface {
	PinnedInstanceState(ctx context.Context, s cloud.Successor) (InstanceState, error)
}

// Finding is what an add-first delete found of the pinned instance when it
// removed nothing of its own.
type Finding int

const (
	// GroupUnlisted: the Auto Scaling group no longer lists the instance,
	// and no terminate was sent. A detached instance can still run.
	GroupUnlisted Finding = iota + 1
	// InstanceGroupUnlisted: the instance group no longer lists the
	// instance, and no delete was sent.
	InstanceGroupUnlisted
	// DeleteRefused: Compute Engine refused the delete. The call still
	// fails; it is a finding only once the group shows the replacement done.
	DeleteRefused
	// NoPoolMachine: the node pool lists no machine for the instance, no
	// delete was sent, and the pool is back to its size before the request.
	NoPoolMachine
	// TerminateDenied: Amazon EC2 Auto Scaling answered the terminate with
	// access denied. Told as DeleteRefused is.
	TerminateDenied
	// MachineDeleteRefused: Azure refused the delete of the machine at the
	// start of the operation. Told as DeleteRefused is.
	MachineDeleteRefused
)

// Refused reports whether f is a refused delete, told with the call's error.
func (f Finding) Refused() bool {
	return f == DeleteRefused || f == TerminateDenied || f == MachineDeleteRefused
}

// Intents tell the caller of an add-first delete what the call found when it
// removed nothing of its own. The provider keeps no record of an earlier
// call: only a caller that calls once for an operation may take a finding as
// the state before it.
type Intents struct {
	// Found runs, when set, with what the call found. A call that returns
	// nil after it removed nothing tells it; a refused delete is told with
	// the call's error.
	Found func(Finding)
	// Sent runs, when set, once the cloud has accepted the call's delete, also
	// when the call then fails. It does not run for a delete that was not
	// sent, that was refused or whose answer was lost.
	Sent func()
}

// TellSent runs Sent, when set, for the answer err to a delete.
func (i Intents) TellSent(err error) {
	if i.Sent != nil && (err == nil || errors.Is(err, ErrAccepted)) {
		i.Sent()
	}
}

// IntentsReplacer is implemented by a cloud.SuccessorProvider that tells the
// caller of ReplaceWithSuccessor when it removed nothing of its own.
type IntentsReplacer interface {
	ReplaceWithSuccessorIntents(ctx context.Context, s cloud.Successor, intents Intents) error
}
