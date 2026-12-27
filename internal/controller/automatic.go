// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Automatic recovery is an approval given in advance: a named policy,
// enabled by a named person, authorises the steps a person would otherwise
// approve one by one. It is never the absence of an approval. Every step it
// authorises carries the actor "policy:<name>", and the audit trail says who
// enabled the policy and when.
//
// The policy is read live at every step: switching it back to approval
// mid-incident parks the next step, and a limit that is reached holds the
// step until it clears. Whatever the policy says, startStep's own checks
// (pause, maintenance window, blast radius, gates) still run.

const policyActorPrefix = "policy:"

func policyActor(name string) string { return policyActorPrefix + name }

type policyVerdict int

const (
	// policyPark hands the step to a person: the policy does not cover it.
	policyPark policyVerdict = iota
	// policyHold keeps the step waiting: the policy covers it, a limit is
	// reached for now.
	policyHold
	// policyRun authorises the step.
	policyRun
	// policyParkUnconfirmed hands the step to a person because only a
	// metric alert reported the fault. The round is withdrawn when the node
	// confirms it (withdrawUnconfirmedRound).
	policyParkUnconfirmed
)

// automaticPolicyFor returns the live policy of the incident when it is in
// automatic mode.
func (c *Controller) automaticPolicyFor(ctx context.Context, inc *types.Incident) (playbook.Policy, bool) {
	engine := c.runtimeConfig(ctx).Engine
	if engine == nil {
		return playbook.Policy{}, false
	}
	pol, ok := engine.PolicyFor(inc.Class, inc.Vendor)
	if !ok || pol.Mode != recoverymode.Automatic || pol.Automatic == nil || pol.Name == "" {
		return playbook.Policy{}, false
	}
	return pol, true
}

