// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/nodehealth"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentHealthSource is the source name of the rows of the agents' signal
// sources.
const agentHealthSource = "agent"

// maxHealthRows bounds one answer of the accelerator health view.
var maxHealthRows = 5000

// agentSourceToken is the form a source name or reason from an agent must
// have to be shown; anything else is not repeated.
var agentSourceToken = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// kernelLogUnavailable is the reason of a kernel log source the agent reads
// neither from /dev/kmsg nor from a journal.
const kernelLogUnavailable = "kernel-log-unavailable"

// AcceleratorHealth is the last read of every accelerator health source,
// for every node or for the one named exactly. For a missing source report it also checks the stored agent heartbeat. Rows are sorted by node,
// source, profile, rule and device; past maxHealthRows the view is
// truncated. The text of a row is KubeNeuron's own; what a source reports is
// repeated only as a bounded reason, never a condition's message or a
// cloud's error.
func (c *Controller) AcceleratorHealth(ctx context.Context, node string) types.AcceleratorHealthView {
	sources := c.healthSources()
	want := func(n string) bool { return node == "" || n == node }
	profilesByNode := map[string][]string{}
	var rows []types.AcceleratorHealthRow

	c.health.mu.Lock()
	for _, src := range sources {
		name := src.name()
		readAt := c.health.readAt[name]
		if !c.health.read[name] {
			why := "not read since this controller became leader: until it is, no step that takes a node out of service runs on any node"
			if at, ok := c.health.failedAt[name]; ok {
				why = "the reads since this controller became leader failed, the last at " + at.UTC().Format(time.RFC3339) +
					": until one succeeds, no step that takes a node out of service runs on any node"
			}
			rows = append(rows, types.AcceleratorHealthRow{Node: node, Source: name, State: types.HealthRowNotReadThisTerm, Why: why})
			continue
		}
		if at, ok := c.health.failedAt[name]; ok {
			rows = append(rows, types.AcceleratorHealthRow{Node: node, Source: name, State: string(nodehealth.StateUnknown), ReadAt: readAt,
				Why: "the last read failed at " + at.UTC().Format(time.RFC3339) + "; the rows of this source are from the read before"})
		}
		for key, h := range c.health.latest {
			if !strings.HasPrefix(key, name+"/") || !want(h.Node) || len(h.Profiles) == 0 && len(h.Observations) == 0 {
				continue
			}

			profilesByNode[h.Node] = append(profilesByNode[h.Node], h.Profiles...)
			rows = append(rows, healthRows(name, h, readAt)...)
		}
		if name != draHealthSourceName {
			continue
		}
		if f := c.health.draFailed; f != nil {
			rows = append(rows, types.AcceleratorHealthRow{Node: node, Source: name, State: string(nodehealth.StateUnknown), Reason: f.reason, ReadAt: f.at,
				Why: "the ResourceSlices could not be read at " + f.at.UTC().Format(time.RFC3339) + "; the pending faults of their devices are held"})
		}
		for n, devices := range c.health.draQuiet {
			if !want(n) {
				continue
			}

			for _, d := range devices {
				why := "the device carries no taint; the driver may not publish health taints, so this is not health"
				if d.state == nodehealth.DRAUnmonitored {
					why = "the driver says it does not watch the device's health"
				}
				rows = append(rows, types.AcceleratorHealthRow{Node: n, Source: name, Profile: d.profile, Rule: nodehealth.RuleDRADeviceTaint,
					Device: bounded(d.device), State: types.HealthRowNoSignal, Reason: d.state, Why: why, ReadAt: readAt})
			}
		}
	}
	c.health.mu.Unlock()

	rows = append(rows, c.neuronHeldRows(ctx, want, time.Now())...)

	read := c.AgentSignalSources
	if c.agentSignalSources != nil {
		read = c.agentSignalSources
	}
	sourcesFromAgents := read(node)
	// A node whose agent found no accelerator and reads none of its sources
	// has one row instead of one for each source.
	bare := map[string]bool{}
	latest := map[string]time.Time{}
	for _, source := range sourcesFromAgents {
		if _, seen := bare[source.Node]; !seen {
			bare[source.Node] = source.Node != "" && c.noAccelerator(source.Node)
		}
		bare[source.Node] = bare[source.Node] && !source.Available
		if source.ReadAt.After(latest[source.Node]) {
			latest[source.Node] = source.ReadAt
		}
	}
	for n, none := range bare {
		if none {
			rows = append(rows, types.AcceleratorHealthRow{Node: n, Source: agentHealthSource, State: types.HealthRowNoAccelerator,
				Why: "the agent found no accelerator on this node, so it reads no accelerator sources here", ReadAt: latest[n]})
		}
	}
	for _, source := range sourcesFromAgents {
		if bare[source.Node] {
			continue
		}
		profiles := profilesByNode[source.Node]
		if len(profiles) > 0 {
			if strings.HasPrefix(source.Source, "nvidia-") && !slices.Contains(profiles, "nvidia") {
				continue
			}
			if source.Source == "amd-kmsg" && !slices.Contains(profiles, "amd-instinct") {
				continue
			}
			if source.Source == detect.NeuronSysfsSource && !slices.Contains(profiles, "aws-neuron") {
				continue
			}
		}
		rows = append(rows, agentHealthRows(source.Node, []types.AgentSignalSource{source})...)
	}
	if node != "" && len(sourcesFromAgents) == 0 {
		rows = append(rows, c.missingAgentSources(ctx, node))
	}

	slices.SortFunc(rows, func(a, b types.AcceleratorHealthRow) int {
		return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Profile, b.Profile),
			cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Class, b.Class), cmp.Compare(a.Device, b.Device), cmp.Compare(a.State, b.State))
	})
	view := types.AcceleratorHealthView{ProfileVersion: nodehealth.Version, Rows: rows}
	if len(rows) > maxHealthRows {
		view.Rows, view.Truncated = rows[:maxHealthRows], true
	}
	if view.Rows == nil {
		view.Rows = []types.AcceleratorHealthRow{}
	}
	return view
}

