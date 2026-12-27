// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// quiesceableComponents maps the process name a node reports to the GPU
// Operator component that owns it.
//
// The mapping exists so the controller can tell, before touching a node,
// whether it has any way to release a given holder. Linux truncates process
// names to 15 characters, which is why these are prefixes rather than exact
// names: `nvidia-device-plugin` arrives as `nvidia-device-p`.
var quiesceableComponents = map[string]string{
	"nv-hostengine":   "dcgm",
	"dcgm-exporter":   "dcgm-exporter",
	"nvidia-device-p": "device-plugin",
}

// hostQuiescedCommands are released by the agent on the node itself, so no
// Kubernetes label has to exist for them.
var hostQuiescedCommands = map[string]bool{
	"nvidia-persiste": true, // nvidia-persistenced, truncated by the kernel
}

// ResetObstruction explains why a reset cannot succeed on a node.
type ResetObstruction struct {
	// Holder is the process, as the node reported it.
	Holder types.AgentDeviceHolder
	// Reason is operator-facing and says what to do about it.
	Reason string
}

func (o ResetObstruction) String() string {
	return fmt.Sprintf("%s(%d) holds %s: %s", o.Holder.Command, o.Holder.PID, o.Holder.Device, o.Reason)
}

// resetObstructions reports the holders that would defeat a reset on this node
// and that KubeNeuron cannot release.
//
// The point is timing. Every one of these would be caught later by the node-side
// preflight, but by then a playbook has cordoned the node, evicted its
// workloads, and stood the vendor's monitoring down — all for a reset that was
// never going to run. Answering from the accelerator report instead lets the
// refusal happen before the first disruptive step.
//
// A nil holder list means the agent did not look, which is not evidence of a
// clear device; it produces no obstruction here and the node-side preflight
// remains the backstop. An empty list means the node looked and found nothing.
func resetObstructions(node *types.Node, holders []types.AgentDeviceHolder, forbidden []string) []ResetObstruction {
	forbid := forbiddenCommands(forbidden)
	var out []ResetObstruction
	for _, holder := range holders {
		command := strings.TrimSpace(holder.Command)
		switch {
		case forbid[command]:
			out = append(out, ResetObstruction{Holder: holder,
				Reason: "declared in spec.safety.quiesce.forbidResetWhenPresent, so this node is not reset per-device"})
		case hostQuiescedCommands[command]:
			// The agent stops these itself; nothing has to be true of the node.
		default:
			component, quiesceable := quiesceableComponents[command]
			if !quiesceable {
				out = append(out, ResetObstruction{Holder: holder, Reason: strings.Join([]string{
					"KubeNeuron has no way to release this process",
					"stand it down before the reset, or declare it in spec.safety.quiesce.forbidResetWhenPresent",
				}, "; ")})
				continue
			}
			if !componentIsOperatorManaged(node, component) {
				// The label is how the GPU Operator is asked to remove the
				// component. Its absence means this instance came from
				// somewhere else — on EKS, the machine image — and flipping
				// labels will do nothing to it.
				out = append(out, ResetObstruction{Holder: holder, Reason: fmt.Sprintf(
					"not managed by the GPU Operator on this node (no %s%s label), so the quiesce cannot stand it down; "+
						"install the operator's own %s and remove the one from the machine image",
					acceleratorDeployLabelPrefix, component, component)})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Holder.Command != out[j].Holder.Command {
			return out[i].Holder.Command < out[j].Holder.Command
		}
		return out[i].Holder.PID < out[j].Holder.PID
	})
	return dedupeObstructionsByCommand(out)
}

func forbiddenCommands(forbidden []string) map[string]bool {
	forbid := map[string]bool{}
	for _, name := range forbidden {
		if name = strings.TrimSpace(name); name != "" {
			forbid[name] = true
		}
	}
	return forbid
}

// holdersJudgedWithoutLabels returns the holders that resetObstructions judges
// without the node's labels: all but the GPU Operator's components, of which
// the labels tell who manages them.
func holdersJudgedWithoutLabels(holders []types.AgentDeviceHolder, forbidden []string) []types.AgentDeviceHolder {
	forbid := forbiddenCommands(forbidden)
	return slices.DeleteFunc(slices.Clone(holders), func(h types.AgentDeviceHolder) bool {
		command := strings.TrimSpace(h.Command)
		_, component := quiesceableComponents[command]
		return component && !forbid[command]
	})
}

// dedupeObstructionsByCommand keeps one entry per process. A holder of three
// device nodes is one thing to fix, not three.
func dedupeObstructionsByCommand(in []ResetObstruction) []ResetObstruction {
	seen := map[string]bool{}
	var out []ResetObstruction
	for _, o := range in {
		key := fmt.Sprintf("%s/%d", o.Holder.Command, o.Holder.PID)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, o)
	}
	return out
}

