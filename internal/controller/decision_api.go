// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// BuildDecisionSnapshot captures the controller-owned facts for a single
// decision.  It is deliberately the only live adapter used by the
// operations service: preview and simulation receive the resulting immutable
// value, never a pointer back into controller state.
func (c *Controller) BuildDecisionSnapshot(ctx context.Context, nodeName string, request decision.Request) (decision.Snapshot, error) {
	return c.buildDecisionSnapshot(ctx, nodeName, request, false)
}

// BuildOperatorDecisionSnapshot is BuildDecisionSnapshot for the operator
// API's routes: a node marked gone whose name the cluster lists again is
// judged as a node with no agent, not by the record and the reports of the
// node that left. The controller's own reads, which its open incidents run
// on, keep the stored record.
func (c *Controller) BuildOperatorDecisionSnapshot(ctx context.Context, nodeName string, request decision.Request) (decision.Snapshot, error) {
	return c.buildDecisionSnapshot(ctx, nodeName, request, true)
}

func (c *Controller) buildDecisionSnapshot(ctx context.Context, nodeName string, request decision.Request, judgeRejoined bool) (decision.Snapshot, error) {
	if c.store == nil {
		return decision.Snapshot{}, fmt.Errorf("decision snapshot: workflow store is unavailable")
	}
	node, err := c.store.GetNode(ctx, nodeName)
	rejoined := false
	if errors.Is(err, store.ErrNotFound) {
		// A node of the cluster that is not in the inventory, such as one
		// whose agent never started, is judged as a node with no agent.
		found, clusterErr := c.NodeInCluster(ctx, nodeName)
		if clusterErr != nil {
			return decision.Snapshot{}, fmt.Errorf("decision snapshot: %w", clusterErr)
		}
		if found {
			node, err = &types.Node{Name: nodeName}, nil
		}
	} else if err == nil && node.DeletedAt != nil && judgeRejoined {
		found, clusterErr := c.NodeInCluster(ctx, nodeName)
		if clusterErr != nil {
			return decision.Snapshot{}, fmt.Errorf("decision snapshot: %w", clusterErr)
		}
		if found {
			node, rejoined = &types.Node{Name: nodeName}, true
		}
	}
	if err != nil {
		return decision.Snapshot{}, err
	}
	// Labels are read from the platform (see inventoryLabels): the store row
	// comes from agent registration, which never carries them, so judging the
	// destructive selector, the live profile selection, and — through the
	// captured Node — a candidate's static selection against the row made
	// every one of them "no match" on a live cluster. The snapshot must carry
	// the labels the machine has right now, and a lookup failure is a failed
	// capture rather than an unlabelled node.
	labels, err := c.inventoryLabels(ctx, node)
	if err != nil {
		return decision.Snapshot{}, fmt.Errorf("decision snapshot: %w", err)
	}
	live := cloneNode(node)
	live.Labels = labels
	node = &live
	now := time.Now().UTC()
	rc := c.runtimeConfig(ctx)
	snapshot := decision.Snapshot{
		HostToolingDisabled: !rc.NodeLevelActions,
		NodeLevelDenial:     rc.NodeLevelDenial,
		DCGMIPathSet:        rc.DCGMIPathSet,
		Version:             decision.EvaluatorVersion,
		EvaluatedAt:         now,
		ConfigDigest:        rc.SourceDigest,
		Node:                cloneNode(node),
		Request:             request,
		AgentMaxAge:         verifyEvidenceMaxAge,
		GlobalPaused:        c.gate != nil && c.gate.Paused(),
		EmergencyStop:       c.gate != nil && c.gate.Paused(),
		ChangeFreeze:        node.Paused,
		EvidenceSources:     []string{"controller"},
		EvidenceRefs: []decision.EvidenceRef{{
			Source:     "controller",
			ID:         "runtime-config/" + firstNonEmpty(rc.SourceDigest, "unknown"),
			ObservedAt: now,
			Digest:     evidenceReferenceDigest("controller", rc.SourceDigest, now.UTC().Format(time.RFC3339Nano)),
		}},
	}
	if request.Class == decision.ActionDiagnostic {
		snapshot.HealthCheckStopReason = c.healthCheckStopReason(ctx, nodeName)
	}
	if request.Class != decision.ActionRemediate {
		// Readiness names why the agent on the node does not start, from the
		// exit code of its Pod, whatever the node's store row says. The
		// controller's own reset admission is the one request class no person
		// reads an explanation of, and it does not wait for the agent Pods.
		snapshot.AgentStartRefusal = c.agentStartRefusedNodes(ctx)[nodeName]
	}
	if !node.AgentLastSeen.IsZero() {
		snapshot.EvidenceSources = append(snapshot.EvidenceSources, "agent")
		snapshot.EvidenceRefs = append(snapshot.EvidenceRefs, decision.EvidenceRef{
			Source:     "agent",
			ID:         "heartbeat/" + firstNonEmpty(node.UID, node.Name),
			ObservedAt: node.AgentLastSeen.UTC(),
			Digest:     evidenceReferenceDigest("agent", node.Name, node.UID, node.AgentLastSeen.UTC().Format(time.RFC3339Nano), string(node.AgentArming)),
		})
	}
	_, active, unresolved := c.maintenanceWindow(ctx, nodeName)
	if unresolved != nil && (request.MaintenanceRequired || !request.AllowDuringMaintenance) {
		// A window that is only taken as active does not satisfy a request
		// that runs in a window alone, and a request that a window blocks is
		// not told that one is open. A request that runs inside and outside a
		// window does not depend on it.
		return decision.Snapshot{}, fmt.Errorf("decision snapshot: %w: load labels for node %q: %w", operations.ErrUnavailable, nodeName, unresolved)
	}
	snapshot.MaintenanceActive = active
	if request.Class == decision.ActionRemediate || request.Class == decision.ActionAutonomous {
		selector := rc.DestructiveSelector
		if len(selector) > 0 && !labelsMatchSelector(selector, node.Labels) {
			snapshot.SelectorExcluded = true
		}
	}
	if request.Class != decision.ActionObserve {
		incidents, listErr := c.store.ListIncidents(ctx, store.IncidentFilter{Node: nodeName, Nonterminal: true})
		if listErr != nil {
			return decision.Snapshot{}, fmt.Errorf("decision snapshot: list node incidents: %w", listErr)
		}
		for _, incident := range incidents {
			if incident == nil || incident.State.Terminal() {
				continue
			}
			snapshot.IncidentConflict = true
			if incident.RemediationSlotHeld {
				snapshot.OwnershipConflict = true
			}
		}
		// An active queue lease is a second, independent ownership signal: the
		// incident slot can be clear while an agent is still running a bounded
		// diagnostic or finishing a previous action. Stores that cannot inspect
		// live leases fail closed for an effect-capable request rather than
		// allowing a new owner to race an unknown executor.
		leases, ok := c.store.(store.ActiveActionLeaseInspector)
		if !ok {
			snapshot.OwnershipConflict = true
		} else {
			active, leaseErr := leases.HasActiveActionLease(ctx, nodeName)
			if leaseErr != nil {
				return decision.Snapshot{}, fmt.Errorf("decision snapshot: inspect node action lease: %w", leaseErr)
			}
			snapshot.OwnershipConflict = snapshot.OwnershipConflict || active
		}
	}

	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return snapshot, nil // evaluator turns unavailable evidence into Unknown.
	}
	allReports, err := reports.ListAcceleratorReports(ctx, nodeName)
	if err != nil {
		return decision.Snapshot{}, fmt.Errorf("decision snapshot: list accelerator reports: %w", err)
	}
	if rejoined {
		// The reports kept under the name are those of the node that left.
		allReports = nil
	}
	if len(allReports) == 0 {
		// Readiness tells a node with no accelerator detected, and a GPU node
		// that no profile selects, from one whose evidence is missing, says
		// since when no agent has reported from a node with no accelerator
		// detected whose agent is silent, names the profile of a GPU node
		// whose first report is due, and says why the agent that reports
		// from a node with NVIDIA GPUs sees none and which profile selects
		// that node. A Quick or Extended health check is decided there as
		// readiness is, unless the node's agent refuses to start; every other
		// request, and one with no class, is captured as before.
		if request.Class != "" && decision.JudgedAsReadiness(snapshot) {
			snapshot.AcceleratorPresence = c.acceleratorPresence(ctx, node)
			switch {
			case snapshot.AcceleratorPresence == decision.AcceleratorPresenceNone && decision.AgentSilent(snapshot):
				snapshot.AgentSilentSince = snapshot.Node.AgentLastSeen.UTC()
			case snapshot.AcceleratorPresence == decision.AcceleratorPresenceUnseen && decision.AgentSilent(snapshot):
				// A silent agent says nothing about what it sees now.
				snapshot.AcceleratorPresence = ""
			case snapshot.AcceleratorPresence == decision.AcceleratorPresenceUnseen:
				snapshot.GPUVisibilityReason = c.agentGPUAccessReason(ctx)
			}
			snapshot.Profile, snapshot.ProfileSelection = unreportedProfile(rc.AcceleratorProfiles, node)
			snapshot.FirstReportDue = snapshot.Profile != nil
			if snapshot.AcceleratorPresence == decision.AcceleratorPresenceUnseen {
				// The agent registered no GPU, so the profile is named for
				// the NVIDIA GPUs the node shows, as runtime-contract
				// coverage names it. Only one that alone selects the node is
				// named; the decision stays that of an agent that does not
				// see the GPUs.
				if profile, err := (config.Config{AcceleratorProfiles: rc.AcceleratorProfiles}).ResolveAcceleratorRuntimeProfile(node.Labels, types.AcceleratorVendorNVIDIA); err == nil {
					snapshot.Profile = profile
				}
			}
		}
		return snapshot, nil
	}
	sort.Slice(allReports, func(i, j int) bool { return allReports[i].Vendor < allReports[j].Vendor })
	selected := allReports[0]
	// A device reset currently has a defined NVIDIA runtime contract.  Prefer
	// the NVIDIA report when both vendors are present instead of basing the
	// answer on database order.
	if request.AcceleratorAction == types.AcceleratorActionResetDevice {
		for _, report := range allReports {
			if report.Vendor == types.AcceleratorVendorNVIDIA {
				selected = report
				break
			}
		}
	}
	snapshot.Report = selected
	if selected == nil || !selected.Vendor.Valid() {
		return snapshot, nil
	}
	if request.AcceleratorAction == types.AcceleratorActionResetDevice && request.Scope == types.AcceleratorScopePhysicalDevice {
		// A device-scoped reset carries its topology classification so the
		// shared evaluator refuses what the reset gate refuses. Captured only
		// for that request shape: node-scoped and observe-class decisions are
		// evaluated exactly as before.
		classification := classifyTopology(c.topologySnapshot(ctx, node, node.Labels, selected, now))
		snapshot.Topology = &classification
	}
	if strings.HasPrefix(selected.RuntimeVersion, "dcgm-") {
		// The report's runtime version is accepted only after the agent's
		// bounded local DCGM probe, so this label means a current DCGM-backed
		// capability fact is actually present rather than merely configured.
		snapshot.EvidenceSources = append(snapshot.EvidenceSources, "dcgm")
		snapshot.EvidenceRefs = append(snapshot.EvidenceRefs, decision.EvidenceRef{
			Source:     "dcgm",
			ID:         "accelerator-report/" + nodeName + "/" + string(selected.Vendor),
			ObservedAt: selected.ObservedAt.UTC(),
			Digest:     evidenceReferenceDigest("dcgm", nodeName, string(selected.Vendor), selected.RuntimeVersion, selected.ObservedAt.UTC().Format(time.RFC3339Nano)),
		})
	}
	profile, err := (config.Config{AcceleratorProfiles: rc.AcceleratorProfiles}).ResolveAcceleratorRuntimeProfile(node.Labels, selected.Vendor)
	if err == nil {
		snapshot.Profile = profile
		if snapshot.ConfigDigest == "" {
			snapshot.ConfigDigest = decision.ConfigDigest(profile)
		}
		return snapshot, nil
	}
	// A missing/ambiguous selection is represented to the evaluator as an
	// observation-only profile mismatch; it never selects arbitrarily.
	// ProfileSelection says which of the two it is.
	switch {
	case errors.Is(err, config.ErrNoAcceleratorRuntimeProfile):
		snapshot.ProfileSelection = decision.ProfileSelectionNone
		return snapshot, nil
	case errors.Is(err, config.ErrAmbiguousAcceleratorRuntimeProfile):
		snapshot.ProfileSelection = decision.ProfileSelectionAmbiguous
		return snapshot, nil
	}
	return decision.Snapshot{}, fmt.Errorf("decision snapshot: select runtime profile: %w", err)
}

