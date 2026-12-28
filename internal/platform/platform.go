// SPDX-License-Identifier: Apache-2.0

// Package platform abstracts where the GPU nodes live. A Platform answers
// two questions: which nodes/GPUs exist (inventory), and how to move
// workloads off a node (cordon/drain). Executing commands ON a node is a
// separate concern — see internal/actuator.
//
// Shipped implementations: kubernetes (node informer + eviction API) and
// baremetal (inventory file + agent self-registration, pluggable drain
// hook). Slurm, VM, and cloud platforms implement the same interface.
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/topology"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// CloudNodeObserver reads a live Kubernetes/cloud identity for incident pins.
// Missing identity is an error, never permission to target the current node.
type CloudNodeObserver interface {
	CloudNode(context.Context, string) (cloud.NodeRef, error)
}

// NodeDeletionObserver is a CloudNodeObserver whose live read also says
// whether Kubernetes is deleting the Node: it has a deletion timestamp and
// waits only for its finalizers. cloud.NodeRef, a published contract, has no
// field for it.
type NodeDeletionObserver interface {
	CloudNodeObserver
	CloudNodeDeleting(context.Context, string) (ref cloud.NodeRef, deleting bool, err error)
}

// ErrNodeNotFound is in the chain of a CloudNode error when the Kubernetes
// API answered the live read that no Node of the name exists. Any other
// error says nothing about whether the Node exists.
var ErrNodeNotFound = errors.New("no node of that name exists")

// ErrCloudNotAsked is in the chain of a guarded cloud operation's error when
// the operation was refused before the provider was called: nothing was done
// to the machine.
var ErrCloudNotAsked = errors.New("the cloud provider was not asked")

// CordonReadError marks a failed live Node read before adding or removing
// a cordon owner. Any earlier patch in the same call was rejected.
type CordonReadError struct {
	Node    string
	Release bool
	Err     error
}

func (e *CordonReadError) Error() string {
	if e.Release {
		return "reading " + e.Node + " before releasing its cordon: " + e.Err.Error()
	}
	return "reading " + e.Node + " before cordoning it: " + e.Err.Error()
}
func (e *CordonReadError) Unwrap() error { return e.Err }

// ErrNodeChangeRefused is in the chain of the error of a change to a Node's
// cordon or its bookkeeping (CordonForOwner, ReleaseCordonOwners, the cordon
// janitor's marks and clean-ups), or to its degraded taint or that taint's
// bookkeeping (ApplyDegradedTaint, RemoveDegradedTaint,
// UpdateDegradedTaintOwners, MarkDegradedTaintUnknown,
// TaintNotice, ClearDegradedTaintRecords), when the Kubernetes
// API answered the write itself and did not take it: it refused it (an
// admission policy, a webhook, missing rights), or the Node changed under every
// attempt. A failed read, a timeout or a server error is not one: they say
// nothing about whether the write would be taken.
var ErrNodeChangeRefused = errors.New("the Kubernetes API did not take the change to the node")

// NodeChangeRefused names the node of a refused change when one call changes
// several nodes. Err has ErrNodeChangeRefused in its chain.
type NodeChangeRefused struct {
	Node string
	Err  error
}

func (e NodeChangeRefused) Error() string { return "node " + e.Node + ": " + e.Err.Error() }
func (e NodeChangeRefused) Unwrap() error { return e.Err }

// NodeTurns says for a call that changes several nodes which of them it
// changes now. When try is false the call leaves the node as it is and goes on
// with the next one; otherwise done gets the outcome of the node's change.
type NodeTurns func(node string) (try bool, done func(error))

type nodeTurnsKey struct{}

// WithNodeTurns has ClearUnknownCordonsReleasedByHand and
// ClearDegradedTaintRecords ask turns before they change a node.
func WithNodeTurns(ctx context.Context, turns NodeTurns) context.Context {
	return context.WithValue(ctx, nodeTurnsKey{}, turns)
}

// NodeTurn asks the NodeTurns of ctx about node. Without one every node is
// changed.
func NodeTurn(ctx context.Context, node string) (try bool, done func(error)) {
	turns, _ := ctx.Value(nodeTurnsKey{}).(NodeTurns)
	if turns == nil {
		return true, func(error) {}
	}
	return turns(node)
}

// CloudNotAsked marks err as a refusal before the provider was called. Its
// message stays err's.
func CloudNotAsked(err error) error { return cloudNotAsked{err} }

type cloudNotAsked struct{ err error }

func (e cloudNotAsked) Error() string        { return e.err.Error() }
func (e cloudNotAsked) Unwrap() error        { return e.err }
func (e cloudNotAsked) Is(target error) bool { return target == ErrCloudNotAsked }

// GuardedNodeRecycler never resolves a mutation target from a name alone.
// Eligibility is advisory; each mutation repeats the checks against its pin.
type GuardedNodeRecycler interface {
	CloudNodeObserver
	RecoveryEligibility(context.Context, cloud.NodeIdentity) (cloud.RecoveryEligibility, error)
	RecyclePinnedNode(context.Context, cloud.NodeIdentity) error
	ReplacePinnedNode(context.Context, cloud.NodeIdentity) error
}

// NamedNodeReplacer is ReplacePinnedNode that also returns the providerID of
// the instance that joined the node's pool for the replacement, when the
// provider can tell; "" when it cannot.
type NamedNodeReplacer interface {
	ReplacePinnedNodeNamed(context.Context, cloud.NodeIdentity) (string, error)
}

// NodeEventType describes an inventory change.
type NodeEventType string

const (
	NodeAdded   NodeEventType = "added"
	NodeUpdated NodeEventType = "updated"
	NodeRemoved NodeEventType = "removed"
)

// NodeEvent is an inventory change notification from WatchNodes.
type NodeEvent struct {
	Type NodeEventType
	Node types.Node
}

// DrainUsePodGracePeriod tells Drain to leave each pod's own
// terminationGracePeriodSeconds alone, clamping only where the step's own
// deadline cannot accommodate it. DeleteOptions.GracePeriodSeconds overrides
// the pod spec in BOTH directions, so any concrete value here silently
// truncates a workload that asked for longer.
//
// It is also the ZERO VALUE of DrainOptions.GracePeriod, on purpose: an
// explicit 0 means "SIGKILL immediately", and that must never be what a
// caller gets by writing DrainOptions{Timeout: x} and thinking about the
// timeout. The most destructive eviction possible should require saying so.
const DrainUsePodGracePeriod = 0

// DrainOptions controls workload eviction during a drain.
type DrainOptions struct {
	// Timeout bounds the whole drain; expiry fails the playbook step.
	Timeout time.Duration
	// Force evicts workloads that lack a controller/manager.
	Force bool
	// GracePeriod overrides the workload's own termination grace period when
	// POSITIVE. Zero (the default) leaves the pod's own period in place — see
	// DrainUsePodGracePeriod. There is deliberately no way to express
	// "SIGKILL immediately" here; nothing in this product wants it.
	GracePeriod time.Duration
}