// acceleratorDeployLabelPrefix is the GPU Operator's per-component switch. It is
// duplicated from the Kubernetes platform on purpose: the controller must be
// able to reason about the label without depending on a platform that may not
// be Kubernetes at all.
const acceleratorDeployLabelPrefix = "nvidia.com/gpu.deploy."

// componentIsOperatorManaged reports whether the quiesce could actually stand
// this component down — which is a question about the label's VALUE, not its
// presence.
//
// The quiesce skips any component whose label is not exactly "true". Asking
// only whether the key exists therefore answered a different question than the
// one the caller needs, and answered it in the permissive direction: with
// nvidia.com/gpu.deploy.dcgm=false and nv-hostengine still holding the device,
// refuseInfeasibleReset reported nothing standing in the way, the ladder
// cordoned and drained the node, the quiesce stood nothing down, and the reset
// failed on the holder it had just been told was releasable. That preflight
// exists precisely to refuse a doomed reset BEFORE the first cordon, so being
// wrong here costs a node's worth of evicted tenant work for a repair that was
// never going to happen. A GPU Operator mid-upgrade produces exactly this.
func componentIsOperatorManaged(node *types.Node, component string) bool {
	if node == nil || node.Labels == nil {
		return false
	}
	return node.Labels[acceleratorDeployLabelPrefix+component] == acceleratorDeployLabelEnabled
}

// acceleratorDeployLabelEnabled is the only value the quiesce acts on. Named
// rather than spelled inline at each site, because the two sites disagreeing
// about it is the whole defect above.
const acceleratorDeployLabelEnabled = "true"

