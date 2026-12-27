// SPDX-License-Identifier: Apache-2.0

// Package removefirst describes what a built-in provider can establish about
// the original machine after a remove-first delete may have reached the cloud.
package removefirst

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// PoolRestriction describes a restriction established by the adapter.
// Reason is operator-facing and must not contain a provider diagnostic or the
// name of an instance: wrap the restriction to keep one for the log.
type PoolRestriction struct {
	Reason string
	// Notify asks for a hold notice before the node is disrupted.
	Notify bool
}

func (r *PoolRestriction) Error() string {
	return cloud.ErrRemoveFirstUnavailable.Error() + ": " + r.Reason
}
func (r *PoolRestriction) Unwrap() error { return cloud.ErrRemoveFirstUnavailable }

// KubeNeuronText marks the restriction's text as KubeNeuron's own
// (owntext.Own).
func (r *PoolRestriction) KubeNeuronText() {}

// ErrTagClearUnconfirmed follows a verified removal and a failed attempt
// to clear the pool tag. The provider may have applied the write.
var ErrTagClearUnconfirmed = errors.New("replacement tag clear not confirmed")

// ErrTargetChanged means the provider could not verify the target or
// its pool marker immediately before a name-based removal. Do not resend.
var ErrTargetChanged = errors.New("replacement target or pool marker changed")

// ErrRefused denotes an explicit rejection of the initial delete request.
var ErrRefused = errors.New("delete request refused")

// ErrPoolGone means a successful cluster read no longer lists the planned pool.
var ErrPoolGone = errors.New("node pool no longer exists")

// ErrDeleteSent is wrapped by the error of a delete request that was sent and
// not answered with a success: the cloud may have accepted it. An error
// without it, of a plan whose delete was not sent before, is a failed read.
var ErrDeleteSent = errors.New("the delete request was sent")

var (
	ErrAutoscaled   = errors.New("pool is autoscaled")
	ErrUnequalZones = errors.New("zones have different sizes")
	ErrChangedZones = errors.New("pool zones changed")
	// ErrChangedBeforeDelete is a pool that no longer fits the plan while the
	// machine is still in it: no size was to be restored yet.
	ErrChangedBeforeDelete = errors.New("pool changed before the machine left it")
)

// InstanceNotDeleted is the error of a plan past its delete whose pool no
// longer lists the instance, while the cloud does not show it deleted. State
// is what the cloud shows, or addfirst.NotRead when reading the instance
// failed with Cause. The caller continues the plan again while State is
// NotRead or addfirst.Ending; any other state needs an operator.
type InstanceNotDeleted struct {
	State addfirst.InstanceState
	Cause error
}

func (e *InstanceNotDeleted) Error() string {
	if e.State == addfirst.NotRead {
		return "the state of the old machine, which its pool no longer lists, could not be read"
	}
	return "the pool no longer lists the old machine, and it is not deleted: it is " + string(e.State)
}

func (e *InstanceNotDeleted) Unwrap() error {
	if e.State.Remains() && e.State != addfirst.Ending {
		return cloud.ErrNeedsOperator
	}
	return e.Cause
}

// KubeNeuronText marks the error's text as KubeNeuron's own (owntext.Own).
func (e *InstanceNotDeleted) KubeNeuronText() {}

type Observation string

const (
	Unknown     Observation = ""
	SameMachine Observation = "same-machine"
	// ListedDeallocate: AKS still lists the target and another delete
	// can stop it without removing it. Do not retry.
	ListedDeallocate Observation = "listed-deallocate"
	// Listed requires a matching live Kubernetes identity before retry.
	Listed          Observation = "listed"
	IdentityChanged Observation = "identity-changed"
	Deleting        Observation = "deleting"
	Deleted         Observation = "deleted"
)

// RefusedAfterGrow carries the verified pre-delete size of a fixed AKS pool.
// CurrentSize is zero if the post-refusal read could not confirm that size.
type RefusedAfterGrow struct {
	Cause       error
	GrownSize   int32
	CurrentSize int32
}

func (e *RefusedAfterGrow) Error() string { return e.Cause.Error() }
func (e *RefusedAfterGrow) Unwrap() error { return e.Cause }

// PhaseGrowing is a targeted delete whose fixed-size pool is being grown by
// one first: the record holds the size before and the absolute target.
const PhaseGrowing = "growing"

// Grow is what a provider records before it grows a fixed-size pool by one
// for a replacement. Target is absolute: a resumed replacement compares the
// pool with it and never adds one to a size read again.
type Grow struct {
	Snapshot string // Provider membership saved before growth and updated before deletion.
	Pool     string
	Machine  string
	Before   int32
	Target   int32
	// Marker is the pool tag value the grow writes with the new size.
	// A read with only Pool and Machine asks to recover a grow from the tag.
	Marker string
}

// Intents are the callbacks a provider runs before each change it sends.
// An error from one stops the replacement before that change.
type Intents struct {
	// Grow runs before a fixed-size pool is grown; nil grows without it.
	Grow func(Grow) error
	// DeferSettlement leaves the tag for the controller to clear after it confirms deletion.
	DeferSettlement bool
	// Resume passes the latest pool evidence to the
	// caller for recording with the delete, without requesting a new grow.
	Resume func(Grow)
	// Delete runs before the machine's delete is sent.
	Delete func(pool, machine, successor string) error
	// Gone runs when the machine is found already gone and the replacement
	// returns finished without a delete of this call's: none was sent, or
	// the cloud refused it because the machine no longer existed. A machine
	// an earlier call deleted reads the same here; the caller, which records
	// each delete before it is sent, tells the two apart.
	Gone func()
	// Ending runs when the cloud took this call's delete but answered that
	// the machine was already being deleted, or deleted, before it.
	Ending func()
}

