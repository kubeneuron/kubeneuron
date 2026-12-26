// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/shell"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A metric alert names its node by a label that whoever sends the alert
// writes: two clusters behind one Alertmanager can send alerts for two
// machines with the same node name. Before the first step of an incident that
// only an alert reported, the node's own agent must therefore list the GPU
// that the alert names, in a report stored after the opening.

const (
	// openAction is the audit action of an incident's first row.
	openAction = "open"
	// alertMatchedAction is the audit action of the row that records that the
	// node's agent lists the GPU the alert names. It is decided once: a GPU
	// that drops off the list later does not take the incident back.
	alertMatchedAction = "alert-matched"
	// gpuIndexAction is the audit action of the row that records that the
	// incident took another index of its GPU from the node: from the agent's
	// list, or from the signal that confirmed the incident. The index that
	// comes with an alert's match is in the alertMatchedAction row.
	gpuIndexAction = "gpu-index-updated"
	// vendorAction is the audit action of the row that records that an open
	// incident without a vendor took one from the node's own signal.
	vendorAction = "vendor-identified"
	// signalSourceParam, on the open row, is the source of the signal that
	// opened the incident. Releases before it did not write it.
	signalSourceParam = "signal_source"
	// agentReportBeforeParam is the time of the last agent report that the
	// controller had stored when it wrote the row: on the open row of an
	// incident an alert opened and on this check's hold row. It identifies
	// that report. It is compared for equality only, never as a time.
	agentReportBeforeParam = "agent_report_before"
	noAgentReport          = "none"
	// alertHoldParam marks this check's rows among the recovery-held rows.
	alertHoldParam = types.HeldForParam
	alertHoldValue = types.HeldForAgentReport

	recoveryHeldAction = "recovery-held"
)

// alertReportWait is how long an incident waits for a report of the node's
// agent before it goes to a person.
const alertReportWait = 5 * time.Minute

// alertMatch is what the node's own agent says about the GPU an alert names.
type alertMatch int

const (
	alertNoReport     alertMatch = iota // no current report to compare with
	alertMatched                        // the agent lists the GPU
	alertNamesNoGPU                     // the alert carries no GPU UUID
	alertNoGPUListed                    // the agent lists no GPU at all
	alertGPUNotListed                   // the agent lists other GPUs only
)

// reportIdentity identifies the last agent report stored for node.
func reportIdentity(node *types.Node) string {
	if node == nil || node.AgentLastSeen.IsZero() {
		return noAgentReport
	}
	return node.AgentLastSeen.UTC().Format(time.RFC3339Nano)
}

// openParams returns the parameters of an incident's open row: the signal's
// evidence, the signal's source and, for an alert, the last report of the
// node's agent. node is the row read in the transaction that opens the
// incident, so a different report was stored after the opening.
func openParams(sig types.Signal, node *types.Node) map[string]string {
	params := maps.Clone(sig.Evidence)
	if params == nil {
		params = map[string]string{}
	}
	delete(params, agentReportBeforeParam)
	if sig.Source == types.SourceAlertmanager {
		params[agentReportBeforeParam] = reportIdentity(node)
	}
	params[signalSourceParam] = string(sig.Source)
	return params
}

// openedByAlert reports whether open, the first row of an incident, says that
// a metric alert opened it. v1.0.0-rc.1 and v1.0.0-rc.2 did not write the
// source: only an alert's evidence has an alert name, and a row without any
// parameters does not say, so it counts as an alert's.
func openedByAlert(open *types.AuditEntry) bool {
	if source, ok := open.Params[signalSourceParam]; ok {
		return source == string(types.SourceAlertmanager)
	}
	return len(open.Params) == 0 || open.Params["alertname"] != ""
}

// alertRecord is what an incident's audit trail says about this check.
type alertRecord struct {
	// alertOnly: an alert opened the incident, and neither the node's own
	// report of the class nor a match has been recorded since.
	alertOnly bool
	// ran: a step of the incident has started.
	ran bool
	// before is the report the next one must differ from; "" when no row
	// says it.
	before string
	// held is the first hold row of this check; holds says that the hold the
	// incident shows now is one of this check.
	held  *types.AuditEntry
	holds bool
}

// settled reports whether this check has nothing left to ask. No later row
// changes that.
func (r alertRecord) settled() bool { return !r.alertOnly || r.ran }