// noAcceleratorDetected says whether no accelerator is detected on node, given
// the accelerator reports stored from it: none was ever stored and
// acceleratorPresence is none. Readiness is NotApplicable with NoAccelerators
// for such a node, and its device topology is none.
func (c *Controller) noAcceleratorDetected(ctx context.Context, node *types.Node, reports []*types.AgentAcceleratorReport) bool {
	return len(reports) == 0 && c.acceleratorPresence(ctx, node) == decision.AcceleratorPresenceNone
}

// acceleratorPresence says, for a node from which no accelerator report was
// ever stored and whose agent registered with no GPU, whether no accelerator
// was detected on it: the platform says the node advertises no accelerator
// resource and carries no label that GPU or TPU nodes carry. Or whether the
// agent does not see the node's NVIDIA GPUs: the node advertises an
// nvidia.com/ resource or carries an nvidia.com/ label. It is empty where no
// agent ever registered on the node, where the agent registered a GPU, where
// the node shows only other accelerators, and where the platform cannot tell,
// does not find the node, or fails to read it: the node's evidence is then
// missing, as before.
func (c *Controller) acceleratorPresence(ctx context.Context, node *types.Node) decision.AcceleratorPresence {
	if node.AgentLastSeen.IsZero() || len(node.GPUs) > 0 {
		return ""
	}
	observer, ok := c.platform.(platform.AcceleratorSignObserver)
	if !ok {
		return ""
	}
	signs, found, err := observer.NodeAcceleratorSigns(ctx, node.Name)
	if err != nil {
		c.log.Debug("decision snapshot: accelerator signs unavailable", "node", node.Name, "err", err)
		return ""
	}
	switch {
	case !found:
		return ""
	case len(signs) == 0:
		return decision.AcceleratorPresenceNone
	case slices.ContainsFunc(signs, func(sign string) bool { return strings.HasPrefix(sign, "nvidia.com/") }):
		return decision.AcceleratorPresenceUnseen
	}
	return ""
}