// missingAgentSources distinguishes an absent report from a quiet agent.
func (c *Controller) missingAgentSources(ctx context.Context, node string) types.AcceleratorHealthRow {
	c.health.mu.Lock()
	last := c.health.agentReports[node].received
	c.health.mu.Unlock()
	if record, err := c.store.GetNode(ctx, node); err == nil && record.AgentLastSeen.After(last) {
		last = record.AgentLastSeen
	}
	row := types.AcceleratorHealthRow{Node: node, Source: agentHealthSource, State: string(nodehealth.StateUnknown), ReadAt: last}
	switch {
	case last.IsZero():
		row.Reason, row.Why = "agent-report-unavailable", "No agent report is available for this node."
	case time.Since(last) > agentReportTTL:
		row.Reason = "agent-report-stale"
		row.Why = "The last agent report for this node was at " + last.UTC().Format(time.RFC3339) + "."
	default:
		row.Why = "no data: the node's agent reports no signal sources"
	}
	return row
}

type agentSourceSnapshot struct {
	rows     []types.AgentSignalSource
	received time.Time
}

// RecordAgentSignalSources replaces the full snapshot for an authenticated node.
func (c *Controller) RecordAgentSignalSources(node string, rows []types.AgentSignalSource) {
	now := time.Now()
	c.health.mu.Lock()
	defer c.health.mu.Unlock()
	if c.health.agentReports == nil {
		c.health.agentReports = make(map[string]agentSourceSnapshot)
	}
	if now.After(c.health.agentPruneAt) {
		for n, report := range c.health.agentReports {
			if now.Sub(report.received) > agentReportTTL {
				delete(c.health.agentReports, n)
			}
		}
		c.health.agentPruneAt = now.Add(agentReportTTL)
	}
	c.health.agentReports[node] = agentSourceSnapshot{slices.Clone(rows), now}
}

