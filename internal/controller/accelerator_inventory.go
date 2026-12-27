// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// inventorySync remembers the Node objects last recorded, so an unchanged
// node is not written on every pass. Before the inventory has synced, a
// sweep for vanished inventory rows only runs when the set of names changes.
type inventorySync struct {
	mu          sync.Mutex
	written     map[string]string
	currentUIDs map[string]string
	swept       *string
	pools       []types.PoolAvailability
	// nodePools names the pool of each node the last pools pass counted.
	nodePools map[string]string
	// tagLeft are the pools whose last read found a tag no replacement
	// owns, while their other reads answered.
	tagLeft map[string]bool
	// changed are the pools whose rows something the controller did or read
	// since may have made wrong, by name, each with the number of its latest
	// change (see poolChanged).
	changed map[string]uint64
	changes uint64
}

// syncAcceleratorInventory records the nodes that advertise accelerator
// devices but have no registered agent, from their Kubernetes Node objects,
// and removes the rows of such nodes once their Node object is gone. Of a
// node whose agent registered only the labels are recorded: the agent is the
// source of truth for the rest. A node without an agent has no agent heartbeat to go stale and no
// agent to run a step, so it raises no agent-down and an agent step on it
// fails before anything is queued. A failed read changes nothing.
func (c *Controller) syncAcceleratorInventory(ctx context.Context) {
	inv, ok := c.platform.(platform.AcceleratorInventory)
	if !ok {
		return
	}
	syncState, tracksSync := inv.(interface{ NodeInventorySynced() bool })
	canMarkDeleted := tracksSync && syncState.NodeInventorySynced()
	nodes, err := inv.NodeInventory(ctx)
	if err != nil {
		if c.logOnce.first("inventory-read/" + err.Error()) {
			c.log.Warn("could not read the node inventory", "err", err)
		}
		passMissed(ctx)
		return
	}
	present := make(map[string]string, len(nodes))
	seen := map[string]string{}
	for i := range nodes {
		n := &nodes[i]
		present[n.Name] = n.UID
		digest := inventoryDigest(n)
		if c.inventory.unchanged(n.Name, digest) {
			seen[n.Name] = digest
			continue
		}
		existing, err := c.store.GetNode(ctx, n.Name)
		switch {
		case errors.Is(err, store.ErrNotFound):
			existing = nil
		case err != nil:
			if c.logOnce.first("inventory-node/" + n.Name + "/" + err.Error()) {
				c.log.Warn("could not read a node's inventory", "node", n.Name, "err", err)
			}
			continue
		case !existing.AgentLastSeen.IsZero():
			// The agent's node: the agent owns its record, except for the
			// labels, which its registration does not carry. They are the
			// Node object's while it is the node the agent registered; a new
			// UID is read again until its agent registers it.
			if existing.UID != "" && existing.UID != n.UID {
				continue
			}
			if !maps.Equal(existing.Labels, n.Labels) {
				if err := c.store.UpdateNodeLabels(ctx, n.Name, n.UID, n.Labels); err != nil {
					if c.logOnce.first("inventory-labels/" + n.Name + "/" + err.Error()) {
						c.log.Warn("could not record a node's labels", "node", n.Name, "err", err)
					}
					continue
				}
			}
			seen[n.Name] = digest
			continue
		}
		record := *n
		if existing != nil && existing.InventorySource == types.InventoryKubernetes && existing.UID == n.UID {
			// A new UID is a new machine under the same name: the devices of
			// the old one are not its devices.
			record.Devices = keepLostDevices(n.Devices, existing.Devices)
		}
		if len(record.Devices) == 0 {
			// Not an accelerator node.
			seen[n.Name] = digest
			continue
		}
		if err := c.store.UpsertKubernetesInventory(ctx, &record); err != nil {
			if c.logOnce.first("inventory-write/" + n.Name + "/" + err.Error()) {
				c.log.Warn("could not record a node read from Kubernetes", "node", n.Name, "err", err)
			}
			continue
		}
		seen[n.Name] = digest
	}
	c.retireVanishedRepairNodes(ctx, nodes)
	c.inventory.keep(seen)
	names := inventoryNames(present)
	if (canMarkDeleted || !c.inventory.sweptFor(names)) && c.removeVanishedInventory(ctx, present, canMarkDeleted) {
		c.inventory.markSwept(names)
	}
	if canMarkDeleted {
		c.inventory.rememberUIDs(nodes)
		c.removeGoneNodes(ctx, nodes)
	}
	var reports []*types.AgentAcceleratorReport
	if source, ok := c.store.(store.AcceleratorReportStore); ok {
		reports, err = source.ListAcceleratorReports(ctx, "")
		if err != nil {
			if c.logOnce.first("pool-report-read") {
				c.log.Warn("could not refresh pool policies from accelerator reports", "err", err)
			}
			return
		}
		if canMarkDeleted {
			reports = c.removeGoneNodeReports(ctx, source, nodes, reports)
		}
	}
	now := time.Now().UTC()
	c.logPoolChecks(c.inventory.recordPools(nodes, reports, c.runtimeConfig(ctx), now, c.poolChecker(ctx), c.replacementChecker(ctx), c.markerChecker(ctx)))
	c.noteCapacityRefusals(ctx, now)
}