// authorizeByPolicy decides whether an automatic policy authorises the next
// step of an incident now.
func (c *Controller) authorizeByPolicy(ctx context.Context, inc *types.Incident, step *playbook.Step, pol playbook.Policy, check *readinessCheck) (policyVerdict, string) {
	auto := pol.Automatic
	if nodeLevelAction(step) {
		return policyPark, nodeLevelAlphaReason
	}
	labels, err := c.nodeLabelsForConfinement(ctx, inc.Target.Node)
	if err != nil {
		return policyPark, fmt.Sprintf("the node's labels cannot be read (%s)", c.ownReason(inc.ID, err))
	}
	if !auto.SelectsNode(labels) {
		return policyPark, "the node is outside the policy's node pools"
	}
	// The provider's eligibility for the pinned node has already been
	// established at the boundary, before this is asked, but only on a cloud
	// recovery ladder. Anywhere else nothing confirms that the cloud's own
	// repair will not act on the same node, so a person decides. The one
	// other step a policy may authorise is the cordon of a cloud-interruption
	// incident: the cloud itself announced that it will take the node.
	if !c.cloudRecoveryLadder(ctx, inc.Playbook) && !interruptionCordon(inc, step) {
		return policyPark, "automatic policies authorise only cloud recovery ladders, whose eligibility the cloud provider confirms"
	}
	path := c.cloudRecoveryPath(ctx, inc.Playbook)
	replaces := path.replace
	// Every ladder that takes the node out of service needs the pair
	// qualified, whether it replaces the node or restarts it. The cordon of
	// a cloud interruption does not: the cloud takes the node whatever the
	// policy lists.
	if path.outOfService && !interruptionCordon(inc, step) {
		if reason := c.unqualifiedPair(ctx, inc, auto, labels, path); reason != "" {
			return policyPark, reason
		}
	}
	if step.Action == "platform.drain" && auto.MaxCheckpointAgeMinutes > 0 {
		if reason := c.drainCheckpointReason(ctx, inc.ID, auto); reason != "" {
			return policyPark, reason
		}
	}
	if tripped, err := c.breakerTripped(ctx, pol); err != nil {
		return policyPark, fmt.Sprintf("the circuit breaker state cannot be read (%s)", c.ownReason(inc.ID, err))
	} else if tripped {
		return policyPark, "the circuit breaker tripped for this revision of the policy; change the policy to return it to automatic"
	}
	pool := auto.Pool(labels)

	open, err := c.passIncidents(ctx)
	if err != nil {
		return policyHold, fmt.Sprintf("open incidents cannot be read (%s)", c.ownReason(inc.ID, err))
	}
	nodes, err := c.policyPoolOf(ctx, auto, pool, open)
	if err != nil {
		return policyHold, fmt.Sprintf("the node inventory cannot be read (%s)", c.ownReason(inc.ID, err))
	}
	// Circuit breaker: too large a share of the pool is unhealthy at once.
	// That looks like a monitoring fault or a shared cause, not N broken
	// nodes, so a person decides.
	// Unhealthy: a node of the pool with an open incident, or one the
	// platform reports not Ready. An interruption the cloud announced is not
	// a fault: it does not count toward a repair policy's breaker, so a mass
	// spot reclaim does not stop the repair of broken nodes. The breaker of
	// an interruption's cordon counts only interruptions. A count of errors
	// over a GPU's life (detect.LifetimeCount) is not a fault now either, and
	// its incident can stay open for as long as the GPU does: it counts
	// toward neither breaker. Nor does an incident that only a metric alert
	// reported and nothing on the node confirms: the alert may be about
	// another machine.
	interruption := inc.Class == types.ClassCloudInterruption
	unhealthy := map[string]bool{}
	for _, other := range open {
		if detect.LifetimeCount(other.Class) {
			continue
		}
		if unhealthy[other.Target.Node] || !nodes.unhealthyMember(other) || (other.Class == types.ClassCloudInterruption) != interruption {
			continue
		}
		corroborated, err := c.countsAsUnhealthy(ctx, other)
		if err != nil {
			return policyHold, fmt.Sprintf("open incidents cannot be read (%s)", c.ownReason(inc.ID, err))
		}
		if corroborated {
			unhealthy[other.Target.Node] = true
		}
	}
	*check = readinessCheck{step: step.Name, policy: pol, members: len(nodes.members), faults: len(unhealthy)}
	if readiness, ok := c.platform.(nodeReadiness); ok && !interruption {
		if all, ok := c.platform.(nodesReadiness); ok {
			check.pass, check.all, check.one = c.facts.current(), all, readiness
		}
		// In the order of the names, so an API server that does not answer
		// gives the same reason in each pass.
		for _, name := range slices.Sorted(maps.Keys(nodes.members)) {
			if unhealthy[name] {
				continue
			}
			if check.pass != nil {
				check.names = append(check.names, name)
			}
			ready, err := c.poolNodeReady(ctx, readiness, name)
			if err != nil {
				check.unread = true
				// An unreadable pool looks like a shared cause, which is
				// exactly what the breaker exists for: never read it as healthy.
				return policyHold, fmt.Sprintf("the readiness of pool node %s cannot be read (%s)", name, c.ownReason(inc.ID, err))
			}
			if !ready {
				unhealthy[name] = true
			}
		}
	}
	if check.trips(len(unhealthy)) {
		reason := fmt.Sprintf("circuit breaker: %d of %d nodes in the pool are unhealthy, above %d%%",
			len(unhealthy), check.members, auto.MaxUnhealthyPercent)
		check.tripCount = len(unhealthy)
		if hold := check.confirm(ctx, c, inc); hold != "" {
			return policyHold, hold
		}
		if err := c.tripBreaker(ctx, pol, inc, reason); err != nil {
			c.log.Error("recording the circuit breaker trip failed", "policy", pol.Name, "err", stepLogError(err))
		} else {
			check.written()
			// The recorded trip alone now requires approval.
			check.pass = nil
		}
		return policyPark, reason
	}

	// Concurrency: nodes this policy is already recovering.
	actor := policyActor(pol.Name)
	total, inPool := 0, 0
	for _, other := range open {
		if other.ID == inc.ID || other.Target.Node == inc.Target.Node {
			continue
		}
		facts, err := c.trailFactsOf(ctx, other)
		if err != nil {
			return policyHold, fmt.Sprintf("audit trail cannot be read (%s)", c.ownReason(inc.ID, err))
		}
		start := facts.recoveries[actor]
		if !start.authorised {
			continue
		}
		total++
		if nodes.recovering(other.Target.Node, start.pool, auto.PoolLabel, pool) {
			inPool++
		}
	}
	if total >= auto.MaxConcurrentNodes {
		return policyHold, fmt.Sprintf("the policy is already recovering %d node(s), its limit", total)
	}
	if auto.MaxConcurrentNodesPerPool > 0 && inPool >= auto.MaxConcurrentNodesPerPool {
		return policyHold, fmt.Sprintf("the policy is already recovering %d node(s) in this pool, its limit", inPool)
	}

	// Cool-down: this policy started a recovery of the node too recently,
	// whatever came of it.
	since := time.Now().Add(-auto.NodeCooldown)
	recent, err := c.store.ListIncidents(ctx, store.IncidentFilter{Node: inc.Target.Node, ActiveSince: since})
	if err != nil {
		return policyHold, fmt.Sprintf("the node's recent incidents cannot be read (%s)", c.ownReason(inc.ID, err))
	}
	for _, other := range recent {
		if other.ID == inc.ID {
			continue
		}
		authorised, err := c.authorisedBy(ctx, other.ID, actor, since)
		if err != nil {
			return policyHold, fmt.Sprintf("audit trail cannot be read (%s)", c.ownReason(inc.ID, err))
		}
		if authorised {
			return policyHold, fmt.Sprintf("this policy started a recovery of the node less than %s ago", auto.NodeCooldown)
		}
	}
	// Last, so the limits and the breaker above still answer first: a
	// replacement needs the fault located on this node.
	if verdict, reason := c.unlocatedFault(ctx, inc); replaces && reason != "" {
		return verdict, reason
	}
	return policyRun, ""
}