// Workload is a schedulable unit running on a node (a pod, a job, ...).
//
// It carries a map, so it is not comparable with ==; callers that need a key
// use Namespace/Name (and UID where an object instance matters).
type Workload struct {
	Name      string
	Namespace string
	Kind      string
	// UsesGPU marks workloads holding GPU resources (used by XID 94
	// targeted restarts).
	UsesGPU bool
	// DrainExclusion says whether Drain leaves this workload alone, and why.
	// The zero value is evictable. The platform that implements Drain fills
	// it from the same rule its Drain applies, so a caller deciding what a
	// drain will touch (checkpoint coordination) asks DrainEligible rather
	// than repeating that rule.
	DrainExclusion DrainExclusion
	// UID identifies the exact object instance as listed. A restarted pod is a
	// new object with a new UID: anything decided about this instance, such as
	// a checkpoint request, must be re-checked against it and never inherited
	// by its replacement. Empty on platforms that have no object identity.
	UID string
	// Annotations is a snapshot of the object's annotations at listing time,
	// which is what the checkpoint protocol reads to learn whether a workload
	// opted in and how long it asked for. It is a defensive copy: mutating it
	// touches nothing the platform holds. Nil when the platform has none.
	Annotations map[string]string
	// Node is the node the workload was listed on, so a checkpoint request to
	// a group peer on another node can be confined to that node. Empty on
	// platforms without node identity; NodeWorkloads callers may assume the
	// node they asked for.
	Node string
	// ResourceClaims names the Dynamic Resource Allocation claims, in the
	// workload's namespace, that its pod uses. Left empty for node
	// infrastructure (see UsesGPU) and on platforms without DRA.
	ResourceClaims []string
	// UnrecordedClaims names the pod's claim entries (spec.resourceClaims[].name)
	// made from a claim template whose claim is not recorded yet, so the step
	// that reads the claims cannot take them as no claim and can name them.
	UnrecordedClaims []string
}

// ClaimReadError says why a workload's resource claim could not be read. Its
// text is KubeNeuron's own; the API's error is in Err, for the log only.
type ClaimReadError struct {
	Claim  string
	Reason string
	Err    error
}

func (e *ClaimReadError) Error() string {
	return fmt.Sprintf("resource claim %q could not be read (%s)", e.Claim, e.Reason)
}

func (e *ClaimReadError) Unwrap() error { return e.Err }

// DrainExclusion is the reason a Drain skips a workload. It is the
// platform-neutral spelling of what `kubectl drain` decides per pod, carried
// on the listing so the decision is made once, by the platform, and read by
// everything that needs to know what a drain will and will not touch.
type DrainExclusion string

const (
	// DrainEvictable is the zero value: Drain evicts this workload.
	DrainEvictable DrainExclusion = ""
	// DrainExclusionTerminal: the workload has already finished (for a pod:
	// phase Succeeded or Failed). Nothing is left to evict.
	DrainExclusionTerminal DrainExclusion = "terminal"
	// DrainExclusionInfrastructure: the workload belongs to the node rather
	// than to a tenant (for a pod: a mirror pod or a DaemonSet pod) and is
	// never evicted, forced or not.
	DrainExclusionInfrastructure DrainExclusion = "infrastructure"
	// DrainExclusionUnmanaged: nothing would recreate the workload (for a
	// pod: no controller). Drain leaves it alone unless DrainOptions.Force
	// is set, in which case it is destroyed outright.
	DrainExclusionUnmanaged DrainExclusion = "unmanaged"
)

// Eligible reports whether a Drain with the given force setting evicts a
// workload carrying this exclusion. This is THE rule: a platform's Drain and
// anything predicting it call this same function.
func (e DrainExclusion) Eligible(force bool) bool {
	switch e {
	case DrainEvictable:
		return true
	case DrainExclusionUnmanaged:
		return force
	}
	return false
}

// DrainEligible reports whether a Drain with the given force setting would
// evict w. See DrainExclusion.Eligible.
func (w Workload) DrainEligible(force bool) bool {
	return w.DrainExclusion.Eligible(force)
}

// Checkpoint returns the checkpoint package's view of the workload. The two
// types stay separate so that package never depends on this one.
func (w Workload) Checkpoint() checkpoint.Workload {
	return checkpoint.Workload{
		Namespace:   w.Namespace,
		Name:        w.Name,
		UID:         w.UID,
		Annotations: w.Annotations,
	}
}

// Platform is the per-environment implementation of inventory and workload
// control.
type Platform interface {
	// Name is the platform identifier: "kubernetes", "baremetal", ...
	Name() string

	// ListNodes returns the current GPU node inventory.
	ListNodes(ctx context.Context) ([]types.Node, error)
	// WatchNodes streams inventory changes until ctx is done.
	// Implementations that cannot watch may return a channel that only
	// closes on ctx.Done().
	WatchNodes(ctx context.Context) (<-chan NodeEvent, error)

	// Cordon marks a node unschedulable. Reason lands in the node's
	// annotation/labels where supported.
	//
	// Prefer CordonForOwner. This one takes no owner, so it cannot participate
	// in the count that keeps a node down while another remediation is still
	// working on it; it remains for callers that genuinely act on the node
	// rather than on behalf of an incident.
	Cordon(ctx context.Context, node string, reason string) error
	// Uncordon makes the node schedulable again. See Cordon: prefer
	// ReleaseCordonOwners, which cannot release a node somebody else holds.
	Uncordon(ctx context.Context, node string) error

	// CordonForOwner and ReleaseCordonOwners are REQUIRED, not an optional
	// capability a platform may skip.
	//
	// They used to be an optional interface with a fallback to the unguarded
	// pair above, and the fallback silently reintroduced the P0 they exist to
	// prevent: with several GPUs per node, two incidents can hold one machine,
	// and the first to finish handed it back while the other was still
	// resetting a GPU on it. A platform that simply did not implement the
	// optional interface got that behaviour with nothing to notice — a new
	// adapter would compile, pass its tests, and be wrong only in production.
	//
	// Putting them here makes forgetting a compile error instead.

	// CordonForOwner cordons the node on behalf of one remediation, adding
	// owner to the node's owner set. It is idempotent: an owner already in the
	// set is not added twice, and any original-state snapshot is written only
	// by the first owner, never overwritten by a later one.
	CordonForOwner(ctx context.Context, node, owner, reason string) error
	// ReleaseCordonOwners removes the named owners and reports whether that
	// emptied the set — released is true only when the node was actually
	// returned to service, and remaining counts the holders left. Removing an
	// owner that is not there is a no-op, not an error: steps are retried and
	// replayed.
	ReleaseCordonOwners(ctx context.Context, node string, owners []string) (released bool, remaining int, err error)
	// Drain evicts workloads from the node.
	Drain(ctx context.Context, node string, opts DrainOptions) error

	// NodeWorkloads lists workloads currently on the node.
	NodeWorkloads(ctx context.Context, node string) ([]Workload, error)
	// EvictWorkload reports whether the eviction was accepted. A workload
	// that is already gone returns false and no error.
	EvictWorkload(ctx context.Context, w Workload) (accepted bool, err error)
	// WaitWorkloadsGone returns once none of ws is left on the node, and
	// fails when ctx ends first.
	WaitWorkloadsGone(ctx context.Context, node string, ws []Workload) error
	// ClaimsHoldGPU reports whether one of w's resource claims is allocated
	// a device of an accelerator driver. It fails with a *ClaimReadError
	// when a claim cannot be read.
	ClaimsHoldGPU(ctx context.Context, w Workload) (bool, error)
}