// readAlertRecord reads trail. An incident without an open row is not an
// alert's: the controller writes that row in the transaction that creates
// the incident.
func readAlertRecord(trail []*types.AuditEntry) alertRecord {
	var rec alertRecord
	opened, settled := false, false
	for _, e := range trail {
		if e == nil {
			continue
		}
		if e.FromState == types.StateExecuting || e.ToState == types.StateExecuting {
			rec.ran = true
		}
		row := auditRow(e)
		switch {
		case row.Control(openAction) && !opened:
			opened = true
			rec.alertOnly = openedByAlert(e)
			rec.before = e.Params[agentReportBeforeParam]
		case row.Control(alertMatchedAction), row.Control(evidence.ConfirmAction):
			settled = true
		case row.Control(recoveryHeldAction) && e.Params[alertHoldParam] == alertHoldValue:
			if rec.held == nil {
				rec.held = e
			}
			if rec.before == "" {
				rec.before = e.Params[agentReportBeforeParam]
			}
		}
	}
	rec.alertOnly = rec.alertOnly && !settled
	hold := types.CurrentHold(trail)
	rec.holds = hold != nil && hold.Params[alertHoldParam] == alertHoldValue
	return rec
}

// currentAgentReport reports whether node is the Node the incident is about
// and its agent reported in the last verifyEvidenceMaxAge.
func currentAgentReport(inc *types.Incident, node *types.Node, now time.Time) bool {
	if !currentNodeRow(inc, node) {
		return false
	}
	age := now.Sub(node.AgentLastSeen)
	return age >= 0 && age <= verifyEvidenceMaxAge
}

// currentNodeRow reports whether node is a row of the Node the incident is
// about, and that Node still exists.
func currentNodeRow(inc *types.Incident, node *types.Node) bool {
	return node != nil && node.DeletedAt == nil && matchesIncidentInventory(inc, node)
}

// matchAlert compares the GPU the alert names with the agent's list. The
// report must not be the one stored when the incident opened: the machine
// behind a node name can have changed since.
//
// With MIG, dcgm-exporter puts the UUID of the parent GPU into the label
// UUID, and the agent lists the parent GPU.
func matchAlert(inc *types.Incident, node *types.Node, before string, now time.Time) alertMatch {
	uuid := inc.Target.GPUUUID
	switch {
	case uuid == "":
		return alertNamesNoGPU
	case before == "" || !currentAgentReport(inc, node, now) || reportIdentity(node) == before:
		return alertNoReport
	case len(node.GPUs) == 0:
		return alertNoGPUListed
	}
	if _, count := types.RegisteredGPUIndex(node.GPUs, uuid); count == 0 {
		return alertGPUNotListed
	}
	return alertMatched
}

// nodeRow reads the incident's node; nil for a node the store does not have.
func (c *Controller) nodeRow(ctx context.Context, inc *types.Incident) (*types.Node, error) {
	node, err := c.store.GetNode(ctx, inc.Target.Node)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return node, err
}

// firstReports is the last agent report of each node as this controller first
// read it. v1.0.0-rc.1 and v1.0.0-rc.2 did not write a node's last report on
// the open row, and an incident that is only observed has no hold row that
// says it. A report that differs from this one was stored after the opening of
// such an incident too.
type firstReports struct {
	mu     sync.Mutex
	byNode map[string]string
}

func (r *firstReports) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byNode = nil
}

// firstReport returns the identity of node's report in firstReports. A failed
// read is not kept: the next call reads again.
func (c *Controller) firstReport(ctx context.Context, node string) (string, error) {
	c.firstReports.mu.Lock()
	defer c.firstReports.mu.Unlock()
	if c.firstReports.byNode == nil {
		// With the deleted nodes: the row of one can come back into use.
		nodes, err := c.store.ListRetainedNodes(ctx)
		if err != nil {
			return "", err
		}
		c.firstReports.byNode = make(map[string]string, len(nodes))
		for _, n := range nodes {
			c.firstReports.byNode[n.Name] = reportIdentity(n)
		}
	}
	if report, ok := c.firstReports.byNode[node]; ok {
		return report, nil
	}
	return noAgentReport, nil
}