// policyPool is the pool of a policy, for its circuit breaker and its
// per-pool limit.
type policyPool struct {
	// members are the pool's nodes that exist, by name, with their UID.
	members map[string]string
	// exists are all the nodes that exist, when the platform lists them;
	// elsewhere are nodes that no longer exist and whose recorded labels the
	// policy selects into another pool.
	exists, elsewhere map[string]bool
}

// policyPoolOf reads the pool. Where the platform lists its node objects,
// the members are read from there, with the labels each carries now: the
// store keeps the row of a node whose agent registered after the node is
// deleted or replaced, and does not update that row's labels. Elsewhere the
// store's inventory is all there is.
//
// A node still joining is no member yet: one KubeNeuron has no record of,
// or the successor an open add-first replacement has not accepted. Its
// kubelet is NotReady for a while after the node object appears, and that is
// not a fault; leaving it out of the count as well makes each fault a larger
// share of the pool, never a smaller one.
func (c *Controller) policyPoolOf(ctx context.Context, auto *recoverymode.Settings, pool string, open []*types.Incident) (policyPool, error) {
	in := func(labels map[string]string) bool { return auto.SelectsNode(labels) && auto.Pool(labels) == pool }
	p := policyPool{members: map[string]string{}}
	stored, err := c.passNodes(ctx)
	if err != nil {
		return p, err
	}
	inv, ok := c.platform.(platform.AcceleratorInventory)
	if !ok {
		for _, n := range stored {
			if in(n.Labels) {
				p.members[n.Name] = n.UID
			}
		}
		return p, nil
	}
	live, err := inv.NodeInventory(ctx)
	if err != nil {
		return p, err
	}
	known := map[string]bool{}
	for _, n := range stored {
		known[n.Name] = true
	}
	joining := map[string]bool{}
	for _, other := range open {
		if s := other.Successor; s.Open() && s.ReadyAt == nil && s.Node != "" {
			joining[s.Node] = true
		}
	}
	p.exists, p.elsewhere = map[string]bool{}, map[string]bool{}
	for _, n := range live {
		p.exists[n.Name] = true
		if in(n.Labels) && known[n.Name] && !joining[n.Name] {
			p.members[n.Name] = n.UID
		}
	}
	for _, n := range stored {
		if !p.exists[n.Name] && auto.SelectsNode(n.Labels) && auto.Pool(n.Labels) != pool {
			p.elsewhere[n.Name] = true
		}
	}
	return p, nil
}