// CordonedNode is a node this product cordoned, with the reason it recorded.
type CordonedNode struct {
	Name   string
	Reason string
	// Owners lists every remediation currently holding this node cordoned, as
	// recorded by Platform.CordonForOwner. Empty means the platform does
	// not track ownership, or the node carries a cordon placed by a build that
	// predates the owner set — in both cases the single Reason above is the only
	// thing linking the node to whatever took it out of service.
	//
	// It exists because Reason cannot answer the janitor's question on a
	// multi-GPU node. Incidents are per (target, class), so two of them can be
	// remediating two GPUs of one machine at once, and only one of their reasons
	// fits in the annotation. The janitor then evaluated one incident and could
	// not see the other: an abandoned cordon whose reason had been overwritten
	// was never released, and a live one whose reason happened to be on the node
	// was.
	Owners []string
	// Held is set once the janitor has decided a human owns this cordon. It
	// survives the incident row, which retention eventually prunes.
	//
	// It is NODE-scoped, so it can only be trusted on a node with a single
	// holder — an untracked cordon. Ask HeldBy instead of reading it.
	Held bool
	// HeldOwners lists the individual holds a human has taken charge of. It is
	// the owner-set counterpart of Held and exists because Held cannot be
	// answered per hold on a shared cordon.
	//
	// A node-scoped mark says "a human owns this cordon" about the whole machine,
	// and it is the one thing that stops the janitor releasing a hold whose
	// incident row retention has swept. One halted remediation therefore answered
	// that question with "yes" for every OTHER remediation on the same node: an
	// abandoned hold beside it could never be dropped, the owner set could never
	// empty, and the mark blocking it is only cleared when the set DOES empty.
	// The node deadlocked out of the fleet, with no incident row left to explain
	// why and no stuck-cordon notification, because the incident behind the
	// surviving hold was gone.
	HeldOwners []string
	// PendingUnknown identifies unaccepted notices by owner.
	PendingUnknown map[string]string
}

// Tracked reports whether this cordon is reference-counted — whether the
// platform recorded an owner set for it, as opposed to a cordon placed by a
// build that predates them, or by a platform that cannot count holders.
//
// It is one predicate rather than a `len(node.Owners) > 0` at each call site
// because the three questions below have to agree about the same node: which
// holds exist, which of them a human owns, and which release path applies.
func (n CordonedNode) Tracked() bool { return len(n.Owners) > 0 }

// Holds lists every remediation to decide about on this node.
//
// An untracked cordon names its single holder by the reason it wrote, which is
// exactly what a legacy owner is, so callers get one shape for both and cannot
// judge a shared cordon by whichever incident happened to cordon last.
func (n CordonedNode) Holds() []string {
	if n.Tracked() {
		return n.Owners
	}
	return []string{LegacyCordonOwner(n.Reason)}
}

// HeldBy reports whether a human has taken charge of ONE hold on this node.
//
// The node-scoped Held mark answers for the whole machine, so it is only
// consulted where it cannot be wrong: an untracked cordon has exactly one
// holder. On a counted cordon the answer must name the hold, or a verdict about
// one remediation strands every other hold on the node forever.
func (n CordonedNode) HeldBy(owner string) bool {
	if !n.Tracked() {
		return n.Held
	}
	return slices.Contains(n.HeldOwners, owner)
}

// LegacyCordonOwnerPrefix marks an owner-set entry that stands in for a cordon
// placed before this product tracked cordon ownership. Such a cordon identifies
// itself only by the reason it wrote, so the reason IS the owner name, and this
// prefix says so rather than letting it be mistaken for an incident ID.
//
// It is what keeps an upgrade honest. A node cordoned by the running build
// carries a reason and no owner set; the first owner to join afterwards seeds
// the set with the entry below, so the incident that is still remediating that
// node cannot be forgotten and released out from under by the newcomer.
const LegacyCordonOwnerPrefix = "legacy-reason:"

// LegacyCordonOwner names the pre-upgrade holder of a cordon by its reason.
func LegacyCordonOwner(reason string) string { return LegacyCordonOwnerPrefix + reason }

// UnownedCordonOwner is the owner-set entry of a cordon taken without naming
// an owner, as the bare-metal Cordon does. No incident stands behind it.
const UnownedCordonOwner = "kubeneuron:unowned"

// CordonJanitor is implemented by platforms that can report the nodes this
// product cordoned.
//
// A playbook that dies between its cordon and its uncordon leaves the node
// unschedulable with nothing left running to notice. That was measured: a reboot
// interrupted its own controller, and the node stayed cordoned until a human
// looked. Listing them lets the controller reconcile that residue instead of
// depending on every failure path remembering to clean up after itself.
type CordonJanitor interface {
	CordonedNodes(ctx context.Context) ([]CordonedNode, error)
	// UncordonIfReason releases a cordon only if the node still carries the
	// reason the caller decided on, reporting whether it did.
	//
	// The listing above is served from a cache, and a stale entry is not a
	// missed cordon — it is a cordon that has since been REPLACED. A node that
	// resolved and immediately faulted again is cordoned by a new incident
	// while the old reason is still in the cache, and releasing on that basis
	// hands the scheduler a machine in the middle of its own drain. The check
	// has to happen against the live object, at the moment of the write.
	UncordonIfReason(ctx context.Context, node, expectedReason string) (released bool, err error)
	// MarkCordonHeldIfReason records on the node that a human owns this cordon, so a
	// later pass cannot mistake an unreadable incident for a resolved one.
	// Reason-scoped for the same reason its sibling above is: the listing it
	// is called from comes from the informer cache, and a stale entry is not a
	// missed cordon but a cordon that has since been REPLACED. Stamping the
	// held mark from a decision made about incident A onto incident B's live
	// cordon is worse than doing nothing, because the mark deliberately
	// OUTLIVES the incident row — when B's row is pruned the janitor sees the
	// mark and keeps the node cordoned forever.
	MarkCordonHeldIfReason(ctx context.Context, node, expectedReason string) (marked bool, err error)
	// MarkCordonHeldIfOwner records that a human owns one exact counted hold.
	//
	// Every platform now has counted CordonForOwner/ReleaseCordonOwners
	// operations, so a janitor that can list a counted cordon must be able to
	// persist the corresponding per-owner handoff. Falling back to a
	// node-reason mark is unsafe: on a shared cordon the reason belongs to the
	// most recent holder, not necessarily to the holder the janitor judged.
	MarkCordonHeldIfOwner(ctx context.Context, node, owner string) (marked bool, err error)
}