// onlyAlertReported is the premise that no signal of the node itself has joined
// the incident that a metric alert opened (recordNodeConfirmation).
func onlyAlertReported(ctx context.Context, tx store.Tx, fresh *types.Incident) (bool, error) {
	entries, err := tx.AuditEntries(ctx, fresh.ID, openAction, evidence.ConfirmAction)
	if err != nil {
		return false, err
	}
	return readAlertRecord(entries).alertOnly, nil
}

// checkAlertedGPU decides, before an incident's first step, whether the
// node's own agent lists the GPU that a metric alert named. handled is true
// when the incident waits for the agent's next report or went to a person.
// An incident that has already run a step keeps its course.
func (c *Controller) checkAlertedGPU(ctx context.Context, inc *types.Incident) (handled bool, err error) {
	rec, err := c.alertRecordOf(ctx, inc)
	if err != nil {
		return true, err
	}
	if rec.settled() {
		return false, nil
	}
	// The other states look at the operator's holds before they come here. The
	// pass ends here even if the hold ends meanwhile: the approved step must
	// not start before the check.
	if inc.State == types.StateAwaitingApproval && c.holdForOperator(ctx, inc) {
		return true, nil
	}
	node, err := c.nodeRow(ctx, inc)
	if err != nil {
		return true, err
	}
	now := time.Now()
	match := matchAlert(inc, node, rec.before, now)
	switch {
	case match == alertMatched:
		return false, c.recordAlertMatch(ctx, inc, node)
	case match == alertNoReport && (rec.held == nil || now.Sub(rec.held.Time) < alertReportWait):
		return true, c.holdForAlertReport(ctx, inc, node, rec, now)
	}
	c.log.Info("handing over: the node's agent does not confirm the GPU of a metric alert",
		"incident", inc.ID, "node", inc.Target.Node, "playbook", inc.Playbook)
	return true, c.quarantine(withPremise(ctx, onlyAlertReported), inc, alertMatchHandover(inc, match))
}

// recordAlertMatch records that node's agent lists the GPU the alert names,
// and gives the incident the index that the agent lists it at.
func (c *Controller) recordAlertMatch(ctx context.Context, inc *types.Incident, node *types.Node) error {
	params := map[string]string{"gpu_uuid": inc.Target.GPUUUID}
	index, listed := listedGPUIndex(node, inc.Target.GPUUUID)
	if listed {
		params["gpu_index"] = strconv.Itoa(index)
	}
	matched := *inc
	if err := c.store.WithTx(ctx, func(tx store.Tx) error {
		matched = *inc
		if listed && index != inc.Target.GPUIndex {
			if err := tx.SetIncidentGPUIndex(ctx, &matched, index); err != nil {
				return err
			}
		}
		return tx.AppendAudit(ctx, &types.AuditEntry{
			IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
			Actor: "system", Action: alertMatchedAction, DryRun: inc.DryRun,
			Params: params,
			Result: "The agent of this node lists the GPU that the metric alert names.",
		})
	}); err != nil {
		return err
	}
	*inc = matched
	return nil
}

// listedGPUIndex is the index at which node's agent lists the GPU. It is not
// ok for a list without the GPU, with its UUID more than once, or without an
// index for it.
func listedGPUIndex(node *types.Node, uuid string) (index int, ok bool) {
	index, count := types.RegisteredGPUIndex(node.GPUs, uuid)
	return index, count == 1 && index >= 0
}

// takeListedGPUIndex gives inc the index at which node's agent lists its GPU.
// When the list names no index, the incident keeps its own.
func takeListedGPUIndex(ctx context.Context, tx store.Tx, inc *types.Incident, node *types.Node) error {
	index, ok := listedGPUIndex(node, inc.Target.GPUUUID)
	if !ok {
		return nil
	}
	return changeGPUIndex(ctx, tx, inc, index, "The agent of this node lists")
}

// changeGPUIndex gives inc another index of its GPU together with the row
// that names the old one and the new one, so that the trail says why a step
// was sent with that index. told starts the row's text: who named the index.
// The same index writes nothing.
func changeGPUIndex(ctx context.Context, tx store.Tx, inc *types.Incident, index int, told string) error {
	previous := inc.Target.GPUIndex
	if index == previous {
		return nil
	}
	if err := tx.SetIncidentGPUIndex(ctx, inc, index); err != nil {
		return err
	}
	return tx.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: time.Now(), FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: gpuIndexAction, DryRun: inc.DryRun,
		Params: map[string]string{"gpu_uuid": inc.Target.GPUUUID, "gpu_index": strconv.Itoa(index), "previous_gpu_index": strconv.Itoa(previous)},
		Result: fmt.Sprintf("%s the GPU of this incident at index %d; the incident had index %d.", told, index, previous),
	})
}