// refuseInfeasibleReset reports why a playbook containing a GPU reset cannot
// work on this node, or nil when nothing is known to stand in the way.
//
// It runs once, before the playbook's first step, and it is deliberately
// different in kind from the capability gate. The gate holds when evidence is
// missing, because evidence can arrive. This refuses when the node reports a
// fact that will not change on its own — a process holding the GPU that nothing
// in KubeNeuron can release — so waiting would only postpone the same failure
// until after the node had been cordoned and drained.
//
// Escalating here, while idleGuardStopped quarantines on what looks like the
// same fact, is not an inconsistency — the two see it at different points with
// different information, and the difference is what makes each right:
//
//   - Here, nothing has been disrupted yet, and escalation climbs to a rung
//     that begins with cordon and drain and requires a human approval before
//     the reboot itself. A workload holding the device is moved gracefully by
//     that drain, not killed. The alternative — parking — leaves a degraded
//     GPU in service because somebody was using it.
//   - The idle guard runs as a step INSIDE the ladder, after that cordon and
//     drain have already happened. A holder still present there is one the
//     graceful path could not move, so the next rung's drain would not help
//     either, and escalating really would be trading the workload for the
//     device. Quarantine is the honest answer at that point.
//
// Written down because reading either site alone makes the other look wrong.
func (c *Controller) refuseInfeasibleReset(ctx context.Context, inc *types.Incident, book *playbook.Playbook) error {
	if book == nil || !playbookResetsAGPU(book) {
		return nil
	}
	// The STRUCTURAL refusals below run for a dry-run incident too. They read
	// permanent reported facts — no device UUID, a reset scoped to a vendor
	// this incident is not about, a node whose report says it offers no GPU
	// reset — and refusing costs nothing, because a dry-run ladder disrupts
	// nothing either way.
	//
	// Skipping them made the simulation model a strictly MORE capable system
	// than the live one: on AMD silicon, ecc-dbe walked its whole ladder in
	// dry-run and landed in "would have recovered", while the same incident
	// live is refused before the first disruptive step and parked for a human.
	// The pilot checklist's entire premise is to sit in dry-run and read what
	// this would have got you, and that number was inflated worst on exactly
	// the fleets where the honest answer is "nothing".
	//
	// The holder check further down stays waived for dry-run: which processes
	// hold a device is live state that changes between now and any real run,
	// so refusing on it would report a permanent verdict about a temporary
	// fact.
	if inc.Target.GPUUUID == "" {
		// An unattributed incident (kmsg PCI->GPU resolution failed while
		// nvidia-smi was wedged) carries no device to reset, and only a signal
		// that names the device can supply one. It may never come, so refuse
		// it here — before the first cordon/drain — and let the ladder escalate to
		// the reboot rung, which works without a UUID. Without this the incident
		// would drain the node and then re-deny the reset on every reconcile tick,
		// silently, forever.
		device := "the accelerators"
		if inc.Target.PCIAddr != "" {
			device = "the device at PCI " + inc.Target.PCIAddr
		}
		return resetHandoverError{
			cause: errResetTargetUnattributed,
			handover: handover{
				What:    fmt.Sprintf("playbook %q resets a device, but incident %s names no device (vendor %s, no device ID); %s.", book.Name, inc.ID, cmp.Or(inc.Vendor, "unknown"), errResetTargetUnattributed),
				Check:   fmt.Sprintf("Check %s on node %s, then close the incident with", device, inc.Target.Node),
				Command: resolveCommand(inc.ID),
			},
		}
	}
	if vendor, mismatched := resetVendorMismatch(inc, book); mismatched {
		return mismatchedResetHandover(inc, book.Name, fmt.Errorf("playbook %q resets a %s GPU but incident %s is about a %s device; that reset can never run: %w",
			book.Name, vendor, inc.ID, inc.Vendor, errResetVendorMismatch))
	}
	absent, err := c.resetVendorAbsentFromNode(ctx, inc, book)
	if err != nil {
		return unreadResetInventory{error: err}
	}
	if absent != "" {
		return mismatchedResetHandover(inc, book.Name, fmt.Errorf("playbook %q resets a %s GPU but node %s reports no %s runtime; that reset can never run: %w",
			book.Name, absent, inc.Target.Node, absent, errResetVendorMismatch))
	}
	// A node whose fresh report says no GPU reset can succeed there, because
	// the guest has no PCI reset for the device: the ladder moves on before the
	// cordon and drain a reset step would otherwise follow and then be held
	// after.
	reason, unavailable, err := c.checkResetUnavailable(ctx, inc)
	if err != nil {
		return unreadResetInventory{error: err}
	}
	if unavailable {
		return resetUnavailableError{playbook: book.Name, node: inc.Target.Node, reason: reason}
	}
	if c.simulating(ctx, inc) {
		return nil // the holder check below reads live state; see above
	}
	// A runtime profile that does not allow the reset: the gate would refuse
	// the step after the cordon and drain before it, whatever the agent
	// reports. Live incidents only, as the gate is waived for a dry-run one.
	profile, refused, err := c.resetNotAllowed(ctx, inc)
	if err != nil {
		return unreadResetInventory{error: err}
	}
	if refused {
		return resetNotAllowedError{playbook: book.Name, node: inc.Target.Node, profile: profile}
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return nil
	}
	// Read the report for the incident's OWN vendor. Reading NVIDIA's on an AMD
	// incident asked a question about the wrong runtime: it found nothing,
	// returned nil, and the obstruction check silently no-opped — conservative
	// in direction, but it meant this preflight protected nothing outside
	// NVIDIA while appearing to run.
	vendor := inc.Vendor
	if !vendor.Valid() {
		vendor = types.AcceleratorVendorNVIDIA
	}
	report, err := reports.GetAcceleratorReport(ctx, inc.Target.Node, vendor)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return unreadResetInventory{error: err}
	}
	if err != nil || report == nil || report.DeviceHolders == nil {
		// No report, or an agent that did not look. The node-side preflight
		// stays the backstop; refusing on absent evidence would block resets on
		// every fleet running an older agent.
		return nil
	}
	forbidden := c.forbiddenHolders(ctx)
	holders := holdersJudgedWithoutLabels(report.DeviceHolders, forbidden)
	node := &types.Node{Name: inc.Target.Node}
	if len(holders) < len(report.DeviceHolders) {
		// The labels of the Node object itself: the accelerator list omits a
		// live node while its device plugin restarts, and labels that were not
		// read are no sign that the GPU Operator does not manage a holder.
		labels, err := c.nodeLabelsForConfinement(ctx, inc.Target.Node)
		switch {
		case err == nil:
			node.Labels, holders = labels, report.DeviceHolders
		case errors.Is(err, errNodeAbsent), errors.Is(err, errNodeNotListed):
			// Without the Node nothing tells who manages a holder. The
			// preflight on the node, right before the reset, still checks them.
		case len(resetObstructions(node, holders, forbidden)) == 0:
			return unreadResetInventory{error: err, labels: true}
		}
	}
	obstructions := resetObstructions(node, holders, forbidden)
	if len(obstructions) == 0 {
		return nil
	}
	return fmt.Errorf("playbook %q resets a GPU, which cannot succeed on %s: %s",
		book.Name, inc.Target.Node, FormatObstructions(obstructions))
}

