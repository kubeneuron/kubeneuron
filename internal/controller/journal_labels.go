// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
)

// Why a node's agent has no journal. The agent reports the journal as
// unavailable; these say why, in health and in the KernelLogSource
// condition.
const (
	JournalReasonDisabled             = "disabled"
	JournalReasonOSImageNotRecognized = "os-image-not-recognized"
	JournalReasonMountFailed          = "journal-mount-failed"
)

const (
	// journalMountWait is how long a journal-variant agent Pod may wait to
	// start its container before the label is taken off its node.
	journalMountWait = 3 * time.Minute
	// journalMountRetry is how long the label stays off after a mount
	// failure, unless the node's OS image or its override changes.
	journalMountRetry = time.Hour
)

// journalLabels is the controller's memory of the journal label. It is lost
// on restart: a node whose mount failed is then labelled again at once, and
// taken off again after journalMountWait.
type journalLabels struct {
	mu sync.Mutex
	// failed is when the mount failed on a node, and for which OS image
	// and directory.
	failed map[string]journalFailure
	// reasons is why each accelerator node has no journal label.
	reasons map[string]string
	// bare are the nodes the agent runs on and found no accelerator on.
	bare map[string]bool
}

type journalFailure struct {
	at    time.Time
	basis string
}

// JournalReason is why the node has no journal mount, or "" when the
// controller chose a journal directory for it or does not know the node.
func (c *Controller) JournalReason(node string) string {
	c.journal.mu.Lock()
	defer c.journal.mu.Unlock()
	return c.journal.reasons[node]
}

// noAccelerator reports whether the node's agent found no accelerator on
// it: the Node advertises no accelerator resource, and its agent registered
// no GPU and sent no accelerator report. A node not read yet is not one.
func (c *Controller) noAccelerator(node string) bool {
	c.journal.mu.Lock()
	defer c.journal.mu.Unlock()
	return c.journal.bare[node]
}

// reconcileJournalLabels sets kubeneuron.io/journal-dir on accelerator nodes
// the agent runs on, from the OS image table or an override, and removes it
// from the other nodes the agent's node selector matches. A configuration
// without the agent_journal block leaves the label alone. A failed read
// changes nothing. It also records, for the health view, the nodes whose
// agent found no accelerator, with or without the journal.
func (c *Controller) reconcileJournalLabels(ctx context.Context) {
	labeler, ok := c.platform.(platform.JournalLabeler)
	if !ok {
		return
	}
	var cfg *config.AgentJournal
	if rc := c.runtimeConfig(ctx); rc != nil {
		cfg = rc.AgentJournal
	}
	var namespace, installation string
	if cfg != nil {
		namespace, installation = cfg.Namespace, cfg.Installation
	}
	nodes, err := labeler.JournalNodes(ctx, namespace, installation)
	if err != nil {
		if c.logOnce.first("journal-nodes/" + err.Error()) {
			c.log.Warn("could not read nodes for the journal label", "err", err)
		}
		passMissed(ctx)
		return
	}
	rows, err := c.store.ListNodes(ctx)
	if err != nil {
		if c.logOnce.first("journal-inventory/" + err.Error()) {
			c.log.Warn("could not read the inventory for the journal label", "err", err)
		}
		passMissed(ctx)
		return
	}
	// The GPUs an agent reported count for the node it reported them on: a
	// node recreated with the same name is another machine, which may have
	// none.
	accelerators := map[string]string{}
	registered := map[string]string{}
	for _, row := range rows {
		if len(row.GPUs) != 0 || len(row.Devices) != 0 {
			accelerators[row.Name] = row.UID
		} else if !row.AgentLastSeen.IsZero() {
			registered[row.Name] = row.UID
		}
	}
	reports, reportsRead := c.reportedNodes(ctx)
	now := time.Now()
	reasons := map[string]string{}
	bare := map[string]bool{}
	for i := range nodes {
		n := &nodes[i]
		uid, reported := accelerators[n.Name]
		accelerator := n.Accelerator || reported && (n.UID == "" || uid == n.UID)
		if uid, ok := registered[n.Name]; ok && (n.UID == "" || uid == "" || uid == n.UID) && !accelerator &&
			reportsRead && !reports[n.Name] && (cfg == nil || labelsMatchSelector(cfg.AgentNodeSelector, n.Labels)) {
			bare[n.Name] = true
		}
		if cfg == nil {
			continue
		}
		dir, reason := c.journal.want(cfg, n, accelerator, now)
		if accelerator && reason != "" && !cfg.KernelMessages {
			reasons[n.Name] = reason
		}
		if dir == n.Dir {
			continue
		}
		try, done := retryIn(ctx, retryKey{n.Name, retryJournalLabel})
		if !try {
			continue
		}
		err := labeler.SetJournalDir(ctx, n.Name, dir)
		done(err)
		if err != nil {
			if c.logOnce.first("journal-label/" + n.Name + "/" + err.Error()) {
				c.log.Warn("could not set the journal label", "node", n.Name, "err", err)
			}
			continue
		}
		c.log.Info("journal label changed", "node", n.Name, "from", n.Dir, "to", dir, "reason", reason)
	}
	c.journal.mu.Lock()
	c.journal.bare = bare
	if cfg != nil {
		c.journal.reasons = reasons
		for name := range c.journal.failed {
			if _, ok := reasons[name]; !ok {
				// Gone, or labelled again: the node names are not a bounded set.
				delete(c.journal.failed, name)
			}
		}
	}
	c.journal.mu.Unlock()
}