// CordonOwnership is implemented by platforms that can hold ONE node cordoned on
// behalf of SEVERAL remediations at once.
//
// A node has many GPUs and an incident is per (target, class), so two GPUs on
// one machine can be remediated concurrently. Cordon/Uncordon cannot express
// that: the state is one reason and one restore snapshot, the second cordon
// overwrites the first, and the first playbook's uncordon then hands the whole
// machine back to the scheduler while the other incident is still working —
// tenant work lands on a node whose GPU is about to be reset. It also restores
// from whichever snapshot survived, so a human's `kubectl cordon` and their
// karpenter.sh/do-not-disrupt pin can be wiped by an incident that never saw
// them.
//
// The fix is a reference count that lives on the node: each remediation joins an
// owner set, the original state is snapshotted once by whoever joins first, and
// the node is put back only when the LAST owner leaves. Every write is a
// compare-and-swap against the value that was read, so two controllers racing
// cannot both win.
//
// The two mutation methods are declared on Platform, not here: every adapter
// must count holders, and a new one cannot opt out of it. This interface
// therefore carries only what is genuinely OPTIONAL on top of that — recording
// a human's verdict against one hold — and embeds Platform so a caller that
// needs ownership semantics still gets the whole contract from one name.
//
// They were declared in both for a while, which is the same duplication this
// codebase keeps finding in its predicates: two places stating one rule, free
// to drift.
type CordonOwnership interface {
	Platform
	// MarkCordonHeldIfOwner records that a human owns THIS HOLD, but only while
	// owner is still in the node's owner set. The mark it writes is reported back
	// as CordonedNode.HeldOwners and must name the hold, not the node.
	//
	// It is the owner-set counterpart of MarkCordonHeldIfReason and exists
	// because that one cannot be reached on a shared cordon: the reason
	// annotation belongs to whichever incident cordoned LAST, so a decision made
	// about any other owner never matches it, the held mark is never written,
	// and once retention prunes that incident's row the janitor sees an
	// unexplained owner and puts a node a human took charge of back into
	// service.
	//
	// Naming the hold is what keeps the other direction safe. A node-scoped mark
	// answers "does a human own this?" with "yes" for every other remediation on
	// the machine too, so an abandoned hold beside a halted one can never be
	// dropped and the node never returns to the fleet.
	MarkCordonHeldIfOwner(ctx context.Context, node, owner string) (marked bool, err error)
}

// UnknownCordonKeeper is implemented by platforms that can keep a cordon whose
// incident the controller's store has no record of, and hand it to a human.
//
// A missing incident row is not evidence that the remediation finished. A
// controller reinstalled with a new store, or started on a backup taken before
// the incident opened, knows none of the cordons the old one placed, and
// releasing them returned machines with real faults to the scheduler. The
// janitor keeps them instead, marks them held, and tells a person once.
type UnknownCordonKeeper interface {
	// MarkCordonUnknownIfOwner records on the node that owner holds the cordon
	// for an incident the store does not know, and marks that hold held. It
	// writes the pending notice token in the same patch. It returns true
	// only for a new record. owner is an owner-set entry, or the legacy
	// owner of an untracked cordon.
	MarkCordonUnknownIfOwner(ctx context.Context, node, owner, token string) (marked bool, err error)
	// ClearUnknownCordonsReleasedByHand removes the cordon bookkeeping from
	// nodes a human has uncordoned after MarkCordonUnknownIfOwner kept them, so
	// one `kubectl uncordon` returns the node to service. It removes
	// karpenter.sh/do-not-disrupt only when KubeNeuron set it and the node
	// carries no takeover. It reports the nodes it cleaned. A node whose
	// change the Kubernetes API refused does not stop the others; its refusal
	// is in the returned error as a NodeChangeRefused.
	ClearUnknownCordonsReleasedByHand(ctx context.Context) ([]string, error)
	// CordonNotice checks that the hold and token are still current. On
	// acceptance it removes only this token, never the hold.
	CordonNotice(ctx context.Context, node, owner, token string, accepted bool) (bool, error)
}

// HandUncordonReleaser is implemented by platforms that can tidy a node a
// human returned to service while KubeNeuron still records holds on it.
//
// The janitor lists cordoned nodes only. After `kubectl uncordon`, the hold of
// an incident that ended without its own uncordon step stayed on the node for
// good, with KubeNeuron's Karpenter pin, and the next incident to cordon the
// node joined it and kept the node cordoned after its own release.
type HandUncordonReleaser interface {
	// UncordonedByHand lists the schedulable nodes that still record
	// KubeNeuron holds, read as CordonedNodes reads a cordoned node.
	UncordonedByHand(ctx context.Context) ([]CordonedNode, error)
	// DropHoldsUncordonedByHand removes owners from the holds recorded on a
	// schedulable node and reports whether it wrote. When no hold is left it
	// removes all of KubeNeuron's cordon annotations, and
	// karpenter.sh/do-not-disrupt when the restore record says KubeNeuron set
	// it and the node carries no takeover. It never changes whether the node
	// is schedulable, and writes nothing to a node that is unschedulable
	// again.
	DropHoldsUncordonedByHand(ctx context.Context, node string, owners []string) (bool, error)
}

// DegradedTaintOwnership is implemented by platforms that record on the node
// which incidents put the degraded taint there.
//
// The janitor used to remove the taint from any node with no open incident.
// On a controller with a new store, or one restored from an older backup, no
// incident is open, so every taint the old store had placed went, including
// those on nodes with a real fault. With the owners on the node, the janitor
// removes a taint only when the store knows every incident that placed it, and
// keeps the rest for a human.
type DegradedTaintOwnership interface {
	// UpdateDegradedTaintOwners adds and drops recorded owners. It is a no-op
	// on a node without the taint or when nothing would change. Removing the
	// taint also removes the record.
	UpdateDegradedTaintOwners(ctx context.Context, node string, add, drop []string) error
	// DegradedTaintOwners reads the node's recorded owners, from the node
	// cache when there is one. recorded is false
	// for a taint placed by a build that did not record them. unknown is true
	// once MarkDegradedTaintUnknown has kept the taint.
	DegradedTaintOwners(ctx context.Context, node string) (owners []string, recorded, unknown bool, pending string, err error)
	// MarkDegradedTaintUnknown records that the taint is kept for an incident
	// the store has no record of. It reports true only when it wrote the
	// record and the pending notice token now.
	MarkDegradedTaintUnknown(ctx context.Context, node, token string) (marked bool, err error)
	// TaintNotice checks the live taint and token, removing only the
	// token on acceptance.
	TaintNotice(ctx context.Context, node, token string, accepted bool) (bool, error)
	// ClearDegradedTaintRecords removes the owner and unknown records from
	// nodes that no longer carry the taint, such as after a human removed a
	// kept one. It reports the nodes it cleaned. A completed pass returns
	// nil or only NodeChangeRefused values naming the affected nodes,
	// joined when needed. Any other error can mean the pass stopped early.
	ClearDegradedTaintRecords(ctx context.Context) ([]string, error)
}

// NodeTainter is implemented by platforms whose scheduler can be told to
// prefer other nodes.
//
// It is deliberately separate from Cordon. A cordon is a decision — this node
// is not fit, take it out of service — made after evidence and undone
// deliberately. This is a hint attached to the mere EXISTENCE of an open
// incident: the node may still be perfectly usable, nothing running on it is
// touched, and the only effect is that the scheduler stops adding to the pile
// while the incident is worked. Both are opt-in and both must be removable
// without the process that applied them.
type NodeTainter interface {
	// ApplyDegradedTaint marks the node degraded with the given value and
	// effect. It must be idempotent and must not disturb taints it does not
	// own.
	ApplyDegradedTaint(ctx context.Context, node, value, effect string) error
	// RemoveDegradedTaint clears the mark. Safe on a node that carries none.
	RemoveDegradedTaint(ctx context.Context, node string) error
	// DegradedTaintedNodes lists the nodes currently carrying the mark.
	//
	// It exists for the same reason CordonJanitor does: the marks live on the
	// cluster, not in this process's memory, so a controller that died between
	// applying one and closing its incident must be able to find it again. A
	// taint nobody will ever come back for is worse than no taint at all.
	DegradedTaintedNodes(ctx context.Context) ([]string, error)
}