// playbookResetsAGPU reports whether any step performs a capability-gated
// physical reset — a registry fact, so a second gated reset action (another
// vendor's) is covered without editing this function.
func playbookResetsAGPU(book *playbook.Playbook) bool {
	for i := range book.Steps {
		if resetGated(&book.Steps[i]) {
			return true
		}
	}
	return false
}

// resetGated reports whether the step performs a capability-gated physical
// reset.
func resetGated(step *playbook.Step) bool {
	def, ok := action.ByWire(step.Action)
	return ok && def.CapabilityGate == action.CapabilityNVIDIAReset
}

// A failed lookup says nothing about the feasibility of a reset. labels is
// true when the node's labels are what could not be read.
type unreadResetInventory struct {
	error
	labels bool
}

func (e unreadResetInventory) subject() string {
	if e.labels {
		return "the node's labels"
	}
	return "the node inventory"
}

// checkInfeasibleReset is refuseInfeasibleReset for the reconcile walk. A read
// that failed is made again after checkTurnAge; until then the incident is held
// by that failure, which is never taken for an answer.
func (c *Controller) checkInfeasibleReset(ctx context.Context, inc *types.Incident, book *playbook.Playbook) error {
	if !playbookResetsAGPU(book) {
		return nil
	}
	key := retryKey{inc.ID, retryResetPreflight}
	var unread unreadResetInventory
	try, done := retryIn(ctx, key)
	if !try {
		if errors.As(lastFailure(ctx, key), &unread) {
			return unread
		}
		return errRetryLater
	}
	err := c.refuseInfeasibleReset(ctx, inc, book)
	if errors.As(err, &unread) {
		done(unread)
	} else {
		done(nil)
	}
	return err
}