// keepLostDevices is the node's devices now, plus every device resource it
// advertised before and no longer does, kept at its last known capacity with
// nothing allocatable. A device plugin that stops takes its resource off the
// Node; the node still has the devices, and pods cannot use them.
func keepLostDevices(now, before []types.DeviceCount) []types.DeviceCount {
	out := append([]types.DeviceCount(nil), now...)
	for _, b := range before {
		found := false
		for _, d := range now {
			if d.Resource == b.Resource {
				found = true
				break
			}
		}
		if !found {
			b.Allocatable = 0
			out = append(out, b)
		}
	}
	return out
}

// removeVanishedInventory deletes the rows read from Kubernetes whose Node
// object was not in the read: the node is gone, and its row must not stay in
// a pool or a report. Once synced, it also marks vanished agent registrations
// for later removal. It reports whether every vanished inventory row was removed.
func (c *Controller) removeVanishedInventory(ctx context.Context, present map[string]string, canMarkDeleted bool) bool {
	rows, err := c.store.ListNodes(ctx)
	if err != nil {
		if c.logOnce.first("inventory-list/" + err.Error()) {
			c.log.Warn("could not list the node inventory", "err", err)
		}
		passMissed(ctx)
		return false
	}
	complete := true
	for _, row := range rows {
		if uid, found := present[row.Name]; found {
			// A delayed registration may arrive after the new Node was
			// cached. Check the stored UID even when the digest is unchanged.
			if canMarkDeleted && !row.AgentLastSeen.IsZero() && !row.Paused &&
				row.UID != "" && uid != "" && row.UID != uid {
				c.markRecreatedAgentNode(ctx, row, uid)
			}
			continue
		}
		if !row.AgentLastSeen.IsZero() {
			if canMarkDeleted {
				if err := c.store.MarkAgentNodeDeleted(ctx, row.Name, row.UID, time.Now().UTC()); err != nil {
					c.log.Warn("could not mark a vanished agent node", "node", row.Name, "err", err)
					complete = false
				}
			}
			continue
		}
		if row.InventorySource != types.InventoryKubernetes {
			continue
		}
		if err := c.store.DeleteKubernetesInventory(ctx, row.Name); err != nil {
			complete = false
			if c.logOnce.first("inventory-delete/" + row.Name + "/" + err.Error()) {
				c.log.Warn("could not remove a vanished node's inventory", "node", row.Name, "err", err)
			}
		}
	}
	return complete
}

const deletedNodeRetention = 30 * 24 * time.Hour