// JournalLabeler is implemented by platforms that choose the agent's
// journal mount through a node label.
type JournalLabeler interface {
	// JournalNodes reads every node with what the journal label needs: its
	// OS image, labels, current label value, and whether a journal-variant
	// agent Pod of the installation in namespace has waited on it without
	// starting its container. Without an installation it reads no Pod.
	JournalNodes(ctx context.Context, namespace, installation string) ([]JournalNode, error)
	// SetJournalDir sets the label to dir, or removes it when dir is empty.
	SetJournalDir(ctx context.Context, node, dir string) error
}

// JournalNode is one node as the journal label sees it.
type JournalNode struct {
	Name string
	// UID identifies the node object: a node recreated with the same name
	// is a new machine.
	UID        string
	OSImage    string
	ProviderID string
	Labels     map[string]string
	// Dir is the current kubeneuron.io/journal-dir value, empty when absent.
	Dir string
	// Accelerator is true when the node advertises an accelerator resource.
	Accelerator bool
	// WaitingSince is when the node's journal-variant agent Pod was
	// scheduled, while it has not started its container. Zero otherwise.
	WaitingSince time.Time
}

// InstanceRecycler drives the cloud instance behind a node. It is satisfied by
// any cloud provider (pkg/cloud) and injected into the platform, so the
// platform stays free of any cloud SDK and of any provider's providerID scheme.
//
// The provider owns the node -> instance-ID mapping: each cloud writes its
// Kubernetes providerID in its own format, so InstanceID parses it on the
// provider side and the platform never learns what any provider's providerID
// scheme looks like.
type InstanceRecycler interface {
	// InstanceID extracts the cloud instance ID from a node's providerID using
	// the provider's own scheme. An unparseable or foreign providerID fails
	// closed with an error, so a step never recycles the wrong instance.
	InstanceID(providerID string) (string, error)
	// CheckRecycle reports whether Recycle can work for this exact instance
	// (capabilities are provider-scoped, viability is instance-scoped). A
	// definitive no wraps cloud.ErrRecycleNotViable.
	CheckRecycle(ctx context.Context, instanceID string) error
	// Recycle stops and starts the instance, reinitializing the GPU passthrough.
	Recycle(ctx context.Context, instanceID string) error
	// Replace terminates the instance for the autoscaler to replace.
	Replace(ctx context.Context, instanceID string) error
}

// NodeRecycler is implemented by platforms that can recycle or replace the
// cloud instance behind a GPU node.
//
// It is the cloud-native stand-in for a hardware GPU reset where the guest has
// no PCI reset for the device. Recycling (stop/start) reinitializes the GPU passthrough on the same
// node; replacing (terminate) hands the node to the autoscaler. Both are driven
// by the controller, never the agent, because the agent dies with its node.
type NodeRecycler interface {
	// CheckRecycleNode reports whether RecycleNode can work for this exact
	// node's instance. A definitive no wraps cloud.ErrRecycleNotViable — the
	// controller escalates to ReplaceNode at admission instead of a human
	// approving a recycle that the node group will fight and lose by timeout.
	// Any other error is a transient lookup failure.
	CheckRecycleNode(ctx context.Context, node string) error
	// RecycleNode stops and starts the node's instance.
	RecycleNode(ctx context.Context, node string) error
	// ReplaceNode terminates the node's instance.
	ReplaceNode(ctx context.Context, node string) error
	// CloudRecyclingConfigured reports whether a cloud provider is wired up, so
	// the capability can be advertised only where it can actually be performed.
	CloudRecyclingConfigured() bool
	// NodeReady reports whether the node has rejoined the cluster and is Ready.
	// A recycle is not done when the instance is merely powered on: the OS,
	// kubelet and agent take minutes more to return, and a verify that fires in
	// that window fails on a stale heartbeat. The recycle step waits on this.
	NodeReady(ctx context.Context, node string) (bool, error)
}

// NodePresence is implemented by platforms that can answer whether one exact
// node object still exists. It is deliberately separate from ListNodes: GPU
// inventory may temporarily omit a healthy Kubernetes Node while a device
// plugin is down, which must never be interpreted as node deletion.
type NodePresence interface {
	NodeExists(ctx context.Context, node string) (bool, error)
}

// NodeCreationObserver is implemented by platforms that can read, live and
// not from a cache, which object the Node of a name is: its UID and when the
// API server created it. found is false when no Node of the name exists. A
// Node deleted and registered again keeps its name but not its UID, and the
// inventory can keep the earlier UID until the node's agent registers.
type NodeCreationObserver interface {
	LiveNodeCreated(ctx context.Context, node string) (uid string, created time.Time, found bool, err error)
}

// AcceleratorInventory is implemented by platforms that can list the node
// objects themselves, so a node without kubeneuron-agent is still known.
// NodeInventory returns every node, with Name, UID, Labels and the whole
// accelerator devices it advertises (none for a node that advertises none):
// a node missing from a successful read is gone.
type AcceleratorInventory interface {
	NodeInventory(ctx context.Context) ([]types.Node, error)
}

// NodeHealthReader is implemented by platforms that can read what each Node
// that advertises an accelerator device says about it: its labels, taints,
// conditions (without their messages) and device counts.
type NodeHealthReader interface {
	NodeHealth(ctx context.Context) ([]types.NodeHealthSnapshot, error)
}

// DRAHealthError is a read of the DRA device taints that could not be made,
// with a stable reason: api-unavailable (the cluster serves no
// resource.k8s.io/v1 ResourceSlices), forbidden, timeout, list-failed,
// bounds-exceeded or dynamic-client-unavailable.
type DRAHealthError struct {
	Reason string
	Err    error
}

func (e *DRAHealthError) Error() string { return "dra health: " + e.Reason + ": " + e.Err.Error() }
func (e *DRAHealthError) Unwrap() error { return e.Err }

// NodeIdentity is implemented by platforms that can read the UID of one
// exact node object. A node that is not found is ("", false, nil).
type NodeIdentity interface {
	NodeUID(ctx context.Context, node string) (uid string, found bool, err error)
}

// NodeLabeler is implemented by platforms that can read one exact node's
// labels WITHOUT going through the GPU-filtered inventory.
//
// It exists for the same reason NodePresence does, and the omission was the
// same mistake in a more dangerous place. Destructive blast-radius confinement
// asks "is this node inside spec.safety.destructiveExecution.nodeSelector?",
// and answering it from ListNodes means a node that has dropped out of the GPU
// inventory — a device plugin restarting, a driver reloading, exactly the
// conditions under which remediation is wanted — becomes UNRESOLVABLE. Every
// destructive step on it then holds forever, leaving the machine cordoned and
// drained with no path forward and nobody paged.
//
// A node that is not found is (nil, false, nil): a resolved absence, not an
// error, so the caller can distinguish "gone" from "cannot tell right now".
type NodeLabeler interface {
	NodeLabels(ctx context.Context, node string) (labels map[string]string, found bool, err error)
}