// AgentSignalSources returns fresh heartbeat reports for one node or for the
// fleet. A kernel log the agent cannot read on a node the controller gave no
// journal mount carries the controller's reason: disabled,
// os-image-not-recognized or journal-mount-failed.
func (c *Controller) AgentSignalSources(node string) []types.AgentSignalSource {
	c.health.mu.Lock()
	var rows []types.AgentSignalSource
	if node != "" {
		report := c.health.agentReports[node]
		if time.Since(report.received) <= agentReportTTL {
			rows = slices.Clone(report.rows)
		}
	} else {
		for _, report := range c.health.agentReports {
			if time.Since(report.received) <= agentReportTTL {
				rows = append(rows, report.rows...)
			}
		}
	}
	c.health.mu.Unlock()
	for i := range rows {
		r := &rows[i]
		if r.Available || r.Reason != kernelLogUnavailable || (r.Source != "nvidia-kmsg" && r.Source != "amd-kmsg") {
			continue
		}
		if why := c.JournalReason(r.Node); why != "" {
			r.Reason = why
		}
	}
	return rows
}

const agentReportTTL = 2 * time.Minute

// healthRows are the rows of one node's read of one source: one for every
// observation, one for every profile of the node that has none, and one for
// another repairer the node shows, while which KubeNeuron only observes.
func healthRows(source string, h nodehealth.NodeHealth, readAt time.Time) []types.AcceleratorHealthRow {
	var rows []types.AcceleratorHealthRow
	seen := map[string]bool{}
	for _, o := range h.Observations {
		seen[o.Profile] = true
		rows = append(rows, types.AcceleratorHealthRow{Node: h.Node, Source: source, Profile: o.Profile, Rule: o.Rule,
			Device: bounded(o.Device), State: string(o.State), Class: o.Class, Reason: bounded(o.Reason), Why: bounded(o.Why),
			Since: o.Since, ReadAt: readAt})
	}
	for _, p := range h.Profiles {
		if !seen[p] {
			rows = append(rows, types.AcceleratorHealthRow{Node: h.Node, Source: source, Profile: p, State: string(profileState(h, p)), ReadAt: readAt})
		}
	}
	if len(h.OtherRepairers) > 0 {
		rows = append(rows, types.AcceleratorHealthRow{Node: h.Node, Source: source, Rule: "other-repairer", State: string(nodehealth.StateIgnored), ReadAt: readAt,
			Why: bounded("another repairer is acting on the node (" + strings.Join(h.OtherRepairers, ", ") + "): KubeNeuron only observes it")})
	}
	return rows
}

// agentHealthRows are the rows of the agent's signal sources on one node. A
// source the agent can read is not healthy for it; an agent that lists no
// sources, an older one or none at all, gives no data, shown only when the
// node was asked for.
func agentHealthRows(node string, sources []types.AgentSignalSource) []types.AcceleratorHealthRow {
	var rows []types.AcceleratorHealthRow
	for _, s := range sources {
		if s.Node != "" && s.Node != node {
			continue
		}
		rule := s.Source
		if !agentSourceToken.MatchString(rule) {
			rule = "unnamed"
		}
		row := types.AcceleratorHealthRow{Node: node, Source: agentHealthSource, Rule: rule, Class: s.Class, ReadAt: s.ReadAt}
		if s.Available {
			row.State = types.HealthRowAvailable
			row.Why = "the agent reads this source; a fault it reads opens an incident, and none read is not health"
			switch s.Via {
			case "journal":
				row.Why = "the agent reads this source from the node's journal; a fault it reads opens an incident, and none read is not health"
			case "kmsg":
				row.Why = "the agent reads this source from /dev/kmsg; a fault it reads opens an incident, and none read is not health"
			}
			if rule == detect.NeuronSysfsSource {
				row.Why = "the agent reads this source; a fault it reads opens an incident only with " +
					"spec.safety.acceleratorHealth.awsNeuronSysfs.enabled, and none read is not health"
			}
		} else {
			row.State = string(nodehealth.StateUnknown)
			row.Why = "the agent cannot read this source"
			if agentSourceToken.MatchString(s.Reason) {
				row.Reason = s.Reason
			}
			if s.Reason == kernelLogUnavailable {
				row.Why = `the agent cannot read the kernel log on this node: /dev/kmsg is not readable and the journal is not set up; ` +
					`see "Kernel log from the node's journal" in docs/install.md`
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// maxHealthText bounds a text field of a row.
const maxHealthText = 256

// bounded is s cut to maxHealthText, with control characters replaced.
func bounded(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxHealthText {
		s = strings.ToValidUTF8(s[:maxHealthText], "") + "…"
	}
	return s
}