// GrowState is what a provider reads back about a recorded grow.
type GrowState string

const (
	// GrowUnknown: the pool is busy or could not be read; wait.
	GrowUnknown GrowState = ""
	// GrowNotApplied: no marker and the size before; nothing changed yet.
	GrowNotApplied GrowState = "not-applied"
	// GrowApplied: the marker, the target size and as many machines.
	GrowApplied GrowState = "applied"
	// GrowChanged: anything else; never grown again.
	GrowChanged GrowState = "changed"
)

// GrowObservation is a read of a recorded grow. Size is the pool's node count
// when it was read from a settled pool, zero otherwise.
type GrowObservation struct {
	Snapshot string // Membership with the new machine pinned on recovery.
	// Marker is the matching tag recovered on a read without a grow intent.
	Marker string
	State  GrowState
	Size   int32
	Detail string
}

// SettleResult is what finishing a grown pool after its machine is gone
// found: Size is the count read, Before the size the marker recorded.
type SettleResult struct {
	// Confirmed is the provider's positive settlement verdict. A lost tag-clear
	// response can be confirmed by membership without another write.
	Confirmed    bool
	Size, Before int32
	// Extra is true when the pool was read settled at one node more than
	// before: the delete went through and the pool did not shrink.
	Extra bool
	// Untagged is true when the pool's replacement tag was removed.
	Untagged bool
}

// State keys a provider writes on a plan that sets a pool's size back: the
// name of the resize operation it sent, and what showed the plan done.
// EvidenceFinalState is a pool found at its size without the resize
// operation's own report.
const (
	StateResizeOperation = "operation"
	// StateSize is the node count per zone the pool is set back to.
	StateSize = "size"
	// StateGroups lists the pool's zonal groups at planning, separated by commas.
	StateGroups        = "groups"
	StateEvidence      = "evidence"
	EvidenceOperation  = "operation"
	EvidenceFinalState = "final-state"
)

// ResizeMaySend reports whether continuing the plan may send the resize: it
// is recorded as resizing and no resize operation is recorded yet. A resize
// whose answer was lost is sent again only if the pool still shows nothing
// of it.
func ResizeMaySend(plan cloud.RemoveFirstPlan) bool {
	return plan.Phase == cloud.RemoveFirstResizing && plan.State[StateResizeOperation] == ""
}

// PoolSize is a pool's node count read from the cloud, and the count it had
// when the plan was made.
type PoolSize struct {
	Current, Planned int32
}

// Deadline is how long after its plan a remove-first operation may go on.
const Deadline = time.Hour

// DeleteMaySend reports whether the plan's delete may still be sent at now. A
// plan past its Deadline goes to an operator, so no delete may start then; one
// accepted earlier shows in the pool without being sent again.
func DeleteMaySend(plan cloud.RemoveFirstPlan, now time.Time) bool {
	return now.Sub(plan.PlannedAt) <= Deadline
}

// WaitForPool is plan as a provider returns it when its delete was not sent on
// this read: no zone lists fewer machines than planned, but the pool is still
// changing or does not list exactly the planned ones. The plan stays open and
// the next pass reads the pool again.
func WaitForPool(plan cloud.RemoveFirstPlan) cloud.RemoveFirstPlan {
	state := make(map[string]string, len(plan.State)+1)
	maps.Copy(state, plan.State)
	state[types.RemoveFirstDeleteWaitsFor] = "the pool to stop changing and to list exactly the planned machines"
	plan.State = state
	return plan
}

type noSendKey struct{}

// WithoutSend marks a continuation that may read and record but must not
// send a resize: the caller holds it.
func WithoutSend(ctx context.Context) context.Context {
	return context.WithValue(ctx, noSendKey{}, true)
}

// MaySend reports whether a continuation may send a resize.
func MaySend(ctx context.Context) bool {
	held, _ := ctx.Value(noSendKey{}).(bool)
	return !held
}

// PlannedTotal reads the original node count from the saved GKE plan.
// A hand-over need not read the pool again just to name this count.
func PlannedTotal(plan cloud.RemoveFirstPlan) (int32, bool) {
	n, err := strconv.ParseInt(plan.State[StateSize], 10, 32)
	groups := plan.State[StateGroups]
	if err != nil || n <= 0 || groups == "" {
		return 0, false
	}
	zones := int64(strings.Count(groups, ",") + 1)
	if zones > math.MaxInt32/n {
		return 0, false
	}
	return int32(n * zones), true
}

// PlannedSize is the size a plan sets its pool back to, for the audit; empty
// when the plan has none on record.
func PlannedSize(plan cloud.RemoveFirstPlan) string {
	n, err := strconv.ParseInt(plan.State[StateSize], 10, 32)
	switch {
	case err != nil || n < 0:
		return ""
	case n == 1:
		return "1 node per zone"
	}
	return fmt.Sprintf("%d nodes per zone", n)
}