// refreshGPUIndex gives inc, before a step is sent to the agent, the index at
// which a current report of the agent lists its GPU, and records a change. The
// UUID says which GPU it is; an index can be out of date, because the GPUs were
// numbered again or an earlier release stored what an alert said. Without a
// current list that names one index the incident keeps its own, and the agent
// refuses a step whose index is not the one of the GPU. A step that runs keeps
// the index it was sent with.
func (c *Controller) refreshGPUIndex(ctx context.Context, inc *types.Incident) error {
	if inc.Target.GPUUUID == "" || inc.State == types.StateExecuting {
		return nil
	}
	node, err := c.nodeRow(ctx, inc)
	if err != nil {
		return err
	}
	if !currentAgentReport(inc, node, time.Now()) {
		return nil
	}
	if index, ok := listedGPUIndex(node, inc.Target.GPUUUID); !ok || index == inc.Target.GPUIndex {
		return nil // no transaction for a step that changes nothing
	}
	updated := *inc
	if err := c.store.WithTx(ctx, func(tx store.Tx) error {
		updated = *inc
		return takeListedGPUIndex(ctx, tx, &updated, node)
	}); err != nil {
		return err
	}
	*inc = updated
	return nil
}

// holdForAlertReport records the hold, and records it again when a change of
// state, a decision or another hold ended what the last row says. The wait
// counts from the first row, so none of these and no controller restart
// starts it again.
func (c *Controller) holdForAlertReport(ctx context.Context, inc *types.Incident, node *types.Node, rec alertRecord, now time.Time) error {
	c.deferPlaybook(ctx, inc, metrics.DeferAlertNodeReport)
	if rec.holds {
		return nil
	}
	since := now
	if rec.held != nil {
		since = rec.held.Time
	}
	until := since.Add(alertReportWait).UTC().Format(time.RFC3339)
	return c.store.AppendAudit(ctx, &types.AuditEntry{
		IncidentID: inc.ID, Time: now, FromState: inc.State, ToState: inc.State,
		Actor: "system", Action: recoveryHeldAction, DryRun: inc.DryRun,
		Params: map[string]string{alertHoldParam: alertHoldValue, agentReportBeforeParam: reportIdentity(node), "until": until},
		Result: fmt.Sprintf("playbook %s held: only a metric alert reported this fault, and KubeNeuron waits for the next report of the agent on node %s to check that it lists the GPU the alert names. "+
			"If a report lists the GPU, this hold ends; if a report does not list it, KubeNeuron hands this incident to a person. "+
			"If KubeNeuron still has no current report after %s, it hands this incident to a person.", inc.Playbook, inc.Target.Node, until),
	})
}