// removeGoneNodes deletes the rows of registered nodes that are gone, from a
// complete read of the Node objects: marked deleted for at least 30 days
// and the history floor, with no Node of their name or one with another UID, a new
// machine under the old name. A row is kept while an incident on its node
// still reads it (see store.ListGoneNodes); its node name is stored with
// that incident anyway. A row stored without a UID is kept while a Node of
// its name exists.
func (c *Controller) removeGoneNodes(ctx context.Context, nodes []types.Node) {
	goneBefore := time.Now().UTC().Add(-max(deletedNodeRetention, c.HistoryFloor(ctx).Window))
	rows, err := c.store.ListGoneNodes(ctx, goneBefore)
	if err != nil {
		if c.logOnce.first("gone-node-list/" + err.Error()) {
			c.log.Warn("could not list the records of nodes that are gone", "err", err)
		}
		return
	}
	if len(rows) == 0 {
		return
	}
	uids := make(map[string]string, len(nodes))
	for i := range nodes {
		uids[nodes[i].Name] = nodes[i].UID
	}
	for _, row := range rows {
		if uid, present := uids[row.Name]; present && (uid == "" || row.UID == "" || uid == row.UID) {
			continue
		}
		deleted, err := c.store.DeleteGoneNode(ctx, row.Name, row.UID, goneBefore)
		if err != nil {
			if c.logOnce.first("gone-node-delete/" + row.Name + "/" + err.Error()) {
				c.log.Warn("could not remove the record of a node that is gone", "node", row.Name, "err", err)
			}
			continue
		}
		if deleted {
			c.log.Info("removed the stored record of a node that is gone", "node", row.Name)
		}
	}
}

// removeGoneNodeReports deletes the stored accelerator reports of nodes that
// are gone, from a complete read of the Node objects: no Node of the report's
// name, or one with another UID, a new machine under the old name. A report
// stored without a UID is kept while a Node of its name exists: it cannot
// tell which machine sent it, and the agent's next report replaces it. A
// report is kept while an incident on its node is not over, which may still
// read it, and deleted on a pass after. It returns the reports still stored.
func (c *Controller) removeGoneNodeReports(ctx context.Context, source store.AcceleratorReportStore, nodes []types.Node, reports []*types.AgentAcceleratorReport) []*types.AgentAcceleratorReport {
	uids := make(map[string]string, len(nodes))
	for i := range nodes {
		uids[nodes[i].Name] = nodes[i].UID
	}
	var open map[string]bool
	kept := reports[:0:0]
	for _, report := range reports {
		uid, present := uids[report.Node]
		if present && (uid == "" || report.NodeUID == "" || uid == report.NodeUID) {
			kept = append(kept, report)
			continue
		}
		if open == nil {
			var err error
			if open, err = c.nodesWithUnfinishedIncidents(ctx); err != nil {
				if c.logOnce.first("report-delete-incidents/" + err.Error()) {
					c.log.Warn("could not list the incidents before removing the reports of gone nodes", "err", err)
				}
				return reports
			}
		}
		if open[report.Node] {
			kept = append(kept, report)
			continue
		}
		deleted, err := source.DeleteAcceleratorReport(ctx, report)
		if err != nil {
			if c.logOnce.first("report-delete/" + report.Node + "/" + err.Error()) {
				c.log.Warn("could not remove the accelerator report of a gone node", "node", report.Node, "err", err)
			}
			kept = append(kept, report)
			continue
		}
		if deleted {
			c.log.Info("removed the stored accelerator report of a node that is gone", "node", report.Node)
		}
	}
	return kept
}