// NodeResourceObserver is implemented by platforms whose nodes advertise
// devices as extended resources (Kubernetes status.capacity/allocatable). It
// is a read-only input to the topology classifier (internal/topology): the
// device-plugin advertisement is where MIG instances, time-sliced replicas
// and whole GPUs are visible to the cluster, and the classifier refuses a
// device-scoped action on anything it cannot read.
//
// A node that is not found is (zero, false, nil), like NodeLabeler. A
// Kubernetes platform always answers with Source ResourceSourceNode. A
// platform that has no device-plugin style advertisement at all (a bare-metal
// inventory) must still implement this interface and answer
// ResourceSourceNotApplicable explicitly: the controller fails closed and
// records a platform WITHOUT the interface as unobserved, which refuses every
// device-scoped action, so an absent interface can never be read as "no
// partitions here".
type NodeResourceObserver interface {
	NodeResources(ctx context.Context, node string) (resources topology.Resources, found bool, err error)
}

// AcceleratorSignObserver is implemented by platforms that can say what on a
// node shows that it has an accelerator: a device resource it advertises, at
// any count, or a label that nodes with GPUs or TPUs carry. Readiness reads
// it only to tell a node with no accelerator detected from one whose
// evidence is missing; no admission, gate or step reads it.
//
// A node that is not found is (nil, false, nil), like NodeLabeler. On a
// platform without the interface every node may have an accelerator.
type AcceleratorSignObserver interface {
	NodeAcceleratorSigns(ctx context.Context, node string) (signs []string, found bool, err error)
}

// ContextSelection says which read-only context resolvers an installation
// opted into (spec.safety.impactPreview.workloadContext).
type ContextSelection struct {
	BatchJobs bool
	Kueue     bool
	KubeRay   bool
}

// Names lists the selected resolvers by their policy names, in a stable
// order.
func (s ContextSelection) Names() []string {
	var out []string
	if s.BatchJobs {
		out = append(out, "batchJobs")
	}
	if s.Kueue {
		out = append(out, "kueue")
	}
	if s.KubeRay {
		out = append(out, "kuberay")
	}
	return out
}

// Any reports whether any resolver is selected.
func (s ContextSelection) Any() bool { return s.BatchJobs || s.Kueue || s.KubeRay }

// WorkloadContext is what the resolvers found for one workload: the owner
// chain, one JSON object per resolver that observed something, and a bounded
// reason per resolver that could not observe (an absent CRD group, a refused
// read, a timeout). Nothing in it is a claim about what the framework will
// do; it only says whose Pod this is.
type WorkloadContext struct {
	OwnerChain  []string
	Context     map[string]json.RawMessage
	NotObserved map[string]string
}

// WorkloadContextResolver is the optional, strictly read-only capability
// behind the impact preview's context ("Read-only context resolvers and
// examples" in docs/workload-safe-recovery-design.md). An implementation
// reads only get/list on the owning objects, never writes, bounds its own
// time, and never fails: anything short of a read is NotObserved with a
// reason.
type WorkloadContextResolver interface {
	ResolveWorkloadContext(ctx context.Context, w Workload, which ContextSelection) WorkloadContext
}

// DRAObserver is implemented by platforms that can read Dynamic Resource
// Allocation state for one node: the ResourceSlices published for it and
// the ResourceClaim references carried by the Pods scheduled on it. The
// observation is strictly read-only, is taken only when the installation
// opted into it, and never fails: anything short of a successful read of
// resource.k8s.io/v1 AND of the node's Pods is reported as
// topology.DRANotObserved with a reason, which the classifier refuses; an
// observed result must set PodsInspected or the classifier treats it as
// invalid. The observation reads no ResourceClaim object (only
// Platform.ClaimsHoldGPU, for the evict_gpu_workload step, does). An
// implementation must bound its own time and must never block reconciliation
// on an unavailable API.
type DRAObserver interface {
	ObserveDRA(ctx context.Context, node string) topology.DRAObservation
}

// AcceleratorStackController is implemented by platforms that can stop and
// restart the vendor's own monitoring stack on one node.
//
// A GPU reset needs every handle on the device released, and the vendor's
// components hold them: on a stock NVIDIA GPU Operator node, nv-hostengine,
// dcgm-exporter and the device plugin each keep /dev/nvidia0 open without ever
// appearing as a compute application. Without this, nvidia-smi --gpu-reset
// fails with exit 19 no matter how thoroughly the node was drained.
//
// Implementations must be reversible and must report what they changed, so a
// playbook that fails midway can be put back exactly as it was.
type AcceleratorStackController interface {
	// QuiesceAcceleratorStack stops the vendor's monitoring components on the
	// node and returns the components it stopped. It is idempotent: components
	// already stopped are not reported as newly stopped.
	QuiesceAcceleratorStack(ctx context.Context, node string) ([]string, error)
	// RestoreAcceleratorStack undoes QuiesceAcceleratorStack and returns the
	// components it restarted. It is safe to call on a node that was never
	// quiesced.
	RestoreAcceleratorStack(ctx context.Context, node string) ([]string, error)
	// QuiescedNodes lists the nodes currently standing with their vendor stack
	// switched off by KubeNeuron.
	//
	// It exists so recovery does not depend on the controller's memory. A
	// controller that restarts mid-playbook has no idea which nodes it left
	// quiesced, and monitoring that stays off because a process died is the
	// worst outcome available.
	QuiescedNodes(ctx context.Context) ([]string, error)
}

// Checkpoint request outcomes. They are sentinels so a controller can classify
// a failed request with errors.Is and stay bounded: none of them is ever a
// reason to wait longer, only a reason to record why no request went out.
var (
	// ErrCheckpointScope: the live object is not the workload that was listed,
	// or is outside the policy's scope — a namespace off the allowlist, a pod
	// on another node, or a different UID (the listed pod was replaced). Nothing
	// was written. The controller treats it as skipped or exited, never as
	// acknowledged.
	ErrCheckpointScope = errors.New("checkpoint: workload out of scope")
	// ErrCheckpointWorkloadGone: the workload no longer exists. Nothing was
	// written; the workload has, by the zero-RBAC path, already exited.
	ErrCheckpointWorkloadGone = errors.New("checkpoint: workload no longer exists")
	// ErrCheckpointForeignRequest: the workload carries a still-live request
	// from ANOTHER incident. It is left in place — overwriting it would let two
	// incidents keep re-stamping one job. The controller counts this workload
	// under the deadline it already carries, or as unreachable, and does not
	// grant a new window.
	ErrCheckpointForeignRequest = errors.New("checkpoint: workload carries a live request from another incident")
	// ErrCheckpointConflict: the object changed between the read and the
	// write, so the guarded patch was rejected. Nothing was written. It is safe
	// to retry ONCE against a fresh read; a controller that cannot must count
	// the workload as unreachable and keep to its bounded wait.
	ErrCheckpointConflict = errors.New("checkpoint: workload changed during request")
)

// CheckpointInForce is the request in force on a workload after
// WorkloadCheckpointer.RequestCheckpoint.
type CheckpointInForce struct {
	checkpoint.Request
	// AnswerRemoved is true when the write that made a new request also
	// removed the workload's answer to an earlier request of the same
	// incident: the state value checkpoint.StateCompleteFor renders for it,
	// and no other. Both are one write, so the new request never stands next
	// to an answer given before it. It is false for a request that was already
	// on the object.
	AnswerRemoved bool
}