// unhealthyMember reports whether an open incident is about a node of the
// pool as it exists now: not one that is gone, and not an earlier node of the
// same name.
func (p policyPool) unhealthyMember(inc *types.Incident) bool {
	uid, ok := p.members[inc.Target.Node]
	if !ok {
		return false
	}
	pinned := inc.RepairNodeUID
	if inc.CloudIdentity != nil && inc.CloudIdentity.NodeUID != "" {
		pinned = inc.CloudIdentity.NodeUID
	}
	return pinned == "" || uid == "" || pinned == uid
}

// recovering reports whether an open recovery on node counts toward the
// limit of pool. The pool its authorisation recorded decides; the node may
// since have left the pool or the cluster, its recovery is not over. A
// recovery authorised before the pool was recorded, or recorded under a pool
// label the policy no longer uses, counts by the node's pool now, and, once the node is gone, unless its recorded labels place it
// in another pool of the policy: they may be empty or never have been
// updated.
func (p policyPool) recovering(node string, recorded *recordedPool, poolLabel, pool string) bool {
	if recorded != nil && recorded.label == poolLabel {
		return recorded.pool == pool
	}
	if _, ok := p.members[node]; ok {
		return true
	}
	return p.exists != nil && !p.exists[node] && !p.elsewhere[node]
}

// recordedPool is the pool an automatic policy authorised a step in.
type recordedPool struct{ label, pool string }

// policyAuthorisedAction is the audit row of a step a policy authorised; its
// params record the pool the step was authorised in.
const policyAuthorisedAction = "policy-authorised"

// policyStart says that a policy authorised a step of an incident, as
// authorisedBy does, and the pool the latest such step was authorised in,
// when it was recorded.
type policyStart struct {
	authorised bool
	pool       *recordedPool
}

// policyStarts reads trail for the policies that authorised a step, by actor.
func policyStarts(trail []*types.AuditEntry) map[string]policyStart {
	starts := map[string]policyStart{}
	for _, e := range trail {
		if !strings.HasPrefix(e.Actor, policyActorPrefix) {
			continue
		}
		start := starts[e.Actor]
		if e.ToState == types.StateExecuting && e.FromState != types.StateExecuting {
			start.authorised = true
		}
		if pool, ok := e.Params["pool"]; ok && e.Action == policyAuthorisedAction {
			start.pool = &recordedPool{label: e.Params["pool_label"], pool: pool}
		}
		starts[e.Actor] = start
	}
	return starts
}

// authorisedPool is the pool of the incident's node under the policy, as the
// params to record with the step it authorised; none when the node's labels
// cannot be read.
func (c *Controller) authorisedPool(ctx context.Context, inc *types.Incident, auto *recoverymode.Settings) (map[string]string, bool) {
	labels, err := c.nodeLabelsForConfinement(ctx, inc.Target.Node)
	if err != nil {
		return nil, false
	}
	return map[string]string{"pool_label": auto.PoolLabel, "pool": auto.Pool(labels)}, true
}

// openIncidents lists the incidents automation is still working on.
func (c *Controller) openIncidents(ctx context.Context) ([]*types.Incident, error) {
	return c.store.ListIncidents(ctx, store.IncidentFilter{States: activeIncidentStates()})
}