// alertMatchHandover says what a person gets when the node's agent does not
// confirm the GPU of an alert. Why it does not is not known, so the causes
// are possibilities.
func alertMatchHandover(inc *types.Incident, match alertMatch) handover {
	what, check, code := "", "", ""
	gpu, node := inc.Target.GPUUUID, inc.Target.Node
	const elsewhere = "The alert may come from another machine with the same node name"
	// While this incident is open, a manual signal for the same GPU and class
	// joins it and opens nothing, so each text puts the resolve first.
	remediate := fmt.Sprintf("run kubeneuronctl remediate %s --class %s --gpu-uuid <uuid>, with a UUID that kubeneuronctl nodes gpus %s prints; an incident that this opens is not checked in this way.",
		shell.Quote(node), shell.Quote(string(inc.Class)), shell.Quote(node))
	again := "While the alert still fires, its next delivery then normally opens a new incident, which is checked in the same way. " +
		"After you resolve this incident you can also " + remediate
	switch match {
	case alertNamesNoGPU:
		code = "alert_names_no_gpu"
		what = fmt.Sprintf("Only a metric alert reported this fault, and the alert names no GPU, so KubeNeuron cannot check with the agent that it is about node %s. %s.", node, elsewhere)
		check = "Check at the sender which machine the alert names and why it names no GPU: on such an alert alone KubeNeuron starts no step. " +
			"If the fault is on this node, resolve this incident first, then " + remediate
	case alertNoGPUListed:
		code = "agent_lists_no_gpu"
		what = fmt.Sprintf("Only a metric alert reported this fault, for GPU %s, and the agent of node %s lists no GPU at all. %s, or the agent cannot read the GPUs of the node.", gpu, node, elsewhere)
		check = "Compare the GPU with the GPUs in the machine itself, check the log of the agent, and check at the sender which machine the alert names. " +
			"If the fault is on this node, get the agent to list its GPUs, then resolve this incident. " + again
	case alertGPUNotListed:
		code = "agent_does_not_list_gpu"
		what = fmt.Sprintf("Only a metric alert reported this fault, for GPU %s, and the agent of node %s does not list that GPU. %s, or the GPU may have dropped out or been replaced.", gpu, node, elsewhere)
		check = "Compare the GPU with the GPUs in the machine itself, and check at the sender which machine the alert names. " +
			"If the fault is on this node, resolve this incident first. " + again
	default:
		code = "no_agent_report"
		what = fmt.Sprintf("Only a metric alert reported this fault, for GPU %s, and KubeNeuron has no current report from the agent of node %s that it can check the GPU against. %s, or the agent may not be running.", gpu, node, elsewhere)
		check = "Check the agent Pod on the node, compare the GPU with the GPUs in the machine itself, and check at the sender which machine the alert names. " +
			"If the fault is on this node, get the agent to report again, then resolve this incident. " + again
	}
	return handover{
		What:        what + " This incident did not cordon the node and repaired nothing.",
		Check:       check + " To resolve this incident, run",
		Command:     resolveCommand(inc.ID),
		auditParams: map[string]string{"cause": code},
	}
}

// corroborates reports whether KubeNeuron's own data agrees with an incident
// about its node; rec is what the incident's trail says. That is so for every
// incident that an alert did not open, that the node's agent or health
// profile confirmed, or that has run a step. Of the others:
//
//   - an alert about a GPU agrees when the agent lists the GPU;
//   - an alert that the agent is down agrees when the controller has no
//     current report of that agent either;
//   - any other alert names nothing that the agent could confirm.
//
// matched is the node whose agent lists the GPU for the first of these, whose
// match is not yet in the trail, and nil otherwise.
func (c *Controller) corroborates(ctx context.Context, inc *types.Incident, rec alertRecord) (ok bool, matched *types.Node, err error) {
	if rec.settled() {
		return true, nil, nil
	}
	node, err := c.nodeRow(ctx, inc)
	if err != nil {
		return false, nil, err
	}
	now := time.Now()
	if inc.Class == types.ClassAgentDown {
		return currentNodeRow(inc, node) && !currentAgentReport(inc, node, now), nil, nil
	}
	before := rec.before
	if before == "" {
		if before, err = c.firstReport(ctx, inc.Target.Node); err != nil {
			return false, nil, err
		}
	}
	if matchAlert(inc, node, before, now) != alertMatched {
		return false, nil, nil
	}
	return true, node, nil
}

// alertCorroborated is corroborates with the trail as it is now. It keeps a
// match in the trail.
func (c *Controller) alertCorroborated(ctx context.Context, inc *types.Incident) (bool, error) {
	trail, err := c.decisionTrail(ctx, inc.ID)
	if err != nil {
		return false, err
	}
	ok, matched, err := c.corroborates(ctx, inc, readAlertRecord(trail))
	if matched != nil {
		err = c.recordAlertMatch(ctx, inc, matched)
	}
	return ok, err
}

// placesDegradedTaint reports whether the incident may mark its node: an
// alert that nothing on the node confirms may be about another machine.
func (c *Controller) placesDegradedTaint(ctx context.Context, inc *types.Incident) bool {
	ok, err := c.alertCorroborated(ctx, inc)
	if err != nil {
		c.log.Warn("cannot tell whether the node confirms the alert of an incident; leaving its degraded taint to the janitor",
			"node", inc.Target.Node, "incident", inc.ID, "err", stepLogError(err))
		return false
	}
	return ok
}