// WorkloadCheckpointer is implemented by platforms that can ask a workload to
// checkpoint before a disruption and observe its answer. It is OPTIONAL: a
// platform without it simply gets no coordination, counted as skipped. Bare
// metal does not implement it.
//
// Its writes act on the LIVE object, never on a listing, and only on the exact
// UID that was listed. The methods that take a policy confine themselves in
// code to what RBAC cannot express: the exact namespace allowlist of the
// policy and the exact node the workload was listed on. A request writes only
// the operator-owned keys of checkpoint.Request.Annotations; it never touches
// the workload-owned opt-in or max-wait keys, never writes the state key, nor
// touches anything outside the annotation prefix. The one value it may remove
// from the state key is described at CheckpointInForce.AnswerRemoved.
type WorkloadCheckpointer interface {
	// RequestCheckpoint stamps req on w, which the caller listed on node with
	// NodeWorkloads. policy supplies the namespace allowlist; req.RequestedAt is
	// the caller's clock and the only "now" the adapter uses.
	//
	// The request in force on the object is returned. It is req, except that a
	// well-formed stamp of the SAME incident and the same step already on the
	// object resolves the deadline to the earlier of the two
	// (checkpoint.ResolveDeadline), so a controller restart resumes its window
	// rather than granting a new one; when that resolution leaves the object
	// already correct nothing is written. Such a request is the one already
	// made, and an answer to it stays. Any other request that is written is a
	// new one.
	//
	// Whether a stamp of the same incident is this step's is read from the step
	// in both requests (checkpoint.Request.Step). One of an earlier step, whose
	// window is over, does not hold this one.
	//
	// earlierStart is when a release up to v1.0.0-rc.2 started the step that
	// asks, and the zero time when none did or when another step or attempt
	// may have made its request too. It decides only on a stamp that names no
	// step, as those releases wrote it: such a stamp is an earlier step's when
	// it was requested before that time or names another next action or no
	// time, and with the zero time always, whatever it says.
	//
	// On error nothing has been written. The error wraps one of
	// ErrCheckpointScope, ErrCheckpointWorkloadGone,
	// ErrCheckpointForeignRequest or ErrCheckpointConflict when the adapter
	// could classify it; any other error is a read or write failure to count
	// as unreachable.
	//
	// With ErrCheckpointForeignRequest the returned request is the live
	// foreign request as parsed off the object on THIS read, so the caller
	// binds itself to the incident actually in force rather than to whatever
	// an earlier listing showed. The error itself names the workload only and
	// carries none of those values; the caller must treat the returned
	// request as tenant-controlled data and never log or audit it. On every
	// other error the returned request is the zero value.
	RequestCheckpoint(ctx context.Context, policy checkpoint.Policy, node string, w Workload, req checkpoint.Request, earlierStart time.Time) (CheckpointInForce, error)

	// ObserveCheckpoint reads the live workload for checkpoint.Classify. The
	// observation is pure: a read failure sets Err; a missing object is not
	// Found; a finished one is Terminal; an object with a different UID than w
	// reports that UID and NO annotations, so a replacement can never be read
	// as an acknowledgement. An object outside policy or node scope is an Err
	// wrapping ErrCheckpointScope, never a readable answer.
	ObserveCheckpoint(ctx context.Context, policy checkpoint.Policy, node string, w Workload) checkpoint.Observation

	// AdviseCheckpoint stamps adv on w, which the caller listed on node, under
	// the same confinement as RequestCheckpoint: policy allowlist, node, UID,
	// and a guarded patch of the operator-owned advisory keys only. A
	// well-formed advisory of the SAME incident and round already on the
	// object means nothing is written; an advisory of another round or
	// incident is overwritten, because the object carries at most one notice
	// and the current round is the one that stands. Nothing is waited for.
	//
	// On error nothing has been written. The error wraps ErrCheckpointScope,
	// ErrCheckpointWorkloadGone or ErrCheckpointConflict when the adapter
	// could classify it; any other error is a read or write failure to count
	// as unreachable.
	AdviseCheckpoint(ctx context.Context, policy checkpoint.Policy, node string, w Workload, adv checkpoint.Advisory) error

	// WithdrawAdvisory stamps the withdrawal key, at the given time, on an
	// advisory of incidentID and round that is in force on w, under the same
	// confinement. An object carrying no such advisory, or one already
	// withdrawn, is left exactly as it is and reported withdrawn=false with a
	// nil error: there was nothing to withdraw. The advisory keys are never
	// removed, and no workload-owned key is ever touched. The time written is
	// never earlier than the advisory's own, whichever clock wrote that.
	WithdrawAdvisory(ctx context.Context, policy checkpoint.Policy, node string, w Workload, incidentID string, round int, at time.Time) (withdrawn bool, err error)

	// ListGroupMembers lists the live workloads of one checkpoint group: the
	// Pods in namespace carrying kubeneuron.io/checkpoint-group: group that
	// are not finished or being deleted. The namespace must be on the
	// policy allowlist (ErrCheckpointScope otherwise). The read is bounded:
	// at most limit members are returned, and truncated reports that more
	// may exist, which a caller treats as "too large". Each member carries
	// its Node. Nothing is written.
	ListGroupMembers(ctx context.Context, policy checkpoint.Policy, namespace, group string, limit int) (members []Workload, truncated bool, err error)

	// ListCheckpointStamps lists every checkpoint request and every advisory
	// in force on a workload in the cluster, whichever incident it names,
	// finished workloads included. A workload that carries both is listed
	// twice; a withdrawn advisory is not listed. No policy narrows it: a stamp
	// stays on its workload after the namespace left the allowlist or the
	// feature was switched off, and this is how it is found again. Nothing is
	// written.
	ListCheckpointStamps(ctx context.Context) ([]ListedStamp, error)

	// ClearCheckpointRequest removes the operator-owned request keys from the
	// exact object s names, while the request on it still belongs to
	// s.IncidentID. An object that is gone, was replaced, or carries no
	// request of that incident is left as it is and reported cleared=false
	// with a nil error: there was nothing to remove. The workload-owned keys
	// and the advisory keys are never touched. No policy narrows it, for the
	// reason above.
	//
	// On error nothing has been written. The error wraps
	// ErrCheckpointConflict when the object changed between the read and the
	// write; any error may be retried.
	ClearCheckpointRequest(ctx context.Context, s StampedWorkload) (cleared bool, err error)

	// WithdrawStampedAdvisory is WithdrawAdvisory for the exact object and
	// notice s names, wherever the object is and whatever the policy says now.
	// An object that is gone, was replaced, or carries no advisory of that
	// incident and round in force is left as it is and reported
	// withdrawn=false with a nil error. Errors are those of
	// ClearCheckpointRequest.
	WithdrawStampedAdvisory(ctx context.Context, s StampedWorkload, at time.Time) (withdrawn bool, err error)
}

// StampedWorkload is one stamp of the checkpoint protocol on a workload: the
// request that names IncidentID, or, when Round is positive, the advisory of
// that approval round of it. IncidentID and Round are annotation values:
// whoever may write the object may have written them, so they are only ever
// looked up.
type StampedWorkload struct {
	Namespace  string
	Name       string
	UID        string
	IncidentID string
	Round      int
}