// reportedNodes are the nodes with an accelerator report, of this machine
// or of an earlier one of the same name. An agent sends one only for a
// vendor it found the hardware or the runtime of. False when the reports
// could not be read.
func (c *Controller) reportedNodes(ctx context.Context) (map[string]bool, bool) {
	source, ok := c.store.(store.AcceleratorReportStore)
	if !ok {
		// Such a controller accepts no report.
		return nil, true
	}
	list, err := source.ListAcceleratorReports(ctx, "")
	if err != nil {
		if c.logOnce.first("journal-reports/" + err.Error()) {
			c.log.Warn("could not read the accelerator reports for the health view", "err", err)
		}
		return nil, false
	}
	out := map[string]bool{}
	for _, r := range list {
		out[r.Node] = true
	}
	return out, true
}

// want is the label value for a node, and why it has none. A node outside
// the agent's node selector keeps its label as it is: it may belong to
// another installation's agents.
func (j *journalLabels) want(cfg *config.AgentJournal, n *platform.JournalNode, accelerator bool, now time.Time) (string, string) {
	if !labelsMatchSelector(cfg.AgentNodeSelector, n.Labels) {
		return n.Dir, ""
	}
	if !cfg.Enabled {
		return "", JournalReasonDisabled
	}
	if !accelerator {
		return "", ""
	}
	dir := ""
	overridden := false
	for _, o := range cfg.NodeOverrides {
		if labelsMatchSelector(o.NodeSelector, n.Labels) {
			dir, overridden = o.Dir, true
			break
		}
	}
	if !overridden {
		dir = journalDirForImage(n.OSImage, n.ProviderID)
	}
	switch dir {
	case kubeneuronv1alpha1.JournalDirNone:
		return "", JournalReasonDisabled
	case "":
		return "", JournalReasonOSImageNotRecognized
	}
	// A mount failure is the node's: the node recreated with the same name
	// is tried again at once.
	basis := n.UID + "\x00" + n.OSImage + "\x00" + dir
	j.mu.Lock()
	defer j.mu.Unlock()
	if n.Dir == dir && !n.WaitingSince.IsZero() && now.Sub(n.WaitingSince) >= journalMountWait {
		if j.failed == nil {
			j.failed = map[string]journalFailure{}
		}
		j.failed[n.Name] = journalFailure{at: now, basis: basis}
	}
	if f, ok := j.failed[n.Name]; ok {
		if f.basis == basis && now.Sub(f.at) < journalMountRetry {
			return "", JournalReasonMountFailed
		}
		delete(j.failed, n.Name)
	}
	return dir, ""
}