// unreportedProfile says, for a node from which no accelerator report was
// ever stored, which AcceleratorRuntimeProfile selects it for the vendor of
// the GPUs its agent registered: the one that does, or that none does, or
// more than one. The operator-managed agent asks the controller the same
// question and sends no report while no profile selects its node, so such a
// node waits for a profile, not for evidence; a node that one profile
// selects waits for its first report. Both are empty where the agent
// registered no GPU of a known vendor.
func unreportedProfile(profiles []config.AcceleratorRuntimeProfile, node *types.Node) (*config.AcceleratorRuntimeProfile, decision.ProfileSelection) {
	vendor := types.GPUVendor(node.GPUs)
	if vendor == "" {
		return nil, ""
	}
	profile, err := (config.Config{AcceleratorProfiles: profiles}).ResolveAcceleratorRuntimeProfile(node.Labels, vendor)
	switch {
	case err == nil:
		return profile, ""
	case errors.Is(err, config.ErrNoAcceleratorRuntimeProfile):
		return nil, decision.ProfileSelectionNone
	case errors.Is(err, config.ErrAmbiguousAcceleratorRuntimeProfile):
		return nil, decision.ProfileSelectionAmbiguous
	}
	return nil, ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// evidenceReferenceDigest avoids putting mutable, raw evidence in an API
// response while still giving an operator a stable integrity handle for each
// source fact captured into a DecisionSnapshot.
func evidenceReferenceDigest(parts ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "sha256:" + hex.EncodeToString(hash[:])
}

// LiveAdmissionDecision is the compatibility seam between the established
// remediation state machine and the shared evaluator. Every live
// accelerator admission captures the same immutable input shape used by
// preview/simulation/autonomy. The existing fine-grained step gates remain
// authoritative during the compatibility window; their outcome is
// compared and logged rather than silently changing a running fleet's
// historical admission behavior.
func (c *Controller) LiveAdmissionDecision(ctx context.Context, nodeName string, request decision.Request) (decision.Result, error) {
	snapshot, err := c.BuildDecisionSnapshot(ctx, nodeName, request)
	if err != nil {
		return decision.Result{}, err
	}
	started := time.Now()
	result := decision.Evaluate(snapshot)
	metrics.DecisionEvaluationSeconds.WithLabelValues("live-admission").Observe(time.Since(started).Seconds())
	metrics.DecisionEvaluations.WithLabelValues("live-admission", string(result.State)).Inc()
	for _, reason := range result.ReasonCodes {
		switch reason {
		case decision.ReasonEvidenceStale, decision.ReasonNoHealthyAgent, decision.ReasonEvidenceSourceMissing:
			metrics.DecisionEvidenceStale.WithLabelValues("live-admission", string(reason)).Inc()
		}
	}
	return result, nil
}

// cloneNode avoids aliases to mutable inventory maps/slices in a persisted
// snapshot.
func cloneNode(node *types.Node) types.Node {
	if node == nil {
		return types.Node{}
	}
	out := *node
	if node.Labels != nil {
		out.Labels = make(map[string]string, len(node.Labels))
		for key, value := range node.Labels {
			out.Labels[key] = value
		}
	}
	out.GPUs = append([]types.GPUInfo(nil), node.GPUs...)
	return out
}

// Operations returns the durable service when the configured store
// supports it.  The HTTP adapter uses this narrow accessor to fail closed on
// unsupported deployments.
func (c *Controller) Operations() *operations.Manager { return c.operations }

// CreateIncidentFromSimulation is the explicit bridge from a frozen
// simulation to the existing incident state machine.  It persists through the
// same transaction/audit path as a manual signal, then returns the durable
// incident it opened or attached to.
func (c *Controller) CreateIncidentFromSimulation(ctx context.Context, signal types.Signal) (*types.Incident, error) {
	if err := c.IngestSignal(ctx, signal); err != nil {
		return nil, err
	}
	incident, err := c.store.GetOpenIncident(ctx, signal.Target, signal.Class)
	if err != nil {
		return nil, err
	}
	return incident, nil
}