// resetVendorAbsentFromNode catches the same impossibility as
// resetVendorMismatch, from the other side: the NODE, not the incident.
//
// Only the mismatch is inert in this build. A failed read holds the first
// step until the inventory can be read. internal/accelerator carries one
// adapter, so every report a node can produce says nvidia and the only action
// with a declared vendor needs nvidia — the lookup below can never miss. The
// failure described next is therefore one this build cannot reach; it becomes
// reachable the day a second adapter lands, which is when a check written
// afterwards would be written under pressure. TestAttestedVendorsMatchThe
// Adapters is what will notice that day arriving.
//
// An incident that never learned its vendor — a manual operator trigger, a
// metric alert — bound to a playbook whose reset targets a vendor the machine
// does not run would otherwise pass every check here, cordon and drain the
// node, and only then fail at the reset step on missing evidence: a hold with
// no deadline, re-denying on every tick, with the node left drained and
// nobody paged. That is exactly the failure errResetVendorMismatch exists to
// prevent, reached through a different door.
//
// It requires POSITIVE evidence of the mismatch: at least one report from this
// node, and none from the vendor the reset needs. A node that has simply not
// reported yet — a fresh install, a restarted agent — reports nothing at all
// and is left alone, because "no evidence yet" and "evidence of a different
// runtime" are not the same claim.
func (c *Controller) resetVendorAbsentFromNode(ctx context.Context, inc *types.Incident, book *playbook.Playbook) (types.AcceleratorVendor, error) {
	if inc.Vendor.Valid() {
		return "", nil // resetVendorMismatch already answered this
	}
	reports, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		return "", nil
	}
	present, err := reports.ListAcceleratorReports(ctx, inc.Target.Node)
	if err != nil || len(present) == 0 {
		return "", err
	}
	has := make(map[types.AcceleratorVendor]bool, len(present))
	for _, r := range present {
		has[r.Vendor] = true
	}
	for i := range book.Steps {
		def, ok := action.ByWire(book.Steps[i].Action)
		if !ok || def.Vendor == "" || has[def.Vendor] {
			continue
		}
		return def.Vendor, nil
	}
	return "", nil
}

// resetVendorMismatch reports the vendor a playbook's reset is scoped to when
// the incident is about a DIFFERENT vendor's device. An incident with no
// vendor (an alert, a manual trigger, or a row predating the column) constrains nothing
// and never mismatches, so this cannot refuse anything that worked before the
// field existed.
func resetVendorMismatch(inc *types.Incident, book *playbook.Playbook) (types.AcceleratorVendor, bool) {
	if !inc.Vendor.Valid() {
		return "", false
	}
	for _, step := range book.Steps {
		def, ok := action.ByWire(step.Action)
		if !ok || def.Vendor == "" || def.Vendor == inc.Vendor {
			continue
		}
		return def.Vendor, true
	}
	return "", false
}

// FormatObstructions renders obstructions for one operator-facing message.
func FormatObstructions(obstructions []ResetObstruction) string {
	parts := make([]string, 0, len(obstructions))
	for _, o := range obstructions {
		parts = append(parts, o.String())
	}
	return strings.Join(parts, "; ")
}

type resetHandoverError struct {
	handover
	cause error
}

func (e resetHandoverError) Error() string {
	if cause := e.auditParams["cause"]; cause != "" {
		return cause
	}
	return e.message()
}
func (e resetHandoverError) Unwrap() error { return e.cause }

func mismatchedResetHandover(inc *types.Incident, book string, cause error) resetHandoverError {
	return resetHandoverError{cause: cause, handover: handover{
		What:        fmt.Sprintf("Playbook %s includes an accelerator reset that cannot run for this incident: the vendor of the incident's device or the accelerator runtime on node %s does not match the reset step.", book, inc.Target.Node),
		Check:       "Check the playbook bound to this incident class and the accelerator runtime on the node. After you repair the node by hand, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": cause.Error()},
	}}
}