// ListedStamp is a stamp as it was found on its workload. Own says that it
// carries the mark of this installation for its incident, so it is this
// installation's to clear even if the store does not know the incident. A
// stamp of an earlier version carries no mark. Node is where the workload runs,
// and Request is what a request says; it is zero for a notice and for a request
// that cannot be read.
type ListedStamp struct {
	StampedWorkload
	Own     bool
	Node    string
	Request checkpoint.Request
}

// Whether the device is actually free is deliberately not asked here. A
// platform can only infer it from pod metadata, and that inference was wrong on
// a real cluster: a device plugin installed by the machine image carried
// different labels than the GPU Operator's, so the controller believed the
// stack had settled while the plugin still held the GPU. The node itself can
// read its own process table, so the agent answers that question instead.

// VerifiedNodeRecycler returns operation-scoped evidence; a name-only Ready
// lookup cannot authorize changing an incident's pinned boot identity.
type VerifiedNodeRecycler interface {
	RecyclePinnedNodeVerified(context.Context, cloud.NodeIdentity) (cloud.RecycleResult, error)
}

// RemoveFirstChecker answers, before a node is disrupted, whether its pool can
// be replaced by removing the node first.
type RemoveFirstChecker interface {
	// RemoveFirstAvailable is nil when the pinned node can be replaced
	// remove-first, or an error wrapping cloud.ErrRemoveFirstUnavailable with
	// why.
	RemoveFirstAvailable(ctx context.Context, pin cloud.NodeIdentity) error
}

// PoolMarkerReader reads the tags a provider writes on a pool while a
// replacement runs in it (see poolmarker.Reader).
type PoolMarkerReader interface {
	// MarksPools reports whether the provider writes markers at all; the
	// pools of one that does not are not read for them.
	MarksPools() bool
	// PoolMarkers reads the markers of the pinned node's pool; a provider
	// that writes none answers none. It never writes.
	PoolMarkers(ctx context.Context, pin cloud.NodeIdentity) ([]poolmarker.Marker, error)
}

// PlannedRemoveFirstRecycler replaces a pinned node by removing it first on a
// pool whose size must be set back afterwards, through a plan the caller
// persists (see cloud.PlannedRemoveFirstProvider).
type PlannedRemoveFirstRecycler interface {
	// PlanRemoveFirst plans the replacement while the pinned node is
	// eligible for it; it changes nothing. A provider or pool that needs no
	// plan wraps cloud.ErrRemoveFirstUnplanned: the caller uses
	// ReplacePinnedNode.
	PlanRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, operation string) (cloud.RemoveFirstPlan, error)
	// ContinueRemoveFirst moves the plan on by one step. From planned, the
	// step that commits to the delete, it repeats the guard against the pin.
	ContinueRemoveFirst(ctx context.Context, pin cloud.NodeIdentity, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error)
}

// SuccessorNodeRecycler replaces a pinned node by adding first: a successor is
// brought up in the node's pool before the node is drained, and the node is
// removed only once the successor has taken over. Every mutation repeats the
// guard against the pin, as GuardedNodeRecycler does.
type SuccessorNodeRecycler interface {
	// AddFirstAvailable is nil when the pinned node's pool can prepare a
	// successor, or an error wrapping cloud.ErrAddFirstUnavailable with why.
	AddFirstAvailable(ctx context.Context, pin cloud.NodeIdentity) error
	// PrepareSuccessor moves the operation one phase on (see
	// cloud.SuccessorProvider). The request for an instance is made only
	// while the pinned node is eligible for replacement.
	PrepareSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error)
	// SuccessorNode reads the Kubernetes node a successor became, by its
	// providerID.
	SuccessorNode(ctx context.Context, providerID string) (SuccessorNode, error)
	// ReleaseSuccessor removes an abandoned successor (see
	// cloud.SuccessorProvider.ReleaseSuccessor).
	ReleaseSuccessor(ctx context.Context, s cloud.Successor) error
	// ReplacePinnedNodeWithSuccessor removes the pinned node once its
	// successor has taken over, under the same guard as ReplacePinnedNode.
	ReplacePinnedNodeWithSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) error
}

// SuccessorDeleteRecorder is a SuccessorNodeRecycler whose delete of the
// pinned instance is recorded before it is sent, and followed afterwards
// from the pool: the cloud may remove the pinned node with its instance
// before the delete answers.
type SuccessorDeleteRecorder interface {
	// ReplacePinnedNodeWithSuccessorIntent is ReplacePinnedNodeWithSuccessor
	// with record called once every guard has passed, right before the
	// provider is asked to delete. Nothing is sent unless record returns
	// nil.
	ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error
	// ObserveSuccessorReplacement reads how far the delete got, without a
	// write (see addfirst.Observer). A provider that cannot tell answers
	// addfirst.Unknown.
	ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error)
	// FinishSuccessorReplacement closes a replacement whose pinned instance
	// the pool shows gone. It needs no pinned node and deletes nothing.
	// The result is true only when this call removed the pool tag.
	FinishSuccessorReplacement(ctx context.Context, s cloud.Successor) (bool, error)
}

// SuccessorDeleteIntents is a SuccessorDeleteRecorder that also tells the
// caller what the provider found of the pinned instance when it deleted
// nothing of its own (see addfirst.Intents).
type SuccessorDeleteIntents interface {
	// ReplacePinnedNodeWithSuccessorIntents is
	// ReplacePinnedNodeWithSuccessorIntent with the intents passed to a
	// provider that runs them; with any other, none runs.
	ReplacePinnedNodeWithSuccessorIntents(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error, intents addfirst.Intents) error
}

// PinnedInstanceReader is a SuccessorDeleteRecorder that can read the pinned
// instance itself once its pool no longer lists it (see
// addfirst.InstanceReader). A provider that does not read it answers
// addfirst.NotRead.
type PinnedInstanceReader interface {
	PinnedInstanceState(ctx context.Context, s cloud.Successor) (addfirst.InstanceState, error)
}

// PoolSizeRecorder is a SuccessorNodeRecycler whose cloud may keep a pool size
// of its own that an ended add-first operation leaves one node too high (see
// addfirst.SizeRecorder).
type PoolSizeRecorder interface {
	// RecordsPoolSize reports whether the provider keeps such a size; the
	// other two are asked only then.
	RecordsPoolSize() bool
	// ObserveRecordedSize reads and changes nothing.
	ObserveRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error)
	// SetRecordedSize writes the size the pool has, if a new read still shows
	// the record stale.
	SetRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error)
}

// PoolNodeLister lists the Kubernetes nodes of a node pool: after a
// remove-first replacement the provider names no new instance, so the node
// that took the old one's place is looked for among the pool's members.
type PoolNodeLister interface {
	// PoolNodes returns the nodes whose label is pool.
	PoolNodes(ctx context.Context, label, pool string) ([]SuccessorNode, error)
}

// SuccessorNode is what the controller needs to accept a successor: whether it
// is there, Ready and schedulable, when it joined, and what it can run.
type SuccessorNode struct {
	Zone          string
	Found         bool
	Name, UID     string
	CreatedAt     time.Time
	Ready         bool
	Unschedulable bool
	// Allocatable holds the node's domain-qualified extended resources.
	Allocatable map[string]int64
}