// nodesWithUnfinishedIncidents names the nodes of every incident that is not
// over, a halted one included: a decision can still resume it.
func (c *Controller) nodesWithUnfinishedIncidents(ctx context.Context) (map[string]bool, error) {
	incidents, err := c.store.ListIncidents(ctx, store.IncidentFilter{
		States: append(activeIncidentStates(), types.StateNeedsHuman),
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(incidents))
	for _, inc := range incidents {
		out[inc.Target.Node] = true
	}
	return out, nil
}

func inventoryNames(present map[string]string) string {
	names := make([]string, 0, len(present))
	for name := range present {
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, "\x00")
}

func inventoryDigest(n *types.Node) string {
	data, _ := json.Marshal(struct {
		UID     string
		Labels  map[string]string
		Devices []types.DeviceCount
	}{n.UID, n.Labels, n.Devices})
	return string(data)
}

func (s *inventorySync) unchanged(node, digest string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written[node] == digest
}

// keep replaces the remembered nodes with the ones read now.
func (s *inventorySync) keep(written map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.written = written
}

// sweptFor reports whether the last complete sweep saw these same names.
func (s *inventorySync) sweptFor(names string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.swept != nil && *s.swept == names
}

func (s *inventorySync) markSwept(names string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.swept = &names
}

// reset forgets everything, so a new term as leader writes and sweeps once
// from what the cluster and the store hold now.
func (s *inventorySync) rememberUIDs(nodes []types.Node) {
	uids := make(map[string]string, len(nodes))
	for _, n := range nodes {
		uids[n.Name] = n.UID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.currentUIDs = uids
}

// The published map is immutable until replaced by the next snapshot.
func (s *inventorySync) nodeUIDs() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentUIDs
}

func (s *inventorySync) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.currentUIDs = nil
	s.written = nil
	s.swept = nil
	s.pools = nil
	s.nodePools = nil
	s.tagLeft = nil
	s.changed = nil
}

type liveNodeUIDReader interface {
	LiveNodeUID(context.Context, string) (string, bool, error)
}

// A Node can be recreated between two lists. The cache can also be older
// than the agent's registration, so confirm the new UID directly first.
// The store checks the old UID again when marking the row. An answer that does
// not confirm it is asked for again a minute later at the earliest.
func (c *Controller) markRecreatedAgentNode(ctx context.Context, old *types.Node, currentUID string) {
	live, ok := c.platform.(liveNodeUIDReader)
	if !ok {
		return
	}
	try, done := retryIn(ctx, retryKey{old.Name, retryRecreatedAgent})
	if !try {
		return
	}
	uid, found, err := live.LiveNodeUID(ctx, old.Name)
	if err == nil && (!found || uid != currentUID) {
		err = errNoEvidence
	}
	if err != nil {
		done(err)
		return
	}
	err = c.store.MarkAgentNodeDeleted(ctx, old.Name, old.UID, time.Now().UTC())
	done(err)
	if err != nil {
		c.log.Warn("could not mark a vanished agent node", "node", old.Name, "err", err)
	}
}

// retireVanishedRepairNodes releases the claims of repairs on nodes that a
// live read no longer finds under the claimed UID. While that read fails, or
// still finds a node the list lacks, it is made once a minute for each claim.
func (c *Controller) retireVanishedRepairNodes(ctx context.Context, nodes []types.Node) {
	live, ok := c.platform.(liveNodeUIDReader)
	if !ok {
		return
	}
	claims, err := c.store.ListRepairNodeIdentities(ctx)
	if err != nil {
		c.log.Warn("could not list repair node identities", "err", err)
		passMissed(ctx)
		return
	}
	current := make(map[string]string, len(nodes))
	for _, n := range nodes {
		current[n.Name] = n.UID
	}
	for _, claim := range claims {
		if claim.UID == "" || current[claim.Name] == claim.UID {
			continue
		}
		try, done := retryIn(ctx, holdRetry(claim.Name, claim.UID, retryRepairIdentity))
		if !try {
			continue
		}
		uid, found, err := live.LiveNodeUID(ctx, claim.Name)
		if err == nil && found && (uid == "" || uid == claim.UID) {
			err = errNoEvidence
		}
		if err != nil {
			done(err)
			continue
		}
		err = c.store.WithTx(ctx, func(tx store.Tx) error { return tx.ReleaseVanishedRepairNode(ctx, claim.Name, claim.UID) })
		done(err)
		if err != nil {
			c.log.Warn("could not release vanished node repair", "node", claim.Name, "err", err)
		}
	}
}