// authorisedBy reports whether a step of the incident was started under actor
// at or after since: an entry into EXECUTING by that actor. Other rows the
// policy writes (a held step, the authorisation note) do not count, or a held
// incident would itself use up the limit that holds it.
func (c *Controller) authorisedBy(ctx context.Context, incidentID, actor string, since time.Time) (bool, error) {
	trail, err := c.decisionTrail(ctx, incidentID)
	if err != nil {
		return false, err
	}
	for _, e := range trail {
		if e.Actor == actor && e.ToState == types.StateExecuting && e.FromState != types.StateExecuting && !e.Time.Before(since) {
			return true, nil
		}
	}
	return false, nil
}

// policyAuthorisationRefusal is the defence in depth behind authorizeAndStartStep:
// a step that needs approval may start only under a person's decision or under
// the live automatic policy named by its actor. It returns "" when the step
// may start.
func (c *Controller) policyAuthorisationRefusal(ctx context.Context, inc *types.Incident, step *playbook.Step, actor string) string {
	if !c.stepNeedsApproval(ctx, inc, step) {
		return ""
	}
	if actor == "" || actor == "system" {
		return "this step needs a person's approval or an automatic policy; none authorised it"
	}
	name, isPolicy := strings.CutPrefix(actor, policyActorPrefix)
	if !isPolicy {
		return "" // a person's recorded decision
	}
	if nodeLevelAction(step) {
		return nodeLevelAlphaReason
	}
	pol, ok := c.automaticPolicyFor(ctx, inc)
	if !ok || pol.Name != name {
		return fmt.Sprintf("policy %q is not the incident's automatic policy any more", name)
	}
	return ""
}

// policyAuthorisationNote is the audit text of an automatic step. EnabledBy
// and EnabledAt are what the policy declares; they are recorded as declared.
func policyAuthorisationNote(pol playbook.Policy, now time.Time) string {
	return fmt.Sprintf("authorised by policy %s: automatic mode declared enabled by %s at %s in generation %d, observed at %s",
		pol.Name, pol.Automatic.EnabledBy, pol.Automatic.EnabledAt.UTC().Format(time.RFC3339),
		pol.Automatic.Generation, now.UTC().Format(time.RFC3339))
}

// nodeReadiness is the optional platform capability the breaker reads.
type nodeReadiness interface {
	NodeReady(ctx context.Context, node string) (bool, error)
}

// nodesReadiness is the optional platform capability to read the readiness of
// all nodes in one request.
type nodesReadiness interface {
	NodesReady(ctx context.Context) (map[string]bool, error)
}

// The audit event of a trip and its parameter that names the policy revision.
const (
	breakerTripAction    = "circuit-breaker-tripped"
	breakerRevisionParam = "revision"
)

// tripBreaker records, durably, that the policy's breaker tripped for its
// current revision. It stays tripped until the policy changes.
func (c *Controller) tripBreaker(ctx context.Context, pol playbook.Policy, inc *types.Incident, reason string) error {
	ops, ok := c.store.(store.OperationalStore)
	if !ok {
		return fmt.Errorf("the store keeps no operational audit")
	}
	return ops.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
		Kind: types.ResourceRecoveryPolicy, ResourceID: pol.Name, Time: time.Now().UTC(),
		Actor: "system", Action: breakerTripAction, Result: reason,
		Params: map[string]string{breakerRevisionParam: pol.Automatic.TripKey(), "incident": inc.ID},
	})
}

// breakerTripped reports whether the breaker tripped for this policy revision.
// A store without an operational audit cannot remember a trip, so it answers
// tripped: the policy then asks a person, which is the safe direction.
func (c *Controller) breakerTripped(ctx context.Context, pol playbook.Policy) (bool, error) {
	ops, ok := c.store.(store.OperationalStore)
	if !ok {
		return true, nil
	}
	return ops.HasOperationalAudit(ctx, types.ResourceRecoveryPolicy, pol.Name,
		breakerTripAction, breakerRevisionParam, pol.Automatic.TripKey())
}

// logOnceStepUnavailable records why a step is held as unavailable: one log
// line per incident, step and reason, and an audit row whenever the denial
// differs from the last policy-scope assessment, not one per tick.
func (c *Controller) logOnceStepUnavailable(inc *types.Incident, step *playbook.Step, reason string) {
	if c.logOnce.first("step-unavailable/" + inc.ID + "/" + step.Name + "/" + reason) {
		c.log.Warn("step held: recovery unavailable", "incident", inc.ID, "step", step.Name, "reason", reason)
	}
	if err := c.recordRecoveryDenied(context.Background(), inc, step.Name+": "+reason); err != nil {
		c.log.Error("recovery-unavailable audit append failed", "incident", inc.ID, "err", stepLogError(err))
	}
}

// nodeLevelAlphaReason: commands run on the node itself (GPU reset, reboot,
// driver reload or reinstall, scripts) are alpha, not validated on real
// hardware. While they are, no automatic policy may authorise them; only a
// person's approval can.
const nodeLevelAlphaReason = "node-level actions are alpha (not validated on real hardware) and need a person's approval; automatic policies cannot authorise them"

// interruptionCordon reports whether step is the cordon of a
// cloud-interruption incident. Policy validation confines that class to the
// checkpoint warning and the cordon.
func interruptionCordon(inc *types.Incident, step *playbook.Step) bool {
	return inc.Class == types.ClassCloudInterruption && step.Action == "platform.cordon"
}

// nodeLevelAction reports whether the step runs a destructive command on the
// node through the agent.
func nodeLevelAction(step *playbook.Step) bool {
	def, ok := action.ByWire(step.Action)
	return ok && def.Kind == action.KindAgent && def.AgentDestructive
}

// logOnceStepHeld records why an automatic policy holds a step (a limit, the
// cool-down, a pool that cannot be read): one log line per incident, step and
// reason, and a hold row when the pass ends, written as recordHold writes
// every hold: again once another hold was recorded after it.
func (c *Controller) logOnceStepHeld(inc *types.Incident, step *playbook.Step, pol playbook.Policy, reason string) {
	if c.logOnce.first(stepHeldKey(inc.ID, step.Name) + reason) {
		c.log.Info("automatic policy holds the step", "incident", inc.ID, "policy", pol.Name, "step", step.Name, "reason", reason)
	}
	c.holds.note(inc.ID, heldNote{step: step.Name, action: step.Action, text: step.Name + " held by policy " + pol.Name + ": " + reason})
}

// stepHeldKey is the logOnce prefix of the holds of an incident's step.
func stepHeldKey(incident, step string) string {
	return "step-held/" + incident + "/" + step + "/"
}

func (c *Controller) drainCheckpointReason(ctx context.Context, id string, policy *recoverymode.Settings) string {
	workers, err := c.IncidentTrainingWorkers(ctx, id)
	if err != nil {
		return "the affected training workers could not be read"
	}
	reader, ok := c.store.(interface {
		TrainingCheckpointsAt(context.Context, string, time.Time) (map[string]time.Time, error)
	})
	if !ok {
		return "checkpoint receipts could not be read"
	}
	now := c.checkpointNowFunc()()
	receipts, err := reader.TrainingCheckpointsAt(ctx, id, now)
	if err != nil {
		return "checkpoint receipts could not be read"
	}
	unknown := workers == nil
	for _, job := range types.GroupAffectedJobs(workers) {
		if job.Owner == nil {
			unknown = true
			continue
		}
		at, found := receipts[job.Owner.UID]
		if !found {
			unknown = true
			continue
		}
		if now.Sub(at).Minutes() > float64(policy.MaxCheckpointAgeMinutes) {
			return "a reported checkpoint is older than the policy allows"
		}
	}
	if unknown && !policy.AllowUnknownCheckpoint {
		return "checkpoint age is unknown for affected training work"
	}
	return ""
}
